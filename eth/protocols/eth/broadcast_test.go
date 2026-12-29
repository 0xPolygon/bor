// Copyright 2024 The go-ethereum Authors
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
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

func TestTxPropagationRetention(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		queued, incoming, want int
		failed                 bool
	}{
		{"empty", 0, 0, 0, false},
		{"available", 0, 3, 3, false},
		{"oversized", 0, 6, 4, false},
		{"partial", 2, 3, 2, false},
		{"full", 4, 1, 0, false},
		{"lowered limit", 6, 1, 0, false},
		{"failed", 0, 2, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := []common.Hash{{1}, {2}, {3}, {4}, {5}, {6}}[:tc.queued]
			hashes := []common.Hash{{5}, {6}, {7}, {8}, {9}, {10}}[:tc.incoming]
			batch := &txPropagation{hashes: hashes, retained: make(chan []common.Hash, 1)}
			queue := retainTxPropagation(slices.Clone(previous), batch, 4, tc.failed)
			retained := <-batch.retained
			if !slices.Equal(retained, hashes[:tc.want]) || !slices.Equal(queue, append(slices.Clone(previous), retained...)) {
				t.Fatal("retention discarded queued hashes or acknowledged rejected hashes")
			}
		})
	}
}

func TestPeerStaticAnnouncementCapacity(t *testing.T) {
	stop := make(chan struct{})
	remote := limitsTestServer(t, nil, nil, func(*p2p.Peer, p2p.MsgReadWriter) error { <-stop; return nil })
	connected := make(chan *p2p.Peer, 1)
	local := limitsTestServer(t, nil, nil, func(p *p2p.Peer, _ p2p.MsgReadWriter) error {
		connected <- p
		<-stop
		return nil
	})
	t.Cleanup(func() { close(stop) })
	remote.AddPeer(local.Self())
	var connection *p2p.Peer
	select {
	case connection = <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("inbound peer did not connect")
	}
	source, sink := p2p.MsgPipe()
	defer source.Close()
	defer sink.Close()
	pool := &broadcastTestPool{tx: types.NewTx(&types.LegacyTx{})}
	peer := NewPeer(ETH68, connection, source, pool, nil)
	defer peer.Close()
	if len(peer.QueuePooledTransactionHashes([]common.Hash{pool.tx.Hash()})) != 1 {
		t.Fatal("initial announcement was not retained")
	}
	local.AddPeer(remote.Self())
	hashes := make([]common.Hash, maxQueuedTxAnns+1)
	if retained := peer.QueuePooledTransactionHashes(hashes); len(retained) != len(hashes) {
		t.Fatalf("runtime static peer retained %d of %d announcements", len(retained), len(hashes))
	}
}

type broadcastTestPool struct {
	TxPool
	tx *types.Transaction
}

func (p *broadcastTestPool) Get(common.Hash) *types.Transaction { return p.tx }
func (p *broadcastTestPool) GetMetadata(common.Hash) *txpool.TxMetadata {
	return &txpool.TxMetadata{Type: p.tx.Type(), Size: p.tx.Size()}
}

func TestTxPropagationRejectsFailedWriter(t *testing.T) {
	for _, announce := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			pool := &broadcastTestPool{tx: types.NewTx(&types.LegacyTx{})}
			peer := NewPeer(ETH68, p2p.NewPeer(enode.ID{1}, "", nil), &replyTestRW{err: io.ErrClosedPipe}, pool, nil)
			defer peer.Close()
			send := peer.QueueTransactions
			if announce {
				send = peer.QueuePooledTransactionHashes
			}
			first := pool.tx.Hash()
			if got := send([]common.Hash{first}); !slices.Equal(got, []common.Hash{first}) {
				t.Fatal("initial propagation was not retained")
			}
			synctest.Wait()
			rejected := common.Hash{2}
			if len(send([]common.Hash{rejected})) != 0 || peer.KnownTransaction(rejected) {
				t.Fatal("failed writer accepted or marked the rejected transaction known")
			}
		})
	}
}

