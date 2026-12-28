package eth

import (
	"testing"

	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/p2p/peerpolicy"
	"github.com/stretchr/testify/require"
)

func TestPeerBurstHandlerConfig(t *testing.T) {
	backend := newTestHandlerWithConfig(func(c *handlerConfig) *handlerConfig {
		c.peerReputation = true
		c.peerBurstLimits = peerpolicy.BurstLimits{Requests: 1}
		return c
	})
	defer backend.close()
	tracker := backend.handler.peerPolicy
	require.NotNil(t, tracker)
	tracker.Observe("peer", peerpolicy.Evidence{Family: peerpolicy.Requests, Items: 1 + 64*10 + 1})
	require.Equal(t, uint64(1), tracker.Snapshot("peer").Windows[peerpolicy.RequestVolume.String()])
}

func TestPeerBurstInvalidHandlerConfig(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		handler, err := newHandler(&handlerConfig{peerReputation: enabled, peerBurstLimits: peerpolicy.BurstLimits{Requests: -1}})
		require.ErrorContains(t, err, "peer-request-burst")
		require.Nil(t, handler)
	}
}

func TestPeerBurstDisabledHandler(t *testing.T) {
	tracker, err := newHandlerPeerPolicy(&handlerConfig{})
	require.NoError(t, err)
	require.Nil(t, tracker)
}

func TestPeerBurstInvalidBackendConfig(t *testing.T) {
	cfg := ethconfig.Defaults
	cfg.PeerBurstLimits.Bytes = 1
	backend, err := New(nil, &cfg)
	require.ErrorContains(t, err, "peer-byte-burst")
	require.Nil(t, backend)
}
