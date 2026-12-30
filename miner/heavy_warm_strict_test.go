package miner

import (
	"crypto/ecdsa"
	"encoding/binary"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
)

// slowReadDelay is what one uncached account read costs on slowAccountDB.
const slowReadDelay = 450 * time.Microsecond

// slowAccountDB makes every account read that misses the node caches slow.
type slowAccountDB struct {
	ethdb.Database
}

func (db slowAccountDB) Get(key []byte) ([]byte, error) {
	if len(key) == len(rawdb.SnapshotAccountPrefix)+common.HashLength && key[0] == rawdb.SnapshotAccountPrefix[0] {
		// Spin: a sleep this short is not precise.
		for start := time.Now(); time.Since(start) < slowReadDelay; {
		}
	}

	return db.Database.Get(key)
}

// balanceReaderAddr reads the balance of calldata[32:64] accounts, starting at
// the address in calldata[0:32].
var balanceReaderAddr = common.HexToAddress("0xc01d")

func balanceReaderCode() []byte {
	code, loop := program.New().Push(32).Op(vm.CALLDATALOAD).Jumpdest()

	return code.
		Op(vm.DUP1).Push(0).Op(vm.CALLDATALOAD, vm.ADD, vm.BALANCE, vm.POP).
		Push(1).Op(vm.SWAP1, vm.SUB).
		Op(vm.DUP1).Push(loop).Op(vm.JUMPI).
		Op(vm.STOP).Bytes()
}

// strictWarmChain is a producing worker on slowAccountDB with the warmer on.
type strictWarmChain struct {
	*worker
	pool *txpool.TxPool
	keys []*ecdsa.PrivateKey
}

func newStrictWarmChain(t *testing.T, poll time.Duration, tune func(*heavyWarmConfig)) *strictWarmChain {
	t.Helper()

	chainConfig := borUnittestChainConfigWithGiugliano()
	chainConfig.Bor.RioBlock = new(big.Int) // sequencing starts with Rio
	engine, ctrl := getFakeBorFromConfig(t, chainConfig)
	t.Cleanup(ctrl.Finish)
	t.Cleanup(func() { engine.Close() })

	const gasLimit = 160_000_000
	c := &strictWarmChain{}
	genesis := &core.Genesis{
		Config:    chainConfig,
		BaseFee:   big.NewInt(params.InitialBaseFee),
		GasLimit:  gasLimit,
		ExtraData: make([]byte, 32+common.AddressLength+crypto.SignatureLength),
		Alloc: types.GenesisAlloc{
			testBankAddress:   {Balance: testBankFunds},
			balanceReaderAddr: {Balance: new(big.Int), Code: balanceReaderCode()},
		},
	}
	copy(genesis.ExtraData[32:], testBankAddress.Bytes())
	for range 2 {
		key := newKey(t)
		c.keys = append(c.keys, key)
		genesis.Alloc[crypto.PubkeyToAddress(key.PublicKey)] = types.Account{Balance: new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))}
	}
	engine.(*bor.Bor).Authorize(testBankAddress, func(_ accounts.Account, _ string, data []byte) ([]byte, error) {
		return crypto.Sign(crypto.Keccak256(data), testBankKey)
	})

	db := slowAccountDB{rawdb.NewMemoryDatabase()}
	chain, err := core.NewBlockChain(db, genesis, engine, core.DefaultConfig())
	require.NoError(t, err)
	t.Cleanup(chain.Stop)

	c.pool, err = txpool.New(testTxPoolConfig.PriceLimit, chain, []txpool.SubPool{legacypool.New(testTxPoolConfig, chain)})
	require.NoError(t, err)
	t.Cleanup(func() { c.pool.Close() })

	config := DefaultTestConfig()
	config.GasCeil = gasLimit
	config.EnablePrefetch = true
	config.PrefetchGasLimitPercent = 100
	config.HeavyWarm = true
	backend := &testWorkerBackend{db: db, chain: chain, txPool: c.pool, genesis: genesis}
	c.worker = newWorker(config, chainConfig, engine, backend, new(event.TypeMux), nil, false, false)
	c.setEtherbase(testBankAddress)
	t.Cleanup(c.close)

	c.sequencer = &recordingSequencer{refresh: poll}
	c.finalityLatched.Store(true)
	c.heavyWarm.mu.Lock()
	tune(&c.heavyWarm.cfg)
	c.heavyWarm.mu.Unlock()

	return c
}

