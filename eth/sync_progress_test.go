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

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

func TestChainSyncerCompletedProgress(t *testing.T) {
	for _, side := range []bool{false, true} {
		name := "canonical"
		if side {
			name = "retained side chain"
		}
		t.Run(name, func(t *testing.T) { testCompletedSyncProgress(t, side) })
	}
}

func testCompletedSyncProgress(t *testing.T, side bool) {
	t.Helper()
	target, cleanup := newChainSyncerTestHandler(t)
	t.Cleanup(cleanup)
	source, cleanupSource := newChainSyncerTestHandler(t)
	t.Cleanup(cleanupSource)
	honestSource, cleanupHonest := newChainSyncerTestHandler(t)
	t.Cleanup(cleanupHonest)
	blocks, _ := core.GenerateChain(honestSource.chain.Config(), honestSource.chain.Genesis(), ethash.NewFaker(), honestSource.database, 8, nil)
	insertSyncBlocks(t, honestSource, blocks)
	insertSyncBlocks(t, target, blocks[:4])
	sourceBlocks := blocks[:4]
	if side {
		sibling := retainedSyncSibling(t, honestSource, blocks)
		insertSyncBlocks(t, target, types.Blocks{sibling})
		sourceBlocks = append(types.Blocks{blocks[0], blocks[1], blocks[2]}, sibling)
	}
	insertSyncBlocks(t, source, sourceBlocks)
	target.snapSync.Store(false)
	target.maxPeers = 1
	stalled := connectSyncSource(t, target, source, 1)
	stalled.SetHead(source.chain.CurrentBlock().Hash(), new(big.Int).Lsh(big.NewInt(1), 96))
	honest := connectSyncSource(t, target, honestSource, 2)
	syncer := newChainSyncer(target)
	syncer.force = time.NewTimer(time.Hour)
	defer syncer.force.Stop()
	op, _ := syncer.nextSyncOp()
	if op == nil || op.peer.ID() != stalled.ID() {
		t.Fatal("expected source with highest advertised total difficulty")
	}
	err := target.doSync(op)
	if err == nil || target.downloader.PeerBackoff(stalled.ID()) <= 0 {
		t.Fatalf("sync result = %v, expected source backoff", err)
	}
	if target.chain.CurrentBlock().Hash() != blocks[3].Hash() {
		t.Fatal("retained blocks changed the canonical head")
	}
	syncer.onSyncDone(err)
	op, _ = syncer.nextSyncOp()
	if op == nil || op.peer.ID() != honest.ID() {
		t.Fatal("sync selection did not rotate to honest source")
	}
	if err := target.doSync(op); err != nil || target.chain.CurrentBlock().Hash() != blocks[7].Hash() {
		t.Fatalf("honest sync failed to advance head: %v", err)
	}
}

func insertSyncBlocks(t *testing.T, h *handler, blocks types.Blocks) {
	t.Helper()
	if _, err := h.chain.InsertChain(blocks, false); err != nil {
		t.Fatal(err)
	}
}

func retainedSyncSibling(t *testing.T, source *handler, blocks types.Blocks) *types.Block {
	t.Helper()
	for extra := 1; extra < 256; extra++ {
		sibling, _ := core.GenerateChain(source.chain.Config(), blocks[2], ethash.NewFaker(), source.database, 1, func(_ int, b *core.BlockGen) {
			b.SetExtra([]byte{byte(extra)})
		})
		if bytes.Compare(sibling[0].Hash().Bytes(), blocks[3].Hash().Bytes()) < 0 {
			return sibling[0]
		}
	}
	t.Fatal("could not construct retained sibling")
	return nil
}

func connectSyncSource(t *testing.T, target, source *handler, id byte) *eth.Peer {
	t.Helper()
	targetRW, sourceRW := p2p.MsgPipe()
	local := eth.NewPeer(eth.ETH69, p2p.NewPeer(enode.ID{id}, "source", nil), targetRW, target.txpool, nil)
	remote := eth.NewPeer(eth.ETH69, p2p.NewPeer(enode.ID{id + 10}, "target", nil), sourceRW, source.txpool, nil)
	head := source.chain.CurrentBlock()
	local.SetHead(head.Hash(), source.chain.GetTd(head.Hash(), head.Number.Uint64()))
	if err := target.peers.registerPeer(local, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := target.downloader.RegisterPeer(local.ID(), eth.ETH69, &ethPeer{Peer: local}); err != nil {
		t.Fatal(err)
	}
	source.blockFetcher.Start()
	done := make(chan error, 2)
	go func() { done <- eth.Handle((*ethHandler)(source), remote) }()
	go func() { done <- eth.Handle((*ethHandler)(target), local) }()
	t.Cleanup(func() {
		source.blockFetcher.Stop()
		targetRW.Close()
		sourceRW.Close()
		local.Close()
		remote.Close()
		for range 2 {
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("protocol handler did not stop")
			}
		}
	})
	return local
}
