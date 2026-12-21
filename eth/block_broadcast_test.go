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
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestBlockBroadcastParentTD(t *testing.T) {
	setup := setupBlockBroadcastTest(t, false, false)
	parentTD := setup.chain.Genesis().Difficulty()
	unknown := types.CopyHeader(setup.block.Header())
	unknown.ParentHash = common.Hash{0xff}
	largeTD := new(big.Int).Lsh(big.NewInt(1), maxBlockBroadcastTDBitLen-1)
	cold := types.CopyHeader(setup.block.Header())
	cold.ParentHash = common.Hash{0xee}
	rawdb.WriteTd(setup.handler.db, cold.ParentHash, cold.Number.Uint64()-1, parentTD)
	tests := []struct {
		name  string
		block *types.Block
		td    *big.Int
		want  *big.Int
	}{
		{"uncached parent mismatch", types.NewBlockWithHeader(cold), new(big.Int).Add(setup.td, big.NewInt(1)), nil},
		{"known parent", setup.block, setup.td, parentTD},
		{"higher total", setup.block, new(big.Int).Add(setup.td, big.NewInt(1)), nil},
		{"lower total", setup.block, new(big.Int).Sub(setup.td, big.NewInt(1)), nil},
		{"below block difficulty", setup.block, big.NewInt(0), nil},
		{"missing total", setup.block, nil, nil},
		{"oversized total", types.NewBlockWithHeader(unknown), new(big.Int).Lsh(big.NewInt(1), maxBlockBroadcastTDBitLen), nil},
		{"genesis", setup.chain.Genesis(), setup.chain.Genesis().Difficulty(), nil},
		{"unknown parent at size limit", types.NewBlockWithHeader(unknown), largeTD, new(big.Int).Sub(largeTD, unknown.Difficulty)},
		{"total equals block difficulty", types.NewBlockWithHeader(unknown), unknown.Difficulty, new(big.Int)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var original *big.Int
			if tt.td != nil {
				original = new(big.Int).Set(tt.td)
			}
			got, err := setup.ethHdlr.blockBroadcastParentTD(tt.block, tt.td)
			if tt.want == nil {
				if err == nil {
					t.Fatalf("accepted total difficulty %v", tt.td)
				}
			} else if err != nil || got == nil || got.Cmp(tt.want) != 0 {
				t.Fatalf("parent TD = %v, error = %v, want %v", got, err, tt.want)
			}
			if original != nil && original.Cmp(tt.td) != 0 {
				t.Fatal("advertised total difficulty was mutated")
			}
		})
	}
}

func TestBlockBroadcastPreservesPeerHead(t *testing.T) {
	setup := setupBlockBroadcastTest(t, false, false)
	beforeHead, beforeTD := setup.peer.Head()
	advertised := new(big.Int).Lsh(big.NewInt(1), 96)
	if err := setup.ethHdlr.handleBlockBroadcast(setup.peer, setup.block, advertised); err == nil {
		t.Fatal("accepted inconsistent total difficulty")
	}
	head, td := setup.peer.Head()
	if head != beforeHead || td.Cmp(beforeTD) != 0 {
		t.Fatalf("peer head changed: %v, %v", head, td)
	}
	if err := setup.ethHdlr.handleBlockBroadcast(setup.peer, setup.block, setup.td); err != nil {
		t.Fatal(err)
	}
	head, td = setup.peer.Head()
	if head != setup.block.ParentHash() || td.Cmp(setup.chain.Genesis().Difficulty()) != 0 {
		t.Fatalf("peer head = %v, %v, want known parent", head, td)
	}
}
