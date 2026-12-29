package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

type written struct {
	msg   any
	isErr bool
}

// blockingWriter is a connection whose writes block until unblock is closed,
// reporting each message on entered as the write starts.
type blockingWriter struct {
	entered chan written
	unblock chan struct{}
	closeCh chan interface{}
}

func newBlockingWriter(blocking bool) *blockingWriter {
	w := &blockingWriter{
		entered: make(chan written, 16),
		unblock: make(chan struct{}),
		closeCh: make(chan interface{}),
	}
	if !blocking {
		close(w.unblock)
	}

	return w
}

func (w *blockingWriter) writeJSON(_ context.Context, msg *jsonrpcMessage, isErr bool) error {
	return w.write(msg, isErr)
}

func (w *blockingWriter) writeJSONBatch(_ context.Context, msgs []*jsonrpcMessage, isErr bool) error {
	return w.write(msgs, isErr)
}

func (w *blockingWriter) write(msg any, isErr bool) error {
	w.entered <- written{msg, isErr}
	<-w.unblock

	return nil
}

func (w *blockingWriter) closed() <-chan interface{} { return w.closeCh }
func (w *blockingWriter) remoteAddr() string         { return "" }

func (w *blockingWriter) next(t *testing.T) written {
	t.Helper()

	select {
	case msg := <-w.entered:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("no response was written")
		return written{}
	}
}

type handlerTestOpts struct {
	connCtx      context.Context
	connTimeout  time.Duration // request timeout, through the HTTP server's write timeout
	writeTimeout time.Duration // the HTTP server's write timeout, overriding connTimeout
	poolTimeout  time.Duration
	saturated    bool // the pool's only slot is taken for the whole test
	batchLimit   int
	responseSize int
	budget       int64 // the response budget, 1 GiB if zero
	unbounded    bool  // ep-size 0: the pool hands out no slots
}

func newSlotTestHandler(t *testing.T, w *blockingWriter, opts handlerTestOpts) (*handler, *SafePool, *parkingService) {
	t.Helper()

	// The timeout comes from the HTTP server's write timeout, as for a real HTTP
	// request; a deadline on the connection context would cancel calls itself.
	connCtx := opts.connCtx
	if connCtx == nil {
		connCtx = context.Background()
	}
	if opts.connTimeout > 0 && opts.writeTimeout == 0 {
		opts.writeTimeout = opts.connTimeout + 100*time.Millisecond
	}
	if opts.writeTimeout > 0 {
		srv := &http.Server{WriteTimeout: opts.writeTimeout}
		connCtx = context.WithValue(connCtx, http.ServerContextKey, srv)
	}

	size := 1
	if opts.unbounded {
		size = 0
	}
	pool := NewExecutionPool(size, opts.poolTimeout, "test", false)
	t.Cleanup(pool.Stop)

	if opts.saturated {
		sem := *pool.sem.Load()
		sem <- struct{}{}

		t.Cleanup(func() { <-sem })
	}

	park := new(parkingService)
	reg := new(serviceRegistry)
	if err := reg.registerName("test", new(testService)); err != nil {
		t.Fatal(err)
	}
	if err := reg.registerName("park", park); err != nil {
		t.Fatal(err)
	}

	h := newHandler(connCtx, w, randomIDGenerator(), reg, pool, opts.batchLimit, opts.responseSize)
	if opts.budget == 0 {
		opts.budget = 1 << 30
	}
	h.responseBudget = newResponseBudget(opts.budget)

	return h, pool, park
}

// finish lets pending writes through and waits for every call to return.
func finish(h *handler, w *blockingWriter) {
	select {
	case <-w.unblock:
	default:
		close(w.unblock)
	}
	h.close(io.EOF, nil)
}

func parseMsgs(t *testing.T, raw ...string) []*jsonrpcMessage {
	t.Helper()

	msgs := make([]*jsonrpcMessage, len(raw))
	for i, r := range raw {
		msgs[i] = new(jsonrpcMessage)
		if err := json.Unmarshal([]byte(r), msgs[i]); err != nil {
			t.Fatal(err)
		}
	}

	return msgs
}

// errorCodes returns the error code of every message in a written response, 0
// for a result.
func errorCodes(t *testing.T, w written) []int {
	t.Helper()

	var msgs []*jsonrpcMessage
	switch v := w.msg.(type) {
	case *jsonrpcMessage:
		msgs = []*jsonrpcMessage{v}
	case []*jsonrpcMessage:
		msgs = v
	default:
		t.Fatalf("unexpected response type %T", w.msg)
	}

	codes := make([]int, len(msgs))
	for i, m := range msgs {
		if e := m.decodeError(); e != nil {
			codes[i] = e.Code
		}
	}

	return codes
}

