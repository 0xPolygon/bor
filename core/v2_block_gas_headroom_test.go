package core

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/blockstm"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/triedb"
)

// TestV2BlockGasHeadroomParity checks that V2 applies the block gas pool the
// way serial does: a tx is rejected when its gas limit exceeds the block gas
// left after the txs before it, even if its actual gas use would fit.
func TestV2BlockGasHeadroomParity(t *testing.T) {
	keyA := delegatedSenderKey(31)
	keyB := delegatedSenderKey(32)
	addrA := crypto.PubkeyToAddress(keyA.PublicKey)
	addrB := crypto.PubkeyToAddress(keyB.PublicKey)
	// runtime: SSTORE(0, 1); SSTORE(1, 2); STOP
	burner := common.HexToAddress("0x00000000000000000000000000000000000b0e01")
	burnerCode := common.FromHex("600160005560026001550000")
	sink := common.HexToAddress("0x00000000000000000000000000000000000b0e02")

	const gasLimit = 100_000

	cfg := fuzzChainConfig
	bal, _ := new(big.Int).SetString("1000000000000000000000", 10)
	gspec := &Genesis{
		Config: cfg,
		Alloc: types.GenesisAlloc{
			addrA:  {Balance: bal},
			addrB:  {Balance: bal},
			burner: {Code: burnerCode},
		},
		GasLimit: gasLimit,
	}
	memdb := rawdb.NewMemoryDatabase()
	tdb := triedb.NewDatabase(memdb, triedb.HashDefaults)
	genesis := gspec.MustCommit(memdb, tdb)

	signer := types.LatestSigner(cfg)
	mk := func(key *ecdsa.PrivateKey, to common.Address, gas uint64) *types.Transaction {
		return types.MustSignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID: cfg.ChainID, To: &to, Gas: gas,
			GasFeeCap: big.NewInt(1_000_000_000), GasTipCap: big.NewInt(1),
			Value: big.NewInt(1),
		})
	}
	blockCtx := vm.BlockContext{
		CanTransfer: CanTransfer, Transfer: Transfer,
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
		GasLimit:    gasLimit,
		BlockNumber: big.NewInt(1),
		Time:        1,
		BaseFee:     big.NewInt(0),
		Random:      &common.Hash{},
	}
	newState := func() *state.StateDB {
		db, err := state.New(genesis.Root(), state.NewDatabase(tdb, nil))
		if err != nil {
			t.Fatalf("state: %v", err)
		}
		return db
	}
	toMsg := func(tx *types.Transaction) *Message {
		m, err := TransactionToMessage(tx, signer, blockCtx.BaseFee)
		if err != nil {
			t.Fatalf("to message: %v", err)
		}
		return m
	}
	runSerial := func(txs types.Transactions) error {
		db := newState()
		gp := new(GasPool).AddGas(gasLimit)
		var used uint64
		for i, tx := range txs {
			db.SetTxContext(tx.Hash(), i)
			evm := vm.NewEVM(blockCtx, db, cfg, vm.Config{})
			if _, err := ApplyTransactionWithEVM(toMsg(tx), gp, db, blockCtx.BlockNumber, common.Hash{}, blockCtx.Time, tx, &used, evm); err != nil {
				return err
			}
		}
		return nil
	}

	tx0 := mk(keyA, burner, 80_000)
	db := newState()
	var used0 uint64
	evm := vm.NewEVM(blockCtx, db, cfg, vm.Config{})
	if _, err := ApplyTransactionWithEVM(toMsg(tx0), new(GasPool).AddGas(gasLimit), db, blockCtx.BlockNumber, common.Hash{}, blockCtx.Time, tx0, &used0, evm); err != nil {
		t.Fatalf("tx0: %v", err)
	}
	headroom := gasLimit - used0

	tests := []struct {
		name    string
		tx1Gas  uint64
		wantErr bool
	}{
		{"gas limit equals headroom", headroom, false},
		{"gas limit exceeds headroom", headroom + 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			txs := types.Transactions{tx0, mk(keyB, sink, tt.tx1Gas)}

			serialErr := runSerial(txs)
			if gotErr := serialErr != nil; gotErr != tt.wantErr {
				t.Fatalf("serial err = %v, wantErr %v", serialErr, tt.wantErr)
			}
			if tt.wantErr && !errors.Is(serialErr, ErrGasLimitReached) {
				t.Fatalf("serial err = %v, want ErrGasLimitReached", serialErr)
			}

			tasks := make([]V2Task, len(txs))
			for i, tx := range txs {
				tasks[i] = V2Task{Index: i, Tx: tx, Msg: toMsg(tx)}
			}
			res := ExecuteV2BlockSTM(context.Background(), tasks, newState(), blockstm.NewMVStore(),
				blockstm.NewMVBalanceStore(), blockCtx, common.Hash{}, vm.Config{}, cfg, gasLimit, 4, newState(), nil, nil)
			if tt.wantErr {
				if res.ExecErrIdx != 1 || !errors.Is(res.ExecErr, ErrGasLimitReached) {
					t.Fatalf("V2 ExecErrIdx = %d, err = %v; want tx 1 rejected with ErrGasLimitReached", res.ExecErrIdx, res.ExecErr)
				}
				return
			}
			if res.ExecErrIdx >= 0 || res.PanickedIdx >= 0 || res.ReadErr != nil {
				t.Fatalf("V2 rejected a valid block: ExecErrIdx = %d, err = %v, panicked = %d, readErr = %v",
					res.ExecErrIdx, res.ExecErr, res.PanickedIdx, res.ReadErr)
			}
		})
	}
}

