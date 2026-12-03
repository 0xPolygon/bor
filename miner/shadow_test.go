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
		shadowTestTx(t, opKey, signer, 1, 1000e9),      // nonce != 0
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
