package heimdall

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"github.com/0xPolygon/heimdall-v2/x/bor/types"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"

	"github.com/ethereum/go-ethereum/consensus/bor/clerk"
	"github.com/ethereum/go-ethereum/consensus/bor/heimdall/checkpoint"
	"github.com/ethereum/go-ethereum/consensus/bor/heimdall/milestone"
	"github.com/ethereum/go-ethereum/log"
)

const (
	defaultAttemptTimeout       = 30 * time.Second
	defaultProbeTimeout         = 5 * time.Second
	defaultHealthCheckInterval  = 10 * time.Second
	defaultConsecutiveThreshold = 3
	defaultPromotionCooldown    = 60 * time.Second
)

// Endpoint matches bor.IHeimdallClient. It is exported so that external
// packages can build []Endpoint slices for NewMultiHeimdallClient without
// running into Go's covariant-slice restriction.
type Endpoint interface {
	StateSyncEvents(ctx context.Context, fromID uint64, to int64) ([]*clerk.EventRecordWithTime, error)
	GetSpan(ctx context.Context, spanID uint64) (*types.Span, error)
	GetLatestSpan(ctx context.Context) (*types.Span, error)
	FetchCheckpoint(ctx context.Context, number int64) (*checkpoint.Checkpoint, error)
	FetchCheckpointCount(ctx context.Context) (int64, error)
	FetchMilestone(ctx context.Context) (*milestone.Milestone, error)
	FetchMilestoneCount(ctx context.Context) (int64, error)
	FetchStatus(ctx context.Context) (*ctypes.SyncInfo, error)
	Close()
}

// MultiHeimdallClient wraps N heimdall clients (primary at index 0, failovers
// at 1..N-1) and transparently cascades through them when the active client is
// unreachable. A background health registry continuously probes ALL endpoints,
// requires consecutive successes + cooldown before promotion, and gives cascade
// full visibility into endpoint health.
type MultiHeimdallClient struct {
	clients        []Endpoint
	registry       *HealthRegistry
	attemptTimeout time.Duration
	probeTimeout   time.Duration
	probeCtx       context.Context // cancelled on Close to abort in-flight probes
	probeCancel    context.CancelFunc

	// latestSeen is the newest block time, in unix seconds, that any endpoint
	// has reported for a state-sync check.
	latestSeen atomic.Int64
}

func NewMultiHeimdallClient(clients ...Endpoint) (*MultiHeimdallClient, error) {
	if len(clients) == 0 {
		return nil, fmt.Errorf("NewMultiHeimdallClient requires at least one client")
	}

	probeCtx, probeCancel := context.WithCancel(context.Background())

	f := &MultiHeimdallClient{
		clients:        clients,
		attemptTimeout: defaultAttemptTimeout,
		probeTimeout:   defaultProbeTimeout,
		probeCtx:       probeCtx,
		probeCancel:    probeCancel,
	}

	f.registry = NewHealthRegistry(
		len(clients),
		f.probeEndpoint,
		nil, // HTTP client doesn't need onSwitch callback
		RegistryMetrics{
			ProbeAttempts:     failoverProbeAttempts,
			ProbeSuccesses:    failoverProbeSuccesses,
			ProactiveSwitches: failoverProactiveSwitches,
			ActiveGauge:       failoverActiveGauge,
			HealthyEndpoints:  failoverHealthyEndpoints,
		},
	)

	return f, nil
}

// probeEndpoint probes a single endpoint via FetchStatus.
func (f *MultiHeimdallClient) probeEndpoint(i int) error {
	ctx, cancel := context.WithTimeout(f.probeCtx, f.probeTimeout)
	defer cancel()

	_, err := f.clients[i].FetchStatus(ctx)

	return err
}

// ensureHealthRegistry lazily starts the health registry goroutine on the first
// API call. This allows tests to configure fields (thresholds, intervals) after
// construction but before the goroutine reads them.
func (f *MultiHeimdallClient) ensureHealthRegistry() {
	if len(f.clients) > 1 {
		f.registry.Start()
	}
}

// errStateSyncUnconfirmed marks an endpoint that couldn't show it has a block
// past a state-sync cutoff.
var errStateSyncUnconfirmed = errors.New("heimdall endpoint has no block past the state-sync cutoff")

// stateSyncCutoffMargin is how far past the cutoff an endpoint's latest block
// has to be. CometBFT reports a block before the application has committed it,
// and queries read committed state, so a block only just past the cutoff may
// not be visible to them yet. On mainnet and Amoy a current Heimdall is about
// the state-sync delay past the cutoff, well clear of the margin. A network
// with a shorter delay relies on the freshest-endpoint path in StateSyncEvents.
const stateSyncCutoffMargin = 10 * time.Second

