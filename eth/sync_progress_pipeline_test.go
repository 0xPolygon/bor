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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/eth/downloader"
)

func TestChainSyncerPipelinedVerification(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "verified"
		if fail {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.EnablePipelinedImportSRC = true
			target, cleanup := newChainSyncerTestHandlerWithConfig(t, config)
			t.Cleanup(cleanup)
			source, cleanupSource := newChainSyncerTestHandler(t)
			t.Cleanup(cleanupSource)
			blocks, _ := core.GenerateChain(source.chain.Config(), source.chain.Genesis(), ethash.NewFaker(), source.database, 1, nil)
			insertSyncBlocks(t, source, blocks)
			gate, entered := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(gate) }) }
			t.Cleanup(release)
			target.chain.SetSRCHookForTesting(func(uint64) {
				close(entered)
				<-gate
				if fail {
					panic("SRC failure")
				}
			})
			peer := connectSyncSource(t, target, source, 1)
			head, td := peer.Head()
			done := make(chan error, 1)
			go func() {
				done <- target.doSync(&chainSyncOp{mode: downloader.FullSync, peer: peer, head: head, td: td})
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("sync returned without verification: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("sync did not start root verification")
			}
			select {
			case err := <-done:
				t.Fatalf("sync returned before verification finished: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if target.synced.Load() {
				t.Fatal("synced features enabled before root verification")
			}
			release()
			select {
			case err := <-done:
				if fail {
					if err == nil || !strings.Contains(err.Error(), "SRC failure") || target.synced.Load() {
						t.Fatalf("failed verification enabled synced features: err=%v, synced=%v", err, target.synced.Load())
					}
					if target.downloader.PeerBackoff(peer.ID()) != 0 || target.peers.peer(peer.ID()) == nil {
						t.Fatal("verification failure was attributed to the sync peer")
					}
				} else if err != nil || !target.synced.Load() {
					t.Fatalf("verified sync did not enable synced features: err=%v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("sync did not finish after root verification")
			}
		})
	}
}
