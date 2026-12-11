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
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

// accessorFixture is a two block hash-scheme archive chain. Block 1 holds one
// transaction of the sender, block 2 holds accessorTxs more.
type accessorFixture struct {
	eth     *Ethereum
	db      ethdb.Database
	genesis *core.Genesis
	sender  Account
	other   Account
	target  *types.Block // block 2
}

const accessorTxs = 3

func accessorChainConfig() *core.BlockChainConfig {
	return &core.BlockChainConfig{
		TrieCleanLimit: 256,
		TrieDirtyLimit: 256,
		TrieTimeLimit:  5 * time.Minute,
		StateScheme:    rawdb.HashScheme,
		ArchiveMode:    true,
	}
}

func signAccessorTx(t *testing.T, from Account, to common.Address, nonce uint64, gasPrice *big.Int) *types.Transaction {
	t.Helper()
	tx, err := types.SignTx(types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		To:       &to,
		Value:    big.NewInt(1000),
		Gas:      params.TxGas,
		GasPrice: gasPrice,
	}), types.HomesteadSigner{}, from.key)
	if err != nil {
		t.Fatalf("sign tx: %v", err)
	}
	return tx
}

func newAccessorFixture(t *testing.T) *accessorFixture {
	t.Helper()
	accounts := newAccounts(2)
	f := &accessorFixture{
		db:     rawdb.NewMemoryDatabase(),
		sender: accounts[0],
		other:  accounts[1],
		genesis: &core.Genesis{
			Config: params.TestChainConfig,
			Alloc: types.GenesisAlloc{
				accounts[0].addr: {Balance: big.NewInt(params.Ether)},
				// Only called for blocks with a beacon root, see corruptAccount.
				params.BeaconRootsAddress: {Code: params.BeaconRootsCode, Nonce: 1},
			},
		},
	}
	engine := ethash.NewFaker()
	_, blocks, _ := core.GenerateChainWithGenesis(f.genesis, engine, 2, func(i int, b *core.BlockGen) {
		n := 1
		if i == 1 {
			n = accessorTxs
		}
		for range n {
			b.AddTx(signAccessorTx(t, f.sender, f.other.addr, b.TxNonce(f.sender.addr), b.BaseFee()))
		}
	})
	chain, err := core.NewBlockChain(f.db, f.genesis, engine, accessorChainConfig())
	if err != nil {
		t.Fatalf("new chain: %v", err)
	}
	if n, err := chain.InsertChain(blocks, false); err != nil {
		chain.Stop()
		t.Fatalf("block %d: insert: %v", n, err)
	}
	f.eth = &Ethereum{blockchain: chain}
	f.target = chain.GetBlockByNumber(2)
	t.Cleanup(func() { f.eth.blockchain.Stop() })
	return f
}

// corruptSender deletes the deepest stored trie node on the path to the
// sender's account in the parent state of the target block, then reopens the
// chain so no cache can serve the node. The parent state root stays readable,
// but reading the sender's account fails.
func (f *accessorFixture) corruptSender(t *testing.T) {
	t.Helper()
	f.corruptAccount(t, f.sender.addr)
}

// corruptAccount is corruptSender for the account at addr.
func (f *accessorFixture) corruptAccount(t *testing.T, addr common.Address) {
	t.Helper()
	chain := f.eth.blockchain
	parent := chain.GetBlockByNumber(1)
	tr, err := trie.New(trie.StateTrieID(parent.Root()), chain.TrieDB())
	if err != nil {
		t.Fatalf("open parent trie: %v", err)
	}
	var (
		key    = crypto.Keccak256(addr.Bytes())
		nodes  = make(map[string]common.Hash)
		target common.Hash
		depth  = -1
		it     = tr.MustNodeIterator(nil)
	)
	for it.Next(true) {
		if it.Hash() != (common.Hash{}) && len(it.Path()) > 0 {
			nodes[string(it.Path())] = it.Hash()
		}
		if !it.Leaf() || !bytes.Equal(it.LeafKey(), key) {
			continue
		}
		for path, hash := range nodes {
			if bytes.HasPrefix(it.Path(), []byte(path)) && len(path) > depth {
				target, depth = hash, len(path)
			}
		}
		break
	}
	if depth < 0 {
		t.Fatalf("no stored non-root trie node on the path of %x", addr)
	}
	rawdb.DeleteLegacyTrieNode(f.db, target)

	chain.Stop()
	reopened, err := core.NewBlockChain(f.db, f.genesis, ethash.NewFaker(), accessorChainConfig())
	if err != nil {
		t.Fatalf("reopen chain: %v", err)
	}
	f.eth = &Ethereum{blockchain: reopened}
}

