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
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
)

type failingAccountReader struct {
	state.Reader
	failAddr common.Address
	err      error
}

func (r *failingAccountReader) Account(addr common.Address) (*types.StateAccount, error) {
	if addr == r.failAddr {
		return nil, r.err
	}
	return r.Reader.Account(addr)
}

func TestApplyMessageForReplayPrefersStateReadError(t *testing.T) {
	t.Parallel()

	accounts := newAccounts(2)
	const startNonce uint64 = 5
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether), Nonce: startNonce},
		},
	}
	signer := types.HomesteadSigner{}
	chain := newTestBlockChain(t, 1, genesis, func(_ int, b *core.BlockGen) {
		for i := uint64(0); i < 2; i++ {
			tx, err := types.SignTx(types.NewTx(&types.LegacyTx{
				Nonce:    startNonce + i,
				To:       &accounts[1].addr,
				Value:    big.NewInt(1000),
				Gas:      params.TxGas,
				GasPrice: b.BaseFee(),
			}), signer, accounts[0].key)
			if err != nil {
				t.Fatalf("sign tx: %v", err)
			}
			b.AddTx(tx)
		}
	})
	defer chain.Stop()

	block := chain.GetBlockByNumber(1)
	parent := chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	parentState, err := chain.StateAt(parent.Root())
	if err != nil {
		t.Fatalf("parent state: %v", err)
	}

	readErr := errors.New("unexpected node")
	statedb, err := state.NewWithReader(parent.Root(), parentState.Database(), &failingAccountReader{
		Reader:   parentState.Reader(),
		failAddr: accounts[0].addr,
		err:      readErr,
	})
	if err != nil {
		t.Fatalf("statedb: %v", err)
	}

	tx := block.Transactions()[0]
	msg, err := core.TransactionToMessage(tx, types.MakeSigner(chain.Config(), block.Number(), block.Time()), block.BaseFee())
	if err != nil {
		t.Fatalf("message: %v", err)
	}
	statedb.SetTxContext(tx.Hash(), 0)

	// A read error is recorded as a missing account, so ApplyMessage reports
	// a nonce mismatch against state 0 instead of the underlying failure.
	if _, applyErr := core.ApplyMessage(vm.NewEVM(core.NewEVMBlockContext(block.Header(), chain, nil), statedb, chain.Config(), vm.Config{}), msg, new(core.GasPool).AddGas(tx.Gas())); applyErr == nil {
		t.Fatal("expected ApplyMessage to fail after a state read error")
	} else if !strings.Contains(applyErr.Error(), "nonce too high") || !strings.Contains(applyErr.Error(), "state: 0") {
		t.Fatalf("expected misleading nonce error from ApplyMessage, got %v", applyErr)
	}
	if statedb.Error() == nil || !strings.Contains(statedb.Error().Error(), readErr.Error()) {
		t.Fatalf("statedb.Error() = %v, want %v", statedb.Error(), readErr)
	}

	// Replay starts from a fresh statedb so the helper itself hits the read error.
	statedb, err = state.NewWithReader(parent.Root(), parentState.Database(), &failingAccountReader{
		Reader:   parentState.Reader(),
		failAddr: accounts[0].addr,
		err:      readErr,
	})
	if err != nil {
		t.Fatalf("statedb: %v", err)
	}
	statedb.SetTxContext(tx.Hash(), 0)
	err = applyMessageForReplay(statedb, vm.NewEVM(core.NewEVMBlockContext(block.Header(), chain, nil), statedb, chain.Config(), vm.Config{}), msg, tx)
	if err == nil {
		t.Fatal("expected replay to fail")
	}
	if !strings.Contains(err.Error(), readErr.Error()) {
		t.Fatalf("error %q does not contain the state read error", err)
	}
	if strings.Contains(err.Error(), "nonce too high") || strings.Contains(err.Error(), "state: 0") {
		t.Fatalf("returned misleading nonce error: %v", err)
	}
}

