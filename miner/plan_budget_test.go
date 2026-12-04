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

func TestPlanBudgetAdaptive(t *testing.T) {
	defer SetPlanAdaptive(false)
	defer lastPlanRatioMilli.Store(0)

	env := &environment{}
	if got := planBudgetFor(env, 1000); got != 1000 {
		t.Fatalf("adaptive off: %d, want 1000", got)
	}

	SetPlanAdaptive(true)
	lastPlanRatioMilli.Store(0)
	if got := planBudgetFor(env, 1000); got != 1000 {
		t.Fatalf("no data: %d, want stock 1000", got)
	}

	// Not enough gas used yet: falls back to the last build's ratio (4x) with margin.
	lastPlanRatioMilli.Store(4000)
	env.planDecl, env.planUsed = 400, 100
	if got := planBudgetFor(env, 1000); got != 5000 {
		t.Fatalf("last ratio: %d, want 5000", got)
	}

	// Enough data in this build: its own ratio (3x) wins and is remembered.
	env.planDecl, env.planUsed = 3*planAdaptiveMinUsed, planAdaptiveMinUsed
	if got := planBudgetFor(env, 1000); got != 3750 {
		t.Fatalf("own ratio: %d, want 3750", got)
	}
	if lastPlanRatioMilli.Load() != 3000 {
		t.Fatalf("ratio not remembered: %d", lastPlanRatioMilli.Load())
	}

	// Capped at 50x.
	env.planDecl = 1000 * planAdaptiveMinUsed
	if got := planBudgetFor(env, 1000); got != 50_000 {
		t.Fatalf("cap: %d, want 50000", got)
	}
}
