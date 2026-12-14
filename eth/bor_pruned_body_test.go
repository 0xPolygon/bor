package eth

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

// Milestone votes and verification only need the end block's hash, so they keep
// working when its body is gone, as it is below the history cutoff.
func TestMilestoneChecksWithoutBody(t *testing.T) {
	t.Parallel()

	stack, ethBackend, head := startMinedBorNode(t, tipConfirmationOffset+8)
	defer stack.Close()

	end := head - tipConfirmationOffset
	header := ethBackend.BlockChain().GetHeaderByNumber(end)
	require.NotNil(t, header)
	rawdb.DeleteBody(ethBackend.ChainDb(), header.Hash(), end)
	// A rewind to the current head drops the cached blocks and bodies.
	require.NoError(t, ethBackend.BlockChain().SetHead(head))
	require.Nil(t, ethBackend.BlockChain().GetBlockByNumber(end))

	ctx := context.Background()
	handler := (*ethHandler)(ethBackend.handler)

	hash, err := borVerify(ctx, ethBackend, handler, end-4, end, header.Hash().Hex()[2:], false)
	require.NoError(t, err)
	require.Equal(t, header.Hash().Hex(), hash)

	voted, err := ethBackend.APIBackend.GetVoteOnHash(ctx, end-4, end, header.Hash().String(), "milestone-1")
	require.NoError(t, err)
	require.True(t, voted)
}

// Snap sync writes canonical headers ahead of the imported blocks, which aren't
// voted on until they are imported.
func TestMilestoneVoteHeadersAheadOfBlocks(t *testing.T) {
	t.Parallel()

	stack, ethBackend, head := startMinedBorNode(t, 8)
	defer stack.Close()

	db := ethBackend.ChainDb()
	parent := ethBackend.BlockChain().GetHeaderByNumber(head)
	require.NotNil(t, parent)
	for number := head + 1; number <= head+tipConfirmationOffset+8; number++ {
		header := types.CopyHeader(parent)
		header.Number = new(big.Int).SetUint64(number)
		header.ParentHash = parent.Hash()
		rawdb.WriteHeader(db, header)
		rawdb.WriteCanonicalHash(db, header.Hash(), number)
		parent = header
	}
	end := head + 4
	endHeader := ethBackend.BlockChain().GetHeaderByNumber(end)
	require.NotNil(t, endHeader)

	voted, err := ethBackend.APIBackend.GetVoteOnHash(context.Background(), end-4, end, endHeader.Hash().String(), "milestone-1")
	require.ErrorIs(t, err, errTipConfirmationBlock)
	require.False(t, voted)
}

// The finalized tag resolves from the whitelisted milestone or checkpoint by
// header, so it keeps working when their body is below the history cutoff.
func TestFinalizedTagWithoutBody(t *testing.T) {
	t.Parallel()

	stack, ethBackend, head := startMinedBorNode(t, 8)
	defer stack.Close()

	end := head - 2
	header := ethBackend.BlockChain().GetHeaderByNumber(end)
	require.NotNil(t, header)
	ethBackend.handler.downloader.ProcessMilestone(end, header.Hash())

	ctx := context.Background()
	block, err := ethBackend.APIBackend.BlockByNumber(ctx, rpc.FinalizedBlockNumber)
	require.NoError(t, err)
	require.Equal(t, header.Hash(), block.Hash())

	rawdb.DeleteBody(ethBackend.ChainDb(), header.Hash(), end)
	require.NoError(t, ethBackend.BlockChain().SetHead(head))
	require.Nil(t, ethBackend.BlockChain().GetBlockByNumber(end))

	finalized, err := ethBackend.APIBackend.HeaderByNumber(ctx, rpc.FinalizedBlockNumber)
	require.NoError(t, err)
	require.Equal(t, header.Hash(), finalized.Hash())

	block, err = ethBackend.APIBackend.BlockByNumber(ctx, rpc.FinalizedBlockNumber)
	require.NoError(t, err)
	require.Nil(t, block)

	ethBackend.handler.downloader.PurgeWhitelistedMilestone()
	ethBackend.handler.downloader.ProcessCheckpoint(end, header.Hash())
	number, err := ethBackend.APIBackend.GetFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, end, number)
}
