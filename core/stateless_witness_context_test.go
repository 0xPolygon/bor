package core

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestStatelessImportWitnessContextHash(t *testing.T) {
	f := newBlockhashWitnessFixture(t)

	// Same parent, number and proofs as the honest witness, but a context
	// header that is not the imported block's.
	foreignContext := func() *stateless.Witness {
		w := f.honestWitness.Copy()
		context := types.CopyHeader(w.Header())
		context.Extra = append(context.Extra, 0xff)
		w.SetHeader(context)
		return w
	}

	for _, parallel := range []bool{false, true} {
		name := "serial"
		if parallel {
			name = "parallel"
		}
		t.Run(name+"/stored witness belongs to the block", func(t *testing.T) {
			chain := f.newStatelessChain(t, parallel)
			if _, err := chain.InsertChainStateless(types.Blocks{f.honestBlock}, []*stateless.Witness{f.honestWitness.Copy()}); err != nil {
				t.Fatal(err)
			}
			stored := decodeWitness(t, chain.GetWitness(f.honestBlock.Hash()))
			if got := stored.Header().Hash(); got != f.honestBlock.Hash() {
				t.Fatalf("stored witness context hash=%x, want %x", got, f.honestBlock.Hash())
			}
		})
		t.Run(name+"/foreign context is rejected", func(t *testing.T) {
			chain := f.newStatelessChain(t, parallel)
			head := chain.CurrentBlock().Hash()
			_, err := chain.InsertChainStateless(types.Blocks{f.honestBlock}, []*stateless.Witness{foreignContext()})
			if !errors.Is(err, stateless.ErrInvalidWitness) {
				t.Fatalf("err=%v, want ErrInvalidWitness", err)
			}
			if got := chain.CurrentBlock().Hash(); got != head {
				t.Fatalf("head moved to %x", got)
			}
			if stored := chain.GetWitness(f.honestBlock.Hash()); len(stored) != 0 {
				t.Fatalf("witness stored under the rejected block (%d bytes)", len(stored))
			}
		})
	}

	t.Run("ProcessBlockWithWitnesses", func(t *testing.T) {
		chain := f.newStatelessChain(t, false)
		if _, _, err := chain.ProcessBlockWithWitnesses(f.honestBlock, foreignContext()); !errors.Is(err, stateless.ErrInvalidWitness) {
			t.Fatalf("err=%v, want ErrInvalidWitness", err)
		}
	})
}