func TestApplyMessageForReplayKeepsNonceErrorWithoutStateError(t *testing.T) {
	t.Parallel()

	accounts := newAccounts(2)
	const startNonce uint64 = 5
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether), Nonce: startNonce},
		},
	}
	signer := types.HomesteadSigner{}
	chain := newTestBlockChain(t, 1, genesis, func(_ int, b *core.BlockGen) {
		valid, err := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    startNonce,
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
		}), signer, accounts[0].key)
		if err != nil {
			t.Fatalf("sign tx: %v", err)
		}
		b.AddTx(valid)
	})
	defer chain.Stop()

	block := chain.GetBlockByNumber(1)
	parent := chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	statedb, err := chain.StateAt(parent.Root())
	if err != nil {
		t.Fatalf("parent state: %v", err)
	}

	badTx, err := types.SignTx(types.NewTx(&types.LegacyTx{
		Nonce:    startNonce + 4,
		To:       &accounts[1].addr,
		Value:    big.NewInt(1000),
		Gas:      params.TxGas,
		GasPrice: block.BaseFee(),
	}), signer, accounts[0].key)
	if err != nil {
		t.Fatalf("sign tx: %v", err)
	}
	msg, err := core.TransactionToMessage(badTx, types.MakeSigner(chain.Config(), block.Number(), block.Time()), block.BaseFee())
	if err != nil {
		t.Fatalf("message: %v", err)
	}
	statedb.SetTxContext(badTx.Hash(), 0)
	err = applyMessageForReplay(statedb, vm.NewEVM(core.NewEVMBlockContext(block.Header(), chain, nil), statedb, chain.Config(), vm.Config{}), msg, badTx)
	if err == nil {
		t.Fatal("expected nonce error")
	}
	if !strings.Contains(err.Error(), "nonce too high") || !strings.Contains(err.Error(), "state: 5") {
		t.Fatalf("expected genuine nonce error, got %v", err)
	}
	if statedb.Error() != nil {
		t.Fatalf("unexpected state read error: %v", statedb.Error())
	}
}

// failingStorageReader fails storage reads for failAddr.
type failingStorageReader struct {
	state.Reader
	failAddr common.Address
	err      error
}

func (r *failingStorageReader) Storage(addr common.Address, slot common.Hash) (common.Hash, error) {
	if addr == r.failAddr {
		return common.Hash{}, r.err
	}
	return r.Reader.Storage(addr, slot)
}

// newReplayFixture builds a chain where accounts[1] is a contract that stores
// the calldata word at slot 0. Block 1 calls it with 1, block 2 calls it with 2
// and then sends a plain transfer.
func newReplayFixture(t *testing.T) (*core.BlockChain, []Account) {
	t.Helper()
	accounts := newAccounts(2)
	// PUSH1 0 CALLDATALOAD PUSH1 0 SSTORE STOP
	code := common.FromHex("0x60003560005500")
	gspec := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			accounts[1].addr: {Code: code},
		},
	}
	signer := types.HomesteadSigner{}
	call := func(b *core.BlockGen, nonce uint64, to *common.Address, data []byte, gas uint64) {
		tx, err := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce: nonce, To: to, Data: data, Gas: gas, GasPrice: b.BaseFee(),
		}), signer, accounts[0].key)
		if err != nil {
			t.Fatalf("sign tx: %v", err)
		}
		b.AddTx(tx)
	}
	chain := newTestBlockChain(t, 2, gspec, func(i int, b *core.BlockGen) {
		switch i {
		case 0:
			call(b, 0, &accounts[1].addr, common.BigToHash(big.NewInt(1)).Bytes(), 100000)
		case 1:
			call(b, 1, &accounts[1].addr, common.BigToHash(big.NewInt(2)).Bytes(), 100000)
			call(b, 2, &accounts[0].addr, nil, params.TxGas)
		}
	})
	return chain, accounts
}

