package utils

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

// filterTestBackend implements only what the filter API touches on
// registration and on a single-block eth_getBorBlockLogs call.
type filterTestBackend struct {
	ethapi.Backend
}

func noopSubscription() event.Subscription {
	return event.NewSubscription(func(quit <-chan struct{}) error {
		<-quit
		return nil
	})
}

func (filterTestBackend) SubscribeNewTxsEvent(chan<- core.NewTxsEvent) event.Subscription {
	return noopSubscription()
}

func (filterTestBackend) SubscribeChainEvent(chan<- core.ChainEvent) event.Subscription {
	return noopSubscription()
}

func (filterTestBackend) SubscribeRemovedLogsEvent(chan<- core.RemovedLogsEvent) event.Subscription {
	return noopSubscription()
}

func (filterTestBackend) SubscribeLogsEvent(chan<- []*types.Log) event.Subscription {
	return noopSubscription()
}

func (filterTestBackend) SubscribePendingLogsEvent(chan<- []*types.Log) event.Subscription {
	return noopSubscription()
}

func (filterTestBackend) SubscribeStateSyncEvent(chan<- core.StateSyncEvent) event.Subscription {
	return noopSubscription()
}

func (filterTestBackend) ChainDb() ethdb.Database {
	return rawdb.NewMemoryDatabase()
}

func (filterTestBackend) GetBorBlockReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	return nil, nil
}

func TestRegisterFilterAPIServesChainConfig(t *testing.T) {
	stack, err := node.New(&node.Config{})
	require.NoError(t, err)

	defer stack.Close()

	cfg := ethconfig.Defaults
	cfg.Genesis = &core.Genesis{Config: params.BorUnittestChainConfig}
	RegisterFilterAPI(stack, filterTestBackend{}, &cfg)
	require.NoError(t, stack.Start())

	client := stack.Attach()
	defer client.Close()

	var logs []json.RawMessage
	err = client.CallContext(context.Background(), &logs, "eth_getBorBlockLogs", map[string]any{"blockHash": common.Hash{1}})
	require.NoError(t, err)
	require.Empty(t, logs)
}
