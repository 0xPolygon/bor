package ethapi

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

func TestBorLogsRetainedBlockHash(t *testing.T) {
	backend, old := retainedLogBlock(t)
	api := NewBorAPI(backend)
	ctx := context.Background()
	hash := old.Hash()
	queries := map[string]func(FilterCriteria) ([]*types.Log, error){
		"logs":   func(c FilterCriteria) ([]*types.Log, error) { return api.GetLogs(ctx, c) },
		"latest": func(c FilterCriteria) ([]*types.Log, error) { return api.GetLatestLogs(ctx, c, LogFilterOptions{}) },
	}
	for name, query := range queries {
		t.Run(name, func(t *testing.T) {
			logs, err := query(FilterCriteria{BlockHash: &hash})
			require.NoError(t, err)
			require.NotEmpty(t, logs)
			for _, log := range logs {
				require.Equal(t, hash, log.BlockHash)
				require.Equal(t, old.Time(), log.BlockTimestamp)
			}
			logs, err = query(FilterCriteria{FromBlock: old.Number(), ToBlock: old.Number()})
			require.NoError(t, err)
			require.NotEmpty(t, logs)
			require.Equal(t, backend.chain.GetBlockByNumber(old.NumberU64()).Hash(), logs[0].BlockHash)
		})
	}
}

func retainedLogBlock(t *testing.T) (*testBackend, *types.Block) {
	t.Helper()
	account := newAccounts(1)[0]
	to := common.Address{1}
	genesis := &core.Genesis{
		Config: params.AllEthashProtocolChanges,
		Alloc:  types.GenesisAlloc{account.addr: {Balance: big.NewInt(params.Ether)}},
	}
	engine := ethash.NewFaker()
	transfer := func(_ int, b *core.BlockGen) {
		tx, err := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce: b.TxNonce(account.addr), To: &to, Value: big.NewInt(1),
			Gas: 21000, GasPrice: big.NewInt(params.GWei),
		}), types.LatestSigner(genesis.Config), account.key)
		require.NoError(t, err)
		b.AddTx(tx)
	}
	backend := newTestBackend(t, 2, genesis, engine, transfer)
	old := backend.chain.GetBlockByNumber(2)
	_, replacement, _ := core.GenerateChainWithGenesis(genesis, engine, 3, func(i int, b *core.BlockGen) {
		b.OffsetTime(-9)
		transfer(i, b)
	})
	_, err := backend.chain.InsertChain(replacement, false)
	require.NoError(t, err)
	require.NotEqual(t, old.Hash(), backend.chain.GetBlockByNumber(2).Hash())
	require.NotNil(t, backend.chain.GetBlockByHash(old.Hash()))
	return backend, old
}
