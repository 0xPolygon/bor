package sequencer

import (
	"math/big"
	"testing"

	pb "github.com/0xPolygon/sequence-store-proto/sequencestore/v1"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
)

// Opening a later height doesn't seal a height reopened after its seal, so
// the reopen must outlive the trailing window moving on.
func TestTrackTipRemembersAReopenedSeal(t *testing.T) {
	raw, err := rlp.EncodeToBytes(&types.Header{Number: big.NewInt(4), Difficulty: big.NewInt(1)})
	if err != nil {
		t.Fatal(err)
	}

	seal := &pb.Entry{Kind: &pb.Entry_BlockSeal{BlockSeal: &pb.BlockSeal{Header: raw}}}
	open := func(n uint64) *pb.Entry {
		return &pb.Entry{Kind: &pb.Entry_BlockOpen{BlockOpen: &pb.BlockOpen{BlockNumber: n}}}
	}

	for name, tc := range map[string]struct {
		entries  []*pb.Entry
		reopened uint64
	}{
		"seal, reopen, next open": {[]*pb.Entry{seal, open(4), open(5)}, 4},
		"seal, reopen":            {[]*pb.Entry{seal, open(4)}, 4},
		"lowest reopen kept":      {[]*pb.Entry{seal, open(4), open(3), open(4)}, 3},
		"seal, next open":         {[]*pb.Entry{seal, open(5)}, 0},
		"reopen sealed again":     {[]*pb.Entry{seal, open(4), seal}, 0},
		"open before any seal":    {[]*pb.Entry{open(3), seal}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var info tailInfo
			for _, e := range tc.entries {
				trackTip(&info, e)
			}

			if info.reopenedAt != tc.reopened {
				t.Fatalf("reopenedAt = %d, want %d", info.reopenedAt, tc.reopened)
			}
		})
	}
}
