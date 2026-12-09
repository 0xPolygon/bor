package server

import (
	"net/http"
	"time"
)

// headAgeMs returns how long ago, in milliseconds, a block with the given
// timestamp was sealed. A timestamp ahead of the local clock counts as fresh.
func headAgeMs(headTime uint64, now time.Time) int64 {
	return max(now.Sub(time.Unix(int64(headTime), 0)).Milliseconds(), 0)
}

// blocksBehind returns how far the head is below the highest block seen from peers.
func blocksBehind(head, highest uint64) uint64 {
	return max(highest, head) - head
}

// headTooOld reports whether the node is behind its peers by more than
// health.max_head_age. Head age alone can't tell a lagging node from a chain
// that stopped producing blocks, so a stale head only counts while peers hold
// a newer block. catching_up doesn't cover this: it only reflects the initial
// sync, so a node that falls a few blocks behind afterwards still reports
// itself as caught up.
func (s *Server) headTooOld(healthResponse map[string]any) bool {
	maxAge := s.config.Health.MaxHeadAge
	if maxAge <= 0 {
		return false
	}
	// A missing node_info leaves borInfo nil, and reading a nil map is safe.
	borInfo, _ := healthResponse["node_info"].(map[string]any)
	if behind, _ := borInfo["blocks_behind"].(uint64); behind == 0 {
		return false
	}
	ageMs, ok := borInfo["latest_block_age_ms"].(int64)
	return ok && time.Duration(ageMs)*time.Millisecond > maxAge
}

// healthHTTPStatus maps the health status to the HTTP status of the /health response.
// Load balancers only look at the HTTP status, so health.critical_returns_503 lets
// them take a critical node out of rotation.
func (s *Server) healthHTTPStatus(sts HealthStatus, upstream int) int {
	if sts.Level == StatusCritical && s.config != nil && s.config.Health != nil && s.config.Health.CriticalReturns503 {
		return http.StatusServiceUnavailable
	}
	return upstream
}
