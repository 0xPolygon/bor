package miner

import "math/big"

// snapshotExtendsHead is called with snapshotMu held. A snapshot can outlive
// its parent while the worker waits for the next build or has stopped.
func (w *worker) snapshotExtendsHead() bool {
	if w.snapshotBlock == nil {
		return false
	}
	head := w.chain.CurrentBlock()
	return head != nil && w.snapshotBlock.ParentHash() == head.Hash() &&
		new(big.Int).Sub(w.snapshotBlock.Number(), big.NewInt(1)).Cmp(head.Number) == 0
}
