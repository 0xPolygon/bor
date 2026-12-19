package bor

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/bor/valset"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
)

// A rotation starts span 2 inside span 1, so block 400 belongs to both and the
// newer span decides who may seal it.
func rotatedSpans() map[uint64]*borTypes.Span {
	return map[uint64]*borTypes.Span{
		0: makeTestSpan(0, 0, 255, "0x0000000000000000000000000000000000000001"),
		1: makeTestSpan(1, 256, 6655, "0x0000000000000000000000000000000000000001"),
		2: makeTestSpan(2, 300, 6699, "0x0000000000000000000000000000000000000002"),
	}
}

func TestVerifySealUnauthorizedSignerDoesNotWaitForHeimdall(t *testing.T) {
	setup := newSignedChainSetup(t)
	setup.bor.fakeDiff = true
	setup.bor.config.RioBlock = big.NewInt(0)

	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient()}
	span := makeTestSpan(1, 0, 200, setup.signerAddr.Hex())
	client.setSpans(map[uint64]*borTypes.Span{1: span}, span)
	store := NewSpanStore(nil, nil, "1337", big.NewInt(0))
	store.heimdallClient = client
	require.NoError(t, store.updateHeimdallStatus(t.Context()))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	setup.bor.spanStore.Close()
	setup.bor.spanStore = store

	otherKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	header := setup.makeSignedHeader(t, 1, setup.genesis)
	sig, err := crypto.Sign(SealHash(header, setup.borCfg).Bytes(), otherKey)
	require.NoError(t, err)
	copy(header.Extra[len(header.Extra)-65:], sig)

	block := make(chan struct{})
	client.latestBlock = block
	var closeBlock sync.Once
	t.Cleanup(func() { closeBlock.Do(func() { close(block) }) })
	started := time.Now()
	err = setup.bor.verifySeal(setup.chain.HeaderChain(), header, []*types.Header{setup.genesis})
	require.Less(t, time.Since(started), 100*time.Millisecond)
	var authErr *UnauthorizedSignerError
	require.ErrorAs(t, err, &authErr)
	require.NotErrorIs(t, err, consensus.ErrUnauthorizedSigner)
	require.Eventually(t, func() bool { return client.latestCalls.Load() >= 2 }, time.Second, 10*time.Millisecond)

	started = time.Now()
	err = setup.bor.verifySeal(setup.chain.HeaderChain(), header, []*types.Header{setup.genesis})
	require.Less(t, time.Since(started), 100*time.Millisecond)
	require.NotErrorIs(t, err, consensus.ErrUnauthorizedSigner)
	closeBlock.Do(func() { close(block) })
	require.Eventually(t, func() bool { return !setup.bor.authorizationRefresh.Load() }, time.Second, 10*time.Millisecond)
	require.Never(t, func() bool { return client.latestCalls.Load() > 2 }, 300*time.Millisecond, 10*time.Millisecond)
}

// newSettledTestStore returns a store without the poll loop, whose latest span
// was fetched age ago, or never when age is zero.
func newSettledTestStore(t *testing.T, client *dynamicHeimdallClient, age time.Duration) *SpanStore {
	t.Helper()

	s := NewSpanStore(nil, nil, "1337", nil)
	s.heimdallClient = client
	require.NoError(t, s.updateHeimdallStatus(t.Context()))

	if age > 0 {
		require.NoError(t, s.updateLatestSpan(t.Context()))
		s.latestSpanAt.Store(time.Now().Add(-age).UnixNano())
	}

	return s
}

