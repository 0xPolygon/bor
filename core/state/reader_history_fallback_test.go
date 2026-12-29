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
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/pathdb"
	"github.com/holiman/uint256"
)

const (
	fallbackMaxDiffLayers = 2  // diff layers kept above the disk layer
	fallbackInitBlocks    = 4  // initial blocks, so that block 0 is already in the history
	fallbackFillers       = 64 // accounts rewritten per block, keeps the trie a few levels deep
)

var (
	fallbackAddr   = common.HexToAddress("0x1000000000000000000000000000000000000001") // rewritten every block
	fallbackStatic = common.HexToAddress("0x1000000000000000000000000000000000000002") // written in block 0 only
	fallbackSlot   = common.HexToHash("0x01")
)

// fallbackValue is the nonce, balance and slot value written by block idx.
func fallbackValue(idx int) uint64 { return uint64(idx) + 1 }

// fallbackFiller returns the i-th filler account address.
func fallbackFiller(i int) common.Address { return common.BigToAddress(big.NewInt(int64(0x10000 + i))) }

// historyChain is a path-scheme state database with a small diff layer limit,
// so that every commit flattens the bottom diff layer into the disk layer.
type historyChain struct {
	t     *testing.T
	tdb   *triedb.Database
	db    *CachingDB
	roots []common.Hash
	shift uint64 // added to the values of new blocks, to build a different branch
}

// newHistoryChain creates a chain of fallbackInitBlocks blocks. With indexing,
// it waits until the state history indexer is initialised; later commits index
// their history synchronously.
func newHistoryChain(t *testing.T, indexing bool) *historyChain {
	t.Helper()
	disk, err := rawdb.Open(rawdb.NewMemoryDatabase(), rawdb.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tdb := triedb.NewDatabase(disk, &triedb.Config{PathDB: &pathdb.Config{
		EnableStateIndexing: indexing,
		TrieCleanSize:       256 * 1024,
		StateCleanSize:      256 * 1024,
		WriteBufferSize:     256 * 1024,
		NoAsyncFlush:        true,
		MaxDiffLayers:       fallbackMaxDiffLayers,
	}})
	t.Cleanup(func() { tdb.Close() })

	c := &historyChain{t: t, tdb: tdb, db: NewDatabase(tdb, nil)}
	c.commit(fallbackInitBlocks)
	if indexing {
		c.waitHistoric(c.roots[0])
	}
	return c
}

// diskIndex returns the index of the block whose state is the disk layer.
func (c *historyChain) diskIndex() int { return len(c.roots) - 1 - fallbackMaxDiffLayers }

// commit adds n blocks on top of the head.
func (c *historyChain) commit(n int) {
	c.t.Helper()
	for range n {
		c.commitBlock()
	}
}

// commitBlock adds one block writing fallbackValue(idx) to the test account,
// its slot and all filler accounts.
func (c *historyChain) commitBlock() {
	c.t.Helper()
	idx := len(c.roots)
	parent := types.EmptyRootHash
	if idx > 0 {
		parent = c.roots[idx-1]
	}
	st, err := New(parent, c.db)
	if err != nil {
		c.t.Fatalf("open parent of block %d: %v", idx, err)
	}
	v := fallbackValue(idx) + c.shift
	if idx == 0 {
		st.SetNonce(fallbackStatic, 7, tracing.NonceChangeUnspecified)
		st.SetState(fallbackStatic, fallbackSlot, common.BigToHash(big.NewInt(42)))
	}
	for i := range fallbackFillers {
		st.SetNonce(fallbackFiller(i), v, tracing.NonceChangeUnspecified)
	}
	st.SetNonce(fallbackAddr, v, tracing.NonceChangeUnspecified)
	st.SetBalance(fallbackAddr, uint256.NewInt(10*v), tracing.BalanceChangeUnspecified)
	st.SetState(fallbackAddr, fallbackSlot, common.BigToHash(new(big.Int).SetUint64(v)))
	root, err := st.Commit(uint64(idx), true, false)
	if err != nil {
		c.t.Fatalf("commit block %d: %v", idx, err)
	}
	c.roots = append(c.roots, root)
}

// waitHistoric polls until the state history of root can be opened. It only
// covers the asynchronous initialisation of the history indexer.
func (c *historyChain) waitHistoric(root common.Hash) {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := c.tdb.HistoricReader(root)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("state history of %x not available: %v", root, err)
		}
		time.Sleep(time.Millisecond)
	}
}

// open returns a StateDB for the state after block idx.
func (c *historyChain) open(idx int) *StateDB {
	c.t.Helper()
	st, err := New(c.roots[idx], c.db)
	if err != nil {
		c.t.Fatalf("open state %d: %v", idx, err)
	}
	return st
}

