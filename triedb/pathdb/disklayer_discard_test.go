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

package pathdb

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
)

// newSlowPreloadConfig returns a database holding a storage trie for addr and
// a config that preloads addr at 1B/s. The trie's 8 leaves of 10KB exceed the
// 64KB burst, so the preload waits in the rate limiter until it is stopped.
func newSlowPreloadConfig(t *testing.T, addr common.Address) (ethdb.Database, *Config) {
	t.Helper()
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	diskdb := rawdb.NewMemoryDatabase()
	slots := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	rawdb.WriteStorageTrieNode(diskdb, accountHash, nil, encodeBranchNode(t, slots, bytes.Repeat([]byte{0xab}, 32)))
	leaf := encodeShortNode(t, nibblesToCompact([]byte{0x0f}, true), bytes.Repeat([]byte{0xbb}, 10*1024))
	for _, i := range slots {
		rawdb.WriteStorageTrieNode(diskdb, accountHash, []byte{i}, leaf)
	}
	config := *Defaults
	config.AddressCacheSizes = map[common.Address]int{addr: 1024 * 1024}
	config.PreloadRateLimit = 1
	return diskdb, &config
}

// interruptedPreloads counts the captured records of a preload of accountHash
// that was stopped before it completed.
func interruptedPreloads(h *capturingHandler, accountHash common.Hash) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	var n int
	for _, r := range h.records {
		owner, ok := recordAttr(r, "account hash")
		if ok && owner.String() == accountHash.Hex() && strings.HasPrefix(r.Message, "Preload interrupted") {
			n++
		}
	}
	return n
}

// TestDiskLayerDiscardReleasesCaches checks that discard stops the address
// cache preload of a disk layer and empties its clean caches.
func TestDiskLayerDiscardReleasesCaches(t *testing.T) {
	addr := common.HexToAddress("0x4444444444444444444444444444444444444444")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	diskdb, config := newSlowPreloadConfig(t, addr)

	h := installCapturingHandler(t)
	db := New(diskdb, config, false)
	defer db.Close()

	disk := db.tree.bottom()
	nodeKeys := [][]byte{append(accountHash.Bytes(), 0x0f), {0x0f}} // address cache, common cache
	for _, key := range nodeKeys {
		disk.nodes.Set(key, []byte{0x01})
	}
	disk.states.Set(accountHash.Bytes(), []byte{0x01})

	disk.discard()

	if n := interruptedPreloads(h, accountHash); n != 1 {
		t.Fatalf("expected discard to stop the preload, %d stopped", n)
	}
	for _, key := range nodeKeys {
		if disk.nodes.Has(key) {
			t.Errorf("expected discard to empty the node caches, %x is still cached", key)
		}
	}
	if disk.states.Has(accountHash.Bytes()) {
		t.Error("expected discard to empty the state cache")
	}
}

// TestFailedJournalLoadReleasesDiscardedDiskLayer checks that when the disk
// layer section of a journal decodes but a diff layer after it does not, the
// disk layer built from the journal is released: its preload is stopped, while
// the preload of the disk layer replacing it keeps running.
func TestFailedJournalLoadReleasesDiscardedDiskLayer(t *testing.T) {
	addr := common.HexToAddress("0x5555555555555555555555555555555555555555")
	diskdb, config := newSlowPreloadConfig(t, addr)

	db := New(diskdb, config, false)
	if err := db.Journal(db.tree.bottom().rootHash()); err != nil {
		t.Fatalf("failed to journal: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("failed to close: %v", err)
	}
	diffRoot, err := rlp.EncodeToBytes(common.HexToHash("0x01"))
	if err != nil {
		t.Fatalf("failed to encode diff layer root: %v", err)
	}
	rawdb.WriteTrieJournal(diskdb, append(rawdb.ReadTrieJournal(diskdb), diffRoot...))

	h := installCapturingHandler(t)
	db = New(diskdb, config, false)
	defer db.Close()

	if !h.contains("Failed to load journal, discard it") {
		t.Fatal("expected the journal to be discarded")
	}
	if n := interruptedPreloads(h, crypto.Keccak256Hash(addr.Bytes())); n != 1 {
		t.Fatalf("expected only the discarded disk layer's preload to be stopped, %d stopped", n)
	}
}
