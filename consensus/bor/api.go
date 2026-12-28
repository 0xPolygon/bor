package bor

import (
	"encoding/hex"
	"math"
	"math/big"
	"sort"
	"strconv"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/bor/valset"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"

	lru "github.com/hashicorp/golang-lru"
	"github.com/xsleonard/go-merkle"
	"golang.org/x/crypto/sha3"
	"golang.org/x/sync/singleflight"
)

var (
	// MaxCheckpointLength is the maximum number of blocks that can be requested for constructing a checkpoint root hash
	MaxCheckpointLength = uint64(math.Pow(2, 15))
)

// rootHashCacheEntry is an entry in the root hash cache
type rootHashCacheEntry struct {
	endHash common.Hash
	root    string
}

// API is a user facing RPC API to allow controlling the signer and voting
// mechanisms of the proof-of-authority scheme.
type API struct {
	chain         consensus.ChainHeaderReader
	bor           *Bor
	rootHashCache *lru.ARCCache

	// collapses concurrent cache misses for the same range onto one computation
	rootHashGroup singleflight.Group
}

// GetSnapshot retrieves the state snapshot at a given block.
func (api *API) GetSnapshot(number *rpc.BlockNumber) (*Snapshot, error) {
	// Retrieve the requested block number (or current if none requested)
	var header *types.Header
	if number == nil || *number == rpc.LatestBlockNumber {
		header = api.chain.CurrentHeader()
	} else {
		header = api.chain.GetHeaderByNumber(uint64(number.Int64()))
	}
	// Ensure we have an actually valid block and return its snapshot
	if header == nil {
		return nil, errUnknownBlock
	}

	return api.bor.snapshot(api.chain, header, nil, false)
}

type BlockSigners struct {
	Signers []difficultiesKV
	Diff    int
	Author  common.Address
}

type difficultiesKV struct {
	Signer     common.Address
	Difficulty uint64
}

func rankMapDifficulties(values map[common.Address]uint64) []difficultiesKV {
	ss := make([]difficultiesKV, 0, len(values))
	for k, v := range values {
		ss = append(ss, difficultiesKV{k, v})
	}

	sort.Slice(ss, func(i, j int) bool {
		return ss[i].Difficulty > ss[j].Difficulty
	})

	return ss
}

// GetSnapshotProposerSequence retrieves the in-turn signers of all sprints in a span
func (api *API) GetSnapshotProposerSequence(blockNrOrHash *rpc.BlockNumberOrHash) (BlockSigners, error) {
	var header *types.Header
	//nolint:nestif
	if blockNrOrHash == nil {
		header = api.chain.CurrentHeader()
	} else {
		if blockNr, ok := blockNrOrHash.Number(); ok {
			if blockNr == rpc.LatestBlockNumber {
				header = api.chain.CurrentHeader()
			} else {
				header = api.chain.GetHeaderByNumber(uint64(blockNr))
			}
		} else {
			if blockHash, ok := blockNrOrHash.Hash(); ok {
				header = api.chain.GetHeaderByHash(blockHash)
			}
		}
	}

	if header == nil {
		return BlockSigners{}, errUnknownBlock
	}

	snapNumber := rpc.BlockNumber(header.Number.Int64())
	snap, err := api.GetSnapshot(&snapNumber)

	var difficulties = make(map[common.Address]uint64)

	if err != nil {
		return BlockSigners{}, err
	}

	proposer := snap.ValidatorSet.GetProposer().Address
	proposerIndex, _ := snap.ValidatorSet.GetByAddress(proposer)

	signers := snap.signers()
	for i := 0; i < len(signers); i++ {
		tempIndex := i
		if tempIndex < proposerIndex {
			tempIndex = tempIndex + len(signers)
		}

		difficulties[signers[i]] = uint64(len(signers) - (tempIndex - proposerIndex))
	}

	rankedDifficulties := rankMapDifficulties(difficulties)

	author, err := api.GetAuthor(blockNrOrHash)
	if err != nil {
		return BlockSigners{}, err
	}

	diff := int(difficulties[*author])
	blockSigners := &BlockSigners{
		Signers: rankedDifficulties,
		Diff:    diff,
		Author:  *author,
	}

	return *blockSigners, nil
}

