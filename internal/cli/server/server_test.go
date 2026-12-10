package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	protobor "github.com/0xPolygon/polyproto/bor"
	protoutil "github.com/0xPolygon/polyproto/utils"
)

func TestServer_DeveloperMode(t *testing.T) {
	t.Parallel()

	// get the default config
	config := DefaultConfig()

	// enable developer mode
	config.Developer.Enabled = true
	config.Developer.Period = 2 // block time

	// start the mock server
	server, err := CreateMockServer(config)
	assert.NoError(t, err)

	defer CloseMockServer(server)

	// record the initial block number
	startBlock := server.backend.BlockChain().CurrentBlock().Number.Int64()

	// Assert the chain advances by >= targetBlocks within a generous deadline.
	const targetBlocks = int64(3)
	deadline := time.Now().Add(time.Minute)

	for {
		mined := server.backend.BlockChain().CurrentBlock().Number.Int64() - startBlock
		if mined >= targetBlocks {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("developer mode mined only %d blocks before deadline, expected at least %d", mined, targetBlocks)
		}

		time.Sleep(100 * time.Millisecond)
	}
}

// TestPerformHealthChecks_NoConfig short-circuits when health config is absent.
// All gRPC-related telemetry knobs default to "off" and the function must
// return StatusOK without dereferencing the nil config.
func TestPerformHealthChecks_NoConfig(t *testing.T) {
	t.Parallel()

	srv := &Server{config: nil}
	got := srv.performHealthChecks(map[string]any{})
	require.Equal(t, StatusOK, got.Level)
	require.Equal(t, 0, got.Code)
	require.Equal(t, "", got.Message)
}

// TestPerformHealthChecks_NilHealthSection: same as above but config exists
// without a [health] block — must take the early-return path, not panic.
func TestPerformHealthChecks_NilHealthSection(t *testing.T) {
	t.Parallel()

	srv := &Server{config: &Config{Health: nil}}
	got := srv.performHealthChecks(map[string]any{
		"system": map[string]any{"goroutines_count": float64(99999)},
	})
	require.Equal(t, StatusOK, got.Level)
}

// TestPerformHealthChecks_GoroutinesThresholds drives the goroutine-count
// branches: under both, only over warn, over critical (which wins over warn),
// plus the "0 = disabled" sentinel.
func TestPerformHealthChecks_GoroutinesThresholds(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		warn    int
		max     int
		count   float64
		wantLvl HealthStatusLevel
		wantMsg string
	}{
		{"under both", 1000, 5000, 200, StatusOK, ""},
		{"over warn only", 100, 5000, 200, StatusWarn, "above the warning threshold"},
		{"over critical wins", 100, 1000, 5000, StatusCritical, "above the maximum threshold"},
		{"thresholds disabled by 0", 0, 0, 1_000_000, StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := &Server{config: &Config{Health: &HealthConfig{
				MaxGoRoutineThreshold:  tc.max,
				WarnGoRoutineThreshold: tc.warn,
			}}}
			resp := map[string]any{
				"system": map[string]any{"goroutines_count": tc.count},
			}
			got := srv.performHealthChecks(resp)
			require.Equal(t, tc.wantLvl, got.Level)
			if tc.wantMsg != "" {
				require.Contains(t, got.Message, tc.wantMsg)
			}
		})
	}
}

// TestPerformHealthChecks_PeerThresholds drives the peer-count branches.
// peer_count is read as int (not float64 like goroutine count).
func TestPerformHealthChecks_PeerThresholds(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		warn    int
		min     int
		count   int
		wantLvl HealthStatusLevel
		wantMsg string
	}{
		{"healthy", 5, 1, 50, StatusOK, ""},
		{"below warn only", 10, 1, 5, StatusWarn, "below the warning threshold"},
		{"below critical wins", 5, 10, 1, StatusCritical, "below the minimum threshold"},
		{"thresholds disabled by 0", 0, 0, 0, StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := &Server{config: &Config{Health: &HealthConfig{
				MinPeerThreshold:  tc.min,
				WarnPeerThreshold: tc.warn,
			}}}
			resp := map[string]any{
				"node_info": map[string]any{"peer_count": tc.count},
			}
			got := srv.performHealthChecks(resp)
			require.Equal(t, tc.wantLvl, got.Level)
			if tc.wantMsg != "" {
				require.Contains(t, got.Message, tc.wantMsg)
			}
		})
	}
}

