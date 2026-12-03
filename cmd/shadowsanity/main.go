// Command shadowsanity builds the inputs of the live-shadow sanity test
// (lab only): throwaway operator keys, an overlay that funds them and
// installs a probe contract, ecrecover remap registrations and two signed
// synthetic transactions.
//
// The probe contract copies 128 bytes of calldata (digest, v, r, s), calls
// the ecrecover precompile and stores the 32-byte result in slot 0. With a
// remap registered for the digest, slot 0 holds the remap target instead of
// the real signer, so the state root depends on the remap.
//
//	tx1: digest D1, registered on producer AND importer -> roots match
//	tx2: digest D2, registered on the producer ONLY     -> importer rejects
package main

import (
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// calldatacopy(0,0,128); staticcall(gas,1,0,128,0x80,32); pop; sstore(0, mload(0x80)); stop
const probeCode = "0x60806000600037602060806080600060015afa5060805160005500"

var probeAddr = common.HexToAddress("0x00000000000000000000000000000000005ad0c1")

type signer struct {
	Digest  common.Hash    `json:"digest"`
	Address common.Address `json:"address"`
}

type plan struct {
	Probe         common.Address    `json:"probe"`
	Target        common.Address    `json:"target"`     // remap result
	RealSigner    common.Address    `json:"realSigner"` // what ecrecover really returns
	Operators     []common.Address  `json:"operators"`
	RegisterBoth  []signer          `json:"registerBoth"`
	RegisterPOnly []signer          `json:"registerProducerOnly"`
	Tx1           hexutil.Bytes     `json:"tx1"`
	Tx1Hash       common.Hash       `json:"tx1Hash"`
	Tx2           hexutil.Bytes     `json:"tx2"`
	Tx2Hash       common.Hash       `json:"tx2Hash"`
	Notes         map[string]string `json:"notes"`
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func hexKey(k *ecdsa.PrivateKey) string { return hexutil.Encode(crypto.FromECDSA(k)) }

func main() {
	out := os.Args[1]
	must(os.MkdirAll(out, 0o700))

	chainID := big.NewInt(137)
	txSigner := types.LatestSignerForChainID(chainID)

	op1, _ := crypto.GenerateKey()
	op2, _ := crypto.GenerateKey()
	orderKey, _ := crypto.GenerateKey() // signs the digests (a valid signature, so real ecrecover succeeds)
	target := common.HexToAddress("0x000000000000000000000000000000007a29e700")

	ops := []common.Address{crypto.PubkeyToAddress(op1.PublicKey), crypto.PubkeyToAddress(op2.PublicKey)}

	// Overlay: 1000 POL per operator + the probe contract.
	bal := hexutil.EncodeBig(new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18)))
	overlay := map[string]any{"accounts": map[string]any{
		ops[0].Hex():    map[string]any{"balance": bal},
		ops[1].Hex():    map[string]any{"balance": bal},
		probeAddr.Hex(): map[string]any{"code": probeCode},
	}}
	ob, _ := json.MarshalIndent(overlay, "", " ")
	must(os.WriteFile(filepath.Join(out, "overlay.json"), append(ob, '\n'), 0o644))
	must(os.WriteFile(filepath.Join(out, "operators.txt"), []byte(ops[0].Hex()+"\n"+ops[1].Hex()+"\n"), 0o644))

	calldata := func(digest common.Hash) []byte {
		sig, err := crypto.Sign(digest[:], orderKey)
		must(err)
		data := make([]byte, 128)
		copy(data[0:32], digest[:])
		data[63] = sig[64] + 27
		copy(data[64:96], sig[0:32])
		copy(data[96:128], sig[32:64])
		return data
	}

	mkTx := func(key *ecdsa.PrivateKey, data []byte) *types.Transaction {
		tx, err := types.SignNewTx(key, txSigner, &types.DynamicFeeTx{
			ChainID:   chainID,
			Nonce:     0, // shadow rule: one nonce-0 tx per operator per block
			GasTipCap: big.NewInt(100e9),
			GasFeeCap: big.NewInt(20_000e9),
			Gas:       200_000,
			To:        &probeAddr,
			Data:      data,
		})
		must(err)
		return tx
	}

	d1 := crypto.Keccak256Hash([]byte("shadow-sanity-d1"), crypto.FromECDSAPub(&orderKey.PublicKey))
	d2 := crypto.Keccak256Hash([]byte("shadow-sanity-d2"), crypto.FromECDSAPub(&orderKey.PublicKey))
	tx1 := mkTx(op1, calldata(d1))
	tx2 := mkTx(op2, calldata(d2))
	raw1, _ := tx1.MarshalBinary()
	raw2, _ := tx2.MarshalBinary()

	p := plan{
		Probe:         probeAddr,
		Target:        target,
		RealSigner:    crypto.PubkeyToAddress(orderKey.PublicKey),
		Operators:     ops,
		RegisterBoth:  []signer{{Digest: d1, Address: target}},
		RegisterPOnly: []signer{{Digest: d2, Address: target}},
		Tx1:           raw1, Tx1Hash: tx1.Hash(),
		Tx2: raw2, Tx2Hash: tx2.Hash(),
		Notes: map[string]string{
			"tx1": "remap registered on both nodes: importer must import with a matching root",
			"tx2": "remap registered on the producer only: importer must reject (root mismatch)",
		},
	}
	pb, _ := json.MarshalIndent(p, "", " ")
	must(os.WriteFile(filepath.Join(out, "plan.json"), append(pb, '\n'), 0o644))

	keys := map[string]string{"op1": hexKey(op1), "op2": hexKey(op2), "orderKey": hexKey(orderKey)}
	kb, _ := json.MarshalIndent(keys, "", " ")
	must(os.WriteFile(filepath.Join(out, "keys.json"), append(kb, '\n'), 0o600))

	fmt.Println("operators", ops[0].Hex(), ops[1].Hex(), "probe", probeAddr.Hex(), "tx1", tx1.Hash().Hex(), "tx2", tx2.Hash().Hex())
}
