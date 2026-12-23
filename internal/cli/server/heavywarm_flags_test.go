package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHeavyWarmFlags(t *testing.T) {
	t.Parallel()

	var c Command

	args := []string{
		"--miner.heavywarm",
		"--miner.heavywarm.gas", "3000000",
		"--miner.heavywarm.workers", "2",
		"--miner.heavywarm.queue", "64",
		"--miner.heavywarm.persender", "3",
	}

	require.NoError(t, c.extractFlags(args))
	require.True(t, c.config.Sealer.HeavyWarm)
	require.Equal(t, uint64(3_000_000), c.config.Sealer.HeavyWarmGas)
	require.Equal(t, 2, c.config.Sealer.HeavyWarmWorkers)
	require.Equal(t, 64, c.config.Sealer.HeavyWarmQueue)
	require.Equal(t, 3, c.config.Sealer.HeavyWarmPerSender)
}

// The warmer is on without any setting, and both a flag and a config file can
// turn it off.
func TestHeavyWarmOnByDefault(t *testing.T) {
	t.Parallel()

	extract := func(args ...string) bool {
		var c Command
		require.NoError(t, c.extractFlags(args))

		return c.config.Sealer.HeavyWarm
	}
	configFile := func(name, content string) string {
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))

		return path
	}

	require.True(t, extract())
	require.False(t, extract("--miner.heavywarm=false"))
	require.True(t, extract("--config", configFile("config.toml", "[miner]\n  mine = true\n")))
	require.False(t, extract("--config", configFile("config.toml", "[miner]\n  heavywarm = false\n")))

	// HCL configs do not start from DefaultConfig.
	hcl := func(miner string) bool {
		config, err := readConfigFile(configFile("config.hcl",
			"gpo {}\nminer {\n"+miner+"}\ntxpool {}\njsonrpc {\nhttp {}\nws {}\ntimeouts {}\n}\n"))
		require.NoError(t, err)

		return config.Sealer.HeavyWarm
	}
	require.True(t, hcl(""))
	require.False(t, hcl("heavywarm = false\n"))
}