func poolHasRoom(pool *SafePool) bool {
	sem := *pool.sem.Load()
	select {
	case sem <- struct{}{}:
		<-sem
		return true
	default:
		return false
	}
}

const (
	quickCall = `{"jsonrpc":"2.0","id":1,"method":"park_quick"}`
	markCall  = `{"jsonrpc":"2.0","id":1,"method":"park_mark"}`
	blockCall = `{"jsonrpc":"2.0","id":1,"method":"test_block"}`
	waitCall  = `{"jsonrpc":"2.0","id":1,"method":"park_wait"}`
	quickNote = `{"jsonrpc":"2.0","method":"park_quick"}`
)

func assertNoMoreWrites(t *testing.T, w *blockingWriter) {
	t.Helper()

	if n := len(w.entered); n != 0 {
		t.Fatalf("%d more responses written", n)
	}
}

func TestResponseWriteDoesNotHoldSlot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		opts      handlerTestOpts
		batch     bool
		msgs      []string
		wantCodes []int
		wantErr   bool
	}{
		{name: "single", msgs: []string{quickCall}, wantCodes: []int{0}},
		{name: "batch", batch: true, msgs: []string{quickCall, quickCall}, wantCodes: []int{0, 0}},
		{name: "empty batch", batch: true, wantCodes: []int{-32600}, wantErr: true},
		{name: "too many batch items", opts: handlerTestOpts{batchLimit: 1}, batch: true, msgs: []string{quickCall, quickCall}, wantCodes: []int{-32600}, wantErr: true},
		{name: "batch response too large", opts: handlerTestOpts{responseSize: 1}, batch: true, msgs: []string{quickCall, quickCall}, wantCodes: []int{0, errcodeResponseTooLarge}, wantErr: true},
		// `"quick"` is 7 bytes: a batch exactly at the limit is fine.
		{name: "batch response at limit", opts: handlerTestOpts{responseSize: 7}, batch: true, msgs: []string{quickCall}, wantCodes: []int{0}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w := newBlockingWriter(true)
			h, pool, _ := newSlotTestHandler(t, w, tt.opts)

			msgs := parseMsgs(t, tt.msgs...)
			if tt.batch {
				h.handleBatch(msgs)
			} else {
				h.handleMsg(msgs[0])
			}

			resp := w.next(t)
			if !poolHasRoom(pool) {
				finish(h, w)
				t.Fatal("slot held while the response is written")
			}
			finish(h, w)

			if codes := errorCodes(t, resp); fmt.Sprint(codes) != fmt.Sprint(tt.wantCodes) {
				t.Fatalf("got codes %v, want %v", codes, tt.wantCodes)
			}
			if resp.isErr != tt.wantErr {
				t.Fatalf("written as error response: %v, want %v", resp.isErr, tt.wantErr)
			}
			if n := pool.processed.Load(); n != 1 {
				t.Fatalf("pool counted %d processed calls, want 1", n)
			}
			assertNoMoreWrites(t, w)
		})
	}
}

func TestNotificationOnlyBatchWritesNothing(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(false)
	h, _, _ := newSlotTestHandler(t, w, handlerTestOpts{})

	h.handleBatch(parseMsgs(t, quickNote, quickNote))
	finish(h, w)

	assertNoMoreWrites(t, w)
}

// A batch whose context is cancelled for a reason other than its timer, such as
// the connection going away, answers the items it didn't get to.
func TestBatchStopsWhenCancelled(t *testing.T) {
	t.Parallel()

	connCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := newBlockingWriter(false)
	h, _, park := newSlotTestHandler(t, w, handlerTestOpts{connCtx: connCtx})

	h.handleBatch(parseMsgs(t, waitCall, markCall))

	for !park.waiting.Load() {
		time.Sleep(time.Millisecond)
	}
	cancel()

	resp := w.next(t)
	finish(h, w)

	if codes := errorCodes(t, resp); len(codes) != 2 || codes[1] != errcodeTimeout {
		t.Fatalf("got codes %v, want the second item answered with a timeout", codes)
	}
	if park.marked.Load() != 0 {
		t.Fatal("batch kept going after it was cancelled")
	}
}

// A call can win a slot at the moment its deadline passes, since admission picks
// at random between a free slot and an expired deadline; it must hand the slot
// back before writing its timeout. A write timeout under the 100ms margin puts
// the deadline in the past, so roughly half the calls take that path.
func TestExpiredCallDoesNotHoldSlot(t *testing.T) {
	t.Parallel()

	for i := 0; i < 50; i++ {
		for _, batch := range []bool{false, true} {
			w := newBlockingWriter(true)
			h, pool, _ := newSlotTestHandler(t, w, handlerTestOpts{writeTimeout: 50 * time.Millisecond})

			msgs := parseMsgs(t, markCall)
			if batch {
				h.handleBatch(msgs)
			} else {
				h.handleMsg(msgs[0])
			}

			resp := w.next(t)
			room := poolHasRoom(pool)
			finish(h, w)

			if !room {
				t.Fatalf("run %d batch=%v: slot held while the timeout is written", i, batch)
			}
			if codes := errorCodes(t, resp); codes[0] != errcodeTimeout || !resp.isErr {
				t.Fatalf("run %d batch=%v: got codes %v (error response %v), want timeout", i, batch, codes, resp.isErr)
			}
		}
	}
}

