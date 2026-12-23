package whitelist

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
)

var (
	ErrMismatch = errors.New("mismatch error")
	ErrNoRemote = errors.New("remote peer doesn't have a target block number")

	ErrCheckpointMismatch = errors.New("checkpoint mismatch")
	ErrLongFutureChain    = errors.New("received future chain of unacceptable length")
	ErrNoRemoteCheckpoint = errors.New("remote peer doesn't have a checkpoint")
)

var (
	// DefaultMaxForkCorrectnessLimit defines the default max number of blocks to iterate
	// backwards in db for checking fork correctness instead of blindly accepting the chain.
	DefaultMaxForkCorrectnessLimit = uint64(256)
)

func forkValidationInitialCapacity(limit uint64) uint64 {
	return min(limit, 2*DefaultMaxForkCorrectnessLimit)
}

type Service struct {
	db ethdb.Database
	checkpointService
	milestoneService

	disableBlindForkValidation bool   // Flag to disable additional fork validation and accept blind forks without tracing back to last whitelisted entry
	maxForkCorrectnessLimit    uint64 // Maximum number of blocks to iterate backwards for fork correctness check

	// forkValidationCacheMu guards the cache, lastValidForkBlock and finalityGeneration
	// writes; the generation moves with every finality change, exposing stale validations.
	lastValidForkBlock    atomic.Uint64
	forkValidationCache   map[common.Hash]bool
	forkValidationCacheMu sync.RWMutex
	finalityGeneration    atomic.Uint64
}

func NewService(db ethdb.Database, disableBlindForkValidation bool, maxBlindForkValidationLimit uint64) *Service {
	if maxBlindForkValidationLimit == 0 {
		maxBlindForkValidationLimit = DefaultMaxForkCorrectnessLimit
		log.Info("Invalid max blind fork validation limit, falling back to default", "limit", DefaultMaxForkCorrectnessLimit)
	}

	// Avoid allocating large map if the limit set by user is too high (allow 2x of the default limit)
	var forkValidationCacheSize = maxBlindForkValidationLimit
	if forkValidationCacheSize > 2*DefaultMaxForkCorrectnessLimit {
		forkValidationCacheSize = 2 * DefaultMaxForkCorrectnessLimit
	}

	if disableBlindForkValidation {
		forkValidationCacheSize = 0
		log.Info("Disabling blind fork validation")
	}

	// Fetch last whitelisted checkpoint entry from db. Ignore in case of error or if
	// the whitelisted entry has empty hash.
	var checkpointDoExist = true
	checkpointNumber, checkpointHash, err := rawdb.ReadFinality[*rawdb.Checkpoint](db)
	if err != nil || checkpointHash == (common.Hash{}) {
		checkpointDoExist = false
	}

	// Fetch last whitelisted milestone entry from db. Ignore in case of error or if
	// the whitelisted entry has empty hash.
	var milestoneDoExist = true
	milestoneNumber, milestoneHash, err := rawdb.ReadFinality[*rawdb.Milestone](db)
	if err != nil || milestoneHash == (common.Hash{}) {
		milestoneDoExist = false
	}

	locked, lockedMilestoneNumber, lockedMilestoneHash, lockedMilestoneIDs, err := rawdb.ReadLockField(db)
	if err != nil || !locked {
		locked = false
		lockedMilestoneIDs = make(map[string]struct{})
	}

	// Discard the locked state if the stored milestone number is out of the safe range (corrupted data).
	if locked && lockedMilestoneNumber > math.MaxInt64 {
		log.Warn("Discarding invalid locked milestone loaded from DB", "lockedMilestoneNumber", lockedMilestoneNumber)
		locked = false
		lockedMilestoneNumber = 0
		lockedMilestoneHash = common.Hash{}
		lockedMilestoneIDs = make(map[string]struct{})

		if err := rawdb.WriteLockField(db, locked, lockedMilestoneNumber, lockedMilestoneHash, lockedMilestoneIDs); err != nil {
			log.Error("Error clearing invalid lock data from db", "err", err)
		}
	}

	order, list, err := rawdb.ReadFutureMilestoneList(db)
	if err != nil {
		order = make([]uint64, 0)
		list = make(map[uint64]common.Hash)
	}
	// Queues persisted by older versions may be out of order.
	if !slices.IsSorted(order) {
		slices.Sort(order)

		if err := rawdb.WriteFutureMilestoneList(db, order, list); err != nil {
			log.Error("Error in writing future milestone data to db", "err", err)
		}
	}

	return &Service{
		db: db,
		checkpointService: &checkpoint{
			finality[*rawdb.Checkpoint]{
				doExist:  checkpointDoExist,
				Number:   checkpointNumber,
				Hash:     checkpointHash,
				interval: 256,
				db:       db,
				name:     "checkpoint",
			},
		},
		milestoneService: &milestone{
			finality: finality[*rawdb.Milestone]{
				doExist:  milestoneDoExist,
				Number:   milestoneNumber,
				Hash:     milestoneHash,
				interval: 256,
				db:       db,
				name:     "milestone",
			},

			Locked:                locked,
			LockedMilestoneNumber: lockedMilestoneNumber,
			LockedMilestoneHash:   lockedMilestoneHash,
			LockedMilestoneIDs:    lockedMilestoneIDs,
			FutureMilestoneList:   list,
			FutureMilestoneOrder:  order,
			MaxCapacity:           10,
			blockchain:            nil, // Will be set after blockchain creation
		},
		disableBlindForkValidation: disableBlindForkValidation,
		maxForkCorrectnessLimit:    maxBlindForkValidationLimit,
		forkValidationCache:        make(map[common.Hash]bool, forkValidationCacheSize),
	}
}

