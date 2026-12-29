package eth

import (
	"testing"

	"github.com/ethereum/go-ethereum/eth/sequencer"
	"github.com/ethereum/go-ethereum/miner"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

func TestProducerPendingFallback(t *testing.T) {
	b := initBackend(false)
	defer b.eth.blockchain.Stop()
	defer b.eth.txPool.Close()
	require.Nil(t, b.PendingBlock())
	// Exercise the fallback directly while the ordinary worker has no snapshot.
	b.eth.miner = new(miner.Miner)
	child, _, state, err := b.headPendingView()
	require.NoError(t, err)
	require.NotNil(t, state)
	require.NotNil(t, child)
	require.Equal(t, b.eth.blockchain.CurrentBlock().Hash(), child.ParentHash())
	b.eth.miner = nil
	b.eth.seqPublisher = new(sequencer.Publisher)
	checkPendingHead(t, b)
}

func checkPendingHead(t *testing.T, b *EthAPIBackend) {
	t.Helper()
	head := b.eth.blockchain.CurrentBlock()
	block, receipts, db, err := b.PendingSnapshot(t.Context())
	require.NoError(t, err)
	require.NotNil(t, block)
	require.NotNil(t, db)
	require.Empty(t, receipts)
	require.Equal(t, head.Hash(), block.ParentHash())
	require.Equal(t, head.Number.Uint64()+1, block.NumberU64())
	require.Equal(t, head.Root, block.Root())
	require.Equal(t, block.Hash(), b.PendingBlock().Hash())
	view, receipts := b.PendingBlockAndReceipts()
	require.Equal(t, block.Hash(), view.Hash())
	require.Empty(t, receipts)
	b.eth.APIBackend = b
	debug := &DebugAPI{eth: b.eth}
	_, err = debug.DumpBlock(rpc.PendingBlockNumber)
	require.NoError(t, err)
	_, err = debug.AccountRange(rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber), nil, 1, false, false, false)
	require.NoError(t, err)
}

func TestDebugPendingUnavailable(t *testing.T) {
	b := initBackend(false)
	defer b.eth.blockchain.Stop()
	defer b.eth.txPool.Close()
	b.eth.APIBackend = b
	debug := &DebugAPI{eth: b.eth}
	_, err := debug.DumpBlock(rpc.PendingBlockNumber)
	require.ErrorContains(t, err, "pending state is not available")
	_, err = debug.AccountRange(rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber), nil, 1, false, false, false)
	require.ErrorContains(t, err, "pending state is not available")
}
