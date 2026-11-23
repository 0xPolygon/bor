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
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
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

func TestSignTxChecksSignerResponse(t *testing.T) {
	key, _ := crypto.GenerateKey()
	other, _ := crypto.GenerateKey()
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
	key, _ := crypto.GenerateKey()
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
	key, _ := crypto.GenerateKey()
	other, _ := crypto.GenerateKey()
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
