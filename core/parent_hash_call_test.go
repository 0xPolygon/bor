package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

func TestProcessParentBlockHashError(t *testing.T) {
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	code := []byte{byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.REVERT)}
	db.SetCode(params.HistoryStorageAddress, code, tracing.CodeChangeUnspecified)
	ctx := vm.BlockContext{BlockNumber: big.NewInt(1), Transfer: Transfer, CanTransfer: CanTransfer}
	evm := vm.NewEVM(ctx, db, params.TestChainConfig, vm.Config{})
	require.ErrorIs(t, ProcessParentBlockHashWithError(common.Hash{}, evm), vm.ErrExecutionReverted)
	// Block processing still treats failure as fatal, unlike RPC simulation.
	require.PanicsWithValue(t, vm.ErrExecutionReverted, func() {
		ProcessParentBlockHash(common.Hash{}, evm)
	})
}