// A timeout response is written by the timer while the method may still be
// running; the slot must come back once the method returns, even though that
// write is still blocked.
func TestTimeoutWriteDoesNotHoldSlot(t *testing.T) {
	t.Parallel()

	for _, batch := range []bool{false, true} {
		name := map[bool]string{false: "single", true: "batch"}[batch]
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newBlockingWriter(true)
			h, pool, _ := newSlotTestHandler(t, w, handlerTestOpts{connTimeout: 50 * time.Millisecond})
			defer finish(h, w)

			msgs := parseMsgs(t, blockCall)
			if batch {
				h.handleBatch(msgs)
			} else {
				h.handleMsg(msgs[0])
			}

			resp := w.next(t)
			if codes := errorCodes(t, resp); codes[0] != errcodeTimeout || !resp.isErr {
				t.Fatalf("got codes %v (error response %v), want timeout", codes, resp.isErr)
			}

			deadline := time.Now().Add(5 * time.Second)
			for !poolHasRoom(pool) {
				if time.Now().After(deadline) {
					t.Fatal("slot held behind a blocked timeout response")
				}
				time.Sleep(time.Millisecond)
			}

			finish(h, w)
			assertNoMoreWrites(t, w)
		})
	}
}

// The batch timer claims the unanswered calls before it cancels: a call that
// answers as soon as it is cancelled must find its answer dropped, not sent.
func TestBatchTimeoutClaimsBeforeCancel(t *testing.T) {
	t.Parallel()

	calls := parseMsgs(t, quickCall, markCall)
	buf := &batchCallBuffer{calls: calls}
	w := newBlockingWriter(false)

	timeoutErr := &internalServerError{errcodeTimeout, errMsgTimeout}
	buf.write(timeoutErr, func() {
		buf.pushResponse(calls[0].response("cancelled"))
	}, func(resp []*jsonrpcMessage, isErr bool) {
		_ = w.writeJSONBatch(context.Background(), resp, isErr)
	})

	resp := w.next(t)
	if codes := errorCodes(t, resp); fmt.Sprint(codes) != fmt.Sprint([]int{errcodeTimeout, errcodeTimeout}) {
		t.Fatalf("got codes %v, want both calls answered with the timeout", codes)
	}
	if !resp.isErr {
		t.Fatal("timeout not written as an error response")
	}
	assertNoMoreWrites(t, w)
}

func TestQueuedCallAnsweredWithTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		opts  handlerTestOpts
		batch bool
	}{
		{name: "request deadline", opts: handlerTestOpts{connTimeout: 50 * time.Millisecond, saturated: true}},
		{name: "request deadline batch", opts: handlerTestOpts{connTimeout: 50 * time.Millisecond, saturated: true}, batch: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w := newBlockingWriter(false)
			h, _, park := newSlotTestHandler(t, w, tt.opts)

			// Dispatch may block on admission, so don't let it block the test.
			msgs := parseMsgs(t, markCall, markCall)
			go func() {
				if tt.batch {
					h.handleBatch(msgs)
				} else {
					h.handleMsg(msgs[0])
				}
			}()

			codes := errorCodes(t, w.next(t))
			finish(h, w)

			for _, code := range codes {
				if code != errcodeTimeout {
					t.Fatalf("got codes %v, want timeouts", codes)
				}
			}
			if park.marked.Load() != 0 {
				t.Fatal("queued call ran after it was answered")
			}
		})
	}
}

// A call the pool can't admit before its pool timeout still runs, unbounded,
// as long as its request deadline (if any) hasn't passed: ep-requesttimeout
// bounds the wait for a slot, it doesn't reject the call.
func TestPoolTimeoutRunsCallUnbounded(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		opts  handlerTestOpts
		batch bool
	}{
		{name: "no request deadline", opts: handlerTestOpts{poolTimeout: 20 * time.Millisecond, saturated: true}},
		{name: "no request deadline batch", opts: handlerTestOpts{poolTimeout: 20 * time.Millisecond, saturated: true}, batch: true},
		{name: "request deadline not reached", opts: handlerTestOpts{poolTimeout: 20 * time.Millisecond, connTimeout: 5 * time.Second, saturated: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w := newBlockingWriter(false)
			h, _, park := newSlotTestHandler(t, w, tt.opts)

			msgs := parseMsgs(t, markCall)
			go func() {
				if tt.batch {
					h.handleBatch(msgs)
				} else {
					h.handleMsg(msgs[0])
				}
			}()

			codes := errorCodes(t, w.next(t))
			finish(h, w)

			if codes[0] != 0 {
				t.Fatalf("got codes %v, want a result", codes)
			}
			if park.marked.Load() != 1 {
				t.Fatal("call didn't run after the pool timeout")
			}
		})
	}
}

