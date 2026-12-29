package eth

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/peerpolicy"
	"github.com/ethereum/go-ethereum/rlp"
)

var ErrPeerRateLimit = errors.New("peer traffic allowance exceeded")

const (
	maxReplyQueueWait = 250 * time.Millisecond
	// Keep buffering bounded independently of configurable traffic bursts.
	maxReplyQueueItems = 128
	maxReplyQueueBytes = 32 << 20

	peerRequestRate  = peerpolicy.RequestRate
	peerRequestBurst = peerpolicy.DefaultRequestBurst
	peerGossipRate   = peerpolicy.GossipRate
	peerGossipBurst  = peerpolicy.DefaultGossipBurst
	peerHashRate     = peerpolicy.HashRate
	peerHashBurst    = peerpolicy.DefaultHashBurst

	peerByteRate  = peerpolicy.ByteRate
	peerByteBurst = peerpolicy.DefaultByteBurst
)

type peerLimits struct {
	requests    *rate.Limiter
	gossip      *rate.Limiter
	hashes      *rate.Limiter
	gossipBytes *rate.Limiter
}

func newPeerLimits(bursts peerpolicy.BurstLimits) peerLimits {
	return peerLimits{
		requests:    rate.NewLimiter(peerRequestRate, bursts.Requests),
		gossip:      rate.NewLimiter(peerGossipRate, bursts.Gossip),
		hashes:      rate.NewLimiter(peerHashRate, bursts.Hashes),
		gossipBytes: rate.NewLimiter(peerByteRate, bursts.Bytes),
	}
}

func (p *Peer) checkMessageRate(code uint64, size uint32, now time.Time) error {
	if p.Trusted() || p.Static() {
		return nil
	}
	switch code {
	case GetBlockHeadersMsg, GetBlockBodiesMsg, GetReceiptsMsg:
		if !p.limits.requests.AllowN(now, 1) {
			return fmt.Errorf("%w: data requests", ErrPeerRateLimit)
		}
	case NewBlockHashesMsg:
		maxSize := rlp.ListSize(uint64(p.limits.hashes.Burst()) * rlp.ListSize(common.HashLength+1+uint64(rlp.IntSize(math.MaxUint64))))
		if uint64(size) > maxSize {
			return fmt.Errorf("%w: block announcements", ErrPeerRateLimit)
		}
		fallthrough
	case NewBlockMsg:
		if !p.limits.gossip.AllowN(now, 1) || !p.limits.gossipBytes.AllowN(now, int(size)) {
			return fmt.Errorf("%w: block gossip", ErrPeerRateLimit)
		}
	}
	return nil
}

func (p *Peer) checkAnnouncementRate(count int, now time.Time) error {
	if !p.Trusted() && !p.Static() && !p.limits.hashes.AllowN(now, count) {
		return fmt.Errorf("%w: block announcements", ErrPeerRateLimit)
	}
	return nil
}

type queuedReply struct {
	p2p.Msg
	completed func(uint64)
}

type peerReplies struct {
	mu       sync.Mutex
	queue    chan queuedReply
	bytes    int
	reserved int
	waiter   chan struct{}
	limiter  *rate.Limiter
}

func newPeerReplies(bursts peerpolicy.BurstLimits) *peerReplies {
	return &peerReplies{queue: make(chan queuedReply, min(bursts.Requests, maxReplyQueueItems)), limiter: rate.NewLimiter(peerByteRate, bursts.Bytes)}
}

var errReplyQueueFull = errors.New("peer response queue full")

type replyReservation struct {
	replies *peerReplies
	active  bool
}

func (p *Peer) replyCapacity(replies *peerReplies, size int) error {
	select {
	case <-p.term:
		return ErrDisconnected
	default:
	}
	if replies.queue == nil {
		return ErrDisconnected
	}
	if len(replies.queue)+replies.reserved >= cap(replies.queue) || replies.bytes+size > min(replies.limiter.Burst()/2, maxReplyQueueBytes) {
		return errReplyQueueFull
	}
	return nil
}

func (p *Peer) waitReplyCapacityLocked(replies *peerReplies, size int, hashes []common.Hash) error {
	if err := p.replyCapacity(replies, size); err != errReplyQueueFull {
		return err
	}
	wait := replies.waiter == nil
	if wait {
		replies.waiter = make(chan struct{}, 1)
		defer func() { replies.waiter = nil }()
	}
	replies.mu.Unlock()
	if p.observer != nil {
		p.observer(peerpolicy.Evidence{Refused: true, Hashes: hashes})
	}
	replies.mu.Lock()
	if !wait {
		return errReplyQueueFull
	}
	timer := time.NewTimer(maxReplyQueueWait)
	defer timer.Stop()
	for {
		if err := p.replyCapacity(replies, size); err != errReplyQueueFull {
			return err
		}
		wake := replies.waiter
		replies.mu.Unlock()
		select {
		case <-p.term:
		case <-timer.C:
			replies.mu.Lock()
			return p.replyCapacity(replies, size)
		case <-wake:
		}
		replies.mu.Lock()
	}
}

