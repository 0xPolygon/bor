package statefull

import (
	"context"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
)

var tokenAddr = common.HexToAddress("0x0000000000000000000000000000000000002000")

const (
	stateGasPerSlot = params.CostPerStateByte * params.StorageCreationSize
	receiverGas     = 160_000
)

// amsterdamChainConfig runs Chicago, with Amsterdam layered on top when set.
func amsterdamChainConfig(amsterdam bool) *params.ChainConfig {
	cfg := *params.MergedTestChainConfig
	bor := *cfg.Bor
	bor.StateReceiverContract = stateReceiverAddr.Hex()
	cfg.Bor = &bor
	cfg.AmsterdamBlock = nil
	if amsterdam {
		cfg.AmsterdamBlock = new(big.Int)
	}
	return &cfg
}

func evmAt(cfg *params.ChainConfig, statedb vm.StateDB) *vm.EVM {
	header := newTestHeader()
	author := header.Coinbase
	return vm.NewEVM(core.NewEVMBlockContext(header, &stubChainContext{cfg: cfg}, &author), statedb, cfg, vm.Config{})
}

// stateReceiverStub forwards its calldata to token with receiverGas and, when
// the call fails, records it in a new slot, like StateReceiver's failedStateSyncs.
func stateReceiverStub() []byte {
	code := []byte{
		0x36, 0x60, 0x00, 0x60, 0x00, 0x37, // CALLDATACOPY(0, 0, CALLDATASIZE)
		0x60, 0x00, 0x60, 0x00, 0x36, 0x60, 0x00, 0x60, 0x00, // retSize, retOffset, argsSize, argsOffset, value
		0x73, // PUSH20 token
	}
	code = append(code, tokenAddr.Bytes()...)
	code = append(code,
		0x62, byte(receiverGas>>16), byte(receiverGas>>8&0xff), byte(receiverGas&0xff), // PUSH3 receiverGas
		0xf1,       // CALL
		0x60, 0x00, // PUSH1 <ok>, patched below
		0x57,                         // JUMPI
		0x60, 0x01, 0x60, 0x01, 0x55, // SSTORE(1, 1)
		0x5b, 0x00, // ok: JUMPDEST, STOP
	)
	code[len(code)-9] = byte(len(code) - 2)
	return code
}

// tokenStub mimics a bridge deposit: about 50k of execution, then a balance for
// the holder in calldata word 0, a new slot when the holder is new.
func tokenStub() []byte {
	return []byte{
		0x61, 0x07, 0xd0, // PUSH2 2000
		0x5b,                   // loop: JUMPDEST
		0x60, 0x01, 0x90, 0x03, // PUSH1 1, SWAP1, SUB
		0x80, 0x60, 0x03, 0x57, // DUP1, PUSH1 loop, JUMPI
		0x50,                         // POP
		0x60, 0x01, 0x60, 0x00, 0x35, // PUSH1 1, CALLDATALOAD(0)
		0x55, 0x00, // SSTORE, STOP
	}
}

func depositFixture(t *testing.T) *state.StateDB {
	t.Helper()
	return newStateDBWithCode(t, map[common.Address][]byte{stateReceiverAddr: stateReceiverStub(), tokenAddr: tokenStub()})
}

var holder = common.HexToHash("0x1234")

func depositMsg() Callmsg {
	return GetSystemMessage(stateReceiverAddr, holder.Bytes())
}

func requireDeposited(t *testing.T, statedb vm.StateDB, deposited bool) {
	t.Helper()
	balance := statedb.GetState(tokenAddr, holder)
	failed := statedb.GetState(stateReceiverAddr, common.BigToHash(big.NewInt(1)))
	if deposited {
		require.Equal(t, common.BigToHash(big.NewInt(1)), balance, "holder balance")
		require.Equal(t, common.Hash{}, failed, "failed record")
	} else {
		require.Equal(t, common.Hash{}, balance, "holder balance")
		require.Equal(t, common.BigToHash(big.NewInt(1)), failed, "failed record")
	}
}

// A deposit to a new holder commits before Amsterdam and, with the reservoir,
// under Amsterdam; the gas used counts the state gas, for the Austin budget.
func TestStateSyncDepositToNewHolder(t *testing.T) {
	for _, amsterdam := range []bool{false, true} {
		t.Run(map[bool]string{false: "chicago", true: "amsterdam"}[amsterdam], func(t *testing.T) {
			cfg := amsterdamChainConfig(amsterdam)
			statedb := depositFixture(t)
			gasUsed, err := ApplyMessage(context.Background(), depositMsg(), statedb, newTestHeader(), cfg, &stubChainContext{cfg: cfg}, vm.Config{})
			require.NoError(t, err)
			requireDeposited(t, statedb, true)

			want := uint64(0)
			if amsterdam {
				want = stateGasPerSlot
			}
			probe := evmAt(cfg, depositFixture(t))
			msg := depositMsg()
			_, left, err := probe.Call(msg.From(), *msg.To(), msg.Data(), vm.NewGasBudget(msg.Gas(), 1<<40), uint256.NewInt(0))
			require.NoError(t, err)
			require.Equal(t, int64(want), left.UsedStateGas)
			require.Equal(t, left.UsedExecutionGas+want, gasUsed, "gas used must include the state gas")
			t.Logf("deposit gas used %d (state %d)", gasUsed, want)
		})
	}
}