// TestPerformHealthChecks_CombinedFailures verifies that both checks compose:
// a critical goroutines reading and a warn-level peer count must surface as
// Critical with both messages joined.
func TestPerformHealthChecks_CombinedFailures(t *testing.T) {
	t.Parallel()

	srv := &Server{config: &Config{Health: &HealthConfig{
		MaxGoRoutineThreshold:  1000,
		WarnGoRoutineThreshold: 500,
		MinPeerThreshold:       1,
		WarnPeerThreshold:      10,
	}}}
	resp := map[string]any{
		"system":    map[string]any{"goroutines_count": float64(5000)},
		"node_info": map[string]any{"peer_count": 5},
	}
	got := srv.performHealthChecks(resp)
	require.Equal(t, StatusCritical, got.Level)
	require.Contains(t, got.Message, "goroutines")
	require.Contains(t, got.Message, "peers")
}

// TestGetGrpcAddr returns the configured gRPC bind address verbatim.
func TestGetGrpcAddr(t *testing.T) {
	t.Parallel()

	srv := &Server{config: &Config{GRPC: &GRPCConfig{Addr: "127.0.0.1:3131"}}}
	require.Equal(t, "127.0.0.1:3131", srv.GetGrpcAddr())
}

// TestServer_GRPCHandlersHappyPath spins up a real mock server in dev mode,
// mines a few blocks, then exercises every gRPC handler that needs a live
// backend. Heavy test (~10s), but it's the only way to cover the actual
// proto-marshaling success paths in api_service.go.
func TestServer_GRPCHandlersHappyPath(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Developer.Enabled = true
	cfg.Developer.Period = 1

	srv, err := CreateMockServer(cfg)
	require.NoError(t, err)
	defer CloseMockServer(srv)

	// Mine a couple blocks so the latest is greater than genesis, and we have a non-genesis
	// header to query (GetAuthor / GetBlockInfoInBatch's author path requires blockNum > 0).
	require.Eventually(t, func() bool {
		return srv.GetLatestBlockNumber().Uint64() >= 2
	}, 10*time.Second, 100*time.Millisecond, "no blocks mined within 10s")

	ctx := context.Background()

	t.Run("HeaderByNumber latest tag", func(t *testing.T) {
		resp, err := srv.HeaderByNumber(ctx, &protobor.GetHeaderByNumberRequest{Number: "latest"})
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.NotNil(t, resp.Header)
		require.GreaterOrEqual(t, resp.Header.Number, uint64(1))
	})

	t.Run("HeaderByNumber hex zero returns genesis", func(t *testing.T) {
		resp, err := srv.HeaderByNumber(ctx, &protobor.GetHeaderByNumberRequest{Number: "0x0"})
		require.NoError(t, err)
		require.Equal(t, uint64(0), resp.Header.Number)
	})

	t.Run("BlockByNumber latest", func(t *testing.T) {
		resp, err := srv.BlockByNumber(ctx, &protobor.GetBlockByNumberRequest{Number: "latest"})
		require.NoError(t, err)
		require.NotNil(t, resp.Block)
		require.NotNil(t, resp.Block.Header)
	})

	t.Run("GetAuthor latest", func(t *testing.T) {
		resp, err := srv.GetAuthor(ctx, &protobor.GetAuthorRequest{Number: "latest"})
		require.NoError(t, err)
		require.NotNil(t, resp.Author)
	})

	t.Run("GetTdByNumber latest", func(t *testing.T) {
		resp, err := srv.GetTdByNumber(ctx, &protobor.GetTdByNumberRequest{Number: "latest"})
		require.NoError(t, err)
		require.GreaterOrEqual(t, resp.TotalDifficulty, uint64(1))
	})

	t.Run("GetTdByHash for known block", func(t *testing.T) {
		// First fetch the latest header so we have a valid hash, then look up TD by it.
		hr, err := srv.HeaderByNumber(ctx, &protobor.GetHeaderByNumberRequest{Number: "latest"})
		require.NoError(t, err)

		// Reconstruct the proto H256 from the header's parent hash; using
		// parent guarantees the hash exists on chain (non-zero TD).
		req := &protobor.GetTdByHashRequest{Hash: hr.Header.ParentHash}
		resp, err := srv.GetTdByHash(ctx, req)
		require.NoError(t, err)
		require.GreaterOrEqual(t, resp.TotalDifficulty, uint64(1))
	})

	// Asserting the engine-rejected error path here:
	t.Run("GetRootHash on ethash mock returns engine error", func(t *testing.T) {
		_, err := srv.GetRootHash(ctx, &protobor.GetRootHashRequest{StartBlockNumber: 0, EndBlockNumber: 1})
		require.Error(t, err)
	})

	t.Run("GetVoteOnHash on ethash mock returns engine error", func(t *testing.T) {
		_, err := srv.GetVoteOnHash(ctx, &protobor.GetVoteOnHashRequest{
			StartBlockNumber: 0, EndBlockNumber: 1,
			Hash: "0x0", MilestoneId: "test",
		})
		require.Error(t, err)
	})

	t.Run("GetBlockInfoInBatch for [0,2]", func(t *testing.T) {
		resp, err := srv.GetBlockInfoInBatch(ctx, &protobor.GetBlockInfoInBatchRequest{
			StartBlockNumber: 0,
			EndBlockNumber:   2,
		})
		require.NoError(t, err)
		require.Len(t, resp.Blocks, 3)
		require.NotNil(t, resp.Blocks[0].Header)
		// Block 0 (genesis) has no author per fetchBlockInfo's contract.
		require.Nil(t, resp.Blocks[0].Author, "genesis must have nil author")
		require.NotNil(t, resp.Blocks[1].Author, "non-genesis must have non-nil author")
	})

	t.Run("HeaderByNumber far-future returns NotFound", func(t *testing.T) {
		_, err := srv.HeaderByNumber(ctx, &protobor.GetHeaderByNumberRequest{
			Number: fmt.Sprintf("0x%x", uint64(1_000_000_000)),
		})
		st, ok := status.FromError(err)
		require.True(t, ok)
		require.Equal(t, codes.NotFound, st.Code())
	})

	t.Run("TransactionReceipt for unknown hash returns NotFound", func(t *testing.T) {
		// Random hash that won't match any tx; protoHashToCommon passes, then
		// the backend lookup misses → NotFound.
		hash := protoutil.ConvertHashToH256(common.HexToHash("0xdeadbeef"))
		_, err := srv.TransactionReceipt(ctx, &protobor.ReceiptRequest{Hash: hash})
		st, ok := status.FromError(err)
		require.True(t, ok)
		require.Equal(t, codes.NotFound, st.Code())
	})

	t.Run("BorBlockReceipt for unknown hash returns NotFound", func(t *testing.T) {
		hash := protoutil.ConvertHashToH256(common.HexToHash("0xfeedface"))
		_, err := srv.BorBlockReceipt(ctx, &protobor.ReceiptRequest{Hash: hash})
		st, ok := status.FromError(err)
		require.True(t, ok)
		require.Equal(t, codes.NotFound, st.Code())
	})

	t.Run("GetTdByHash for unknown hash returns NotFound", func(t *testing.T) {
		hash := protoutil.ConvertHashToH256(common.HexToHash("0xbaddcafe"))
		_, err := srv.GetTdByHash(ctx, &protobor.GetTdByHashRequest{Hash: hash})
		st, ok := status.FromError(err)
		require.True(t, ok)
		require.Equal(t, codes.NotFound, st.Code())
	})

	t.Run("GetLatestBlockNumber and GetGrpcAddr return server state", func(t *testing.T) {
		require.NotNil(t, srv.GetLatestBlockNumber())
		require.GreaterOrEqual(t, srv.GetLatestBlockNumber().Int64(), int64(1))
		require.NotEmpty(t, srv.GetGrpcAddr())
	})

	t.Run("getBorInfo populates expected fields", func(t *testing.T) {
		info := srv.getBorInfo()
		require.Contains(t, info, "chain_id")
		require.Contains(t, info, "latest_block_hash")
		require.Contains(t, info, "latest_block_number")
		require.Contains(t, info, "latest_block_timestamp")
		require.Contains(t, info, "peer_count")
		require.Contains(t, info, "sync_mode")
		require.Contains(t, info, "catching_up")
	})

	t.Run("customHealthServiceHandler responds with composed JSON", func(t *testing.T) {
		require.NoError(t, srv.setupHealthService())
		handler := srv.customHealthServiceHandler()

		req := httptest.NewRequest("GET", "/health", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, 200, rec.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Contains(t, body, "node_info")
		require.Contains(t, body, "status")
		require.Equal(t, false, body["error"])
	})
}

// TestWithGRPCListener: option function should wire the server's grpcServer
// using the provided listener. We feed it an arbitrary loopback listener,
// confirm the option callback succeeds, and immediately tear down the server
// to avoid leaking the Serve goroutine.
func TestWithGRPCListener(t *testing.T) {
	t.Parallel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	opt := WithGRPCListener(lis)
	// Server with no [grpc] block: tokenForInterceptor handles the nil case
	// internally, so the option must succeed without manual scaffolding.
	srv := &Server{}
	require.NoError(t, opt(srv, &Config{}))
	require.NotNil(t, srv.grpcServer, "WithGRPCListener must wire grpcServer")
	// GracefulStop drains the in-flight serve goroutine and closes the
	// listener so the test doesn't leak.
	srv.grpcServer.GracefulStop()
}

// The eth filter API that serves RPC must be the one with the chain config
// set, else eth_getBorBlockLogs fails on every call.
func TestServer_GetBorBlockLogsHasChainConfig(t *testing.T) {
	t.Parallel()

	config := DefaultConfig()
	config.Developer.Enabled = true
	config.Developer.Period = 2

	srv, err := CreateMockServer(config)
	require.NoError(t, err)

	defer CloseMockServer(srv)

	client := srv.node.Attach()
	defer client.Close()

	genesis := srv.backend.BlockChain().Genesis().Hash()

	var logs []json.RawMessage
	err = client.CallContext(context.Background(), &logs, "eth_getBorBlockLogs", map[string]any{"blockHash": genesis})
	require.NoError(t, err)
	require.Empty(t, logs)

	// Developer chains have no sprint schedule: a zero hash must not reach the
	// range scan.
	err = client.CallContext(context.Background(), &logs, "eth_getBorBlockLogs", map[string]any{"blockHash": common.Hash{}})
	require.ErrorContains(t, err, "unknown block")
}

func TestHeadAgeMs(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_000_000, 500_000_000)
	cases := []struct {
		name     string
		headTime uint64
		want     int64
	}{
		{"same second", 1_000_000, 500},
		{"behind", 999_990, 10_500},
		{"ahead of local clock", 1_000_005, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, headAgeMs(tc.headTime, now))
		})
	}
}

