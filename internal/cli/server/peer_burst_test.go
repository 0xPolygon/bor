package server

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/ethereum/go-ethereum/p2p/peerpolicy"
	"github.com/stretchr/testify/require"
)

func TestPeerBurstStartup(t *testing.T) {
	custom := peerpolicy.BurstLimits{Requests: 300, Gossip: 90, Hashes: 600, Bytes: 128 << 20}
	const settings = "peer-request-burst = 300\npeer-gossip-burst = 90\npeer-hash-burst = 600\npeer-byte-burst = 134217728\n"
	for _, tc := range []struct {
		name, file, content string
		args                []string
		want                peerpolicy.BurstLimits
	}{
		{"defaults", "", "", nil, peerpolicy.DefaultBurstLimits()},
		{"old-toml", "config.toml", "[p2p]\nmaxpeers=50\n", nil, peerpolicy.DefaultBurstLimits()},
		{"toml", "config.toml", "[p2p]\n" + settings, nil, custom},
		{"flags", "", "", []string{"--peer-request-burst=300", "--peer-gossip-burst=90", "--peer-hash-burst=600", "--peer-byte-burst=134217728"}, custom},
		{"override", "config.toml", "[p2p]\npeer-request-burst=17\n", []string{"--peer-request-burst=300", "--peer-gossip-burst=90", "--peer-hash-burst=600", "--peer-byte-burst=134217728", "--peer-reputation=false"}, custom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var config *Config
			if tc.file != "" {
				path := filepath.Join(t.TempDir(), tc.file)
				require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
				var err error
				config, err = readConfigFile(path)
				require.NoError(t, err)
			}
			cmd := &Command{}
			require.NoError(t, cmd.Flags(config).Parse(tc.args))
			require.NoError(t, cmd.cliConfig.loadChain())
			cfg, err := cmd.cliConfig.buildEth(nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.PeerBurstLimits)
			require.Equal(t, tc.name != "override", cfg.PeerReputation)
		})
	}
}

func TestPeerBurstHCL(t *testing.T) {
	const base = "gpo {}\nminer {}\njsonrpc {\nhttp {}\nws {}\ntimeouts {}\n}\n"
	for _, content := range []string{"", "p2p {}\n", "p2p { peer-request-burst = 300 }\n"} {
		path := filepath.Join(t.TempDir(), "config.hcl")
		require.NoError(t, os.WriteFile(path, []byte(base+content), 0o600))
		cfg, err := readConfigFile(path)
		require.NoError(t, err)
		require.True(t, cfg.P2P.PeerReputation)
		require.True(t, cfg.P2P.PeerIdleEviction)
		want := peerpolicy.DefaultBurstLimits()
		if content == "p2p { peer-request-burst = 300 }\n" {
			want.Requests = 300
		}
		require.Equal(t, want, cfg.P2P.peerBurstLimits())
	}
}

func TestPeerBurstStartupRejectsInvalid(t *testing.T) {
	for _, key := range []string{"peer-request-burst", "peer-gossip-burst", "peer-hash-burst", "peer-byte-burst"} {
		for _, value := range []int{-1, 0, 1<<30 + 1} {
			t.Run(fmt.Sprintf("%s/%d", key, value), func(t *testing.T) {
				cmd := &Command{}
				require.NoError(t, cmd.Flags(nil).Parse([]string{fmt.Sprintf("--%s=%d", key, value)}))
				require.NoError(t, cmd.cliConfig.loadChain())
				_, err := cmd.cliConfig.buildEth(nil, nil)
				require.ErrorContains(t, err, key)
			})
		}
	}
}

func TestPeerBurstTOMLRoundTrip(t *testing.T) {
	cfg := DefaultConfig()
	cfg.P2P.PeerRequestBurst, cfg.P2P.PeerGossipBurst = 300, 90
	cfg.P2P.PeerHashBurst, cfg.P2P.PeerByteBurst = 600, 128<<20
	var buf bytes.Buffer
	require.NoError(t, toml.NewEncoder(&buf).Encode(cfg))
	restored := DefaultConfig()
	_, err := toml.Decode(buf.String(), restored)
	require.NoError(t, err)
	require.Equal(t, cfg.P2P.peerBurstLimits(), restored.P2P.peerBurstLimits())
}
