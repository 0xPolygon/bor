package server

import (
	"bytes"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/internal/cli/server/chains"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/miner"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestConfigDefault(t *testing.T) {
	// the default config should work out of the box
	config := DefaultConfig()
	assert.NoError(t, config.loadChain())

	_, err := config.buildNode(log.Root())
	assert.NoError(t, err)

	ethConfig, err := config.buildEth(nil, nil)
	assert.NoError(t, err)
	assertBorDefaultGasPrice(t, ethConfig)
	// The default must match the deadline HTTP requests to Heimdall effectively
	// had while the configured value was being overridden (docs/cli/server.md).
	assert.Equal(t, 30*time.Second, ethConfig.HeimdallTimeout)
}

// assertBorDefaultGasPrice asserts the bor default gas price is set correctly.
func assertBorDefaultGasPrice(t *testing.T, ethConfig *ethconfig.Config) {
	assert.NotNil(t, ethConfig)
	assert.Equal(t, ethConfig.Miner.GasPrice, big.NewInt(params.BorDefaultMinerGasPrice))
}

// TestPrecompileCacheFlagPlumbing pins the --precompile-cache flag's default and
// its propagation into the VM config. The default must be OFF (the flag-gated
// rollout depends on it), and opting in must flow through buildEth into the eth
// config so the widened caches are actually wired — plumbing that is otherwise
// only exercised end-to-end at runtime.
func TestPrecompileCacheFlagPlumbing(t *testing.T) {
	assert.False(t, DefaultConfig().EnablePrecompileCache, "--precompile-cache must default to off")

	config := DefaultConfig()
	config.EnablePrecompileCache = true
	assert.NoError(t, config.loadChain())

	ethConfig, err := config.buildEth(nil, nil)
	assert.NoError(t, err)
	assert.True(t, ethConfig.EnablePrecompileCache, "buildEth must propagate EnablePrecompileCache into the eth config")
}

func TestConfigMerge(t *testing.T) {
	c0 := &Config{
		Chain:    "0",
		Snapshot: true,
		RequiredBlocks: map[string]string{
			"a": "b",
		},
		TxPool: &TxPoolConfig{
			LifeTime: 5 * time.Second,
		},
		P2P: &P2PConfig{
			Discovery: &P2PDiscovery{
				StaticNodes: []string{
					"a",
				},
			},
		},
	}
	c1 := &Config{
		Chain: "1",
		RequiredBlocks: map[string]string{
			"b": "c",
		},
		P2P: &P2PConfig{
			MaxPeers: 10,
			Discovery: &P2PDiscovery{
				StaticNodes: []string{
					"b",
				},
			},
		},
	}

	expected := &Config{
		Chain:    "1",
		Snapshot: false,
		RequiredBlocks: map[string]string{
			"a": "b",
			"b": "c",
		},
		P2P: &P2PConfig{
			MaxPeers: 10,
			Discovery: &P2PDiscovery{
				StaticNodes: []string{
					"b",
				},
			},
		},
	}

	assert.NoError(t, c0.Merge(c1))
	assert.Equal(t, c0, expected)
}

func TestDefaultDatatypeOverride(t *testing.T) {
	t.Parallel()

	// This test is specific to `maxpeers` flag (for now) to check
	// if default datatype value (0 in case of uint64) is overridden.
	c0 := &Config{
		P2P: &P2PConfig{
			MaxPeers: 30,
		},
	}

	c1 := &Config{
		P2P: &P2PConfig{
			MaxPeers: 0,
		},
	}

	expected := &Config{
		P2P: &P2PConfig{
			MaxPeers: 0,
		},
	}

	assert.NoError(t, c0.Merge(c1))
	assert.Equal(t, c0, expected)
}

var dummyEnodeAddr = "enode://0cb82b395094ee4a2915e9714894627de9ed8498fb881cec6db7c65e8b9a5bd7f2f25cc84e71e89d0947e51c76e85d0847de848c7782b13c0255247a6758178c@44.232.55.71:30303"

func TestConfigStaticPeerWarning(t *testing.T) {
	t.Parallel()
	const otherEnodeAddr = "enode://d860a01f9722d78051619d1e2351aba3f43f943f6f00718d1b9baa4101932a1f5011f16bb2b1bb35db20d6fe28fa0bf09636d26a87d31de9ec6203eeedb1f666@127.0.0.1:30303"
	samePeerDifferentAddress := strings.Replace(dummyEnodeAddr, "44.232.55.71:30303", "127.0.0.1:30304", 1)

	for _, tc := range []struct {
		name          string
		static        []string
		trusted       []string
		developer     bool
		wantUntrusted int
	}{
		{name: "no peers"},
		{name: "trusted only", trusted: []string{dummyEnodeAddr}},
		{name: "static only", static: []string{dummyEnodeAddr}, wantUntrusted: 1},
		{name: "multiple untrusted static peers", static: []string{dummyEnodeAddr, otherEnodeAddr}, wantUntrusted: 2},
		{name: "static and trusted", static: []string{dummyEnodeAddr}, trusted: []string{dummyEnodeAddr}},
		{name: "unrelated trusted peer", static: []string{dummyEnodeAddr}, trusted: []string{otherEnodeAddr}, wantUntrusted: 1},
		{name: "partial overlap", static: []string{dummyEnodeAddr, otherEnodeAddr}, trusted: []string{dummyEnodeAddr}, wantUntrusted: 1},
		{name: "all static peers trusted", static: []string{dummyEnodeAddr, otherEnodeAddr}, trusted: []string{otherEnodeAddr, dummyEnodeAddr}},
		{name: "additional trusted peer", static: []string{dummyEnodeAddr}, trusted: []string{dummyEnodeAddr, otherEnodeAddr}},
		{name: "same peer different address", static: []string{dummyEnodeAddr}, trusted: []string{samePeerDifferentAddress}},
		{name: "developer mode", static: []string{dummyEnodeAddr}, developer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var output bytes.Buffer
			logger := log.NewLogger(log.LogfmtHandlerWithLevel(&output, log.LevelWarn))

			config := DefaultConfig()
			config.DataDir = t.TempDir()
			config.Developer.Enabled = tc.developer
			config.P2P.Discovery.StaticNodes = tc.static
			config.P2P.Discovery.TrustedNodes = tc.trusted
			if _, err := config.buildNode(logger); err != nil {
				t.Fatalf("build node: %v", err)
			}

			logs := output.String()
			warned := strings.Contains(logs, "benched or dropped by sync peer-response")
			if wantWarn := tc.wantUntrusted > 0; warned != wantWarn {
				t.Fatalf("static peer warning = %t, want %t; logs: %s", warned, wantWarn, logs)
			}
			if warned && !strings.Contains(logs, fmt.Sprintf("untrusted=%d\n", tc.wantUntrusted)) {
				t.Fatalf("missing untrusted peer count %d; logs: %s", tc.wantUntrusted, logs)
			}
		})
	}
}

