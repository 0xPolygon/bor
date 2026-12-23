package server

import (
	"context"
	"encoding/binary"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/internal/cli/server/proto"
)

func TestGatherBlocks(t *testing.T) {
	type c struct {
		ABlock *big.Int
		BBlock *big.Int
	}

	type d struct {
		DBlock uint64
	}

	val := &c{
		BBlock: new(big.Int).SetInt64(1),
	}
	val2 := &d{
		DBlock: 10,
	}

	expect := []*proto.StatusResponse_Fork{
		{
			Name:     "A",
			Disabled: true,
		},
		{
			Name:  "B",
			Block: 1,
		},
		{
			Name:  "D",
			Block: 10,
		},
	}

	res := gatherForks(val, val2)
	assert.Equal(t, res, expect)
}

// chainWatchStream stands in for the gRPC stream of a ChainWatch client.
// Like a stream whose flow-control window is used up, Send blocks while the
// client is not reading, until it reads again or the stream ends.
type chainWatchStream struct {
	grpc.ServerStream

	ctx     context.Context
	cancel  context.CancelFunc // ends the stream, as a client going away does
	sending chan struct{}      // closed by the first Send
	once    sync.Once

	mu      sync.Mutex
	reading chan struct{} // closed while the client reads its stream
	got     []*proto.ChainWatchResponse
}

func (s *chainWatchStream) Context() context.Context {
	return s.ctx
}

func (s *chainWatchStream) Send(msg *proto.ChainWatchResponse) error {
	s.once.Do(func() { close(s.sending) })

	s.mu.Lock()
	reading := s.reading
	s.mu.Unlock()

	select {
	case <-reading:
	case <-s.ctx.Done():
		return s.ctx.Err()
	}

	s.mu.Lock()
	s.got = append(s.got, msg)
	s.mu.Unlock()

	return nil
}

func (s *chainWatchStream) stopReading() {
	s.mu.Lock()
	s.reading = make(chan struct{})
	s.mu.Unlock()
}

func (s *chainWatchStream) resumeReading() {
	s.mu.Lock()
	close(s.reading)
	s.mu.Unlock()
}

// forkWriter writes side blocks, which BlockChain announces on
// chain2HeadFeed while holding chainmu, and records their hashes in order.
type forkWriter struct {
	bc     *core.BlockChain
	hashes []string
}

func (w *forkWriter) write() error {
	genesis := w.bc.Genesis()

	statedb, err := w.bc.StateAt(genesis.Root())
	if err != nil {
		return err
	}

	// With no difficulty of its own the block never outweighs the canonical
	// chain, whatever the dev miner does meanwhile.
	block := types.NewBlockWithHeader(&types.Header{
		ParentHash: genesis.Hash(),
		Root:       genesis.Root(),
		Number:     big.NewInt(1),
		Difficulty: common.Big0,
		GasLimit:   genesis.GasLimit(),
		BaseFee:    genesis.BaseFee(),
		Time:       genesis.Time() + 1,
		Extra:      binary.BigEndian.AppendUint64(nil, uint64(len(w.hashes))), // unique hash
	})

	if _, err := w.bc.WriteBlockAndSetHead(block, nil, nil, statedb, false); err != nil {
		return err
	}

	w.hashes = append(w.hashes, block.Hash().String())

	return nil
}

// startDevNode starts a dev-mode node that is closed with the test.
func startDevNode(t *testing.T) *Server {
	t.Helper()

	config := DefaultConfig()
	config.Developer.Enabled = true
	config.Developer.Period = 2

	srv, err := CreateMockServer(config)
	require.NoError(t, err)
	t.Cleanup(func() { CloseMockServer(srv) })

	return srv
}

// serveChainWatch runs ChainWatch on srv for a new, reading client. The
// returned channel receives what ChainWatch returns.
func serveChainWatch(t *testing.T, srv *Server) (*chainWatchStream, <-chan error) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	stream := &chainWatchStream{ctx: ctx, cancel: cancel, sending: make(chan struct{}), reading: make(chan struct{})}
	close(stream.reading)

	done := make(chan error, 1)
	go func() { done <- srv.ChainWatch(&proto.ChainWatchRequest{}, stream) }()

	return stream, done
}

