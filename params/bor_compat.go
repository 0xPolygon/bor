package params

import (
	"encoding/json"
	"maps"
	"math/big"
	"slices"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
)

// checkBorCompatible treats adding or removing the Bor config as a change from
// genesis; two non-Bor configs are left to the upstream checks. london is the
// London block, from which the burnt contract schedule applies.
func checkBorCompatible(stored, newcfg *BorConfig, london, headNumber *big.Int) *ConfigCompatError {
	switch {
	case stored == nil && newcfg == nil:
		return nil
	case stored == nil || newcfg == nil:
		return newBlockCompatError("Bor config", new(big.Int), new(big.Int))
	}

	return stored.checkCompatible(newcfg, london, headNumber)
}

// checkCompatible reports a Bor rule whose behaviour changed at or below
// headNumber: a fork block, a block-keyed schedule from the block it applies,
// or a system contract. ChainConfig.CheckCompatible re-runs the check at each
// rewind target, so it settles on the lowest conflict. Overrides are left to
// BorOverrideChanges, and the runtime miner knobs (json:"-") aren't stored.
func (c *BorConfig) checkCompatible(newcfg *BorConfig, london, headNumber *big.Int) *ConfigCompatError {
	if err := c.checkForkBlocks(newcfg, headNumber); err != nil {
		return err
	}

	return c.checkRules(newcfg, london, headNumber)
}

func (c *BorConfig) checkForkBlocks(newcfg *BorConfig, headNumber *big.Int) *ConfigCompatError {
	for _, f := range []struct {
		name          string
		stored, newer *big.Int
	}{
		{"Jaipur", c.JaipurBlock, newcfg.JaipurBlock},
		{"Delhi", c.DelhiBlock, newcfg.DelhiBlock},
		{"Indore", c.IndoreBlock, newcfg.IndoreBlock},
		{"Ahmedabad", c.AhmedabadBlock, newcfg.AhmedabadBlock},
		{"Bhilai", c.BhilaiBlock, newcfg.BhilaiBlock},
		{"Rio", c.RioBlock, newcfg.RioBlock},
		{"Madhugiri", c.MadhugiriBlock, newcfg.MadhugiriBlock},
		{"MadhugiriPro", c.MadhugiriProBlock, newcfg.MadhugiriProBlock},
		{"Dandeli", c.DandeliBlock, newcfg.DandeliBlock},
		{"Lisovo", c.LisovoBlock, newcfg.LisovoBlock},
		{"LisovoPro", c.LisovoProBlock, newcfg.LisovoProBlock},
		{"Giugliano", c.GiuglianoBlock, newcfg.GiuglianoBlock},
		{"Chicago", c.ChicagoBlock, newcfg.ChicagoBlock},
		{"Valencia", c.ValenciaBlock, newcfg.ValenciaBlock},
		{"Austin", c.AustinBlock, newcfg.AustinBlock},
		{"Hampi", c.HampiBlock, newcfg.HampiBlock},
		{"Uburu", c.UburuBlock, newcfg.UburuBlock},
		{"Salvador", c.SalvadorBlock, newcfg.SalvadorBlock},
	} {
		if isForkBlockIncompatible(f.stored, f.newer, headNumber) {
			return newBlockCompatError("Bor "+f.name+" fork block", f.stored, f.newer)
		}
	}

	return nil
}

// checkRules compares each schedule from the block its consumer starts reading
// it: the state-sync delay from Indore, the burnt contract from London and the
// coinbase from Rio. The fork blocks themselves already agree up to the head.
func (c *BorConfig) checkRules(newcfg *BorConfig, london, headNumber *big.Int) *ConfigCompatError {
	genesis := new(big.Int)
	for _, r := range []struct {
		name  string
		block *big.Int
	}{
		{"period schedule", scheduleChange(c.Period, newcfg.Period, genesis)},
		{"producer delay schedule", scheduleChange(c.ProducerDelay, newcfg.ProducerDelay, genesis)},
		{"sprint schedule", scheduleChange(c.Sprint, newcfg.Sprint, genesis)},
		{"backup multiplier schedule", scheduleChange(c.BackupMultiplier, newcfg.BackupMultiplier, genesis)},
		{"state-sync confirmation delay schedule", scheduleChange(c.StateSyncConfirmationDelay, newcfg.StateSyncConfirmationDelay, newcfg.IndoreBlock)},
		{"burnt contract schedule", scheduleChange(addressSchedule(c.BurntContract), addressSchedule(newcfg.BurntContract), london)},
		{"coinbase schedule", scheduleChange(addressSchedule(c.Coinbase), addressSchedule(newcfg.Coinbase), newcfg.RioBlock)},
		{"validator contract", addressChange(c.ValidatorContract, newcfg.ValidatorContract)},
		{"state receiver contract", addressChange(c.StateReceiverContract, newcfg.StateReceiverContract)},
	} {
		if isBlockForked(r.block, headNumber) {
			return newBlockCompatError("Bor "+r.name, r.block, r.block)
		}
	}

	return nil
}

// BorOverrideChange is an override that differs between two Bor configs at a
// block the chain has already passed.
type BorOverrideChange struct {
	Field string
	Block uint64
}

