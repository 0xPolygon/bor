package p2p

import (
	"bytes"
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBulkBufferAdmissionKeepsPeer(t *testing.T) {
	for _, scope := range []string{"peer", "node"} {
		t.Run(scope, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testBulkBufferAdmissionKeepsPeer(t, scope) })
		})
	}
}

func testBulkBufferAdmissionKeepsPeer(t *testing.T, scope string) {
	budget := testBulkBudget(2*bulkPayloadChunkSize, 2*bulkPayloadChunkSize)
	occupied := budget.peer
	if scope == "node" {
		occupied = budget.global
	}
	require.True(t, occupied.TryAcquire(bulkPayloadChunkSize))
	bulk := newCountedRoutedRW()
	ready := make(chan *routedMsgReadWriter, 1)
	received := make(chan []byte, 1)
	closePeer, _, peer, _ := testPeer([]Protocol{{Name: "eth", Length: 3, Run: func(peer *Peer, primary MsgReadWriter) error {
		rw := NewChannelRoutedMsgReadWriter(primary, bulk, "bulk", func(uint64) bool { return true }).(*routedMsgReadWriter)
		defer rw.Close()
		rw.buffers = budget
		if err := rw.WriteMsg(Msg{Code: 1}); err != nil {
			return err
		}
		ready <- rw
		msg, err := rw.ReadMsg()
		if err != nil {
			return err
		}
		payload, err := io.ReadAll(msg.Payload)
		if err != nil {
			return err
		}
		received <- payload
		<-peer.Done()
		return io.EOF
	}}})
	defer closePeer()
	rw := <-ready
	payload := bytes.Repeat([]byte{42}, bulkPayloadChunkSize+1)
	bulk.results <- scriptedResult{msg: Msg{Code: 2, Size: uint32(len(payload)), Payload: bytes.NewReader(payload)}}
	synctest.Wait()
	time.Sleep(6 * time.Second)
	synctest.Wait()
	require.True(t, rw.HasBulk(), "local admission pressure must preserve the established lane")
	require.NoError(t, rw.terminalError())
	select {
	case <-peer.Done():
		t.Fatal("local admission pressure disconnected the peer")
	default:
	}
	occupied.Release(bulkPayloadChunkSize)
	require.Equal(t, payload, <-received)
	require.NoError(t, rw.WriteMsg(Msg{Code: 1}))
	synctest.Wait()
	assertBulkBudgetAvailable(t, budget, 2*bulkPayloadChunkSize)
}

func TestBulkBufferConcurrentFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := testBulkBudget(2*bulkPayloadChunkSize, 3*bulkPayloadChunkSize)
		start := make(chan struct{})
		done := make(chan *bulkBufferedPayload, 3)
		page := bytes.Repeat([]byte{42}, 2*bulkPayloadChunkSize)
		for range cap(done) {
			budget := testBulkBudget(2*bulkPayloadChunkSize, 3*bulkPayloadChunkSize)
			budget.global = shared.global
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			go func() {
				<-start
				_, err := writer.Write(page)
				require.NoError(t, err)
			}()
			go func() {
				frame, err := budget.readPayload(t.Context(), Msg{Size: uint32(len(page)), Payload: reader})
				require.NoError(t, err)
				done <- frame
			}()
		}
		synctest.Wait()
		close(start)
		for range cap(done) {
			frame := <-done
			got, err := io.ReadAll(frame)
			require.NoError(t, err)
			require.Equal(t, page, got)
			frame.release()
		}
		synctest.Wait()
		require.True(t, shared.global.TryAcquire(3*bulkPayloadChunkSize))
		shared.global.Release(3 * bulkPayloadChunkSize)
	})
}

func TestBulkBufferEmptyFrameDuringAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := testBulkBudget(4, 4)
		require.NoError(t, budget.acquire(t.Context(), 4))
		defer budget.release(4)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waiting := make(chan error, 1)
		go func() { waiting <- budget.acquire(ctx, 1) }()
		synctest.Wait()
		frame, err := budget.readPayload(t.Context(), Msg{})
		require.NoError(t, err)
		defer frame.release()
		payload, err := io.ReadAll(frame)
		require.NoError(t, err)
		require.Empty(t, payload)
		cancel()
		require.ErrorIs(t, <-waiting, context.Canceled)
	})
}
