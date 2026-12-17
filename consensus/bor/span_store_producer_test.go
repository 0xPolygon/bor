package bor

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/tests/bor/mocks"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	stakeTypes "github.com/0xPolygon/heimdall-v2/x/stake/types"
)

func TestCachedSpanProducer(t *testing.T) {
	older := common.HexToAddress("0x01")
	rotated := common.HexToAddress("0x02")
	latestProducer := common.HexToAddress("0x03")
	outsider := common.HexToAddress("0x04")

	span := func(id, start, end uint64, producer common.Address) *borTypes.Span {
		return &borTypes.Span{
			Id:                id,
			StartBlock:        start,
			EndBlock:          end,
			SelectedProducers: []stakeTypes.Validator{{ValId: id, Signer: producer.Hex(), VotingPower: 1}},
		}
	}
	span5 := span(5, 1000, 1999, older)
	span6 := span(6, 1500, 2999, rotated) // rotation span: starts inside span 5
	span7 := span(7, 3000, 3999, latestProducer)

	tests := []struct {
		name         string
		noLatest     bool
		rioBlock     *big.Int
		cacheRange5  bool
		cacheRecord5 bool
		block        uint64
		signer       common.Address
		wantProducer bool
	}{
		{name: "no latest span", noLatest: true, block: 3500, signer: latestProducer},
		{name: "latest span producer", block: 3500, signer: latestProducer, wantProducer: true},
		{name: "latest span non-producer", block: 3500, signer: outsider},
		{name: "first block of the latest span", block: 3000, signer: latestProducer, wantProducer: true},
		{name: "last block of the latest span", block: 3999, signer: latestProducer, wantProducer: true},
		{name: "first block of an older span", cacheRange5: true, cacheRecord5: true, block: 1000, signer: older, wantProducer: true},
		{name: "last block of an older span", block: 2999, signer: rotated, wantProducer: true},
		{name: "older span producer", cacheRange5: true, cacheRecord5: true, block: 1200, signer: older, wantProducer: true},
		{name: "rotation span governs the overlap", cacheRange5: true, cacheRecord5: true, block: 1600, signer: rotated, wantProducer: true},
		{name: "replaced producer in the overlap", cacheRange5: true, cacheRecord5: true, block: 1600, signer: older},
		{name: "range cached, record not", cacheRange5: true, block: 1200, signer: older},
		{name: "range not cached", cacheRecord5: true, block: 1200, signer: older},
		{name: "past the latest span", block: 4000, signer: latestProducer},
		{name: "before rio", rioBlock: big.NewInt(5000), block: 3500, signer: latestProducer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A client with no expectations fails the test on any call.
			ctrl := gomock.NewController(t)
			s := NewSpanStore(nil, nil, "1", tt.rioBlock)
			s.heimdallClient = mocks.NewMockIHeimdallClient(ctrl)

			gen := s.rangeGeneration()
			s.recordSpanRange(gen, span6.Id, span6)
			s.cacheSpan(gen, span6.Id, span6)
			if tt.cacheRange5 {
				s.recordSpanRange(gen, span5.Id, span5)
			}
			if tt.cacheRecord5 {
				s.cacheSpan(gen, span5.Id, span5)
			}
			if !tt.noLatest {
				s.storeLatestSpan(span7)
			}

			c := &Bor{spanStore: s}
			require.Equal(t, tt.wantProducer, c.IsCachedSpanProducer(tt.block, tt.signer))
		})
	}

	require.False(t, (&Bor{}).IsCachedSpanProducer(1, latestProducer), "no span store")
}

func TestCachedSpanProducerDepthBound(t *testing.T) {
	producer := common.HexToAddress("0x01")
	s := NewSpanStore(nil, nil, "1", nil)
	gen := s.rangeGeneration()

	// Span id i covers blocks [100i, 100i+99]; the latest is id 20.
	latestId := uint64(20)
	for id := uint64(0); id <= latestId; id++ {
		sp := &borTypes.Span{
			Id:                id,
			StartBlock:        100 * id,
			EndBlock:          100*id + 99,
			SelectedProducers: []stakeTypes.Validator{{ValId: 1, Signer: producer.Hex(), VotingPower: 1}},
		}
		s.recordSpanRange(gen, id, sp)
		s.cacheSpan(gen, id, sp)
		if id == latestId {
			s.storeLatestSpan(sp)
		}
	}
	c := &Bor{spanStore: s}

	shallow := NewSpanStore(nil, nil, "1", nil)
	for id := uint64(0); id <= 2; id++ {
		sp := &borTypes.Span{
			Id:                id,
			StartBlock:        100 * id,
			EndBlock:          100*id + 99,
			SelectedProducers: []stakeTypes.Validator{{ValId: 1, Signer: producer.Hex(), VotingPower: 1}},
		}
		shallow.recordSpanRange(shallow.rangeGeneration(), id, sp)
		shallow.cacheSpan(shallow.rangeGeneration(), id, sp)
		if id == 2 {
			shallow.storeLatestSpan(sp)
		}
	}
	require.True(t, (&Bor{spanStore: shallow}).IsCachedSpanProducer(50, producer), "span 0 is within reach")

	deepest := latestId - cachedProducerSpanDepth
	require.True(t, c.IsCachedSpanProducer(100*deepest, producer), "span at the depth bound")
	require.False(t, c.IsCachedSpanProducer(100*(deepest-1), producer), "span past the depth bound")
}
