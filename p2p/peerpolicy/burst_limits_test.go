package peerpolicy

import (
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/stretchr/testify/require"
)

func TestPeerBurstDefaults(t *testing.T) {
	d := DefaultBurstLimits()
	require.Equal(t, BurstLimits{Requests: 128, Gossip: 64, Hashes: 256, Bytes: 64 << 20}, d)
	require.Equal(t, d, (BurstLimits{}).WithDefaults())
	d.Requests = 7
	require.Equal(t, d, (BurstLimits{Requests: 7}).WithDefaults())
	require.Equal(t, d, d.WithDefaults())
	tracker, err := NewWithBurstLimits(new(mclock.Simulated), DefaultBurstLimits())
	require.NoError(t, err)
	require.Equal(t, allowances, tracker.allowances)
}

func TestPeerBurstValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		field    func(*BurstLimits) *int
		min, max int
	}{
		{"peer-request-burst", func(c *BurstLimits) *int { return &c.Requests }, 1, 65536},
		{"peer-gossip-burst", func(c *BurstLimits) *int { return &c.Gossip }, 1, 65536},
		{"peer-hash-burst", func(c *BurstLimits) *int { return &c.Hashes }, 1, 65536},
		{"peer-byte-burst", func(c *BurstLimits) *int { return &c.Bytes }, 20 << 20, 1 << 30},
	} {
		for _, value := range []int{-1, 0, tc.min - 1, tc.min, tc.max, tc.max + 1} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, value), func(t *testing.T) {
				c := DefaultBurstLimits()
				*tc.field(&c) = value
				tracker, err := NewWithBurstLimits(new(mclock.Simulated), c)
				if value < tc.min || value > tc.max {
					require.ErrorContains(t, err, tc.name)
					require.Nil(t, tracker)
				} else {
					require.NoError(t, err)
					require.NotNil(t, tracker)
				}
			})
		}
	}
}

func TestPeerBurstObservationWindows(t *testing.T) {
	limits := BurstLimits{Requests: 1024, Gossip: 512, Hashes: 65536, Bytes: 128 << 20}
	for _, tc := range []struct {
		name         string
		family       Family
		items, bytes uint64
		reason       Reason
	}{
		{"requests", Requests, 1024 + 64*10, 0, RequestVolume},
		{"gossip", Blocks, 512 + 16*10, 0, BlockVolume},
		{"hashes", BlockAnnouncements, 65536 + 64*10, 0, AnnouncementVolume},
		{"gossip-bytes", Blocks, 0, (128 + 16*10) << 20, BlockVolume},
		{"hash-bytes", BlockAnnouncements, 0, (65536 + 64*10) * 64, AnnouncementVolume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker, err := NewWithBurstLimits(new(mclock.Simulated), limits)
			require.NoError(t, err)
			tracker.Observe("peer", Evidence{Family: tc.family, Items: tc.items, Bytes: tc.bytes})
			require.Zero(t, tracker.Snapshot("peer").Risk)
			e := Evidence{Family: tc.family, Items: 1}
			if tc.bytes != 0 {
				e.Items, e.Bytes = 0, 1
			}
			tracker.Observe("peer", e)
			require.Equal(t, uint64(1), tracker.Snapshot("peer").Windows[tc.reason.String()])
			require.Equal(t, allowances, New(new(mclock.Simulated)).allowances)
		})
	}
}
