package bor

import (
	"crypto/ecdsa"
	"math/big"
	"testing"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor/valset"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

// newAmsterdamTestChain returns a chain whose only validator is key, with
// Amsterdam at amsterdam (nil leaves it unscheduled).
func newAmsterdamTestChain(t *testing.T, amsterdam *big.Int) (*core.BlockChain, *Bor, *ecdsa.PrivateKey) {
	t.Helper()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	sp := &fakeSpanner{vals: []*valset.Validator{{Address: crypto.PubkeyToAddress(key.PublicKey), VotingPower: 1}}}
	borCfg := &params.BorConfig{
		Sprint:      map[string]uint64{"0": 64},
		Period:      map[string]uint64{"0": 2},
		LisovoBlock: big.NewInt(0),
	}
	cfg := newAllForksChainConfig(borCfg)
	cfg.ShanghaiBlock = big.NewInt(0)
	cfg.AmsterdamBlock = amsterdam

	chain, b := newChainAndBorForTestWithConfig(t, sp, cfg, false, common.Address{}, boundsGenesisTime,
		func(g *core.Genesis) { g.BaseFee = big.NewInt(params.InitialBaseFee) })
	t.Cleanup(chain.Stop)

	return chain, b, key
}

func TestVerifyHeaderRejectsBlockAccessListHash(t *testing.T) {
	t.Parallel()

	// The header under test is block 2, so these put it at N+1, N and N-1
	// around Amsterdam. Amsterdam can't be active at genesis here, because the
	// test chain then fails to start.
	tests := []struct {
		name      string
		amsterdam *big.Int
	}{
		{"amsterdam unscheduled", nil},
		{"after amsterdam", big.NewInt(1)},
		{"at amsterdam", big.NewInt(2)},
		{"before amsterdam", big.NewInt(3)},
	}
	for _, tt := range tests {
		for _, withHash := range []bool{false, true} {
			name := tt.name + ", without hash"
			if withHash {
				name = tt.name + ", with hash"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				chain, b, key := newAmsterdamTestChain(t, tt.amsterdam)
				genesis := chain.HeaderChain().GetHeaderByNumber(0)
				require.NotNil(t, genesis)

				parent := sealedChildHeader(t, b, key, genesis, big.NewInt(1), genesis.BaseFee)
				header := sealedChildHeader(t, b, key, parent, big.NewInt(2), parent.BaseFee)
				if withHash {
					header.BlockAccessListHash = &common.Hash{0x01}
				}

				require.NoError(t, b.verifyHeader(chain.HeaderChain(), parent, nil))
				err := b.verifyHeader(chain.HeaderChain(), header, []*types.Header{parent})
				if withHash {
					require.ErrorIs(t, err, errUnexpectedBlockAccessList)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

// The seal doesn't cover the access-list hash, so the field can be added to a
// sealed header without breaking the signature. Such a header must not verify.
func TestBlockAccessListHashOutsideSeal(t *testing.T) {
	t.Parallel()

	borCfg := defaultBorConfig()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	sealed := &types.Header{
		Number:     big.NewInt(1),
		Time:       uint64(time.Now().Unix()),
		UncleHash:  uncleHash,
		Difficulty: big.NewInt(1),
		GasLimit:   8_000_000,
	}
	signHeader(t, sealed, key, borCfg)

	mutated := types.CopyHeader(sealed)
	mutated.BlockAccessListHash = &common.Hash{0x01}

	require.Equal(t, SealHash(sealed, borCfg), SealHash(mutated, borCfg))
	require.NotEqual(t, sealed.Hash(), mutated.Hash())

	cache, err := lru.NewARC(8)
	require.NoError(t, err)
	signer, err := ecrecover(mutated, cache, borCfg)
	require.NoError(t, err)
	require.Equal(t, crypto.PubkeyToAddress(key.PublicKey), signer)

	sp := &fakeSpanner{vals: []*valset.Validator{{Address: common.HexToAddress("0x1"), VotingPower: 1}}}
	chain, b := newChainAndBorForTest(t, sp, borCfg, false, common.Address{}, uint64(time.Now().Unix()))
	t.Cleanup(chain.Stop)
	require.ErrorIs(t, b.VerifyHeader(chain.HeaderChain(), mutated), errUnexpectedBlockAccessList)
}

// Over the wire the access-list hash only decodes when every optional field
// before it is present, including WithdrawalsHash and RequestsHash, which
// verifyHeader already rejects. So no valid Bor header could carry it before
// the explicit check either.
func TestBlockAccessListHashWireDecoding(t *testing.T) {
	t.Parallel()

	withPrefix := func() *types.Header {
		zero := uint64(0)
		return &types.Header{
			Number:              big.NewInt(1),
			Difficulty:          big.NewInt(1),
			GasLimit:            8_000_000,
			Extra:               make([]byte, types.ExtraVanityLength+types.ExtraSealLength),
			BaseFee:             big.NewInt(params.InitialBaseFee),
			WithdrawalsHash:     &types.EmptyWithdrawalsHash,
			BlobGasUsed:         &zero,
			ExcessBlobGas:       &zero,
			ParentBeaconRoot:    &common.Hash{},
			RequestsHash:        &types.EmptyRequestsHash,
			BlockAccessListHash: &common.Hash{0x01},
		}
	}

	tests := []struct {
		name    string
		omit    func(*types.Header)
		wantErr string
	}{
		{"all preceding fields present", func(*types.Header) {}, ""},
		{"withdrawals hash missing", func(h *types.Header) { h.WithdrawalsHash = nil }, "(types.Header).WithdrawalsHash"},
		{"requests hash missing", func(h *types.Header) { h.RequestsHash = nil }, "(types.Header).RequestsHash"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := withPrefix()
			tt.omit(h)
			enc, err := rlp.EncodeToBytes(h)
			require.NoError(t, err)

			var dec types.Header
			err = rlp.DecodeBytes(enc, &dec)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, h.BlockAccessListHash, dec.BlockAccessListHash)
			require.Equal(t, h.WithdrawalsHash, dec.WithdrawalsHash)
			require.Equal(t, h.RequestsHash, dec.RequestsHash)
		})
	}
}
