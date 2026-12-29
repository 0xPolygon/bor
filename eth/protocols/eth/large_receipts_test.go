// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
// The go-ethereum library is distributed under the GNU Lesser General Public License v3.0.

package eth

import (
	"bytes"
	"errors"
	"fmt"
	mrand "math/rand"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/golang/snappy"
)

func TestMessageSizeLimits(t *testing.T) {
	tests := []struct {
		name      string
		code      uint64
		size      uint32
		solicited bool
		tooLarge  bool
	}{
		{"regular message at limit", BlockBodiesMsg, maxMessageSize, false, false},
		{"regular message above limit", BlockBodiesMsg, maxMessageSize + 1, false, true},
		{"receipt request above regular limit", GetReceiptsMsg, maxMessageSize + 1, false, true},
		{"unsolicited receipt response at regular limit", ReceiptsMsg, maxMessageSize, false, false},
		{"unsolicited receipt response above regular limit", ReceiptsMsg, maxMessageSize + 1, false, true},
		{"receipt response above regular limit", ReceiptsMsg, maxMessageSize + 1, true, false},
		{"receipt response at RLPx limit", ReceiptsMsg, 16_777_214, true, false},
		{"receipt response above RLPx limit", ReceiptsMsg, 16_777_215, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rw := &limitTestRW{msg: p2p.Msg{Code: tt.code, Size: tt.size, Payload: bytes.NewReader(nil)}}
			peer := NewPeer(ETH69, p2p.NewPeer(enode.ID{1}, "", nil), rw, nil)
			defer peer.Close()
			if tt.solicited {
				peer.receiptRequests.Store(1)
			}
			err := handleMessage(nil, peer)
			if got := errors.Is(err, errMsgTooLarge); got != tt.tooLarge {
				t.Fatalf("message size rejection = %v, want %v (error: %v)", got, tt.tooLarge, err)
			}
		})
	}
}

func TestFitReceiptsReply(t *testing.T) {
	compressible := bytes.Repeat([]byte{1}, 4<<20)
	random := make([]byte, 8<<20)
	mrand.New(mrand.NewSource(1)).Read(random)
	// Plain packet just under the frame limit, whose snappy encoding is not.
	randomTail := random[:maxReceiptsMessageSize-59-len(random)]

	tests := []struct {
		name     string
		receipts []rlp.RawValue
		want     int
	}{
		{"small reply", []rlp.RawValue{compressible}, 1},
		{"compressible reply below frame limit", []rlp.RawValue{compressible, compressible, compressible}, 3},
		{"reply above frame limit", []rlp.RawValue{compressible, compressible, compressible, compressible, compressible}, 3},
		{"incompressible reply below snappy bound", []rlp.RawValue{random, random[:5<<20]}, 2},
		{"incompressible reply above snappy bound", []rlp.RawValue{random, randomTail}, 1},
		{"single block above frame limit", []rlp.RawValue{make([]byte, maxReceiptsMessageSize)}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fitReceiptsReply(1, tt.receipts)
			if len(got) != tt.want {
				t.Fatalf("kept %d blocks, want %d", len(got), tt.want)
			}
			data, err := rlp.EncodeToBytes(&ReceiptsRLPPacket{RequestId: 1, ReceiptsRLPResponse: got})
			if err != nil {
				t.Fatal(err)
			}
			if len(data) > maxReceiptsMessageSize || len(snappy.Encode(nil, data)) > maxReceiptsMessageSize {
				t.Fatalf("reply of %d bytes does not fit an RLPx frame", len(data))
			}
		})
	}
}

func TestLargeReceiptsDelivery(t *testing.T) {
	for _, count := range []int{75415, 60336} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			testLargeReceiptsDelivery(t, largeTestReceipts(count))
		})
	}
}

func largeTestReceipts(count int) types.Receipts {
	receipts := make(types.Receipts, 5)
	for i := range receipts {
		receipts[i] = &types.Receipt{Status: 1, CumulativeGasUsed: uint64(i+1) * 21000}
	}
	for i := 0; i < count; i++ {
		receipt := receipts[i%len(receipts)]
		receipt.Logs = append(receipt.Logs, &types.Log{
			Address: common.Address{1},
			Topics:  []common.Hash{{1}, {2}, {3}, {4}},
			Data:    bytes.Repeat([]byte{5}, 32),
		})
	}
	for _, receipt := range receipts {
		receipt.Bloom = types.CreateBloom(receipt)
	}
	return receipts
}

