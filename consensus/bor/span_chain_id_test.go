package bor

import (
	"math/big"
	"testing"
	"time"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	stakeTypes "github.com/0xPolygon/heimdall-v2/x/stake/types"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor/valset"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func withChainId(span *borTypes.Span, chainId string) *borTypes.Span {
	span.BorChainId = chainId
	return span
}

func TestSpanStore_SpanById_ChecksChainId(t *testing.T) {
	testcases := []struct {
		name    string
		chainId string
		wantErr bool
	}{
		{name: "same chain", chainId: "1337"},
		{name: "other chain", chainId: "80002", wantErr: true},
		{name: "no chain id", chainId: "", wantErr: true},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			span0 := makeTestSpan(0, 0, 255, "0x0000000000000000000000000000000000001000")
			span1 := withChainId(makeTestSpan(1, 256, 511, "0x0000000000000000000000000000000000001001"), tc.chainId)
			client := newDynamicHeimdallClient()
			client.setSpans(map[uint64]*borTypes.Span{0: span0, 1: span1}, span0)
			store := NewSpanStore(client, nil, "1337", nil)
			defer store.Close()

			span, err := store.spanById(t.Context(), 1)
			if !tc.wantErr {
				require.NoError(t, err)
				require.Equal(t, "1337", span.BorChainId)
				return
			}
			require.ErrorIs(t, err, errSpanChainIdMismatch)
			require.Nil(t, span)

			// The rejected span isn't cached: once heimdall serves this chain's span, it's used.
			fixed := withChainId(makeTestSpan(1, 256, 511, "0x0000000000000000000000000000000000001002"), "1337")
			client.setSpans(map[uint64]*borTypes.Span{0: span0, 1: fixed}, span0)
			span, err = store.spanById(t.Context(), 1)
			require.NoError(t, err)
			require.Equal(t, fixed.SelectedProducers, span.SelectedProducers)
		})
	}
}

func TestSpanStore_UpdateLatestSpan_ChecksChainId(t *testing.T) {
	span0 := makeTestSpan(0, 0, 255, "0x0000000000000000000000000000000000001000")
	client := newDynamicHeimdallClient()
	client.setSpans(map[uint64]*borTypes.Span{0: span0}, span0)
	store := NewSpanStore(client, nil, "1337", nil)
	defer store.Close()
	store.stopPollLoop()
	require.NoError(t, store.updateLatestSpan(t.Context()))

	foreign := withChainId(makeTestSpan(1, 256, 511, "0x0000000000000000000000000000000000001001"), "80002")
	client.setSpans(map[uint64]*borTypes.Span{0: span0, 1: foreign}, foreign)
	require.ErrorIs(t, store.updateLatestSpan(t.Context()), errSpanChainIdMismatch)

	latest, err := store.getLatestSpan(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(0), latest.Id)
}

// TestVerifyHeader_PreRioSprintEnd_RejectsOtherChainSpan has heimdall serve span 1 with the
// producer named in the sprint-end header. The header verifies only when the span is this chain's.
func TestVerifyHeader_PreRioSprintEnd_RejectsOtherChainSpan(t *testing.T) {
	testcases := []struct {
		name    string
		chainId string
		wantErr bool
	}{
		{name: "span of this chain", chainId: "1"},
		{name: "span of another chain", chainId: "999", wantErr: true},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			localKey, err := crypto.GenerateKey()
			require.NoError(t, err)
			nextKey, err := crypto.GenerateKey()
			require.NoError(t, err)
			localVal := &valset.Validator{ID: 1, Address: crypto.PubkeyToAddress(localKey.PublicKey), VotingPower: 1000}
			nextVal := &valset.Validator{ID: 2, Address: crypto.PubkeyToAddress(nextKey.PublicKey), VotingPower: 1000}

			borCfg := borConfigWithDelays(16)
			borCfg.RioBlock = big.NewInt(10000)
			genesisTime := uint64(time.Now().Unix()) - 10000
			testChain, b := newChainAndBorForTest(t, &fakeSpanner{vals: []*valset.Validator{localVal}}, borCfg, false, common.Address{}, genesisTime)
			defer testChain.Stop()

			span0 := &borTypes.Span{
				Id: 0, StartBlock: 0, EndBlock: 255, BorChainId: "1",
				ValidatorSet:      stakeTypes.ValidatorSet{Validators: []*stakeTypes.Validator{{ValId: 1, Signer: localVal.Address.Hex(), VotingPower: 1000}}},
				SelectedProducers: []stakeTypes.Validator{{ValId: 1, Signer: localVal.Address.Hex(), VotingPower: 1000}},
			}
			span1 := &borTypes.Span{
				Id: 1, StartBlock: 256, EndBlock: 6655, BorChainId: tc.chainId,
				ValidatorSet:      stakeTypes.ValidatorSet{Validators: []*stakeTypes.Validator{{ValId: 2, Signer: nextVal.Address.Hex(), VotingPower: 1000}}},
				SelectedProducers: []stakeTypes.Validator{{ValId: 2, Signer: nextVal.Address.Hex(), VotingPower: 1000}},
			}
			client := newDynamicHeimdallClient()
			client.setSpans(map[uint64]*borTypes.Span{0: span0, 1: span1}, span1)
			b.SetHeimdallClient(client)
			defer b.spanStore.Close()

			db := rawdb.NewMemoryDatabase()
			parent := &types.Header{
				Number: big.NewInt(0), Time: genesisTime, GasLimit: 8_000_000,
				Difficulty: big.NewInt(1), Extra: make([]byte, 32+65), UncleHash: uncleHash,
			}
			var boundary *types.Header
			for number := uint64(0); number <= 271; number++ {
				h := parent
				if number > 0 {
					h = &types.Header{
						ParentHash: parent.Hash(), Number: new(big.Int).SetUint64(number),
						Time: genesisTime + number*borCfg.Period["0"], GasLimit: 8_000_000,
						Difficulty: big.NewInt(1), Extra: make([]byte, 32+65), UncleHash: uncleHash,
					}
				}
				if number > 0 && IsSprintStart(number+1, borCfg.CalculateSprint(number)) {
					validator := localVal
					if number == 271 {
						validator = nextVal
					}
					h.Extra = append(append(make([]byte, 32), validator.HeaderBytes()...), make([]byte, 65)...)
				}
				sig, err := crypto.Sign(SealHash(h, borCfg).Bytes(), localKey)
				require.NoError(t, err)
				copy(h.Extra[len(h.Extra)-65:], sig)
				rawdb.WriteHeader(db, h)
				rawdb.WriteCanonicalHash(db, h.Hash(), number)
				parent, boundary = h, h
			}
			rawdb.WriteHeadHeaderHash(db, boundary.Hash())
			chain := newRawDBChain(db, b.chainConfig, boundary, nil, nil)

			err = b.VerifyHeader(chain, boundary)
			if tc.wantErr {
				require.ErrorIs(t, err, errSpanChainIdMismatch)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
