package filters

import (
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/relay"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type privateFilterBackend struct {
	*testBackend
	store *relay.PrivateTxStore
}

func (b *privateFilterBackend) IsTxPrivate(hash common.Hash) bool { return b.store.IsTxPrivate(hash) }
func (b *privateFilterBackend) CurrentHeader() *types.Header {
	return &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}
}
func newPrivateFilterAPI(t *testing.T) (*privateFilterBackend, *FilterAPI, []*types.Transaction) {
	t.Helper()
	store := relay.NewPrivateTxStore()
	t.Cleanup(store.Close)
	db := rawdb.NewMemoryDatabase()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	backend := &privateFilterBackend{testBackend: &testBackend{db: db}, store: store}
	api := NewFilterAPI(NewFilterSystem(backend, Config{}), true)
	txs := []*types.Transaction{types.NewTx(&types.LegacyTx{Nonce: 1}), types.NewTx(&types.LegacyTx{Nonce: 2, Data: []byte("pending transaction")})}
	backend.store.Add(txs[1].Hash())
	return backend, api, txs
}

func TestPrivateTxPendingFilters(t *testing.T) {
	backend, api, txs := newPrivateFilterAPI(t)
	full := true
	id := api.NewPendingTransactionFilter(&full)
	defer api.UninstallFilter(id)
	backend.txFeed.Send(core.NewTxsEvent{Txs: txs})
	require.Eventually(t, func() bool {
		api.filtersMu.Lock()
		defer api.filtersMu.Unlock()
		return len(api.filters[id].txs) > 0
	}, time.Second, time.Millisecond)
	result, err := api.GetFilterChanges(id)
	require.NoError(t, err)
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	require.Contains(t, string(encoded), txs[0].Hash().Hex())
	require.NotContains(t, string(encoded), txs[1].Hash().Hex())
}

func TestPrivateTxPendingSubscriptions(t *testing.T) {
	backend, api, txs := newPrivateFilterAPI(t)
	server := rpc.NewServer("", 0, 0)
	require.NoError(t, server.RegisterName("eth", api))
	defer server.Stop()
	client := rpc.DialInProc(server)
	defer client.Close()
	messages := make(chan json.RawMessage, 16)
	sub, err := client.EthSubscribe(t.Context(), messages, "newPendingTransactions", true)
	require.NoError(t, err)
	defer sub.Unsubscribe()
	var message json.RawMessage
	require.Eventually(t, func() bool {
		backend.txFeed.Send(core.NewTxsEvent{Txs: []*types.Transaction{txs[1], txs[0]}})
		select {
		case message = <-messages:
			return true
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond)
	require.Contains(t, string(message), txs[0].Hash().Hex())
	require.NotContains(t, string(message), txs[1].Hash().Hex())
}

type countingPrivacyBackend struct {
	*testBackend
	checks int
}

func (b *countingPrivacyBackend) IsTxPrivate(common.Hash) bool { b.checks++; return true }

func TestPrivateTxEventsWithoutVisibleTransactions(t *testing.T) {
	backend := &countingPrivacyBackend{testBackend: &testBackend{}}
	es := &EventSystem{backend: backend}
	txs := []*types.Transaction{types.NewTx(&types.LegacyTx{Nonce: 1})}

	es.handleTxsEvent(filterIndex{}, core.NewTxsEvent{Txs: txs})
	require.Zero(t, backend.checks, "no privacy checks without pending-transaction subscribers")

	ch := make(chan []*types.Transaction, 1)
	es.handleTxsEvent(filterIndex{PendingTransactionsSubscription: {rpc.ID("pending"): &subscription{txs: ch}}}, core.NewTxsEvent{Txs: txs})
	require.Equal(t, 1, backend.checks)
	require.Empty(t, ch, "a batch of only private transactions must not notify subscribers")
}

func TestBackendPrivacyStubs(t *testing.T) {
	mock := NewMockBackend(gomock.NewController(t))
	mock.EXPECT().IsTxPrivate(common.Hash{1}).Return(true)
	require.True(t, mock.IsTxPrivate(common.Hash{1}))
	require.False(t, (&TestBackend{}).IsTxPrivate(common.Hash{1}))
}
