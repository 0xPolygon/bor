package bor

import "context"

// updateLatestSpanShared waits for an in-flight refresh and reuses it, or starts one.
func (s *SpanStore) updateLatestSpanShared(ctx context.Context) error {
	if s.heimdallClient == nil {
		return nil
	}
	previous := s.latestSpanAt.Load()
	select {
	case s.latestSpanFetch <- struct{}{}:
		defer func() { <-s.latestSpanFetch }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.latestSpanAt.Load() != previous {
		return nil
	}
	return s.fetchLatestSpan(ctx)
}
