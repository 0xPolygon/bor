package eth

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/filters"
	ethproto "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/relay"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/stretchr/testify/require"
)

func newPrivateAPIBackend(t *testing.T) *EthAPIBackend {
	t.Helper()
	b := initBackend(true)
	b.eth.chainDb = rawdb.NewMemoryDatabase()
	b.relay = relay.Init(false, false, false, true, nil)
	t.Cleanup(func() {
		b.relay.Close()
		require.NoError(t, b.eth.txPool.Close())
		b.eth.blockchain.Stop()
		require.NoError(t, b.eth.chainDb.Close())
	})
	return b
}

func TestPrivateTxRPCVisibility(t *testing.T) {
	b := newPrivateAPIBackend(t)
	api := ethapi.NewTransactionAPI(b, new(ethapi.AddrLocker))
	txs := []*types.Transaction{makeTx(0, nil, nil, key), makeTx(1, nil, nil, key), makeTx(3, nil, nil, key)}
	require.NoError(t, b.SendTx(t.Context(), txs[0]))
	for _, tx := range txs[1:] {
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)
		hash, err := api.SendRawTransactionPrivate(t.Context(), raw)
		require.NoError(t, err)
		require.Equal(t, tx.Hash(), hash)
	}
	require.NoError(t, b.eth.txPool.Sync())
	poolAPI := ethapi.NewTxPoolAPI(b)
	for name, result := range map[string]any{"content": poolAPI.Content(), "contentFrom": poolAPI.ContentFrom(address), "inspect": poolAPI.Inspect()} {
		t.Run(name, func(t *testing.T) {
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			require.False(t, strings.Contains(string(encoded), txs[1].Hash().Hex()))
			require.False(t, strings.Contains(string(encoded), txs[2].Hash().Hex()))
			require.NotContains(t, string(encoded), `"1":`)
			require.NotContains(t, string(encoded), `"3":`)
			require.Contains(t, string(encoded), `"0":`)
		})
	}
	// The internal pending accessor stays unfiltered: eth_resend relies on it.
	pending, err := b.GetPoolTransactions()
	require.NoError(t, err)
	hashes := make([]common.Hash, 0, len(pending))
	for _, tx := range pending {
		hashes = append(hashes, tx.Hash())
	}
	require.ElementsMatch(t, []common.Hash{txs[0].Hash(), txs[1].Hash()}, hashes)
	for i, tx := range txs {
		assertPoolLookupVisibility(t, b, api, tx, i == 0)
	}
	b.PurgePrivateTx(txs[1].Hash())
	assertPoolLookupVisibility(t, b, api, txs[1], true)
}

func assertPoolLookupVisibility(t *testing.T, b *EthAPIBackend, api *ethapi.TransactionAPI, tx *types.Transaction, visible bool) {
	t.Helper()
	got, err := api.GetTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Equal(t, visible, got != nil)
	raw, err := api.GetRawTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Equal(t, visible, len(raw) > 0)
	raw, err = ethapi.NewDebugAPI(b).GetRawTransaction(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Equal(t, visible, len(raw) > 0)
	require.Equal(t, visible, b.GetPoolTransaction(tx.Hash()) != nil)
	require.NotNil(t, b.eth.txPool.Get(tx.Hash()))
}

func TestPrivateTxResendKnownTransaction(t *testing.T) {
	b := newPrivateAPIBackend(t)
	api := ethapi.NewTransactionAPI(b, new(ethapi.AddrLocker))
	tx := makeTx(0, nil, nil, key)
	require.NoError(t, b.SendTx(t.Context(), tx))
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	_, err = api.SendRawTransactionPrivate(t.Context(), raw)
	require.ErrorIs(t, err, txpool.ErrAlreadyKnown)
	// Resending a public transaction's bytes privately must not hide it.
	require.False(t, b.IsTxPrivate(tx.Hash()))
	assertPoolLookupVisibility(t, b, api, tx, true)
}

func TestPrivateTxStatelessSubmission(t *testing.T) {
	b := newPrivateAPIBackend(t)
	pool := b.eth.txPool
	b.eth.txPool = nil // stateless sync runs without a txpool
	defer func() { b.eth.txPool = pool }()
	api := ethapi.NewTransactionAPI(b, new(ethapi.AddrLocker))
	tx := makeTx(0, nil, nil, key)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	_, err = api.SendRawTransactionPrivate(t.Context(), raw)
	require.ErrorContains(t, err, "txpool disabled")
	require.False(t, b.IsTxPrivate(tx.Hash()))
	require.Nil(t, b.GetPoolTransaction(tx.Hash()))
}

func TestPrivateTxConcurrentSubmissions(t *testing.T) {
	b := newPrivateAPIBackend(t)
	api := ethapi.NewTransactionAPI(b, new(ethapi.AddrLocker))
	tx := makeTx(0, nil, nil, key)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = api.SendRawTransactionPrivate(t.Context(), raw)
		}()
	}
	wg.Wait()
	require.NotNil(t, b.eth.txPool.Get(tx.Hash()))
	require.True(t, b.IsTxPrivate(tx.Hash()), "a concurrent duplicate must not purge the marker")
	assertPoolLookupVisibility(t, b, api, tx, false)
}

