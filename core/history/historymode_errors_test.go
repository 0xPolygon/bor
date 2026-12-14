package history

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
)

const validHash = "0x6f7c16414e091d817bdbb0e1d0a17f74cd2b42d1a734d9864a7cd37a32514aad"

// The errors name what's wrong, as they're what an operator sees for a bad
// history.chain value.
func TestParsePrunePointErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{input: "25182208", want: `want "<block number>:<block hash>"`},
		{input: "x:" + validHash, want: "invalid block number"},
		{input: "0:" + validHash, want: "above the genesis block"},
		{input: "25182208:0xdeadbeef", want: "invalid block hash"},
		{input: "25182208:0x0000000000000000000000000000000000000000000000000000000000000000", want: "must not be zero"},
	}
	for _, tt := range tests {
		_, err := ParsePrunePoint(tt.input)
		require.ErrorContains(t, err, tt.want, tt.input)
	}
}

func TestHistoryPolicyUnmarshalErrors(t *testing.T) {
	t.Parallel()

	var p HistoryPolicy
	require.ErrorContains(t, p.UnmarshalText([]byte("bogus")), `unknown history retention "bogus"`)
	require.ErrorContains(t, p.UnmarshalText([]byte("custom")), "custom history retention")
	require.ErrorContains(t, p.UnmarshalText([]byte("0:"+validHash)), "above the genesis block")
}

func TestChainHistoryNames(t *testing.T) {
	t.Parallel()

	require.Equal(t, `"all", "postmerge", "postprague", "postosaka"`, ChainHistoryNames())
}

func TestResolveKeepAllRejectsTarget(t *testing.T) {
	t.Parallel()

	_, err := HistoryPolicy{Mode: KeepAll, Target: &PrunePoint{BlockNumber: 1}}.Resolve(common.HexToHash(validHash))
	require.ErrorContains(t, err, "does not take a prune point")
}
