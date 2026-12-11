package core

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/triedb"
)

const (
	historyBlocks = 160
	historyFrozen = 100 // blocks 0..99 are moved to the ancient store
	historyCutoff = 64
)

type historyChain struct {
	db     ethdb.Database
	gspec  *Genesis
	blocks []*types.Block
}

func newHistoryGenesis() (*Genesis, func(int, *BlockGen)) {
	key, _ := crypto.GenerateKey()
	addr := crypto.PubkeyToAddress(key.PublicKey)
	gspec := &Genesis{
		Config: params.TestChainConfig,
		Alloc:  types.GenesisAlloc{addr: {Balance: big.NewInt(params.Ether)}},
	}
	signer := types.LatestSigner(gspec.Config)
	gen := func(i int, b *BlockGen) {
		tx, _ := types.SignTx(types.NewTransaction(b.TxNonce(addr), common.Address{1}, big.NewInt(1), params.TxGas, b.BaseFee(), nil), signer, key)
		b.AddTx(tx)
	}
	return gspec, gen
}

func newHistoryDB(t *testing.T) ethdb.Database {
	t.Helper()

	db, err := rawdb.Open(memorydb.New(), rawdb.OpenOptions{Ancient: t.TempDir(), Ephemeral: true})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	return db
}

// newFrozenHistoryChain imports a fully executed chain and freezes the blocks
// below historyFrozen, as on a node that finished syncing.
func newFrozenHistoryChain(t *testing.T) *historyChain {
	t.Helper()

	gspec, gen := newHistoryGenesis()
	_, blocks, _ := GenerateChainWithGenesis(gspec, ethash.NewFaker(), historyBlocks, gen)

	db := newHistoryDB(t)
	chain, err := newHistoryBlockChain(db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	require.NoError(t, err)
	_, err = chain.InsertChain(blocks, false)
	require.NoError(t, err)
	chain.SetFinalized(blocks[historyFrozen-2].Header())
	require.NoError(t, db.(interface{ Freeze() error }).Freeze())
	chain.Stop()

	return &historyChain{db: db, gspec: gspec, blocks: blocks}
}

func newHistoryBlockChain(db ethdb.Database, gspec *Genesis, policy history.HistoryPolicy) (*BlockChain, error) {
	cfg := DefaultConfig()
	cfg.HistoryPolicy = policy
	return NewBlockChain(db, gspec, ethash.NewFaker(), cfg)
}

func (c *historyChain) point(number uint64) *history.PrunePoint {
	return &history.PrunePoint{BlockNumber: number, BlockHash: c.blocks[number-1].Hash()}
}

func (c *historyChain) prune(t *testing.T, number uint64) {
	t.Helper()

	_, err := c.db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, number)
	require.NoError(t, err)
}

func custom(point *history.PrunePoint) history.HistoryPolicy {
	return history.HistoryPolicy{Mode: history.KeepCustom, Target: point}
}

func TestHistoryPruningKeepAll(t *testing.T) {
	t.Parallel()

	c := newFrozenHistoryChain(t)

	chain, err := newHistoryBlockChain(c.db, c.gspec, history.HistoryPolicy{Mode: history.KeepAll})
	require.NoError(t, err)
	require.Nil(t, chain.historyPrunePoint.Load())
	chain.Stop()

	c.prune(t, historyCutoff)

	chain, err = newHistoryBlockChain(c.db, c.gspec, history.HistoryPolicy{Mode: history.KeepAll})
	require.NoError(t, err)
	require.Equal(t, c.point(historyCutoff), chain.historyPrunePoint.Load())
	chain.Stop()
}

func TestHistoryPruningCustom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		pruned uint64 // 0: not pruned
		target uint64
		hash   common.Hash // overrides the target's hash
		err    string
	}{
		{name: "at target", pruned: historyCutoff, target: historyCutoff},
		{name: "at target, other hash", pruned: historyCutoff, target: historyCutoff, hash: common.Hash{1}, err: "has hash"},
		{name: "pruned past target", pruned: historyCutoff, target: historyCutoff - 1, err: "pruned beyond"},
		{name: "pruned below target", pruned: historyCutoff, target: historyCutoff + 1, err: "history pruning required"},
		{name: "not pruned", target: historyCutoff, err: "history pruning required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newFrozenHistoryChain(t)
			if tt.pruned != 0 {
				c.prune(t, tt.pruned)
			}
			target := c.point(tt.target)
			if tt.hash != (common.Hash{}) {
				target.BlockHash = tt.hash
			}

			chain, err := newHistoryBlockChain(c.db, c.gspec, custom(target))
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, target, chain.historyPrunePoint.Load())
			chain.Stop()
		})
	}
}

