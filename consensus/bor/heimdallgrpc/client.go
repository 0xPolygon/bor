package heimdallgrpc

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	grpcRetry "github.com/grpc-ecosystem/go-grpc-middleware/retry"

	"github.com/ethereum/go-ethereum/consensus/bor/heimdall"
	"github.com/ethereum/go-ethereum/log"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	checkpointTypes "github.com/0xPolygon/heimdall-v2/x/checkpoint/types"
	clerkTypes "github.com/0xPolygon/heimdall-v2/x/clerk/types"
	milestoneTypes "github.com/0xPolygon/heimdall-v2/x/milestone/types"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
)

const (
	stateFetchLimit = 50
	defaultTimeout  = 30 * time.Second
)

var _ heimdall.LatestBlockTimer = (*HeimdallGRPCClient)(nil)

type HeimdallGRPCClient struct {
	conn                  *grpc.ClientConn
	timeout               time.Duration
	client                *heimdall.HeimdallClient
	borQueryClient        borTypes.QueryClient
	checkpointQueryClient checkpointTypes.QueryClient
	clerkQueryClient      clerkTypes.QueryClient
	milestoneQueryClient  milestoneTypes.QueryClient
	cmtServiceClient      cmtservice.ServiceClient
}

// NewHeimdallGRPCClient creates a new Heimdall gRPC client with appropriate credentials
// based on the provided address scheme.
func NewHeimdallGRPCClient(grpcAddress string, heimdallURL string, timeout time.Duration) (*HeimdallGRPCClient, error) {
	addr := grpcAddress
	var dialOpts []grpc.DialOption

	log.Info("Setting up Heimdall gRPC client", "address", grpcAddress)

	// URL mode
	if strings.Contains(grpcAddress, "://") {
		// Decide credentials and normalized address based on the provided scheme
		u, err := url.Parse(grpcAddress)
		if err != nil {
			log.Error("Invalid Heimdall gRPC URL", "url", grpcAddress, "err", err)
			return nil, err
		}

		switch u.Scheme {
		case "https":
			// Remote secure connection
			addr = u.Host
			if addr == "" {
				err := fmt.Errorf("invalid Heimdall gRPC https URL %q: empty host", grpcAddress)
				log.Error("Invalid Heimdall gRPC https URL", "url", grpcAddress, "err", err)
				return nil, err
			}

			tlsCfg := &tls.Config{
				ServerName: strings.Split(addr, ":")[0],
				MinVersion: tls.VersionTLS12,
			}
			dialOpts = append(dialOpts,
				grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
			)

		case "http":
			// plaintext only allowed for local host
			addr = u.Host
			if !isLocalhost(addr) {
				err := fmt.Errorf("insecure non-local Heimdall gRPC over http is not allowed (addr=%s); use https://host:port", addr)
				log.Error("Refusing insecure non-local Heimdall gRPC over http", "addr", addr, "err", err)
				return nil, err
			}
			dialOpts = append(dialOpts,
				grpc.WithTransportCredentials(insecure.NewCredentials()),
			)

		case "unix":
			// support unix://path for on-box Heimdall nodes
			path := u.Path
			if path == "" {
				err := fmt.Errorf("invalid unix Heimdall gRPC URL %q: empty path", grpcAddress)
				log.Error("Invalid unix Heimdall gRPC URL", "url", grpcAddress, "err", err)
				return nil, err
			}
			addr = "unix://" + path
			dialOpts = append(dialOpts,
				grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
					//nolint:noctx // used in grpc.WithContextDialer
					return net.DialTimeout("unix", strings.TrimPrefix(addr, "unix://"), timeout)
				}),
				grpc.WithTransportCredentials(insecure.NewCredentials()),
			)

		default:
			err := fmt.Errorf("unsupported Heimdall gRPC URL scheme %q in %q", u.Scheme, grpcAddress)
			log.Error("Unsupported Heimdall gRPC URL scheme", "url", grpcAddress, "scheme", u.Scheme, "err", err)
			return nil, err
		}
	} else {
		// No scheme provided, treat as host:port, but only allow if local
		if !isLocalhost(addr) {
			err := fmt.Errorf("insecure non-local Heimdall gRPC without scheme (addr=%s); use https://host:port", addr)
			log.Error("Refusing insecure non-local Heimdall gRPC without scheme", "addr", addr, "err", err)
			return nil, err
		}
		dialOpts = append(dialOpts,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		)
	}

	// Retry options
	retryOpts := []grpcRetry.CallOption{
		grpcRetry.WithMax(25),
		grpcRetry.WithBackoff(grpcRetry.BackoffLinear(5 * time.Second)),
		grpcRetry.WithCodes(codes.Internal, codes.Unavailable, codes.Aborted, codes.NotFound),
	}

	dialOpts = append(dialOpts,
		grpc.WithStreamInterceptor(grpcRetry.StreamClientInterceptor(retryOpts...)),
		grpc.WithUnaryInterceptor(grpcRetry.UnaryClientInterceptor(retryOpts...)),
	)

	// dial using address and dialOpts
	conn, err := grpc.NewClient(addr, dialOpts...)
	if err != nil {
		log.Error("Failed to connect to Heimdall gRPC", "addr", addr, "error", err)
		return nil, err
	}

	log.Info("Connected to Heimdall gRPC server", "grpcAddress", grpcAddress, "dialAddr", addr)

	// Bound each request by --bor.heimdalltimeout, falling back to the
	// default when it is unset.
	requestTimeout := timeout
	if requestTimeout <= 0 {
		requestTimeout = defaultTimeout
	}

	return &HeimdallGRPCClient{
		conn:                  conn,
		timeout:               requestTimeout,
		client:                heimdall.NewHeimdallClient(heimdallURL, timeout),
		borQueryClient:        borTypes.NewQueryClient(conn),
		checkpointQueryClient: checkpointTypes.NewQueryClient(conn),
		clerkQueryClient:      clerkTypes.NewQueryClient(conn),
		milestoneQueryClient:  milestoneTypes.NewQueryClient(conn),
		cmtServiceClient:      cmtservice.NewServiceClient(conn),
	}, nil
}

