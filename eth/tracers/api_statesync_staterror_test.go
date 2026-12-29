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

package tracers

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/rpc"
)

// borFaultBackend is a borTestBackend whose states fail every read of the
// poisoned account, like a stale pathdb layer does.
type borFaultBackend struct {
	*borTestBackend
	poison common.Address
}

func (b *borFaultBackend) StateAtBlock(_ context.Context, block *types.Block, _ uint64, _ *state.StateDB, _ bool, _ bool) (*state.StateDB, StateReleaseFunc, error) {
	healthy, err := b.chain.StateAt(block.Root())
	if err != nil {
		return nil, nil, errStateNotFound
	}
	statedb, err := state.NewWithReader(block.Root(), healthy.Database(), &faultReader{Reader: healthy.Reader(), poison: b.poison})
	if err != nil {
		return nil, nil, err
	}
	return statedb, func() {}, nil
}

// StateAtTransaction replays the transactions preceding txIndex on the faulty
// parent state. The poisoned account must not be touched by them.
func (b *borFaultBackend) StateAtTransaction(ctx context.Context, block *types.Block, txIndex int, reexec uint64) (*types.Transaction, vm.BlockContext, *state.StateDB, StateReleaseFunc, error) {
	parent := b.chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	statedb, release, err := b.StateAtBlock(ctx, parent, reexec, nil, true, false)
	if err != nil {
		return nil, vm.BlockContext{}, nil, nil, err
	}
	var (
		signer   = types.MakeSigner(b.chainConfig, block.Number(), block.Time())
		blockCtx = core.NewEVMBlockContext(block.Header(), b.chain, nil)
		evm      = vm.NewEVM(blockCtx, statedb, b.chainConfig, vm.Config{})
	)
	for idx, tx := range block.Transactions() {
		if idx == txIndex {
			return tx, blockCtx, statedb, release, nil
		}
		msg, err := core.TransactionToMessage(tx, signer, block.BaseFee())
		if err != nil {
			return nil, vm.BlockContext{}, nil, nil, err
		}
		statedb.SetTxContext(tx.Hash(), idx)
		if err := replayTx(ctx, replayInput{evm: evm, statedb: statedb, tx: tx, msg: msg}); err != nil {
			return nil, vm.BlockContext{}, nil, nil, fmt.Errorf("replay tx %d: %w", idx, err)
		}
		statedb.Finalise(true)
	}
	return nil, vm.BlockContext{}, nil, nil, fmt.Errorf("transaction index %d out of range", txIndex)
}

// stateSyncCall traces the state-sync transaction of a block, directly or as
// part of the whole block, and returns the error.
type stateSyncCall func(ctx context.Context, api *API, block *types.Block) error

func stateSyncTraceTxCall(ctx context.Context, api *API, block *types.Block) error {
	txs := block.Transactions()
	_, err := api.TraceTransaction(ctx, txs[len(txs)-1].Hash(), callTracerConfig())
	return err
}

func stateSyncTraceBlockCall(ctx context.Context, api *API, block *types.Block) error {
	_, err := api.TraceBlockByNumber(ctx, rpc.BlockNumber(block.NumberU64()), callTracerConfig())
	return err
}

// TestTraceStateSyncTxStateReadError checks that a failed state read while a
// post-Madhugiri state-sync transaction is traced is reported as such. The
// state receiver commits events even when a read fails (a reverted commit is
// not an error), so without the check the trace would silently be wrong.
func TestTraceStateSyncTxStateReadError(t *testing.T) {
	t.Parallel()

	calls := []struct {
		name string
		call stateSyncCall
	}{
		{"TraceTransaction", stateSyncTraceTxCall},
		{"TraceBlockByNumber/callTracer", stateSyncTraceBlockCall},
	}
	poisons := []struct {
		name    string
		poison  common.Address
		healthy bool
	}{
		{"healthy", common.HexToAddress("0xbad0000000000000000000000000000000000bad"), true},
		{"stateReceiver", stateReceiverAddr, false},
		{"target", targetAddr, false},
	}
	for _, c := range calls {
		for _, p := range poisons {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				t.Parallel()

				backend, _, blockNum := newStateSyncTestSetup(t, 3, 2)
				t.Cleanup(backend.chain.Stop)

				block, err := backend.BlockByNumber(t.Context(), rpc.BlockNumber(blockNum))
				if err != nil || block == nil {
					t.Fatalf("block %d: %v", blockNum, err)
				}
				if txs := block.Transactions(); txs[len(txs)-1].Type() != types.StateSyncTxType {
					t.Fatalf("last tx of block %d is not a state-sync tx", blockNum)
				}
				api := NewAPI(&borFaultBackend{borTestBackend: backend, poison: p.poison})
				err = c.call(t.Context(), api, block)
				if p.healthy {
					if err != nil {
						t.Fatalf("healthy state: unexpected error: %v", err)
					}
					return
				}
				if !errors.Is(err, errPoisonedRead) || !errors.Is(err, errStateRead) {
					t.Fatalf("error = %v, want %v wrapped as %v", err, errPoisonedRead, errStateRead)
				}
			})
		}
	}
}
