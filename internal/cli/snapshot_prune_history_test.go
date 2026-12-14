package cli

import (
	"errors"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/mitchellh/cli"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
)

const (
	historyTestBlocks = 128
	historyTestFrozen = 100 // blocks 0..99 end up in the ancient store
	historyTestKeep   = 32
	historyTestTarget = historyTestBlocks - historyTestKeep
)

type historyFixture struct {
	db     ethdb.Database
	gspec  *core.Genesis
	blocks []*types.Block
}

// newHistoryFixture imports a chain with one transaction per block, indexes
// every transaction and freezes the blocks below historyTestFrozen.
func newHistoryFixture(t *testing.T) *historyFixture {
	t.Helper()

	gspec, blocks := newHistoryTestChain(t)

	db, err := rawdb.Open(memorydb.New(), rawdb.OpenOptions{Ancient: t.TempDir(), Ephemeral: true})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	fillHistoryFixture(t, db, gspec, blocks)

	return &historyFixture{db: db, gspec: gspec, blocks: blocks}
}

func newHistoryTestChain(t *testing.T) (*core.Genesis, []*types.Block) {
	t.Helper()

	key, _ := crypto.GenerateKey()
	addr := crypto.PubkeyToAddress(key.PublicKey)
	gspec := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc:  types.GenesisAlloc{addr: {Balance: big.NewInt(params.Ether)}},
	}
	signer := types.LatestSigner(gspec.Config)

	_, blocks, _ := core.GenerateChainWithGenesis(gspec, ethash.NewFaker(), historyTestBlocks, func(i int, b *core.BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(b.TxNonce(addr), common.Address{1}, big.NewInt(1), params.TxGas, b.BaseFee(), nil), signer, key)
		require.NoError(t, err)
		b.AddTx(tx)
	})

	return gspec, blocks
}

func fillHistoryFixture(t *testing.T, db ethdb.Database, gspec *core.Genesis, blocks []*types.Block) {
	t.Helper()

	chain := openHistoryChain(t, db, gspec, history.HistoryPolicy{Mode: history.KeepAll})
	_, err := chain.InsertChain(blocks, false)
	require.NoError(t, err)
	// Transactions are indexed in the background: wait, as the prune only
	// drops lookups below an indexed tail.
	require.Eventually(t, func() bool {
		tail := rawdb.ReadTxIndexTail(db)
		return tail != nil && *tail == 0
	}, 10*time.Second, 10*time.Millisecond)
	chain.SetFinalized(blocks[historyTestFrozen-2].Header())
	require.NoError(t, db.(interface{ Freeze() error }).Freeze())
	chain.Stop()

	frozen, err := db.Ancients()
	require.NoError(t, err)
	require.Equal(t, uint64(historyTestFrozen), frozen)
}

func openHistoryChain(t *testing.T, db ethdb.Database, gspec *core.Genesis, policy history.HistoryPolicy) *core.BlockChain {
	t.Helper()

	chain, err := newHistoryChain(db, gspec, policy)
	require.NoError(t, err)

	return chain
}

func newHistoryChain(db ethdb.Database, gspec *core.Genesis, policy history.HistoryPolicy) (*core.BlockChain, error) {
	cfg := core.DefaultConfig()
	cfg.TxLookupLimit = 0
	cfg.HistoryPolicy = policy

	return core.NewBlockChain(db, gspec, ethash.NewFaker(), cfg)
}

func (f *historyFixture) block(number uint64) *types.Block {
	return f.blocks[number-1]
}

