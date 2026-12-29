package params

import (
	"encoding/json"
	"maps"
	"math"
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

// checkRules compares each schedule where its consumer reads it: the producer
// delay at sprint starts before Rio, the backup multiplier before Rio, the
// state-sync delay at sprint starts from Indore, the burnt contract from London
// and the coinbase from Rio. The fork blocks and the sprint schedule already
// agree up to the head, so the new config's ones stand for both.
func (c *BorConfig) checkRules(newcfg *BorConfig, london, headNumber *big.Int) *ConfigCompatError {
	always := readWindow{from: new(big.Int)}
	sprintStarts := sprintStartReader(newcfg.Sprint)
	for _, r := range []struct {
		name  string
		block *big.Int
	}{
		{"period schedule", scheduleChange(c.Period, newcfg.Period, always)},
		{"producer delay schedule", scheduleChange(c.ProducerDelay, newcfg.ProducerDelay, readWindow{from: new(big.Int), until: newcfg.RioBlock, first: sprintStarts})},
		{"sprint schedule", scheduleChange(c.Sprint, newcfg.Sprint, always)},
		{"backup multiplier schedule", scheduleChange(c.BackupMultiplier, newcfg.BackupMultiplier, readWindow{from: new(big.Int), until: newcfg.RioBlock, readAfter: true})},
		{"state-sync confirmation delay schedule", scheduleChange(c.StateSyncConfirmationDelay, newcfg.StateSyncConfirmationDelay, readWindow{from: newcfg.IndoreBlock, first: sprintStarts})},
		{"burnt contract schedule", scheduleChange(addressSchedule(c.BurntContract), addressSchedule(newcfg.BurntContract), readWindow{from: london})},
		{"coinbase schedule", scheduleChange(coinbaseSchedule(c.Coinbase), coinbaseSchedule(newcfg.Coinbase), readWindow{from: newcfg.RioBlock})},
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

// readWindow is where a schedule is read: from `from` (nil: never) up to
// `until` (nil: no end), at the first block first picks in a range (nil: every
// block). readAfter marks a schedule still read past until without affecting
// consensus, such as the backup multiplier logged at sealing.
type readWindow struct {
	from, until *big.Int
	first       func(lo, hi uint64) (uint64, bool)
	readAfter   bool
}

// scheduleChange returns the first block in w at which a block-keyed schedule
// reads differently in a and b, or nil. The value read can only change at a
// key, so between two keys both schedules read one value each.
func scheduleChange[T comparable](a, b map[string]T, w readWindow) *big.Int {
	if w.from == nil {
		return nil
	}

	na, nb := scheduleByBlock(a), scheduleByBlock(b)

	// Reading an empty or unparsable schedule panics, so one only on one side
	// is a change from the window start.
	if (len(na) == 0) != (len(nb) == 0) {
		return w.readIn(w.from.Uint64(), w.end(true))
	}

	end := w.end(false)

	points := schedulePoints(na, nb, w.from.Uint64(), end)
	for i, lo := range points {
		hi := end
		if i+1 < len(points) {
			hi = points[i+1]
		}
		if scheduleValue(na, lo) == scheduleValue(nb, lo) {
			continue
		}
		if n := w.readIn(lo, hi); n != nil {
			return n
		}
	}

	return nil
}

// end is the block reads stop at, past until for an unusable schedule still
// read there.
func (w readWindow) end(unusable bool) uint64 {
	if w.until == nil || (unusable && w.readAfter) {
		return math.MaxUint64
	}

	return w.until.Uint64()
}

// readIn returns the first block read in [lo, hi), or nil.
func (w readWindow) readIn(lo, hi uint64) *big.Int {
	if lo >= hi {
		return nil
	}
	n, ok := lo, true
	if w.first != nil {
		n, ok = w.first(lo, hi)
	}
	if !ok {
		return nil
	}

	return new(big.Int).SetUint64(n)
}

// schedulePoints returns start and the keys of a and b in (start, end), in
// order: the blocks where a read in the window can change. A key in both shows
// up twice, which only adds an empty interval.
func schedulePoints[T any](a, b map[uint64]T, start, end uint64) []uint64 {
	keys := slices.Concat(slices.Collect(maps.Keys(a)), slices.Collect(maps.Keys(b)))
	slices.Sort(keys)

	points := []uint64{start}
	for _, n := range keys {
		if n > start && n < end {
			points = append(points, n)
		}
	}

	return points
}

// sprintStartReader returns the first sprint start in [lo, hi) under a sprint
// schedule, the blocks IsSprintStart picks, from block 1: genesis is never
// produced or state-synced. A zero sprint counts every block, so a change
// there isn't missed.
func sprintStartReader(sprint map[string]uint64) func(lo, hi uint64) (uint64, bool) {
	ns := scheduleByBlock(sprint)
	keys := slices.Sorted(maps.Keys(ns))

	return func(lo, hi uint64) (uint64, bool) {
		for n := max(lo, 1); n < hi; {
			s := scheduleValue(ns, n)
			if s == 0 || n%s == 0 {
				return n, true
			}
			next := nextKey(keys, n, hi)
			if rem := s - n%s; next-n > rem {
				return n + rem, true
			}
			n = next
		}

		return 0, false
	}
}

// nextKey returns the first key above n, capped at limit.
func nextKey(keys []uint64, n, limit uint64) uint64 {
	if i, _ := slices.BinarySearch(keys, n+1); i < len(keys) {
		return min(limit, keys[i])
	}

	return limit
}

// coinbaseSchedule is the coinbase schedule as read: without one (nil, not
// empty), the coinbase is the zero address.
func coinbaseSchedule(m map[string]string) map[string]common.Address {
	if m == nil {
		return map[string]common.Address{"0": {}}
	}

	return addressSchedule(m)
}

// addressSchedule reads an address schedule the way its consumers do, through
// common.HexToAddress, so case and padding don't count as a change.
func addressSchedule(m map[string]string) map[string]common.Address {
	out := make(map[string]common.Address, len(m))
	for k, v := range m {
		out[k] = common.HexToAddress(v)
	}

	return out
}

// scheduleByBlock parses the keys the way borKeyValueConfigHelper does, so
// "01" and "1" are the same block. The helper panics on a key it can't parse
// and picks either value for aliases like "0" and "00", so a schedule with
// either reads like an empty one: unusable.
func scheduleByBlock[T comparable](m map[string]T) map[uint64]T {
	out := make(map[uint64]T, len(m))
	for k, v := range m {
		n, err := strconv.ParseUint(k, 10, 64)
		if prev, dup := out[n]; err != nil || (dup && prev != v) {
			return nil
		}
		out[n] = v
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
