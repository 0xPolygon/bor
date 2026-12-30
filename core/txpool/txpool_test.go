package txpool

import (
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
)

type speculativeTestSubPool struct {
	SubPool
	head  *types.Header
	state *state.StateDB
}

func (p *speculativeTestSubPool) SetSpeculativeState(head *types.Header, statedb *state.StateDB) {
	p.head = head
	p.state = statedb
}

type plainTestSubPool struct {
	SubPool
}

type rebroadcastTestSubPool struct {
	SubPool
	txs      []*types.Transaction
	callback func([]common.Hash)
}

func (p *rebroadcastTestSubPool) RebroadcastAcknowledgement(txs []*types.Transaction) func([]common.Hash) {
	p.txs = txs
	return p.callback
}

func TestRebroadcastAcknowledgementWithoutCallbacks(t *testing.T) {
	var absent *TxPool
	if callback := absent.RebroadcastAcknowledgement(nil); callback != nil {
		t.Fatal("nil pool returned an acknowledgement callback")
	}
	for _, tc := range []struct {
		name  string
		pools []SubPool
	}{
		{"empty", nil},
		{"unsupported", []SubPool{new(plainTestSubPool)}},
		{"nil callback", []SubPool{new(rebroadcastTestSubPool)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := &TxPool{subpools: tc.pools}
			callback := pool.RebroadcastAcknowledgement(nil)
			if callback == nil {
				t.Fatal("initialized pool did not return a no-op callback")
			}
			callback([]common.Hash{{1}})
		})
	}
}

func TestRebroadcastAcknowledgementForwardsToSubpools(t *testing.T) {
	txs := []*types.Transaction{
		types.NewTx(&types.LegacyTx{Nonce: 1}),
		types.NewTx(&types.LegacyTx{Nonce: 2}),
	}
	var received [2][][]common.Hash
	subpools := []*rebroadcastTestSubPool{{}, {}}
	for i, subpool := range subpools {
		subpool.callback = func(hashes []common.Hash) {
			received[i] = append(received[i], slices.Clone(hashes))
		}
	}
	pool := &TxPool{subpools: []SubPool{subpools[0], new(plainTestSubPool), new(rebroadcastTestSubPool), subpools[1]}}
	callback := pool.RebroadcastAcknowledgement(txs)
	for i, subpool := range subpools {
		if !slices.Equal(subpool.txs, txs) || len(received[i]) != 0 {
			t.Fatal("creating acknowledgement did not preserve the batch or acknowledged prematurely")
		}
	}
	if callback == nil {
		t.Fatal("missing acknowledgement callback")
	}
	for _, tx := range txs {
		callback([]common.Hash{tx.Hash()})
	}
	for i, batches := range received {
		if len(batches) != len(txs) {
			t.Fatalf("subpool %d received %d acknowledgements, want %d", i, len(batches), len(txs))
		}
		for j, hashes := range batches {
			if !slices.Equal(hashes, []common.Hash{txs[j].Hash()}) {
				t.Fatalf("subpool %d received wrong acknowledged hashes: %v", i, hashes)
			}
		}
	}
}

type legacyRebroadcastSubPool struct {
	SubPool
	feed event.Feed
}

func (p *legacyRebroadcastSubPool) SubscribeRebroadcastTransactions(ch chan<- core.StuckTxsEvent) event.Subscription {
	return p.feed.Subscribe(ch)
}

type acknowledgedRebroadcastSubPool struct {
	legacyRebroadcastSubPool
	acknowledged event.Feed
}

func (p *acknowledgedRebroadcastSubPool) SubscribeRebroadcastTransactionsWithAcknowledgement(ch chan<- core.StuckTxsEvent) event.Subscription {
	return p.acknowledged.Subscribe(ch)
}

func TestRebroadcastSubscriptionContract(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		legacy, modern := new(legacyRebroadcastSubPool), new(acknowledgedRebroadcastSubPool)
		pool := &TxPool{subpools: []SubPool{legacy, modern}}
		ch := make(chan core.StuckTxsEvent, 2)
		subscribe := pool.SubscribeRebroadcastTransactions
		feed := &modern.feed
		if explicit {
			subscribe = pool.SubscribeRebroadcastTransactionsWithAcknowledgement
			feed = &modern.acknowledged
		}
		sub := subscribe(ch)
		t.Cleanup(sub.Unsubscribe)
		if legacy.feed.Send(core.StuckTxsEvent{}) != 1 || feed.Send(core.StuckTxsEvent{}) != 1 || len(ch) != 2 {
			t.Fatal("rebroadcast subscription did not preserve the requested accounting contract")
		}
		sub.Unsubscribe()
		if legacy.feed.Send(core.StuckTxsEvent{}) != 0 || feed.Send(core.StuckTxsEvent{}) != 0 {
			t.Fatal("rebroadcast subscription did not release subpool subscriptions")
		}
	}
}

// TestSubscribeRebroadcastTransactionsNilPool tests that calling
// SubscribeRebroadcastTransactions on a nil TxPool returns a valid no-op
// subscription.
func TestSubscribeRebroadcastTransactionsNilPool(t *testing.T) {
	var pool *TxPool // nil pool

	ch := make(chan core.StuckTxsEvent, 1)
	sub := pool.SubscribeRebroadcastTransactions(ch)

	// Verify the subscription is valid even for nil pool
	if sub == nil {
		t.Fatal("expected non-nil subscription")
	}

	// Unsubscribe should work without issues
	sub.Unsubscribe()

	// Channel should be empty (no events should be sent)
	select {
	case event := <-ch:
		t.Fatalf("unexpected event: %v", event)
	default:
		// Expected - no events
	}
}

