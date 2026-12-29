package rpc

import (
	"context"
	"encoding/json"
	"time"
)

// answered reports whether the batch's answer was already claimed.
func (b *batchCallBuffer) answered() bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	return b.wrote
}

// claimedSize reports the size of the claimed answer, if it was claimed.
func (b *batchCallBuffer) claimedSize() (int, bool) {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	return b.claimed, b.wrote
}

// take claims the batch's answer: the responses added so far, and err for each
// unanswered call if it is set.
func (b *batchCallBuffer) take(err error) ([]*jsonrpcMessage, bool) {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	if b.wrote {
		return nil, false
	}
	b.wrote = true

	for _, msg := range b.calls {
		if err != nil && !msg.isNotification() {
			b.resp = append(b.resp, msg.errorResponse(err))
		}
	}
	b.claimed = writeSize(b.resp)

	return b.resp, err != nil
}

// runBatch runs a batch's calls and writes their answers, or the timeout error
// for those it didn't get to.
func (h *handler) runBatch(cp *callProc, calls []*jsonrpcMessage) {
	var (
		timer      *time.Timer
		cancel     context.CancelFunc
		callBuffer = &batchCallBuffer{calls: calls, resp: make([]*jsonrpcMessage, 0, len(calls))}
	)

	cp.ctx, cancel = context.WithCancel(cp.ctx)
	defer cancel()

	send := func(resp []*jsonrpcMessage, isErr bool) { h.writeResponse(cp, resp, isErr) }
	timeoutErr := &internalServerError{errcodeTimeout, errMsgTimeout}
	if cp.expired {
		callBuffer.write(timeoutErr, nil, send)
		return
	}

	// Cancel the request context after timeout and send an error response. Since the
	// currently-running method might not return immediately on timeout, we must wait
	// for the timeout concurrently with processing the request.
	if !cp.deadline.IsZero() {
		// Claim before cancelling, or the running call can answer its own error first.
		// It runs beside the call, which holds the slot, so it writes directly.
		timer = time.AfterFunc(time.Until(cp.deadline), func() {
			callBuffer.write(timeoutErr, cancel, func(resp []*jsonrpcMessage, isErr bool) {
				_ = h.conn.writeJSONBatch(cp.ctx, resp, isErr)
			})
		})
	}

	failErr := h.runBatchCalls(cp, callBuffer)

	if timer != nil {
		timer.Stop()
	}

	if size, claimed := callBuffer.claimedSize(); claimed {
		// The timeout's write may still be running: it ends once writeMu is free.
		h.awaitClaimedWrite(cp, size, func() { callBuffer.write(nil, nil, send) })
	} else {
		callBuffer.write(failErr, nil, send)
	}
	cp.releaseSlot()
	for _, n := range cp.notifiers {
		n.activate()
	}
}

// runBatchCalls runs the batch items in order and returns the error to answer
// the unanswered ones with, if it had to stop early.
func (h *handler) runBatchCalls(cp *callProc, callBuffer *batchCallBuffer) error {
	slot := ExecutionSlotFromContext(cp.ctx)
	for {
		msg := callBuffer.nextCall()
		if msg == nil {
			return nil
		}

		// The previous item may have handed the slot back and not got it again.
		slot.acquireWait(cp.ctx)

		// The timeout may have answered the batch while this waited for a slot:
		// its claim lands before its cancel, so check both before running.
		if cp.ctx.Err() != nil || callBuffer.answered() {
			return &internalServerError{errcodeTimeout, errMsgTimeout}
		}

		// Register the item's subscriptions before its answer can be written,
		// by either writer: a client must be able to unsubscribe any ID it gets.
		created := len(cp.notifiers)
		answer := h.handleBatchCall(cp, msg)
		h.addSubscriptions(cp.notifiers[created:])
		size := callBuffer.pushResponse(answer)
		if h.batchResponseMaxSize != 0 && size > h.batchResponseMaxSize {
			return &internalServerError{errcodeResponseTooLarge, errMsgResponseTooLarge}
		}
	}
}

// firstCallID is the ID of the batch's first call, which the too-large error
// echoes: the protocol has no way to report an error for the entire batch.
func firstCallID(batch []*jsonrpcMessage) json.RawMessage {
	for _, msg := range batch {
		if msg.isCall() {
			return msg.ID
		}
	}
	return nil
}
