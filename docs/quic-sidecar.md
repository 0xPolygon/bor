# QUIC sidecar frame admission

The optional P2P sidecar uses `bor-bulk/7`. Both endpoints must support this
version to use QUIC together. Peers with an older sidecar version continue to
communicate over their existing RLPx connection.

Frames up to 64 KiB can use a credit offered during lane setup. A credit allows
one frame and is returned asynchronously after the receiver consumes it.
Numbered credit updates are acknowledged and retried without issuing a second
credit for the same frame. If the credit is unavailable or a write is already
in progress on that lane, the sender uses RLPx immediately. A small RLPx frame
lets the receiver offer credit to an uncredited lane when capacity is
available. This avoids an admission round trip for small block announcements,
header requests, and other latency-sensitive messages.

Larger frames require explicit admission. If an earlier small frame still holds
the lane credit, the larger frame uses RLPx. Otherwise the sender opens a
short-lived control stream and requests admission for its lane, stream ID,
message code, and payload size. The receiver reserves the full allowance
without waiting or refuses the request. An explicit refusal falls back to RLPx
before any data-frame bytes are written to QUIC. A failed control exchange can
also use RLPx while the QUIC connection and data stream remain open. An actual
transport failure retires the lane. The peer disconnects if the failed lane may
have lost earlier traffic, so outstanding work can be reassigned.

The larger-frame exchange adds one control round trip. Its dedicated control
stream keeps admission independent of payload flow control in either direction.
Each peer has at most ten data lanes, with room for one admission exchange and
one credit update per lane, plus the authentication stream. Idle credit
reservations remain until lane shutdown. Unused explicit grants expire after
30 seconds. The receiver rejects frames that arrive without their lane credit
or matching grant.

Application-copy limits are 128 MiB per node and 32 MiB per peer. The node
splits its pool evenly between reads and writes. Small-frame credits count
against the node's receive pool and the peer's total, with a separate 8 MiB cap
on credits across the node. Payload allocation grows in 128 KiB chunks. Under
receive pressure, larger transfers can fall back to RLPx while pre-credited
small frames continue on QUIC.

## Heimdall HTTP/3 redirects

An `h3://` endpoint can redirect to another HTTPS path on the configured
hostname and port. If Heimdall redirects to a different origin, configure that
trusted endpoint directly or add it to the Heimdall failover list.
