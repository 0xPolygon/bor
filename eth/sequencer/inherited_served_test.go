package sequencer

import (
	"math/big"
	"testing"
	"time"

	"github.com/0xPolygon/sequence-store-proto/commitment"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// earlierServe is what a process leaves behind when it served at the height
// above the head and stopped before that height landed: a served commitment
// on disk, and a store still holding what it streamed.
type earlierServe struct {
	exec   *execHarness
	store  *harness
	head   *types.Header
	served *types.Transaction
	digest common.Hash
}

// serveThenStop runs a consumer on a real store stream until it has served one
// transaction at the height above the head, then closes it.
func serveThenStop(t *testing.T) *earlierServe {
	t.Helper()

	ex := startExecHarness(t)
	head := ex.chain.CurrentBlock()
	// The live head path steps the mark onto the served height when it lands.
	if err := rawdb.WritePreconfAuditedThrough(ex.chain.DB(), head.Number.Uint64()); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}

	store := startHarness(t)
	appendHeadGeneration(t, store, head)
	served := ex.transfer(t, 0)
	appendGeneration(t, store, ex, head, served)

	first, err := NewConsumerWithTransactionLookup(store.addr, ex.chain, nil, nil)
	if err != nil {
		t.Fatalf("first consumer: %v", err)
	}
	first.Start()
	digest := servedCommitment(ex, head, served)
	waitFor(t, 10*time.Second, func() bool {
		count, got, ok, err := rawdb.ReadPreconfServed(ex.chain.DB(), head.Number.Uint64()+1)
		return err == nil && ok && count == 1 && got == digest
	})
	first.Close()

	return &earlierServe{exec: ex, store: store, head: head, served: served, digest: digest}
}

// restart starts a consumer on the same database, wired into the chain as the
// backend wires it, and returns once it has applied everything store held.
func (e *earlierServe) restart(t *testing.T, store *harness) *Consumer {
	t.Helper()

	consumer, err := NewConsumerWithTransactionLookup(store.addr, e.exec.chain, nil, nil)
	if err != nil {
		t.Fatalf("restarted consumer: %v", err)
	}
	e.exec.chain.SetPreconfProvider(consumer)
	consumer.Start()
	t.Cleanup(consumer.Close)
	waitFor(t, 10*time.Second, consumer.watching.Load)

	return consumer
}

// replacement is what a rebuilt version of the height carries in place of the
// served transaction: same sender and nonce, another transfer.
func (e *earlierServe) replacement() *types.Transaction {
	return types.MustSignNewTx(e.exec.key, e.exec.signer, &types.LegacyTx{
		Nonce: 0, To: &e.exec.addr, Gas: 21000, GasPrice: big.NewInt(10 * params.GWei), Value: big.NewInt(2),
	})
}

// land seals block in the store and imports it.
func (e *earlierServe) land(t *testing.T, store *harness, block *types.Block) {
	t.Helper()

	appendOK(t, store, sealEntry(encodeHeader(t, block.Header()), store.store.Head()))
	if _, err := e.exec.chain.InsertChain(types.Blocks{block}, false); err != nil {
		t.Fatalf("import: %v", err)
	}
}

// appendHeadGeneration streams the canonical head's own generation, which a
// block anchor at the head resolves past.
func appendHeadGeneration(t *testing.T, store *harness, head *types.Header) {
	t.Helper()

	appendOK(t, store, openEntry(commitment.OpenContext{
		Number: head.Number.Uint64(), Timestamp: head.Time, ParentHash: [32]byte(head.ParentHash),
		GasLimit: head.GasLimit, BaseFee: head.BaseFee,
	}, store.store.Head()))
	appendOK(t, store, sealEntry(encodeHeader(t, head), store.store.Head()))
}

func appendGeneration(t *testing.T, store *harness, ex *execHarness, parent *types.Header, txs ...*types.Transaction) {
	t.Helper()

	appendOK(t, store, openOn(parent, ex.config, store.store.Head()))
	appendRecords(t, store, txs...)
}

func appendRecords(t *testing.T, store *harness, txs ...*types.Transaction) {
	t.Helper()

	for _, tx := range txs {
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		appendOK(t, store, recordEntry(raw, store.store.Head()))
	}
}

// servedCommitment is the commitment a consumer writes after serving txs on
// the open openOn builds over parent.
func servedCommitment(ex *execHarness, parent *types.Header, txs ...*types.Transaction) common.Hash {
	open := openOn(parent, ex.config, commitment.Head{}).GetBlockOpen()
	return foldServed(contextSeed(pendingHeader(open)), txs)
}