// GetSnapshotProposer retrieves the in-turn signer at a given block.
func (api *API) GetSnapshotProposer(blockNrOrHash *rpc.BlockNumberOrHash) (common.Address, error) {
	var header *types.Header
	//nolint:nestif
	if blockNrOrHash == nil {
		header = api.chain.CurrentHeader()
	} else {
		if blockNr, ok := blockNrOrHash.Number(); ok {
			if blockNr == rpc.LatestBlockNumber {
				header = api.chain.CurrentHeader()
			} else {
				header = api.chain.GetHeaderByNumber(uint64(blockNr))
			}
		} else {
			if blockHash, ok := blockNrOrHash.Hash(); ok {
				header = api.chain.GetHeaderByHash(blockHash)
			}
		}
	}

	if header == nil {
		return common.Address{}, errUnknownBlock
	}

	snapNumber := rpc.BlockNumber(header.Number.Int64())
	snap, err := api.GetSnapshot(&snapNumber)

	if err != nil {
		return common.Address{}, err
	}

	return snap.ValidatorSet.GetProposer().Address, nil
}

// GetAuthor retrieves the author a block.
func (api *API) GetAuthor(blockNrOrHash *rpc.BlockNumberOrHash) (*common.Address, error) {
	// Retrieve the requested block number (or current if none requested)
	var header *types.Header

	//nolint:nestif
	if blockNrOrHash == nil {
		header = api.chain.CurrentHeader()
	} else {
		if blockNr, ok := blockNrOrHash.Number(); ok {
			header = api.chain.GetHeaderByNumber(uint64(blockNr))
			if blockNr == rpc.LatestBlockNumber {
				header = api.chain.CurrentHeader()
			}
		} else {
			if blockHash, ok := blockNrOrHash.Hash(); ok {
				header = api.chain.GetHeaderByHash(blockHash)
			}
		}
	}

	// Ensure we have an actually valid block and return its snapshot
	if header == nil {
		return nil, errUnknownBlock
	}

	author, err := api.bor.Author(header)

	return &author, err
}

// GetSnapshotAtHash retrieves the state snapshot at a given block.
func (api *API) GetSnapshotAtHash(hash common.Hash) (*Snapshot, error) {
	header := api.chain.GetHeaderByHash(hash)
	if header == nil {
		return nil, errUnknownBlock
	}

	return api.bor.snapshot(api.chain, header, nil, false)
}

// GetSigners retrieves the list of authorized signers at the specified block.
func (api *API) GetSigners(number *rpc.BlockNumber) ([]common.Address, error) {
	// Retrieve the requested block number (or current if none requested)
	var header *types.Header
	if number == nil || *number == rpc.LatestBlockNumber {
		header = api.chain.CurrentHeader()
	} else {
		header = api.chain.GetHeaderByNumber(uint64(number.Int64()))
	}
	// Ensure we have an actually valid block and return the signers from its snapshot
	if header == nil {
		return nil, errUnknownBlock
	}

	snap, err := api.bor.snapshot(api.chain, header, nil, false)

	if err != nil {
		return nil, err
	}

	return snap.signers(), nil
}

// GetSignersAtHash retrieves the list of authorized signers at the specified block.
func (api *API) GetSignersAtHash(hash common.Hash) ([]common.Address, error) {
	header := api.chain.GetHeaderByHash(hash)
	if header == nil {
		return nil, errUnknownBlock
	}

	snap, err := api.bor.snapshot(api.chain, header, nil, false)

	if err != nil {
		return nil, err
	}

	return snap.signers(), nil
}

// GetCurrentProposer gets the current proposer
func (api *API) GetCurrentProposer() (common.Address, error) {
	snap, err := api.GetSnapshot(nil)
	if err != nil {
		return common.Address{}, err
	}

	return snap.ValidatorSet.GetProposer().Address, nil
}

// GetCurrentValidators gets the current validators
func (api *API) GetCurrentValidators() ([]*valset.Validator, error) {
	snap, err := api.GetSnapshot(nil)
	if err != nil {
		return make([]*valset.Validator, 0), err
	}

	return snap.ValidatorSet.Validators, nil
}

// GetRootHash returns the merkle root of the start-to-end blocks' headers.
// rootHashCache is normally initialized eagerly inside Bor.APIs (sync.Once);
// the lazy init below is kept as fallback for direct-API paths (e.g., tests) that don't go through Bor.APIs.
func (api *API) GetRootHash(start uint64, end uint64) (string, error) {
	root, _, err := api.rootHashAt(start, end)
	return root, err
}

// RootHashAt is GetRootHash that also returns the hash of the end block the
// root was computed over. It is a function rather than an API method so that
// it isn't served over RPC.
func RootHashAt(api *API, start uint64, end uint64) (string, common.Hash, error) {
	return api.rootHashAt(start, end)
}

