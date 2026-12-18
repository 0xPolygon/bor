package core

import (
	"errors"
	"maps"
	"math/big"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/params"
)

// borGenesis returns a test genesis with the given Bor sprint schedule, or
// without a Bor config when sprint is nil.
func borGenesis(sprint map[string]uint64) *Genesis {
	config := *params.TestChainConfig
	config.Bor = nil
	if sprint != nil {
		config.Bor = &params.BorConfig{Sprint: sprint}
	}
	return &Genesis{Config: &config, BaseFee: nil}
}

func storedSprint(t *testing.T, db ethdb.Database) map[string]uint64 {
	t.Helper()
	cfg := rawdb.ReadChainConfig(db, rawdb.ReadCanonicalHash(db, 0))
	if cfg.Bor == nil {
		return nil
	}
	return cfg.Bor.Sprint
}

// A Bor rule changed below the head of a stored chain rewinds it when the
// rewind stays within the in-memory state window, and refuses to start when it
// goes deeper, leaving the head and the stored config as they were.
func TestBorConfigChangeOnRestart(t *testing.T) {
	genesisSprint := map[string]uint64{"0": 16}
	for _, tt := range []struct {
		name          string
		stored, newer map[string]uint64
		window        uint64
		refusal, rule string
		wantNum       uint64
	}{
		{"within the state window", genesisSprint, map[string]uint64{"0": 16, "5": 32}, 128, "", "", 4},
		{"default state window", genesisSprint, map[string]uint64{"0": 16, "5": 32}, 0, "", "", 4},
		{"beyond the state window", genesisSprint, map[string]uint64{"0": 16, "5": 32}, 2, "refusing to rewind 6 blocks", "Bor sprint schedule", 0},
		{"genesis rule, within the state window", genesisSprint, map[string]uint64{"0": 32}, 128, "", "", 0},
		{"genesis rule, beyond the state window", genesisSprint, map[string]uint64{"0": 32}, 2, "refusing to rewind 10 blocks", "Bor sprint schedule", 0},
		{"Bor config removed, within the state window", genesisSprint, nil, 128, "", "", 0},
		{"Bor config removed, beyond the state window", genesisSprint, nil, 2, "refusing to rewind 10 blocks", "Bor config", 0},
		{"Bor config added, within the state window", nil, genesisSprint, 128, "", "", 0},
		{"Bor config added, beyond the state window", nil, genesisSprint, 2, "refusing to rewind 10 blocks", "Bor config", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			stored := borGenesis(tt.stored)

			bc, err := NewBlockChain(db, stored, ethash.NewFaker(), DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			_, blocks, _ := GenerateChainWithGenesis(stored, ethash.NewFaker(), 10, nil)
			if _, err := bc.InsertChain(blocks, false); err != nil {
				t.Fatal(err)
			}
			bc.Stop()

			cfg := DefaultConfig()
			cfg.TriesInMemory = tt.window
			bc, err = NewBlockChain(db, borGenesis(tt.newer), ethash.NewFaker(), cfg)
			if tt.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tt.refusal) || !strings.Contains(err.Error(), tt.rule) {
					t.Fatalf("got %v, want a refusal naming %q", err, tt.rule)
				}
				if head := rawdb.ReadHeadBlockHash(db); head != blocks[len(blocks)-1].Hash() {
					t.Fatal("the refusal moved the head")
				}
				if got := storedSprint(t, db); !maps.Equal(got, tt.stored) || (got == nil) != (tt.stored == nil) {
					t.Fatalf("the refusal changed the stored config: sprint %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer bc.Stop()
			// SetHead may go further back to find state.
			if got := bc.CurrentBlock().Number.Uint64(); got > tt.wantNum {
				t.Fatalf("head %d, want at most %d", got, tt.wantNum)
			}
			if got := storedSprint(t, db); !maps.Equal(got, tt.newer) || (got == nil) != (tt.newer == nil) {
				t.Fatalf("stored sprint %v, want %v", got, tt.newer)
			}
		})
	}
}

func TestConfigRewindRefusal(t *testing.T) {
	t.Parallel()

	bor := &params.ChainConfig{Bor: &params.BorConfig{}}
	plain := &params.ChainConfig{}
	deep := &params.ConfigCompatError{What: "Bor Rio fork block", RewindToBlock: 100}
	for _, tt := range []struct {
		name           string
		stored, config *params.ChainConfig
		err            *params.ConfigCompatError
		head           uint64
		refuse         bool
	}{
		{"no change", bor, bor, nil, 1000, false},
		{"inside the window", bor, bor, deep, 227, false},
		{"at the window edge", bor, bor, deep, 228, true},
		{"past the window", bor, bor, deep, 229, true},
		{"genesis rewind inside the window", bor, bor, &params.ConfigCompatError{What: "Bor sprint schedule"}, 127, false},
		{"genesis rewind at the window edge", bor, bor, &params.ConfigCompatError{What: "Bor sprint schedule"}, 128, true},
		{"Bor config removed", bor, plain, &params.ConfigCompatError{What: "Bor config"}, 1000, true},
		{"Bor config added", plain, bor, &params.ConfigCompatError{What: "Bor config"}, 1000, true},
		{"no stored config", nil, bor, deep, 1000, true},
		{"not a Bor chain", plain, plain, deep, 1000, false},
		{"time based", bor, bor, &params.ConfigCompatError{RewindToTime: 5}, 1000, false},
		{"newly scheduled fork", bor, bor, &params.ConfigCompatError{What: "Bor Rio fork block", NewBlock: big.NewInt(101), RewindToBlock: 100}, 1000, true},
	} {
		err := configRewindRefusal(tt.stored, tt.config, tt.err, tt.head, 128)
		if (err != nil) != tt.refuse {
			t.Errorf("%s: got %v, want refusal %v", tt.name, err, tt.refuse)
		}
		if err != nil && !strings.Contains(err.Error(), "("+tt.err.What+")") {
			t.Errorf("%s: refusal %q doesn't name the rule", tt.name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "--maxpeers 0 --nodiscover") {
			t.Errorf("%s: refusal %q doesn't keep the rewound node off the network", tt.name, err)
		}
	}
}

// insertBorChain stores a chain of n blocks on a Bor genesis with the given
// config, and returns the blocks.
func insertBorChain(t *testing.T, db ethdb.Database, genesis *Genesis, n int) []*types.Block {
	t.Helper()
	bc, err := NewBlockChain(db, genesis, ethash.NewFaker(), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Stop()
	_, blocks, _ := GenerateChainWithGenesis(genesis, ethash.NewFaker(), n, nil)
	if _, err := bc.InsertChain(blocks, false); err != nil {
		t.Fatal(err)
	}
	return blocks
}

// Overrides added for blocks a node already has ship with incident fixes: the
// node keeps its head and stores the new config.
func TestBorOverrideChangeOnRestart(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	stored := borGenesis(map[string]uint64{"0": 16})
	blocks := insertBorChain(t, db, stored, 10)

	newer := borGenesis(map[string]uint64{"0": 16})
	newer.Config.Bor.SkipValidatorByteCheck = []uint64{3}
	cfg := DefaultConfig()
	cfg.TriesInMemory = 2
	bc, err := NewBlockChain(db, newer, ethash.NewFaker(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Stop()
	if head := bc.CurrentBlock().Hash(); head != blocks[len(blocks)-1].Hash() {
		t.Fatalf("head moved to %d", bc.CurrentBlock().Number)
	}
	if got := rawdb.ReadChainConfig(db, rawdb.ReadCanonicalHash(db, 0)).Bor.SkipValidatorByteCheck; !slices.Equal(got, []uint64{3}) {
		t.Fatalf("stored skipped byte checks %v, want [3]", got)
	}
}

// The refusal depth counts headers above the block head, which a rewind would
// also drop.
func TestBorConfigRefusalCountsHeaders(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	stored := borGenesis(map[string]uint64{"0": 16})
	bc, err := NewBlockChain(db, stored, ethash.NewFaker(), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	_, blocks, _ := GenerateChainWithGenesis(stored, ethash.NewFaker(), 30, nil)
	if _, err := bc.InsertChain(blocks[:6], false); err != nil {
		t.Fatal(err)
	}
	headers := make([]*types.Header, 0, len(blocks)-6)
	for _, b := range blocks[6:] {
		headers = append(headers, b.Header())
	}
	if _, err := bc.InsertHeaderChain(headers); err != nil {
		t.Fatal(err)
	}
	bc.Stop()

	cfg := DefaultConfig()
	cfg.TriesInMemory = 10
	_, err = NewBlockChain(db, borGenesis(map[string]uint64{"0": 16, "5": 32}), ethash.NewFaker(), cfg)
	if err == nil || !strings.Contains(err.Error(), "refusing to rewind 26 blocks, from head 30") {
		t.Fatalf("got %v, want a refusal counted from header 30", err)
	}
}

// A refused restart leaves the persisted heads alone, also when the head
// state is missing and startup would otherwise repair the head first.
func TestBorConfigRefusalBeforeStateRepair(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	stored := borGenesis(map[string]uint64{"0": 16})
	blocks := insertBorChain(t, db, stored, 30)
	head := blocks[len(blocks)-1]
	if err := db.Delete(head.Root().Bytes()); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.TriesInMemory = 10
	_, err := NewBlockChain(db, borGenesis(map[string]uint64{"0": 16, "5": 32}), ethash.NewFaker(), cfg)
	if err == nil || !strings.Contains(err.Error(), "refusing to rewind") {
		t.Fatalf("got %v, want a refusal", err)
	}
	if got := rawdb.ReadHeadBlockHash(db); got != head.Hash() {
		t.Fatalf("head block moved to %x", got)
	}
}

// A refused path-scheme restart opens nothing: the trie database would repair
// its state history and hold the state freezer, so the next start on a
// compatible config couldn't open it.
func TestBorConfigRefusalPathScheme(t *testing.T) {
	datadir := t.TempDir()
	open := func() ethdb.Database {
		pdb, err := pebble.New(datadir, 0, 0, "", false)
		if err != nil {
			t.Fatal(err)
		}
		db, err := rawdb.Open(pdb, rawdb.OpenOptions{Ancient: filepath.Join(datadir, "ancient")})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	cfg := DefaultConfig()
	cfg.StateScheme = rawdb.PathScheme
	cfg.TriesInMemory = 10
	stored := borGenesis(map[string]uint64{"0": 16})

	db := open()
	bc, err := NewBlockChain(db, stored, ethash.NewFaker(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, blocks, _ := GenerateChainWithGenesis(stored, ethash.NewFaker(), 30, nil)
	if _, err := bc.InsertChain(blocks, false); err != nil {
		t.Fatal(err)
	}
	bc.Stop()
	db.Close()

	db = open()
	defer db.Close()
	if _, err := NewBlockChain(db, borGenesis(map[string]uint64{"0": 16, "5": 32}), ethash.NewFaker(), cfg); err == nil || !strings.Contains(err.Error(), "refusing to rewind") {
		t.Fatalf("got %v, want a refusal", err)
	}
	bc, err = NewBlockChain(db, stored, ethash.NewFaker(), cfg)
	if err != nil {
		t.Fatalf("restart on the stored config: %v", err)
	}
	defer bc.Stop()
	if head := bc.CurrentBlock().Hash(); head != blocks[len(blocks)-1].Hash() {
		t.Fatalf("head moved to %d", bc.CurrentBlock().Number)
	}
}

// A genesis without a config is left to genesis setup to report, on an
// initialized database too.
func TestConfigRewindPreflightGenesisWithoutConfig(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	insertBorChain(t, db, borGenesis(map[string]uint64{"0": 16}), 3)
	if _, err := NewBlockChain(db, &Genesis{}, ethash.NewFaker(), DefaultConfig()); !errors.Is(err, errGenesisNoConfig) {
		t.Fatalf("got %v, want %v", err, errGenesisNoConfig)
	}
}

// The preflight returns the errors genesis setup would, before anything opens
// the database for writing.
func TestConfigRewindPreflightErrors(t *testing.T) {
	t.Parallel()

	badOrder := *params.TestChainConfig
	badOrder.BerlinBlock, badOrder.LondonBlock = big.NewInt(10), big.NewInt(5)
	overrides := &ChainOverrides{OverrideOsaka: params.TestChainConfig.OsakaBlock}
	for _, tt := range []struct {
		name      string
		head      bool
		genesis   *Genesis
		overrides *ChainOverrides
		want      string
	}{
		{"missing head header", false, nil, nil, "missing head header"},
		{"bad fork order", true, nil, nil, "unsupported fork ordering"},
		{"bad fork order with overrides", true, nil, overrides, "unsupported fork ordering"},
		{"bad genesis fork order with overrides", true, &Genesis{Config: &badOrder}, overrides, "unsupported fork ordering"},
	} {
		db := rawdb.NewMemoryDatabase()
		ghash := common.HexToHash("0x01")
		rawdb.WriteCanonicalHash(db, ghash, 0)
		rawdb.WriteChainConfig(db, ghash, &badOrder)
		if tt.head {
			header := &types.Header{Number: big.NewInt(5)}
			rawdb.WriteHeader(db, header)
			rawdb.WriteHeadHeaderHash(db, header.Hash())
		}
		cfg := DefaultConfig()
		cfg.Overrides = tt.overrides
		if err := configRewindPreflight(db, tt.genesis, cfg); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: got %v, want %q", tt.name, err, tt.want)
		}
	}
}

func TestStoredHeadNumber(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	if n := storedHeadNumber(db); n != 0 {
		t.Fatalf("empty database: got %d", n)
	}
	header := &types.Header{Number: big.NewInt(42)}
	rawdb.WriteHeader(db, header)
	rawdb.WriteHeadHeaderHash(db, header.Hash())
	if n := storedHeadNumber(db); n != 42 {
		t.Fatalf("got %d, want 42", n)
	}
	for _, write := range []func(ethdb.KeyValueWriter, common.Hash){rawdb.WriteHeadBlockHash, rawdb.WriteHeadFastBlockHash} {
		higher := &types.Header{Number: big.NewInt(50)}
		rawdb.WriteHeader(db, higher)
		write(db, higher.Hash())
		if n := storedHeadNumber(db); n != 50 {
			t.Fatalf("got %d, want 50", n)
		}
		write(db, header.Hash())
	}
}
