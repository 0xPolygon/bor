package types

import "github.com/ethereum/go-ethereum/common"

// SetCodeAuthorities returns a list of unique authorities from the
// authorization list. The returned slice must not be modified.
func (tx *Transaction) SetCodeAuthorities() []common.Address {
	setcodetx, ok := tx.inner.(*SetCodeTx)
	if !ok {
		return nil
	}
	if cached := tx.authorities.Load(); cached != nil {
		return *cached
	}
	var (
		marks = make(map[common.Address]bool)
		auths = make([]common.Address, 0, len(setcodetx.AuthList))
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
