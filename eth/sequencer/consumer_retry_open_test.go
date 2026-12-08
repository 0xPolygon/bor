package sequencer

import (
	"context"
	"math/big"
	"sync"
	"testing"

	"github.com/0xPolygon/sequence-store-proto/commitment"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// pathSchemeExecHarness is the exec harness on the path state scheme, the
// node default, keeping triesInMemory diff layers (0 keeps the default).
func pathSchemeExecHarness(t *testing.T, triesInMemory uint64) *execHarness {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	addr := crypto.PubkeyToAddress(key.PublicKey)
	config := *params.TestChainConfig
	config.Bor = finalizationConfig()
	engine := &partialReuseEngine{Ethash: ethash.NewFullFaker()}
	genesis := &core.Genesis{
		Config:   &config,
		GasLimit: 30_000_000,
		Alloc: types.GenesisAlloc{
			addr: {Balance: new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(params.Ether))},
		},
	}
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, engine, 3, nil)
	cfg := core.DefaultConfig().WithStateScheme(rawdb.PathScheme)
	cfg.TriesInMemory = triesInMemory
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, cfg)
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	t.Cleanup(chain.Stop)
	if _, err := chain.InsertChain(blocks, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	return &execHarness{chain: chain, config: &config, key: key, addr: addr, signer: types.LatestSigner(&config)}
}

// landingGate is the consumer as core's preconf provider. It holds the
// canonical import of block hold in its landing window (CompletePreconf has
// dropped the block's pending entry, the head has not moved yet) until
// waiting closes, that is until the session waits for the block.
type landingGate struct {
	*Consumer
	hold    uint64
	landed  chan struct{}
	waiting <-chan struct{}
}

func (g *landingGate) CompletePreconf(block *types.Block, receipts types.Receipts, committed bool) string {
	reason := g.Consumer.CompletePreconf(block, receipts, committed)
	if committed && block.NumberU64() == g.hold {
		g.landed <- struct{}{}
		<-g.waiting
	}
	return reason
}

// parentWaitSignal is a session context that closes waiting the first time
// the session selects on it, which an open does only while it waits for its
// parent to become canonical.
type parentWaitSignal struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *parentWaitSignal) Done() <-chan struct{} {
	c.fire()
	return c.Context.Done()
}

func (c *parentWaitSignal) fire() { c.once.Do(func() { close(c.waiting) }) }

// retriedOpen is a session that sealed block N speculatively and then opened
// N+1 on N's parked post-seal state, publishing it only once N was canonical.
type retriedOpen struct {
	h      *execHarness
	s      *session
	head   commitment.Head
	nonce  uint64
	parent *types.Block   // block N
	parked *state.StateDB // N's parked post-seal state
}

func (r *retriedOpen) applyTransfer(t *testing.T) {
	t.Helper()
	r.head = handleOK(t, r.s, recordEntry(r.h.rawTransfer(t, r.nonce), r.head))
	r.nonce++
}

// sealLineage seals lineage blocks through the session, the first on the
// canonical head and the rest on the parked post-seal state, and returns them.
func (r *retriedOpen) sealLineage(t *testing.T, lineage int) types.Blocks {
	t.Helper()
	var blocks types.Blocks
	parent := r.h.chain.CurrentBlock()
	for range lineage {
		r.head = handleOK(t, r.s, openOn(parent, r.h.config, r.head))
		r.applyTransfer(t)
		parent = sealedFromEnv(t, r.s)
		r.head = handleOK(t, r.s, sealEntry(encodeHeader(t, parent), r.head))
		block := r.s.consumer.PendingBlock()
		if r.s.parked == nil || block == nil || block.Hash() != parent.Hash() {
			t.Fatalf("block %d was not sealed speculatively", parent.Number)
		}
		blocks = append(blocks, block)
	}
	r.parent, r.parked = blocks[lineage-1], r.s.parked
	return blocks
}

// startParentImport starts the canonical import of N. A landing import is
// held in N's landing window until the session waits for N. A warm resume
// drops the pending view, as consumer.run does when the stream ends while the
// session is kept, and starts the import only once the session waits for N.
func (r *retriedOpen) startParentImport(t *testing.T, gate *landingGate, warmResume bool) <-chan error {
	t.Helper()
	imported := make(chan error, 1)
	importParent := func() {
		_, err := r.h.chain.InsertChain(types.Blocks{r.parent}, false)
		imported <- err
	}
	if warmResume {
		r.s.consumer.invalidatePendingFromReason(0, "session_lost")
		go func() { <-gate.waiting; importParent() }()
		return imported
	}
	gate.hold = r.parent.NumberU64()
	go importParent()
	select {
	case <-gate.landed:
	case err := <-imported:
		t.Fatalf("parent import finished without a landing window: %v", err)
	}
	return imported
}

