package main

import (
	"math/big"

	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
)

func TestRequireFrozen(t *testing.T) {
	t.Parallel()

	db, err := rawdb.Open(memorydb.New(), rawdb.OpenOptions{Ancient: t.TempDir(), Ephemeral: true})
	require.NoError(t, err)
	defer db.Close()

	var headers []*types.Header
	for i := int64(0); i < 10; i++ {
		headers = append(headers, &types.Header{Number: new(big.Int).SetInt64(i), Difficulty: common.Big1})
	}
	_, err = rawdb.WriteAncientHeaderChain(db, headers)
	require.NoError(t, err)

	require.NoError(t, requireFrozen(db, 9))
	require.ErrorContains(t, requireFrozen(db, 10), "not in the ancient store")
	require.ErrorContains(t, requireFrozen(db, 11), "not in the ancient store")
}
