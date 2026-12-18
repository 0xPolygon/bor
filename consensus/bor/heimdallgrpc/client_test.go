package heimdallgrpc

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ethereum/go-ethereum/consensus/bor/heimdall"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	clerkTypes "github.com/0xPolygon/heimdall-v2/x/clerk/types"
)

type stalledBorServer struct {
	borTypes.UnimplementedQueryServer
}

func (stalledBorServer) GetSpanById(ctx context.Context, _ *borTypes.QuerySpanByIdRequest) (*borTypes.QuerySpanByIdResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (stalledBorServer) GetLatestSpan(ctx context.Context, _ *borTypes.QueryLatestSpanRequest) (*borTypes.QueryLatestSpanResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type stalledClerkServer struct {
	clerkTypes.UnimplementedQueryServer
}

func (stalledClerkServer) GetRecordListWithTime(ctx context.Context, _ *clerkTypes.RecordListWithTimeRequest) (*clerkTypes.RecordListWithTimeResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// newStalledHeimdall also returns the time left on the deadline of the
// first request it receives, so tests can check which timeout was applied.
func newStalledHeimdall(t *testing.T) (string, <-chan time.Duration) {
	t.Helper()

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	remaining := make(chan time.Duration, 1)
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if deadline, ok := ctx.Deadline(); ok {
			select {
			case remaining <- time.Until(deadline):
			default:
			}
		}
		return handler(ctx, req)
	}))
	borTypes.RegisterQueryServer(srv, &stalledBorServer{})
	clerkTypes.RegisterQueryServer(srv, &stalledClerkServer{})

	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	return lis.Addr().String(), remaining
}

func TestRequestsHonorConfiguredTimeout(t *testing.T) {
	t.Parallel()

	const timeout = 200 * time.Millisecond

	tests := []struct {
		name string
		call func(context.Context, *HeimdallGRPCClient) error
	}{
		{"GetSpan", func(ctx context.Context, c *HeimdallGRPCClient) error {
			_, err := c.GetSpan(ctx, 1)
			return err
		}},
		{"GetLatestSpan", func(ctx context.Context, c *HeimdallGRPCClient) error {
			_, err := c.GetLatestSpan(ctx)
			return err
		}},
		{"StateSyncEvents", func(ctx context.Context, c *HeimdallGRPCClient) error {
			_, err := c.StateSyncEvents(ctx, 1, time.Now().Unix())
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			addr, remaining := newStalledHeimdall(t)
			client, err := NewHeimdallGRPCClient(addr, "http://127.0.0.1:1", timeout)
			require.NoError(t, err)
			defer client.Close()

			err = tt.call(t.Context(), client)
			require.Equal(t, codes.DeadlineExceeded, status.Code(err), "unexpected error: %v", err)

			// The server must see the configured deadline, not the 30s default.
			select {
			case left := <-remaining:
				require.Positive(t, left)
				require.LessOrEqual(t, left, timeout)
			default:
				t.Fatal("request reached the server without a deadline")
			}
		})
	}
}

func TestUnsetTimeoutFallsBackToDefault(t *testing.T) {
	t.Parallel()

	client, err := NewHeimdallGRPCClient("127.0.0.1:1", "http://127.0.0.1:1", 0)
	require.NoError(t, err)
	defer client.Close()

	require.Equal(t, defaultTimeout, client.timeout)
}

type fakeCmtServiceClient struct {
	cmtservice.ServiceClient
	res *cmtservice.GetLatestBlockResponse
	err error
}

func (f *fakeCmtServiceClient) GetLatestBlock(_ context.Context, _ *cmtservice.GetLatestBlockRequest, _ ...grpc.CallOption) (*cmtservice.GetLatestBlockResponse, error) {
	return f.res, f.err
}

