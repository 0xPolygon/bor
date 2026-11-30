// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package vm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"runtime"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

var (
	closureSuffix = regexp.MustCompile(`(\.func\d+)+(\.\d+)*$`)
	initPrefix    = regexp.MustCompile(`\.init\.`)
)

// funcName drops the closure index, which shifts whenever a package-level
// closure is added anywhere in the package, and the "init." that closures built
// during package init carry only when the builder isn't inlined (it is inlined
// differently under -cover).
func funcName(f any) string {
	v := reflect.ValueOf(f)
	if v.IsNil() {
		return "-"
	}
	name := runtime.FuncForPC(v.Pointer()).Name()
	return initPrefix.ReplaceAllString(closureSuffix.ReplaceAllString(name, ""), ".")
}

// jumpTableFingerprint hashes every operation's handlers, gas and stack bounds,
// so a table can be compared across code versions.
func jumpTableFingerprint(jt *JumpTable) string {
	h := sha256.New()
	for i, op := range jt {
		fmt.Fprintf(h, "%02x:%s|%s|%s|%d|%d|%d|%t\n", i,
			funcName(op.execute), funcName(op.dynamicGas), funcName(op.memorySize),
			op.constantGas, op.minStack, op.maxStack, op.undefined)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// TestShippedInstructionSetsUnchanged pins every fork table. The hashes were
// taken before Amsterdam was composed onto the Bor tables; a change here alters
// the EVM of a fork, so update a hash only on purpose.
func TestShippedInstructionSetsUnchanged(t *testing.T) {
	t.Parallel()

	tables := []struct {
		name string
		jt   JumpTable
		want string
	}{
		{"frontier", newFrontierInstructionSet(), "f7a8cd355267dcadfb4e775757ee71f4f9ab17778723608cf9869c1c1b7c7059"},
		{"homestead", newHomesteadInstructionSet(), "b635fcb3b90663af2ebe4c7ebe531248050246d2fe53be839388eaf0a1a2b3ed"},
		{"tangerineWhistle", newTangerineWhistleInstructionSet(), "1c5543fecba0a3c8645276d504b044a2936d5965f132dc9f2f52088d23893488"},
		{"spuriousDragon", newSpuriousDragonInstructionSet(), "3b371a751242c49537187c099fb0db26c11506447d711ae195b845cdc1475347"},
		{"byzantium", newByzantiumInstructionSet(), "26d8d1dd257cca22b6abf1ed6f5d747986ef176435920af0a074734b3fcef182"},
		{"constantinople", newConstantinopleInstructionSet(), "fa39703e1f7ff78a19336dfe588aa1f8066f106a4de0e9edd842a6f8416800b4"},
		{"istanbul", newIstanbulInstructionSet(), "2743709979cd6bf90ad76fce7887bfa3ed62f106e1d5188131dc0011a7b74e2c"},
		{"berlin", newBerlinInstructionSet(), "404e9839c9ce4eb357adec3baed194e3358199f2da8b215f2b58a53881494b93"},
		{"london", newLondonInstructionSet(), "7f8ce08af4a83988f9e8589735b18e87b1a19767444b28ce6418c6cf10ec965d"},
		{"merge", newMergeInstructionSet(), "7f8ce08af4a83988f9e8589735b18e87b1a19767444b28ce6418c6cf10ec965d"},
		{"shanghai", newShanghaiInstructionSet(), "45ad188d742efc5eb5fef78e41d0907ce14c98c84abb2315e8e3c4a0028cce0d"},
		{"cancun", newCancunInstructionSet(), "2418c0c35180be7568d1ae88f7549bfa584b2ebdb6bcef9e63c326ab036266de"},
		{"prague", newPragueInstructionSet(), "3561ffed4cb3bb43464fcb22d547fcffe7bc76d254d35e3e293ac091f6abb3a3"},
		{"osaka", newOsakaInstructionSet(), "13d33f843890a70553ffe199c3844a9782360e4806fee72228733e0a3daef921"},
		{"lisovo", newLisovoInstructionSet(), "13d33f843890a70553ffe199c3844a9782360e4806fee72228733e0a3daef921"},
		{"lisovoPro", newLisovoProInstructionSet(), "13d33f843890a70553ffe199c3844a9782360e4806fee72228733e0a3daef921"},
		{"chicago", newChicagoInstructionSet(), "1f26089a7ae6007690b2aee0ce9d8d5d98a2d25054e46273ecf6a5b12c06f6dd"},
		{"amsterdam", newAmsterdamInstructionSet(), "bf0ee7180e184b2a6311338cf32d5ab968014285e01ee1f5c8234a3444590e09"},
		{"bogota", newBogotaInstructionSet(), "bf0ee7180e184b2a6311338cf32d5ab968014285e01ee1f5c8234a3444590e09"},
	}
	for _, tc := range tables {
		if got := jumpTableFingerprint(&tc.jt); got != tc.want {
			t.Errorf("%s: fingerprint %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestInstructionSetAtNetworkForks checks that mainnet and Amoy, which don't
// schedule Amsterdam, select the plain fork tables around every VM fork.
func TestInstructionSetAtNetworkForks(t *testing.T) {
	t.Parallel()

	type boundary struct {
		fork         string
		block        *big.Int
		before, at   *JumpTable
		beforeLookup JumpTable
		atLookup     JumpTable
	}
	networks := []struct {
		name   string
		config *params.ChainConfig
	}{
		{"mainnet", params.BorMainnetChainConfig},
		{"amoy", params.AmoyChainConfig},
	}
	for _, n := range networks {
		bor := n.config.Bor
		boundaries := []boundary{
			{"Prague", n.config.PragueBlock, &cancunInstructionSet, &pragueInstructionSet, newCancunInstructionSet(), newPragueInstructionSet()},
			{"LisovoPro", bor.LisovoProBlock, &lisovoInstructionSet, &lisovoProInstructionSet, newLisovoInstructionSet(), newLisovoProInstructionSet()},
			{"Chicago", bor.ChicagoBlock, &lisovoProInstructionSet, &chicagoInstructionSet, newLisovoProInstructionSet(), newChicagoInstructionSet()},
		}
		if bor.LisovoBlock.Cmp(bor.LisovoProBlock) == 0 {
			// Mainnet activated Lisovo and LisovoPro at the same block.
			boundaries[1].before, boundaries[1].beforeLookup = &pragueInstructionSet, newPragueInstructionSet()
		} else {
			boundaries = append(boundaries, boundary{"Lisovo", bor.LisovoBlock, &pragueInstructionSet, &lisovoInstructionSet, newPragueInstructionSet(), newLisovoInstructionSet()})
		}
		for _, b := range boundaries {
			before := new(big.Int).Sub(b.block, big.NewInt(1))
			assertSelectedInstructionSet(t, n.config, before, n.name+"/"+b.fork+"-1", b.before, b.beforeLookup)
			assertSelectedInstructionSet(t, n.config, b.block, n.name+"/"+b.fork, b.at, b.atLookup)
		}
		far := new(big.Int).Mul(bor.ChicagoBlock, big.NewInt(100))
		assertSelectedInstructionSet(t, n.config, far, n.name+"/far", &chicagoInstructionSet, newChicagoInstructionSet())
	}
}

func assertSelectedInstructionSet(t *testing.T, config *params.ChainConfig, block *big.Int, label string, want *JumpTable, wantLookup JumpTable) {
	t.Helper()

	evm := newTestEVMAt(config, block)
	if evm.chainRules.IsAmsterdam || evm.chainRules.IsBogota {
		t.Fatalf("%s: Amsterdam/Bogota unexpectedly active", label)
	}
	if evm.table != want {
		t.Errorf("%s: NewEVM selected %s, want %s", label, jumpTableFingerprint(evm.table), jumpTableFingerprint(want))
	}
	got, err := LookupInstructionSet(evm.chainRules)
	if err != nil {
		t.Fatalf("%s: LookupInstructionSet: %v", label, err)
	}
	if jumpTableFingerprint(&got) != jumpTableFingerprint(&wantLookup) {
		t.Errorf("%s: LookupInstructionSet table differs", label)
	}
}

func newTestEVMAt(config *params.ChainConfig, block *big.Int) *EVM {
	statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	return NewEVM(BlockContext{BlockNumber: block, Time: 1, Random: &common.Hash{}}, statedb, config, Config{})
}

// withAmsterdam returns base with Amsterdam's opcodes and gas handlers on top.
// On a PIP-88 table, SLOAD and SSTORE keep PIP-88's pricing, with SSTORE also
// charging EIP-8037 state gas.
func withAmsterdam(base JumpTable, pip88 bool) JumpTable {
	jt := copyJumpTable(&base)
	enable7843(jt)
	enable8024(jt)
	enable8037And8038(jt)
	if pip88 {
		jt[SLOAD].dynamicGas = gasSLoadPIP88
		jt[SSTORE].dynamicGas = gasSStorePIP88StateGas
	}
	return *jt
}

// TestBorForkInstructionSetsWithAmsterdam checks that a Bor VM fork keeps its
// own table with Amsterdam off and gets Amsterdam's handlers on top of it with
// Amsterdam on, in both NewEVM and LookupInstructionSet.
func TestBorForkInstructionSetsWithAmsterdam(t *testing.T) {
	t.Parallel()

	borForks := []struct {
		name  string
		set   func(*params.BorConfig)
		plain JumpTable
		pip88 bool
	}{
		{"Lisovo", func(c *params.BorConfig) { c.LisovoProBlock, c.ChicagoBlock, c.HampiBlock = nil, nil, nil }, newLisovoInstructionSet(), false},
		{"LisovoPro", func(c *params.BorConfig) { c.ChicagoBlock, c.HampiBlock = nil, nil }, newLisovoProInstructionSet(), false},
		{"Chicago", func(c *params.BorConfig) { c.HampiBlock = nil }, newChicagoInstructionSet(), true},
		{"Hampi", func(c *params.BorConfig) {}, newChicagoInstructionSet(), true},
	}
	upstream := []struct {
		name      string
		amsterdam bool
		bogota    bool
	}{
		{"off", false, false},
		{"amsterdam", true, false},
		{"bogota", true, true},
	}
	for _, f := range borForks {
		for _, u := range upstream {
			t.Run(f.name+"/"+u.name, func(t *testing.T) {
				t.Parallel()

				cfg := *params.MergedTestChainConfig
				bor := *cfg.Bor
				f.set(&bor)
				cfg.Bor = &bor
				if u.amsterdam {
					cfg.AmsterdamBlock = new(big.Int)
				}
				if u.bogota {
					cfg.BogotaBlock = new(big.Int)
				}

				layered := u.amsterdam
				want := f.plain
				if layered {
					want = withAmsterdam(f.plain, f.pip88)
				}
				evm := newTestEVMAt(&cfg, new(big.Int))
				if got, exp := jumpTableFingerprint(evm.table), jumpTableFingerprint(&want); got != exp {
					t.Errorf("NewEVM table differs from expected")
				}
				lookup, err := LookupInstructionSet(evm.chainRules)
				if err != nil {
					t.Fatalf("LookupInstructionSet: %v", err)
				}
				if got, exp := jumpTableFingerprint(&lookup), jumpTableFingerprint(&want); got != exp {
					t.Errorf("LookupInstructionSet table differs from expected")
				}
				assertStateGasHandlers(t, evm.table, layered, f.pip88)
			})
		}
	}
}

func assertStateGasHandlers(t *testing.T, jt *JumpTable, amsterdam, pip88 bool) {
	t.Helper()

	sstore, sload := gasFunc(gasSStore8037And8038), gasFunc(gasSLoad8038)
	if pip88 {
		sstore, sload = gasSStorePIP88StateGas, gasSLoadPIP88
	}
	if amsterdam && funcName(jt[SLOAD].dynamicGas) != funcName(sload) {
		t.Errorf("SLOAD: have %s, want %s", funcName(jt[SLOAD].dynamicGas), funcName(sload))
	}
	handlers := map[OpCode]gasFunc{
		SSTORE:       sstore,
		CALL:         gasCall8038,
		SELFDESTRUCT: gasSelfdestruct8037And8038,
		CREATE:       gasCreateEip8037,
		CREATE2:      gasCreate2Eip8037,
	}
	for op, h := range handlers {
		if got := funcName(jt[op].dynamicGas) == funcName(h); got != amsterdam {
			t.Errorf("%s: Amsterdam state-gas handler active=%v, want %v (have %s)", op, got, amsterdam, funcName(jt[op].dynamicGas))
		}
	}
	if jt[SLOTNUM].undefined == amsterdam {
		t.Errorf("SLOTNUM defined=%v, want %v", !jt[SLOTNUM].undefined, amsterdam)
	}
	if jt[CLZ].undefined {
		t.Errorf("CLZ undefined on a Bor fork table")
	}
}

// TestMadhugiriWithAmsterdamLookup checks that LookupInstructionSet agrees with
// NewEVM on a Madhugiri chain that schedules Amsterdam before Lisovo.
func TestMadhugiriWithAmsterdamLookup(t *testing.T) {
	t.Parallel()

	for _, pro := range []bool{false, true} {
		rules := params.Rules{IsMadhugiri: true, IsMadhugiriPro: pro, IsPrague: true, IsAmsterdam: true}
		got, err := LookupInstructionSet(rules)
		if err != nil {
			t.Fatalf("LookupInstructionSet: %v", err)
		}
		if jumpTableFingerprint(&got) != jumpTableFingerprint(&amsterdamInstructionSet) {
			t.Errorf("madhugiriPro=%v: LookupInstructionSet did not select Amsterdam's table", pro)
		}
	}
}
