package core

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// v2CallCounter counts calls into the wrapped (parallel) processor.
type v2CallCounter struct {
	Processor
	calls atomic.Int32
}

func (c *v2CallCounter) Process(block *types.Block, statedb *state.StateDB, cfg vm.Config, author *common.Address, ctx context.Context) (*ProcessResult, error) {
	c.calls.Add(1)
	return c.Processor.Process(block, statedb, cfg, author, ctx)
}

// With the lab serial-only switch on, ProcessBlock never calls the parallel
// processor; with it off, the stock race calls it. An enforced parallel
// processor ignores the switch, so a block always has a processor.
func TestShadowImportSerialOnly(t *testing.T) {
	genesis, block := transferBlock(t, 20)
	t.Cleanup(func() { ShadowImportSerialOnly.Store(false) })

	tests := []struct {
		name            string
		enforce, serial bool
		wantV2Calls     int32
	}{
		{"serial only", false, true, 0},
		{"race", false, false, 1},
		{"enforced parallel ignores switch", true, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ShadowImportSerialOnly.Store(tt.serial)
			chain := newV2Chain(t, genesis, tt.enforce, nil)
			cp := &v2CallCounter{Processor: chain.parallelProcessor}
			chain.parallelProcessor = cp
			if _, err := chain.InsertChain(types.Blocks{block}, false); err != nil {
				t.Fatal(err)
			}
			if got := chain.CurrentBlock().Number.Uint64(); got != 1 {
				t.Fatalf("head = %d, want 1", got)
			}
			if got := cp.calls.Load(); got != tt.wantV2Calls {
				t.Fatalf("parallel processor calls = %d, want %d", got, tt.wantV2Calls)
			}
		})
	}
}
