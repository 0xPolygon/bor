package ethapi

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
)

// headerRootBackend serves the latest state with a header whose Root is
// replaced, to exercise GetProof when the account trie at header.Root is
// empty (zero root, like the pending block) or not available.
type headerRootBackend struct {
	*testBackend
	root common.Hash
}

func (b headerRootBackend) StateAndHeaderByNumberOrHash(ctx context.Context, blockNrOrHash rpc.BlockNumberOrHash) (*state.StateDB, *types.Header, error) {
	statedb, header, err := b.testBackend.StateAndHeaderByNumberOrHash(ctx, blockNrOrHash)
	if err != nil {
		return nil, nil, err
	}
	header = types.CopyHeader(header)
	header.Root = b.root
	return statedb, header, nil
}

// TestGetProofStorageRoot checks where eth_getProof takes the storage root
// from: the account trie at header.Root, or the statedb when that trie has
// no such account.
func TestGetProofStorageRoot(t *testing.T) {
	t.Parallel()

	var (
		ctx      = context.Background()
		contract = common.Address{0xaa}
		missing  = common.Address{0xbb}
		slot     = common.HexToHash("0x1")
		latest   = rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
		genesis  = &core.Genesis{
			Config: params.AllEthashProtocolChanges,
			Alloc: types.GenesisAlloc{
				contract: {Code: []byte{0x00}, Storage: map[common.Hash]common.Hash{slot: common.HexToHash("0x7")}},
			},
		}
	)
	backend := newTestBackend(t, 1, genesis, ethash.NewFaker(), func(int, *core.BlockGen) {})
	statedb, _, err := backend.StateAndHeaderByNumberOrHash(ctx, latest)
	require.NoError(t, err)
	want := statedb.GetStorageRoot(contract)
	require.NotEqual(t, types.EmptyRootHash, want)

	api := NewBlockChainAPI(backend)

	// Committed account with storage: root, value and proof from the trie.
	res, err := api.GetProof(ctx, contract, []string{"0x1"}, latest)
	require.NoError(t, err)
	require.Equal(t, want, res.StorageHash)
	require.Len(t, res.StorageProof, 1)
	require.Equal(t, big.NewInt(7), res.StorageProof[0].Value.ToInt())
	require.NotEmpty(t, res.StorageProof[0].Proof)

	// Missing account: zero storage hash, empty storage proof.
	res, err = api.GetProof(ctx, missing, []string{"0x1"}, latest)
	require.NoError(t, err)
	require.Equal(t, common.Hash{}, res.StorageHash)
	require.Empty(t, res.StorageProof[0].Proof)

	// Zero header root: the account trie is empty, so the storage root
	// falls back to the statedb.
	res, err = NewBlockChainAPI(headerRootBackend{backend, common.Hash{}}).GetProof(ctx, contract, nil, latest)
	require.NoError(t, err)
	require.Equal(t, want, res.StorageHash)

	// Header root not in the database: the account trie cannot be opened.
	_, err = NewBlockChainAPI(headerRootBackend{backend, common.Hash{0xde, 0xad}}).GetProof(ctx, contract, nil, latest)
	require.Error(t, err)

	// Account trie root present but its children missing: the account
	// lookup fails and the error is returned.
	var branch [17][]byte
	for i := 0; i < 16; i++ {
		branch[i] = common.Hash{0x01, byte(i)}.Bytes()
	}
	blob, err := rlp.EncodeToBytes(branch)
	require.NoError(t, err)
	brokenRoot := crypto.Keccak256Hash(blob)
	rawdb.WriteLegacyTrieNode(backend.db, brokenRoot, blob)
	_, err = NewBlockChainAPI(headerRootBackend{backend, brokenRoot}).GetProof(ctx, contract, nil, latest)
	require.ErrorContains(t, err, "missing trie node")
}
