package eth

import (
	"math/big"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

func TestHeavyResponseWorkerLimit(t *testing.T) {
	original := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(original)
	for _, cpus := range []int{1, 2, 4, 5, 16} {
		runtime.GOMAXPROCS(cpus)
		require.Equal(t, min(cpus, 4), heavyResponseWorkerLimit())
	}
}

func TestServiceGetBlockBodiesQueryEmptyBodyEncoding(t *testing.T) {
	for _, withdrawals := range []bool{false, true} {
		for _, stored := range []bool{false, true} {
			name := map[bool]string{false: "pre-withdrawals", true: "withdrawals"}[withdrawals] + "/" + map[bool]string{false: "fallback", true: "stored"}[stored]
			t.Run(name, func(t *testing.T) {
				backend := newTestBackendWithGenerator(0, withdrawals, false, nil)
				defer backend.close()
				block := backend.chain.Genesis()
				require.Equal(t, withdrawals, block.Header().WithdrawalsHash != nil)
				canonical := []byte{0xc2, 0xc0, 0xc0}
				if withdrawals {
					canonical = []byte{0xc3, 0xc0, 0xc0, 0xc0}
				}
				if stored {
					rawdb.WriteBodyRLP(backend.db, block.Hash(), 0, canonical)
					require.NotEmpty(t, backend.chain.GetBodyRLP(block.Hash()))
				} else {
					rawdb.DeleteBody(backend.db, block.Hash(), 0)
					require.Empty(t, backend.chain.GetBodyRLP(block.Hash()))
				}
				bodies := ServiceGetBlockBodiesQuery(backend.chain, GetBlockBodiesRequest{block.Hash()})
				require.Len(t, bodies, 1)
				require.Equal(t, canonical, []byte(bodies[0]))
				var body BlockBody
				require.NoError(t, rlp.DecodeBytes(bodies[0], &body))
				require.Equal(t, withdrawals, body.Withdrawals != nil)
				var fields []rlp.RawValue
				require.NoError(t, rlp.DecodeBytes(bodies[0], &fields))
				if withdrawals {
					require.Len(t, fields, 3)
				} else {
					require.Len(t, fields, 2)
				}
			})
		}
	}
}

func TestServiceGetBlockBodiesQueryMissingNonEmptyBody(t *testing.T) {
	backend := newTestBackend(0)
	defer backend.close()
	for _, field := range []string{"transactions", "uncles", "withdrawals"} {
		t.Run(field, func(t *testing.T) {
			header := &types.Header{Number: big.NewInt(1), TxHash: types.EmptyTxsHash, UncleHash: types.EmptyUncleHash}
			switch field {
			case "transactions":
				header.TxHash = common.Hash{1}
			case "uncles":
				header.UncleHash = common.Hash{1}
			case "withdrawals":
				hash := common.Hash{1}
				header.WithdrawalsHash = &hash
			}
			rawdb.WriteHeader(backend.db, header)
			require.Empty(t, ServiceGetBlockBodiesQuery(backend.chain, GetBlockBodiesRequest{header.Hash(), common.Hash{99}}))
		})
	}
}

func TestServiceGetReceiptsQueryEmptyBody(t *testing.T) {
	config := *params.TestChainConfig
	borConfig := *config.Bor
	borConfig.MadhugiriBlock = big.NewInt(2)
	config.Bor = &borConfig
	db := rawdb.NewMemoryDatabase()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	chain, err := core.NewBlockChain(db, &core.Genesis{Config: &config}, ethash.NewFaker(), nil)
	require.NoError(t, err)
	t.Cleanup(chain.Stop)

	genesis := chain.Genesis()
	rawdb.DeleteBody(db, genesis.Hash(), 0)
	emptyHeader := &types.Header{
		TxHash: types.EmptyTxsHash, UncleHash: types.EmptyUncleHash, ReceiptHash: types.EmptyReceiptsHash,
	}
	empty := GetReceiptsRequest{genesis.Hash()}
	for _, n := range []uint64{1, 2, 3} {
		header := types.CopyHeader(emptyHeader)
		header.Number = new(big.Int).SetUint64(n)
		rawdb.WriteHeader(db, header)
		empty = append(empty, header.Hash())
	}
	// Exercise both absent receipts and an explicitly stored empty list.
	rawdb.WriteReceipts(db, empty[2], 2, nil)
	require.Equal(t, rlp.RawValue(rlp.EmptyList), chain.GetReceiptsRLP(empty[2]))
	for _, hash := range empty {
		require.Empty(t, chain.GetBodyRLP(hash))
	}

	missingBody := types.CopyHeader(emptyHeader)
	missingBody.Number = big.NewInt(4)
	missingBody.TxHash = common.Hash{1}
	rawdb.WriteHeader(db, missingBody)
	missingReceipts := types.CopyHeader(emptyHeader)
	missingReceipts.Number = big.NewInt(5)
	missingReceipts.ReceiptHash = common.Hash{2}
	rawdb.WriteHeader(db, missingReceipts)

	t.Run("eth69", func(t *testing.T) {
		query := append(append(GetReceiptsRequest(nil), empty...),
			missingBody.Hash(), missingReceipts.Hash(), common.Hash{3})
		responses := ServiceGetReceiptsQuery69(chain, query)
		require.Len(t, responses, len(empty)-1, "a pre-Madhugiri header cannot prove the state-sync receipt is absent")
		for _, response := range responses {
			require.Equal(t, rlp.RawValue(rlp.EmptyList), response)
		}
		beforeFork := empty[1]
		rawdb.WriteReceipts(db, beforeFork, 1, nil)
		require.Equal(t, []rlp.RawValue{rlp.EmptyList}, ServiceGetReceiptsQuery69(chain, GetReceiptsRequest{beforeFork}))

		rawdb.DeleteReceipts(db, beforeFork, 1)
		rawdb.WriteBorReceipt(db, beforeFork, 1, &types.ReceiptForStorage{
			Status: types.ReceiptStatusSuccessful,
			Logs:   []*types.Log{{Address: common.Address{1}}},
		})
		responses = ServiceGetReceiptsQuery69(chain, GetReceiptsRequest{beforeFork})
		require.Len(t, responses, 1)
		var list ReceiptList69
		require.NoError(t, rlp.DecodeBytes(responses[0], &list))
		require.Len(t, list.items, 1)
	})
	t.Run("eth68", func(t *testing.T) {
		// Explicitly stored empty receipts also go through body conversion in eth/68.
		require.Equal(t, []rlp.RawValue{rlp.EmptyList}, ServiceGetReceiptsQuery68(chain, GetReceiptsRequest{empty[2]}))
	})
}
