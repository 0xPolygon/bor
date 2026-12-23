package ethapi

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
