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
	"unsafe"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

var (
	closureSuffix = regexp.MustCompile(`(\.func\d+)+(\.\d+)*$`)
	initPrefix    = regexp.MustCompile(`\.init\.`)
)

// factoryNames names the gas handlers built by a shared factory. Their code
// pointer is the factory's closure, so only the closure object, set once when
// the package var is initialised, tells them apart.
var factoryNames = func() map[unsafe.Pointer]string {
	named := map[string]gasFunc{
		"gasCall": gasCall, "gasCallCode": gasCallCode, "gasDelegateCall": gasDelegateCall, "gasStaticCall": gasStaticCall,
		"gasCallEIP2929": gasCallEIP2929, "gasCallCodeEIP2929": gasCallCodeEIP2929,
		"gasDelegateCallEIP2929": gasDelegateCallEIP2929, "gasStaticCallEIP2929": gasStaticCallEIP2929,
		"gasCallEIP4762": gasCallEIP4762, "gasCallCodeEIP4762": gasCallCodeEIP4762,
		"gasDelegateCallEIP4762": gasDelegateCallEIP4762, "gasStaticCallEIP4762": gasStaticCallEIP4762,
		"gasCallCodeEIP7702": gasCallCodeEIP7702, "gasDelegateCallEIP7702": gasDelegateCallEIP7702, "gasStaticCallEIP7702": gasStaticCallEIP7702,
		"gasCallCode8038": gasCallCode8038, "gasDelegateCall8038": gasDelegateCall8038, "gasStaticCall8038": gasStaticCall8038,
		"gasSelfdestructEIP2929": gasSelfdestructEIP2929, "gasSelfdestructEIP3529": gasSelfdestructEIP3529,
		"gasSStoreEIP2929": gasSStoreEIP2929, "gasSStoreEIP3529": gasSStoreEIP3529, "gasSStorePIP88": gasSStorePIP88,
	}
	m := make(map[unsafe.Pointer]string, len(named))
	for name, f := range named {
		m[closureObject(f)] = name
	}
	return m
}()

// closureObject returns the funcval a func value points to: distinct for each
// closure a factory returns, unlike the code pointer.
func closureObject(f any) unsafe.Pointer {
	return (*[2]unsafe.Pointer)(unsafe.Pointer(&f))[1]
}

// funcName drops the closure index, which shifts whenever a package-level
// closure is added anywhere in the package, and the "init." that closures built
// during package init carry only when the builder isn't inlined (it is inlined
// differently under -cover).
func funcName(f any) string {
	v := reflect.ValueOf(f)
	if v.IsNil() {
		return "-"
	}
	if name, ok := factoryNames[closureObject(f)]; ok {
		return name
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
		{"frontier", newFrontierInstructionSet(), "8a1ff6ff3403057aab90e6ed7d1b424333676d1668bb7eb7fdba4a0b24cce55b"},
		{"homestead", newHomesteadInstructionSet(), "f5a8cd20f4a4457960655f9d2d8bec9da62d6a424fa56c5a302f57da5a3d67a3"},
		{"tangerineWhistle", newTangerineWhistleInstructionSet(), "636718d4748af08bdb704306e138f42d757aa63d6b738b7fdddbc728593c17fd"},
		{"spuriousDragon", newSpuriousDragonInstructionSet(), "d168486ca1a8b1b7188dc1adc316abf9bd4e30a38edae1aede340e656e080e21"},
		{"byzantium", newByzantiumInstructionSet(), "f4f1afefa105ce47b561c69072fe46cea83fe155a00b65f075c2fa539d5859bf"},
		{"constantinople", newConstantinopleInstructionSet(), "d76b38abe19b8456f85c6c735ecc52d8e5709f7897ef1a5d908b5cace3d7947d"},
		{"istanbul", newIstanbulInstructionSet(), "226d84690a1bc8a86f3fe8c6d247fa3b169b891092ee944176f59788b53a82f3"},
		{"berlin", newBerlinInstructionSet(), "d9d3528a5ea891656511dea2baf41d349bd2ef1d387e20cbec37f6cdde28a165"},
		{"london", newLondonInstructionSet(), "e01447d239cf48da6075826057b0fc42b2c487ac86f54891618ee5f81d9bc16c"},
		{"merge", newMergeInstructionSet(), "e01447d239cf48da6075826057b0fc42b2c487ac86f54891618ee5f81d9bc16c"},
		{"shanghai", newShanghaiInstructionSet(), "fb069e841423f0d9ce5fe1995ecce94d3393bae449676a25cf3154fb7bf35326"},
		{"cancun", newCancunInstructionSet(), "ac0a7dce340c2ee3a632a3d92c3b756bda8bb799b74307f2427ba217e1b275e6"},
		{"prague", newPragueInstructionSet(), "1ab7f65e1da25228cf09a7b756b85f8d17b08e1cd87860dbded20d9ed64b9686"},
		{"osaka", newOsakaInstructionSet(), "000eff670f92afd01b87c0ed4898e610a87163dbdc7064398dc29d31be4ff268"},
		{"lisovo", newLisovoInstructionSet(), "000eff670f92afd01b87c0ed4898e610a87163dbdc7064398dc29d31be4ff268"},
		{"lisovoPro", newLisovoProInstructionSet(), "000eff670f92afd01b87c0ed4898e610a87163dbdc7064398dc29d31be4ff268"},
		{"chicago", newChicagoInstructionSet(), "9254e405f67eb2fbf86649fecf947570a388e146636b4c4786aa85d6af1be2e6"},
		{"amsterdam", newAmsterdamInstructionSet(), "1a5a682b1dd77dcf7ba6a39dfcbd05198a889e242760ee686758356dcbccc5a1"},
		{"bogota", newBogotaInstructionSet(), "1a5a682b1dd77dcf7ba6a39dfcbd05198a889e242760ee686758356dcbccc5a1"},
	}
	for _, tc := range tables {
		if got := jumpTableFingerprint(&tc.jt); got != tc.want {
			t.Errorf("%s: fingerprint %s, want %s", tc.name, got, tc.want)
		}
	}
}

// The fingerprint must tell apart handlers that one factory built, such as the
// EIP-2929 and EIP-3529 SSTORE schedules.
func TestJumpTableFingerprintDistinguishesFactoryHandlers(t *testing.T) {
	t.Parallel()

	jt := newBerlinInstructionSet()
	before := jumpTableFingerprint(&jt)
	jt[SSTORE].dynamicGas = gasSStoreEIP3529
	if jumpTableFingerprint(&jt) == before {
		t.Fatal("swapping the SSTORE handler for another makeGasSStoreFunc closure left the fingerprint unchanged")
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
