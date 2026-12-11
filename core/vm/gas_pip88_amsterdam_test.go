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

package vm

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

type storageGasCase struct {
	name                     string
	op                       OpCode
	original, current, value common.Hash
	warm                     bool
	pre, post                GasCosts // before / from Amsterdam
	preRefund, postRefund    int64
	postStateRefund          uint64
}

// TestChicagoStorageGasAcrossAmsterdam pins SLOAD and SSTORE gas on a Chicago
// chain at Amsterdam N-1, N and N+1. PIP-88's access, reset and refund schedule
// carries over; from Amsterdam a new slot costs STORAGE_WRITE plus state gas
// instead of SSTORE_SET.
func TestChicagoStorageGasAcrossAmsterdam(t *testing.T) {
	t.Parallel()

	const amsterdamBlock = 10

	cfg := *params.MergedTestChainConfig
	cfg.AmsterdamBlock = big.NewInt(amsterdamBlock)

	var (
		v42, v99   = common.BigToHash(big.NewInt(0x42)), common.BigToHash(big.NewInt(0x99))
		zero       = common.Hash{}
		cold       = params.ColdSstoreCostPIP88
		warm       = params.WarmStorageReadCostEIP2929
		reset      = params.SstoreResetGasEIP2200 - params.ColdSstoreCostPIP88
		stateSet   = uint64(params.StorageCreationSize * params.CostPerStateByte)
		clearRef   = int64(params.SstoreClearsScheduleRefundPIP88)
		resetRef   = int64(reset - warm)
		createPost = params.StorageWriteAmsterdam + warm
	)
	cases := []storageGasCase{
		{name: "cold SLOAD", op: SLOAD, original: v42, current: v42,
			pre: GasCosts{ExecutionGas: params.ColdSloadCostPIP88}, post: GasCosts{ExecutionGas: params.ColdSloadCostPIP88}},
		{name: "warm SLOAD", op: SLOAD, original: v42, current: v42, warm: true,
			pre: GasCosts{ExecutionGas: warm}, post: GasCosts{ExecutionGas: warm}},
		{name: "cold noop", op: SSTORE, original: v42, current: v42, value: v42,
			pre: GasCosts{ExecutionGas: cold + warm}, post: GasCosts{ExecutionGas: cold + warm}},
		{name: "cold create", op: SSTORE, original: zero, current: zero, value: v99,
			pre:  GasCosts{ExecutionGas: cold + params.SstoreSetGasEIP2200},
			post: GasCosts{ExecutionGas: cold + createPost, StateGas: stateSet}},
		{name: "warm create", op: SSTORE, original: zero, current: zero, value: v99, warm: true,
			pre:  GasCosts{ExecutionGas: params.SstoreSetGasEIP2200},
			post: GasCosts{ExecutionGas: createPost, StateGas: stateSet}},
		{name: "cold write existing", op: SSTORE, original: v42, current: v42, value: v99,
			pre: GasCosts{ExecutionGas: cold + reset}, post: GasCosts{ExecutionGas: cold + reset}},
		{name: "warm write existing", op: SSTORE, original: v42, current: v42, value: v99, warm: true,
			pre: GasCosts{ExecutionGas: reset}, post: GasCosts{ExecutionGas: reset}},
		{name: "cold clear", op: SSTORE, original: v42, current: v42, value: zero,
			pre: GasCosts{ExecutionGas: cold + reset}, post: GasCosts{ExecutionGas: cold + reset},
			preRefund: clearRef, postRefund: clearRef},
		{name: "dirty clear", op: SSTORE, original: v42, current: v99, value: zero, warm: true,
			pre: GasCosts{ExecutionGas: warm}, post: GasCosts{ExecutionGas: warm},
			preRefund: clearRef, postRefund: clearRef},
		{name: "reset to original existing", op: SSTORE, original: v42, current: v99, value: v42, warm: true,
			pre: GasCosts{ExecutionGas: warm}, post: GasCosts{ExecutionGas: warm},
			preRefund: resetRef, postRefund: resetRef},
		{name: "reset to original empty", op: SSTORE, original: zero, current: v99, value: zero, warm: true,
			pre: GasCosts{ExecutionGas: warm}, post: GasCosts{ExecutionGas: warm},
			preRefund:  int64(params.SstoreSetGasEIP2200 - warm),
			postRefund: int64(params.StorageWriteAmsterdam), postStateRefund: stateSet},
	}
	for _, block := range []int64{amsterdamBlock - 1, amsterdamBlock, amsterdamBlock + 1} {
		for _, tc := range cases {
			want, wantRefund, wantStateRefund := tc.post, tc.postRefund, tc.postStateRefund
			if block < amsterdamBlock {
				want, wantRefund, wantStateRefund = tc.pre, tc.preRefund, 0
			}
			gas, refund, stateRefund := runStorageGas(t, &cfg, big.NewInt(block), tc)
			if gas != want {
				t.Errorf("block %d, %s: gas %v, want %v", block, tc.name, gas, want)
			}
			if refund != wantRefund {
				t.Errorf("block %d, %s: refund %d, want %d", block, tc.name, refund, wantRefund)
			}
			if stateRefund != wantStateRefund {
				t.Errorf("block %d, %s: state-gas refund %d, want %d", block, tc.name, stateRefund, wantStateRefund)
			}
		}
	}
}

