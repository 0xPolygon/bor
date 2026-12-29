// Copyright 2026 The go-ethereum Authors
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
	"bytes"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/fetcher"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
)

// unknownParentNewBlock encodes a NewBlock message for a block at number with
// txCount transactions and an unknown parent. Its body root is correct, so it
// passes the handler checks and reaches the block fetcher, which can never
// import it.
func unknownParentNewBlock(t *testing.T, number uint64, txCount int, salt byte) []byte {
	t.Helper()

	txs := make(types.Transactions, txCount)
	for i := range txs {
		txs[i] = types.NewTx(&types.LegacyTx{Nonce: uint64(i), Data: []byte{salt}})
	}
	header := &types.Header{
		ParentHash: common.Hash{salt},
		UncleHash:  types.EmptyUncleHash,
		TxHash:     types.DeriveSha(txs, trie.NewStackTrie(nil)),
		Difficulty: big.NewInt(1),
		Number:     new(big.Int).SetUint64(number),
		GasLimit:   30_000_000,
		Time:       1,
		Extra:      []byte{},
	}
	block := types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: txs})
	raw, err := rlp.EncodeToBytes(struct {
		Block *types.Block
		TD    *big.Int
	}{Block: block, TD: big.NewInt(1000)})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// floodNewBlocks connects one peer to a handler built with limits and sends
// count unknown-parent NewBlocks at the farthest queueable height. It returns
// once the fetcher has turned away want of them (per-peer limit, budget
// reject or eviction), and fails if the peer handler exits.
func floodNewBlocks(t *testing.T, limits fetcher.Limits, count, txCount int, want int64) {
	t.Helper()

	metrics.Enable()
	peerLimit := metrics.GetOrRegisterMeter("eth/fetcher/block/queue/peerlimit", nil)
	reject := metrics.GetOrRegisterMeter("eth/fetcher/block/queue/reject", nil)
	evict := metrics.GetOrRegisterMeter("eth/fetcher/block/queue/evict", nil)
	turnedAway := func() int64 {
		return peerLimit.Snapshot().Count() + reject.Snapshot().Count() + evict.Snapshot().Count()
	}
	start := turnedAway()

	h := newTestHandlerWithConfig(func(c *handlerConfig) *handlerConfig {
		c.blockFetcherLimits = limits
		return c
	})
	defer h.close()

	app, net := p2p.MsgPipe()
	peer := eth.NewPeer(eth.ETH68, p2p.NewPeerPipe(enode.ID{1}, "peer", nil, net), net, nil, nil)
	defer peer.Close()
	defer app.Close()

	done := make(chan error, 1)
	go func() { done <- eth.Handle((*ethHandler)(h.handler), peer) }()

	// The fetcher queues blocks at most 192 (maxQueueDist) above the head.
	number := h.chain.CurrentBlock().Number.Uint64() + 192
	for i := 0; i < count; i++ {
		raw := unknownParentNewBlock(t, number, txCount, byte(i+1))
		if err := app.WriteMsg(p2p.Msg{Code: eth.NewBlockMsg, Size: uint32(len(raw)), Payload: bytes.NewReader(raw)}); err != nil {
			t.Fatalf("message %d: %v", i+1, err)
		}
	}
	deadline := time.Now().Add(20 * time.Second)
	for turnedAway()-start < want {
		select {
		case err := <-done:
			t.Fatalf("peer handler exited: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("fetcher turned away %d blocks, want %d", turnedAway()-start, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestNewBlockFloodBounded sends a NewBlock flood through the real eth.Handle
// loop: one peer sends many unverifiable NewBlocks at head+192. The per-peer
// count limit must turn away every block past the limit, and the byte budget
// must turn away blocks past the budget and keep queued bytes within it.
func TestNewBlockFloodBounded(t *testing.T) {
	queuedBytes := metrics.GetOrRegisterGauge("eth/fetcher/block/queue/bytes", nil)

	t.Run("per_peer_count", func(t *testing.T) {
		const sent, perPeer = 40, 16
		floodNewBlocks(t, fetcher.Limits{QueuedBlocksPerPeer: perPeer}, sent, 100, sent-perPeer)
	})
	t.Run("byte_budget", func(t *testing.T) {
		// About 0.85 MiB charged per block (2000 txs * 384 B overhead, a
		// fixed 1.5 KiB per block, plus the encoded size), so a 1 MiB
		// budget holds one block at a time.
		const sent, budget = 8, 1 << 20
		floodNewBlocks(t, fetcher.Limits{QueuedBytes: budget}, sent, 2000, sent-1)
		if got := queuedBytes.Snapshot().Value(); got <= 0 || got > budget {
			t.Fatalf("queued bytes %d, want in (0, %d]", got, budget)
		}
	})
}
