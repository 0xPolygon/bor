package eth

import (
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	ctypes "github.com/cometbft/cometbft/rpc/core/types"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/protocols/wit"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/tests/bor/mocks"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	stakeTypes "github.com/0xPolygon/heimdall-v2/x/stake/types"
)

func tierAnn(block byte, witness byte, size uint64) wit.SignedWitnessAnnouncement {
	return wit.SignedWitnessAnnouncement{
		BlockHash:   common.BytesToHash([]byte{block}),
		BlockNumber: uint64(block),
		WitnessHash: common.BytesToHash([]byte{0xc0, witness}),
		WitnessSize: size,
		Signature:   make([]byte, wit.SignatureLength),
	}
}

// fillBucket puts maxPerBlock candidates for ann's block from distinct peers,
// each older than the one after it, the first being the oldest.
func fillBucket(c *deferredAnnounceCache, ann wit.SignedWitnessAnnouncement, producer bool) {
	for i := range deferredAnnounceMaxCandidatesPerBlock {
		c.putObserved(ann, fmt.Sprintf("filler-%d", i), nil, producer)
	}
	c.mu.Lock()
	for i, e := range c.entries[ann.BlockHash] {
		e.receivedAt = time.Now().Add(-time.Duration(deferredAnnounceMaxCandidatesPerBlock-i) * time.Second)
	}
	c.mu.Unlock()
}

func bucketPeers(c *deferredAnnounceCache, hash common.Hash) map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	peers := make(map[string]bool)
	for _, e := range c.entries[hash] {
		peers[e.peerID] = e.producer
	}
	return peers
}

func TestDeferredAnnounceProducerTierAtBlockCap(t *testing.T) {
	ann := tierAnn(1, 1, 1000)
	tests := []struct {
		name             string
		fillProducers    bool
		newcomerProducer bool
		newcomerAtCap    bool
		wantKept         bool
	}{
		{name: "producer displaces a non-producer", newcomerProducer: true, wantKept: true},
		{name: "non-producer is dropped", newcomerProducer: false},
		{name: "producer is dropped by a producer bucket", fillProducers: true, newcomerProducer: true},
		{name: "producer at its per-peer cap displaces nothing", newcomerProducer: true, newcomerAtCap: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newDeferredAnnounceCache(256)
			fillBucket(c, ann, tt.fillProducers)
			if tt.newcomerAtCap {
				for i := range c.perPeerCap {
					c.putObserved(tierAnn(byte(100+i), 0, 1000), "newcomer", nil, false)
				}
			}
			totalBefore := c.total
			displacedBefore := wit2DeferredProducerDisplaceMeter.Snapshot().Count()
			perPeerDropsBefore := wit2DeferredPerPeerDropMeter.Snapshot().Count()

			c.putObserved(ann, "newcomer", nil, tt.newcomerProducer)

			peers := bucketPeers(c, ann.BlockHash)
			require.Len(t, peers, deferredAnnounceMaxCandidatesPerBlock)
			_, kept := peers["newcomer"]
			require.Equal(t, tt.wantKept, kept)
			_, oldestKept := peers["filler-0"]
			require.Equal(t, !tt.wantKept, oldestKept, "only the oldest non-producer candidate is displaced")
			require.Equal(t, totalBefore, c.total)

			wantDisplaced := int64(0)
			if tt.wantKept {
				wantDisplaced = 1
			}
			require.Equal(t, wantDisplaced, wit2DeferredProducerDisplaceMeter.Snapshot().Count()-displacedBefore)
			wantPerPeerDrops := int64(0)
			if tt.newcomerAtCap {
				wantPerPeerDrops = 1
			}
			require.Equal(t, wantPerPeerDrops, wit2DeferredPerPeerDropMeter.Snapshot().Count()-perPeerDropsBefore)
		})
	}
}

