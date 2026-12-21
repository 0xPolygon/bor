package filters

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

// prunedBorTestBackend has its header tip at block `tip` and its last full
// block at `full` (both 100 when zero, no full block when `full` is
// negative), its safe and finalized headers at block `final` (none when
// negative), and its history pruned below `cutoff`.
type prunedBorTestBackend struct {
	*testBackend
	cutoff    uint64
	final     int64
	tip       int64
	full      int64
	latestErr error
}

func (b *prunedBorTestBackend) HistoryPruningCutoff() uint64 {
	return b.cutoff
}

func (b *prunedBorTestBackend) CurrentHeader() *types.Header {
	return &types.Header{Number: big.NewInt(orDefault(b.tip))}
}

func orDefault(n int64) int64 {
	if n == 0 {
		return 100
	}
	return n
}

func (b *prunedBorTestBackend) HeaderByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Header, error) {
	if number == rpc.LatestBlockNumber {
		if b.latestErr != nil || b.full < 0 {
			return nil, b.latestErr
		}
		return &types.Header{Number: big.NewInt(orDefault(b.full))}, nil
	}
	if number == rpc.FinalizedBlockNumber || number == rpc.SafeBlockNumber {
		if b.final < 0 {
			return nil, nil
		}
		return &types.Header{Number: big.NewInt(b.final)}, nil
	}
	return b.testBackend.HeaderByNumber(ctx, number)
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
		{"zero block hash", &noSprint, 0, FilterCriteria{BlockHash: &common.Hash{}}, errUnknownBlock},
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
			backend.chainConfig = tt.config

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
	backend.chainConfig = params.BorUnittestChainConfig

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
			backend.chainConfig = params.BorUnittestChainConfig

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

func TestGetBorBlockLogsResolvesSafeAndFinalized(t *testing.T) {
	t.Parallel()

	finalized := big.NewInt(rpc.FinalizedBlockNumber.Int64())
	safe := big.NewInt(rpc.SafeBlockNumber.Int64())

	tests := []struct {
		name   string
		from   *big.Int
		cutoff uint64
		limit  uint64
		want   error
	}{
		// head 100, finalized 10: 90 blocks, over a limit of 50.
		{"finalized to latest over the range limit", finalized, 0, 50, errExceedBlockRangeLimit},
		{"safe to latest over the range limit", safe, 0, 50, errExceedBlockRangeLimit},
		{"finalized to latest within the range limit", finalized, 0, 90, nil},
		{"finalized below the pruning cutoff", finalized, 20, 0, &history.PrunedHistoryError{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backend, _ := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
			sys := NewFilterSystem(&prunedBorTestBackend{testBackend: backend, cutoff: tt.cutoff, final: 10}, Config{RangeLimit: tt.limit})
			api := NewFilterAPI(sys, true)
			backend.chainConfig = params.BorUnittestChainConfig

			_, err := api.GetBorBlockLogs(t.Context(), FilterCriteria{FromBlock: tt.from})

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

func TestGetBorBlockLogsMissingFinalizedHeader(t *testing.T) {
	t.Parallel()

	finalized := big.NewInt(rpc.FinalizedBlockNumber.Int64())

	for _, crit := range []FilterCriteria{
		{FromBlock: finalized},
		{FromBlock: big.NewInt(1), ToBlock: finalized},
	} {
		backend, _ := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
		sys := NewFilterSystem(&prunedBorTestBackend{testBackend: backend, final: -1}, Config{})
		api := NewFilterAPI(sys, true)
		backend.chainConfig = params.BorUnittestChainConfig

		if _, err := api.GetBorBlockLogs(t.Context(), crit); err == nil || err.Error() != "finalized header not found" {
			t.Fatalf("from %v to %v: got %v, want finalized header not found", crit.FromBlock, crit.ToBlock, err)
		}
	}
}

func TestGetBorBlockLogsLatestIsLastFullBlock(t *testing.T) {
	t.Parallel()

	errLatest := errors.New("latest lookup failed")

	tests := []struct {
		name      string
		full      int64
		latestErr error
		want      error
	}{
		// header tip 112, last full block 96: 90..96 fits a limit of 10,
		// 90..112 would not.
		{"snap sync, full block behind the header tip", 96, nil, nil},
		{"no full block yet", -1, nil, nil},
		{"latest lookup fails", 0, errLatest, errLatest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backend, _ := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
			sys := NewFilterSystem(&prunedBorTestBackend{testBackend: backend, tip: 112, full: tt.full, latestErr: tt.latestErr}, Config{RangeLimit: 10})
			api := NewFilterAPI(sys, true)
			backend.chainConfig = params.BorUnittestChainConfig

			logs, err := api.GetBorBlockLogs(t.Context(), FilterCriteria{FromBlock: big.NewInt(90)})
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if tt.want == nil && logs == nil {
				t.Fatal("got nil logs, want an empty list")
			}
		})
	}
}

func TestNewBorRangeFilterResolvedBounds(t *testing.T) {
	t.Parallel()

	finalized := big.NewInt(rpc.FinalizedBlockNumber.Int64())

	tests := []struct {
		name             string
		crit             FilterCriteria
		wantBegin, wantE int64
	}{
		{"omitted toBlock stops at the last full block", FilterCriteria{FromBlock: big.NewInt(90)}, 90, 96},
		{"finalized to latest", FilterCriteria{FromBlock: finalized}, 10, 96},
		{"explicit range", FilterCriteria{FromBlock: big.NewInt(20), ToBlock: big.NewInt(40)}, 20, 40},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backend, _ := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
			sys := NewFilterSystem(&prunedBorTestBackend{testBackend: backend, tip: 112, full: 96, final: 10}, Config{})
			api := NewFilterAPI(sys, true)

			filter, err := api.newBorRangeFilter(t.Context(), params.BorUnittestChainConfig.Bor, tt.crit)
			if err != nil {
				t.Fatal(err)
			}
			if filter == nil || filter.begin != tt.wantBegin || filter.end != tt.wantE {
				t.Fatalf("got %+v, want begin %d end %d", filter, tt.wantBegin, tt.wantE)
			}
		})
	}
}
