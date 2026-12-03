package main

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// The probe stores ecrecover's result: the real signer without a remap, the
// remap target with one.
func TestProbeStoresEcrecoverResult(t *testing.T) {
	key, _ := crypto.GenerateKey()
	digest := crypto.Keccak256Hash([]byte("probe"))
	sig, _ := crypto.Sign(digest[:], key)

	input := make([]byte, 128)
	copy(input[0:32], digest[:])
	input[63] = sig[64] + 27
	copy(input[64:96], sig[0:32])
	copy(input[96:128], sig[32:64])

	target := common.HexToAddress("0x7a29e7")

	run := func(table *vm.ShadowEcrecoverTable) common.Address {
		db := state.NewDatabaseForTesting()
		st, _ := state.New(common.Hash{}, db)
		st.SetCode(probeAddr, hexutil.MustDecode(probeCode), tracing.CodeChangeUnspecified)

		cfg := &runtime.Config{State: st, ChainConfig: params.TestChainConfig}
		cfg.EVMConfig.ShadowEcrecover = table
		if _, _, err := runtime.Call(probeAddr, input, cfg); err != nil {
			t.Fatal(err)
		}

		return common.BytesToAddress(st.GetState(probeAddr, common.Hash{}).Bytes())
	}

	if got := run(nil); got != crypto.PubkeyToAddress(key.PublicKey) {
		t.Fatalf("no remap: want real signer, got %s", got)
	}

	table := vm.NewShadowEcrecoverTable()
	table.Register(digest, target)
	if got := run(table); got != target {
		t.Fatalf("remap: want %s, got %s", target, got)
	}
}
