package sequencer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xPolygon/sequence-store-proto/commitment"
	pb "github.com/0xPolygon/sequence-store-proto/sequencestore/v1"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// prefetchRecorder stands in for the state prefetcher: it drains the queue
// until it is closed and records what it saw.
type prefetchRecorder struct {
	mu     sync.Mutex
	starts int
	header *types.Header
	hashes []common.Hash
	killed bool
	hold   chan struct{}
	done   chan struct{}
}

func newPrefetchRecorder() *prefetchRecorder {
	return &prefetchRecorder{done: make(chan struct{})}
}

func (r *prefetchRecorder) run(header *types.Header, txs <-chan *types.Transaction, kill *atomic.Bool) {
	r.mu.Lock()
	r.starts++
	r.header = header
	r.mu.Unlock()
	if r.hold != nil {
		<-r.hold
	}
	for tx := range txs {
		r.mu.Lock()
		r.hashes = append(r.hashes, tx.Hash())
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.killed = kill.Load()
	r.mu.Unlock()
	close(r.done)
}

func (r *prefetchRecorder) queue(backlog int) *streamPrefetch {
	return &streamPrefetch{
		txs: make(chan *types.Transaction, backlog),
		run: func(txs <-chan *types.Transaction, kill *atomic.Bool) { r.run(nil, txs, kill) },
	}
}

func (r *prefetchRecorder) finished(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		t.Fatal("stream prefetch was not stopped")
	}
}

func (r *prefetchRecorder) seen() []common.Hash {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]common.Hash(nil), r.hashes...)
}

func transfers(t *testing.T, h *execHarness, count int) ([]preparedTransaction, []common.Hash) {
	t.Helper()
	prepared := make([]preparedTransaction, count)
	hashes := make([]common.Hash, count)
	for index := range prepared {
		tx := h.transfer(t, uint64(index))
		prepared[index] = preparedTransaction{tx: tx}
		hashes[index] = tx.Hash()
	}
	return prepared, hashes
}

func TestStreamPrefetchQueue(t *testing.T) {
	h := startExecHarness(t)
	prepared, hashes := transfers(t, h, 4)

	t.Run("delivers usable transactions in order", func(t *testing.T) {
		recorder := newPrefetchRecorder()
		queue := recorder.queue(8)
		queue.push([]preparedTransaction{prepared[0], {}, {tx: prepared[1].tx, err: errors.New("bad sender")}, prepared[2]})
		queue.push(prepared[3:])
		queue.stop()
		recorder.finished(t)

		require.Equal(t, []common.Hash{hashes[0], hashes[2], hashes[3]}, recorder.seen())
		require.Equal(t, 1, recorder.starts)
		require.True(t, recorder.killed)
	})

	t.Run("drops what exceeds the backlog", func(t *testing.T) {
		recorder := newPrefetchRecorder()
		recorder.hold = make(chan struct{})
		queue := recorder.queue(2)
		queue.push(prepared)
		close(recorder.hold)
		queue.stop()
		recorder.finished(t)

		require.Equal(t, hashes[:2], recorder.seen())
	})

	t.Run("ignores pushes after stop", func(t *testing.T) {
		recorder := newPrefetchRecorder()
		queue := recorder.queue(8)
		queue.stop()
		queue.stop()
		queue.push(prepared)

		require.Zero(t, recorder.starts)
		require.Empty(t, queue.txs)
	})

	t.Run("nil queue", func(t *testing.T) {
		var queue *streamPrefetch
		queue.push(prepared)
		queue.stop()
	})
}

func TestStreamPrefetchFollowsWorker(t *testing.T) {
	for _, test := range []struct {
		name string
		stop func(*Consumer, *session)
	}{
		{name: "cleared block", stop: func(_ *Consumer, s *session) {
			s.applyMu.Lock()
			s.clearEnv()
			s.applyMu.Unlock()
		}},
		{name: "canonical import", stop: func(c *Consumer, s *session) {
			// The session is mid-apply, so import cannot clear the block
			// and has to stop the prefetch itself.
			s.applyMu.Lock()
			defer s.applyMu.Unlock()
			worker := c.worker.Load()
			require.True(t, c.interruptPreconfWorker(worker, worker.generation))
		}},
		{name: "new session", stop: func(c *Consumer, _ *session) { newSession(c) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := startExecHarness(t)
			recorder := newPrefetchRecorder()
			consumer := &Consumer{chain: h.chain, index: NewIndex(), streamPrefetcher: recorder.run}
			s := newSession(consumer)
			handleOK(t, s, openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x61}))
			number := s.env.header.Number.Uint64()
			prepared, hashes := transfers(t, h, 2)

			consumer.prefetchPrepared(number+1, prepared)
			require.Zero(t, recorder.starts, "prefetched for a block that is not open")
			consumer.prefetchPrepared(number, prepared)

			test.stop(consumer, s)
			recorder.finished(t)
			consumer.prefetchPrepared(number, prepared)

			require.Equal(t, hashes, recorder.seen())
			require.Equal(t, number, recorder.header.Number.Uint64())
			require.True(t, recorder.killed)
		})
	}
}