func TestDeferredAnnounceRefreshKeepsProducerSlot(t *testing.T) {
	ann := tierAnn(1, 1, 1000)
	tests := []struct {
		name         string
		refreshTier  bool
		wantProducer bool
		wantWitness  byte
	}{
		{name: "downgrade is dropped", refreshTier: false, wantProducer: true, wantWitness: 1},
		{name: "producer refresh replaces", refreshTier: true, wantProducer: true, wantWitness: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newDeferredAnnounceCache(256)
			fillBucket(c, ann, false)

			// The producer announcement displaces the oldest filler, then the
			// same peer tries to overwrite its slot.
			c.putObserved(ann, "relayer", nil, true)
			downgradesBefore := wit2DeferredProducerDowngradeDropMeter.Snapshot().Count()
			c.putObserved(tierAnn(1, 2, 1000), "relayer", nil, tt.refreshTier)
			wantDowngrades := int64(0)
			if !tt.refreshTier {
				wantDowngrades = 1
			}
			require.Equal(t, wantDowngrades, wit2DeferredProducerDowngradeDropMeter.Snapshot().Count()-downgradesBefore)

			c.mu.Lock()
			defer c.mu.Unlock()
			var got *deferredAnnounceEntry
			for _, e := range c.entries[ann.BlockHash] {
				if e.peerID == "relayer" {
					got = e
				}
			}
			require.NotNil(t, got)
			require.Equal(t, tt.wantProducer, got.producer)
			require.Equal(t, tierAnn(1, tt.wantWitness, 1000).WitnessHash, got.announcement.WitnessHash)
			require.Len(t, c.entries[ann.BlockHash], deferredAnnounceMaxCandidatesPerBlock)
		})
	}

	// A non-producer slot can be upgraded in place.
	c := newDeferredAnnounceCache(256)
	c.putObserved(ann, "relayer", nil, false)
	c.putObserved(ann, "relayer", nil, true)
	require.Equal(t, map[string]bool{"relayer": true}, bucketPeers(c, ann.BlockHash))
}

func TestDeferredAnnounceGlobalEvictionPrefersNonProducers(t *testing.T) {
	c := newDeferredAnnounceCache(16)
	producerAnn := tierAnn(1, 1, 1000)
	c.putObserved(producerAnn, "relayer", nil, true)
	c.mu.Lock()
	c.entries[producerAnn.BlockHash][0].receivedAt = time.Now().Add(-10 * time.Second)
	c.mu.Unlock()

	// Distinct peers fill the global cap with arbitrary block hashes.
	for i := range 40 {
		c.putObserved(tierAnn(byte(10+i), 0, 1000), fmt.Sprintf("filler-%d", i), nil, false)
	}
	require.True(t, c.has(producerAnn.BlockHash), "the oldest entry is kept while a non-producer one can go")
	require.Equal(t, c.capacity, c.total)

	// With only producer entries left, the oldest of them goes.
	all := newDeferredAnnounceCache(2)
	all.putObserved(tierAnn(1, 1, 1000), "p1", nil, true)
	all.mu.Lock()
	all.entries[tierAnn(1, 1, 1000).BlockHash][0].receivedAt = time.Now().Add(-10 * time.Second)
	all.mu.Unlock()
	all.putObserved(tierAnn(2, 2, 1000), "p2", nil, true)
	all.putObserved(tierAnn(3, 3, 1000), "p3", nil, false)
	require.False(t, all.has(tierAnn(1, 1, 1000).BlockHash))
	require.True(t, all.has(tierAnn(2, 2, 1000).BlockHash))
	require.True(t, all.has(tierAnn(3, 3, 1000).BlockHash))
}

func TestDeferredAnnounceBindingPrefersProducers(t *testing.T) {
	ceiling := func(signed uint64) uint64 { return signed }
	honest := tierAnn(1, 0xaa, 1000)
	forged := tierAnn(1, 0xbb, 1_000_000)

	tests := []struct {
		name            string
		honestProducer  bool
		wantForgedHash  bool
		wantForgedSize  bool
		wantHonestMatch bool
	}{
		{name: "producer candidate on file", honestProducer: true, wantHonestMatch: true},
		{name: "no producer candidate", wantForgedHash: true, wantForgedSize: true, wantHonestMatch: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newDeferredAnnounceCache(64)
			c.putObserved(honest, "honest", nil, tt.honestProducer)
			c.putObserved(forged, "forger", nil, false)

			require.Equal(t, tt.wantHonestMatch, c.hasWitnessHash(honest.BlockHash, honest.BlockNumber, honest.WitnessHash))
			require.Equal(t, tt.wantHonestMatch, c.hasWitnessSizeWithin(honest.BlockHash, honest.BlockNumber, 900, ceiling))
			require.Equal(t, tt.wantForgedHash, c.hasWitnessHash(honest.BlockHash, honest.BlockNumber, forged.WitnessHash))
			require.Equal(t, tt.wantForgedSize, c.hasWitnessSizeWithin(honest.BlockHash, honest.BlockNumber, 500_000, ceiling))
		})
	}

	// An expired producer candidate doesn't narrow binding to nothing.
	c := newDeferredAnnounceCache(64)
	c.putObserved(honest, "honest", nil, true)
	c.putObserved(forged, "forger", nil, false)
	c.mu.Lock()
	for _, e := range c.entries[honest.BlockHash] {
		if e.producer {
			e.receivedAt = time.Now().Add(-2 * wit2AnnounceTTL)
		}
	}
	c.mu.Unlock()
	require.True(t, c.hasWitnessHash(honest.BlockHash, honest.BlockNumber, forged.WitnessHash))
}

