package eth

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
)

// IsTxPrivate reports whether hash is marked private in the relay's store.
func (b *EthAPIBackend) IsTxPrivate(hash common.Hash) bool {
	if b.relay == nil {
		return false
	}
	getter := b.relay.GetPrivateTxGetter()
	return getter != nil && getter.IsTxPrivate(hash)
}

// publicTransactions returns txs without the ones marked private.
func (b *EthAPIBackend) publicTransactions(txs []*types.Transaction) []*types.Transaction {
	visible := make([]*types.Transaction, 0, len(txs))
	for _, tx := range txs {
		if !b.IsTxPrivate(tx.Hash()) {
			visible = append(visible, tx)
		}
	}
	return visible
}

// filterPoolContent removes private transactions from content in place.
func (b *EthAPIBackend) filterPoolContent(content map[common.Address][]*types.Transaction) {
	for addr, txs := range content {
		visible := b.publicTransactions(txs)
		if len(visible) == 0 {
			delete(content, addr)
		} else {
			content[addr] = visible
		}
	}
}

// joinUntilClosed is like event.JoinSubscriptions, but also ends when a child
// closes without an error, as the pool subscription does when the txpool
// shuts down. Consumers waiting on Err then stop as they did before the join.
func joinUntilClosed(pool, reannouncements event.Subscription) event.Subscription {
	return event.NewSubscription(func(unsubbed <-chan struct{}) error {
		defer pool.Unsubscribe()
		defer reannouncements.Unsubscribe()
		select {
		case err := <-pool.Err():
			return err
		case err := <-reannouncements.Err():
			return err
		case <-unsubbed:
			return nil
		}
	})
}

// ReannounceTx broadcasts tx to peers, if transaction propagation is enabled,
// and delivers it to pending-transaction subscribers.
func (b *EthAPIBackend) ReannounceTx(tx *types.Transaction) {
	txs := types.Transactions{tx}
	if h := b.eth.handler; h != nil && !h.disableTxPropagation {
		h.BroadcastTransactions(txs)
	}
	b.reannounceFeed.Send(core.NewTxsEvent{Txs: txs})
}

// MarkPrivateTx reports whether this submission refreshed an existing marker.
func (b *EthAPIBackend) MarkPrivateTx(hash common.Hash) bool {
	return b.relay.MarkPrivateTx(hash)
}

// IsTxTracked reports whether the local tracker may resubmit the transaction.
func (b *EthAPIBackend) IsTxTracked(hash common.Hash) bool {
	return b.eth.localTxTracker != nil && b.eth.localTxTracker.Has(hash)
}
