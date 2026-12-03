package bor

import (
	"context"
	"time"
)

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
	return s.fetchLatestSpanTracked(ctx)
}

func (s *SpanStore) fetchLatestSpanTracked(ctx context.Context) error {
	generation := s.latestSpanGen.Add(1)
	if err := s.fetchLatestSpan(ctx); err != nil {
		s.latestSpanFailureAt.Store(time.Now().UnixNano())
		return err
	}
	s.latestSpanSuccessGen.Store(generation)
	return nil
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
