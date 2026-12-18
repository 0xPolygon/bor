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
	sealAt := func(n int64) *pb.Entry {
		raw, err := rlp.EncodeToBytes(&types.Header{Number: big.NewInt(n), Difficulty: big.NewInt(1)})
		if err != nil {
			t.Fatal(err)
		}

		return &pb.Entry{Kind: &pb.Entry_BlockSeal{BlockSeal: &pb.BlockSeal{Header: raw}}}
	}
	seal := sealAt(4)
	open := func(n uint64) *pb.Entry {
		return &pb.Entry{Kind: &pb.Entry_BlockOpen{BlockOpen: &pb.BlockOpen{BlockNumber: n}}}
	}

	for name, tc := range map[string]struct {
		entries  []*pb.Entry
		reopened uint64
	}{
		"seal, reopen, next open":   {[]*pb.Entry{seal, open(4), open(5)}, 4},
		"seal, reopen":              {[]*pb.Entry{seal, open(4)}, 4},
		"lowest reopen kept":        {[]*pb.Entry{seal, open(4), open(3), open(4)}, 3},
		"seal, next open":           {[]*pb.Entry{seal, open(5)}, 0},
		"reopen sealed again":       {[]*pb.Entry{seal, open(4), seal}, 0},
		"open before any seal":      {[]*pb.Entry{open(3), seal}, 0},
		"next height sealed":        {[]*pb.Entry{seal, open(4), open(5), sealAt(5)}, 4},
		"lower reopen, seal above":  {[]*pb.Entry{seal, open(3), open(4), seal}, 3},
		"reopen, seal far above":    {[]*pb.Entry{seal, open(4), sealAt(9)}, 4},
		"reopen below a later seal": {[]*pb.Entry{open(6), sealAt(6), open(4), open(7), sealAt(7), open(8)}, 4},
		"two reopens, one sealed":   {[]*pb.Entry{sealAt(6), open(4), open(5), sealAt(4)}, 5},
	} {
		t.Run(name, func(t *testing.T) {
			var info tailInfo
			for _, e := range tc.entries {
				trackTip(&info, e)
			}

			if got := info.lowestReopen(); got != tc.reopened {
				t.Fatalf("lowest reopen = %d, want %d", got, tc.reopened)
			}

			if from, dangling := backfillStart(info, 10); tc.reopened != 0 && (from != tc.reopened || !dangling) {
				t.Fatalf("backfillStart = (%d, %v), want (%d, true)", from, dangling, tc.reopened)
			}
		})
	}
}
