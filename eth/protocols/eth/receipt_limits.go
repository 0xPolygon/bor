// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
// The go-ethereum library is distributed under the GNU Lesser General Public License v3.0.

package eth

import (
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/golang/snappy"
)

// maxIncompressibleReceiptsSize is the largest receipts payload whose
// worst-case snappy encoding still fits an RLPx frame.
const maxIncompressibleReceiptsSize = (maxReceiptsMessageSize - 32) * 6 / 7

// inboundSizeLimit only allows receipt responses above the regular message
// limit while this node has a receipt request in flight with the peer, so an
// unsolicited response cannot make the node decode a frame-sized message.
func (p *Peer) inboundSizeLimit(code uint64) uint64 {
	if code == ReceiptsMsg && p.receiptRequests.Load() == 0 {
		return maxMessageSize
	}
	return maxMessageSizeFor(code)
}

// trackReceiptRequest is only called from the dispatcher loop.
func (p *Peer) trackReceiptRequest(req *Request, delta int32) {
	if req.want == ReceiptsMsg {
		p.receiptRequests.Add(delta)
	}
}

// fitReceiptsReply drops trailing blocks from a receipts response until the
// encoded packet fits an RLPx frame, both as plain data and after snappy
// compression. The requester fetches the dropped blocks in a later request.
func fitReceiptsReply(id uint64, receipts []rlp.RawValue) []rlp.RawValue {
	receipts = trimReceiptsReply(id, receipts, maxReceiptsMessageSize)
	if receiptsPacketSize(id, receipts) <= maxIncompressibleReceiptsSize {
		return receipts
	}
	data, err := rlp.EncodeToBytes(&ReceiptsRLPPacket{RequestId: id, ReceiptsRLPResponse: receipts})
	if err == nil && len(snappy.Encode(nil, data)) <= maxReceiptsMessageSize {
		return receipts
	}
	return trimReceiptsReply(id, receipts, maxIncompressibleReceiptsSize)
}

func trimReceiptsReply(id uint64, receipts []rlp.RawValue, limit uint64) []rlp.RawValue {
	var content uint64
	for i, receipt := range receipts {
		content += uint64(len(receipt))
		if receiptsPacketContentSize(id, content) > limit {
			return receipts[:i]
		}
	}
	return receipts
}

func receiptsPacketSize(id uint64, receipts []rlp.RawValue) uint64 {
	var content uint64
	for _, receipt := range receipts {
		content += uint64(len(receipt))
	}
	return receiptsPacketContentSize(id, content)
}

func receiptsPacketContentSize(id uint64, content uint64) uint64 {
	return rlp.ListSize(uint64(rlp.IntSize(id)) + rlp.ListSize(content))
}
