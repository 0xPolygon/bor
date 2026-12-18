package whitelist

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

func (s *Service) IsValidChain(currentHeader *types.Header, chain []*types.Header) (bool, error) {
	for {
		// Every check must see the same finality: if it moves meanwhile, the
		// whole validation reruns against the new entries.
		generation := s.finalityGeneration.Load()
		if valid, current, err := s.isValidChainAt(generation, currentHeader, chain); current {
			return valid, err
		}
	}
}

// isValidChainAt runs the checkpoint, milestone and fork correctness checks.
// current is false when the finality changed after generation was read.
func (s *Service) isValidChainAt(generation uint64, currentHeader *types.Header, chain []*types.Header) (valid, current bool, err error) {
	valid, err = s.checkpointService.IsValidChain(currentHeader, chain)
	if valid {
		valid, err = s.milestoneService.IsValidChain(currentHeader, chain)
	}

	if !valid || s.disableBlindForkValidation {
		return valid, s.finalityGeneration.Load() == generation, err
	}

	valid, current = s.checkForkCorrectness(chain, generation)

	return valid, current, nil
}

// checkForkCorrectness checks if the chain being imported belongs to the correct fork
// by iterating backwards until the last whitelisted milestone or checkpoint. This helps
// in cases where the chain being imported doesn't overlap with any whitelisted entry and
// we have to blindly accept it. current is false when the finality changed after
// generation was read; the result is then discarded.
func (s *Service) checkForkCorrectness(chain []*types.Header, generation uint64) (valid, current bool) {
	if len(chain) == 0 {
		return true, true
	}

	exists, number, hash := s.latestWhitelisted()
	if !exists {
		return true, s.finalityGeneration.Load() == generation
	}

	return s.checkForkAgainst(chain, generation, number, hash)
}

// latestWhitelisted returns the most recent of the whitelisted milestone and checkpoint.
func (s *Service) latestWhitelisted() (bool, uint64, common.Hash) {
	milestoneExists, number, hash := s.milestoneService.Get()
	checkpointExists, checkpointNumber, checkpointHash := s.checkpointService.Get()
	if !milestoneExists {
		number, hash = 0, common.Hash{}
	}
	if checkpointExists && checkpointNumber > number {
		number, hash = checkpointNumber, checkpointHash
	}
	return milestoneExists || checkpointExists, number, hash
}

// checkForkAgainst validates chain against the whitelisted entry read at generation.
// current is false when the finality changed since, and the result is discarded.
func (s *Service) checkForkAgainst(chain []*types.Header, generation, number uint64, hash common.Hash) (valid, current bool) {
	headerNumber := chain[0].Number.Uint64()

	s.forkValidationCacheMu.Lock()
	defer s.forkValidationCacheMu.Unlock()

	if s.finalityGeneration.Load() != generation {
		return // stale, the result is discarded
	}

	lastKnownValidBlock := max(number, s.lastValidForkBlock.Load())

	// Blind accept the chain if we've to iterate more than `maxForkCorrectnessLimit` blocks
	if headerNumber > lastKnownValidBlock && headerNumber-lastKnownValidBlock > s.maxForkCorrectnessLimit {
		log.Debug("Skipping fork correctness check as block is too far ahead", "block", headerNumber, "last whitelisted", number)
		return true, true
	}

	// Only perform checks if first block being imported is ahead of last whitelisted entry. We can
	// skip checking for fork correctness otherwise as chain would be already validated before.
	if headerNumber <= number {
		return true, true
	}

	return s.walkToWhitelistedLocked(chain, number, hash), true
}

// walkToWhitelistedLocked walks back from the parent of chain[0] until it hits a
// cached validated block or the whitelisted entry, and caches the walked blocks
// on success. Caller must hold forkValidationCacheMu.
func (s *Service) walkToWhitelistedLocked(chain []*types.Header, number uint64, hash common.Hash) bool {
	firstBlock := chain[0]
	headerNumber := firstBlock.Number.Uint64()

	// Track all blocks iterated for caching, starting with the incoming chain.
	blocksChecked := s.chainHashes(chain)

	parentNumber, parentHash := headerNumber-1, firstBlock.ParentHash
	for steps := uint64(0); ; steps++ {
		// lastValidForkBlock outlives a cache clear, so the distance check alone
		// doesn't bound this walk, and it runs under the publication lock.
		if steps >= s.maxForkCorrectnessLimit {
			log.Debug("Skipping fork correctness check as the walk is too long", "block", headerNumber, "last whitelisted", number)
			return true
		}
		// A cached parent means this fork is already validated.
		if s.forkValidationCache[parentHash] {
			return s.acceptForkLocked(chain, blocksChecked)
		}
		header := rawdb.ReadHeader(s.db, parentHash, parentNumber)
		if header == nil {
			// This shouldn't happen as the db should have all blocks before the first block
			// Log the issue and accept blindly (falling back to previous behaviour instead of rejecting)
			log.Warn("Missing parent block while checking fork correctness", "number", parentNumber, "hash", parentHash, "import block", headerNumber, "import hash", firstBlock.Hash())
			return true
		}
		if header.Number.Uint64() == number {
			return s.matchWhitelistedLocked(header, hash, chain, blocksChecked)
		}
		blocksChecked = append(blocksChecked, header.Hash())
		parentHash, parentNumber = header.ParentHash, parentNumber-1
	}
}

// matchWhitelistedLocked accepts the walked fork if header is the whitelisted
// entry. Caller must hold forkValidationCacheMu.
func (s *Service) matchWhitelistedLocked(header *types.Header, hash common.Hash, chain []*types.Header, blocksChecked []common.Hash) bool {
	if header.Hash() != hash {
		log.Info("Rejecting invalid fork after validating against last whitelisted entry", "number", header.Number, "expected", hash, "got", header.Hash())
		return false
	}
	return s.acceptForkLocked(chain, blocksChecked)
}

// acceptForkLocked caches the walked blocks so the next import stops at them.
// Caller must hold forkValidationCacheMu.
func (s *Service) acceptForkLocked(chain []*types.Header, blocksChecked []common.Hash) bool {
	s.updateForkValidationCache(blocksChecked)
	s.lastValidForkBlock.Store(chain[len(chain)-1].Number.Uint64())
	return true
}

// chainHashes returns the hashes of chain, bounding the initial allocation.
func (s *Service) chainHashes(chain []*types.Header) []common.Hash {
	hashes := make([]common.Hash, 0, forkValidationInitialCapacity(s.maxForkCorrectnessLimit))
	for _, header := range chain {
		hashes = append(hashes, header.Hash())
	}
	return hashes
}

// updateForkValidationCache inserts all block hashes which have been
// validated to the cache. Caller must hold the lock over the cache.
func (s *Service) updateForkValidationCache(blocks []common.Hash) {
	for _, hash := range blocks {
		s.forkValidationCache[hash] = true
	}
}

// invalidateForkValidationLocked clears the cache and bumps the generation; hold forkValidationCacheMu.
func (s *Service) invalidateForkValidationLocked() {
	clear(s.forkValidationCache)
	s.finalityGeneration.Add(1)
}