// SetBlockchain sets the blockchain reference for the milestone service
func (s *Service) SetBlockchain(blockchain ChainReader) {
	// canonical resolves a block number to the locally canonical hash so that
	// isValidChain can tell a late re-import of blocks we already have from a
	// reorg attempt below the whitelisted entry. Both the milestone and the
	// checkpoint service share it.
	canonical := func(number uint64) common.Hash {
		if blockchain == nil {
			return common.Hash{}
		}
		if h := blockchain.GetHeaderByNumber(number); h != nil {
			return h.Hash()
		}
		return common.Hash{}
	}
	if milestone, ok := s.milestoneService.(*milestone); ok {
		milestone.finality.Lock()
		milestone.blockchain = blockchain
		milestone.finality.canonical = canonical
		milestone.finality.Unlock()
	}
	if checkpoint, ok := s.checkpointService.(*checkpoint); ok {
		checkpoint.finality.Lock()
		checkpoint.finality.canonical = canonical
		checkpoint.finality.Unlock()
	}
}

// IsValidPeer checks if the chain we're about to receive from a peer is valid or not
// in terms of reorgs. We won't reorg beyond the last bor checkpoint submitted to mainchain and last milestone voted in the heimdall
func (s *Service) IsValidPeer(fetchHeadersByNumber func(number uint64, amount int, skip int, reverse bool) ([]*types.Header, []common.Hash, error)) (bool, error) {
	checkpointBool, err := s.checkpointService.IsValidPeer(fetchHeadersByNumber)
	if !checkpointBool {
		return checkpointBool, err
	}

	milestoneBool, err := s.milestoneService.IsValidPeer(fetchHeadersByNumber)
	if !milestoneBool {
		return milestoneBool, err
	}

	return true, nil
}

func (s *Service) PurgeWhitelistedCheckpoint() {
	s.forkValidationCacheMu.Lock()
	defer s.forkValidationCacheMu.Unlock()
	s.checkpointService.Purge()
	s.invalidateForkValidationLocked()
}

func (s *Service) PurgeWhitelistedMilestone() {
	s.forkValidationCacheMu.Lock()
	defer s.forkValidationCacheMu.Unlock()
	s.milestoneService.Purge()
	s.invalidateForkValidationLocked()
}

// PurgeMilestonesAfter drops milestone state above block, clears the fork
// validation cache, and caps lastValidForkBlock at block. checkForkCorrectness
// uses max(milestoneNumber, lastValidForkBlock) as its canonical bound, so a
// stale lastValidForkBlock would blind-accept peer chains past the rewind anchor.
func (s *Service) PurgeMilestonesAfter(block uint64) {
	s.forkValidationCacheMu.Lock()
	defer s.forkValidationCacheMu.Unlock()
	s.milestoneService.PurgeAfter(block)
	s.invalidateForkValidationLocked()
	s.lastValidForkBlock.Store(min(s.lastValidForkBlock.Load(), block))
}

func (s *Service) GetWhitelistedCheckpoint() (bool, uint64, common.Hash) {
	return s.checkpointService.Get()
}

func (s *Service) GetWhitelistedMilestone() (bool, uint64, common.Hash) {
	return s.milestoneService.Get()
}

// ProcessMilestone publishes the milestone and invalidates the cache in one step, so
// no validation can pair the new milestone with entries proven against the old one.
func (s *Service) ProcessMilestone(endBlockNum uint64, endBlockHash common.Hash) {
	s.forkValidationCacheMu.Lock()
	defer s.forkValidationCacheMu.Unlock()
	s.processFinalityLocked(s.milestoneService, endBlockNum, endBlockHash)
}

func (s *Service) ProcessCheckpoint(endBlockNum uint64, endBlockHash common.Hash) {
	s.forkValidationCacheMu.Lock()
	defer s.forkValidationCacheMu.Unlock()
	s.processFinalityLocked(s.checkpointService, endBlockNum, endBlockHash)
}

// processFinalityLocked publishes an entry and invalidates the cache only if the
// active entry changed: every Heimdall poll re-processes the latest one. A purged
// entry is inactive, so re-processing it invalidates too. Hold forkValidationCacheMu.
func (s *Service) processFinalityLocked(f finalityService, number uint64, hash common.Hash) {
	exists, oldNumber, oldHash := f.active()
	f.Process(number, hash)
	if !exists || oldNumber != number || oldHash != hash {
		s.invalidateForkValidationLocked()
	}
}

