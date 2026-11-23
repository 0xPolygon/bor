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

var closureSuffix = regexp.MustCompile(`\.func\d+$`)

// funcName drops the closure index, which shifts whenever a package-level
// closure is added anywhere in the package.
func funcName(f any) string {
	v := reflect.ValueOf(f)
	if v.IsNil() {
		return "-"
	}
	return closureSuffix.ReplaceAllString(runtime.FuncForPC(v.Pointer()).Name(), "")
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
		{"frontier", newFrontierInstructionSet(), "2fb596c002b1d0f7a750169ac21874b39671d02af32e2c3495c9845d41baf6b7"},
		{"homestead", newHomesteadInstructionSet(), "d73cd776994f8ec4febb7ae93170633367245bc73dd4b9721ee85f7f1f10df0c"},
		{"tangerineWhistle", newTangerineWhistleInstructionSet(), "f5ef7d7a8bf6996efae0e5b8006a1a5d61a56c23f9655e03b82234f3a4559743"},
		{"spuriousDragon", newSpuriousDragonInstructionSet(), "b842eb2c9541dce77c9c0441672b64c738d7c7a6eff8df7049feba49603da5d4"},
		{"byzantium", newByzantiumInstructionSet(), "c7af71e5ed85872b11603d8ad8e941bccc649c9a7493d41bb6ac121d2079928e"},
		{"constantinople", newConstantinopleInstructionSet(), "10541192ccdb74d25dd5d6f1da2554719ae82f374b424ca004144c2b9cebcf83"},
		{"istanbul", newIstanbulInstructionSet(), "cf0619e9581b58a5a937a1d623c5d9470e54b804f510eefbfbc7415b92178048"},
		{"berlin", newBerlinInstructionSet(), "8005ab1f9a0be27611ce52d058cf5acd7cfd78469e64d0095f81cab4333a3bd0"},
		{"london", newLondonInstructionSet(), "de71987b29aa944860fbbd56c7c3f31e638f2c32689869ef60803ee3f2f65a4f"},
		{"merge", newMergeInstructionSet(), "de71987b29aa944860fbbd56c7c3f31e638f2c32689869ef60803ee3f2f65a4f"},
		{"shanghai", newShanghaiInstructionSet(), "ba95fc9a7a266056dae6d59df966c0cb5de9bd818809bed8097e7b22b8cb6f9e"},
		{"cancun", newCancunInstructionSet(), "be768a2eb6a374dc57031e56639ec551e3c620e9c95cd7151d67d0d04570fff0"},
		{"prague", newPragueInstructionSet(), "446bc7fabfa31c08a007dff28ecf5732d2b46f205c66e48747933ae3328b3d0a"},
		{"osaka", newOsakaInstructionSet(), "3367202a0de099626539443ffa7445cb19464137fcb3b8946054632ede66abdd"},
		{"lisovo", newLisovoInstructionSet(), "3367202a0de099626539443ffa7445cb19464137fcb3b8946054632ede66abdd"},
		{"lisovoPro", newLisovoProInstructionSet(), "3367202a0de099626539443ffa7445cb19464137fcb3b8946054632ede66abdd"},
		{"chicago", newChicagoInstructionSet(), "be3b943e9c23cde28a895f3f1635fb9d0651890fc22cfa6c13063670b53c526d"},
		{"amsterdam", newAmsterdamInstructionSet(), "a35ad257cc840be8905d95c5c106da205a8ec3043fdb2a8182e8d62018813ce4"},
		{"bogota", newBogotaInstructionSet(), "a35ad257cc840be8905d95c5c106da205a8ec3043fdb2a8182e8d62018813ce4"},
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
