package bor

import (
	"bytes"
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rlp"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
)

const (
	spanRangeSnapshotVersion  = uint64(1)
	maxSpanRangeSnapshotSize  = 1024 * 1024
	maxSpanRangeSnapshotItems = 50_000
	spanRangeSnapshotPrefix   = "bor-span-ranges-"
)

var encodeSpanRangeRLP = rlp.EncodeToBytes

type persistedSpanRange struct {
	ID    uint64
	Start uint64
	End   uint64
}

type spanRangeSnapshotPayload struct {
	Version  uint64
	ChainID  string
	RioBlock string
	LatestID uint64
	Ranges   []persistedSpanRange
}

type spanRangeSnapshot struct {
	Payload  spanRangeSnapshotPayload
	Checksum []byte
}

func spanRangeSnapshotKey(chainID string, rioBlock *big.Int) []byte {
	if rioBlock == nil {
		return nil
	}
	identity := []byte(chainID + ":" + rioBlock.String())
	return append([]byte(spanRangeSnapshotPrefix), crypto.Keccak256(identity)...)
}

func (s *SpanStore) setSpanRangeDatabase(db ethdb.KeyValueStore) {
	key := spanRangeSnapshotKey(s.chainId, s.rioBlock)
	if db == nil || key == nil {
		return
	}
	s.rangeDB = db
	s.rangeDBKey = key
	s.rangePersistenceOn.Store(true)
	s.startRangePersistence()

	present, err := db.Has(key)
	if err != nil {
		log.Warn("Failed to check span range snapshot", "err", err)
		return
	}
	if !present {
		return
	}
	blob, err := db.Get(key)
	if err != nil {
		log.Warn("Failed to read span range snapshot", "err", err)
		return
	}
	snapshot, err := decodeSpanRangeSnapshot(blob, s.chainId, s.rioBlock)
	if err != nil {
		log.Warn("Ignoring invalid span range snapshot", "err", err)
		return
	}
	s.spanRangesMu.Lock()
	s.pendingRangeSnapshot = snapshot
	s.spanRangesMu.Unlock()
}

func decodeSpanRangeSnapshot(blob []byte, chainID string, rioBlock *big.Int) (*spanRangeSnapshot, error) {
	if len(blob) > maxSpanRangeSnapshotSize {
		return nil, fmt.Errorf("span range snapshot is too large")
	}
	var snapshot spanRangeSnapshot
	if err := rlp.DecodeBytes(blob, &snapshot); err != nil {
		return nil, err
	}
	if err := validateSpanRangeSnapshot(snapshot, chainID, rioBlock); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func validateSpanRangeSnapshot(snapshot spanRangeSnapshot, chainID string, rioBlock *big.Int) error {
	payload := snapshot.Payload
	if payload.Version != spanRangeSnapshotVersion || payload.ChainID != chainID || payload.RioBlock != rioBlock.String() {
		return fmt.Errorf("span range snapshot identity mismatch")
	}
	if len(payload.Ranges) == 0 || len(payload.Ranges) > maxSpanRangeSnapshotItems {
		return fmt.Errorf("invalid span range snapshot length")
	}
	checksum, err := spanRangeSnapshotChecksum(payload)
	if err != nil || !bytes.Equal(snapshot.Checksum, checksum) {
		return fmt.Errorf("invalid span range snapshot checksum")
	}
	return validatePersistedSpanRanges(payload)
}

func validatePersistedSpanRanges(payload spanRangeSnapshotPayload) error {
	for i, item := range payload.Ranges {
		if item.Start > item.End || i > 0 && item.ID != payload.Ranges[i-1].ID+1 {
			return fmt.Errorf("invalid span range snapshot entry")
		}
	}
	if payload.Ranges[len(payload.Ranges)-1].ID != payload.LatestID {
		return fmt.Errorf("span range snapshot latest id mismatch")
	}
	return nil
}

func spanRangeSnapshotChecksum(payload spanRangeSnapshotPayload) ([]byte, error) {
	blob, err := encodeSpanRangeRLP(payload)
	if err != nil {
		return nil, err
	}
	return crypto.Keccak256(blob), nil
}

func (s *SpanStore) restoreSpanRangeSnapshot(latestID, latestStart, latestEnd uint64) {
	s.spanRangesMu.Lock()
	defer s.spanRangesMu.Unlock()

	snapshot := s.pendingRangeSnapshot
	s.pendingRangeSnapshot = nil
	if !s.snapshotMatchesLatest(snapshot, latestID, latestStart, latestEnd) {
		return
	}
	if s.spanRanges == nil {
		s.spanRanges = make(map[uint64]spanRange, len(snapshot.Payload.Ranges))
	}
	for _, item := range snapshot.Payload.Ranges {
		if _, exists := s.spanRanges[item.ID]; !exists {
			s.spanRanges[item.ID] = spanRange{start: item.Start, end: item.End}
		}
	}
}

func (s *SpanStore) validatePendingRangeSnapshot(ctx context.Context, latestID uint64) error {
	s.spanRangesMu.Lock()
	snapshot := s.pendingRangeSnapshot
	s.spanRangesMu.Unlock()
	if snapshot == nil || snapshot.Payload.LatestID >= latestID {
		return nil
	}
	current, err := s.fetchSnapshotTipRange(ctx, snapshot.Payload.LatestID)
	if err != nil {
		return err
	}
	last := snapshot.Payload.Ranges[len(snapshot.Payload.Ranges)-1]
	if last.Start == current.start && last.End == current.end {
		return nil
	}
	s.spanRangesMu.Lock()
	if s.pendingRangeSnapshot == snapshot {
		s.pendingRangeSnapshot = nil
	}
	s.spanRangesMu.Unlock()
	return nil
}

func (s *SpanStore) fetchSnapshotTipRange(ctx context.Context, id uint64) (current spanRange, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("fetching span %d: %v", id, recovered)
		}
	}()
	span, err := s.rangeSpanAt(ctx, s.rangeGeneration(), id)
	if err != nil {
		return spanRange{}, err
	}
	return spanRange{start: span.StartBlock, end: span.EndBlock}, nil
}

