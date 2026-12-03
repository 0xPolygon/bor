package vm

import (
	"math/rand"
	"testing"

	"github.com/holiman/uint256"
)

func randWord(r *rand.Rand, full bool) uint256.Int {
	var z uint256.Int
	for i := range z {
		z[i] = r.Uint64()
	}
	if !full {
		z[3] = 0
	}

	return z
}

// The counted path and the off arm must give the stock result, and count
// hits, misses, narrow moduli and off calls exactly.
func TestShadowMulmodCountersAndOffArm(t *testing.T) {
	r := rand.New(rand.NewSource(1))

	for _, off := range []bool{false, true} {
		c := NewShadowCounters(off)
		mm := modReciprocal{c: c}
		full := randWord(r, true)

		var want, got uint256.Int
		var hits, misses, narrow int64

		for i := 0; i < 500; i++ {
			x, y := randWord(r, true), randWord(r, true)
			m := full
			switch i % 5 {
			case 3:
				m = randWord(r, true) // new full-width modulus: miss
			case 4:
				m = randWord(r, false) // narrow
			}

			want.MulMod(&x, &y, &m)
			got = m
			mm.mulmod(&x, &y, &got)
			if got != want {
				t.Fatalf("off=%v i=%d: got %v want %v", off, i, got, want)
			}

			switch {
			case m[3] == 0:
				narrow++
			case i == 0 || i%5 == 3 || (i%5 == 0 && i > 0):
				// first use, a new modulus, or back to `full` after a new one
				misses++
			default:
				hits++
			}
		}

		s := c.Snapshot()
		if s.MulmodNarrow != narrow {
			t.Fatalf("off=%v narrow %d want %d", off, s.MulmodNarrow, narrow)
		}
		if off {
			if s.MulmodOff != hits+misses || s.MulmodHit != 0 || s.MulmodMiss != 0 {
				t.Fatalf("off arm counts wrong: %+v", s)
			}
		} else if s.MulmodHit != hits || s.MulmodMiss != misses || s.MulmodOff != 0 {
			t.Fatalf("memo counts: %+v want hit %d miss %d", s, hits, misses)
		}
	}

	if (*ShadowCounters)(nil).Snapshot() != (ShadowCountersSnapshot{}) {
		t.Fatal("nil snapshot not zero")
	}
}
