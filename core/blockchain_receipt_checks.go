package core

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common/bitutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

// CheckReceiptsAgainstHeader verifies what the receipt root alone doesn't
// cover for a storage-encoded receipt list fetched without executing its
// block: cumulative gas must not decrease or exceed the header's gas used, and
// the logs must produce the header's bloom.
func CheckReceiptsAgainstHeader(header *types.Header, encoded rlp.RawValue, borCfg *params.BorConfig) error {
	if len(encoded) == 0 {
		encoded = rlp.EmptyList
	}
	var receipts []*types.ReceiptForStorage
	if err := rlp.DecodeBytes(encoded, &receipts); err != nil {
		return fmt.Errorf("undecodable receipts: %w", err)
	}
	receipts = headerCoveredReceipts(receipts, header.Number.Uint64(), borCfg)

	var (
		bloom      types.Bloom
		cumulative uint64
	)
	for i, receipt := range receipts {
		if receipt.CumulativeGasUsed < cumulative {
			return fmt.Errorf("receipt %d cumulative gas %d below previous %d", i, receipt.CumulativeGasUsed, cumulative)
		}
		cumulative = receipt.CumulativeGasUsed

		if len(receipt.Logs) != 0 {
			b := types.CreateBloom((*types.Receipt)(receipt))
			bitutil.ORBytes(bloom[:], bloom[:], b[:])
		}
	}
	if cumulative > header.GasUsed {
		return fmt.Errorf("cumulative gas %d above header gas used %d", cumulative, header.GasUsed)
	}
	if bloom != header.Bloom {
		return fmt.Errorf("%w (remote: %x local: %x)", ErrBloomMismatch, header.Bloom, bloom)
	}
	return nil
}

// headerCoveredReceipts drops the state-sync receipt before Madhugiri: it sits
// outside the header's bloom and receipt root there, and is identified the same
// way splitReceiptsAndDeriveFields does.
func headerCoveredReceipts(receipts []*types.ReceiptForStorage, number uint64, borCfg *params.BorConfig) []*types.ReceiptForStorage {
	if borCfg == nil || borCfg.IsMadhugiri(new(big.Int).SetUint64(number)) {
		return receipts
	}
	if types.IsSprintEndBlock(borCfg, number) && isStateSyncReceiptPresent(receipts) {
		return receipts[:len(receipts)-1]
	}
	return receipts
}
