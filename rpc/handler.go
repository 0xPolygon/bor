// Copyright 2019 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/log"
)

// nolint:gofmt
// handler handles JSON-RPC messages. There is one handler per connection. Note that
// handler is not safe for concurrent use. Message handling never blocks indefinitely
// because RPCs are processed on background goroutines launched by handler.
//
// The entry points for incoming messages are:
//
//	h.handleMsg(message)
//	h.handleBatch(message)
//
// Outgoing calls use the requestOp struct. Register the request before sending it
// on the connection:
//
//	op := &requestOp{ids: ...}
//	h.addRequestOp(op)
//
// Now send the request, then wait for the reply to be delivered through handleMsg:
//
//	if err := op.wait(...); err != nil {
//		h.removeRequestOp(op) // timeout, etc.
//	}
type handler struct {
	reg                  *serviceRegistry
	unsubscribeCb        *callback
	idgen                func() ID                      // subscription ID generator
	respWait             map[string]*requestOp          // active client requests
	clientSubs           map[string]*ClientSubscription // active client subscriptions
	callWG               sync.WaitGroup                 // pending call goroutines
	rootCtx              context.Context                // canceled by close()
	cancelRoot           func()                         // cancel function for rootCtx
	conn                 jsonWriter                     // where responses will be sent
	log                  log.Logger
	allowSubscribe       bool
	batchRequestLimit    int
	batchResponseMaxSize int

	subLock    sync.Mutex
	serverSubs map[ID]*Subscription

	executionPool  *SafePool
	responseBudget *responseBudget // the server's, nil on a dialed client
	writeLimit     *writeLimit     // served WS and IPC connections only
}

type callProc struct {
	ctx       context.Context
	notifiers []*Notifier
	deadline  time.Time // request deadline, zero if the request has none
	expired   bool      // the call never got to run before its deadline
}

func newHandler(connCtx context.Context, conn jsonWriter, idgen func() ID, reg *serviceRegistry, pool *SafePool, batchRequestLimit, batchResponseMaxSize int) *handler {
	rootCtx, cancelRoot := context.WithCancel(connCtx)

	h := &handler{
		reg:                  reg,
		idgen:                idgen,
		conn:                 conn,
		respWait:             make(map[string]*requestOp),
		clientSubs:           make(map[string]*ClientSubscription),
		rootCtx:              rootCtx,
		cancelRoot:           cancelRoot,
		allowSubscribe:       true,
		serverSubs:           make(map[ID]*Subscription),
		log:                  log.Root(),
		batchRequestLimit:    batchRequestLimit,
		batchResponseMaxSize: batchResponseMaxSize,
		executionPool:        pool,
	}
	if conn.remoteAddr() != "" {
		h.log = h.log.New("conn", conn.remoteAddr())
	}

	h.unsubscribeCb = newCallback(reflect.Value{}, reflect.ValueOf(h.unsubscribe))

	return h
}

// batchCallBuffer manages in progress call messages and their responses during a batch
// call. Calls need to be synchronized between the processing and timeout-triggering
// goroutines.
type batchCallBuffer struct {
	// writeMu is held across the write, so a slow client blocks the writers
	// but not pushResponse, which runs while the execution slot is held.
	writeMu sync.Mutex
	mutex   sync.Mutex
	calls   []*jsonrpcMessage
	resp    []*jsonrpcMessage
	size    int // of the results in resp
	wrote   bool
	claimed int // writeSize of the answer that was claimed
}

// nextCall returns the next unprocessed message.
func (b *batchCallBuffer) nextCall() *jsonrpcMessage {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	// Once the batch is answered, its remaining items were answered too: they
	// must not start, even before the timeout's cancel lands.
	if len(b.calls) == 0 || b.wrote {
		return nil
	}
	// The popping happens in `pushAnswer`. The in progress call is kept
	// so we can return an error for it in case of timeout.
	msg := b.calls[0]

	return msg
}

// pushResponse adds the response to last call returned by nextCall and returns
// the total size of the results added.
func (b *batchCallBuffer) pushResponse(answer *jsonrpcMessage) int {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	if answer != nil && !b.wrote {
		b.resp = append(b.resp, answer)
		b.size += len(answer.Result) + len(answer.Error)
	}

	b.calls = b.calls[1:]

	return b.size
}

