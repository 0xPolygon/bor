package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/internal/cli/flagset"
	"github.com/ethereum/go-ethereum/internal/cli/server"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/node"

	"github.com/mitchellh/cli"
)

// RemoveDBCommand is for removing blockchain and state databases
type RemoveDBCommand struct {
	*Meta2

	datadir string
}

const (
	chaindataPath        string = "chaindata"
	ancientPath          string = "ancient"
	trieCacheJournalPath string = "triecache"
)

// MarkDown implements cli.MarkDown interface
func (c *RemoveDBCommand) MarkDown() string {
	items := []string{
		"# RemoveDB",
		"The ```bor removedb``` command will remove the blockchain and state databases at the given datadir location",
		c.Flags().MarkDown(),
	}

	return strings.Join(items, "\n\n")
}

// Help implements the cli.Command interface
func (c *RemoveDBCommand) Help() string {
	return `Usage: bor removedb <datadir>

  This command will remove the blockchain and state databases at the given datadir location`
}

// Synopsis implements the cli.Command interface
func (c *RemoveDBCommand) Synopsis() string {
	return "Remove blockchain and state databases"
}

func (c *RemoveDBCommand) Flags() *flagset.Flagset {
	flags := c.NewFlagSet("removedb")

	flags.StringFlag(&flagset.StringFlag{
		Name:  "datadir",
		Value: &c.datadir,
		Usage: "Path of the data directory to store information",
	})

	return flags
}

// Run implements the cli.Command interface
func (c *RemoveDBCommand) Run(args []string) int {
	flags := c.Flags()

	// parse datadir
	if err := flags.Parse(args); err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	datadir := c.datadir
	if datadir == "" {
		datadir = server.DefaultDataDir()
	}

	// create ethereum node config with just the datadir
	nodeCfg := &node.Config{DataDir: datadir}

	// Note: The old cli used DatabaseFreezer path from config if provided explicitly
	// We don't have access to eth config and hence we assume it to be
	// under the "chaindata" folder.
	chaindata := nodeCfg.ResolvePath(chaindataPath)
	ancient := filepath.Join(chaindata, ancientPath)

	// Remove the full node state database, together with the state history
	// freezers in the ancient folder, which are useless without it
	confirmAndRemoveDB(c.UI, []string{
		chaindata,
		filepath.Join(ancient, rawdb.MerkleStateFreezerName),
		filepath.Join(ancient, rawdb.VerkleStateFreezerName),
	}, "full node state database")

	// Remove the full node ancient database
	confirmAndRemoveDB(c.UI, []string{chainFreezerDir(ancient)}, "full node ancient database")

	return 0
}

// chainFreezerDir returns the folder holding the chain freezer. Like rawdb.Open,
// it falls back to the ancient folder itself when the chain sub folder is
// missing, as legacy and block pruned datadirs keep the chain freezer there.
func chainFreezerDir(ancient string) string {
	if dir := filepath.Join(ancient, rawdb.ChainFreezerName); common.FileExist(dir) {
		return dir
	}

	return ancient
}

// confirmAndRemoveDB prompts the user for a last confirmation and removes the
// existing folders of the database if accepted.
func confirmAndRemoveDB(ui cli.Ui, paths []string, kind string) {
	existing := slices.DeleteFunc(slices.Clone(paths), func(path string) bool {
		return !common.FileExist(path)
	})
	if len(existing) == 0 {
		log.Info("Database missing", "kind", kind, "paths", paths)
		return
	}

	for {
		confirm, err := ui.Ask(fmt.Sprintf("Remove %s (%s)? [y/n]", kind, strings.Join(existing, ", ")))

		switch {
		case err != nil:
			ui.Output(err.Error())
			return
		case confirm != "":
			switch strings.ToLower(confirm) {
			case "y":
				removeDB(ui, existing)
				return
			case "n":
				log.Info("Database deletion skipped", "paths", existing)
				return
			}
		}
	}
}

// removeDB deletes the files of all the given database folders.
func removeDB(ui cli.Ui, paths []string) {
	start := time.Now()

	for _, path := range paths {
		if err := removeFolder(path); err != nil {
			ui.Output(err.Error())
			return
		}
	}

	log.Info("Database successfully deleted", "paths", paths, "elapsed", common.PrettyDuration(time.Since(start)))
}

// removeFolder deletes all files (not folders) inside the directory 'dir' (but
// not files in subfolders).
func removeFolder(dir string) error {
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		// If we're at the top level folder, recurse into
		if path == dir {
			return nil
		}
		// Delete all the files, but not subfolders
		if !info.IsDir() {
			return os.Remove(path)
		}

		return filepath.SkipDir
	})
}
