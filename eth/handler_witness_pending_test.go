package eth

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/stretchr/testify/require"
)

// unregisterPeer is the teardown path for every disconnect, so it is where a
// departed peer's pending witness blocks must stop referencing it.
func TestUnregisterPeerForgetsWitnessPendingPeer(t *testing.T) {
	h := newTestHandler()
	defer h.close()

	const peerID = "witness-origin"

	block := types.NewBlock(&types.Header{Number: big.NewInt(1)}, nil, nil, trie.NewStackTrie(nil))
	block.ReceivedFrom = peerID

	// A fetch attempt means the block is pending. "No peer with witness" is a
	// soft failure, so it stays pending and retries.
	fetched := make(chan struct{}, 1)
	fetchWitness := func(hash common.Hash, _ chan *eth.Response) (*eth.Request, error) {
		select {
		case fetched <- struct{}{}:
		default:
		}
		return nil, errors.New("no peer with witness for hash " + hash.Hex())
	}
	require.NoError(t, h.handler.blockFetcher.InjectBlockWithWitnessRequirement(peerID, block, fetchWitness))

	select {
	case <-fetched:
	case <-time.After(5 * time.Second):
		t.Fatal("block never became pending")
	}

	h.handler.unregisterPeer(peerID)
	require.Nil(t, block.ReceivedFrom, "pending block still references the departed peer")
}

func TestHandlerAppliesWitnessPendingLimits(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	gspec := &core.Genesis{Config: params.TestChainConfig, Alloc: types.GenesisAlloc{testAddr: {Balance: big.NewInt(1000000)}}}
	chain, err := core.NewBlockChain(db, gspec, ethash.NewFaker(), nil)
	require.NoError(t, err)
	defer chain.Stop()

	h, err := newHandler(&handlerConfig{
		Database:                 db,
		Chain:                    chain,
		TxPool:                   newTestTxPool(),
		Network:                  1,
		Sync:                     downloader.SnapSync,
		BloomCache:               1,
		witnessPendingPeerLimit:  4,
		witnessPendingMaxMB:      64,
		witnessPendingMaxEntries: 32,
	})
	require.NoError(t, err)

	perPeer, maxBytes, maxEntries := h.blockFetcher.WitnessPendingLimits()
	require.Equal(t, 4, perPeer)
	require.Equal(t, uint64(64<<20), maxBytes)
	require.Equal(t, 32, maxEntries)
}
