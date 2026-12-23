package ethconfig

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateSequencer(t *testing.T) {
	for _, role := range []string{"", "consumer", "producer"} {
		for _, accept := range []bool{false, true} {
			for _, relay := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/accept=%v/relay=%v", role, accept, relay), func(t *testing.T) {
					config := Config{SequencerRole: role, AcceptPrivateTx: accept, EnablePrivateTx: relay}
					err := config.ValidateSequencer()
					if role == "producer" && (accept || relay) {
						require.ErrorContains(t, err, "sequence publishing cannot be combined")
					} else {
						require.NoError(t, err)
					}
				})
			}
		}
	}
}
