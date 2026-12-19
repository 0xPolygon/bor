// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package eth

import (
	"math/big"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/params"
)

// newTestStack returns a node without networking that keeps its data in
// datadir. The caller closes it.
func newTestStack(t *testing.T, datadir string) *node.Node {
	t.Helper()

	stack, err := node.New(&node.Config{DataDir: datadir, P2P: p2p.Config{NoDiscovery: true}})
	require.NoError(t, err)

	return stack
}

// newTestEthConfig returns a backend config for genesis that runs without
// Heimdall and keeps the transaction pool off disk.
func newTestEthConfig(genesis *core.Genesis) *ethconfig.Config {
	config := ethconfig.Defaults
	config.Genesis = genesis
	config.WithoutHeimdall = true
	config.TxPool.Journal, config.TxPool.NoLocals = "", true

	return &config
}

// startTestNode starts a node on datadir running a backend for config. The
// caller closes the node.
func startTestNode(t *testing.T, datadir string, config *ethconfig.Config) (*node.Node, *Ethereum) {
	t.Helper()

	stack := newTestStack(t, datadir)
	backend, err := New(stack, config)
	require.NoError(t, err)
	require.NoError(t, stack.Start())

	return stack, backend
}

// goroutineStacks returns the stacks of all goroutines.
func goroutineStacks() string {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, 2*len(buf))
	}
}

// TestNewSubscribesPrivateTxStoreToBlockChain checks that the private tx store
// follows the chain once New has created the blockchain.
func TestNewSubscribesPrivateTxStoreToBlockChain(t *testing.T) {
	config := newTestEthConfig(loadBorTestGenesis(t))
	config.AcceptPrivateTx = true

	stack, _ := startTestNode(t, t.TempDir(), config)
	defer func() { require.NoError(t, stack.Close()) }()

	require.Contains(t, goroutineStacks(), "relay.(*PrivateTxStore).cleanupLoop")
}

// TestNewStopsRelayWhenBlockChainFails restarts a node on a datadir that holds
// another genesis, so New fails to create the blockchain. New must return that
// error without handing the private tx store a subscription to the missing
// blockchain, and stop the goroutines the relay started.
func TestNewStopsRelayWhenBlockChainFails(t *testing.T) {
	tests := []struct {
		name   string
		enable func(*ethconfig.Config)
	}{
		{name: "preconf relay", enable: func(c *ethconfig.Config) { c.EnablePreconfs = true }},
		{name: "private tx relay", enable: func(c *ethconfig.Config) { c.EnablePrivateTx = true }},
		{name: "private tx producer", enable: func(c *ethconfig.Config) { c.AcceptPrivateTx = true }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			datadir := t.TempDir()
			stack, _ := startTestNode(t, datadir, newTestEthConfig(loadBorTestGenesis(t)))
			require.NoError(t, stack.Close())

			genesis := loadBorTestGenesis(t)
			genesis.Alloc[common.Address{1}] = types.Account{Balance: big.NewInt(1)}
			config := newTestEthConfig(genesis)
			tt.enable(config)

			stack = newTestStack(t, datadir)
			defer func() { require.NoError(t, stack.Close()) }()

			_, err := New(stack, config)
			var mismatch *core.GenesisMismatchError
			require.ErrorAs(t, err, &mismatch)

			// Closing the private tx store doesn't wait for its goroutines.
			require.Eventually(t, func() bool {
				return !strings.Contains(goroutineStacks(), "/eth/relay.")
			}, 5*time.Second, 10*time.Millisecond, "relay goroutines still running after New failed")
		})
	}
}

// TestMiningRPCs calls the mining RPCs on a full node, which runs a miner, and
// on a stateless node, which runs without one and must still answer them.
func TestMiningRPCs(t *testing.T) {
	const disabled = "stateless client: miner disabled"

	tests := []struct {
		name     string
		syncMode downloader.SyncMode
		applied  bool   // whether the miner settings take effect
		extraErr string // error from miner_setExtra
		startErr string // error from StartMining, with no etherbase to mine for
	}{
		{name: "full node", syncMode: downloader.FullSync, applied: true, startErr: "etherbase missing"},
		{name: "stateless node", syncMode: downloader.StatelessSync, extraErr: disabled, startErr: disabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := newTestEthConfig(loadBorTestGenesis(t))
			config.SyncMode = tt.syncMode
			stack, backend := startTestNode(t, t.TempDir(), config)
			defer func() { require.NoError(t, stack.Close()) }()

			client := stack.Attach()
			defer client.Close()

			var mining bool
			require.NoError(t, client.CallContext(t.Context(), &mining, "eth_mining"))
			require.False(t, mining)

			var hashrate hexutil.Uint64
			require.NoError(t, client.CallContext(t.Context(), &hashrate, "eth_hashrate"))
			require.Zero(t, hashrate)

			var extraSet, gasLimitSet, gasPriceSet bool
			err := client.CallContext(t.Context(), &extraSet, "miner_setExtra", "bor")
			if tt.extraErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.extraErr)
			}
			require.Equal(t, tt.applied, extraSet, "miner_setExtra")
			require.NoError(t, client.CallContext(t.Context(), &gasLimitSet, "miner_setGasLimit", hexutil.Uint64(30_000_000)))
			require.Equal(t, tt.applied, gasLimitSet, "miner_setGasLimit")
			require.NoError(t, client.CallContext(t.Context(), &gasPriceSet, "miner_setGasPrice", (*hexutil.Big)(big.NewInt(params.BorDefaultMinerGasPrice))))
			require.Equal(t, tt.applied, gasPriceSet, "miner_setGasPrice")

			require.ErrorContains(t, backend.StartMining(), tt.startErr)
		})
	}
}
