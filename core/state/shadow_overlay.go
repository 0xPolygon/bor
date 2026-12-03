package state

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
)

// ShadowOverlay is a LAB-ONLY (live-shadow load test) set of state edits that
// the shadow builder and the shadow importer apply to the parent state before
// building / importing a shadow block. Typical content: POL balance and the
// exchange operator-role storage slots for the load generator's operator keys.
//
// Every edit is a plain "set", applied in a fixed order, so the producer and
// the importer reach the same state root. It must never be applied to a state
// that is committed.
type ShadowOverlay struct {
	accounts []shadowOverlayAccount // sorted by address
	hash     common.Hash            // sha256 of the source file, logged by both nodes
}

type shadowOverlayAccount struct {
	addr    common.Address
	balance *uint256.Int // nil = leave as is
	nonce   *uint64      // nil = leave as is
	code    []byte       // nil = leave as is
	storage []shadowOverlaySlot
}

type shadowOverlaySlot struct {
	key, value common.Hash
}

type shadowOverlayJSON struct {
	Accounts map[common.Address]struct {
		Balance *hexutil.Big      `json:"balance,omitempty"`
		Nonce   *hexutil.Uint64   `json:"nonce,omitempty"`
		Code    hexutil.Bytes     `json:"code,omitempty"`
		Storage map[string]string `json:"storage,omitempty"` // short hex allowed
	} `json:"accounts"`
}

// LoadShadowOverlay reads an overlay JSON file:
//
//	{"accounts": {"0xaddr": {"balance": "0x..", "nonce": "0x0", "code": "0x..",
//	                         "storage": {"0xslot": "0xvalue"}}}}
func LoadShadowOverlay(path string) (*ShadowOverlay, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	return ParseShadowOverlay(raw)
}

// ParseShadowOverlay parses overlay JSON (see LoadShadowOverlay).
func ParseShadowOverlay(raw []byte) (*ShadowOverlay, error) {
	var in shadowOverlayJSON
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("shadow overlay: %w", err)
	}

	o := &ShadowOverlay{hash: sha256.Sum256(raw)}

	for addr, a := range in.Accounts {
		acc := shadowOverlayAccount{addr: addr}

		if a.Balance != nil {
			b, overflow := uint256.FromBig(a.Balance.ToInt())
			if overflow {
				return nil, fmt.Errorf("shadow overlay: balance overflow for %s", addr)
			}

			acc.balance = b
		}

		if a.Nonce != nil {
			n := uint64(*a.Nonce)
			acc.nonce = &n
		}

		if a.Code != nil {
			acc.code = common.CopyBytes(a.Code)
		}

		for k, v := range a.Storage {
			kb, err := decodeShadowWord(k)
			if err != nil || len(kb) > 32 {
				return nil, fmt.Errorf("shadow overlay: bad storage key %q for %s", k, addr)
			}

			vb, err := decodeShadowWord(v)
			if err != nil || len(vb) > 32 {
				return nil, fmt.Errorf("shadow overlay: bad storage value %q for %s", v, addr)
			}

			acc.storage = append(acc.storage, shadowOverlaySlot{key: common.BytesToHash(kb), value: common.BytesToHash(vb)})
		}

		sort.Slice(acc.storage, func(i, j int) bool { return acc.storage[i].key.Cmp(acc.storage[j].key) < 0 })
		o.accounts = append(o.accounts, acc)
	}

	sort.Slice(o.accounts, func(i, j int) bool { return o.accounts[i].addr.Cmp(o.accounts[j].addr) < 0 })

	return o, nil
}

// Hash identifies the overlay source; both nodes log it so a mismatch is visible.
func (o *ShadowOverlay) Hash() common.Hash { return o.hash }

// Len returns the number of accounts the overlay touches.
func (o *ShadowOverlay) Len() int { return len(o.accounts) }

// Apply writes the overlay into s. Safe to call on a nil overlay (no-op).
func (o *ShadowOverlay) Apply(s *StateDB) {
	if o == nil || s == nil {
		return
	}

	for _, a := range o.accounts {
		if a.balance != nil {
			s.SetBalance(a.addr, a.balance, tracing.BalanceChangeUnspecified)
		}

		if a.nonce != nil {
			s.SetNonce(a.addr, *a.nonce, tracing.NonceChangeUnspecified)
		}

		if a.code != nil {
			s.SetCode(a.addr, a.code, tracing.CodeChangeUnspecified)
		}

		for _, kv := range a.storage {
			s.SetState(a.addr, kv.key, kv.value)
		}
	}
}

// decodeShadowWord decodes 0x-prefixed hex and accepts odd lengths ("0x2").
func decodeShadowWord(s string) ([]byte, error) {
	if len(s) >= 2 && (s[:2] == "0x" || s[:2] == "0X") && len(s)%2 == 1 {
		s = "0x0" + s[2:]
	}

	return hexutil.Decode(s)
}