func TestStreamPrefetchDisabledWithoutPrefetcher(t *testing.T) {
	h := startExecHarness(t)
	s := h.session()
	handleOK(t, s, openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x62}))

	require.Nil(t, s.consumer.worker.Load().prefetch)
}

func TestConsumeKeepsStreamPrefetchForWarmResume(t *testing.T) {
	h := startExecHarness(t)
	recorder := newPrefetchRecorder()
	consumer := &Consumer{chain: h.chain, index: NewIndex(), streamPrefetcher: recorder.run}
	sess := newSession(consumer)

	open := openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x63})
	openFold := prepareFoldAt(commitment.Head{}, false, open)
	require.NoError(t, openFold.err)
	tx := h.transfer(t, 0)
	record := recordEntry(marshalTransaction(t, tx), openFold.next)
	stream := &sliceStreamReceiver{frames: []*pb.StreamResponse{
		{Frame: &pb.StreamResponse_Entry{Entry: open}},
		{Frame: &pb.StreamResponse_Entry{Entry: record}},
	}}
	ctx, cancel := context.WithCancel(context.Background())

	resumed, err := consumer.consume(ctx, cancel, stream, sess)

	require.ErrorContains(t, err, "stream recv")
	require.Same(t, sess, resumed)
	require.Len(t, sess.env.txs, 1)

	// The block is still open after the stream dropped, so a warm resume has
	// to keep feeding the same prefetch.
	later := h.transfer(t, 1)
	consumer.prefetchPrepared(sess.env.header.Number.Uint64(), []preparedTransaction{{tx: later}})
	consumer.Close()
	recorder.finished(t)
	require.Equal(t, []common.Hash{tx.Hash(), later.Hash()}, recorder.seen())
}

func TestPreparationSnapshotCarriesBlockInput(t *testing.T) {
	h := startExecHarness(t)
	sess := h.session()
	handleOK(t, sess, openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x69}))
	raw := marshalTransaction(t, h.transfer(t, 0))
	handleOK(t, sess, recordEntry(raw, sess.head))

	require.Equal(t, uint64(len(raw)), sess.preparationSnapshot().inputBytes)
}

func TestRunStreamPrefetch(t *testing.T) {
	h := startExecHarness(t)
	consumer := &Consumer{chain: h.chain, index: NewIndex()}
	s := newSession(consumer)
	handleOK(t, s, openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x64}))
	header := s.env.header
	orphan := types.CopyHeader(header)
	orphan.ParentHash = common.Hash{0x01}
	killed := new(atomic.Bool)
	killed.Store(true)
	prepared, _ := transfers(t, h, 3)

	for _, test := range []struct {
		name    string
		header  *types.Header
		kill    *atomic.Bool
		prepare func()
		warmed  int64
	}{
		{name: "canonical parent", header: header, kill: new(atomic.Bool), warmed: 3},
		{name: "speculative parent", header: orphan, kill: new(atomic.Bool), warmed: 3},
		{name: "killed", header: header, kill: killed},
		{name: "pipelined head", header: header, kill: new(atomic.Bool), prepare: func() { servePipelinedHead(t, h) }, warmed: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.prepare != nil {
				test.prepare()
			}
			txs := make(chan *types.Transaction, len(prepared))
			for _, transaction := range prepared {
				txs <- transaction.tx
			}
			close(txs)
			before := preconfStreamPrefetched.Snapshot().Count()

			consumer.runStreamPrefetch(test.header, txs, test.kill)

			require.Equal(t, test.warmed, preconfStreamPrefetched.Snapshot().Count()-before)
		})
	}
}

func TestPrepareStreamReadsAheadWithinBlock(t *testing.T) {
	h := startExecHarness(t)
	recorder := newPrefetchRecorder()
	consumer := &Consumer{chain: h.chain, index: NewIndex(), streamPrefetcher: recorder.run}
	sess := newSession(consumer)

	open := openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x65})
	head := prepareFoldAt(commitment.Head{}, false, open).next
	frames := []*pb.StreamResponse{{Frame: &pb.StreamResponse_Entry{Entry: open}}}
	var hashes []common.Hash
	for nonce := uint64(0); nonce < 3; nonce++ {
		tx := h.transfer(t, nonce)
		record := recordEntry(marshalTransaction(t, tx), head)
		head = prepareFoldAt(head, true, record).next
		frames = append(frames, &pb.StreamResponse{Frame: &pb.StreamResponse_Entry{Entry: record}})
		hashes = append(hashes, tx.Hash())
	}
	stream := &sliceStreamReceiver{frames: frames, calls: make(chan int, len(frames)+1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan preparedStreamFrame, len(frames)+1)
	go consumer.prepareStream(ctx, stream, sess.preparationSnapshot(), out)

	require.Equal(t, 1, <-stream.calls)
	select {
	case call := <-stream.calls:
		t.Fatalf("received frame %d before the open was applied", call)
	case <-time.After(50 * time.Millisecond):
	}
	openFrame := <-out
	require.NoError(t, sess.handlePrepared(openFrame))
	close(openFrame.applied)

	// Nothing is taken from the queue: every record and the end of the stream
	// must be read while the session is still on the open.
	for want := 2; want <= len(frames)+1; want++ {
		select {
		case call := <-stream.calls:
			require.Equal(t, want, call)
		case <-time.After(10 * time.Second):
			t.Fatalf("frame %d was not read ahead", want)
		}
	}
	for range hashes {
		frame := <-out
		require.Nil(t, frame.applied)
		require.Len(t, frame.transactions, 1)
	}
	sess.applyMu.Lock()
	sess.clearEnv()
	sess.applyMu.Unlock()
	recorder.finished(t)
	require.Equal(t, hashes, recorder.seen())
}