// Notifications are never answered, including when they expire in the queue or
// run past their deadline.
func TestTimedOutNotificationWritesNothing(t *testing.T) {
	t.Parallel()

	const (
		markNote  = `{"jsonrpc":"2.0","method":"park_mark"}`
		blockNote = `{"jsonrpc":"2.0","method":"test_block"}`
	)

	for _, tt := range []struct {
		name string
		msg  string
		opts handlerTestOpts
	}{
		{name: "expired in the queue", msg: markNote, opts: handlerTestOpts{connTimeout: 30 * time.Millisecond, saturated: true}},
		{name: "deadline while running", msg: blockNote, opts: handlerTestOpts{connTimeout: 30 * time.Millisecond}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w := newBlockingWriter(false)
			h, _, park := newSlotTestHandler(t, w, tt.opts)

			done := make(chan struct{})
			go func() {
				h.handleMsg(parseMsgs(t, tt.msg)[0])
				close(done)
			}()

			time.Sleep(200 * time.Millisecond)
			finish(h, w)
			<-done

			assertNoMoreWrites(t, w)
			if park.marked.Load() != 0 {
				t.Fatal("expired notification ran")
			}
		})
	}
}

// A call that runs out of time is answered with the timeout error, exactly once,
// even when its method returns its own error as soon as it is cancelled. That
// takes two things: the handler timer must be the only thing that cancels a
// running call (a deadline on the call context shows up as DeadlineExceeded),
// and the timer must claim the response before it cancels, which Wait makes
// the method's side win reliably if it doesn't.
func TestTimedOutCallAnswersTimeoutError(t *testing.T) {
	t.Parallel()

	for _, batch := range []bool{false, true} {
		for i := 0; i < 20; i++ {
			w := newBlockingWriter(false)
			h, _, park := newSlotTestHandler(t, w, handlerTestOpts{connTimeout: 20 * time.Millisecond})

			msgs := parseMsgs(t, waitCall)
			if batch {
				h.handleBatch(msgs)
			} else {
				h.handleMsg(msgs[0])
			}

			resp := w.next(t)
			finish(h, w)

			if codes := errorCodes(t, resp); codes[0] != errcodeTimeout {
				t.Fatalf("run %d batch=%v: got codes %v, want timeout", i, batch, codes)
			}
			assertNoMoreWrites(t, w)
			// Nil when the call expired before it ran.
			if err, _ := park.waitErr.Load().(error); err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("run %d batch=%v: call ended with %v, want it cancelled by the timer", i, batch, err)
			}
		}
	}
}

// A call whose connection goes away while it waits for a slot must not run, even
// though failed admission otherwise falls back to an unbounded run.
// A deadline inherited from the connection context that passes while the call
// queues is expiry, not a closed connection: the call gets the timeout error.
func TestQueuedCallAnsweredWhenInheritedDeadlinePasses(t *testing.T) {
	t.Parallel()

	connCtx, cancelConn := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelConn()
	w := newBlockingWriter(true)
	h, _, park := newSlotTestHandler(t, w, handlerTestOpts{connCtx: connCtx, saturated: true})

	h.handleMsg(parseMsgs(t, markCall)[0])
	resp := w.next(t)
	finish(h, w)

	if codes := errorCodes(t, resp); len(codes) != 1 || codes[0] != errcodeTimeout {
		t.Fatalf("got codes %v, want a timeout", codes)
	}
	if park.marked.Load() != 0 {
		t.Fatal("call ran after its deadline passed")
	}
}

func TestQueuedCallDroppedWhenConnectionCloses(t *testing.T) {
	t.Parallel()

	connCtx, cancelConn := context.WithCancel(context.Background())
	w := newBlockingWriter(false)
	h, _, park := newSlotTestHandler(t, w, handlerTestOpts{connCtx: connCtx, connTimeout: 5 * time.Second, saturated: true})

	done := make(chan struct{})
	go func() {
		h.handleMsg(parseMsgs(t, markCall)[0])
		close(done)
	}()

	time.Sleep(50 * time.Millisecond)
	cancelConn()
	<-done
	h.callWG.Wait()
	finish(h, w)

	assertNoMoreWrites(t, w)
	if park.marked.Load() != 0 {
		t.Fatal("call ran after its connection closed")
	}
}
