package filters

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
)

// TestUnsubscribeNewDepositsWithUnreadEvents checks that a deposits subscriber
// that stopped reading can unsubscribe while the event loop waits on its full
// channel, and that the event loop then keeps consuming the state-sync feed.
func TestUnsubscribeNewDepositsWithUnreadEvents(t *testing.T) {
	t.Parallel()

	backend, sys := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
	deposits := make(chan *types.StateSyncData, 10) // as in FilterAPI.NewDeposits
	sub := NewEventSystem(sys).SubscribeNewDeposits(deposits)

	// Fill deposits, the event loop's input channel and the event in between,
	// so the event loop is blocked sending to deposits once these are sent.
	sendStateSyncs(t, backend, cap(deposits)+1+stateEvChanSize)

	unsubscribed := make(chan struct{})
	go func() {
		sub.Unsubscribe()
		close(unsubscribed)
	}()
	select {
	case <-unsubscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("Unsubscribe blocked on the unread deposits")
	}

	sendStateSyncs(t, backend, stateEvChanSize+1)
}

// sendStateSyncs sends n events on the backend's state-sync feed and fails the
// test if the feed stops accepting them.
func sendStateSyncs(t *testing.T, backend *testBackend, n int) {
	t.Helper()

	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for i := range n {
			backend.stateSyncFeed.Send(core.StateSyncEvent{Data: &types.StateSyncData{ID: uint64(i)}})
		}
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatalf("state-sync feed blocked after accepting fewer than %d events", n)
	}
}