// Bor's sync keeps all block data, so a cutoff only makes sense for a database
// pruned to it, never for a fresh one.
func TestHistoryPruningCustomFreshDatabase(t *testing.T) {
	t.Parallel()

	gspec, _ := newHistoryGenesis()
	target := &history.PrunePoint{BlockNumber: historyCutoff, BlockHash: common.Hash{2}}

	_, err := newHistoryBlockChain(newHistoryDB(t), gspec, custom(target))
	require.ErrorContains(t, err, "requires a synced database")
}

func TestHistoryPruningUnresolvedPolicy(t *testing.T) {
	t.Parallel()

	c := newFrozenHistoryChain(t)

	_, err := newHistoryBlockChain(c.db, c.gspec, history.HistoryPolicy{Mode: history.KeepPostMerge})
	require.ErrorContains(t, err, "not available for network")

	_, err = newHistoryBlockChain(c.db, c.gspec, history.HistoryPolicy{Mode: history.KeepCustom})
	require.ErrorContains(t, err, "requires a prune point")
}

// newSnapSyncHistoryDB lays out a database the way snap sync leaves it while
// inserting the headers below the cutoff: genesis state, headers in the ancient
// store with empty bodies and receipts, the head header and head snap block at
// the last one, the head block still at genesis.
func newSnapSyncHistoryDB(t *testing.T, headerOnly, withBodies int) (ethdb.Database, *Genesis, []*types.Block) {
	t.Helper()

	gspec, gen := newHistoryGenesis()
	_, blocks, receipts := GenerateChainWithGenesis(gspec, ethash.NewFaker(), headerOnly+withBodies, gen)

	db := newHistoryDB(t)
	genesis := gspec.MustCommit(db, triedb.NewDatabase(db, triedb.HashDefaults))

	empty := types.EncodeBlockReceiptLists([]types.Receipts{nil})
	_, err := rawdb.WriteAncientBlocks(db, []*types.Block{genesis}, empty, empty, genesis.Difficulty())
	require.NoError(t, err)

	var headers []*types.Header
	for _, block := range blocks[:headerOnly] {
		headers = append(headers, block.Header())
	}
	_, err = rawdb.WriteAncientHeaderChain(db, headers)
	require.NoError(t, err)

	if withBodies > 0 {
		withReceipts := receipts[headerOnly:]
		borReceipts := make([]types.Receipts, len(withReceipts))
		_, err = rawdb.WriteAncientBlocks(db, blocks[headerOnly:], types.EncodeBlockReceiptLists(withReceipts), types.EncodeBlockReceiptLists(borReceipts), big.NewInt(0))
		require.NoError(t, err)
	}
	for _, block := range blocks {
		rawdb.WriteHeaderNumber(db, block.Hash(), block.NumberU64())
	}
	last := blocks[len(blocks)-1].Hash()
	rawdb.WriteHeadHeaderHash(db, last)
	rawdb.WriteHeadFastBlockHash(db, last)

	return db, gspec, blocks
}

func TestHistoryPruningSnapSyncRepairsTail(t *testing.T) {
	t.Parallel()

	db, gspec, blocks := newSnapSyncHistoryDB(t, historyCutoff-1, 0)
	frozen, err := db.Ancients()
	require.NoError(t, err)

	target := &history.PrunePoint{BlockNumber: historyCutoff, BlockHash: common.Hash{3}}
	chain, err := newHistoryBlockChain(db, gspec, custom(target))
	require.NoError(t, err)
	require.Equal(t, target, chain.historyPrunePoint.Load())
	require.Equal(t, blocks[historyCutoff-2].Hash(), chain.CurrentSnapBlock().Hash())
	chain.Stop()

	tail, err := db.Tail(rawdb.ChainFreezerBlockDataGroup)
	require.NoError(t, err)
	require.Equal(t, frozen, tail)

	chain, err = newHistoryBlockChain(db, gspec, custom(target))
	require.NoError(t, err)
	require.Equal(t, target, chain.historyPrunePoint.Load())
	chain.Stop()
}

// Header-only data reaching the cutoff means the cutoff block lacks its body,
// so the tail can't be moved past it.
func TestHistoryPruningSnapSyncHeadersPastCutoff(t *testing.T) {
	t.Parallel()

	db, gspec, _ := newSnapSyncHistoryDB(t, historyCutoff, 0)

	target := &history.PrunePoint{BlockNumber: historyCutoff, BlockHash: common.Hash{3}}
	_, err := newHistoryBlockChain(db, gspec, custom(target))
	require.ErrorContains(t, err, "history pruning required")

	tail, err := db.Tail(rawdb.ChainFreezerBlockDataGroup)
	require.NoError(t, err)
	require.Zero(t, tail)
}

