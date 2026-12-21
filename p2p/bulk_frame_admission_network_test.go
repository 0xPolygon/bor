package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"
)

type admissionTestPeer struct {
	peer *Peer
	rw   *routedMsgReadWriter
}

func newAdmissionTestServer(t *testing.T) (*Server, <-chan admissionTestPeer, <-chan []byte) {
	t.Helper()
	ready := make(chan admissionTestPeer, 1)
	received := make(chan []byte, 4)
	server := &Server{Config: Config{
		PrivateKey: newkey(), MaxPeers: 10, NoDiscovery: true, NoDial: true,
		ListenAddr: "127.0.0.1:0", EnableBulkSidecar: true, BulkListenAddr: "127.0.0.1:0",
	}}
	server.Protocols = []Protocol{{Name: "eth", Version: 68, Length: 17, Run: func(peer *Peer, primary MsgReadWriter) error {
		rw := NewMultiChannelRoutedMsgReadWriter(primary, func(uint64) string { return "eth-bulk" }).(*routedMsgReadWriter)
		defer rw.Close()
		ctx, cancel := context.WithTimeout(t.Context(), bulkConnectionSetupTimeout+bulkChannelOpenTimeout)
		defer cancel()
		lane, err := server.bulk.OpenChannelContext(ctx, peer, "eth-bulk")
		if err != nil {
			return err
		}
		rw.AttachBulkChannel("eth-bulk", lane)
		ready <- admissionTestPeer{peer, rw}
		for {
			msg, err := rw.ReadMsg()
			if err != nil {
				return err
			}
			payload, err := io.ReadAll(msg.Payload)
			if err != nil {
				return err
			}
			select {
			case received <- payload:
			case <-peer.Done():
				return io.EOF
			}
		}
	}}}
	require.NoError(t, server.Start())
	t.Cleanup(server.Stop)
	return server, ready, received
}

func TestBulkAdmissionPressurePreservesPeers(t *testing.T) {
	for _, scope := range []string{"peer", "node"} {
		t.Run(scope, func(t *testing.T) { testBulkAdmissionPressure(t, scope) })
	}
}

func testBulkAdmissionPressure(t *testing.T, scope string) {
	left, leftReady, leftReceived := newAdmissionTestServer(t)
	right, rightReady, rightReceived := newAdmissionTestServer(t)
	connectBulkLivePeers(t, left, right, true)
	lp, rp := <-leftReady, <-rightReady
	page := bytes.Repeat([]byte{42}, 2*bulkStreamReceiveWindow)
	for _, pair := range []struct {
		from admissionTestPeer
		to   <-chan []byte
	}{{lp, rightReceived}, {rp, leftReceived}} {
		require.NoError(t, pair.from.rw.WriteMsg(Msg{Code: 1, Size: uint32(len(page)), Payload: bytes.NewReader(page)}))
		require.Equal(t, page, <-pair.to)
	}
	occupied, size := right.bulkBuffers.global, int64(bulkNodeBufferLimit/2)
	if scope == "peer" {
		occupied, size = rp.rw.buffers.peer, bulkPeerBufferLimit/2
	}
	require.Eventually(t, func() bool { return occupied.TryAcquire(size) }, time.Second, time.Millisecond)
	release := sync.OnceFunc(func() { occupied.Release(size) })
	t.Cleanup(release)
	// A witness page must also fit the primary transport on refusal.
	fallback := make([]byte, 15<<20)
	_, err := rand.New(rand.NewSource(1)).Read(fallback)
	require.NoError(t, err)
	assertAdmissionDelivery(t, lp, rightReceived, fallback)
	counters := left.bulk.Status().Counters.Channels["eth-bulk"]
	require.EqualValues(t, 1, counters.WriteMessages)
	require.EqualValues(t, 1, counters.WriteFallback)
	for _, peer := range []admissionTestPeer{lp, rp} {
		require.True(t, peer.rw.HasBulk())
		require.NoError(t, peer.rw.terminalError())
		select {
		case <-peer.peer.Done():
			t.Fatal("receive admission pressure disconnected a peer")
		default:
		}
	}
	release()
	assertAdmissionDelivery(t, lp, rightReceived, []byte{7})
	counters = left.bulk.Status().Counters.Channels["eth-bulk"]
	require.EqualValues(t, 2, counters.WriteMessages)
	require.EqualValues(t, 1, counters.WriteFallback)
	for range 3 {
		assertAdmissionDelivery(t, lp, rightReceived, []byte{})
	}
}

