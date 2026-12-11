package miner

import (
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

func TestWarmGateDecide(t *testing.T) {
	t.Parallel()

	hw := budgetTestWarmer(t)
	g := newWarmGate()
	g.set(warmGateConfig{On: true, ColdBudget: 100 * time.Millisecond, WarmBudget: 300 * time.Millisecond,
		ColdAllow: 250 * time.Millisecond, WarmAllow: 300 * time.Millisecond})

	signer := types.LatestSigner(params.TestChainConfig)
	fee, tip := big.NewInt(100), uint256.NewInt(10)
	key := newKey(t)
	from := crypto.PubkeyToAddress(key.PublicKey)
	heavy := warmTestTx(t, key, 0, testHeavyGas, 1000, 100)

	// Warm queued: skip, never start.
	offerTest(hw, heavy)
	_, _, skip := g.decide(hw, 1, heavy, from, false)
	require.True(t, skip)

	// Warm running: skip.
	hw.mu.Lock()
	hw.dequeueLocked(heavy.Hash())
	hw.running[heavy.Hash()] = time.Now()
	hw.mu.Unlock()
	_, _, skip = g.decide(hw, 1, heavy, from, false)
	require.True(t, skip)

	// Warm cancelled (not queued, not running, not done): cold budget, never free.
	hw.mu.Lock()
	delete(hw.running, heavy.Hash())
	hw.mu.Unlock()
	budget, kind, skip := g.decide(hw, 1, heavy, from, false)
	require.False(t, skip)
	require.Equal(t, gateCold, kind)
	require.Equal(t, 100*time.Millisecond, budget)

	// A cold hit: the sender is skipped for the rest of block 1.
	g.onBudgetHit(hw, 1, heavy, from, gateCold, 100*time.Millisecond, fee, signer, tip)
	hw.mu.Lock()
	hw.dequeueLocked(heavy.Hash()) // ignore the re-offer for the next checks
	hw.mu.Unlock()
	_, _, skip = g.decide(hw, 1, heavy, from, false)
	require.True(t, skip)

	// Block 2: a finished warm after the hit makes it fresh: warm budget.
	hw.markWarm(heavy.Hash())
	budget, kind, skip = g.decide(hw, 2, heavy, from, false)
	require.False(t, skip)
	require.Equal(t, gateWarm, kind)
	require.Equal(t, 300*time.Millisecond, budget)

	// A warm hit revokes fresh-warm: next block it is cold again.
	g.onBudgetHit(hw, 2, heavy, from, gateWarm, 300*time.Millisecond, fee, signer, tip)
	hw.mu.Lock()
	hw.dequeueLocked(heavy.Hash())
	hw.mu.Unlock()
	_, kind, skip = g.decide(hw, 3, heavy, from, false)
	require.False(t, skip)
	require.Equal(t, gateCold, kind)

	// Prefetched but interrupted before: not fresh.
	_, kind, _ = g.decide(hw, 4, heavy, from, true)
	require.Equal(t, gateCold, kind)
}

func TestWarmGateAllowanceNoClamp(t *testing.T) {
	t.Parallel()

	hw := budgetTestWarmer(t)
	g := newWarmGate()
	g.set(warmGateConfig{On: true, ColdBudget: 100 * time.Millisecond, ColdAllow: 250 * time.Millisecond})

	signer := types.LatestSigner(params.TestChainConfig)
	fee, tip := big.NewInt(100), uint256.NewInt(10)

	// Two cold hits from two senders use 200 of 250 ms: a 100 ms cold
	// budget no longer fits, so the next cold tx is skipped, not clamped.
	for i := 0; i < 2; i++ {
		k := newKey(t)
		tx := warmTestTx(t, k, 0, testHeavyGas, 1000, 100)
		_, kind, skip := g.decide(hw, 7, tx, crypto.PubkeyToAddress(k.PublicKey), false)
		require.False(t, skip)
		g.onBudgetHit(hw, 7, tx, crypto.PubkeyToAddress(k.PublicKey), kind, 100*time.Millisecond, fee, signer, tip)
	}
	k := newKey(t)
	tx := warmTestTx(t, k, 0, testHeavyGas, 1000, 100)
	_, _, skip := g.decide(hw, 7, tx, crypto.PubkeyToAddress(k.PublicKey), false)
	require.True(t, skip)

	// A fresh-warm light tx still runs (Ww does not stop light txs).
	light := warmTestTx(t, k, 0, 50_000, 1000, 100)
	hw.markWarm(light.Hash())
	_, kind, skip := g.decide(hw, 7, light, crypto.PubkeyToAddress(k.PublicKey), false)
	require.False(t, skip)
	require.Equal(t, gateWarmLight, kind)

	// The next block has a full allowance again.
	_, _, skip = g.decide(hw, 8, tx, crypto.PubkeyToAddress(k.PublicKey), false)
	require.False(t, skip)
}