// Without the reservoir, the receiver's gas can't pay for the new slot under
// Amsterdam and the deposit lands in the failed records.
func TestStateSyncDepositToNewHolderNoReservoir(t *testing.T) {
	cfg := amsterdamChainConfig(true)
	statedb := depositFixture(t)
	evm := evmAt(cfg, statedb)
	msg := depositMsg()
	_, _, err := evm.Call(msg.From(), *msg.To(), msg.Data(), vm.NewGasBudget(msg.Gas(), 0), uint256.NewInt(0))
	require.NoError(t, err)
	requireDeposited(t, statedb, false)
}

func TestSystemMessageBudget(t *testing.T) {
	pre := evmAt(amsterdamChainConfig(false), newStateDBWithCode(t, nil))
	require.Equal(t, vm.NewGasBudget(params.MaxTxGas, 0), systemMessageBudget(pre, params.MaxTxGas))

	evm := evmAt(amsterdamChainConfig(true), newStateDBWithCode(t, nil))
	require.Equal(t, vm.NewGasBudget(params.MaxTxGas, systemMessageStateSlots*stateGasPerSlot), systemMessageBudget(evm, params.MaxTxGas))

	evm.Context.CostPerStateByte *= 2
	require.Equal(t, vm.NewGasBudget(7, 2*systemMessageStateSlots*stateGasPerSlot), systemMessageBudget(evm, 7))
}

// sstoreLoop stores 1 into slots 1..n.
func sstoreLoop(n byte) []byte {
	// PUSH1 n; JUMPDEST(2); DUP1; PUSH1 1; SWAP1; SSTORE; PUSH1 1; SWAP1; SUB; DUP1; PUSH1 2; JUMPI; STOP
	return []byte{0x60, n, 0x5b, 0x80, 0x60, 0x01, 0x90, 0x55, 0x60, 0x01, 0x90, 0x03, 0x80, 0x60, 0x02, 0x57, 0x00}
}

// Slots past the reservoir are paid from execution gas, as before Amsterdam.
func TestSystemMessageReservoirIsBounded(t *testing.T) {
	cfg := amsterdamChainConfig(true)
	evm := evmAt(cfg, newStateDBWithCode(t, map[common.Address][]byte{stateReceiverAddr: sstoreLoop(100)}))
	msg := GetSystemMessage(stateReceiverAddr, nil)
	budget := systemMessageBudget(evm, msg.Gas())

	_, left, err := evm.Call(msg.From(), *msg.To(), msg.Data(), budget, uint256.NewInt(0))
	require.NoError(t, err)
	require.Equal(t, int64(100*stateGasPerSlot), left.UsedStateGas)
	require.Equal(t, uint64(100-systemMessageStateSlots)*stateGasPerSlot, left.Spilled)
}

// storeWord0 stores calldata word 0 into slot 0.
var storeWord0 = []byte{0x60, 0x00, 0x35, 0x60, 0x00, 0x55, 0x00}

// From Amsterdam each message's writes are committed before the next, so a sync
// that clears a slot an earlier sync in the block created reports sane gas.
// Before Amsterdam successful messages stay uncommitted, as they always have.
func TestSystemMessagesFinalisedFromAmsterdam(t *testing.T) {
	for _, amsterdam := range []bool{false, true} {
		t.Run(map[bool]string{false: "chicago", true: "amsterdam"}[amsterdam], func(t *testing.T) {
			cfg := amsterdamChainConfig(amsterdam)
			statedb := newStateDBWithCode(t, map[common.Address][]byte{stateReceiverAddr: storeWord0})
			one := common.BigToHash(big.NewInt(1))

			_, err := ApplyMessage(context.Background(), GetSystemMessage(stateReceiverAddr, one.Bytes()), statedb, newTestHeader(), cfg, &stubChainContext{cfg: cfg}, vm.Config{})
			require.NoError(t, err)
			committed := statedb.GetCommittedState(stateReceiverAddr, common.Hash{})
			if amsterdam {
				require.Equal(t, one, committed)
			} else {
				require.Equal(t, common.Hash{}, committed)
			}

			gasUsed, err := ApplyMessage(context.Background(), GetSystemMessage(stateReceiverAddr, common.Hash{}.Bytes()), statedb, newTestHeader(), cfg, &stubChainContext{cfg: cfg}, vm.Config{})
			require.NoError(t, err)
			require.Less(t, gasUsed, uint64(100_000))
			require.Equal(t, common.Hash{}, statedb.GetState(stateReceiverAddr, common.Hash{}))
		})
	}
}

// ApplyBorMessage, which the state-sync trace replay uses, finalises the same way.
func TestApplyBorMessageFinalisedFromAmsterdam(t *testing.T) {
	one := common.BigToHash(big.NewInt(1))
	for _, amsterdam := range []bool{false, true} {
		statedb := newStateDBWithCode(t, map[common.Address][]byte{stateReceiverAddr: storeWord0})
		result, err := ApplyBorMessage(evmAt(amsterdamChainConfig(amsterdam), statedb), GetSystemMessage(stateReceiverAddr, one.Bytes()))
		require.NoError(t, err)
		require.NoError(t, result.Err)
		want := common.Hash{}
		if amsterdam {
			want = one
		}
		require.Equal(t, want, statedb.GetCommittedState(stateReceiverAddr, common.Hash{}), "amsterdam=%v", amsterdam)
	}
}
