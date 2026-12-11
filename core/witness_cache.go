// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package core

import (
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
)

// witnessCache bounds both the in-flight window and its encoded byte footprint.
type witnessCache struct {
	cache     lru.BasicLRU[common.Hash, []byte]
	maxBytes  uint64
	usedBytes uint64
	lock      sync.Mutex
}

func newWitnessCache(maxEntries int, maxBytes uint64) *witnessCache {
	return &witnessCache{
		cache:    lru.NewBasicLRU[common.Hash, []byte](maxEntries),
		maxBytes: maxBytes,
	}
}

func (c *witnessCache) Add(hash common.Hash, witness []byte) {
	c.lock.Lock()
	defer c.lock.Unlock()

	previous, replaced := c.cache.Peek(hash)
	if uint64(len(witness)) > c.maxBytes {
		if replaced {
			c.cache.Remove(hash)
			c.usedBytes -= uint64(len(previous))
		}
		return
	}
	if replaced {
		c.usedBytes -= uint64(len(previous))
	}
	for c.usedBytes+uint64(len(witness)) > c.maxBytes {
		_, oldest, ok := c.cache.RemoveOldest()
		if !ok {
			break
		}
		c.usedBytes -= uint64(len(oldest))
	}
	_, oldest, countEvicted := c.cache.Add3(hash, witness)
	if countEvicted {
		c.usedBytes -= uint64(len(oldest))
	}
	c.usedBytes += uint64(len(witness))
}

func (c *witnessCache) Contains(hash common.Hash) bool {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.cache.Contains(hash)
}

func (c *witnessCache) Get(hash common.Hash) ([]byte, bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.cache.Get(hash)
}

func (c *witnessCache) Peek(hash common.Hash) ([]byte, bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.cache.Peek(hash)
}

func (c *witnessCache) Len() int {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.cache.Len()
}

func (c *witnessCache) Remove(hash common.Hash) {
	c.lock.Lock()
	defer c.lock.Unlock()
	witness, ok := c.cache.Peek(hash)
	if !ok {
		return
	}
	c.cache.Remove(hash)
	c.usedBytes -= uint64(len(witness))
}

func (c *witnessCache) Purge() {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.cache.Purge()
	c.usedBytes = 0
}