func (s *Service) GetMilestoneIDsList() []string {
	return s.milestoneService.GetMilestoneIDsList()
}

func splitChain(current uint64, chain []*types.Header) ([]*types.Header, []*types.Header) {
	var (
		pastChain   []*types.Header
		futureChain []*types.Header
		first       = chain[0].Number.Uint64()
		last        = chain[len(chain)-1].Number.Uint64()
	)

	if current >= first {
		if len(chain) == 1 || current >= last {
			pastChain = chain
		} else {
			pastChain = chain[:current-first+1]
		}
	}

	if current < last {
		if len(chain) == 1 || current < first {
			futureChain = chain
		} else {
			futureChain = chain[current-first+1:]
		}
	}

	return pastChain, futureChain
}

// reportStaleCanonicalReimport records that a segment lying entirely below the
// whitelisted entry was accepted because every block in it is already canonical
// locally. It replaces the whitelist mismatch, and the downloader peer strike
// that followed, which this situation used to produce; it is rare (a handful of
// times a day on a busy node), so it is logged at Info to make the new path
// observable after rollout.
func reportStaleCanonicalReimport(name string, chain []*types.Header, number, current uint64) {
	switch name {
	case "checkpoint":
		CheckpointStaleCanonicalMeter.Mark(1)
	case "milestone":
		MilestoneStaleCanonicalMeter.Mark(1)
	}
	log.Info("Whitelist: accepted re-import of canonical blocks below the whitelisted entry",
		"service", name, "from", chain[0].Number, "to", chain[len(chain)-1].Number, "whitelisted", number, "head", current)
}

// isCanonicalSegment reports whether every header in chain is the locally
// canonical block at its number according to the oracle. A nil oracle means
// the chain cannot be checked and the segment is not considered canonical.
func isCanonicalSegment(chain []*types.Header, canonical func(number uint64) common.Hash) bool {
	if canonical == nil {
		return false
	}
	for _, h := range chain {
		if canonical(h.Number.Uint64()) != h.Hash() {
			return false
		}
	}
	return true
}

//nolint:unparam
func isValidChain(currentHeader *types.Header, chain []*types.Header, doExist bool, number uint64, hash common.Hash, canonical func(number uint64) common.Hash, name string) (bool, error) {
	// Check if we have milestone to validate incoming chain in memory
	if !doExist {
		// We don't have any entry, no additional validation will be possible
		return true, nil
	}

	current := currentHeader.Number.Uint64()

	// Check if imported chain is less than whitelisted number
	if chain[len(chain)-1].Number.Uint64() < number {
		if current < number {
			return true, nil
		}
		// The local tip is already past the whitelisted entry, so a segment that
		// lies entirely below it can only be (a) a reorg attempt below finality,
		// which must be rejected, or (b) a late re-import of blocks that are
		// already canonical locally (e.g. a downloader cycle whose bodies
		// arrived after the block fetcher imported the same blocks and after
		// the milestone moved past them). Case (b) is harmless and must not be
		// reported as a whitelist mismatch: InsertChain will treat the blocks
		// as known. Only accept it when every header is provably canonical.
		if isCanonicalSegment(chain, canonical) {
			reportStaleCanonicalReimport(name, chain, number, current)
			return true, nil
		}
		return false, nil
	}

	// Split the chain into past and future chain
	pastChain, _ := splitChain(current, chain)

	// Iterate over the chain and validate against the last milestone
	// It will handle all cases when the incoming chain has at least one milestone
	for i := len(pastChain) - 1; i >= 0; i-- {
		if pastChain[i].Number.Uint64() == number {
			res := pastChain[i].Hash() == hash

			return res, nil
		}
	}

	return true, nil
}

// FIXME: remoteHeader is not used
func isValidPeer(fetchHeadersByNumber func(number uint64, amount int, skip int, reverse bool) ([]*types.Header, []common.Hash, error), doExist bool, number uint64, hash common.Hash) (bool, error) {
	// Check for availability of the last milestone block.
	// This can be also be empty if our heimdall is not responding
	// or we're running without it.
	if !doExist {
		// worst case, we don't have the milestone in memory
		return true, nil
	}

	// todo: we can extract this as an interface and mock as well or just test IsValidChain in isolation from downloader passing fake fetchHeadersByNumber functions
	headers, hashes, err := fetchHeadersByNumber(number, 1, 0, false)
	if err != nil {
		return false, fmt.Errorf("%w: last whitelisted block number %d, err %v", ErrNoRemote, number, err)
	}

	if len(headers) == 0 {
		return false, fmt.Errorf("%w: last whitlisted block number %d", ErrNoRemote, number)
	}

	reqBlockNum := headers[0].Number.Uint64()
	reqBlockHash := hashes[0]

	// Check against the whitelisted blocks
	if reqBlockNum == number && reqBlockHash == hash {
		return true, nil
	}

	return false, ErrMismatch
}
