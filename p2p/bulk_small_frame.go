package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/quic-go/quic-go"
)

// Ten fully credited lanes still leave room for a 15 MiB witness page in the
// per-peer read budget.
const bulkSmallFrameSize = 64 * 1024

// The low bit records whether the current credit generation remains available.
const bulkSmallCreditReady = 1

const bulkSmallCreditRetryDelay = time.Second

type bulkSmallFrameCredit struct {
	Stream     uint64
	Generation uint64
}

func (rw *bulkStreamMsgRW) offerSmallFrame(advertise bool) bool {
	if rw.conn == nil {
		return false
	}
	rw.grantMu.Lock()
	defer rw.grantMu.Unlock()
	if rw.closed || rw.smallGrant != nil || !rw.buffers.tryAcquireSmall() {
		return false
	}
	rw.smallGrant = &bulkFrameGrant{owner: rw, small: true}
	rw.smallCreditSeq = 1
	if advertise {
		rw.scheduleSmallFrameCreditLocked()
	}
	return true
}

func (rw *bulkStreamMsgRW) takeSmallCredit() bool {
	credit := rw.smallCredit.Load()
	return credit&bulkSmallCreditReady != 0 && rw.smallCredit.CompareAndSwap(credit, credit&^bulkSmallCreditReady)
}

func (rw *bulkStreamMsgRW) receiveSmallCredit(generation uint64) {
	for current := rw.smallCredit.Load(); generation > current>>1; current = rw.smallCredit.Load() {
		if rw.smallCredit.CompareAndSwap(current, generation<<1|bulkSmallCreditReady) {
			return
		}
	}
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
	rw.smallCreditSeq++
	rw.scheduleSmallFrameCreditLocked()
}

// One worker per lane retries the latest generation. The sender can use RLPx
// while the control exchange is in progress.
func (rw *bulkStreamMsgRW) scheduleSmallFrameCreditLocked() {
	if rw.updatingCredit {
		return
	}
	rw.updatingCredit = true
	rw.sidecar.startWorker(rw.updateSmallFrameCredit)
}

func (rw *bulkStreamMsgRW) updateSmallFrameCredit() {
	dataStream := rw.stream.(interface {
		Context() context.Context
		StreamID() quic.StreamID
	})
	ctx, cancel := context.WithCancel(rw.conn.Context())
	defer cancel()
	stop := context.AfterFunc(dataStream.Context(), cancel)
	defer stop()
	var acknowledged uint64
	for {
		rw.grantMu.Lock()
		generation := rw.smallCreditSeq
		if rw.closed || ctx.Err() != nil || generation == acknowledged {
			rw.updatingCredit = false
			rw.grantMu.Unlock()
			return
		}
		rw.grantMu.Unlock()

		credit := bulkSmallFrameCredit{Stream: uint64(dataStream.StreamID()), Generation: generation}
		err := rw.sendSmallFrameCredit(ctx, credit)
		if err == nil || errors.Is(err, errBulkFrameRefused) {
			acknowledged = generation
			continue
		}
		rw.log.Debug("Bulk small frame credit update failed", "err", err)
		timer := time.NewTimer(bulkSmallCreditRetryDelay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
	}
}

func (rw *bulkStreamMsgRW) sendSmallFrameCredit(ctx context.Context, credit bulkSmallFrameCredit) error {
	ctx, cancel := context.WithTimeout(ctx, bulkAuthTimeout)
	defer cancel()
	stream, err := rw.conn.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeBulkAdmissionStream(stream); err != nil {
			// The exchange result determines whether the credit was acknowledged.
			rw.log.Debug("Bulk small frame credit stream close failed", "err", err)
		}
	}()
	return exchangeBulkAdmission(stream, bulkChannelHello{
		Version: bulkSidecarVersion,
		Channel: rw.channel,
		Credit:  &credit,
	})
}

func (s *bulkSession) acceptSmallFrameCredit(conn *quic.Conn, stream bulkFrameStream, hello bulkChannelHello) (err error) {
	defer func() {
		if closeErr := closeBulkAdmissionStream(stream); closeErr != nil {
			err = errors.Join(errBulkChannelAbandoned, err, closeErr)
		}
	}()
	generation := hello.Credit.Generation
	if conn == nil || hello.Frame != nil || hello.Small || generation == 0 || generation > math.MaxUint64>>1 {
		return errors.New("invalid bulk small frame credit")
	}
	rw := s.frameLane(conn, hello.Channel, hello.Credit.Stream)
	if rw != nil {
		rw.receiveSmallCredit(generation)
	}
	if err := writeBulkControl(stream, bulkAdmissionResult{Admitted: rw != nil}); err != nil {
		return errors.Join(errBulkChannelAbandoned, err)
	}
	return nil
}
