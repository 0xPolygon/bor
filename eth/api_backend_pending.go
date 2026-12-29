package eth

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/sequencer"
)

func (b *EthAPIBackend) sequencerPendingBlock() *types.Block {
	if b.eth.seqConsumer == nil {
		return nil
	}
	return b.eth.seqConsumer.PendingBlock()
}

func (b *EthAPIBackend) sequencerPendingBlockAndReceipts() (*types.Block, types.Receipts) {
	if b.eth.seqConsumer == nil {
		return nil, nil
	}
	return b.eth.seqConsumer.PendingBlockAndReceipts()
}

func (b *EthAPIBackend) PendingBlock() *types.Block {
	if block := b.sequencerPendingBlock(); block != nil {
		return block
	}
	if b.eth.miner != nil {
		if block := b.eth.miner.PendingBlock(); block != nil {
			return block
		}
	}
	// Keep the "pending" block accessors consistent with the pending state
	// below during the import->next-open gap.
	block, _ := b.headPendingBlock()
	return block
}

func (b *EthAPIBackend) PendingBlockAndReceipts() (*types.Block, types.Receipts) {
	if block, receipts := b.sequencerPendingBlockAndReceipts(); block != nil {
		return block, receipts
	}
	if b.eth.miner != nil {
		if block, receipts, _ := b.eth.miner.Pending(); block != nil {
			return block, receipts
		}
	}
	return b.headPendingBlock()
}

// Nodes can briefly lack a fresh miner snapshot after importing a head.
// Use the same empty child as consumers, provided the head is still current.
func (b *EthAPIBackend) headPendingView() (*types.Block, types.Receipts, *state.StateDB, error) {
	if b.eth.seqConsumer != nil {
		return b.eth.seqConsumer.HeadPendingView()
	}
	chain := b.eth.blockchain
	if chain == nil || (b.eth.miner == nil && b.eth.seqPublisher == nil) {
		return nil, nil, nil, nil
	}
	head := chain.CurrentBlock()
	block, receipts, db, err := sequencer.EmptyPendingView(chain, head)
	if chain.CurrentBlock() != head {
		return nil, nil, nil, nil
	}
	return block, receipts, db, err
}

// headPendingBlock is the block half of the head fallback, shared by the
// pending block accessors.
func (b *EthAPIBackend) headPendingBlock() (*types.Block, types.Receipts) {
	block, receipts, statedb, err := b.headPendingView()
	if err != nil || block == nil || statedb == nil {
		return nil, nil
	}
	return block, receipts
}

func (b *EthAPIBackend) PendingLogRange() (*types.Header, []*types.Block, []types.Receipts) {
	if b.eth.seqConsumer != nil {
		if anchor, blocks, receipts := b.eth.seqConsumer.PendingLogRange(); anchor != nil && len(blocks) != 0 {
			return anchor, blocks, receipts
		}
	}
	anchor := b.eth.blockchain.CurrentBlock()
	if anchor == nil {
		return nil, nil, nil
	}
	// Reuse the block accessor's head fallback for the import->next-open gap.
	block, receipts := b.PendingBlockAndReceipts()
	if block == nil || block.NumberU64() != anchor.Number.Uint64()+1 || block.ParentHash() != anchor.Hash() {
		return nil, nil, nil
	}
	return types.CopyHeader(anchor), []*types.Block{block}, []types.Receipts{receipts}
}

func (b *EthAPIBackend) PendingSnapshot(ctx context.Context) (*types.Block, types.Receipts, *state.StateDB, error) {
	if b.eth.seqConsumer != nil {
		block, receipts, statedb, err := b.eth.seqConsumer.PendingSnapshot(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		if block != nil && statedb != nil {
			return block, receipts, statedb, nil
		}
	}
	return b.pendingFallback(ctx)
}

func (b *EthAPIBackend) pendingFallback(ctx context.Context) (*types.Block, types.Receipts, *state.StateDB, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if b.eth.miner != nil {
		block, receipts, statedb := b.eth.miner.Pending()
		if block != nil && statedb != nil {
			return block, receipts, statedb, nil
		}
	}
	block, receipts, statedb, err := b.headPendingView()
	if err == nil && block != nil && statedb != nil {
		return block, receipts, statedb, nil
	}
	return nil, nil, nil, errors.New("pending state is not available")
}

func (b *EthAPIBackend) PendingParentState(ctx context.Context, block *types.Block) (*state.StateDB, error) {
	if b.eth.seqConsumer == nil {
		return nil, nil
	}
	return b.eth.seqConsumer.PendingParentState(ctx, block)
}

func (b *EthAPIBackend) pendingStateAndHeader(ctx context.Context) (*state.StateDB, *types.Header, error) {
	if b.eth.seqConsumer != nil {
		block, statedb, err := b.eth.seqConsumer.PendingState(ctx)
		if err != nil {
			return nil, nil, err
		}
		if block != nil && statedb != nil {
			return statedb, block.Header(), nil
		}
	}
	block, _, statedb, err := b.pendingFallback(ctx)
	if err != nil {
		return nil, nil, err
	}
	return statedb, block.Header(), nil
}
