package ethconfig

import "errors"

// ValidateSequencer checks features that cannot share the public sequence stream.
func (c *Config) ValidateSequencer() error {
	// Consumers can relay private transactions to ordinary producers. Producers
	// publish their complete transaction order before sealing; filtering individual
	// transactions would invalidate the sequence commitment and seal matching.
	if c.SequencerRole == "producer" && (c.AcceptPrivateTx || c.EnablePrivateTx) {
		return errors.New("sequence publishing cannot be combined with private transaction acceptance or relay; disable sequencer.enabled or both accept-private-tx and relay.enable-private-tx")
	}
	return nil
}