func TestBlocksBehind(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		head, highest uint64
		want          uint64
	}{
		{"peers ahead", 100, 107, 7},
		{"level with peers", 100, 100, 0},
		{"ahead of the last sync target", 100, 90, 0},
		{"no sync yet", 100, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, blocksBehind(tc.head, tc.highest))
		})
	}
}

func TestPerformHealthChecks_HeadAge(t *testing.T) {
	t.Parallel()

	info := func(behind any, ageMs any) map[string]any {
		return map[string]any{"blocks_behind": behind, "latest_block_age_ms": ageMs}
	}
	cases := []struct {
		name     string
		maxAge   time.Duration
		nodeInfo map[string]any
		wantLvl  HealthStatusLevel
	}{
		{"fresh head", 10 * time.Second, info(uint64(1), int64(2_000)), StatusOK},
		{"at the limit", 10 * time.Second, info(uint64(5), int64(10_000)), StatusOK},
		{"stale head behind peers", 10 * time.Second, info(uint64(1), int64(10_001)), StatusCritical},
		{"stale head, no peer ahead", 10 * time.Second, info(uint64(0), int64(3_600_000)), StatusOK},
		{"disabled by 0", 0, info(uint64(50), int64(3_600_000)), StatusOK},
		{"age missing", 10 * time.Second, map[string]any{"blocks_behind": uint64(5)}, StatusOK},
		{"age wrong type", 10 * time.Second, info(uint64(5), "60000"), StatusOK},
		{"blocks behind missing", 10 * time.Second, map[string]any{"latest_block_age_ms": int64(60_000)}, StatusOK},
		{"blocks behind wrong type", 10 * time.Second, info(5, int64(60_000)), StatusOK},
		{"node_info missing", 10 * time.Second, nil, StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := &Server{config: &Config{Health: &HealthConfig{MaxHeadAge: tc.maxAge}}}
			resp := map[string]any{}
			if tc.nodeInfo != nil {
				resp["node_info"] = tc.nodeInfo
			}
			got := srv.performHealthChecks(resp)
			require.Equal(t, tc.wantLvl, got.Level)
			if tc.wantLvl == StatusCritical {
				require.Contains(t, got.Message, "maximum head age")
			} else {
				require.Empty(t, got.Message)
			}
		})
	}
}

