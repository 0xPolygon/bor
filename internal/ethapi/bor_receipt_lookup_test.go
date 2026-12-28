package ethapi

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

type receiptLookupBackend struct {
	*testBackend
	index     ethdb.Database
	onReceipt func()
}

func (b *receiptLookupBackend) ChainDb() ethdb.Database { return b.index }

func (b *receiptLookupBackend) GetReceipts(context.Context, common.Hash) (types.Receipts, error) {
	return types.Receipts{}, nil
}

func (b *receiptLookupBackend) GetBorBlockReceipt(_ context.Context, hash common.Hash) (*types.Receipt, error) {
	if b.onReceipt != nil {
		b.onReceipt()
	}
	return &types.Receipt{TxHash: types.GetDerivedBorTxHash(types.BorReceiptKey(1, hash))}, nil
}

func TestBorReceiptBlockSelection(t *testing.T) {
	genesis := &core.Genesis{Config: params.TestChainConfig, Alloc: types.GenesisAlloc{}}
	backend := newTestBackend(t, 1, genesis, ethash.NewFaker(), func(int, *core.BlockGen) {})
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	b := &receiptLookupBackend{testBackend: backend, index: db}
	block := backend.chain.GetBlockByNumber(1)
	hash := block.Hash()
	api := NewBlockChainAPI(b)
	selector := rpc.BlockNumberOrHashWithHash(hash, false)
	result, err := api.GetBlockReceipts(t.Context(), selector)
	require.NoError(t, err)
	require.Empty(t, result)

	// The receipt index can already point at a new canonical block after selection.
	rawdb.WriteBody(db, hash, 1, block.Body())
	rawdb.WriteBorTxLookupEntry(db, hash, 1)
	rawdb.WriteCanonicalHash(db, common.Hash{1}, 1)
	result, err = api.GetBlockReceipts(t.Context(), selector)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Equal(t, hash, result[0]["blockHash"])
	require.Equal(t, types.GetDerivedBorTxHash(types.BorReceiptKey(1, hash)), result[0]["transactionHash"])

	rawdb.WriteCanonicalHash(db, hash, 1)
	// Reorganize after the Bor API checks canonicality but before it reads the transaction.
	b.onReceipt = func() { rawdb.WriteCanonicalHash(db, common.Hash{1}, 1) }
	byHash, err := NewBorAPI(b).GetBlockReceiptsByBlockHash(t.Context(), hash)
	require.NoError(t, err)
	require.Equal(t, common.Hash{1}, rawdb.ReadCanonicalHash(db, 1))
	require.Equal(t, result, byHash)
}