func TestConfigBootnodesDefault(t *testing.T) {
	t.Run("EmptyBootnodes", func(t *testing.T) {
		// if no bootnodes are specific, we use the ones from the genesis chain
		config := DefaultConfig()
		assert.NoError(t, config.loadChain())

		cfg, err := config.buildNode(log.Root())
		assert.NoError(t, err)
		assert.NotEmpty(t, cfg.P2P.BootstrapNodes)
	})
	t.Run("NotEmptyBootnodes", func(t *testing.T) {
		// if bootnodes specific, DO NOT load the genesis bootnodes
		config := DefaultConfig()
		config.P2P.Discovery.Bootnodes = []string{dummyEnodeAddr}

		cfg, err := config.buildNode(log.Root())
		assert.NoError(t, err)
		assert.Len(t, cfg.P2P.BootstrapNodes, 1)
	})
}

func TestMakePasswordListFromFile(t *testing.T) {
	t.Parallel()

	t.Run("ReadPasswordFile", func(t *testing.T) {
		t.Parallel()

		result, _ := MakePasswordListFromFile("./testdata/password.txt")
		assert.Equal(t, []string{"test1", "test2"}, result)
	})
}

func TestConfigStateScheme(t *testing.T) {
	config := DefaultConfig()
	config.StateScheme = "path"
	config.GcMode = "archive"

	assert.NoError(t, config.loadChain())

	_, err := config.buildNode(log.Root())
	assert.NoError(t, err)

	_, err = config.buildEth(nil, nil)
	assert.NoError(t, err)
}

func TestSealerTargetGasPercentageConfig(t *testing.T) {
	t.Run("Valid custom value sets BorConfig", func(t *testing.T) {
		testCases := []uint64{1, 50, 65, 100}

		for _, targetVal := range testCases {
			config := DefaultConfig()
			config.Sealer.TargetGasPercentage = targetVal

			assert.NoError(t, config.loadChain())

			_, err := config.buildNode(log.Root())
			assert.NoError(t, err)

			ethConfig, err := config.buildEth(nil, nil)
			assert.NoError(t, err)

			assert.NotNil(t, ethConfig.Genesis.Config.Bor.TargetGasPercentage)
			assert.Equal(t, targetVal, *ethConfig.Genesis.Config.Bor.TargetGasPercentage)
		}
	})

	t.Run("Invalid value >100 returns error", func(t *testing.T) {
		testCases := []uint64{101, 200, 1000}

		for _, invalidVal := range testCases {
			config := DefaultConfig()
			config.Sealer.TargetGasPercentage = invalidVal

			assert.NoError(t, config.loadChain())

			_, err := config.buildNode(log.Root())
			assert.NoError(t, err)

			_, err = config.buildEth(nil, nil)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "miner.targetGasPercentage must be between 1-100")
		}
	})
}

func TestSealerBaseFeeChangeDenominatorConfig(t *testing.T) {
	t.Run("Valid custom value sets BorConfig", func(t *testing.T) {
		testCases := []uint64{1, 8, 16, 32, 64, 128}

		for _, denomVal := range testCases {
			config := DefaultConfig()
			config.Sealer.BaseFeeChangeDenominator = denomVal

			assert.NoError(t, config.loadChain())

			_, err := config.buildNode(log.Root())
			assert.NoError(t, err)

			ethConfig, err := config.buildEth(nil, nil)
			assert.NoError(t, err)

			assert.NotNil(t, ethConfig.Genesis.Config.Bor.BaseFeeChangeDenominator)
			assert.Equal(t, denomVal, *ethConfig.Genesis.Config.Bor.BaseFeeChangeDenominator)
		}
	})
}

