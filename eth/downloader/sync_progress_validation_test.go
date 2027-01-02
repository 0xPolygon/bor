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

package downloader

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
)

func TestLegacySyncBoundaryProgress(t *testing.T) {
	for _, advancing := range []bool{false, true} {
		name := "retained"
		length := 800 / 4
		want := errStallingPeer
		if advancing {
			name, length, want = "advancing", 800/2, nil
		}
		t.Run(name, func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			initial := testChainBase.shorten(800 / 4)
			if _, err := tester.chain.InsertChain(initial.blocks[1:], false); err != nil {
				t.Fatal(err)
			}
			source := tester.newPeer("source", eth.ETH69, testChainBase.shorten(length).blocks[1:])
			target := tester.newPeer("target", eth.ETH69, testChainBase.blocks[1:])
			_, advertised := target.Head()
			if advancing {
				advertised = new(big.Int).Lsh(big.NewInt(1), 96)
			}
			advertiseSyncTD(tester, source, advertised)
			tester.downloader.syncInitHook = func(uint64, uint64) {
				if _, err := tester.chain.InsertChain(testChainBase.blocks[len(initial.blocks):], false); err != nil {
					t.Fatal(err)
				}
			}
			head, _ := source.Head()
			err := tester.downloader.LegacySync(source.id, head, advertised, nil, FullSync)
			if !errors.Is(err, want) {
				t.Fatalf("sync error = %v, want %v", err, want)
			}
		})
	}
}

func TestSyncCompletedProgressPrunedFork(t *testing.T) {
	for _, mode := range []SyncMode{FullSync, StatelessSync} {
		t.Run(mode.String(), func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			initial := testChainBase.shorten(800 / 4)
			if _, err := tester.chain.InsertChain(initial.blocks[1:], false); err != nil {
				t.Fatal(err)
			}
			light := testChainForkLightA.shorten(len(testChainBase.blocks) + 40)
			heavy := testChainForkHeavy.shorten(len(testChainBase.blocks) + 80)
			source := tester.newPeer("source", eth.ETH69, initial.blocks[1:])
			advertiseSyncTD(tester, source, new(big.Int).Lsh(big.NewInt(1), 96))
			d := tester.downloader
			d.cancelPeer = source.id
			d.queue.Prepare(1, mode)
			tip := light.blocks[len(light.blocks)-1]
			d.queue.headerHead = tip.Hash()
			d.syncProgress = d.startSyncProgress(mode, new(big.Int).Lsh(big.NewInt(1), 96), false)
			err := d.spawnSync([]func() error{func() error {
				if _, err := tester.chain.InsertChain(heavy.blocks[len(initial.blocks):], false); err != nil {
					return err
				}
				for _, block := range light.blocks[len(testChainBase.blocks) : len(light.blocks)-1] {
					parentTD := tester.chain.GetTd(block.ParentHash(), block.NumberU64()-1)
					rawdb.WriteBlock(d.stateDB, block)
					rawdb.WriteTd(d.stateDB, block.Hash(), block.NumberU64(), new(big.Int).Add(parentTD, block.Difficulty()))
				}
				if _, err := tester.chain.InsertChain(types.Blocks{tip}, false); err != nil {
					return err
				}
				if !tester.chain.HasBlock(tip.Hash(), tip.NumberU64()) || tester.chain.HasBlockAndState(tip.Hash(), tip.NumberU64()) {
					return errors.New("expected a retained block without executed state")
				}
				if mode == StatelessSync {
					return d.importBlockResultsStateless([]*fetchResult{{Header: tip.Header(), Transactions: tip.Transactions(), Uncles: tip.Uncles(), Withdrawals: tip.Withdrawals()}})
				}
				return nil
			}})
			if !errors.Is(err, errStallingPeer) {
				t.Fatalf("sync error = %v, want %v", err, errStallingPeer)
			}
		})
	}
}

func TestSyncCompletedProgressUnexecutedCanonicalTip(t *testing.T) {
	for _, mode := range []SyncMode{FullSync, StatelessSync} {
		t.Run(mode.String(), func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			source := tester.newPeer("source", eth.ETH69, testChainBase.shorten(800 / 2).blocks[1:])
			hash, advertised := source.Head()
			tip := source.chain.GetBlockByHash(hash)
			d := tester.downloader
			d.syncProgress = d.startSyncProgress(mode, advertised, false)
			d.queue.Prepare(1, mode)
			d.queue.headerHead = hash
			err := d.spawnSync([]func() error{func() error {
				rawdb.WriteBlock(d.stateDB, tip)
				rawdb.WriteTd(d.stateDB, hash, tip.NumberU64(), advertised)
				rawdb.WriteCanonicalHash(d.stateDB, hash, tip.NumberU64())
				return nil
			}})
			if !errors.Is(err, errStallingPeer) {
				t.Fatalf("sync error = %v, want %v", err, errStallingPeer)
			}
		})
	}
}

func TestSyncCompletedProgressDrainChannels(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	d := tester.downloader
	channels := []chan bool{d.queue.blockWakeCh, d.queue.receiptWakeCh, d.queue.witnessWakeCh}
	for _, ch := range channels {
		ch <- true
	}
	d.headerProcCh <- &headerTask{}
	d.drainSyncChannels()
	for _, ch := range channels {
		if len(ch) != 0 {
			t.Fatal("stale wake signal survived sync reset")
		}
	}
	if len(d.headerProcCh) != 0 {
		t.Fatal("stale header task survived sync reset")
	}
	d.drainSyncChannels()
}

func TestLegacySyncDrainsChannels(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	source := tester.newPeer("source", eth.ETH69, testChainBase.shorten(800 / 4).blocks[1:])
	d := tester.downloader
	channels := []chan bool{d.queue.blockWakeCh, d.queue.receiptWakeCh, d.queue.witnessWakeCh}
	for _, ch := range channels {
		ch <- true
	}
	d.headerProcCh <- &headerTask{}
	called := false
	d.syncInitHook = func(uint64, uint64) {
		called = true
		for _, ch := range channels {
			if len(ch) != 0 {
				t.Fatal("new sync retained a stale wake signal")
			}
		}
		if len(d.headerProcCh) != 0 {
			t.Fatal("new sync retained a stale header task")
		}
	}
	head, td := source.Head()
	if err := d.LegacySync(source.id, head, td, nil, FullSync); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("sync did not reach worker initialization")
	}
}

func TestSyncCompletedProgressBeaconNotification(t *testing.T) {
	for _, closed := range []bool{false, true} {
		tester := newTester(t)
		defer tester.terminate()
		ping := make(chan struct{})
		if closed {
			close(ping)
		}
		d := tester.downloader
		d.synchronising.Store(true)
		if err := d.synchronise("", common.Hash{}, nil, nil, FullSync, true, ping); !errors.Is(err, errBusy) {
			t.Fatalf("sync error = %v, want %v", err, errBusy)
		}
		select {
		case <-ping:
		default:
			t.Fatal("failed sync did not notify the beacon starter")
		}
	}
}

func TestLegacySyncStartupNotification(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	source := tester.newPeer("source", eth.ETH69, testChainBase.shorten(800 / 4).blocks[1:])
	ping := make(chan struct{})
	tester.downloader.syncInitHook = func(uint64, uint64) {
		select {
		case <-ping:
		default:
			t.Fatal("sync startup was not signalled before worker initialization")
		}
	}
	head, td := source.Head()
	if err := tester.downloader.synchronise(source.id, head, td, nil, FullSync, false, ping); err != nil {
		t.Fatal(err)
	}
}