func TestBulkAdmissionBothDirections(t *testing.T) {
	left, leftReady, leftReceived := newAdmissionTestServer(t)
	right, rightReady, rightReceived := newAdmissionTestServer(t)
	connectBulkLivePeers(t, left, right, true)
	lp, rp := <-leftReady, <-rightReady
	for _, server := range []*Server{left, right} {
		require.True(t, server.bulkBuffers.global.TryAcquire(bulkNodeBufferLimit/2))
		t.Cleanup(func() { server.bulkBuffers.global.Release(bulkNodeBufferLimit / 2) })
	}
	page := bytes.Repeat([]byte{42}, 2*bulkStreamReceiveWindow)
	results := make(chan error, 2)
	for _, sender := range []admissionTestPeer{lp, rp} {
		go func() {
			results <- sender.rw.WriteMsg(Msg{Code: 1, Size: uint32(len(page)), Payload: bytes.NewReader(page)})
		}()
	}
	for range 2 {
		require.NoError(t, <-results)
	}
	require.Equal(t, page, <-leftReceived)
	require.Equal(t, page, <-rightReceived)
	require.True(t, lp.rw.HasBulk())
	require.True(t, rp.rw.HasBulk())
}

func TestBulkSlowFramesPreserveOtherPeers(t *testing.T) {
	left, leftReady, leftReceived := newAdmissionTestServer(t)
	right, rightReady, rightReceived := newAdmissionTestServer(t)
	connectBulkLivePeers(t, left, right, true)
	lp, rp := <-leftReady, <-rightReady
	page := bytes.Repeat([]byte{42}, 2*bulkStreamReceiveWindow)
	assertAdmissionDelivery(t, lp, rightReceived, page)
	assertAdmissionDelivery(t, rp, leftReceived, page)
	for range (bulkNodeBufferLimit / 2) / bulkMaxMessageSize {
		slow, ready, _ := newAdmissionTestServer(t)
		connectBulkLivePeers(t, slow, right, true)
		remote := <-ready
		<-rightReady
		lane, _ := remote.rw.bulk("eth-bulk")
		raw := lane.rw.(*bulkStreamMsgRW)
		require.NoError(t, raw.requestFrame(Msg{Code: 1, Size: bulkMaxMessageSize}))
		var header [bulkFrameHeaderSize]byte
		binary.BigEndian.PutUint64(header[:8], 1)
		binary.BigEndian.PutUint32(header[8:], bulkMaxMessageSize)
		require.NoError(t, raw.stream.SetWriteDeadline(time.Now().Add(bulkMessageWriteTimeout)))
		_, err := raw.stream.Write(header[:])
		require.NoError(t, err)
		_, err = raw.stream.Write(make([]byte, bulkPayloadChunkSize))
		require.NoError(t, err)
	}
	require.False(t, right.bulkBuffers.global.TryAcquire(1))
	assertAdmissionDelivery(t, lp, rightReceived, page)
	// Keep the reservations occupied past the honest sender's write timeout.
	time.Sleep(bulkMessageWriteTimeout + time.Second)
	require.False(t, right.bulkBuffers.global.TryAcquire(1))
	assertAdmissionDelivery(t, lp, rightReceived, []byte{7})
	assertAdmissionDelivery(t, rp, leftReceived, []byte{8})
	require.True(t, lp.rw.HasBulk())
	require.True(t, rp.rw.HasBulk())
	require.Equal(t, 5, right.PeerCount())
}

func assertAdmissionDelivery(t *testing.T, sender admissionTestPeer, received <-chan []byte, page []byte) {
	t.Helper()
	start := time.Now()
	require.NoError(t, sender.rw.WriteMsg(Msg{Code: 1, Size: uint32(len(page)), Payload: bytes.NewReader(page)}))
	require.Less(t, time.Since(start), bulkMessageWriteTimeout)
	select {
	case got := <-received:
		require.Equal(t, page, got)
	case <-time.After(5 * time.Second):
		t.Fatal("frame was not delivered")
	}
}

