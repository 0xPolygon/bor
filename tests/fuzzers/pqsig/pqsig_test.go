// Copyright 2026 The go-ethereum Authors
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

// Package pqsig differentially fuzzes the post-quantum signature verifier
// behind the ML-DSA-65 precompile against an independent implementation: Go's
// crypto/mldsa vs circl.
package pqsig

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"fmt"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

// mutate applies byte edits (3 bytes each: big-endian position, xor value)
// to a copy of b.
func mutate(b, edits []byte) []byte {
	out := bytes.Clone(b)
	for i := 0; i+2 < len(edits); i += 3 {
		pos := (int(edits[i])<<8 | int(edits[i+1])) % len(out)
		out[pos] ^= edits[i+2]
	}
	return out
}

// fuzzMLDSA65 signs a message with a key derived from data, mutates
// pk || sig || msg, and checks that Go and circl agree. Any mutation that
// changes the input must be rejected by both.
func fuzzMLDSA65(data []byte) {
	if len(data) < 34 {
		return
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), data[:32])
	if err != nil {
		panic(err)
	}
	msgLen := int(data[32]) % 64
	if len(data) < 33+msgLen {
		return
	}
	msg, edits := data[33:33+msgLen], data[33+msgLen:]
	sig, err := sk.SignDeterministic(msg, crypto.Hash(0))
	if err != nil {
		panic(err)
	}
	orig := concat(sk.PublicKey().Bytes(), sig, msg)
	in := mutate(orig, edits)
	pk, s, m := in[:mldsa.MLDSA65PublicKeySize], in[mldsa.MLDSA65PublicKeySize:mldsa.MLDSA65PublicKeySize+mldsa.MLDSA65SignatureSize], in[mldsa.MLDSA65PublicKeySize+mldsa.MLDSA65SignatureSize:]

	goOK := false
	if key, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pk); err == nil {
		goOK = mldsa.Verify(key, m, s, nil) == nil
	}
	circlOK := false
	var ckey mldsa65.PublicKey
	if ckey.UnmarshalBinary(pk) == nil {
		circlOK = mldsa65.Verify(&ckey, m, nil, s)
	}
	if goOK != circlOK {
		panic(fmt.Sprintf("ML-DSA-65 mismatch: go %v circl %v, input %x", goOK, circlOK, in))
	}
	if changed := !bytes.Equal(in, orig); goOK == changed {
		panic(fmt.Sprintf("ML-DSA-65 verdict %v with changed=%v, input %x", goOK, changed, in))
	}
}

func concat(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}

func FuzzMLDSA65(f *testing.F) {
	f.Add([]byte{})                             // too short for a key seed
	f.Add(append(make([]byte, 32), 0x3f, 0x00)) // message longer than the data
	f.Add(make([]byte, 40))
	f.Add(append(make([]byte, 33), 0x0c, 0xae, 0x01)) // hint area
	f.Fuzz(func(t *testing.T, data []byte) {
		fuzzMLDSA65(data)
	})
}