// write sends the responses added so far through send, answering the remaining
// unanswered calls with err if it is set. Only the first write sends anything.
// claimed, if set, runs once the responses are claimed and before they are sent.
func (b *batchCallBuffer) write(err error, claimed func(), send func([]*jsonrpcMessage, bool)) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()

	resp, isErr := b.take(err)
	if claimed != nil {
		claimed()
	}
	if len(resp) > 0 {
		send(resp, isErr)
	}
}

// handleBatch executes all messages in a batch and returns the responses.
func (h *handler) handleBatch(msgs []*jsonrpcMessage) {
	// Emit error response for empty batches:
	if len(msgs) == 0 {
		h.startCallProc(0, func(cp *callProc) {
			h.writeResponse(cp, errorMessage(&invalidRequestError{"empty batch"}), true)
		})

		return
	}
	// Apply limit on total number of requests.
	if h.batchRequestLimit != 0 && len(msgs) > h.batchRequestLimit {
		// Keep only the ID the error echoes, not the batch, until it's written.
		id := firstCallID(msgs)
		h.startCallProc(len(id), func(cp *callProc) {
			h.respondWithBatchTooLarge(cp, id)
		})
		return
	}

	// Handle non-call messages first.
	// Here we need to find the requestOp that sent the request batch.
	calls := make([]*jsonrpcMessage, 0, len(msgs))
	h.handleResponses(msgs, func(msg *jsonrpcMessage) {
		calls = append(calls, requestOnly(msg))
	})
	if len(calls) == 0 {
		return
	}

	// Process calls on a goroutine because they may block indefinitely:
	h.startCallProc(requestSize(calls...), func(cp *callProc) {
		h.runBatch(cp, calls)
	})
}

func (h *handler) handleBatchCall(cp *callProc, msg *jsonrpcMessage) *jsonrpcMessage {
	if msg.isSubscribe() {
		return h.handleCallMsg(cp, msg)
	}
	// Give each batch item its own lifetime so resources retained by a handler,
	// such as a pending-state snapshot, are released before the next item runs.
	ctx, cancel := context.WithCancel(cp.ctx)
	defer cancel()
	return h.handleCallMsg(&callProc{ctx: ctx}, msg)
}

func (h *handler) respondWithBatchTooLarge(cp *callProc, id json.RawMessage) {
	resp := errorMessage(&invalidRequestError{errMsgBatchTooLarge})
	if id != nil {
		resp.ID = id
	}
	h.writeResponse(cp, []*jsonrpcMessage{resp}, true)
}

// handleMsg handles a single non-batch message.
func (h *handler) handleMsg(msg *jsonrpcMessage) {
	msgs := []*jsonrpcMessage{msg}
	h.handleResponses(msgs, func(msg *jsonrpcMessage) {
		msg = requestOnly(msg)
		h.startCallProc(requestSize(msg), func(cp *callProc) {
			h.handleNonBatchCall(cp, msg)
		})
	})
}

func (h *handler) handleNonBatchCall(cp *callProc, msg *jsonrpcMessage) {
	var cancel context.CancelFunc
	cp.ctx, cancel = context.WithCancel(cp.ctx)
	defer cancel()

	if cp.expired {
		if resp := timeoutResponse(msg); resp != nil {
			h.writeResponse(cp, resp, true)
		}
		return
	}

	timeout := h.startTimeout(cp, msg, cancel)
	answer := h.handleCallMsg(cp, msg)
	won := timeout.stop()
	h.addSubscriptions(cp.notifiers)
	if won && answer != nil {
		h.writeResponse(cp, answer, false)
	}
	if !won {
		// The timeout error's write must finish before the call returns, or an
		// HTTP response can end before the error is in it.
		h.awaitClaimedWrite(cp, timeoutResponseSize(msg), timeout.wait)
	}
	cp.releaseSlot()
	for _, n := range cp.notifiers {
		n.activate()
	}
}

