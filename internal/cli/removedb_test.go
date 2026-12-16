package cli

import (
	"io"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/mitchellh/cli"
	"github.com/stretchr/testify/require"
)

// removeDBTestBlocks is the number of blocks in the chain freezer of the test
// datadirs.
const removeDBTestBlocks = 16

// scriptedUI answers the prompts with the given answers, in order, and records
// the prompts it was asked. It fails with io.EOF once it runs out of answers.
type scriptedUI struct {
	*cli.MockUi

	answers []string
	prompts []string
}

func (u *scriptedUI) Ask(query string) (string, error) {
	u.prompts = append(u.prompts, query)
	if len(u.prompts) > len(u.answers) {
		return "", io.EOF
	}

	return u.answers[len(u.prompts)-1], nil
}

// TestRemoveDBRemovesFreezers checks that removedb removes the state history
// freezer with the state database and the chain freezer with the ancient
// database, whether the chain freezer lives in chaindata/ancient/chain or, on
// legacy and block pruned datadirs, in chaindata/ancient itself.
func TestRemoveDBRemovesFreezers(t *testing.T) {
	tests := []struct {
		name      string
		answers   []string // answers to the prompts, in order
		keepState bool     // the key-value store and the state history freezer are kept
		keepChain bool     // the chain freezer is kept
	}{
		{name: "remove all", answers: []string{"y", "y"}},
		{name: "keep state", answers: []string{"n", "y"}, keepState: true},
		{name: "keep chain", answers: []string{"y", "n"}, keepChain: true},
		{name: "keep all", answers: []string{"n", "n"}, keepState: true, keepChain: true},
		{name: "ask again on unclear answers", answers: []string{"", "maybe", "Y", "N"}, keepChain: true},
	}

	for _, layout := range []string{"current", "legacy"} {
		legacy := layout == "legacy"
		template := createRemoveDBDatadir(t, legacy)

		for _, tt := range tests {
			t.Run(layout+"/"+tt.name, func(t *testing.T) {
				datadir := t.TempDir()
				require.NoError(t, os.CopyFS(datadir, os.DirFS(template)))

				ui := &scriptedUI{MockUi: cli.NewMockUi(), answers: tt.answers}
				cmd := &RemoveDBCommand{Meta2: &Meta2{UI: ui}}

				require.Equal(t, 0, cmd.Run([]string{"--datadir", datadir}))
				require.Len(t, ui.prompts, len(tt.answers))
				require.Empty(t, ui.OutputWriter.String(), "removedb reported an error")

				chaindata, stateDir, chainDir := removeDBTestFolders(datadir, legacy)
				require.Equal(t, map[string]bool{
					"key-value store":       tt.keepState,
					"state history freezer": tt.keepState,
					"chain freezer":         tt.keepChain,
				}, map[string]bool{
					"key-value store":       hasFiles(t, chaindata),
					"state history freezer": hasFiles(t, stateDir),
					"chain freezer":         hasFiles(t, chainDir),
				}, "databases with files left on disk")

				if !tt.keepState && !tt.keepChain {
					require.Empty(t, filesUnder(t, chaindata), "files left after removing all databases")
					require.Zero(t, countAncients(t, datadir), "node reopens the removed chain freezer")
				}
			})
		}
	}
}

// TestRemoveDBMissingDatabases checks that removedb doesn't prompt for
// databases that don't exist.
func TestRemoveDBMissingDatabases(t *testing.T) {
	ui := &scriptedUI{MockUi: cli.NewMockUi()}
	cmd := &RemoveDBCommand{Meta2: &Meta2{UI: ui}}

	require.Equal(t, 0, cmd.Run([]string{"--datadir", t.TempDir()}))
	require.Empty(t, ui.prompts)
	require.Empty(t, ui.OutputWriter.String())
}

