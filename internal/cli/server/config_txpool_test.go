package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/log"
)

func TestTxPoolLocalLimitsConfig(t *testing.T) {
	config := DefaultConfig()
	assert.Equal(t, legacypool.DefaultConfig.AccountLocals, config.TxPool.AccountLocals)
	assert.Equal(t, legacypool.DefaultConfig.GlobalLocals, config.TxPool.GlobalLocals)

	config.TxPool.AccountLocals = 7
	config.TxPool.GlobalLocals = 9

	assert.NoError(t, config.loadChain())

	_, err := config.buildNode(log.Root())
	assert.NoError(t, err)

	ethConfig, err := config.buildEth(nil, nil)
	assert.NoError(t, err)
	assert.Equal(t, uint64(7), ethConfig.TxPool.AccountLocals)
	assert.Equal(t, uint64(9), ethConfig.TxPool.GlobalLocals)
}

func TestTxPoolLocalLimitsFlags(t *testing.T) {
	var c Command

	require.NoError(t, c.extractFlags([]string{"--txpool.accountlocals", "7", "--txpool.globallocals", "9"}))
	require.Equal(t, uint64(7), c.config.TxPool.AccountLocals)
	require.Equal(t, uint64(9), c.config.TxPool.GlobalLocals)
}
