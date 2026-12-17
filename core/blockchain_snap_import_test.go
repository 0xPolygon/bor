package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

func TestSnapImportRejectsSideChainPivot(t *testing.T) {
	engine := ethash.NewFaker()
	genesis := &Genesis{Config: params.TestChainConfig}
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, DefaultConfig())
	require.NoError(t, err)
	defer chain.Stop()

	_, canonical, _ := GenerateChainWithGenesis(genesis, engine, 3, nil)
	_, err = chain.InsertChain(canonical, false)
	require.NoError(t, err)
	canonicalHead := chain.CurrentBlock().Hash()

	side, _ := GenerateChain(genesis.Config, chain.Genesis(), engine, rawdb.NewMemoryDatabase(), 2, func(_ int, b *BlockGen) {
		b.SetCoinbase(common.Address{2})
	})
	// Point the pivot at a root the node already has, so only the canonical
	// check can stop the commit.
	pivotHeader := types.CopyHeader(side[1].Header())
	pivotHeader.Root = chain.Genesis().Root()
	pivot := types.NewBlockWithHeader(pivotHeader).WithBody(*side[1].Body())

	_, err = chain.InsertHeaderChain([]*types.Header{side[0].Header(), pivot.Header()})
	require.NoError(t, err)
	canonAtPivot := chain.GetCanonicalHash(pivot.NumberU64())
	require.NotEqual(t, pivot.Hash(), canonAtPivot)

	_, err = chain.InsertReceiptChain(types.Blocks{side[0], pivot}, []rlp.RawValue{rlp.EmptyList, rlp.EmptyList}, 0)
	require.NoError(t, err)
	require.True(t, chain.HasBlock(pivot.Hash(), pivot.NumberU64()))
	require.Equal(t, canonAtPivot, chain.GetCanonicalHash(pivot.NumberU64()))
	require.Equal(t, canonical[0].Hash(), chain.GetCanonicalHash(1))
	require.Equal(t, canonicalHead, chain.CurrentSnapBlock().Hash())

	err = chain.SnapSyncCommitHead(pivot.Hash())
	require.ErrorIs(t, err, errNonCanonicalBlock)
	require.Equal(t, canonicalHead, chain.CurrentBlock().Hash())
	require.Equal(t, canonicalHead, rawdb.ReadHeadBlockHash(chain.db))

	// A canonical pivot still commits.
	require.NoError(t, chain.SnapSyncCommitHead(canonical[1].Hash()))
	require.Equal(t, canonical[1].Hash(), chain.CurrentBlock().Hash())
}

func TestInsertLiveReceiptChainKeepsCanonicalMapping(t *testing.T) {
	testInsertLiveReceiptChainKeepsCanonicalMapping(t, rawdb.HashScheme)
	testInsertLiveReceiptChainKeepsCanonicalMapping(t, rawdb.PathScheme)
}

func testInsertLiveReceiptChainKeepsCanonicalMapping(t *testing.T, scheme string) {
	tmpChain, sideblocks, canonblocks, gspec, err := getLongAndShortChains(scheme)
	require.NoError(t, err)
	defer tmpChain.Stop()

	_, err = tmpChain.InsertChain(sideblocks, false)
	require.NoError(t, err)
	sideReceipts := make([]rlp.RawValue, len(sideblocks))
	for i, block := range sideblocks {
		sideReceipts[i] = tmpChain.GetReceiptsRLP(block.Hash())
	}
	_, err = tmpChain.InsertChain(canonblocks, false)
	require.NoError(t, err)
	canonReceipts := make([]rlp.RawValue, len(canonblocks))
	for i, block := range canonblocks {
		canonReceipts[i] = tmpChain.GetReceiptsRLP(block.Hash())
	}

	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), gspec, ethash.NewFaker(), DefaultConfig().WithStateScheme(scheme))
	require.NoError(t, err)
	defer chain.Stop()

	canonHeaders := make([]*types.Header, len(canonblocks))
	for i, block := range canonblocks {
		canonHeaders[i] = block.Header()
	}
	_, err = chain.InsertHeaderChain(canonHeaders)
	require.NoError(t, err)
	sideHeaders := make([]*types.Header, len(sideblocks))
	for i, block := range sideblocks {
		sideHeaders[i] = block.Header()
	}
	_, err = chain.InsertHeaderChain(sideHeaders)
	require.NoError(t, err)
	require.Equal(t, canonblocks[len(canonblocks)-1].Hash(), chain.CurrentHeader().Hash())

	_, err = chain.InsertReceiptChain(sideblocks, sideReceipts, 0)
	require.NoError(t, err)
	require.Zero(t, chain.CurrentSnapBlock().Number.Uint64())
	for _, block := range canonblocks {
		require.Equal(t, block.Hash(), chain.GetCanonicalHash(block.NumberU64()))
	}
	sideTip := sideblocks[len(sideblocks)-1]
	require.Equal(t, common.Hash{}, chain.GetCanonicalHash(sideTip.NumberU64()))
	// Side blocks stay available by hash in case fork choice later flips.
	require.True(t, chain.HasBlock(sideTip.Hash(), sideTip.NumberU64()))

	_, err = chain.InsertReceiptChain(canonblocks, canonReceipts, 0)
	require.NoError(t, err)
	require.Equal(t, canonblocks[len(canonblocks)-1].Hash(), chain.CurrentSnapBlock().Hash())
}