func TestDeferredAnnounceBindingSkipsMismatchedNumber(t *testing.T) {
	ceiling := func(signed uint64) uint64 { return signed }
	honest := tierAnn(1, 0xaa, 1000)

	// Same block hash, signed with another number: a producer-tier candidate
	// judged against the wrong span, and a wide-band non-producer.
	misnumberedProducer := tierAnn(1, 0xbb, 10)
	misnumberedProducer.BlockNumber = honest.BlockNumber + 100
	misnumberedWide := tierAnn(1, 0xcc, 1_000_000)
	misnumberedWide.BlockNumber = honest.BlockNumber + 100

	c := newDeferredAnnounceCache(64)
	c.putObserved(honest, "honest", nil, false)
	c.putObserved(misnumberedProducer, "former", nil, true)
	c.putObserved(misnumberedWide, "wide", nil, false)

	require.True(t, c.hasWitnessHash(honest.BlockHash, honest.BlockNumber, honest.WitnessHash))
	require.True(t, c.hasWitnessSizeWithin(honest.BlockHash, honest.BlockNumber, 900, ceiling))
	require.False(t, c.hasWitnessHash(honest.BlockHash, honest.BlockNumber, misnumberedProducer.WitnessHash))
	require.False(t, c.hasWitnessSizeWithin(honest.BlockHash, honest.BlockNumber, 500_000, ceiling))
}

func TestDrainRestashKeepsProducerTier(t *testing.T) {
	h := newTestHandler()
	defer h.close()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	ann := signTierAnn(t, key, common.HexToHash("0x0abc"), 7, common.HexToHash("0x01"))
	h.handler.deferredAnnounces.putObserved(ann, "relayer", nil, true)

	// The header isn't local, so the drain puts the candidate back.
	h.handler.drainDeferredAnnouncesFor(ann.BlockHash)

	require.Equal(t, map[string]bool{"relayer": true}, bucketPeers(h.handler.deferredAnnounces, ann.BlockHash))
}

func signTierAnn(t *testing.T, key *ecdsa.PrivateKey, blockHash common.Hash, number uint64, witnessHash common.Hash) wit.SignedWitnessAnnouncement {
	t.Helper()
	ann := wit.SignedWitnessAnnouncement{
		BlockHash:   blockHash,
		BlockNumber: number,
		WitnessHash: witnessHash,
		WitnessSize: 1000,
	}
	digest := wit.WitnessAnnouncementSigningHash(ann.BlockHash, ann.BlockNumber, ann.WitnessHash, ann.WitnessSize)
	sig, err := crypto.Sign(digest.Bytes(), key)
	require.NoError(t, err)
	ann.Signature = sig
	return ann
}

// TestDeferredAnnounceProducerSurvivesFullBucket fills a header-unknown block's
// bucket with valid signatures from non-producers before the producer's own
// announcement arrives. With the producer in the cached span, its announcement
// displaces one of them and is promoted once the header is local.
func TestDeferredAnnounceProducerSurvivesFullBucket(t *testing.T) {
	producerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	producer := crypto.PubkeyToAddress(producerKey.PublicKey)

	h, engine, db := newSpanCachedHandler(t, &borTypes.Span{Id: 1, StartBlock: 0, EndBlock: 1000}, producer)
	witH := (*witHandler)(h)

	header := &types.Header{
		Number:     big.NewInt(200),
		Difficulty: big.NewInt(1),
		Extra:      make([]byte, types.ExtraVanityLength+types.ExtraSealLength),
	}
	seal, err := crypto.Sign(bor.SealHash(header, params.BorUnittestChainConfig.Bor).Bytes(), producerKey)
	require.NoError(t, err)
	copy(header.Extra[len(header.Extra)-types.ExtraSealLength:], seal)
	blockHash := header.Hash()

	require.True(t, engine.IsCachedSpanProducer(200, producer))

	for i := range deferredAnnounceMaxCandidatesPerBlock {
		peer, cleanup := newTestWit2PeerWithReader()
		defer cleanup()
		key, keyErr := crypto.GenerateKey()
		require.NoError(t, keyErr)
		ann := signTierAnn(t, key, blockHash, 200, common.Hash{byte(i + 1)})
		require.NoError(t, witH.handleSignedWitnessAnnouncements(peer, []wit.SignedWitnessAnnouncement{ann}))
	}

	honestPeer, honestCleanup := newTestWit2PeerWithReader()
	defer honestCleanup()
	honest := signTierAnn(t, producerKey, blockHash, 200, common.HexToHash("0x9999"))
	require.NoError(t, witH.handleSignedWitnessAnnouncements(honestPeer, []wit.SignedWitnessAnnouncement{honest}))

	peers := bucketPeers(h.deferredAnnounces, blockHash)
	require.Len(t, peers, deferredAnnounceMaxCandidatesPerBlock)
	require.True(t, peers[honestPeer.ID()], "the producer's announcement is kept as a producer candidate")

	rawdb.WriteHeader(db, header)
	h.drainDeferredAnnouncesFor(blockHash)
	signed, ok := h.signedWitnesses.get(blockHash)
	require.True(t, ok, "the producer's commitment is promoted")
	require.Equal(t, honest.WitnessHash, signed.WitnessHash)
}