// StateSyncEvents only takes an answer from an endpoint whose latest block is
// past the cutoff. Heimdall settles which records a cutoff covers once it has
// such a block and returns an empty list until then, so a lagging endpoint's
// empty list differs from a current one's answer and from the block other
// nodes build.
func (f *MultiHeimdallClient) StateSyncEvents(ctx context.Context, fromID uint64, to int64) ([]*clerk.EventRecordWithTime, error) {
	query := func(ctx context.Context, c Endpoint) ([]*clerk.EventRecordWithTime, error) {
		return c.StateSyncEvents(ctx, fromID, to)
	}

	threshold := to + int64(stateSyncCutoffMargin/time.Second)

	var (
		confirmed, behind bool
		freshest          Endpoint // newest endpoint past the cutoff but inside the margin
		freshestTime      int64
	)

	events, err := callWithFailover(f, ctx, func(ctx context.Context, c Endpoint) ([]*clerk.EventRecordWithTime, error) {
		latest, err := latestBlockTime(ctx, c)
		if err != nil {
			return nil, fmt.Errorf("%w: status: %w", errStateSyncUnconfirmed, err)
		}

		t := latest.Unix()
		f.noteLatestSeen(t)

		if t <= threshold {
			behind = true
			if t > to && t > freshestTime {
				freshest, freshestTime = c, t
			}

			return nil, fmt.Errorf("%w: latest block time %d, cutoff %d", errStateSyncUnconfirmed, t, to)
		}

		confirmed = true

		return query(ctx, c)
	})

	if err == nil || confirmed || ctx.Err() != nil {
		return events, err
	}

	// Every endpoint past the cutoff is still inside the margin, which is the
	// normal case when the state-sync delay is shorter than the margin. Ask the
	// freshest of them rather than fail every block.
	if freshest != nil {
		log.Warn("Heimdall failover: no endpoint clear of the state-sync cutoff margin, querying the freshest", "fromID", fromID, "to", to, "latest", freshestTime)

		subCtx, cancel := context.WithTimeout(ctx, f.attemptTimeout)
		defer cancel()

		return freshest.StateSyncEvents(subCtx, fromID, to)
	}

	// No endpoint has ever reported a block past the cutoff itself, so none can
	// give more than an empty list. Query without the check instead of failing
	// the block. Once one has, for an earlier page of the same block, a lagging
	// endpoint's empty list would cut the block's state syncs short. The error
	// stands then, as it does when no endpoint answered at all, and the block is
	// retried.
	if behind && f.latestSeen.Load() <= to {
		log.Warn("Heimdall failover: no endpoint past the state-sync cutoff, querying unchecked", "fromID", fromID, "to", to, "err", err)

		events, err = callWithFailover(f, ctx, query)
		// Heimdall only returns records for a cutoff it has a block past, so the
		// endpoint that answered is past it even if its status call failed.
		if len(events) > 0 {
			f.noteLatestSeen(to + 1)
		}

		return events, err
	}

	return events, err
}

// noteLatestSeen raises latestSeen to t if t is newer.
func (f *MultiHeimdallClient) noteLatestSeen(t int64) {
	for {
		seen := f.latestSeen.Load()
		if t <= seen || f.latestSeen.CompareAndSwap(seen, t) {
			return
		}
	}
}

// LatestBlockTimer is implemented by endpoints whose FetchStatus can come from
// a different node than the one serving their queries.
type LatestBlockTimer interface {
	LatestBlockTime(ctx context.Context) (time.Time, error)
}

// latestBlockTime returns the latest block time of the node that serves c's
// queries.
func latestBlockTime(ctx context.Context, c Endpoint) (time.Time, error) {
	if t, ok := c.(LatestBlockTimer); ok {
		return t.LatestBlockTime(ctx)
	}

	status, err := c.FetchStatus(ctx)
	if err != nil {
		return time.Time{}, err
	}

	return status.LatestBlockTime, nil
}

func (f *MultiHeimdallClient) GetSpan(ctx context.Context, spanID uint64) (*types.Span, error) {
	return callWithFailover(f, ctx, func(ctx context.Context, c Endpoint) (*types.Span, error) {
		return c.GetSpan(ctx, spanID)
	})
}

func (f *MultiHeimdallClient) GetLatestSpan(ctx context.Context) (*types.Span, error) {
	return callWithFailover(f, ctx, func(ctx context.Context, c Endpoint) (*types.Span, error) {
		return c.GetLatestSpan(ctx)
	})
}

func (f *MultiHeimdallClient) FetchCheckpoint(ctx context.Context, number int64) (*checkpoint.Checkpoint, error) {
	return callWithFailover(f, ctx, func(ctx context.Context, c Endpoint) (*checkpoint.Checkpoint, error) {
		return c.FetchCheckpoint(ctx, number)
	})
}

func (f *MultiHeimdallClient) FetchCheckpointCount(ctx context.Context) (int64, error) {
	return callWithFailover(f, ctx, func(ctx context.Context, c Endpoint) (int64, error) {
		return c.FetchCheckpointCount(ctx)
	})
}

