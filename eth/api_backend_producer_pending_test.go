package eth

import (
	"testing"

	"github.com/ethereum/go-ethereum/eth/sequencer"
	"github.com/stretchr/testify/require"
)

func TestProducerPendingFallback(t *testing.T) {
	b := initBackend(false)
	defer b.eth.blockchain.Stop()
	defer b.eth.txPool.Close()
	require.Nil(t, b.PendingBlock())
	b.eth.seqPublisher = new(sequencer.Publisher)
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
}
