package downloader

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

// TestDeliverReceiptsChecksHeader delivers receipt lists that match the
// header's receipt root but disagree with its bloom or gas used.
func TestDeliverReceiptsChecksHeader(t *testing.T) {
	userLog := &types.Log{Address: common.Address{0x01}}
	receipts := func() types.Receipts {
		rs := types.Receipts{
			{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: params.TxGas, Logs: []*types.Log{userLog}},
			{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: 2 * params.TxGas},
		}
		for _, r := range rs {
			r.Bloom = types.CreateBloom(r)
		}
		return rs
	}

	tests := []struct {
		name    string
		mutate  func(types.Receipts, *types.Header)
		wantErr bool
	}{
		{name: "matching", mutate: func(types.Receipts, *types.Header) {}},
		{
			name:    "bloom mismatch",
			mutate:  func(_ types.Receipts, h *types.Header) { h.Bloom = types.Bloom{} },
			wantErr: true,
		},
		{
			name: "decreasing cumulative gas",
			mutate: func(rs types.Receipts, _ *types.Header) {
				rs[0].CumulativeGasUsed, rs[1].CumulativeGasUsed = 2*params.TxGas, params.TxGas
			},
			wantErr: true,
		},
		{
			name:    "cumulative gas above header",
			mutate:  func(_ types.Receipts, h *types.Header) { h.GasUsed = params.TxGas },
			wantErr: true,
		},
	}
	configs := []struct {
		name    string
		borCfg  *params.BorConfig
		wantErr error
	}{
		{name: "no bor config", wantErr: errInvalidChain},
		{
			name:    "post-Madhugiri",
			borCfg:  &params.BorConfig{Sprint: map[string]uint64{"0": 16}, MadhugiriBlock: big.NewInt(0)},
			wantErr: errInvalidChain,
		},
		{
			name:    "pre-Madhugiri",
			borCfg:  &params.BorConfig{Sprint: map[string]uint64{"0": 16}, MadhugiriBlock: big.NewInt(100)},
			wantErr: errInvalidReceipt,
		},
	}
	for _, cfg := range configs {
		for _, tt := range tests {
			t.Run(cfg.name+"/"+tt.name, func(t *testing.T) {
				rs := receipts()
				header := &types.Header{
					Number:  big.NewInt(1),
					GasUsed: 2 * params.TxGas,
					Bloom:   types.MergeBloom(rs),
				}
				tt.mutate(rs, header)
				header.ReceiptHash = types.DeriveSha(rs, trie.NewStackTrie(nil))

				q := newQueue(10, 10, cfg.borCfg)
				q.Prepare(1, SnapSync)
				q.Schedule([]*types.Header{header}, []common.Hash{header.Hash()}, 1)

				peer := dummyPeer("peer")
				if req, _, _ := q.ReserveReceipts(peer, 1); req == nil {
					t.Fatal("no receipt request reserved")
				}
				encoded := types.EncodeBlockReceiptLists([]types.Receipts{rs})
				accepted, err := q.DeliverReceipts(peer.id, encoded, func(int, *big.Int) common.Hash { return header.ReceiptHash })

				if !tt.wantErr {
					if err != nil || accepted != 1 {
						t.Fatalf("delivery rejected: accepted %d, err %v", accepted, err)
					}
					return
				}
				if !errors.Is(err, cfg.wantErr) {
					t.Fatalf("err = %v, want %v", err, cfg.wantErr)
				}
				if accepted != 0 {
					t.Fatalf("accepted %d, want 0", accepted)
				}
				if pending := q.PendingReceipts(); pending != 1 {
					t.Fatalf("pending receipts = %d, want the task requeued", pending)
				}
			})
		}
	}
}
