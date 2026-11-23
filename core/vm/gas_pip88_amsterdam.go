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
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
)

// enablePIP88Amsterdam keeps PIP-88's storage pricing once Amsterdam is layered
// onto a PIP-88 table. Polygon Erigon has to mirror this schedule.
func enablePIP88Amsterdam(jt *JumpTable) {
	jt[SLOAD].dynamicGas = gasSLoadPIP88
	jt[SSTORE].dynamicGas = gasSStorePIP88StateGas
}

// gasSStorePIP88StateGas is PIP-88's SSTORE schedule (cold surcharge, reset cost
// and refunds) with slot creation metered as in EIP-8037: STORAGE_WRITE in
// execution gas plus the new slot's bytes in state gas, in place of the 20000
// SSTORE_SET.
func gasSStorePIP88StateGas(evm *EVM, contract *Contract, stack *Stack, mem *Memory, memorySize uint64) (GasCosts, error) {
	if evm.readOnly {
		return GasCosts{}, ErrWriteProtection
	}
	if contract.Gas.ExecutionGas <= params.SstoreSentryGasEIP2200 {
		return GasCosts{}, errors.New("not enough gas for reentrancy sentry")
	}
	var (
		y, x = stack.back(1), stack.peek()
		slot = common.Hash(x.Bytes32())
		cold = uint64(0)
	)
	_, slotPresent := evm.StateDB.SlotInAccessList(contract.Address(), slot)
	if !slotPresent {
		cold = params.ColdSstoreCostPIP88
	}
	access := cold + params.WarmStorageReadCostEIP2929
	// Read the slot only once the caller can pay the cheapest charge for it,
	// cold surcharge plus warm read (3040 cold, 100 warm), as EIP-8037 gates on
	// its full access cost. Hampi's PIP-88 gate uses the surcharge alone (2940).
	// Gas is the same either way, but under Amsterdam the read decides what the
	// block access list records, so other clients have to gate at this value.
	if contract.Gas.ExecutionGas < access {
		return GasCosts{}, errors.New("not enough gas for slot access")
	}
	if !slotPresent {
		evm.StateDB.AddSlotToAccessList(contract.Address(), slot)
	}
	value := common.Hash(y.Bytes32())
	current, original := evm.StateDB.GetStateAndCommittedState(contract.Address(), slot)

	if current == value { // noop (1)
		return GasCosts{ExecutionGas: access}, nil
	}
	if original == current {
		return sstoreFirstWritePIP88StateGas(evm, original, value, cold, access), nil
	}
	sstoreDirtyRefundsPIP88StateGas(evm, contract, original, current, value)
	return GasCosts{ExecutionGas: access}, nil // dirty update (2.2)
}

func sstoreFirstWritePIP88StateGas(evm *EVM, original, value common.Hash, cold, access uint64) GasCosts {
	if original == (common.Hash{}) { // create slot (2.1.1)
		return GasCosts{
			ExecutionGas: access + params.StorageWriteAmsterdam,
			StateGas:     params.StorageCreationSize * evm.Context.CostPerStateByte,
		}
	}
	if value == (common.Hash{}) { // delete slot (2.1.2b)
		evm.StateDB.AddRefund(params.SstoreClearsScheduleRefundPIP88)
	}
	return GasCosts{ExecutionGas: cold + (params.SstoreResetGasEIP2200 - params.ColdSstoreCostPIP88)} // write existing slot (2.1.2)
}

func sstoreDirtyRefundsPIP88StateGas(evm *EVM, contract *Contract, original, current, value common.Hash) {
	if original != (common.Hash{}) {
		if current == (common.Hash{}) { // recreate slot (2.2.1.1)
			evm.StateDB.SubRefund(params.SstoreClearsScheduleRefundPIP88)
		} else if value == (common.Hash{}) { // delete slot (2.2.1.2)
			evm.StateDB.AddRefund(params.SstoreClearsScheduleRefundPIP88)
		}
	}
	if original != value {
		return
	}
	if original == (common.Hash{}) { // reset to original inexistent slot (2.2.2.1)
		contract.Gas.RefundState(params.StorageCreationSize * evm.Context.CostPerStateByte)
		evm.StateDB.AddRefund(params.StorageWriteAmsterdam)
		return
	}
	// reset to original existing slot (2.2.2.2)
	evm.StateDB.AddRefund((params.SstoreResetGasEIP2200 - params.ColdSstoreCostPIP88) - params.WarmStorageReadCostEIP2929)
}
