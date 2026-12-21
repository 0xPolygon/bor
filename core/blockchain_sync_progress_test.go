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
	"errors"
	"math/big"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/internal/syncx"
	"github.com/ethereum/go-ethereum/params"
)

func TestValidatedSyncProgressSnapshot(t *testing.T) {
	chain, _, blocks := newPipelineHelperChain(t)
	_, err := chain.InsertChain(blocks[:1], false)
	require.NoError(t, err)
	headTD, blockTD, storedTD, err := chain.ValidatedSyncProgress(context.Background(), blocks[0].Hash())
	require.NoError(t, err)
	want := new(big.Int).Set(chain.GetTd(blocks[0].Hash(), 1))
	require.Zero(t, headTD.Cmp(want))
	require.Zero(t, blockTD.Cmp(want))
	require.Zero(t, storedTD.Cmp(want))
	headTD.SetInt64(0)
	blockTD.SetInt64(0)
	storedTD.SetInt64(0)
	require.Zero(t, chain.GetTd(blocks[0].Hash(), 1).Cmp(want))
	require.NotNil(t, chain.pendingImportSRC)

	header := blocks[0].Header()
	header.Extra = []byte("side chain")
	side := types.NewBlockWithHeader(header).WithBody(*blocks[0].Body())
	headerOnly := blocks[0].Header()
	headerOnly.Extra = []byte("header only")
	bodyOnlyHeader := blocks[0].Header()
	bodyOnlyHeader.Extra = []byte("body only")
	bodyOnly := types.NewBlockWithHeader(bodyOnlyHeader).WithBody(*blocks[0].Body())
	rawdb.WriteBlock(chain.db, side)
	rawdb.WriteTd(chain.db, side.Hash(), 1, want)
	rawdb.WriteHeader(chain.db, headerOnly)
	rawdb.WriteTd(chain.db, headerOnly.Hash(), 1, want)
	rawdb.WriteBlock(chain.db, bodyOnly)
	rawdb.WriteBlock(chain.db, blocks[1])
	rawdb.WriteTd(chain.db, blocks[1].Hash(), 2, new(big.Int).Add(want, blocks[1].Difficulty()))
	rawdb.WriteCanonicalHash(chain.db, blocks[1].Hash(), 2)
	for _, hash := range []common.Hash{side.Hash(), blocks[1].Hash(), headerOnly.Hash(), bodyOnly.Hash(), {}, common.HexToHash("0xdead")} {
		headTD, blockTD, storedTD, err = chain.ValidatedSyncProgress(context.Background(), hash)
		require.NoError(t, err)
		require.Zero(t, headTD.Cmp(want))
		require.Nil(t, blockTD)
		if hash == side.Hash() || hash == blocks[1].Hash() {
			require.NotNil(t, storedTD)
			stored := new(big.Int).Set(storedTD)
			storedTD.SetInt64(0)
			block := chain.GetBlockByHash(hash)
			require.NotNil(t, block)
			require.Zero(t, chain.GetTd(hash, block.NumberU64()).Cmp(stored))
		} else {
			require.Nil(t, storedTD)
		}
	}
}