func (h *HeimdallGRPCClient) Close() {
	if h == nil || h.conn == nil {
		return
	}
	log.Debug("Shutdown detected, Closing Heimdall gRPC client")
	err := h.conn.Close()
	if err != nil {
		log.Error("Error closing Heimdall gRPC client connection", "err", err)
	}
}

func (h *HeimdallGRPCClient) FetchStatus(ctx context.Context) (*ctypes.SyncInfo, error) {
	return h.client.FetchStatus(ctx)
}

// LatestBlockTime returns the latest block time of the node behind the gRPC
// address. FetchStatus goes to the HTTP URL, which can be a different node.
func (h *HeimdallGRPCClient) LatestBlockTime(ctx context.Context) (time.Time, error) {
	reqCtx, cancel := context.WithTimeout(ctx, h.timeout)
	// Ride out a brief outage like the clerk query this check gates, but don't
	// retry refused calls: they go to the HTTP status below.
	res, err := h.cmtServiceClient.GetLatestBlock(reqCtx, &cmtservice.GetLatestBlockRequest{}, grpcRetry.WithCodes(codes.Unavailable))
	cancel()

	if err == nil {
		if b := res.GetSdkBlock(); b != nil {
			return b.Header.Time, nil
		}

		if b := res.GetBlock(); b != nil {
			return b.Header.Time, nil
		}
	}

	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return time.Time{}, err
	}

	// The node answered but can't serve this call: no CometBFT service, a proxy
	// that only routes module queries, or a block over the receive limit. Use
	// the HTTP status rather than treat a working node as down.
	syncInfo, err := h.client.FetchStatus(ctx)
	if err != nil {
		return time.Time{}, err
	}

	return syncInfo.LatestBlockTime, nil
}

// isLocalhost returns true if host/port refers to localhost/loopback.
func isLocalhost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
