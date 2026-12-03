package fetcher

import (
	"errors"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

func (f *BlockFetcher) importHeaders(peer string, header *types.Header) {
	hash := header.Hash()
	log.Debug("Importing propagated header", "peer", peer, "number", header.Number, "hash", hash)
	go func() {
		defer f.finishAuthorizationImport(hash)
		for retries := uint8(0); f.importHeader(peer, header, retries); retries++ {
			if !f.waitAuthorizationRetry() {
				return
			}
		}
	}()
}

func (f *BlockFetcher) importHeader(peer string, header *types.Header, retries uint8) bool {
	hash := header.Hash()
	if f.getHeader(header.ParentHash) == nil {
		log.Debug("Unknown parent of propagated header", "peer", peer, "number", header.Number, "hash", hash, "parent", header.ParentHash)
		return false
	}
	switch f.verifyPropagatedHeader(peer, header) {
	case propagatedRejected:
		return false
	case propagatedPending:
		return f.retryPendingAuthorization(peer, header.Number.Uint64(), hash, retries)
	}
	if _, err := f.insertHeaders([]*types.Header{header}); err != nil {
		log.Debug("Propagated header import failed", "peer", peer, "number", header.Number, "hash", hash, "err", err)
		return false
	}
	if f.importedHook != nil {
		f.importedHook(header, nil)
	}
	return false
}

func (f *BlockFetcher) verifyPropagatedHeader(peer string, header *types.Header) propagatedVerification {
	err := f.verifyHeader(header)
	if err == nil || errors.Is(err, consensus.ErrFutureBlock) {
		return propagatedReady
	}
	if errors.Is(err, consensus.ErrAuthorizationPending) {
		return propagatedPending
	}
	log.Debug("Propagated header verification failed", "peer", peer, "number", header.Number, "hash", header.Hash(), "err", err)
	f.observeInvalidHeader(peer, err)
	f.dropPeer(peer)
	return propagatedRejected
}

func (f *BlockFetcher) importBlockAttempts(op *blockOrHeaderInject) {
	for {
		if f.runBlockImport(op) {
			f.retryWitnessImport(op)
			return
		}
		if !f.retryPendingBlock(op) {
			f.finishAuthorizationImport(op.hash())
			return
		}
	}
}

func (f *BlockFetcher) retryWitnessImport(op *blockOrHeaderInject) {
	select {
	case f.witnessRetry <- op:
	case <-f.quit:
	}
}

func (f *BlockFetcher) retryPendingBlock(op *blockOrHeaderInject) bool {
	if !op.authorizationPending || op.authorizationRetries >= maxAuthorizationRetries {
		return false
	}
	op.authorizationRetries++
	return f.waitAuthorizationRetry()
}

func (f *BlockFetcher) verifyPropagatedBlock(peer string, block *types.Block, witness *stateless.Witness) propagatedVerification {
	err := f.verifyHeader(block.Header())
	if err == nil {
		blockBroadcastOutTimer.UpdateSince(block.ReceivedAt)
		go f.broadcastBlock(block, witness, true)
		return propagatedReady
	}
	if errors.Is(err, consensus.ErrFutureBlock) {
		return propagatedReady
	}
	if errors.Is(err, consensus.ErrAuthorizationPending) {
		return propagatedPending
	}
	log.Debug("Propagated block verification failed", "peer", peer, "number", block.Number(), "hash", block.Hash(), "err", err)
	f.observeInvalidHeader(peer, err)
	f.dropPeer(peer)
	return propagatedRejected
}

func (f *BlockFetcher) retryPendingAuthorization(peer string, number uint64, hash common.Hash, retries uint8) bool {
	if retries == 0 && !f.deferPendingAuthorization(peer) {
		log.Debug("Propagated authorization pending limit exceeded", "peer", peer, "number", number, "hash", hash, "err", consensus.ErrAuthorizationPending)
		f.dropPeer(peer)
		return false
	}
	retry := retries < maxAuthorizationRetries
	log.Debug("Propagated authorization pending", "peer", peer, "number", number, "hash", hash, "err", consensus.ErrAuthorizationPending, "retry", retry)
	return retry
}

func (f *BlockFetcher) waitAuthorizationRetry() bool {
	timer := time.NewTimer(authorizationRetryInterval)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-f.quit:
		return false
	}
}

func (f *BlockFetcher) finishAuthorizationImport(hash common.Hash) {
	select {
	case f.done <- hash:
	case <-f.quit:
	}
}

func (f *BlockFetcher) deferPendingAuthorization(peer string) bool {
	f.authorizationMu.Lock()
	defer f.authorizationMu.Unlock()
	if f.pendingAuthorization == nil {
		f.pendingAuthorization = make(map[string]pendingAuthorizationState)
	}
	now := time.Now()
	f.prunePendingAuthorizations(now, peer)
	state := f.pendingAuthorization[peer]
	state.count++
	state.last = now
	if state.count < maxPendingAuthorizations {
		f.pendingAuthorization[peer] = state
		return true
	}
	delete(f.pendingAuthorization, peer)
	return false
}

func (f *BlockFetcher) prunePendingAuthorizations(now time.Time, incomingPeer string) {
	var oldestPeer string
	var oldest time.Time
	for peer, state := range f.pendingAuthorization {
		if pendingAuthorizationExpired(state.last, now) {
			delete(f.pendingAuthorization, peer)
			continue
		}
		if oldestPeer == "" || state.last.Before(oldest) {
			oldestPeer, oldest = peer, state.last
		}
	}
	_, exists := f.pendingAuthorization[incomingPeer]
	if !exists && len(f.pendingAuthorization) >= maxPendingAuthorizationPeers {
		delete(f.pendingAuthorization, oldestPeer)
	}
}

func pendingAuthorizationExpired(last, now time.Time) bool {
	return now.Sub(last) >= pendingAuthorizationWindow
}
