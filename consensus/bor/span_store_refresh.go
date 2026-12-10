package bor

import (
	"context"
	"errors"
	"time"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"

	"github.com/ethereum/go-ethereum/common"
)

// Wait for a new span whose selected producers are different from the current header author.
func (s *SpanStore) waitForNewSpan(targetBlockNumber uint64, currentHeaderAuthor common.Address, timeout time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	currentSpan, err := s.refreshSpanByBlockNumber(ctx, targetBlockNumber)
	for {
		if err != nil && !errors.Is(err, errSpanNotFound) {
			return false, err
		}
		if err == nil && spanSelectsDifferentProducer(currentSpan, targetBlockNumber, currentHeaderAuthor) {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, nil
		case <-time.After(heimdallPollInterval):
			currentSpan, err = s.refreshSpanByBlockNumber(ctx, targetBlockNumber)
		}
	}
}

func spanSelectsDifferentProducer(currentSpan *borTypes.Span, targetBlockNumber uint64, currentHeaderAuthor common.Address) bool {
	return currentSpan.StartBlock <= targetBlockNumber && currentSpan.EndBlock >= targetBlockNumber &&
		common.HexToAddress(currentSpan.SelectedProducers[0].Signer) != currentHeaderAuthor
}

// updateLatestSpanShared waits for an in-flight refresh and reuses it, or starts one.
func (s *SpanStore) updateLatestSpanShared(ctx context.Context, observedGeneration uint64) error {
	if s.heimdallClient == nil {
		return nil
	}
	select {
	case s.latestSpanFetch <- struct{}{}:
		defer func() { <-s.latestSpanFetch }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.latestSpanSuccessGen.Load() > observedGeneration {
		return nil
	}
	if err := s.waitLatestSpanRetry(ctx, heimdallPollInterval); err != nil {
		return err
	}
	return s.fetchLatestSpanTracked(ctx)
}

func (s *SpanStore) fetchLatestSpanTracked(ctx context.Context) error {
	s.latestSpanAttemptAt.Store(time.Now().UnixNano())
	generation := s.latestSpanGen.Add(1)
	if err := s.fetchLatestSpan(ctx); err != nil {
		s.latestSpanFailureAt.Store(time.Now().UnixNano())
		return err
	}
	s.latestSpanSuccessGen.Store(generation)
	return nil
}

func (s *SpanStore) waitLatestSpanRetry(ctx context.Context, interval time.Duration) error {
	delay := time.Until(time.Unix(0, s.latestSpanAttemptAt.Load()).Add(interval))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *SpanStore) updateLatestSpanIfOlder(ctx context.Context, maxAge time.Duration) error {
	if s.heimdallClient == nil || s.latestSpanIsRecent(maxAge) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.latestSpanFetch <- struct{}{}:
		defer func() { <-s.latestSpanFetch }()
	default:
		return nil
	}
	return s.fetchLatestSpanIfOlder(ctx, maxAge)
}

func (s *SpanStore) fetchLatestSpanIfOlder(ctx context.Context, maxAge time.Duration) error {
	if s.latestSpanIsRecent(maxAge) || s.latestSpanFailureIsRecent(maxAge) {
		return nil
	}
	return s.fetchLatestSpanTracked(ctx)
}

func (s *SpanStore) latestSpanIsRecent(maxAge time.Duration) bool {
	lastUpdate := time.Unix(0, s.latestSpanAt.Load())
	return lastUpdate.Add(maxAge).After(time.Now())
}

func (s *SpanStore) latestSpanFailureIsRecent(maxAge time.Duration) bool {
	lastFailure := time.Unix(0, s.latestSpanFailureAt.Load())
	return lastFailure.Add(maxAge).After(time.Now())
}
