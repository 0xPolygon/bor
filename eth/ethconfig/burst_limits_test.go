package ethconfig

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/p2p/peerpolicy"
	"github.com/naoina/toml"
	"github.com/stretchr/testify/require"
)

func TestPeerBurstConfigRoundTrip(t *testing.T) {
	codec := toml.Config{NormFieldName: func(_ reflect.Type, key string) string { return key }, FieldToKey: func(_ reflect.Type, field string) string { return field }}
	cfg := struct{ Eth Config }{Eth: Defaults}
	cfg.Eth.PeerBurstLimits = peerpolicy.BurstLimits{Requests: 300, Gossip: 90, Hashes: 600, Bytes: 128 << 20}
	data, err := codec.Marshal(cfg)
	require.NoError(t, err)
	restored := struct{ Eth Config }{Eth: Defaults}
	require.NoError(t, codec.NewDecoder(bytes.NewReader(data)).Decode(&restored))
	require.Equal(t, cfg.Eth.PeerBurstLimits, restored.Eth.PeerBurstLimits)
	restored = struct{ Eth Config }{Eth: Defaults}
	require.NoError(t, codec.NewDecoder(bytes.NewBufferString("[Eth]\nPeerReputation = false\n")).Decode(&restored))
	require.Equal(t, peerpolicy.DefaultBurstLimits(), restored.Eth.PeerBurstLimits)
}