// BorOverrideChanges lists the overrides (skipped validator byte checks, code
// swaps, state-sync and validator-set overrides) that differ at or below
// headNumber. They don't rewind the chain: a release adds them for blocks
// already produced so a fresh sync reproduces the canonical chain, and a node
// that synced those blocks already has them.
func BorOverrideChanges(stored, newcfg *BorConfig, headNumber *big.Int) []BorOverrideChange {
	if stored == nil || newcfg == nil {
		return nil
	}

	var out []BorOverrideChange

	for _, r := range []struct {
		name  string
		block *big.Int
	}{
		{"skipped validator byte checks", heightSetChange(stored.SkipValidatorByteCheck, newcfg.SkipValidatorByteCheck)},
		{"block alloc", exactHeightChange(stored.BlockAlloc, newcfg.BlockAlloc)},
		{"state-sync record overrides", exactHeightChange(stored.OverrideStateSyncRecords, newcfg.OverrideStateSyncRecords)},
		{"state-sync record range overrides", rangeChange(stored.OverrideStateSyncRecordsInRange, newcfg.OverrideStateSyncRecordsInRange, func(r BlockRangeOverride) uint64 { return r.StartBlock })},
		{"validator set range overrides", rangeChange(stored.OverrideValidatorSetInRange, newcfg.OverrideValidatorSetInRange, func(r BlockRangeOverrideValidatorSet) uint64 { return r.StartBlock })},
	} {
		if isBlockForked(r.block, headNumber) {
			out = append(out, BorOverrideChange{Field: r.name, Block: r.block.Uint64()})
		}
	}

	return out
}

// lowest tracks the smallest block seen; nil until the first one.
type lowest struct{ block *big.Int }

func (l *lowest) add(n uint64) {
	if l.block == nil {
		l.block = new(big.Int).SetUint64(n)
		return
	}
	l.block.SetUint64(min(l.block.Uint64(), n))
}

// scheduleChange returns the first block from `from` on at which a
// block-keyed schedule reads differently in a and b, or nil, also when from is
// nil (the schedule is never read). The value read at a block can only change
// at a key, so it compares from and every key above it.
func scheduleChange[T comparable](a, b map[string]T, from *big.Int) *big.Int {
	if from == nil {
		return nil
	}

	na, nb := scheduleByBlock(a), scheduleByBlock(b)
	start := from.Uint64()

	var l lowest

	for _, n := range slices.Concat([]uint64{start}, slices.Collect(maps.Keys(na)), slices.Collect(maps.Keys(nb))) {
		if n >= start && scheduleValue(na, n) != scheduleValue(nb, n) {
			l.add(n)
		}
	}

	return l.block
}

// addressSchedule reads an address schedule the way its consumers do, through
// common.HexToAddress, so case and padding don't count as a change and a nil
// schedule reads as the zero address.
func addressSchedule(m map[string]string) map[string]common.Address {
	out := make(map[string]common.Address, len(m))
	for k, v := range m {
		out[k] = common.HexToAddress(v)
	}

	return out
}

// scheduleByBlock parses the keys the way borKeyValueConfigHelper does, so
// "01" and "1" are the same block.
func scheduleByBlock[T any](m map[string]T) map[uint64]T {
	out := make(map[uint64]T, len(m))
	for k, v := range m {
		if n, err := strconv.ParseUint(k, 10, 64); err == nil {
			out[n] = v
		}
	}

	return out
}

// scheduleValue reads a schedule at block n the way borKeyValueConfigHelper
// does: the value at the highest key at or below n, and below the first key
// the value at the last one. An empty schedule reads as the zero value.
func scheduleValue[T comparable](m map[uint64]T, n uint64) T {
	keys := slices.Sorted(maps.Keys(m))
	if len(keys) == 0 {
		var zero T
		return zero
	}

	i, found := slices.BinarySearch(keys, n)
	if !found {
		i--
	}
	if i < 0 {
		i = len(keys) - 1
	}

	return m[keys[i]]
}

// addressChange reports block 0 when a system contract address differs: it
// applies from genesis.
func addressChange(a, b string) *big.Int {
	if common.HexToAddress(a) != common.HexToAddress(b) {
		return new(big.Int)
	}

	return nil
}

// heightSetChange returns the lowest height listed in only one of a and b, or
// nil.
func heightSetChange(a, b []uint64) *big.Int {
	var l lowest

	for _, pair := range [][2][]uint64{{a, b}, {b, a}} {
		for _, n := range pair[0] {
			if !slices.Contains(pair[1], n) {
				l.add(n)
			}
		}
	}

	return l.block
}

// exactHeightChange returns the lowest block whose entry differs between a and
// b, for maps applied only at the exact height of their key, or nil. Keys that
// aren't canonical decimal never apply. Values compare in their JSON form, the
// form a stored config has.
func exactHeightChange[T any](a, b map[string]T) *big.Int {
	var l lowest

	for _, k := range slices.Concat(slices.Collect(maps.Keys(a)), slices.Collect(maps.Keys(b))) {
		if n, err := strconv.ParseUint(k, 10, 64); err == nil && strconv.FormatUint(n, 10) == k && !entryEqual(a, b, k) {
			l.add(n)
		}
	}

	return l.block
}

func entryEqual[T any](a, b map[string]T, k string) bool {
	va, oka := a[k]
	vb, okb := b[k]

	return oka == okb && jsonEqual(va, vb)
}

// rangeChange compares range overrides, which are read first match first, so
// order matters where ranges overlap. Entries before the first position where
// a and b differ read the same; it returns the lowest start block from that
// position on in either, or nil.
func rangeChange[T any](a, b []T, start func(T) uint64) *big.Int {
	i := 0
	for i < len(a) && i < len(b) && jsonEqual(a[i], b[i]) {
		i++
	}

	var l lowest

	for _, r := range slices.Concat(a[i:], b[i:]) {
		l.add(start(r))
	}

	return l.block
}

func jsonEqual(a, b any) bool {
	ja, erra := json.Marshal(a)
	jb, errb := json.Marshal(b)

	return erra == nil && errb == nil && string(ja) == string(jb)
}