func (f *MultiHeimdallClient) FetchMilestone(ctx context.Context) (*milestone.Milestone, error) {
	return callWithFailover(f, ctx, func(ctx context.Context, c Endpoint) (*milestone.Milestone, error) {
		return c.FetchMilestone(ctx)
	})
}

func (f *MultiHeimdallClient) FetchMilestoneCount(ctx context.Context) (int64, error) {
	return callWithFailover(f, ctx, func(ctx context.Context, c Endpoint) (int64, error) {
		return c.FetchMilestoneCount(ctx)
	})
}

func (f *MultiHeimdallClient) FetchStatus(ctx context.Context) (*ctypes.SyncInfo, error) {
	return callWithFailover(f, ctx, func(ctx context.Context, c Endpoint) (*ctypes.SyncInfo, error) {
		return c.FetchStatus(ctx)
	})
}

func (f *MultiHeimdallClient) Close() {
	f.probeCancel() // cancel in-flight probes first
	f.registry.Stop()

	for _, c := range f.clients {
		c.Close()
	}
}

// callWithFailover executes fn against the active client. If the active client
// fails with a failover-eligible error, it marks it unhealthy and cascades
// through remaining clients using health registry information.
func callWithFailover[T any](f *MultiHeimdallClient, ctx context.Context, fn func(context.Context, Endpoint) (T, error)) (T, error) {
	f.ensureHealthRegistry()

	active := f.registry.Active()

	subCtx, cancel := context.WithTimeout(ctx, f.attemptTimeout)
	result, err := fn(subCtx, f.clients[active])
	cancel()

	if err == nil {
		return result, nil
	}

	if !isFailoverError(err, ctx) {
		var zero T
		return zero, err
	}

	// Mark the active endpoint unhealthy in the registry.
	f.registry.MarkUnhealthy(active, err)

	if active == 0 {
		log.Warn("Heimdall failover: primary failed, cascading", "err", err)
	}

	return cascadeClients(f, ctx, fn, active, err)
}

// cascadeClients tries all endpoints in priority order using health registry
// information. It uses a three-pass approach:
//  1. Healthy + cooled endpoints in priority order (skipping failed active)
//  2. Healthy but NOT cooled endpoints in priority order
//  3. Unhealthy endpoints in priority order (last resort)
func cascadeClients[T any](f *MultiHeimdallClient, ctx context.Context, fn func(context.Context, Endpoint) (T, error), failed int, lastErr error) (T, error) {
	n := len(f.clients)

	// Build candidate lists based on health state.
	snap := f.registry.HealthSnapshot()
	cooldown := f.registry.PromotionCooldown

	var cooled, uncooled, unhealthy []int

	for i := 0; i < n; i++ {
		if i == failed {
			continue
		}

		if snap[i].Healthy {
			if time.Since(snap[i].HealthySince) >= cooldown {
				cooled = append(cooled, i)
			} else {
				uncooled = append(uncooled, i)
			}
		} else {
			unhealthy = append(unhealthy, i)
		}
	}

	// Try each pass in order.
	passes := [][]int{cooled, uncooled, unhealthy}

	for _, candidates := range passes {
		for _, i := range candidates {
			subCtx, cancel := context.WithTimeout(ctx, f.attemptTimeout)
			result, err := fn(subCtx, f.clients[i])
			cancel()

			if err == nil {
				f.registry.SetActive(i)
				f.registry.MarkSuccess(i)

				failoverSwitchCounter.Inc(1)

				log.Warn("Heimdall failover: switched to client", "index", i)

				return result, nil
			}

			lastErr = err

			if !isFailoverError(err, ctx) {
				var zero T
				return zero, err
			}

			// Mark this endpoint unhealthy too.
			f.registry.MarkUnhealthy(i, err)
		}
	}

	var zero T
	return zero, lastErr
}

// isFailoverError returns true if the error warrants trying the secondary.
// It distinguishes between sub-context timeouts (failover-eligible) and
// caller context cancellation (not eligible).
func isFailoverError(err error, callerCtx context.Context) bool {
	if err == nil {
		return false
	}

	// If the caller's context is done, this is not a failover scenario
	if callerCtx.Err() != nil {
		return false
	}

	// Shutdown detected - not a transport error
	if errors.Is(err, ErrShutdownDetected) {
		return false
	}

	if errors.Is(err, errStateSyncUnconfirmed) {
		return true
	}

	// 503 is a Heimdall feature-gate, not a transport issue
	if errors.Is(err, ErrServiceUnavailable) {
		return false
	}

	// Transport errors
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	// No response from Heimdall
	if errors.Is(err, ErrNoResponse) {
		return true
	}

	// Server-side HTTP error (5xx, excluding 503 which is already handled above).
	// Client errors (4xx) are logical errors; the secondary would return the same response.
	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode >= 500
	}

	// Sub-context deadline exceeded (the caller's context is still alive at this point)
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	// Context canceled from sub-context (caller ctx is still alive)
	if errors.Is(err, context.Canceled) {
		return true
	}

	return false
}
