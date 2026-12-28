package core

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

func transferChain(t *testing.T, n int) (*Genesis, []*types.Block) {
	t.Helper()
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	sender := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &Genesis{
		Config:  params.AllEthashProtocolChanges,
		Alloc:   types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	_, blocks, _ := GenerateChainWithGenesis(genesis, ethash.NewFaker(), n, func(_ int, gen *BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xaa}, big.NewInt(1), params.TxGas, gen.header.BaseFee, nil),
			types.LatestSigner(genesis.Config), key)
		require.NoError(t, err)
		gen.AddTx(tx)
	})
	return genesis, blocks
}

func TestPipelinedCommitWaitReportsFailedCheck(t *testing.T) {
	genesis, blocks := transferChain(t, 1)
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), pipelinedConfig(rawdb.PathScheme))
	require.NoError(t, err)
	defer chain.Stop()

	// The header claims the committed parent root, so a trie open at it
	// succeeds even though the block's own writes aren't in it.
	h := types.CopyHeader(blocks[0].Header())
	h.Root = chain.CurrentBlock().Root
	bad := types.NewBlockWithHeader(h).WithBody(*blocks[0].Body())
	_, err = chain.InsertChain(types.Blocks{bad}, false)
	require.NoError(t, err)
	require.Equal(t, bad.Hash(), chain.CurrentBlock().Hash())

	require.Error(t, chain.WaitForPipelinedStateCommit(context.Background(), bad.Root()))
	_, err = chain.SealingStateAt(bad.Root())
	require.Error(t, err)
	_, _, _, _, err = chain.SealingStateAtWithReaders(bad.Root())
	require.Error(t, err)
}

func TestPipelinedCommitWaitTimesOut(t *testing.T) {
	genesis, blocks := transferChain(t, 1)
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), pipelinedConfig(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	// Release the held SRC on every exit, before chain.Stop waits for it.
	gate := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(gate) })
	chain.srcHoldForTesting = func(uint64) { <-gate }
	_, err = chain.InsertChain(blocks, false)
	require.NoError(t, err)

	start := time.Now()
	err = chain.WaitForPipelinedStateCommit(context.Background(), blocks[0].Root())
	require.ErrorIs(t, err, errPipelinedStateCommitTimeout)
	require.GreaterOrEqual(t, time.Since(start), pipelinedStateCommitWaitCap)

	release.Do(func() { close(gate) })
	require.NoError(t, chain.WaitForPipelinedStateCommit(context.Background(), blocks[0].Root()))
}

func TestPipelinedCommitWaitCoversPublishWindow(t *testing.T) {
	chain, _, blocks := newPipelineHelperChain(t)
	block := blocks[0]

	// The head is written, its SRC not registered yet.
	chain.markPendingImportHeadState(block)
	done := make(chan error, 1)
	go func() { done <- chain.WaitForPipelinedStateCommit(context.Background(), block.Root()) }()
	select {
	case err := <-done:
		t.Fatalf("wait returned (%v) before the SRC was registered", err)
	case <-time.After(50 * time.Millisecond):
	}

	failed := errors.New("collect failed")
	verified, collected := make(chan struct{}), make(chan struct{})
	// chain.Stop flushes the pending SRC, which waits for collection.
	t.Cleanup(func() { close(collected) })
	chain.pendingImportSRCMu.Lock()
	chain.pendingImportSRC = &pendingImportSRCState{block: block, collectedCh: collected, verifiedCh: verified, collectedErr: failed}
	chain.pendingImportSRCMu.Unlock()
	chain.clearPendingImportHeadState(block)
	close(verified)

	select {
	case err := <-done:
		require.ErrorIs(t, err, failed)
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not return after the SRC was registered")
	}
}

func TestPipelinedFlushKeepsEntryUntilCollected(t *testing.T) {
	chain, _, blocks := newPipelineHelperChain(t)
	collected := make(chan struct{})
	pending := &pendingImportSRCState{block: blocks[0], collectedCh: collected, verifiedCh: make(chan struct{})}
	chain.pendingImportSRCMu.Lock()
	chain.pendingImportSRC = pending
	chain.pendingImportSRCMu.Unlock()

	done := make(chan error, 1)
	go func() { done <- chain.flushPendingImportSRC(true) }()
	time.Sleep(20 * time.Millisecond)
	chain.pendingImportSRCMu.Lock()
	registered := chain.pendingImportSRC == pending
	chain.pendingImportSRCMu.Unlock()
	require.True(t, registered, "entry dropped before collection finished")

	close(collected)
	require.NoError(t, <-done)
	chain.pendingImportSRCMu.Lock()
	defer chain.pendingImportSRCMu.Unlock()
	require.Nil(t, chain.pendingImportSRC)
}

