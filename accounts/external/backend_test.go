// Copyright 2019 The go-ethereum Authors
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

package external

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/holiman/uint256"
)

type fakeClef struct {
	sign func(*apitypes.SendTxArgs) (*types.Transaction, error)
}

func (f *fakeClef) SignTransaction(_ context.Context, args *apitypes.SendTxArgs) (*signTransactionResult, error) {
	tx, err := f.sign(args)
	if err != nil {
		return nil, err
	}

	return &signTransactionResult{Tx: tx}, nil
}

func newTestSigner(t *testing.T, sign func(*apitypes.SendTxArgs) (*types.Transaction, error)) *ExternalSigner {
	t.Helper()

	srv := rpc.NewServer("", 0, 0)
	if err := srv.RegisterName("account", &fakeClef{sign: sign}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(srv.Stop)

	client := rpc.DialInProc(srv)
	t.Cleanup(client.Close)

	return &ExternalSigner{client: client}
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	return key
}

func TestSignTxChecksSignerResponse(t *testing.T) {
	key := newKey(t)
	other := newKey(t)
	account := accounts.Account{Address: crypto.PubkeyToAddress(key.PublicKey)}
	chainID := big.NewInt(1337)
	to := common.Address{1}

	newTx := func() *types.Transaction {
		return types.NewTx(&types.DynamicFeeTx{
			ChainID: chainID, Nonce: 3, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(10),
			Gas: 21000, To: &to, Value: big.NewInt(5),
		})
	}
	tests := []struct {
		name    string
		respond func() (*types.Transaction, error)
		wantErr string
	}{
		{"matching", func() (*types.Transaction, error) {
			return types.SignTx(newTx(), types.LatestSignerForChainID(chainID), key)
		}, ""},
		{"different value", func() (*types.Transaction, error) {
			tx := types.NewTx(&types.DynamicFeeTx{
				ChainID: chainID, Nonce: 3, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(10),
				Gas: 21000, To: &to, Value: big.NewInt(6),
			})

			return types.SignTx(tx, types.LatestSignerForChainID(chainID), key)
		}, "differs from the request"},
		{"different chain", func() (*types.Transaction, error) {
			tx := types.NewTx(&types.DynamicFeeTx{
				ChainID: big.NewInt(1), Nonce: 3, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(10),
				Gas: 21000, To: &to, Value: big.NewInt(5),
			})

			return types.SignTx(tx, types.LatestSignerForChainID(big.NewInt(1)), key)
		}, "chain id"},
		{"no transaction", func() (*types.Transaction, error) { return nil, nil }, "no transaction"},
		{"signer error", func() (*types.Transaction, error) { return nil, errors.New("denied") }, "denied"},
		{"unsigned", func() (*types.Transaction, error) { return newTx(), nil }, "unrecoverable"},
		{"different signer", func() (*types.Transaction, error) {
			return types.SignTx(newTx(), types.LatestSignerForChainID(chainID), other)
		}, "requested"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSigner(t, func(*apitypes.SendTxArgs) (*types.Transaction, error) { return tc.respond() })

			got, err := s.SignTx(account, newTx(), chainID)
			if tc.wantErr == "" && (err != nil || got == nil || got.Hash() == (common.Hash{})) {
				t.Fatalf("unexpected result: %v, %v", got, err)
			}

			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got error %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestSignTxRejectsSetCode(t *testing.T) {
	key := newKey(t)
	account := accounts.Account{Address: crypto.PubkeyToAddress(key.PublicKey)}
	called := false
	s := newTestSigner(t, func(*apitypes.SendTxArgs) (*types.Transaction, error) {
		called = true
		return nil, nil
	})

	tx := types.NewTx(&types.SetCodeTx{
		ChainID: uint256.NewInt(1337), Gas: 100000, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(10),
		AuthList: []types.SetCodeAuthorization{{Address: common.Address{2}}},
	})

	if _, err := s.SignTx(account, tx, big.NewInt(1337)); err == nil || !strings.Contains(err.Error(), "set-code") {
		t.Fatalf("got error %v, want set-code rejection", err)
	}

	if called {
		t.Fatal("signer was contacted for a set-code transaction")
	}
}

func TestSignTxLegacyChecksSigner(t *testing.T) {
	key := newKey(t)
	other := newKey(t)
	account := accounts.Account{Address: crypto.PubkeyToAddress(key.PublicKey)}
	chainID := big.NewInt(1337)
	to := common.Address{1}
	newTx := func() *types.Transaction {
		return types.NewTx(&types.LegacyTx{Nonce: 1, GasPrice: big.NewInt(10), Gas: 21000, To: &to})
	}

	tests := []struct {
		name      string
		signer    types.Signer
		requested *big.Int
		wantErr   bool
	}{
		{"protected", types.NewEIP155Signer(chainID), chainID, false},
		{"protected for another chain", types.NewEIP155Signer(big.NewInt(1)), chainID, true},
		{"unprotected for requested chain", types.HomesteadSigner{}, chainID, true},
		{"unprotected, chain left to signer", types.HomesteadSigner{}, nil, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			signed := func(k *ecdsa.PrivateKey) func(*apitypes.SendTxArgs) (*types.Transaction, error) {
				return func(*apitypes.SendTxArgs) (*types.Transaction, error) {
					return types.SignTx(newTx(), tc.signer, k)
				}
			}

			_, err := newTestSigner(t, signed(key)).SignTx(account, newTx(), tc.requested)
			if (err != nil) != tc.wantErr {
				t.Fatalf("got error %v, wantErr %v", err, tc.wantErr)
			}

			if tc.wantErr {
				return
			}

			if _, err := newTestSigner(t, signed(other)).SignTx(account, newTx(), tc.requested); err == nil {
				t.Fatal("expected signer mismatch error")
			}
		})
	}
}

func TestSignTxAllowsSignerEdits(t *testing.T) {
	key := newKey(t)
	account := accounts.Account{Address: crypto.PubkeyToAddress(key.PublicKey)}
	chainID := big.NewInt(1337)
	to, other := common.Address{1}, common.Address{2}
	al := types.AccessList{{Address: to, StorageKeys: []common.Hash{{1}}}}
	request := &types.DynamicFeeTx{
		ChainID: chainID, Nonce: 3, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(10),
		Gas: 21000, To: &to, Value: big.NewInt(5), Data: []byte{1}, AccessList: al,
	}

	tests := []struct {
		name    string
		edit    func(*types.DynamicFeeTx)
		wantErr bool
	}{
		{"nonce, gas and fees", func(tx *types.DynamicFeeTx) {
			tx.Nonce, tx.Gas, tx.GasTipCap, tx.GasFeeCap = 4, 30000, big.NewInt(2), big.NewInt(20)
		}, false},
		{"recipient", func(tx *types.DynamicFeeTx) { tx.To = &other }, true},
		{"chain id", func(tx *types.DynamicFeeTx) { tx.ChainID = big.NewInt(1) }, true},
		{"contract creation", func(tx *types.DynamicFeeTx) { tx.To = nil }, true},
		{"data", func(tx *types.DynamicFeeTx) { tx.Data = []byte{2} }, true},
		{"access list address", func(tx *types.DynamicFeeTx) {
			tx.AccessList = types.AccessList{{Address: other, StorageKeys: []common.Hash{{1}}}}
		}, true},
		{"access list keys", func(tx *types.DynamicFeeTx) {
			tx.AccessList = types.AccessList{{Address: to, StorageKeys: []common.Hash{{2}}}}
		}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSigner(t, func(*apitypes.SendTxArgs) (*types.Transaction, error) {
				inner := *request
				tc.edit(&inner)

				return types.SignTx(types.NewTx(&inner), types.LatestSignerForChainID(inner.ChainID), key)
			})

			_, err := s.SignTx(account, types.NewTx(request), nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("got error %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestSignTxRejectsOtherType(t *testing.T) {
	key := newKey(t)
	account := accounts.Account{Address: crypto.PubkeyToAddress(key.PublicKey)}
	to := common.Address{1}
	request := types.NewTx(&types.DynamicFeeTx{
		ChainID: new(big.Int), Nonce: 3, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(10),
		Gas: 21000, To: &to, Value: big.NewInt(5),
	})
	s := newTestSigner(t, func(*apitypes.SendTxArgs) (*types.Transaction, error) {
		legacy := types.NewTx(&types.LegacyTx{Nonce: 3, GasPrice: big.NewInt(10), Gas: 21000, To: &to, Value: big.NewInt(5)})
		return types.SignTx(legacy, types.HomesteadSigner{}, key)
	})

	if _, err := s.SignTx(account, request, nil); err == nil || !strings.Contains(err.Error(), "tx type") {
		t.Fatalf("got error %v, want tx type mismatch", err)
	}
}

func TestSignTxBlobKeepsBlobFeeCap(t *testing.T) {
	key := newKey(t)
	account := accounts.Account{Address: crypto.PubkeyToAddress(key.PublicKey)}
	chainID := big.NewInt(1337)

	var blob kzg4844.Blob
	commitment, err := kzg4844.BlobToCommitment(&blob)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := kzg4844.ComputeBlobProof(&blob, commitment)
	if err != nil {
		t.Fatal(err)
	}
	sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion0, []kzg4844.Blob{blob}, []kzg4844.Commitment{commitment}, []kzg4844.Proof{proof})
	request := types.NewTx(&types.BlobTx{
		ChainID: uint256.MustFromBig(chainID), Nonce: 1, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(10),
		Gas: 21000, To: common.Address{1}, BlobFeeCap: uint256.NewInt(7),
		BlobHashes: sidecar.BlobHashes(), Sidecar: sidecar,
	})

	// Sign what the request args describe, as Clef does.
	s := newTestSigner(t, func(args *apitypes.SendTxArgs) (*types.Transaction, error) {
		tx, err := args.ToTransaction()
		if err != nil {
			return nil, err
		}

		return types.SignTx(tx, types.LatestSignerForChainID(chainID), key)
	})

	got, err := s.SignTx(account, request, chainID)
	if err != nil {
		t.Fatal(err)
	}

	if got.BlobGasFeeCap().Cmp(big.NewInt(7)) != 0 {
		t.Fatalf("blob fee cap %v, want 7", got.BlobGasFeeCap())
	}

	for name, edit := range map[string]func(*types.BlobTx){
		"blob hashes":  func(tx *types.BlobTx) { tx.BlobHashes = []common.Hash{{1}} },
		"blob fee cap": func(tx *types.BlobTx) { tx.BlobFeeCap = uint256.NewInt(8) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestSigner(t, func(*apitypes.SendTxArgs) (*types.Transaction, error) {
				inner := &types.BlobTx{
					ChainID: uint256.MustFromBig(chainID), Nonce: 1, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(10),
					Gas: 21000, To: common.Address{1}, BlobFeeCap: uint256.NewInt(7), BlobHashes: sidecar.BlobHashes(),
				}
				edit(inner)

				return types.SignTx(types.NewTx(inner), types.LatestSignerForChainID(chainID), key)
			})

			if _, err := s.SignTx(account, request, chainID); err == nil || !strings.Contains(err.Error(), "differs from the request") {
				t.Fatalf("got error %v, want a mismatch", err)
			}
		})
	}
}

func TestSignTxContractCreation(t *testing.T) {
	key := newKey(t)
	account := accounts.Account{Address: crypto.PubkeyToAddress(key.PublicKey)}
	chainID := big.NewInt(1337)
	request := types.NewTx(&types.DynamicFeeTx{
		ChainID: chainID, Nonce: 3, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(10), Gas: 100000, Data: []byte{1},
	})
	s := newTestSigner(t, func(*apitypes.SendTxArgs) (*types.Transaction, error) {
		return types.SignTx(request, types.LatestSignerForChainID(chainID), key)
	})

	if _, err := s.SignTx(account, request, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSignTxBlobNeedsSidecar(t *testing.T) {
	called := false
	s := newTestSigner(t, func(*apitypes.SendTxArgs) (*types.Transaction, error) {
		called = true
		return nil, nil
	})
	tx := types.NewTx(&types.BlobTx{ChainID: uint256.NewInt(1337), Gas: 21000, BlobHashes: []common.Hash{{1}}})

	if _, err := s.SignTx(accounts.Account{}, tx, nil); err == nil || !strings.Contains(err.Error(), "blobs must be present") {
		t.Fatalf("got error %v, want missing blobs", err)
	}

	if called {
		t.Fatal("signer was contacted without blobs")
	}
}