func TestStreamPreparationReadAhead(t *testing.T) {
	record := &pb.Record{Transactions: [][]byte{{0x01}, {0x02, 0x03}}}
	for _, test := range []struct {
		name  string
		state streamPreparationState
		ahead bool
		input uint64
	}{
		{name: "no open block", state: streamPreparationState{}},
		{name: "inside a block", state: streamPreparationState{hasBlock: true}, ahead: true, input: 3},
		{name: "at the input limit", state: streamPreparationState{hasBlock: true, inputBytes: pendingInputLimit - 3}, ahead: true, input: pendingInputLimit},
		{name: "past the input limit", state: streamPreparationState{hasBlock: true, inputBytes: pendingInputLimit - 2}, input: pendingInputLimit + 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := test.state
			require.Equal(t, test.ahead, state.readAhead(record))
			require.Equal(t, test.input, state.inputBytes)
		})
	}
}

func TestPrepareStreamEntryGatesReadAhead(t *testing.T) {
	h := startExecHarness(t)
	consumer := &Consumer{chain: h.chain, index: NewIndex()}
	open := openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x66})
	state := streamPreparationState{inputBytes: 7}

	orphan := recordEntry([]byte{0x01}, commitment.Head{0x66})
	frame, ok := consumer.prepareStreamEntry(context.Background(), orphan, &streamPreparationState{})
	require.True(t, ok)
	require.NotNil(t, frame.applied, "record outside a block was read past")

	frame, ok = consumer.prepareStreamEntry(context.Background(), open, &state)
	require.True(t, ok)
	require.NotNil(t, frame.applied, "open was read past")
	require.Zero(t, state.inputBytes)

	record := recordEntry([]byte{0x01}, state.head)
	frame, ok = consumer.prepareStreamEntry(context.Background(), record, &state)
	require.True(t, ok)
	require.Nil(t, frame.applied)

	state.inputBytes = pendingInputLimit
	record = recordEntry([]byte{0x01}, state.head)
	frame, ok = consumer.prepareStreamEntry(context.Background(), record, &state)
	require.True(t, ok)
	require.NotNil(t, frame.applied, "record past the input limit was read past")
}

func TestPrepareStreamEntryStopsWhenCanceled(t *testing.T) {
	h := startExecHarness(t)
	sess := h.session()
	handleOK(t, sess, openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x67}))
	state := sess.preparationSnapshot()
	record := recordEntry(marshalTransaction(t, h.transfer(t, 0)), state.head)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	frame, ok := sess.consumer.prepareStreamEntry(ctx, record, &state)

	require.False(t, ok)
	require.Nil(t, frame.entry)
}

func TestPrepareStreamEntrySkipsRecordOutsideBlock(t *testing.T) {
	h := startExecHarness(t)
	recorder := newPrefetchRecorder()
	consumer := &Consumer{chain: h.chain, index: NewIndex(), streamPrefetcher: recorder.run}
	sess := newSession(consumer)
	handleOK(t, sess, openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x68}))
	// The preparer has passed this block's seal while the session still has
	// it open.
	state := sess.preparationSnapshot()
	state.hasBlock = false
	record := recordEntry(marshalTransaction(t, h.transfer(t, 0)), state.head)

	frame, ok := consumer.prepareStreamEntry(context.Background(), record, &state)

	require.True(t, ok)
	require.Nil(t, frame.transactions)
	require.Zero(t, recorder.starts)
}

// servePipelinedHead leaves the chain as pipelined import does after writing
// the head: StateAt(head.Root) serves the head's FlatDiff over its parent's
// committed root instead of the committed head trie.
func servePipelinedHead(t *testing.T, h *execHarness) {
	t.Helper()
	head := h.chain.CurrentBlock()
	parent := h.chain.GetHeaderByHash(head.ParentHash)
	statedb, err := state.New(parent.Root, h.chain.StateCache())
	require.NoError(t, err)
	block := h.chain.GetBlockByHash(head.Hash())
	_, err = h.chain.Processor().Process(block, statedb, vm.Config{}, nil, context.Background())
	require.NoError(t, err)
	diff := statedb.CommitSnapshot(h.config.IsEIP158(head.Number))
	h.chain.SetLastFlatDiff(diff, head.Number.Uint64(), parent.Root, head.Root)
	require.Same(t, diff, h.chain.GetLastFlatDiff())
}
