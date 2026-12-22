package rpc

import (
	"context"
	"sync/atomic"
	"time"
)

// callTimeout answers a call with the timeout error at its deadline, unless the
// call claims its answer first. The method might not return promptly once its
// context is cancelled, so the deadline is watched concurrently with the call.
type callTimeout struct {
	claimed atomic.Bool
	timer   *time.Timer
	done    chan struct{} // closed once the timer's callback has finished
}

func (h *handler) startTimeout(cp *callProc, msg *jsonrpcMessage, cancel context.CancelFunc) *callTimeout {
	t := &callTimeout{done: make(chan struct{})}
	if cp.deadline.IsZero() {
		close(t.done)
		return t
	}
	t.timer = time.AfterFunc(time.Until(cp.deadline), func() {
		defer close(t.done)
		// Claim before cancelling, or the method can answer its own error first.
		if t.claimed.CompareAndSwap(false, true) {
			cancel()
			// The call still holds the slot, so this writes directly.
			if resp := timeoutResponse(msg); resp != nil {
				_ = h.conn.writeJSON(cp.ctx, resp, true)
			}
		}
	})
	return t
}

// stop ends the watch and reports whether the call claimed its answer.
func (t *callTimeout) stop() bool {
	if t.timer != nil {
		t.timer.Stop()
	}
	return t.claimed.CompareAndSwap(false, true)
}

// wait returns once the timeout error that claimed the answer is written.
func (t *callTimeout) wait() {
	<-t.done
}

// timeoutResponse is msg's timeout error, or nil for a notification, which gets
// no answer.
func timeoutResponse(msg *jsonrpcMessage) *jsonrpcMessage {
	if msg.isNotification() {
		return nil
	}
	return msg.errorResponse(&internalServerError{errcodeTimeout, errMsgTimeout})
}

// timeoutResponseSize is the writeSize of msg's timeout error.
func timeoutResponseSize(msg *jsonrpcMessage) int {
	if resp := timeoutResponse(msg); resp != nil {
		return responseSize(resp)
	}
	return 0
}
