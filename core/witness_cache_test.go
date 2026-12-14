// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package core

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

type countingWitnessStore struct {
	reads int
}

func (s *countingWitnessStore) ReadWitness(common.Hash) []byte {
	s.reads++
	return nil
}

func (*countingWitnessStore) WriteWitness(common.Hash, []byte) {}
func (*countingWitnessStore) HasWitness(common.Hash) bool      { return false }
func (*countingWitnessStore) DeleteWitness(common.Hash)        {}
func (*countingWitnessStore) Close() error                     { return nil }

func TestWitnessCacheBoundsEntriesAndBytes(t *testing.T) {
	cache := newWitnessCache(3, 10)
	first := common.HexToHash("0x01")
	second := common.HexToHash("0x02")
	third := common.HexToHash("0x03")
	fourth := common.HexToHash("0x04")

	cache.Add(first, []byte("1234"))
	cache.Add(second, []byte("1234"))
	cache.Add(third, []byte("1234"))
	require.False(t, cache.Contains(first), "byte limit should evict the oldest witness")
	require.Equal(t, 2, cache.Len())

	cache.Add(fourth, []byte("1"))
	require.Equal(t, 3, cache.Len(), "entry limit should still admit the in-flight window")
	cache.Add(first, []byte("1"))
	require.False(t, cache.Contains(second), "entry limit should evict the oldest witness")
}

func TestWitnessCacheRejectsOversizedWitness(t *testing.T) {
	cache := newWitnessCache(3, 10)
	hash := common.HexToHash("0x01")

	cache.Add(hash, make([]byte, 11))
	require.False(t, cache.Contains(hash))
	require.Equal(t, uint64(0), cache.usedBytes)

	cache.Add(hash, []byte("1234"))
	cache.Add(hash, make([]byte, 11))
	require.False(t, cache.Contains(hash))
	require.Equal(t, uint64(0), cache.usedBytes)
}

func TestWitnessCacheReplacementUpdatesSize(t *testing.T) {
	cache := newWitnessCache(3, 10)
	hash := common.HexToHash("0x01")

	cache.Add(hash, []byte("1234"))
	cache.Add(hash, []byte("12"))
	require.Equal(t, uint64(2), cache.usedBytes)
	require.Equal(t, 1, cache.Len())
}

func TestWitnessCacheReplacingOldestPreservesByteLimit(t *testing.T) {
	cache := newWitnessCache(3, 10)
	first := common.HexToHash("0x01")
	second := common.HexToHash("0x02")
	cache.Add(first, []byte("1234"))
	cache.Add(second, []byte("1234"))

	cache.Add(first, []byte("1234567"))
	require.True(t, cache.Contains(first))
	require.False(t, cache.Contains(second))
	require.Equal(t, uint64(7), cache.usedBytes)
}

func TestWitnessCachePollReadsDelayedStoreWrite(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	chain := &BlockChain{
		witnessCache: newWitnessCache(3, 1),
		witnessStore: rawdb.GetWitnessStore(db),
	}
	hash := common.HexToHash("0x01")
	witness := []byte("oversized")
	go func() {
		time.Sleep(10 * time.Millisecond)
		chain.witnessStore.WriteWitness(hash, witness)
	}()

	start := time.Now()
	require.Equal(t, witness, chain.pollWitnessCache(hash, 250*time.Millisecond, time.Millisecond, chain.readStoredWitness))
	require.Less(t, time.Since(start), 200*time.Millisecond)

	storedHash := common.HexToHash("0x02")
	chain.witnessStore.WriteWitness(storedHash, witness)
	require.Equal(t, witness, chain.pollWitnessCache(storedHash, time.Millisecond, time.Second, chain.readStoredWitness))
}

