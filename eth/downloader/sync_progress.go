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

package downloader

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

type syncProgress struct {
	initialTD    *big.Int
	advertisedTD *big.Int
}

func (d *Downloader) startSyncProgress(mode SyncMode, advertised *big.Int, beaconMode bool) *syncProgress {
	if beaconMode || (mode != FullSync && mode != StatelessSync) {
		return nil
	}
	local := d.blockchain.CurrentBlock()
	initial := d.blockchain.GetTd(local.Hash(), local.Number.Uint64())
	if initial == nil || advertised == nil {
		return nil
	}
	return &syncProgress{initialTD: new(big.Int).Set(initial), advertisedTD: new(big.Int).Set(advertised)}
}

func (d *Downloader) checkSyncProgress(ctx context.Context, progress *syncProgress) error {
	d.queue.lock.RLock()
	hash := d.queue.headerHead
	d.queue.lock.RUnlock()
	headTD, downloadedTD, storedTD, err := d.blockchain.ValidatedSyncProgress(ctx, hash)
	if errors.Is(err, context.Canceled) {
		return errCanceled
	}
	if err != nil {
		return fmt.Errorf("sync import verification failed: %w", err)
	}
	if progress == nil {
		return nil
	}
	if completedSyncTarget(progress, hash, headTD, storedTD) {
		return nil
	}
	if downloadedTD != nil && downloadedTD.Cmp(progress.initialTD) > 0 {
		return nil
	}
	return fmt.Errorf("%w: downloaded chain total difficulty did not advance (before %v, downloaded %v, advertised %v)", errStallingPeer, progress.initialTD, downloadedTD, progress.advertisedTD)
}

func completedSyncTarget(progress *syncProgress, hash common.Hash, headTD, storedTD *big.Int) bool {
	if headTD == nil || headTD.Cmp(progress.advertisedTD) < 0 {
		return false
	}
	if hash == (common.Hash{}) || progress.advertisedTD.Cmp(progress.initialTD) <= 0 {
		return true
	}
	return storedTD != nil && storedTD.Cmp(progress.initialTD) > 0
}

func (d *Downloader) runSyncFetchers(fetchers []func() error) error {
	errc := make(chan error, len(fetchers))
	d.cancelWg.Add(len(fetchers))
	for _, fn := range fetchers {
		go func() { defer d.cancelWg.Done(); errc <- fn() }()
	}
	err := d.waitSyncFetchers(errc, len(fetchers))
	d.queue.Close()
	return err
}

func (d *Downloader) waitSyncFetchers(errc <-chan error, count int) error {
	var err error
	for i := 0; i < count; i++ {
		if i == count-1 {
			d.queue.Close()
		}
		if got := <-errc; got != nil {
			err = got
			if got != errCanceled {
				return err
			}
		}
	}
	return err
}

func (d *Downloader) drainSyncChannels() {
	for _, ch := range []chan bool{d.queue.blockWakeCh, d.queue.receiptWakeCh, d.queue.witnessWakeCh} {
		select {
		case <-ch:
		default:
		}
	}

	for empty := false; !empty; {
		select {
		case <-d.headerProcCh:
		default:
			empty = true
		}
	}
}

func signalBeaconSync(ping chan struct{}) {
	if ping == nil {
		return
	}
	select {
	case <-ping:
		return
	default:
	}
	close(ping)
}
