package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/quic-go/quic-go"
)

// Ten fully credited lanes still leave room for a 15 MiB witness page in the
// per-peer read budget.
const bulkSmallFrameSize = 64 * 1024

// The zero state means the remote has yet to offer a credit.
const (
	bulkSmallCreditReady = iota + 1
	bulkSmallCreditInFlight
)

type bulkSmallFrameCredit struct {
	Stream uint64
}

func (rw *bulkStreamMsgRW) offerSmallFrame() bool {
	if rw.conn == nil {
		return false
	}
	rw.grantMu.Lock()
	defer rw.grantMu.Unlock()
	if rw.closed || rw.smallGrant != nil || !rw.buffers.tryAcquireSmall() {
		return false
	}
	rw.smallGrant = &bulkFrameGrant{owner: rw, small: true}
	return true
}

func (rw *bulkStreamMsgRW) smallFramePayload(msg Msg) (io.Reader, error) {
	rw.grantMu.Lock()
	defer rw.grantMu.Unlock()
	grant := rw.smallGrant
	if grant == nil || grant.claimed {
		return nil, fmt.Errorf("bulk frame has no small frame credit: code %d size %d", msg.Code, msg.Size)
	}
	grant.claimed = true
	// Empty messages also keep the lane's allowance until routed delivery.
	return &bulkGrantedPayload{reader: msg.Payload, remaining: int64(msg.Size), grant: grant}, nil
}

func (g *bulkFrameGrant) releaseSmallLocked() {
	rw := g.owner
	if rw.smallGrant != g {
		return
	}
	if rw.closed {
		rw.smallGrant = nil
		rw.buffers.releaseSmall()
		return
	}
	rw.smallGrant = &bulkFrameGrant{owner: rw, small: true}
	rw.scheduleSmallFrameCredit()
}

func (rw *bulkStreamMsgRW) scheduleSmallFrameCredit() {
	rw.sidecar.startWorker(func() {
		if err := rw.sendSmallFrameCredit(); err != nil {
			rw.log.Debug("Bulk small frame credit update failed", "err", err)
		}
	})
}

// Return the allowance independently of writes and handler progress. The
// sender can use RLPx until the credit update arrives.
func (rw *bulkStreamMsgRW) sendSmallFrameCredit() (err error) {
	dataStream := rw.stream.(interface {
		Context() context.Context
		StreamID() quic.StreamID
	})
	ctx, cancel := context.WithTimeout(dataStream.Context(), bulkAuthTimeout)
	defer cancel()
	stream, err := rw.conn.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeBulkAdmissionStream(stream)) }()
	return writeBulkControl(stream, bulkChannelHello{
		Version: bulkSidecarVersion,
		Channel: rw.channel,
		Credit:  &bulkSmallFrameCredit{Stream: uint64(dataStream.StreamID())},
	})
}

func (s *bulkSession) acceptSmallFrameCredit(conn *quic.Conn, stream bulkFrameStream, hello bulkChannelHello) error {
	if conn == nil || hello.Frame != nil || hello.Small {
		return errors.New("invalid bulk small frame credit")
	}
	if rw := s.frameLane(conn, hello.Channel, hello.Credit.Stream); rw != nil {
		rw.smallCredit.Store(bulkSmallCreditReady)
	}
	if err := closeBulkAdmissionStream(stream); err != nil {
		return errors.Join(errBulkChannelAbandoned, err)
	}
	return nil
}