func TestSettledSpanByBlockNumber(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		spans       func() map[uint64]*borTypes.Span
		latest      uint64
		age         time.Duration
		failLatest  bool
		wantErr     bool
		wantSpan    uint64
		wantSettled bool
	}{
		{name: "fresh latest span", latest: 2, age: time.Millisecond, wantSpan: 2, wantSettled: true},
		{name: "fresh latest span, no newer span", latest: 1, age: time.Millisecond, wantSpan: 1, wantSettled: true},
		{name: "latest span stale", latest: 1, age: time.Minute, wantSpan: 1},
		{name: "latest span just inside freshness", latest: 1, age: latestSpanFreshness - time.Second, wantSpan: 1, wantSettled: true},
		{name: "latest span just past freshness", latest: 1, age: latestSpanFreshness + time.Second, wantSpan: 1},
		// Without the latest span, or with a span between it and the block missing, no newer
		// span can be ruled out, so the lookup fails instead of falling back to an older one.
		{name: "latest span fetch fails", latest: 2, failLatest: true, wantErr: true},
		{
			name: "newer span lookup fails",
			spans: func() map[uint64]*borTypes.Span {
				spans := rotatedSpans()
				spans[4] = makeTestSpan(4, 7000, 13399, "0x0000000000000000000000000000000000000004")
				return spans
			},
			latest:  4,
			age:     time.Millisecond,
			wantErr: true,
		},
		{
			name: "two later spans start past the block",
			spans: func() map[uint64]*borTypes.Span {
				spans := rotatedSpans()
				spans[3] = makeTestSpan(3, 7000, 13399, "0x0000000000000000000000000000000000000003")
				spans[4] = makeTestSpan(4, 7100, 13499, "0x0000000000000000000000000000000000000004")
				return spans
			},
			latest:      4,
			age:         time.Millisecond,
			wantSpan:    2,
			wantSettled: true,
		},
		{
			name: "a span after two skipped ones starts earlier",
			spans: func() map[uint64]*borTypes.Span {
				return map[uint64]*borTypes.Span{
					0: makeTestSpan(0, 0, 255, "0x0000000000000000000000000000000000000001"),
					1: makeTestSpan(1, 256, 6655, "0x0000000000000000000000000000000000000001"),
					2: makeTestSpan(2, 7000, 13399, "0x0000000000000000000000000000000000000002"),
					3: makeTestSpan(3, 7100, 13499, "0x0000000000000000000000000000000000000003"),
					4: makeTestSpan(4, 300, 6699, "0x0000000000000000000000000000000000000004"),
				}
			},
			latest:      4,
			age:         time.Millisecond,
			wantSpan:    4,
			wantSettled: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spans := rotatedSpans()
			if tc.spans != nil {
				spans = tc.spans()
			}

			client := newDynamicHeimdallClient()
			client.setSpans(spans, spans[tc.latest])
			s := newSettledTestStore(t, client, tc.age)

			// The spans the node already knows; only the latest-span fetch fails.
			for id := uint64(0); id <= 1; id++ {
				_, err := s.spanById(t.Context(), id)
				require.NoError(t, err)
			}
			if tc.failLatest {
				client.setError(errors.New("heimdall unreachable"))
			}

			span, settled, err := s.settledSpanByBlockNumber(t.Context(), 400)
			if tc.wantErr {
				require.Error(t, err)
				require.False(t, settled)
				_, err = s.spanByBlockNumber(t.Context(), 400)
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantSpan, span.Id)
			require.Equal(t, tc.wantSettled, settled)

			plain, err := s.spanByBlockNumber(t.Context(), 400)
			require.NoError(t, err)
			require.Equal(t, tc.wantSpan, plain.Id)
		})
	}
}

