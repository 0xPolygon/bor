package vm

import (
	"bytes"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// ecrecoverInput builds the 128-byte precompile input for a real signature
// over digest by a fresh key, and returns the signer address.
func ecrecoverInput(t *testing.T, digest common.Hash) ([]byte, common.Address) {
	t.Helper()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		t.Fatal(err)
	}

	input := make([]byte, 128)
	copy(input[0:32], digest[:])
	input[63] = sig[64] + 27
	copy(input[64:96], sig[0:32])
	copy(input[96:128], sig[32:64])

	return input, crypto.PubkeyToAddress(key.PublicKey)
}

func TestShadowEcrecover_RemapsRegisteredDigestOnly(t *testing.T) {
	digest := crypto.Keccak256Hash([]byte("order"))
	input, signer := ecrecoverInput(t, digest)
	realUser := common.HexToAddress("0x00000000000000000000000000000000000beef1")

	table := NewShadowEcrecoverTable()
	evm := &EVM{}
	evm.Config.ShadowEcrecover = table
	p := &ecrecover{}

	// Not registered: the real signer comes back.
	ret, _, err := evm.runPrecompile(p, ecrecoverAddr, input, 10000)
	if err != nil {
		t.Fatal(err)
	}

	if common.BytesToAddress(ret) != signer {
		t.Fatalf("unregistered digest: want signer %s, got %x", signer, ret)
	}

	// Registered: the registered address comes back, gas unchanged.
	table.Register(digest, realUser)

	ret, left, err := evm.runPrecompile(p, ecrecoverAddr, input, 10000)
	if err != nil {
		t.Fatal(err)
	}

	if common.BytesToAddress(ret) != realUser || len(ret) != 32 {
		t.Fatalf("registered digest: want %s, got %x", realUser, ret)
	}

	if left != 10000-p.RequiredGas(input) {
		t.Fatalf("gas changed by remap: left %d", left)
	}

	// Other precompile addresses are never remapped.
	ret, _, err = evm.runPrecompile(&stubPrecompile{gasCost: 1}, common.BytesToAddress([]byte{0x02}), input, 10000)
	if err != nil || !bytes.Equal(ret, []byte{0xab}) {
		t.Fatalf("non-ecrecover address touched: %x %v", ret, err)
	}
}

// The ecrecover cache must keep the REAL result, so an A/B of the precompile
// cache stays valid and a non-shadow EVM sharing the cache is never polluted.
func TestShadowEcrecover_CacheStoresRealResult(t *testing.T) {
	digest := crypto.Keccak256Hash([]byte("order-2"))
	input, signer := ecrecoverInput(t, digest)
	realUser := common.HexToAddress("0x00000000000000000000000000000000000beef2")

	cache := NewEcrecoverCache()
	table := NewShadowEcrecoverTable()
	table.Register(digest, realUser)

	shadowEVM := &EVM{}
	shadowEVM.Config.EcrecoverCache = cache
	shadowEVM.Config.ShadowEcrecover = table

	ret, _, err := shadowEVM.runPrecompile(&ecrecover{}, ecrecoverAddr, input, 10000)
	if err != nil || common.BytesToAddress(ret) != realUser {
		t.Fatalf("shadow EVM: want %s, got %x (%v)", realUser, ret, err)
	}

	var key [128]byte
	copy(key[:], input)

	cached, ok := cache.Load(key)
	if !ok || common.BytesToAddress(cached) != signer {
		t.Fatalf("cache must hold the real signer %s, got %x (ok=%v)", signer, cached, ok)
	}

	// A production EVM sharing the cache sees the real signer on a hit.
	prodEVM := &EVM{}
	prodEVM.Config.EcrecoverCache = cache

	ret, _, err = prodEVM.runPrecompile(&ecrecover{}, ecrecoverAddr, input, 10000)
	if err != nil || common.BytesToAddress(ret) != signer {
		t.Fatalf("production EVM: want real signer %s, got %x (%v)", signer, ret, err)
	}
}

func TestShadowEcrecover_InvalidSignatureNotRemapped(t *testing.T) {
	digest := crypto.Keccak256Hash([]byte("bad"))
	table := NewShadowEcrecoverTable()
	table.Register(digest, common.HexToAddress("0x01"))

	evm := &EVM{}
	evm.Config.ShadowEcrecover = table

	input := make([]byte, 128) // v = 0: invalid, real recovery returns empty
	copy(input[0:32], digest[:])

	ret, _, err := evm.runPrecompile(&ecrecover{}, ecrecoverAddr, input, 10000)
	if err != nil || len(ret) != 0 {
		t.Fatalf("invalid signature must stay empty, got %x (%v)", ret, err)
	}
}

func TestShadowEcrecover_Prune(t *testing.T) {
	table := NewShadowEcrecoverTable()
	table.Register(common.HexToHash("0x01"), common.HexToAddress("0x01"))

	if n := table.Prune(time.Now().Add(-time.Hour)); n != 0 {
		t.Fatalf("pruned fresh entry: %d", n)
	}

	if n := table.Prune(time.Now().Add(time.Second)); n != 1 {
		t.Fatalf("want 1 pruned, got %d", n)
	}
}