func TestSealerBothGasParametersConfig(t *testing.T) {
	t.Run("Both parameters set together", func(t *testing.T) {
		config := DefaultConfig()
		config.Sealer.TargetGasPercentage = 75
		config.Sealer.BaseFeeChangeDenominator = 128

		assert.NoError(t, config.loadChain())

		_, err := config.buildNode(log.Root())
		assert.NoError(t, err)

		ethConfig, err := config.buildEth(nil, nil)
		assert.NoError(t, err)

		assert.NotNil(t, ethConfig.Genesis.Config.Bor.TargetGasPercentage)
		assert.Equal(t, uint64(75), *ethConfig.Genesis.Config.Bor.TargetGasPercentage)

		assert.NotNil(t, ethConfig.Genesis.Config.Bor.BaseFeeChangeDenominator)
		assert.Equal(t, uint64(128), *ethConfig.Genesis.Config.Bor.BaseFeeChangeDenominator)
	})

	t.Run("Only TargetGasPercentage set", func(t *testing.T) {
		config := DefaultConfig()
		config.Sealer.TargetGasPercentage = 80
		config.Sealer.BaseFeeChangeDenominator = 0

		assert.NoError(t, config.loadChain())

		_, err := config.buildNode(log.Root())
		assert.NoError(t, err)

		ethConfig, err := config.buildEth(nil, nil)
		assert.NoError(t, err)

		assert.NotNil(t, ethConfig.Genesis.Config.Bor.TargetGasPercentage)
		assert.Equal(t, uint64(80), *ethConfig.Genesis.Config.Bor.TargetGasPercentage)
	})

	t.Run("Only BaseFeeChangeDenominator set", func(t *testing.T) {
		config := DefaultConfig()
		config.Sealer.TargetGasPercentage = 0
		config.Sealer.BaseFeeChangeDenominator = 256

		assert.NoError(t, config.loadChain())

		_, err := config.buildNode(log.Root())
		assert.NoError(t, err)

		ethConfig, err := config.buildEth(nil, nil)
		assert.NoError(t, err)

		assert.NotNil(t, ethConfig.Genesis.Config.Bor.BaseFeeChangeDenominator)
		assert.Equal(t, uint64(256), *ethConfig.Genesis.Config.Bor.BaseFeeChangeDenominator)
	})

	t.Run("Invalid TargetGasPercentage with valid BaseFeeChangeDenominator", func(t *testing.T) {
		config := DefaultConfig()
		config.Sealer.TargetGasPercentage = 150
		config.Sealer.BaseFeeChangeDenominator = 64

		assert.NoError(t, config.loadChain())

		_, err := config.buildNode(log.Root())
		assert.NoError(t, err)

		_, err = config.buildEth(nil, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetGasPercentage must be between 1-100")
	})
}

// TestParseByteSize tests the parseByteSize helper function for parsing
// human-readable byte size strings (e.g., "500KB", "5MB", "1GB").
func TestParseByteSize(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected int64
		wantErr  bool
	}{
		// Valid inputs with different suffixes
		{"bytes", "1024B", 1024, false},
		{"kilobytes", "500KB", 500 * 1024, false},
		{"megabytes", "5MB", 5 * 1024 * 1024, false},
		{"gigabytes", "1GB", 1 * 1024 * 1024 * 1024, false},

		// Case insensitivity
		{"lowercase kb", "500kb", 500 * 1024, false},
		{"lowercase mb", "5mb", 5 * 1024 * 1024, false},
		{"mixed case", "5Mb", 5 * 1024 * 1024, false},

		// No suffix (assumes bytes)
		{"no suffix", "1024", 1024, false},

		// Zero and empty
		{"zero string", "0", 0, false},
		{"empty string", "", 0, false},

		// Whitespace handling
		{"leading space", "  500KB", 500 * 1024, false},
		{"trailing space", "500KB  ", 500 * 1024, false},
		{"space before suffix", "500 KB", 500 * 1024, false},

		// Invalid inputs
		{"invalid suffix", "500XB", 0, true},
		{"non-numeric", "abcMB", 0, true},
		{"float", "5.5MB", 0, true},

		// Note: negative values are technically parsed by ParseInt,
		// but produce negative results which are invalid for byte sizes.
		// The calling code should validate the result is non-negative.
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseByteSize(tt.input)
			if tt.wantErr {
				assert.Error(t, err, "expected error for input: %s", tt.input)
			} else {
				assert.NoError(t, err, "unexpected error for input: %s", tt.input)
				assert.Equal(t, tt.expected, result, "unexpected result for input: %s", tt.input)
			}
		})
	}
}

// TestPreloadRateLimitConfig tests the preload rate limit configuration parsing.
func TestPreloadRateLimitConfig(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected int64
	}{
		{"empty string defaults to 1MB/s", "", 1024 * 1024},
		{"explicit 1MB", "1MB", 1024 * 1024},
		{"unlimited (0)", "0", 0},
		{"invalid falls back to 1MB/s", "invalid", 1024 * 1024},
		{"500KB", "500KB", 500 * 1024},
		{"2MB", "2MB", 2 * 1024 * 1024},
		{"lowercase 100kb", "100kb", 100 * 1024},
		{"lowercase 10mb", "10mb", 10 * 1024 * 1024},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultConfig()
			config.Cache.PreloadRateLimit = tt.input

			assert.NoError(t, config.loadChain())

			ethConfig, err := config.buildEth(nil, nil)
			assert.NoError(t, err)

			assert.Equal(t, tt.expected, ethConfig.PreloadRateLimit, "input: %s", tt.input)
		})
	}
}

