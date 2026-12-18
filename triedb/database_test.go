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

package triedb

import (
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/triedb/pathdb"
)

func TestCapDiffLayers(t *testing.T) {
	hdb := NewDatabase(rawdb.NewMemoryDatabase(), HashDefaults)
	defer hdb.Close()
	if err := hdb.CapDiffLayers(types.EmptyRootHash); err == nil {
		t.Fatal("hash scheme should not support CapDiffLayers")
	}
	if n := hdb.DiffLayers(); n != 0 {
		t.Fatalf("unexpected hash scheme diff layers: %d", n)
	}

	pdb := NewDatabase(rawdb.NewMemoryDatabase(), &Config{PathDB: &pathdb.Config{NoAsyncGeneration: true}})
	defer pdb.Close()
	if err := pdb.CapDiffLayers(types.EmptyRootHash); err != nil {
		t.Fatalf("capping the disk layer should be a no-op: %v", err)
	}
}
