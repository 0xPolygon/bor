package core

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
)

type failingVerifier struct {
	consensus.Engine
	fail uint64
}

func (e failingVerifier) VerifyHeader(chain consensus.ChainHeaderReader, header *types.Header) error {
	if header.Number.Uint64() == e.fail {
		return errors.New("parent re-verification failed")
	}
	return e.Engine.VerifyHeader(chain, header)
}

// The stateless importers call handleHeaderVerificationError with chainmu held,
// so a conflicting parent that fails re-verification must be rejected without
// rewinding: SetHead would wait on the importer's own lock.
func TestHandleHeaderVerificationErrorRejectsInvalidParentWithoutRewind(t *testing.T) {
	_, genesis, bc, err := newCanonical(ethash.NewFaker(), 4, true, rawdb.HashScheme)
	require.NoError(t, err)
	defer bc.Stop()

	_, side := makeBlockChainWithGenesis(genesis, 4, ethash.NewFaker(), canonicalSeed+1)
	block := side[3]
	require.NotEqual(t, bc.GetBlockByNumber(3).Hash(), block.ParentHash())

	bc.engine = failingVerifier{Engine: bc.engine, fail: 3}
	head := bc.CurrentBlock().Hash()

	require.True(t, bc.chainmu.TryLock())
	done := make(chan error, 1)
	go func() { done <- bc.handleHeaderVerificationError(block, 0, consensus.ErrUnknownAncestor) }()

	select {
	case err = <-done:
		bc.chainmu.Unlock()
	case <-time.After(5 * time.Second):
		bc.chainmu.Unlock()
		<-done
		t.Fatal("handler blocked on the chain mutex held by the importer")
	}

	require.Error(t, err)
	require.Equal(t, head, bc.CurrentBlock().Hash())
}
