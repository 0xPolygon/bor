package miner

import (
	"crypto/ecdsa"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

func shadowTestTx(t *testing.T, key *ecdsa.PrivateKey, signer types.Signer, nonce uint64, feeCap int64) *types.Transaction {
	t.Helper()

	tx, err := types.SignNewTx(key, signer, &types.DynamicFeeTx{
		ChainID:   signer.ChainID(),
		Nonce:     nonce,
		GasTipCap: big.NewInt(30e9),
		GasFeeCap: big.NewInt(feeCap),
		Gas:       1_000_000,
		To:        &common.Address{0xe3},
		Data:      []byte{0x0f, 0xb2, 0x5b, 0xa4},
	})
	if err != nil {
		t.Fatal(err)
	}

	return tx
}

func TestShadowSource_SubmitMergeConsume(t *testing.T) {
	signer := types.LatestSignerForChainID(big.NewInt(137))
	opKey, _ := crypto.GenerateKey()
	op := crypto.PubkeyToAddress(opKey.PublicKey)
	strangerKey, _ := crypto.GenerateKey()

	s := NewShadowSource(ShadowConfig{
		Table:     vm.NewShadowEcrecoverTable(),
		Signer:    signer,
		Operators: []common.Address{op},
		GasLimit:  300_000_000,
	})

	tx1 := shadowTestTx(t, opKey, signer, 0, 1000e9)
	tx2 := shadowTestTx(t, opKey, signer, 0, 1000e9)

	accepted, errs := s.Submit([]*types.Transaction{
		tx1,
		tx2,
		shadowTestTx(t, opKey, signer, 1, 1000e9),       // nonce != 0
		shadowTestTx(t, strangerKey, signer, 0, 1000e9), // not an operator
	})
	if accepted != 2 || len(errs) != 2 {
		t.Fatalf("accepted %d errs %v", accepted, errs)
	}

	// One tx per operator per build: the queue head.
	pending := map[common.Address][]*txpool.LazyTransaction{}
	s.mergePending(pending, uint256.NewInt(25e9))

	if len(pending[op]) != 1 || pending[op][0].Tx.Hash() != tx1.Hash() {
		t.Fatalf("want head tx1 merged, got %v", pending[op])
	}

	// Merging again (idle prefetch, overflow heap) does not consume.
	pending2 := map[common.Address][]*txpool.LazyTransaction{}
	s.mergePending(pending2, uint256.NewInt(25e9))

	if pending2[op][0].Tx.Hash() != tx1.Hash() {
		t.Fatal("merge must not consume")
	}

	// A base fee above the fee cap skips the tx for that build.
	pending3 := map[common.Address][]*txpool.LazyTransaction{}
	s.mergePending(pending3, uint256.NewInt(2000e9))

	if len(pending3) != 0 {
		t.Fatal("tx under base fee must not be merged")
	}

	// Consuming a block that included tx1 moves the head to tx2.
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)}).WithBody(types.Body{Transactions: []*types.Transaction{tx1}})
	if n := s.consume(block); n != 1 {
		t.Fatalf("consumed %d", n)
	}

	pending4 := map[common.Address][]*txpool.LazyTransaction{}
	s.mergePending(pending4, nil)

	if pending4[op][0].Tx.Hash() != tx2.Hash() {
		t.Fatal("head should be tx2 after consume")
	}

	if s.headerGasLimit(160_000_000) != 300_000_000 {
		t.Fatal("gas limit override not applied")
	}
}

func TestShadowSource_Expiry(t *testing.T) {
	signer := types.LatestSignerForChainID(big.NewInt(137))
	opKey, _ := crypto.GenerateKey()
	op := crypto.PubkeyToAddress(opKey.PublicKey)

	s := NewShadowSource(ShadowConfig{Signer: signer, Operators: []common.Address{op}, MaxAge: time.Millisecond})
	s.Submit([]*types.Transaction{shadowTestTx(t, opKey, signer, 0, 1000e9)})

	time.Sleep(5 * time.Millisecond)

	pending := map[common.Address][]*txpool.LazyTransaction{}
	s.mergePending(pending, nil)

	if len(pending) != 0 {
		t.Fatal("expired tx merged")
	}
}

func gateJob(number int64, deadline time.Time, tag byte) shadowJob {
	b := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(number), Extra: []byte{tag}})
	return shadowJob{b: &ShadowBuild{Block: b, Deadline: deadline}}
}

func recvJob(t *testing.T, ch chan shadowJob, within time.Duration) *shadowJob {
	t.Helper()

	select {
	case j := <-ch:
		return &j
	case <-time.After(within):
		return nil
	}
}

// One block per height, released at the deadline, newest build wins.
func TestShadowGate_OnePerHeightAtDeadline(t *testing.T) {
	s := &ShadowSource{handoff: make(chan shadowJob, 4)}
	deadline := time.Now().Add(80 * time.Millisecond)

	s.gate(gateJob(10, deadline, 1))
	s.gate(gateJob(10, deadline, 2)) // recommit rebuild

	if j := recvJob(t, s.handoff, 40*time.Millisecond); j != nil {
		t.Fatal("released before the deadline")
	}

	j := recvJob(t, s.handoff, time.Second)
	if j == nil || j.b.Block.Extra()[0] != 2 || j.b.Replaced != 1 {
		t.Fatalf("want newest build with Replaced=1, got %+v", j)
	}
	if j.b.HandoffAt.Before(deadline) {
		t.Fatal("handed off before the deadline")
	}
	if extra := recvJob(t, s.handoff, 100*time.Millisecond); extra != nil {
		t.Fatal("more than one block for the height")
	}
}

