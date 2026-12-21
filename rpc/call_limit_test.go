package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// drainEntered keeps taking write notifications, for tests with more writes in
// flight than blockingWriter buffers.
func drainEntered(t *testing.T, w *blockingWriter) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-w.entered:
			case <-stop:
				return
			}
		}
	}()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func limitedTestHandler(t *testing.T, w *blockingWriter) (*handler, *parkingService) {
	h, _, park := newSlotTestHandler(t, w, handlerTestOpts{})
	h.setResponseLimits(newResponseBudget(1<<30), connWriteLimits{DefaultConnPendingWriteLimit, DefaultConnPendingWriteMaxSize})
	return h, park
}

func pendingWrites(h *handler) (int, int) {
	h.writeLimit.mu.Lock()
	defer h.writeLimit.mu.Unlock()
	return h.writeLimit.writes, h.writeLimit.bytes
}

// A connection whose writes don't complete stops being read once it has
// DefaultConnPendingWriteLimit answers waiting, and is read again once they drain.
func TestConnWriteLimitStopsReading(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(true)
	drainEntered(t, w)
	h, _ := limitedTestHandler(t, w)
	for range DefaultConnPendingWriteLimit {
		h.handleMsg(parseMsgs(t, quickCall)[0])
	}
	waitFor(t, func() bool { n, _ := pendingWrites(h); return n == DefaultConnPendingWriteLimit })

	read := make(chan struct{})
	go func() {
		h.handleMsg(parseMsgs(t, quickCall)[0])
		close(read)
	}()
	select {
	case <-read:
		t.Fatalf("call dispatched with %d writes stuck", DefaultConnPendingWriteLimit)
	case <-time.After(100 * time.Millisecond):
	}

	close(w.unblock) // the writes finish; the reader shares no goroutine with finish here
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("reader not released after the writes finished")
	}
	finish(h, w)
}

type slotWaiter struct{ release chan struct{} }

// Hold hands its slot back and waits, as eth_sendRawTransactionSync does for a
// receipt.
func (s *slotWaiter) Hold(ctx context.Context) string {
	ExecutionSlotFromContext(ctx).Release()
	<-s.release
	return "held"
}

// Calls that are running or waiting on an event hold no write, so any number of
// them never holds the connection's reader up.
func TestWaitingCallsDontStopReading(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(false)
	h, _ := limitedTestHandler(t, w)
	waiter := &slotWaiter{release: make(chan struct{})}
	if err := h.reg.registerName("waiter", waiter); err != nil {
		t.Fatal(err)
	}

	read := make(chan struct{})
	go func() {
		for range 2 * DefaultConnPendingWriteLimit {
			h.handleMsg(parseMsgs(t, `{"jsonrpc":"2.0","id":1,"method":"waiter_hold"}`)[0])
		}
		h.handleMsg(parseMsgs(t, quickCall)[0])
		close(read)
	}()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("reader held up by waiting calls")
	}
	resp := w.next(t)
	close(waiter.release)
	drainEntered(t, w)
	finish(h, w)

	if codes := errorCodes(t, resp); fmt.Sprint(codes) != "[0]" {
		t.Fatalf("got codes %v, want the quick result", codes)
	}
}

// A connection that closes while its reader waits has its pending call dropped.
func TestConnWriteLimitDropsCallOnClose(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(true)
	drainEntered(t, w)
	h, park := limitedTestHandler(t, w)
	for range DefaultConnPendingWriteLimit {
		h.handleMsg(parseMsgs(t, quickCall)[0])
	}
	waitFor(t, func() bool { n, _ := pendingWrites(h); return n == DefaultConnPendingWriteLimit })

	read := make(chan struct{})
	go func() {
		h.handleMsg(parseMsgs(t, markCall)[0])
		close(read)
	}()
	time.Sleep(50 * time.Millisecond)
	close(w.closeCh)
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("reader still waiting after the connection closed")
	}
	finish(h, w)
	if park.marked.Load() != 0 {
		t.Fatal("call ran after its connection closed")
	}
}

// Pending writes count the request they answer, so a few large requests reach
// the byte limit long before the write limit.
func TestConnWriteLimitCountsRequestBytes(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(true)
	drainEntered(t, w)
	h, _ := limitedTestHandler(t, w)
	big := `{"jsonrpc":"2.0","id":1,"method":"park_quick","params":["` + strings.Repeat("a", DefaultConnPendingWriteMaxSize/2) + `"]}`
	for range 2 {
		h.handleMsg(parseMsgs(t, big)[0])
	}
	waitFor(t, func() bool { n, _ := pendingWrites(h); return n == 2 })

	read := make(chan struct{})
	go func() {
		h.handleMsg(parseMsgs(t, quickCall)[0])
		close(read)
	}()
	select {
	case <-read:
		t.Fatal("call dispatched past the byte limit")
	case <-time.After(100 * time.Millisecond):
	}
	close(w.unblock)
	<-read
	finish(h, w)
}