func (api *API) rootHashAt(start uint64, end uint64) (string, common.Hash, error) {
	if err := api.initializeRootHashCache(); err != nil {
		return "", common.Hash{}, err
	}

	// Snapshot the current canonical tip number for request bounds.
	head := api.chain.CurrentHeader()
	if head == nil {
		return "", common.Hash{}, errUnknownBlock
	}
	headNumber := head.Number.Uint64()

	if start > end || end > headNumber {
		return "", common.Hash{}, &valset.InvalidStartEndBlockError{
			Start:         start,
			End:           end,
			CurrentHeader: headNumber,
		}
	}

	// Compute at end-block hash.
	endHeader := api.chain.GetHeaderByNumber(end)
	if endHeader == nil {
		return "", common.Hash{}, errUnknownBlock
	}
	endHash := endHeader.Hash()

	key := getRootHashKey(start, end)

	// Try the cache first, where entries are bound to a specific end-block hash.
	if cached, ok := api.rootHashCache.Get(key); ok {
		if entry, ok := cached.(*rootHashCacheEntry); ok {
			if entry.endHash == endHash {
				return entry.root, endHash, nil
			}
			// End block changed, so the canonical range may have changed.
			api.rootHashCache.Remove(key)
		}
	}

	length := end - start + 1

	if length > MaxCheckpointLength {
		return "", common.Hash{}, &MaxCheckpointLengthExceededError{start, end}
	}

	// endHash is in the key: a reorg changes the root for the same [start, end].
	root, err, _ := api.rootHashGroup.Do(key+"-"+endHash.Hex(), func() (any, error) {
		return api.computeRootHash(start, end, length, key, endHash)
	})
	if err != nil {
		return "", common.Hash{}, err
	}

	return root.(string), endHash, nil
}

// computeRootHash builds the root for a validated, cache-missed range, and
// aborts if the end block reorgs mid-read.
func (api *API) computeRootHash(start, end, length uint64, key string, endHash common.Hash) (string, error) {
	blockHeaders := make([]*types.Header, length)
	wg := new(sync.WaitGroup)
	concurrent := make(chan bool, 20)

	// Fetch headers by number using the current canonical mapping.
	for i := start; i <= end; i++ {
		wg.Add(1)
		concurrent <- true

		go func(number uint64) {
			defer func() {
				<-concurrent
				wg.Done()
			}()

			blockHeaders[number-start] = api.chain.GetHeaderByNumber(number)
		}(i)
	}

	wg.Wait()
	close(concurrent)

	// Detect in-flight reorg in the checkpoint range: if the canonical end block changed
	// while reading headers, abort instead of potentially returning a mixed-fork root.
	newEndHeader := api.chain.GetHeaderByNumber(end)
	if newEndHeader == nil || newEndHeader.Hash() != endHash {
		return "", errReorgDuringRootComputation
	}

	// The re-read above can match again after the end flips away and back; the
	// header actually read at end must be endHash too, so that the continuity
	// check below binds every leaf to endHash.
	if last := blockHeaders[length-1]; last != nil && last.Hash() != endHash {
		return "", errReorgDuringRootComputation
	}

	headers := make([][32]byte, nextPowerOfTwo(length))

	// Check continuity and build Merkle leaves.
	var prevHash common.Hash
	for i := 0; i < len(blockHeaders); i++ {
		blockHeader := blockHeaders[i]
		// Handle no header case, which is possible if ancient pruning was done
		if blockHeader == nil {
			return "", errUnknownBlock
		}

		// For i > 0, enforce parent-child continuity:
		// H_n.ParentHash must equal H_{n-1}.Hash().
		if i > 0 {
			if blockHeader.ParentHash != prevHash {
				return "", errNonContiguousHeaderRange
			}
		}

		// Compute this header's hash once, reuse for continuity.
		currHash := blockHeader.Hash()
		prevHash = currHash

		header := crypto.Keccak256(appendBytes32(
			blockHeader.Number.Bytes(),
			new(big.Int).SetUint64(blockHeader.Time).Bytes(),
			blockHeader.TxHash.Bytes(),
			blockHeader.ReceiptHash.Bytes(),
		))

		var arr [32]byte

		copy(arr[:], header)
		headers[i] = arr
	}

	tree := merkle.NewTreeWithOpts(merkle.TreeOptions{
		EnableHashSorting: false,
		DisableHashLeaves: true,
	})

	if err := tree.Generate(convert(headers), sha3.NewLegacyKeccak256()); err != nil {
		return "", err
	}

	root := hex.EncodeToString(tree.Root().Hash)

	// Cache the root bound to the end-block hash we computed against.
	api.rootHashCache.Add(key, &rootHashCacheEntry{
		endHash: endHash,
		root:    root,
	})

	return root, nil
}

func (api *API) initializeRootHashCache() error {
	var err error
	if api.rootHashCache == nil {
		api.rootHashCache, err = lru.NewARC(10)
	}

	return err
}

func getRootHashKey(start uint64, end uint64) string {
	return strconv.FormatUint(start, 10) + "-" + strconv.FormatUint(end, 10)
}
