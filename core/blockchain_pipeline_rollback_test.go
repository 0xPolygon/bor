package core

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// withRoot returns block with its header root replaced, keeping the body.
func withRoot(block *types.Block, root common.Hash) *types.Block {
	h := types.CopyHeader(block.Header())
	h.Root = root
	return types.NewBlockWithHeader(h).WithBody(*block.Body())
}

func TestPipelinedSideBlockFailureKeepsCanonicalChain(t *testing.T) {
	for _, scheme := range []string{rawdb.HashScheme, rawdb.PathScheme} {
		t.Run(scheme, func(t *testing.T) {
			genesis := &Genesis{
				Config:  params.AllEthashProtocolChanges,
				BaseFee: big.NewInt(params.InitialBaseFee),
			}
			engine := ethash.NewFaker()
			_, canonical, _ := GenerateChainWithGenesis(genesis, engine, 4, func(_ int, b *BlockGen) {
				b.SetCoinbase(common.Address{0x01})
			})
			_, side, _ := GenerateChainWithGenesis(genesis, engine, 3, func(_ int, b *BlockGen) {
				b.SetCoinbase(common.Address{0x02})
			})
			bad := withRoot(side[1], common.HexToHash("0x01"))
			childHeader := types.CopyHeader(side[2].Header())
			childHeader.ParentHash = bad.Hash()
			child := types.NewBlockWithHeader(childHeader).WithBody(*side[2].Body())

			chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, pipelinedConfig(scheme))
			require.NoError(t, err)
			defer chain.Stop()

			_, err = chain.InsertChain(canonical, false)
			require.NoError(t, err)
			head := chain.CurrentBlock().Hash()

			_, err = chain.InsertChain(types.Blocks{side[0]}, false)
			require.NoError(t, err)
			_, err = chain.InsertChain(types.Blocks{bad}, false)
			require.Error(t, err)
			_, err = chain.InsertChain(types.Blocks{child}, false)
			require.Error(t, err)

			require.Equal(t, head, chain.CurrentBlock().Hash())
			for _, b := range canonical {
				require.Equal(t, b.Hash(), rawdb.ReadCanonicalHash(chain.db, b.NumberU64()))
			}
		})
	}
}

func TestPipelinedRecoveryIgnoresNonCanonicalBlock(t *testing.T) {
	genesis := &Genesis{
		Config:  params.AllEthashProtocolChanges,
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	engine := ethash.NewFaker()
	_, canonical, _ := GenerateChainWithGenesis(genesis, engine, 3, func(_ int, b *BlockGen) {
		b.SetCoinbase(common.Address{0x01})
	})
	_, side, _ := GenerateChainWithGenesis(genesis, engine, 2, func(_ int, b *BlockGen) {
		b.SetCoinbase(common.Address{0x02})
	})
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, pipelinedConfig(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	_, err = chain.InsertChain(canonical, false)
	require.NoError(t, err)
	_, err = chain.InsertChain(side, false)
	require.NoError(t, err)
	head := chain.CurrentBlock().Hash()
	require.Equal(t, canonical[2].Hash(), head)

	chain.recoverFailedPipelinedImport(&pendingImportSRCState{block: side[1]})

	require.Equal(t, head, chain.CurrentBlock().Hash())
	for _, b := range canonical {
		require.Equal(t, b.Hash(), rawdb.ReadCanonicalHash(chain.db, b.NumberU64()))
	}
}