// A rotation Heimdall commits right after the poll loop's refresh leaves the
// cache fresh but outdated: the newer span's producer reads as settled-
// unauthorized. A refresh before acting on that verdict reverses it.
func TestRefreshUnauthorizedSnapshotAfterRotation(t *testing.T) {
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	oldSigner := common.HexToAddress("0x0000000000000000000000000000000000000001")

	spans := rotatedSpans()
	client := newDynamicHeimdallClient()
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])

	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	chain, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore = newSettledTestStore(t, client, time.Millisecond)

	client.setSpans(spans, spans[2])

	verdict := func() error {
		snap, err := b.getVeBlopSnapshot(chain.HeaderChain(), &types.Header{Number: big.NewInt(400)}, nil, false)
		require.NoError(t, err)

		_, err = snap.GetSignerSuccessionNumber(newSigner)

		return err
	}

	require.ErrorIs(t, verdict(), consensus.ErrUnauthorizedSigner)

	header := &types.Header{Number: big.NewInt(400)}
	stale, err := b.getVeBlopSnapshot(chain.HeaderChain(), header, nil, false)
	require.NoError(t, err)

	client.setError(errors.New("heimdall unavailable"))
	same, err := b.authorizedSnapshot(header, stale, oldSigner)
	require.NoError(t, err)
	require.Same(t, stale, same)

	capture := &spanPollLogCapture{message: "Failed to refresh latest span after unauthorized signer", messages: make(chan string, 1)}
	previous := log.Root()
	log.SetDefault(log.NewLogger(capture))
	t.Cleanup(func() { log.SetDefault(previous) })
	client.setError(errors.New("heimdall unavailable"))
	_, err = b.authorizedSnapshot(header, stale, newSigner)
	require.Error(t, err)
	require.NotErrorIs(t, err, consensus.ErrUnauthorizedSigner)
	require.Eventually(t, func() bool {
		select {
		case message := <-capture.messages:
			return message == capture.message
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return !b.authorizationRefresh.Load() }, time.Second, 10*time.Millisecond)
	client.setError(nil)

	_, err = b.authorizedSnapshot(header, stale, newSigner)
	require.Error(t, err)
	require.NotErrorIs(t, err, consensus.ErrUnauthorizedSigner)
	require.Eventually(t, func() bool { return !b.authorizationRefresh.Load() }, time.Second, 10*time.Millisecond)
	item := b.authorizationResults.Get(header.Hash())
	require.NotNil(t, item)
	// The downloader benches a peer on a pending verdict for 10s (peerSoftBackoff); the settled verdict has to outlive that.
	require.Greater(t, item.TTL(), 10*time.Second)
	refreshed, err := b.authorizedSnapshot(header, stale, newSigner)
	require.NoError(t, err)
	_, err = refreshed.GetSignerSuccessionNumber(newSigner)
	require.NoError(t, err)
}

func TestUnauthorizedSnapshotAsyncRefreshConfirmsSigner(t *testing.T) {
	oldSigner := common.HexToAddress("0x0000000000000000000000000000000000000001")
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spans := rotatedSpans()
	client := newDynamicHeimdallClient()
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])

	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore = newSettledTestStore(t, client, time.Millisecond)
	header := &types.Header{Number: big.NewInt(400), Extra: []byte{1}}
	validator := valset.NewValidator(oldSigner, 100)
	snap := newSnapshot(b.chainConfig, b.signatures, 400, header.Hash(), []*valset.Validator{validator})

	_, err := b.authorizedSnapshot(header, snap, newSigner)
	require.Error(t, err)
	require.NotErrorIs(t, err, consensus.ErrUnauthorizedSigner)
	require.Eventually(t, func() bool { return !b.authorizationRefresh.Load() }, time.Second, 10*time.Millisecond)

	_, err = b.authorizedSnapshot(header, snap, newSigner)
	require.ErrorIs(t, err, consensus.ErrUnauthorizedSigner)

	require.NoError(t, b.RefreshAuthorization())
	_, err = b.authorizedSnapshot(header, snap, newSigner)
	require.ErrorIs(t, err, consensus.ErrUnauthorizedSigner)
}

