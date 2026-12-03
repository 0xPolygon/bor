// Package shadow implements shadow/1, a lab-only p2p subprotocol that carries
// live-shadow blocks from the shadow producer to the shadow importer.
//
// Shadow blocks never touch the eth handler, the block fetcher or the
// txpool, so they are never gossiped. Only peers on an explicit allowlist
// exchange messages. Other peers that also speak shadow/1 are kept connected
// but everything they send is discarded (returning from Run would drop the
// whole peer, including its real eth connection).
package shadow

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"maps"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

const (
	ProtocolName    = "shadow"
	ProtocolVersion = 1
	protocolLength  = 2

	BlockMsg   = 0x00
	SignersMsg = 0x01 // ecrecover remap entries; sent before the blocks that use them

	// MaxMessageSize caps one shadow block message. Bor's MaxBlockSize is
	// 8 MiB - 1 MiB, so 10 MiB leaves room for RLP overhead.
	MaxMessageSize = 10 * 1024 * 1024
)

var (
	sentMeter      = metrics.NewRegisteredMeter("shadow/p2p/sent", nil)
	sendFailMeter  = metrics.NewRegisteredMeter("shadow/p2p/send_fail", nil)
	sendTimer      = metrics.NewRegisteredTimer("shadow/p2p/send", nil)
	recvMeter      = metrics.NewRegisteredMeter("shadow/p2p/received", nil)
	recvBytesHist  = metrics.NewRegisteredHistogram("shadow/p2p/recv_bytes", nil, metrics.NewExpDecaySample(1028, 0.015))
	transitTimer   = metrics.NewRegisteredTimer("shadow/p2p/transit", nil)
	droppedMeter   = metrics.NewRegisteredMeter("shadow/p2p/dropped", nil)
	oversizedMeter = metrics.NewRegisteredMeter("shadow/p2p/oversized", nil)
)

// Signer is one ecrecover remap entry (digest -> address).
type Signer struct {
	Digest  common.Hash
	Address common.Address
}

// BlockPacket carries one shadow block.
type BlockPacket struct {
	Block  *types.Block
	SentAt uint64 // sender wall clock, unix nanoseconds
}

// Received is one shadow block as the importer got it.
type Received struct {
	Peer   enode.ID
	Block  *types.Block
	Size   uint32 // wire size of the message
	SentAt time.Time
	RecvAt time.Time // after decode
}

// Hub tracks allowlisted shadow peers, sends blocks to them and passes
// received blocks to OnBlock.
type Hub struct {
	allow     map[enode.ID]struct{}
	onBlock   func(Received) // nil on a pure producer
	onSigners func([]Signer) // nil on a pure producer

	mu    sync.Mutex
	peers map[enode.ID]p2p.MsgReadWriter
}

// NewHub returns a hub that talks only to the given node IDs.
func NewHub(allow []enode.ID, onBlock func(Received)) *Hub {
	h := &Hub{
		allow:   make(map[enode.ID]struct{}, len(allow)),
		onBlock: onBlock,
		peers:   make(map[enode.ID]p2p.MsgReadWriter),
	}
	for _, id := range allow {
		h.allow[id] = struct{}{}
	}

	return h
}

// OnSigners sets the handler for remap entries (importer). Call before start.
func (h *Hub) OnSigners(fn func([]Signer)) { h.onSigners = fn }

// BroadcastSigners sends remap entries to every connected allowlisted peer.
// A message on the same connection is delivered before any block sent after
// it, so the importer has the entries before the block that needs them.
func (h *Hub) BroadcastSigners(entries []Signer) int {
	h.mu.Lock()
	targets := maps.Clone(h.peers)
	h.mu.Unlock()

	sent := 0
	for id, rw := range targets {
		if err := p2p.Send(rw, SignersMsg, entries); err != nil {
			sendFailMeter.Mark(1)
			log.Warn("Shadow signers send failed", "peer", id, "entries", len(entries), "err", err)
			continue
		}
		sent++
	}

	return sent
}

