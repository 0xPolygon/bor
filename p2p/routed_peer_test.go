package p2p

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/event"
)

func TestRoutedPeerActivity(t *testing.T) {
	for _, name := range []string{"eth", "snap", "wit"} {
		t.Run(name, func(t *testing.T) {
			srv, peers, clock := activityTestServer(t, 20, 14)
			peer := peers[uintID(20)]
			peer.rw.set(trustedConn, false)
			clock.Run(peerIdleTimeout)
			events := make(chan *PeerEvent, 4)
			if name != "wit" {
				peer.events = new(event.Feed)
				sub := peer.events.Subscribe(events)
				defer sub.Unsubscribe()
			}
			primary := make(chan MsgReadWriter, 1)
			contributions := make(chan uint64, 2)
			proto := Protocol{
				Name: name, Length: 8,
				CanContribute: func(code uint64) bool { contributions <- code; return true },
				Run: func(p *Peer, rw MsgReadWriter) error {
					primary <- rw
					<-p.Done()
					return io.EOF
				},
			}
			peer.running = matchProtocols([]Protocol{proto}, []Cap{proto.cap()}, peer.rw)
			peer.startProtocols(nil, nil)
			defer peer.wg.Wait()
			defer close(peer.closed)
			lane := newCountedRoutedRW()
			rw := NewRoutedMsgReadWriter(<-primary, lane, func(code uint64) bool { return code == 2 }).(*routedMsgReadWriter)
			defer rw.Close()
			require.NoError(t, SendItems(rw, 2, uint64(42)))
			lane.PushMsg(2)
			msg := readRoutedTestMessage(t, rw)
			require.NoError(t, msg.Discard())
			require.Equal(t, uint64(1), msg.ReceivedSequence)
			srv.expireIdlePeer(peers)
			require.Empty(t, peer.disc)
			if name == "eth" {
				require.Len(t, contributions, 1)
				require.Equal(t, uint64(2), <-contributions)
			}
			if peer.events != nil {
				checkRoutedEvents(t, events, peer, name)
			}
		})
	}
}

func checkRoutedEvents(t *testing.T, events chan *PeerEvent, peer *Peer, name string) {
	t.Helper()
	require.Len(t, events, 2)
	for _, kind := range []PeerEventType{PeerEventTypeMsgSend, PeerEventTypeMsgRecv} {
		ev := <-events
		require.Equal(t, kind, ev.Type)
		require.Equal(t, peer.ID(), ev.Peer)
		require.Equal(t, name, ev.Protocol)
		require.Equal(t, uint64(2), *ev.MsgCode)
		require.Equal(t, peer.RemoteAddr().String(), ev.RemoteAddress)
		require.Equal(t, peer.LocalAddr().String(), ev.LocalAddress)
		if kind == PeerEventTypeMsgSend {
			require.Equal(t, uint32(2), *ev.MsgSize)
		} else {
			require.Equal(t, uint32(1), *ev.MsgSize)
		}
	}
}

func TestRoutedCompletedWriteAcrossLaneLoss(t *testing.T) {
	primary := &recordingPrimary{stressMsgRW: newStressMsgRW()}
	defer primary.Close()
	lane := &recordingPrimary{stressMsgRW: newStressMsgRW()}
	defer lane.Close()
	rw := NewRoutedMsgReadWriter(primary, lane, func(uint64) bool { return true }).(*routedMsgReadWriter)
	defer rw.Close()
	require.NoError(t, rw.WriteMsg(Msg{Size: 1, Payload: bytes.NewReader([]byte{1})}))
	lane.results <- scriptedResult{err: io.EOF}
	require.Eventually(t, func() bool { return !rw.HasBulk() }, time.Second, time.Millisecond)
	require.NoError(t, rw.WriteMsg(Msg{Size: 1, Payload: bytes.NewReader([]byte{2})}))
	require.Equal(t, [][]byte{{1}}, lane.payloads)
	require.Equal(t, [][]byte{{2}}, primary.payloads)
}

func TestRoutedPrimaryEventsAfterFallback(t *testing.T) {
	primary := newCountedRoutedRW()
	feed := new(event.Feed)
	events := make(chan *PeerEvent, 4)
	sub := feed.Subscribe(events)
	defer sub.Unsubscribe()
	eventer := newMsgEventer(primary, feed, uintID(1), "eth", "", "")
	lane := &partialFailMsgRW{closed: make(chan struct{}), err: &bulkWriteError{err: io.ErrClosedPipe}}
	defer lane.Close()
	rw := NewRoutedMsgReadWriter(eventer, lane, func(uint64) bool { return true }).(*routedMsgReadWriter)
	defer rw.Close()
	require.NoError(t, SendItems(rw, 2, uint64(42)))
	require.False(t, rw.HasBulk())
	primary.PushMsg(2)
	msg := readRoutedTestMessage(t, rw)
	require.NoError(t, msg.Discard())
	require.Len(t, events, 2)
	require.Equal(t, PeerEventTypeMsgSend, (<-events).Type)
	require.Equal(t, PeerEventTypeMsgRecv, (<-events).Type)
}