func TestAuthorizationRefreshKeepsResultsForMultipleHeaders(t *testing.T) {
	oldSigner := common.HexToAddress("0x0000000000000000000000000000000000000001")
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spans := rotatedSpans()
	client := newDynamicHeimdallClient()
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore = newSettledTestStore(t, client, time.Millisecond)
	validator := valset.NewValidator(oldSigner, 100)
	header1 := &types.Header{Number: big.NewInt(400), Extra: []byte{1}}
	header2 := &types.Header{Number: big.NewInt(401), Extra: []byte{2}}
	snap := newSnapshot(b.chainConfig, b.signatures, 400, header1.Hash(), []*valset.Validator{validator})

	b.refreshAuthorization(t.Context(), header1, newSigner, b.spanStore.latestSpanSuccessGen.Load())
	b.refreshAuthorization(t.Context(), header2, newSigner, b.spanStore.latestSpanSuccessGen.Load())

	_, err := b.authorizedSnapshot(header1, snap, newSigner)
	require.ErrorIs(t, err, consensus.ErrUnauthorizedSigner)
}

func TestAuthorizationRefreshQueuesConcurrentHeaders(t *testing.T) {
	oldSigner := common.HexToAddress("0x0000000000000000000000000000000000000001")
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spans := rotatedSpans()
	client := &pollingCountClient{dynamicHeimdallClient: newDynamicHeimdallClient(), latestEnter: make(chan struct{}, 1)}
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore = newSettledTestStore(t, client.dynamicHeimdallClient, time.Millisecond)
	b.spanStore.heimdallClient = client
	client.latestCalls.Store(0)
	validator := valset.NewValidator(oldSigner, 100)
	header1 := &types.Header{Number: big.NewInt(400), Extra: []byte{1}}
	header2 := &types.Header{Number: big.NewInt(401), Extra: []byte{2}}
	snap := newSnapshot(b.chainConfig, b.signatures, 400, header1.Hash(), []*valset.Validator{validator})
	snap.spanGeneration = b.spanStore.latestSpanGen.Load()
	block := make(chan struct{})
	client.latestBlock = block

	_, err := b.authorizedSnapshot(header1, snap, newSigner)
	require.ErrorIs(t, err, consensus.ErrAuthorizationPending)
	<-client.latestEnter
	_, err = b.authorizedSnapshot(header2, snap, newSigner)
	require.ErrorIs(t, err, consensus.ErrAuthorizationPending)
	close(block)

	require.Eventually(t, func() bool { return !b.authorizationRefresh.Load() }, time.Second, 10*time.Millisecond)
	require.NotNil(t, b.authorizationResults.Get(header1.Hash()))
	require.NotNil(t, b.authorizationResults.Get(header2.Hash()))
	require.Equal(t, int64(1), client.latestCalls.Load())
}

func TestAuthorizationRefreshDoesNotQueueAfterClose(t *testing.T) {
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.ctxCancel()

	b.refreshAuthorizationAsync(&types.Header{Number: big.NewInt(400)}, common.Address{1}, 0)

	require.Empty(t, b.authorizationQueue)
	require.False(t, b.authorizationRefresh.Load())
}

func TestAuthorizationRefreshQueueIsBounded(t *testing.T) {
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	for i := range authorizationResultLimit {
		b.authorizationQueued[common.BigToHash(big.NewInt(int64(i)))] = struct{}{}
	}
	b.authorizationRefresh.Store(true)
	header := &types.Header{Number: big.NewInt(400), Extra: []byte{1}}

	b.refreshAuthorizationAsync(header, common.Address{1}, 0)

	_, queued := b.authorizationQueued[header.Hash()]
	require.False(t, queued)
	require.Len(t, b.authorizationQueued, authorizationResultLimit)
	require.Empty(t, b.authorizationQueue)
}

type generationBumpClient struct {
	*dynamicHeimdallClient
	store  *SpanStore
	bumpID uint64
	once   sync.Once
}

func TestAuthorizationRefreshRejectsCanceledRebuild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	latest := makeTestSpan(2, 200, 399, "0x0000000000000000000000000000000000000001")
	b.spanStore.latestSpanCache.Store(latest)
	b.spanStore.latestSpanSuccessGen.Store(1)
	header := &types.Header{Number: big.NewInt(400)}
	signer := common.HexToAddress("0x0000000000000000000000000000000000000009")
	snapshot := &Snapshot{ValidatorSet: valset.NewValidatorSet([]*valset.Validator{valset.NewValidator(signer, 1)})}

	b.cacheAuthorization(ctx, header, signer, 1, latest, snapshot)

	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Nil(t, b.authorizationResults.Get(header.Hash()))
}