// TestSealerDynamicTargetGasConfig tests the EnableDynamicTargetGas feature validation
// and BorConfig wiring introduced in buildEth.
func TestSealerDynamicTargetGasConfig(t *testing.T) {
	// validDynamicTargetGasConfig returns a baseline config with all required fields
	// set to valid values for EnableDynamicTargetGas.
	validDynamicTargetGasConfig := func() *Config {
		config := DefaultConfig()
		config.Sealer.EnableDynamicTargetGas = true
		config.Sealer.TargetGasMinPercentage = 50    // 50% floor
		config.Sealer.TargetGasMaxPercentage = 80    // 80% ceiling
		config.Sealer.TargetBaseFee = 25_000_000_000 // 25 gwei
		config.Sealer.BaseFeeBuffer = 10_000_000_000 // 10 gwei buffer
		return config
	}

	buildConfig := func(t *testing.T, config *Config) (*ethconfig.Config, error) {
		t.Helper()
		assert.NoError(t, config.loadChain())
		_, err := config.buildNode(log.Root())
		assert.NoError(t, err)
		return config.buildEth(nil, nil)
	}

	t.Run("MutualExclusivity_ReturnsError", func(t *testing.T) {
		config := DefaultConfig()
		config.Sealer.EnableDynamicGasLimit = true
		config.Sealer.EnableDynamicTargetGas = true

		assert.NoError(t, config.loadChain())
		_, err := config.buildNode(log.Root())
		assert.NoError(t, err)
		_, err = config.buildEth(nil, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "mutually exclusive")
	})

	t.Run("TargetGasMinPercentage_Zero_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		config.Sealer.TargetGasMinPercentage = 0

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetGasMinPercentage (0) must be between 1-100")
	})

	t.Run("TargetGasMinPercentage_OutOfRange_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		config.Sealer.TargetGasMinPercentage = 101

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetGasMinPercentage (101) must be between 1-100")
	})

	t.Run("TargetGasMaxPercentage_Zero_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		config.Sealer.TargetGasMaxPercentage = 0

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetGasMaxPercentage (0) must be between 1-100")
	})

	t.Run("TargetGasMaxPercentage_OutOfRange_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		config.Sealer.TargetGasMaxPercentage = 101

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetGasMaxPercentage (101) must be between 1-100")
	})

	t.Run("TargetGasMinPercentage_EqualTo_TargetGasMaxPercentage_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		config.Sealer.TargetGasMinPercentage = 65
		config.Sealer.TargetGasMaxPercentage = 65

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetGasMinPercentage (65) must be less than miner.targetGasMaxPercentage (65)")
	})

	t.Run("TargetGasMinPercentage_GreaterThan_TargetGasMaxPercentage_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		config.Sealer.TargetGasMinPercentage = 80
		config.Sealer.TargetGasMaxPercentage = 50

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetGasMinPercentage (80) must be less than miner.targetGasMaxPercentage (50)")
	})

	t.Run("TargetGasPercentage_OutsideDynamicRange_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig() // min=50, max=80
		config.Sealer.TargetGasPercentage = 90  // outside [50, 80]

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.target-gas-percentage (90) must be between")
	})

	t.Run("TargetGasPercentage_WithinDynamicRange_NoError", func(t *testing.T) {
		config := validDynamicTargetGasConfig() // min=50, max=80
		config.Sealer.TargetGasPercentage = 65  // within [50, 80]

		_, err := buildConfig(t, config)
		assert.NoError(t, err)
	})

	t.Run("ImplicitDefault65_OutsideDynamicRange_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		// default 65% falls below min=70
		config.Sealer.TargetGasMinPercentage = 70
		config.Sealer.TargetGasMaxPercentage = 90
		// TargetGasPercentage left at 0 (not set) → implicit default 65 < 70

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "default target gas percentage (65) falls outside")
	})

	t.Run("TargetBaseFee_Zero_ReturnsError", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		config.Sealer.TargetBaseFee = 0
		config.Sealer.BaseFeeBuffer = 0

		_, err := buildConfig(t, config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetBaseFee must be greater than 0 when dynamic target gas is enabled")
	})

	t.Run("BaseFeeBuffer_GTE_TargetBaseFee_WarnsOnly", func(t *testing.T) {
		config := validDynamicTargetGasConfig()
		// Buffer equal to TargetBaseFee → lower bound clamps to 0, only a warning emitted
		config.Sealer.BaseFeeBuffer = config.Sealer.TargetBaseFee

		_, err := buildConfig(t, config)
		assert.NoError(t, err)
	})

	t.Run("ValidConfig_WiresBorConfig", func(t *testing.T) {
		config := validDynamicTargetGasConfig()

		ethConfig, err := buildConfig(t, config)
		assert.NoError(t, err)

		bor := ethConfig.Genesis.Config.Bor
		assert.NotNil(t, bor.EnableDynamicTargetGas)
		assert.True(t, *bor.EnableDynamicTargetGas)
		assert.NotNil(t, bor.TargetGasMinPercentage)
		assert.Equal(t, uint64(50), *bor.TargetGasMinPercentage)
		assert.NotNil(t, bor.TargetGasMaxPercentage)
		assert.Equal(t, uint64(80), *bor.TargetGasMaxPercentage)
		assert.NotNil(t, bor.TargetBaseFee)
		assert.Equal(t, uint64(25_000_000_000), *bor.TargetBaseFee)
		assert.NotNil(t, bor.BaseFeeBuffer)
		assert.Equal(t, uint64(10_000_000_000), *bor.BaseFeeBuffer)
	})

	t.Run("BothDisabled_NoError", func(t *testing.T) {
		config := DefaultConfig()
		// Both EnableDynamicGasLimit and EnableDynamicTargetGas default to false

		_, err := buildConfig(t, config)
		assert.NoError(t, err)
	})
}

