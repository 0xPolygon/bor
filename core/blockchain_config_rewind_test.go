package core

import (
	"maps"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"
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
		{"at the window edge", bor, bor, deep, 228, false},
		{"past the window", bor, bor, deep, 229, true},
		{"genesis rewind past the window", bor, bor, &params.ConfigCompatError{What: "Bor sprint schedule"}, 129, true},
		{"Bor config removed", bor, plain, &params.ConfigCompatError{What: "Bor config"}, 1000, true},
		{"Bor config added", plain, bor, &params.ConfigCompatError{What: "Bor config"}, 1000, true},
		{"no stored config", nil, bor, deep, 1000, true},
		{"not a Bor chain", plain, plain, deep, 1000, false},
		{"time based", bor, bor, &params.ConfigCompatError{RewindToTime: 5}, 1000, false},
	} {
		if err := configRewindRefusal(tt.stored, tt.config, tt.err, tt.head, 128); (err != nil) != tt.refuse {
			t.Errorf("%s: got %v, want refusal %v", tt.name, err, tt.refuse)
		}
	}
}
