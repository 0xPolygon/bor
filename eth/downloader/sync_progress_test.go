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
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
)

func TestLegacySyncKnownHeadBackoff(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	blocks := testChainBase.shorten(800 / 4).blocks[1:]
	if _, err := tester.chain.InsertChain(blocks, false); err != nil {
		t.Fatal(err)
	}
	source := tester.newPeer("known", eth.ETH69, blocks)
	head, _ := source.Head()
	advertised := new(big.Int).Lsh(big.NewInt(1), 96)
	advertiseSyncTD(tester, source, advertised)
	before := tester.chain.CurrentBlock().Hash()
	err := tester.downloader.LegacySync(source.id, head, advertised, nil, FullSync)
	if !errors.Is(err, errStallingPeer) {
		t.Fatalf("sync error = %v, want %v", err, errStallingPeer)
	}
	if tester.chain.CurrentBlock().Hash() != before {
		t.Fatal("known headers changed the canonical head")
	}
	if tester.downloader.PeerBackoff(source.id) <= 0 {
		t.Fatal("source was not backed off")
	}
	if tester.downloader.peers.Peer(source.id) == nil {
		t.Fatal("source was dropped instead of backed off")
	}
	if err := tester.downloader.LegacySync(source.id, head, advertised, nil, FullSync); !errors.Is(err, ErrPeerBackedOff) {
		t.Fatalf("second sync error = %v, want %v", err, ErrPeerBackedOff)
	}
	honest := tester.newPeer("honest", eth.ETH69, testChainBase.shorten(800 / 2).blocks[1:])
	honestHead, honestTD := honest.Head()
	if err := tester.downloader.LegacySync(honest.id, honestHead, honestTD, nil, FullSync); err != nil {
		t.Fatalf("honest sync failed: %v", err)
	}
	if tester.chain.CurrentBlock().Hash() != honestHead {
		t.Fatal("honest peer did not advance the canonical head")
	}
}