// TestPerformHealthChecks_HeadAgeOverridesWarn checks that a stale head is
// critical even when another check only warns.
func TestPerformHealthChecks_HeadAgeOverridesWarn(t *testing.T) {
	t.Parallel()

	srv := &Server{config: &Config{Health: &HealthConfig{
		WarnPeerThreshold: 10,
		MaxHeadAge:        5 * time.Second,
	}}}
	got := srv.performHealthChecks(map[string]any{
		"node_info": map[string]any{"peer_count": 5, "blocks_behind": uint64(12), "latest_block_age_ms": int64(30_000)},
	})
	require.Equal(t, StatusCritical, got.Level)
	require.Contains(t, got.Message, "peers")
	require.Contains(t, got.Message, "maximum head age")
}

func TestHealthHTTPStatus(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		config   *Config
		level    HealthStatusLevel
		upstream int
		want     int
	}{
		{"critical with 503 enabled", &Config{Health: &HealthConfig{CriticalReturns503: true}}, StatusCritical, 200, 503},
		{"warn with 503 enabled", &Config{Health: &HealthConfig{CriticalReturns503: true}}, StatusWarn, 200, 200},
		{"ok with 503 enabled", &Config{Health: &HealthConfig{CriticalReturns503: true}}, StatusOK, 200, 200},
		{"critical with 503 disabled", &Config{Health: &HealthConfig{}}, StatusCritical, 200, 200},
		{"critical without health config", &Config{}, StatusCritical, 200, 200},
		{"critical without config", nil, StatusCritical, 200, 200},
		{"upstream status kept", &Config{Health: &HealthConfig{CriticalReturns503: true}}, StatusOK, 500, 500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := &Server{config: tc.config}
			require.Equal(t, tc.want, srv.healthHTTPStatus(HealthStatus{Level: tc.level}, tc.upstream))
		})
	}
}

