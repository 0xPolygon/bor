package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/log"
)

func TestBulkStalledPayloadsReleaseAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newBulkBufferPool()
		var header [bulkFrameHeaderSize]byte
		binary.BigEndian.PutUint32(header[8:], bulkMaxMessageSize)
		for range (bulkNodeBufferLimit / 2) / bulkMaxMessageSize {
			budget := pool.newBudget()
			sender, receiver := net.Pipe()
			defer sender.Close()
			rw := NewMultiChannelRoutedMsgReadWriter(newCountedRoutedRW(), func(uint64) string { return "bulk" }).(*routedMsgReadWriter)
			defer rw.Close()
			rw.buffers = budget
			rw.AttachBulkChannel("bulk", &bulkStreamMsgRW{stream: receiver, log: log.New()})
			_, err := sender.Write(header[:])
			require.NoError(t, err)
		}
		synctest.Wait()
		require.False(t, pool.global.TryAcquire(1))
		other, lane := newBudgetRoutedRW(t, pool.newBudget())
		defer other.Close()
		lane.PushMsg(2)
		time.Sleep(bulkMessageReadTimeout)
		synctest.Wait()
		require.True(t, other.HasBulk())
		msg := readRoutedTestMessage(t, other)
		require.NoError(t, msg.Discard())
		synctest.Wait()
		require.True(t, pool.global.TryAcquire(bulkNodeBufferLimit/2))
		pool.global.Release(bulkNodeBufferLimit / 2)
	})
}

func TestBulkLargeFrameProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, receiver := net.Pipe()
		defer sender.Close()
		defer receiver.Close()
		out := &bulkStreamMsgRW{stream: sender, log: log.New()}
		in := &bulkStreamMsgRW{stream: receiver, log: log.New()}
		page := bytes.Repeat([]byte{42}, 15<<20)
		done := make(chan error, 1)
		go func() {
			done <- out.WriteMsg(Msg{Size: uint32(len(page)), Payload: bytes.NewReader(page)})
		}()
		msg, err := in.ReadMsg()
		require.NoError(t, err)
		start := time.Now()
		buf := make([]byte, 125000)
		for remaining := page; len(remaining) > 0; {
			time.Sleep(time.Second)
			chunk := buf[:min(len(remaining), len(buf))]
			_, err := io.ReadFull(msg.Payload, chunk)
			require.NoError(t, err)
			require.Equal(t, remaining[:len(chunk)], chunk)
			remaining = remaining[len(chunk):]
		}
		require.NoError(t, <-done)
		require.Greater(t, time.Since(start), 2*time.Minute)
	})
}

func TestBulkStalledLargeWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender, receiver := net.Pipe()
		defer sender.Close()
		defer receiver.Close()
		out := &bulkStreamMsgRW{stream: sender, log: log.New()}
		result := make(chan error, 1)
		go func() {
			result <- out.WriteMsg(Msg{Size: bulkMaxMessageSize, Payload: bytes.NewReader(make([]byte, bulkMaxMessageSize))})
		}()
		_, err := io.ReadFull(receiver, make([]byte, bulkFrameHeaderSize))
		require.NoError(t, err)
		start := time.Now()
		err = <-result
		require.True(t, isTimeoutError(err))
		require.Equal(t, bulkMessageWriteTimeout, time.Since(start))
		var frameErr *bulkWriteError
		require.ErrorAs(t, err, &frameErr)
		require.True(t, frameErr.committed)
	})
}

func TestBulkPayloadAdmissionCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := testBulkBudget(2*bulkPayloadChunkSize, bulkPayloadChunkSize)
		page := bytes.Repeat([]byte{1}, bulkPayloadChunkSize+1)
		reader := bytes.NewReader(page)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := budget.readPayload(ctx, Msg{Size: uint32(len(page)), Payload: reader})
			done <- err
		}()
		synctest.Wait()
		time.Sleep(6 * time.Second)
		synctest.Wait()
		require.Equal(t, len(page), reader.Len())
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		assertBulkBudgetAvailable(t, budget, bulkPayloadChunkSize)
	})
}

func TestBulkPayloadFinalChunk(t *testing.T) {
	page := bytes.Repeat([]byte{42}, bulkPayloadChunkSize+1)
	stream := bytes.NewReader(append(page, 3))
	budget := newBulkBufferBudget()
	frame, err := budget.readPayload(t.Context(), Msg{Size: uint32(len(page)), Payload: stream})
	require.NoError(t, err)
	defer frame.release()
	require.Equal(t, 1, stream.Len())
	got, err := io.ReadAll(frame)
	require.NoError(t, err)
	require.Equal(t, page, got)
}

func TestBulkPayloadProgressDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var deadline bulkPayloadDeadline
		var next time.Time
		set := func(t time.Time) error { next = t; return nil }
		const size = 3 * bulkPayloadChunkSize
		start := time.Now()
		require.NoError(t, deadline.refresh(set, size, bulkMessageReadTimeout))
		require.Equal(t, start.Add(bulkMessageReadTimeout), next)
		time.Sleep(time.Second)
		deadline.progress = bulkPayloadChunkSize - 1
		require.NoError(t, deadline.refresh(set, size, bulkMessageReadTimeout))
		require.Equal(t, start.Add(bulkMessageReadTimeout), next)
		deadline.progress++
		require.NoError(t, deadline.refresh(set, size, bulkMessageReadTimeout))
		require.Equal(t, time.Now().Add(bulkMessageReadTimeout), next)
		time.Sleep(5 * time.Second)
		deadline.progress = bulkPayloadChunkSize
		require.NoError(t, deadline.refresh(set, size, bulkMessageReadTimeout))
		require.Equal(t, start.Add(bulkMessageReadTimeout+4*time.Second), next)
	})
}

func TestBulkPayloadWriteDeadlineFailure(t *testing.T) {
	stream := &writeTestStream{deadlineErr: io.ErrClosedPipe}
	writer := &bulkPayloadWriter{stream: stream, size: 1}
	n, err := writer.Write([]byte{1})
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Zero(t, n)
	require.Empty(t, stream.Bytes())
}
