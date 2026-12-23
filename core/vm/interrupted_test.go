package vm

import (
	"math/big"
	"sync/atomic"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// Interrupted stays true once any frame was cut, even after the shared
// interrupt flag is cleared, on both interpreter loops.
func TestEVMInterruptedIsSticky(t *testing.T) {
	t.Parallel()

	for name, switchDispatch := range map[string]bool{"table": false, "switch": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
			require.NoError(t, err)

			target := common.HexToAddress("0x1000")
			st.SetCode(target, []byte{byte(PUSH1), 1, byte(POP), byte(STOP)}, tracing.CodeChangeUnspecified)

			evm := NewEVM(BlockContext{
				CanTransfer: func(StateDB, common.Address, *uint256.Int) bool { return true },
				Transfer:    func(StateDB, common.Address, common.Address, *uint256.Int) {},
				BlockNumber: big.NewInt(1),
				Difficulty:  big.NewInt(0),
				BaseFee:     big.NewInt(0),
				Random:      &common.Hash{},
			}, st, params.MergedTestChainConfig, Config{EnableEVMSwitchDispatch: switchDispatch})
			interrupt := new(atomic.Bool)
			evm.SetInterrupt(interrupt)

			call := func() error {
				_, _, err := evm.Call(common.Address{}, target, nil, 100_000, new(uint256.Int))
				return err
			}

			require.NoError(t, call())
			require.False(t, evm.Interrupted())

			interrupt.Store(true)
			require.ErrorIs(t, call(), ErrInterrupt)
			require.True(t, evm.Interrupted())

			interrupt.Store(false)
			require.NoError(t, call())
			require.True(t, evm.Interrupted())
		})
	}
}
