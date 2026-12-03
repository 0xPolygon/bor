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
		return err
	}
	s.latestSpanSuccessGen.Store(generation)
	return nil
}

func (s *SpanStore) latestSpanIsRecent(maxAge time.Duration) bool {
	lastUpdate := time.Unix(0, s.latestSpanAt.Load())
	return lastUpdate.Add(maxAge).After(time.Now())
}
