package p2p

import (
	"errors"
	"io"

	"github.com/ethereum/go-ethereum/log"
)

func (rw *routedMsgReadWriter) Done() <-chan struct{} {
	return rw.closed
}

func (rw *routedMsgReadWriter) validateBulkMsgCode(lane *routedBulkLane, code uint64) error {
	rw.bulkMu.RLock()
	defer rw.bulkMu.RUnlock()
	if !rw.hasBulkLane(lane.id) {
		return io.EOF
	}
	if current := rw.bulks[rw.route(code)]; current != nil && current.id == lane.id {
		return nil
	}
	return newPeerError(errInvalidMsgCode, "code %d on bulk channel %q", code, lane.channel)
}

// Only complete frames handed to a handler count as received. Primary reads
// already pass through Peer.handle and the optional message event feed.
func (rw *routedMsgReadWriter) observeBulkRead(msg *Msg) {
	primary := rw.primary
	events, _ := primary.(*msgEventer)
	if events != nil {
		primary = events.MsgReadWriter
	}
	if proto, ok := primary.(*protoRW); ok && proto.owner != nil {
		msg.ReceivedSequence = proto.owner.observeProtocol(proto, msg.Code)
	}
	if events != nil {
		events.emit(PeerEventTypeMsgRecv, *msg)
	}
}

func (rw *routedMsgReadWriter) failWrite(err error) {
	rw.writeFail.Do(func() {
		rw.closeWithError(err)
		// Broadcast loops stop after a write error. End the peer lifecycle too,
		// even if its protocol handler is busy and cannot read the error yet.
		if primary, ok := rw.primary.(interface{ reportWriteError(error) }); ok {
			primary.reportWriteError(err)
		}
	})
}

// Close stops pending forwards and closes the lanes. A primary reader without
// io.Closer remains owned by the peer and is interrupted by peer shutdown.
func (rw *routedMsgReadWriter) Close() error {
	rw.closeWithError(io.EOF)
	return rw.closeErr
}

func (rw *routedMsgReadWriter) terminalError() error {
	select {
	case <-rw.closed:
		return rw.readErr
	default:
		return nil
	}
}

func (rw *routedMsgReadWriter) watchPrimary(done <-chan struct{}) {
	select {
	case <-done:
		rw.closeWithError(io.EOF)
	case <-rw.closed:
	}
}

func (rw *routedMsgReadWriter) closeWithError(err error) {
	rw.closeOnce.Do(func() {
		rw.bulkMu.Lock()
		rw.readErr = err
		close(rw.closed)
		lanes := rw.bulks
		rw.bulks = make(map[string]*routedBulkLane)
		rw.bulkMu.Unlock()
		seen := make(map[*routedBulkLane]bool)
		for _, lane := range lanes {
			if !seen[lane] {
				lane.closeReader()
				rw.closeErr = errors.Join(rw.closeErr, lane.closeErr)
				seen[lane] = true
			}
		}
		if closer, ok := rw.primary.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				rw.closeErr = errors.Join(rw.closeErr, err)
				log.Debug("Failed to close primary lane", "err", err)
			}
		}
	})
}

func (rw *routedMsgReadWriter) installBulk(channels []string, lane *routedBulkLane) bool {
	rw.bulkMu.Lock()
	if rw.terminalError() != nil {
		rw.bulkMu.Unlock()
		return false
	}
	rw.bulkSeq++
	lane.id = rw.bulkSeq
	replaced := make(map[*routedBulkLane]struct{})
	for _, channel := range channels {
		if old := rw.bulks[channel]; old != nil {
			replaced[old] = struct{}{}
		}
		rw.bulks[channel] = lane
	}
	for old := range replaced {
		if rw.hasBulkLane(old.id) {
			delete(replaced, old)
		}
	}
	rw.bulkMu.Unlock()
	for old := range replaced {
		old.closeReader()
	}
	return true
}

// The caller holds bulkMu; a shared lane remains live until its last alias is removed.
func (rw *routedMsgReadWriter) hasBulkLane(id uint64) bool {
	for _, lane := range rw.bulks {
		if lane.id == id {
			return true
		}
	}
	return false
}