func (q *peerReplies) notifyWaiterLocked() {
	select {
	case q.waiter <- struct{}{}:
	default:
	}
}

func (p *Peer) reservePooledReply() (*replyReservation, error) {
	if p.Trusted() || p.Static() {
		return nil, nil
	}
	replies := p.txReplies
	replies.mu.Lock()
	defer replies.mu.Unlock()
	if err := p.waitReplyCapacityLocked(replies, maxMessageSize, nil); err != nil {
		return nil, err
	}
	// The response size is unknown until pool lookups and encoding finish.
	replies.bytes += maxMessageSize
	replies.reserved++
	return &replyReservation{replies: replies, active: true}, nil
}

func (r *replyReservation) release() {
	if r != nil {
		r.replies.mu.Lock()
		defer r.replies.mu.Unlock()
		r.releaseLocked()
	}
}

func (r *replyReservation) releaseLocked() {
	if r != nil && r.active {
		if r.replies.queue != nil {
			r.replies.bytes -= maxMessageSize
			r.replies.reserved--
			r.replies.notifyWaiterLocked()
		}
		r.active = false
	}
}

func (p *Peer) queueReply(code uint64, packet interface{}) error {
	return p.queueReservedReply(code, packet, nil)
}

func (p *Peer) queueReservedReply(code uint64, packet interface{}, reservation *replyReservation) error {
	return p.queueReplyWithCompletion(code, packet, reservation, peerpolicy.Evidence{})
}

func (p *Peer) queueReplyWithCompletion(code uint64, packet interface{}, reservation *replyReservation, evidence peerpolicy.Evidence) error {
	completed := p.replyObserver(evidence)
	if reservation == nil && (p.Trusted() || p.Static()) {
		return p.sendReplyWithCompletion(code, packet, completed)
	}
	data, err := rlp.EncodeToBytes(packet)
	if err != nil {
		return err
	}
	if uint64(len(data)) > maxMessageSizeFor(code) {
		return errMsgTooLarge
	}
	replies := p.blockReplies
	if code == PooledTransactionsMsg {
		replies = p.txReplies
	}
	replies.mu.Lock()
	defer replies.mu.Unlock()
	reservation.releaseLocked()
	if err := p.waitReplyCapacityLocked(replies, len(data), evidence.Hashes); err != nil {
		return err
	}
	replies.queue <- queuedReply{Msg: p2p.Msg{Code: code, Size: uint32(len(data)), Payload: bytes.NewReader(data)}, completed: completed}
	replies.bytes += len(data)
	return nil
}

func (p *Peer) sendReplyWithCompletion(code uint64, packet interface{}, completed func(uint64)) error {
	if completed == nil {
		return p2p.Send(p.rw, code, packet)
	}
	size, payload, err := rlp.EncodeToReader(packet)
	if err != nil {
		return err
	}
	if uint64(size) > maxMessageSizeFor(code) {
		return errMsgTooLarge
	}
	err = p.rw.WriteMsg(p2p.Msg{Code: code, Size: uint32(size), Payload: payload})
	if err == nil {
		completed(uint64(size))
	}
	return err
}

// Close cancels allowance waits; transport shutdown interrupts an active write.
func (p *Peer) sendReplies(replies *peerReplies) {
	replies.mu.Lock()
	queue := replies.queue
	replies.mu.Unlock()
	defer func() {
		replies.mu.Lock()
		defer replies.mu.Unlock()
		replies.queue = nil
		replies.bytes = 0
		replies.reserved = 0
		replies.notifyWaiterLocked()
	}()
	for {
		select {
		case msg := <-queue:
			if err := p.waitReplyAllowance(replies.limiter, int(msg.Size)); err != nil {
				return
			}
			if err := p.rw.WriteMsg(msg.Msg); err != nil {
				p.Log().Debug("Failed to send response", "err", err)
				p.Disconnect(p2p.DiscNetworkError)
				return
			}
			if msg.completed != nil {
				msg.completed(uint64(msg.Size))
			}
			replies.mu.Lock()
			replies.bytes -= int(msg.Size)
			replies.notifyWaiterLocked()
			replies.mu.Unlock()
		case <-p.term:
			return
		}
	}
}

func (p *Peer) waitReplyAllowance(limiter *rate.Limiter, size int) error {
	reservation := limiter.ReserveN(time.Now(), size)
	if !reservation.OK() {
		return errMsgTooLarge
	}
	if delay := reservation.Delay(); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-p.term:
			reservation.Cancel()
			return ErrDisconnected
		}
	}
	select {
	case <-p.term:
		reservation.Cancel()
		return ErrDisconnected
	default:
		return nil
	}
}
