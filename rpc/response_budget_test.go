package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

func TestResponseBudgetReleasedAfterWrite(t *testing.T) {
	t.Parallel()

	for _, batch := range []bool{false, true} {
		budget := newResponseBudget(1 << 20)
		w := newBlockingWriter(false)
		h, _, _ := newSlotTestHandler(t, w, handlerTestOpts{})
		h.responseBudget = budget

		if batch {
			h.handleBatch(parseMsgs(t, quickCall, quickCall))
		} else {
			h.handleMsg(parseMsgs(t, quickCall)[0])
		}

		resp := w.next(t)
		finish(h, w)

		for _, code := range errorCodes(t, resp) {
			if code != 0 {
				t.Fatalf("batch=%v: got error code %d, want results", batch, code)
			}
		}
		if got := budget.used.Load(); got != 0 {
			t.Fatalf("batch=%v: %d bytes still reserved", batch, got)
		}
	}
}

func TestResponseSizeCountsErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		msg  *jsonrpcMessage
		want int
	}{
		{&jsonrpcMessage{Result: []byte(`"0x1234"`)}, 2 * 8},
		{&jsonrpcMessage{Error: &jsonError{Message: "reverted"}}, 2 * 8},
		{&jsonrpcMessage{Error: &jsonError{Message: "reverted", Data: "0xdeadbeef"}}, 2 * (8 + 10)},
		{&jsonrpcMessage{Error: &jsonError{Message: "reverted", Data: hexutil.Bytes{1, 2, 3}}}, 2 * (8 + 8)},
		{&jsonrpcMessage{Error: &jsonError{Message: "reverted", Data: map[string]int{"a": 1}}}, 2 * (8 + 7)},
		{&jsonrpcMessage{Error: &jsonError{Message: "reverted", Data: func() {}}}, 2 * 8},
	}
	for i, tt := range tests {
		if got := responseSize(tt.msg); got != tt.want {
			t.Errorf("case %d: size %d, want %d", i, got, tt.want)
		}
	}
}

// Error strings count as encoded: escapes such as \u003c take six bytes, so a
// revert reason full of them must not be undercounted.
func TestResponseSizeCountsEscapedStrings(t *testing.T) {
	t.Parallel()

	for _, s := range []string{
		"plain",
		"<script>&</script>",
		"quote\" back\\slash",
		"\n\r\t\b\f",
		"\x00\x01\x1f",
		"caf\u00e9 \u2028\u2029",
		"bad \xff\xfe utf8",
		"\x80",
		"",
	} {
		enc, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		want := len(enc) - 2 // without the quotes, like a plain string's length
		if got := responseSize(&jsonrpcMessage{Error: &jsonError{Message: s}}); got != 2*want {
			t.Errorf("message %q: size %d, want %d", s, got, 2*want)
		}
		if got := responseSize(&jsonrpcMessage{Error: &jsonError{Data: s}}); got != 2*want {
			t.Errorf("data %q: size %d, want %d", s, got, 2*want)
		}
	}
}

type subRecorder struct{ subs chan *Subscription }

func (s *subRecorder) Watch(ctx context.Context) (*Subscription, error) {
	notifier, _ := NotifierFromContext(ctx)
	sub := notifier.CreateSubscription()
	s.subs <- sub

	return sub, nil
}

func TestSubscribeRegisters(t *testing.T) {
	t.Parallel()

	const subscribe = `{"jsonrpc":"2.0","id":1,"method":"rec_subscribe","params":["watch"]}`

	for _, batch := range []bool{false, true} {
		w := newBlockingWriter(false)
		h, _, _ := newSlotTestHandler(t, w, handlerTestOpts{})
		rec := &subRecorder{subs: make(chan *Subscription, 1)}
		if err := h.reg.registerName("rec", rec); err != nil {
			t.Fatal(err)
		}

		if batch {
			h.handleBatch(parseMsgs(t, subscribe))
		} else {
			h.handleMsg(parseMsgs(t, subscribe)[0])
		}

		resp := w.next(t)
		<-rec.subs
		h.subLock.Lock()
		n := len(h.serverSubs)
		h.subLock.Unlock()
		finish(h, w)

		if codes := errorCodes(t, resp); codes[0] != 0 || n != 1 {
			t.Fatalf("batch=%v: codes %v, %d subscriptions registered, want a result and 1", batch, codes, n)
		}
	}
}

