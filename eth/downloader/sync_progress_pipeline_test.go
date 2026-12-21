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
	"context"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestSyncCompletedProgressPipelinedImport(t *testing.T) {
	for _, path := range []string{"downloaded", "broadcast", "already advertised", "exempt"} {
		for _, outcome := range []string{"valid", "root mismatch", "SRC failure"} {
			t.Run(path+"/"+outcome, func(t *testing.T) {
				tester, block, release := newPipelinedProgressTester(t, outcome)
				d := tester.downloader
				d.cancelCh = make(chan struct{})
				d.queue.Prepare(1, FullSync)
				parentTD := tester.chain.GetTd(block.ParentHash(), block.NumberU64()-1)
				advertised := new(big.Int).Add(parentTD, block.Difficulty())
				d.syncProgress = d.startSyncProgress(FullSync, advertised, false)
				if path == "exempt" {
					d.syncProgress = nil
				}
				if path == "downloaded" {
					d.queue.headerHead = block.Hash()
				}
				insert := func() error {
					_, err := tester.chain.InsertChain(types.Blocks{block}, false)
					return err
				}
				if path == "already advertised" {
					if err := insert(); err != nil {
						t.Fatal(err)
					}
					d.syncProgress = d.startSyncProgress(FullSync, advertised, false)
					insert = func() error { return nil }
				}
				imported := make(chan error, 1)
				if path == "broadcast" {
					go func(fn func() error) { imported <- fn() }(insert)
					insert = func() error { return <-imported }
				}
				fetcherDone := make(chan struct{})
				done := make(chan error, 1)
				go func() {
					done <- d.spawnSync([]func() error{func() error {
						defer close(fetcherDone)
						return insert()
					}})
				}()
				<-fetcherDone
				if tester.chain.CurrentBlock().Hash() != block.Hash() {
					t.Fatal("pending block was not published before verification")
				}
				select {
				case err := <-done:
					t.Fatalf("sync completed before root verification: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
				release()
				select {
				case err := <-done:
					if outcome == "valid" {
						if err != nil {
							t.Fatal(err)
						}
					} else {
						if err == nil || !strings.Contains(err.Error(), outcome) {
							t.Fatalf("sync error = %v, want %s", err, outcome)
						}
						if tester.chain.CurrentBlock().Hash() != block.ParentHash() || tester.chain.GetCanonicalHash(block.NumberU64()) != (common.Hash{}) {
							t.Fatal("failed import remained canonical")
						}
					}
				case <-time.After(5 * time.Second):
					t.Fatal("sync did not finish after verification")
				}
			})
		}
	}
}

func TestSyncCompletedProgressPipelinedCancellation(t *testing.T) {
	for _, stop := range []string{"cancel", "terminate"} {
		t.Run(stop, func(t *testing.T) {
			tester, block, release := newPipelinedProgressTester(t, "valid")
			d := tester.downloader
			d.cancelCh = make(chan struct{})
			done := make(chan error, 1)
			imported := make(chan struct{})
			go func() {
				done <- d.spawnSync([]func() error{func() error {
					defer close(imported)
					_, err := tester.chain.InsertChain(types.Blocks{block}, false)
					return err
				}})
			}()
			<-imported
			if stop == "cancel" {
				d.Cancel()
			} else {
				d.Terminate()
			}
			select {
			case err := <-done:
				if !errors.Is(err, errCanceled) {
					t.Fatalf("sync error = %v, want cancellation", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancellation waited for held verification")
			}
			release()
		})
	}
}

func newPipelinedProgressTester(t *testing.T, outcome string) (*downloadTester, *types.Block, func()) {
	t.Helper()
	config := core.DefaultConfig()
	config.EnablePipelinedImportSRC = true
	tester := newTesterWithConfig(t, nil, config)
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	tester.chain.SetSRCHookForTesting(func(uint64) {
		<-gate
		if outcome == "SRC failure" {
			panic("SRC failure")
		}
	})
	t.Cleanup(func() {
		release()
		tester.terminate()
	})
	block := testChainBase.blocks[1]
	if outcome == "root mismatch" {
		header := block.Header()
		header.Root = common.HexToHash("0xdeadbeef")
		block = types.NewBlockWithHeader(header).WithBody(*block.Body())
	}
	return tester, block, release
}

func TestSyncCompletedProgressRolledBackInitialHead(t *testing.T) {
	tester, block, release := newPipelinedProgressTester(t, "root mismatch")
	_, err := tester.chain.InsertChain(types.Blocks{block}, false)
	if err != nil {
		t.Fatal(err)
	}
	d := tester.downloader
	d.cancelCh = make(chan struct{})
	d.queue.Prepare(1, FullSync)
	d.queue.headerHead = block.Hash()
	advertised := tester.chain.GetTd(block.Hash(), block.NumberU64())
	d.syncProgress = d.startSyncProgress(FullSync, advertised, false)
	release()
	if _, _, _, err := tester.chain.ValidatedSyncProgress(context.Background(), block.Hash()); err == nil {
		t.Fatal("expected the concurrent collector to roll back the initial head")
	}
	if err := d.spawnSync([]func() error{func() error { return nil }}); !errors.Is(err, errStallingPeer) {
		t.Fatalf("sync credited a rolled-back initial head: %v", err)
	}
}

func TestSyncCompletedProgressAlreadyCancelled(t *testing.T) {
	for _, stop := range []string{"cancel", "terminate"} {
		t.Run(stop, func(t *testing.T) {
			tester := newTester(t)
			defer tester.terminate()
			d := tester.downloader
			d.blockchain = &cancelledProgressChain{BlockChain: tester.chain, t: t}
			d.cancelCh = make(chan struct{})
			if stop == "cancel" {
				d.Cancel()
			} else {
				d.Terminate()
			}
			if err := d.spawnSync([]func() error{func() error { return nil }}); !errors.Is(err, errCanceled) {
				t.Fatalf("cancelled session returned %v", err)
			}
		})
	}
}

type cancelledProgressChain struct {
	BlockChain
	t *testing.T
}

func (chain *cancelledProgressChain) ValidatedSyncProgress(context.Context, common.Hash) (*big.Int, *big.Int, *big.Int, error) {
	chain.t.Error("cancelled session started import verification")
	return nil, nil, nil, nil
}

func TestSyncCompletedProgressMissingAdvertisedTD(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	for _, mode := range []SyncMode{FullSync, StatelessSync} {
		if progress := tester.downloader.startSyncProgress(mode, nil, false); progress != nil {
			t.Fatal("created progress requirements without advertised difficulty")
		}
	}
}

func TestSyncCompletedProgressStoredTipAtTarget(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()
	d := tester.downloader
	d.blockchain = &storedProgressChain{BlockChain: tester.chain}
	d.cancelCh = make(chan struct{})
	d.queue.Prepare(1, FullSync)
	d.queue.headerHead = common.HexToHash("0x1")
	d.syncProgress = &syncProgress{initialTD: big.NewInt(1), advertisedTD: big.NewInt(2)}
	if err := d.spawnSync([]func() error{func() error { return nil }}); err != nil {
		t.Fatalf("equal target TD was rejected: %v", err)
	}
}

type storedProgressChain struct {
	BlockChain
}

func (chain *storedProgressChain) ValidatedSyncProgress(context.Context, common.Hash) (*big.Int, *big.Int, *big.Int, error) {
	return big.NewInt(2), nil, big.NewInt(2), nil
}
