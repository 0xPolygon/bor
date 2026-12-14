package ethapi

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/internal/ethapi/override"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

func TestSimulationLogBudget(t *testing.T) {
	var budget simulationLogBudget
	for range maxSimulateLogs {
		require.True(t, budget.reserve(0, 0))
	}
	require.False(t, budget.reserve(0, 0))
	require.False(t, budget.reserve(0, 0))
	var limit *clientLimitExceededError
	require.ErrorAs(t, budget.err, &limit)

	budget = simulationLogBudget{}
	data := (maxSimulateLogBytes - 1024 - 4*68) / 2
	require.True(t, budget.reserve(4, data))
	require.EqualValues(t, maxSimulateLogBytes, budget.bytes)
	require.False(t, budget.reserve(0, 0))
	budget = simulationLogBudget{}
	require.False(t, budget.reserve(4, data+1))
	require.False(t, budget.reserve(0, 0), "a rejected log must leave the request exhausted")

	log := types.Log{Topics: make([]common.Hash, 4), Data: make([]byte, 1024),
		BlockNumber: math.MaxUint64, BlockTimestamp: math.MaxUint64, TxIndex: math.MaxUint, Index: math.MaxUint}
	encoded, err := json.Marshal(log)
	require.NoError(t, err)
	budget = simulationLogBudget{}
	require.True(t, budget.reserve(len(log.Topics), len(log.Data)))
	require.LessOrEqual(t, uint64(len(encoded)), budget.bytes)
}

func TestSimulationLogBudgetTransfersAndReverts(t *testing.T) {
	budget := simulationLogBudget{count: maxSimulateLogs - 1}
	tracer := newTracer(true, 1, 1, common.Hash{}, common.Hash{}, 0)
	stopped := false
	tracer.logBudget, tracer.stop = &budget, func() { stopped = true }
	tracer.onEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, 100000, big.NewInt(1))
	require.Len(t, tracer.Logs(), 1)
	tracer.onExit(0, nil, 0, vm.ErrExecutionReverted, true)
	require.Empty(t, tracer.Logs())
	tracer.reset(common.Hash{}, 1)
	tracer.onEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, 100000, big.NewInt(1))
	require.True(t, stopped)
	require.Empty(t, tracer.Logs())
	require.Error(t, budget.err)
}

func TestSimulateV1LogBudget(t *testing.T) {
	for _, tc := range []struct {
		name                string
		logs, calls, blocks int
		limited             bool
	}{
		{"below", 10, 2, 2, false},
		{"boundary", maxSimulateLogs, 1, 1, false},
		{"one-call", maxSimulateLogs + 1, 1, 1, true},
		{"across-calls", 6000, 2, 1, true},
		{"across-blocks", 6000, 1, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := newAccounts(2)
			genesis := &core.Genesis{Config: params.TestChainConfig, GasLimit: 30000000,
				Alloc: types.GenesisAlloc{accounts[0].addr: {Balance: big.NewInt(params.Ether)}}}
			api := NewBlockChainAPI(newTestBackend(t, 1, genesis, ethash.NewFaker(), func(int, *core.BlockGen) {}))
			code := hexutil.Bytes(append(bytes.Repeat([]byte{byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.LOG0)}, tc.logs), byte(vm.STOP)))
			gas := hexutil.Uint64(5000000)
			opts := simOpts{BlockStateCalls: make([]simBlock, tc.blocks)}
			for i := range opts.BlockStateCalls {
				block := &opts.BlockStateCalls[i]
				block.StateOverrides = &override.StateOverride{accounts[1].addr: {Code: &code}}
				for range tc.calls {
					block.Calls = append(block.Calls, TransactionArgs{From: &accounts[0].addr, To: &accounts[1].addr, Gas: &gas})
				}
			}
			latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
			result, err := api.SimulateV1(context.Background(), opts, &latest)
			if tc.limited {
				var limit *clientLimitExceededError
				require.ErrorAs(t, err, &limit)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				for _, block := range result {
					for _, call := range block.Calls {
						require.Len(t, call.Logs, tc.logs)
					}
				}
			}
		})
	}
}