func (s *SpanStore) snapshotMatchesLatest(snapshot *spanRangeSnapshot, latestID, latestStart, latestEnd uint64) bool {
	if snapshot == nil || snapshot.Payload.LatestID > latestID || !s.isSnapshotBoundary(snapshot.Payload.Ranges[0]) {
		return false
	}
	for _, item := range snapshot.Payload.Ranges[1:] {
		if s.isSnapshotBoundary(item) {
			return false
		}
	}
	last := snapshot.Payload.Ranges[len(snapshot.Payload.Ranges)-1]
	return snapshot.Payload.LatestID != latestID || (last.Start == latestStart && last.End == latestEnd)
}

func (s *SpanStore) persistSpanRangeSnapshot(latestID uint64) error {
	if s.rangeDB == nil || len(s.rangeDBKey) == 0 {
		return nil
	}
	s.rangePersistMu.Lock()
	defer s.rangePersistMu.Unlock()
	if !s.retryRangePersistence && s.hasAttemptedRangeLatest && latestID <= s.attemptedRangeLatest {
		return nil
	}
	s.retryRangePersistence = false
	s.attemptedRangeLatest = latestID
	s.hasAttemptedRangeLatest = true
	payload, err := s.snapshotPayload(latestID)
	if err != nil {
		return err
	}
	checksum, err := spanRangeSnapshotChecksum(payload)
	if err != nil {
		return err
	}
	blob, err := encodeSpanRangeRLP(spanRangeSnapshot{Payload: payload, Checksum: checksum})
	if err != nil {
		return err
	}
	if len(blob) > maxSpanRangeSnapshotSize {
		return fmt.Errorf("span range snapshot is too large")
	}
	if err := s.rangeDB.Put(s.rangeDBKey, blob); err != nil {
		s.retryRangePersistence = true
		s.rangePersistenceReady.Store(true)
		return err
	}
	s.persistedRangeLatest = latestID
	s.hasPersistedRanges = true
	s.rangePersistenceReady.Store(true)
	return nil
}

func (s *SpanStore) persistLatestSpanRange(ctx context.Context, latestID uint64) error {
	shouldPersist, gapBase, fillGap := s.latestRangePersistencePlan(latestID)
	if !shouldPersist {
		return nil
	}
	if fillGap {
		if err := s.fillSpanRangeGap(ctx, gapBase, latestID); err != nil {
			s.rangePersistMu.Lock()
			s.retryRangePersistence = true
			s.rangePersistenceReady.Store(true)
			s.rangePersistMu.Unlock()
			return err
		}
	}
	return s.persistSpanRangeSnapshot(latestID)
}

func (s *SpanStore) latestRangePersistencePlan(latestID uint64) (bool, uint64, bool) {
	s.rangePersistMu.Lock()
	defer s.rangePersistMu.Unlock()
	if s.hasPersistedRanges && latestID <= s.persistedRangeLatest {
		return false, 0, false
	}
	shouldPersist := s.retryRangePersistence || s.hasPersistedRanges && (!s.hasAttemptedRangeLatest || latestID > s.attemptedRangeLatest)
	if !shouldPersist {
		return false, 0, false
	}
	if s.hasPersistedRanges {
		return true, s.persistedRangeLatest, true
	}
	if s.retryRangePersistence && s.hasAttemptedRangeLatest {
		return true, s.attemptedRangeLatest, true
	}
	return true, 0, false
}

