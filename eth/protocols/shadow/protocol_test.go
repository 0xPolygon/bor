package shadow

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

func connect(t *testing.T, a, b *Hub, aID, bID enode.ID) func() {
	t.Helper()

	pa, pb := p2p.MsgPipe()
	go a.run(p2p.NewPeerPipe(bID, "b", nil, pa), pa)
	go b.run(p2p.NewPeerPipe(aID, "a", nil, pb), pb)

	return func() { pa.Close(); pb.Close() }
}

func waitPeers(t *testing.T, h *Hub, n int) {
	t.Helper()

	for i := 0; i < 200 && h.Peers() != n; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if h.Peers() != n {
		t.Fatalf("want %d peers, got %d", n, h.Peers())
	}
}

func TestShadowHub_SendReceive(t *testing.T) {
	prodID, impID := enode.ID{1}, enode.ID{2}

	got := make(chan Received, 1)
	producer := NewHub([]enode.ID{impID}, nil)
	importer := NewHub([]enode.ID{prodID}, func(r Received) { got <- r })

	defer connect(t, producer, importer, prodID, impID)()
	waitPeers(t, producer, 1)

	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(7), GasLimit: 300_000_000})
	if n := producer.Broadcast(block); n != 1 {
		t.Fatalf("sent to %d peers", n)
	}

	select {
	case r := <-got:
		if r.Block.Hash() != block.Hash() || r.Peer != prodID || r.Size == 0 || r.SentAt.IsZero() {
			t.Fatalf("bad receive %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("block not received")
	}
}

// A peer not on the allowlist stays connected, gets nothing and is ignored.
func TestShadowHub_NotAllowed(t *testing.T) {
	prodID, strangerID := enode.ID{1}, enode.ID{3}

	got := make(chan Received, 1)
	producer := NewHub(nil, nil) // allows nobody
	stranger := NewHub([]enode.ID{prodID}, func(r Received) { got <- r })

	defer connect(t, producer, stranger, prodID, strangerID)()
	waitPeers(t, stranger, 1)

	if n := producer.Broadcast(types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)})); n != 0 {
		t.Fatalf("sent to %d non-allowed peers", n)
	}

	// The stranger sends a block; the producer discards it without dropping the peer.
	if n := stranger.Broadcast(types.NewBlockWithHeader(&types.Header{Number: big.NewInt(2)})); n != 1 {
		t.Fatalf("stranger send failed: %d", n)
	}

	select {
	case <-got:
		t.Fatal("non-allowed traffic must not reach a handler")
	case <-time.After(100 * time.Millisecond):
	}

	if stranger.Peers() != 1 {
		t.Fatal("peer was dropped")
	}
}

// Remap entries sent before a block are handled before that block.
func TestShadowHub_SignersBeforeBlock(t *testing.T) {
	prodID, impID := enode.ID{1}, enode.ID{2}

	events := make(chan string, 4)
	producer := NewHub([]enode.ID{impID}, nil)
	importer := NewHub([]enode.ID{prodID}, func(r Received) { events <- "block" })
	importer.OnSigners(func(e []Signer) {
		if len(e) == 2 && e[1].Address == (common.Address{0xbb}) {
			events <- "signers"
		}
	})

	defer connect(t, producer, importer, prodID, impID)()
	waitPeers(t, producer, 1)

	entries := []Signer{{Digest: common.Hash{1}, Address: common.Address{0xaa}}, {Digest: common.Hash{2}, Address: common.Address{0xbb}}}
	if n := producer.BroadcastSigners(entries); n != 1 {
		t.Fatalf("signers sent to %d", n)
	}
	producer.Broadcast(types.NewBlockWithHeader(&types.Header{Number: big.NewInt(9)}))

	for _, want := range []string{"signers", "block"} {
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no %s", want)
		}
	}
}
