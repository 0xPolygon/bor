package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/eth/fetcher"
)

// buildBlockFetcherLimits returns the block fetcher limits buildEth derives
// from c.
func buildBlockFetcherLimits(t *testing.T, c *Config) fetcher.Limits {
	t.Helper()

	require.NoError(t, c.loadChain())
	ethConfig, err := c.buildEth(nil, nil)
	require.NoError(t, err)

	return ethConfig.BlockFetcherLimits
}

func TestBlockFetcherLimitsDefaults(t *testing.T) {
	t.Parallel()

	def := DefaultConfig()
	require.Equal(t, uint64(256), def.P2P.BlockFetcher.AnnouncePeerLimit)
	require.Equal(t, uint64(192), def.P2P.BlockFetcher.QueuePeerLimit)
	require.Equal(t, uint64(256), def.P2P.BlockFetcher.QueueMaxMB)
	require.Equal(t, uint64(1024), def.P2P.BlockFetcher.HeaderPeerMaxKB)
	require.Equal(t, uint64(64), def.P2P.BlockFetcher.HeaderMaxMB)

	require.Equal(t, fetcher.DefaultLimits(), buildBlockFetcherLimits(t, def))
}

func TestBlockFetcherLimitsFlags(t *testing.T) {
	t.Parallel()

	var c Command

	require.NoError(t, c.extractFlags([]string{
		"--blockfetcher.announce-peer-limit", "64",
		"--blockfetcher.queue-peer-limit", "8",
		"--blockfetcher.queue-max-mb", "128",
		"--blockfetcher.header-peer-max-kb", "512",
		"--blockfetcher.header-max-mb", "32",
	}))
	require.Equal(t, fetcher.Limits{
		AnnouncesPerPeer:    64,
		QueuedBlocksPerPeer: 8,
		QueuedBytes:         128 * 1024 * 1024,
		HeaderBytesPerPeer:  512 * 1024,
		HeaderBytes:         32 * 1024 * 1024,
	}, buildBlockFetcherLimits(t, c.config))
}

func TestBlockFetcherLimitsConfigFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[p2p]\n  [p2p.blockfetcher]\n    queue-peer-limit = 4\n    queue-max-mb = 32\n    header-max-mb = 16\n"), 0o600))

	var c Command

	require.NoError(t, c.extractFlags([]string{"--config", path}))
	require.Equal(t, fetcher.Limits{
		AnnouncesPerPeer:    256, // not set in the file: default
		QueuedBlocksPerPeer: 4,
		QueuedBytes:         32 * 1024 * 1024,
		HeaderBytesPerPeer:  1024 * 1024, // not set in the file: default
		HeaderBytes:         16 * 1024 * 1024,
	}, buildBlockFetcherLimits(t, c.config))
}

// Settings above their bound are rejected, not wrapped into the default; the
// bound itself is accepted.
func TestBlockFetcherLimitsRange(t *testing.T) {
	ok := P2PBlockFetcher{
		AnnouncePeerLimit: maxBlockFetcherCount,
		QueuePeerLimit:    maxBlockFetcherCount,
		QueueMaxMB:        maxBlockFetcherMB,
		HeaderPeerMaxKB:   maxBlockFetcherKB,
		HeaderMaxMB:       maxBlockFetcherMB,
	}
	limits, err := ok.limits()
	if err != nil {
		t.Fatalf("settings at their bounds rejected: %v", err)
	}
	if limits.QueuedBytes != maxBlockFetcherMB*1024*1024 || limits.HeaderBytesPerPeer != maxBlockFetcherKB*1024 || limits.HeaderBytes != maxBlockFetcherMB*1024*1024 || limits.AnnouncesPerPeer != maxBlockFetcherCount || limits.QueuedBlocksPerPeer != maxBlockFetcherCount {
		t.Fatalf("limits not converted: %+v", limits)
	}
	for _, bump := range []func(*P2PBlockFetcher){
		func(c *P2PBlockFetcher) { c.AnnouncePeerLimit++ },
		func(c *P2PBlockFetcher) { c.QueuePeerLimit++ },
		func(c *P2PBlockFetcher) { c.QueueMaxMB++ },
		func(c *P2PBlockFetcher) { c.HeaderPeerMaxKB++ },
		func(c *P2PBlockFetcher) { c.HeaderMaxMB++ },
	} {
		bad := ok
		bump(&bad)
		if _, err := bad.limits(); err == nil {
			t.Errorf("setting above its bound accepted: %+v", bad)
		}
	}
}

// buildEth fails on an out-of-range setting instead of using the default.
func TestBlockFetcherLimitsRangeInBuildEth(t *testing.T) {
	c := DefaultConfig()
	c.P2P.BlockFetcher.QueueMaxMB = maxBlockFetcherMB + 1
	require.NoError(t, c.loadChain())
	_, err := c.buildEth(nil, nil)
	require.ErrorContains(t, err, "queue-max-mb")
}