func TestTxPropagationAfterClose(t *testing.T) {
	peer := &Peer{term: make(chan struct{})}
	peer.Close()
	if len(peer.QueueTransactions([]common.Hash{{1}})) != 0 || len(peer.QueuePooledTransactionHashes([]common.Hash{{1}})) != 0 {
		t.Fatal("closed peer accepted transactions")
	}
}

func TestAsyncSendBlockRangeUpdate(t *testing.T) {
	for _, tc := range []struct {
		name             string
		version          uint
		stalled, resumed []uint64
	}{
		{"eth68 sends nothing", ETH68, nil, nil},
		{"eth69 keeps only the latest waiting update", ETH69, []uint64{1, 3}, []uint64{4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				local, remote := p2p.MsgPipe()
				pool := &broadcastTestPool{tx: types.NewTx(&types.LegacyTx{})}
				peer := NewPeer(tc.version, p2p.NewPeer(enode.ID{1}, "", nil), local, pool, nil)
				defer peer.Close()
				defer remote.Close()

				// Nobody reads yet, so the first update stays in the writer.
				peer.AsyncSendBlockRangeUpdate(BlockRangeUpdatePacket{LatestBlock: 1})
				synctest.Wait()
				peer.AsyncSendBlockRangeUpdate(BlockRangeUpdatePacket{LatestBlock: 2})
				peer.AsyncSendBlockRangeUpdate(BlockRangeUpdatePacket{LatestBlock: 3})

				got := make(chan uint64, 8)
				go readBlockRangeUpdates(t, remote, got)
				synctest.Wait()
				if updates := drainBlockRangeUpdates(got); !slices.Equal(updates, tc.stalled) {
					t.Fatalf("updates after a stalled read: got %v, want %v", updates, tc.stalled)
				}

				// A wake-up with nothing queued is skipped and the writer keeps running.
				peer.blockRangeReady <- struct{}{}
				synctest.Wait()
				peer.AsyncSendBlockRangeUpdate(BlockRangeUpdatePacket{LatestBlock: 4})
				synctest.Wait()
				if updates := drainBlockRangeUpdates(got); !slices.Equal(updates, tc.resumed) {
					t.Fatalf("updates after an empty wake-up: got %v, want %v", updates, tc.resumed)
				}
			})
		})
	}
}

func TestBlockRangeBroadcastStopsAfterFailedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := &broadcastTestPool{tx: types.NewTx(&types.LegacyTx{})}
		peer := NewPeer(ETH69, p2p.NewPeer(enode.ID{1}, "", nil), &replyTestRW{err: io.ErrClosedPipe}, pool, nil)
		defer peer.Close()

		peer.AsyncSendBlockRangeUpdate(BlockRangeUpdatePacket{LatestBlock: 1})
		synctest.Wait()
		peer.AsyncSendBlockRangeUpdate(BlockRangeUpdatePacket{LatestBlock: 2})
		synctest.Wait()
		if peer.queuedBlockRange.Load() == nil {
			t.Fatal("broadcaster took another update after a failed write")
		}
	})
}

func readBlockRangeUpdates(t *testing.T, rw p2p.MsgReader, got chan<- uint64) {
	for {
		msg, err := rw.ReadMsg()
		if err != nil {
			return
		}
		var update BlockRangeUpdatePacket
		if msg.Code != BlockRangeUpdateMsg {
			t.Errorf("unexpected message code %#x", msg.Code)
			return
		}
		if err := msg.Decode(&update); err != nil {
			t.Errorf("failed to decode block range update: %v", err)
			return
		}
		got <- update.LatestBlock
	}
}

func drainBlockRangeUpdates(ch <-chan uint64) []uint64 {
	var updates []uint64
	for {
		select {
		case n := <-ch:
			updates = append(updates, n)
		default:
			return updates
		}
	}
}
