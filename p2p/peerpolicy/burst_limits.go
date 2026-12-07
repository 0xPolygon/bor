package peerpolicy

import (
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common/mclock"
)

const (
	DefaultRequestBurst = 128
	DefaultGossipBurst  = 64
	DefaultHashBurst    = 256
	DefaultByteBurst    = 64 << 20
	RequestRate         = 64
	GossipRate          = 16
	HashRate            = 64
	ByteRate            = 16 << 20
)

type BurstLimits struct {
	Requests int
	Gossip   int
	Hashes   int
	Bytes    int
}

func DefaultBurstLimits() BurstLimits {
	return BurstLimits{Requests: DefaultRequestBurst, Gossip: DefaultGossipBurst, Hashes: DefaultHashBurst, Bytes: DefaultByteBurst}
}

// WithDefaults preserves programmatic configurations that omit individual limits.
func (c BurstLimits) WithDefaults() BurstLimits {
	if c.Requests == 0 {
		c.Requests = DefaultRequestBurst
	}
	if c.Gossip == 0 {
		c.Gossip = DefaultGossipBurst
	}
	if c.Hashes == 0 {
		c.Hashes = DefaultHashBurst
	}
	if c.Bytes == 0 {
		c.Bytes = DefaultByteBurst
	}
	return c
}

func (c BurstLimits) Validate() error {
	for _, limit := range []struct {
		name            string
		value, min, max int
	}{
		{"peer-request-burst", c.Requests, 1, 65536},
		{"peer-gossip-burst", c.Gossip, 1, 65536},
		{"peer-hash-burst", c.Hashes, 1, 65536},
		// Half the byte burst is reserved for queued replies, including a full 10 MiB response.
		{"peer-byte-burst", c.Bytes, 20 << 20, 1 << 30},
	} {
		if limit.value < limit.min || limit.value > limit.max {
			return fmt.Errorf("%s must be between %d and %d", limit.name, limit.min, limit.max)
		}
	}
	return nil
}

func NewWithBurstLimits(clock mclock.Clock, limits BurstLimits) (*Tracker, error) {
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	t := New(clock)
	seconds := uint64(windowWidth / time.Second)
	t.allowances[BlockAnnouncements].items = uint64(limits.Hashes) + HashRate*seconds
	// Include encoding overhead when larger hash bursts exceed the provisional byte profile.
	t.allowances[BlockAnnouncements].bytes = max(t.allowances[BlockAnnouncements].bytes, t.allowances[BlockAnnouncements].items*64)
	t.allowances[Blocks].items = uint64(limits.Gossip) + GossipRate*seconds
	t.allowances[Blocks].bytes = uint64(limits.Bytes) + ByteRate*seconds
	t.allowances[Requests].items = uint64(limits.Requests) + RequestRate*seconds
	return t, nil
}
