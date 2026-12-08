package heimdallgrpc

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/ethereum/go-ethereum/metrics"

	checkpointTypes "github.com/0xPolygon/heimdall-v2/x/checkpoint/types"
)

// fakeCheckpointQueryClient fails every checkpoint query with err, or answers
// it with an empty checkpoint when err is nil.
type fakeCheckpointQueryClient struct {
	checkpointTypes.QueryClient
	err error
}

func (f *fakeCheckpointQueryClient) GetCheckpointLatest(context.Context, *checkpointTypes.QueryCheckpointLatestRequest, ...grpc.CallOption) (*checkpointTypes.QueryCheckpointLatestResponse, error) {
	if f.err != nil {
		return nil, f.err
	}

	return &checkpointTypes.QueryCheckpointLatestResponse{}, nil
}

func (f *fakeCheckpointQueryClient) GetCheckpoint(context.Context, *checkpointTypes.QueryCheckpointRequest, ...grpc.CallOption) (*checkpointTypes.QueryCheckpointResponse, error) {
	if f.err != nil {
		return nil, f.err
	}

	return &checkpointTypes.QueryCheckpointResponse{}, nil
}

// TestFetchCheckpointMetersRequestOutcome: a failed FetchCheckpoint must be
// counted in client/requests/checkpoint/invalid and a successful one in
// client/requests/checkpoint/valid, both for the latest checkpoint and for a
// checkpoint by number. It reads the process-wide request meters, so it must
// not run in parallel.
func TestFetchCheckpointMetersRequestOutcome(t *testing.T) {
	const (
		validMeter   = "client/requests/checkpoint/valid"
		invalidMeter = "client/requests/checkpoint/invalid"
	)

	errQuery := errors.New("checkpoint query failed")

	tests := []struct {
		name        string
		number      int64
		err         error
		wantValid   int64
		wantInvalid int64
	}{
		{"latest succeeds", -1, nil, 1, 0},
		{"latest fails", -1, errQuery, 0, 1},
		{"by number succeeds", 7, nil, 1, 0},
		{"by number fails", 7, errQuery, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &HeimdallGRPCClient{
				checkpointQueryClient: &fakeCheckpointQueryClient{err: tt.err},
				timeout:               defaultTimeout,
			}
			valid, invalid := meterCount(t, validMeter), meterCount(t, invalidMeter)

			_, err := client.FetchCheckpoint(t.Context(), tt.number)
			require.ErrorIs(t, err, tt.err)

			require.Equal(t, tt.wantValid, meterCount(t, validMeter)-valid, validMeter)
			require.Equal(t, tt.wantInvalid, meterCount(t, invalidMeter)-invalid, invalidMeter)
		})
	}
}

// meterCount returns the current count of the registered meter name.
func meterCount(t *testing.T, name string) int64 {
	t.Helper()

	m, ok := metrics.DefaultRegistry.Get(name).(*metrics.Meter)
	require.True(t, ok, "meter %q is not registered", name)

	return m.Snapshot().Count()
}