func TestApplyMessageForReplayReportsStateReadErrorOnSuccess(t *testing.T) {
	t.Parallel()

	chain, accounts := newReplayFixture(t)
	defer chain.Stop()

	block := chain.GetBlockByNumber(2)
	parent := chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	parentState, err := chain.StateAt(parent.Root())
	if err != nil {
		t.Fatalf("parent state: %v", err)
	}
	contract := accounts[1].addr
	if got := parentState.GetState(contract, common.Hash{}); got != common.BigToHash(big.NewInt(1)) {
		t.Fatalf("slot 0 = %x, want 1", got)
	}

	readErr := errors.New("unexpected node")
	newState := func() *state.StateDB {
		reader, err := chain.StateCache().Reader(parent.Root())
		if err != nil {
			t.Fatalf("reader: %v", err)
		}
		statedb, err := state.NewWithReader(parent.Root(), chain.StateCache(), &failingStorageReader{
			Reader: reader, failAddr: contract, err: readErr,
		})
		if err != nil {
			t.Fatalf("statedb: %v", err)
		}
		return statedb
	}

	tx := block.Transactions()[0]
	msg, err := core.TransactionToMessage(tx, types.MakeSigner(chain.Config(), block.Number(), block.Time()), block.BaseFee())
	if err != nil {
		t.Fatalf("message: %v", err)
	}

	// The failed storage read returns zero, so the contract stores the new
	// value and ApplyMessage succeeds with the error only recorded on the statedb.
	statedb := newState()
	statedb.SetTxContext(tx.Hash(), 0)
	if _, applyErr := core.ApplyMessage(vm.NewEVM(core.NewEVMBlockContext(block.Header(), chain, nil), statedb, chain.Config(), vm.Config{}), msg, new(core.GasPool).AddGas(tx.Gas())); applyErr != nil {
		t.Fatalf("expected ApplyMessage to succeed despite the state read error, got %v", applyErr)
	}
	if statedb.Error() == nil {
		t.Fatal("expected the failed storage read to be recorded")
	}

	statedb = newState()
	statedb.SetTxContext(tx.Hash(), 0)
	err = applyMessageForReplay(statedb, vm.NewEVM(core.NewEVMBlockContext(block.Header(), chain, nil), statedb, chain.Config(), vm.Config{}), msg, tx)
	if err == nil {
		t.Fatal("expected replay to fail on the recorded state read error")
	}
	if !strings.Contains(err.Error(), readErr.Error()) || !strings.Contains(err.Error(), fmt.Sprintf("%#x", tx.Hash())) {
		t.Fatalf("error %q does not report the state read error with the tx hash", err)
	}
}

func TestStateAtTransactionReportsStateReadErrorOnSuccessfulReplay(t *testing.T) {
	t.Parallel()

	chain, accounts := newReplayFixture(t)
	defer chain.Stop()

	contract := accounts[1].addr
	block := chain.GetBlockByNumber(2)
	parent := chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	eth := &Ethereum{blockchain: chain}

	_, _, _, release, err := eth.stateAtTransaction(context.Background(), block, 1, 0)
	if release != nil {
		release()
	}
	if err != nil {
		t.Fatalf("replay without read errors failed: %v", err)
	}

	// Drop the contract's storage root node so storage reads during replay fail.
	parentState, err := chain.StateAt(parent.Root())
	if err != nil {
		t.Fatalf("parent state: %v", err)
	}
	rawdb.DeleteLegacyTrieNode(chain.DB(), parentState.GetStorageRoot(contract))

	_, _, _, release, err = eth.stateAtTransaction(context.Background(), block, 1, 0)
	if release != nil {
		release()
	}
	if err == nil {
		t.Fatal("expected replay to fail on the state read error")
	}
	if !strings.Contains(err.Error(), "missing trie node") || !strings.Contains(err.Error(), fmt.Sprintf("%#x", block.Transactions()[0].Hash())) {
		t.Fatalf("error %q does not report the state read error with the tx hash", err)
	}
}