// newSpanCachedHandler starts a handler on a bor chain at genesis whose
// Heimdall serves span as the latest, with producer as its only producer. It
// returns once the span store has cached the span.
func newSpanCachedHandler(t *testing.T, span *borTypes.Span, producer common.Address) (*handler, *bor.Bor, ethdb.Database) {
	t.Helper()
	val := stakeTypes.Validator{ValId: 1, Signer: producer.Hex(), VotingPower: 1}
	span.ValidatorSet = stakeTypes.ValidatorSet{Validators: []*stakeTypes.Validator{&val}}
	span.SelectedProducers = []stakeTypes.Validator{val}

	ctrl := gomock.NewController(t)
	heimdall := mocks.NewMockIHeimdallClient(ctrl)
	heimdall.EXPECT().GetLatestSpan(gomock.Any()).Return(span, nil).AnyTimes()
	heimdall.EXPECT().FetchStatus(gomock.Any()).Return(&ctypes.SyncInfo{}, nil).AnyTimes()
	heimdall.EXPECT().Close().AnyTimes()

	db := rawdb.NewMemoryDatabase()
	engine := bor.New(params.BorUnittestChainConfig, db, nil, nil, heimdall, nil, nil, false, time.Second, vm.Config{})
	chain, err := core.NewBlockChain(db, &core.Genesis{Config: params.BorUnittestChainConfig}, engine, nil)
	require.NoError(t, err)
	h, err := newHandler(&handlerConfig{
		Database:   db,
		Chain:      chain,
		TxPool:     newTestTxPool(),
		Network:    1,
		Sync:       downloader.SnapSync,
		BloomCache: 1,
	})
	require.NoError(t, err)
	h.Start(1000)
	t.Cleanup(func() {
		h.Stop()
		chain.Stop()
		engine.Close()
	})

	require.Eventually(t, func() bool { return engine.IsCachedSpanProducer(span.StartBlock, producer) },
		5*time.Second, 50*time.Millisecond)
	return h, engine, db
}

// TestIsCachedSpanProducerJudgesTheNextBlock pins that the signed number can't
// choose the span: with the head at genesis, the signer must produce the span
// governing block 1 and the one governing the signed number, and only numbers
// above the head are ranked.
func TestIsCachedSpanProducerJudgesTheNextBlock(t *testing.T) {
	signer := common.HexToAddress("0x5157")
	tests := []struct {
		name   string
		span   *borTypes.Span
		number uint64
		want   bool
	}{
		{name: "next block's span, next block", span: &borTypes.Span{Id: 1, StartBlock: 0, EndBlock: 1000}, number: 1, want: true},
		{name: "next block's span, later number", span: &borTypes.Span{Id: 1, StartBlock: 0, EndBlock: 1000}, number: 500, want: true},
		{name: "number at the head", span: &borTypes.Span{Id: 1, StartBlock: 0, EndBlock: 1000}, number: 0},
		{name: "last block of the next block's span", span: &borTypes.Span{Id: 1, StartBlock: 0, EndBlock: 1000}, number: 1000, want: true},
		{name: "number past the next block's span", span: &borTypes.Span{Id: 1, StartBlock: 0, EndBlock: 1000}, number: 1001},
		{name: "span starting at the next block", span: &borTypes.Span{Id: 1, StartBlock: 1, EndBlock: 1000}, number: 1, want: true},
		{name: "future span, number in its range", span: &borTypes.Span{Id: 2, StartBlock: 500, EndBlock: 1000}, number: 600},
		{name: "future span, next block", span: &borTypes.Span{Id: 2, StartBlock: 500, EndBlock: 1000}, number: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, _ := newSpanCachedHandler(t, tt.span, signer)
			require.Equal(t, tt.want, h.isCachedSpanProducer(signer, tt.number))
		})
	}
}
