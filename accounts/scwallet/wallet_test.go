// Copyright 2018 The go-ethereum Authors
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

package scwallet

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestCheckSigner(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	other, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	hash := crypto.Keccak256([]byte("data"))
	account := accounts.Account{Address: crypto.PubkeyToAddress(key.PublicKey)}

	sig, err := crypto.Sign(hash, key)
	if err != nil {
		t.Fatal(err)
	}

	otherSig, err := crypto.Sign(hash, other)
	if err != nil {
		t.Fatal(err)
	}

	got, err := checkSigner(account, hash, sig, nil)
	if err != nil || !bytes.Equal(got, sig) {
		t.Fatalf("got %x, %v", got, err)
	}

	if got, err := checkSigner(account, hash, otherSig, nil); err == nil || got != nil || !strings.Contains(err.Error(), "signer mismatch") {
		t.Fatalf("got %x, %v, want signer mismatch", got, err)
	}

	if _, err := checkSigner(account, hash, sig[:10], nil); err == nil || !strings.Contains(err.Error(), "invalid signature") {
		t.Fatalf("got %v, want invalid signature", err)
	}

	if _, err := checkSigner(account, hash, sig, errors.New("card error")); err == nil || err.Error() != "card error" {
		t.Fatalf("got %v, want card error", err)
	}
}