func TestSetSpeculativeState(t *testing.T) {
	setter := new(speculativeTestSubPool)
	plain := new(plainTestSubPool)
	pool := &TxPool{subpools: []SubPool{setter, plain}}
	header := &types.Header{Number: big.NewInt(42)}
	statedb := new(state.StateDB)

	pool.SetSpeculativeState(header, statedb)

	pool.stateLock.Lock()
	aggregatedState := pool.state
	pool.stateLock.Unlock()
	if aggregatedState != statedb {
		t.Fatal("aggregator did not retain speculative state")
	}
	if setter.head != header || setter.state != statedb {
		t.Fatal("speculative state was not forwarded to supporting subpool")
	}
}

// blockingTestReader holds every account read until the test releases it. The
// nonce of an account is the first byte of its address.
type blockingTestReader struct {
	state.Reader
	started chan struct{}
	release chan struct{}
}

func (r *blockingTestReader) Account(addr common.Address) (*types.StateAccount, error) {
	r.started <- struct{}{}
	<-r.release

	account := types.NewEmptyStateAccount()
	account.Nonce = uint64(addr[0])
	return account, nil
}

// TestNonceSerializesStateReads checks that concurrent Nonce calls take turns on
// the pool's state. A StateDB caches the accounts it loads, so two reads at the
// same time would write the same maps.
func TestNonceSerializesStateReads(t *testing.T) {
	reader := &blockingTestReader{started: make(chan struct{}), release: make(chan struct{})}
	statedb, err := state.NewWithReader(types.EmptyRootHash, state.NewDatabaseForTesting(), reader)
	if err != nil {
		t.Fatal(err)
	}
	pool := &TxPool{state: statedb}
	nonce := func(addr common.Address) <-chan uint64 {
		result := make(chan uint64, 1)
		go func() { result <- pool.Nonce(addr) }()
		return result
	}

	first := nonce(common.Address{1})
	<-reader.started
	second := nonce(common.Address{2})
	select {
	case <-reader.started:
		t.Fatal("second state read started before the first one finished")
	case <-time.After(100 * time.Millisecond):
		// A slow machine can hide an overlap here, but not make the test fail.
	}

	reader.release <- struct{}{}
	if got := <-first; got != 1 {
		t.Fatalf("nonce of the first account = %d, want 1", got)
	}
	select {
	case <-reader.started:
	case <-time.After(10 * time.Second):
		t.Fatal("second state read did not start after the first one finished")
	}
	reader.release <- struct{}{}
	if got := <-second; got != 2 {
		t.Fatalf("nonce of the second account = %d, want 2", got)
	}
}

type attemptTestSubPool struct {
	SubPool
	txs      []*types.Transaction
	callback func([]common.Hash)
}

func (p *attemptTestSubPool) RebroadcastAttempt(txs []*types.Transaction) func([]common.Hash) {
	p.txs = txs
	return p.callback
}

func TestRebroadcastAttemptWithoutCallbacks(t *testing.T) {
	var absent *TxPool
	if callback := absent.RebroadcastAttempt(nil); callback != nil {
		t.Fatal("nil pool returned an acknowledgement callback")
	}
	for _, tc := range []struct {
		name  string
		pools []SubPool
	}{
		{"empty", nil},
		{"unsupported", []SubPool{new(plainTestSubPool)}},
		{"nil callback", []SubPool{new(attemptTestSubPool)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := &TxPool{subpools: tc.pools}
			callback := pool.RebroadcastAttempt(nil)
			if callback == nil {
				t.Fatal("initialized pool did not return a no-op callback")
			}
			callback([]common.Hash{{1}})
		})
	}
}

func TestRebroadcastAttemptForwardsToSubpools(t *testing.T) {
	txs := []*types.Transaction{
		types.NewTx(&types.LegacyTx{Nonce: 1}),
		types.NewTx(&types.LegacyTx{Nonce: 2}),
	}
	var received [2][][]common.Hash
	subpools := []*attemptTestSubPool{{}, {}}
	for i, subpool := range subpools {
		subpool.callback = func(hashes []common.Hash) {
			received[i] = append(received[i], slices.Clone(hashes))
		}
	}
	pool := &TxPool{subpools: []SubPool{subpools[0], new(plainTestSubPool), new(attemptTestSubPool), subpools[1]}}
	callback := pool.RebroadcastAttempt(txs)
	for i, subpool := range subpools {
		if !slices.Equal(subpool.txs, txs) || len(received[i]) != 0 {
			t.Fatal("creating acknowledgement did not preserve the batch or acknowledged prematurely")
		}
	}
	if callback == nil {
		t.Fatal("missing acknowledgement callback")
	}
	for _, tx := range txs {
		callback([]common.Hash{tx.Hash()})
	}
	for i, batches := range received {
		if len(batches) != len(txs) {
			t.Fatalf("subpool %d received %d acknowledgements, want %d", i, len(batches), len(txs))
		}
		for j, hashes := range batches {
			if !slices.Equal(hashes, []common.Hash{txs[j].Hash()}) {
				t.Fatalf("subpool %d received wrong acknowledged hashes: %v", i, hashes)
			}
		}
	}
}
