package core

import "sync/atomic"

// ShadowImportSerialOnly is a lab-only switch (live-shadow A/B): when set,
// ProcessBlock does not launch the parallel (BlockSTM V2) processor and the
// serial processor alone executes the block. It has no effect when the
// serial processor is missing or the parallel processor is enforced, so a
// block always has at least one processor.
var ShadowImportSerialOnly atomic.Bool

func shadowSerialOnly(bc *BlockChain) bool {
	return ShadowImportSerialOnly.Load() && bc.processor != nil && !bc.enforceParallelProcessor
}
