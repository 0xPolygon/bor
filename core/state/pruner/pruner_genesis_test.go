package pruner

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/triedb"
)

// The genesis body is gone once the chain history is pruned, and the genesis
// state is found from its header.
func TestExtractGenesisHistoryPruned(t *testing.T) {
	t.Parallel()

	db, err := rawdb.Open(memorydb.New(), rawdb.OpenOptions{Ancient: t.TempDir(), Ephemeral: true})
	require.NoError(t, err)
	defer db.Close()

	gspec := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc:  types.GenesisAlloc{common.Address{1}: {Balance: big.NewInt(1), Storage: map[common.Hash]common.Hash{{1}: {1}}}},
	}
	genesis := gspec.MustCommit(db, triedb.NewDatabase(db, triedb.HashDefaults))

	empty := types.EncodeBlockReceiptLists([]types.Receipts{nil})
	_, err = rawdb.WriteAncientBlocks(db, []*types.Block{genesis}, empty, empty, genesis.Difficulty())
	require.NoError(t, err)
	rawdb.DeleteBody(db, genesis.Hash(), 0)
	_, err = db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, 1)
	require.NoError(t, err)
	require.Nil(t, rawdb.ReadBlock(db, genesis.Hash(), 0))

	bloom, err := newStateBloomWithSize(256)
	require.NoError(t, err)
	require.NoError(t, extractGenesis(db, bloom))
	require.True(t, bloom.Contain(genesis.Root().Bytes()))

	stored, err := core.ReadGenesis(db)
	require.NoError(t, err)
	require.Equal(t, genesis.Hash(), stored.ToBlock().Hash())
}
