package sequencer

import "slices"

// A window opened at or below a decoded seal is a reopen: the newest
// generation at that height is unsealed again, and only a seal of that same
// height closes it. The helpers clone before changing the set so an earlier
// copy of the read keeps its view.

// noteReopen records an open at n at or below the last decoded seal.
func noteReopen(info *tailInfo, n uint64) {
	if info.sealDecoded && n <= info.lastSealHeight && !slices.Contains(info.reopened, n) {
		info.reopened = append(slices.Clone(info.reopened), n)
	}
}

// closeReopen discharges the reopen at h, the height a seal just closed.
func closeReopen(info *tailInfo, h uint64) {
	if slices.Contains(info.reopened, h) {
		info.reopened = slices.DeleteFunc(slices.Clone(info.reopened), func(r uint64) bool { return r == h })
	}
}

// lowestReopen returns the lowest outstanding reopened height, zero for none.
func (info *tailInfo) lowestReopen() uint64 {
	if len(info.reopened) == 0 {
		return 0
	}

	return slices.Min(info.reopened)
}