// watchChain runs ChainWatch on srv like serveChainWatch, and returns once
// ChainWatch is subscribed to chain events. Events come from forks.
func watchChain(t *testing.T, srv *Server, forks *forkWriter) (*chainWatchStream, <-chan error) {
	t.Helper()

	stream, done := serveChainWatch(t, srv)

	// An event written before ChainWatch subscribed never reaches the
	// client, so write fork blocks until one does.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		require.NoError(t, forks.write())

		select {
		case <-stream.sending:
			return stream, done
		case err := <-done:
			t.Fatalf("ChainWatch returned before sending an event: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}

	t.Fatal("ChainWatch sent no event")

	return nil, nil
}

// chainWatchResult waits for ChainWatch to return and returns its error.
func chainWatchResult(t *testing.T, done <-chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("ChainWatch did not return after its stream ended")
		return nil
	}
}

// TestChainWatchStalledClientDoesNotBlockChainWrites checks that a ChainWatch
// client that stops reading, such as `bor chain watch | less` left paused,
// cannot hold up the chain: chain2HeadFeed is sent to with chainmu held, so
// an undrained subscription would stall block import and the miner.
func TestChainWatchStalledClientDoesNotBlockChainWrites(t *testing.T) {
	srv := startDevNode(t)
	forks := &forkWriter{bc: srv.backend.BlockChain()}
	stream, done := watchChain(t, srv, forks)

	stream.stopReading()

	// Far more events than ChainWatch may hold for a client.
	const forkWrites = 1000

	var writeErr error

	writing := make(chan struct{})
	go func() {
		defer close(writing)

		for range forkWrites {
			if writeErr = forks.write(); writeErr != nil || stream.ctx.Err() != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		stream.cancel()
		<-writing
	})

	select {
	case <-writing:
		require.NoError(t, writeErr)
	case <-time.After(30 * time.Second):
		t.Fatal("chain writes are blocked by a ChainWatch client that stopped reading")
	}

	// Reading again, the client gets the events queued before it fell too
	// far behind, and then the stream ends.
	stream.resumeReading()

	err := chainWatchResult(t, done)
	require.Equal(t, codes.ResourceExhausted, status.Code(err), "ChainWatch returned %v", err)
	requireTruncatedEventRun(t, forks.hashes, stream.got)
}

// requireTruncatedEventRun checks that msgs announce a run of the fork blocks
// in hashes, in order and without gaps, that ends before the last of them.
func requireTruncatedEventRun(t *testing.T, hashes []string, msgs []*proto.ChainWatchResponse) {
	t.Helper()

	got := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		require.Equal(t, core.Chain2HeadForkEvent, msg.Type)
		require.Len(t, msg.Newchain, 1)

		got = append(got, msg.Newchain[0].Hash)
	}

	require.NotEmpty(t, got)

	first := slices.Index(hashes, got[0])
	require.GreaterOrEqual(t, first, 0, "first event is for no written fork block")
	require.Less(t, first+len(got), len(hashes), "a client that fell behind got every event")
	require.Equal(t, hashes[first:first+len(got)], got, "events are out of order or missing")
}

// TestChainWatchReturnsWhenStreamEnds checks that ChainWatch returns as soon
// as its client or the chain goes away, and at once on a stopped chain,
// instead of waiting for a chain event that may never come.
func TestChainWatchReturnsWhenStreamEnds(t *testing.T) {
	srv := startDevNode(t)
	forks := &forkWriter{bc: srv.backend.BlockChain()}

	stream, done := watchChain(t, srv, forks)
	stream.cancel()
	require.ErrorIs(t, chainWatchResult(t, done), context.Canceled, "client went away")

	_, done = watchChain(t, srv, forks)
	srv.Stop()
	require.NoError(t, chainWatchResult(t, done), "node stopped")

	_, done = serveChainWatch(t, srv)
	require.ErrorIs(t, chainWatchResult(t, done), ErrUnavailable, "node was stopped")
}