func TestSyncCompletedProgress(t *testing.T) {
	tests := []struct {
		name   string
		delta  int64
		result error
		want   error
	}{
		{"needs progress", 1, nil, errStallingPeer},
		{"equal", 0, nil, nil},
		{"lower", -1, nil, nil},
		{"cancelled", 1, errCanceled, errCanceled},
		{"invalid chain", 1, errInvalidChain, errInvalidChain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			local := tester.chain.CurrentBlock()
			td := new(big.Int).Add(tester.chain.GetTd(local.Hash(), local.Number.Uint64()), big.NewInt(tt.delta))
			source := tester.newPeer("source", eth.ETH69, testChainBase.shorten(800 / 4).blocks[1:])
			advertiseSyncTD(tester, source, td)
			tester.downloader.cancelPeer = source.id
			tester.downloader.queue.Prepare(1, FullSync)
			tester.downloader.queue.headerHead = local.Hash()
			tester.downloader.syncProgress = tester.downloader.startSyncProgress(FullSync, td, false)
			err := tester.downloader.spawnSync([]func() error{func() error { return tt.result }})
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestLegacySyncCatchup(t *testing.T) {
	for _, protocol := range []uint{eth.ETH68, eth.ETH69} {
		t.Run(fmt.Sprint(protocol), func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			source := tester.newPeer("source", protocol, testChainBase.blocks[1:])
			head, _ := source.Head()
			advertised := new(big.Int).Lsh(big.NewInt(1), 96)
			advertiseSyncTD(tester, source, advertised)
			if err := tester.downloader.LegacySync(source.id, head, advertised, nil, FullSync); err != nil {
				t.Fatal(err)
			}
			if tester.chain.CurrentBlock().Hash() != head {
				t.Fatal("catch-up did not reach source head")
			}
			if tester.downloader.PeerBackoff(source.id) != 0 {
				t.Fatal("progressing peer was backed off")
			}
		})
	}
}

func TestLegacySyncHigherTDReorganisation(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	light := testChainForkLightA.shorten(len(testChainBase.blocks) + 80)
	heavy := testChainForkHeavy.shorten(len(testChainBase.blocks) + 79)
	if _, err := tester.chain.InsertChain(light.blocks[1:], false); err != nil {
		t.Fatal(err)
	}
	source := tester.newPeer("source", eth.ETH69, heavy.blocks[1:])
	head, td := source.Head()
	if err := tester.downloader.LegacySync(source.id, head, td, nil, FullSync); err != nil {
		t.Fatal(err)
	}
	if tester.chain.CurrentBlock().Hash() != head {
		t.Fatal("shorter higher-TD chain did not become canonical")
	}
	if tester.downloader.PeerBackoff(source.id) != 0 {
		t.Fatal("source of a valid reorganisation was backed off")
	}
}

func TestLegacySyncStatelessKnownHead(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	blocks := testChainBase.shorten(800 / 4).blocks[1:]
	if _, err := tester.chain.InsertChain(blocks, false); err != nil {
		t.Fatal(err)
	}
	source := tester.newPeer("source", eth.ETH69, blocks)
	head, _ := source.Head()
	tester.downloader.setFastForwardBlock(tester.chain.CurrentBlock().Number.Uint64())
	advertised := new(big.Int).Lsh(big.NewInt(1), 96)
	advertiseSyncTD(tester, source, advertised)
	err := tester.downloader.LegacySync(source.id, head, advertised, nil, StatelessSync)
	if !errors.Is(err, errStallingPeer) {
		t.Fatalf("sync error = %v, want %v", err, errStallingPeer)
	}
	if tester.downloader.PeerBackoff(source.id) <= 0 {
		t.Fatal("stateless source was not backed off")
	}
}

func TestSyncCompletedProgressExempt(t *testing.T) {
	for _, mode := range []SyncMode{FullSync, SnapSync, StatelessSync} {
		t.Run(mode.String(), func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			tester.downloader.queue.Prepare(1, mode)
			tester.downloader.syncProgress = tester.downloader.startSyncProgress(mode, big.NewInt(1000000), mode != SnapSync)
			if mode == SnapSync {
				source := tester.newPeer("source", eth.ETH69, testChainBase.blocks[1:])
				tester.downloader.cancelPeer = source.id
			}
			if err := tester.downloader.spawnSync([]func() error{func() error { return nil }}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLegacySyncConcurrentProgress(t *testing.T) {
	for _, tt := range []struct {
		name   string
		length int
		want   error
	}{
		{"retained full sync", 800 / 4, errStallingPeer},
		{"advancing full sync", 800 / 2, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			initial := testChainBase.shorten(800 / 4)
			if _, err := tester.chain.InsertChain(initial.blocks[1:], false); err != nil {
				t.Fatal(err)
			}
			source := tester.newPeer("source", eth.ETH69, testChainBase.shorten(tt.length).blocks[1:])
			advertised := new(big.Int).Lsh(big.NewInt(1), 96)
			advertiseSyncTD(tester, source, advertised)
			var once sync.Once
			var importErr error
			var imported bool
			tester.downloader.chainInsertHook = func([]*fetchResult) {
				once.Do(func() {
					_, importErr = tester.chain.InsertChain(testChainBase.blocks[len(initial.blocks):], false)
					imported = true
				})
			}
			head, _ := source.Head()
			err := tester.downloader.LegacySync(source.id, head, advertised, nil, FullSync)
			if importErr != nil || !imported {
				t.Fatalf("concurrent import = %v, error = %v", imported, importErr)
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("sync error = %v, want %v", err, tt.want)
			}
			if tester.chain.CurrentBlock().Hash() != testChainBase.blocks[len(testChainBase.blocks)-1].Hash() {
				t.Fatal("concurrent import did not advance the canonical chain")
			}
			if backedOff := tester.downloader.PeerBackoff(source.id) > 0; backedOff != (tt.want != nil) {
				t.Fatalf("peer backoff = %v, want %v", backedOff, tt.want != nil)
			}
		})
	}
}

func TestSyncCompletedProgressConcurrentImports(t *testing.T) {
	for _, mode := range []SyncMode{FullSync, StatelessSync} {
		t.Run(mode.String(), func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			initial := testChainBase.shorten(800 / 4)
			if _, err := tester.chain.InsertChain(initial.blocks[1:], false); err != nil {
				t.Fatal(err)
			}
			source := tester.newPeer("source", eth.ETH69, initial.blocks[1:])
			advertiseSyncTD(tester, source, new(big.Int).Lsh(big.NewInt(1), 96))
			tester.downloader.cancelPeer = source.id
			tester.downloader.queue.Prepare(1, mode)
			tester.downloader.queue.headerHead = tester.chain.CurrentBlock().Hash()
			tester.downloader.syncProgress = tester.downloader.startSyncProgress(mode, new(big.Int).Lsh(big.NewInt(1), 96), false)
			err := tester.downloader.spawnSync([]func() error{func() error {
				_, err := tester.chain.InsertChain(testChainBase.blocks[len(initial.blocks):], false)
				return err
			}})
			if !errors.Is(err, errStallingPeer) {
				t.Fatalf("sync error = %v, want %v", err, errStallingPeer)
			}
			if tester.chain.CurrentBlock().Hash() != testChainBase.blocks[len(testChainBase.blocks)-1].Hash() {
				t.Fatal("concurrent import did not advance the canonical chain")
			}
		})
	}
}

func TestSyncCompletedProgressAdvancedTip(t *testing.T) {
	for _, mode := range []SyncMode{FullSync, StatelessSync} {
		t.Run(mode.String(), func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			initial := testChainBase.shorten(800 / 4)
			if _, err := tester.chain.InsertChain(initial.blocks[1:], false); err != nil {
				t.Fatal(err)
			}
			source := tester.newPeer("source", eth.ETH69, testChainBase.shorten(800 / 2).blocks[1:])
			advertiseSyncTD(tester, source, new(big.Int).Lsh(big.NewInt(1), 96))
			tip := source.chain.CurrentBlock()
			block := source.chain.GetBlockByHash(tip.Hash())
			results := []*fetchResult{{Header: tip, Transactions: block.Transactions(), Uncles: block.Uncles(), Withdrawals: block.Withdrawals()}}
			importResults := tester.downloader.importBlockResults
			if mode == StatelessSync {
				importResults = tester.downloader.importBlockResultsStateless
			}
			tester.downloader.cancelPeer = source.id
			tester.downloader.queue.Prepare(1, mode)
			tester.downloader.queue.headerHead = tip.Hash()
			tester.downloader.syncProgress = tester.downloader.startSyncProgress(mode, new(big.Int).Lsh(big.NewInt(1), 96), false)
			err := tester.downloader.spawnSync([]func() error{func() error {
				if _, err := tester.chain.InsertChain(testChainBase.blocks[len(initial.blocks):], false); err != nil {
					return err
				}
				return importResults(results)
			}})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSyncCompletedProgressCancelAndDrain(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	d := tester.downloader
	d.cancelCh = make(chan struct{})
	finished := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- d.spawnSync([]func() error{
			func() error { return errInvalidChain },
			func() error {
				<-d.cancelCh
				close(finished)
				return errCanceled
			},
		})
	}()
	select {
	case err := <-result:
		if !errors.Is(err, errInvalidChain) {
			t.Fatalf("sync error = %v, want %v", err, errInvalidChain)
		}
	case <-time.After(2 * time.Second):
		d.cancel()
		t.Fatal("failed sync did not cancel remaining workers")
	}
	select {
	case <-finished:
	default:
		t.Fatal("sync returned before its remaining worker exited")
	}
}

func TestSyncCompletedProgressErrorPriority(t *testing.T) {
	for _, results := range [][]error{{errCanceled, errInvalidChain}, {errInvalidChain, errCanceled}} {
		t.Run(fmt.Sprint(results), func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			errc := make(chan error, len(results))
			for _, err := range results {
				errc <- err
			}
			close(errc)
			if err := tester.downloader.waitSyncFetchers(errc, len(results)); !errors.Is(err, errInvalidChain) {
				t.Fatalf("sync error = %v, want %v", err, errInvalidChain)
			}
		})
	}
}

type syncProgressPeer struct {
	Peer
	td *big.Int
}

func (p *syncProgressPeer) Head() (common.Hash, *big.Int) {
	head, _ := p.Peer.Head()
	return head, new(big.Int).Set(p.td)
}

func advertiseSyncTD(tester *downloadTester, source *downloadTesterPeer, td *big.Int) {
	tester.downloader.peers.Peer(source.id).peer = &syncProgressPeer{Peer: source, td: td}
}