// close cancels all requests except for inflightReq and waits for
// call goroutines to shut down.
func (h *handler) close(err error, inflightReq *requestOp) {
	h.cancelAllRequests(err, inflightReq)
	h.callWG.Wait()
	h.cancelRoot()
	h.cancelServerSubscriptions(err)

	// The execution pool is deliberately not stopped here. On the server side
	// it is shared across all handlers and owned by Server, which stops it in
	// Server.Stop(); stopping it per-handler would kill the shared pool's
	// metric goroutine on the first request (regression introduced in #1005).
	// On the client side the per-connection pool is stopped by clientConn.close.
}

// addRequestOp registers a request operation.
func (h *handler) addRequestOp(op *requestOp) {
	for _, id := range op.ids {
		h.respWait[string(id)] = op
	}
}

// removeRequestOp stops waiting for the given request IDs.
func (h *handler) removeRequestOp(op *requestOp) {
	for _, id := range op.ids {
		delete(h.respWait, string(id))
	}
}

// cancelAllRequests unblocks and removes pending requests and active subscriptions.
func (h *handler) cancelAllRequests(err error, inflightReq *requestOp) {
	didClose := make(map[*requestOp]bool)
	if inflightReq != nil {
		didClose[inflightReq] = true
	}

	for id, op := range h.respWait {
		// Remove the op so that later calls will not close op.resp again.
		delete(h.respWait, id)

		if !didClose[op] {
			op.err = err
			close(op.resp)

			didClose[op] = true
		}
	}

	for id, sub := range h.clientSubs {
		delete(h.clientSubs, id)
		sub.close(err)
	}
}

func (h *handler) addSubscriptions(nn []*Notifier) {
	h.subLock.Lock()
	defer h.subLock.Unlock()

	for _, n := range nn {
		if sub := n.takeSubscription(); sub != nil {
			h.serverSubs[sub.ID] = sub
		}
	}
}

// cancelServerSubscriptions removes all subscriptions and closes their error channels.
func (h *handler) cancelServerSubscriptions(err error) {
	h.subLock.Lock()
	defer h.subLock.Unlock()

	for id, s := range h.serverSubs {
		s.err <- err
		close(s.err)
		delete(h.serverSubs, id)
	}
}

// startCallProc runs fn in a new goroutine and starts tracking it in the h.calls wait group.
// On the server side it first waits while the connection has too many answers
// waiting to be written. size is what the request pins until it is answered.
func (h *handler) startCallProc(size int, fn func(*callProc)) {
	if h.writeLimit != nil && !h.writeLimit.wait(h.rootCtx, h.conn.closed()) {
		return
	}
	h.callWG.Add(1)

	ctx, cancel := context.WithCancel(context.WithValue(h.rootCtx, requestSizeKey{}, size))

	// The request deadline starts before the call queues for a slot. Only admission
	// sees it as a context deadline: the handler timers stay the only thing that
	// cancels a running call, so one that runs out of time gets the timeout error.
	var deadline time.Time
	queueCtx, cancelQueue := ctx, context.CancelFunc(func() {})
	if timeout, ok := ContextRequestTimeout(h.rootCtx); ok {
		deadline = time.Now().Add(timeout)
		queueCtx, cancelQueue = context.WithDeadline(ctx, deadline)
	}

	h.executionPool.SubmitWithSlot(queueCtx, func(slot *Slot) error {
		defer h.callWG.Done()
		defer cancel()

		cancelQueue()

		// A connection that went away while the call queued must not get it run
		// unbounded by the admission fallback. Only that case is dropped: a call
		// that got a slot runs and is answered as on the base, since net/http also
		// cancels the request context when an HTTP/1.x client half-closes. A
		// deadline inherited from the connection context that passed is expiry,
		// answered like the request's.
		err := ctx.Err()
		inherited := errors.Is(err, context.DeadlineExceeded)
		if err != nil && !inherited && slot == nil && h.executionPool.bounded() {
			return nil
		}

		// Only a passed deadline is expiry: a call the pool didn't admit before
		// ep-requesttimeout still runs unbounded, and its timer answers it.
		expired := inherited || !deadline.IsZero() && !time.Now().Before(deadline)
		fn(&callProc{ctx: withExecutionSlot(ctx, slot), deadline: deadline, expired: expired})

		h.executionPool.processed.Add(1)

		return nil
	})
}

