package miner

import (
	"sync"
	"sync/atomic"
	"time"
)

// Per-tx cold budget (miner.heavywarm.txbudget).
//
// Under continuous building, a transaction that is not warm yet (no finished
// warm, not prefetched in this build) runs with its own EVM interrupt flag.
// The flag fires when the tx has run for longer than the budget, or when the
// block deadline fires (so the block deadline keeps working for that tx). On
// a budget interrupt the builder reverts the tx, queues it for a warm and
// moves on to the next transaction instead of spending the fill window on
// cold reads. The EVM still checks a single flag per opcode.

const (
	txBudgetMinTick = 100 * time.Microsecond
	txBudgetMaxTick = 5 * time.Millisecond
)

// txBudgetTimer owns the interrupt flag of one budgeted transaction.
type txBudgetTimer struct {
	flag atomic.Bool
	quit chan struct{}
	done chan struct{}
	once sync.Once
}

// startTxBudget returns a timer whose flag fires once limit has passed or the
// block flag is set, whichever comes first. The caller must call Stop.
func startTxBudget(limit time.Duration, block *atomic.Bool) *txBudgetTimer {
	t := &txBudgetTimer{quit: make(chan struct{}), done: make(chan struct{})}

	tick := min(max(limit/10, txBudgetMinTick), txBudgetMaxTick)
	deadline := time.Now().Add(limit)

	go func() {
		defer close(t.done)

		ticker := time.NewTicker(tick)
		defer ticker.Stop()

		for {
			select {
			case <-t.quit:
				return
			case now := <-ticker.C:
				if (block != nil && block.Load()) || !now.Before(deadline) {
					t.flag.Store(true)
					return
				}
			}
		}
	}()

	return t
}

// Flag is the interrupt flag to hand to the EVM for this transaction.
func (t *txBudgetTimer) Flag() *atomic.Bool { return &t.flag }

// Stop ends the timer and waits for its goroutine. Safe to call twice.
func (t *txBudgetTimer) Stop() {
	t.once.Do(func() { close(t.quit) })
	<-t.done
}
