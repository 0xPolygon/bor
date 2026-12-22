package p2p

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"
)

func TestBulkFrameAdmissionControlErrors(t *testing.T) {
	failed := errors.New("control request write failed")
	stream := &writeTestStream{deadlineErr: failed}
	request := bulkChannelHello{Version: bulkSidecarVersion, Channel: "eth-bulk", Frame: &bulkFrameRequest{Size: 4}}
	require.ErrorIs(t, exchangeBulkAdmission(stream, request), failed)

	local, remote := net.Pipe()
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	result := make(chan error, 1)
	go func() {
		defer remote.Close()
		var got bulkChannelHello
		result <- readBulkControl(remote, bulkChannelControlMaxSize, &got)
	}()
	require.ErrorIs(t, exchangeBulkAdmission(local, request), io.EOF)
	require.NoError(t, <-result)
}

func TestBulkFrameGrantLimits(t *testing.T) {
	for _, scope := range []string{"peer", "node", "pending", "closed", "active"} {
		t.Run(scope, func(t *testing.T) {
			rw := &bulkStreamMsgRW{buffers: testBulkBudget(4, 4)}
			defer rw.closeGrants()
			request := bulkFrameRequest{Code: 2, Size: 1}
			switch scope {
			case "peer", "node":
				occupied := rw.buffers.peer
				if scope == "node" {
					occupied = rw.buffers.global
				}
				require.True(t, occupied.TryAcquire(4))
				defer occupied.Release(4)
			case "pending":
				require.NotNil(t, rw.reserveFrame(request))
			case "closed":
				rw.closeGrants()
			case "active":
				require.NotNil(t, rw.reserveFrame(request))
				_, err := rw.claimFrame(Msg{Code: 2, Size: 1})
				require.NoError(t, err)
			}
			require.Nil(t, rw.reserveFrame(request))
		})
	}
}

func TestBulkFrameGrantMatchesHeader(t *testing.T) {
	for _, msg := range []Msg{{Code: 3, Size: 4}, {Code: 2, Size: 3}} {
		rw := &bulkStreamMsgRW{buffers: testBulkBudget(4, 4)}
		require.NotNil(t, rw.reserveFrame(bulkFrameRequest{Code: 2, Size: 4}))
		_, err := rw.claimFrame(msg)
		require.Error(t, err)
		rw.closeGrants()
		assertBulkBudgetAvailable(t, rw.buffers, 4)
		_, err = rw.claimFrame(Msg{Code: 2, Size: 4})
		require.Error(t, err)
	}
}

func TestBulkFrameGrantRelease(t *testing.T) {
	for _, size := range []uint32{0, 4} {
		t.Run(strconv.Itoa(int(size)), func(t *testing.T) {
			for _, path := range []string{"read", "short read", "buffer", "closed", "expired", "canceled", "claimed"} {
				t.Run(path, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) { testBulkFrameGrantRelease(t, size, path) })
				})
			}
		})
	}
}

func testBulkFrameGrantRelease(t *testing.T, size uint32, path string) {
	rw := &bulkStreamMsgRW{buffers: testBulkBudget(4, 4)}
	grant := rw.reserveFrame(bulkFrameRequest{Code: 2, Size: size})
	require.NotNil(t, grant)
	if path == "expired" {
		time.Sleep(bulkMessageReadTimeout)
		synctest.Wait()
		require.Nil(t, rw.grant)
		assertBulkBudgetAvailable(t, rw.buffers, 4)
	} else {
		_, err := rw.claimFrame(Msg{Code: 2, Size: size})
		require.NoError(t, err)
		page := make([]byte, size)
		if path == "short read" {
			page = nil
		}
		payload := &bulkGrantedPayload{reader: bytes.NewReader(page), remaining: int64(size), grant: grant}
		switch path {
		case "read", "short read":
			_, err := io.ReadAll(payload)
			require.NoError(t, err)
			assertBulkBudgetAvailable(t, rw.buffers, 4)
		case "closed":
			rw.closeGrants()
			_, err := rw.buffers.readPayload(t.Context(), Msg{Size: size, Payload: payload})
			require.ErrorIs(t, err, io.EOF)
			assertBulkBudgetAvailable(t, rw.buffers, 4)
		case "canceled":
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err := rw.buffers.readPayload(ctx, Msg{Size: size, Payload: payload})
			require.ErrorIs(t, err, context.Canceled)
			assertBulkBudgetAvailable(t, rw.buffers, 4)
		case "claimed":
			time.Sleep(bulkMessageReadTimeout)
			synctest.Wait()
			_, err := rw.claimFrame(Msg{Code: 2, Size: size})
			require.Error(t, err)
			require.Nil(t, rw.reserveFrame(bulkFrameRequest{Code: 2, Size: size}))
		case "buffer":
			buffer, err := rw.buffers.readPayload(t.Context(), Msg{Size: size, Payload: payload})
			require.NoError(t, err)
			rw.closeGrants()
			if size != 0 {
				require.False(t, rw.buffers.tryAcquire(1))
			}
			buffer.release()
			assertBulkBudgetAvailable(t, rw.buffers, 4)
		}
	}
	grant.release()
	rw.closeGrants()
	assertBulkBudgetAvailable(t, rw.buffers, 4)
}