// historyFallbackOf returns the history fallback reader of r, nil if r has none.
func historyFallbackOf(t *testing.T, r Reader) *historyFallbackReader {
	t.Helper()
	rd, ok := r.(*reader)
	if !ok {
		t.Fatalf("unexpected reader type %T", r)
	}
	multi, ok := rd.StateReader.(*multiStateReader)
	if !ok {
		t.Fatalf("unexpected state reader type %T", rd.StateReader)
	}
	for i, sr := range multi.readers {
		if fb, ok := sr.(*historyFallbackReader); ok {
			if i != len(multi.readers)-1 {
				t.Fatalf("history fallback is reader %d of %d, want last", i, len(multi.readers))
			}
			return fb
		}
	}
	return nil
}

// fallbackOpened reports whether the fallback reader of st has opened the
// state history, i.e. whether a live read failed and the history served it.
func fallbackOpened(t *testing.T, st *StateDB) bool {
	t.Helper()
	fb := historyFallbackOf(t, st.reader)
	if fb == nil {
		return false
	}
	fb.lock.Lock()
	defer fb.lock.Unlock()
	return fb.reader != nil
}

// readKind selects what a test case reads through the opened state.
type readKind int

const (
	readAccount readKind = iota // nonce and balance of the rewritten account
	readStorage                 // slot of the rewritten account
	readStatic                  // account and slot not modified since block 0
)

// readCheck is the input of checkRead.
type readCheck struct {
	idx  int      // block the state was opened at
	kind readKind // what to read
}

// checkRead reads in.kind through st, opened at block in.idx, and compares the
// result with the values written by that block.
func checkRead(st *StateDB, in readCheck) error {
	idx := in.idx
	v := fallbackValue(idx)
	var got, want string
	switch in.kind {
	case readAccount:
		got = fmt.Sprintf("nonce %d balance %d", st.GetNonce(fallbackAddr), st.GetBalance(fallbackAddr).Uint64())
		want = fmt.Sprintf("nonce %d balance %d", v, 10*v)
	case readStorage:
		got = st.GetState(fallbackAddr, fallbackSlot).Hex()
		want = common.BigToHash(new(big.Int).SetUint64(v)).Hex()
	case readStatic:
		got = fmt.Sprintf("nonce %d slot %s", st.GetNonce(fallbackStatic), st.GetState(fallbackStatic, fallbackSlot).Hex())
		want = fmt.Sprintf("nonce 7 slot %s", common.BigToHash(big.NewInt(42)).Hex())
	}
	if err := st.Error(); err != nil {
		return fmt.Errorf("state %d: read failed: %w", idx, err)
	}
	if got != want {
		return fmt.Errorf("state %d: got %s, want %s", idx, got, want)
	}
	return nil
}

// TestReaderHistoryFallback opens a state near the bottom of the layer tree,
// commits blocks so that state is flattened out of the live layer tree, and
// reads through the already opened state.
func TestReaderHistoryFallback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		indexing     bool
		openAbove    int // opened block, relative to the disk layer
		commits      int // blocks committed after opening
		read         readKind
		wantErr      bool
		wantFallback bool // whether the state history must serve the read
	}{
		{name: "live state, no flatten", indexing: true, openAbove: 0, commits: 0, read: readAccount},
		{name: "disk layer flattened, account", indexing: true, openAbove: 0, commits: 1, read: readAccount, wantFallback: true},
		{name: "disk layer flattened, storage", indexing: true, openAbove: 0, commits: 1, read: readStorage, wantFallback: true},
		// The account written by the opened block itself may still be served
		// by the retained diff layer, so read an older account instead.
		{name: "bottom diff flattened, account", indexing: true, openAbove: 1, commits: 2, read: readStatic, wantFallback: true},
		{name: "bottom diff flattened, storage", indexing: true, openAbove: 1, commits: 2, read: readStorage, wantFallback: true},
		{name: "old value after later blocks", indexing: true, openAbove: 0, commits: 3, read: readAccount, wantFallback: true},
		{name: "unmodified account and slot", indexing: true, openAbove: 0, commits: 2, read: readStatic, wantFallback: true},
		{name: "no indexing, read fails", indexing: false, openAbove: 0, commits: 1, read: readAccount, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newHistoryChain(t, tt.indexing)
			idx := c.diskIndex() + tt.openAbove
			st := c.open(idx)
			c.commit(tt.commits)

			err := checkRead(st, readCheck{idx: idx, kind: tt.read})
			if tt.wantErr != (err != nil) {
				t.Fatalf("read error %v, want error %t", err, tt.wantErr)
			}
			if opened := fallbackOpened(t, st); opened != tt.wantFallback {
				t.Fatalf("history fallback used %t, want %t", opened, tt.wantFallback)
			}
		})
	}
}