func TestAuthorizationRefreshRejectsMissingLatestSpan(t *testing.T) {
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore.latestSpanCache.Store(makeTestSpan(2, 200, 399, "0x0000000000000000000000000000000000000001"))
	header := &types.Header{Number: big.NewInt(400)}
	signer := common.HexToAddress("0x0000000000000000000000000000000000000009")
	snapshot := &Snapshot{ValidatorSet: valset.NewValidatorSet([]*valset.Validator{valset.NewValidator(signer, 1)})}

	b.cacheAuthorization(t.Context(), header, signer, 0, nil, snapshot)

	require.Nil(t, b.authorizationResults.Get(header.Hash()))
}

func (c *generationBumpClient) GetSpan(ctx context.Context, spanID uint64) (*borTypes.Span, error) {
	if spanID == c.bumpID {
		c.once.Do(func() { c.store.latestSpanSuccessGen.Add(1) })
	}
	return c.dynamicHeimdallClient.GetSpan(ctx, spanID)
}

func TestAuthorizationRefreshDoesNotConfirmAcrossGenerationChange(t *testing.T) {
	spans := rotatedSpans()
	spans[3] = makeTestSpan(3, 7000, 13399, "0x0000000000000000000000000000000000000003")
	spans[4] = makeTestSpan(4, 7100, 13499, "0x0000000000000000000000000000000000000004")
	dynamic := newDynamicHeimdallClient()
	dynamic.setSpans(spans, spans[4])
	client := &generationBumpClient{dynamicHeimdallClient: dynamic, bumpID: 4}
	store := NewSpanStore(nil, nil, "1337", big.NewInt(0))
	store.heimdallClient = client
	client.store = store
	require.NoError(t, store.updateHeimdallStatus(t.Context()))

	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore = store
	header := &types.Header{Number: big.NewInt(400)}
	b.refreshAuthorization(t.Context(), header, common.HexToAddress("0x0000000000000000000000000000000000000009"), b.spanStore.latestSpanSuccessGen.Load())
	require.Nil(t, b.authorizationResults.Get(header.Hash()))
}

func TestAuthorizationRefreshRequiresLatestSpan(t *testing.T) {
	oldSigner := common.HexToAddress("0x0000000000000000000000000000000000000001")
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spanner := &fakeSpanner{vals: []*valset.Validator{valset.NewValidator(oldSigner, 100)}}
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, spanner, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	header := &types.Header{Number: big.NewInt(100)}
	snap, err := b.getVeBlopSnapshotFromCache(t.Context(), header)
	require.NoError(t, err)
	require.False(t, snap.ValidatorSet.HasAddress(newSigner))
	require.Nil(t, b.spanStore.latestSpanCache.Load())

	b.refreshAuthorization(t.Context(), header, newSigner, b.spanStore.latestSpanSuccessGen.Load())

	require.Nil(t, b.authorizationResults.Get(header.Hash()))
}