// healthBody is the part of the /health response the endpoint tests read.
type healthBody struct {
	NodeInfo map[string]any `json:"node_info"`
	Status   struct {
		Level   string `json:"level"`
		Message string `json:"message"`
	} `json:"status"`
}

// serveHealth calls the real /health handler on a dev-mode node. Its head is
// the genesis block and it has no peers.
func serveHealth(t *testing.T, health func(*HealthConfig)) (int, healthBody) {
	t.Helper()

	cfg := DefaultConfig()
	cfg.Developer.Enabled = true
	cfg.Developer.Period = 0
	health(cfg.Health)

	srv, err := CreateMockServer(cfg)
	require.NoError(t, err)
	defer CloseMockServer(srv)

	rec := httptest.NewRecorder()
	srv.customHealthServiceHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	var body healthBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return rec.Code, body
}

// TestHealthEndpoint_StaleHeadNoPeerAhead covers a chain that stopped producing
// blocks: the head is far older than the limit, but no peer holds a newer one.
func TestHealthEndpoint_StaleHeadNoPeerAhead(t *testing.T) {
	code, body := serveHealth(t, func(h *HealthConfig) {
		h.MaxHeadAge = time.Second
		h.CriticalReturns503 = true
	})

	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "OK", body.Status.Level)
	require.Empty(t, body.Status.Message)
	require.Greater(t, body.NodeInfo["latest_block_age_ms"], float64(time.Second.Milliseconds()))
	require.Equal(t, float64(0), body.NodeInfo["blocks_behind"])
	require.Equal(t, body.NodeInfo["latest_block_number"], body.NodeInfo["highest_known_block"])
}

