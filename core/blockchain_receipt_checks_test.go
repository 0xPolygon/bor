package core

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
)

// TestInsertReceiptChainChecksReceiptsAgainstHeader imports receipt lists
// that match the header's receipt root but disagree with its bloom or gas.
func TestInsertReceiptChainChecksReceiptsAgainstHeader(t *testing.T) {
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	sender := crypto.PubkeyToAddress(key.PublicKey)
	cfg := *params.AllEthashProtocolChanges
	borCfg := *params.TestChainConfig.Bor
	borCfg.Sprint = map[string]uint64{"0": 16}
	borCfg.MadhugiriBlock = big.NewInt(0)
	cfg.Bor = &borCfg
	gspec := &Genesis{
		Config:  &cfg,
		Alloc:   types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	engine := ethash.NewFaker()
	_, blocks, receipts := GenerateChainWithGenesis(gspec, engine, 1, func(_ int, gen *BlockGen) {
		for i := 0; i < 2; i++ {
			tx, _ := types.SignTx(types.NewTransaction(gen.TxNonce(sender), common.Address{0xaa}, big.NewInt(1), params.TxGas, gen.BaseFee(), nil),
				types.LatestSigner(gspec.Config), key)
			gen.AddTx(tx)
		}
	})

	tests := []struct {
		name    string
		mutate  func(types.Receipts, *types.Header)
		wantErr bool
	}{
		{name: "unchanged", mutate: func(types.Receipts, *types.Header) {}},
		{
			name:    "bloom",
			mutate:  func(_ types.Receipts, h *types.Header) { h.Bloom = types.BytesToBloom(common.FromHex("0xff")) },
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
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs := make(types.Receipts, len(receipts[0]))
			for i, r := range receipts[0] {
				cpy := *r
				rs[i] = &cpy
			}
			h := types.CopyHeader(blocks[0].Header())
			tt.mutate(rs, h)
			h.ReceiptHash = types.DeriveSha(rs, trie.NewStackTrie(nil))
			block := types.NewBlockWithHeader(h).WithBody(*blocks[0].Body())

			chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), gspec, engine, DefaultConfig())
			require.NoError(t, err)
			defer chain.Stop()
			_, err = chain.InsertHeaderChain([]*types.Header{h})
			require.NoError(t, err)

			_, err = chain.InsertReceiptChain(types.Blocks{block}, types.EncodeBlockReceiptLists([]types.Receipts{rs}), 0)
			if !tt.wantErr {
				require.NoError(t, err)
				require.True(t, chain.HasBlock(block.Hash(), block.NumberU64()))
				return
			}
			require.Error(t, err)
			require.False(t, chain.HasBlock(block.Hash(), block.NumberU64()))
		})
	}
}

func TestCheckReceiptsAgainstHeaderStateSyncReceipt(t *testing.T) {
	const sprint = 16
	borCfg := &params.BorConfig{
		Sprint:         map[string]uint64{"0": sprint},
		MadhugiriBlock: big.NewInt(10 * sprint),
	}
	userLog := &types.Log{Address: common.Address{0x01}}
	stateSyncLog := &types.Log{Address: common.Address{0x10, 0x01}}

	receipt := func(cumulative uint64, logs ...*types.Log) *types.Receipt {
		return &types.Receipt{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: cumulative, Logs: logs}
	}
	bloomOf := func(rs ...*types.Receipt) types.Bloom {
		for _, r := range rs {
			r.Bloom = types.CreateBloom(r)
		}
		return types.MergeBloom(rs)
	}

	tests := []struct {
		name     string
		number   uint64
		receipts types.Receipts
		bloom    types.Bloom
		wantErr  bool
	}{
		{
			name:     "pre-Madhugiri sprint end, state-sync receipt outside the bloom",
			number:   sprint,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(0, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog)),
		},
		{
			name:     "pre-Madhugiri sprint end, state-sync receipt with previous cumulative gas",
			number:   sprint,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog)),
		},
		{
			name:     "pre-Madhugiri non-sprint block, trailing receipt is checked",
			number:   sprint + 1,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog)),
			wantErr:  true,
		},
		{
			name:     "post-Madhugiri, state-sync receipt inside the bloom",
			number:   11 * sprint,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)),
		},
		{
			name:     "post-Madhugiri, state-sync logs missing from the bloom",
			number:   11 * sprint,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog)),
			wantErr:  true,
		},
		{
			name:     "empty list",
			number:   sprint + 1,
			receipts: types.Receipts{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := &types.Header{Number: new(big.Int).SetUint64(tt.number), GasUsed: params.TxGas, Bloom: tt.bloom}
			encoded := types.EncodeBlockReceiptLists([]types.Receipts{tt.receipts})[0]

			err := checkReceiptsAgainstHeader(header, encoded, borCfg)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}

	header := &types.Header{Number: big.NewInt(sprint + 1)}
	require.NoError(t, checkReceiptsAgainstHeader(header, nil, borCfg))
	require.Error(t, checkReceiptsAgainstHeader(header, rlp.RawValue{0xc1}, borCfg))
}