// TestDeveloperModeGasParameters tests the developer mode specific code path
// for setting TargetGasPercentage and BaseFeeChangeDenominator (lines 1293-1304 in config.go).
// The default config uses mainnet which has Bor config, so these tests actually execute lines 1293-1304.
func TestDeveloperModeGasParameters(t *testing.T) {
	t.Run("Scenario 1: Both TargetGasPercentage > 0 AND BaseFeeChangeDenominator > 0", func(t *testing.T) {
		// Tests lines 1295-1300 AND 1301-1303 both execute
		config := DefaultConfig()
		config.Developer.Enabled = true
		config.Developer.Period = 0
		config.Sealer.TargetGasPercentage = 75       // > 0, so line 1295 true
		config.Sealer.BaseFeeChangeDenominator = 128 // > 0, so line 1301 true

		server, err := CreateMockServer(config)
		assert.NoError(t, err)
		defer CloseMockServer(server)

		// Mainnet config has Bor, so lines 1295-1303 execute and set both values
		chainConfig := server.backend.BlockChain().GetChainConfig()
		assert.NotNil(t, chainConfig.Bor)
		assert.NotNil(t, chainConfig.Bor.TargetGasPercentage)
		assert.Equal(t, uint64(75), *chainConfig.Bor.TargetGasPercentage)
		assert.NotNil(t, chainConfig.Bor.BaseFeeChangeDenominator)
		assert.Equal(t, uint64(128), *chainConfig.Bor.BaseFeeChangeDenominator)
	})

	t.Run("Scenario 2: Only TargetGasPercentage > 0, BaseFeeChangeDenominator == 0", func(t *testing.T) {
		// Tests line 1295 true (executes), line 1301 false (skips)
		config := DefaultConfig()
		config.Developer.Enabled = true
		config.Developer.Period = 0
		config.Sealer.TargetGasPercentage = 80     // > 0, so line 1295 true
		config.Sealer.BaseFeeChangeDenominator = 0 // == 0, so line 1301 false

		server, err := CreateMockServer(config)
		assert.NoError(t, err)
		defer CloseMockServer(server)

		chainConfig := server.backend.BlockChain().GetChainConfig()
		assert.NotNil(t, chainConfig.Bor)
		// Line 1299 sets TargetGasPercentage
		assert.NotNil(t, chainConfig.Bor.TargetGasPercentage)
		assert.Equal(t, uint64(80), *chainConfig.Bor.TargetGasPercentage)
		// Line 1301 condition is false, so BaseFeeChangeDenominator uses default from chain
		// (not nil, but not set by our config)
	})

	t.Run("Scenario 3: TargetGasPercentage == 0, only BaseFeeChangeDenominator > 0", func(t *testing.T) {
		// Tests line 1295 false (skips), line 1301 true (executes)
		config := DefaultConfig()
		config.Developer.Enabled = true
		config.Developer.Period = 0
		config.Sealer.TargetGasPercentage = 0       // == 0, so line 1295 false
		config.Sealer.BaseFeeChangeDenominator = 64 // > 0, so line 1301 true

		server, err := CreateMockServer(config)
		assert.NoError(t, err)
		defer CloseMockServer(server)

		chainConfig := server.backend.BlockChain().GetChainConfig()
		assert.NotNil(t, chainConfig.Bor)
		// Line 1295 condition is false, so TargetGasPercentage uses default from chain
		// Line 1302 sets BaseFeeChangeDenominator
		assert.NotNil(t, chainConfig.Bor.BaseFeeChangeDenominator)
		assert.Equal(t, uint64(64), *chainConfig.Bor.BaseFeeChangeDenominator)
	})

	t.Run("Validation: TargetGasPercentage > 100 fails", func(t *testing.T) {
		// Tests line 1296-1298 validation executes and returns error
		config := DefaultConfig()
		config.Developer.Enabled = true
		config.Developer.Period = 0
		config.Sealer.TargetGasPercentage = 150 // Invalid value

		// With mainnet Bor config, validation at line 1296-1298 executes and returns error
		_, err := CreateMockServer(config)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "miner.targetGasPercentage must be between 1-100")
	})
}

func TestPollingFilterLimitsConfig(t *testing.T) {
	config := DefaultConfig()
	assert.NoError(t, config.loadChain())

	ethConfig, err := config.buildEth(nil, nil)
	assert.NoError(t, err)
	assert.Equal(t, ethconfig.Defaults.FilterMaxCount, ethConfig.FilterMaxCount)
	assert.Equal(t, ethconfig.Defaults.FilterMaxItems, ethConfig.FilterMaxItems)
	assert.Equal(t, ethconfig.Defaults.FilterMaxBufferBytes, ethConfig.FilterMaxBufferBytes)

	config.JsonRPC.MaxFilters, config.JsonRPC.MaxFilterItems, config.JsonRPC.MaxFilterBuffer = 7, 8, 9
	ethConfig, err = config.buildEth(nil, nil)
	assert.NoError(t, err)
	assert.Equal(t, 7, ethConfig.FilterMaxCount)
	assert.Equal(t, 8, ethConfig.FilterMaxItems)
	assert.Equal(t, uint64(9<<20), ethConfig.FilterMaxBufferBytes)

	for name, set := range map[string]func(*Config){
		"filters":         func(c *Config) { c.JsonRPC.MaxFilters = 0 },
		"negative":        func(c *Config) { c.JsonRPC.MaxFilterItems = -1 },
		"items":           func(c *Config) { c.JsonRPC.MaxFilterItems = 0 },
		"buffer":          func(c *Config) { c.JsonRPC.MaxFilterBuffer = 0 },
		"buffer overflow": func(c *Config) { c.JsonRPC.MaxFilterBuffer = math.MaxUint64 },
	} {
		t.Run(name, func(t *testing.T) {
			config := DefaultConfig()
			assert.NoError(t, config.loadChain())
			set(config)

			_, err := config.buildEth(nil, nil)
			assert.Error(t, err)
		})
	}
}

func TestPollingFilterBufferTooLarge(t *testing.T) {
	config := DefaultConfig()
	assert.NoError(t, config.loadChain())
	config.JsonRPC.MaxFilterBuffer = math.MaxUint64

	_, err := config.buildEth(nil, nil)
	assert.ErrorContains(t, err, "too large")
}

