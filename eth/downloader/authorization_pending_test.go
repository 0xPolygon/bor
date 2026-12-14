package downloader

import (
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
)

// pendingHeaderChain rejects every header the way the Bor engine does while the
// signer's span is still unsettled.
type pendingHeaderChain struct {
	LightChain
}

func (pendingHeaderChain) InsertHeaderChain([]*types.Header) (int, error) {
	return 0, fmt.Errorf("verify seal: %w", consensus.ErrAuthorizationPending)
}

func TestSnapHeaderImportKeepsPendingAuthorization(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()

	d := tester.downloader
	d.lightchain = pendingHeaderChain{LightChain: tester.chain}
	d.mode.Store(uint32(SnapSync))
	d.headerProcCh = make(chan *headerTask, 1)

	header := &types.Header{Number: big.NewInt(1), ParentHash: tester.chain.Genesis().Hash()}
	d.headerProcCh <- &headerTask{headers: []*types.Header{header}, hashes: []common.Hash{header.Hash()}}

	err := d.processHeaders(1, big.NewInt(1), nil, false)
	if !errors.Is(err, errInvalidChain) || !errors.Is(err, consensus.ErrAuthorizationPending) {
		t.Fatalf("got %v, want an invalid chain error carrying ErrAuthorizationPending", err)
	}
	if reason, ok := classifySyncFailure(err); !ok || reason != peerFailureAuthorizationPending {
		t.Fatalf("got reason %q (%v), want %q", reason, ok, peerFailureAuthorizationPending)
	}
}

func TestPendingAuthorizationOnlyBacksOff(t *testing.T) {
	t.Parallel()

	d := &Downloader{
		peers:           newPeerSet(),
		dropPeer:        func(id string) { t.Errorf("pending authorization dropped peer %q", id) },
		failureObserver: func(id string) { t.Errorf("pending authorization reported peer %q to the peer policy", id) },
	}
	peer := newPeerConnection("peer", eth.ETH69, nil, log.New())
	if err := d.peers.Register(peer); err != nil {
		t.Fatal(err)
	}
	err := fmt.Errorf("%w: %w", errInvalidChain, consensus.ErrAuthorizationPending)
	counter := metrics.GetOrRegisterCounter("eth/peerpolicy/downloader/authorization_pending", nil)
	before := counter.Snapshot().Count()
	for i := 0; i < 2*softFailureJailThreshold; i++ {
		clearPeerBackoff(peer)
		if !d.handleSyncFailure(peer, peer.id, err) {
			t.Fatal("pending authorization was not handled")
		}
		checkTimeoutBackoff(t, d.peers, peer, 0)
	}
	if got := counter.Snapshot().Count() - before; got != 2*softFailureJailThreshold {
		t.Fatalf("authorization_pending counter rose by %d, want %d", got, 2*softFailureJailThreshold)
	}
}
