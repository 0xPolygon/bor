package core

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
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

func TestPipelinedRollbackDropsCachedTxLookup(t *testing.T) {
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	sender := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &Genesis{
		Config:  params.AllEthashProtocolChanges,
		Alloc:   types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	engine := ethash.NewFaker()
	_, blocks, _ := GenerateChainWithGenesis(genesis, engine, 2, func(_ int, gen *BlockGen) {
		tx, _ := types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xaa}, big.NewInt(1), params.TxGas, gen.header.BaseFee, nil),
			types.LatestSigner(genesis.Config), key)
		gen.AddTx(tx)
	})
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, pipelinedConfig(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	bad := withRoot(blocks[0], common.HexToHash("0x01"))
	txHash := bad.Transactions()[0].Hash()
	_, err = chain.InsertChain(types.Blocks{bad}, false)
	require.NoError(t, err)
	lookup, _ := chain.GetCanonicalTransaction(txHash)
	require.NotNil(t, lookup)
	require.Equal(t, bad.Hash(), lookup.BlockHash)

	// The next import collects the failed check and rolls the block back.
	_, err = chain.InsertChain(blocks, false)
	require.NoError(t, err)
	require.Equal(t, blocks[1].Hash(), chain.CurrentBlock().Hash())

	lookup, _ = chain.GetCanonicalTransaction(txHash)
	require.NotNil(t, lookup)
	require.Equal(t, blocks[0].Hash(), lookup.BlockHash)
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

func TestPipelinedRecoveryKeepsSharedRootReference(t *testing.T) {
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	sender := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &Genesis{
		Config:  params.AllEthashProtocolChanges,
		Alloc:   types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	engine := ethash.NewFaker()
	_, canonical, _ := GenerateChainWithGenesis(genesis, engine, 2, func(_ int, gen *BlockGen) {
		tx, _ := types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xaa}, big.NewInt(1), params.TxGas, gen.header.BaseFee, nil),
			types.LatestSigner(genesis.Config), key)
		gen.AddTx(tx)
	})
	_, side, _ := GenerateChainWithGenesis(genesis, engine, 2, func(_ int, b *BlockGen) {
		b.SetCoinbase(common.Address{0x02})
	})
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, pipelinedConfig(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	_, err = chain.InsertChain(canonical, false)
	require.NoError(t, err)
	require.NoError(t, chain.flushPendingImportSRC(true))
	_, err = chain.InsertChain(side, false)
	require.NoError(t, err)
	shared := canonical[1].Root()
	_, err = state.New(shared, chain.statedb)
	require.NoError(t, err)

	// The rejected block's SRC computed a root that a canonical block holds.
	chain.recoverFailedPipelinedImport(&pendingImportSRCState{block: side[1], divergentRoot: shared})

	_, err = state.New(shared, chain.statedb)
	require.NoError(t, err)
}

func TestPipelinedRecoveryFreesUnreferencedDivergentRoot(t *testing.T) {
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	sender := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &Genesis{
		Config:  params.AllEthashProtocolChanges,
		Alloc:   types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	engine := ethash.NewFaker()
	_, blocks, _ := GenerateChainWithGenesis(genesis, engine, 1, func(_ int, gen *BlockGen) {
		tx, _ := types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xaa}, big.NewInt(1), params.TxGas, gen.header.BaseFee, nil),
			types.LatestSigner(genesis.Config), key)
		gen.AddTx(tx)
	})
	_, sibling, _ := GenerateChainWithGenesis(genesis, engine, 1, func(_ int, b *BlockGen) {
		b.SetCoinbase(common.Address{0x02})
	})
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, pipelinedConfig(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	// SRC commits the body's real root, which nothing else holds.
	computed := blocks[0].Root()
	_, err = chain.InsertChain(types.Blocks{withRoot(blocks[0], common.HexToHash("0x01"))}, false)
	require.NoError(t, err)
	_, err = chain.InsertChain(sibling, false)
	require.NoError(t, err)

	_, err = state.New(computed, chain.statedb)
	require.Error(t, err)
}
