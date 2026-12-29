package ethapi

import (
	"sync/atomic"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

const (
	maxSimulateLogs     = 10000
	maxSimulateLogBytes = 16 * 1024 * 1024
)

// simulationLogBudget bounds log collection across the entire request, including
// synthetic transfers and reverted calls. Reverts don't refund collection work.
type simulationLogBudget struct {
	count int
	bytes uint64
	err   error
}

func (b *simulationLogBudget) reserve(topics, data int) bool {
	if b.err != nil {
		return false
	}
	// JSON hex encoding doubles data size. Allow 1024 bytes for fixed fields
	// and 68 bytes per topic, including quotes and separators.
	size := uint64(1024) + uint64(topics)*68 + uint64(data)*2
	if b.count >= maxSimulateLogs || size > maxSimulateLogBytes-b.bytes {
		b.err = &clientLimitExceededError{message: "simulation log limit exceeded"}
		return false
	}
	b.count++
	b.bytes += size
	return true
}

// simulationLogState checks the budget before the StateDB retains a log. The usual
// hooked StateDB invokes OnLog only after adding it to the journal.
type simulationLogState struct {
	vm.StateDB
	tracer *tracer
}

func (s *simulationLogState) AddLog(log *types.Log) {
	s.tracer.onLog(log)
	if s.tracer.logBudget.err == nil {
		s.StateDB.AddLog(log)
	}
}

func (b *simulationLogBudget) attach(evm *vm.EVM, t *tracer) {
	// Cancel alone only stops execution at jumps.
	var interrupt atomic.Bool
	evm.SetInterrupt(&interrupt)
	t.logBudget = b
	t.stop = func() { interrupt.Store(true) }
}

func (b *simulationLogBudget) result(err error) error {
	if b.err != nil {
		return b.err
	}
	return err
}