// A restarted consumer serves nothing at a height an earlier process served
// at, whatever the store streams there, so the commitment that process left
// is the one judged when the height lands.
func TestRestartedConsumerLeavesTheInheritedCommitment(t *testing.T) {
	cases := []struct {
		name string
		// stream builds what the store holds at the height when the consumer
		// restarts, and returns the store and the canonical block's
		// transactions.
		stream     func(t *testing.T, e *earlierServe) (*harness, types.Transactions)
		wantRecord bool
	}{
		{
			name: "store holds only the replacement",
			stream: func(t *testing.T, e *earlierServe) (*harness, types.Transactions) {
				store := startHarness(t)
				appendHeadGeneration(t, store, e.head)
				replacement := e.replacement()
				appendGeneration(t, store, e.exec, e.head, replacement)
				return store, types.Transactions{replacement}
			},
			wantRecord: true,
		},
		{
			name: "served version replayed ahead of the replacement",
			stream: func(t *testing.T, e *earlierServe) (*harness, types.Transactions) {
				replacement := e.replacement()
				appendGeneration(t, e.store, e.exec, e.head, replacement)
				return e.store, types.Transactions{replacement}
			},
			wantRecord: true,
		},
		{
			name: "served version carried on and kept",
			stream: func(t *testing.T, e *earlierServe) (*harness, types.Transactions) {
				next := e.exec.transfer(t, 1)
				appendRecords(t, e.store, next)
				return e.store, types.Transactions{e.served, next}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := serveThenStop(t)
			db := e.exec.chain.DB()
			height := e.head.Number.Uint64() + 1

			store, txs := tc.stream(t, e)
			consumer := e.restart(t, store)

			for _, tx := range append(types.Transactions{e.served}, txs...) {
				if _, _, ok := consumer.Index().Lookup(tx.Hash()); ok {
					t.Fatalf("restarted consumer served %s at the inherited height", tx.Hash())
				}
			}
			count, digest, ok, err := rawdb.ReadPreconfServed(db, height)
			if err != nil || !ok || count != 1 || digest != e.digest {
				t.Fatalf("commitment at %d = (%d, %s, %v, %v), want the earlier process's (1, %s)", height, count, digest, ok, err, e.digest)
			}

			block, _ := buildPartialReuseBlock(t, e.exec, txs)
			e.land(t, store, block)
			waitFor(t, 10*time.Second, func() bool {
				_, _, ok, err := rawdb.ReadPreconfServed(db, height)
				return err == nil && !ok
			})

			records := rawdb.ReadInvalidPreconfsInRange(db, height, height)
			if tc.wantRecord && (len(records) != 1 || records[0].Reason != servedMismatchReason) {
				t.Fatalf("records = %+v, want one %s", records, servedMismatchReason)
			}
			if !tc.wantRecord && len(records) != 0 {
				t.Fatalf("records = %+v, want none: the canonical block kept what was served", records)
			}
		})
	}
}

// An open at an inherited height voids the work above it, as any skipped open
// does. Here the inherited height has landed but is not judged yet, and the
// producer rebuilds it after this node served the block on top of it.
func TestInheritedOpenVoidsTheWorkAboveIt(t *testing.T) {
	h := startExecHarness(t)
	db := h.chain.DB()
	parent := h.chain.CurrentBlock()
	inherited := h.next.NumberU64()
	if err := rawdb.WritePreconfServed(db, inherited, 1, common.Hash{0x01}); err != nil {
		t.Fatalf("seed commitment: %v", err)
	}
	if _, err := h.chain.InsertChain(types.Blocks{h.next}, false); err != nil {
		t.Fatalf("import: %v", err)
	}

	consumer, err := NewConsumer("", h.chain)
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	s := newSession(consumer)
	cur := handleOK(t, s, openOn(h.next.Header(), h.config, commitment.Head{0x61}))
	tx := h.transfer(t, 0)
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	cur = handleOK(t, s, recordEntry(raw, cur))
	cur = handleOK(t, s, sealEntry(encodeHeader(t, sealedFromEnv(t, s)), cur))
	if _, _, ok := consumer.Index().Lookup(tx.Hash()); !ok {
		t.Fatal("block above the inherited height was not served")
	}

	handleOK(t, s, openOn(parent, h.config, cur))

	if _, _, ok := consumer.Index().Lookup(tx.Hash()); ok {
		t.Fatal("receipt above the rebuilt height is still served")
	}
	if records := rawdb.ReadInvalidPreconfsInRange(db, inherited+1, inherited+1); len(records) != 1 {
		t.Fatalf("records above the rebuilt height = %+v, want one", records)
	}
}

// Skipping the inherited height leaves the session no speculative state, so
// the next open is served once its parent lands, whether it is streamed after
// the import or streamed first and held until the import.
func TestRestartedConsumerServesAboveTheInheritedHeight(t *testing.T) {
	cases := []struct {
		name      string
		nextFirst bool
	}{
		{name: "next open streamed after the height lands"},
		{name: "next open streamed before the height lands", nextFirst: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := serveThenStop(t)
			db := e.exec.chain.DB()
			height := e.head.Number.Uint64() + 1

			replacement := e.replacement()
			appendGeneration(t, e.store, e.exec, e.head, replacement)
			consumer := e.restart(t, e.store)

			block, _ := buildPartialReuseBlock(t, e.exec, types.Transactions{replacement})
			next := e.exec.transfer(t, 1)
			if tc.nextFirst {
				appendOK(t, e.store, sealEntry(encodeHeader(t, block.Header()), e.store.store.Head()))
				appendGeneration(t, e.store, e.exec, block.Header(), next)
				// Long enough for the consumer to reach the open and wait on its
				// parent, well inside that wait.
				time.Sleep(100 * time.Millisecond)
				if _, _, ok := consumer.Index().Lookup(next.Hash()); ok {
					t.Fatal("next open served before its parent landed")
				}
				if _, err := e.exec.chain.InsertChain(types.Blocks{block}, false); err != nil {
					t.Fatalf("import: %v", err)
				}
			} else {
				e.land(t, e.store, block)
				appendGeneration(t, e.store, e.exec, block.Header(), next)
			}

			waitFor(t, 10*time.Second, func() bool {
				_, _, ok := consumer.Index().Lookup(next.Hash())
				return ok
			})
			want := servedCommitment(e.exec, block.Header(), next)
			count, digest, ok, err := rawdb.ReadPreconfServed(db, height+1)
			if err != nil || !ok || count != 1 || digest != want {
				t.Fatalf("commitment at %d = (%d, %s, %v, %v), want (1, %s)", height+1, count, digest, ok, err, want)
			}
		})
	}
}
