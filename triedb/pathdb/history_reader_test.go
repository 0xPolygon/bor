// Copyright 2025 The go-ethereum Authors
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
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/

package pathdb

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/internal/testrand"
)

func waitIndexing(db *Database) {
	for {
		metadata := loadIndexMetadata(db.diskdb, typeStateHistory)
		if metadata != nil && metadata.Last >= db.tree.bottom().stateID() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func stateAvail(id uint64, env *tester) bool {
	if env.db.config.StateHistory == 0 {
		return true
	}
	dl := env.db.tree.bottom()
	if dl.stateID() <= env.db.config.StateHistory {
		return true
	}
	firstID := dl.stateID() - env.db.config.StateHistory + 1

	return id+1 >= firstID
}

func checkHistoricalState(env *tester, root common.Hash, id uint64, hr *historyReader) error {
	if !stateAvail(id, env) {
		return nil
	}

	// Short circuit if the historical state is no longer available
	if rawdb.ReadStateID(env.db.diskdb, root) == nil {
		return fmt.Errorf("state not found %d %x", id, root)
	}

	var (
		dl       = env.db.tree.bottom()
		stateID  = rawdb.ReadStateID(env.db.diskdb, root)
		accounts = env.snapAccounts[root]
		storages = env.snapStorages[root]
	)
	for addrHash, accountData := range accounts {
		latest, _ := dl.account(addrHash, 0)
		blob, err := hr.read(newAccountIdentQuery(env.accountPreimage(addrHash), addrHash), *stateID, dl.stateID(), latest)
		if err != nil {
			return err
		}
		if !bytes.Equal(accountData, blob) {
			return fmt.Errorf("wrong account data, expected %x, got %x", accountData, blob)
		}
	}
	for i := 0; i < len(env.roots); i++ {
		if env.roots[i] == root {
			break
		}
		// Find all accounts deleted in the past, ensure the associated data is null
		for addrHash := range env.snapAccounts[env.roots[i]] {
			if _, ok := accounts[addrHash]; !ok {
				latest, _ := dl.account(addrHash, 0)
				blob, err := hr.read(newAccountIdentQuery(env.accountPreimage(addrHash), addrHash), *stateID, dl.stateID(), latest)
				if err != nil {
					return err
				}
				if len(blob) != 0 {
					return fmt.Errorf("wrong account data, expected null, got %x", blob)
				}
			}
		}
	}
	for addrHash, slots := range storages {
		for slotHash, slotData := range slots {
			latest, _ := dl.storage(addrHash, slotHash, 0)
			blob, err := hr.read(newStorageIdentQuery(env.accountPreimage(addrHash), addrHash, env.hashPreimage(slotHash), slotHash), *stateID, dl.stateID(), latest)
			if err != nil {
				return err
			}
			if !bytes.Equal(slotData, blob) {
				return fmt.Errorf("wrong storage data, expected %x, got %x", slotData, blob)
			}
		}
	}
	for i := 0; i < len(env.roots); i++ {
		if env.roots[i] == root {
			break
		}
		// Find all storage slots deleted in the past, ensure the associated data is null
		for addrHash, slots := range env.snapStorages[env.roots[i]] {
			for slotHash := range slots {
				_, ok := storages[addrHash]
				if ok {
					_, ok = storages[addrHash][slotHash]
				}
				if !ok {
					latest, _ := dl.storage(addrHash, slotHash, 0)
					blob, err := hr.read(newStorageIdentQuery(env.accountPreimage(addrHash), addrHash, env.hashPreimage(slotHash), slotHash), *stateID, dl.stateID(), latest)
					if err != nil {
						return err
					}
					if len(blob) != 0 {
						return fmt.Errorf("wrong storage data, expected null, got %x", blob)
					}
				}
			}
		}
	}
	return nil
}

func TestHistoryReader(t *testing.T) {
	testHistoryReader(t, 0)  // with all histories reserved
	testHistoryReader(t, 10) // with latest 10 histories reserved
}

func testHistoryReader(t *testing.T, historyLimit uint64) {
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	//log.SetDefault(log.NewLogger(log.NewTerminalHandlerWithLevel(os.Stderr, log.LevelDebug, true)))
	config := &testerConfig{
		stateHistory: historyLimit,
		layers:       64,
		enableIndex:  true,
	}
	env := newTester(t, config)
	defer env.release()
	waitIndexing(env.db)

	var (
		roots = env.roots
		dl    = env.db.tree.bottom()
		hr    = newHistoryReader(env.db.diskdb, env.db.stateFreezer)
	)
	for i, root := range roots {
		if root == dl.rootHash() {
			break
		}
		if err := checkHistoricalState(env, root, uint64(i+1), hr); err != nil {
			t.Fatal(err)
		}
	}

	// Pile up more histories on top, ensuring the historic reader is not affected
	env.extend(4)
	waitIndexing(env.db)

	for i, root := range roots {
		if root == dl.rootHash() {
			break
		}
		if err := checkHistoricalState(env, root, uint64(i+1), hr); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHistoricalStateReader(t *testing.T) {
	maxDiffLayers = 4
	defer func() {
		maxDiffLayers = 128
	}()

	//log.SetDefault(log.NewLogger(log.NewTerminalHandlerWithLevel(os.Stderr, log.LevelDebug, true)))
	config := &testerConfig{
		stateHistory: 0,
		layers:       64,
		enableIndex:  true,
	}
	env := newTester(t, config)
	defer env.release()
	waitIndexing(env.db)

	// non-canonical state
	fakeRoot := testrand.Hash()
	rawdb.WriteStateID(env.db.diskdb, fakeRoot, 10)

	_, err := env.db.HistoricReader(fakeRoot)
	if err == nil {
		t.Fatal("expected error")
	}
	t.Log(err)

	// canonical state
	realRoot := env.roots[9]
	_, err = env.db.HistoricReader(realRoot)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

// TestHistoricalStateReaderStaleDiskLayerRetry ensures that when the bottom disk
// layer is replaced (and marked stale) by concurrent block commits,
// HistoricalStateReader transparently re-reads from the updated bottom layer
// instead of failing with errSnapshotStale.
func TestHistoricalStateReaderStaleDiskLayerRetry(t *testing.T) {
	maxDiffLayers = 2
	defer func() {
		maxDiffLayers = 128
	}()

	env := newTester(t, &testerConfig{layers: 16, enableIndex: true})
	defer env.release()
	waitIndexing(env.db)

	root := env.roots[5]

	// Capture test accounts and storage slots in local slices so readers don't touch
	// tester maps concurrently while the writer extends the chain.
	type acctEntry struct {
		addr common.Address
		want []byte
	}
	type storageEntry struct {
		addr common.Address
		key  common.Hash
		want []byte
	}
	var (
		accounts []acctEntry
		storages []storageEntry
	)
	for addrHash, want := range env.snapAccounts[root] {
		addr := env.accountPreimage(addrHash)
		accounts = append(accounts, acctEntry{addr: addr, want: want})
	}
	for addrHash, storageMap := range env.snapStorages[root] {
		addr := env.accountPreimage(addrHash)
		for storageHash, want := range storageMap {
			slotKey := env.hashPreimage(storageHash)
			storages = append(storages, storageEntry{addr: addr, key: slotKey, want: want})
		}
	}

	var (
		stop    = make(chan struct{})
		errc    = make(chan error, 8)
		wg      sync.WaitGroup
		commits = 50
	)

	// Writer goroutine: repeatedly extends the chain past maxDiffLayers, forcing
	// disk layer merges and marking the replaced bottom disk layer stale.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < commits; i++ {
			env.extend(1)
		}
		close(stop)
	}()

	// Reader goroutines: continuously query historical accounts and storage slots
	// while the writer is committing and invalidating disk layers.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reader, err := env.db.HistoricReader(root)
			if err != nil {
				select {
				case errc <- fmt.Errorf("HistoricReader: %w", err):
				default:
				}
				return
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, entry := range accounts {
					blob, err := reader.AccountRLP(entry.addr)
					if err != nil {
						select {
						case errc <- fmt.Errorf("AccountRLP(%x): %w", entry.addr, err):
						default:
						}
						return
					}
					if !bytes.Equal(blob, entry.want) {
						select {
						case errc <- fmt.Errorf("unexpected account data for %x", entry.addr):
						default:
						}
						return
					}
				}
				for _, entry := range storages {
					blob, err := reader.Storage(entry.addr, entry.key)
					if err != nil {
						select {
						case errc <- fmt.Errorf("Storage(%x, %x): %w", entry.addr, entry.key, err):
						default:
						}
						return
					}
					if !bytes.Equal(blob, entry.want) {
						select {
						case errc <- fmt.Errorf("unexpected storage data for %x, %x", entry.addr, entry.key):
						default:
						}
						return
					}
				}
			}
		}()
	}

	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatal(err)
	}

	// Ensure that if the database is disabled (bottom layer marked stale without
	// replacement), the reader returns errSnapshotStale rather than spinning indefinitely.
	if err := env.db.Disable(); err != nil {
		t.Fatalf("Failed to disable database: %v", err)
	}
	disabledReader, err := env.db.HistoricReader(root)
	if err != nil {
		t.Fatalf("Failed to construct reader: %v", err)
	}
	if _, err := disabledReader.AccountRLP(accounts[0].addr); !errors.Is(err, errSnapshotStale) {
		t.Fatalf("Expected errSnapshotStale on disabled database, got: %v", err)
	}
	if _, err := disabledReader.Storage(storages[0].addr, storages[0].key); !errors.Is(err, errSnapshotStale) {
		t.Fatalf("Expected errSnapshotStale on disabled database, got: %v", err)
	}
}

