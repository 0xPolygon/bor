package server

import (
	"context"
	"io"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mitchellh/cli"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/log"
)

// TestFlagsWithoutConfig tests all types of flags passed only
// via cli args.
func TestFlagsWithoutConfig(t *testing.T) {
	t.Parallel()

	var c Command

	args := []string{
		"--identity", "",
		"--datadir", "./data",
		"--verbosity", "3",
		"--rpc.batch-request-limit", "0",
		"--snapshot",
		"--bor.logs=false",
		"--eth.requiredblocks", "a=b",
		"--miner.gasprice", "30000000000",
		"--miner.recommit", "20s",
		"--rpc.evmtimeout", "5s",
		"--rpc.txfeecap", "6.0",
		"--rpc.logquerylimit", "1000",
		"--http.api", "eth,bor",
		"--ws.api", "",
		"--gpo.maxprice", "5000000000000",
		"--cache.addresscachepersist",
	}

	err := c.extractFlags(args)

	require.NoError(t, err)

	recommit, _ := time.ParseDuration("20s")
	evmTimeout, _ := time.ParseDuration("5s")

	require.Equal(t, c.config.Identity, "")
	require.Equal(t, c.config.DataDir, "./data")
	require.Equal(t, c.config.KeyStoreDir, "")
	require.True(t, c.config.Cache.AddressCachePersist)
	require.Equal(t, c.config.Verbosity, 3)
	require.Equal(t, c.config.BatchRequestLimit, 0)
	require.Equal(t, c.config.Snapshot, true)
	require.Equal(t, c.config.BorLogs, false)
	require.Equal(t, c.config.RequiredBlocks, map[string]string{"a": "b"})
	require.Equal(t, c.config.Sealer.GasPrice, big.NewInt(30000000000))
	require.Equal(t, c.config.Sealer.Recommit, recommit)
	require.Equal(t, c.config.JsonRPC.RPCEVMTimeout, evmTimeout)
	require.Equal(t, c.config.JsonRPC.Http.API, []string{"eth", "bor"})
	require.Equal(t, c.config.JsonRPC.Ws.API, []string(nil))
	require.Equal(t, c.config.Gpo.MaxPrice, big.NewInt(5000000000000))
}

// TestFlagsWithConfig tests all types of flags passed only
// via config file.
func TestFlagsWithConfig(t *testing.T) {
	t.Parallel()

	var c Command

	args := []string{
		"--config", "./testdata/test.toml",
	}

	err := c.extractFlags(args)

	require.NoError(t, err)

	recommit, _ := time.ParseDuration("20s")
	evmTimeout, _ := time.ParseDuration("5s")

	require.Equal(t, c.config.Identity, "")
	require.Equal(t, c.config.DataDir, "./data")
	require.Equal(t, c.config.KeyStoreDir, "./keystore")
	require.Equal(t, c.config.Verbosity, 3)
	require.Equal(t, c.config.BatchRequestLimit, 0)
	require.Equal(t, c.config.Snapshot, true)
	require.Equal(t, c.config.BorLogs, false)
	require.Equal(t, c.config.RequiredBlocks,
		map[string]string{
			"31000000": "0x2087b9e2b353209c2c21e370c82daa12278efd0fe5f0febe6c29035352cf050e",
			"32000000": "0x875500011e5eecc0c554f95d07b31cf59df4ca2505f4dbbfffa7d4e4da917c68",
		},
	)
	require.Equal(t, c.config.Sealer.GasPrice, big.NewInt(25000000000))
	require.Equal(t, c.config.Sealer.Recommit, recommit)
	require.Equal(t, c.config.JsonRPC.RPCEVMTimeout, evmTimeout)
	require.Equal(t, c.config.JsonRPC.Http.API, []string{"eth", "bor"})
	require.Equal(t, c.config.JsonRPC.Ws.API, []string{""})
	require.Equal(t, c.config.Gpo.MaxPrice, big.NewInt(5000000000000))
}

// TestFlagsWithConfigAndFlags tests all types of flags passed via both
// config file and cli args. The cli args should overwrite the
// value of flag.
func TestFlagsWithConfigAndFlags(t *testing.T) {
	t.Parallel()

	var c Command

	// Set the config and also override
	args := []string{
		"--config", "./testdata/test.toml",
		"--identity", "Anon",
		"--datadir", "",
		"--keystore", "",
		"--verbosity", "0",
		"--rpc.batch-request-limit", "5",
		"--snapshot=false",
		"--bor.logs=true",
		"--eth.requiredblocks", "x=y",
		"--miner.gasprice", "60000000000",
		"--miner.recommit", "30s",
		"--rpc.evmtimeout", "0s",
		"--rpc.txfeecap", "0",
		"--rpc.logquerylimit", "1000",
		"--http.api", "",
		"--ws.api", "eth,bor,web3",
		"--gpo.maxprice", "0",
	}

	err := c.extractFlags(args)

	require.NoError(t, err)

	recommit, _ := time.ParseDuration("30s")
	evmTimeout, _ := time.ParseDuration("0s")

	require.Equal(t, c.config.Identity, "Anon")
	require.Equal(t, c.config.DataDir, "")
	require.Equal(t, c.config.KeyStoreDir, "")
	require.Equal(t, c.config.Verbosity, 0)
	require.Equal(t, c.config.BatchRequestLimit, 5)
	require.Equal(t, c.config.Snapshot, false)
	require.Equal(t, c.config.BorLogs, true)
	require.Equal(t, c.config.RequiredBlocks, map[string]string{"x": "y"})
	require.Equal(t, c.config.Sealer.GasPrice, big.NewInt(60000000000))
	require.Equal(t, c.config.Sealer.Recommit, recommit)
	require.Equal(t, c.config.JsonRPC.RPCEVMTimeout, evmTimeout)
	require.Equal(t, c.config.JsonRPC.Http.API, []string(nil))
	require.Equal(t, c.config.JsonRPC.Ws.API, []string{"eth", "bor", "web3"})
	require.Equal(t, c.config.Gpo.MaxPrice, big.NewInt(0))
}

