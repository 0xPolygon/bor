package relay

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
)

func TestPrivateTxStoreKeepsTxOfRolledBackBlock(t *testing.T) {
	key, err := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &core.Genesis{
		Config:  params.AllEthashProtocolChanges,
		Alloc:   types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	engine := ethash.NewFaker()
	_, withTx, _ := core.GenerateChainWithGenesis(genesis, engine, 1, func(_ int, gen *core.BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xaa}, big.NewInt(1), params.TxGas, gen.BaseFee(), nil),
			types.LatestSigner(genesis.Config), key)
		require.NoError(t, err)
		gen.AddTx(tx)
	})
	_, sibling, _ := core.GenerateChainWithGenesis(genesis, engine, 1, func(_ int, gen *core.BlockGen) {
		gen.SetCoinbase(common.Address{0x02})
	})

	cfg := core.DefaultConfig().WithStateScheme(rawdb.HashScheme)
	cfg.EnablePipelinedImportSRC = true
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, cfg)
	require.NoError(t, err)
	defer chain.Stop()

	store := NewPrivateTxStore()
	defer store.Close()
	var once sync.Once
	subscribed := make(chan struct{})
	store.SetchainEventSubFn(func(ch chan<- core.ChainEvent) event.Subscription {
		defer once.Do(func() { close(subscribed) })
		return chain.SubscribeChainEvent(ch)
	})
	<-subscribed
	txHash := withTx[0].Transactions()[0].Hash()
	store.Add(txHash)

	// Insert the block with a state root that the deferred check rejects.
	h := types.CopyHeader(withTx[0].Header())
	h.Root = common.HexToHash("0x01")
	rejected := types.NewBlockWithHeader(h).WithBody(*withTx[0].Body())
	_, err = chain.InsertChain(types.Blocks{rejected}, false)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return store.txsDeleted.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	// The rollback only happens on the next import, which can come well after
	// the grace period; a sweep in between must keep the tx private.
	store.mu.Lock()
	store.included[txHash] = time.Now().Add(-(privateTxGracePeriod + time.Minute))
	store.mu.Unlock()
	store.SetTxPoolChecker(func(common.Hash) bool { return false })
	store.sweepOnce()

	// The next import collects the failed check and rolls the block back.
	_, err = chain.InsertChain(sibling, false)
	require.NoError(t, err)
	require.Equal(t, sibling[0].Hash(), chain.CurrentBlock().Hash())
	require.Nil(t, rawdb.ReadTxLookupEntry(chain.DB(), txHash))

	require.True(t, store.IsTxPrivate(txHash))
}
