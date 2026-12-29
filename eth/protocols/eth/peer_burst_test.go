package eth

import (
	"math"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/peerpolicy"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
)

type burstBackend struct {
	*testBackend
	check func(*Peer)
}

func (b *burstBackend) RunPeer(p *Peer, _ Handler) error {
	b.check(p)
	return nil
}

func TestPeerBurstProtocolStartup(t *testing.T) {
	backend := &burstBackend{testBackend: newTestBackend(0)}
	defer backend.close()
	limits := peerpolicy.BurstLimits{Requests: 3, Gossip: 2, Hashes: 512, Bytes: 128 << 20}
	called := 0
	backend.check = func(p *Peer) {
		called++
		require.Equal(t, limits.Requests, p.limits.requests.Burst())
		require.Equal(t, limits.Gossip, p.limits.gossip.Burst())
		require.Equal(t, limits.Hashes, p.limits.hashes.Burst())
		require.Equal(t, limits.Bytes, p.limits.gossipBytes.Burst())
		for _, q := range []*peerReplies{p.txReplies, p.blockReplies} {
			require.Equal(t, limits.Requests, cap(q.queue))
			require.Equal(t, limits.Bytes, q.limiter.Burst())
		}
	}
	protocols := MakeProtocolsWithBurstLimits(backend, 1, nil, limits)
	for _, protocol := range protocols {
		require.NoError(t, protocol.Run(p2p.NewPeer(enode.ID{1}, "test", nil), &replyTestRW{}))
	}
	require.Equal(t, len(protocols), called)
}

func TestPeerBurstInvalidProtocolConfig(t *testing.T) {
	backend := newTestBackend(0)
	defer backend.close()
	for _, protocol := range MakeProtocolsWithBurstLimits(backend, 1, nil, peerpolicy.BurstLimits{Hashes: -1}) {
		require.ErrorContains(t, protocol.Run(nil, nil), "peer-hash-burst")
	}
}

func TestPeerBurstLegacyConstructors(t *testing.T) {
	backend := newTestBackend(0)
	defer backend.close()
	require.Len(t, MakeProtocols(backend, 1, nil), len(ProtocolVersions))
	p := NewPeer(ETH68, p2p.NewPeer(enode.ID{1}, "test", nil), &replyTestRW{}, nil, nil)
	require.NotNil(t, p)
	defer p.Close()
	require.Equal(t, 128, p.limits.requests.Burst())
	require.Equal(t, 64, p.limits.gossip.Burst())
	require.Equal(t, 256, p.limits.hashes.Burst())
	require.Equal(t, 64<<20, p.limits.gossipBytes.Burst())
}

func TestPeerBurstMessageLimits(t *testing.T) {
	bursts := peerpolicy.BurstLimits{Requests: 3, Gossip: 2, Hashes: 5, Bytes: 20 << 20}
	for _, tc := range []struct {
		name        string
		code        uint64
		burst, rate int
	}{
		{"requests", GetBlockHeadersMsg, bursts.Requests, peerRequestRate},
		{"gossip", NewBlockMsg, bursts.Gossip, peerGossipRate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := limitedTestPeer()
			p.limits = newPeerLimits(bursts)
			now := time.Now()
			for range tc.burst {
				require.NoError(t, p.checkMessageRate(tc.code, 1, now))
			}
			require.ErrorIs(t, p.checkMessageRate(tc.code, 1, now), ErrPeerRateLimit)
			require.NoError(t, p.checkMessageRate(tc.code, 1, now.Add(time.Second/time.Duration(tc.rate)+time.Nanosecond)))
		})
	}
	p := limitedTestPeer()
	p.limits = newPeerLimits(bursts)
	now := time.Now()
	require.NoError(t, p.checkAnnouncementRate(bursts.Hashes, now))
	require.ErrorIs(t, p.checkAnnouncementRate(1, now), ErrPeerRateLimit)
	require.NoError(t, p.checkAnnouncementRate(1, now.Add(time.Second/peerHashRate)))
	p.limits = newPeerLimits(bursts)
	now = time.Now()
	require.NoError(t, p.checkMessageRate(NewBlockMsg, uint32(bursts.Bytes), now))
	require.ErrorIs(t, p.checkMessageRate(NewBlockMsg, 1, now), ErrPeerRateLimit)
}

func TestPeerBurstAnnouncementSize(t *testing.T) {
	for _, hashes := range []int{5, 512, 65536} {
		p := limitedTestPeer()
		bursts := peerpolicy.DefaultBurstLimits()
		bursts.Hashes = hashes
		p.limits = newPeerLimits(bursts)
		maxSize := uint32(rlp.ListSize(uint64(hashes) * rlp.ListSize(common.HashLength+1+uint64(rlp.IntSize(math.MaxUint64)))))
		now := time.Now()
		require.NoError(t, p.checkMessageRate(NewBlockHashesMsg, maxSize, now))
		require.ErrorIs(t, p.checkMessageRate(NewBlockHashesMsg, maxSize+1, now), ErrPeerRateLimit)
	}
}

func TestPeerBurstReplyCapacity(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		requests, byteBurst, slots, queueBytes int
	}{
		{"minimum", 1, 20 << 20, 1, 10 << 20},
		{"lower", 3, 32 << 20, 3, 16 << 20},
		{"default", 128, 64 << 20, 128, 32 << 20},
		{"above-default", 129, (64 << 20) + 2, 128, 32 << 20},
		{"maximum-bytes", 128, 1 << 30, 128, 32 << 20},
		{"maximum", 65536, 1 << 30, 128, 32 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bursts := peerpolicy.DefaultBurstLimits()
			bursts.Requests, bursts.Bytes = tc.requests, tc.byteBurst
			require.NoError(t, bursts.Validate())
			p := limitedTestPeer()
			p.txReplies, p.blockReplies = newPeerReplies(bursts), newPeerReplies(bursts)
			for _, q := range []*peerReplies{p.txReplies, p.blockReplies} {
				require.Equal(t, tc.slots, cap(q.queue))
				require.Equal(t, tc.byteBurst, q.limiter.Burst())
				require.Equal(t, float64(tc.byteBurst), q.limiter.Tokens())
				q.bytes = tc.queueBytes - 1
				require.NoError(t, p.replyCapacity(q, 1))
				require.ErrorIs(t, p.replyCapacity(q, 2), errReplyQueueFull)
				q.bytes = 0
				q.reserved = tc.slots - 1
				require.NoError(t, p.replyCapacity(q, 1))
				q.reserved++
				require.ErrorIs(t, p.replyCapacity(q, 1), errReplyQueueFull)
				q.reserved = 0
			}
			reservation, err := p.reservePooledReply()
			require.NoError(t, err)
			require.Equal(t, maxMessageSize, p.txReplies.bytes)
			reservation.release()
			require.Zero(t, p.txReplies.bytes)
		})
	}
}