func (s *SpanStore) fillSpanRangeGap(ctx context.Context, gapBase, latestID uint64) error {
	for id := gapBase + 1; id < latestID; id++ {
		if _, err := s.spanRangeById(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *SpanStore) indexLatestSpanRange(latest *borTypes.Span) {
	if !s.rangePersistenceOn.Load() {
		return
	}
	s.recordSpanRange(s.rangeGeneration(), latest.Id, latest)
	s.enqueueRangePersistence(latest.Id)
}

func (s *SpanStore) startRangePersistence() {
	if !s.rangePersistenceOn.Load() {
		return
	}
	s.rangeWorkerMu.Lock()
	defer s.rangeWorkerMu.Unlock()
	if s.rangePersistCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(s.lifetime)
	wake := make(chan struct{}, 1)
	s.rangePersistTarget.Store(0)
	s.rangePersistWake = wake
	s.rangePersistCancel = cancel
	s.rangePersistWg.Add(1)
	go s.runRangePersistence(ctx, wake)
}

func (s *SpanStore) stopRangePersistence() {
	s.rangeWorkerMu.Lock()
	cancel := s.rangePersistCancel
	s.rangePersistCancel = nil
	s.rangePersistWake = nil
	s.rangeWorkerMu.Unlock()
	if cancel != nil {
		cancel()
		s.rangePersistWg.Wait()
	}
}

func (s *SpanStore) enqueueRangePersistence(latestID uint64) {
	if !s.rangePersistenceReady.Load() {
		return
	}
	s.rangeWorkerMu.Lock()
	defer s.rangeWorkerMu.Unlock()
	if s.rangePersistWake == nil {
		return
	}
	for target := s.rangePersistTarget.Load(); latestID > target; target = s.rangePersistTarget.Load() {
		if s.rangePersistTarget.CompareAndSwap(target, latestID) {
			break
		}
	}
	select {
	case s.rangePersistWake <- struct{}{}:
	default:
	}
}

func (s *SpanStore) runRangePersistence(ctx context.Context, wake <-chan struct{}) {
	defer s.rangePersistWg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			if err := s.persistLatestSpanRange(ctx, s.rangePersistTarget.Load()); err != nil {
				s.logRangePersistenceError(err)
			}
		}
	}
}

func (s *SpanStore) snapshotPayload(latestID uint64) (spanRangeSnapshotPayload, error) {
	s.spanRangesMu.Lock()
	defer s.spanRangesMu.Unlock()

	ranges := make([]persistedSpanRange, 0)
	for id := latestID; ; id-- {
		if len(ranges) == maxSpanRangeSnapshotItems {
			return spanRangeSnapshotPayload{}, fmt.Errorf("span range snapshot has too many entries")
		}
		r, ok := s.spanRanges[id]
		if !ok {
			return spanRangeSnapshotPayload{}, fmt.Errorf("span range %d is missing", id)
		}
		item := persistedSpanRange{ID: id, Start: r.start, End: r.end}
		ranges = append(ranges, item)
		if s.isSnapshotBoundary(item) {
			break
		}
		if id == 0 {
			return spanRangeSnapshotPayload{}, fmt.Errorf("span range snapshot does not reach pre-Rio history")
		}
	}
	for left, right := 0, len(ranges)-1; left < right; left, right = left+1, right-1 {
		ranges[left], ranges[right] = ranges[right], ranges[left]
	}
	return spanRangeSnapshotPayload{
		Version:  spanRangeSnapshotVersion,
		ChainID:  s.chainId,
		RioBlock: s.rioBlock.String(),
		LatestID: latestID,
		Ranges:   ranges,
	}, nil
}

func (s *SpanStore) isSnapshotBoundary(item persistedSpanRange) bool {
	return s.beforeRio(item.Start) || (s.rioBlock != nil && s.rioBlock.Sign() == 0 && item.ID == 0 && item.Start == 0)
}

func (s *SpanStore) deleteSpanRangeSnapshot() error {
	s.rangePersistMu.Lock()
	defer s.rangePersistMu.Unlock()
	if s.rangeDB != nil && len(s.rangeDBKey) != 0 {
		if err := s.rangeDB.Delete(s.rangeDBKey); err != nil {
			return err
		}
	}
	s.persistedRangeLatest = 0
	s.hasPersistedRanges = false
	s.attemptedRangeLatest = 0
	s.hasAttemptedRangeLatest = false
	s.retryRangePersistence = false
	s.rangePersistenceReady.Store(false)
	return nil
}