func TestPrivateTxDisabledVisibility(t *testing.T) {
	b := &EthAPIBackend{}
	require.False(t, b.IsTxPrivate(common.Hash{1}), "no relay service")
	b.relay = relay.Init(false, false, false, false, nil)
	defer b.relay.Close()
	require.False(t, b.IsTxPrivate(common.Hash{1}), "private transactions disabled")
}

// publicAdmissionBackend admits the transaction through the public submission
// path right after a private submission marks it, which is the interleaving
// where the public new-transaction event is withheld.
type publicAdmissionBackend struct {
	*EthAPIBackend
	admit func()
}

func (b *publicAdmissionBackend) MarkPrivateTx(hash common.Hash) bool {
	existed := b.EthAPIBackend.MarkPrivateTx(hash)
	b.admit()
	return existed
}

// startPrivateTestHandler runs a P2P handler over b's chain and txpool.
func startPrivateTestHandler(t *testing.T, b *EthAPIBackend) *handler {
	t.Helper()
	h, err := newHandler(&handlerConfig{
		Database:        b.eth.chainDb,
		Chain:           b.eth.blockchain,
		TxPool:          b.eth.txPool,
		Network:         1,
		Sync:            downloader.SnapSync,
		BloomCache:      1,
		privateTxGetter: b.relay.GetPrivateTxGetter(),
	})
	require.NoError(t, err)
	h.snapSync.Store(false)
	h.synced.Store(true)
	h.Start(10)
	t.Cleanup(h.Stop)
	b.eth.handler = h
	return h
}

func TestPrivateTxReannounceAfterPublicAdmission(t *testing.T) {
	b, sink := newPrivateAPIBackend(t), newPrivateAPIBackend(t)
	h, sinkHandler := startPrivateTestHandler(t, b), startPrivateTestHandler(t, sink)

	// Connect the sink while the pool is empty, so the initial transaction
	// sync can't deliver the transaction on its own.
	sourcePipe, sinkPipe := p2p.MsgPipe()
	defer sourcePipe.Close()
	defer sinkPipe.Close()
	sourcePeer := ethproto.NewPeer(ethproto.ETH68, p2p.NewPeerPipe(enode.ID{1}, "", nil, sourcePipe), sourcePipe, b.eth.txPool)
	sinkPeer := ethproto.NewPeer(ethproto.ETH68, p2p.NewPeerPipe(enode.ID{0}, "", nil, sinkPipe), sinkPipe, sink.eth.txPool)
	defer sourcePeer.Close()
	defer sinkPeer.Close()
	// Both peer loops return an error when the pipes close at teardown.
	go func() {
		_ = h.runEthPeer(sourcePeer, func(peer *ethproto.Peer) error { return ethproto.Handle((*ethHandler)(h), peer) })
	}()
	go func() {
		_ = sinkHandler.runEthPeer(sinkPeer, func(peer *ethproto.Peer) error {
			return ethproto.Handle((*ethHandler)(sinkHandler), peer)
		})
	}()
	require.Eventually(t, func() bool { return h.peers.len() == 1 }, 5*time.Second, 10*time.Millisecond)
	filterAPI := filters.NewFilterAPI(filters.NewFilterSystem(b, filters.Config{}), false)
	full := false
	id := filterAPI.NewPendingTransactionFilter(&full)
	defer filterAPI.UninstallFilter(id)
	filtered := make(map[common.Hash]bool)
	seen := func(hash common.Hash) bool {
		changes, err := filterAPI.GetFilterChanges(id)
		require.NoError(t, err)
		for _, h := range changes.([]common.Hash) {
			filtered[h] = true
		}
		return filtered[hash]
	}
	gossiped := func(hash common.Hash) bool { return sink.eth.txPool.Get(hash) != nil }

	tx, probe := makeTx(0, nil, nil, key), makeTx(1, nil, nil, key)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	api := ethapi.NewTransactionAPI(&publicAdmissionBackend{EthAPIBackend: b, admit: func() {
		require.NoError(t, b.SendTx(t.Context(), tx))
		// The broadcast and filter loops handle events in order, so once they
		// deliver the later public probe they have dropped tx's marked event.
		require.NoError(t, b.SendTx(t.Context(), probe))
		require.Eventually(t, func() bool { return gossiped(probe.Hash()) && seen(probe.Hash()) }, 5*time.Second, 10*time.Millisecond)
		require.False(t, gossiped(tx.Hash()) || seen(tx.Hash()), "tx's event must be withheld while marked")
	}}, new(ethapi.AddrLocker))
	_, err = api.SendRawTransactionPrivate(t.Context(), raw)
	require.ErrorIs(t, err, txpool.ErrAlreadyKnown)
	require.False(t, b.IsTxPrivate(tx.Hash()))

	require.Eventually(t, func() bool { return gossiped(tx.Hash()) }, 5*time.Second, 10*time.Millisecond, "the public transaction was not gossiped")
	require.Eventually(t, func() bool { return seen(tx.Hash()) }, 5*time.Second, 10*time.Millisecond, "the pending filter missed the public transaction")
}