func TestPruneChainHistory(t *testing.T) {
	t.Parallel()

	f := newHistoryFixture(t)
	below, at := f.block(historyTestTarget-1), f.block(historyTestTarget)
	rawdb.WriteBorTxLookupEntry(f.db, below.Hash(), below.NumberU64())
	rawdb.WriteBorTxLookupEntry(f.db, at.Hash(), at.NumberU64())

	point, err := pruneChainHistoryBelow(f.db, historyTestKeep)
	require.NoError(t, err)
	require.Equal(t, &history.PrunePoint{BlockNumber: historyTestTarget, BlockHash: f.block(historyTestTarget).Hash()}, point)

	tail, err := f.db.Tail(rawdb.ChainFreezerBlockDataGroup)
	require.NoError(t, err)
	require.Equal(t, uint64(historyTestTarget), tail)

	require.Nil(t, rawdb.ReadBorTxLookupEntry(f.db, types.GetDerivedBorTxHash(types.BorReceiptKey(below.NumberU64(), below.Hash()))))
	require.NotNil(t, rawdb.ReadBorTxLookupEntry(f.db, types.GetDerivedBorTxHash(types.BorReceiptKey(at.NumberU64(), at.Hash()))))
	require.Nil(t, rawdb.ReadTxLookupEntry(f.db, below.Transactions()[0].Hash()))
	require.NotNil(t, rawdb.ReadTxLookupEntry(f.db, at.Transactions()[0].Hash()))

	// Pruning again, to the same target or to one below the tail, reports the cutoff.
	for _, keep := range []uint64{historyTestKeep, historyTestKeep + 8} {
		again, err := pruneChainHistoryBelow(f.db, keep)
		require.NoError(t, err)
		require.Equal(t, point, again)
	}

	// The default policy picks the cutoff up from the database.
	chain := openHistoryChain(t, f.db, f.gspec, history.HistoryPolicy{Mode: history.KeepAll})
	number, hash := chain.HistoryPruningCutoff()
	require.Equal(t, point.BlockNumber, number)
	require.Equal(t, point.BlockHash, hash)
	require.Equal(t, uint64(historyTestBlocks), chain.CurrentBlock().Number.Uint64())
	require.NotNil(t, chain.GetHeaderByNumber(1))
	require.NotNil(t, chain.GetTd(below.Hash(), below.NumberU64()))
	require.Nil(t, chain.GetBlock(below.Hash(), below.NumberU64()))
	require.Nil(t, chain.GetReceiptsByHash(below.Hash()))
	require.NotNil(t, chain.GetBlock(at.Hash(), at.NumberU64()))
	require.Len(t, chain.GetReceiptsByHash(at.Hash()), 1)
	chain.Stop()

	// So does the cutoff the command prints.
	chain = openHistoryChain(t, f.db, f.gspec, history.HistoryPolicy{Mode: history.KeepCustom, Target: point})
	number, _ = chain.HistoryPruningCutoff()
	require.Equal(t, point.BlockNumber, number)
	chain.Stop()
}

// A prune interrupted after the truncation is finished by running it again.
func TestPruneChainHistoryResumesInterruptedPrune(t *testing.T) {
	t.Parallel()

	f := newHistoryFixture(t)
	below := f.block(historyTestTarget - 1)
	rawdb.WriteBorTxLookupEntry(f.db, below.Hash(), below.NumberU64())
	_, err := f.db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, historyTestTarget)
	require.NoError(t, err)

	point, err := pruneChainHistoryBelow(f.db, historyTestKeep)
	require.NoError(t, err)
	require.Equal(t, &history.PrunePoint{BlockNumber: historyTestTarget, BlockHash: f.block(historyTestTarget).Hash()}, point)
	require.Nil(t, rawdb.ReadBorTxLookupEntry(f.db, types.GetDerivedBorTxHash(types.BorReceiptKey(below.NumberU64(), below.Hash()))))
	require.Nil(t, rawdb.ReadTxLookupEntry(f.db, below.Transactions()[0].Hash()))
}

type failingTruncateDB struct {
	ethdb.Database
}

func (failingTruncateDB) TruncateTail(string, uint64) (uint64, error) {
	return 0, errors.New("truncate failed")
}