func (w written) msgs() []*jsonrpcMessage {
	switch v := w.msg.(type) {
	case *jsonrpcMessage:
		return []*jsonrpcMessage{v}
	case []*jsonrpcMessage:
		return v
	}
	return nil
}

// The empty-batch and too-large-batch errors take credit like any answer: the
// latter echoes a caller-chosen ID.
func TestBatchErrorsTakeCredit(t *testing.T) {
	t.Parallel()

	id := `"` + strings.Repeat("i", 1<<16) + `"`
	call := `{"jsonrpc":"2.0","id":` + id + `,"method":"park_quick"}`
	for _, tooLarge := range []bool{false, true} {
		budget := newResponseBudget(1 << 30)
		w := newBlockingWriter(true)
		h, _, _ := newSlotTestHandler(t, w, handlerTestOpts{})
		h.responseBudget = budget
		var msgs []*jsonrpcMessage
		if tooLarge {
			h.batchRequestLimit = 1
			msgs = parseMsgs(t, call, call)
		}
		h.handleBatch(msgs)
		resp := w.next(t)
		charged := budget.used.Load()
		finish(h, w)

		var want int64
		for _, m := range resp.msgs() {
			want += int64(responseSize(m))
		}
		if charged == 0 || charged != want {
			t.Fatalf("tooLarge=%v: %d bytes of credit during the write, want %d", tooLarge, charged, want)
		}
	}
}

const repeatCall = `{"jsonrpc":"2.0","id":2,"method":"test_repeat","params":["x",70000]}`

// A subscription created by a batch item is registered even when the batch's
// timeout writes the answers, so its ID can be unsubscribed and closing the
// connection ends it.
func TestTimedOutBatchRegistersSubscriptions(t *testing.T) {
	t.Parallel()

	const subscribe = `{"jsonrpc":"2.0","id":1,"method":"rec_subscribe","params":["watch"]}`
	w := newBlockingWriter(false)
	h, _, _ := newSlotTestHandler(t, w, handlerTestOpts{connTimeout: 50 * time.Millisecond})
	rec := &subRecorder{subs: make(chan *Subscription, 1)}
	if err := h.reg.registerName("rec", rec); err != nil {
		t.Fatal(err)
	}
	h.handleBatch(parseMsgs(t, subscribe, blockCall))
	resp := w.next(t)
	sub := <-rec.subs
	if codes := errorCodes(t, resp); fmt.Sprint(codes) != fmt.Sprint([]int{0, errcodeTimeout}) {
		t.Fatalf("got codes %v, want the subscription ID and a timeout", codes)
	}
	h.callWG.Wait()
	h.subLock.Lock()
	_, registered := h.serverSubs[sub.ID]
	h.subLock.Unlock()
	finish(h, w)

	if !registered {
		t.Fatal("subscription returned by the timeout write isn't registered")
	}
	select {
	case <-sub.Err():
	case <-time.After(time.Second):
		t.Fatal("closing the connection didn't end the subscription")
	}
}

func TestResponseBudgetTake(t *testing.T) {
	t.Parallel()

	b := newResponseBudget(100)
	first, ok := b.take(60)
	if !ok {
		t.Fatal("no credit for a response that fits")
	}
	if _, ok := b.take(41); ok {
		t.Fatal("credit past the budget")
	}
	second, ok := b.take(40)
	if !ok {
		t.Fatal("no credit up to the budget")
	}
	if got := b.used.Load(); got != 100 {
		t.Fatalf("used %d, want 100", got)
	}
	first()
	second()
	if got := b.used.Load(); got != 0 {
		t.Fatalf("used %d after the releases", got)
	}
	if _, ok := b.take(101); ok {
		t.Fatal("credit for a response larger than the budget")
	}

	var none *responseBudget
	if _, ok := none.take(1); ok {
		t.Fatal("credit without a budget")
	}
	if _, ok := newResponseBudget(0).take(1); ok {
		t.Fatal("credit from a zero budget")
	}
}