func TestLatestBlockTime(t *testing.T) {
	t.Parallel()

	grpcTime := time.Unix(2_000, 0).UTC()
	httpTime := time.Unix(1_000, 0).UTC()

	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"latest_block_time":%q}`, httpTime.Format(time.RFC3339Nano))
	}))
	t.Cleanup(statusServer.Close)

	tests := []struct {
		name    string
		fake    *fakeCmtServiceClient
		want    time.Time
		wantErr bool
	}{
		{"gRPC node's block time", &fakeCmtServiceClient{res: &cmtservice.GetLatestBlockResponse{SdkBlock: &cmtservice.Block{Header: cmtservice.Header{Time: grpcTime}}}}, grpcTime, false},
		{"node without the CometBFT service uses HTTP status", &fakeCmtServiceClient{err: status.Error(codes.Unimplemented, "unknown service")}, httpTime, false},
		{"proxy refusing the call uses HTTP status", &fakeCmtServiceClient{err: status.Error(codes.PermissionDenied, "not allowed")}, httpTime, false},
		{"block over the receive limit uses HTTP status", &fakeCmtServiceClient{err: status.Error(codes.ResourceExhausted, "too large")}, httpTime, false},
		{"block in the deprecated field", &fakeCmtServiceClient{res: &cmtservice.GetLatestBlockResponse{Block: &cmtproto.Block{Header: cmtproto.Header{Time: grpcTime}}}}, grpcTime, false},
		{"response without a block uses HTTP status", &fakeCmtServiceClient{res: &cmtservice.GetLatestBlockResponse{}}, httpTime, false},
		{"unreachable node is reported", &fakeCmtServiceClient{err: status.Error(codes.Unavailable, "down")}, time.Time{}, true},
		{"timed out node is reported", &fakeCmtServiceClient{err: status.Error(codes.DeadlineExceeded, "slow")}, time.Time{}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := &HeimdallGRPCClient{
				cmtServiceClient: tt.fake,
				client:           heimdall.NewHeimdallClient(statusServer.URL, time.Second),
				timeout:          time.Second,
			}

			got, err := client.LatestBlockTime(t.Context())
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.True(t, tt.want.Equal(got), "got %v want %v", got, tt.want)
		})
	}
}

// flakyCmtServer fails GetLatestBlock with code for its first failures calls.
type flakyCmtServer struct {
	cmtservice.UnimplementedServiceServer
	code     codes.Code
	failures int32
	calls    atomic.Int32
	time     time.Time
}

func (s *flakyCmtServer) GetLatestBlock(_ context.Context, _ *cmtservice.GetLatestBlockRequest) (*cmtservice.GetLatestBlockResponse, error) {
	if s.calls.Add(1) <= s.failures {
		return nil, status.Error(s.code, "not now")
	}

	return &cmtservice.GetLatestBlockResponse{SdkBlock: &cmtservice.Block{Header: cmtservice.Header{Time: s.time}}}, nil
}

func TestLatestBlockTime_Retries(t *testing.T) {
	grpcTime := time.Unix(2_000, 0).UTC()
	httpTime := time.Unix(1_000, 0).UTC()

	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"latest_block_time":%q}`, httpTime.Format(time.RFC3339Nano))
	}))
	t.Cleanup(statusServer.Close)

	tests := []struct {
		name      string
		code      codes.Code
		want      time.Time
		wantCalls int32
	}{
		// A brief outage is retried inside the call.
		{"unavailable once", codes.Unavailable, grpcTime, 2},
		// A refused call goes to the HTTP status without retrying.
		{"not found", codes.NotFound, httpTime, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)

			cmt := &flakyCmtServer{code: tt.code, failures: 1, time: grpcTime}
			srv := grpc.NewServer()
			cmtservice.RegisterServiceServer(srv, cmt)

			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(srv.Stop)

			client, err := NewHeimdallGRPCClient(lis.Addr().String(), statusServer.URL, 30*time.Second)
			require.NoError(t, err)
			t.Cleanup(client.Close)

			got, err := client.LatestBlockTime(t.Context())
			require.NoError(t, err)
			require.True(t, tt.want.Equal(got), "got %v want %v", got, tt.want)
			require.Equal(t, tt.wantCalls, cmt.calls.Load())
		})
	}
}
