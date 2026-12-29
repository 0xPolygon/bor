package types

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/rlp"
)

// isTxDependencyEncoding reports whether raw decodes into [][]uint64, walking
// the encoding instead of decoding it so that a header with millions of
// entries costs no memory beyond its own bytes. It accepts exactly the inputs
// rlp.DecodeBytes accepts for that type: same canonical integer and size
// rules, and no trailing bytes.
func isTxDependencyEncoding(raw []byte) bool {
	r := bytes.NewReader(raw)
	s := rlp.NewStream(r, uint64(len(raw)))

	if _, err := s.List(); err != nil {
		return false
	}

	for {
		if _, err := s.List(); errors.Is(err, rlp.EOL) {
			break
		} else if err != nil {
			return false
		}

		if !isUint64ListTail(s) {
			return false
		}
	}

	return s.ListEnd() == nil && r.Len() == 0
}

// isUint64ListTail consumes the remaining uint64 elements of the list s is in
// and closes it.
func isUint64ListTail(s *rlp.Stream) bool {
	for {
		if _, err := s.Uint64(); errors.Is(err, rlp.EOL) {
			return s.ListEnd() == nil
		} else if err != nil {
			return false
		}
	}
}