func dispatch(h *handler, batch bool, msgs []*jsonrpcMessage) {
	if batch {
		h.handleBatch(msgs)
	} else {
		h.handleMsg(msgs[0])
	}
}

// Without credit for its answer, a call keeps its slot until the answer is
// written, and still gets the answer: nothing is refused.
func TestNoCreditHoldsSlotThroughWrite(t *testing.T) {
	t.Parallel()

	// `{"id":1,"result":"quick"}` counts 2*(1+7) = 16 bytes.
	tests := []struct {
		name   string
		budget int64
		fill   bool
		nil    bool
	}{
		{name: "budget full", budget: 16, fill: true},
		{name: "answer larger than the budget", budget: 15},
		{name: "no budget", nil: true},
	}
	for _, tt := range tests {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", tt.name, batch), func(t *testing.T) {
				t.Parallel()

				w := newBlockingWriter(true)
				h, pool, _ := newSlotTestHandler(t, w, handlerTestOpts{budget: tt.budget})
				if tt.fill {
					release, _ := h.responseBudget.take(int(tt.budget))
					defer release()
				}
				if tt.nil {
					h.responseBudget = nil
				}
				heldBefore := heldSlotWriteMeter.Snapshot().Count()

				dispatch(h, batch, parseMsgs(t, quickCall))
				resp := w.next(t)
				room := poolHasRoom(pool)
				close(w.unblock)
				waitFor(t, func() bool { return poolHasRoom(pool) })
				finish(h, w)

				if room {
					t.Fatal("slot handed back without credit for the answer")
				}
				if codes := errorCodes(t, resp); fmt.Sprint(codes) != "[0]" {
					t.Fatalf("got codes %v, want the result", codes)
				}
				if !tt.nil && heldSlotWriteMeter.Snapshot().Count() <= heldBefore {
					t.Fatal("write with a held slot not counted")
				}
			})
		}
	}
}

// With ep-size 0 a call has no slot to hand back, so it takes no credit.
func TestUnboundedPoolTakesNoCredit(t *testing.T) {
	t.Parallel()

	w := newBlockingWriter(true)
	h, _, _ := newSlotTestHandler(t, w, handlerTestOpts{unbounded: true})
	h.handleMsg(parseMsgs(t, quickCall)[0])
	w.next(t)
	used := h.responseBudget.used.Load()
	finish(h, w)

	if used != 0 {
		t.Fatalf("%d bytes of credit taken without a slot", used)
	}
}

// A batch's answers take credit only once it is written, so a running batch
// holds none of the budget: it holds its slot, as without a budget.
func TestRunningBatchTakesNoCredit(t *testing.T) {
	t.Parallel()

	connCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newBlockingWriter(false)
	h, _, park := newSlotTestHandler(t, w, handlerTestOpts{connCtx: connCtx})

	h.handleBatch(parseMsgs(t, repeatCall, waitCall))
	waitFor(t, park.waiting.Load)
	used := h.responseBudget.used.Load()
	cancel()
	w.next(t)
	finish(h, w)

	if used != 0 {
		t.Fatalf("running batch holds %d bytes of credit", used)
	}
}

// Credit for unwritten answers is tracked in a gauge while it is held.
func TestUnwrittenResponseGauge(t *testing.T) {
	t.Parallel()

	b := newResponseBudget(1 << 40)
	before := unwrittenResponseGauge.Snapshot().Value()
	release, _ := b.take(1 << 30)
	during := unwrittenResponseGauge.Snapshot().Value()
	release()
	after := unwrittenResponseGauge.Snapshot().Value()

	// Other tests move the gauge too, but not by a GiB.
	if during-before < 1<<29 || during-after < 1<<29 {
		t.Fatalf("gauge %d, %d, %d: credit not tracked", before, during, after)
	}
}