// The lookups outlive a failed truncation, as the bor ones can't be rebuilt.
func TestPruneChainHistoryKeepsLookupsWhenTruncationFails(t *testing.T) {
	t.Parallel()

	f := newHistoryFixture(t)
	below := f.block(historyTestTarget - 1)
	rawdb.WriteBorTxLookupEntry(f.db, below.Hash(), below.NumberU64())

	_, err := pruneChainHistoryBelow(failingTruncateDB{f.db}, historyTestKeep)
	require.ErrorContains(t, err, "truncate failed")
	require.NotNil(t, rawdb.ReadBorTxLookupEntry(f.db, types.GetDerivedBorTxHash(types.BorReceiptKey(below.NumberU64(), below.Hash()))))
	require.NotNil(t, rawdb.ReadTxLookupEntry(f.db, below.Transactions()[0].Hash()))
}

type failingSyncDB struct {
	ethdb.Database
}

func (failingSyncDB) SyncAncient() error {
	return errors.New("sync failed")
}

// The lookups stay until the new tail is on disk, on a first run and on a rerun.
func TestPruneChainHistoryKeepsLookupsWhenSyncFails(t *testing.T) {
	t.Parallel()

	for _, rerun := range []bool{false, true} {
		f := newHistoryFixture(t)
		below := f.block(historyTestTarget - 1)
		rawdb.WriteBorTxLookupEntry(f.db, below.Hash(), below.NumberU64())

		if rerun {
			_, err := f.db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, historyTestTarget)
			require.NoError(t, err)
		}

		_, err := pruneChainHistoryBelow(failingSyncDB{f.db}, historyTestKeep)
		require.ErrorContains(t, err, "sync failed", "rerun %v", rerun)
		require.NotNil(t, rawdb.ReadBorTxLookupEntry(f.db, types.GetDerivedBorTxHash(types.BorReceiptKey(below.NumberU64(), below.Hash()))), "rerun %v", rerun)
		require.NotNil(t, rawdb.ReadTxLookupEntry(f.db, below.Transactions()[0].Hash()), "rerun %v", rerun)
	}
}

// A finalized block below the cutoff keeps its header, which restores it.
func TestPruneChainHistoryFinalizedBelowCutoff(t *testing.T) {
	t.Parallel()

	f := newHistoryFixture(t)
	finalized := f.block(historyTestTarget / 2)
	rawdb.WriteFinalizedBlockHash(f.db, finalized.Hash())

	_, err := pruneChainHistoryBelow(f.db, historyTestKeep)
	require.NoError(t, err)

	chain := openHistoryChain(t, f.db, f.gspec, history.HistoryPolicy{Mode: history.KeepAll})
	defer chain.Stop()
	require.NotNil(t, chain.CurrentFinalBlock())
	require.Equal(t, finalized.Hash(), chain.CurrentFinalBlock().Hash())
}

func TestPruneChainHistoryCustomCutoffMismatch(t *testing.T) {
	t.Parallel()

	f := newHistoryFixture(t)

	_, err := pruneChainHistoryBelow(f.db, historyTestKeep)
	require.NoError(t, err)

	for _, number := range []uint64{historyTestTarget - 1, historyTestTarget + 1} {
		target := &history.PrunePoint{BlockNumber: number, BlockHash: f.block(number).Hash()}
		_, err := newHistoryChain(f.db, f.gspec, history.HistoryPolicy{Mode: history.KeepCustom, Target: target})
		require.Error(t, err, "cutoff %d", number)
	}
}

func TestPruneChainHistoryRefuses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		keep  uint64
		setup func(ethdb.Database)
		want  error
		msg   string
	}{
		{name: "head not past keep", keep: historyTestBlocks, msg: "not past"},
		{name: "target not frozen", keep: historyTestBlocks - historyTestFrozen, want: errTargetNotFrozen},
		{name: "no head block", keep: historyTestKeep, setup: func(db ethdb.Database) { rawdb.WriteHeadBlockHash(db, common.Hash{}) }, want: errNoHeadBlock},
		{name: "unknown head block", keep: historyTestKeep, setup: func(db ethdb.Database) { rawdb.WriteHeadBlockHash(db, common.Hash{1}) }, want: errNoHeadBlock},
		{name: "offset pruned", keep: historyTestKeep, setup: func(db ethdb.Database) { rawdb.WriteOffsetOfCurrentAncientFreezer(db, 1) }, want: errOffsetPrunedDB},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newHistoryFixture(t)
			if tt.setup != nil {
				tt.setup(f.db)
			}

			_, err := pruneChainHistoryBelow(f.db, tt.keep)
			if tt.want != nil {
				require.ErrorIs(t, err, tt.want)
			} else {
				require.ErrorContains(t, err, tt.msg)
			}

			tail, err := f.db.Tail(rawdb.ChainFreezerBlockDataGroup)
			require.NoError(t, err)
			require.Zero(t, tail)
		})
	}
}

