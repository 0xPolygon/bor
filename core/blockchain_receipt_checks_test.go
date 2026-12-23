package core

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

func TestCheckReceiptsAgainstHeader(t *testing.T) {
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
		gasUsed  uint64
		receipts types.Receipts
		bloom    types.Bloom
		wantErr  bool
	}{
		{
			name:     "matching",
			number:   sprint + 1,
			gasUsed:  2 * params.TxGas,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(2 * params.TxGas)},
			bloom:    bloomOf(receipt(params.TxGas, userLog)),
		},
		{
			name:     "bloom mismatch",
			number:   sprint + 1,
			gasUsed:  2 * params.TxGas,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(2 * params.TxGas)},
			wantErr:  true,
		},
		{
			name:     "decreasing cumulative gas",
			number:   sprint + 1,
			gasUsed:  2 * params.TxGas,
			receipts: types.Receipts{receipt(2 * params.TxGas), receipt(params.TxGas)},
			wantErr:  true,
		},
		{
			name:     "cumulative gas above header",
			number:   sprint + 1,
			gasUsed:  params.TxGas,
			receipts: types.Receipts{receipt(params.TxGas), receipt(2 * params.TxGas)},
			wantErr:  true,
		},
		{
			name:     "pre-Madhugiri sprint end, state-sync receipt outside the bloom",
			number:   sprint,
			gasUsed:  params.TxGas,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(0, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog)),
		},
		{
			name:     "pre-Madhugiri sprint end, state-sync receipt with previous cumulative gas",
			number:   sprint,
			gasUsed:  params.TxGas,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog)),
		},
		{
			name:     "pre-Madhugiri non-sprint block, trailing receipt is checked",
			number:   sprint + 1,
			gasUsed:  params.TxGas,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog)),
			wantErr:  true,
		},
		{
			name:     "post-Madhugiri, state-sync receipt inside the bloom",
			number:   11 * sprint,
			gasUsed:  params.TxGas,
			receipts: types.Receipts{receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)},
			bloom:    bloomOf(receipt(params.TxGas, userLog), receipt(params.TxGas, stateSyncLog)),
		},
		{
			name:     "post-Madhugiri, state-sync logs missing from the bloom",
			number:   11 * sprint,
			gasUsed:  params.TxGas,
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
			header := &types.Header{Number: new(big.Int).SetUint64(tt.number), GasUsed: tt.gasUsed, Bloom: tt.bloom}
			encoded := types.EncodeBlockReceiptLists([]types.Receipts{tt.receipts})[0]

			err := CheckReceiptsAgainstHeader(header, encoded, borCfg)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}

	header := &types.Header{Number: big.NewInt(sprint + 1)}
	require.NoError(t, CheckReceiptsAgainstHeader(header, nil, borCfg))
	require.NoError(t, CheckReceiptsAgainstHeader(header, nil, nil))
	require.Error(t, CheckReceiptsAgainstHeader(header, rlp.RawValue{0xc1}, borCfg))
}
