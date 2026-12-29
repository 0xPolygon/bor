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

package state

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"sync"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type warmEntry struct {
	owner common.Hash
	path  []byte
	hash  common.Hash
	blob  []byte // private copy taken before Build
}

// collectRealWarmInput runs the real prefetcher over a committed state, detaches
// and drains it, and returns the quiesced input plus a private copy of every
// collected node for later comparison.
func collectRealWarmInput(t *testing.T) (*WarmSnapshotInput, []warmEntry) {
	t.Helper()

	addr := common.HexToAddress("0xaffeaffeaffeaffeaffeaffeaffeaffeaffeaffe")
	base := filledStateDB()
	root, _, err := base.CommitWithUpdate(1, false, false)
	require.NoError(t, err)

	statedb, err := New(root, base.db)
	require.NoError(t, err)
	storageRoot := statedb.getStateObject(addr).data.Root
	statedb.StartPrefetcher("warm-ownership", nil, nil)

	slots := make([]common.Hash, 0, 100)
	for i := 0; i < 100; i++ {
		slots = append(slots, common.BigToHash(big.NewInt(int64(i))))
	}
	require.NoError(t, statedb.prefetcher.prefetch(common.Hash{}, root, common.Address{}, []common.Address{addr}, nil, false))
	require.NoError(t, statedb.prefetcher.prefetch(crypto.Keccak256Hash(addr.Bytes()), storageRoot, addr, nil, slots, false))

	input, stats := statedb.DetachPrefetcher().StopAndCollectWarmSnapshot()
	require.NotNil(t, input)
	require.Positive(t, stats.AccountNodes)
	require.Positive(t, stats.StorageNodes)

	var entries []warmEntry
	for _, tr := range input.tries {
		for path, blob := range tr.Nodes {
			entries = append(entries, warmEntry{
				owner: tr.Owner,
				path:  []byte(path),
				hash:  crypto.Keccak256Hash(blob),
				blob:  bytes.Clone(blob),
			})
		}
	}
	return input, entries
}

// TestWarmSnapshotSurvivesFormerOwnerMutation hands a real prefetcher's warm
// nodes to a snapshot, then keeps rewriting the maps the nodes came from (and
// re-Building the consumed input) while readers look every node up. Run with
// -race: the snapshot must own its index, so map writes by the former owners
// can neither race with nor change what SRC reads.
func TestWarmSnapshotSurvivesFormerOwnerMutation(t *testing.T) {
	input, entries := collectRealWarmInput(t)
	formerOwners := input.tries

	snapshot := input.Build()
	require.Equal(t, len(entries), snapshot.Len())

	const readers, rounds = 4, 200
	var wg sync.WaitGroup
	errs := make(chan string, readers)
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				for _, e := range entries {
					got, ok := snapshot.Lookup(e.owner, e.path, e.hash)
					if !ok || !bytes.Equal(got, e.blob) {
						errs <- "warm node lost or changed after former owner mutation"
						return
					}
				}
			}
		}()
	}
	for i := 0; i < rounds; i++ {
		for _, tr := range formerOwners {
			clear(tr.Nodes)
			tr.Nodes[string(binary.BigEndian.AppendUint32(nil, uint32(i)))] = []byte{0xc0, byte(i)}
		}
		if again := input.Build(); again != nil {
			t.Error("consumed input built a second snapshot")
		}
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	require.Equal(t, len(entries), snapshot.Len())
}

// nibblePath encodes id as an 8-nibble trie path, the only shape the trie
// produces and the snapshot indexes.
func nibblePath(id uint32) []byte {
	path := make([]byte, 8)
	for i := range path {
		path[i] = byte(id>>(28-4*i)) & 0x0f
	}
	return path
}

func syntheticWarmTries(nodes, blobSize int) []TrieWarmNodes {
	tries := make([]TrieWarmNodes, 0, 8)
	perTrie := nodes / 8
	for owner := 0; owner < 8; owner++ {
		m := make(map[string][]byte, perTrie)
		for i := 0; i < perTrie; i++ {
			blob := make([]byte, blobSize)
			binary.BigEndian.PutUint32(blob, uint32(owner<<24|i))
			m[string(nibblePath(uint32(i)))] = blob
		}
		tries = append(tries, TrieWarmNodes{Owner: common.BigToHash(big.NewInt(int64(owner))), Nodes: m})
	}
	return tries
}

