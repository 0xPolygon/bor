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
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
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

func TestSimulationLogInterrupt(t *testing.T) {
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	code := []byte{byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.LOG0), byte(vm.STOP)}
	db.SetCode(params.HistoryStorageAddress, code, tracing.CodeChangeUnspecified)
	tr := newTracer(false, 1, 1, common.Hash{}, common.Hash{}, 0)
	ctx := vm.BlockContext{BlockNumber: big.NewInt(1), Transfer: core.Transfer, CanTransfer: core.CanTransfer}
	view := &simulationLogState{StateDB: db, tracer: tr}
	evm := vm.NewEVM(ctx, view, params.TestChainConfig, vm.Config{Tracer: tr.Hooks()})
	budget := simulationLogBudget{count: maxSimulateLogs}
	budget.attach(evm, tr)
	err = core.ProcessParentBlockHashWithError(common.Hash{}, evm)
	require.ErrorIs(t, err, vm.ErrInterrupt)
	var limit *clientLimitExceededError
	require.ErrorAs(t, budget.result(err), &limit)
	require.Empty(t, db.Logs())
	require.Empty(t, tr.Logs())
}

func TestSimulationSystemLogLimit(t *testing.T) {
	genesis := &core.Genesis{Config: params.TestChainConfig, GasLimit: 30000000, Alloc: types.GenesisAlloc{}}
	backend := newTestBackend(t, 1, genesis, ethash.NewFaker(), func(int, *core.BlockGen) {})
	config := *params.MergedTestChainConfig
	config.Bor = nil
	for _, addr := range []common.Address{params.HistoryStorageAddress, params.BeaconRootsAddress, params.WithdrawalQueueAddress, params.ConsolidationQueueAddress} {
		t.Run(addr.Hex(), func(t *testing.T) {
			db, base, err := backend.StateAndHeaderByNumber(t.Context(), rpc.LatestBlockNumber)
			require.NoError(t, err)
			chain := config
			// Isolate the beacon call so a later queue cannot mask a missed error.
			if addr == params.BeaconRootsAddress {
				chain.PragueBlock = nil
			}
			sim := &simulator{b: backend, state: db, base: base, chainConfig: &chain, budget: newGasBudget(backend.RPCGasCap())}
			sim.logBudget.count = maxSimulateLogs
			code := hexutil.Bytes{byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.LOG0), byte(vm.STOP)}
			block := simBlock{StateOverrides: &override.StateOverride{addr: {Code: &code}}}
			result, err := sim.execute(t.Context(), []simBlock{block})
			var limit *clientLimitExceededError
			require.ErrorAs(t, err, &limit)
			require.Nil(t, result)
		})
	}
}

func TestSimulationLogRetention(t *testing.T) {
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	tr := newTracer(false, 1, 1, common.Hash{}, common.Hash{}, 0)
	budget := simulationLogBudget{count: maxSimulateLogs - 1}
	tr.logBudget = &budget
	tr.stop = func() {}
	tr.onEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, 100000, nil)
	view := &simulationLogState{StateDB: db, tracer: tr}
	require.ErrorIs(t, budget.result(vm.ErrExecutionReverted), vm.ErrExecutionReverted)
	view.AddLog(&types.Log{Address: common.Address{1}})
	view.AddLog(&types.Log{Address: common.Address{2}})
	require.Error(t, budget.err)
	require.Len(t, db.Logs(), 1)
	require.Equal(t, common.Address{1}, db.Logs()[0].Address)
	require.Len(t, tr.Logs(), 1)
}

func TestSimulationSystemCallErrors(t *testing.T) {
	genesis := &core.Genesis{Config: params.TestChainConfig, GasLimit: 30000000, Alloc: types.GenesisAlloc{}}
	backend := newTestBackend(t, 1, genesis, ethash.NewFaker(), func(int, *core.BlockGen) {})
	config := *params.MergedTestChainConfig
	config.Bor = nil
	for _, addr := range []common.Address{params.HistoryStorageAddress, params.WithdrawalQueueAddress, params.ConsolidationQueueAddress} {
		t.Run(addr.Hex(), func(t *testing.T) {
			db, base, err := backend.StateAndHeaderByNumber(t.Context(), rpc.LatestBlockNumber)
			require.NoError(t, err)
			sim := &simulator{b: backend, state: db, base: base, chainConfig: &config, budget: newGasBudget(backend.RPCGasCap())}
			code := hexutil.Bytes{byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.REVERT)}
			block := simBlock{StateOverrides: &override.StateOverride{addr: {Code: &code}}}
			result, err := sim.execute(t.Context(), []simBlock{block})
			require.ErrorContains(t, err, vm.ErrExecutionReverted.Error())
			require.Nil(t, result)
		})
	}
}