// TestV2BlockGasHeadroomImport checks that a block is rejected on import,
// whichever processor decides, when one of its txs has a gas limit above the
// block gas left.
func TestV2BlockGasHeadroomImport(t *testing.T) {
	keyA := delegatedSenderKey(33)
	keyB := delegatedSenderKey(34)
	// runtime: SSTORE(0, 1); SSTORE(1, 2); STOP
	burner := common.HexToAddress("0x00000000000000000000000000000000000b0e01")
	sink := common.HexToAddress("0x00000000000000000000000000000000000b0e02")

	chainConfig := *params.AllEthashProtocolChanges
	borConfig := *chainConfig.Bor
	borConfig.MadhugiriBlock = big.NewInt(0)
	chainConfig.Bor = &borConfig
	bal := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
	genesis := &Genesis{
		Config:   &chainConfig,
		GasLimit: 100_000,
		BaseFee:  big.NewInt(params.InitialBaseFee),
		Alloc: types.GenesisAlloc{
			crypto.PubkeyToAddress(keyA.PublicKey): {Balance: bal},
			crypto.PubkeyToAddress(keyB.PublicKey): {Balance: bal},
			burner:                                 {Code: common.FromHex("600160005560026001550000")},
		},
	}
	signer := types.LatestSigner(genesis.Config)
	price := big.NewInt(params.BorDefaultMinerGasPrice)
	tx0 := types.MustSignNewTx(keyA, signer, &types.LegacyTx{To: &burner, Gas: 80_000, GasPrice: price})
	tx1 := types.MustSignNewTx(keyB, signer, &types.LegacyTx{To: &sink, Gas: 50_000, GasPrice: price, Value: big.NewInt(1)})

	_, blocks, _ := GenerateChainWithGenesis(genesis, ethash.NewFaker(), 1, func(_ int, b *BlockGen) {
		b.AddTx(tx0)
		// The generator applies the gas pool too; refill it to include tx1.
		b.gasPool = new(GasPool).AddGas(b.header.GasLimit)
		b.AddTx(tx1)
	})

	newSerialChain := func(t *testing.T) *BlockChain {
		chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(chain.Stop)
		return chain
	}
	tests := []struct {
		name     string
		newChain func(t *testing.T) *BlockChain
	}{
		{"serial", newSerialChain},
		{"v2 enforced", func(t *testing.T) *BlockChain { return newV2Chain(t, genesis, true, nil) }},
		{"v2 with serial", func(t *testing.T) *BlockChain { return newV2Chain(t, genesis, false, nil) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chain := tt.newChain(t)
			if _, err := chain.InsertChain(blocks, false); !errors.Is(err, ErrGasLimitReached) {
				t.Fatalf("InsertChain err = %v, want ErrGasLimitReached", err)
			}
			if head := chain.CurrentBlock().Number.Uint64(); head != 0 {
				t.Fatalf("head = %d, want 0", head)
			}
		})
	}
}
