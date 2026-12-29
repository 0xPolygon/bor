// Copyright 2020 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package eth

import (
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	mapset "github.com/deckarep/golang-set/v2"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/peerpolicy"
	"github.com/ethereum/go-ethereum/p2p/tracker"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

const (
	// maxKnownTxs is the maximum transactions hashes to keep in the known list
	// before starting to randomly evict them.
	maxKnownTxs = 32768

	// maxKnownBlocks is the maximum block hashes to keep in the known list
	// before starting to randomly evict them.
	maxKnownBlocks = 1024

	// maxQueuedTxs is the maximum number of transactions to queue up before rejecting
	// additional broadcasts.
	maxQueuedTxs = 4096

	// maxQueuedTxAnns is the maximum number of transaction announcements to queue up
	// before rejecting additional announcements.
	maxQueuedTxAnns = 16384

	// maxQueuedTxAnnsTrusted is the maximum number of transaction announcements to queue up for trusted and static peers. Specific to Bor.
	maxQueuedTxAnnsTrusted = 40960

	// minTxGasAmsterdam is the lowest gas a transaction can cost from the Amsterdam fork
	// onwards, used to bound how many receipts a truncated eth/70 response may claim.
	minTxGasAmsterdam = 4500

	// maxQueuedBlocks is the maximum number of block propagations to queue up before
	// dropping broadcasts. There's not much point in queueing stale blocks, so a few
	// that might cover uncles should be enough.
	maxQueuedBlocks = 4

	// maxQueuedBlockAnns is the maximum number of block announcements to queue up before
	// dropping broadcasts. Similarly to block propagations, there's no point to queue
	// above some healthy uncle limit, so use that.
	maxQueuedBlockAnns = 4
)

// max is a helper function which returns the larger of the two given integers.
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// receiptRequest tracks the state of an in-flight eth/70 receipt retrieval, holding
// the partial lists collected so far until the final block is complete.
type receiptRequest struct {
	request     []common.Hash    // block hashes corresponding to the requested receipts
	gasUsed     []uint64         // block gas used corresponding to the requested receipts
	numbers     []uint64         // block numbers corresponding to the requested receipts
	list        []*ReceiptList69 // list of partially collected receipts
	lastLogSize uint64           // log size of last receipt list
}

// Peer is a collection of relevant information we have about a `eth` peer.
type Peer struct {
	observer func(peerpolicy.Evidence)
	id       string // Unique ID for the peer, cached

	*p2p.Peer                   // The embedded P2P package peer
	rw        p2p.MsgReadWriter // Input/output streams for snap
	version   uint              // Protocol version negotiated
	limits    peerLimits
	lastRange atomic.Pointer[BlockRangeUpdatePacket]

	head common.Hash // Latest advertised head block hash
	td   *big.Int    // Latest advertised head block total difficulty

	knownBlocks     *knownCache            // Set of block hashes known to be known by this peer
	queuedBlocks    chan *blockPropagation // Queue of blocks to broadcast to the peer
	queuedBlockAnns chan *types.Block      // Queue of blocks to announce to the peer

	queuedBlockRange atomic.Pointer[BlockRangeUpdatePacket] // Latest block range update waiting to be sent to the peer
	blockRangeReady  chan struct{}                          // Wakes the broadcaster when a block range update is waiting

	txpool      TxPool              // Transaction pool used by the broadcasters for liveness checks
	knownTxs    *knownCache         // Set of transaction hashes known to be known by this peer
	txBroadcast chan *txPropagation // Channel used to queue transaction propagation requests
	txAnnounce  chan *txPropagation // Channel used to queue transaction announcement requests

	tracker      *tracker.Tracker
	reqDispatch  chan *request  // Dispatch channel to send requests and track then until fulfillment
	reqCancel    chan *cancel   // Dispatch channel to cancel pending requests and untrack them
	reqResend    chan *resend   // Dispatch channel to send follow-ups for still-pending requests
	resDispatch  chan *response // Dispatch channel to fulfil pending requests and untrack them
	blockReplies *peerReplies
	txReplies    *peerReplies

	chainConfig *params.ChainConfig // Chain configuration for fork-aware validation

	receiptBuffer     map[uint64]*receiptRequest // Partially collected eth/70 receipt responses, keyed by request ID
	receiptBufferLock sync.Mutex                 // Lock for protecting the receiptBuffer

	term chan struct{} // Termination channel to stop the broadcasters
	lock sync.RWMutex  // Mutex protecting the internal fields
}

// NewPeer create a wrapper for a network connection and negotiated  protocol
// version.
func NewPeer(version uint, p *p2p.Peer, rw p2p.MsgReadWriter, txpool TxPool, chainConfig *params.ChainConfig) *Peer {
	return newPeer(version, p, rw, txpool, chainConfig, peerpolicy.DefaultBurstLimits())
}

func newPeer(version uint, p *p2p.Peer, rw p2p.MsgReadWriter, txpool TxPool, chainConfig *params.ChainConfig, bursts peerpolicy.BurstLimits) *Peer {
	cap := p2p.Cap{Name: ProtocolName, Version: version}
	id := p.ID().String()
	peer := &Peer{
		id:              id,
		Peer:            p,
		rw:              rw,
		version:         version,
		limits:          newPeerLimits(bursts),
		td:              new(big.Int),
		knownTxs:        newKnownCache(maxKnownTxs),
		knownBlocks:     newKnownCache(maxKnownBlocks),
		queuedBlocks:    make(chan *blockPropagation, maxQueuedBlocks),
		queuedBlockAnns: make(chan *types.Block, maxQueuedBlockAnns),
		blockRangeReady: make(chan struct{}, 1),
		txBroadcast:     make(chan *txPropagation),
		txAnnounce:      make(chan *txPropagation),
		tracker:         tracker.New(cap, id, 5*time.Minute),
		reqDispatch:     make(chan *request),
		reqCancel:       make(chan *cancel),
		reqResend:       make(chan *resend),
		resDispatch:     make(chan *response),
		blockReplies:    newPeerReplies(bursts),
		txReplies:       newPeerReplies(bursts),
		txpool:          txpool,
		chainConfig:     chainConfig,
		receiptBuffer:   make(map[uint64]*receiptRequest),
		term:            make(chan struct{}),
	}
	// Start up all the broadcasters
	go peer.broadcastBlocks()
	go peer.broadcastTransactions()
	go peer.announceTransactions()
	go peer.dispatcher()
	go peer.sendReplies(peer.blockReplies)
	go peer.sendReplies(peer.txReplies)

	return peer
}

// Close signals the broadcast goroutine to terminate. Only ever call this if
// you created the peer yourself via NewPeer. Otherwise let whoever created it
// clean it up!
func (p *Peer) Close() {
	close(p.term)
}

// ID retrieves the peer's unique identifier.
func (p *Peer) ID() string {
	return p.id
}

// Version retrieves the peer's negotiated `eth` protocol version.
func (p *Peer) Version() uint {
	return p.version
}

// Head retrieves the current head hash and total difficulty of the peer.
func (p *Peer) Head() (hash common.Hash, td *big.Int) {
	p.lock.RLock()
	defer p.lock.RUnlock()

	copy(hash[:], p.head[:])
	return hash, new(big.Int).Set(p.td)
}

// SetHead updates the head hash and total difficulty of the peer.
func (p *Peer) SetHead(hash common.Hash, td *big.Int) {
	p.lock.Lock()
	defer p.lock.Unlock()

	copy(p.head[:], hash[:])
	p.td.Set(td)
}

// KnownBlock returns whether peer is known to already have a block.
func (p *Peer) KnownBlock(hash common.Hash) bool {
	return p.knownBlocks.Contains(hash)
}

// BlockRange returns the latest announced block range.
// This will be nil for peers below protocol version eth/69.
func (p *Peer) BlockRange() *BlockRangeUpdatePacket {
	return p.lastRange.Load()
}

// KnownTransaction returns whether peer is known to already have a transaction.
func (p *Peer) KnownTransaction(hash common.Hash) bool {
	return p.knownTxs.Contains(hash)
}

// markBlock marks a block as known for the peer, ensuring that the block will
// never be propagated to this particular peer.
func (p *Peer) markBlock(hash common.Hash) {
	// If we reached the memory allowance, drop a previously known block hash
	p.knownBlocks.Add(hash)
}

// markTransaction marks a transaction as known for the peer, ensuring that it
// will never be propagated to this particular peer.
func (p *Peer) markTransaction(hash common.Hash) {
	// If we reached the memory allowance, drop a previously known transaction hash
	p.knownTxs.Add(hash)
}

// SendTransactions sends transactions to the peer and includes the hashes
// in its transaction hash set for future reference.
//
// This method is a helper used by the async transaction sender. Don't call it
// directly as the queueing (memory) and transmission (bandwidth) costs should
// not be managed directly.
//
// The reasons this is public is to allow packages using this protocol to write
// tests that directly send messages without having to do the async queueing.
func (p *Peer) SendTransactions(txs types.Transactions) error {
	if err := p2p.Send(p.rw, TransactionsMsg, txs); err != nil {
		return err
	}
	for _, tx := range txs {
		p.knownTxs.Add(tx.Hash())
	}
	return nil
}

// AsyncSendTransactions queues a list of transactions (by hash) to eventually
// propagate to a remote peer. Excess hashes are not queued.
func (p *Peer) AsyncSendTransactions(hashes []common.Hash) {
	p.QueueTransactions(hashes)
}

// QueueTransactions is like AsyncSendTransactions but returns the hashes retained for sending.
func (p *Peer) QueueTransactions(hashes []common.Hash) []common.Hash {
	return p.queueTxPropagation(p.txBroadcast, hashes)
}

// sendPooledTransactionHashes sends transaction hashes (tagged with their type
// and size) to the peer and includes them in its transaction hash set for future
// reference.
//
// This method is a helper used by the async transaction announcer. Don't call it
// directly as the queueing (memory) and transmission (bandwidth) costs should
// not be managed directly.
func (p *Peer) sendPooledTransactionHashes(hashes []common.Hash, types []byte, sizes []uint32) error {
	if err := p2p.Send(p.rw, NewPooledTransactionHashesMsg, NewPooledTransactionHashesPacket{Types: types, Sizes: sizes, Hashes: hashes}); err != nil {
		return err
	}
	// Mark all the transactions as known, but ensure we don't overflow our limits
	p.knownTxs.Add(hashes...)
	return nil
}

// AsyncSendPooledTransactionHashes queues a list of transactions hashes to eventually
// announce to a remote peer.  Excess hashes are not queued.
func (p *Peer) AsyncSendPooledTransactionHashes(hashes []common.Hash) {
	p.QueuePooledTransactionHashes(hashes)
}

// QueuePooledTransactionHashes is like AsyncSendPooledTransactionHashes but
// returns the hashes retained for sending.
func (p *Peer) QueuePooledTransactionHashes(hashes []common.Hash) []common.Hash {
	return p.queueTxPropagation(p.txAnnounce, hashes)
}

// ReplyPooledTransactionsRLP is the response to RequestTxs.
func (p *Peer) ReplyPooledTransactionsRLP(id uint64, hashes []common.Hash, txs []rlp.RawValue) error {
	return p.replyPooledTransactionsRLP(id, hashes, txs, nil)
}

func (p *Peer) replyPooledTransactionsRLP(id uint64, hashes []common.Hash, txs []rlp.RawValue, reservation *replyReservation) error {
	// Not packed into PooledTransactionsResponse to avoid RLP decoding
	if err := p.queueReservedReply(PooledTransactionsMsg, &PooledTransactionsRLPPacket{
		RequestId:                     id,
		PooledTransactionsRLPResponse: txs,
	}, reservation); err != nil {
		return err
	}
	p.knownTxs.Add(hashes...)
	return nil
}

// SendNewBlockHashes announces the availability of a number of blocks through
// a hash notification.
func (p *Peer) SendNewBlockHashes(hashes []common.Hash, numbers []uint64) error {
	// Mark all the block hashes as known, but ensure we don't overflow our limits
	p.knownBlocks.Add(hashes...)

	request := make(NewBlockHashesPacket, len(hashes))
	for i := 0; i < len(hashes); i++ {
		request[i].Hash = hashes[i]
		request[i].Number = numbers[i]
	}
	return p2p.Send(p.rw, NewBlockHashesMsg, request)
}

// AsyncSendNewBlockHash queues the availability of a block for propagation to a
// remote peer. If the peer's broadcast queue is full, the event is silently
// dropped.
func (p *Peer) AsyncSendNewBlockHash(block *types.Block) {
	select {
	case p.queuedBlockAnns <- block:
		// Mark all the block hash as known, but ensure we don't overflow our limits
		p.knownBlocks.Add(block.Hash())
	default:
		p.Log().Debug("Dropping block announcement", "number", block.NumberU64(), "hash", block.Hash())
	}
}

// SendNewBlock propagates an entire block to a remote peer.
func (p *Peer) SendNewBlock(block *types.Block, td *big.Int) error {
	// Mark all the block hash as known, but ensure we don't overflow our limits
	p.knownBlocks.Add(block.Hash())
	return p2p.Send(p.rw, NewBlockMsg, &NewBlockPacket{
		Block: block,
		TD:    td,
	})
}

// AsyncSendNewBlock queues an entire block for propagation to a remote peer. If
// the peer's broadcast queue is full, the event is silently dropped.
func (p *Peer) AsyncSendNewBlock(block *types.Block, td *big.Int) {
	select {
	case p.queuedBlocks <- &blockPropagation{block: block, td: td}:
		// Mark all the block hash as known, but ensure we don't overflow our limits
		p.knownBlocks.Add(block.Hash())
	default:
		p.Log().Debug("Dropping block propagation", "number", block.NumberU64(), "hash", block.Hash())
	}
}

// ReplyBlockHeadersRLP is the response to GetBlockHeaders.
func (p *Peer) ReplyBlockHeadersRLP(id uint64, headers []rlp.RawValue) error {
	return p.queueReply(BlockHeadersMsg, &BlockHeadersRLPPacket{
		RequestId:               id,
		BlockHeadersRLPResponse: headers,
	})
}

// ReplyBlockBodiesRLP is the response to GetBlockBodies.
func (p *Peer) ReplyBlockBodiesRLP(id uint64, bodies []rlp.RawValue) error {
	// Not packed into BlockBodiesResponse to avoid RLP decoding
	return p.queueReply(BlockBodiesMsg, &BlockBodiesRLPPacket{
		RequestId:              id,
		BlockBodiesRLPResponse: bodies,
	})
}

// ReplyReceiptsRLP is the response to GetReceipts.
func (p *Peer) ReplyReceiptsRLP(id uint64, receipts []rlp.RawValue) error {
	return p.queueReply(ReceiptsMsg, &ReceiptsRLPPacket{
		RequestId:           id,
		ReceiptsRLPResponse: receipts,
	})
}

// ReplyReceiptsRLP70 is the response to GetReceipts on eth/70. lastBlockIncomplete
// tells the requester that the final block in the response was truncated and has to
// be resumed with a follow-up query.
func (p *Peer) ReplyReceiptsRLP70(id uint64, receipts []rlp.RawValue, lastBlockIncomplete bool) error {
	return p.queueReply(ReceiptsMsg, &ReceiptsRLPPacket70{
		RequestId:           id,
		LastBlockIncomplete: lastBlockIncomplete,
		ReceiptsRLPResponse: receipts,
	})
}

// RequestOneHeader is a wrapper around the header query functions to fetch a
// single header. It is used solely by the fetcher.
func (p *Peer) RequestOneHeader(hash common.Hash, sink chan *Response) (*Request, error) {
	p.Log().Debug("Fetching single header", "hash", hash)
	id := rand.Uint64()

	req := &Request{
		id:       id,
		sink:     sink,
		code:     GetBlockHeadersMsg,
		want:     BlockHeadersMsg,
		numItems: 1,
		data: &GetBlockHeadersPacket{
			RequestId: id,
			GetBlockHeadersRequest: &GetBlockHeadersRequest{
				Origin:  HashOrNumber{Hash: hash},
				Amount:  uint64(1),
				Skip:    uint64(0),
				Reverse: false,
			},
		},
	}
	if err := p.dispatchRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

// RequestHeadersByHash fetches a batch of blocks' headers corresponding to the
// specified header query, based on the hash of an origin block.
func (p *Peer) RequestHeadersByHash(origin common.Hash, amount int, skip int, reverse bool, sink chan *Response) (*Request, error) {
	p.Log().Debug("Fetching batch of headers", "count", amount, "fromhash", origin, "skip", skip, "reverse", reverse)
	id := rand.Uint64()

	req := &Request{
		id:       id,
		sink:     sink,
		code:     GetBlockHeadersMsg,
		want:     BlockHeadersMsg,
		numItems: amount,
		data: &GetBlockHeadersPacket{
			RequestId: id,
			GetBlockHeadersRequest: &GetBlockHeadersRequest{
				Origin:  HashOrNumber{Hash: origin},
				Amount:  uint64(amount),
				Skip:    uint64(skip),
				Reverse: reverse,
			},
		},
	}
	if err := p.dispatchRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

// RequestHeadersByNumber fetches a batch of blocks' headers corresponding to the
// specified header query, based on the number of an origin block.
func (p *Peer) RequestHeadersByNumber(origin uint64, amount int, skip int, reverse bool, sink chan *Response) (*Request, error) {
	p.Log().Debug("Fetching batch of headers", "count", amount, "fromnum", origin, "skip", skip, "reverse", reverse)
	id := rand.Uint64()

	req := &Request{
		id:       id,
		sink:     sink,
		code:     GetBlockHeadersMsg,
		want:     BlockHeadersMsg,
		numItems: amount,
		data: &GetBlockHeadersPacket{
			RequestId: id,
			GetBlockHeadersRequest: &GetBlockHeadersRequest{
				Origin:  HashOrNumber{Number: origin},
				Amount:  uint64(amount),
				Skip:    uint64(skip),
				Reverse: reverse,
			},
		},
	}
	if err := p.dispatchRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

// RequestBodies fetches a batch of blocks' bodies corresponding to the hashes
// specified.
func (p *Peer) RequestBodies(hashes []common.Hash, sink chan *Response) (*Request, error) {
	p.Log().Debug("Fetching batch of block bodies", "count", len(hashes))
	id := rand.Uint64()

	req := &Request{
		id:       id,
		sink:     sink,
		code:     GetBlockBodiesMsg,
		want:     BlockBodiesMsg,
		numItems: len(hashes),
		data: &GetBlockBodiesPacket{
			RequestId:             id,
			GetBlockBodiesRequest: hashes,
		},
	}
	if err := p.dispatchRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

// RequestReceipts fetches a batch of transaction receipts from a remote node.
// gasUsed and numbers carry the gas used and block number of each requested block;
// eth/70 needs them to bound the size of a truncated response before accepting it.
func (p *Peer) RequestReceipts(hashes []common.Hash, gasUsed []uint64, numbers []uint64, sink chan *Response) (*Request, error) {
	p.Log().Debug("Fetching batch of receipts", "count", len(hashes))
	id := rand.Uint64()

	if p.version >= ETH70 {
		req := &Request{
			id:       id,
			sink:     sink,
			code:     GetReceiptsMsg,
			want:     ReceiptsMsg,
			numItems: len(hashes),
			data: &GetReceiptsPacket70{
				RequestId:              id,
				FirstBlockReceiptIndex: 0,
				GetReceiptsRequest:     hashes,
			},
			// The buffer entry lives and dies with the request: the dispatcher
			// releases it if the request is cancelled or fails to send, while
			// a completed response consumes it on the delivery path.
			cleanup: func() {
				p.receiptBufferLock.Lock()
				delete(p.receiptBuffer, id)
				p.receiptBufferLock.Unlock()
			},
		}
		p.receiptBufferLock.Lock()
		p.receiptBuffer[id] = &receiptRequest{
			request: hashes,
			gasUsed: gasUsed,
			numbers: numbers,
		}
		p.receiptBufferLock.Unlock()

		if err := p.dispatchRequest(req); err != nil {
			// The response that would have cleared this entry is never coming.
			p.receiptBufferLock.Lock()
			delete(p.receiptBuffer, id)
			p.receiptBufferLock.Unlock()
			return nil, err
		}
		return req, nil
	}

	req := &Request{
		id:       id,
		sink:     sink,
		code:     GetReceiptsMsg,
		want:     ReceiptsMsg,
		numItems: len(hashes),
		data: &GetReceiptsPacket{
			RequestId:          id,
			GetReceiptsRequest: hashes,
		},
	}
	if err := p.dispatchRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

// requestPartialReceipts re-requests the remainder of a partially delivered
// receipt request under its original id.
func (p *Peer) requestPartialReceipts(id uint64) error {
	p.receiptBufferLock.Lock()

	// Do not re-request for the stale request
	buffer, ok := p.receiptBuffer[id]
	if !ok {
		p.receiptBufferLock.Unlock()
		return nil
	}
	lastBlock := len(buffer.list) - 1
	lastReceipt := buffer.list[lastBlock].items.Len()

	hashes := buffer.request[lastBlock:]
	p.receiptBufferLock.Unlock()

	// The follow-up continues the original request under its original id,
	// hand it to the dispatcher as a resend operation. The dispatcher only
	// sends it if the original request is still pending, or silently drop
	// the request if the original one is cancelled (with no error returned).
	return p.dispatchResend(id, GetReceiptsMsg, len(hashes), &GetReceiptsPacket70{
		RequestId:              id,
		FirstBlockReceiptIndex: uint64(lastReceipt),
		GetReceiptsRequest:     hashes,
	})
}

// bufferReceipts validates a receipt packet and buffers it while the last block of the
// response is still incomplete. Once the response completes, the previously collected
// receipts are merged back in.
func (p *Peer) bufferReceipts(requestId uint64, receiptLists []*ReceiptList69, lastBlockIncomplete bool) error {
	p.receiptBufferLock.Lock()
	defer p.receiptBufferLock.Unlock()

	// Short circuit for a canceled response.
	buffer := p.receiptBuffer[requestId]
	if buffer == nil {
		return nil
	}
	// An empty response means the peer likely does not have the requested receipts, and
	// is forwarded to the internal handler as-is. An empty response that also claims to
	// be incomplete is contradictory and rejected.
	if len(receiptLists) == 0 {
		delete(p.receiptBuffer, requestId)

		if lastBlockIncomplete {
			return errors.New("invalid empty receipt response with incomplete flag")
		}
		return nil
	}
	if lastBlockIncomplete {
		// Prevent sending a single empty receipt.
		if len(receiptLists) == 1 && receiptLists[0].items.Len() == 0 {
			delete(p.receiptBuffer, requestId)
			return errors.New("no receipt delivered in incomplete receipt response")
		}
		lastBlock := len(receiptLists) - 1
		if len(buffer.list) > 0 {
			lastBlock += len(buffer.list) - 1
		}
		if lastBlock >= len(buffer.gasUsed) {
			delete(p.receiptBuffer, requestId)
			return errors.New("receipt response longer than the request")
		}
		logSize, err := p.validateLastBlockReceipt(receiptLists, requestId, buffer.gasUsed[lastBlock], buffer.numbers[lastBlock])
		if err != nil {
			delete(p.receiptBuffer, requestId)
			return err
		}
		// Buffer the response, joining the block that spans the packet boundary.
		if len(buffer.list) > 0 {
			buffer.list[len(buffer.list)-1].Append(receiptLists[0])
			buffer.list = append(buffer.list, receiptLists[1:]...)
		} else {
			buffer.list = receiptLists
		}
		buffer.lastLogSize = logSize
		return nil
	}
	// Nothing was buffered previously, so the response stands on its own.
	if len(buffer.list) == 0 {
		delete(p.receiptBuffer, requestId)
		return nil
	}
	// Aggregate the buffered result into the final packet.
	buffer.list[len(buffer.list)-1].Append(receiptLists[0])
	buffer.list = append(buffer.list, receiptLists[1:]...)
	return nil
}

// flushReceipts retrieves the merged receipt lists from the buffer and drops the buffer
// entry. It returns nil if no buffered data exists.
func (p *Peer) flushReceipts(requestId uint64) []*ReceiptList69 {
	p.receiptBufferLock.Lock()
	defer p.receiptBufferLock.Unlock()

	buffer, ok := p.receiptBuffer[requestId]
	if !ok {
		return nil
	}
	delete(p.receiptBuffer, requestId)

	return buffer.list
}

// validateLastBlockReceipt bounds a truncated receipt response and returns the log size
// of the last block's receipts. It is only called while lastBlockIncomplete is set.
//
// The response that finally completes a pending block is deliberately not checked here:
// once reassembled, the block's receipts are verified against its receipt trie root,
// which is also where the Madhugiri-gated state-sync exclusion is applied. Only the
// intermediate chunks, which no root covers, need these cheaper bounds.
//
// The caller must hold receiptBufferLock.
func (p *Peer) validateLastBlockReceipt(receiptLists []*ReceiptList69, id uint64, gasUsed uint64, number uint64) (uint64, error) {
	lastReceipts := receiptLists[len(receiptLists)-1]

	// A block already partway through retrieval carries its progress in the buffer:
	//   [[receipt1], [receipt1, receipt2]], incomplete = true
	//   [[receipt3, receipt4]],             incomplete = true  <<--
	//   [[receipt5], [receipt1]],           incomplete = false
	// which is only reachable with a single-element response over a non-empty buffer.
	var (
		previousTxs int
		previousLog uint64
	)
	if buffer, ok := p.receiptBuffer[id]; ok && len(buffer.list) > 0 && len(receiptLists) == 1 {
		previousTxs = buffer.list[len(buffer.list)-1].items.Len()
		previousLog = buffer.lastLogSize
	}

	// Verify that the number of receipts delivered is one the block's gas could pay for.
	minTxGas := params.TxGas
	if p.chainConfig != nil && p.chainConfig.IsAmsterdam(new(big.Int).SetUint64(number)) {
		minTxGas = minTxGasAmsterdam
	}
	// A Bor block carries one extra receipt for the state-sync transaction, which burns
	// no gas and so is not accounted for by the gas-derived bound.
	if uint64(previousTxs+lastReceipts.items.Len()) > gasUsed/minTxGas+1 {
		// bufferReceipts drops the buffer entry for any error returned here.
		return 0, errors.New("total number of tx exceeded limit")
	}
	logSize, err := lastReceipts.LogsSize()
	if err != nil {
		return 0, err
	}
	// Verify that the overall downloaded receipt size does not exceed the block gas limit.
	if previousLog+logSize > gasUsed/params.LogDataGas {
		return 0, fmt.Errorf("total download receipt size exceeded the limit")
	}
	return previousLog + logSize, nil
}

// RequestTxs fetches a batch of transactions from a remote node.
func (p *Peer) RequestTxs(id uint64, hashes []common.Hash) error {
	p.Log().Debug("Fetching batch of transactions", "count", len(hashes))

	err := p.tracker.Track(tracker.Request{
		ID:       id,
		ReqCode:  GetPooledTransactionsMsg,
		RespCode: PooledTransactionsMsg,
		Size:     len(hashes),
	})
	if err != nil {
		return err
	}
	return p2p.Send(p.rw, GetPooledTransactionsMsg, &GetPooledTransactionsPacket{
		RequestId:                    id,
		GetPooledTransactionsRequest: hashes,
	})
}

// IsTrusted returns whether the peer is a trusted peer or not.
func (p *Peer) IsTrusted() bool {
	return p.Info().Network.Trusted
}

// IsStatic returns whether the peer is a static peer or not.
func (p *Peer) IsStatic() bool {
	return p.Static()
}

// SendBlockRangeUpdate sends a notification about our available block range to the peer.
func (p *Peer) SendBlockRangeUpdate(msg BlockRangeUpdatePacket) error {
	if p.version < ETH69 {
		return nil
	}
	return p2p.Send(p.rw, BlockRangeUpdateMsg, &msg)
}

// AsyncSendBlockRangeUpdate queues a block range update for the peer. Only the
// latest update is kept: a newer one replaces an update that is still waiting.
func (p *Peer) AsyncSendBlockRangeUpdate(msg BlockRangeUpdatePacket) {
	p.queuedBlockRange.Store(&msg)
	select {
	case p.blockRangeReady <- struct{}{}:
	default:
	}
}

// sendQueuedBlockRange writes the waiting block range update, if there is one.
// There is none when an earlier wake-up already took it.
func (p *Peer) sendQueuedBlockRange() error {
	msg := p.queuedBlockRange.Swap(nil)
	if msg == nil {
		return nil
	}
	return p.SendBlockRangeUpdate(*msg)
}

// knownCache is a cache for known hashes.
type knownCache struct {
	hashes mapset.Set[common.Hash]
	max    int
}

// newKnownCache creates a new knownCache with a max capacity.
func newKnownCache(max int) *knownCache {
	return &knownCache{
		max:    max,
		hashes: mapset.NewSet[common.Hash](),
	}
}

// Add adds a list of elements to the set.
func (k *knownCache) Add(hashes ...common.Hash) {
	for k.hashes.Cardinality() > max(0, k.max-len(hashes)) {
		k.hashes.Pop()
	}
	for _, hash := range hashes {
		k.hashes.Add(hash)
	}
}

// Contains returns whether the given item is in the set.
func (k *knownCache) Contains(hash common.Hash) bool {
	return k.hashes.Contains(hash)
}

// Cardinality returns the number of elements in the set.
func (k *knownCache) Cardinality() int {
	return k.hashes.Cardinality()
}

// Remove removes a list of elements from the set.
func (k *knownCache) Remove(hashes ...common.Hash) {
	for _, hash := range hashes {
		k.hashes.Remove(hash)
	}
}

// ForgetTransactions removes the given transaction hashes from the peer's
// known transaction set, allowing them to be re-broadcast to this peer.
func (p *Peer) ForgetTransactions(hashes []common.Hash) {
	p.knownTxs.Remove(hashes...)
}
