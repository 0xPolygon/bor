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

package core

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

func (bc *BlockChain) ValidatedSyncProgress(ctx context.Context, hash common.Hash) (headTD, blockTD, storedTD *big.Int, err error) {
	if !bc.chainmu.TryLockContext(ctx) {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		return nil, nil, nil, errChainStopped
	}
	defer bc.chainmu.Unlock()

	if err := bc.waitForImportVerification(ctx); err != nil {
		return nil, nil, nil, err
	}
	headTD, blockTD, storedTD = bc.syncProgressSnapshot(hash)
	return headTD, blockTD, storedTD, nil
}

func (bc *BlockChain) syncProgressSnapshot(hash common.Hash) (headTD, blockTD, storedTD *big.Int) {
	head := bc.CurrentBlock()
	if td := bc.GetTd(head.Hash(), head.Number.Uint64()); td != nil {
		headTD = new(big.Int).Set(td)
	}
	block := bc.GetBlockByHash(hash)
	if block == nil {
		return headTD, nil, nil
	}
	td := bc.GetTd(hash, block.NumberU64())
	if td == nil {
		return headTD, nil, nil
	}
	storedTD = new(big.Int).Set(td)
	if block.NumberU64() <= head.Number.Uint64() && bc.GetCanonicalHash(block.NumberU64()) == hash {
		blockTD = new(big.Int).Set(td)
	}
	return headTD, blockTD, storedTD
}

func (bc *BlockChain) waitForImportVerification(ctx context.Context) error {
	bc.pendingImportSRCMu.Lock()
	pending := bc.pendingImportSRC
	bc.pendingImportSRCMu.Unlock()
	if bc.stopping.Load() {
		return errChainStopped
	}
	if pending == nil {
		return ctx.Err()
	}
	select {
	case <-bc.quit:
		return errChainStopped
	case <-ctx.Done():
		return ctx.Err()
	case <-pending.collectedCh:
	}
	if bc.stopping.Load() {
		return errChainStopped
	}
	if err := pending.collectedErr; err != nil {
		bc.recoverFailedPipelinedImport(pending)
		return err
	}
	return ctx.Err()
}
