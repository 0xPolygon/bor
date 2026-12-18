package miner

import (
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// These share the package-level finalityGrace, so they must not run in
// parallel with each other.

// A restarting producer must not build until finality has spoken about the
// chain it holds. The failure this prevents: a same-key node came back from
// a restart, synced a head, and mined a four-block private fork before its
// milestone view caught up — every peer refused the whole lineage with a
// whitelist mismatch, and the blocks were reorged away.
func TestFinalityGateWaitsForAMilestoneAfterRestart(t *testing.T) {
	w, b, _ := newSequencerTestWorker(t)

	if w.finalityConfirmed() {
		t.Fatal("a fresh producer with no milestone built immediately: this " +
			"is the window where a restart mines onto a fork finality has " +
			"already rejected")
	}

	// A milestone naming our own chain confirms the fork.
	head := b.chain.CurrentBlock()
	b.setMilestone(head.Number.Uint64(), head.Hash())

	if !w.finalityConfirmed() {
		t.Fatal("a milestone matching our canonical chain must release the gate")
	}
}

// Confirmation latches: steady-state production must not re-check, or a
// producer would stall every time the milestone view lagged its own head.
func TestFinalityGateLatchesOnceConfirmed(t *testing.T) {
	w, b, _ := newSequencerTestWorker(t)

	head := b.chain.CurrentBlock()
	b.setMilestone(head.Number.Uint64(), head.Hash())

	if !w.finalityConfirmed() {
		t.Fatal("gate did not open on a matching milestone")
	}

	// A milestone that no longer matches (our head has moved on, as it
	// always does) must not re-close the gate.
	b.setMilestone(head.Number.Uint64()+5, common.Hash{0x99})

	if !w.finalityConfirmed() {
		t.Fatal("gate re-closed after confirming: a producer would stall " +
			"whenever finality lagged its own head, which is always")
	}
}

// A milestone that names a block we do not have is proof we are on a
// rejected fork. Refuse for as long as that holds — the grace window is for
// ambiguity, not for contradiction.
func TestFinalityGateRefusesAConflictingChainPastGrace(t *testing.T) {
	w, _, _ := newSequencerTestWorker(t)

	restore := finalityGrace
	finalityGrace = 0 // grace already expired
	t.Cleanup(func() { finalityGrace = restore })

	w.eth.(*testWorkerBackend).setMilestone(1, common.Hash{0xbe, 0xef})

	if w.finalityConfirmed() {
		t.Fatal("built on a chain that provably conflicts with the " +
			"whitelisted milestone: every block extends ground that is " +
			"already reorged away")
	}
}

// Liveness: with no milestone at all — a fresh chain, or Heimdall down — the
// grace expires and production proceeds. A producer that never hears from
// Heimdall must pause, not halt.
func TestFinalityGateOpensAfterGraceWithoutMilestone(t *testing.T) {
	w, _, _ := newSequencerTestWorker(t)

	restore := finalityGrace
	finalityGrace = 0
	t.Cleanup(func() { finalityGrace = restore })

	if !w.finalityConfirmed() {
		t.Fatal("a producer with no milestone never started: a Heimdall " +
			"outage must cost a pause, not the chain")
	}
}

// The grace measures eligibility, not uptime. A restart's resync never
// consults the gate (commitWork returns on syncing first), so a resync
// that outlives the grace would otherwise consume it silently and open
// the gate the instant sync completes — the exact window the gate covers.
func TestFinalityGraceRearmsWhenSyncCompletes(t *testing.T) {
	w, _, _ := newSequencerTestWorker(t)

	// Age the anchor past the grace, as a long resync does.
	w.eligibleSince.Store(time.Now().Add(-2 * finalityGrace).UnixNano())

	if !w.finalityConfirmed() {
		t.Fatal("sanity: an expired grace with no milestone opens the gate")
	}

	// Sync completion re-arms (miner's DoneEvent/FailedEvent handling).
	w.rearmFinalityGrace()

	if w.finalityConfirmed() {
		t.Fatal("the gate opened with zero effective wait after sync: the " +
			"grace must restart when the node becomes eligible to build")
	}
}

// The gate must actually stop production, not merely report. Driven through
// the running worker's own loops — commitWork is the single path every build
// takes, and this asserts the wiring, not the predicate.
func TestFinalityGateBlocksProduction(t *testing.T) {
	w, b, rec := newSequencerTestWorker(t)

	b.txPool.Add([]*types.Transaction{b.newRandomTxWithNonce(false, 0)}, true)

	// No milestone, grace running: the gate is shut.
	w.start()
	defer w.stop()

	time.Sleep(1500 * time.Millisecond)

	if opens, _, _, _ := rec.snapshot(); len(opens) != 0 {
		t.Fatalf("produced %d blocks while finality had not confirmed our "+
			"chain: this is the restart window that mined a doomed fork",
			len(opens))
	}

	// Confirm our chain, then retrigger. In production the veblop fallback
	// does this every block period for a stalled producer; the clique test
	// engine skips that path, so poke startCh directly.
	head := b.chain.CurrentBlock()
	b.setMilestone(head.Number.Uint64(), head.Hash())
	w.start()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if opens, _, _, _ := rec.snapshot(); len(opens) > 0 {
			return
		}

		if time.Now().After(deadline) {
			t.Fatal("no production after finality confirmed the chain: the " +
				"gate never reopens and the producer is stuck")
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// A finality-mismatch rewind moves the node off the chain the latch
// confirmed. Re-arming must close the gate again, so a later milestone that
// conflicts with the rewound chain keeps the producer from building on it.
func TestFinalityGateRelatchesAfterRewind(t *testing.T) {
	w, b, _ := newSequencerTestWorker(t)

	head := b.chain.CurrentBlock()
	b.setMilestone(head.Number.Uint64(), head.Hash())

	if !w.finalityConfirmed() {
		t.Fatal("gate did not open on a matching milestone")
	}

	restore := finalityGrace
	finalityGrace = 0
	t.Cleanup(func() { finalityGrace = restore })

	// The rewind path (eth's borVerify) re-arms through the Miner.
	(&Miner{worker: w}).RearmFinalityGrace(0)
	b.setMilestone(head.Number.Uint64(), common.Hash{0xbe, 0xef})

	if w.finalityConfirmed() {
		t.Fatal("the latch survived the rewind: production reopened on a " +
			"chain the current milestone contradicts")
	}
}

// A confirmation that read the chain before a rewind re-armed the gate must
// not latch after it: the chain it confirmed may be gone.
func TestFinalityGateIgnoresConfirmationRacingARearm(t *testing.T) {
	w, b, _ := newSequencerTestWorker(t)

	head := b.chain.CurrentBlock()
	b.setMilestone(head.Number.Uint64(), head.Hash())
	b.onNextMilestoneRead(w.rearmFinalityGrace)
	if w.finalityConfirmed() {
		t.Fatal("a confirmation that raced a re-arm reported the gate open")
	}

	restore := finalityGrace
	finalityGrace = 0
	t.Cleanup(func() { finalityGrace = restore })

	b.setMilestone(head.Number.Uint64(), common.Hash{0xbe, 0xef})

	if w.finalityConfirmed() {
		t.Fatal("a confirmation that started before the re-arm latched the gate " +
			"open on a chain the current milestone contradicts")
	}
}

// The grace path is subject to the same epoch check: a grace that expired
// before a re-arm must not open the gate after it. A negative grace makes the
// clock read pass whatever it reads, as it does when the read lands before
// the re-arm, so only the epoch check can refuse.
func TestFinalityGateIgnoresGraceRacingARearm(t *testing.T) {
	w, b, _ := newSequencerTestWorker(t)

	restore := finalityGrace
	finalityGrace = -time.Hour
	t.Cleanup(func() { finalityGrace = restore })

	b.onNextMilestoneRead(w.rearmFinalityGrace)

	if w.finalityConfirmed() {
		t.Fatal("a grace check that raced a re-arm reported the gate open")
	}
}

// After a rewind to the whitelisted milestone, that milestone still matches
// the rewound chain. It must not re-latch the gate: only a milestone above
// the rewind target confirms the chain again.
func TestFinalityGateNeedsAMilestoneAboveTheRewindFloor(t *testing.T) {
	chainConfig := localWriteChainConfig()
	engine, ctrl := getFakeBorFromConfig(t, chainConfig)
	defer engine.Close()
	defer ctrl.Finish()

	now := uint64(time.Now().Unix())
	genesis := &core.Genesis{
		Config:    chainConfig,
		Timestamp: now,
		GasLimit:  params.GenesisGasLimit,
		BaseFee:   big.NewInt(params.InitialBaseFee),
	}
	block := newSignedLocalWriteBlock(t, chainConfig, genesis.ToBlock(), now+1, []byte{0})

	chain, _ := newLocalWriteChain(t, genesis, engine)
	defer chain.Stop()
	_, err := chain.InsertChain(types.Blocks{block}, false)
	require.NoError(t, err)

	b := &testWorkerBackend{}
	w := &worker{chain: chain, eth: b}
	b.setMilestone(1, block.Hash())

	w.rearmFinalityGraceAbove(1)
	if w.finalityConfirmed() {
		t.Fatal("the milestone at the rewind target re-latched the gate")
	}

	w.rearmFinalityGraceAbove(0)
	if !w.finalityConfirmed() {
		t.Fatal("a canonical milestone above the rewind target did not confirm the chain")
	}
}
