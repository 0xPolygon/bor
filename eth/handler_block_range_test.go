package eth

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
)

// The chain keeps importing while a connected peer reads nothing, and the peer
// gets a current block range once it reads again.
func TestBlockRangeUpdateWithUnreadPeer(t *testing.T) {
	handler := newTestHandler()
	defer handler.close()

	p2pSrc, p2pSink := p2p.MsgPipe()
	defer p2pSrc.Close()
	defer p2pSink.Close()

	src := eth.NewPeer(eth.ETH69, p2p.NewPeerPipe(enode.ID{1}, "", nil, p2pSrc), p2pSrc, handler.txpool, nil)
	sink := eth.NewPeer(eth.ETH69, p2p.NewPeerPipe(enode.ID{2}, "", nil, p2pSink), p2pSink, handler.txpool, nil)
	defer src.Close()
	defer sink.Close()

	go handler.handler.runEthPeer(sink, func(peer *eth.Peer) error {
		return eth.Handle((*ethHandler)(handler.handler), peer)
	})
	genesis := handler.chain.CurrentBlock()
	if err := src.Handshake(1, handler.chain, eth.BlockRangeUpdatePacket{
		LatestBlock:     genesis.Number.Uint64(),
		LatestBlockHash: genesis.Hash(),
	}); err != nil {
		t.Fatalf("failed to run protocol handshake: %v", err)
	}
	for start := time.Now(); handler.handler.peers.len() != 1; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("peer was not registered")
		}
	}

	// More head events than the head channel holds on top of the first update.
	blocks, _ := core.GenerateChain(params.TestChainConfig, handler.chain.Genesis(), ethash.NewFaker(), handler.db, chainHeadChanSize+3*32, nil)
	imported := make(chan error, 1)
	go func() {
		for i := range blocks {
			if _, err := handler.chain.InsertChain(blocks[i:i+1], false); err != nil {
				imported <- err
				return
			}
		}
		imported <- nil
	}()
	select {
	case err := <-imported:
		if err != nil {
			t.Fatalf("failed to import chain: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("chain import did not finish while the peer was not reading")
	}

	updates := make(chan uint64, len(blocks))
	go func() {
		for {
			msg, err := p2pSrc.ReadMsg()
			if err != nil {
				return
			}
			var update eth.BlockRangeUpdatePacket
			if msg.Code == eth.BlockRangeUpdateMsg && msg.Decode(&update) == nil {
				updates <- update.LatestBlock
			}
			msg.Discard()
		}
	}()
	head := handler.chain.CurrentBlock().Number.Uint64()
	for latest := uint64(0); head-latest >= 32; {
		select {
		case next := <-updates:
			if next <= latest {
				t.Fatalf("block range update went back from %d to %d", latest, next)
			}
			latest = next
		case <-time.After(10 * time.Second):
			t.Fatalf("no current block range update: latest %d, head %d", latest, head)
		}
	}
}
