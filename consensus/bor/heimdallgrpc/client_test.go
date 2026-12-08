package heimdallgrpc

import (
	"context"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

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

// spanBorServer answers GetSpanById and counts the requests it serves.
type spanBorServer struct {
	borTypes.UnimplementedQueryServer
	hits atomic.Int32
}

func (s *spanBorServer) GetSpanById(_ context.Context, req *borTypes.QuerySpanByIdRequest) (*borTypes.QuerySpanByIdResponse, error) {
	s.hits.Add(1)

	id, err := strconv.ParseUint(req.Id, 10, 64)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	return &borTypes.QuerySpanByIdResponse{Span: &borTypes.Span{Id: id}}, nil
}

func newSpanHeimdall(t *testing.T) (string, *spanBorServer) {
	t.Helper()

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	backend := &spanBorServer{}
	srv := grpc.NewServer()
	borTypes.RegisterQueryServer(srv, backend)

	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	return lis.Addr().String(), backend
}

// A gRPC endpoint that refuses connections or never answers fails with a
// DeadlineExceeded status once the request timeout runs out. The failover
// client must move on to the next endpoint instead of returning that error.
func TestMultiHeimdallClientFailsOverFromDownEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		primary func(*testing.T) string
	}{
		{"connection refused", func(*testing.T) string { return "127.0.0.1:1" }},
		{"server stalled", func(t *testing.T) string {
			addr, _ := newStalledHeimdall(t)
			return addr
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Health probes go over HTTP; point them nowhere so only the gRPC
			// errors drive the failover. The backup gets a long timeout so a
			// slow test machine can't fail its answer.
			primary, err := NewHeimdallGRPCClient(tt.primary(t), "http://127.0.0.1:1", 500*time.Millisecond)
			require.NoError(t, err)

			backupAddr, backup := newSpanHeimdall(t)
			secondary, err := NewHeimdallGRPCClient(backupAddr, "http://127.0.0.1:1", 10*time.Second)
			require.NoError(t, err)

			multi, err := heimdall.NewMultiHeimdallClient(primary, secondary)
			require.NoError(t, err)
			defer multi.Close() // closes primary and secondary too

			span, err := multi.GetSpan(t.Context(), 7)
			require.NoError(t, err)
			require.Equal(t, uint64(7), span.Id)
			require.Equal(t, int32(1), backup.hits.Load())
		})
	}
}
