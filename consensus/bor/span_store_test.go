package bor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xPolygon/heimdall-v2/x/bor/types"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor/clerk"
	"github.com/ethereum/go-ethereum/consensus/bor/heimdall/checkpoint"
	"github.com/ethereum/go-ethereum/consensus/bor/heimdall/milestone"
	"github.com/ethereum/go-ethereum/consensus/bor/valset"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rpc"

	stakeTypes "github.com/0xPolygon/heimdall-v2/x/stake/types"
	"go.uber.org/mock/gomock"
)

type MockHeimdallClient struct {
}

func (h *MockHeimdallClient) GetSpan(ctx context.Context, spanID uint64) (*types.Span, error) {
	// Throw error for span id 100
	if spanID == 100 {
		return nil, fmt.Errorf("unable to fetch span")
	}

	// Create mock validators for testing
	validators := []*stakeTypes.Validator{
		{
			ValId:            1,
			Signer:           "0x96C42C56fdb78294F96B0cFa33c92bed7D75F96a",
			VotingPower:      100,
			ProposerPriority: 0,
		},
	}

	validatorSet := stakeTypes.ValidatorSet{
		Validators: validators,
		Proposer:   validators[0],
	}

	selectedProducers := []stakeTypes.Validator{
		{
			ValId:            1,
			Signer:           "0x96C42C56fdb78294F96B0cFa33c92bed7D75F96a",
			VotingPower:      100,
			ProposerPriority: 0,
		},
	}

	// For everything else, return hardcoded span assuming length 6400 (except for span 0)
	if spanID == 0 {
		return &types.Span{
			Id:                0,
			StartBlock:        0,
			EndBlock:          255,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	} else {
		return &types.Span{
			Id:                spanID,
			StartBlock:        6400*(spanID-1) + 256,
			EndBlock:          6400*spanID + 255,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	}
}

func (h *MockHeimdallClient) GetLatestSpan(ctx context.Context) (*types.Span, error) {
	return h.GetSpan(ctx, 21)
}

func (h *MockHeimdallClient) FetchStatus(ctx context.Context) (*ctypes.SyncInfo, error) {
	return &ctypes.SyncInfo{CatchingUp: false}, nil
}

func TestSpanStore_SpanById(t *testing.T) {
	spanStore := NewSpanStore(&MockHeimdallClient{}, nil, "1337", nil)
	defer spanStore.Close()
	ctx := t.Context()

	type Testcase struct {
		id         uint64
		startBlock uint64
		endBlock   uint64
	}

	testcases := []Testcase{
		{id: 0, startBlock: 0, endBlock: 255},
		{id: 1, startBlock: 256, endBlock: 6655},
		{id: 2, startBlock: 6656, endBlock: 13055},
	}

	for _, tc := range testcases {
		t.Run("", func(t *testing.T) {
			span, err := spanStore.spanById(ctx, tc.id)
			require.NoError(t, err, "err in spanById for id=%d", tc.id)
			require.Equal(t, tc.id, span.Id, "invalid id in spanById for id=%d", tc.id)
			require.Equal(t, tc.startBlock, span.StartBlock, "invalid start block in spanById for id=%d", tc.id)
			require.Equal(t, tc.endBlock, span.EndBlock, "invalid end block in spanById for id=%d", tc.id)
		})
	}

	// Ensure cache is updated
	keys := spanStore.store.Keys()
	require.Len(t, keys, 3, "invalid length of keys in span store")

	// Ask for a few more spans
	for i := uint64(0); i <= 20; i++ {
		_, err := spanStore.spanById(ctx, i)
		require.NoError(t, err, "err in spanById for id=%d", i)
	}

	// Ensure cache is updated
	keys = spanStore.store.Keys()
	require.Len(t, keys, 10, "invalid length of keys in span store")

	// Ensure we're still able to fetch old spans even though they're evicted from cache
	span, err := spanStore.spanById(ctx, 0)
	require.NoError(t, err, "err in spanById after eviction for id=0")
	require.Equal(t, uint64(0), span.Id, "invalid id in spanById after eviction for id=0")
	require.Equal(t, uint64(0), span.StartBlock, "invalid start block in spanById after eviction for id=0")
	require.Equal(t, uint64(255), span.EndBlock, "invalid end block in spanById after eviction for id=0")

	// Try fetching span 100 and ensure error is handled
	span, err = spanStore.spanById(ctx, 100)
	require.Error(t, err, "expected error in spanById for id=100")
	require.Nil(t, span, "expected nil span in spanById for id=100")
}

func TestSpanStore_SpanByBlockNumber(t *testing.T) {
	spanStore := NewSpanStore(&MockHeimdallClient{}, nil, "1337", nil)
	defer spanStore.Close()
	ctx := t.Context()

	type Testcase struct {
		blockNumber uint64
		id          uint64
		startBlock  uint64
		endBlock    uint64
	}

	// Insert a few spans
	for i := uint64(0); i < 3; i++ {
		_, err := spanStore.spanById(ctx, i)
		require.NoError(t, err, "err in spanById for id=%d", i)
	}

	// Ensure cache is updated
	keys := spanStore.store.Keys()
	require.Len(t, keys, 3, "invalid length of keys in span store")

	// Ask for current and past spans via block number
	testcases := []Testcase{
		{blockNumber: 0, id: 0, startBlock: 0, endBlock: 255},
		{blockNumber: 1, id: 0, startBlock: 0, endBlock: 255},
		{blockNumber: 255, id: 0, startBlock: 0, endBlock: 255},
		{blockNumber: 256, id: 1, startBlock: 256, endBlock: 6655},
		{blockNumber: 257, id: 1, startBlock: 256, endBlock: 6655},
		{blockNumber: 6000, id: 1, startBlock: 256, endBlock: 6655},
		{blockNumber: 6655, id: 1, startBlock: 256, endBlock: 6655},
		{blockNumber: 6656, id: 2, startBlock: 6656, endBlock: 13055},
		{blockNumber: 10000, id: 2, startBlock: 6656, endBlock: 13055},
		{blockNumber: 13055, id: 2, startBlock: 6656, endBlock: 13055},
	}

	for _, tc := range testcases {
		t.Run("", func(t *testing.T) {
			span, err := spanStore.spanByBlockNumber(ctx, tc.blockNumber)
			require.NoError(t, err, "err in spanByBlockNumber for block=%d", tc.blockNumber)
			require.Equal(t, tc.id, span.Id, "invalid id in spanByBlockNumber for block=%d", tc.blockNumber)
			require.Equal(t, tc.startBlock, span.StartBlock, "invalid start block in spanByBlockNumber for block=%d", tc.blockNumber)
			require.Equal(t, tc.endBlock, span.EndBlock, "invalid end block in spanByBlockNumber for block=%d", tc.blockNumber)
		})
	}

	// Insert a few more spans to trigger eviction
	for i := uint64(0); i <= 20; i++ {
		_, err := spanStore.spanById(ctx, i)
		require.NoError(t, err, "err in spanById for id=%d", i)
	}

	// Ensure cache is updated
	keys = spanStore.store.Keys()
	require.Len(t, keys, 10, "invalid length of keys in span store")

	// Ask for current and past spans
	testcases = append(testcases, Testcase{blockNumber: 57856, id: 10, startBlock: 57856, endBlock: 64255})
	testcases = append(testcases, Testcase{blockNumber: 60000, id: 10, startBlock: 57856, endBlock: 64255})
	testcases = append(testcases, Testcase{blockNumber: 64255, id: 10, startBlock: 57856, endBlock: 64255})
	testcases = append(testcases, Testcase{blockNumber: 121856, id: 20, startBlock: 121856, endBlock: 128255})
	testcases = append(testcases, Testcase{blockNumber: 122000, id: 20, startBlock: 121856, endBlock: 128255})
	testcases = append(testcases, Testcase{blockNumber: 128255, id: 20, startBlock: 121856, endBlock: 128255})

	for _, tc := range testcases {
		t.Run("", func(t *testing.T) {
			span, err := spanStore.spanByBlockNumber(ctx, tc.blockNumber)
			require.NoError(t, err, "err in spanByBlockNumber for block=%d", tc.blockNumber)
			require.Equal(t, tc.id, span.Id, "invalid id in spanByBlockNumber for block=%d", tc.blockNumber)
			require.Equal(t, tc.startBlock, span.StartBlock, "invalid start block in spanByBlockNumber for block=%d", tc.blockNumber)
			require.Equal(t, tc.endBlock, span.EndBlock, "invalid end block in spanByBlockNumber for block=%d", tc.blockNumber)
		})
	}

	// Asking for a future span
	span, err := spanStore.spanByBlockNumber(ctx, 128256) // block 128256 belongs to span 21 (future span)
	require.NoError(t, err, "err in spanByBlockNumber for future block 128256")
	require.Equal(t, uint64(21), span.Id, "invalid id in spanByBlockNumber for future block 128256")
	require.Equal(t, uint64(128256), span.StartBlock, "invalid start block in spanByBlockNumber for future block 128256")
	require.Equal(t, uint64(134655), span.EndBlock, "invalid end block in spanByBlockNumber for future block 128256")
}

// Irrelevant to the tests above but necessary for interface compatibility
func (h *MockHeimdallClient) StateSyncEvents(ctx context.Context, fromID uint64, to int64) ([]*clerk.EventRecordWithTime, error) {
	panic("implement me")
}

func (h *MockHeimdallClient) FetchCheckpoint(ctx context.Context, number int64) (*checkpoint.Checkpoint, error) {
	panic("implement me")
}

func (h *MockHeimdallClient) FetchCheckpointCount(ctx context.Context) (int64, error) {
	panic("implement me")
}

func (h *MockHeimdallClient) FetchMilestone(ctx context.Context) (*milestone.Milestone, error) {
	panic("implement me")
}

func (h *MockHeimdallClient) FetchMilestoneCount(ctx context.Context) (int64, error) {
	panic("implement me")
}

func (h *MockHeimdallClient) Close() {
	panic("implement me")
}

// MockOverlappingHeimdallClient simulates overlapping spans for testing
type MockOverlappingHeimdallClient struct {
	failGetLatestSpan bool
	latestSpanID      *uint64
}

func (h *MockOverlappingHeimdallClient) GetSpan(ctx context.Context, spanID uint64) (*types.Span, error) {
	// Create mock validators for testing
	validators := []*stakeTypes.Validator{
		{
			ValId:            1,
			Signer:           "0x96C42C56fdb78294F96B0cFa33c92bed7D75F96a",
			VotingPower:      100,
			ProposerPriority: 0,
		},
	}

	validatorSet := stakeTypes.ValidatorSet{
		Validators: validators,
		Proposer:   validators[0],
	}

	selectedProducers := []stakeTypes.Validator{
		{
			ValId:            1,
			Signer:           "0x96C42C56fdb78294F96B0cFa33c92bed7D75F96a",
			VotingPower:      100,
			ProposerPriority: 0,
		},
	}

	// Create overlapping spans for testing:
	// Span 0: blocks 0-99
	// Span 1: blocks 100-199
	// Span 2: blocks 200-299
	// Span 3: blocks 150-249 (overlaps with spans 1 and 2)
	// Span 4: blocks 250-349 (overlaps with spans 2 and 3)
	// Span 5: blocks 175-225 (overlaps with spans 1, 2, and 3)
	switch spanID {
	case 0:
		return &types.Span{
			Id:                0,
			StartBlock:        0,
			EndBlock:          99,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	case 1:
		return &types.Span{
			Id:                1,
			StartBlock:        100,
			EndBlock:          199,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	case 2:
		return &types.Span{
			Id:                2,
			StartBlock:        200,
			EndBlock:          299,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	case 3:
		return &types.Span{
			Id:                3,
			StartBlock:        150,
			EndBlock:          249,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	case 4:
		return &types.Span{
			Id:                4,
			StartBlock:        250,
			EndBlock:          349,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	case 5:
		return &types.Span{
			Id:                5,
			StartBlock:        175,
			EndBlock:          225,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	case 6:
		return &types.Span{
			Id:                6,
			StartBlock:        400,
			EndBlock:          499,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	case 8:
		return &types.Span{
			Id:                8,
			StartBlock:        600,
			EndBlock:          699,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	default:
		return nil, fmt.Errorf("span %d not found", spanID)
	}
}

func (h *MockOverlappingHeimdallClient) GetLatestSpan(ctx context.Context) (*types.Span, error) {
	if h.failGetLatestSpan {
		return nil, fmt.Errorf("latest span fetch error")
	}
	var spanID uint64 = 6 // default
	if h.latestSpanID != nil {
		spanID = *h.latestSpanID
	}
	return h.GetSpan(ctx, spanID)
}

// Implement interface methods for MockOverlappingHeimdallClient
func (h *MockOverlappingHeimdallClient) StateSyncEvents(ctx context.Context, fromID uint64, to int64) ([]*clerk.EventRecordWithTime, error) {
	panic("implement me")
}
func (h *MockOverlappingHeimdallClient) FetchCheckpoint(ctx context.Context, number int64) (*checkpoint.Checkpoint, error) {
	panic("implement me")
}
func (h *MockOverlappingHeimdallClient) FetchCheckpointCount(ctx context.Context) (int64, error) {
	panic("implement me")
}
func (h *MockOverlappingHeimdallClient) FetchMilestone(ctx context.Context) (*milestone.Milestone, error) {
	panic("implement me")
}
func (h *MockOverlappingHeimdallClient) FetchMilestoneCount(ctx context.Context) (int64, error) {
	panic("implement me")
}
func (h *MockOverlappingHeimdallClient) FetchNoAckMilestone(ctx context.Context, milestoneID string) error {
	panic("implement me")
}
func (h *MockOverlappingHeimdallClient) FetchLastNoAckMilestone(ctx context.Context) (string, error) {
	panic("implement me")
}
func (h *MockOverlappingHeimdallClient) FetchMilestoneID(ctx context.Context, milestoneID string) error {
	panic("implement me")
}
func (h *MockOverlappingHeimdallClient) Close() {
	panic("implement me")
}

func (h *MockOverlappingHeimdallClient) FetchStatus(ctx context.Context) (*ctypes.SyncInfo, error) {
	return &ctypes.SyncInfo{CatchingUp: false}, nil
}

func TestSpanStore_SpanByBlockNumber_OverlappingSpans(t *testing.T) {
	spanStore := NewSpanStore(&MockOverlappingHeimdallClient{}, nil, "1337", nil)
	defer spanStore.Close()
	ctx := t.Context()

	// Pre-load spans 0-4 into cache to simulate known spans
	for i := uint64(0); i <= 4; i++ {
		_, err := spanStore.spanById(ctx, i)
		require.NoError(t, err, "err in spanById for id=%d", i)
	}

	// Test cases for overlapping spans
	// Expected behavior: always return span with highest ID that contains the block
	type Testcase struct {
		name        string
		blockNumber uint64
		expectedID  uint64
		description string
	}

	testcases := []Testcase{
		// Non-overlapping blocks
		{
			name:        "block_in_span_0_only",
			blockNumber: 50,
			expectedID:  0,
			description: "Block 50 is only in span 0 (0-99)",
		},
		{
			name:        "block_in_span_1_only",
			blockNumber: 120,
			expectedID:  1,
			description: "Block 120 is only in span 1 (100-199)",
		},

		// Overlapping blocks - should return highest span ID
		{
			name:        "block_overlapping_spans_1_and_3",
			blockNumber: 175,
			expectedID:  5,
			description: "Block 175 is in spans 1 (100-199), 3 (150-249), and 5 (175-225), should return span 5",
		},
		{
			name:        "block_overlapping_spans_2_and_3",
			blockNumber: 225,
			expectedID:  5,
			description: "Block 225 is in spans 2 (200-299), 3 (150-249), and 5 (175-225), should return span 5",
		},
		{
			name:        "block_overlapping_spans_2_and_4",
			blockNumber: 275,
			expectedID:  4,
			description: "Block 275 is in spans 2 (200-299) and 4 (250-349), should return span 4",
		},

		// Edge cases at boundaries
		{
			name:        "block_at_span_boundary_start",
			blockNumber: 150,
			expectedID:  3,
			description: "Block 150 is at start of span 3 and also in span 1, should return span 3",
		},
		{
			name:        "block_at_span_boundary_end",
			blockNumber: 199,
			expectedID:  5,
			description: "Block 199 is at end of span 1 and also in span 3 and 5, should return span 5",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			span, err := spanStore.spanByBlockNumber(ctx, tc.blockNumber)
			require.NoError(t, err, "err in spanByBlockNumber for block=%d: %s", tc.blockNumber, tc.description)
			require.Equal(t, tc.expectedID, span.Id, "invalid span ID for block=%d: %s", tc.blockNumber, tc.description)
		})
	}
}

func TestSpanStore_SpanByBlockNumber_OverlappingSpansWithFuture(t *testing.T) {
	spanStore := NewSpanStore(&MockOverlappingHeimdallClient{}, nil, "1337", nil)
	defer spanStore.Close()
	ctx := t.Context()

	// Pre-load spans 0-2 into cache, leaving spans 3-6 as "future" spans
	for i := uint64(0); i <= 2; i++ {
		_, err := spanStore.spanById(ctx, i)
		require.NoError(t, err, "err in spanById for id=%d", i)
	}

	// Test case where a block is in known spans but a future span has higher ID
	// Block 175 is in span 1 (known) but also in span 5 (future) which has higher ID
	span, err := spanStore.spanByBlockNumber(ctx, 175)
	require.NoError(t, err, "err in spanByBlockNumber for block 175")
	// Should return span 5 since it has higher ID than span 1
	require.Equal(t, uint64(5), span.Id, "should return span 5 for block 175 (higher ID than span 1)")

	// Test purely future span
	span, err = spanStore.spanByBlockNumber(ctx, 450)
	require.NoError(t, err, "err in spanByBlockNumber for future block 450")
	require.Equal(t, uint64(6), span.Id, "should return span 6 for block 450")
}

func TestSpanStore_SpanByBlockNumber_OverlappingSpansMultipleMatches(t *testing.T) {
	spanStore := NewSpanStore(&MockOverlappingHeimdallClient{}, nil, "1337", nil)
	defer spanStore.Close()
	ctx := t.Context()

	// Pre-load all spans 0-6 into cache
	for i := uint64(0); i <= 6; i++ {
		_, err := spanStore.spanById(ctx, i)
		require.NoError(t, err, "err in spanById for id=%d", i)
	}

	// Test block that appears in multiple spans - should always return highest ID
	// Block 200 appears in spans 2 (200-299) and 3 (150-249)
	span, err := spanStore.spanByBlockNumber(ctx, 200)
	require.NoError(t, err, "err in spanByBlockNumber for block 200")
	require.Equal(t, uint64(5), span.Id, "should return span 5 (highest ID) for block 200")

	// Block 225 appears in spans 2 (200-299), 3 (150-249), and 5 (175-225)
	span, err = spanStore.spanByBlockNumber(ctx, 225)
	require.NoError(t, err, "err in spanByBlockNumber for block 225")
	require.Equal(t, uint64(5), span.Id, "should return span 5 (highest ID) for block 225")

	// Block 190 appears in spans 1 (100-199), 3 (150-249), and 5 (175-225)
	span, err = spanStore.spanByBlockNumber(ctx, 190)
	require.NoError(t, err, "err in spanByBlockNumber for block 190")
	require.Equal(t, uint64(5), span.Id, "should return span 5 (highest ID) for block 190")
}

func TestGetMockSpan0(t *testing.T) {
	ctx := t.Context()
	chainId := "1337"
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	t.Run("spanner_returns_error_from_heimdall", func(t *testing.T) {
		mockSpanner := NewMockSpanner(ctrl)
		expectedErr := fmt.Errorf("spanner error from heimdall")
		mockSpanner.EXPECT().GetCurrentValidatorsByBlockNrOrHash(ctx, rpc.BlockNumberOrHashWithNumber(0), uint64(0)).Return(nil, expectedErr)

		_, err := getMockSpan0(ctx, mockSpanner, chainId)
		require.Error(t, err)
		require.Equal(t, expectedErr, err)
	})

	t.Run("spanner_is_nil_passed_to_func", func(t *testing.T) {
		// This test case doesn't involve the mock object itself, but tests the nil check in getMockSpan0
		_, err := getMockSpan0(ctx, nil, chainId)
		require.Error(t, err)
		require.Contains(t, err.Error(), "spanner not available")
	})

	t.Run("spanner_returns_empty_validators", func(t *testing.T) {
		mockSpanner := NewMockSpanner(ctrl)
		mockSpanner.EXPECT().GetCurrentValidatorsByBlockNrOrHash(ctx, rpc.BlockNumberOrHashWithNumber(0), uint64(0)).Return([]*valset.Validator{}, nil)

		_, err := getMockSpan0(ctx, mockSpanner, chainId)
		require.Error(t, err)
		require.EqualError(t, err, "no validators found for genesis, cannot create mock span 0")
	})
}

func TestSpanStore_SetHeimdallClient(t *testing.T) {
	spanStore := NewSpanStore(nil, nil, "1337", nil)
	defer spanStore.Close()

	require.Nil(t, spanStore.heimdallClient, "Initial heimdall client should be nil")

	mockClient := &MockHeimdallClient{}
	spanStore.setHeimdallClient(mockClient)

	require.Equal(t, mockClient, spanStore.heimdallClient, "Heimdall client not set correctly")
}

func TestSpanStore_Close(t *testing.T) {
	spanStore := NewSpanStore(&MockHeimdallClient{}, nil, "1337", nil)
	require.NotNil(t, spanStore.cancel, "Cancel function should be set by NewSpanStore")

	spanStore.Close()
	spanStore.cancel = nil
	spanStore.Close() // Should not panic
}

// dynamicHeimdallClient is a mock IHeimdallClient for testing waitForNewSpan.
// It allows dynamically changing the spans returned during a test.
type dynamicHeimdallClient struct {
	mu         sync.Mutex
	spans      map[uint64]*types.Span
	latestSpan *types.Span
	fetchErr   error
}

type pollingCountClient struct {
	*dynamicHeimdallClient
	latestCalls atomic.Int64
	statusCalls atomic.Int64
	latestBlock <-chan struct{}
	latestEnter chan struct{}
}

type spanPollLogCapture struct {
	message  string
	messages chan string
}

func (c *spanPollLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *spanPollLogCapture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *spanPollLogCapture) WithGroup(string) slog.Handler            { return c }
func (c *spanPollLogCapture) Handle(_ context.Context, record slog.Record) error {
	if record.Message != c.message {
		return nil
	}
	select {
	case c.messages <- record.Message:
	default:
	}
	return nil
}

func (c *pollingCountClient) GetLatestSpan(ctx context.Context) (*types.Span, error) {
	c.latestCalls.Add(1)
	select {
	case c.latestEnter <- struct{}{}:
	default:
	}
	if c.latestBlock != nil {
		select {
		case <-c.latestBlock:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.dynamicHeimdallClient.GetLatestSpan(ctx)
}

func (c *pollingCountClient) FetchStatus(context.Context) (*ctypes.SyncInfo, error) {
	c.statusCalls.Add(1)
	return &ctypes.SyncInfo{CatchingUp: false}, nil
}

func TestSpanStorePollsLatestSpanLessOftenThanStatus(t *testing.T) {
	require.Equal(t, 200*time.Millisecond, heimdallPollInterval)
	require.Equal(t, 5*heimdallPollInterval, latestSpanPollInterval)

	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span := makeTestSpan(1, 100, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{1: span}, span)

	start := time.Now()
	store := NewSpanStore(client, nil, "1337", nil)
	require.Eventually(t, func() bool {
		return client.statusCalls.Load() >= 3
	}, 2*time.Second, 10*time.Millisecond)
	store.Close()

	elapsed := time.Since(start)
	require.LessOrEqual(t, client.latestCalls.Load(), int64(1)+int64(elapsed/latestSpanPollInterval))
	require.Less(t, client.latestCalls.Load(), client.statusCalls.Load())
}

func TestSpanStoreRepeatsLatestSpanPollWithinFreshnessWindow(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span := makeTestSpan(1, 100, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{1: span}, span)

	store := NewSpanStore(client, nil, "1337", nil)
	defer store.Close()
	require.Eventually(t, func() bool {
		return client.latestCalls.Load() >= 2
	}, latestSpanFreshness, 10*time.Millisecond)
}

func TestSpanStoreLogsLatestSpanPollError(t *testing.T) {
	capture := &spanPollLogCapture{message: "Failed to update latest span", messages: make(chan string, 1)}
	previous := log.Root()
	log.SetDefault(log.NewLogger(capture))
	t.Cleanup(func() { log.SetDefault(previous) })

	client := newDynamicHeimdallClient()
	client.setError(fmt.Errorf("latest span unavailable"))
	store := NewSpanStore(client, nil, "1337", nil)
	defer store.Close()

	require.Eventually(t, func() bool {
		select {
		case message := <-capture.messages:
			return message == "Failed to update latest span"
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond)
}

func TestSpanStoreRetriesLatestSpanPollErrorAtStatusInterval(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	client.setError(fmt.Errorf("latest span unavailable"))
	store := NewSpanStore(client, nil, "1337", nil)
	defer store.Close()

	require.Eventually(t, func() bool {
		return client.latestCalls.Load() >= 2
	}, latestSpanPollInterval-heimdallPollInterval, 10*time.Millisecond)
}

func TestLatestSpanPollErrorKeepsRetryDeadline(t *testing.T) {
	client := newDynamicHeimdallClient()
	client.setError(errors.New("latest span unavailable"))
	store := NewSpanStore(nil, nil, "1337", nil)
	store.heimdallClient = client
	next := time.Now().Add(-time.Second)

	retry := store.pollLatestSpan(t.Context(), next, new(time.Time), time.Hour)
	require.Equal(t, next, retry)
}

func TestRefreshSpanByBlockNumberUsesCachedSpanWhenRefreshFails(t *testing.T) {
	capture := &spanPollLogCapture{message: "Failed to refresh latest span during rotation wait", messages: make(chan string, 1)}
	previous := log.Root()
	log.SetDefault(log.NewLogger(capture))
	t.Cleanup(func() { log.SetDefault(previous) })

	client := newDynamicHeimdallClient()
	span := makeTestSpan(1, 100, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{1: span}, span)
	store := NewSpanStore(client, nil, "1337", nil)
	defer store.Close()
	store.stopPollLoop()
	require.NoError(t, store.updateHeimdallStatus(t.Context()))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	_, err := store.spanById(t.Context(), span.Id)
	require.NoError(t, err)

	want := fmt.Errorf("latest span unavailable")
	client.setError(want)
	store.latestSpanAt.Store(time.Now().Add(-heimdallPollInterval).UnixNano())
	got, err := store.refreshSpanByBlockNumber(t.Context(), 150)
	require.NoError(t, err)
	require.Equal(t, span.Id, got.Id)
	require.Eventually(t, func() bool {
		select {
		case message := <-capture.messages:
			return message == capture.message
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond)
}

func TestConcurrentRotationRefreshesShareLatestSpanFetch(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span := makeTestSpan(1, 100, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{1: span}, span)
	store := NewSpanStore(client, nil, "1337", nil)
	defer store.Close()
	store.stopPollLoop()
	require.NoError(t, store.updateLatestSpan(t.Context()))
	client.latestCalls.Store(0)
	store.latestSpanAt.Store(0)
	block := make(chan struct{})
	client.latestBlock = block
	client.latestEnter = make(chan struct{}, 1)

	const waiters = 8
	start := make(chan struct{})
	ready := make(chan struct{}, waiters)
	done := make(chan error, waiters)
	for range waiters {
		go func() {
			ready <- struct{}{}
			<-start
			_, err := store.refreshSpanByBlockNumber(t.Context(), 150)
			done <- err
		}()
	}
	for range waiters {
		<-ready
	}
	close(start)
	for range waiters - 1 {
		require.NoError(t, <-done)
	}

	<-client.latestEnter
	require.Equal(t, int64(1), client.latestCalls.Load())
	close(block)
	require.NoError(t, <-done)
}

func TestRotationRefreshHonorsCanceledContext(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	store := NewSpanStore(client, nil, "1337", nil)
	defer store.Close()
	store.stopPollLoop()
	client.latestCalls.Store(0)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.updateLatestSpanIfOlder(ctx, heimdallPollInterval), context.Canceled)
	require.Zero(t, client.latestCalls.Load())
}

func TestLatestSpanIsRecent(t *testing.T) {
	store := new(SpanStore)
	store.latestSpanAt.Store(time.Now().UnixNano())
	require.True(t, store.latestSpanIsRecent(heimdallPollInterval))
	store.latestSpanAt.Store(time.Now().Add(-2 * heimdallPollInterval).UnixNano())
	require.False(t, store.latestSpanIsRecent(heimdallPollInterval))
}

func TestLatestSpanSharedHandlesNilClientAndCanceledWait(t *testing.T) {
	store := NewSpanStore(nil, nil, "1337", nil)
	defer store.Close()
	require.NoError(t, store.updateLatestSpanShared(t.Context(), 0))

	store.heimdallClient = newDynamicHeimdallClient()
	store.latestSpanFetch <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.updateLatestSpanShared(ctx, 0), context.Canceled)
	<-store.latestSpanFetch
}

func TestLatestSpanSharedReusesInFlightFetch(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span := makeTestSpan(1, 100, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{1: span}, span)
	store := NewSpanStore(nil, nil, "1337", nil)
	defer store.Close()
	store.heimdallClient = client
	require.NoError(t, store.updateLatestSpan(t.Context()))
	client.latestCalls.Store(0)
	observedGeneration := store.latestSpanGen.Load()
	generation := store.latestSpanGen.Add(1) // A fetch completed after the caller observed the generation.
	store.latestSpanSuccessGen.Store(generation)
	require.NoError(t, store.updateLatestSpanShared(t.Context(), observedGeneration))
	require.Zero(t, client.latestCalls.Load())

	observedGeneration = store.latestSpanGen.Load()
	require.NoError(t, store.updateLatestSpanShared(t.Context(), observedGeneration))
	require.Equal(t, int64(1), client.latestCalls.Load())
}

func TestLatestSpanSharedRetriesFailedFetch(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span := makeTestSpan(1, 100, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{1: span}, span)
	store := NewSpanStore(client, nil, "1337", nil)
	defer store.Close()
	store.stopPollLoop()
	require.NoError(t, store.updateLatestSpan(t.Context()))
	observedGeneration := store.latestSpanGen.Load()
	require.Equal(t, observedGeneration, store.latestSpanSuccessGen.Load())

	client.setError(errors.New("fetch failed"))
	require.Error(t, store.updateLatestSpan(t.Context()))
	require.Equal(t, observedGeneration, store.latestSpanSuccessGen.Load())
	client.setError(nil)
	client.latestCalls.Store(0)
	require.NoError(t, store.updateLatestSpanShared(t.Context(), observedGeneration))
	require.Equal(t, int64(1), client.latestCalls.Load())
}

func TestLatestSpanSharedHonorsRetryCooldown(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span := makeTestSpan(1, 100, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{1: span}, span)
	store := NewSpanStore(nil, nil, "1337", nil)
	defer store.Close()
	store.heimdallClient = client
	require.NoError(t, store.updateLatestSpan(t.Context()))
	client.latestCalls.Store(0)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err := store.updateLatestSpanShared(ctx, store.latestSpanGen.Load())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, client.latestCalls.Load())
}

func TestLatestSpanRefreshThrottlesFailedAttempts(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	store := NewSpanStore(nil, nil, "1337", nil)
	defer store.Close()
	store.heimdallClient = client
	client.setError(errors.New("fetch failed"))

	require.Error(t, store.updateLatestSpanIfOlder(t.Context(), heimdallPollInterval))
	require.NoError(t, store.updateLatestSpanIfOlder(t.Context(), heimdallPollInterval))
	require.Equal(t, int64(1), client.latestCalls.Load())

	store.latestSpanFailureAt.Store(time.Now().Add(-2 * heimdallPollInterval).UnixNano())
	require.Error(t, store.updateLatestSpanIfOlder(t.Context(), heimdallPollInterval))
	require.Equal(t, int64(2), client.latestCalls.Load())
}

func TestSpanLookupDoesNotRefetchLatestWithinCooldown(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span0 := makeTestSpan(0, 0, 100, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	span1 := makeTestSpan(1, 101, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{0: span0, 1: span1}, span1)
	store := NewSpanStore(nil, nil, "1337", big.NewInt(0))
	defer store.Close()
	store.heimdallClient = client
	require.NoError(t, store.updateHeimdallStatus(t.Context()))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	_, err := store.spanById(t.Context(), span0.Id)
	require.NoError(t, err)
	_, err = store.spanById(t.Context(), span1.Id)
	require.NoError(t, err)
	client.latestCalls.Store(0)
	client.setError(errors.New("latest span unavailable"))
	store.latestSpanAt.Store(time.Now().Add(-2 * heimdallPollInterval).UnixNano())

	_, err = store.refreshSpanByBlockNumber(t.Context(), 300)
	require.ErrorIs(t, err, errSpanNotFound)
	require.Equal(t, int64(1), client.latestCalls.Load())

	span2 := makeTestSpan(2, 201, 400, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setError(nil)
	client.setSpans(map[uint64]*types.Span{0: span0, 1: span1, 2: span2}, span2)
	store.latestSpanAt.Store(time.Now().Add(-2 * heimdallPollInterval).UnixNano())
	store.latestSpanFailureAt.Store(time.Now().Add(-2 * heimdallPollInterval).UnixNano())
	got, err := store.refreshSpanByBlockNumber(t.Context(), 300)
	require.NoError(t, err)
	require.Equal(t, span2.Id, got.Id)
	require.Equal(t, int64(2), client.latestCalls.Load())
}

func TestRotationRefreshColdCacheMakesOneLatestRequest(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	client.setError(errors.New("latest span unavailable"))
	store := NewSpanStore(nil, nil, "1337", big.NewInt(0))
	defer store.Close()
	store.heimdallClient = client
	require.NoError(t, store.updateHeimdallStatus(t.Context()))

	_, err := store.refreshSpanByBlockNumber(t.Context(), 300)

	require.Error(t, err)
	require.Equal(t, int64(1), client.latestCalls.Load())
	_, settled, err := store.lookupSpanByBlockNumber(t.Context(), 300, false)
	require.Error(t, err)
	require.False(t, settled)
	require.Equal(t, int64(1), client.latestCalls.Load())
}

func TestFetchLatestSpanIfOlderRechecksFreshness(t *testing.T) {
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span := makeTestSpan(1, 100, 200, "97538585a02A3f1B1297EB9979cE1b34ff953f1E")
	client.setSpans(map[uint64]*types.Span{1: span}, span)
	store := NewSpanStore(nil, nil, "1337", nil)
	defer store.Close()
	store.heimdallClient = client
	require.NoError(t, store.updateLatestSpan(t.Context()))
	client.latestCalls.Store(0)
	store.latestSpanFailureAt.Store(0)

	require.NoError(t, store.fetchLatestSpanIfOlder(t.Context(), heimdallPollInterval))
	require.Zero(t, client.latestCalls.Load())
}

func newDynamicHeimdallClient() *dynamicHeimdallClient {
	return &dynamicHeimdallClient{spans: make(map[uint64]*types.Span)}
}

func (d *dynamicHeimdallClient) GetSpan(ctx context.Context, spanID uint64) (*types.Span, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.fetchErr != nil {
		return nil, d.fetchErr
	}
	if s, ok := d.spans[spanID]; ok {
		// Return a copy to avoid data races if the test modifies it while it's being used.
		spanCopy := *s
		producersCopy := make([]stakeTypes.Validator, len(s.SelectedProducers))
		copy(producersCopy, s.SelectedProducers)
		spanCopy.SelectedProducers = producersCopy
		return &spanCopy, nil
	}
	return nil, fmt.Errorf("span %d not found", spanID)
}

func (d *dynamicHeimdallClient) GetLatestSpan(ctx context.Context) (*types.Span, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.fetchErr != nil {
		return nil, d.fetchErr
	}
	if d.latestSpan == nil {
		// To avoid panic if latest span is not set, which can happen in some test setups.
		if len(d.spans) > 0 {
			var maxID uint64
			for id := range d.spans {
				if id > maxID {
					maxID = id
				}
			}
			return d.spans[maxID], nil
		}
		return nil, fmt.Errorf("latest span not set in mock")
	}
	return d.latestSpan, nil
}

func (d *dynamicHeimdallClient) setSpans(spans map[uint64]*types.Span, latestSpan *types.Span) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.spans = spans
	d.latestSpan = latestSpan
}

func (d *dynamicHeimdallClient) setError(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fetchErr = err
}

func (d *dynamicHeimdallClient) StateSyncEvents(ctx context.Context, fromID uint64, to int64) ([]*clerk.EventRecordWithTime, error) {
	panic("not implemented")
}
func (d *dynamicHeimdallClient) FetchCheckpoint(ctx context.Context, number int64) (*checkpoint.Checkpoint, error) {
	panic("not implemented")
}
func (d *dynamicHeimdallClient) FetchCheckpointCount(ctx context.Context) (int64, error) {
	panic("not implemented")
}
func (d *dynamicHeimdallClient) FetchMilestone(ctx context.Context) (*milestone.Milestone, error) {
	panic("not implemented")
}
func (d *dynamicHeimdallClient) FetchMilestoneCount(ctx context.Context) (int64, error) {
	panic("not implemented")
}
func (d *dynamicHeimdallClient) FetchNoAckMilestone(ctx context.Context, milestoneID string) error {
	panic("not implemented")
}
func (d *dynamicHeimdallClient) FetchLastNoAckMilestone(ctx context.Context) (string, error) {
	panic("not implemented")
}
func (d *dynamicHeimdallClient) FetchMilestoneID(ctx context.Context, milestoneID string) error {
	panic("not implemented")
}
func (d *dynamicHeimdallClient) Close() {}

func (d *dynamicHeimdallClient) FetchStatus(ctx context.Context) (*ctypes.SyncInfo, error) {
	return &ctypes.SyncInfo{CatchingUp: false}, nil
}

func makeTestSpan(id, start, end uint64, producerAddr string) *types.Span {
	producer := stakeTypes.Validator{
		ValId:            id,
		Signer:           producerAddr,
		VotingPower:      100,
		ProposerPriority: 0,
	}
	return &types.Span{
		Id:         id,
		StartBlock: start,
		EndBlock:   end,
		ValidatorSet: stakeTypes.ValidatorSet{
			Validators: []*stakeTypes.Validator{&producer},
			Proposer:   &producer,
		},
		SelectedProducers: []stakeTypes.Validator{producer},
	}
}

// MockSyncStatusClient allows testing of waitUntilHeimdallIsSynced
type MockSyncStatusClient struct {
	mu              sync.Mutex
	syncStatus      *ctypes.SyncInfo
	statusCallCount int
}

func (m *MockSyncStatusClient) GetSpan(ctx context.Context, spanID uint64) (*types.Span, error) {
	// Create a basic span for testing
	validators := []*stakeTypes.Validator{
		{
			ValId:            1,
			Signer:           "0x96C42C56fdb78294F96B0cFa33c92bed7D75F96a",
			VotingPower:      100,
			ProposerPriority: 0,
		},
	}
	validatorSet := stakeTypes.ValidatorSet{
		Validators: validators,
		Proposer:   validators[0],
	}
	selectedProducers := []stakeTypes.Validator{
		{
			ValId:            1,
			Signer:           "0x96C42C56fdb78294F96B0cFa33c92bed7D75F96a",
			VotingPower:      100,
			ProposerPriority: 0,
		},
	}

	if spanID == 0 {
		return &types.Span{
			Id:                0,
			StartBlock:        0,
			EndBlock:          255,
			ValidatorSet:      validatorSet,
			SelectedProducers: selectedProducers,
		}, nil
	}
	return &types.Span{
		Id:                spanID,
		StartBlock:        256 + (spanID-1)*6400,
		EndBlock:          255 + spanID*6400,
		ValidatorSet:      validatorSet,
		SelectedProducers: selectedProducers,
	}, nil
}

func (m *MockSyncStatusClient) GetLatestSpan(ctx context.Context) (*types.Span, error) {
	return m.GetSpan(ctx, 1)
}

func (m *MockSyncStatusClient) FetchStatus(ctx context.Context) (*ctypes.SyncInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statusCallCount++
	return m.syncStatus, nil
}

func (m *MockSyncStatusClient) SetSyncStatus(status *ctypes.SyncInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncStatus = status
}

func (m *MockSyncStatusClient) GetStatusCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusCallCount
}

// Implement other required methods
func (m *MockSyncStatusClient) StateSyncEvents(ctx context.Context, fromID uint64, to int64) ([]*clerk.EventRecordWithTime, error) {
	panic("not implemented")
}
func (m *MockSyncStatusClient) FetchCheckpoint(ctx context.Context, number int64) (*checkpoint.Checkpoint, error) {
	panic("not implemented")
}
func (m *MockSyncStatusClient) FetchCheckpointCount(ctx context.Context) (int64, error) {
	panic("not implemented")
}
func (m *MockSyncStatusClient) FetchMilestone(ctx context.Context) (*milestone.Milestone, error) {
	panic("not implemented")
}
func (m *MockSyncStatusClient) FetchMilestoneCount(ctx context.Context) (int64, error) {
	panic("not implemented")
}
func (m *MockSyncStatusClient) FetchNoAckMilestone(ctx context.Context, milestoneID string) error {
	panic("not implemented")
}
func (m *MockSyncStatusClient) FetchLastNoAckMilestone(ctx context.Context) (string, error) {
	panic("not implemented")
}
func (m *MockSyncStatusClient) FetchMilestoneID(ctx context.Context, milestoneID string) error {
	panic("not implemented")
}
func (m *MockSyncStatusClient) Close() {}

func TestSpanStore_WaitUntilHeimdallIsSynced(t *testing.T) {
	t.Run("heimdall already synced", func(t *testing.T) {
		mockClient := &MockSyncStatusClient{}
		mockClient.SetSyncStatus(&ctypes.SyncInfo{CatchingUp: false})

		spanStore := NewSpanStore(mockClient, nil, "1337", nil)
		defer spanStore.Close()

		// Wait for the background goroutine to update status
		time.Sleep(250 * time.Millisecond)

		startTime := time.Now()

		// Call spanByBlockNumber which internally calls waitUntilHeimdallIsSynced
		span, err := spanStore.spanByBlockNumber(t.Context(), 100)

		elapsed := time.Since(startTime)

		require.NoError(t, err)
		require.NotNil(t, span)
		require.Less(t, elapsed, 100*time.Millisecond, "Should not wait when heimdall is synced")
	})

	t.Run("heimdall catching up then synced", func(t *testing.T) {
		mockClient := &MockSyncStatusClient{}
		// Start with catching up
		mockClient.SetSyncStatus(&ctypes.SyncInfo{CatchingUp: true})

		spanStore := NewSpanStore(mockClient, nil, "1337", nil)
		defer spanStore.Close()

		// Wait for the background goroutine to set initial status
		time.Sleep(250 * time.Millisecond)

		// Change status to synced after a delay
		go func() {
			time.Sleep(400 * time.Millisecond)
			mockClient.SetSyncStatus(&ctypes.SyncInfo{CatchingUp: false})
		}()

		startTime := time.Now()

		// This should wait until heimdall is synced
		span, err := spanStore.spanByBlockNumber(t.Context(), 100)

		elapsed := time.Since(startTime)

		require.NoError(t, err)
		require.NotNil(t, span)
		require.Greater(t, elapsed, 400*time.Millisecond, "Should wait for heimdall to sync")
		require.Less(t, elapsed, 800*time.Millisecond, "Should not wait too long")
	})

	t.Run("nil sync status then synced", func(t *testing.T) {
		mockClient := &MockSyncStatusClient{}
		// Start with nil status (simulating initial state)
		mockClient.SetSyncStatus(nil)

		spanStore := NewSpanStore(mockClient, nil, "1337", nil)
		defer spanStore.Close()

		// Wait for the background goroutine to set initial status
		time.Sleep(250 * time.Millisecond)

		// Set proper sync status after delay
		go func() {
			time.Sleep(400 * time.Millisecond)
			mockClient.SetSyncStatus(&ctypes.SyncInfo{CatchingUp: false})
		}()

		startTime := time.Now()

		// This should wait until heimdall status is available and synced
		span, err := spanStore.spanByBlockNumber(t.Context(), 100)

		elapsed := time.Since(startTime)

		require.NoError(t, err)
		require.NotNil(t, span)
		require.Greater(t, elapsed, 400*time.Millisecond, "Should wait for heimdall status")
		require.Less(t, elapsed, 800*time.Millisecond, "Should not wait too long")
	})

	t.Run("context cancellation during wait", func(t *testing.T) {
		mockClient := &MockSyncStatusClient{}
		// Keep it in catching up state
		mockClient.SetSyncStatus(&ctypes.SyncInfo{CatchingUp: true})

		spanStore := NewSpanStore(mockClient, nil, "1337", nil)
		defer spanStore.Close()

		// Wait for the background goroutine to set initial status
		time.Sleep(250 * time.Millisecond)

		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()

		startTime := time.Now()

		// This should return when context is cancelled
		_, _ = spanStore.spanByBlockNumber(ctx, 100)

		elapsed := time.Since(startTime)

		// The function should return due to context cancellation
		// Note: The function might still succeed if it manages to get the span before context expires
		require.Less(t, elapsed, 500*time.Millisecond, "Should stop waiting when context is cancelled")
	})

	t.Run("multiple concurrent calls wait properly", func(t *testing.T) {
		mockClient := &MockSyncStatusClient{}
		// Start with catching up
		mockClient.SetSyncStatus(&ctypes.SyncInfo{CatchingUp: true})

		spanStore := NewSpanStore(mockClient, nil, "1337", nil)
		defer spanStore.Close()

		// Wait for the background goroutine to set initial status
		time.Sleep(250 * time.Millisecond)

		// Change to synced after delay
		go func() {
			time.Sleep(400 * time.Millisecond)
			mockClient.SetSyncStatus(&ctypes.SyncInfo{CatchingUp: false})
		}()

		var wg sync.WaitGroup
		results := make([]time.Duration, 3)

		// Launch multiple concurrent calls
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				startTime := time.Now()
				span, err := spanStore.spanByBlockNumber(t.Context(), uint64(100+idx*100))
				results[idx] = time.Since(startTime)
				require.NoError(t, err)
				require.NotNil(t, span)
			}(i)
		}

		wg.Wait()

		// All calls should have waited approximately the same amount
		for _, elapsed := range results {
			require.Greater(t, elapsed, 400*time.Millisecond, "Should wait for sync")
			require.Less(t, elapsed, 800*time.Millisecond, "Should not wait too long")
		}
	})
}

func TestSpanStore_WaitForNewSpan(t *testing.T) {
	author1 := "97538585a02A3f1B1297EB9979cE1b34ff953f1E"
	author2 := "eeE6f79486542f85290920073947bc9672C6ACE5"
	author1Address := common.HexToAddress(author1)
	span0 := makeTestSpan(0, 0, 99, author1)

	t.Run("success on first try", func(t *testing.T) {
		client := newDynamicHeimdallClient()
		span1 := makeTestSpan(1, 100, 200, author2)
		client.setSpans(map[uint64]*types.Span{0: span0, 1: span1}, span1)

		store := NewSpanStore(client, nil, "1337", nil)
		defer store.Close()

		found, err := store.waitForNewSpan(200, author1Address, 1*time.Second)
		require.NoError(t, err)
		require.True(t, found)
	})

	t.Run("success after update", func(t *testing.T) {
		client := newDynamicHeimdallClient()
		span1 := makeTestSpan(1, 100, 200, author1)
		client.setSpans(map[uint64]*types.Span{0: span0, 1: span1}, span1)

		store := NewSpanStore(client, nil, "1337", nil)
		defer store.Close()
		store.stopPollLoop()

		go func() {
			time.Sleep(100 * time.Millisecond) // Give waitForNewSpan time to start polling
			span2 := makeTestSpan(2, 150, 250, author2)
			client.setSpans(map[uint64]*types.Span{0: span0, 1: span1, 2: span2}, span2)
		}()

		found, err := store.waitForNewSpan(150, author1Address, 1*time.Second)
		require.NoError(t, err)
		require.True(t, found)
	})

	t.Run("timeout when producer does not change", func(t *testing.T) {
		client := newDynamicHeimdallClient()
		span1 := makeTestSpan(1, 100, 200, author1)
		client.setSpans(map[uint64]*types.Span{0: span0, 1: span1}, span1)

		store := NewSpanStore(client, nil, "1337", nil)
		defer store.Close()

		// Use a short timeout to ensure the test doesn't run for too long
		found, err := store.waitForNewSpan(150, author1Address, 250*time.Millisecond)
		require.NoError(t, err)
		require.False(t, found)
	})

	t.Run("heimdall unavailable is inconclusive", func(t *testing.T) {
		client := newDynamicHeimdallClient()
		client.setError(fmt.Errorf("heimdall connection error"))

		store := NewSpanStore(client, nil, "1337", nil)
		defer store.Close()

		found, err := store.waitForNewSpan(150, author1Address, 250*time.Millisecond)
		require.NoError(t, err)
		require.False(t, found)
	})

	t.Run("empty producers list initially", func(t *testing.T) {
		client := newDynamicHeimdallClient()
		span1 := makeTestSpan(1, 100, 200, author1)
		span1.SelectedProducers = []stakeTypes.Validator{} // Empty producer list
		client.setSpans(map[uint64]*types.Span{0: span0, 1: span1}, span1)

		store := NewSpanStore(client, nil, "1337", nil)
		defer store.Close()

		found, err := store.waitForNewSpan(150, author1Address, 1*time.Second)
		require.Error(t, err)
		require.False(t, found)
	})

	t.Run("target block not initially in span", func(t *testing.T) {
		client := newDynamicHeimdallClient()
		span1 := makeTestSpan(1, 100, 200, author1) // block 150 is now in this span
		client.setSpans(map[uint64]*types.Span{0: span0, 1: span1}, span1)

		store := NewSpanStore(client, nil, "1337", nil)
		defer store.Close()

		go func() {
			time.Sleep(100 * time.Millisecond)
			span2 := makeTestSpan(2, 150, 250, author2) // New span that contains the block
			client.setSpans(map[uint64]*types.Span{0: span0, 1: span1, 2: span2}, span2)
		}()

		found, err := store.waitForNewSpan(150, author1Address, 1*time.Second)
		require.NoError(t, err)
		require.True(t, found)
	})

	t.Run("target block past a recent cached span", func(t *testing.T) {
		client := newDynamicHeimdallClient()
		span1 := makeTestSpan(1, 100, 200, author1)
		client.setSpans(map[uint64]*types.Span{0: span0, 1: span1}, span1)
		store := NewSpanStore(nil, nil, "1337", nil)
		defer store.Close()
		store.heimdallClient = client
		require.NoError(t, store.updateHeimdallStatus(t.Context()))
		require.NoError(t, store.updateLatestSpan(t.Context()))

		span2 := makeTestSpan(2, 201, 300, author2)
		client.setSpans(map[uint64]*types.Span{0: span0, 1: span1, 2: span2}, span2)
		found, err := store.waitForNewSpan(250, author1Address, time.Second)

		require.NoError(t, err)
		require.True(t, found)
	})
}

func TestSpanStore_ConcurrentAccess(t *testing.T) {
	spanStore := NewSpanStore(&MockHeimdallClient{}, nil, "1337", nil)
	defer spanStore.Close()
	ctx := t.Context()

	const numGoroutines = 20
	var wg sync.WaitGroup

	// Test concurrent access to spanById.
	for i := range numGoroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			spanId := uint64(id + 1)
			span, err := spanStore.spanById(ctx, spanId)
			require.NoError(t, err)
			require.Equal(t, spanId, span.Id)
		}(i)
	}

	wg.Wait()

	// Verify that all spans are accessible.
	for i := range numGoroutines {
		spanId := uint64(i + 1)
		span, err := spanStore.spanById(ctx, spanId)
		require.NoError(t, err)
		require.Equal(t, spanId, span.Id)
	}
}

// TimeoutHeimdallClient simulates a heimdall client that times out or hangs on requests
type TimeoutHeimdallClient struct {
	timeout        time.Duration
	shouldTimeout  atomic.Bool
	shouldHangSpan atomic.Bool
}

func (h *TimeoutHeimdallClient) GetSpan(ctx context.Context, spanID uint64) (*types.Span, error) {
	if h.shouldTimeout.Load() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(h.timeout):
			return nil, fmt.Errorf("request timed out")
		}
	}

	// Return a basic span for testing
	validators := []*stakeTypes.Validator{
		{
			ValId:            1,
			Signer:           "0x96C42C56fdb78294F96B0cFa33c92bed7D75F96a",
			VotingPower:      100,
			ProposerPriority: 0,
		},
	}
	validatorSet := stakeTypes.ValidatorSet{
		Validators: validators,
		Proposer:   validators[0],
	}
	selectedProducers := []stakeTypes.Validator{
		{
			ValId:            1,
			Signer:           "0x96C42C56fdb78294F96B0cFa33c92bed7D75F96a",
			VotingPower:      100,
			ProposerPriority: 0,
		},
	}

	return &types.Span{
		Id:                spanID,
		StartBlock:        spanID * 100,
		EndBlock:          (spanID+1)*100 - 1,
		ValidatorSet:      validatorSet,
		SelectedProducers: selectedProducers,
	}, nil
}

func (h *TimeoutHeimdallClient) GetLatestSpan(ctx context.Context) (*types.Span, error) {
	if h.shouldHangSpan.Load() {
		// Simulate a hanging request that would block indefinitely
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(30 * time.Second): // Simulate the old behavior with 30s timeout
			return nil, fmt.Errorf("request timed out after 30s")
		}
	}
	return h.GetSpan(ctx, 1)
}

func (h *TimeoutHeimdallClient) FetchStatus(ctx context.Context) (*ctypes.SyncInfo, error) {
	if h.shouldTimeout.Load() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(h.timeout):
			return nil, fmt.Errorf("request timed out")
		}
	}
	return &ctypes.SyncInfo{CatchingUp: false}, nil
}

// Implement other required interface methods
func (h *TimeoutHeimdallClient) StateSyncEvents(ctx context.Context, fromID uint64, to int64) ([]*clerk.EventRecordWithTime, error) {
	panic("not implemented")
}
func (h *TimeoutHeimdallClient) FetchCheckpoint(ctx context.Context, number int64) (*checkpoint.Checkpoint, error) {
	panic("not implemented")
}
func (h *TimeoutHeimdallClient) FetchCheckpointCount(ctx context.Context) (int64, error) {
	panic("not implemented")
}
func (h *TimeoutHeimdallClient) FetchMilestone(ctx context.Context) (*milestone.Milestone, error) {
	panic("not implemented")
}
func (h *TimeoutHeimdallClient) FetchMilestoneCount(ctx context.Context) (int64, error) {
	panic("not implemented")
}
func (h *TimeoutHeimdallClient) Close() {}

func TestSpanStore_HeimdallDownTimeout(t *testing.T) {
	t.Run("heimdallStatus set to nil on FetchStatus error", func(t *testing.T) {
		// Create a client that will fail on FetchStatus
		mockClient := &TimeoutHeimdallClient{
			timeout: 10 * time.Millisecond, // Quick failure
		}
		mockClient.shouldTimeout.Store(true)

		spanStore := NewSpanStore(mockClient, nil, "1337", nil)
		defer spanStore.Close()

		// First set the status to non-nil value
		spanStore.heimdallStatus.Store(&ctypes.SyncInfo{CatchingUp: false})

		// Now call updateHeimdallStatus with a context that will cause FetchStatus to fail
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		err := spanStore.updateHeimdallStatus(ctx)

		// Should return an error
		require.Error(t, err)

		// heimdallStatus should be set to nil after the error
		status := spanStore.heimdallStatus.Load()
		require.Nil(t, status, "heimdallStatus should be nil after FetchStatus error")
	})

	t.Run("background goroutine sets heimdallStatus to nil on persistent errors", func(t *testing.T) {
		// Create a client that starts working then fails
		mockClient := &TimeoutHeimdallClient{
			timeout: 10 * time.Millisecond,
		}
		mockClient.shouldTimeout.Store(false)

		spanStore := NewSpanStore(mockClient, nil, "1337", nil)
		defer spanStore.Close()

		// Wait for initial successful status update
		time.Sleep(300 * time.Millisecond)

		// Verify status was set initially
		status := spanStore.heimdallStatus.Load()
		require.NotNil(t, status, "Status should be set initially")

		// Now make FetchStatus fail
		mockClient.shouldTimeout.Store(true)

		// Wait for the background goroutine to encounter the error
		time.Sleep(500 * time.Millisecond)

		// heimdallStatus should be nil after the error
		status = spanStore.heimdallStatus.Load()
		require.Nil(t, status, "heimdallStatus should be nil after FetchStatus starts failing")

		// Now make it work again
		mockClient.shouldTimeout.Store(false)

		// Wait for recovery
		time.Sleep(500 * time.Millisecond)

		// Status should be restored
		status = spanStore.heimdallStatus.Load()
		require.NotNil(t, status, "Status should be restored after recovery")
		require.False(t, status.CatchingUp, "Status should show not catching up after recovery")
	})
}

// TestSpanStore_PurgeCache_RaceWithPollLoop deterministically demonstrates the
// race between PurgeCache and the background polling goroutine started by
// NewSpanStore (span_store.go:62-89). The goroutine ticks every 200ms and calls
// updateLatestSpan, which writes the latest span back into latestSpanCache. If a
// tick falls between PurgeCache and the caller's next read, the "purge" is
// silently undone. Sleeping >200ms after PurgeCache forces the race to fire
// every run, exposing the flake that occasionally hits CI on TestSpanStore_PurgeCache.
func TestSpanStore_PurgeCache_RaceWithPollLoop(t *testing.T) {
	t.Parallel()
	spanStore := NewSpanStore(&MockHeimdallClient{}, nil, "1337", nil)
	defer spanStore.Close()
	ctx := t.Context()

	// Prime caches and let the poll loop populate heimdallStatus.
	span, err := spanStore.spanById(ctx, 2)
	require.NoError(t, err)
	spanStore.recordSpanRange(spanStore.rangeGeneration(), span.Id, span)
	spanStore.latestSpanCache.Store(span)
	require.Eventually(t, func() bool { return spanStore.heimdallStatus.Load() != nil },
		500*time.Millisecond, 20*time.Millisecond,
		"heimdallStatus must be populated by the poll loop before purge")

	spanStore.PurgeCache()

	// Wait past one tick of the background poll loop (200ms). On unpatched
	// SpanStore the loop re-populates latestSpanCache during this sleep,
	// silently undoing the purge.
	time.Sleep(300 * time.Millisecond)

	require.Nil(t, spanStore.latestSpanCache.Load(),
		"latestSpanCache must stay nil after PurgeCache — background poll loop is racing with the purge")
	require.Empty(t, spanStore.spanRanges, "spanRanges must stay empty after PurgeCache")
	require.Nil(t, spanStore.heimdallStatus.Load(),
		"heimdallStatus must be cleared by PurgeCache — otherwise stale CatchingUp:false "+
			"lets waitUntilHeimdallIsSynced skip refreshing against a swapped heimdall client")
}

func TestSpanStore_PurgeCache(t *testing.T) {
	t.Parallel()
	spanStore := NewSpanStore(&MockHeimdallClient{}, nil, "1337", nil)
	defer spanStore.Close()
	ctx := t.Context()

	// Populate the cache with some spans
	for i := uint64(0); i < 5; i++ {
		span, err := spanStore.spanById(ctx, i)
		require.NoError(t, err, "err in spanById for id=%d", i)
		require.NotNil(t, span)
	}

	// Verify cache is populated
	keys := spanStore.store.Keys()
	require.Len(t, keys, 5, "cache should have 5 spans")

	span, err := spanStore.spanById(ctx, 2)
	require.NoError(t, err)
	spanStore.recordSpanRange(spanStore.rangeGeneration(), span.Id, span)
	spanStore.latestSpanCache.Store(span)

	// Verify values are set
	require.NotEmpty(t, spanStore.spanRanges, "spanRanges should be set")
	require.NotNil(t, spanStore.latestSpanCache.Load(), "latestSpanCache should be set")

	// Purge the cache
	spanStore.PurgeCache()

	// Verify cache is cleared
	keys = spanStore.store.Keys()
	require.Len(t, keys, 0, "cache should be empty after purge")

	// Verify atomic values are reset
	require.Empty(t, spanStore.spanRanges, "spanRanges should be empty after purge")
	require.Nil(t, spanStore.latestSpanCache.Load(), "latestSpanCache should be nil after purge")

	// Verify we can still fetch spans after purge (cache miss should re-fetch)
	span, err = spanStore.spanById(ctx, 0)
	require.NoError(t, err, "should be able to fetch span after purge")
	require.Equal(t, uint64(0), span.Id, "span id should be 0")

	// Verify cache is being populated again
	keys = spanStore.store.Keys()
	require.Len(t, keys, 1, "cache should have 1 span after re-fetch")
}
