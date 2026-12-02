package sequencer

import (
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
)

// streamPrefetchBacklog bounds the transactions queued for warm-up in one
// block. Warm-up is best effort, so anything beyond it is dropped.
const streamPrefetchBacklog = 1024

// streamPrefetch runs a block's streamed transactions on throwaway state as
// they are prepared, ahead of the session's serial execution, so the session
// reads state that is already in memory.
type streamPrefetch struct {
	run     func(txs <-chan *types.Transaction, kill *atomic.Bool)
	mu      sync.Mutex
	txs     chan *types.Transaction
	started bool
	closed  bool
	kill    atomic.Bool
}

func (c *Consumer) newStreamPrefetch(header *types.Header) *streamPrefetch {
	if c.streamPrefetcher == nil {
		return nil
	}
	return &streamPrefetch{
		txs: make(chan *types.Transaction, streamPrefetchBacklog),
		run: func(txs <-chan *types.Transaction, kill *atomic.Bool) {
			c.streamPrefetcher(header, txs, kill)
		},
	}
}

// push queues transactions for warm-up. The prefetch goroutine starts with the
// first one and ends when stop closes the queue.
func (p *streamPrefetch) push(transactions []preparedTransaction) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	for _, transaction := range transactions {
		if transaction.tx == nil || transaction.err != nil {
			continue
		}
		select {
		case p.txs <- transaction.tx:
		default:
			return
		}
		if !p.started {
			p.started = true
			go p.run(p.txs, &p.kill)
		}
	}
}

func (p *streamPrefetch) stop() {
	if p == nil {
		return
	}
	p.kill.Store(true)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		close(p.txs)
	}
}

func (c *Consumer) prefetchPrepared(blockNumber uint64, transactions []preparedTransaction) {
	if worker := c.activeWorker(blockNumber); worker != nil {
		worker.prefetch.push(transactions)
	}
}

// runStreamPrefetch warms state for txs on throwaway copies of the canonical
// head state. The block's own parent is usually a speculative seal that has
// not been imported yet, so its state is not in the database. The head is then
// a block behind, which is close enough to load the same storage.
func (c *Consumer) runStreamPrefetch(header *types.Header, txs <-chan *types.Transaction, kill *atomic.Bool) {
	throwaway, err := c.chain.StateAt(c.chain.CurrentBlock().Root)
	if err != nil {
		log.Debug("Skipping preconfirmation stream prefetch", "number", header.Number, "err", err)
		return
	}
	prefetcher := core.NewStatePrefetcher(c.chain.Config(), c.chain.HeaderChain())
	prefetcher.PrefetchStream(header, throwaway, vm.Config{}, false, kill, nil, txs, func(common.Hash, uint64) {
		preconfStreamPrefetched.Mark(1)
	})
}
