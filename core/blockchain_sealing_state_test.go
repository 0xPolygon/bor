package core

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestSealingStateAtContextCancelsPendingCommitWait(t *testing.T) {
	_, _, chain, err := newCanonical(ethash.NewFaker(), 0, true, rawdb.HashScheme)
	require.NoError(t, err)
	t.Cleanup(chain.Stop)

	block := types.NewBlockWithHeader(&types.Header{
		Number: big.NewInt(1),
		Root:   common.HexToHash("0x07"),
	})
	chain.pendingImportSRCMu.Lock()
	chain.pendingImportSRC = &pendingImportSRCState{
		block:       block,
		blockStart:  time.Now(),
		collectedCh: make(chan struct{}),
	}
	chain.pendingImportSRCMu.Unlock()
	t.Cleanup(func() {
		chain.pendingImportSRCMu.Lock()
		chain.pendingImportSRC = nil
		chain.pendingImportSRCMu.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err = chain.SealingStateAtContext(ctx, block.Root())
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), pipelinedStateCommitWaitCap)
}