// TestWarmSnapshotBuildDoesNotCopyBlobs pins the ownership handoff: building a
// snapshot must not allocate per node, which a per-blob copy would.
func TestWarmSnapshotBuildDoesNotCopyBlobs(t *testing.T) {
	const nodes = 1024
	tries := syntheticWarmTries(nodes, 256)
	require.Equal(t, nodes, NewWarmSnapshot(tries).Len(), "every fixture node must be indexed")
	allocs := testing.AllocsPerRun(10, func() {
		NewWarmSnapshot(tries)
	})
	require.Less(t, allocs, float64(nodes/8), "Build allocates per node; blobs are being copied")
}

func TestWarmKeyPacking(t *testing.T) {
	owner := common.HexToHash("0x01")
	hash := common.HexToHash("0x02")

	// Go stores map keys over 128 bytes out of line, one allocation per entry.
	require.LessOrEqual(t, unsafe.Sizeof(warmKey{}), uintptr(128))

	full := make([]byte, 64)
	for i := range full {
		full[i] = byte(i % 16)
	}
	k, ok := makeWarmKey(owner, full, hash)
	require.True(t, ok, "64-nibble paths must be indexed")
	require.Equal(t, uint8(64), k.pathLen)

	_, ok = makeWarmKey(owner, append(full, 0), hash)
	require.False(t, ok, "paths longer than 64 nibbles are not indexed")
	_, ok = makeWarmKey(owner, []byte{0x01, 0x10}, hash)
	require.False(t, ok, "non-nibble bytes are not indexed")

	distinct := [][]byte{nil, {0}, {0, 0}, {1}, {0, 1}, {1, 0}, {0x0f}, {0x0f, 0}, {0x0a, 0x0b, 0x0c}}
	seen := make(map[warmKey]int, len(distinct))
	for i, p := range distinct {
		k, ok := makeWarmKey(owner, p, hash)
		require.True(t, ok)
		prev, dup := seen[k]
		require.False(t, dup, "paths %x and %x pack to the same key", distinct[prev], p)
		seen[k] = i
	}

	tries := []TrieWarmNodes{{Owner: owner, Nodes: map[string][]byte{string(full): []byte("deep-node")}}}
	snap := NewWarmSnapshot(tries)
	got, ok := snap.Lookup(owner, full, crypto.Keccak256Hash([]byte("deep-node")))
	require.True(t, ok)
	require.Equal(t, []byte("deep-node"), got)
	full[63] = 0x0e
	_, ok = snap.Lookup(owner, full, crypto.Keccak256Hash([]byte("deep-node")))
	require.False(t, ok, "a different last nibble must miss")
}

// BenchmarkWarmSnapshotLookup measures the per-read key construction SRC pays
// on every trie node fetch.
func BenchmarkWarmSnapshotLookup(b *testing.B) {
	tries := syntheticWarmTries(7168, 300)
	snap := NewWarmSnapshot(tries)
	owner := tries[3].Owner
	path := nibblePath(42)
	hash := crypto.Keccak256Hash(tries[3].Nodes[string(path)])
	if _, ok := snap.Lookup(owner, path, hash); !ok {
		b.Fatal("benchmark lookup must hit")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap.Lookup(owner, path, hash)
	}
}

// BenchmarkWarmSnapshotBuild uses a payload shaped like a mainnet block's warm
// set: about 7k nodes and 2 MiB of blobs.
func BenchmarkWarmSnapshotBuild(b *testing.B) {
	tries := syntheticWarmTries(7168, 300)
	if n := NewWarmSnapshot(tries).Len(); n != 7168 {
		b.Fatalf("indexed %d of 7168 fixture nodes", n)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		NewWarmSnapshot(tries)
	}
}