func TestBulkFrameAdmissionStreamBinding(t *testing.T) {
	left, leftReady, _ := newAdmissionTestServer(t)
	right, rightReady, received := newAdmissionTestServer(t)
	connectBulkLivePeers(t, left, right, true)
	lp, rp := <-leftReady, <-rightReady
	lane, _ := lp.rw.bulk("eth-bulk")
	raw := lane.rw.(*bulkStreamMsgRW)
	ctx, cancel := context.WithTimeout(t.Context(), bulkAuthTimeout)
	defer cancel()
	stream, err := raw.conn.OpenStreamSync(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closeBulkAdmissionStream(stream) })
	request := &bulkFrameRequest{Stream: uint64(raw.stream.(*quic.Stream).StreamID()) + 4, Code: 1, Size: 4}
	require.NoError(t, writeBulkControl(stream, bulkChannelHello{Version: bulkSidecarVersion, Channel: "eth-bulk", Frame: request}))
	var result bulkAdmissionResult
	require.NoError(t, readBulkControl(stream, bulkChannelControlMaxSize, &result))
	require.False(t, result.Admitted)
	assertAdmissionDelivery(t, lp, received, []byte{7})
	require.True(t, rp.rw.HasBulk())
}

func TestBulkFrameAdmissionResponseFailure(t *testing.T) {
	left, leftReady, _ := newAdmissionTestServer(t)
	right, rightReady, received := newAdmissionTestServer(t)
	connectBulkLivePeers(t, left, right, true)
	lp, rp := <-leftReady, <-rightReady
	lane, _ := rp.rw.bulk("eth-bulk")
	raw := lane.rw.(*bulkStreamMsgRW)
	session := right.bulk.peerSession(rp.peer.Node(), rp.peer)
	request := bulkChannelHello{Version: bulkSidecarVersion, Channel: "eth-bulk",
		Frame: &bulkFrameRequest{Stream: uint64(raw.stream.(*quic.Stream).StreamID()), Code: 1, Size: 4}}
	for _, size := range []uint32{bulkMaxMessageSize + 1, 4} {
		request.Frame.Size = size
		failed := errors.New("cannot write admission response")
		control := &writeTestStream{deadlineErr: failed}
		err := session.acceptFrameRequest(raw.conn, control, request)
		if size > bulkMaxMessageSize {
			require.ErrorContains(t, err, "invalid bulk frame admission")
		} else {
			require.ErrorIs(t, err, failed)
			require.ErrorIs(t, err, errBulkChannelAbandoned)
		}
		require.True(t, control.closed)
		assertBulkBudgetAvailable(t, rp.rw.buffers, bulkPeerBufferLimit/2)
	}
	assertAdmissionDelivery(t, lp, received, []byte{7})
}

func TestBulkFrameAdmissionConnectionClose(t *testing.T) {
	left, leftReady, _ := newAdmissionTestServer(t)
	right, rightReady, _ := newAdmissionTestServer(t)
	connectBulkLivePeers(t, left, right, true)
	lp, rp := <-leftReady, <-rightReady
	lane, ok := lp.rw.bulk("eth-bulk")
	require.True(t, ok)
	raw := lane.rw.(*bulkStreamMsgRW)
	msg := Msg{Code: 1, Size: bulkMaxMessageSize}
	require.NoError(t, raw.requestFrame(msg))
	require.False(t, rp.rw.buffers.tryAcquire(1))
	require.NoError(t, raw.conn.CloseWithError(bulkSidecarCloseErrorCode, "test complete"))
	require.Error(t, raw.requestFrame(msg))
	require.Eventually(t, func() bool { return !rp.rw.HasBulk() }, time.Second, time.Millisecond)
	assertBulkBudgetAvailable(t, rp.rw.buffers, bulkMaxMessageSize)
}

func TestBulkFrameRequiresAdmission(t *testing.T) {
	for _, admitted := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "different header"}[admitted], func(t *testing.T) {
			left, leftReady, leftReceived := newAdmissionTestServer(t)
			right, rightReady, rightReceived := newAdmissionTestServer(t)
			connectBulkLivePeers(t, left, right, true)
			lp, rp := <-leftReady, <-rightReady
			assertAdmissionDelivery(t, lp, rightReceived, []byte{1})
			assertAdmissionDelivery(t, rp, leftReceived, []byte{2})
			lane, _ := lp.rw.bulk("eth-bulk")
			raw := lane.rw.(*bulkStreamMsgRW)
			if admitted {
				require.NoError(t, raw.requestFrame(Msg{Code: 1, Size: 4}))
			}
			var header [bulkFrameHeaderSize]byte
			binary.BigEndian.PutUint64(header[:8], 2)
			binary.BigEndian.PutUint32(header[8:], 4)
			require.NoError(t, raw.stream.SetWriteDeadline(time.Now().Add(bulkMessageWriteTimeout)))
			_, err := raw.stream.Write(header[:])
			require.NoError(t, err)
			select {
			case <-rp.peer.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("unadmitted frame was not rejected")
			}
			require.Empty(t, rightReceived)
		})
	}
}