// slowTx reads count uncached accounts and pays the highest tip.
func (c *strictWarmChain) slowTx(count uint64) *types.Transaction {
	data := make([]byte, 64)
	binary.BigEndian.PutUint64(data[24:], 1<<40)
	binary.BigEndian.PutUint64(data[56:], count)

	return types.MustSignNewTx(c.keys[0], types.LatestSigner(c.chainConfig), &types.LegacyTx{
		To: &balanceReaderAddr, Gas: 100_000 + 2_700*count, GasPrice: big.NewInt(200 * params.GWei), Data: data,
	})
}

// feed sends a transfer every 25 ms until the test ends.
func (c *strictWarmChain) feed(t *testing.T) {
	t.Helper()

	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for nonce := uint64(0); ; nonce++ {
			select {
			case <-quit:
				return
			case <-time.After(25 * time.Millisecond):
			}
			c.pool.Add([]*types.Transaction{types.MustSignNewTx(c.keys[1], types.LatestSigner(c.chainConfig), &types.LegacyTx{
				Nonce: nonce, To: &testUserAddress, Gas: params.TxGas, GasPrice: big.NewInt(30 * params.GWei),
			})}, false)
		}
	}()
	t.Cleanup(func() { close(quit); <-done })
}

// blocksUntil returns how many transactions each block holds from when tx is
// sent until it is included. It fails after limit blocks.
func (c *strictWarmChain) blocksUntil(t *testing.T, tx *types.Transaction, limit int) []int {
	t.Helper()

	sub := c.mux.Subscribe(core.NewMinedBlockEvent{})
	defer sub.Unsubscribe()
	c.start()
	c.feed(t)

	next := func() *types.Block {
		select {
		case ev := <-sub.Chan():
			return ev.Data.(core.NewMinedBlockEvent).Block
		case <-time.After(15 * time.Second):
			t.Fatal("timeout waiting for a block")
			return nil
		}
	}
	next()
	next()
	require.NoError(t, c.pool.Add([]*types.Transaction{tx}, true)[0])

	var counts []int
	for range limit {
		block := next()
		counts = append(counts, len(block.Transactions()))
		if block.Transaction(tx.Hash()) != nil {
			return counts
		}
	}
	t.Fatalf("not included, transactions per block: %v", counts)

	return nil
}

// A transaction that needs several warm runs waits for all of them. It must
// neither empty a block nor be left out for good.
func TestHeavyTxWaitsForAFinishedWarm(t *testing.T) {
	for name, poll := range map[string]time.Duration{"continuous": 100 * time.Millisecond, "one-shot": 0} {
		t.Run(name, func(t *testing.T) {
			c := newStrictWarmChain(t, poll, func(cfg *heavyWarmConfig) { cfg.maxRun = 300 * time.Millisecond })
			counts := c.blocksUntil(t, c.slowTx(8000), 10)

			t.Logf("transactions per block: %v", counts)
			require.NotContains(t, counts, 0, "a block was emptied")
		})
	}
}

// A transaction that can't be warmed in the time there is for it is not refused:
// it runs at the end of blocks, where it does not keep the others out.
func TestHeavyTxThatCannotBeWarmedRunsLast(t *testing.T) {
	for name, poll := range map[string]time.Duration{"continuous": 100 * time.Millisecond, "one-shot": 0} {
		t.Run(name, func(t *testing.T) {
			c := newStrictWarmChain(t, poll, func(cfg *heavyWarmConfig) {
				cfg.maxRun, cfg.maxTotal = 300*time.Millisecond, 300*time.Millisecond
			})
			tx := c.slowTx(8000)
			counts := c.blocksUntil(t, tx, 15)

			t.Logf("transactions per block: %v", counts)
			require.NotContains(t, counts, 0, "a block was emptied")
			require.Equal(t, readyLast, c.heavyWarm.readiness(tx, c.chain.CurrentBlock(), types.LatestSigner(c.chainConfig), false))
		})
	}
}

// A finished warm is no guarantee, e.g. the transaction can read other state in
// the block. That may cost one block, but the next ones wait for a new warm.
func TestHeavyTxIsWarmedAgainAfterTheDeadline(t *testing.T) {
	c := newStrictWarmChain(t, 100*time.Millisecond, func(cfg *heavyWarmConfig) { cfg.maxRun = 300 * time.Millisecond })
	tx := c.slowTx(8000)
	endWarm(c.heavyWarm, tx, warmDone, 0) // nothing was read
	counts := c.blocksUntil(t, tx, 12)

	t.Logf("transactions per block: %v", counts)
	empty := 0
	for _, count := range counts {
		if count == 0 {
			empty++
		}
	}
	require.LessOrEqual(t, empty, 1)
}
