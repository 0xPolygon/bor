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
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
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
