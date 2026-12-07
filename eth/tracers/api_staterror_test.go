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
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
)

// errPoisonedRead is returned by faultReader for every read of the poisoned
// account.
var errPoisonedRead = errors.New("poisoned state read")

// faultReader wraps a state.Reader and fails every read of one account, like
// a stale pathdb layer does.
type faultReader struct {
	state.Reader
	poison common.Address
}

func (r *faultReader) Account(addr common.Address) (*types.StateAccount, error) {
	if addr == r.poison {
		return nil, errPoisonedRead
	}
	return r.Reader.Account(addr)
}

func (r *faultReader) Storage(addr common.Address, slot common.Hash) (common.Hash, error) {
	if addr == r.poison {
		return common.Hash{}, errPoisonedRead
	}
	return r.Reader.Storage(addr, slot)
}

// faultBackend hands out states whose reads of the poisoned account fail.
// StateAtTransaction only supports the first transaction of a block, so the
// traced transaction itself runs on the faulty state.
type faultBackend struct {
	*testBackend
	poison common.Address
}

func (b *faultBackend) StateAtBlock(_ context.Context, block *types.Block, _ uint64, _ *state.StateDB, _ bool, _ bool) (*state.StateDB, StateReleaseFunc, error) {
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

func (b *faultBackend) StateAtTransaction(ctx context.Context, block *types.Block, txIndex int, reexec uint64) (*types.Transaction, vm.BlockContext, *state.StateDB, StateReleaseFunc, error) {
	if txIndex != 0 {
		return nil, vm.BlockContext{}, nil, nil, errors.New("faultBackend only replays to tx 0")
	}
	parent := b.chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	statedb, release, err := b.StateAtBlock(ctx, parent, reexec, nil, true, false)
	if err != nil {
		return nil, vm.BlockContext{}, nil, nil, err
	}
	return block.Transactions()[0], core.NewEVMBlockContext(block.Header(), b.chain, nil), statedb, release, nil
}

// stateErrorEnv is a one block chain: the sender (nonce 5) calls a contract
// that reads the balance of an otherwise untouched account. The call succeeds
// on a healthy state.
type stateErrorEnv struct {
	backend   *testBackend
	sender    common.Address
	untouched common.Address
	reader    common.Address
	tx        *types.Transaction
	block     *types.Block
}

func newStateErrorEnv(t *testing.T) *stateErrorEnv {
	t.Helper()
	return newStateErrorEnvTxs(t, 1)
}

// newStateErrorEnvTxs is newStateErrorEnv with txs identical calls of the
// sender in block 1. env.tx is the last of them.
func newStateErrorEnvTxs(t *testing.T, txs int) *stateErrorEnv {
	t.Helper()
	key, _ := crypto.GenerateKey()
	env := &stateErrorEnv{
		sender:    crypto.PubkeyToAddress(key.PublicKey),
		untouched: common.HexToAddress("0xbad0000000000000000000000000000000000bad"),
		reader:    common.HexToAddress("0x00000000000000000000000000000000000ba1a0"),
	}
	// BALANCE(untouched); POP; STOP
	code := append([]byte{byte(vm.PUSH20)}, env.untouched.Bytes()...)
	code = append(code, byte(vm.BALANCE), byte(vm.POP), byte(vm.STOP))
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			env.sender:    {Balance: big.NewInt(params.Ether), Nonce: 5},
			env.untouched: {Balance: big.NewInt(7)},
			env.reader:    {Code: code},
		},
	}
	signer := types.LatestSigner(params.TestChainConfig)
	env.backend = newTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		for range txs {
			tx, err := types.SignTx(types.NewTx(&types.LegacyTx{
				Nonce:    b.TxNonce(env.sender),
				To:       &env.reader,
				Gas:      100_000,
				GasPrice: b.BaseFee(),
			}), signer, key)
			if err != nil {
				t.Fatalf("sign tx: %v", err)
			}
			b.AddTx(tx)
		}
	})
	t.Cleanup(env.backend.teardown)
	env.block = env.backend.chain.GetBlockByNumber(1)
	env.tx = env.block.Transactions()[txs-1]
	return env
}

// callAPI runs one tracing entry point and returns its error.
type callAPI func(t *testing.T, api *API, env *stateErrorEnv) error

func traceTxCall(t *testing.T, api *API, env *stateErrorEnv) error {
	_, err := api.TraceTransaction(t.Context(), env.tx.Hash(), nil)
	return err
}

func traceBlockCall(tracer string) callAPI {
	return func(t *testing.T, api *API, env *stateErrorEnv) error {
		_, err := api.TraceBlockByNumber(t.Context(), rpc.BlockNumber(1), &TraceConfig{Tracer: &tracer})
		return err
	}
}

func intermediateRootsCall(t *testing.T, api *API, env *stateErrorEnv) error {
	_, err := api.IntermediateRoots(t.Context(), env.block.Hash(), nil)
	return err
}

func stdTraceToFileCall(t *testing.T, api *API, env *stateErrorEnv) error {
	files, err := api.StandardTraceBlockToFile(t.Context(), env.block.Hash(), nil)
	for _, f := range files {
		t.Cleanup(func() { os.Remove(f) })
	}
	return err
}

