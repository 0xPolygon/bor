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
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
)

const (
	flattenDiffLayers = 4  // MaxDiffLayers of the test chain
	flattenTxsPerBlk  = 3  // sender transactions per block
	flattenBlocks     = 12 // generated blocks
	flattenHead       = 6  // blocks inserted before the parent state is opened
)

// flattenChain is a path-scheme chain whose head is flattenDiffLayers blocks
// above the parent of the target block, so the parent state is the disk layer.
type flattenChain struct {
	eth    *Ethereum
	sender Account
	target *types.Block   // block whose parent state is the disk layer
	rest   []*types.Block // not inserted yet; inserting them flattens past the parent
}

func newFlattenChain(t *testing.T, archive bool) *flattenChain {
	t.Helper()
	accounts := newAccounts(2)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc:  types.GenesisAlloc{accounts[0].addr: {Balance: big.NewInt(params.Ether)}},
	}
	engine := ethash.NewFaker()
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, engine, flattenBlocks, func(_ int, b *core.BlockGen) {
		for range flattenTxsPerBlk {
			b.AddTx(signAccessorTx(t, accounts[0], accounts[1].addr, b.TxNonce(accounts[0].addr), b.BaseFee()))
		}
	})
	cfg := &core.BlockChainConfig{
		TrieCleanLimit: 256,
		TrieDirtyLimit: 256,
		TrieTimeLimit:  5 * time.Minute,
		StateScheme:    rawdb.PathScheme,
		ArchiveMode:    archive,
		TriesInMemory:  flattenDiffLayers,
	}
	// The state history lives in the ancient store, so the database needs one.
	db, err := rawdb.NewDatabaseWithFreezer(rawdb.NewMemoryDatabase(), t.TempDir(), "", false, false, false, false, false, false)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	chain, err := core.NewBlockChain(db, genesis, engine, cfg)
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	t.Cleanup(chain.Stop)

	if n, err := chain.InsertChain(blocks[:flattenHead], false); err != nil {
		t.Fatalf("block %d: insert: %v", n, err)
	}
	return &flattenChain{
		eth:    &Ethereum{blockchain: chain},
		sender: accounts[0],
		target: blocks[flattenHead-flattenDiffLayers],
		rest:   blocks[flattenHead:],
	}
}

// waitHistory waits until the state history of root is readable. The history
// indexer initialises asynchronously after the chain is opened.
func (c *flattenChain) waitHistory(t *testing.T, root common.Hash) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := c.eth.blockchain.TrieDB().HistoricReader(root)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("state history of %x not available: %v", root, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// replayTarget replays all transactions of the target block on statedb, the
// state of its parent, the same way stateAtTransaction does.
func (c *flattenChain) replayTarget(ctx context.Context, statedb *state.StateDB) error {
	var (
		block  = c.target
		config = c.eth.blockchain.Config()
		evm    = vm.NewEVM(core.NewEVMBlockContext(block.Header(), c.eth.blockchain, nil), statedb, config, vm.Config{})
		signer = types.MakeSigner(config, block.Number(), block.Time())
	)
	for idx, tx := range block.Transactions() {
		in := replayInput{evm: evm, statedb: statedb, tx: tx, signer: signer, baseFee: block.BaseFee(), index: idx}
		if err := replayTransaction(ctx, in); err != nil {
			return err
		}
	}
	return nil
}

// TestStateAtBlockFlattenedDuringReplay reproduces issue #2568: the parent
// state of a traced block is opened from the live path-scheme layer tree, and
// a block import flattens past it while the transactions are replayed.
//
// With state history (archive) the replay must succeed on the parent state,
// not on a newer one. Without state history it must fail with a state read
// error, never with the misleading "nonce too high ... state: 0".
func TestStateAtBlockFlattenedDuringReplay(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		archive bool
		flatten bool
		wantErr error
	}{
		{name: "live state, no flatten", archive: true},
		{name: "archive, flattened during replay", archive: true, flatten: true},
		{name: "no state history, flattened during replay", flatten: true, wantErr: errStateRead},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newFlattenChain(t, tt.archive)
			ctx := context.Background()
			parent := c.eth.blockchain.GetBlockByHash(c.target.ParentHash())

			statedb, release, err := c.eth.stateAtBlock(ctx, parent, 0, nil, true, false)
			if err != nil {
				t.Fatalf("open parent state: %v", err)
			}
			t.Cleanup(release)

			if tt.flatten {
				if n, err := c.eth.blockchain.InsertChain(c.rest, false); err != nil {
					t.Fatalf("block %d: insert: %v", n, err)
				}
				if tt.archive {
					c.waitHistory(t, parent.Root())
				}
			}
			err = c.replayTarget(ctx, statedb)
			if errors.Is(err, core.ErrNonceTooHigh) {
				t.Fatalf("state read error reported as nonce error: %v", err)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("replay error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				return
			}
			// Blocks 1..target each hold flattenTxsPerBlk sender transactions.
			want := c.target.NumberU64() * flattenTxsPerBlk
			if got := statedb.GetNonce(c.sender.addr); got != want {
				t.Fatalf("sender nonce after replay = %d, want %d", got, want)
			}
		})
	}
}
