package eth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor/heimdall/checkpoint"
)

func TestCheckpointRootAt(t *testing.T) {
	t.Parallel()

	const end = uint64(12)

	hashA := common.HexToHash("0xaa")
	hashB := common.HexToHash("0xbb")
	errCompute := errors.New("compute failed")

	tests := []struct {
		name        string
		before      common.Hash
		after       common.Hash
		rootErr     error
		wantErr     error
		wantCompute bool
	}{
		{name: "stable end block", before: hashA, after: hashA, wantCompute: true},
		{name: "missing end block", before: common.Hash{}, after: hashA, wantErr: errEndBlock},
		{name: "root computation fails", before: hashA, after: hashA, rootErr: errCompute, wantErr: errRootHash, wantCompute: true},
		{name: "end block changes during computation", before: hashA, after: hashB, wantErr: errRootHash, wantCompute: true},
		{name: "end block removed during computation", before: hashA, after: common.Hash{}, wantErr: errRootHash, wantCompute: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			current := tt.before
			var gotNumbers []uint64
			canonicalHash := func(n uint64) common.Hash {
				gotNumbers = append(gotNumbers, n)
				return current
			}

			computed := false
			computeRoot := func() (string, error) {
				computed = true
				current = tt.after
				return "root", tt.rootErr
			}

			root, endHash, err := checkpointRootAt(canonicalHash, end, computeRoot)
			require.Equal(t, tt.wantCompute, computed)

			for _, n := range gotNumbers {
				require.Equal(t, end, n)
			}

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.Empty(t, root)
				require.Equal(t, common.Hash{}, endHash)
				return
			}

			require.NoError(t, err)
			require.Equal(t, "root", root)
			require.Equal(t, hashA, endHash)
		})
	}
}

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