func TestPollingFilterLimitsHCL(t *testing.T) {
	// read loads an HCL file with the given jsonrpc settings. The blocks the loader
	// dereferences are always present, as in a dumped config.
	read := func(t *testing.T, rpc string) *JsonRPCConfig {
		t.Helper()

		content := "gpo {\n}\np2p {\n}\njsonrpc {\n" + rpc + "  timeouts {\n  }\n  ws {\n  }\n  http {\n  }\n}\n"
		path := filepath.Join(t.TempDir(), "config.hcl")
		assert.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		config, err := readConfigFile(path)
		assert.NoError(t, err)

		return config.JsonRPC
	}

	defaults := DefaultConfig().JsonRPC

	t.Run("omitted settings keep the defaults", func(t *testing.T) {
		rpc := read(t, "  logquerylimit = 5\n")
		assert.Equal(t, defaults.MaxFilters, rpc.MaxFilters)
		assert.Equal(t, defaults.MaxFilterItems, rpc.MaxFilterItems)
		assert.Equal(t, defaults.MaxFilterBuffer, rpc.MaxFilterBuffer)
	})

	t.Run("explicit values are kept", func(t *testing.T) {
		rpc := read(t, "  maxfilters = 7\n  maxfilteritems = 8\n  maxfilterbuffer = 9\n")
		assert.Equal(t, 7, rpc.MaxFilters)
		assert.Equal(t, 8, rpc.MaxFilterItems)
		assert.Equal(t, uint64(9), rpc.MaxFilterBuffer)
	})

	t.Run("explicit zero is kept for validation to reject", func(t *testing.T) {
		assert.Equal(t, 0, read(t, "  maxfilters = 0\n").MaxFilters)
	})
}

func TestPollingFilterBufferBoundary(t *testing.T) {
	const largest = math.MaxUint64 >> 20 // the largest size in MiB that fits in bytes

	config := DefaultConfig()
	assert.NoError(t, config.loadChain())

	config.JsonRPC.MaxFilterBuffer = largest

	ethConfig, err := config.buildEth(nil, nil)
	assert.NoError(t, err)
	assert.Equal(t, uint64(largest)<<20, ethConfig.FilterMaxBufferBytes)

	config.JsonRPC.MaxFilterBuffer = largest + 1

	_, err = config.buildEth(nil, nil)
	assert.Error(t, err)
}

func TestPollingFilterLimitFlags(t *testing.T) {
	c := &Command{}
	flags := c.Flags(nil)

	assert.NoError(t, flags.Parse([]string{"--rpc.maxfilters", "7", "--rpc.maxfilteritems", "8", "--rpc.maxfilterbuffer", "9"}))
	assert.Equal(t, 7, c.cliConfig.JsonRPC.MaxFilters)
	assert.Equal(t, 8, c.cliConfig.JsonRPC.MaxFilterItems)
	assert.Equal(t, uint64(9), c.cliConfig.JsonRPC.MaxFilterBuffer)
}

func TestSequencerConfigValidation(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr bool
		role    string
	}{
		{
			name:   "disabled sequencer builds",
			mutate: func(c *Config) {},
		},
		// Per-field endpoint validation is the sequencerSettings table's
		// job (sequencer_flags_test.go); this case pins that a settings
		// error fails the whole build.
		{
			name: "producer without publisher endpoint fails the build",
			mutate: func(c *Config) {
				c.Sealer.Enabled = true
				c.Sequencer = &SequencerConfig{Enabled: true, ConsumerEndpoint: "localhost:9550"}
			},
			wantErr: true,
		},
		{
			name: "consumer needs only the consumer endpoint",
			mutate: func(c *Config) {
				c.Sequencer = &SequencerConfig{Enabled: true, ConsumerEndpoint: "localhost:9550"}
			},
			role: "consumer",
		},
		{
			name: "enabled on a sealing node publishes",
			mutate: func(c *Config) {
				c.Sealer.Enabled = true
				c.Sequencer = &SequencerConfig{
					Enabled:           true,
					PublisherEndpoint: "localhost:9550",
					ConsumerEndpoint:  "localhost:9551",
					Poll:              time.Second,
				}
			},
			role: "producer",
		},
		{
			name: "enabled on a non-sealing node consumes",
			mutate: func(c *Config) {
				c.Sequencer = &SequencerConfig{
					Enabled:           true,
					PublisherEndpoint: "localhost:9550",
					ConsumerEndpoint:  "localhost:9551",
					Poll:              time.Second,
				}
			},
			role: "consumer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := DefaultConfig()
			tc.mutate(config)

			assert.NoError(t, config.loadChain())

			ethConfig, err := config.buildEth(nil, nil)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Nil(t, ethConfig)

				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tc.role, ethConfig.SequencerRole)
		})
	}
}

