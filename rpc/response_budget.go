package rpc

import (
	"encoding/json"
	"sync/atomic"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/metrics"
)

// DefaultUnwrittenResponseMaxSize is the default per-Server response budget,
// see Server.SetResponseLimits.
const DefaultUnwrittenResponseMaxSize = 256 << 20

var (
	unwrittenResponseGauge = metrics.NewRegisteredGauge("rpc/responses/unwritten", nil)
	heldSlotWriteMeter     = metrics.NewRegisteredMeter("rpc/responses/heldslot", nil)
)

// responseBudget is credit for handing an execution slot back before writing a
// response. The write can take as long as the client takes to read, so a call
// whose response fits in the budget hands its slot back first and only the
// budget bounds what it holds. A response that doesn't fit is written with the
// slot held, so the pool bounds it as before. Nothing is refused: in the worst
// case a Server holds the budget on top of what a full pool holds.
type responseBudget struct {
	used atomic.Int64
	max  int64
}

func newResponseBudget(max int64) *responseBudget {
	return &responseBudget{max: max}
}

// take reserves n bytes if they fit and returns their release. A nil budget, as
// on a dialed client, never has room.
func (b *responseBudget) take(n int) (func(), bool) {
	if b == nil {
		return nil, false
	}
	size := int64(n)
	for {
		used := b.used.Load()
		if used+size > b.max {
			heldSlotWriteMeter.Mark(1)
			return nil, false
		}
		if b.used.CompareAndSwap(used, used+size) {
			unwrittenResponseGauge.Inc(size)
			return func() {
				b.used.Add(-size)
				unwrittenResponseGauge.Dec(size)
			}, true
		}
	}
}

// writeResponse writes the response of a call that may hold cp's slot. The slot
// is handed back before the write when the budget has room for the response,
// and held through it otherwise. A call without a slot, such as one on an
// unbounded pool, takes no credit: it has nothing to hand back.
func (h *handler) writeResponse(cp *callProc, resp any, isErr bool) {
	if ExecutionSlotFromContext(cp.ctx).isHeld() {
		if release, ok := h.responseBudget.take(writeSize(resp)); ok {
			defer release()
			cp.releaseSlot()
		}
	}
	_ = h.conn.writeJSON(cp.ctx, resp, isErr)
}

// awaitClaimedWrite waits for an answer the timeout claimed and is writing
// beside the call. Like writeResponse, the call hands its slot back first only
// when the budget has room for that answer, and holds it through the wait
// otherwise.
func (h *handler) awaitClaimedWrite(cp *callProc, size int, wait func()) {
	if ExecutionSlotFromContext(cp.ctx).isHeld() {
		if release, ok := h.responseBudget.take(size); ok {
			defer release()
			cp.releaseSlot()
		}
	}
	wait()
}

// responseSize approximates what msg retains until it is written: the echoed
// request ID and its result, or its error message and data (a revert's data can
// be large too), counted twice since the transport encodes a full copy and
// keeps it for the write.
func responseSize(msg *jsonrpcMessage) int {
	n := rawJSONSize(msg.ID) + len(msg.Result)
	if msg.Error != nil {
		n += jsonStringSize(msg.Error.Message) + errorDataSize(msg.Error.Data)
	}

	return 2 * n
}

// errorDataSize sizes error data without re-encoding the common shapes. Data
// that doesn't encode can't be written either, so it counts as nothing.
func errorDataSize(data any) int {
	switch d := data.(type) {
	case nil:
		return 0
	case string:
		return jsonStringSize(d)
	case hexutil.Bytes:
		return 2*len(d) + 2
	}

	enc, err := json.Marshal(data)
	if err != nil {
		return 0
	}

	return len(enc)
}

// jsonStringSize is the encoded size of s without its quotes. The encoder
// escapes HTML characters, control characters and U+2028/U+2029 to six bytes
// each, and since Go 1.27 replaces each invalid UTF-8 byte with a three-byte
// U+FFFD, so error strings taken from contracts can't be undercounted.
func jsonStringSize(s string) int {
	n := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			n += asciiEscapeSize[c]
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			n += utf8.RuneLen(utf8.RuneError)
		case r == '\u2028' || r == '\u2029':
			n += 6
		default:
			n += size
		}
		i += size
	}
	return n
}

// rawJSONSize is the encoded size of raw JSON taken from a request, such as an
// echoed ID: the encoder escapes its HTML characters and U+2028/U+2029 to six
// bytes each.
func rawJSONSize(raw json.RawMessage) int {
	n := len(raw)
	for i := 0; i < len(raw); i++ {
		switch {
		case raw[i] == '<' || raw[i] == '>' || raw[i] == '&':
			n += 5
		case raw[i] == 0xe2 && i+2 < len(raw) && raw[i+1] == 0x80 && (raw[i+2] == 0xa8 || raw[i+2] == 0xa9):
			n += 3
			i += 2
		}
	}
	return n
}

var asciiEscapeSize = func() (t [utf8.RuneSelf]int) {
	for c := range t {
		switch {
		case c == '"' || c == '\\' || c == '\n' || c == '\r' || c == '\t' || c == '\b' || c == '\f':
			t[c] = 2
		case c < 0x20 || c == '<' || c == '>' || c == '&':
			t[c] = 6
		default:
			t[c] = 1
		}
	}
	return t
}()