// A call's Result and Error are never read, so the call is dispatched without
// them instead of pinning them, uncounted, until its answer is written. The
// incoming message itself is left alone: a dialed client may share it.
func TestCallPayloadDropped(t *testing.T) {
	t.Parallel()

	for _, batch := range []bool{false, true} {
		w := newBlockingWriter(true)
		h, _ := limitedTestHandler(t, w)
		msg := parseMsgs(t, `{"jsonrpc":"2.0","id":1,"method":"park_quick","result":"`+strings.Repeat("a", 1<<20)+`","error":{"code":1,"message":"x"}}`)[0]
		if batch {
			h.handleBatch([]*jsonrpcMessage{msg})
		} else {
			h.handleMsg(msg)
		}
		w.next(t)
		_, pinned := pendingWrites(h)
		finish(h, w)

		if msg.Result == nil || msg.Error == nil {
			t.Fatalf("batch=%v: incoming message modified", batch)
		}
		if pinned >= 1<<10 {
			t.Fatalf("batch=%v: pending write counts %d bytes", batch, pinned)
		}
	}
}

// An over-limit batch keeps only the ID its error echoes until it's written.
func TestBatchTooLargeKeepsOnlyID(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(true)
	h, _ := limitedTestHandler(t, w)
	h.batchRequestLimit = 1
	big := `{"jsonrpc":"2.0","id":7,"method":"park_quick","params":["` + strings.Repeat("a", 1<<20) + `"]}`
	h.handleBatch(parseMsgs(t, big, big))
	resp := w.next(t)
	_, pinned := pendingWrites(h)
	finish(h, w)

	if pinned >= 1<<10 {
		t.Fatalf("pending write counts %d bytes", pinned)
	}
	if got := string(resp.msg.([]*jsonrpcMessage)[0].ID); got != "7" {
		t.Fatalf("error echoes id %q, want 7", got)
	}
}

// A served connection whose client doesn't read stops being read too, instead
// of taking in requests without bound.
func TestServedConnStopsReadingSlowClient(t *testing.T) {
	t.Parallel()

	server := newTestServer()
	defer server.Stop()
	clientSide, serverSide := net.Pipe()
	defer clientSide.Close()
	go server.ServeCodec(NewCodec(serverSide), 0)

	req := []byte(`{"jsonrpc":"2.0","id":1,"method":"test_echo","params":["x",1,null]}` + "\n")
	clientSide.SetWriteDeadline(time.Now().Add(2 * time.Second))
	sent := 0
	for ; sent < 4*DefaultConnPendingWriteLimit; sent++ {
		if _, err := clientSide.Write(req); err != nil {
			break
		}
	}
	if sent >= 4*DefaultConnPendingWriteLimit {
		t.Fatalf("server read all %d requests from a client that reads nothing", sent)
	}
}

func TestWriteLimit(t *testing.T) {
	t.Parallel()

	never := make(chan interface{})
	ready := func(l *writeLimit) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		return l.wait(ctx, never)
	}

	var unlimited writeLimit
	unlimited.begin(1 << 40)
	if !ready(&unlimited) {
		t.Fatal("waited with no limits")
	}

	bytesOnly := writeLimit{max: connWriteLimits{bytes: 100}}
	bytesOnly.begin(1)
	if !ready(&bytesOnly) {
		t.Fatal("waited below a byte-only limit")
	}
	writesOnly := writeLimit{max: connWriteLimits{writes: 2}}
	writesOnly.begin(1 << 40)
	if !ready(&writesOnly) {
		t.Fatal("waited below a write-only limit")
	}

	l := writeLimit{max: connWriteLimits{DefaultConnPendingWriteLimit, DefaultConnPendingWriteMaxSize}}
	l.begin(DefaultConnPendingWriteMaxSize - 1)
	if !ready(&l) {
		t.Fatal("waited below the byte limit")
	}
	l.begin(1)
	if ready(&l) {
		t.Fatal("didn't wait at the byte limit")
	}
	l.end(1)
	l.end(DefaultConnPendingWriteMaxSize - 1)

	for range DefaultConnPendingWriteLimit - 1 {
		l.begin(0)
	}
	if !ready(&l) {
		t.Fatal("waited below the write limit")
	}
	l.begin(0)
	if ready(&l) {
		t.Fatal("didn't wait at the write limit")
	}

	closed := make(chan interface{})
	close(closed)
	if l.wait(context.Background(), closed) {
		t.Fatal("ready on a closed connection")
	}

	done := make(chan bool)
	go func() { done <- l.wait(context.Background(), never) }()
	time.Sleep(10 * time.Millisecond)
	l.end(0)
	if !<-done {
		t.Fatal("waiting reader not released when a write ended")
	}
}

