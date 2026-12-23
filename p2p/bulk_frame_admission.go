package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/quic-go/quic-go"
)

var errBulkFrameRefused = errors.New("bulk frame admission refused")

type bulkFrameRequest struct {
	Stream uint64
	Code   uint64
	Size   uint32
}

// Admission uses a separate stream so a flow-controlled payload cannot block
// the decision that lets the opposite endpoint start sending its own payload.
func (rw *bulkStreamMsgRW) requestFrame(msg Msg) error {
	ctx, cancel := context.WithTimeout(rw.conn.Context(), bulkAuthTimeout)
	defer cancel()
	stream, err := rw.conn.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeBulkAdmissionStream(stream); err != nil {
			rw.log.Debug("Bulk admission stream close failed", "err", err)
		}
	}()
	id := rw.stream.(interface{ StreamID() quic.StreamID }).StreamID()
	if id < 0 {
		return errors.New("invalid bulk data stream ID")
	}
	request := &bulkFrameRequest{Stream: uint64(id), Code: msg.Code, Size: msg.Size}
	return exchangeBulkAdmission(stream, bulkChannelHello{Version: bulkSidecarVersion, Channel: rw.channel, Frame: request})
}

func exchangeBulkAdmission(stream bulkFrameStream, request bulkChannelHello) error {
	if err := writeBulkControl(stream, request); err != nil {
		return err
	}
	var result bulkAdmissionResult
	if err := readBulkControl(stream, bulkChannelControlMaxSize, &result); err != nil {
		return err
	}
	if !result.Admitted {
		return errBulkFrameRefused
	}
	return nil
}

func (s *bulkSession) acceptFrameRequest(conn *quic.Conn, stream bulkFrameStream, hello bulkChannelHello) (err error) {
	defer func() {
		if closeErr := closeBulkAdmissionStream(stream); closeErr != nil {
			err = errors.Join(errBulkChannelAbandoned, err, closeErr)
		}
	}()
	if conn == nil || hello.Small || hello.Frame.Size <= bulkSmallFrameSize || hello.Frame.Size > bulkMaxMessageSize {
		return errors.New("invalid bulk frame admission request")
	}
	var grant *bulkFrameGrant
	if rw := s.frameLane(conn, hello.Channel, hello.Frame.Stream); rw != nil {
		grant = rw.reserveFrame(*hello.Frame)
	}
	if err := writeBulkControl(stream, bulkAdmissionResult{Admitted: grant != nil}); err != nil {
		if grant != nil {
			grant.release()
		}
		return errors.Join(errBulkChannelAbandoned, err)
	}
	return nil
}

func (s *bulkSession) frameLane(conn *quic.Conn, channel string, streamID uint64) *bulkStreamMsgRW {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.closed || s.liveConnLocked() != conn {
		return nil
	}
	if rw := s.opening[channel]; rw != nil && rw.matchesStream(streamID) {
		return rw
	}
	if rw, ok := s.channels[channel].(*bulkStreamMsgRW); ok && rw.matchesStream(streamID) {
		return rw
	}
	return nil
}

func (rw *bulkStreamMsgRW) matchesStream(streamID uint64) bool {
	id := rw.stream.(interface{ StreamID() quic.StreamID }).StreamID()
	return id >= 0 && uint64(id) == streamID
}

// The receiver can request admission as soon as its acknowledgement is sent.
// Let it reserve against this stream before the opener reads that ack, while
// keeping the lane hidden from protocol callers until the ack is validated.
func (s *bulkSession) trackOpeningLane(rw *bulkStreamMsgRW) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.closed || s.liveConnLocked() != rw.conn {
		return io.EOF
	}
	if s.opening[rw.channel] != nil {
		return errBulkChannelDuplicate
	}
	if s.opening == nil {
		s.opening = make(map[string]*bulkStreamMsgRW)
	}
	s.opening[rw.channel] = rw
	return nil
}

func (s *bulkSession) untrackOpeningLane(rw *bulkStreamMsgRW) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.opening[rw.channel] == rw {
		delete(s.opening, rw.channel)
	}
}

