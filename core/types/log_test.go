// Copyright 2016 The go-ethereum Authors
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

package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/rand"
	"reflect"
	"strconv"
	"testing"

	"github.com/davecgh/go-spew/spew"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

var marshalLogSink []byte

var unmarshalLogTests = map[string]struct {
	input     string
	want      *Log
	wantError error
}{
	"ok": {
		input: `{"address":"0xecf8f87f810ecf450940c9f60066b4a7a501d6a7","blockHash":"0x656c34545f90a730a19008c0e7a7cd4fb3895064b48d6d69761bd5abad681056","blockNumber":"0x1ecfa4","data":"0x000000000000000000000000000000000000000000000001a055690d9db80000","logIndex":"0x2","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef","0x00000000000000000000000080b2c9d7cbbf30a1b0fc8983c647d754c6525615"],"transactionHash":"0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e","transactionIndex":"0x3"}`,
		want: &Log{
			Address:     common.HexToAddress("0xecf8f87f810ecf450940c9f60066b4a7a501d6a7"),
			BlockHash:   common.HexToHash("0x656c34545f90a730a19008c0e7a7cd4fb3895064b48d6d69761bd5abad681056"),
			BlockNumber: 2019236,
			Data:        hexutil.MustDecode("0x000000000000000000000000000000000000000000000001a055690d9db80000"),
			Index:       2,
			TxIndex:     3,
			TxHash:      common.HexToHash("0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e"),
			Topics: []common.Hash{
				common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"),
				common.HexToHash("0x00000000000000000000000080b2c9d7cbbf30a1b0fc8983c647d754c6525615"),
			},
		},
	},
	"empty data": {
		input: `{"address":"0xecf8f87f810ecf450940c9f60066b4a7a501d6a7","blockHash":"0x656c34545f90a730a19008c0e7a7cd4fb3895064b48d6d69761bd5abad681056","blockNumber":"0x1ecfa4","data":"0x","logIndex":"0x2","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef","0x00000000000000000000000080b2c9d7cbbf30a1b0fc8983c647d754c6525615"],"transactionHash":"0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e","transactionIndex":"0x3"}`,
		want: &Log{
			Address:     common.HexToAddress("0xecf8f87f810ecf450940c9f60066b4a7a501d6a7"),
			BlockHash:   common.HexToHash("0x656c34545f90a730a19008c0e7a7cd4fb3895064b48d6d69761bd5abad681056"),
			BlockNumber: 2019236,
			Data:        []byte{},
			Index:       2,
			TxIndex:     3,
			TxHash:      common.HexToHash("0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e"),
			Topics: []common.Hash{
				common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"),
				common.HexToHash("0x00000000000000000000000080b2c9d7cbbf30a1b0fc8983c647d754c6525615"),
			},
		},
	},
	"missing block fields (pending logs)": {
		input: `{"address":"0xecf8f87f810ecf450940c9f60066b4a7a501d6a7","data":"0x","logIndex":"0x0","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"],"transactionHash":"0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e","transactionIndex":"0x3"}`,
		want: &Log{
			Address:     common.HexToAddress("0xecf8f87f810ecf450940c9f60066b4a7a501d6a7"),
			BlockHash:   common.Hash{},
			BlockNumber: 0,
			Data:        []byte{},
			Index:       0,
			TxIndex:     3,
			TxHash:      common.HexToHash("0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e"),
			Topics: []common.Hash{
				common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"),
			},
		},
	},
	"Removed: true": {
		input: `{"address":"0xecf8f87f810ecf450940c9f60066b4a7a501d6a7","blockHash":"0x656c34545f90a730a19008c0e7a7cd4fb3895064b48d6d69761bd5abad681056","blockNumber":"0x1ecfa4","data":"0x","logIndex":"0x2","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"],"transactionHash":"0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e","transactionIndex":"0x3","removed":true}`,
		want: &Log{
			Address:     common.HexToAddress("0xecf8f87f810ecf450940c9f60066b4a7a501d6a7"),
			BlockHash:   common.HexToHash("0x656c34545f90a730a19008c0e7a7cd4fb3895064b48d6d69761bd5abad681056"),
			BlockNumber: 2019236,
			Data:        []byte{},
			Index:       2,
			TxIndex:     3,
			TxHash:      common.HexToHash("0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e"),
			Topics: []common.Hash{
				common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"),
			},
			Removed: true,
		},
	},
	"missing data": {
		input:     `{"address":"0xecf8f87f810ecf450940c9f60066b4a7a501d6a7","blockHash":"0x656c34545f90a730a19008c0e7a7cd4fb3895064b48d6d69761bd5abad681056","blockNumber":"0x1ecfa4","logIndex":"0x2","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef","0x00000000000000000000000080b2c9d7cbbf30a1b0fc8983c647d754c6525615","0x000000000000000000000000f9dff387dcb5cc4cca5b91adb07a95f54e9f1bb6"],"transactionHash":"0x3b198bfd5d2907285af009e9ae84a0ecd63677110d89d7e030251acb87f6487e","transactionIndex":"0x3"}`,
		wantError: errors.New("missing required field 'data' for Log"),
	},
}

func TestUnmarshalLog(t *testing.T) {
	dumper := spew.ConfigState{DisableMethods: true, Indent: "    "}

	for name, test := range unmarshalLogTests {
		var log *Log
		err := json.Unmarshal([]byte(test.input), &log)
		checkError(t, name, err, test.wantError)

		if test.wantError == nil && err == nil {
			if !reflect.DeepEqual(log, test.want) {
				t.Errorf("test %q:\nGOT %sWANT %s", name, dumper.Sdump(log), dumper.Sdump(test.want))
			}
		}
	}
}

