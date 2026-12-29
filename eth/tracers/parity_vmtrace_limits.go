// Copyright 2024 The go-ethereum Authors
// This file is part of the go-ethereum library.

package tracers

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
)

// Default per-request caps on what the vmTrace tracers retain until the
// response is built: memory regions (about twice that as hex JSON), per-op
// records and frame code. Regions recorded at call opcodes also count against
// a tighter cap of their own. At roughly 170 bytes per op the total cap fits
// about 6M ops, which covers typical full-block replays; a full block of dense
// cheap opcodes can exceed it. Trace nodes that serve those raise
// rpc.vmtrace.maxmem, and the error names the cap that ran out.
const (
	DefaultVMTraceMaxCallMemBytes = 16 << 20
	DefaultVMTraceMaxMemBytes     = 1 << 30
)

// vmTraceOpBytes approximates the heap one recorded op retains besides its idx
// and push strings: the vmTraceOp (64) and vmTraceEx (48) allocations plus its
// slot in the frame's Ops slice, rounded up for slice growth.
const vmTraceOpBytes = 128

// vmTraceStringBytes is the string header charged for each retained string.
const vmTraceStringBytes = 16

var (
	errVMTraceMemLimit      = errors.New("vmTrace retained memory exceeds size limit")
	errVMTraceCallMemLimit  = fmt.Errorf("%w (rpc.vmtrace.maxcallmem)", errVMTraceMemLimit)
	errVMTraceTotalMemLimit = fmt.Errorf("%w (rpc.vmtrace.maxmem)", errVMTraceMemLimit)
)

// vmTraceBudget is shared by every vmTrace tracer created for one request. A
// zero cap means the default.
type vmTraceBudget struct {
	callCap  uint64
	totalCap uint64
	total    atomic.Uint64
	calls    atomic.Uint64
}

func newVMTraceBudget(callCap, totalCap uint64) *vmTraceBudget {
	return &vmTraceBudget{callCap: callCap, totalCap: totalCap}
}

func (b *vmTraceBudget) caps() (callCap, totalCap uint64) {
	callCap, totalCap = b.callCap, b.totalCap
	if callCap == 0 {
		callCap = DefaultVMTraceMaxCallMemBytes
	}
	if totalCap == 0 {
		totalCap = DefaultVMTraceMaxMemBytes
	}
	return callCap, totalCap
}

// reserve charges n bytes and returns the error of the cap it exceeds, if any.
func (b *vmTraceBudget) reserve(call bool, n uint64) error {
	callCap, totalCap := b.caps()
	if n > totalCap {
		return errVMTraceTotalMemLimit
	}
	if call {
		if n > callCap || b.calls.Add(n) > callCap {
			return errVMTraceCallMemLimit
		}
	}
	if b.total.Add(n) > totalCap {
		return errVMTraceTotalMemLimit
	}
	return nil
}

// newVMTraceBudget returns a fresh request budget with the backend's caps.
func (api *API) newVMTraceBudget() *vmTraceBudget {
	return newVMTraceBudget(api.backend.RPCVMTraceMemLimits())
}

// withVMTraceBudget returns config with a fresh request-scoped vmTrace budget.
// It is attached whatever the tracer is, since the vmTrace tracer can also run as
// a mux child; tracers that don't consume it ignore it.
func (api *API) withVMTraceBudget(config *TraceConfig) *TraceConfig {
	var cp TraceConfig
	if config != nil {
		cp = *config
	}
	cp.vmBudget = api.newVMTraceBudget()
	return &cp
}

// usesVMTrace reports whether tracer is the vmTrace tracer, directly or as a
// (nested) mux child.
func usesVMTrace(tracer *string, tracerConfig json.RawMessage) bool {
	if tracer == nil {
		return false
	}
	switch *tracer {
	case vmTraceName:
		return true
	case "muxTracer":
		return muxUsesVMTrace(tracerConfig)
	}
	return false
}

func muxUsesVMTrace(tracerConfig json.RawMessage) bool {
	// A config that doesn't parse fails tracer construction anyway.
	var children map[string]json.RawMessage
	if json.Unmarshal(tracerConfig, &children) != nil {
		return false
	}
	for name, cfg := range children {
		if usesVMTrace(&name, cfg) {
			return true
		}
	}
	return false
}

// withTxVMTraceBudget returns a copy of txctx carrying budget. Block and batch
// requests hand in a shared budget; a single call gets its own, still shared by
// every vmTrace tracer it builds (e.g. nested mux children).
func (api *API) withTxVMTraceBudget(txctx *Context, budget *vmTraceBudget) *Context {
	if budget == nil {
		budget = api.newVMTraceBudget()
	}
	c := *txctx
	c.vmBudget = budget
	return &c
}

// reserveMem charges a recorded memory region against the request budget and
// stops tracing when it is exhausted.
func (t *parityVMTracer) reserveMem(op vm.OpCode, size uint64) bool {
	return t.charge(vmTraceIsCall(op), size)
}

// reserveRecord charges retained op records and frame code against the total
// budget only.
func (t *parityVMTracer) reserveRecord(size uint64) bool {
	return t.charge(false, size)
}

func (t *parityVMTracer) charge(call bool, size uint64) bool {
	if t.budget == nil {
		t.budget = new(vmTraceBudget)
	}
	if err := t.budget.reserve(call, size); err != nil {
		t.Stop(err)
		return false
	}
	return true
}

// vmTraceStopState records why tracing stopped. The first reason wins, so a
// timeout firing after the budget ran out can't replace errVMTraceMemLimit.
type vmTraceStopState struct {
	mu     sync.Mutex
	reason error
}

func (s *vmTraceStopState) set(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reason == nil {
		s.reason = err
	}
}

func (s *vmTraceStopState) get() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// vmTraceOpRecordBytes is what one recorded op retains, push values excluded
// (they are charged once the op is finalized).
func vmTraceOpRecordBytes(op *vmTraceOp, store *vmTraceSto) uint64 {
	n := uint64(vmTraceOpBytes + len(op.Idx))
	if store != nil {
		n += 2*vmTraceStringBytes + uint64(len(store.Key)+len(store.Val))
	}
	return n
}

func vmTraceIsCall(op vm.OpCode) bool {
	switch op {
	case vm.CALL, vm.CALLCODE, vm.DELEGATECALL, vm.STATICCALL:
		return true
	}
	return false
}

// vmTraceCopyRegion copies mem[off:off+size], zero-padding past the end of mem.
func vmTraceCopyRegion(mem []byte, off, size uint64) []byte {
	data := make([]byte, size)
	n := uint64(len(mem))
	copy(data, mem[min(off, n):min(off+size, n)])
	return data
}

// vmTraceStoreOf returns an SSTORE's key and value, read while its operands are
// still on the stack, or nil for any other op.
func vmTraceStoreOf(op vm.OpCode, scope tracing.OpContext) *vmTraceSto {
	if op != vm.SSTORE {
		return nil
	}
	data := scope.StackData()
	n := len(data)
	if n < 2 {
		return nil
	}
	return &vmTraceSto{
		Key: hexutil.EncodeBig(data[n-1].ToBig()),
		Val: hexutil.EncodeBig(data[n-2].ToBig()),
	}
}
