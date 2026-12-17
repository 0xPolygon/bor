package bor

import (
	"math/big"
	"testing"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor/valset"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

func TestVerifyHeaderRejectsBlockAccessListHash(t *testing.T) {
	t.Parallel()

	const amsterdamBlock = 5

	tests := []struct {
		name      string
		amsterdam *big.Int
		number    int64
		balHash   bool
	}{
		{"no amsterdam, with hash", nil, 1, true},
		{"no amsterdam, without hash", nil, 1, false},
		{"before amsterdam, with hash", big.NewInt(amsterdamBlock), amsterdamBlock - 1, true},
		{"at amsterdam, with hash", big.NewInt(amsterdamBlock), amsterdamBlock, true},
		{"after amsterdam, with hash", big.NewInt(amsterdamBlock), amsterdamBlock + 1, true},
		{"at amsterdam, without hash", big.NewInt(amsterdamBlock), amsterdamBlock, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &params.ChainConfig{
				ChainID:             big.NewInt(1),
				HomesteadBlock:      big.NewInt(0),
				EIP150Block:         big.NewInt(0),
				EIP155Block:         big.NewInt(0),
				EIP158Block:         big.NewInt(0),
				ByzantiumBlock:      big.NewInt(0),
				ConstantinopleBlock: big.NewInt(0),
				PetersburgBlock:     big.NewInt(0),
				IstanbulBlock:       big.NewInt(0),
				BerlinBlock:         big.NewInt(0),
				LondonBlock:         big.NewInt(0),
				ShanghaiBlock:       big.NewInt(0),
				AmsterdamBlock:      tt.amsterdam,
				Bor:                 defaultBorConfig(),
			}
			sp := &fakeSpanner{vals: []*valset.Validator{{Address: common.HexToAddress("0x1"), VotingPower: 1}}}
			chain, b := newChainAndBorForTestWithConfig(t, sp, cfg, false, common.Address{}, uint64(time.Now().Unix()))

			h := &types.Header{
				Number:     big.NewInt(tt.number),
				Time:       uint64(time.Now().Unix()),
				Extra:      make([]byte, types.ExtraVanityLength+types.ExtraSealLength),
				UncleHash:  uncleHash,
				Difficulty: big.NewInt(1),
				GasLimit:   8_000_000,
				BaseFee:    big.NewInt(params.InitialBaseFee),
			}
			if tt.balHash {
				h.BlockAccessListHash = &common.Hash{0x01}
			}

			err := b.VerifyHeader(chain.HeaderChain(), h)
			if tt.balHash {
				require.ErrorIs(t, err, errUnexpectedBlockAccessList)
			} else {
				require.NotErrorIs(t, err, errUnexpectedBlockAccessList)
			}
		})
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
	require.ErrorIs(t, b.VerifyHeader(chain.HeaderChain(), mutated), errUnexpectedBlockAccessList)

	// Over the wire the field only decodes with the withdrawals and requests
	// hashes present, which are rejected too.
	enc, err := rlp.EncodeToBytes(mutated)
	require.NoError(t, err)
	require.Error(t, rlp.DecodeBytes(enc, new(types.Header)))
}