func TestPruneChainHistoryKeepBound(t *testing.T) {
	t.Parallel()

	f := newHistoryFixture(t)

	_, err := pruneChainHistory(f.db, params.FullImmutabilityThreshold-1)
	require.ErrorIs(t, err, errKeepTooSmall)

	_, err = pruneChainHistory(f.db, params.FullImmutabilityThreshold)
	require.ErrorContains(t, err, "not past")
}

func TestPruneChainHistoryLastFrozenTarget(t *testing.T) {
	t.Parallel()

	f := newHistoryFixture(t)

	point, err := pruneChainHistoryBelow(f.db, historyTestBlocks-historyTestFrozen+1)
	require.NoError(t, err)
	require.Equal(t, uint64(historyTestFrozen-1), point.BlockNumber)
}

func TestPruneHistoryCommandRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "unknown flag", args: []string{"--bogus"}, want: "bogus"},
		{name: "no datadir", args: []string{"--keep", "90000"}, want: "datadir is required"},
		{name: "keep below bound", args: []string{"--datadir", "", "--keep", "89999"}, want: errKeepTooSmall.Error()},
		{name: "empty datadir", args: []string{"--datadir", "", "--keep", "90000"}, want: errNoHeadBlock.Error()},
		{name: "unopenable ancient dir", args: []string{"--datadir", "", "--datadir.ancient", "/dev/null/ancient", "--keep", "90000"}, want: "lstat failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			args := tt.args
			if len(args) > 1 && args[0] == "--datadir" {
				args = append([]string{"--datadir", t.TempDir()}, args[2:]...)
			}

			ui := cli.NewMockUi()
			cmd := &PruneHistoryCommand{Meta: &Meta{UI: ui}}
			require.Equal(t, 1, cmd.Run(args))
			require.Contains(t, ui.ErrorWriter.String(), tt.want)
		})
	}
}

func TestPruneHistoryCommandText(t *testing.T) {
	t.Parallel()

	cmd := &PruneHistoryCommand{Meta: &Meta{UI: cli.NewMockUi()}}
	require.Equal(t, "Prune old block bodies and receipts", cmd.Synopsis())
	require.Contains(t, cmd.Help(), "--keep <blocks>")
	require.Contains(t, cmd.MarkDown(), "prune-history")
}

func TestPruneBlockRefusesHistoryPrunedDatabase(t *testing.T) {
	t.Parallel()

	stack, err := node.New(&node.Config{DataDir: t.TempDir()})
	require.NoError(t, err)
	defer stack.Close()

	path := stack.ResolvePath(chaindataPath)
	open := func() ethdb.Database {
		kv, err := pebble.New(path, 16, 16, "", false)
		require.NoError(t, err)
		db, err := rawdb.Open(kv, rawdb.OpenOptions{Ancient: filepath.Join(path, "ancient")})
		require.NoError(t, err)
		return db
	}

	db := open()
	gspec, blocks := newHistoryTestChain(t)
	fillHistoryFixture(t, db, gspec, blocks)
	require.NoError(t, db.Close())

	cmd := &PruneBlockCommand{Meta: &Meta{UI: cli.NewMockUi()}}
	require.NoError(t, cmd.validateAgainstSnapshot(stack, 0))

	db = open()
	_, err = pruneChainHistoryBelow(db, historyTestKeep)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	require.ErrorIs(t, cmd.validateAgainstSnapshot(stack, 0), errHistoryPrunedDB)
}