func TestUnauthorizedSnapshotRebuildErrorIsUnsettled(t *testing.T) {
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spans := rotatedSpans()
	spans[4] = makeTestSpan(4, 7000, 13399, "0x0000000000000000000000000000000000000004")
	client := newDynamicHeimdallClient()
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])

	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore = newSettledTestStore(t, client, time.Millisecond)
	header := &types.Header{Number: big.NewInt(400)}
	stale, err := b.getVeBlopSnapshotFromCache(t.Context(), header)
	require.NoError(t, err)

	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1], 2: spans[2], 4: spans[4]}, spans[4])
	capture := &spanPollLogCapture{message: "Failed to rebuild snapshot after latest span refresh", messages: make(chan string, 1)}
	previous := log.Root()
	log.SetDefault(log.NewLogger(capture))
	t.Cleanup(func() { log.SetDefault(previous) })
	refreshed := b.refreshUnauthorizedSnapshot(header, stale, newSigner)
	require.True(t, refreshed.spanUnsettled)
	require.Eventually(t, func() bool {
		select {
		case message := <-capture.messages:
			return message == capture.message
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond)
}

func TestSnapshotRebuildUsesCachedDataAfterEngineClose(t *testing.T) {
	spans := rotatedSpans()
	client := newDynamicHeimdallClient()
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])

	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	store := NewSpanStore(nil, nil, "1337", nil)
	store.heimdallClient = client
	require.NoError(t, store.updateHeimdallStatus(t.Context()))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	b.spanStore = store
	header := &types.Header{Number: big.NewInt(400)}
	stale, err := b.getVeBlopSnapshotFromCache(t.Context(), header)
	require.NoError(t, err)
	require.False(t, stale.spanUnsettled)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	refreshed, err := b.getVeBlopSnapshotFromCache(ctx, header)
	require.NoError(t, err)
	require.Equal(t, stale.ValidatorSet.Validators, refreshed.ValidatorSet.Validators)
}

func TestUnauthorizedSnapshotDoesNotUseVeBlopBeforeRio(t *testing.T) {
	oldSigner := common.HexToAddress("0x0000000000000000000000000000000000000001")
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spans := rotatedSpans()
	client := newDynamicHeimdallClient()
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])

	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(1_000)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore = newSettledTestStore(t, client, time.Millisecond)
	client.setSpans(spans, spans[2])

	validator := valset.NewValidator(oldSigner, 100)
	snap := newSnapshot(b.chainConfig, b.signatures, 400, common.Hash{}, []*valset.Validator{validator})
	_, err := b.authorizedSnapshot(&types.Header{Number: big.NewInt(400)}, snap, newSigner)
	require.ErrorIs(t, err, consensus.ErrUnauthorizedSigner)
	require.Equal(t, uint64(1), b.spanStore.latestSpanCache.Load().Id)
}

type deadlineCaptureClient struct {
	*dynamicHeimdallClient
	capture  atomic.Bool
	deadline chan time.Duration
	contexts chan context.Context
}

func (c *deadlineCaptureClient) GetLatestSpan(ctx context.Context) (*borTypes.Span, error) {
	if c.capture.CompareAndSwap(true, false) {
		c.contexts <- ctx
		deadline, ok := ctx.Deadline()
		if !ok {
			c.deadline <- 0
		} else {
			c.deadline <- time.Until(deadline)
		}
		return nil, context.DeadlineExceeded
	}
	return c.dynamicHeimdallClient.GetLatestSpan(ctx)
}

func TestUnauthorizedSnapshotRefreshTimeoutIsUnsettled(t *testing.T) {
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spans := rotatedSpans()
	client := &deadlineCaptureClient{
		dynamicHeimdallClient: newDynamicHeimdallClient(),
		deadline:              make(chan time.Duration, 1),
		contexts:              make(chan context.Context, 1),
	}
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])

	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	chain, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	store := NewSpanStore(nil, nil, "1337", nil)
	store.heimdallClient = client
	require.NoError(t, store.updateHeimdallStatus(t.Context()))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	b.spanStore = store

	header := &types.Header{Number: big.NewInt(400)}
	stale, err := b.getVeBlopSnapshot(chain.HeaderChain(), header, nil, false)
	require.NoError(t, err)
	client.capture.Store(true)
	refreshed := b.refreshUnauthorizedSnapshot(header, stale, newSigner)
	require.True(t, refreshed.spanUnsettled)
	select {
	case remaining := <-client.deadline:
		require.Greater(t, remaining, authorizationRefreshTimeout-time.Second)
		require.LessOrEqual(t, remaining, authorizationRefreshTimeout)
	case <-time.After(time.Second):
		t.Fatal("authorization refresh did not reach Heimdall")
	}
	require.Eventually(t, func() bool { return !b.authorizationRefresh.Load() }, time.Second, 10*time.Millisecond)
	refreshCtx := <-client.contexts
	require.Eventually(t, func() bool { return refreshCtx.Err() != nil }, time.Second, 10*time.Millisecond)
	_, err = b.authorizedSnapshot(header, stale, newSigner)
	require.Error(t, err)
	require.NotErrorIs(t, err, consensus.ErrUnauthorizedSigner)
}

