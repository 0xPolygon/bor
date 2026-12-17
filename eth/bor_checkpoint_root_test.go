package eth

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor/heimdall/checkpoint"
)

func TestCheckpointMatch_ReturnsVerifiedEndHash(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	stack, ethBackend, head := startMinedBorNode(t, 20)
	defer stack.Close()

	start, end := head-10, head-5
	ethHandler := (*ethHandler)(ethBackend.handler)

	root, err := ethHandler.ethAPI.GetRootHash(ctx, start, end)
	require.NoError(t, err)

	cp := &checkpoint.Checkpoint{
		StartBlock: start,
		EndBlock:   end,
		RootHash:   common.HexToHash("0x" + root),
		BorChainID: "15001",
	}

	got, err := ethHandler.handleWhitelistCheckpoint(ctx, cp, ethBackend, newBorVerifier(), true)
	require.NoError(t, err)
	require.Equal(t, ethBackend.BlockChain().GetCanonicalHash(end), got)

	exists, num, hash := ethHandler.downloader.GetWhitelistedCheckpoint()
	require.True(t, exists)
	require.Equal(t, end, num)
	require.Equal(t, got, hash)
}
