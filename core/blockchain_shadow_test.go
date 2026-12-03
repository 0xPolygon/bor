package core

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

func TestProcessShadowBlock(t *testing.T) {
	key, _ := crypto.GenerateKey()
	address := crypto.PubkeyToAddress(key.PublicKey)

	// The overlay funds an operator and sets one storage slot on a contract.
	overlay, err := state.ParseShadowOverlay([]byte(`{"accounts":{
		"0x00000000000000000000000000000000000000a1":{"balance":"0xde0b6b3a7640000"},
		"0x00000000000000000000000000000000000000c3":{"storage":{"0x2":"0x1"}}}}`))
	if err != nil {
		t.Fatalf("overlay: %v", err)
	}

	gspec := &Genesis{
		Config:   params.TestChainConfig,
		Alloc:    types.GenesisAlloc{address: {Balance: big.NewInt(1e18)}},
		BaseFee:  big.NewInt(params.InitialBaseFee),
		GasLimit: 8_000_000,
	}
	signer := types.LatestSigner(gspec.Config)

	_, blocks, _ := GenerateChainWithGenesis(gspec, ethash.NewFaker(), 2, func(i int, b *BlockGen) {
		b.SetCoinbase(common.Address{0x01})
		if i == 1 {
			// The shadow producer applies the overlay before any tx.
			overlay.Apply(b.statedb)
		}
		tx, err := types.SignTx(types.NewTransaction(b.TxNonce(address), common.Address{0xbb}, big.NewInt(1), 21_000, b.header.BaseFee, nil), signer, key)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		b.AddTx(tx)
	})

	bc, err := NewBlockChain(rawdb.NewMemoryDatabase(), gspec, ethash.NewFaker(), DefaultConfig())
	if err != nil {
		t.Fatalf("NewBlockChain: %v", err)
	}
	defer bc.Stop()

	if n, err := bc.InsertChain(blocks[:1], false); err != nil {
		t.Fatalf("InsertChain %d: %v", n, err)
	}

	opts := ShadowImportOpts{Table: vm.NewShadowEcrecoverTable(), Overlay: overlay}

	// 1. Same overlay as the producer: root matches, nothing is written.
	stats, err := bc.ProcessShadowBlock(blocks[1], opts)
	if err != nil {
		t.Fatalf("shadow import: %v", err)
	}
	if stats.GasUsed != 21_000 || stats.Commit.Accounts == 0 || stats.Commit.TotalWriteBytes == 0 {
		t.Fatalf("unexpected stats %+v", stats)
	}
	if head := bc.CurrentBlock(); head.Hash() != blocks[0].Hash() {
		t.Fatalf("head moved to %d", head.Number)
	}
	if bc.HasState(blocks[1].Root()) || bc.HasBlock(blocks[1].Hash(), 1) {
		t.Fatal("shadow block or its state was written")
	}

	// 2. No overlay on the importer: root mismatch.
	if _, err := bc.ProcessShadowBlock(blocks[1], ShadowImportOpts{}); err == nil {
		t.Fatal("import without the overlay must fail")
	}

	// 3. A wrong root is rejected.
	h := blocks[1].Header()
	h.Root = common.Hash{0x42}
	if _, err := bc.ProcessShadowBlock(blocks[1].WithSeal(h), opts); err == nil {
		t.Fatal("bad root must fail")
	}

	// 4. Unknown parent.
	orphan := blocks[1].Header()
	orphan.ParentHash = common.Hash{0x99}
	if _, err := bc.ProcessShadowBlock(blocks[1].WithSeal(orphan), opts); !errors.Is(err, ErrShadowUnknownParent) {
		t.Fatalf("want unknown parent, got %v", err)
	}

	// 5. The real import path never sees the overlay: the same block is invalid.
	if _, err := bc.InsertChain(blocks[1:], false); err == nil {
		t.Fatal("real import of a shadow block must fail")
	}

	// 6. The chain still follows real blocks after shadow imports.
	if head := bc.CurrentBlock(); head.Hash() != blocks[0].Hash() {
		t.Fatalf("head moved to %d", head.Number)
	}
}