func TestPipelinedCommitWaitEndsBeforeWitnessPublish(t *testing.T) {
	chain, _, blocks := newPipelineHelperChain(t)
	block := blocks[0]

	// A subscriber that never reads holds witness publishing, which runs
	// after verification.
	held := make(chan WitnessReadyEvent)
	sub := chain.SubscribeWitnessReadyEvent(held)
	defer sub.Unsubscribe()

	pending := &pendingImportSRCState{
		block:       block,
		src:         &pendingSRCState{root: block.Root(), witness: []byte{0x01}},
		collectedCh: make(chan struct{}),
		verifiedCh:  make(chan struct{}),
	}
	chain.pendingImportSRCMu.Lock()
	chain.pendingImportSRC = pending
	chain.pendingImportSRCMu.Unlock()
	chain.wg.Add(1)
	go chain.runImportAutoCollection(pending)

	require.NoError(t, chain.WaitForPipelinedStateCommit(context.Background(), block.Root()))
	select {
	case <-pending.collectedCh:
		t.Fatal("collection finished while witness publishing was held")
	default:
	}
	<-held
	<-pending.collectedCh
}

func TestPipelinedCommitWaitPublishWindowEnds(t *testing.T) {
	chain, _, blocks := newPipelineHelperChain(t)
	root := blocks[0].Root()
	chain.markPendingImportHeadState(blocks[0])

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, chain.WaitForPipelinedStateCommit(ctx, root), context.Canceled)

	deadline := make(chan time.Time)
	close(deadline)
	p, err := chain.pendingImportSRCForRoot(context.Background(), root, deadline)
	require.Nil(t, p)
	require.ErrorIs(t, err, errPipelinedStateCommitTimeout)
}

func TestPipelinedReaderReleaseKeepsVerifiedRoot(t *testing.T) {
	genesis, blocks := transferChain(t, 1)
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), pipelinedConfig(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	// Hold witness publishing, which runs after readers are woken and before
	// trie GC takes the chain's reference.
	held := make(chan WitnessReadyEvent)
	sub := chain.SubscribeWitnessReadyEvent(held)
	defer sub.Unsubscribe()
	_, err = chain.InsertChain(blocks, true)
	require.NoError(t, err)
	root := blocks[0].Root()
	require.NoError(t, chain.WaitForPipelinedStateCommit(context.Background(), root))

	// A read-only reader takes and releases its reference in that gap.
	chain.TrieDB().Reference(root, common.Hash{})
	chain.TrieDB().Dereference(root)

	<-held
	require.NoError(t, chain.flushPendingImportSRC(true))
	_, err = state.New(root, chain.statedb)
	require.NoError(t, err)
}

func TestPipelinedArchiveHoldOutlivesRelease(t *testing.T) {
	genesis, blocks := transferChain(t, 1)
	cfg := pipelinedConfig(rawdb.HashScheme)
	cfg.ArchiveMode = true
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), cfg)
	require.NoError(t, err)
	defer chain.Stop()

	// Hold collection between verification and the archive commit.
	held := make(chan WitnessReadyEvent)
	sub := chain.SubscribeWitnessReadyEvent(held)
	defer sub.Unsubscribe()
	_, err = chain.InsertChain(blocks, true)
	require.NoError(t, err)
	root := blocks[0].Root()
	require.NoError(t, chain.WaitForPipelinedStateCommit(context.Background(), root))

	// In archive mode the release keeps the reference: the commit, not the
	// release, is what lets the root go. Dropping the collector's own hold
	// must leave the root in memory.
	chain.holdImportRoot(root)()
	chain.TrieDB().Dereference(root)
	_, err = state.New(root, chain.statedb)
	require.NoError(t, err)

	<-held
	require.NoError(t, chain.flushPendingImportSRC(true))
}
