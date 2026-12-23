package p2p

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"
)

func TestBulkChannelPendingAckDoesNotBlockNext(t *testing.T) {
	left, right, lp, rp := channelReadyTestServers(t)
	sender := left.bulk.peerSession(lp.Node(), lp)
	conn, err := sender.ensureConn(t.Context())
	require.NoError(t, err)
	stream, err := conn.OpenStreamSync(t.Context())
	require.NoError(t, err)
	require.NoError(t, writeBulkControl(stream, bulkChannelHello{Version: bulkSidecarVersion, Channel: "eth-bulk"}))
	receiver := right.bulk.peerSession(rp.Node(), rp)
	require.Eventually(t, func() bool {
		_, exists := receiver.getChannel("eth-bulk")
		return exists
	}, time.Second, time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	opened := make(chan error, 1)
	go func() {
		_, err := left.bulk.OpenChannelContext(ctx, lp, "eth-control")
		opened <- err
	}()
	_, err = right.bulk.OpenChannelContext(ctx, rp, "eth-control")
	require.NoError(t, err, "a pending acknowledgement must not block another lane")
	require.NoError(t, <-opened)
	stream.CancelRead(quic.StreamErrorCode(bulkSidecarCloseErrorCode))
	stream.CancelWrite(quic.StreamErrorCode(bulkSidecarCloseErrorCode))
	require.Eventually(t, func() bool {
		_, exists := receiver.getChannel("eth-bulk")
		return !exists
	}, time.Second, time.Millisecond)
	require.NoError(t, conn.Context().Err())
}

func TestBulkChannelHandshakeIsolation(t *testing.T) {
	for _, failure := range []string{"reset", "eof", "duplicate"} {
		t.Run(failure, func(t *testing.T) {
			left, right, lp, rp := channelReadyTestServers(t)
			send, receive := openTestBulkChannel(t, left, right, lp, rp, "eth-control")
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			conn, err := left.bulk.peerSession(lp.Node(), lp).ensureConn(ctx)
			require.NoError(t, err)
			stream, err := conn.OpenStreamSync(ctx)
			require.NoError(t, err)
			switch failure {
			case "reset":
				_, err = stream.Write([]byte{0})
				require.NoError(t, err)
				stream.CancelWrite(1)
			case "eof":
				require.NoError(t, stream.Close())
			case "duplicate":
				require.NoError(t, writeBulkControl(stream, bulkChannelHello{Version: bulkSidecarVersion, Channel: "eth-control"}))
			}
			require.NoError(t, stream.SetReadDeadline(time.Now().Add(time.Second)))
			_, err = stream.Read(make([]byte, 1))
			require.Error(t, err)
			require.False(t, isTimeoutError(err))
			require.NoError(t, conn.Context().Err())
			require.NoError(t, SendItems(send, 5, uint64(42)))
			require.NoError(t, ExpectMsg(receive, 5, []uint64{42}))
		})
	}
}

func TestBulkChannelHandshakeInvalidVersion(t *testing.T) {
	left, _, lp, _ := channelReadyTestServers(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := left.bulk.peerSession(lp.Node(), lp).ensureConn(ctx)
	require.NoError(t, err)
	stream, err := conn.OpenStreamSync(ctx)
	require.NoError(t, err)
	// A protocol violation must still end the session, even though a reset
	// during a valid hello only abandons its own lane.
	require.NoError(t, writeBulkControl(stream, bulkChannelHello{Version: bulkSidecarVersion + 1, Channel: "eth-control"}))
	select {
	case <-conn.Context().Done():
		var appErr *quic.ApplicationError
		require.ErrorAs(t, context.Cause(conn.Context()), &appErr)
		require.Equal(t, bulkSidecarProtocolError, appErr.ErrorCode)
	case <-ctx.Done():
		t.Fatal("invalid channel version left the session open")
	}
}

func TestBulkChannelConcurrentRegistration(t *testing.T) {
	session := newHelloTestSession()
	var workers sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			results <- session.storeChannel(nil, "eth-bulk", &closeTrackingRW{closed: make(chan struct{})}, false)
		}()
	}
	workers.Wait()
	first, second := <-results, <-results
	if first == nil {
		require.ErrorContains(t, second, "duplicate bulk channel")
	} else {
		require.ErrorContains(t, first, "duplicate bulk channel")
		require.NoError(t, second)
	}
	require.Len(t, session.channels, 1)
}
