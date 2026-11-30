package filters

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

type prunedBorTestBackend struct {
	*testBackend
	cutoff uint64
}

func (b *prunedBorTestBackend) HistoryPruningCutoff() uint64 {
	return b.cutoff
}

func (b *prunedBorTestBackend) CurrentHeader() *types.Header {
	return &types.Header{Number: big.NewInt(100)}
}

func TestGetBorBlockLogsRejectsInvalidCriteria(t *testing.T) {
	t.Parallel()

	hash := common.HexToHash("0x01")
	noSprint := *params.BorUnittestChainConfig
	noSprintBor := *params.BorUnittestChainConfig.Bor
	noSprintBor.Sprint = nil
	noSprint.Bor = &noSprintBor

	noBor := *params.BorUnittestChainConfig
	noBor.Bor = nil

	tests := []struct {
		name   string
		config *params.ChainConfig
		cutoff uint64
		crit   FilterCriteria
		want   error
	}{
		{"block hash with fromBlock", params.BorUnittestChainConfig, 0, FilterCriteria{BlockHash: &hash, FromBlock: big.NewInt(1)}, errBlockHashWithRange},
		{"block hash with toBlock", params.BorUnittestChainConfig, 0, FilterCriteria{BlockHash: &hash, ToBlock: big.NewInt(1)}, errBlockHashWithRange},
		{"too many topic positions", params.BorUnittestChainConfig, 0, FilterCriteria{BlockHash: &hash, Topics: make([][]common.Hash, maxTopics+1)}, errExceedMaxTopics},
		{"too many addresses", params.BorUnittestChainConfig, 0, FilterCriteria{BlockHash: &hash, Addresses: make([]common.Address, 3)}, errExceedLogQueryLimit},
		{"too many topics in a position", params.BorUnittestChainConfig, 0, FilterCriteria{FromBlock: big.NewInt(1), Topics: [][]common.Hash{make([]common.Hash, 3)}}, errExceedLogQueryLimit},
		{"range without sprint config", &noSprint, 0, FilterCriteria{FromBlock: big.NewInt(1)}, errNoBorSprintConfig},
		{"range without bor config", &noBor, 0, FilterCriteria{FromBlock: big.NewInt(1)}, errNoBorSprintConfig},
		{"range below pruning cutoff", params.BorUnittestChainConfig, 10, FilterCriteria{FromBlock: big.NewInt(9), ToBlock: big.NewInt(20)}, &history.PrunedHistoryError{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backend, _ := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
			sys := NewFilterSystem(&prunedBorTestBackend{testBackend: backend, cutoff: tt.cutoff}, Config{LogQueryLimit: 2})
			api := NewFilterAPI(sys, true)
			api.SetChainConfig(tt.config)

			_, err := api.GetBorBlockLogs(t.Context(), tt.crit)

			ok := errors.Is(err, tt.want)
			if _, wantPruned := tt.want.(*history.PrunedHistoryError); wantPruned {
				ok = errors.As(err, new(*history.PrunedHistoryError))
			}
			if !ok {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestGetBorBlockLogsAtPruningCutoff(t *testing.T) {
	t.Parallel()

	backend, _ := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
	// RangeLimit stops the call right after the pruning check, before any scan.
	sys := NewFilterSystem(&prunedBorTestBackend{testBackend: backend, cutoff: 10}, Config{RangeLimit: 1})
	api := NewFilterAPI(sys, true)
	api.SetChainConfig(params.BorUnittestChainConfig)

	_, err := api.GetBorBlockLogs(t.Context(), FilterCriteria{FromBlock: big.NewInt(10), ToBlock: big.NewInt(20)})
	if !errors.Is(err, errExceedBlockRangeLimit) {
		t.Fatalf("range starting at the cutoff: got %v, want %v", err, errExceedBlockRangeLimit)
	}
}

func TestGetBorBlockLogsRangeBoundaries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		from, to   int64
		cutoff     uint64
		wantPruned bool
	}{
		{"single block range", 20, 20, 0, false},
		{"toBlock genesis", 5, 0, 0, false},
		{"from genesis on a pruned node", 0, 20, 10, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backend, _ := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
			sys := NewFilterSystem(&prunedBorTestBackend{testBackend: backend, cutoff: tt.cutoff}, Config{})
			api := NewFilterAPI(sys, true)
			api.SetChainConfig(params.BorUnittestChainConfig)

			_, err := api.GetBorBlockLogs(t.Context(), FilterCriteria{FromBlock: big.NewInt(tt.from), ToBlock: big.NewInt(tt.to)})
			if pruned := errors.As(err, new(*history.PrunedHistoryError)); pruned != tt.wantPruned {
				t.Fatalf("got %v, want pruned=%v", err, tt.wantPruned)
			}
			if !tt.wantPruned && err != nil {
				t.Fatalf("got %v, want no error", err)
			}
		})
	}
}
