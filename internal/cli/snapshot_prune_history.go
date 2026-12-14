package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/internal/cli/flagset"
	"github.com/ethereum/go-ethereum/internal/cli/server"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
)

var (
	errKeepTooSmall    = fmt.Errorf("--keep must be at least %d blocks", params.FullImmutabilityThreshold)
	errOffsetPrunedDB  = errors.New("database was pruned with 'bor snapshot prune-block', which prune-history doesn't support")
	errNoHeadBlock     = errors.New("head block not found")
	errTargetNotFrozen = errors.New("prune target is not in the ancient store yet")
)

// PruneHistoryCommand removes block bodies and receipts below head-keep from
// the ancient store. Headers, hashes and state are kept.
type PruneHistoryCommand struct {
	*Meta

	datadirAncient string
	keep           uint64
}

// MarkDown implements cli.MarkDown interface
func (c *PruneHistoryCommand) MarkDown() string {
	items := []string{
		"# Prune chain history",
		"The ```bor snapshot prune-history``` command removes block bodies, receipts and transaction indices older than the most recent `--keep` blocks from the ancient store. Headers, block hashes and state are kept, so the node keeps syncing, validating and serving recent data. Blocks below the cutoff are no longer served over RPC (error 4444) or p2p.",
		"The node must be stopped. Pruning can't be undone: to get the history back, resync or restore a snapshot. Don't run it on nodes that serve historical RPC.",
		c.Flags().MarkDown(),
	}

	return strings.Join(items, "\n\n")
}

// Help implements the cli.Command interface
func (c *PruneHistoryCommand) Help() string {
	return `Usage: bor snapshot prune-history --datadir <datadir> --keep <blocks>

  Removes block bodies and receipts older than the most recent <blocks> blocks.

` + c.Flags().Help()
}

// Synopsis implements the cli.Command interface
func (c *PruneHistoryCommand) Synopsis() string {
	return "Prune old block bodies and receipts"
}

// Flags implements the cli.Command interface
func (c *PruneHistoryCommand) Flags() *flagset.Flagset {
	flags := c.NewFlagSet("prune-history")

	flags.StringFlag(&flagset.StringFlag{
		Name:    "datadir.ancient",
		Value:   &c.datadirAncient,
		Usage:   "Path of the ancient data directory",
		Default: "",
	})
	flags.Uint64Flag(&flagset.Uint64Flag{
		Name:    "keep",
		Value:   &c.keep,
		Usage:   fmt.Sprintf("Number of most recent blocks whose bodies and receipts are kept (at least %d)", params.FullImmutabilityThreshold),
		Default: 0,
	})

	return flags
}

// Run implements the cli.Command interface
func (c *PruneHistoryCommand) Run(args []string) int {
	if err := c.Flags().Parse(args); err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	if c.dataDir == "" {
		c.UI.Error("datadir is required")
		return 1
	}

	if err := c.run(); err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	return 0
}

func (c *PruneHistoryCommand) run() error {
	stack, err := node.New(&node.Config{DataDir: c.dataDir})
	if err != nil {
		return err
	}
	defer stack.Close()

	dbHandles, err := server.MakeDatabaseHandles(0)
	if err != nil {
		return err
	}

	chaindb, err := stack.OpenDatabaseWithFreezer(chaindataPath, 1024, dbHandles, c.datadirAncient, "", false, true, false, false, false, false)
	if err != nil {
		return err
	}
	defer chaindb.Close()

	point, err := pruneChainHistory(chaindb, c.keep)
	if err != nil {
		return err
	}

	c.UI.Output(fmt.Sprintf("History pruned below block %d. To pin the cutoff, set history.chain = %q.", point.BlockNumber, point.String()))

	return nil
}

// pruneChainHistory truncates the ancient block data below head-keep and
// returns the new cutoff. Keeping at least the immutability threshold keeps the
// reorg window intact and makes the target frozen on a node that finished syncing.
func pruneChainHistory(db ethdb.Database, keep uint64) (*history.PrunePoint, error) {
	if keep < params.FullImmutabilityThreshold {
		return nil, errKeepTooSmall
	}

	return pruneChainHistoryBelow(db, keep)
}

func pruneChainHistoryBelow(db ethdb.Database, keep uint64) (*history.PrunePoint, error) {
	target, tail, err := historyPruneTarget(db, keep)
	if err != nil {
		return nil, err
	}

	start := time.Now()

	if tail >= target {
		// A prune interrupted after the truncation leaves the lookups below the
		// tail, so finish them before reporting the existing cutoff.
		log.Info("Chain history already pruned", "tail", tail, "target", target)
		target = tail
	} else {
		log.Info("Pruning chain history", "keep", keep, "target", target)

		// The block data goes first: the lookups are cheap to sweep again on a
		// rerun, while the bor ones can't be rebuilt for bodies that stay.
		if _, err := db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, target); err != nil {
			return nil, fmt.Errorf("failed to truncate ancient block data: %w", err)
		}
	}

	// The tail metadata isn't synced by the truncation itself, and a crash that
	// reverts it after the lookups are gone loses the bor ones for good.
	if err := db.SyncAncient(); err != nil {
		return nil, fmt.Errorf("failed to sync ancient block data: %w", err)
	}

	rawdb.PruneTransactionIndex(db, target)

	borLookups, err := rawdb.PruneBorTxLookupEntries(db, target)
	if err != nil {
		return nil, fmt.Errorf("failed to prune bor transaction lookups: %w", err)
	}

	log.Info("Chain history pruned", "tail", target, "borLookups", borLookups, "elapsed", common.PrettyDuration(time.Since(start)))

	return &history.PrunePoint{BlockNumber: target, BlockHash: rawdb.ReadCanonicalHash(db, target)}, nil
}

// historyPruneTarget returns head-keep and the current tail once it's checked
// that the block data below the target can be truncated.
func historyPruneTarget(db ethdb.Database, keep uint64) (uint64, uint64, error) {
	if rawdb.ReadOffsetOfCurrentAncientFreezer(db) > 0 {
		return 0, 0, errOffsetPrunedDB
	}

	number, ok := rawdb.ReadHeaderNumber(db, rawdb.ReadHeadBlockHash(db))
	if !ok {
		return 0, 0, errNoHeadBlock
	}

	if number <= keep {
		return 0, 0, fmt.Errorf("chain head %d is not past --keep %d, nothing to prune", number, keep)
	}

	target := number - keep

	tail, err := db.Tail(rawdb.ChainFreezerBlockDataGroup)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to read the ancient tail: %w", err)
	}

	if tail >= target {
		return target, tail, nil
	}

	frozen, err := db.Ancients()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to read the ancient head: %w", err)
	}

	if target >= frozen {
		return 0, 0, fmt.Errorf("%w: target %d, frozen %d", errTargetNotFrozen, target, frozen)
	}

	return target, tail, nil
}
