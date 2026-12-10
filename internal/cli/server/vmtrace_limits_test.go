package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/tracers"
)

func TestVMTraceLimitsConfig(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		config    string
		args      []string
		wantCall  uint64
		wantTotal uint64
		wantErr   string
	}{
		{"defaults", "", nil, tracers.DefaultVMTraceMaxCallMemBytes, tracers.DefaultVMTraceMaxMemBytes, ""},
		{"flags", "", []string{"--rpc.vmtrace.maxcallmem=1048576", "--rpc.vmtrace.maxmem=67108864"}, 1 << 20, 64 << 20, ""},
		{"toml", "[jsonrpc]\n\"vmtrace.maxcallmem\" = 2097152\n\"vmtrace.maxmem\" = 33554432\n", nil, 2 << 20, 32 << 20, ""},
		{"call equal to total", "", []string{"--rpc.vmtrace.maxcallmem=4096", "--rpc.vmtrace.maxmem=4096"}, 4096, 4096, ""},
		{"call over total", "", []string{"--rpc.vmtrace.maxcallmem=4097", "--rpc.vmtrace.maxmem=4096"}, 0, 0, "must not exceed rpc.vmtrace.maxmem"},
		{"zero call", "", []string{"--rpc.vmtrace.maxcallmem=0"}, 0, 0, "must be greater than 0"},
		{"zero total", "", []string{"--rpc.vmtrace.maxmem=0"}, 0, 0, "must be greater than 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var config *Config
			if tc.config != "" {
				path := filepath.Join(t.TempDir(), "config.toml")
				require.NoError(t, os.WriteFile(path, []byte(tc.config), 0600))
				var err error
				config, err = readConfigFile(path)
				require.NoError(t, err)
			}
			cmd := &Command{}
			require.NoError(t, cmd.Flags(config).Parse(tc.args))
			require.NoError(t, cmd.cliConfig.loadChain())

			ethConfig, err := cmd.cliConfig.buildEth(nil, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantCall, ethConfig.RPCVMTraceMaxCallMem)
			require.Equal(t, tc.wantTotal, ethConfig.RPCVMTraceMaxMem)
		})
	}
}

func TestHCLConfigVMTraceLimitDefaults(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.hcl")
	const hcl = "gpo {}\nminer {}\ntxpool {}\njsonrpc {\nhttp {}\nws {}\ntimeouts {}\n}\n"
	require.NoError(t, os.WriteFile(path, []byte(hcl), 0600))

	config, err := readConfigFile(path)
	require.NoError(t, err)
	require.Equal(t, uint64(tracers.DefaultVMTraceMaxCallMemBytes), config.JsonRPC.VMTraceMaxCallMem)
	require.Equal(t, uint64(tracers.DefaultVMTraceMaxMemBytes), config.JsonRPC.VMTraceMaxMem)

	ethConfig := &ethconfig.Config{}
	require.NoError(t, config.JsonRPC.applyVMTraceLimits(ethConfig))
	require.Equal(t, uint64(tracers.DefaultVMTraceMaxMemBytes), ethConfig.RPCVMTraceMaxMem)
}