// A higher height releases the waiting block at once; lower heights are dropped.
func TestShadowGate_HigherReleasesStaleDropped(t *testing.T) {
	s := &ShadowSource{handoff: make(chan shadowJob, 4)}
	far := time.Now().Add(time.Hour)

	s.gate(gateJob(10, far, 1))
	s.gate(gateJob(11, far, 2))

	j := recvJob(t, s.handoff, time.Second)
	if j == nil || j.b.Block.NumberU64() != 10 || !j.b.ReleasedEarly {
		t.Fatalf("want 10 released early, got %+v", j)
	}

	s.gate(gateJob(9, far, 3)) // stale
	if j := recvJob(t, s.handoff, 50*time.Millisecond); j != nil {
		t.Fatalf("stale height released: %d", j.b.Block.NumberU64())
	}
}

// The real block of the same height releases the waiting shadow block, and a
// recommit build of that height that finishes later is dropped.
func TestShadowGate_NewHeadReleasesLateDuplicateDropped(t *testing.T) {
	s := &ShadowSource{handoff: make(chan shadowJob, 4)}
	far := time.Now().Add(time.Hour)

	s.gate(gateJob(20, far, 1))
	s.onNewHead(19) // parent head: nothing to release
	if j := recvJob(t, s.handoff, 50*time.Millisecond); j != nil {
		t.Fatal("released on the parent head")
	}

	s.onNewHead(20)
	j := recvJob(t, s.handoff, time.Second)
	if j == nil || j.b.Block.NumberU64() != 20 || !j.b.ReleasedEarly {
		t.Fatalf("want 20 released on its real head, got %+v", j)
	}

	s.gate(gateJob(20, far, 2)) // late recommit of the same height
	if j := recvJob(t, s.handoff, 50*time.Millisecond); j != nil {
		t.Fatal("late duplicate released")
	}

	// A build whose real block already arrived (cut by the new head) goes out
	// at once, even with its deadline still ahead.
	s.onNewHead(21)
	s.gate(gateJob(21, far, 3))
	if j := recvJob(t, s.handoff, 100*time.Millisecond); j == nil || j.b.Block.NumberU64() != 21 || !j.b.ReleasedEarly {
		t.Fatalf("build of a height whose real block is in was not released at once: %+v", j)
	}

	var nilSource *ShadowSource
	nilSource.onNewHead(1) // nil-safe
}

// A build that finishes after its deadline goes out at once.
func TestShadowGate_LateBuildImmediate(t *testing.T) {
	s := &ShadowSource{handoff: make(chan shadowJob, 4)}

	s.gate(gateJob(12, time.Now().Add(-time.Second), 1))

	if j := recvJob(t, s.handoff, 100*time.Millisecond); j == nil || j.b.Block.NumberU64() != 12 {
		t.Fatal("late build not released at once")
	}
}

func TestShadowSource_DropRealPMAndClassify(t *testing.T) {
	signer := types.LatestSignerForChainID(big.NewInt(137))
	opKey, _ := crypto.GenerateKey()
	op := crypto.PubkeyToAddress(opKey.PublicKey)
	pmKey, _ := crypto.GenerateKey()
	pmFrom := crypto.PubkeyToAddress(pmKey.PublicKey)
	userKey, _ := crypto.GenerateKey()
	user := crypto.PubkeyToAddress(userKey.PublicKey)

	exchange := common.Address{0xe3} // shadowTestTx sends to 0xe3
	s := NewShadowSource(ShadowConfig{Signer: signer, Operators: []common.Address{op}, PMExchanges: []common.Address{exchange}, DropRealPM: true})

	realPM := shadowTestTx(t, pmKey, signer, 5, 1000e9)
	other, err := types.SignNewTx(userKey, signer, &types.DynamicFeeTx{ChainID: big.NewInt(137), Nonce: 1, GasTipCap: big.NewInt(30e9), GasFeeCap: big.NewInt(1000e9), Gas: 21000, To: &common.Address{0x01}})
	if err != nil {
		t.Fatal(err)
	}
	synth := shadowTestTx(t, opKey, signer, 0, 1000e9)
	s.Submit([]*types.Transaction{synth})

	pending := map[common.Address][]*txpool.LazyTransaction{
		pmFrom: {{Hash: realPM.Hash(), Tx: realPM}},
		user:   {{Hash: other.Hash(), Tx: other}},
	}
	s.mergePending(pending, nil)

	if _, ok := pending[pmFrom]; ok {
		t.Fatal("real PM sender not dropped")
	}
	if _, ok := pending[user]; !ok {
		t.Fatal("other sender dropped")
	}
	if len(pending[op]) != 1 {
		t.Fatal("synthetic tx not merged")
	}

	if s.classify(synth, op) != shadowClassSynth || s.classify(realPM, pmFrom) != shadowClassRealPM || s.classify(other, user) != shadowClassOther {
		t.Fatal("bad classes")
	}
	if (*ShadowSource)(nil).classify(synth, op) != shadowClassOther {
		t.Fatal("nil source must classify as other")
	}
}

// With shadow off (nil source) every hook must be a no-op.
func TestShadowSource_NilSafe(t *testing.T) {
	var s *ShadowSource

	pending := map[common.Address][]*txpool.LazyTransaction{}
	s.mergePending(pending, nil)
	s.applyOverlay(nil)

	if s.headerGasLimit(160_000_000) != 160_000_000 || len(pending) != 0 {
		t.Fatal("nil source changed something")
	}
}
