package server

import (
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