func TestConfigFilteredAddresses(t *testing.T) {
	dir := t.TempDir()
	addrFile := filepath.Join(dir, "filtered.txt")
	assert.NoError(t, os.WriteFile(addrFile, []byte("0x1111111111111111111111111111111111111111\n"), 0o644))
	emptyFile := filepath.Join(dir, "empty.txt")
	assert.NoError(t, os.WriteFile(emptyFile, []byte("\n"), 0o644))
	invalidFile := filepath.Join(dir, "invalid.txt")
	assert.NoError(t, os.WriteFile(invalidFile, []byte("garbage\n"), 0o644))

	tests := []struct {
		name   string
		reload string
		want   time.Duration
	}{
		{"default", "", time.Minute},
		{"custom", `filter-reload = "30s"`, 30 * time.Second},
		{"disabled", `filter-reload = "0s"`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgFile := filepath.Join(t.TempDir(), "config.toml")
			body := fmt.Sprintf("[txpool]\n  filtered-addresses = %q\n  %s\n", addrFile, tt.reload)
			assert.NoError(t, os.WriteFile(cfgFile, []byte(body), 0o644))

			config, err := readConfigFile(cfgFile)
			assert.NoError(t, err)
			assert.NoError(t, config.loadChain())

			ethConfig, err := config.buildEth(nil, nil)
			assert.NoError(t, err)
			assert.Equal(t, addrFile, ethConfig.TxPool.FilteredAddressesFile)
			assert.Equal(t, tt.want, ethConfig.TxPool.FilterReload)
			assert.Len(t, ethConfig.TxPool.FilteredAddresses, 1)
		})
	}

	invalid := []struct {
		name string
		set  func(*TxPoolConfig)
		want string
	}{
		{"unreadable file", func(c *TxPoolConfig) { c.FilteredAddressesFile = dir }, "failed to load filtered addresses"},
		{"missing file", func(c *TxPoolConfig) { c.FilteredAddressesFile = filepath.Join(dir, "missing.txt") }, "failed to load filtered addresses"},
		{"empty file", func(c *TxPoolConfig) { c.FilteredAddressesFile = emptyFile }, "no entries"},
		{"invalid file", func(c *TxPoolConfig) { c.FilteredAddressesFile = invalidFile }, `invalid address "garbage" on line 1`},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultConfig()
			assert.NoError(t, config.loadChain())
			tt.set(config.TxPool)

			_, err := config.buildEth(nil, nil)
			assert.ErrorContains(t, err, tt.want)
		})
	}

	t.Run("flags", func(t *testing.T) {
		var c Command
		assert.NoError(t, c.extractFlags([]string{"--txpool.filter-reload", "5s", "--txpool.filtered-addresses", addrFile}))
		assert.Equal(t, 5*time.Second, c.config.TxPool.FilterReload)
		assert.Equal(t, addrFile, c.config.TxPool.FilteredAddressesFile)
	})

	hcl := []struct {
		name   string
		txpool string
		want   time.Duration
	}{
		{"hcl omitted", fmt.Sprintf("txpool {\n  filtered-addresses = %q\n}\n", addrFile), time.Minute},
		{"hcl custom", fmt.Sprintf("txpool {\n  filtered-addresses = %q\n  filter-reload = \"30s\"\n}\n", addrFile), 30 * time.Second},
		{"hcl disabled", fmt.Sprintf("txpool {\n  filtered-addresses = %q\n  filter-reload = \"0s\"\n}\n", addrFile), 0},
	}
	for _, tt := range hcl {
		t.Run(tt.name, func(t *testing.T) {
			const base = "gpo {}\nminer {}\njsonrpc {\nhttp {}\nws {}\ntimeouts {}\n}\n"
			cfgFile := filepath.Join(t.TempDir(), "config.hcl")
			assert.NoError(t, os.WriteFile(cfgFile, []byte(base+tt.txpool), 0o644))

			config, err := readConfigFile(cfgFile)
			assert.NoError(t, err)
			assert.Equal(t, tt.want, config.TxPool.FilterReload)
			assert.Equal(t, addrFile, config.TxPool.FilteredAddressesFile)
		})
	}
}

// TestBaseFeeFloorConfig tests the miner.baseFeeFloor and txpool.basefeefloor wiring.
func TestBaseFeeFloorConfig(t *testing.T) {
	build := func(t *testing.T, config *Config) *ethconfig.Config {
		t.Helper()
		assert.NoError(t, config.loadChain())
		_, err := config.buildNode(log.Root())
		assert.NoError(t, err)
		ethConfig, err := config.buildEth(nil, nil)
		assert.NoError(t, err)
		return ethConfig
	}

	t.Run("DisabledByDefault", func(t *testing.T) {
		config := DefaultConfig()
		assert.Equal(t, uint64(0), config.Sealer.BaseFeeFloor)
		ethConfig := build(t, config)
		assert.Nil(t, ethConfig.Genesis.Config.Bor.BaseFeeFloor)
		assert.False(t, ethConfig.TxPool.BaseFeeFloor)
		assert.Equal(t, miner.DefaultConfig.TargetBaseFee, ethConfig.Miner.TargetBaseFee)
	})

	// The floor is also the target base fee, even when miner.targetBaseFee
	// keeps its 500 gwei default.
	t.Run("FloorIsTargetBaseFee", func(t *testing.T) {
		config := DefaultConfig()
		config.Sealer.BaseFeeFloor = 250_000_000_000
		config.TxPool.BaseFeeFloor = true
		ethConfig := build(t, config)
		assert.True(t, *ethConfig.Genesis.Config.Bor.BaseFeeFloor)
		assert.Equal(t, uint64(250_000_000_000), *ethConfig.Genesis.Config.Bor.TargetBaseFee)
		assert.True(t, ethConfig.TxPool.BaseFeeFloor)
		// The miner (dynamic gas limit) must use the same target as the Bor config.
		assert.Equal(t, uint64(250_000_000_000), ethConfig.Miner.TargetBaseFee)
	})

	// With the dynamic gas limit on and a floor below targetBaseFee - buffer,
	// the miner must still target the floor, or the gas limit stays pinned at
	// GasLimitMin while the fee rests at the floor.
	t.Run("DynamicGasLimitUsesFloor", func(t *testing.T) {
		config := DefaultConfig()
		config.Sealer.EnableDynamicGasLimit = true
		config.Sealer.BaseFeeFloor = 100_000_000_000
		ethConfig := build(t, config)
		assert.Equal(t, uint64(100_000_000_000), ethConfig.Miner.TargetBaseFee)
		assert.Equal(t, *ethConfig.Genesis.Config.Bor.TargetBaseFee, ethConfig.Miner.TargetBaseFee)
	})

	t.Run("Flag", func(t *testing.T) {
		var c Command
		assert.NoError(t, c.extractFlags([]string{"--miner.baseFeeFloor", "300000000000", "--txpool.basefeefloor"}))
		assert.Equal(t, uint64(300_000_000_000), c.config.Sealer.BaseFeeFloor)
		assert.True(t, c.config.TxPool.BaseFeeFloor)
	})

	// chains.GetChain returns a shared preset: a floor-enabled configuration
	// must not leak its floor or target into a later one in the same process,
	// and two enabled configurations must keep their own floor.
	t.Run("NoLeakBetweenConfigs", func(t *testing.T) {
		enabled := DefaultConfig()
		enabled.Sealer.BaseFeeFloor = 250_000_000_000
		first := build(t, enabled)

		disabled := build(t, DefaultConfig())
		assert.Nil(t, disabled.Genesis.Config.Bor.BaseFeeFloor)
		assert.Nil(t, disabled.Genesis.Config.Bor.TargetBaseFee)

		other := DefaultConfig()
		other.Sealer.BaseFeeFloor = 300_000_000_000
		second := build(t, other)
		assert.Equal(t, uint64(300_000_000_000), *second.Genesis.Config.Bor.TargetBaseFee)
		assert.Equal(t, uint64(250_000_000_000), *first.Genesis.Config.Bor.TargetBaseFee)

		preset, err := chains.GetChain(DefaultConfig().Chain)
		assert.NoError(t, err)
		assert.Nil(t, preset.Genesis.Config.Bor.BaseFeeFloor)
	})
}