func TestStateAtTransaction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		txIndex   int
		corrupt   bool // delete the sender's account node in the parent state
		cancelled bool // cancel the context before the call
		badFirst  bool // prepend a transaction with a too high nonce
		wantNonce uint64
		wantErr   error
		notErr    error
	}{
		{name: "first tx", txIndex: 0, wantNonce: 1},
		{name: "second tx", txIndex: 1, wantNonce: 2},
		{name: "third tx", txIndex: 2, wantNonce: 3},
		{name: "genuine nonce error", txIndex: 1, badFirst: true, wantErr: core.ErrNonceTooHigh, notErr: errStateRead},
		{name: "state read error precedes tx error", txIndex: 1, corrupt: true, wantErr: errStateRead, notErr: core.ErrNonceTooHigh},
		{name: "cancelled", txIndex: 1, cancelled: true, wantErr: context.Canceled},
		{name: "cancelled before first tx", txIndex: 0, cancelled: true, wantErr: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newAccessorFixture(t)
			block := f.target
			if tt.badFirst {
				bad := signAccessorTx(t, f.sender, f.other.addr, 100, block.BaseFee())
				txs := append([]*types.Transaction{bad}, block.Transactions()...)
				block = types.NewBlockWithHeader(block.Header()).WithBody(types.Body{Transactions: txs})
			}
			if tt.corrupt {
				f.corruptSender(t)
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			if tt.cancelled {
				cancel()
			}
			_, _, statedb, release, err := f.eth.stateAtTransaction(ctx, block, tt.txIndex, 0)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
				if tt.notErr != nil && errors.Is(err, tt.notErr) {
					t.Fatalf("error = %v, must not be %v", err, tt.notErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			t.Cleanup(release)
			if have := statedb.GetNonce(f.sender.addr); have != tt.wantNonce {
				t.Errorf("sender nonce = %d, want %d", have, tt.wantNonce)
			}
			if err := statedb.Error(); err != nil {
				t.Errorf("unexpected state error: %v", err)
			}
		})
	}
}

// TestStateAtTransactionReadErrorCause checks that the replay error keeps the
// underlying trie error, so callers can tell a missing node from other faults.
func TestStateAtTransactionReadErrorCause(t *testing.T) {
	t.Parallel()

	f := newAccessorFixture(t)
	f.corruptSender(t)
	_, _, _, _, err := f.eth.stateAtTransaction(context.Background(), f.target, 1, 0)
	var missing *trie.MissingNodeError
	if !errors.As(err, &missing) {
		t.Fatalf("error = %v, want a *trie.MissingNodeError in the chain", err)
	}
}

// TestHashStateReexecError checks the errors of the hash-scheme re-execution
// loop: a state read error recorded while processing a block is returned as
// errStateRead in preference to the block error it causes, and a genuine
// processing error is still returned as such.
func TestHashStateReexecError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		baseAt  uint64 // block whose state is the base for re-executing block 2
		corrupt bool   // delete the sender's account node in the state of block 1
		wantErr error
		notErr  error
	}{
		{name: "healthy base", baseAt: 1},
		{name: "state read error precedes block error", baseAt: 1, corrupt: true, wantErr: errStateRead, notErr: core.ErrNonceTooHigh},
		// Block 2 executed on the genesis state: the sender's nonce is behind.
		{name: "genuine processing error", baseAt: 0, wantErr: core.ErrNonceTooHigh, notErr: errStateRead},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newAccessorFixture(t)
			if tt.corrupt {
				f.corruptSender(t)
			}
			chain := f.eth.blockchain
			base, err := chain.StateAt(chain.GetBlockByNumber(tt.baseAt).Root())
			if err != nil {
				t.Fatalf("open base state: %v", err)
			}
			statedb, release, err := f.eth.stateAtBlock(context.Background(), f.target, 0, base, false, false)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				t.Cleanup(release)
				if have, want := statedb.GetNonce(f.sender.addr), uint64(1+accessorTxs); have != want {
					t.Fatalf("sender nonce = %d, want %d", have, want)
				}
				return
			}
			if statedb != nil || release != nil {
				t.Fatal("state returned with an error")
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if errors.Is(err, tt.notErr) {
				t.Fatalf("error = %v, must not be %v", err, tt.notErr)
			}
		})
	}
}

