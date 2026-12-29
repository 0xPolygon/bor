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

	"github.com/ethereum/go-ethereum/log"
)

type admissionTestPeer struct {
	peer *Peer
	rw   *routedMsgReadWriter
}

func newAdmissionTestServer(t *testing.T) (*Server, <-chan admissionTestPeer, <-chan []byte) {
	t.Helper()
	return newAdmissionTestServerWithReadGate(t, nil)
}

func newAdmissionTestServerWithReadGate(t *testing.T, readGate <-chan struct{}) (*Server, <-chan admissionTestPeer, <-chan []byte) {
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
			if readGate != nil {
				select {
				case <-readGate:
				case <-peer.Done():
					return io.EOF
				}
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
	occupied, size := right.bulkBuffers.global, int64(bulkNodeBufferLimit/2-bulkSmallFrameSize)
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
		const size = bulkNodeBufferLimit/2 - bulkSmallFrameSize
		require.True(t, server.bulkBuffers.global.TryAcquire(size))
		t.Cleanup(func() { server.bulkBuffers.global.Release(size) })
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
		const size = bulkMaxMessageSize - 2*bulkSmallFrameSize
		require.NoError(t, raw.requestFrame(Msg{Code: 1, Size: size}))
		var header [bulkFrameHeaderSize]byte
		binary.BigEndian.PutUint64(header[:8], 1)
		binary.BigEndian.PutUint32(header[8:], size)
		require.NoError(t, raw.stream.SetWriteDeadline(time.Now().Add(bulkMessageWriteTimeout)))
		_, err := raw.stream.Write(header[:])
		require.NoError(t, err)
		_, err = raw.stream.Write(make([]byte, bulkPayloadChunkSize))
		require.NoError(t, err)
	}
	require.False(t, right.bulkBuffers.global.TryAcquire(int64(len(page))))
	assertAdmissionDelivery(t, lp, rightReceived, page)
	// Keep the reservations occupied past the honest sender's write timeout.
	time.Sleep(bulkMessageWriteTimeout + time.Second)
	require.False(t, right.bulkBuffers.global.TryAcquire(int64(len(page))))
	assertAdmissionDelivery(t, lp, rightReceived, page)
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
	request := &bulkFrameRequest{Stream: uint64(raw.stream.(*quic.Stream).StreamID()) + 4, Code: 1, Size: bulkSmallFrameSize + 1}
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
		Frame: &bulkFrameRequest{Stream: uint64(raw.stream.(*quic.Stream).StreamID()), Code: 1, Size: bulkSmallFrameSize + 1}}
	for _, size := range []uint32{bulkMaxMessageSize + 1, bulkSmallFrameSize, bulkSmallFrameSize + 1} {
		request.Frame.Size = size
		failed := errors.New("cannot write admission response")
		control := &writeTestStream{deadlineErr: failed}
		err := session.acceptFrameRequest(raw.conn, control, request)
		if size > bulkMaxMessageSize || size <= bulkSmallFrameSize {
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
				require.NoError(t, raw.requestFrame(Msg{Code: 1, Size: bulkSmallFrameSize + 1}))
			}
			var header [bulkFrameHeaderSize]byte
			binary.BigEndian.PutUint64(header[:8], 2)
			binary.BigEndian.PutUint32(header[8:], bulkSmallFrameSize+1)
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

func TestBulkSmallFrameCredit(t *testing.T) {
	left, leftReady, _ := newAdmissionTestServer(t)
	readGate := make(chan struct{}, 1)
	right, rightReady, received := newAdmissionTestServerWithReadGate(t, readGate)
	connectBulkLivePeers(t, left, right, true)
	lp, rp := <-leftReady, <-rightReady
	lane, ok := lp.rw.bulk("eth-bulk")
	require.True(t, ok)
	raw := lane.rw.(*bulkStreamMsgRW)
	require.NotZero(t, raw.smallCredit.Load()&bulkSmallCreditReady)

	openStreamID := func() quic.StreamID {
		ctx, cancel := context.WithTimeout(t.Context(), bulkAuthTimeout)
		defer cancel()
		stream, err := raw.conn.OpenStreamSync(ctx)
		require.NoError(t, err)
		require.NoError(t, closeBulkAdmissionStream(stream))
		return stream.StreamID()
	}

	page := bytes.Repeat([]byte{42}, bulkSmallFrameSize)
	before := openStreamID()
	require.NoError(t, lp.rw.WriteMsg(Msg{Code: 1, Size: uint32(len(page)), Payload: bytes.NewReader(page)}))
	require.Equal(t, before+4, openStreamID(), "small frame opened an admission stream")
	require.EqualValues(t, 2, raw.smallCredit.Load(), "buffered frame still owns the credit")

	// Receiver admission must also refuse while a small frame holds the lane.
	inbound, ok := rp.rw.bulk("eth-bulk")
	require.True(t, ok)
	receiving := inbound.rw.(*bulkStreamMsgRW)
	require.Eventually(t, func() bool {
		receiving.grantMu.Lock()
		defer receiving.grantMu.Unlock()
		return receiving.smallGrant.claimed
	}, time.Second, time.Millisecond)
	require.Nil(t, receiving.reserveFrame(bulkFrameRequest{Code: 1, Size: bulkSmallFrameSize + 1}))

	// A credit for a different stream cannot replenish the active lane.
	control := &writeTestStream{closeErr: io.ErrClosedPipe}
	session := left.bulk.peerSession(lp.peer.Node(), lp.peer)
	otherID := uint64(raw.stream.(*quic.Stream).StreamID()) + 4
	update := bulkChannelHello{Channel: "eth-bulk", Credit: &bulkSmallFrameCredit{Stream: otherID, Generation: 2}}
	err := session.acceptSmallFrameCredit(raw.conn, control, update)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorIs(t, err, errBulkChannelAbandoned)
	require.EqualValues(t, 2, raw.smallCredit.Load())
	update.Small = true
	require.ErrorContains(t, session.acceptSmallFrameCredit(raw.conn, control, update), "invalid bulk small frame credit")

	// A second message uses RLPx while the handler holds the QUIC frame.
	require.NoError(t, lp.rw.WriteMsg(Msg{Code: 1, Size: 1, Payload: bytes.NewReader([]byte{7})}))
	large := make([]byte, bulkSmallFrameSize+1)
	before = openStreamID()
	require.NoError(t, lp.rw.WriteMsg(Msg{Code: 1, Size: uint32(len(large)), Payload: bytes.NewReader(large)}))
	require.Equal(t, before+4, openStreamID(), "large frame asked for admission while a small frame was pending")
	counters := left.bulk.Status().Counters.Channels["eth-bulk"]
	require.EqualValues(t, 1, counters.WriteMessages)
	require.EqualValues(t, 2, counters.WriteFallback)
	require.True(t, lp.rw.HasBulk())

	var delivered [][]byte
	for range 3 {
		readGate <- struct{}{}
		delivered = append(delivered, <-received)
	}
	require.ElementsMatch(t, [][]byte{page, {7}, large}, delivered)
	require.Eventually(t, func() bool { return raw.smallCredit.Load()&bulkSmallCreditReady != 0 }, time.Second, time.Millisecond)

	readGate <- struct{}{}
	assertAdmissionDelivery(t, lp, received, []byte{})
	require.Eventually(t, func() bool { return raw.smallCredit.Load()&bulkSmallCreditReady != 0 }, time.Second, time.Millisecond)

	before = openStreamID()
	readGate <- struct{}{}
	assertAdmissionDelivery(t, lp, received, make([]byte, bulkSmallFrameSize+1))
	require.Equal(t, before+8, openStreamID(), "large frame skipped explicit admission")

	// A busy writer cannot force a small frame to wait for an admission RTT.
	raw.write.Lock()
	defer raw.write.Unlock()
	require.ErrorIs(t, raw.WriteMsg(Msg{Code: 1}), errBulkFrameRefused)
	require.NotZero(t, raw.smallCredit.Load()&bulkSmallCreditReady)

	require.NoError(t, raw.conn.CloseWithError(bulkSidecarCloseErrorCode, "test complete"))
	require.Error(t, raw.sendSmallFrameCredit(t.Context(), bulkSmallFrameCredit{Generation: 1}))
	require.Eventually(t, func() bool { return !rp.rw.HasBulk() }, time.Second, time.Millisecond)
	assertBulkBudgetAvailable(t, rp.rw.buffers, bulkPeerBufferLimit/2)
}

func TestBulkSmallFrameCreditBudget(t *testing.T) {
	pool := newBulkBufferPool()
	budget := pool.newBudget()
	const credits = bulkNodeSmallFrameLimit / bulkSmallFrameSize
	for range credits {
		require.True(t, budget.tryAcquireSmall())
	}
	other := pool.newBudget()
	require.False(t, other.tryAcquireSmall())
	budget.releaseSmall()
	require.True(t, other.tryAcquireSmall())
	other.releaseSmall()
	require.True(t, budget.tryAcquire(bulkMaxMessageSize))
	require.False(t, budget.tryAcquireWrite(bulkMaxMessageSize))
	budget.release(bulkMaxMessageSize)
	for range credits - 1 {
		budget.releaseSmall()
	}
	assertBulkBudgetAvailable(t, budget, bulkPeerBufferLimit/2)

	for _, limit := range []struct {
		take func(int64) bool
		give func(int64)
		size int64
	}{
		{budget.total.TryAcquire, budget.total.Release, bulkPeerBufferLimit},
		{budget.global.TryAcquire, budget.global.Release, bulkNodeBufferLimit / 2},
	} {
		require.True(t, limit.take(limit.size))
		require.False(t, budget.tryAcquireSmall())
		limit.give(limit.size)
		require.True(t, pool.smallGlobal.TryAcquire(bulkNodeSmallFrameLimit))
		pool.smallGlobal.Release(bulkNodeSmallFrameLimit)
	}
}

func TestBulkSmallFrameCreditRecoversAfterPressure(t *testing.T) {
	left, leftReady, _ := newAdmissionTestServer(t)
	right, rightReady, received := newAdmissionTestServer(t)
	credits := right.bulkBuffers.smallGlobal
	require.True(t, credits.TryAcquire(bulkNodeSmallFrameLimit))
	release := sync.OnceFunc(func() { credits.Release(bulkNodeSmallFrameLimit) })
	defer release()

	connectBulkLivePeers(t, left, right, true)
	lp, rp := <-leftReady, <-rightReady
	lane, ok := lp.rw.bulk("eth-bulk")
	require.True(t, ok)
	raw := lane.rw.(*bulkStreamMsgRW)
	require.Zero(t, raw.smallCredit.Load())
	assertAdmissionDelivery(t, lp, received, []byte{1})
	require.Zero(t, raw.smallCredit.Load())

	release()
	large := make([]byte, bulkSmallFrameSize+1)
	require.NoError(t, lp.rw.primary.WriteMsg(Msg{Code: 1, Size: uint32(len(large)), Payload: bytes.NewReader(large)}))
	select {
	case got := <-received:
		require.Equal(t, large, got)
	case <-time.After(5 * time.Second):
		t.Fatal("primary frame was not delivered")
	}
	inbound, ok := rp.rw.bulk("eth-bulk")
	require.True(t, ok)
	receiving := inbound.rw.(*bulkStreamMsgRW)
	receiving.grantMu.Lock()
	reserved := receiving.smallGrant != nil
	receiving.grantMu.Unlock()
	require.False(t, reserved, "large primary frame must not reserve a small credit")

	assertAdmissionDelivery(t, lp, received, make([]byte, bulkSmallFrameSize))
	require.Eventually(t, func() bool { return raw.smallCredit.Load()&bulkSmallCreditReady != 0 }, time.Second, time.Millisecond)
	assertAdmissionDelivery(t, lp, received, []byte{3})

	counters := left.bulk.Status().Counters.Channels["eth-bulk"]
	require.EqualValues(t, 2, counters.WriteFallback)
	require.EqualValues(t, 1, counters.WriteMessages)
	require.True(t, lp.rw.HasBulk())
}

func TestBulkAdmissionTransportFailureFallback(t *testing.T) {
	for _, test := range []struct {
		name    string
		sent    bool
		raw     bool
		timeout bool
		reset   bool
		size    uint32
	}{
		{name: "unused lane", size: bulkSmallFrameSize + 1},
		{name: "earlier routed write", sent: true, size: bulkSmallFrameSize + 1},
		{name: "earlier write awaiting routed bookkeeping", sent: true, raw: true, size: bulkSmallFrameSize + 1},
		{name: "missing small credit on failed connection", sent: true, raw: true, size: 1},
		{name: "control stream timeout on live connection", sent: true, timeout: true, size: bulkSmallFrameSize + 1},
		{name: "reset data stream on live connection", sent: true, raw: true, reset: true, size: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			left, right, lp, rp := channelReadyTestServers(t)
			sender, receiver := openTestBulkChannel(t, left, right, lp, rp, "eth-bulk")
			raw := sender.(*bulkStreamMsgRW)

			primary := &recordingPrimary{stressMsgRW: newStressMsgRW()}
			routed := NewMultiChannelRoutedMsgReadWriter(primary, func(uint64) string { return "eth-bulk" }).(*routedMsgReadWriter)
			t.Cleanup(func() { require.NoError(t, routed.Close()) })
			// Delay read-side retirement so WriteMsg observes the failed transport first.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			require.NotNil(t, routed.setBulkChannels([]string{"eth-bulk"}, raw, ctx.Done(), cancel))
			page := bytes.Repeat([]byte{42}, int(test.size))
			message := func() Msg {
				return Msg{Code: 1, Size: test.size, Payload: bytes.NewReader(page)}
			}
			if test.sent {
				writer := MsgWriter(routed)
				if test.raw {
					writer = raw
				}
				require.NoError(t, writer.WriteMsg(message()))
			}
			if test.timeout {
				// Hold admission lookup so only the new control exchange times out.
				session := right.bulk.peerSession(rp.Node(), rp)
				session.lock.Lock()
				unlock := sync.OnceFunc(session.lock.Unlock)
				defer unlock()
				require.NoError(t, routed.WriteMsg(message()))
				unlock()

				require.Equal(t, [][]byte{page}, primary.payloads)
				require.True(t, routed.HasBulk())
				require.NoError(t, routed.terminalError())
				// The preceding frame on the data stream was preserved, and
				// the same lane can still admit another large frame.
				msg, err := receiver.ReadMsg()
				require.NoError(t, err)
				require.NoError(t, msg.Discard())
				require.NoError(t, routed.WriteMsg(message()))
				msg, err = receiver.ReadMsg()
				require.NoError(t, err)
				require.NoError(t, msg.Discard())
				require.Equal(t, [][]byte{page}, primary.payloads)
				return
			}
			if test.reset {
				raw.stream.(*quic.Stream).CancelWrite(quic.StreamErrorCode(bulkSidecarCloseErrorCode))
				require.NoError(t, raw.conn.Context().Err())
			} else {
				require.NoError(t, raw.conn.CloseWithError(bulkSidecarCloseErrorCode, "test connection closed"))
			}
			err := routed.WriteMsg(message())

			require.False(t, routed.HasBulk(), "a transport failure must retire the lane")
			if !test.sent {
				require.NoError(t, err)
				require.Equal(t, [][]byte{page}, primary.payloads)
				require.NoError(t, routed.terminalError())
				return
			}
			var failure *bulkWriteError
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.committed)
			require.NotErrorIs(t, err, errBulkFrameRefused)
			require.Empty(t, primary.payloads, "a lane with uncertain delivery must not fall back")
			waitRoutedClosed(t, routed.Done())
		})
	}
}

