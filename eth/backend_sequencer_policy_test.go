package eth

import (
	"testing"

	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/stretchr/testify/require"
)

func TestNewRejectsIncompatibleSequencer(t *testing.T) {
	for _, config := range []ethconfig.Config{
		{SequencerRole: "producer", AcceptPrivateTx: true},
		{SequencerRole: "producer", EnablePrivateTx: true},
	} {
		// A nil stack makes any initialization before validation fail the test.
		backend, err := New(nil, &config)
		require.Nil(t, backend)
		require.ErrorContains(t, err, "sequence publishing cannot be combined")
	}
}