// Allowed reports whether id is on the allowlist.
func (h *Hub) Allowed(id enode.ID) bool {
	_, ok := h.allow[id]
	return ok
}

// Peers returns the number of connected allowlisted peers.
func (h *Hub) Peers() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return len(h.peers)
}

// Broadcast sends a shadow block to every connected allowlisted peer and
// returns how many sends succeeded. It blocks until each write is done.
func (h *Hub) Broadcast(b *types.Block) int {
	h.mu.Lock()
	targets := maps.Clone(h.peers)
	h.mu.Unlock()

	sent := 0
	for id, rw := range targets {
		start := time.Now()
		if err := p2p.Send(rw, BlockMsg, &BlockPacket{Block: b, SentAt: uint64(start.UnixNano())}); err != nil {
			sendFailMeter.Mark(1)
			log.Warn("Shadow block send failed", "peer", id, "number", b.NumberU64(), "err", err)
			continue
		}
		sendTimer.UpdateSince(start)
		sentMeter.Mark(1)
		sent++
	}

	return sent
}

// Protocol returns the shadow/1 p2p protocol bound to this hub.
func (h *Hub) Protocol() p2p.Protocol {
	return p2p.Protocol{
		Name:    ProtocolName,
		Version: ProtocolVersion,
		Length:  protocolLength,
		Run:     h.run,
	}
}

func (h *Hub) run(p *p2p.Peer, rw p2p.MsgReadWriter) error {
	id := p.ID()
	if !h.Allowed(id) {
		// Keep the peer, ignore whatever it sends.
		for {
			msg, err := rw.ReadMsg()
			if err != nil {
				return err
			}
			droppedMeter.Mark(1)
			msg.Discard()
		}
	}

	h.mu.Lock()
	h.peers[id] = rw
	h.mu.Unlock()
	log.Info("Shadow peer connected", "peer", id)

	defer func() {
		h.mu.Lock()
		delete(h.peers, id)
		h.mu.Unlock()
		log.Info("Shadow peer disconnected", "peer", id)
	}()

	for {
		msg, err := rw.ReadMsg()
		if err != nil {
			return err
		}
		if err := h.handle(id, msg); err != nil {
			log.Warn("Shadow message dropped", "peer", id, "err", err)
		}
	}
}

func (h *Hub) handle(id enode.ID, msg p2p.Msg) error {
	defer msg.Discard()

	if msg.Code == SignersMsg {
		if msg.Size > MaxMessageSize {
			oversizedMeter.Mark(1)
			return fmt.Errorf("signers message too large: %d bytes", msg.Size)
		}
		var entries []Signer
		if err := msg.Decode(&entries); err != nil {
			droppedMeter.Mark(1)
			return fmt.Errorf("decode signers: %w", err)
		}
		if h.onSigners != nil {
			h.onSigners(entries)
		}
		return nil
	}
	if msg.Code != BlockMsg {
		droppedMeter.Mark(1)
		return fmt.Errorf("unknown code %d", msg.Code)
	}
	if msg.Size > MaxMessageSize {
		oversizedMeter.Mark(1)
		return fmt.Errorf("message too large: %d bytes", msg.Size)
	}

	var pkt BlockPacket
	if err := msg.Decode(&pkt); err != nil {
		droppedMeter.Mark(1)
		return fmt.Errorf("decode: %w", err)
	}

	r := Received{
		Peer:   id,
		Block:  pkt.Block,
		Size:   msg.Size,
		SentAt: time.Unix(0, int64(pkt.SentAt)),
		RecvAt: time.Now(),
	}

	recvMeter.Mark(1)
	recvBytesHist.Update(int64(msg.Size))
	// Cross-host clocks: transit is only meaningful with NTP-synced hosts.
	if d := r.RecvAt.Sub(r.SentAt); d >= 0 {
		transitTimer.Update(d)
	}

	if h.onBlock != nil {
		// Synchronous: the next block waits, which gives natural backpressure.
		h.onBlock(r)
	}

	return nil
}
