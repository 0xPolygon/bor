package wit

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/stretchr/testify/require"
)

// TestDispatchResponse checks that dispatchResponse returns when the receiver signals
// Done, but also when the request or the peer is closed instead.
func TestDispatchResponse(t *testing.T) {
	errUnusable := errors.New("unusable response")

	signalDone := func(res *Response, _ func()) { res.Done <- errUnusable }
	closeRequest := func(res *Response, _ func()) { res.Req.Close() }
	closePeer := func(_ *Response, stop func()) { stop() }

	tests := []struct {
		name   string
		taken  bool // whether the receiver takes the response off the sink
		finish func(res *Response, stop func())
		want   error
	}{
		{"done signalled", true, signalDone, errUnusable},
		{"request closed after delivery", true, closeRequest, nil},
		{"request closed before delivery", false, closeRequest, nil},
		{"peer closed after delivery", true, closePeer, errDisconnected},
		{"peer closed before delivery", false, closePeer, errDisconnected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			peer := setupPeer()
			stop := sync.OnceFunc(peer.Close)
			defer stop()

			sink := make(chan *Response)
			req, err := peer.RequestWitness([]WitnessPageRequest{{Hash: common.Hash{0x01}}}, sink)
			require.NoError(t, err)

			// The metadata is generated after the dispatcher accepted the response,
			// right before it's delivered.
			var (
				res      = &Response{id: req.id, code: MsgWitness}
				accepted = make(chan struct{})
				result   = make(chan error, 1)
			)
			go func() {
				result <- peer.dispatchResponse(res, func() interface{} { close(accepted); return nil })
			}()
			<-accepted
			if tt.taken {
				require.Same(t, res, <-sink)
			}
			select {
			case err := <-result:
				t.Fatalf("dispatchResponse didn't wait for the receiver: %v", err)
			case <-time.After(20 * time.Millisecond):
			}

			tt.finish(res, stop)
			select {
			case err := <-result:
				require.Equal(t, tt.want, err)
			case <-time.After(10 * time.Second):
				t.Fatal("dispatchResponse is still waiting for the receiver")
			}
		})
	}
}

// TestHandleAfterUnsignalledResponse checks that further messages of a peer are read
// after a receiver closed its request without signalling Done.
func TestHandleAfterUnsignalledResponse(t *testing.T) {
	peer, app, _ := setupPeerWithPipe()
	defer peer.Close()
	defer app.Close()

	handled := make(chan error, 1)
	go func() { handled <- Handle(&mockBackend{}, peer) }()

	// The remote side answers every request
	go func() {
		for {
			msg, err := app.ReadMsg()
			if err != nil {
				return
			}
			var req GetWitnessPacket
			if err := msg.Decode(&req); err != nil {
				return
			}
			p2p.Send(app, MsgWitness, &WitnessPacketRLPPacket{RequestId: req.RequestId})
		}
	}()

	var res *Response
	for i := range 3 {
		sink := make(chan *Response)
		req, err := peer.RequestWitness([]WitnessPageRequest{{Hash: common.Hash{0x01}}}, sink)
		require.NoError(t, err)

		select {
		case res = <-sink:
			require.Same(t, req, res.Req)
		case <-time.After(10 * time.Second):
			t.Fatalf("response %d wasn't delivered", i)
		}
		require.NoError(t, req.Close())
	}

	app.Close()
	select {
	case err := <-handled:
		require.ErrorIs(t, err, p2p.ErrPipeClosed)
	case <-time.After(10 * time.Second):
		t.Fatal("Handle didn't return with the connection closed")
	}

	// Nobody waits for Done anymore, signalling it late must not block the receiver
	select {
	case res.Done <- nil:
	default:
		t.Fatal("late signal on Done blocks")
	}
}
