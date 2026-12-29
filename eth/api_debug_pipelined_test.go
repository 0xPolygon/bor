package eth

import (
	"fmt"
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
	"github.com/ethereum/go-ethereum/rpc"
)

// TestStateDumpPipelinedImport checks debug_dumpBlock and debug_accountRange at
// the chain head while pipelined import SRC is enabled. StateAt(head) can
// return a FlatDiff overlay rooted at the parent block, and a dump walks the
// tries, so it must use the committed state of the block itself. Every
// response is compared to a chain without pipelining.
func TestStateDumpPipelinedImport(t *testing.T) {
	for _, scheme := range []string{rawdb.HashScheme, rawdb.PathScheme} {
		t.Run(scheme, func(t *testing.T) { testStateDumpPipelinedImport(t, scheme) })
	}
}

func testStateDumpPipelinedImport(t *testing.T, scheme string) {
	var (
		key, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender = crypto.PubkeyToAddress(key.PublicKey)
		// NUMBER PUSH1 0 SSTORE STOP: writes the block number to slot 0.
		contract = common.Address{0xaa}
		code     = []byte{0x43, 0x60, 0x00, 0x55, 0x00}
	)
	genesis := &core.Genesis{
		Config:  params.AllEthashProtocolChanges,
		BaseFee: big.NewInt(params.InitialBaseFee),
		Alloc: types.GenesisAlloc{
			sender:   {Balance: big.NewInt(params.Ether)},
			contract: {Code: code},
		},
	}
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, ethash.NewFaker(), 3, func(i int, gen *core.BlockGen) {
		signer := types.LatestSigner(genesis.Config)
		tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(sender), contract, common.Big0, 100000, gen.BaseFee(), nil), signer, key)
		require.NoError(t, err)
		gen.AddTx(tx)
		// A new account in every block, so the account set changes too.
		tx, err = types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xf0, byte(i)}, common.Big1, 21000, gen.BaseFee(), nil), signer, key)
		require.NoError(t, err)
		gen.AddTx(tx)
	})

	newAPI := func(cfg *core.BlockChainConfig) (*DebugAPI, *core.BlockChain) {
		cfg.Preimages = true // dumps list accounts by address
		chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), cfg)
		require.NoError(t, err)
		t.Cleanup(chain.Stop)
		eth := &Ethereum{blockchain: chain}
		eth.APIBackend = &EthAPIBackend{eth: eth}
		return NewDebugAPI(eth), chain
	}
	pipelinedCfg := core.DefaultConfig().WithStateScheme(scheme)
	pipelinedCfg.EnablePipelinedImportSRC = true
	refAPI, refChain := newAPI(core.DefaultConfig().WithStateScheme(scheme))
	api, chain := newAPI(pipelinedCfg)
	batchAPI, batchChain := newAPI(pipelinedCfg)

	compare := func(api *DebugAPI, block *types.Block) {
		t.Helper()
		want, err := refAPI.DumpBlock(t.Context(), rpc.LatestBlockNumber)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%x", block.Root()), want.Root, "reference dump root")
		require.Equal(t, 2*block.NumberU64(), want.Accounts[sender.Hex()].Nonce, "reference sender nonce")

		got, err := api.DumpBlock(t.Context(), rpc.LatestBlockNumber)
		require.NoError(t, err)
		require.Equalf(t, want, got, "debug_dumpBlock at block %d", block.NumberU64())

		for _, blockRef := range []rpc.BlockNumberOrHash{
			rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber),
			rpc.BlockNumberOrHashWithHash(block.Hash(), true),
		} {
			want, err := refAPI.AccountRange(t.Context(), blockRef, nil, 0, false, false, false)
			require.NoError(t, err)
			got, err := api.AccountRange(t.Context(), blockRef, nil, 0, false, false, false)
			require.NoError(t, err)
			require.Equalf(t, want, got, "debug_accountRange at block %d", block.NumberU64())
		}
	}
	for _, block := range blocks {
		_, err := refChain.InsertChain(types.Blocks{block}, false)
		require.NoError(t, err)
		_, err = chain.InsertChain(types.Blocks{block}, false)
		require.NoError(t, err)
		compare(api, block)
	}
	_, err := batchChain.InsertChain(blocks, false)
	require.NoError(t, err)
	compare(batchAPI, blocks[len(blocks)-1])
}
