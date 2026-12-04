package vm

import "testing"

func TestShadowABSwitch(t *testing.T) {
	defer ShadowSetAB(ShadowModeConfig, ShadowModeConfig)

	if !ShadowPrecompileCache(true) || ShadowPrecompileCache(false) || ShadowMulmodMemoOff(false) || !ShadowMulmodMemoOff(true) {
		t.Fatal("config mode must keep the configured values")
	}

	ShadowSetAB(ShadowModeOn, ShadowModeOff)
	if !ShadowPrecompileCache(false) || !ShadowMulmodMemoOff(false) {
		t.Fatal("forced on / memo off not applied")
	}

	ShadowSetAB(-1, ShadowModeOn) // precompile cache unchanged
	if !ShadowPrecompileCache(false) || ShadowMulmodMemoOff(true) {
		t.Fatal("partial update wrong")
	}

	ShadowSetAB(ShadowModeOff, -1)
	if ShadowPrecompileCache(true) {
		t.Fatal("forced off not applied")
	}
}
