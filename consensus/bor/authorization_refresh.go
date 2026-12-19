package bor

import (
	"context"
	"time"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	"github.com/jellydator/ttlcache/v3"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

const (
	authorizationRefreshTimeout = 5 * time.Second
	// Outlives the downloader's 10s backoff on a pending verdict, so the retried peer meets the settled one.
	// Rotation still invalidates entries through the span id check.
	authorizationResultTTL = 30 * time.Second
)

type authorizationRefreshResult struct {
	spanID   uint64
	snapshot *Snapshot
}

type authorizationRefreshRequest struct {
	header             *types.Header
	signer             common.Address
	observedGeneration uint64
}

func newAuthorizationResults() *ttlcache.Cache[common.Hash, *authorizationRefreshResult] {
	return ttlcache.New(
		ttlcache.WithTTL[common.Hash, *authorizationRefreshResult](authorizationResultTTL),
		ttlcache.WithCapacity[common.Hash, *authorizationRefreshResult](authorizationResultLimit),
	)
}

func (c *Bor) authorizedSnapshot(header *types.Header, snap *Snapshot, signer common.Address) (*Snapshot, error) {
	if snap.ValidatorSet.HasAddress(signer) || snap.isAllowedByValidatorSetOverride(signer, header.Number.Uint64()) {
		return snap, nil
	}
	refreshed := c.refreshUnauthorizedSnapshot(header, snap, signer)
	if refreshed.ValidatorSet.HasAddress(signer) || refreshed.isAllowedByValidatorSetOverride(signer, header.Number.Uint64()) {
		return refreshed, nil
	}
	return nil, &UnauthorizedSignerError{Number: header.Number.Uint64(), Signer: signer.Bytes(), AllowedSigners: refreshed.ValidatorSet.Validators, spanUnsettled: refreshed.spanUnsettled}
}

func (c *Bor) refreshUnauthorizedSnapshot(header *types.Header, snap *Snapshot, signer common.Address) *Snapshot {
	if snap.spanUnsettled || !c.config.IsRio(header.Number) {
		return snap
	}
	if item := c.authorizationResults.Get(header.Hash()); item != nil {
		result := item.Value()
		if latest := c.spanStore.latestSpanCache.Load(); latest != nil && result.spanID == latest.Id {
			if result.snapshot != nil {
				return result.snapshot
			}
			return snap
		}
	}
	observedGeneration := snap.spanGeneration
	if observedGeneration == 0 {
		observedGeneration = c.spanStore.latestSpanGen.Load()
	}
	c.refreshAuthorizationAsync(header, signer, observedGeneration)
	unsettled := *snap
	unsettled.spanUnsettled = true
	return &unsettled
}

func (c *Bor) refreshAuthorizationAsync(header *types.Header, signer common.Address, observedGeneration uint64) {
	if c.ctx.Err() != nil {
		return
	}
	hash := header.Hash()
	c.authorizationQueueMu.Lock()
	if _, queued := c.authorizationQueued[hash]; !queued && len(c.authorizationQueued) < authorizationResultLimit {
		c.authorizationQueue = append(c.authorizationQueue, authorizationRefreshRequest{
			header:             types.CopyHeader(header),
			signer:             signer,
			observedGeneration: observedGeneration,
		})
		c.authorizationQueued[hash] = struct{}{}
	}
	start := c.authorizationRefresh.CompareAndSwap(false, true)
	c.authorizationQueueMu.Unlock()
	if start {
		go c.runAuthorizationRefreshes()
	}
}

func (c *Bor) runAuthorizationRefreshes() {
	for {
		request, ok := c.nextAuthorizationRefresh()
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, authorizationRefreshTimeout)
		c.refreshAuthorization(ctx, request.header, request.signer, request.observedGeneration)
		cancel()
		c.authorizationQueueMu.Lock()
		delete(c.authorizationQueued, request.header.Hash())
		c.authorizationQueueMu.Unlock()
	}
}

func (c *Bor) nextAuthorizationRefresh() (authorizationRefreshRequest, bool) {
	c.authorizationQueueMu.Lock()
	defer c.authorizationQueueMu.Unlock()
	if len(c.authorizationQueue) == 0 {
		c.authorizationRefresh.Store(false)
		return authorizationRefreshRequest{}, false
	}
	request := c.authorizationQueue[0]
	c.authorizationQueue = c.authorizationQueue[1:]
	return request, true
}

func (c *Bor) refreshAuthorization(ctx context.Context, target *types.Header, signer common.Address, observedGeneration uint64) {
	if err := c.spanStore.updateLatestSpanShared(ctx, observedGeneration); err != nil {
		log.Debug("Failed to refresh latest span after unauthorized signer", "err", err)
		return
	}
	generation := c.spanStore.latestSpanSuccessGen.Load()
	latest := c.spanStore.latestSpanCache.Load()
	c.rebuildAuthorization(ctx, target, signer, generation, latest)
}

func (c *Bor) rebuildAuthorization(ctx context.Context, target *types.Header, signer common.Address, generation uint64, latest *borTypes.Span) {
	refreshed, err := c.getVeBlopSnapshotFromCache(ctx, target)
	if err != nil {
		log.Debug("Failed to rebuild snapshot after latest span refresh", "err", err)
		return
	}
	c.cacheAuthorization(ctx, target, signer, generation, latest, refreshed)
}

func (c *Bor) cacheAuthorization(ctx context.Context, target *types.Header, signer common.Address, generation uint64, latest *borTypes.Span, refreshed *Snapshot) {
	if ctx.Err() != nil {
		return
	}
	current := c.spanStore.latestSpanCache.Load()
	if latest == nil || c.spanStore.latestSpanSuccessGen.Load() != generation || current == nil || current.Id != latest.Id {
		return
	}
	result := &authorizationRefreshResult{spanID: latest.Id}
	if refreshed.ValidatorSet.HasAddress(signer) || refreshed.isAllowedByValidatorSetOverride(signer, target.Number.Uint64()) {
		result.snapshot = refreshed
	}
	c.authorizationResults.Set(target.Hash(), result, ttlcache.DefaultTTL)
}

// RefreshAuthorization fetches the latest span before a settled rejection is confirmed.
func (c *Bor) RefreshAuthorization() error {
	ctx, cancel := context.WithTimeout(c.ctx, authorizationRefreshTimeout)
	defer cancel()
	return c.spanStore.updateLatestSpan(ctx)
}
