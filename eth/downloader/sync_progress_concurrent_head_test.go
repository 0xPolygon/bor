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
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
)

func TestSyncCompletedProgressEmptyDownload(t *testing.T) {
	for _, mode := range []SyncMode{FullSync, StatelessSync} {
		t.Run(mode.String(), func(t *testing.T) {
			for _, tt := range []struct {
				name            string
				advertisedDelta int64
				scheduled       bool
				want            error
			}{
				{"target reached", 0, false, nil},
				{"target exceeded", -1, false, nil},
				{"target not reached", 1, false, errStallingPeer},
				{"retained headers", 0, true, errStallingPeer},
			} {
				t.Run(tt.name, func(t *testing.T) {
					tester := newTester(t)
					defer tester.terminate()
					blocks := testChainBase.shorten(800 / 4).blocks[1:]
					source := tester.newPeer("source", eth.ETH69, blocks)
					_, td := source.Head()
					advertised := new(big.Int).Add(td, big.NewInt(tt.advertisedDelta))
					d := tester.downloader
					d.syncProgress = d.startSyncProgress(mode, advertised, false)
					d.queue.Prepare(1, mode)
					if tt.scheduled {
						d.queue.headerHead = tester.chain.CurrentBlock().Hash()
					}
					err := d.spawnSync([]func() error{func() error {
						_, err := tester.chain.InsertChain(blocks, false)
						return err
					}})
					if !errors.Is(err, tt.want) {
						t.Fatalf("sync error = %v, want %v", err, tt.want)
					}
				})
			}
		})
	}
}

func TestLegacySyncConcurrentHead(t *testing.T) {
	for _, mode := range []SyncMode{FullSync, StatelessSync} {
		t.Run(mode.String(), func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			blocks := testChainBase.shorten(800 / 4).blocks[1:]
			source := tester.newPeer("source", eth.ETH69, blocks)
			head, td := source.Head()
			imported := false
			d := tester.downloader
			d.peers.Peer(source.id).peer = &syncHeadImportPeer{
				Peer: source,
				importHead: func() error {
					_, err := tester.chain.InsertChain(blocks, false)
					imported = true
					return err
				},
			}
			if mode == StatelessSync {
				d.setFastForwardBlock(blocks[len(blocks)-1].NumberU64())
			}
			if err := d.LegacySync(source.id, head, td, nil, mode); err != nil {
				t.Fatal(err)
			}
			if !imported || tester.chain.CurrentBlock().Hash() != head {
				t.Fatal("concurrent import did not reach the advertised head")
			}
			if mode == StatelessSync && d.queue.headerHead != (common.Hash{}) {
				t.Fatal("expected no scheduled headers after the concurrent import")
			}
			if d.PeerBackoff(source.id) != 0 {
				t.Fatal("caught-up source was backed off")
			}
		})
	}
}

func TestSyncCompletedProgressReorgedDownloadedTip(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	light := testChainForkLightA.shorten(len(testChainBase.blocks) + 80)
	heavy := testChainForkHeavy.shorten(len(testChainBase.blocks) + 79)
	d := tester.downloader
	tip := light.blocks[len(light.blocks)-1]
	source := tester.newPeer("source", eth.ETH69, light.blocks[1:])
	_, advertised := source.Head()
	d.cancelCh = make(chan struct{})
	d.queue.Prepare(1, FullSync)
	d.queue.headerHead = tip.Hash()
	d.syncProgress = d.startSyncProgress(FullSync, advertised, false)
	if err := d.spawnSync([]func() error{func() error {
		split := len(testChainBase.blocks) + 20
		if _, err := tester.chain.InsertChain(light.blocks[1:split], false); err != nil {
			return err
		}
		if _, err := tester.chain.InsertChain(heavy.blocks[1:], false); err != nil {
			return err
		}
		_, err := tester.chain.InsertChain(light.blocks[split:], false)
		return err
	}}); err != nil {
		t.Fatal(err)
	}
	if tester.chain.CurrentBlock().Hash() != heavy.blocks[len(heavy.blocks)-1].Hash() {
		t.Fatal("heavier broadcast did not remain canonical")
	}
	if tester.chain.GetCanonicalHash(tip.NumberU64()) == tip.Hash() {
		t.Fatal("downloaded tip remained canonical")
	}
	if !tester.chain.HasBlock(tip.Hash(), tip.NumberU64()) {
		t.Fatal("downloaded tip was not retained")
	}
}

func TestSyncCompletedProgressWithheldTip(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	light := testChainForkLightA.shorten(len(testChainBase.blocks) + 80)
	heavy := testChainForkHeavy.shorten(len(testChainBase.blocks) + 79)
	source := tester.newPeer("source", eth.ETH69, light.blocks[1:])
	tip := light.blocks[len(light.blocks)-1]
	_, advertised := source.Head()
	d := tester.downloader
	d.cancelCh = make(chan struct{})
	d.queue.Prepare(1, FullSync)
	d.queue.headerHead = tip.Hash()
	d.syncProgress = d.startSyncProgress(FullSync, advertised, false)
	rawdb.WriteHeader(d.stateDB, tip.Header())
	rawdb.WriteTd(d.stateDB, tip.Hash(), tip.NumberU64(), advertised)
	err := d.spawnSync([]func() error{func() error {
		_, err := tester.chain.InsertChain(heavy.blocks[1:], false)
		return err
	}})
	if !errors.Is(err, errStallingPeer) {
		t.Fatalf("sync error = %v, want %v", err, errStallingPeer)
	}
	if tester.chain.GetBlockByHash(tip.Hash()) != nil {
		t.Fatal("withheld tip unexpectedly has a body")
	}
}

type syncHeadImportPeer struct {
	Peer
	importHead func() error
}

func (p *syncHeadImportPeer) RequestHeadersByHash(origin common.Hash, amount int, skip int, reverse bool, sink chan *eth.Response) (*eth.Request, error) {
	if err := p.importHead(); err != nil {
		return nil, err
	}
	return p.Peer.RequestHeadersByHash(origin, amount, skip, reverse, sink)
}
