package eth

import (
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestPrivateTxRetentionSources(t *testing.T) {
	b := initBackend(true)
	defer b.eth.blockchain.Stop()
	defer b.eth.txPool.Close()
	tx := makeTx(0, nil, nil, key)
	require.False(t, b.eth.retainsTransaction(tx.Hash()))
	b.eth.localTxTracker.Track(tx)
	require.True(t, b.eth.retainsTransaction(tx.Hash()))
	b.eth.localTxTracker = nil
	require.False(t, b.eth.retainsTransaction(tx.Hash()))
	require.NoError(t, b.eth.txPool.Add([]*types.Transaction{tx}, true)[0])
	require.True(t, b.eth.retainsTransaction(tx.Hash()))
}
