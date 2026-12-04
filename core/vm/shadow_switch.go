package vm

import "sync/atomic"

// LAB-ONLY (live-shadow load test): live A/B switches, set through the
// shadow_setAB RPC so an A/B can alternate arms without a restart (a restart
// empties every cache, which costs more than the effects being measured).
// Mode 0 keeps the configured value; 1 forces on; 2 forces off. Read once per
// block or build, so a switch takes effect from the next block.

const (
	ShadowModeConfig int32 = iota
	ShadowModeOn
	ShadowModeOff
)

var (
	shadowPrecompileCache atomic.Int32
	shadowMulmodMemo      atomic.Int32
)

// ShadowSetAB sets both switches (any value outside 0..2 leaves one unchanged).
func ShadowSetAB(precompileCache, mulmodMemo int32) {
	if precompileCache >= ShadowModeConfig && precompileCache <= ShadowModeOff {
		shadowPrecompileCache.Store(precompileCache)
	}

	if mulmodMemo >= ShadowModeConfig && mulmodMemo <= ShadowModeOff {
		shadowMulmodMemo.Store(mulmodMemo)
	}
}

// ShadowABModes returns the current switch modes.
func ShadowABModes() (precompileCache, mulmodMemo int32) {
	return shadowPrecompileCache.Load(), shadowMulmodMemo.Load()
}

// ShadowPrecompileCache returns the effective precompile-cache setting.
func ShadowPrecompileCache(configured bool) bool {
	switch shadowPrecompileCache.Load() {
	case ShadowModeOn:
		return true
	case ShadowModeOff:
		return false
	default:
		return configured
	}
}

// ShadowMulmodMemoOff returns the effective "MULMOD memo off" setting.
func ShadowMulmodMemoOff(configuredOff bool) bool {
	switch shadowMulmodMemo.Load() {
	case ShadowModeOn:
		return false
	case ShadowModeOff:
		return true
	default:
		return configuredOff
	}
}
