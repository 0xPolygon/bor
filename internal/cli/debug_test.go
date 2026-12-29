package cli

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mitchellh/cli"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/ethereum/go-ethereum/internal/cli/server"
	"github.com/ethereum/go-ethereum/internal/cli/server/proto"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestCommand_DebugBlock(t *testing.T) {
	t.Parallel()

	// Start a blockchain in developer mode and get trace of block
	config := server.DefaultConfig()

	// enable developer mode
	config.Developer.Enabled = true
	config.Developer.Period = 2          // block time
	config.Developer.GasLimit = 11500000 // initial block gaslimit

	// enable archive mode for getting traces of ancient blocks
	config.GcMode = "archive"
	config.StateScheme = "hash"

	// start the mock server
	srv, err := server.CreateMockServer(config)
	require.NoError(t, err)

	defer server.CloseMockServer(srv)

	// get the grpc address
	grpcAddr := srv.GetGrpcAddr()

	// wait for 4 seconds to mine a 2 blocks
	time.Sleep(2 * time.Duration(config.Developer.Period) * time.Second)

	// add prefix for debug trace
	prefix := "bor-block-trace-"

	// output dir
	output := t.TempDir()

	// trace 1st block
	start := time.Now()
	res := traceBlock(grpcAddr, 1, output)
	require.Equal(t, 0, res)
	t.Logf("Completed trace of block %d in %d ms", 1, time.Since(start).Milliseconds())

	traces, err := filepath.Glob(filepath.Join(output, prefix+"*", "block.json"))
	require.NoError(t, err)
	require.Len(t, traces, 1)

	// adding this to avoid debug directory name conflicts
	time.Sleep(time.Second)

	// trace last/recent block
	start = time.Now()
	latestBlock := srv.GetLatestBlockNumber().Int64()
	res = traceBlock(grpcAddr, latestBlock, output)
	require.Equal(t, 0, res)
	t.Logf("Completed trace of block %d in %d ms", latestBlock, time.Since(start).Milliseconds())

	traces, err = filepath.Glob(filepath.Join(output, prefix+"*", "block.json"))
	require.NoError(t, err)
	require.Len(t, traces, 2)

	// verify if the trace files are created
	for _, dst := range traces {
		require.True(t, verify(dst), dst)
	}
}

func TestCommand_DebugBlockArgs(t *testing.T) {
	// Keep any archive written without a usable --output out of the source tree.
	t.Chdir(t.TempDir())

	recorder, addr := startDebugBlockRecorder(t)

	tests := []struct {
		name   string
		args   []string // "{out}" stands for a fresh output directory
		number int64    // block number the node is asked to trace
		err    string   // error printed when the arguments are rejected
	}{
		{"number before the flags", []string{"7", "--output", "{out}", "--address", addr}, 7, ""},
		{"number before an inline flag", []string{"7", "--output={out}", "--address", addr}, 7, ""},
		{"number after the flags", []string{"--output", "{out}", "--address", addr, "7"}, 7, ""},
		{"number between the flags", []string{"--address=" + addr, "7", "--output={out}"}, 7, ""},
		{"no number traces the latest block", []string{"--output", "{out}", "--address", addr}, int64(rpc.LatestBlockNumber), ""},
		{"block zero", []string{"0", "--output", "{out}", "--address", addr}, 0, ""},
		{"invalid number", []string{"abc", "--output", "{out}", "--address", addr}, 0, `invalid block number "abc"`},
		{"negative number", []string{"--output", "{out}", "--address", addr, "--", "-1"}, 0, `invalid block number "-1"`},
		{"two numbers", []string{"7", "8", "--output", "{out}", "--address", addr}, 0, "expected a single block number"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := t.TempDir()
			code, ui := runDebugBlock(tt.args, out)

			if tt.err != "" {
				require.Equal(t, 1, code)
				require.Contains(t, ui.ErrorWriter.String(), tt.err)
				require.Empty(t, recorder.requests())

				return
			}

			require.Equal(t, 0, code, ui.ErrorWriter.String())
			require.Equal(t, []int64{tt.number}, recorder.requests())

			traces, err := filepath.Glob(filepath.Join(out, "bor-block-trace-*", "block.json"))
			require.NoError(t, err)
			require.Len(t, traces, 1)
		})
	}
}

// debugBlockRecorder is a bor gRPC server that records the block number of
// every DebugBlock request and answers with an empty trace.
type debugBlockRecorder struct {
	proto.UnimplementedBorServer

	mu      sync.Mutex
	numbers []int64
}

func (s *debugBlockRecorder) DebugBlock(req *proto.DebugBlockRequest, stream proto.Bor_DebugBlockServer) error {
	s.mu.Lock()
	s.numbers = append(s.numbers, req.Number)
	s.mu.Unlock()

	return stream.Send(&proto.DebugFileResponse{
		Event: &proto.DebugFileResponse_Open_{Open: &proto.DebugFileResponse_Open{}},
	})
}

// requests returns the block numbers requested since the last call.
func (s *debugBlockRecorder) requests() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	numbers := s.numbers
	s.numbers = nil

	return numbers
}

// startDebugBlockRecorder serves a debugBlockRecorder on a free loopback port
// until the test ends and returns it with its address.
func startDebugBlockRecorder(t *testing.T) (*debugBlockRecorder, string) {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	recorder := &debugBlockRecorder{}
	srv := grpc.NewServer()
	proto.RegisterBorServer(srv, recorder)

	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()

	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-served)
	})

	return recorder, lis.Addr().String()
}

// runDebugBlock runs the debug block command with args, in which "{out}"
// stands for the output directory out.
func runDebugBlock(args []string, out string) (int, *cli.MockUi) {
	expanded := make([]string, len(args))
	for i, arg := range args {
		expanded[i] = strings.ReplaceAll(arg, "{out}", out)
	}

	ui := cli.NewMockUi()
	command := &DebugBlockCommand{Meta2: &Meta2{UI: ui}}

	return command.Run(expanded), ui
}

// traceBlock calls the cli command to trace a block
func traceBlock(addr string, number int64, output string) int {
	ui := cli.NewMockUi()
	command := &DebugBlockCommand{
		Meta2: &Meta2{
			UI:   ui,
			addr: addr,
		},
	}

	// run trace (by explicitly passing the output directory and grpc address)
	return command.Run([]string{strconv.FormatInt(number, 10), "--output", output, "--address", command.Meta2.addr})
}

// verify checks if the trace file is created at the destination
// directory or not
func verify(dst string) bool {
	if file, err := os.Stat(dst); err == nil {
		// check if the file has content
		if file.Size() > 0 {
			return true
		}
	}

	return false
}