func TestMarshalLogAllocationBound(t *testing.T) {
	log := benchmarkLogs(1)[0]
	var err error
	allocs := testing.AllocsPerRun(100, func() {
		marshalLogSink, err = log.MarshalJSON()
	})
	if err != nil {
		t.Fatal(err)
	}
	if allocs > 1 {
		t.Fatalf("MarshalJSON allocated %.0f times, want at most 1", allocs)
	}
}

func TestMarshalLogMatchesGeneratedEncoding(t *testing.T) {
	tests := []Log{
		{},
		{Topics: []common.Hash{}, Data: []byte{}},
		{Topics: make([]common.Hash, 4), Data: bytes.Repeat([]byte{0xff}, 256)},
	}
	random := rand.New(rand.NewSource(0))
	for range 1_000 {
		var log Log
		fillRandom(t, random, log.Address[:])
		log.Topics = make([]common.Hash, random.Intn(5))
		for i := range log.Topics {
			fillRandom(t, random, log.Topics[i][:])
		}
		log.Data = make([]byte, random.Intn(1_025))
		fillRandom(t, random, log.Data)
		log.BlockNumber = random.Uint64()
		fillRandom(t, random, log.TxHash[:])
		log.TxIndex = uint(random.Uint64())
		fillRandom(t, random, log.BlockHash[:])
		log.BlockTimestamp = random.Uint64()
		log.Index = uint(random.Uint64())
		log.Removed = random.Intn(2) == 0
		tests = append(tests, log)
	}
	for i := range tests {
		got, err := tests[i].MarshalJSON()
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		want, err := logJSON(tests[i]).MarshalJSON()
		if err != nil {
			t.Fatalf("case %d reference: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("case %d:\ngot  %s\nwant %s", i, got, want)
		}
		if len(got) != cap(got) {
			t.Fatalf("case %d: encoded length %d, capacity %d", i, len(got), cap(got))
		}
	}
}

func fillRandom(t *testing.T, random *rand.Rand, output []byte) {
	t.Helper()
	if _, err := random.Read(output); err != nil {
		t.Fatal(err)
	}
}

func TestUnmarshalLogPreservesDecoderErrors(t *testing.T) {
	input := []byte(`{"address"`)
	var got Log
	gotErr := got.UnmarshalJSON(input)
	var reference logJSON
	wantErr := reference.UnmarshalJSON(input)
	if gotErr == nil || wantErr == nil || gotErr.Error() != wantErr.Error() {
		t.Fatalf("got %v, want %v", gotErr, wantErr)
	}
}

func TestUnmarshalLogPreservesTypeErrors(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		message    string
		structName string
		field      string
		typeOf     reflect.Type
	}{
		{
			name:       "field",
			input:      `{"removed":"yes"}`,
			message:    "json: cannot unmarshal string into Go struct field Log.removed of type bool",
			structName: "Log",
			field:      "removed",
			typeOf:     reflect.TypeFor[bool](),
		},
		{
			name:    "value",
			input:   `[]`,
			message: "json: cannot unmarshal array into Go value of type types.Log",
			typeOf:  reflect.TypeFor[Log](),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var log Log
			err := log.UnmarshalJSON([]byte(test.input))
			var typeError *json.UnmarshalTypeError
			if !errors.As(err, &typeError) {
				t.Fatalf("got %T %v, want *json.UnmarshalTypeError", err, err)
			}
			if err.Error() != test.message {
				t.Fatalf("got %q, want %q", err, test.message)
			}
			if typeError.Struct != test.structName || typeError.Field != test.field || typeError.Type != test.typeOf {
				t.Fatalf("got Struct=%q Field=%q Type=%v, want Struct=%q Field=%q Type=%v", typeError.Struct, typeError.Field, typeError.Type, test.structName, test.field, test.typeOf)
			}
		})
	}
}

func BenchmarkMarshalLogs(b *testing.B) {
	for _, count := range []int{1_000, 10_000} {
		logs := benchmarkLogs(count)
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var err error
				marshalLogSink, err = json.Marshal(logs)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func benchmarkLogs(count int) []*Log {
	logs := make([]*Log, count)
	for i := range logs {
		logs[i] = &Log{
			Address:        common.Address{byte(i), byte(i >> 8)},
			Topics:         []common.Hash{{byte(i)}, {byte(i >> 8)}, {byte(i >> 16)}, {byte(i >> 24)}},
			Data:           make([]byte, 128),
			BlockNumber:    uint64(i + 1),
			TxHash:         common.Hash{byte(i + 1)},
			TxIndex:        uint(i % 256),
			BlockHash:      common.Hash{byte(i + 2)},
			BlockTimestamp: uint64(i + 3),
			Index:          uint(i % 1024),
			Removed:        i%2 == 0,
		}
	}
	return logs
}

func checkError(t *testing.T, testname string, got, want error) bool {
	if got == nil {
		if want != nil {
			t.Errorf("test %q: got no error, want %q", testname, want)
			return false
		}

		return true
	}

	if want == nil {
		t.Errorf("test %q: unexpected error %q", testname, got)
	} else if got.Error() != want.Error() {
		t.Errorf("test %q: got error %q, want %q", testname, got, want)
	}

	return false
}