// openRetriedChild seals a speculative lineage ending in block N, imports all
// of it but N, and opens N+1 while N is still on its way in: inside N's
// landing window, or after a warm stream resume dropped every pending entry.
// Either way the open runs on N's parked state and has to wait for N.
func openRetriedChild(t *testing.T, h *execHarness, lineage int, warmResume bool) *retriedOpen {
	t.Helper()
	r := &retriedOpen{h: h, s: h.session(), head: commitment.Head{0x7a}}
	blocks := r.sealLineage(t, lineage)
	signal := &parentWaitSignal{Context: t.Context(), waiting: make(chan struct{})}
	t.Cleanup(signal.fire) // never leave the parent import held
	gate := &landingGate{Consumer: r.s.consumer, landed: make(chan struct{}, 1), waiting: signal.waiting}
	h.chain.SetPreconfProvider(gate)
	if _, err := h.chain.InsertChain(blocks[:lineage-1], false); err != nil {
		t.Fatalf("import speculative ancestors: %v", err)
	}
	r.s.consumer.handleCanonicalHead()

	imported := r.startParentImport(t, gate, warmResume)
	r.s.ctx = signal
	r.head = handleOK(t, r.s, openOn(r.parent.Header(), h.config, r.head))
	waited := isClosed(signal.waiting)
	signal.fire()
	if err := <-imported; err != nil {
		t.Fatalf("import parent: %v", err)
	}
	if !waited || r.s.env == nil {
		t.Fatalf("open %d was not published after waiting for its parent (waited %v)", r.parent.NumberU64()+1, waited)
	}
	return r
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// childCanonicalBase reports whether the retried open was published as a
// canonical-base entry, the only kind canonical import claims.
func (r *retriedOpen) childCanonicalBase(t *testing.T) bool {
	t.Helper()
	store := r.s.consumer.pendingStore()
	store.mu.RLock()
	defer store.mu.RUnlock()
	entry := store.entries[pendingKey{number: r.parent.NumberU64() + 1, parent: r.parent.Hash()}]
	if entry == nil {
		t.Fatal("retried open has no pending entry")
	}
	return entry.canonicalBase
}

// importChild executes one transaction in the retried open, publishes it, and
// imports the canonical block holding it while the open is still building.
func (r *retriedOpen) importChild(t *testing.T) *types.Block {
	t.Helper()
	r.applyTransfer(t)
	publishPendingSnapshot(t, r.s)
	child := types.NewBlockWithHeader(sealedFromEnv(t, r.s)).WithBody(types.Body{Transactions: r.s.env.txs})
	if _, err := r.h.chain.InsertChain(types.Blocks{child}, false); err != nil {
		t.Fatalf("import canonical block %d: %v", child.NumberU64(), err)
	}
	return child
}

// requireConsecutiveStateIDs flattens the state up to child and requires the
// child's trie layer to have been committed right on top of its parent's.
func requireConsecutiveStateIDs(t *testing.T, chain *core.BlockChain, parent, child *types.Block) {
	t.Helper()
	if err := chain.TrieDB().Commit(child.Root(), false); err != nil {
		t.Fatalf("flatten state: %v", err)
	}
	parentID := rawdb.ReadStateID(chain.DB(), parent.Root())
	if parentID == nil {
		t.Fatalf("canonical block %d has no state history", parent.NumberU64())
	}
	if childID := rawdb.ReadStateID(chain.DB(), child.Root()); childID == nil || *childID != *parentID+1 {
		t.Fatalf("block %d does not follow block %d in the state history", child.NumberU64(), parent.NumberU64())
	}
}

// An open resolved on the speculative tip runs on the parked post-seal state,
// whose trie base is the root the lineage was first opened on. Waiting for
// that tip to become canonical before publishing must not make it claimable.
func TestSessionRetriedSpeculativeOpenIsNotClaimable(t *testing.T) {
	for _, test := range []struct {
		name       string
		warmResume bool
	}{
		{name: "parent landing"},
		{name: "warm resume", warmResume: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := openRetriedChild(t, pathSchemeExecHarness(t, 0), 1, test.warmResume)
			canonicalBase := r.childCanonicalBase(t)
			if r.s.env.statedb == r.parked && (canonicalBase || r.s.env.cacheable) {
				t.Fatalf("open %d runs on block %d's parked state but is claimable (canonical base %v, cacheable %v)",
					r.parent.NumberU64()+1, r.parent.NumberU64(), canonicalBase, r.s.env.cacheable)
			}
		})
	}
}

// Canonical import of the retried open's block must commit its state on top
// of its parent's trie layer. Committed against the lineage base instead, the
// parent loses its state history, and the import fails once the base has left
// the in-memory diff layers.
func TestSessionRetriedSpeculativeOpenKeepsParentStateHistory(t *testing.T) {
	for _, test := range []struct {
		name          string
		triesInMemory uint64
		lineage       int
	}{
		{name: "default diff layers", lineage: 1},
		{name: "lineage base flattened", triesInMemory: 1, lineage: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := pathSchemeExecHarness(t, test.triesInMemory)
			r := openRetriedChild(t, h, test.lineage, false)
			requireConsecutiveStateIDs(t, h.chain, r.parent, r.importChild(t))
		})
	}
}

// importSealedChild executes one transaction in the retried open, seals it,
// and imports the sealed block.
func (r *retriedOpen) importSealedChild(t *testing.T) *types.Block {
	t.Helper()
	r.applyTransfer(t)
	sealed := sealedFromEnv(t, r.s)
	r.head = handleOK(t, r.s, sealEntry(encodeHeader(t, sealed), r.head))
	child := r.s.consumer.PendingBlock()
	if child == nil || child.Hash() != sealed.Hash() {
		t.Fatalf("retried open %d was not sealed", sealed.Number)
	}
	if _, err := r.h.chain.InsertChain(types.Blocks{child}, false); err != nil {
		t.Fatalf("import sealed block %d: %v", child.NumberU64(), err)
	}
	return child
}

// Once the retried open is sealed, canonical import of its block tries a full
// claim of the sealed execution instead of a prefix claim. That import must
// succeed as well and commit the block on top of its parent's trie layer.
func TestSessionRetriedSpeculativeOpenSealedKeepsParentStateHistory(t *testing.T) {
	for _, test := range []struct {
		name          string
		triesInMemory uint64
		lineage       int
	}{
		{name: "default diff layers", lineage: 1},
		{name: "lineage base flattened", triesInMemory: 1, lineage: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := pathSchemeExecHarness(t, test.triesInMemory)
			r := openRetriedChild(t, h, test.lineage, false)
			requireConsecutiveStateIDs(t, h.chain, r.parent, r.importSealedChild(t))
		})
	}
}
