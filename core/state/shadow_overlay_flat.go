package state

import (
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// ShadowOverlayFlat (lab switch) serves the overlay to PREFETCH-only states as a
// read-only FlatDiff instead of dirty objects. With Apply, every per-tx
// prefetch copy deep-copies all overlay objects and their journal (~1.7 ms per
// copy with 1,500 operators): a lab-only cost a real node never pays, because
// its prefetch base state is empty. A FlatDiff is shared by copies, not copied.
var ShadowOverlayFlat atomic.Bool

// ApplyPrefetch writes the overlay into a state used only for prefetching (its
// root is never used). Safe on a nil overlay. Falls back to Apply when the
// switch is off or the state already has a FlatDiff reference.
func (o *ShadowOverlay) ApplyPrefetch(s *StateDB) {
	if o == nil || s == nil {
		return
	}
	if !ShadowOverlayFlat.Load() || s.flatDiffRef != nil || s.reader == nil {
		o.Apply(s)
		return
	}

	s.SetFlatDiffRef(o.flatDiff(s.reader))
}

// flatDiff builds the overlay as a FlatDiff over the base accounts in r.
func (o *ShadowOverlay) flatDiff(r Reader) *FlatDiff {
	d := &FlatDiff{
		Accounts: make(map[common.Address]types.StateAccount),
		Storage:  make(map[common.Address]map[common.Hash]common.Hash),
		Code:     make(map[common.Hash][]byte),
	}

	for _, a := range o.accounts {
		if a.balance != nil || a.nonce != nil || a.code != nil {
			acct := types.NewEmptyStateAccount()
			if base, err := r.Account(a.addr); err == nil && base != nil {
				acct = base.Copy()
			}
			if a.balance != nil {
				acct.Balance = a.balance.Clone()
			}
			if a.nonce != nil {
				acct.Nonce = *a.nonce
			}
			if a.code != nil {
				h := crypto.Keccak256Hash(a.code)
				acct.CodeHash = h.Bytes()
				d.Code[h] = a.code
			}
			d.Accounts[a.addr] = *acct
		}

		if len(a.storage) > 0 {
			slots := make(map[common.Hash]common.Hash, len(a.storage))
			for _, kv := range a.storage {
				slots[kv.key] = kv.value
			}
			d.Storage[a.addr] = slots
		}
	}

	return d
}