// TestReaderHistoryFallbackPresence checks that the history fallback is only
// configured for path-scheme databases with indexed state history.
func TestReaderHistoryFallbackPresence(t *testing.T) {
	t.Parallel()

	pathDB := func(indexing bool) *triedb.Database {
		disk, err := rawdb.Open(rawdb.NewMemoryDatabase(), rawdb.OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return triedb.NewDatabase(disk, &triedb.Config{PathDB: &pathdb.Config{EnableStateIndexing: indexing}})
	}
	tests := []struct {
		name string
		tdb  func() *triedb.Database
		want bool
	}{
		{name: "hash scheme", tdb: func() *triedb.Database { return triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil) }},
		{name: "path scheme without indexing", tdb: func() *triedb.Database { return pathDB(false) }},
		{name: "path scheme with indexing", tdb: func() *triedb.Database { return pathDB(true) }, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tdb := tt.tdb()
			t.Cleanup(func() { tdb.Close() })

			r, err := NewDatabase(tdb, nil).Reader(types.EmptyRootHash)
			if err != nil {
				t.Fatal(err)
			}
			if got := historyFallbackOf(t, r) != nil; got != tt.want {
				t.Fatalf("history fallback configured %t, want %t", got, tt.want)
			}
		})
	}
}

// fillerRead is the input of readFillers.
type fillerRead struct {
	from, to, step int    // reads fillers from, from+step, ... below to
	want           uint64 // expected nonce of every filler
}

// readFillers reads the nonce of the filler accounts selected by in through st
// and compares it with in.want.
func readFillers(st *StateDB, in fillerRead) error {
	for i := in.from; i < in.to; i += in.step {
		nonce := st.GetNonce(fallbackFiller(i))
		if err := st.Error(); err != nil {
			return fmt.Errorf("filler %d: %w", i, err)
		}
		if nonce != in.want {
			return fmt.Errorf("filler %d: nonce %d, want %d", i, nonce, in.want)
		}
	}
	return nil
}

// TestReaderHistoryFallbackConcurrent reads through copies of one opened state
// from several goroutines while blocks are committed. The readers read half of
// their accounts from the live layer tree, then the rest while the opened state
// is flattened out of it and further blocks are committed. Every read must
// return the opened state's values.
func TestReaderHistoryFallbackConcurrent(t *testing.T) {
	t.Parallel()

	const (
		readers = 4
		commits = 4
		half    = fallbackFillers / 2
	)
	c := newHistoryChain(t, true)
	idx := c.diskIndex()
	st := c.open(idx)
	want := fallbackValue(idx)

	var (
		live, wg  sync.WaitGroup
		flattened = make(chan struct{})
		errs      = make(chan error, 2*readers)
	)
	for r := range readers {
		live.Add(1)
		wg.Add(1)
		// Each goroutine reads its own filler accounts through its own copy,
		// so every read reaches the shared reader instead of a cached object.
		go func(cpy *StateDB) {
			defer wg.Done()
			if err := readFillers(cpy, fillerRead{from: r, to: half, step: readers, want: want}); err != nil {
				errs <- fmt.Errorf("live read: %w", err)
			}
			live.Done()
			<-flattened
			if err := readFillers(cpy, fillerRead{from: half + r, to: fallbackFillers, step: readers, want: want}); err != nil {
				errs <- fmt.Errorf("read after flatten: %w", err)
			}
		}(st.Copy())
	}
	live.Wait()
	c.commit(1) // flattens the opened state out of the live layer tree
	close(flattened)
	c.commit(commits - 1)
	wg.Wait()

	for len(errs) > 0 {
		t.Error(<-errs)
	}
	if !fallbackOpened(t, st) {
		t.Fatal("history fallback not used after flatten")
	}
}

// TestHistoryFallbackReaderRetryOpen checks that a failed open of the state
// history, as happens while the state is still live, is retried on the next
// read once the state has been flattened into the history.
func TestHistoryFallbackReaderRetryOpen(t *testing.T) {
	t.Parallel()

	c := newHistoryChain(t, true)
	idx := len(c.roots) - 1
	fb := newHistoryFallbackReader(c.tdb, c.roots[idx])

	if _, err := fb.Account(fallbackAddr); err == nil {
		t.Fatal("history of the live head state opened, want error")
	}
	c.commit(fallbackMaxDiffLayers + 1)

	acct, err := fb.Account(fallbackAddr)
	if err != nil {
		t.Fatalf("read after flatten: %v", err)
	}
	if acct == nil || acct.Nonce != fallbackValue(idx) {
		t.Fatalf("account %+v, want nonce %d", acct, fallbackValue(idx))
	}
}

