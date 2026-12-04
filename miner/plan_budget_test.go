package miner

import (
	"math"
	"testing"
)

func TestPlanBudget(t *testing.T) {
	defer SetPlanGasMul(0)

	if got := planBudget(100); got != 100 {
		t.Fatalf("stock budget %d, want 100", got)
	}
	if SetPlanGasMul(1); planBudget(100) != 100 {
		t.Fatal("k=1 must be stock")
	}
	if SetPlanGasMul(5); planBudget(100) != 500 {
		t.Fatalf("k=5 budget %d, want 500", planBudget(100))
	}
	if got := planBudget(math.MaxUint64 / 2); got != math.MaxUint64 {
		t.Fatalf("overflow not capped: %d", got)
	}
	if SetPlanGasMul(-3); planBudget(100) != 100 {
		t.Fatal("negative must clamp to stock")
	}
}
