package types

import (
	"slices"

	"github.com/ethereum/go-ethereum/common"
)

// SetCodeAuthorities returns a list of unique authorities from the
// authorization list. The caller owns the returned slice.
func (tx *Transaction) SetCodeAuthorities() []common.Address {
	return slices.Clone(tx.setCodeAuthorities())
}

// RangeSetCodeAuthorities yields unique authorities without copying the cached slice.
func (tx *Transaction) RangeSetCodeAuthorities(yield func(common.Address) bool) {
	for _, addr := range tx.setCodeAuthorities() {
		if !yield(addr) {
			return
		}
	}
}

func (tx *Transaction) setCodeAuthorities() []common.Address {
	setcodetx, ok := tx.inner.(*SetCodeTx)
	if !ok {
		return nil
	}
	if cached := tx.authorities.Load(); cached != nil {
		return *cached
	}
	var (
		marks = make(map[common.Address]bool)
		auths = make([]common.Address, 0)
	)
	for _, auth := range setcodetx.AuthList {
		if addr, err := auth.Authority(); err == nil {
			if marks[addr] {
				continue
			}
			marks[addr] = true
			auths = append(auths, addr)
		}
	}
	tx.authorities.Store(&auths)
	return auths
}