// TestHistoryFallbackReaderReadError checks the error paths of the history
// fallback reader: a failed open of the state history and a failed read
// through an already opened history. Both must return an error and a zero
// value; a failed read must keep the underlying cause.
func TestHistoryFallbackReaderReadError(t *testing.T) {
	t.Parallel()

	read := func(fb *historyFallbackReader, kind readKind) (bool, error) {
		if kind == readStorage {
			slot, err := fb.Storage(fallbackAddr, fallbackSlot)
			return slot != (common.Hash{}), err
		}
		acct, err := fb.Account(fallbackAddr)
		return acct != nil, err
	}
	rawRead := func(hr *pathdb.HistoricalStateReader, kind readKind) error {
		if kind == readStorage {
			_, err := hr.Storage(fallbackAddr, fallbackSlot)
			return err
		}
		_, err := hr.Account(fallbackAddr)
		return err
	}
	tests := []struct {
		name     string
		read     readKind
		flatten  bool // flatten the state into the history so the open succeeds
		disable  bool // disable the database after the open, so the read fails
		wantErr  bool
		wantSame bool // error must wrap the cause returned by the raw history reader
	}{
		{name: "account, open fails", read: readAccount, wantErr: true},
		{name: "storage, open fails", read: readStorage, wantErr: true},
		{name: "account, read succeeds", read: readAccount, flatten: true},
		{name: "storage, read succeeds", read: readStorage, flatten: true},
		{name: "account, read fails", read: readAccount, flatten: true, disable: true, wantErr: true, wantSame: true},
		{name: "storage, read fails", read: readStorage, flatten: true, disable: true, wantErr: true, wantSame: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newHistoryChain(t, true)
			idx := len(c.roots) - 1
			root := c.roots[idx]
			if tt.flatten {
				c.commit(fallbackMaxDiffLayers + 1)
			}
			fb := newHistoryFallbackReader(c.tdb, root)

			var cause error
			if tt.disable {
				// Open the fallback, and a raw reader of the same state for
				// the expected cause, while the database is still enabled.
				if _, err := read(fb, tt.read); err != nil {
					t.Fatalf("read before disable: %v", err)
				}
				raw, err := c.tdb.HistoricReader(root)
				if err != nil {
					t.Fatalf("open raw history reader: %v", err)
				}
				if err := c.tdb.Disable(); err != nil {
					t.Fatalf("disable: %v", err)
				}
				if cause = rawRead(raw, tt.read); cause == nil {
					t.Fatal("raw history read succeeded on a disabled database")
				}
			}
			found, err := read(fb, tt.read)
			if tt.wantErr != (err != nil) {
				t.Fatalf("error %v, want error %t", err, tt.wantErr)
			}
			if tt.wantErr && found {
				t.Fatal("non-zero value returned with an error")
			}
			if !tt.wantErr && !found {
				t.Fatal("zero value returned without an error")
			}
			if tt.wantSame && !errors.Is(err, cause) {
				t.Fatalf("error %v does not wrap the cause %v", err, cause)
			}
		})
	}
}

// TestHistoryFallbackRewind ensures that a state served by the history fallback
// never returns another state's values after the state histories are rewound:
// a rewind below the state, and a reorg that reuses the rewound state IDs for a
// different branch. The read must fail instead.
func TestHistoryFallbackRewind(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		reorg bool
	}{
		{name: "rewind below the opened state"},
		{name: "reorg reusing the state ids", reorg: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newHistoryChain(t, true)
			c.commit(2)
			idx := c.diskIndex()
			st := c.open(idx)
			c.commitBlock() // flatten past the opened state

			// The first read opens the history fallback.
			want := fallbackValue(idx)
			if got := st.GetNonce(fallbackAddr); got != want {
				t.Fatalf("nonce before rewind = %d, want %d (state error: %v)", got, want, st.Error())
			}
			if !fallbackOpened(t, st) {
				t.Fatal("history fallback not used")
			}
			target := idx - 2
			if err := c.tdb.Recover(c.roots[target]); err != nil {
				t.Fatalf("recover to block %d: %v", target, err)
			}
			n := len(c.roots)
			c.roots = c.roots[:target+1]
			if tt.reorg {
				c.shift = 0x60
				c.commit(n - len(c.roots))
				c.waitHistoric(c.roots[idx])
			}
			// A slot not read before forces a fresh read through the fallback.
			slot := st.GetState(fallbackAddr, fallbackSlot)
			if st.Error() == nil {
				t.Fatalf("read after rewind returned %x without error, want a state read error", slot)
			}
			if slot != (common.Hash{}) {
				t.Fatalf("read after rewind returned %x, want no value", slot)
			}
		})
	}
}
