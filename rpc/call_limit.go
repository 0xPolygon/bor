package rpc

import (
	"context"
	"fmt"
	"sync"
)

// A served connection's answers waiting to be written are bounded, in number
// and in bytes: the answer and the request it answers. Calls whose answers fit
// in the response budget hand their execution slot back before the write, so
// without it one client that pipelines requests and doesn't read could take
// the whole budget. At the limit the connection's reader waits for its writes
// to drain, so the backpressure lands on that client alone. Only writes count:
// a call that is running or waiting on an event never holds the reader up, and
// a write finishes or times out without the reader, so waiting on writes can't
// stall dispatch behind calls that need it.
const (
	DefaultConnPendingWriteLimit   = 64
	DefaultConnPendingWriteMaxSize = 32 << 20
)

// connWriteLimits are a connection's limits on answers waiting to be written; a
// zero field has no limit.
type connWriteLimits struct {
	writes int
	bytes  int
}

func (c connWriteLimits) enabled() bool {
	return c.writes > 0 || c.bytes > 0
}

func (c connWriteLimits) reached(writes, bytes int) bool {
	return c.writes > 0 && writes >= c.writes || c.bytes > 0 && bytes >= c.bytes
}

type writeLimit struct {
	max     connWriteLimits
	mu      sync.Mutex
	writes  int
	bytes   int
	changed chan struct{} // closed when a write ends, while a reader waits
}

func (l *writeLimit) begin(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.writes++
	l.bytes += n
}

func (l *writeLimit) end(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.writes--
	l.bytes -= n
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

// wait blocks while the connection is at its limit, and gives up when ctx ends
// or the connection closes.
func (l *writeLimit) wait(ctx context.Context, closed <-chan interface{}) bool {
	for {
		l.mu.Lock()
		if !l.max.reached(l.writes, l.bytes) {
			l.mu.Unlock()
			return true
		}
		if l.changed == nil {
			l.changed = make(chan struct{})
		}
		changed := l.changed
		l.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
			return false
		case <-closed:
			return false
		}
	}
}

// setResponseLimits attaches the server's response budget and bounds the
// connection's pending writes. Dialed clients have neither, so their calls hold
// their slot through every write.
func (h *handler) setResponseLimits(b *responseBudget, limits connWriteLimits) {
	h.responseBudget = b
	if limits.enabled() {
		h.writeLimit = &writeLimit{max: limits}
		h.conn = &limitedWriter{h.conn, h.writeLimit}
	}
}

// limitedWriter counts a server connection's answers to requests against its
// limit. Subscription notifications don't count: each subscription has at most
// one pending, and counting them would let busy subscriptions hold up the reader
// that eth_unsubscribe arrives on.
type limitedWriter struct {
	jsonWriter
	limit *writeLimit
}

func (w *limitedWriter) writeJSON(ctx context.Context, msg *jsonrpcMessage, isErr bool) error {
	defer w.count(ctx, writeSize(msg))()
	return w.jsonWriter.writeJSON(ctx, msg, isErr)
}

func (w *limitedWriter) writeJSONBatch(ctx context.Context, msgs []*jsonrpcMessage, isErr bool) error {
	defer w.count(ctx, writeSize(msgs))()
	return w.jsonWriter.writeJSONBatch(ctx, msgs, isErr)
}

// count holds an answer's bytes, plus its request's, against the limit until
// the returned function is called. Writes without a request size (subscription
// notifications) aren't counted.
func (w *limitedWriter) count(ctx context.Context, respSize int) func() {
	size, ok := ctx.Value(requestSizeKey{}).(int)
	if !ok {
		return func() {}
	}
	n := size + respSize
	w.limit.begin(n)
	return func() { w.limit.end(n) }
}

// writeMessage writes a single answer or a batch of answers to conn.
func writeMessage(ctx context.Context, conn jsonWriter, msg any, isErr bool) error {
	switch m := msg.(type) {
	case *jsonrpcMessage:
		return conn.writeJSON(ctx, m, isErr)
	case []*jsonrpcMessage:
		return conn.writeJSONBatch(ctx, m, isErr)
	}
	return fmt.Errorf("rpc: unexpected response type %T", msg)
}

func writeSize(msg interface{}) int {
	switch m := msg.(type) {
	case *jsonrpcMessage:
		return responseSize(m)
	case []*jsonrpcMessage:
		n := 0
		for _, resp := range m {
			n += responseSize(resp)
		}
		return n
	}
	return 0
}

type requestSizeKey struct{}

// requestSize is what a call's messages pin until it is answered. Calls never
// read Result or Error, so requestOnly leaves them out before dispatch.
func requestSize(msgs ...*jsonrpcMessage) int {
	n := 0
	for _, msg := range msgs {
		n += len(msg.Version) + len(msg.ID) + len(msg.Method) + len(msg.Params)
	}
	return n
}

// requestOnly copies msg without Result and Error. It copies rather than
// clears: on a dialed client the batch slice may be shared with a waiting caller.
func requestOnly(msg *jsonrpcMessage) *jsonrpcMessage {
	req := *msg
	req.Result, req.Error = nil, nil
	return &req
}
