package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/eth/fetcher"
)

func TestBlockFetcherConfigFromTOML(t *testing.T) {
	tests := []struct {
		name          string
		toml          string
		wantPeerLimit uint64
		wantMaxMB     uint64
	}{
		{"defaults without the block", "[p2p]\nmaxpeers = 10\n", 16, 256},
		{"block sets both", "[p2p.blockfetcher]\nwitness-peer-limit = 4\nwitness-max-mb = 64\n", 4, 64},
		{"block sets one", "[p2p.blockfetcher]\nwitness-max-mb = 128\n", 16, 128},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tt.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := readConfigFile(path)
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.P2P.BlockFetcher
			if got.WitnessPeerLimit != tt.wantPeerLimit || got.WitnessMaxMB != tt.wantMaxMB {
				t.Fatalf("blockfetcher = (%d, %d), want (%d, %d)", got.WitnessPeerLimit, got.WitnessMaxMB, tt.wantPeerLimit, tt.wantMaxMB)
			}
		})
	}
}

// An HCL/JSON config without a [p2p.blockfetcher] block decodes the field as
// nil; flag registration must install the defaults rather than dereference it.
func TestBlockFetcherFlagsWithoutConfigBlock(t *testing.T) {
	t.Parallel()

	var c Command

	cfg := DefaultConfig()
	cfg.P2P.BlockFetcher = nil

	require.NotNil(t, c.Flags(cfg))
	require.NotNil(t, c.cliConfig.P2P.BlockFetcher)
	require.Equal(t, uint64(16), c.cliConfig.P2P.BlockFetcher.WitnessPeerLimit)
	require.Equal(t, uint64(256), c.cliConfig.P2P.BlockFetcher.WitnessMaxMB)
	require.Equal(t, uint64(1024), c.cliConfig.P2P.BlockFetcher.WitnessMaxEntries)
	require.Equal(t, fetcher.DefaultLimits(), buildBlockFetcherLimits(t, c.cliConfig))
}

func TestBlockFetcherLimitsReachEthConfig(t *testing.T) {
	tests := []struct {
		name           string
		toml           string // config file; empty means defaults only
		args           []string
		wantPeerLimit  uint64
		wantMaxMB      uint64
		wantMaxEntries uint64
	}{
		{"defaults", "", nil, 16, 256, 1024},
		{"config file", "[p2p.blockfetcher]\nwitness-peer-limit = 4\nwitness-max-mb = 64\nwitness-max-entries = 100\n", nil, 4, 64, 100},
		{"flag overrides config file", "[p2p.blockfetcher]\nwitness-peer-limit = 4\nwitness-max-mb = 64\n", []string{"--blockfetcher.witness-max-mb", "32", "--blockfetcher.witness-max-entries", "50"}, 4, 32, 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tt.toml != "" {
				path := filepath.Join(t.TempDir(), "config.toml")
				require.NoError(t, os.WriteFile(path, []byte(tt.toml), 0o600))
				var err error
				cfg, err = readConfigFile(path)
				require.NoError(t, err)
			}
			cmd := &Command{}
			require.NoError(t, cmd.Flags(cfg).Parse(tt.args))
			require.NoError(t, cmd.cliConfig.loadChain())

			ethConfig, err := cmd.cliConfig.buildEth(nil, nil)
			require.NoError(t, err)
			require.Equal(t, tt.wantPeerLimit, ethConfig.WitnessPendingPeerLimit)
			require.Equal(t, tt.wantMaxMB, ethConfig.WitnessPendingMaxMB)
			require.Equal(t, tt.wantMaxEntries, ethConfig.WitnessPendingMaxEntries)
		})
	}
}

// buildEth must not dereference a nil section; zero limits keep the fetcher
// defaults.
func TestBlockFetcherNilSectionReachesEthConfigAsZero(t *testing.T) {
	cfg := DefaultConfig()
	cfg.P2P.BlockFetcher = nil
	require.NoError(t, cfg.loadChain())

	ethConfig, err := cfg.buildEth(nil, nil)
	require.NoError(t, err)
	require.Zero(t, ethConfig.WitnessPendingPeerLimit)
	require.Zero(t, ethConfig.WitnessPendingMaxMB)
	require.Zero(t, ethConfig.WitnessPendingMaxEntries)
}
