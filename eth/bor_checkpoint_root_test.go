package eth

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/bor/heimdall/checkpoint"
	"github.com/ethereum/go-ethereum/consensus/ethash"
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

	// A matching milestone returns the end hash it was checked against.
	endHash := ethBackend.BlockChain().GetCanonicalHash(end)
	gotMilestone, err := borVerify(ctx, ethBackend, ethHandler, start, end, endHash.Hex()[2:], false)
	require.NoError(t, err)
	require.Equal(t, endHash.Hex(), gotMilestone)

	// A range the root can't be computed for fails and leaves the whitelist alone.
	bad := &checkpoint.Checkpoint{StartBlock: end, EndBlock: start, RootHash: cp.RootHash, BorChainID: "15001"}
	_, err = ethHandler.handleWhitelistCheckpoint(ctx, bad, ethBackend, newBorVerifier(), true)
	require.ErrorIs(t, err, errRootHash)

	exists, num, hash = ethHandler.downloader.GetWhitelistedCheckpoint()
	require.True(t, exists)
	require.Equal(t, end, num)
	require.Equal(t, got, hash)
}

func TestGetRootHashAt_NonBorEngine(t *testing.T) {
	t.Parallel()

	b := initBackend(false)
	b.eth.engine = beacon.New(ethash.NewFaker())

	root, end, err := b.GetRootHashAt(0, 0)
	require.ErrorIs(t, err, errBorEngineNotAvailable)
	require.Empty(t, root)
	require.Equal(t, common.Hash{}, end)

	root, err = b.GetRootHash(context.Background(), 0, 0)
	require.ErrorIs(t, err, errBorEngineNotAvailable)
	require.Empty(t, root)
}