func TestValidatedSyncProgressCancellation(t *testing.T) {
	for _, stage := range []string{"chain lock", "verification"} {
		t.Run(stage, func(t *testing.T) {
			chain, _, blocks := newPipelineHelperChain(t)
			if stage == "chain lock" {
				chain.chainmu.MustLock()
				defer chain.chainmu.Unlock()
			} else {
				gate := make(chan struct{})
				chain.srcHoldForTesting = func(uint64) { <-gate }
				defer close(gate)
				_, err := chain.InsertChain(blocks[:1], false)
				require.NoError(t, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			headTD, blockTD, storedTD, err := chain.ValidatedSyncProgress(ctx, blocks[0].Hash())
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Nil(t, headTD)
			require.Nil(t, blockTD)
			require.Nil(t, storedTD)
			if stage == "verification" {
				require.NotNil(t, chain.pendingImportSRC)
				require.Equal(t, blocks[0].Hash(), chain.CurrentBlock().Hash())
			}
		})
	}
}

func TestValidatedSyncProgressStopped(t *testing.T) {
	chain, _, _ := newPipelineHelperChain(t)
	chain.stopWithoutSaving()
	headTD, blockTD, storedTD, err := chain.ValidatedSyncProgress(context.Background(), common.Hash{})
	require.ErrorIs(t, err, errChainStopped)
	require.Nil(t, headTD)
	require.Nil(t, blockTD)
	require.Nil(t, storedTD)
}

func TestValidatedSyncProgressCancelledSnapshot(t *testing.T) {
	chain, _, _ := newPipelineHelperChain(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 10 {
		headTD, blockTD, storedTD, err := chain.ValidatedSyncProgress(ctx, common.Hash{})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, headTD)
		require.Nil(t, blockTD)
		require.Nil(t, storedTD)
	}
}

func TestValidatedSyncProgressPipelined(t *testing.T) {
	for _, scheme := range []string{rawdb.HashScheme, rawdb.PathScheme} {
		for _, outcome := range []string{"valid", "root mismatch", "SRC failure"} {
			t.Run(scheme+"/"+outcome, func(t *testing.T) {
				genesis := &Genesis{Config: params.AllEthashProtocolChanges, BaseFee: big.NewInt(params.InitialBaseFee)}
				_, blocks, _ := GenerateChainWithGenesis(genesis, ethash.NewFaker(), 2, nil)
				chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), pipelinedConfig(scheme))
				require.NoError(t, err)
				t.Cleanup(chain.Stop)
				gate := make(chan struct{})
				var once sync.Once
				release := func() { once.Do(func() { close(gate) }) }
				t.Cleanup(release)
				chain.SetSRCHookForTesting(func(uint64) {
					<-gate
					if outcome == "SRC failure" {
						panic("SRC failure")
					}
				})
				block := blocks[0]
				if outcome == "root mismatch" {
					header := block.Header()
					header.Root = common.HexToHash("0xdeadbeef")
					block = types.NewBlockWithHeader(header).WithBody(*block.Body())
				}
				_, err = chain.InsertChain(types.Blocks{block}, false)
				require.NoError(t, err)
				require.Equal(t, block.Hash(), chain.CurrentBlock().Hash())
				done := make(chan error, 1)
				go func() {
					_, _, _, err := chain.ValidatedSyncProgress(context.Background(), block.Hash())
					done <- err
				}()
				select {
				case err := <-done:
					t.Fatalf("completion returned before verification: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				release()
				select {
				case err = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("completion did not return after verification")
				}
				if outcome == "valid" {
					require.NoError(t, err)
					_, err = chain.InsertChain(blocks[1:], false)
					require.NoError(t, err)
					_, _, _, err = chain.ValidatedSyncProgress(context.Background(), blocks[1].Hash())
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, outcome)
					require.Equal(t, block.ParentHash(), chain.CurrentBlock().Hash())
					require.Equal(t, common.Hash{}, chain.GetCanonicalHash(block.NumberU64()))
					require.Nil(t, chain.pendingImportSRC)
					require.Nil(t, chain.GetLastFlatDiff())
				}
			})
		}
	}
}

func TestValidatedSyncProgressStopping(t *testing.T) {
	chain, _, blocks := newPipelineHelperChain(t)
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	chain.SetSRCHookForTesting(func(uint64) { <-gate })
	_, err := chain.InsertChain(blocks[:1], false)
	require.NoError(t, err)
	stopped := make(chan struct{})
	go func() {
		chain.stopWithoutSaving()
		close(stopped)
	}()
	t.Cleanup(func() {
		release()
		<-stopped
	})
	<-chain.quit
	require.Eventually(t, func() bool {
		chain.pendingImportSRCMu.Lock()
		defer chain.pendingImportSRCMu.Unlock()
		return chain.pendingImportSRC == nil
	}, time.Second, time.Millisecond)
	headTD, blockTD, storedTD, err := chain.ValidatedSyncProgress(context.Background(), blocks[0].Hash())
	require.ErrorIs(t, err, errChainStopped)
	require.Nil(t, headTD)
	require.Nil(t, blockTD)
	require.Nil(t, storedTD)
}

func TestValidatedSyncProgressShutdownDuringVerification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collected := make(chan struct{})
		defer close(collected)
		chain := &BlockChain{
			chainmu:          syncx.NewClosableMutex(),
			quit:             make(chan struct{}),
			pendingImportSRC: &pendingImportSRCState{collectedCh: collected},
		}
		done := make(chan error, 1)
		go func() {
			_, _, _, err := chain.ValidatedSyncProgress(context.Background(), common.Hash{})
			done <- err
		}()
		synctest.Wait()
		go chain.stopWithoutSaving()
		synctest.Wait()

		select {
		case err := <-done:
			require.ErrorIs(t, err, errChainStopped)
		default:
			t.Fatal("shutdown did not release the verification waiter")
		}
		require.True(t, chain.chainmu.TryLockNow())
		chain.chainmu.Unlock()
	})
}

func TestValidatedSyncProgressVerificationFinishesDuringShutdown(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"valid", nil},
		{"failed", errors.New("verification failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pending := &pendingImportSRCState{collectedCh: make(chan struct{})}
				chain := &BlockChain{quit: make(chan struct{}), pendingImportSRC: pending}
				done := make(chan error, 1)
				go func() { done <- chain.waitForImportVerification(context.Background()) }()
				synctest.Wait()
				chain.stopping.Store(true)
				pending.collectedErr = tc.err
				close(pending.collectedCh)
				require.ErrorIs(t, <-done, errChainStopped)
				require.Same(t, pending, chain.pendingImportSRC)
			})
		})
	}
}
