package eip1559

import (
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

func dandeliPreLisovoConfig() *params.ChainConfig {
	cfg := copyConfig(config())
	cfg.Bor.DandeliBlock = big.NewInt(10)
	cfg.Bor.LisovoBlock = big.NewInt(100)

	return cfg
}

// 1135184250689818561 * 65 = 4*2^64 + 1, so the uint64 product wraps to 1 and the
// target rounds down to 0.
const wrappingGasLimit = uint64(1135184250689818561)

func TestVerifyEIP1559HeaderWrappingParentGasLimit(t *testing.T) {
	t.Parallel()

	cfg := dandeliPreLisovoConfig()
	parent := &types.Header{
		Number:   big.NewInt(20),
		GasLimit: wrappingGasLimit,
		GasUsed:  21_000,
		BaseFee:  big.NewInt(params.InitialBaseFee),
	}
	header := &types.Header{
		Number:   big.NewInt(21),
		GasLimit: wrappingGasLimit,
		BaseFee:  big.NewInt(params.InitialBaseFee),
	}

	require.Zero(t, calcParentGasTarget(cfg, parent))

	var err error

	require.NotPanics(t, func() { err = VerifyEIP1559Header(cfg, parent, header) })
	require.NoError(t, err)
}

func TestCalcBaseFeeZeroGasTarget(t *testing.T) {
	t.Parallel()

	cfg := config()
	for _, number := range []int64{20, 30} {
		if number == 30 {
			cfg = dandeliPreLisovoConfig()
		}

		parent := &types.Header{
			Number:   big.NewInt(number),
			GasLimit: 1,
			GasUsed:  1,
			BaseFee:  big.NewInt(params.InitialBaseFee),
		}
		require.Zero(t, calcParentGasTarget(cfg, parent))

		var got *big.Int

		require.NotPanics(t, func() { got = CalcBaseFee(cfg, parent) })
		require.Equal(t, parent.BaseFee, got)
		require.NotSame(t, parent.BaseFee, got)
	}
}

func TestCalcParentGasTargetMatchesWrappingProduct(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(1))
	limits := []uint64{0, 1, 99, 100, 101, 5000, 30_000_000, 45_000_000, 65_000_000, 110_000_000}

	// Limits above math.MaxUint64/pct wrap; the wrapped value is what older nodes
	// computed, so it must not change.
	for range 1000 {
		limits = append(limits, rng.Uint64())
	}

	limits = append(limits, math.MaxUint64/100, 300_000_000_000_000_000, wrappingGasLimit, math.MaxInt64, math.MaxUint64)

	for _, pct := range []uint64{1, 50, 65, 100} {
		cfg := dandeliPreLisovoConfig()
		cfg.Bor.LisovoBlock = big.NewInt(10)
		cfg.Bor.TargetGasPercentage = &pct

		for _, limit := range limits {
			parent := &types.Header{Number: big.NewInt(20), GasLimit: limit}
			require.Equal(t, limit*pct/100, calcParentGasTarget(cfg, parent), "limit %d pct %d", limit, pct)
		}
	}
}

// Real consecutive headers around the London, Delhi, Bhilai, Dandeli and Lisovo
// activations (plus two mid-range samples) must keep validating unchanged.
func TestVerifyEIP1559HeaderCanonicalHeaders(t *testing.T) {
	t.Parallel()

	type hdr struct {
		number, gasLimit, gasUsed uint64
		baseFee                   int64 // -1 before London
	}

	mainnet := [][]hdr{
		{{23849998, 16748739, 14316235, -1}, {23849999, 16732384, 16722566, -1}, {23850000, 33432089, 16395990, 1000000000}, {23850001, 33399442, 8460664, 997606686}},
		{{38189054, 28207443, 16753654, 21650422889}, {38189055, 28179898, 15656752, 22158907228}, {38189056, 28207416, 19246742, 22466916170}, {38189057, 28234961, 28178856, 22978962867}},
		{{59999998, 30000000, 6183223, 23}, {59999999, 30000000, 6945144, 23}, {60000000, 30029295, 4629654, 23}, {60000001, 30058619, 9766509, 23}},
		{{73440254, 45000000, 11596215, 28}, {73440255, 45000000, 11865374, 28}, {73440256, 44956056, 18434751, 28}, {73440257, 44912155, 38402256, 28}},
		{{81423998, 65000000, 24020700, 2488712207321}, {81423999, 65000000, 23545112, 2478566756639}, {81424000, 65000000, 64953691, 2467895945242}, {81424001, 65000000, 28967520, 2488617227402}},
		{{82499998, 57826824, 39867085, 926033721338}, {82499999, 57883294, 33293612, 926911272229}, {82500000, 57939819, 51326054, 925244283945}, {82500001, 57996399, 50886719, 930489954987}},
		{{83756498, 110000000, 87986877, 207738407978}, {83756499, 110000000, 80341631, 208486868987}, {83756500, 110000000, 73514491, 208889702021}, {83756501, 110000000, 69649304, 208981661466}},
	}
	amoy := [][]hdr{
		{{73098, 20000000, 0, -1}, {73099, 20000000, 0, -1}, {73100, 39960939, 0, 1000000000}, {73101, 39921916, 0, 937500000}},
		{{19999998, 30000000, 248157, 15}, {19999999, 30000000, 535899, 15}, {20000000, 30000000, 82297, 15}, {20000001, 30000000, 1505017, 15}},
		{{22765054, 45043302, 0, 15}, {22765055, 45000000, 214421, 15}, {22765056, 45000000, 44760, 15}, {22765057, 45000000, 0, 15}},
		{{31889998, 60000000, 0, 63}, {31889999, 60000000, 31313, 63}, {31890000, 60000000, 0, 63}, {31890001, 60000000, 0, 63}},
		{{32699998, 50000000, 135574, 63}, {32699999, 50000000, 398287, 63}, {32700000, 50000000, 0, 63}, {32700001, 50000000, 264921, 63}},
		{{33634698, 50000000, 635049, 63}, {33634699, 50000000, 50990, 63}, {33634700, 50000000, 1131268, 63}, {33634701, 50000000, 770747, 63}},
	}

	toHeader := func(h hdr) *types.Header {
		header := &types.Header{Number: new(big.Int).SetUint64(h.number), GasLimit: h.gasLimit, GasUsed: h.gasUsed}
		if h.baseFee >= 0 {
			header.BaseFee = big.NewInt(h.baseFee)
		}

		return header
	}

	for _, network := range []struct {
		name   string
		cfg    *params.ChainConfig
		chains [][]hdr
	}{
		{"mainnet", params.BorMainnetChainConfig, mainnet},
		{"amoy", params.AmoyChainConfig, amoy},
	} {
		for _, chain := range network.chains {
			for i := 1; i < len(chain); i++ {
				parent, header := toHeader(chain[i-1]), toHeader(chain[i])
				if header.BaseFee == nil {
					continue
				}

				require.NoError(t, VerifyEIP1559Header(network.cfg, parent, header), "%s block %d", network.name, chain[i].number)

				if !network.cfg.Bor.IsLisovo(header.Number) {
					require.Equal(t, header.BaseFee, CalcBaseFee(network.cfg, parent), "%s block %d", network.name, chain[i].number)
				}
			}
		}
	}
}