// TestStateAtTransactionPreExecution covers the replay set-up of
// stateAtTransaction: the pre-execution system calls, an empty block and a
// preceding transaction whose sender cannot be recovered.
func TestStateAtTransactionPreExecution(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		empty         bool // drop all transactions of the target block
		beaconRoot    bool // set a beacon root, so the beacon roots contract is called
		corruptBeacon bool // delete the beacon roots contract's account node
		badChainID    bool // prepend a transaction signed for another chain
		txIndex       int
		wantNonce     uint64
		wantErr       error
		notErr        error
	}{
		{name: "empty block", empty: true, txIndex: 0, wantNonce: 1},
		{name: "beacon root", beaconRoot: true, txIndex: 1, wantNonce: 2},
		{name: "state read error in pre-execution", beaconRoot: true, corruptBeacon: true, txIndex: 1, wantErr: errStateRead},
		{name: "unrecoverable sender", badChainID: true, txIndex: 1, wantErr: types.ErrInvalidChainId, notErr: errStateRead},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newAccessorFixture(t)
			header := f.target.Header()
			if tt.beaconRoot {
				header.ParentBeaconRoot = &common.Hash{0x01}
			}
			txs := f.target.Transactions()
			if tt.empty {
				txs = nil
			}
			if tt.badChainID {
				signer := types.NewEIP155Signer(big.NewInt(2))
				bad, err := types.SignNewTx(f.sender.key, signer, &types.LegacyTx{To: &f.other.addr, Gas: params.TxGas, GasPrice: f.target.BaseFee()})
				if err != nil {
					t.Fatalf("sign tx: %v", err)
				}
				txs = append([]*types.Transaction{bad}, txs...)
			}
			block := types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: txs})
			if tt.corruptBeacon {
				f.corruptAccount(t, params.BeaconRootsAddress)
			}
			_, _, statedb, release, err := f.eth.stateAtTransaction(context.Background(), block, tt.txIndex, 0)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
				if tt.notErr != nil && errors.Is(err, tt.notErr) {
					t.Fatalf("error = %v, must not be %v", err, tt.notErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			t.Cleanup(release)
			if have := statedb.GetNonce(f.sender.addr); have != tt.wantNonce {
				t.Errorf("sender nonce = %d, want %d", have, tt.wantNonce)
			}
		})
	}
}

// TestPathStateUnavailable checks that a path-scheme state that is neither
// live nor in the state history is reported with the cause kept.
func TestPathStateUnavailable(t *testing.T) {
	t.Parallel()

	c := newFlattenChain(t, false)
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1), Root: common.Hash{0xde, 0xad}})
	statedb, release, err := c.eth.stateAtBlock(context.Background(), block, 0, nil, true, false)
	if err == nil {
		t.Fatal("unavailable state opened")
	}
	if statedb != nil || release != nil {
		t.Fatal("state returned with an error")
	}
	if errors.Unwrap(err) == nil {
		t.Fatalf("error %v does not keep its cause", err)
	}
}

// TestReplayTransactionCancelled checks that replayTransaction reports a
// request cancelled while the transaction ran, ahead of its result.
func TestReplayTransactionCancelled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cancel  bool
		wantErr error
	}{
		{name: "not cancelled"},
		{name: "cancelled", cancel: true, wantErr: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newAccessorFixture(t)
			chain := f.eth.blockchain
			statedb, err := chain.StateAt(chain.GetBlockByNumber(1).Root())
			if err != nil {
				t.Fatalf("open parent state: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			if tt.cancel {
				cancel()
			}
			block := f.target
			in := replayInput{
				evm:     vm.NewEVM(core.NewEVMBlockContext(block.Header(), chain, nil), statedb, chain.Config(), vm.Config{}),
				statedb: statedb,
				tx:      block.Transactions()[0],
				signer:  types.MakeSigner(chain.Config(), block.Number(), block.Time()),
				baseFee: block.BaseFee(),
			}
			if err := replayTransaction(ctx, in); !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