// handleResponses processes method call responses.
func (h *handler) handleResponses(batch []*jsonrpcMessage, handleCall func(*jsonrpcMessage)) {
	var resolvedops []*requestOp
	handleResp := func(msg *jsonrpcMessage) {
		op := h.respWait[string(msg.ID)]
		if op == nil {
			h.log.Debug("Unsolicited RPC response", "reqid", idForLog{msg.ID})
			return
		}
		resolvedops = append(resolvedops, op)
		delete(h.respWait, string(msg.ID))

		// For subscription responses, start the subscription if the server
		// indicates success. EthSubscribe gets unblocked in either case through
		// the op.resp channel.
		if op.sub != nil {
			if msg.Error != nil {
				op.err = msg.decodeError()
			} else {
				op.err = json.Unmarshal(msg.Result, &op.sub.subid)
				if op.err == nil {
					go op.sub.run()
					h.clientSubs[op.sub.subid] = op.sub
				}
			}
		}

		if !op.hadResponse {
			op.hadResponse = true
			op.resp <- batch
		}
	}

	for _, msg := range batch {
		start := time.Now()
		switch {
		case msg.isResponse():
			handleResp(msg)
			h.log.Trace("Handled RPC response", "reqid", idForLog{msg.ID}, "duration", time.Since(start))

		case msg.isNotification():
			if strings.HasSuffix(msg.Method, notificationMethodSuffix) {
				h.handleSubscriptionResult(msg)
				continue
			}
			handleCall(msg)

		default:
			handleCall(msg)
		}
	}

	for _, op := range resolvedops {
		h.removeRequestOp(op)
	}
}

// handleSubscriptionResult processes subscription notifications.
func (h *handler) handleSubscriptionResult(msg *jsonrpcMessage) {
	var result subscriptionResult
	if err := json.Unmarshal(msg.Params, &result); err != nil {
		h.log.Debug("Dropping invalid subscription message")
		return
	}

	if h.clientSubs[result.ID] != nil {
		h.clientSubs[result.ID].deliver(result.Result)
	}
}

// handleCallMsg executes a call message and returns the answer.
func (h *handler) handleCallMsg(ctx *callProc, msg *jsonrpcMessage) *jsonrpcMessage {
	start := time.Now()

	switch {
	case msg.isNotification():
		h.handleCall(ctx, msg)
		h.log.Debug("Served "+msg.Method, "duration", time.Since(start))

		return nil

	case msg.isCall():
		resp := h.handleCall(ctx, msg)
		var logctx []any
		logctx = append(logctx, "reqid", idForLog{msg.ID}, "duration", time.Since(start))
		if resp.Error != nil {
			je := resp.decodeError()
			logctx = append(logctx, "err", je.Message)
			if je.Data != nil {
				logctx = append(logctx, "errdata", formatErrorData(je.Data))
			}
			h.log.Debug("Served "+msg.Method, logctx...)
		} else {
			h.log.Debug("Served "+msg.Method, logctx...)
		}

		return resp

	case msg.hasValidID():
		return msg.errorResponse(&invalidRequestError{"invalid request"})

	default:
		return errorMessage(&invalidRequestError{"invalid request"})
	}
}

// handleCall processes method calls.
func (h *handler) handleCall(cp *callProc, msg *jsonrpcMessage) *jsonrpcMessage {
	// Check method name length
	if len(msg.Method) > maxMethodNameLength {
		return msg.errorResponse(&invalidRequestError{fmt.Sprintf("method name too long: %d > %d", len(msg.Method), maxMethodNameLength)})
	}
	if msg.isSubscribe() {
		return h.handleSubscribe(cp, msg)
	}

	var callb *callback
	if msg.isUnsubscribe() {
		callb = h.unsubscribeCb
	} else {
		callb = h.reg.callback(msg.Method)
	}

	if callb == nil {
		return msg.errorResponse(&methodNotFoundError{method: msg.Method})
	}

	args, err := parsePositionalArguments(msg.Params, callb.argTypes)
	if err != nil {
		return msg.errorResponse(&invalidParamsError{err.Error()})
	}

	start := time.Now()
	answer := h.runMethod(cp.ctx, msg, callb, args)

	// Collect the statistics for RPC calls if metrics is enabled.
	// We only care about pure rpc call. Filter out subscription.
	if callb != h.unsubscribeCb {
		rpcRequestGauge.Inc(1)

		if answer.Error != nil {
			failedRequestGauge.Inc(1)
		} else {
			successfulRequestGauge.Inc(1)
		}

		rpcServingTimer.UpdateSince(start)
		updateServeTimeHistogram(msg.Method, answer.Error == nil, time.Since(start))
	}

	return answer
}