func TestWriteSize(t *testing.T) {
	t.Parallel()

	a := &jsonrpcMessage{ID: []byte(`1`), Result: []byte(`"0x1"`)}
	b := &jsonrpcMessage{ID: []byte(`2`), Result: []byte(`"0x22"`)}
	if got, want := writeSize(a), responseSize(a); got != want {
		t.Fatalf("single: %d, want %d", got, want)
	}
	if got, want := writeSize([]*jsonrpcMessage{a, b}), responseSize(a)+responseSize(b); got != want {
		t.Fatalf("batch: %d, want %d", got, want)
	}
	if got := writeSize(&subscriptionResultEnc{}); got != 0 {
		t.Fatalf("other: %d, want 0", got)
	}
}

func TestRequestSize(t *testing.T) {
	t.Parallel()

	msgs := parseMsgs(t, `{"jsonrpc":"2.0","id":12,"method":"a_b","params":[1]}`, quickNote)
	if got, want := requestSize(msgs...), 2*len(`2.0`)+len(`12`)+len(`a_b`)+len(`[1]`)+len(`park_quick`); got != want {
		t.Fatalf("size %d, want %d", got, want)
	}
}

// An echoed ID counts at its encoded size: HTML characters and U+2028/U+2029
// expand to six-byte escapes.
func TestRawJSONSizeEscapes(t *testing.T) {
	t.Parallel()

	for _, id := range []string{`1`, `"plain"`, `"<a&b>"`, "\"\u2028\u2029\"", "\"x\u2028\"", `"\u003c"`, "\"\xe2\x80\""} {
		enc, err := json.Marshal(json.RawMessage(id))
		if err != nil {
			t.Fatal(err)
		}
		if got := rawJSONSize(json.RawMessage(id)); got != len(enc) {
			t.Errorf("id %q: size %d, encoded %d", id, got, len(enc))
		}
	}
	if got := rawJSONSize(json.RawMessage("\xe2\x80")); got != 2 {
		t.Errorf("truncated sequence: size %d, want 2", got)
	}
}

// The echoed request ID is part of what an answer pins.
func TestResponseSizeCountsID(t *testing.T) {
	t.Parallel()

	id := `"` + strings.Repeat("a", 1000) + `"`
	msg := &jsonrpcMessage{ID: []byte(id), Result: []byte(`"0x1"`)}
	if got, want := responseSize(msg), 2*(len(id)+5); got != want {
		t.Fatalf("size %d, want %d", got, want)
	}
}

// echoService answers once n calls have arrived, so that many server calls
// are waiting on it at once.
type echoService struct {
	n       int
	arrived atomic.Int32
	all     chan struct{}
}

func (e *echoService) Echo(s string) (string, error) {
	if int(e.arrived.Add(1)) == e.n {
		close(e.all)
	}
	select {
	case <-e.all:
		return s, nil
	case <-time.After(2 * time.Second):
		return "", errors.New("not every call arrived")
	}
}

