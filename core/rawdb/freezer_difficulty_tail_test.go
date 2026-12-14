package rawdb

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/ethdb"
)

// Older layouts pruned the total difficulties with the block data, so a
// freezer can hold a non-zero difficulty tail that the current layout keeps.
func TestFreezerOpensPrunedDifficultyTable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	old := maps.Clone(chainFreezerTableConfigs)
	old[ChainFreezerDifficultyTable] = freezerTableConfig{noSnappy: true, tailGroup: ChainFreezerBlockDataGroup}

	f, err := NewFreezer(dir, "", false, 0, 2049, old)
	require.NoError(t, err)
	_, err = f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for i := uint64(0); i < 100; i++ {
			for name := range old {
				if err := op.AppendRaw(name, i, []byte{0x01}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	_, err = f.TruncateTail(ChainFreezerBlockDataGroup, 40)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	f, err = NewFreezer(dir, "", false, 0, 2049, chainFreezerTableConfigs)
	require.NoError(t, err)
	defer f.Close()

	tail, err := f.Tail(ChainFreezerDifficultyGroup)
	require.NoError(t, err)
	require.Equal(t, uint64(40), tail)
	_, err = f.TruncateTail(ChainFreezerDifficultyGroup, 50)
	require.ErrorContains(t, err, "isn't prunable")

	// The prunable groups alone bound how far the head can be cut.
	for _, group := range []string{ChainFreezerBlockDataGroup, ChainFreezerBALGroup} {
		_, err = f.TruncateTail(group, 60)
		require.NoError(t, err)
	}
	_, err = f.TruncateHead(50)
	require.ErrorContains(t, err, "truncation below tail")
}