// Each Server has its own budget, so credit taken on one endpoint doesn't
// change when another's calls hand their slots back.
func TestServersHaveOwnResponseBudgets(t *testing.T) {
	t.Parallel()

	public, private := NewServer("test", 0, 0), NewServer("test", 0, 0)
	defer public.Stop()
	defer private.Stop()

	if public.responseBudget == nil || private.responseBudget == nil {
		t.Fatal("server without a response budget")
	}
	release, ok := public.responseBudget.take(DefaultUnwrittenResponseMaxSize)
	if !ok {
		t.Fatal("no credit on an idle server")
	}
	defer release()
	if _, ok := private.responseBudget.take(1); !ok {
		t.Fatal("credit taken on one server changed another's")
	}
}

type markService struct{ marked atomic.Int32 }

func (s *markService) Mark() { s.marked.Add(1) }

// A dialed client has no budget, so its calls hold their slot through the write:
// a peer that sends calls and reads none of the answers stops being served once
// the client's pool is full, instead of having every answer queued.
func TestDialedClientBoundsUnreadAnswers(t *testing.T) {
	t.Parallel()

	clientSide, peer := net.Pipe()
	defer peer.Close()
	svc := new(markService)
	reg := new(serviceRegistry)
	if err := reg.registerName("svc", svc); err != nil {
		t.Fatal(err)
	}
	client := initClient(NewCodec(clientSide), reg, new(clientConfig))
	defer client.Close()
	defer clientSide.Close() // fails the stuck writes, so Close doesn't wait them out

	const sent = 300
	go func() {
		for i := range sent {
			req := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"svc_mark"}`+"\n", i)
			if _, err := peer.Write([]byte(req)); err != nil {
				return
			}
		}
	}()

	// The client's pool has 100 slots; each call keeps its slot while its answer
	// waits for the peer.
	waitFor(t, func() bool { return svc.marked.Load() >= 100 })
	time.Sleep(200 * time.Millisecond)
	if n := svc.marked.Load(); n > 100 {
		t.Fatalf("%d calls ran with their answers unread, want at most 100", n)
	}
}

func TestSetResponseLimits(t *testing.T) {
	t.Parallel()

	srv := NewServer("test", 0, 0)
	defer srv.Stop()
	srv.SetResponseLimits(1024, 8, 4096)

	if srv.responseBudget.max != 1024 {
		t.Fatalf("budget %d, want 1024", srv.responseBudget.max)
	}
	if want := (connWriteLimits{writes: 8, bytes: 4096}); srv.connWriteLimits != want {
		t.Fatalf("connection limits %+v, want %+v", srv.connWriteLimits, want)
	}
}

// A timed-out call whose error is still being written hands its slot back only
// with credit for that error, as for any other answer.
func TestTimeoutWriteTakesCredit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		budget int64
		credit bool
	}{
		{name: "credit", credit: true},
		{name: "no credit", budget: 1},
	}
	for _, tt := range tests {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", tt.name, batch), func(t *testing.T) {
				t.Parallel()

				w := newBlockingWriter(true)
				h, pool, _ := newSlotTestHandler(t, w, handlerTestOpts{connTimeout: 50 * time.Millisecond, budget: tt.budget})
				dispatch(h, batch, parseMsgs(t, waitCall))
				resp := w.next(t)
				if codes := errorCodes(t, resp); fmt.Sprint(codes) != fmt.Sprint([]int{errcodeTimeout}) {
					t.Fatalf("got codes %v, want the timeout error", codes)
				}

				if tt.credit {
					waitFor(t, func() bool { return poolHasRoom(pool) })
					if used := h.responseBudget.used.Load(); used == 0 {
						t.Fatal("slot handed back without credit for the timeout error")
					}
				} else {
					time.Sleep(200 * time.Millisecond)
					if poolHasRoom(pool) {
						t.Fatal("slot handed back while the timeout error is unwritten")
					}
				}
				finish(h, w)
				waitFor(t, func() bool { return poolHasRoom(pool) })
			})
		}
	}
}