// TestHistoricalStateReaderBaseError checks that an error of the bottom disk
// layer other than errSnapshotStale is returned as is, without a retry.
func TestHistoricalStateReaderBaseError(t *testing.T) {
	maxDiffLayers = 2
	defer func() {
		maxDiffLayers = 128
	}()

	env := newTester(t, &testerConfig{layers: 8, enableIndex: true})
	defer env.release()
	waitIndexing(env.db)

	reader, err := env.db.HistoricReader(env.roots[1])
	if err != nil {
		t.Fatalf("open historic reader: %v", err)
	}
	// Pretend the bottom layer is still being generated: every key above the
	// progress marker that is not in the buffer reports errNotCoveredYet.
	dl := env.db.tree.bottom()
	dl.setGenerator(newGenerator(env.db.diskdb, true, []byte{0x00}, nil))
	defer dl.setGenerator(nil)

	addr := common.HexToAddress("0x00000000000000000000000000000000000c0ffe") // never written
	tests := []struct {
		name string
		read func() ([]byte, error)
	}{
		{name: "account", read: func() ([]byte, error) { return reader.AccountRLP(addr) }},
		{name: "storage", read: func() ([]byte, error) { return reader.Storage(addr, common.Hash{0x01}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			blob, err := tt.read()
			if !errors.Is(err, errNotCoveredYet) {
				t.Fatalf("error = %v, want %v", err, errNotCoveredYet)
			}
			if blob != nil {
				t.Fatalf("value %x returned with an error", blob)
			}
		})
	}
}

// TestHistoricalStateReaderRewound ensures that a historical reader opened
// before the state histories were truncated (rewind/reorg) refuses to serve
// data, as its state ID may now refer to another state, while a reader opened
// afterwards works.
func TestHistoricalStateReaderRewound(t *testing.T) {
	maxDiffLayers = 2
	defer func() {
		maxDiffLayers = 128
	}()

	env := newTester(t, &testerConfig{layers: 16, enableIndex: true})
	defer env.release()
	waitIndexing(env.db)

	root := env.roots[5]
	var addr common.Address
	for addrHash := range env.snapAccounts[root] {
		addr = env.accountPreimage(addrHash)
		break
	}
	var (
		slotAddr common.Address
		slotKey  common.Hash
	)
	for addrHash, slots := range env.snapStorages[root] {
		for slotHash := range slots {
			slotAddr, slotKey = env.accountPreimage(addrHash), env.hashPreimage(slotHash)
			break
		}
		break
	}
	opened, err := env.db.HistoricReader(root)
	if err != nil {
		t.Fatalf("open historic reader: %v", err)
	}
	if _, err := opened.AccountRLP(addr); err != nil {
		t.Fatalf("read before rewind: %v", err)
	}
	// Rewind to a state above root: root stays canonical and readable.
	if err := env.db.Recover(env.roots[8]); err != nil {
		t.Fatalf("recover: %v", err)
	}
	waitIndexing(env.db)

	tests := []struct {
		name string
		read func(*HistoricalStateReader) error
	}{
		{name: "account", read: func(r *HistoricalStateReader) error { _, err := r.AccountRLP(addr); return err }},
		{name: "storage", read: func(r *HistoricalStateReader) error { _, err := r.Storage(slotAddr, slotKey); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.read(opened); !errors.Is(err, errHistoryRewound) {
				t.Fatalf("read via reader opened before rewind: err = %v, want %v", err, errHistoryRewound)
			}
			reopened, err := env.db.HistoricReader(root)
			if err != nil {
				t.Fatalf("reopen historic reader: %v", err)
			}
			if err := tt.read(reopened); err != nil {
				t.Fatalf("read via reader opened after rewind: %v", err)
			}
		})
	}
}

// TestHistoricalStateReaderCheckRewound covers the result filtering of a
// historical read: results pass through until the state histories are rewound,
// after which the rewind takes precedence over any read result.
func TestHistoricalStateReaderCheckRewound(t *testing.T) {
	t.Parallel()

	var (
		db      = &Database{}
		errRead = errors.New("read failed")
		blob    = []byte{0x01}
	)
	r := &HistoricalStateReader{db: db, epoch: db.historyEpoch.Load()}

	tests := []struct {
		name     string
		rewind   bool
		blob     []byte
		err      error
		wantBlob []byte
		wantErr  error
	}{
		{name: "value passes through", blob: blob, wantBlob: blob},
		{name: "read error passes through", err: errRead, wantErr: errRead},
		{name: "rewind rejects value", rewind: true, blob: blob, wantErr: errHistoryRewound},
		{name: "rewind precedes read error", rewind: true, err: errRead, wantErr: errHistoryRewound},
	}
	for _, tt := range tests {
		// Sequential: the rewind cases bump the shared epoch for good.
		if tt.rewind {
			db.historyEpoch.Add(1)
		}
		got, err := r.checkRewound(tt.blob, tt.err)
		if !errors.Is(err, tt.wantErr) {
			t.Fatalf("%s: err = %v, want %v", tt.name, err, tt.wantErr)
		}
		if !bytes.Equal(got, tt.wantBlob) {
			t.Fatalf("%s: blob = %x, want %x", tt.name, got, tt.wantBlob)
		}
	}
}

// TestStateHistoryEnabled checks that historical states are reported as
// servable only with both a state freezer and a history indexer.
func TestStateHistoryEnabled(t *testing.T) {
	tests := []struct {
		name  string
		index bool
		want  bool
	}{
		{name: "indexing enabled", index: true, want: true},
		{name: "indexing disabled", index: false, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTester(t, &testerConfig{layers: 2, enableIndex: tt.index})
			defer env.release()
			if got := env.db.StateHistoryEnabled(); got != tt.want {
				t.Fatalf("StateHistoryEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
	if (&Database{}).StateHistoryEnabled() {
		t.Fatal("StateHistoryEnabled() = true without freezer and indexer")
	}
}

// TestHistoricalStateReaderDuringRewrite ensures that no historical reader can
// be opened while the state histories are being rewritten (rewind, reorg, snap
// sync reset): its canonical check could pass against histories about to be
// truncated. A reader opened before the rewrite fails both during and after it.
func TestHistoricalStateReaderDuringRewrite(t *testing.T) {
	maxDiffLayers = 2
	defer func() {
		maxDiffLayers = 128
	}()

	env := newTester(t, &testerConfig{layers: 16, enableIndex: true})
	defer env.release()
	waitIndexing(env.db)

	root := env.roots[5]
	var addr common.Address
	for addrHash := range env.snapAccounts[root] {
		addr = env.accountPreimage(addrHash)
		break
	}
	before, err := env.db.HistoricReader(root)
	if err != nil {
		t.Fatalf("open historic reader: %v", err)
	}
	end := env.db.beginHistoryRewrite()

	if _, err := env.db.HistoricReader(root); !errors.Is(err, errHistoryRewound) {
		t.Fatalf("open during rewrite: err = %v, want %v", err, errHistoryRewound)
	}
	if _, err := before.AccountRLP(addr); !errors.Is(err, errHistoryRewound) {
		t.Fatalf("read during rewrite: err = %v, want %v", err, errHistoryRewound)
	}
	end()

	if _, err := before.AccountRLP(addr); !errors.Is(err, errHistoryRewound) {
		t.Fatalf("read after rewrite: err = %v, want %v", err, errHistoryRewound)
	}
	after, err := env.db.HistoricReader(root)
	if err != nil {
		t.Fatalf("open after rewrite: %v", err)
	}
	if _, err := after.AccountRLP(addr); err != nil {
		t.Fatalf("read via reader opened after rewrite: %v", err)
	}
}

// TestHistoricalStateReaderIndexAhead ensures that a historical read is retried
// against the new bottom disk layer if the history indexer moved past the disk
// layer captured for the read, instead of failing with errIndexReaderStale.
func TestHistoricalStateReaderIndexAhead(t *testing.T) {
	maxDiffLayers = 2
	defer func() {
		maxDiffLayers = 128
	}()

	env := newTester(t, &testerConfig{layers: 16, enableIndex: true})
	defer env.release()
	waitIndexing(env.db)

	root := env.roots[5]
	var (
		addrHash common.Hash
		addr     common.Address
	)
	for h := range env.snapAccounts[root] {
		addrHash, addr = h, env.accountPreimage(h)
		break
	}
	want := env.snapAccounts[root][addrHash]

	reader, err := env.db.HistoricReader(root)
	if err != nil {
		t.Fatalf("open historic reader: %v", err)
	}
	var calls int
	latest := func(dl *diskLayer) ([]byte, error) {
		calls++
		blob, err := dl.account(addrHash, 0)
		if calls == 1 {
			// Commit and index newer disk layers after the value of dl was
			// read, but before the history index is consulted.
			env.extend(4)
			waitIndexing(env.db)
			if env.db.tree.bottom() == dl {
				t.Fatal("bottom disk layer not replaced")
			}
		}
		return blob, err
	}
	blob, err := reader.readAtBottom(newAccountIdentQuery(addr, addrHash), latest)
	if err != nil {
		t.Fatalf("read with index ahead of captured disk layer: %v", err)
	}
	if !bytes.Equal(blob, want) {
		t.Fatalf("account = %x, want %x", blob, want)
	}
	if calls != 2 {
		t.Fatalf("latest called %d times, want 2 (one retry)", calls)
	}
}
