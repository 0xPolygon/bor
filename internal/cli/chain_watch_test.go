package cli

import (
	"net"
	"os"
	"os/signal"
	"runtime"
	"testing"
	"time"

	"github.com/mitchellh/cli"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/ethereum/go-ethereum/internal/cli/server/proto"
)

// idleChainWatchServer serves ChainWatch streams that send nothing and stay
// open until the client ends them, as a node with no chain events does.
type idleChainWatchServer struct {
	proto.UnimplementedBorServer

	opened chan struct{} // receives when a stream opens
	ended  chan struct{} // closed when the stream ends
}

func (s *idleChainWatchServer) ChainWatch(_ *proto.ChainWatchRequest, stream proto.Bor_ChainWatchServer) error {
	s.opened <- struct{}{}

	<-stream.Context().Done()
	close(s.ended)

	return stream.Context().Err()
}

// startIdleChainWatchServer serves an idleChainWatchServer on a loopback
// port until the test ends, and returns it with its address.
func startIdleChainWatchServer(t *testing.T) (*idleChainWatchServer, string) {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	node := &idleChainWatchServer{opened: make(chan struct{}, 1), ended: make(chan struct{})}
	srv := grpc.NewServer()
	proto.RegisterBorServer(srv, node)

	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-served)
	})

	return node, lis.Addr().String()
}

// TestChainWatchCommandStopsOnInterrupt checks that an interrupt ends
// `bor chain watch` and its stream on the node, also while the node has no
// event to send.
func TestChainWatchCommandStopsOnInterrupt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Interrupt cannot be sent to a process on Windows")
	}

	t.Setenv("BOR_GRPC_TOKEN", "")

	// Keeps the test binary alive should the interrupt arrive before the
	// command handles interrupts itself.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	t.Cleanup(func() { signal.Stop(interrupts) })

	node, addr := startIdleChainWatchServer(t)
	command := &ChainWatchCommand{Meta2: &Meta2{UI: cli.NewMockUi()}}
	exit := make(chan int, 1)

	go func() { exit <- command.Run([]string{"--address", addr}) }()

	select {
	case <-node.opened:
	case <-time.After(10 * time.Second):
		t.Fatal("chain watch opened no stream")
	}

	self, err := os.FindProcess(os.Getpid())
	require.NoError(t, err)
	require.NoError(t, self.Signal(os.Interrupt))

	select {
	case code := <-exit:
		require.Equal(t, 0, code)
	case <-time.After(10 * time.Second):
		t.Fatal("chain watch kept running after an interrupt")
	}

	select {
	case <-node.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream on the node outlived the interrupted chain watch")
	}
}
