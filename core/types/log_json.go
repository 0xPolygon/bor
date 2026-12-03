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

package types

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/bits"
	"reflect"
	"strconv"
	"strings"
)

// MarshalJSON marshals a log without allocating intermediate field encodings.
func (l Log) MarshalJSON() ([]byte, error) {
	enc := make([]byte, 0, logJSONSize(l))
	enc = append(enc, `{"address":"0x`...)
	enc = hex.AppendEncode(enc, l.Address[:])
	enc = append(enc, `","topics":`...)
	if l.Topics == nil {
		enc = append(enc, "null"...)
	} else {
		enc = append(enc, '[')
		for i := range l.Topics {
			if i > 0 {
				enc = append(enc, ',')
			}
			enc = append(enc, `"0x`...)
			enc = hex.AppendEncode(enc, l.Topics[i][:])
			enc = append(enc, '"')
		}
		enc = append(enc, ']')
	}
	enc = append(enc, `,"data":"0x`...)
	enc = hex.AppendEncode(enc, l.Data)
	enc = append(enc, `","blockNumber":"0x`...)
	enc = strconv.AppendUint(enc, l.BlockNumber, 16)
	enc = append(enc, `","transactionHash":"0x`...)
	enc = hex.AppendEncode(enc, l.TxHash[:])
	enc = append(enc, `","transactionIndex":"0x`...)
	enc = strconv.AppendUint(enc, uint64(l.TxIndex), 16)
	enc = append(enc, `","blockHash":"0x`...)
	enc = hex.AppendEncode(enc, l.BlockHash[:])
	enc = append(enc, `","blockTimestamp":"0x`...)
	enc = strconv.AppendUint(enc, l.BlockTimestamp, 16)
	enc = append(enc, `","logIndex":"0x`...)
	enc = strconv.AppendUint(enc, uint64(l.Index), 16)
	enc = append(enc, `","removed":`...)
	enc = strconv.AppendBool(enc, l.Removed)
	enc = append(enc, '}')
	return enc, nil
}

// UnmarshalJSON uses the generated decoder.
func (l *Log) UnmarshalJSON(input []byte) error {
	err := (*logJSON)(l).UnmarshalJSON(input)
	if err == nil {
		return nil
	}
	var typeError *json.UnmarshalTypeError
	if errors.As(err, &typeError) {
		normalized := *typeError
		logType := reflect.TypeFor[Log]()
		if normalized.Type.Name() == "logJSON" && normalized.Type.PkgPath() == logType.PkgPath() {
			normalized.Type = logType
		}
		if normalized.Struct == "logJSON" {
			normalized.Struct = "Log"
		}
		return &normalized
	}
	message, ok := strings.CutSuffix(err.Error(), " for logJSON")
	if !ok {
		return err
	}
	return errors.New(message + " for Log")
}

func logJSONSize(l Log) int {
	topics := len("null")
	if l.Topics != nil {
		topics = 2 + len(l.Topics)*68
		if len(l.Topics) > 0 {
			topics += len(l.Topics) - 1
		}
	}
	removed := len("false")
	if l.Removed {
		removed = len("true")
	}
	return len(`{"address":"0x`) + len(l.Address)*2 + len(`","topics":`) + topics +
		len(`,"data":"0x`) + len(l.Data)*2 +
		len(`","blockNumber":"0x`) + hexUintLength(l.BlockNumber) +
		len(`","transactionHash":"0x`) + len(l.TxHash)*2 +
		len(`","transactionIndex":"0x`) + hexUintLength(uint64(l.TxIndex)) +
		len(`","blockHash":"0x`) + len(l.BlockHash)*2 +
		len(`","blockTimestamp":"0x`) + hexUintLength(l.BlockTimestamp) +
		len(`","logIndex":"0x`) + hexUintLength(uint64(l.Index)) +
		len(`","removed":`) + removed + 1
}

func hexUintLength(value uint64) int {
	if value == 0 {
		return 1
	}
	return (bits.Len64(value) + 3) / 4
}
