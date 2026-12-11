package eth

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/rawdb"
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
