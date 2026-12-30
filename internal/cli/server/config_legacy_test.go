package server

import (
	"io/fs"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const repoRoot = "../../.."

func TestConfigLegacy(t *testing.T) {
	readFile := func(path string) {
		expectedConfig, err := readLegacyConfig(path)
		assert.NoError(t, err)

		testConfig := DefaultConfig()

		testConfig.Identity = ""
		testConfig.DataDir = "./data"
		testConfig.KeyStoreDir = "./keystore"
		testConfig.Verbosity = 3
		testConfig.BatchRequestLimit = 0
		testConfig.Snapshot = true
		testConfig.BorLogs = false
		testConfig.RequiredBlocks = map[string]string{
			"31000000": "0x2087b9e2b353209c2c21e370c82daa12278efd0fe5f0febe6c29035352cf050e",
			"32000000": "0x875500011e5eecc0c554f95d07b31cf59df4ca2505f4dbbfffa7d4e4da917c68",
		}
		testConfig.Sealer.GasPrice = big.NewInt(25000000000)
		testConfig.Sealer.Recommit = 20 * time.Second
		testConfig.JsonRPC.RPCEVMTimeout = 5 * time.Second
		testConfig.JsonRPC.TxFeeCap = 6.0
		testConfig.JsonRPC.LogQueryLimit = 1000
		testConfig.JsonRPC.Http.API = []string{"eth", "bor"}
		testConfig.JsonRPC.Ws.API = []string{""}
		testConfig.Gpo.MaxPrice = big.NewInt(5000000000000)

		assert.Equal(t, expectedConfig, testConfig)
	}

	// read file in hcl format
	t.Run("toml", func(t *testing.T) {
		readFile("./testdata/test.toml")
	})
}

func TestDefaultConfigLegacy(t *testing.T) {
	readFile := func(path string) {
		expectedConfig, err := readLegacyConfig(path)
		assert.NoError(t, err)

		testConfig := DefaultConfig()

		testConfig.Identity = "Polygon-Devs"
		testConfig.DataDir = "/var/lib/bor"

		assert.Equal(t, expectedConfig, testConfig)
	}

	// read file in hcl format
	t.Run("toml", func(t *testing.T) {
		readFile("./testdata/default.toml")
	})
}

// TestConfigTemplatesDecodeAllKeys requires every key of a shipped TOML config
// to reach a Config field. TOML reads a bare dotted key such as
// state.scheme = "hash" as table "state" with key "scheme", which no field
// matches, and the loader ignores keys it cannot place.
func TestConfigTemplatesDecodeAllKeys(t *testing.T) {
	templates := filepath.Join(repoRoot, "packaging", "templates")
	paths := []string{filepath.Join(repoRoot, "builder", "files", "config.toml")}
	err := filepath.WalkDir(templates, func(path string, _ fs.DirEntry, err error) error {
		if err == nil && filepath.Ext(path) == ".toml" {
			paths = append(paths, path)
		}

		return err
	})
	require.NoError(t, err)
	require.Greater(t, len(paths), 1, "no packaging templates found")

	for _, path := range paths {
		name, err := filepath.Rel(repoRoot, path)
		require.NoError(t, err)

		t.Run(name, func(t *testing.T) {
			_, err := readConfigFile(path)
			require.NoError(t, err)

			md, err := toml.DecodeFile(path, DefaultConfig())
			require.NoError(t, err)
			require.Empty(t, md.Undecoded(), "keys ignored by the config loader")
		})
	}
}

func TestArchiveConfigTemplates(t *testing.T) {
	for _, network := range []string{"mainnet-v1", "testnet-amoy"} {
		t.Run(network, func(t *testing.T) {
			config, err := readConfigFile(filepath.Join(repoRoot, "packaging", "templates", network, "archive", "config.toml"))
			require.NoError(t, err)

			require.Equal(t, "archive", config.GcMode)
			require.Equal(t, "hash", config.StateScheme)
			require.NotEmpty(t, config.P2P.Discovery.StaticNodes)
			require.NotEmpty(t, config.P2P.Discovery.DNS)
		})
	}
}
