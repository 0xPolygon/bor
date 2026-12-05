package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
)

// TestShadowHotDry_Variants runs a block of txs that all increment one hot
// counter slot through the three dry variants. All must finish without error;
// "skip" (hot slot never validated) must have zero validation failures.
func TestShadowHotDry_Variants(t *testing.T) {
	chainConfig := params.TestChainConfig
	tdb := triedb.NewDatabase(rawdb.NewMemoryDatabase(), triedb.HashDefaults)
	sdb, _ := state.New(common.Hash{}, state.NewDatabase(tdb, nil))

	counter := common.HexToAddress("0xC0C0")
	// SLOAD(0) + 1 -> SSTORE(0); STOP
	sdb.SetCode(counter, common.FromHex("0x60005460010160005500"), 0)
	signer := types.NewLondonSigner(chainConfig.ChainID)

	const n = 16
	var tasks []V2Task
	keys := make([]*types.Transaction, 0, n)
	for i := 0; i < n; i++ {
		k, _ := crypto.GenerateKey()
		from := crypto.PubkeyToAddress(k.PublicKey)
		sdb.AddBalance(from, uint256.NewInt(1e18), 0)
		tx, _ := types.SignTx(types.NewTx(&types.DynamicFeeTx{
			ChainID: chainConfig.ChainID, Nonce: 0, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(1e9),
			Gas: 100000, To: &counter,
		}), signer, k)
		keys = append(keys, tx)
	}
	root, _ := sdb.Commit(0, false, false)
	tdb.Commit(root, false)
	pre, _ := state.New(root, state.NewDatabase(tdb, nil))
	for i, tx := range keys {
		msg, _ := TransactionToMessage(tx, signer, big.NewInt(1))
		tasks = append(tasks, V2Task{Index: i, Tx: tx, Msg: msg})
	}

	blockCtx := vm.BlockContext{
		CanTransfer: CanTransfer, Transfer: Transfer,
		GetHash:  func(uint64) common.Hash { return common.Hash{} },
		Coinbase: common.HexToAddress("0xCB"), GasLimit: 30_000_000,
		BlockNumber: big.NewInt(1), Time: 1, BaseFee: big.NewInt(1),
	}
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1), GasLimit: 30_000_000, BaseFee: big.NewInt(1)})

	if err := SetShadowHotDry(1, []string{counter.Hex() + " 0x0"}); err != nil {
		t.Fatal(err)
	}
	defer SetShadowHotDry(0, nil)
	skip := shadowHotDry.Load().skip

	p := NewV2StateProcessor(nil, nil, 4)
	for _, name := range []string{"stock", "nochain", "skip"} {
		v := p.shadowHotDryOne(name, block, tasks, pre, blockCtx, vm.Config{}, chainConfig, nil, skip)
		if v.Err != "" {
			t.Fatalf("%s: err %s", name, v.Err)
		}
		if v.Execs < n {
			t.Fatalf("%s: execs %d < txs %d", name, v.Execs, n)
		}
		if name == "skip" && v.VFails != 0 {
			t.Fatalf("skip: vfails %d, want 0", v.VFails)
		}
		t.Logf("%s: %+v", name, v)
	}
	if mode := pre.GetState(counter, common.Hash{}); mode != (common.Hash{}) {
		t.Fatalf("dry runs must not touch the pre-state, slot0=%x", mode)
	}
}