// stallingLatestClient holds one latest-span answer, read before the call
// stalls, until released.
type stallingLatestClient struct {
	*dynamicHeimdallClient
	stall   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func TestAuthorizationRefreshDoesNotReusePreSnapshotFetch(t *testing.T) {
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spans := rotatedSpans()
	client := &stallingLatestClient{
		dynamicHeimdallClient: newDynamicHeimdallClient(),
		entered:               make(chan struct{}),
		release:               make(chan struct{}),
	}
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	store := newSettledTestStore(t, client.dynamicHeimdallClient, time.Millisecond)
	store.heimdallClient = client
	b.spanStore = store

	client.stall.Store(true)
	pollDone := make(chan error, 1)
	go func() { pollDone <- store.updateLatestSpan(t.Context()) }()
	<-client.entered
	header := &types.Header{Number: big.NewInt(400)}
	stale, err := b.getVeBlopSnapshotFromCache(t.Context(), header)
	require.NoError(t, err)
	require.Equal(t, store.latestSpanGen.Load(), stale.spanGeneration)
	client.setSpans(spans, spans[2])

	_, err = b.authorizedSnapshot(header, stale, newSigner)
	require.ErrorIs(t, err, consensus.ErrAuthorizationPending)
	close(client.release)
	require.NoError(t, <-pollDone)
	require.Eventually(t, func() bool { return !b.authorizationRefresh.Load() }, time.Second, 10*time.Millisecond)

	refreshed, err := b.authorizedSnapshot(header, stale, newSigner)
	require.NoError(t, err)
	_, err = refreshed.GetSignerSuccessionNumber(newSigner)
	require.NoError(t, err)
}

func (c *stallingLatestClient) GetLatestSpan(ctx context.Context) (*borTypes.Span, error) {
	latest, err := c.dynamicHeimdallClient.GetLatestSpan(ctx)
	if c.stall.CompareAndSwap(true, false) {
		close(c.entered)
		<-c.release
	}

	return latest, err
}

// A poll that read the latest span before a rotation and answers after a
// refresh must not put the older span back as fresh.
func TestRefreshAuthorizationOutlastsSlowPoll(t *testing.T) {
	t.Parallel()

	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")

	spans := rotatedSpans()
	client := &stallingLatestClient{
		dynamicHeimdallClient: newDynamicHeimdallClient(),
		entered:               make(chan struct{}),
		release:               make(chan struct{}),
	}
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])

	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	chain, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))

	s := NewSpanStore(nil, nil, "1337", nil)
	s.heimdallClient = client
	require.NoError(t, s.updateHeimdallStatus(t.Context()))
	require.NoError(t, s.updateLatestSpan(t.Context()))
	for id := uint64(0); id <= 1; id++ {
		_, err := s.spanById(t.Context(), id)
		require.NoError(t, err)
	}
	b.spanStore = s

	client.stall.Store(true)
	pollDone := make(chan error, 1)
	go func() { pollDone <- s.updateLatestSpan(t.Context()) }()
	<-client.entered

	client.setSpans(spans, spans[2])

	refreshDone := make(chan error, 1)
	go func() { refreshDone <- b.RefreshAuthorization() }()
	var refreshErr error
	refreshed := false
	select {
	case refreshErr = <-refreshDone:
		refreshed = true
	case <-time.After(100 * time.Millisecond):
	}
	close(client.release)

	require.NoError(t, <-pollDone)
	if !refreshed {
		refreshErr = <-refreshDone
	}
	require.NoError(t, refreshErr)

	require.Equal(t, uint64(2), s.latestSpanCache.Load().Id)
	snap, err := b.getVeBlopSnapshot(chain.HeaderChain(), &types.Header{Number: big.NewInt(400)}, nil, false)
	require.NoError(t, err)
	_, err = snap.GetSignerSuccessionNumber(newSigner)
	require.NoError(t, err)
}

