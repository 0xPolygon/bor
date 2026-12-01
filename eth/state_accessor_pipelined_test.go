package eth

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

func TestHashStateWaitsForPipelinedCommit(t *testing.T) {
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	sender := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &core.Genesis{
		Config:  params.AllEthashProtocolChanges,
		Alloc:   types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	engine := ethash.NewFaker()
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, engine, 2, func(_ int, gen *core.BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xaa}, big.NewInt(1), params.TxGas, gen.BaseFee(), nil),
			types.LatestSigner(genesis.Config), key)
		require.NoError(t, err)
		gen.AddTx(tx)
	})
	cfg := core.DefaultConfig().WithStateScheme(rawdb.HashScheme)
	cfg.EnablePipelinedImportSRC = true
	db := rawdb.NewMemoryDatabase()
	chain, err := core.NewBlockChain(db, genesis, engine, cfg)
	require.NoError(t, err)
	defer chain.Stop()
	eth := &Ethereum{blockchain: chain, chainDb: db}

	_, err = chain.InsertChain(types.Blocks{blocks[0]}, false)
	require.NoError(t, err)
	statedb, release, err := eth.hashState(context.Background(), blocks[0], 0, nil, true, false)
	require.NoError(t, err)
	// The committed root itself, not the overlay rooted at the parent.
	require.Equal(t, blocks[0].Root(), statedb.IntermediateRoot(true))
	release()

	// The next block's root check fails, so its state must not be served.
	h := types.CopyHeader(blocks[1].Header())
	h.Root = common.HexToHash("0x01")
	bad := types.NewBlockWithHeader(h).WithBody(*blocks[1].Body())
	_, err = chain.InsertChain(types.Blocks{bad}, false)
	require.NoError(t, err)
	_, _, err = eth.hashState(context.Background(), bad, 0, nil, true, false)
	require.Error(t, err)
}
