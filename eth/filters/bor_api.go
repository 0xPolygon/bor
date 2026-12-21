package filters

import (
	"context"
	"errors"
	"fmt"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

var errNoBorSprintConfig = errors.New("bor sprint config not set, bor block log ranges are unavailable")

// defaultBorRangeLimit caps a bor log range query when no range limit is
// configured. The scan has no index: it reads a header and a bor receipt for
// every sprint end in the range, so an open range would walk the whole chain.
const defaultBorRangeLimit = 100_000

// SetChainConfig sets chain config
func (api *FilterAPI) SetChainConfig(chainConfig *params.ChainConfig) {
	api.chainConfig = chainConfig
}

func (api *FilterAPI) GetBorBlockLogs(ctx context.Context, crit FilterCriteria) ([]*types.Log, error) {
	if api.chainConfig == nil {
		return nil, errors.New("no chain config found. Proper PublicFilterAPI initialization required")
	}

	if err := api.checkLogQueryLimits(crit); err != nil {
		return nil, err
	}

	// get sprint from bor config
	borConfig := api.chainConfig.Bor

	var filter *BorBlockLogsFilter
	if crit.BlockHash != nil {
		if crit.FromBlock != nil || crit.ToBlock != nil {
			return nil, errBlockHashWithRange
		}
		// The filter reads a zero block hash as a range query.
		if *crit.BlockHash == (common.Hash{}) {
			return nil, errUnknownBlock
		}
		// Block filter requested, construct a single-shot filter
		filter = NewBorBlockLogsFilter(api.sys.backend, borConfig, *crit.BlockHash, crit.Addresses, crit.Topics)
	} else {
		var err error
		if filter, err = api.newBorRangeFilter(ctx, borConfig, crit); err != nil {
			return nil, err
		}
		// No full block yet, so nothing to scan.
		if filter == nil {
			return returnLogs(nil), nil
		}
	}

	// Run the filter and return all the logs
	logs, err := filter.Logs(ctx)
	if err != nil {
		return nil, err
	}

	return returnLogs(logs), err
}

// newBorRangeFilter validates a block range the same way GetLogs does and
// builds the bor logs filter over it.
func (api *FilterAPI) newBorRangeFilter(ctx context.Context, borConfig *params.BorConfig, crit FilterCriteria) (*BorBlockLogsFilter, error) {
	// The range scan steps through sprint ends, so it needs a sprint schedule
	// (developer chains have none).
	if borConfig == nil || len(borConfig.Sprint) == 0 {
		return nil, errNoBorSprintConfig
	}

	// Convert the RPC block numbers into internal representations
	begin := rpc.LatestBlockNumber.Int64()
	if crit.FromBlock != nil {
		begin = crit.FromBlock.Int64()
	}

	end := rpc.LatestBlockNumber.Int64()
	if crit.ToBlock != nil {
		end = crit.ToBlock.Int64()
	}

	if begin > 0 && end > 0 && begin > end {
		return nil, errInvalidBlockRange
	}

	filter := NewBorBlockLogsRangeFilter(api.sys.backend, borConfig, begin, end, crit.Addresses, crit.Topics)

	return api.checkBorRange(ctx, filter)
}

// checkBorRange resolves the filter's bounds to the heights the scan will use
// and applies the pruning and range limits to them. Safe and finalized resolve
// to their own headers, which can sit far behind the head, and latest is the
// last full block, which lags the header tip during snap sync. The filter is
// nil when there is no full block to scan yet.
func (api *FilterAPI) checkBorRange(ctx context.Context, filter *BorBlockLogsFilter) (*BorBlockLogsFilter, error) {
	latest, err := api.sys.backend.HeaderByNumber(ctx, rpc.LatestBlockNumber)
	if err != nil {
		return nil, err
	}

	if latest == nil {
		return nil, nil
	}

	head := latest.Number.Uint64()

	if filter.begin, err = filter.resolveBlockNumber(ctx, filter.begin, head); err != nil {
		return nil, err
	}

	if filter.end, err = filter.resolveBlockNumber(ctx, filter.end, head); err != nil {
		return nil, err
	}

	if uint64(filter.begin) < api.sys.backend.HistoryPruningCutoff() {
		return nil, &history.PrunedHistoryError{}
	}

	if limit := api.sys.cfg.RangeLimit; limit != 0 {
		if err := checkBlockRangeLimit(filter.begin, filter.end, head, limit); err != nil {
			return nil, err
		}

		return filter, nil
	}

	if filter.lastScanned(filter.end)-filter.begin > defaultBorRangeLimit {
		return nil, fmt.Errorf("%w: bor log ranges are capped at %d blocks unless a range limit is set", errExceedBlockRangeLimit, defaultBorRangeLimit)
	}

	return filter, nil
}

// NewDeposits send a notification each time a new deposit received from bridge.
func (api *FilterAPI) NewDeposits(ctx context.Context, crit ethereum.StateSyncFilter) (*rpc.Subscription, error) {
	notifier, supported := rpc.NotifierFromContext(ctx)
	if !supported {
		return &rpc.Subscription{}, rpc.ErrNotificationsUnsupported
	}

	rpcSub := notifier.CreateSubscription()

	go func() {
		stateSyncData := make(chan *types.StateSyncData, 10)
		stateSyncSub := api.events.SubscribeNewDeposits(stateSyncData)

		//nolint:staticcheck
		for {
			select {
			case h := <-stateSyncData:
				if h != nil && (crit.ID == h.ID || crit.Contract == h.Contract ||
					(crit.ID == 0 && crit.Contract == common.Address{})) {
					notifier.Notify(rpcSub.ID, h)
				}
			case <-rpcSub.Err():
				stateSyncSub.Unsubscribe()
				return
			case <-notifier.Closed():
				stateSyncSub.Unsubscribe()
				return
			}
		}
	}()

	return rpcSub, nil
}