func TestUpdateLatestSpanGivesUpWaitingOnCancel(t *testing.T) {
	t.Parallel()

	client := newDynamicHeimdallClient()
	client.setSpans(rotatedSpans(), rotatedSpans()[2])
	s := newSettledTestStore(t, client, 0)

	s.latestSpanFetch <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, s.updateLatestSpan(ctx), context.Canceled)
	require.Nil(t, s.latestSpanCache.Load())
}

func TestVeBlopSnapshotCarriesSpanSettledness(t *testing.T) {
	t.Parallel()

	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")

	cases := []struct {
		name      string
		age       time.Duration
		unsettled bool
	}{
		{name: "fresh latest span", age: time.Millisecond},
		{name: "stale latest span", age: time.Minute, unsettled: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spans := rotatedSpans()
			delete(spans, 2) // the latest span this node sees is 1, fetched age ago
			client := newDynamicHeimdallClient()
			client.setSpans(spans, spans[1])

			borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
			chain, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
			b.spanStore = newSettledTestStore(t, client, tc.age)

			snap, err := b.getVeBlopSnapshot(chain.HeaderChain(), &types.Header{Number: big.NewInt(400)}, nil, false)
			require.NoError(t, err)
			require.Equal(t, tc.unsettled, snap.spanUnsettled)
			require.Equal(t, tc.unsettled, snap.copy().spanUnsettled)

			_, err = snap.GetSignerSuccessionNumber(newSigner)
			var signerErr *UnauthorizedSignerError
			require.ErrorAs(t, err, &signerErr)
			require.Equal(t, !tc.unsettled, errors.Is(err, consensus.ErrUnauthorizedSigner))
		})
	}
}

func TestAuthorizationRefreshIgnoresStaleLatestSpan(t *testing.T) {
	oldSigner := common.HexToAddress("0x0000000000000000000000000000000000000001")
	newSigner := common.HexToAddress("0x0000000000000000000000000000000000000002")
	spans := rotatedSpans()
	client := newDynamicHeimdallClient()
	client.setSpans(map[uint64]*borTypes.Span{0: spans[0], 1: spans[1]}, spans[1])
	borCfg := &params.BorConfig{Sprint: map[string]uint64{"0": 64}, Period: map[string]uint64{"0": 2}, RioBlock: big.NewInt(0)}
	_, b := newChainAndBorForTest(t, &fakeSpanner{}, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	b.spanStore = newSettledTestStore(t, client, time.Millisecond)
	generation := b.spanStore.latestSpanSuccessGen.Load()

	// Span 2 rotated in, but a lagging endpoint answers with span 0.
	client.setSpans(spans, spans[0])
	header := &types.Header{Number: big.NewInt(400), Extra: []byte{1}}
	b.refreshAuthorization(t.Context(), header, newSigner, generation)

	require.Equal(t, generation, b.spanStore.latestSpanSuccessGen.Load())
	require.Nil(t, b.authorizationResults.Get(header.Hash()))
	require.Equal(t, uint64(1), b.spanStore.latestSpanCache.Load().Id)
	snap := newSnapshot(b.chainConfig, b.signatures, 400, header.Hash(), []*valset.Validator{valset.NewValidator(oldSigner, 100)})
	_, err := b.authorizedSnapshot(header, snap, newSigner)
	require.Error(t, err)
	require.NotErrorIs(t, err, consensus.ErrUnauthorizedSigner)
}