func TestHealthMaxHeadAgeConfig(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[health]\nmax_head_age = \"12s\"\ncritical_returns_503 = true\n"), 0o600))

	cfg, err := readConfigFile(path)
	require.NoError(t, err)
	require.Equal(t, 12*time.Second, cfg.Health.MaxHeadAge)
	require.Empty(t, cfg.Health.MaxHeadAgeRaw)
	require.True(t, cfg.Health.CriticalReturns503)
}

// TestHealthMaxHeadAgeConfig_NoHealthBlock covers HCL configs, which leave Health nil
// when the [health] block is absent.
func TestHealthMaxHeadAgeConfig_NoHealthBlock(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		JsonRPC: &JsonRPCConfig{HttpTimeout: &HttpTimeouts{}, Ws: &APIConfig{}, Http: &APIConfig{}},
		Sealer:  &SealerConfig{},
		TxPool:  &TxPoolConfig{},
		Cache:   &CacheConfig{},
		P2P:     &P2PConfig{},
	}
	require.NoError(t, cfg.fillTimeDurations())
	require.Nil(t, cfg.Health)
}

func TestHealthMaxHeadAgeConfig_Invalid(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[health]\nmax_head_age = \"soon\"\n"), 0o600))

	_, err := readConfigFile(path)
	require.ErrorContains(t, err, "health.max_head_age")
}

func TestHealthHeadAgeFlags(t *testing.T) {
	t.Parallel()

	require.Zero(t, DefaultConfig().Health.MaxHeadAge, "health.max-head-age must default to disabled")
	require.False(t, DefaultConfig().Health.CriticalReturns503, "health.critical-returns-503 must default to off")

	var c Command
	require.NoError(t, c.extractFlags([]string{"--health.max-head-age", "7s", "--health.critical-returns-503"}))
	require.Equal(t, 7*time.Second, c.config.Health.MaxHeadAge)
	require.True(t, c.config.Health.CriticalReturns503)
}

func TestConfigResponseLimits(t *testing.T) {
	t.Parallel()

	var defaults Command
	require.NoError(t, defaults.extractFlags(nil))
	require.Equal(t, rpc.DefaultUnwrittenResponseMaxSize, defaults.config.UnwrittenResponseMaxSize)
	require.Equal(t, rpc.DefaultConnPendingWriteLimit, defaults.config.ConnPendingWriteLimit)
	require.Equal(t, rpc.DefaultConnPendingWriteMaxSize, defaults.config.ConnPendingWriteMaxSize)

	file := filepath.Join(t.TempDir(), "config.toml")
	toml := "\"rpc.unwritten-response-max-size\" = 1024\n\"rpc.conn-pending-write-limit\" = 8\n\"rpc.conn-pending-write-max-size\" = 0\n"
	require.NoError(t, os.WriteFile(file, []byte(toml), 0o600))

	var c Command
	require.NoError(t, c.extractFlags([]string{"--config", file, "--rpc.conn-pending-write-limit", "16"}))
	require.Equal(t, 1024, c.config.UnwrittenResponseMaxSize)
	require.Equal(t, 16, c.config.ConnPendingWriteLimit)
	require.Equal(t, 0, c.config.ConnPendingWriteMaxSize)

	cfg, err := c.config.buildNode(log.Root())
	require.NoError(t, err)
	require.Equal(t, 1024, cfg.UnwrittenResponseMaxSize)
	require.Equal(t, 16, cfg.ConnPendingWriteLimit)
	require.Equal(t, 0, cfg.ConnPendingWriteMaxSize)
}

func TestHCLConfigResponseLimitDefaults(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "config.hcl")
	const hcl = "gpo {}\nminer {}\ntxpool {}\njsonrpc {\nhttp {}\nws {}\ntimeouts {}\n}\n"
	require.NoError(t, os.WriteFile(file, []byte(hcl), 0o600))

	config, err := readConfigFile(file)
	require.NoError(t, err)
	require.Equal(t, rpc.DefaultUnwrittenResponseMaxSize, config.UnwrittenResponseMaxSize)
	require.Equal(t, rpc.DefaultConnPendingWriteLimit, config.ConnPendingWriteLimit)
	require.Equal(t, rpc.DefaultConnPendingWriteMaxSize, config.ConnPendingWriteMaxSize)
}
