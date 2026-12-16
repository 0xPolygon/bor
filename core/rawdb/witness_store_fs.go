package rawdb

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
)

// fsWitnessStore stores witness blobs on the filesystem (one file per block)
// while keeping size metadata in the key-value database for fast P2P queries.
//
// Reads and HasWitness checks fall back to Pebble when the file is not found,
// enabling seamless migration from the DB backend.
type fsWitnessStore struct {
	dir string
	db  ethdb.Database

	// shardLock keeps DeleteWitness from removing a shard directory that
	// WriteWitness has created but not yet placed its file in. Writes hold it
	// shared, so they do not block each other; the empty shard directory
	// cleanup in DeleteWitness holds it exclusively.
	shardLock sync.RWMutex
}

// NewFSWitnessStore creates a filesystem-backed WitnessStore.
// dir is the root directory for witness files.
// db is used for size metadata and as a read fallback during migration.
func NewFSWitnessStore(dir string, db ethdb.Database) WitnessStore {
	s := &fsWitnessStore{dir: dir, db: db}
	s.cleanupTempFiles()
	return s
}

func (s *fsWitnessStore) ReadWitness(hash common.Hash) []byte {
	path := witnessFilePath(s.dir, hash)

	data, err := os.ReadFile(path)
	if err == nil {
		return data
	}

	// Fall back to Pebble for witnesses written before the FS backend was enabled.
	return ReadWitness(s.db, hash)
}

// readWitnessSizeFromFile returns the on-disk witness size for the given hash.
// It is used as a recovery fallback when DB size metadata is missing.
func (s *fsWitnessStore) readWitnessSizeFromFile(hash common.Hash) *uint64 {
	info, err := os.Stat(witnessFilePath(s.dir, hash))
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	size := uint64(info.Size())
	return &size
}

func (s *fsWitnessStore) WriteWitness(hash common.Hash, witness []byte) {
	// Hold the shard lock until the file is in place, so that DeleteWitness
	// cannot remove the shard directories while they are still empty.
	s.shardLock.RLock()

	dir := witnessDir(s.dir, hash)
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Crit("Failed to create witness shard directory", "dir", dir, "err", err)
	}

	finalPath := witnessFilePath(s.dir, hash)
	tmpPath := finalPath + ".tmp"

	if err := os.WriteFile(tmpPath, witness, 0644); err != nil {
		log.Crit("Failed to write witness temp file", "path", tmpPath, "err", err)
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		log.Crit("Failed to rename witness temp file", "from", tmpPath, "to", finalPath, "err", err)
	}
	s.shardLock.RUnlock()

	// Write size metadata to Pebble for P2P pagination queries.
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(len(witness)))

	if err := s.db.Put(witnessSizeKey(hash), buf[:]); err != nil {
		log.Crit("Failed to store witness size", "err", err)
	}
}

func (s *fsWitnessStore) HasWitness(hash common.Hash) bool {
	path := witnessFilePath(s.dir, hash)
	if _, err := os.Stat(path); err == nil {
		return true
	}

	// Fall back to Pebble for pre-migration witnesses.
	return HasWitness(s.db, hash)
}

func (s *fsWitnessStore) DeleteWitness(hash common.Hash) {
	path := witnessFilePath(s.dir, hash)

	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Error("Failed to delete witness file", "path", path, "err", err)
	}

	// Best-effort removal of empty shard directories. The exclusive shard lock
	// waits for in-flight writes, whose directory may still be empty.
	dir := witnessDir(s.dir, hash)
	s.shardLock.Lock()
	os.Remove(dir) // only succeeds if empty
	os.Remove(filepath.Dir(dir))
	s.shardLock.Unlock()

	// Also clean Pebble data (handles migration-era witnesses).
	DeleteWitness(s.db, hash)
}

func (s *fsWitnessStore) Close() error {
	return nil
}

// cleanupTempFiles removes orphaned .tmp files left by interrupted writes.
func (s *fsWitnessStore) cleanupTempFiles() {
	count := 0

	filepath.Walk(s.dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // skip unreadable entries
		}
		if !info.IsDir() && strings.HasSuffix(info.Name(), ".tmp") {
			if removeErr := os.Remove(path); removeErr != nil {
				log.Warn("Failed to clean up orphaned witness temp file", "path", path, "err", removeErr)
			} else {
				count++
			}
		}
		return nil
	})

	if count > 0 {
		log.Info("Cleaned up orphaned witness temp files", "count", count)
	}
}
