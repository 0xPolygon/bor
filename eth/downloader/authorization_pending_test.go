package downloader

import (
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/types"
)

// pendingHeaderChain rejects every header the way the Bor engine does while the
// signer's span is still unsettled.
type pendingHeaderChain struct {
	LightChain
}

func (pendingHeaderChain) InsertHeaderChain([]*types.Header) (int, error) {
	return 0, fmt.Errorf("verify seal: %w", consensus.ErrAuthorizationPending)
}

func TestSnapHeaderImportKeepsPendingAuthorization(t *testing.T) {
	tester := newTester(t)
	defer tester.terminate()

	d := tester.downloader
	d.lightchain = pendingHeaderChain{LightChain: tester.chain}
	d.mode.Store(uint32(SnapSync))
	d.headerProcCh = make(chan *headerTask, 1)

	header := &types.Header{Number: big.NewInt(1), ParentHash: tester.chain.Genesis().Hash()}
	d.headerProcCh <- &headerTask{headers: []*types.Header{header}, hashes: []common.Hash{header.Hash()}}

	err := d.processHeaders(1, big.NewInt(1), nil, false)
	if !errors.Is(err, errInvalidChain) || !errors.Is(err, consensus.ErrAuthorizationPending) {
		t.Fatalf("got %v, want an invalid chain error carrying ErrAuthorizationPending", err)
	}
	if reason, ok := classifySyncFailure(err); !ok || reason != peerFailureAuthorizationPending {
		t.Fatalf("got reason %q (%v), want %q", reason, ok, peerFailureAuthorizationPending)
	}
}

func TestPendingAuthorizationBacksPeerOff(t *testing.T) {
	decision := (&peerConnection{}).responseDecision(peerFailureAuthorizationPending)
	if decision.action != peerResponseBackoff || decision.backoff != peerSoftBackoff {
		t.Fatalf("got %+v, want a soft backoff", decision)
	}
}
