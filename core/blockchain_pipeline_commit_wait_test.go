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
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

func transferChain(t *testing.T, n int) (*Genesis, []*types.Block) {
	t.Helper()
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	sender := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &Genesis{
		Config:  params.AllEthashProtocolChanges,
		Alloc:   types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	_, blocks, _ := GenerateChainWithGenesis(genesis, ethash.NewFaker(), n, func(_ int, gen *BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xaa}, big.NewInt(1), params.TxGas, gen.header.BaseFee, nil),
			types.LatestSigner(genesis.Config), key)
		require.NoError(t, err)
		gen.AddTx(tx)
	})
	return genesis, blocks
}

func TestPipelinedCommitWaitReportsFailedCheck(t *testing.T) {
	genesis, blocks := transferChain(t, 1)
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), pipelinedConfig(rawdb.PathScheme))
	require.NoError(t, err)
	defer chain.Stop()

	// The header claims the committed parent root, so a trie open at it
	// succeeds even though the block's own writes aren't in it.
	h := types.CopyHeader(blocks[0].Header())
	h.Root = chain.CurrentBlock().Root
	bad := types.NewBlockWithHeader(h).WithBody(*blocks[0].Body())
	_, err = chain.InsertChain(types.Blocks{bad}, false)
	require.NoError(t, err)
	require.Equal(t, bad.Hash(), chain.CurrentBlock().Hash())

	require.Error(t, chain.WaitForPipelinedStateCommit(context.Background(), bad.Root()))
	_, err = chain.SealingStateAt(bad.Root())
	require.Error(t, err)
	_, _, _, _, err = chain.SealingStateAtWithReaders(bad.Root())
	require.Error(t, err)
}

func TestPipelinedCommitWaitTimesOut(t *testing.T) {
	genesis, blocks := transferChain(t, 1)
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), pipelinedConfig(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	gate := make(chan struct{})
	chain.srcHoldForTesting = func(uint64) { <-gate }
	_, err = chain.InsertChain(blocks, false)
	require.NoError(t, err)

	start := time.Now()
	err = chain.WaitForPipelinedStateCommit(context.Background(), blocks[0].Root())
	require.ErrorIs(t, err, errPipelinedStateCommitTimeout)
	require.GreaterOrEqual(t, time.Since(start), pipelinedStateCommitWaitCap)

	close(gate)
	require.NoError(t, chain.WaitForPipelinedStateCommit(context.Background(), blocks[0].Root()))
}
