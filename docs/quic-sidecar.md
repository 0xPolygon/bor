# QUIC sidecar frame admission

The optional P2P sidecar uses `bor-bulk/5`. Both endpoints must support this
version to use QUIC together. Peers with an older sidecar version continue to
communicate over their existing RLPx connection.

Before sending a data frame, the sender opens a short-lived control stream and
requests admission for its lane, stream ID, message code, and payload size. The
receiver reserves the full frame allowance without waiting, or refuses the
request. A refused frame is sent once over RLPx before any QUIC data write, and
the established sidecar lane stays available. Admission control errors can use
this fallback because they occur before data transmission.
Errors after data transmission begins retain the existing peer-failure behavior.

Each frame admission adds a control round trip. Using a separate stream keeps
the exchange independent of payload flow control in either direction. Each peer
has at most ten data lanes, with room for ten simultaneous admission streams and
the authentication stream. Pending control reads and writes have bounded
deadlines. Each lane retains one grant until the frame is consumed or discarded.
Unused grants expire after 30 seconds. A grant is bound to the current data
stream and the exact frame header. Frames without matching admission are rejected.

Application-copy limits remain 128 MiB per node and 32 MiB per peer, split evenly
between reads and writes. Read reservations transfer to buffered payloads and
are released when consumed, discarded, or canceled. Payload allocation still
grows in 128 KiB chunks. Slow senders can hold their bounded reservations until
the existing progress deadline expires. Other peers receive an admission
refusal and use RLPx while the receive pool is full.

## Heimdall HTTP/3 redirects

An `h3://` endpoint can redirect to another HTTPS path on the configured
hostname and port. If Heimdall redirects to a different origin, configure that
trusted endpoint directly or add it to the Heimdall failover list.
