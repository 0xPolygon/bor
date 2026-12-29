package relay

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/txpool/locals"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

func newPrivateRetryPool(t *testing.T) (*txpool.TxPool, *types.Transaction) {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	address := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &core.Genesis{Config: params.TestChainConfig, Alloc: types.GenesisAlloc{address: {Balance: new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil)}}}
	db := rawdb.NewMemoryDatabase()
	chain, err := core.NewBlockChain(db, genesis, ethash.NewFaker(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { chain.Stop(); require.NoError(t, db.Close()) })
	config := legacypool.DefaultConfig
	config.Journal = ""
	pool, err := txpool.New(1, chain, []txpool.SubPool{legacypool.New(config, chain)})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	tx, err := types.SignTx(types.NewTransaction(0, common.Address{1}, new(big.Int), params.TxGas, big.NewInt(30*params.GWei), nil), types.LatestSigner(genesis.Config), key)
	require.NoError(t, err)
	return pool, tx
}

func TestPrivateTxTrackedResubmission(t *testing.T) {
	pool, tx := newPrivateRetryPool(t)
	store := NewPrivateTxStore()
	defer store.Close()
	tracker := locals.New("", time.Minute, locals.Limits{}, params.TestChainConfig, pool)
	store.Add(tx.Hash())
	require.NoError(t, pool.Add([]*types.Transaction{tx}, true)[0])
	tracker.Track(tx)
	pool.SetGasTip(big.NewInt(31 * params.GWei))
	require.False(t, pool.Has(tx.Hash()))
	pool.SetGasTip(big.NewInt(1))
	store.mu.Lock()
	store.txs[tx.Hash()] = time.Now().Add(-3 * time.Minute)
	store.mu.Unlock()
	store.SetTxPoolChecker(func(hash common.Hash) bool { return pool.Has(hash) || tracker.Has(hash) })
	store.sweepOnce()
	require.True(t, store.IsTxPrivate(tx.Hash()))
	events := make(chan core.NewTxsEvent, 1)
	sub := pool.SubscribeTransactions(events, false)
	defer sub.Unsubscribe()
	require.NoError(t, tracker.Start())
	defer func() { require.NoError(t, tracker.Stop()) }()
	select {
	case ev := <-events:
		require.Equal(t, tx.Hash(), ev.Txs[0].Hash())
		require.True(t, store.IsTxPrivate(tx.Hash()))
		require.NotNil(t, pool.Get(tx.Hash()))
	case <-time.After(15 * time.Second):
		t.Fatal("tracked transaction was not resubmitted")
	}
}