// The joined new-transaction subscription must end when either child ends,
// including a normal close such as the txpool shutting down, and release both.
func TestJoinUntilClosedReannouncementError(t *testing.T) {
	var pool event.Feed
	want := errors.New("reannouncement feed closed")
	second := event.NewSubscription(func(<-chan struct{}) error { return want })
	joined := joinUntilClosed(pool.Subscribe(make(chan int)), second)
	defer joined.Unsubscribe()
	select {
	case err := <-joined.Err():
		require.ErrorIs(t, err, want)
	case <-time.After(5 * time.Second):
		t.Fatal("joined subscription did not end")
	}
}

func TestJoinUntilClosed(t *testing.T) {
	t.Parallel()

	errFailed := errors.New("child failed")
	for _, tc := range []struct {
		name    string
		end     func(sub event.Subscription, scope *event.SubscriptionScope)
		wantErr error
	}{
		{"closed child", func(_ event.Subscription, scope *event.SubscriptionScope) { scope.Close() }, nil},
		{"failed child", nil, errFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				scope   event.SubscriptionScope
				feed    event.Feed
				first   event.Subscription
				release = make(chan struct{})
			)
			if tc.end != nil {
				first = scope.Track(feed.Subscribe(make(chan int)))
			} else {
				first = event.NewSubscription(func(unsubbed <-chan struct{}) error {
					select {
					case <-release:
						return errFailed
					case <-unsubbed:
						return nil
					}
				})
			}
			var other event.Feed
			joined := joinUntilClosed(first, other.Subscribe(make(chan int)))

			if tc.end != nil {
				tc.end(first, &scope)
			} else {
				close(release)
			}
			select {
			case err := <-joined.Err():
				require.Equal(t, tc.wantErr, err)
			case <-time.After(5 * time.Second):
				t.Fatal("joined subscription did not end")
			}
			require.Eventually(t, func() bool { return other.Send(1) == 0 }, 5*time.Second, 10*time.Millisecond,
				"the other child must be unsubscribed")
		})
	}

	t.Run("unsubscribe", func(t *testing.T) {
		t.Parallel()

		var a, b event.Feed
		joined := joinUntilClosed(a.Subscribe(make(chan int)), b.Subscribe(make(chan int)))
		joined.Unsubscribe()
		_, open := <-joined.Err()
		require.False(t, open)
		require.Zero(t, a.Send(1))
		require.Zero(t, b.Send(1))
	})
}

func TestPrivateTxResendTrackedTransaction(t *testing.T) {
	b := newPrivateAPIBackend(t)
	api := ethapi.NewTransactionAPI(b, new(ethapi.AddrLocker))
	tx := makeTx(0, nil, nil, key)
	b.eth.localTxTracker.Track(tx)
	require.Equal(t, txpool.TxStatusUnknown, b.TxStatus(tx.Hash()))
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	_, err = api.SendRawTransactionPrivate(t.Context(), raw)
	require.ErrorIs(t, err, txpool.ErrAlreadyKnown)
	require.False(t, b.IsTxPrivate(tx.Hash()))
	require.Nil(t, b.GetPoolTransaction(tx.Hash()))
}

type beforePrivateMark struct {
	*EthAPIBackend
	before func()
}

func (b *beforePrivateMark) MarkPrivateTx(hash common.Hash) bool {
	b.before()
	return b.EthAPIBackend.MarkPrivateTx(hash)
}

func TestPrivateTxMarkerOwnership(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "public tracker admission"
		if expired {
			name = "marker expires before refresh"
		}
		t.Run(name, func(t *testing.T) {
			b := newPrivateAPIBackend(t)
			tx := makeTx(0, nil, nil, key)
			if expired {
				b.RecordPrivateTx(tx.Hash())
				require.True(t, b.eth.localTxTracker.Track(tx))
			}
			wrapped := &beforePrivateMark{EthAPIBackend: b, before: func() {
				if expired {
					b.PurgePrivateTx(tx.Hash())
				} else {
					// Temporary pool rejection leaves only the local tracker holding tx.
					require.True(t, b.eth.localTxTracker.Track(tx))
				}
			}}
			raw, err := tx.MarshalBinary()
			require.NoError(t, err)
			api := ethapi.NewTransactionAPI(wrapped, new(ethapi.AddrLocker))
			_, err = api.SendRawTransactionPrivate(t.Context(), raw)
			require.ErrorIs(t, err, txpool.ErrAlreadyKnown)
			require.False(t, b.IsTxPrivate(tx.Hash()))
			require.True(t, b.IsTxTracked(tx.Hash()))
			require.Equal(t, txpool.TxStatusUnknown, b.TxStatus(tx.Hash()))
		})
	}
}