// handleSubscribe processes *_subscribe method calls.
func (h *handler) handleSubscribe(cp *callProc, msg *jsonrpcMessage) *jsonrpcMessage {
	if !h.allowSubscribe {
		return msg.errorResponse(ErrNotificationsUnsupported)
	}

	// Check method name length
	if len(msg.Method) > maxMethodNameLength {
		return msg.errorResponse(&invalidRequestError{fmt.Sprintf("subscription name too long: %d > %d", len(msg.Method), maxMethodNameLength)})
	}

	// Subscription method name is first argument.
	name, err := parseSubscriptionName(msg.Params)
	if err != nil {
		return msg.errorResponse(&invalidParamsError{err.Error()})
	}

	namespace := msg.namespace()
	callb := h.reg.subscription(namespace, name)

	if callb == nil {
		return msg.errorResponse(&subscriptionNotFoundError{namespace, name})
	}

	// Parse subscription name arg too, but remove it before calling the callback.
	argTypes := append([]reflect.Type{stringType}, callb.argTypes...)

	args, err := parsePositionalArguments(msg.Params, argTypes)
	if err != nil {
		return msg.errorResponse(&invalidParamsError{err.Error()})
	}

	args = args[1:]

	// Install notifier in context so the subscription handler can find it.
	n := &Notifier{h: h, namespace: namespace}
	cp.notifiers = append(cp.notifiers, n)
	ctx := context.WithValue(cp.ctx, notifierKey{}, n)

	return h.runMethod(ctx, msg, callb, args)
}

// runMethod runs the Go callback for an RPC method.
func (h *handler) runMethod(ctx context.Context, msg *jsonrpcMessage, callb *callback, args []reflect.Value) *jsonrpcMessage {
	result, err := callb.call(ctx, msg.Method, args)
	if err != nil {
		return msg.errorResponse(err)
	}

	return msg.response(result)
}

// unsubscribe is the callback function for all *_unsubscribe calls.
func (h *handler) unsubscribe(ctx context.Context, id ID) (bool, error) {
	h.subLock.Lock()
	defer h.subLock.Unlock()

	s := h.serverSubs[id]
	if s == nil {
		return false, ErrSubscriptionNotFound
	}

	close(s.err)
	delete(h.serverSubs, id)

	return true, nil
}

type idForLog struct{ json.RawMessage }

func (id idForLog) String() string {
	if s, err := strconv.Unquote(string(id.RawMessage)); err == nil {
		return s
	}

	return string(id.RawMessage)
}

var errTruncatedOutput = errors.New("truncated output")

type limitedBuffer struct {
	output []byte
	limit  int
}

func (buf *limitedBuffer) Write(data []byte) (int, error) {
	avail := buf.limit - len(buf.output)
	if avail <= 0 {
		return 0, errTruncatedOutput
	}
	if len(data) <= avail {
		buf.output = append(buf.output, data...)
		return len(data), nil
	}
	buf.output = append(buf.output, data[:avail]...)
	return avail, errTruncatedOutput
}

func formatErrorData(v any) string {
	buf := limitedBuffer{limit: 1024}
	err := json.NewEncoder(&buf).Encode(v)
	switch {
	case err == nil:
		return string(bytes.TrimRight(buf.output, "\n"))
	case errors.Is(err, errTruncatedOutput):
		return fmt.Sprintf("%s... (truncated)", buf.output)
	default:
		return fmt.Sprintf("bad error data (err=%v)", err)
	}
}
