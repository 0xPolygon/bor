package vm

import (
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// ShadowEcrecoverTable is a LAB-ONLY helper for the live-shadow load test.
//
// The shadow builder executes synthetic orders "signed" on behalf of real
// mainnet users. The load generator signs each order digest with its own key
// (so the real secp256k1 work still happens and costs the same CPU) and
// registers digest -> real user address here. After the real ecrecover
// precompile returns, the EVM swaps the recovered address for the registered
// one.
//
// It must only ever be set on vm.Config copies used by shadow builds and
// shadow imports, never on the chain's own config (see Config.ShadowEcrecover).
// The ecrecover result cache always stores the real result (the remap happens
// after the cache), so cache behavior stays identical to production.
type ShadowEcrecoverTable struct {
	entries sync.Map // common.Hash -> shadowEntry
}

type shadowEntry struct {
	addr  common.Address
	added time.Time
}

// NewShadowEcrecoverTable returns an empty table.
func NewShadowEcrecoverTable() *ShadowEcrecoverTable {
	return &ShadowEcrecoverTable{}
}

// Register maps an ecrecover digest to the address the precompile should return.
func (t *ShadowEcrecoverTable) Register(digest common.Hash, addr common.Address) {
	t.entries.Store(digest, shadowEntry{addr: addr, added: time.Now()})
}

// Prune drops entries registered before the cutoff and returns how many it removed.
func (t *ShadowEcrecoverTable) Prune(cutoff time.Time) int {
	removed := 0

	t.entries.Range(func(k, v any) bool {
		if v.(shadowEntry).added.Before(cutoff) {
			t.entries.Delete(k)

			removed++
		}

		return true
	})

	return removed
}

// remap returns the registered address (as a 32-byte word) for the digest in
// the first 32 bytes of input, or ret unchanged when nothing is registered or
// the real recovery failed (empty ret).
func (t *ShadowEcrecoverTable) remap(input []byte, ret []byte) []byte {
	if len(input) < 32 || len(ret) == 0 {
		return ret
	}

	v, ok := t.entries.Load(common.BytesToHash(input[:32]))
	if !ok {
		return ret
	}

	return common.LeftPadBytes(v.(shadowEntry).addr.Bytes(), 32)
}