func TestHistoryPruningSnapSyncWithBodies(t *testing.T) {
	t.Parallel()

	db, gspec, blocks := newSnapSyncHistoryDB(t, historyCutoff-8, 8)

	target := &history.PrunePoint{BlockNumber: historyCutoff, BlockHash: blocks[historyCutoff-1].Hash()}
	_, err := newHistoryBlockChain(db, gspec, custom(target))
	require.ErrorContains(t, err, "history pruning required")

	tail, err := db.Tail(rawdb.ChainFreezerBlockDataGroup)
	require.NoError(t, err)
	require.Zero(t, tail)
}

// Bodies between the tail and the ancient head mean the store isn't header-only
// there, so the tail isn't moved over them.
func TestHistoryPruningSnapSyncBodiesBelowCutoff(t *testing.T) {
	t.Parallel()

	db, gspec, _ := newSnapSyncHistoryDB(t, historyCutoff-8, 4)

	target := &history.PrunePoint{BlockNumber: historyCutoff, BlockHash: common.Hash{3}}
	_, err := newHistoryBlockChain(db, gspec, custom(target))
	require.ErrorContains(t, err, "history pruning required")

	tail, err := db.Tail(rawdb.ChainFreezerBlockDataGroup)
	require.NoError(t, err)
	require.Zero(t, tail)
}

// The head snap block is a header without a body below the cutoff, and is
// only accepted as such there.
func TestHistoryPruningSnapHeadBelowCutoff(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		head uint64
		want uint64
	}{
		{head: historyCutoff - 2, want: historyCutoff - 2},
		{head: historyCutoff - 1, want: historyCutoff - 1},
	} {
		db, gspec, _ := newSnapSyncHistoryDB(t, int(tt.head), 0)

		target := &history.PrunePoint{BlockNumber: historyCutoff, BlockHash: common.Hash{3}}
		chain, err := newHistoryBlockChain(db, gspec, custom(target))
		require.NoError(t, err)
		require.Equal(t, tt.want, chain.CurrentSnapBlock().Number.Uint64(), "head %d", tt.head)
		chain.Stop()
	}
}

// Stop writes the states of HEAD, HEAD-1 and HEAD-127 by header, so a node
// whose bodies are pruned shuts down cleanly and keeps them.
func TestStopCommitsRecentStates(t *testing.T) {
	t.Parallel()

	const more = 130

	gspec, gen := newHistoryGenesis()
	_, blocks, _ := GenerateChainWithGenesis(gspec, ethash.NewFaker(), historyBlocks+more, gen)

	db := newHistoryDB(t)
	chain, err := newHistoryBlockChain(db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	require.NoError(t, err)
	_, err = chain.InsertChain(blocks[:historyBlocks], false)
	require.NoError(t, err)
	chain.SetFinalized(blocks[historyFrozen-2].Header())
	require.NoError(t, db.(interface{ Freeze() error }).Freeze())
	chain.Stop()

	_, err = db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, historyCutoff)
	require.NoError(t, err)

	chain, err = newHistoryBlockChain(db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	require.NoError(t, err)
	_, err = chain.InsertChain(blocks[historyBlocks:], false)
	require.NoError(t, err)

	head := len(blocks)
	recent := []*types.Block{blocks[head-1], blocks[head-2], blocks[head-state.TriesInMemory]}
	for _, block := range recent {
		require.False(t, rawdb.HasLegacyTrieNode(db, block.Root()), "state of block %d before stop", block.NumberU64())
	}
	chain.Stop()
	for _, block := range recent {
		require.True(t, rawdb.HasLegacyTrieNode(db, block.Root()), "state of block %d", block.NumberU64())
	}
}

func TestStopSkipsMissingRecentHeader(t *testing.T) {
	t.Parallel()

	gspec, gen := newHistoryGenesis()
	_, blocks, _ := GenerateChainWithGenesis(gspec, ethash.NewFaker(), 8, gen)

	db := newHistoryDB(t)
	chain, err := newHistoryBlockChain(db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	require.NoError(t, err)
	_, err = chain.InsertChain(blocks, false)
	require.NoError(t, err)

	head := len(blocks)
	rawdb.DeleteCanonicalHash(db, uint64(head-1))

	require.NotPanics(t, chain.Stop)
	require.True(t, rawdb.HasLegacyTrieNode(db, blocks[head-1].Root()))
}

func TestReadGenesisHistoryPruned(t *testing.T) {
	t.Parallel()

	chain := newFrozenHistoryChain(t)
	chain.prune(t, historyCutoff)
	genesis := chain.gspec.ToBlock()
	require.Nil(t, rawdb.ReadBlock(chain.db, genesis.Hash(), 0))

	stored, err := ReadGenesis(chain.db)
	require.NoError(t, err)
	require.Equal(t, genesis.Hash(), stored.ToBlock().Hash())
}