func TestWitnessCachePollThrottlesStoreMisses(t *testing.T) {
	store := new(countingWitnessStore)
	chain := &BlockChain{
		witnessCache: newWitnessCache(3, 10),
		witnessStore: store,
	}

	require.Nil(t, chain.pollWitnessCache(common.Hash{}, 250*time.Millisecond, 10*time.Millisecond, chain.readStoredWitness))
	require.LessOrEqual(t, store.reads, 3)
}

func TestWitnessCacheAllowsExactByteLimit(t *testing.T) {
	cache := newWitnessCache(3, 10)
	first := common.HexToHash("0x01")
	second := common.HexToHash("0x02")

	cache.Add(first, []byte("12345"))
	cache.Add(second, []byte("12345"))
	require.True(t, cache.Contains(first))
	require.True(t, cache.Contains(second))
	require.Equal(t, uint64(10), cache.usedBytes)

	cache.Purge()
	cache.Add(first, []byte("1234567890"))
	require.True(t, cache.Contains(first))
	require.Equal(t, uint64(10), cache.usedBytes)
}

func TestWitnessCacheRemoveAndPurgeUpdateSize(t *testing.T) {
	cache := newWitnessCache(3, 10)
	first := common.HexToHash("0x01")
	second := common.HexToHash("0x02")
	cache.Add(first, []byte("1234"))
	cache.Add(second, []byte("12"))

	cache.Remove(common.HexToHash("0xff"))
	require.Equal(t, uint64(6), cache.usedBytes)
	cache.Remove(first)
	require.Equal(t, uint64(2), cache.usedBytes)
	require.False(t, cache.Contains(first))

	cache.Purge()
	require.Zero(t, cache.usedBytes)
	require.Zero(t, cache.Len())
}

type readCountingWitnessStore struct {
	rawdb.WitnessStore
	reads int
}

func (s *readCountingWitnessStore) ReadWitness(hash common.Hash) []byte {
	s.reads++
	return s.WitnessStore.ReadWitness(hash)
}

// A witness too large for the cache is reported by size to waiting peers, not
// read once per request.
func TestGetWitnessUncachedWaitSkipsOversizedWitness(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	store := &readCountingWitnessStore{WitnessStore: rawdb.GetWitnessStore(db)}
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)})
	collected := make(chan struct{})
	close(collected)
	chain := &BlockChain{
		db:               db,
		cfg:              &BlockChainConfig{EnablePipelinedImportSRC: true},
		witnessCache:     newWitnessCache(3, 4),
		witnessStore:     store,
		pendingImportSRC: &pendingImportSRCState{block: block, makeWitness: true, collectedCh: collected},
	}
	witness := []byte("oversized")
	chain.WriteWitness(block.Hash(), witness)
	require.False(t, chain.witnessCache.Contains(block.Hash()))

	got, size := chain.GetWitnessUncachedWait(block.Hash(), 4)
	require.Nil(t, got)
	require.EqualValues(t, len(witness), size)
	require.Zero(t, store.reads)

	got, size = chain.GetWitnessUncachedWait(block.Hash(), uint64(len(witness)))
	require.Equal(t, witness, got)
	require.EqualValues(t, len(witness), size)
	require.Equal(t, 1, store.reads)
}

type unsizedWitnessStore struct {
	rawdb.WitnessStore
	witness []byte
	reads   int
}

func (s *unsizedWitnessStore) ReadWitness(common.Hash) []byte {
	s.reads++
	return s.witness
}

// The bytes land before the size, so a witness without a size isn't read: it
// may be one over the limit that's still being written.
func TestGetWitnessUncachedWaitSkipsUnsizedWitness(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	store := &unsizedWitnessStore{WitnessStore: rawdb.GetWitnessStore(db), witness: []byte("oversized")}
	chain := &BlockChain{db: db, cfg: &BlockChainConfig{}, witnessCache: newWitnessCache(3, 4), witnessStore: store}

	got, size := chain.GetWitnessUncachedWait(common.HexToHash("0x01"), 4)
	require.Nil(t, got)
	require.Zero(t, size)
	require.Zero(t, store.reads)
}
