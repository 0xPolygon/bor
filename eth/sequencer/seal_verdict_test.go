package sequencer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/bor"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/miner"
)

// A foreign seal at our height releases the gate only when the engine's error
// proves that seal can never be canonical. An error that only says this node
// could not tell keeps the refusal, at each place the gate consults the engine.
func TestSealGateReleasesOnlyOnProvenInvalidSeal(t *testing.T) {
	verifierResults := []struct {
		name    string
		err     error
		release bool
	}{
		{name: "engine accepts the seal", err: nil},
		{name: "signer outside a settled producer set", err: &bor.UnauthorizedSignerError{Number: 2}, release: true},
		{name: "number out of range", err: consensus.ErrInvalidNumber, release: true},
		{name: "wrong difficulty", err: &bor.WrongDifficultyError{Number: 2, Expected: 1, Actual: 2}},
		{name: "malformed signature", err: errors.New("extra-data 65 byte signature suffix missing")},
		{name: "signer outside a producer set that may be stale", err: errors.New("signer is not a part of the producer set")},
		{name: "heimdall unreachable", err: errors.New("heimdall unreachable")},
		{name: "unknown ancestor", err: consensus.ErrUnknownAncestor},
		{name: "future block", err: consensus.ErrFutureBlock},
		{name: "too soon", err: &bor.BlockTooSoonError{Number: 2}},
		{name: "engine shutting down", err: context.Canceled},
	}

	sites := []struct {
		name string
		arm  func(t *testing.T, p *Publisher, ours *types.Block, foreign *types.Header)
	}{
		{name: "decoded seal lost the gate", arm: armDecodedSealLoss},
		{name: "stale ack lost the gate", arm: armStaleAckLoss},
		{name: "last look after the budget", arm: armPendingGate},
	}

	for _, site := range sites {
		for _, vr := range verifierResults {
			t.Run(site.name+"/"+vr.name, func(t *testing.T) {
				h := startHarness(t)
				p := newTestPublisher(t, h, &fakeChain{canonical: map[uint64]common.Hash{}})

				sealed := publishBlock(t, p, 1, common.Hash{0xef}, 1)
				waitHead(t, h, p, 5*time.Second)
				parent := sealHash(t, sealed)

				foreign := testHeader(2, parent)
				foreign.Extra = []byte("foreign producer")

				var consulted atomic.Int32

				p.SetSealVerifier(func(header *types.Header) error {
					if header.Hash() != foreign.Hash() {
						return nil
					}

					consulted.Add(1)

					return vr.err
				})

				// Our open and transaction are acked before the foreign
				// generation lands, as when another producer seals the height
				// under a block we are still building.
				header := testHeader(2, parent)
				p.OpenBlock(2, header.Time, parent, header.GasLimit, header.BaseFee)

				tx := testTx(t, 0)
				p.PublishTx(tx)
				waitDrained(t, p, 5*time.Second)

				appendForeignOpen(t, h, 2, parent)
				appendForeignSeal(t, h, foreign)

				site.arm(t, p, blockFor(header, []*types.Transaction{tx}), foreign)

				want := miner.SealRefused
				if vr.release {
					want = miner.SealUnknown
				}

				if v := p.ConfirmSeal(300 * time.Millisecond); v != want {
					t.Fatalf("verdict = %v, want %v", v, want)
				}

				if consulted.Load() == 0 {
					t.Fatal("the gate never consulted the engine on the foreign seal")
				}
			})
		}
	}
}

// armDecodedSealLoss resolves a pending gate from a tail read that decoded
// the foreign seal, which marks it lost and keeps the header.
func armDecodedSealLoss(t *testing.T, p *Publisher, ours *types.Block, foreign *types.Header) {
	t.Helper()

	gateUnpublished(p, ours)

	p.mu.Lock()
	p.resolveGateFromSealLocked(tailInfo{sealDecoded: true, lastSealHash: foreign.Hash(), lastSealHeader: foreign})
	lost := p.gate.verdict == gateLost && p.gate.lostHeader == foreign
	p.mu.Unlock()

	if !lost {
		t.Fatal("the decoded foreign seal did not mark the gate lost with its header")
	}
}

// armStaleAckLoss seals our block over the foreign seal: the store answers
// our seal with a STALE, which marks the gate lost with no header, and the
// gate fetches the seal standing at the height.
func armStaleAckLoss(t *testing.T, p *Publisher, ours *types.Block, _ *types.Header) {
	t.Helper()

	p.SealBlock(ours)
}

// armPendingGate leaves the gate pending, so the budget expires and the last
// look finds the foreign seal.
func armPendingGate(t *testing.T, p *Publisher, ours *types.Block, _ *types.Header) {
	t.Helper()

	gateUnpublished(p, ours)
}

func gateUnpublished(p *Publisher, ours *types.Block) {
	txs := make([]common.Hash, 0, len(ours.Transactions()))
	for _, tx := range ours.Transactions() {
		txs = append(txs, tx.Hash())
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.gate = sealGate{height: 2, hash: ours.Hash(), txs: txs}
}