// createRemoveDBDatadir returns a datadir filled through the regular database
// open path, so it is laid out like a node's: the key-value store in chaindata,
// the chain freezer in chaindata/ancient/chain and the path scheme state
// history freezer in chaindata/ancient/state. With legacy set, the chain
// freezer is moved into chaindata/ancient itself, where legacy and block pruned
// datadirs keep it.
func createRemoveDBDatadir(t *testing.T, legacy bool) string {
	t.Helper()

	datadir := t.TempDir()

	stack, err := node.New(&node.Config{DataDir: datadir})
	require.NoError(t, err)

	db, err := stack.OpenDatabaseWithOptions(chaindataPath, node.DatabaseOptions{DisableFreeze: true})
	require.NoError(t, err)

	writeAncientTestBlocks(t, db)

	ancient, err := db.AncientDatadir()
	require.NoError(t, err)

	// Open the state history freezer like the path scheme trie database does.
	freezer, err := rawdb.NewStateFreezer(ancient, false, false)
	require.NoError(t, err)
	require.NoError(t, rawdb.WriteStateHistory(freezer, 1, []byte("meta"), []byte("aidx"), []byte("sidx"), []byte("adata"), []byte("sdata")))
	require.NoError(t, freezer.Close())

	require.NoError(t, db.Close())
	require.NoError(t, stack.Close())

	if legacy {
		moveFolder(t, filepath.Join(ancient, rawdb.ChainFreezerName), ancient)
	}

	chaindata, stateDir, chainDir := removeDBTestFolders(datadir, legacy)
	require.True(t, hasFiles(t, chaindata), "missing key-value store")
	require.True(t, hasFiles(t, stateDir), "missing state history freezer")
	require.True(t, hasFiles(t, chainDir), "missing chain freezer")
	require.Equal(t, uint64(removeDBTestBlocks), countAncients(t, datadir), "node doesn't open the test chain freezer")

	return datadir
}

// removeDBTestFolders returns the folders of the key-value store, the state
// history freezer and the chain freezer of a datadir made by
// createRemoveDBDatadir.
func removeDBTestFolders(datadir string, legacy bool) (string, string, string) {
	chaindata := (&node.Config{DataDir: datadir}).ResolvePath(chaindataPath)
	ancient := filepath.Join(chaindata, ancientPath)

	chainDir := filepath.Join(ancient, rawdb.ChainFreezerName)
	if legacy {
		chainDir = ancient
	}

	return chaindata, filepath.Join(ancient, rawdb.MerkleStateFreezerName), chainDir
}

// writeAncientTestBlocks writes removeDBTestBlocks blocks to the chain freezer
// of db.
func writeAncientTestBlocks(t *testing.T, db ethdb.Database) {
	t.Helper()

	var (
		blocks   = make([]*types.Block, removeDBTestBlocks)
		receipts = make([]rlp.RawValue, removeDBTestBlocks)
		parent   common.Hash
	)

	for i := range blocks {
		blocks[i] = types.NewBlockWithHeader(&types.Header{
			Number:     big.NewInt(int64(i)),
			ParentHash: parent,
			Difficulty: big.NewInt(1),
		})
		parent = blocks[i].Hash()
		receipts[i] = rlp.EmptyList
	}

	_, err := rawdb.WriteAncientBlocks(db, blocks, receipts, receipts, big.NewInt(1))
	require.NoError(t, err)
}

// moveFolder moves the contents of the folder src into dst and removes src.
func moveFolder(t *testing.T, src string, dst string) {
	t.Helper()

	entries, err := os.ReadDir(src)
	require.NoError(t, err)

	for _, entry := range entries {
		require.NoError(t, os.Rename(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())))
	}

	require.NoError(t, os.Remove(src))
}

// countAncients opens the database of datadir the way a node does and returns
// the number of items in its chain freezer.
func countAncients(t *testing.T, datadir string) uint64 {
	t.Helper()

	stack, err := node.New(&node.Config{DataDir: datadir})
	require.NoError(t, err)

	db, err := stack.OpenDatabaseWithOptions(chaindataPath, node.DatabaseOptions{DisableFreeze: true})
	require.NoError(t, err)

	frozen, err := db.Ancients()
	require.NoError(t, err)

	require.NoError(t, db.Close())
	require.NoError(t, stack.Close())

	return frozen
}

// hasFiles reports whether dir directly contains any regular file.
func hasFiles(t *testing.T, dir string) bool {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	for _, entry := range entries {
		if entry.Type().IsRegular() {
			return true
		}
	}

	return false
}

// filesUnder lists the regular files below dir, recursively.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()

	var files []string

	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.Type().IsRegular() {
			files = append(files, path)
		}

		return nil
	})
	require.NoError(t, err)

	return files
}
