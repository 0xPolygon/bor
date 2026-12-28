package ethapi

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

type balanceStateBackend struct {
	*testBackendWithNonCanonicalBlock
	queries []rpc.BlockNumberOrHash
}

func (b *balanceStateBackend) StateAndHeaderByNumberOrHash(ctx context.Context, q rpc.BlockNumberOrHash) (*state.StateDB, *types.Header, error) {
	b.queries = append(b.queries, q)
	return b.StateAndHeaderByNumber(ctx, 0)
}

func checkBalanceStateSelection(t *testing.T, backend *testBackend, canonical bool) {
	t.Helper()
	header := backend.chain.GetBlockByNumber(2).Header()
	if !canonical {
		header.ParentHash = common.Hash{42}
	}
	block := types.NewBlockWithHeader(header)
	b := &balanceStateBackend{testBackendWithNonCanonicalBlock: &testBackendWithNonCanonicalBlock{testBackend: backend, nonCanonicalBlock: block}}
	changes, err := NewBorAPI(b).GetBalanceChangesInBlock(t.Context(), rpc.BlockNumberOrHashWithHash(block.Hash(), canonical))
	if err != nil || len(changes) != 0 || len(b.queries) != 2 {
		t.Fatalf("changes %v, state queries %v, error %v", changes, b.queries, err)
	}
	for i, want := range []common.Hash{block.ParentHash(), block.Hash()} {
		if got, ok := b.queries[i].Hash(); !ok || got != want || b.queries[i].RequireCanonical != (canonical && i == 1) {
			t.Errorf("state query %d = %v, want hash %v", i, b.queries[i], want)
		}
	}
}