func runStorageGas(t *testing.T, cfg *params.ChainConfig, block *big.Int, tc storageGasCase) (GasCosts, int64, uint64) {
	t.Helper()

	addr := common.Address{0xaa}
	slot := common.BigToHash(big.NewInt(1))

	statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	statedb.CreateAccount(addr)
	if tc.original != (common.Hash{}) {
		statedb.SetState(addr, slot, tc.original)
		statedb.Finalise(params.Rules{})
	}
	if tc.current != tc.original {
		statedb.SetState(addr, slot, tc.current)
	}
	if tc.warm {
		statedb.AddSlotToAccessList(addr, slot)
	}
	evm := NewEVM(BlockContext{BlockNumber: block, Time: 1, Random: &common.Hash{}, CostPerStateByte: params.CostPerStateByte},
		statedb, cfg, Config{})
	contract := NewContract(common.Address{}, addr, uint256.NewInt(0), NewGasBudget(1_000_000, 0), nil)

	stack := newstack()
	if tc.op == SSTORE {
		stack.push(new(uint256.Int).SetBytes(tc.value.Bytes()))
	}
	stack.push(new(uint256.Int).SetBytes(slot.Bytes()))

	refundBefore := statedb.GetRefund()
	stateBefore := contract.Gas.StateGas
	gas, err := evm.table[tc.op].dynamicGas(evm, contract, stack, NewMemory(), 0)
	if err != nil {
		t.Fatalf("block %v, %s: %v", block, tc.name, err)
	}
	return gas, int64(statedb.GetRefund()) - int64(refundBefore), contract.Gas.StateGas - stateBefore
}

func newPIP88StateGasEVM(t *testing.T, original, current common.Hash, warm bool, gas uint64) (*EVM, *Contract, *state.StateDB) {
	t.Helper()

	addr := common.Address{0xaa}
	slot := common.BigToHash(big.NewInt(1))
	statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	statedb.CreateAccount(addr)
	if original != (common.Hash{}) {
		statedb.SetState(addr, slot, original)
		statedb.Finalise(params.Rules{})
	}
	if current != original {
		statedb.SetState(addr, slot, current)
	}
	if warm {
		statedb.AddSlotToAccessList(addr, slot)
	}
	evm := NewEVM(BlockContext{BlockNumber: big.NewInt(0), Time: 1, Random: &common.Hash{}, CostPerStateByte: params.CostPerStateByte},
		statedb, params.MergedTestChainConfig, Config{})
	return evm, NewContract(common.Address{}, addr, uint256.NewInt(0), NewGasBudget(gas, 0), nil), statedb
}

func pip88StateGasSStore(evm *EVM, contract *Contract, value common.Hash) (GasCosts, error) {
	stack := newstack()
	stack.push(new(uint256.Int).SetBytes(value.Bytes()))
	stack.push(new(uint256.Int).SetBytes(common.BigToHash(big.NewInt(1)).Bytes()))
	return gasSStorePIP88StateGas(evm, contract, stack, NewMemory(), 0)
}

func TestSStorePIP88StateGasGuards(t *testing.T) {
	t.Parallel()

	v42, v99 := common.BigToHash(big.NewInt(0x42)), common.BigToHash(big.NewInt(0x99))
	coldAccess := params.ColdSstoreCostPIP88 + params.WarmStorageReadCostEIP2929

	evm, contract, _ := newPIP88StateGasEVM(t, v42, v42, true, 1_000_000)
	evm.readOnly = true
	if _, err := pip88StateGasSStore(evm, contract, v99); err != ErrWriteProtection {
		t.Errorf("read-only: got %v, want ErrWriteProtection", err)
	}

	evm, contract, _ = newPIP88StateGasEVM(t, v42, v42, true, params.SstoreSentryGasEIP2200)
	if _, err := pip88StateGasSStore(evm, contract, v99); err == nil {
		t.Error("execution gas at the sentry: expected an error")
	}
	evm, contract, _ = newPIP88StateGasEVM(t, v42, v42, true, params.SstoreSentryGasEIP2200+1)
	if _, err := pip88StateGasSStore(evm, contract, v99); err != nil {
		t.Errorf("warm slot one gas above the sentry: %v", err)
	}

	for _, gas := range []uint64{params.ColdSstoreCostPIP88, coldAccess - 1} {
		evm, contract, statedb := newPIP88StateGasEVM(t, v42, v42, false, gas)
		if _, err := pip88StateGasSStore(evm, contract, v99); err == nil {
			t.Errorf("gas %d, cold access not covered: expected an error", gas)
		}
		if _, ok := statedb.SlotInAccessList(contract.Address(), common.BigToHash(big.NewInt(1))); ok {
			t.Errorf("gas %d, cold access not covered: slot was warmed", gas)
		}
	}
	evm, contract, statedb := newPIP88StateGasEVM(t, v42, v42, false, coldAccess)
	if _, err := pip88StateGasSStore(evm, contract, v99); err != nil {
		t.Errorf("cold access covered: %v", err)
	}
	if _, ok := statedb.SlotInAccessList(contract.Address(), common.BigToHash(big.NewInt(1))); !ok {
		t.Error("cold access covered: slot not warmed")
	}
}

func TestSStorePIP88StateGasRecreateRefund(t *testing.T) {
	t.Parallel()

	v42, v99 := common.BigToHash(big.NewInt(0x42)), common.BigToHash(big.NewInt(0x99))
	evm, contract, statedb := newPIP88StateGasEVM(t, v42, common.Hash{}, true, 1_000_000)
	statedb.AddRefund(params.SstoreClearsScheduleRefundPIP88)
	gas, err := pip88StateGasSStore(evm, contract, v99)
	if err != nil {
		t.Fatal(err)
	}
	if gas.ExecutionGas != params.WarmStorageReadCostEIP2929 || statedb.GetRefund() != 0 {
		t.Errorf("recreate: gas %v, refund %d, want %d and 0", gas, statedb.GetRefund(), params.WarmStorageReadCostEIP2929)
	}
}