func TestRemovedSlowTxThresholdFlag(t *testing.T) {
	t.Parallel()

	c := Command{
		UI: &cli.BasicUi{
			Writer:      io.Discard,
			ErrorWriter: io.Discard,
		},
	}

	err := c.extractFlags([]string{
		"--miner.slowtxthreshold", "750ms",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "miner.slowtxthreshold")
}

// The PIP-15 conditional transaction settings were removed, but existing
// command lines and config files that still set them must keep starting.
func TestDeprecatedConditionalTxPoolSettings(t *testing.T) {
	t.Parallel()

	t.Run("flags", func(t *testing.T) {
		t.Parallel()

		var c Command
		require.NoError(t, c.extractFlags([]string{
			"--txpool.conditional",
			"--txpool.conditionallifetime", "5m",
			"--txpool.conditionalslots", "10000",
		}))
		require.True(t, c.config.TxPool.setsDeprecatedConditional())
	})

	t.Run("detection", func(t *testing.T) {
		t.Parallel()

		for name, tc := range map[string]struct {
			cfg  TxPoolConfig
			want bool
		}{
			"none":                {TxPoolConfig{}, false},
			"conditional":         {TxPoolConfig{Conditional: true}, true},
			"conditionallifetime": {TxPoolConfig{ConditionalLifetimeRaw: "5m"}, true},
			"conditionalslots":    {TxPoolConfig{ConditionalSlots: 1}, true},
		} {
			require.Equal(t, tc.want, tc.cfg.setsDeprecatedConditional(), name)
		}
		require.False(t, DefaultConfig().TxPool.setsDeprecatedConditional())
	})

	files := map[string]string{
		"config.toml": "[txpool]\nconditional = true\nconditionallifetime = \"5m\"\nconditionalslots = 10000\n",
		"config.hcl":  "gpo {}\nminer {}\njsonrpc {\nhttp {}\nws {}\ntimeouts {}\n}\ntxpool {\n  conditional = true\n  conditionallifetime = \"5m\"\n  conditionalslots = 10000\n}\n",
	}
	for name, content := range files {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), name)
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

			_, err := readConfigFile(path)
			require.NoError(t, err)
		})
	}
}

type warnCapture struct {
	slog.Handler
	messages chan string
}

func (h *warnCapture) Enabled(context.Context, slog.Level) bool { return true }

func (h *warnCapture) Handle(_ context.Context, record slog.Record) error {
	if record.Level == slog.LevelWarn {
		select {
		case h.messages <- record.Message:
		default:
		}
	}
	return nil
}

// Not parallel: it swaps the global logger to see the startup warning.
func TestDeprecatedConditionalTxPoolWarning(t *testing.T) {
	for _, set := range []bool{false, true} {
		capture := &warnCapture{Handler: log.DiscardHandler(), messages: make(chan string, 64)}
		previous := log.Root()
		log.SetDefault(log.NewLogger(capture))

		config := DefaultConfig()
		require.NoError(t, config.loadChain())
		config.TxPool.Conditional = set
		_, err := config.buildEth(nil, nil)

		log.SetDefault(previous)
		require.NoError(t, err)

		warned := false
		for len(capture.messages) > 0 {
			if strings.Contains(<-capture.messages, "txpool.conditional") {
				warned = true
			}
		}
		require.Equal(t, set, warned, "conditional=%v", set)
	}
}

func TestTxLookupLimitFromConfigFile(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		file    string
		content string
		args    []string
		want    uint64
	}{
		"hcl txlookuplimit":      {"config.hcl", "cache {\n  txlookuplimit = 0\n}\n", nil, 0},
		"hcl without the field":  {"config.hcl", "identity = \"node\"\n", nil, 2350000},
		"hcl with the flag":      {"config.hcl", "cache {\n  txlookuplimit = 0\n}\n", []string{"--txlookuplimit", "7"}, 7},
		"json txlookuplimit":     {"config.json", `{"cache": {"txlookuplimit": 5}}`, nil, 5},
		"toml txlookuplimit":     {"config.toml", "[cache]\ntxlookuplimit = 0\n", nil, 0},
		"toml history overrides": {"config.toml", "[cache]\ntxlookuplimit = 3\n[history]\ntransactions = 4\n", nil, 4},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), tc.file)
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))

			var c Command

			require.NoError(t, c.extractFlags(append([]string{"--config", path}, tc.args...)))
			require.Equal(t, tc.want, c.config.Cache.TxLookupLimit)
		})
	}
}
