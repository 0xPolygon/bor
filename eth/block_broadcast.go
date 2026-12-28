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
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/core/types"
)

const maxBlockBroadcastTDBitLen = 100

func (h *ethHandler) blockBroadcastParentTD(block *types.Block, td *big.Int) (*big.Int, error) {
	if block.NumberU64() == 0 {
		return nil, errors.New("unexpected genesis block broadcast")
	}
	if td == nil || td.BitLen() > maxBlockBroadcastTDBitLen || td.Cmp(block.Difficulty()) < 0 {
		return nil, errors.New("invalid block broadcast total difficulty")
	}
	parentTD := new(big.Int).Sub(td, block.Difficulty())
	if knownTD := h.chain.GetTd(block.ParentHash(), block.NumberU64()-1); knownTD != nil && parentTD.Cmp(knownTD) != 0 {
		return nil, errors.New("block broadcast total difficulty does not match known parent")
	}
	return parentTD, nil
}
