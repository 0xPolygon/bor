package p2p

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/quic-go/quic-go"
)

const (
	bulkEndpointRefreshInterval  = time.Second
	bulkConnectionAttempts       = 2
	bulkConnectionAttemptTimeout = bulkDialTimeout + bulkAuthTimeout
	bulkConnectionRetryDelay     = 100 * time.Millisecond
	// Allow both preferred attempts, a refusal wait, and a full reverse dial.
	bulkConnectionSetupTimeout = (bulkConnectionAttempts+2)*bulkConnectionAttemptTimeout + 2*bulkConnectionRetryDelay
)

// Wait for the preferred dial before trying or retrying the reverse direction.
// Tests shorten this delay; admission arbitration remains the same.
var bulkFallbackGrace = bulkConnectionAttemptTimeout

func (s *bulkSession) ensureConn(ctx context.Context) (*quic.Conn, error) {
	// Connection setup has its own budget; the lane's five-second window starts
	// only after it succeeds. A failed shared attempt leaves one bounded retry.
	ctx, cancel := context.WithTimeout(ctx, bulkConnectionSetupTimeout)
	defer cancel()
	var err error
	for attempt := 0; attempt < bulkConnectionAttempts; attempt++ {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		var conn *quic.Conn
		conn, err = s.connectOnce(ctx)
		if err == nil {
			return conn, nil
		}
		if attempt+1 < bulkConnectionAttempts {
			if retryErr := s.waitConnectionRetry(ctx); retryErr != nil {
				return nil, retryErr
			}
		}
	}
	// Outgoing failures still leave the reverse direction available.
	return s.waitIncomingConn(ctx)
}

// Discovery may learn the signed endpoint after RLPx connects. Waiting for it
// neither spends a dial attempt nor prevents the other peer from dialing us.
func (s *bulkSession) dialWhenReady(ctx context.Context) (*quic.Conn, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s.endpointAvailable() {
			conn, err := s.startDial(ctx)
			if !errors.Is(err, errBulkSidecarNoQUIC) {
				return conn, err
			}
		}
		wait, cancel := context.WithTimeout(ctx, bulkEndpointRefreshInterval)
		conn, err := s.waitIncomingConn(wait)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			return conn, err
		}
	}
}

// Share the discovery lookup rate across all concurrently opening lanes.
func (s *bulkSession) endpointAvailable() bool {
	s.lock.Lock()
	remote := s.remote
	if remote == nil || s.closed {
		s.lock.Unlock()
		return false
	}
	_, known := remote.QUICEndpoint()
	if known || time.Now().Before(s.nextLookup) {
		s.lock.Unlock()
		return known
	}
	s.nextLookup = time.Now().Add(bulkEndpointRefreshInterval)
	s.lock.Unlock()
	_, known = s.refreshRecord(s.sidecar.peerRecord(remote)).QUICEndpoint()
	return known
}

// A zero grace must not turn refused dials into a busy loop.
func (s *bulkSession) waitRefusedRetry(ctx context.Context) error {
	s.lock.Lock()
	if s.closed {
		s.lock.Unlock()
		return io.EOF
	}
	ready := s.connReadyLocked()
	s.lock.Unlock()
	delay := bulkFallbackGrace
	if delay < bulkConnectionRetryDelay {
		delay = bulkConnectionRetryDelay
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.sidecar.closeCh:
		return io.EOF
	case <-ready:
	case <-timer.C:
	}
	return nil
}

func (s *bulkSession) waitConnectionRetry(ctx context.Context) error {
	s.lock.Lock()
	if s.closed {
		s.lock.Unlock()
		return io.EOF
	}
	ready := s.connReadyLocked()
	s.lock.Unlock()
	timer := time.NewTimer(bulkConnectionRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.sidecar.closeCh:
		return io.EOF
	case <-ready:
	case <-timer.C:
	}
	return nil
}
