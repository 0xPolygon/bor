package usbwallet

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// The driver has no device, so any attempt to talk to one would fail with a
// different error: a typed tx has to be rejected before the exchange.
func TestTrezorSignRejectsTypedTx(t *testing.T) {
	to := common.HexToAddress("0x01")
	for name, tx := range map[string]*types.Transaction{
		"access list": types.NewTx(&types.AccessListTx{ChainID: big.NewInt(137), To: &to, GasPrice: big.NewInt(1)}),
		"dynamic fee": types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(137), To: &to, GasFeeCap: big.NewInt(1), GasTipCap: big.NewInt(1)}),
	} {
		t.Run(name, func(t *testing.T) {
			w := &trezorDriver{}
			if _, _, err := w.trezorSign(nil, tx, big.NewInt(137)); !errors.Is(err, errTrezorTxType) {
				t.Fatalf("have %v, want %v", err, errTrezorTxType)
			}
		})
	}
}