// TestHealthEndpoint_CriticalStatus checks the HTTP status of a critical
// response, using the peer threshold because the node has no peers.
func TestHealthEndpoint_CriticalStatus(t *testing.T) {
	cases := []struct {
		name       string
		return503  bool
		wantStatus int
	}{
		{"critical returns 503", true, http.StatusServiceUnavailable},
		{"critical keeps 200 by default", false, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := serveHealth(t, func(h *HealthConfig) {
				h.MinPeerThreshold = 1
				h.CriticalReturns503 = tc.return503
			})

			require.Equal(t, tc.wantStatus, code)
			require.Equal(t, "CRITICAL", body.Status.Level)
			require.Contains(t, body.Status.Message, "peers")
		})
	}
}

// TestWarnDeprecatedLogOptions checks that log.backtrace and log.debug, which
// the logger no longer supports, are reported instead of being accepted silently.
func TestWarnDeprecatedLogOptions(t *testing.T) {
	t.Parallel()

	const (
		backtraceWarning = "Option log.backtrace is deprecated and has no effect"
		debugWarning     = "Option log.debug is deprecated and has no effect"
	)

	cases := []struct {
		name          string
		logging       LoggingConfig
		wantBacktrace bool
		wantDebug     bool
	}{
		{name: "defaults", logging: *DefaultConfig().Logging},
		{name: "other options", logging: LoggingConfig{Vmodule: "p2p=4", Json: true, EnableBlockTracking: true}},
		{name: "backtrace", logging: LoggingConfig{Backtrace: "block.go:271"}, wantBacktrace: true},
		{name: "debug", logging: LoggingConfig{Debug: true}, wantDebug: true},
		{name: "both", logging: LoggingConfig{Backtrace: "block.go:271", Debug: true}, wantBacktrace: true, wantDebug: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var output bytes.Buffer
			warnDeprecatedLogOptions(log.NewLogger(log.LogfmtHandlerWithLevel(&output, log.LevelWarn)), tc.logging)

			logs := output.String()
			require.Equal(t, tc.wantBacktrace, strings.Contains(logs, backtraceWarning), "backtrace warning; logs: %s", logs)
			require.Equal(t, tc.wantDebug, strings.Contains(logs, debugWarning), "debug warning; logs: %s", logs)
		})
	}
}