func testLargeReceiptsDelivery(t *testing.T, receipts types.Receipts) {
	t.Helper()
	app, net := p2p.MsgPipe()
	defer app.Close()
	client := NewPeer(ETH69, p2p.NewPeer(enode.ID{1}, "receipt-client", nil), net, nil)
	defer client.Close()
	server := NewPeer(ETH69, p2p.NewPeer(enode.ID{2}, "receipt-server", nil), app, nil)
	defer server.Close()

	replied := make(chan error, 1)
	go func() { replied <- queueLargeReceiptReply(server, receipts) }()
	sink := make(chan *Response)
	req, err := client.RequestReceipts([]common.Hash{{1}}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer req.Close()
	if err := <-replied; err != nil {
		t.Fatalf("queue receipt reply: %v", err)
	}

	handled := make(chan error, 1)
	go func() { handled <- handleMessage(nil, client) }()
	select {
	case res := <-sink:
		res.Done <- nil
		_, hash := EncodeReceiptsAndPrepareHasher(res.Res, nil)
		if hash == nil {
			t.Fatal("unexpected receipt response type")
		}
		if got, want := hash(0, nil), types.DeriveSha(receipts, trie.NewStackTrie(nil)); got != want {
			t.Fatalf("receipt root mismatch: got %s want %s", got, want)
		}
	case err := <-handled:
		t.Fatalf("receipt delivery failed: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("receipt delivery timed out")
	}
	if err := <-handled; err != nil {
		t.Fatal(err)
	}
	if n := client.receiptRequests.Load(); n != 0 {
		t.Fatalf("in-flight receipt requests = %d after delivery, want 0", n)
	}
}

func queueLargeReceiptReply(server *Peer, receipts types.Receipts) error {
	msg, err := server.rw.ReadMsg()
	if err != nil {
		return err
	}
	var query GetReceiptsPacket
	if err := msg.Decode(&query); err != nil {
		return err
	}
	encoded, err := rlp.EncodeToBytes(NewReceiptList69(receipts))
	if err != nil {
		return err
	}
	size := rlp.ListSize(uint64(rlp.IntSize(query.RequestId)) + rlp.ListSize(uint64(len(encoded))))
	if size <= maxMessageSize || size > maxReceiptsMessageSize {
		return fmt.Errorf("unexpected receipt packet size %d", size)
	}
	return server.ReplyReceiptsRLP(query.RequestId, []rlp.RawValue{encoded})
}

func TestReceiptRequestTracking(t *testing.T) {
	tests := []struct {
		name     string
		send     func(*Peer, chan *Response) (*Request, error)
		closed   bool
		inFlight int32
	}{
		{"receipt request in flight", requestTestReceipts, false, 1},
		{"receipt request that fails to send", requestTestReceipts, true, 0},
		{"body request in flight", requestTestBodies, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, net := p2p.MsgPipe()
			defer net.Close()
			peer := NewPeer(ETH69, p2p.NewPeer(enode.ID{1}, "receipt-client", nil), net, nil)
			defer peer.Close()
			if tt.closed {
				app.Close()
			} else {
				defer app.Close()
				go func() {
					if msg, err := app.ReadMsg(); err == nil {
						msg.Discard()
					}
				}()
			}
			req, err := tt.send(peer, make(chan *Response))
			if (err != nil) != tt.closed {
				t.Fatalf("request error = %v, want failure %v", err, tt.closed)
			}
			if n := peer.receiptRequests.Load(); n != tt.inFlight {
				t.Fatalf("in-flight receipt requests = %d, want %d", n, tt.inFlight)
			}
			if req == nil {
				return
			}
			if err := req.Close(); err != nil {
				t.Fatal(err)
			}
			if n := peer.receiptRequests.Load(); n != 0 {
				t.Fatalf("in-flight receipt requests = %d after cancel, want 0", n)
			}
		})
	}
}

func requestTestReceipts(peer *Peer, sink chan *Response) (*Request, error) {
	return peer.RequestReceipts([]common.Hash{{1}}, sink)
}

func requestTestBodies(peer *Peer, sink chan *Response) (*Request, error) {
	return peer.RequestBodies([]common.Hash{{1}}, sink)
}