type creditUpdateTestLog struct {
	log.Logger
	failed chan struct{}
}

func (l *creditUpdateTestLog) Debug(msg string, fields ...any) {
	if msg == "Bulk small frame credit update failed" {
		select {
		case l.failed <- struct{}{}:
		default:
		}
	}
	l.Logger.Debug(msg, fields...)
}

func TestBulkSmallFrameCreditRetriesAfterTimeout(t *testing.T) {
	left, right, lp, rp := channelReadyTestServers(t)
	sender, receiver := openTestBulkChannel(t, left, right, lp, rp, "eth-bulk")
	outbound, inbound := sender.(*bulkStreamMsgRW), receiver.(*bulkStreamMsgRW)
	failed := make(chan struct{}, 1)
	inbound.log = &creditUpdateTestLog{Logger: log.New(), failed: failed}
	probe := func() quic.StreamID {
		t.Helper()
		stream, err := inbound.conn.OpenStream()
		require.NoError(t, err)
		require.NoError(t, closeBulkAdmissionStream(stream))
		return stream.StreamID()
	}
	require.NoError(t, SendItems(sender, 1, uint64(42)))
	msg, err := receiver.ReadMsg()
	require.NoError(t, err)

	before := probe()
	session := left.bulk.peerSession(lp.Node(), lp)
	session.lock.Lock()
	unlock := sync.OnceFunc(session.lock.Unlock)
	defer unlock()
	require.NoError(t, msg.Discard())
	select {
	case <-failed:
	case <-time.After(bulkAuthTimeout + time.Second):
		t.Fatal("credit exchange did not time out while the remote handler was held")
	}
	require.EqualValues(t, 2, outbound.smallCredit.Load(), "first credit remains spent")
	unlock()

	require.Eventually(t, func() bool {
		inbound.grantMu.Lock()
		defer inbound.grantMu.Unlock()
		return !inbound.updatingCredit && outbound.smallCredit.Load() == 5
	}, bulkAuthTimeout+2*bulkSmallCreditRetryDelay, time.Millisecond)
	require.GreaterOrEqual(t, probe(), before+12, "the acknowledged credit must have been retried")
	require.NoError(t, SendItems(sender, 1, uint64(43)))
	require.NoError(t, ExpectMsg(receiver, 1, []uint64{43}))
}