// Server calls waiting on replies from the client hold no write, so many of them
// on one connection don't stop the reader that delivers those replies.
func TestReverseCallsDontStopReading(t *testing.T) {
	t.Parallel()

	server := newTestServer()
	defer server.Stop()
	client := DialInProc(server)
	defer client.Close()
	if err := client.RegisterName("echo", &echoService{n: 3 * DefaultConnPendingWriteLimit / 2, all: make(chan struct{})}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Above the server's write limit, below the dialed client's 100 slots.
	n := 3 * DefaultConnPendingWriteLimit / 2
	errs := make(chan error, n)
	for i := range n {
		go func() {
			var got string
			err := client.CallContext(ctx, &got, "test_callMeBack", "echo_echo", []interface{}{fmt.Sprint(i)})
			if err == nil && got != fmt.Sprint(i) {
				err = fmt.Errorf("got %q, want %d", got, i)
			}
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

// When the timeout error claims a call's answer, the call returns only once
// that error is written, so an HTTP response can't end without it.
func TestCallWaitsForTimeoutWrite(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(true)
	h, _, _ := newSlotTestHandler(t, w, handlerTestOpts{connTimeout: 50 * time.Millisecond})
	h.handleMsg(parseMsgs(t, blockCall)[0])
	resp := w.next(t) // the timeout error, blocked in its write

	done := make(chan struct{})
	go func() {
		h.callWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("call returned while its timeout error was still being written")
	case <-time.After(200 * time.Millisecond):
	}
	close(w.unblock)
	<-done
	finish(h, w)

	if codes := errorCodes(t, resp); fmt.Sprint(codes) != fmt.Sprint([]int{errcodeTimeout}) {
		t.Fatalf("got codes %v, want the timeout error", codes)
	}
}

// A batch answered by its timeout hands out no further items, so none starts
// after the client was told it timed out.
func TestAnsweredBatchStartsNoMoreCalls(t *testing.T) {
	t.Parallel()

	msgs := parseMsgs(t, quickCall, markCall)
	b := &batchCallBuffer{calls: msgs}
	if b.nextCall() != msgs[0] {
		t.Fatal("first call not handed out")
	}
	b.take(&internalServerError{errcodeTimeout, errMsgTimeout})
	if msg := b.nextCall(); msg != nil {
		t.Fatalf("handed out %s after the batch was answered", msg.Method)
	}
}

// Subscription notifications don't count against the write limit, so busy
// subscriptions never hold up the reader eth_unsubscribe arrives on.
func TestNotificationsDontCountAgainstWriteLimit(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(true)
	drainEntered(t, w)
	h, _ := limitedTestHandler(t, w)
	for range 2 * DefaultConnPendingWriteLimit {
		go h.conn.writeJSON(context.Background(), &jsonrpcMessage{Method: "x_subscription"}, false)
	}
	time.Sleep(50 * time.Millisecond)
	if n, _ := pendingWrites(h); n != 0 {
		t.Fatalf("%d notification writes counted", n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if !h.writeLimit.wait(ctx, w.closeCh) {
		t.Fatal("reader held up by notifications")
	}
	close(w.unblock)
	finish(h, w)
}

// A batch item that waited for a slot doesn't run if the batch's timeout
// answered it meanwhile, even before the timeout's cancel lands.
func TestBatchItemDoesntRunAfterClaim(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(false)
	h, pool, park := newSlotTestHandler(t, w, handlerTestOpts{})
	defer finish(h, w)
	sem := *pool.sem.Load()
	sem <- struct{}{} // the pool is full, so the item waits for a slot
	slot := &Slot{pool: pool}
	cp := &callProc{ctx: withExecutionSlot(context.Background(), slot)}
	b := &batchCallBuffer{calls: parseMsgs(t, markCall)}

	errc := make(chan error, 1)
	go func() { errc <- h.runBatchCalls(cp, b) }()
	time.Sleep(20 * time.Millisecond) // usually lets the item reach the wait first
	b.take(&internalServerError{errcodeTimeout, errMsgTimeout})
	<-sem // a slot frees up

	// Whether the claim landed before or after the item was picked, it must not
	// run, and only a slot it took is handed back, so nothing can block here.
	<-errc
	slot.Release()
	if park.marked.Load() != 0 {
		t.Fatal("item ran after the batch was answered")
	}
}

// A call whose request context is already cancelled, as net/http does when an
// HTTP/1.x client half-closes, still runs and is answered when it gets a slot.
func TestCancelledCallWithSlotIsAnswered(t *testing.T) {
	t.Parallel()

	connCtx, cancelConn := context.WithCancel(context.Background())
	cancelConn()
	w := newBlockingWriter(false)
	h, _, park := newSlotTestHandler(t, w, handlerTestOpts{connCtx: connCtx})
	h.handleMsg(parseMsgs(t, markCall)[0])
	w.next(t)
	finish(h, w)
	if park.marked.Load() != 1 {
		t.Fatal("call with a free slot dropped")
	}
}

// Without connection limits, as for an HTTP request, writes aren't wrapped.
func TestNoConnLimitsNoWriteLimit(t *testing.T) {
	t.Parallel()

	for _, limits := range []connWriteLimits{{}, {writes: 1}, {bytes: 1}} {
		w := newBlockingWriter(false)
		h, _, _ := newSlotTestHandler(t, w, handlerTestOpts{})
		h.setResponseLimits(h.responseBudget, limits)
		if got, want := h.writeLimit != nil, limits != (connWriteLimits{}); got != want {
			t.Fatalf("limits %+v: write limit set %v, want %v", limits, got, want)
		}
		finish(h, w)
	}
}
