package eth

import (
	"bytes"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/fetcher"
	ethproto "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/wit"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/stretchr/testify/require"
)

// pushChargeHarness is a started handler whose block fetcher fails the first
// import of block with a missing trie node and accepts the next one, and
// records the strikes, source exclusions, imports and witness re-fetches.
type pushChargeHarness struct {
	h       *handler
	header  *types.Header
	block   *types.Block
	witness *stateless.Witness
	encoded []byte

	mu       sync.Mutex
	strikes  []string
	excluded []string
	imports  atomic.Int32
	fetches  atomic.Int32
}

// newPushChargeHarness builds the handler like newTestHandler, but swaps in a
// block fetcher with a controllable insertChain before the handler starts, so
// the chain syncer starts and stops the swapped fetcher itself.
func newPushChargeHarness(t *testing.T) *pushChargeHarness {
	t.Helper()
	db := rawdb.NewMemoryDatabase()
	gspec := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc:  types.GenesisAlloc{testAddr: {Balance: big.NewInt(1000000)}},
	}
	chain, err := core.NewBlockChain(db, gspec, ethash.NewFaker(), nil)
	require.NoError(t, err)
	t.Cleanup(chain.Stop)
	hh, err := newHandler(&handlerConfig{
		Database:   db,
		Chain:      chain,
		TxPool:     newTestTxPool(),
		Network:    1,
		Sync:       downloader.SnapSync,
		BloomCache: 1,
	})
	require.NoError(t, err)

	head := chain.CurrentHeader()
	header := &types.Header{
		ParentHash: head.Hash(),
		Number:     new(big.Int).Add(head.Number, big.NewInt(1)),
		GasLimit:   head.GasLimit,
		Time:       head.Time + 2,
	}
	witness, err := stateless.NewWitness(header, nil)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, witness.EncodeRLP(&buf))
	p := &pushChargeHarness{h: hh, header: header, block: types.NewBlockWithHeader(header), witness: witness, encoded: buf.Bytes()}

	insertChain := func(blocks types.Blocks, _ []*stateless.Witness) (int, error) {
		if p.imports.Add(1) == 1 {
			return 0, fmt.Errorf("%w: %w", core.ErrStatelessIncompleteState, &trie.MissingNodeError{NodeHash: common.HexToHash("0x02")})
		}
		return len(blocks), nil
	}
	getBlock := func(bh common.Hash) *types.Block {
		if bh == head.Hash() {
			return chain.GetBlockByHash(bh) // the parent is known, the block is not
		}
		return nil
	}
	f := fetcher.NewBlockFetcher(false, nil, getBlock, func(*types.Header) error { return nil },
		func(*types.Block, *stateless.Witness, bool) {}, func() uint64 { return head.Number.Uint64() }, chain.CurrentHeader,
		nil, insertChain, func(string) {}, false, true, 30_000_000, nil, nil)
	f.SetWitnessServerStriker(func(id string) {
		p.mu.Lock()
		p.strikes = append(p.strikes, id)
		p.mu.Unlock()
	})
	f.SetWitnessSourceExcluder(func(peer string, bh common.Hash) {
		if bh != header.Hash() {
			t.Errorf("exclusion for unexpected block %s", bh)
		}
		p.mu.Lock()
		p.excluded = append(p.excluded, peer)
		p.mu.Unlock()
	})
	hh.blockFetcher = f
	hh.Start(1000)
	t.Cleanup(hh.Stop)
	return p
}

// injectBlock hands the block to the fetcher with a fetch closure whose every
// request is served a fresh witness by a new server.
func (p *pushChargeHarness) injectBlock(t *testing.T) {
	t.Helper()
	fetchWitness := func(_ common.Hash, sink chan *ethproto.Response) (*ethproto.Request, error) {
		n := p.fetches.Add(1)
		req := &ethproto.Request{Peer: fmt.Sprintf("server-%d", n), Cancel: make(chan struct{})}
		go func() {
			w, err := stateless.NewWitness(p.header, nil)
			if err != nil {
				return
			}
			sink <- &ethproto.Response{Req: req, Res: []*stateless.Witness{w}, Time: time.Millisecond, Done: make(chan error, 1)}
		}()
		return req, nil
	}
	require.NoError(t, p.h.blockFetcher.InjectBlockWithWitnessRequirement("origin", p.block, fetchWitness))
}

