package vm

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// Bor has no slot concept, so SLOTNUM (EIP-7843) stays an invalid opcode when
// Amsterdam is layered onto a Bor VM fork, while the rest of Amsterdam is on.
func TestBorAmsterdamWithoutSlotNum(t *testing.T) {
	t.Parallel()

	borForks := []struct {
		name string
		set  func(*params.BorConfig)
	}{
		{"Lisovo", func(c *params.BorConfig) { c.LisovoProBlock, c.ChicagoBlock, c.HampiBlock = nil, nil, nil }},
		{"LisovoPro", func(c *params.BorConfig) { c.ChicagoBlock, c.HampiBlock = nil, nil }},
		{"Chicago", func(c *params.BorConfig) { c.HampiBlock = nil }},
	}
	for _, f := range borForks {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()

			cfg := *params.MergedTestChainConfig
			bor := *cfg.Bor
			f.set(&bor)
			cfg.Bor = &bor
			cfg.AmsterdamBlock = new(big.Int)

			evm := newTestEVMAt(&cfg, new(big.Int))
			if !evm.chainRules.IsAmsterdam {
				t.Fatal("Amsterdam not active")
			}
			if !evm.table[SLOTNUM].undefined {
				t.Error("SLOTNUM defined on the Bor Amsterdam table")
			}
			if evm.table[SWAPN].undefined {
				t.Error("SWAPN (EIP-8024) undefined on the Bor Amsterdam table")
			}

			lookup, err := LookupInstructionSet(evm.chainRules)
			if err != nil {
				t.Fatalf("LookupInstructionSet: %v", err)
			}
			if !lookup[SLOTNUM].undefined {
				t.Error("SLOTNUM defined in LookupInstructionSet")
			}

			evm.Context.CanTransfer = func(StateDB, common.Address, *uint256.Int) bool { return true }
			evm.Context.Transfer = func(StateDB, common.Address, common.Address, *uint256.Int, *params.Rules) {}

			addr := common.HexToAddress("0x5107")
			evm.StateDB.SetCode(addr, []byte{byte(SLOTNUM), byte(STOP)}, tracing.CodeChangeUnspecified)
			_, _, err = evm.Call(common.Address{1}, addr, nil, NewGasBudget(100_000, 0), new(uint256.Int))

			var invalid *ErrInvalidOpCode
			if !errors.As(err, &invalid) || invalid.opcode != SLOTNUM {
				t.Errorf("SLOTNUM call: have %v, want invalid opcode SLOTNUM", err)
			}
		})
	}
}
