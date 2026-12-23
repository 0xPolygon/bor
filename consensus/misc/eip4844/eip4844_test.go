// Copyright 2023 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package eip4844

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

func TestCalcExcessBlobGas(t *testing.T) {
	var (
		config = &params.ChainConfig{
			LondonBlock: big.NewInt(0),
			CancunBlock: big.NewInt(0),
			BlobScheduleConfig: &params.BlobScheduleConfig{
				Cancun: &params.BlobConfig{
					Target:         3,
					Max:            6,
					UpdateFraction: 3338477,
				},
			},
		}
		targetBlobs   = config.BlobScheduleConfig.Cancun.Target
		targetBlobGas = uint64(targetBlobs) * params.BlobTxBlobGasPerBlob
	)

	var tests = []struct {
		excess uint64
		blobs  int
		want   uint64
	}{
		// The excess blob gas should not increase from zero if the used blob
		// slots are below - or equal - to the target.
		{0, 0, 0},
		{0, 1, 0},
		{0, targetBlobs, 0},

		// If the target blob gas is exceeded, the excessBlobGas should increase
		// by however much it was overshot
		{0, targetBlobs + 1, params.BlobTxBlobGasPerBlob},
		{1, targetBlobs + 1, params.BlobTxBlobGasPerBlob + 1},
		{1, targetBlobs + 2, 2*params.BlobTxBlobGasPerBlob + 1},

		// The excess blob gas should decrease by however much the target was
		// under-shot, capped at zero.
		{targetBlobGas, targetBlobs, targetBlobGas},
		{targetBlobGas, targetBlobs - 1, targetBlobGas - params.BlobTxBlobGasPerBlob},
		{targetBlobGas, targetBlobs - 2, targetBlobGas - (2 * params.BlobTxBlobGasPerBlob)},
		{params.BlobTxBlobGasPerBlob - 1, targetBlobs - 1, 0},
	}
	for i, tt := range tests {
		blobGasUsed := uint64(tt.blobs) * params.BlobTxBlobGasPerBlob
		header := &types.Header{
			Number:        big.NewInt(0),
			ExcessBlobGas: &tt.excess,
			BlobGasUsed:   &blobGasUsed,
		}
		result := CalcExcessBlobGas(config, header, uint64(0))
		if result != tt.want {
			t.Errorf("test %d: excess blob gas mismatch: have %v, want %v", i, result, tt.want)
		}
	}
}

func TestCalcBlobFee(t *testing.T) {
	t.Parallel()

	tests := []struct {
		excessBlobGas uint64
		blobfee       int64
	}{
		{0, 1},
		{2314057, 1},
		{2314058, 2},
		{10 * 1024 * 1024, 23},
	}
	for i, tt := range tests {
		config := &params.ChainConfig{LondonBlock: big.NewInt(0), CancunBlock: big.NewInt(0), BlobScheduleConfig: params.DefaultBlobSchedule}
		header := &types.Header{Number: big.NewInt(1), ExcessBlobGas: &tt.excessBlobGas}
		have := CalcBlobFee(config, header)
		if have.Int64() != tt.blobfee {
			t.Errorf("test %d: blobfee mismatch: have %v want %v", i, have, tt.blobfee)
		}
	}
}

func TestCalcBlobFeePostOsaka(t *testing.T) {
	zero := big.NewInt(0)

	tests := []struct {
		excessBlobGas uint64
		blobGasUsed   uint64
		blobfee       uint64
		basefee       uint64
		parenttime    uint64
		headertime    uint64
	}{
		{5149252, 1310720, 5673540, 30, 1754904516, 1754904528},
		{19251039, 2490368, 20954975, 50, 1755033204, 1755033216},
	}
	for i, tt := range tests {
		config := &params.ChainConfig{
			LondonBlock: big.NewInt(0),
			CancunBlock: zero,
			PragueBlock: zero,
			OsakaBlock:  zero,
			BlobScheduleConfig: &params.BlobScheduleConfig{
				Cancun: params.DefaultCancunBlobConfig,
				Prague: params.DefaultPragueBlobConfig,
				Osaka:  params.DefaultOsakaBlobConfig,
			}}
		parent := &types.Header{
			Number:        big.NewInt(0),
			ExcessBlobGas: &tt.excessBlobGas,
			BlobGasUsed:   &tt.blobGasUsed,
			BaseFee:       big.NewInt(int64(tt.basefee)),
			Time:          tt.parenttime,
		}
		have := CalcExcessBlobGas(config, parent, tt.headertime)
		if have != tt.blobfee {
			t.Errorf("test %d: blobfee mismatch: have %v want %v", i, have, tt.blobfee)
		}
	}
}

func TestFakeExponential(t *testing.T) {
	t.Parallel()

	tests := []struct {
		factor      int64
		numerator   int64
		denominator int64
		want        int64
	}{
		// When numerator == 0 the return value should always equal the value of factor
		{1, 0, 1, 1},
		{38493, 0, 1000, 38493},
		{0, 1234, 2345, 0}, // should be 0
		{1, 2, 1, 6},       // approximate 7.389
		{1, 4, 2, 6},
		{1, 3, 1, 16}, // approximate 20.09
		{1, 6, 2, 18},
		{1, 4, 1, 49}, // approximate 54.60
		{1, 8, 2, 50},
		{10, 8, 2, 542}, // approximate 540.598
		{11, 8, 2, 596}, // approximate 600.58
		{1, 5, 1, 136},  // approximate 148.4
		{1, 5, 2, 11},   // approximate 12.18
		{2, 5, 2, 23},   // approximate 24.36
		{1, 50000000, 2225652, 5709098764},
	}
	for i, tt := range tests {
		f, n, d := big.NewInt(tt.factor), big.NewInt(tt.numerator), big.NewInt(tt.denominator)
		original := fmt.Sprintf("%d %d %d", f, n, d)
		have := fakeExponential(f, n, d)

		if have.Int64() != tt.want {
			t.Errorf("test %d: fake exponential mismatch: have %v want %v", i, have, tt.want)
		}

		later := fmt.Sprintf("%d %d %d", f, n, d)

		if original != later {
			t.Errorf("test %d: fake exponential modified arguments: have\n%v\nwant\n%v", i, later, original)
		}
	}
}