func traceCallCall(t *testing.T, api *API, env *stateErrorEnv) error {
	args := ethapi.TransactionArgs{From: &env.sender, To: &env.reader, Gas: (*hexutil.Uint64)(new(uint64))}
	*args.Gas = 100_000
	_, err := api.TraceCall(t.Context(), args, rpc.BlockNumberOrHashWithNumber(1), nil)
	return err
}

// jsTracer is evaluated as JS code, so traceBlock takes the parallel path.
const jsTracer = "{data: [], fault: function(log) {}, step: function(log) {}, result: function() { return this.data; }}"

// TestTraceStateReadError checks that a failed state read is reported by every
// replay path, both when it turns into a misleading transaction error (the
// sender reads as empty: "nonce too high") and when the transaction would
// still succeed (BALANCE of an untouched account), which would otherwise yield
// a silently wrong result.
func TestTraceStateReadError(t *testing.T) {
	t.Parallel()

	calls := []struct {
		name string
		call callAPI
	}{
		{"TraceTransaction", traceTxCall},
		{"TraceBlockByNumber/callTracer", traceBlockCall("callTracer")},
		{"TraceBlockByNumber/js", traceBlockCall(jsTracer)},
		{"IntermediateRoots", intermediateRootsCall},
		{"StandardTraceBlockToFile", stdTraceToFileCall},
		{"TraceCall", traceCallCall},
	}
	poisons := []struct {
		name   string
		poison func(env *stateErrorEnv) common.Address
	}{
		{"sender", func(env *stateErrorEnv) common.Address { return env.sender }},
		{"untouched", func(env *stateErrorEnv) common.Address { return env.untouched }},
	}
	for _, c := range calls {
		for _, p := range poisons {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				t.Parallel()

				env := newStateErrorEnv(t)
				if err := c.call(t, NewAPI(env.backend), env); err != nil {
					t.Fatalf("healthy state: unexpected error: %v", err)
				}
				api := NewAPI(&faultBackend{testBackend: env.backend, poison: p.poison(env)})
				err := c.call(t, api, env)
				if !errors.Is(err, errPoisonedRead) || !errors.Is(err, errStateRead) {
					t.Fatalf("error = %v, want %v wrapped as %v", err, errPoisonedRead, errStateRead)
				}
				if errors.Is(err, core.ErrNonceTooHigh) {
					t.Fatalf("state read error reported as nonce error: %v", err)
				}
			})
		}
	}
}

// TestTraceGenuineNonceError checks that a real nonce error on a healthy state
// is still reported as such.
func TestTraceGenuineNonceError(t *testing.T) {
	t.Parallel()

	env := newStateErrorEnv(t)
	key, _ := crypto.GenerateKey()
	bad, err := types.SignTx(types.NewTx(&types.LegacyTx{
		Nonce:    100,
		To:       &env.reader,
		Gas:      100_000,
		GasPrice: env.block.BaseFee(),
	}), types.LatestSigner(params.TestChainConfig), key)
	if err != nil {
		t.Fatalf("sign tx: %v", err)
	}
	block := types.NewBlockWithHeader(env.block.Header()).WithBody(types.Body{Transactions: []*types.Transaction{bad}})
	blob, err := rlp.EncodeToBytes(block)
	if err != nil {
		t.Fatalf("encode block: %v", err)
	}
	_, err = NewAPI(env.backend).TraceBlock(t.Context(), blob, nil)
	if !errors.Is(err, core.ErrNonceTooHigh) {
		t.Fatalf("error = %v, want %v", err, core.ErrNonceTooHigh)
	}
	if errors.Is(err, errStateRead) {
		t.Fatalf("nonce error reported as state read error: %v", err)
	}
}

// TestStandardTraceBlockToFileReplayError checks that a state read error in
// the un-traced replay of the transactions preceding the requested one is
// reported as such, not as the transaction error it causes.
func TestStandardTraceBlockToFileReplayError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		poison func(env *stateErrorEnv) common.Address // nil: healthy state
	}{
		{name: "healthy"},
		{name: "sender", poison: func(env *stateErrorEnv) common.Address { return env.sender }},
		{name: "untouched", poison: func(env *stateErrorEnv) common.Address { return env.untouched }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := newStateErrorEnvTxs(t, 2) // env.tx is the second transaction
			var backend Backend = env.backend
			if tt.poison != nil {
				backend = &faultBackend{testBackend: env.backend, poison: tt.poison(env)}
			}
			files, err := NewAPI(backend).StandardTraceBlockToFile(t.Context(), env.block.Hash(), &StdTraceConfig{TxHash: env.tx.Hash()})
			for _, f := range files {
				t.Cleanup(func() { os.Remove(f) })
			}
			if tt.poison == nil {
				if err != nil {
					t.Fatalf("healthy state: unexpected error: %v", err)
				}
				if len(files) != 1 {
					t.Fatalf("traced %d transactions, want 1", len(files))
				}
				return
			}
			if !errors.Is(err, errPoisonedRead) || !errors.Is(err, errStateRead) {
				t.Fatalf("error = %v, want %v wrapped as %v", err, errPoisonedRead, errStateRead)
			}
			if errors.Is(err, core.ErrNonceTooHigh) {
				t.Fatalf("state read error reported as nonce error: %v", err)
			}
			if len(files) != 0 {
				t.Fatalf("traced %d transactions after a failed replay, want 0", len(files))
			}
		})
	}
}