// waitReimported waits for the second import, the one with the re-fetched
// witness.
func (p *pushChargeHarness) waitReimported(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for p.imports.Load() < 2 {
		if time.Now().After(deadline) {
			p.mu.Lock()
			defer p.mu.Unlock()
			t.Fatalf("block never re-imported after the pushed witness failed (imports=%d fetches=%d strikes=%v excluded=%v)",
				p.imports.Load(), p.fetches.Load(), p.strikes, p.excluded)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHandleWitnessBroadcastDivergentBodyImportFailureChargesPusher drives the
// push path end to end from the wire handler: a BP-signed announcement on
// file, a within-band body with another hash pushed by NewWitness (cached
// before its block), the block injected, the import failing with a
// witness-attributable error — and the PUSHER struck and excluded as a source
// for the block, the witness fetched from another peer, the block imported.
// It pins the provenance bit handleWitnessBroadcast hands to InjectWitness:
// without it the failure would be forgotten for free, as it was before.
func TestHandleWitnessBroadcastDivergentBodyImportFailureChargesPusher(t *testing.T) {
	p := newPushChargeHarness(t)
	pusher, cleanup := newTestWit2PeerWithReader()
	defer cleanup()

	// Signed commitment the pushed body is within band of but does not hash to.
	p.h.signedWitnesses.putIfNewer(wit.SignedWitnessAnnouncement{
		BlockHash:   p.header.Hash(),
		BlockNumber: p.header.Number.Uint64(),
		WitnessHash: common.HexToHash("0xdeadbeef"),
		WitnessSize: uint64(len(p.encoded)),
		Signature:   make([]byte, wit.SignatureLength),
	})
	// The push is processed on the witness manager loop before the block
	// injection below is even received (unbuffered channels, one loop).
	require.NoError(t, (*witHandler)(p.h).handleWitnessBroadcast(pusher, p.witness))
	p.injectBlock(t)
	p.waitReimported(t)

	p.mu.Lock()
	defer p.mu.Unlock()
	require.Equal(t, []string{pusher.ID()}, p.strikes, "the pusher of the divergent body must be struck exactly once")
	require.Equal(t, []string{pusher.ID()}, p.excluded, "the pusher must be excluded as a witness source for the block")
	require.Equal(t, int32(1), p.fetches.Load(), "exactly one re-fetch, from another peer, after the pushed body failed import")
}

// TestProducerWitnessFailingImportAtTipIsRefetched covers a stateless node at
// the tip receiving the producer's own witness bytes, matching its signed
// commitment, that then fail import. The block's header is not local before
// import, so the signed announcement can only be deferred and the bytes are
// not bound to the producer: the failure excludes the pusher, which may be an
// honest relay of those bytes, without striking it, and the witness is fetched
// from another source.
func TestProducerWitnessFailingImportAtTipIsRefetched(t *testing.T) {
	p := newPushChargeHarness(t)
	pusher, cleanup := newTestWit2PeerWithReader()
	defer cleanup()
	hash := p.header.Hash()
	witH := (*witHandler)(p.h)

	ann := wit.SignedWitnessAnnouncement{
		BlockHash:   hash,
		BlockNumber: p.header.Number.Uint64(),
		WitnessHash: stateless.WitnessCommitHash(p.encoded),
		WitnessSize: uint64(len(p.encoded)),
	}
	signTestAnnouncement(t, &ann)
	require.NoError(t, witH.handleSignedWitnessAnnouncements(pusher, []wit.SignedWitnessAnnouncement{ann}))
	_, verified := p.h.signedWitnesses.get(hash)
	require.False(t, verified, "the announcement must stay deferred while the block's header is not local")
	require.True(t, p.h.deferredAnnounces.has(hash))

	require.NoError(t, witH.handleWitnessBroadcast(pusher, p.witness))
	p.injectBlock(t)
	p.waitReimported(t)

	p.mu.Lock()
	defer p.mu.Unlock()
	require.Empty(t, p.strikes, "the pusher of the producer's own bytes must not be struck")
	require.Equal(t, []string{pusher.ID()}, p.excluded, "the pusher must be excluded as a witness source for the block")
	require.Equal(t, int32(1), p.fetches.Load(), "exactly one re-fetch, from another peer, after the pushed body failed import")
	_, _, cached := p.h.pendingWitnessBodies.get(hash)
	require.False(t, cached, "bytes bound only to a deferred commitment must not be served before import")
}