func TestCalcExcessBlobGasEIP7918(t *testing.T) {
	t.Skip("bor: not relevant")
	var (
		cfg           = params.MergedTestChainConfig
		targetBlobs   = cfg.BlobScheduleConfig.Osaka.Target
		blobGasTarget = uint64(targetBlobs) * params.BlobTxBlobGasPerBlob
	)

	makeHeader := func(parentExcess, parentBaseFee uint64, blobsUsed int) *types.Header {
		blobGasUsed := uint64(blobsUsed) * params.BlobTxBlobGasPerBlob
		return &types.Header{
			BaseFee:       big.NewInt(int64(parentBaseFee)),
			ExcessBlobGas: &parentExcess,
			BlobGasUsed:   &blobGasUsed,
		}
	}

	tests := []struct {
		name          string
		header        *types.Header
		wantExcessGas uint64
	}{
		{
			name:          "BelowReservePrice",
			header:        makeHeader(0, 1_000_000_000, targetBlobs),
			wantExcessGas: blobGasTarget * 3 / 9,
		},
		{
			name:          "AboveReservePrice",
			header:        makeHeader(0, 1, targetBlobs),
			wantExcessGas: 0,
		},
	}
	for _, tc := range tests {
		got := CalcExcessBlobGas(cfg, tc.header, cfg.CancunBlock.Uint64())
		if got != tc.wantExcessGas {
			t.Fatalf("%s: excess-blob-gas mismatch – have %d, want %d",
				tc.name, got, tc.wantExcessGas)
		}
	}
}

func TestBlobScheduleFollowsBlockNumber(t *testing.T) {
	cfg := *params.BorMainnetChainConfig
	cfg.BlobScheduleConfig = params.DefaultBlobSchedule
	if err := cfg.CheckConfigForkOrder(); err != nil {
		t.Fatal(err)
	}
	cancun, prague := cfg.CancunBlock.Uint64(), cfg.PragueBlock.Uint64()

	tests := []struct {
		name   string
		number uint64
		want   *params.BlobConfig
	}{
		{"london", cfg.LondonBlock.Uint64(), nil},
		{"before cancun", cancun - 1, nil},
		{"cancun", cancun, params.DefaultCancunBlobConfig},
		{"before prague", prague - 1, params.DefaultCancunBlobConfig},
		{"prague", prague, params.DefaultPragueBlobConfig},
		{"after prague", prague + 1, params.DefaultPragueBlobConfig},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantMax := 0
			if tt.want != nil {
				wantMax = tt.want.Max
			}
			if got := MaxBlobsPerBlock(&cfg, tt.number); got != wantMax {
				t.Fatalf("max blobs: have %d, want %d", got, wantMax)
			}

			excess := uint64(10 * 1024 * 1024)
			header := &types.Header{Number: new(big.Int).SetUint64(tt.number), ExcessBlobGas: &excess}
			if tt.want == nil {
				defer func() {
					if recover() == nil {
						t.Fatal("expected CalcBlobFee to panic before cancun")
					}
				}()
				CalcBlobFee(&cfg, header)
				return
			}
			fee := CalcBlobFee(&cfg, header)
			want := fakeExponential(minBlobGasPrice, new(big.Int).SetUint64(excess), new(big.Int).SetUint64(tt.want.UpdateFraction))
			if fee.Cmp(want) != 0 {
				t.Fatalf("blob fee: have %v, want %v", fee, want)
			}
		})
	}
}

func TestCalcExcessBlobGasUsesHeadNumber(t *testing.T) {
	cfg := *params.BorMainnetChainConfig
	cfg.BlobScheduleConfig = params.DefaultBlobSchedule
	used := uint64(params.DefaultPragueBlobConfig.Max) * params.BlobTxBlobGasPerBlob

	tests := []struct {
		name   string
		parent uint64
		target int
	}{
		{"parent before cancun", cfg.CancunBlock.Uint64() - 1, params.DefaultCancunBlobConfig.Target},
		{"parent before prague", cfg.PragueBlock.Uint64() - 1, params.DefaultPragueBlobConfig.Target},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			excess := uint64(0)
			parent := &types.Header{Number: new(big.Int).SetUint64(tt.parent), ExcessBlobGas: &excess, BlobGasUsed: &used}
			want := used - uint64(tt.target)*params.BlobTxBlobGasPerBlob
			if got := CalcExcessBlobGas(&cfg, parent, 0); got != want {
				t.Fatalf("have %d, want %d", got, want)
			}
		})
	}
}

func TestNoBlobScheduleIsInert(t *testing.T) {
	for _, cfg := range []*params.ChainConfig{params.BorMainnetChainConfig, params.AmoyChainConfig} {
		for _, n := range []uint64{0, cfg.CancunBlock.Uint64(), cfg.PragueBlock.Uint64() + 1} {
			if got := MaxBlobsPerBlock(cfg, n); got != 0 {
				t.Fatalf("chain %v block %d: max blobs %d, want 0", cfg.ChainID, n, got)
			}
			parent := &types.Header{Number: new(big.Int).SetUint64(n)}
			if got := CalcExcessBlobGas(cfg, parent, 0); got != 0 {
				t.Fatalf("chain %v block %d: excess %d, want 0", cfg.ChainID, n, got)
			}
		}
	}
}