func TestBulkFrameGrantStaleRelease(t *testing.T) {
	rw := &bulkStreamMsgRW{buffers: testBulkBudget(4, 4)}
	defer rw.closeGrants()
	first := rw.reserveFrame(bulkFrameRequest{Size: 4})
	require.NotNil(t, first)
	first.release()
	second := rw.reserveFrame(bulkFrameRequest{Size: 4})
	require.NotNil(t, second)
	first.release()
	require.False(t, rw.buffers.tryAcquire(1))
	second.release()
	assertBulkBudgetAvailable(t, rw.buffers, 4)
}

func TestBulkFrameEmptyAdmission(t *testing.T) {
	rw := &bulkStreamMsgRW{buffers: testBulkBudget(4, 4)}
	defer rw.closeGrants()
	require.NotNil(t, rw.reserveFrame(bulkFrameRequest{Code: 1}))
	raw := bytes.NewReader(nil)
	got, err := rw.admittedPayload(Msg{Code: 1, Payload: raw})
	require.NoError(t, err)
	require.Same(t, raw, got)
	require.NotNil(t, rw.reserveFrame(bulkFrameRequest{Code: 1, Size: 4}))
}

func TestBulkSmallFrameGrantLifecycle(t *testing.T) {
	rw := &bulkStreamMsgRW{buffers: newBulkBufferBudget()}
	require.False(t, rw.offerSmallFrame(false))
	msg := Msg{Code: 1, Size: 1, Payload: bytes.NewReader([]byte{1})}
	_, err := rw.smallFramePayload(msg)
	require.ErrorContains(t, err, "no small frame credit")

	// Issuing a credit spends one reservation. A frame accepted on that credit
	// must retain it through lane shutdown until its buffered copy releases it.
	rw.conn = new(quic.Conn)
	require.True(t, rw.offerSmallFrame(false))
	require.False(t, rw.offerSmallFrame(false))
	grant := rw.smallGrant
	msg.Payload, err = rw.smallFramePayload(msg)
	require.NoError(t, err)
	_, err = rw.smallFramePayload(msg)
	require.ErrorContains(t, err, "no small frame credit")
	buffer, err := rw.buffers.readPayload(t.Context(), msg)
	require.NoError(t, err)
	rw.closeGrants()
	require.Same(t, grant, rw.smallGrant)
	require.False(t, rw.buffers.total.TryAcquire(bulkPeerBufferLimit))
	buffer.release()
	grant.release()
	require.True(t, rw.buffers.total.TryAcquire(bulkPeerBufferLimit))
	rw.buffers.total.Release(bulkPeerBufferLimit)
	require.False(t, rw.offerSmallFrame(false))
}

func TestBulkSmallFrameGrantIdleClose(t *testing.T) {
	budget := newBulkBufferBudget()
	rw := &bulkStreamMsgRW{conn: new(quic.Conn), buffers: budget}
	require.True(t, rw.offerSmallFrame(false))
	require.False(t, budget.total.TryAcquire(bulkPeerBufferLimit))
	rw.closeGrants()
	rw.closeGrants()
	require.Nil(t, rw.smallGrant)
	require.True(t, budget.total.TryAcquire(bulkPeerBufferLimit))
	budget.total.Release(bulkPeerBufferLimit)
	require.True(t, budget.smallGlobal.TryAcquire(bulkNodeSmallFrameLimit))
	budget.smallGlobal.Release(bulkNodeSmallFrameLimit)
}

func TestBulkSmallFrameCreditCannotBeSpentTwice(t *testing.T) {
	rw := new(bulkStreamMsgRW)
	require.False(t, rw.takeSmallCredit())
	rw.receiveSmallCredit(1)
	require.True(t, rw.takeSmallCredit())
	rw.receiveSmallCredit(1)
	require.False(t, rw.takeSmallCredit(), "a lost acknowledgement cannot restore spent credit")
	rw.receiveSmallCredit(2)
	rw.receiveSmallCredit(1)
	require.True(t, rw.takeSmallCredit())
	rw.receiveSmallCredit(2)
	require.False(t, rw.takeSmallCredit())
}
