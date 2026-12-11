// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package core

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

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

func TestWitnessCacheAllowsExactByteLimit(t *testing.T) {
	cache := newWitnessCache(3, 10)
	first := common.HexToHash("0x01")
	second := common.HexToHash("0x02")

	cache.Add(first, []byte("12345"))
	cache.Add(second, []byte("12345"))
	require.True(t, cache.Contains(first))
	require.True(t, cache.Contains(second))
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