func closeBulkAdmissionStream(stream bulkFrameStream) error {
	if stream, ok := stream.(*quic.Stream); ok {
		stream.CancelRead(quic.StreamErrorCode(bulkSidecarCloseErrorCode))
		// FIN preserves the admission response; resetting the write side could
		// discard the grant after the receiver has already reserved its bytes.
		return stream.Close()
	}
	if closer, ok := stream.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Reserve without waiting. Refusal leaves the data lane untouched, so the
// sender can use RLPx before committing this frame to QUIC.
func (rw *bulkStreamMsgRW) reserveFrame(request bulkFrameRequest) *bulkFrameGrant {
	rw.grantMu.Lock()
	defer rw.grantMu.Unlock()
	if rw.closed || rw.grant != nil || (rw.smallGrant != nil && rw.smallGrant.claimed) ||
		!rw.buffers.tryAcquire(request.Size) {
		return nil
	}
	// Keep the lane reserved until its reader can accept the next frame,
	// including while the handler owns the current buffered payload.
	grant := &bulkFrameGrant{owner: rw, request: request}
	rw.grant = grant
	grant.timer = time.AfterFunc(bulkMessageReadTimeout, func() {
		rw.grantMu.Lock()
		defer rw.grantMu.Unlock()
		if !grant.claimed {
			grant.releaseLocked()
		}
	})
	return grant
}

func (rw *bulkStreamMsgRW) claimFrame(msg Msg) (*bulkFrameGrant, error) {
	rw.grantMu.Lock()
	defer rw.grantMu.Unlock()
	grant := rw.grant
	if grant == nil || grant.claimed || grant.request.Code != msg.Code || grant.request.Size != msg.Size {
		return nil, fmt.Errorf("bulk frame has no matching admission: code %d size %d", msg.Code, msg.Size)
	}
	grant.claimed = true
	return grant, nil
}

func (rw *bulkStreamMsgRW) closeGrants() {
	rw.grantMu.Lock()
	defer rw.grantMu.Unlock()
	rw.closed = true
	if rw.grant != nil && !rw.grant.buffered {
		rw.grant.releaseLocked()
	}
	if rw.smallGrant != nil && !rw.smallGrant.buffered {
		rw.smallGrant.releaseLocked()
	}
}

type bulkFrameGrant struct {
	owner    *bulkStreamMsgRW
	request  bulkFrameRequest
	timer    *time.Timer
	small    bool
	claimed  bool // Guarded by owner.grantMu.
	buffered bool // The buffered payload now owns release, even on shutdown.
}

func (g *bulkFrameGrant) release() {
	g.owner.grantMu.Lock()
	defer g.owner.grantMu.Unlock()
	g.releaseLocked()
}

func (g *bulkFrameGrant) releaseLocked() {
	if g.small {
		g.releaseSmallLocked()
	} else if g.owner.grant == g {
		g.owner.buffers.release(g.request.Size)
		g.owner.grant = nil
		g.timer.Stop()
	}
}

func (g *bulkFrameGrant) takeBuffer() error {
	g.owner.grantMu.Lock()
	defer g.owner.grantMu.Unlock()
	current := g.owner.grant
	if g.small {
		current = g.owner.smallGrant
	}
	if current != g {
		return io.EOF
	}
	g.buffered = true
	return nil
}

type bulkGrantedPayload struct {
	reader    io.Reader
	remaining int64
	grant     *bulkFrameGrant
}

func (p *bulkGrantedPayload) Read(buf []byte) (int, error) {
	n, err := p.reader.Read(buf)
	p.remaining -= int64(n)
	if p.remaining == 0 || err != nil {
		p.grant.release()
	}
	return n, err
}

func (rw *bulkStreamMsgRW) admittedPayload(msg Msg) (io.Reader, error) {
	if rw.conn != nil && msg.Size <= bulkSmallFrameSize {
		return rw.smallFramePayload(msg)
	}
	grant, err := rw.claimFrame(msg)
	if err != nil {
		return nil, err
	}
	if msg.Size == 0 {
		grant.release()
		return msg.Payload, nil
	}
	return &bulkGrantedPayload{reader: msg.Payload, remaining: int64(msg.Size), grant: grant}, nil
}
