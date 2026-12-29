// Copyright 2017 The go-ethereum Authors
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

package params

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"gotest.tools/assert"

	"github.com/ethereum/go-ethereum/common"
)

func TestCheckCompatible(t *testing.T) {
	type test struct {
		stored, new   *ChainConfig
		headBlock     uint64
		headTimestamp uint64
		wantErr       *ConfigCompatError
	}

	tests := []test{
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 0, headTimestamp: 0, wantErr: nil},
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 0, headTimestamp: uint64(time.Now().Unix()), wantErr: nil},
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 100, wantErr: nil},
		{
			stored:    &ChainConfig{EIP150Block: big.NewInt(10)},
			new:       &ChainConfig{EIP150Block: big.NewInt(20)},
			headBlock: 9,
			wantErr:   nil,
		},
		{
			stored:    AllEthashProtocolChanges,
			new:       &ChainConfig{HomesteadBlock: nil},
			headBlock: 3,
			wantErr: &ConfigCompatError{
				What:          "Homestead fork block",
				StoredBlock:   big.NewInt(0),
				NewBlock:      nil,
				RewindToBlock: 0,
			},
		},
		{
			stored:    AllEthashProtocolChanges,
			new:       &ChainConfig{HomesteadBlock: big.NewInt(1)},
			headBlock: 3,
			wantErr: &ConfigCompatError{
				What:          "Homestead fork block",
				StoredBlock:   big.NewInt(0),
				NewBlock:      big.NewInt(1),
				RewindToBlock: 0,
			},
		},
		{
			stored:    &ChainConfig{HomesteadBlock: big.NewInt(30), EIP150Block: big.NewInt(10)},
			new:       &ChainConfig{HomesteadBlock: big.NewInt(25), EIP150Block: big.NewInt(20)},
			headBlock: 25,
			wantErr: &ConfigCompatError{
				What:          "EIP150 fork block",
				StoredBlock:   big.NewInt(10),
				NewBlock:      big.NewInt(20),
				RewindToBlock: 9,
			},
		},
		{
			stored:    &ChainConfig{ConstantinopleBlock: big.NewInt(30)},
			new:       &ChainConfig{ConstantinopleBlock: big.NewInt(30), PetersburgBlock: big.NewInt(30)},
			headBlock: 40,
			wantErr:   nil,
		},
		{
			stored:    &ChainConfig{ConstantinopleBlock: big.NewInt(30)},
			new:       &ChainConfig{ConstantinopleBlock: big.NewInt(30), PetersburgBlock: big.NewInt(31)},
			headBlock: 40,
			wantErr: &ConfigCompatError{
				What:          "Petersburg fork block",
				StoredBlock:   nil,
				NewBlock:      big.NewInt(31),
				RewindToBlock: 30,
			},
		},
		{
			stored:        &ChainConfig{ShanghaiBlock: big.NewInt(30)},
			new:           &ChainConfig{ShanghaiBlock: big.NewInt(30)},
			headTimestamp: 9,
			wantErr:       nil,
		},
	}

	for _, test := range tests {
		err := test.stored.CheckCompatible(test.new, test.headBlock, test.headTimestamp)
		if !reflect.DeepEqual(err, test.wantErr) {
			t.Errorf("error mismatch:\nstored: %v\nnew: %v\nheadBlock: %v\nheadTimestamp: %v\nerr: %v\nwant: %v", test.stored, test.new, test.headBlock, test.headTimestamp, err, test.wantErr)
		}
	}
}

func TestConfigRules(t *testing.T) {
	t.Parallel()

	c := &ChainConfig{
		LondonBlock:   new(big.Int),
		ShanghaiBlock: big.NewInt(10),
		CancunBlock:   big.NewInt(20),
		PragueBlock:   big.NewInt(30),
		VerkleBlock:   big.NewInt(40),
	}

	block := new(big.Int)

	if r := c.Rules(block, true, 0); r.IsShanghai {
		t.Errorf("expected %v to not be shanghai", 0)
	}

	block.SetInt64(10)

	if r := c.Rules(block, true, 0); !r.IsShanghai {
		t.Errorf("expected %v to be shanghai", 10)
	}

	block.SetInt64(20)

	if r := c.Rules(block, true, 0); !r.IsCancun {
		t.Errorf("expected %v to be cancun", 20)
	}

	block.SetInt64(30)

	if r := c.Rules(block, true, 0); !r.IsPrague {
		t.Errorf("expected %v to be prague", 30)
	}

	block = block.SetInt64(math.MaxInt64)

	if r := c.Rules(block, true, 0); !r.IsShanghai {
		t.Errorf("expected %v to be shanghai", 0)
	}
}

func TestBorKeyValueConfigHelper(t *testing.T) {
	t.Parallel()

	backupMultiplier := map[string]uint64{
		"0":        2,
		"25275000": 5,
		"29638656": 2,
	}
	assert.Equal(t, borKeyValueConfigHelper(backupMultiplier, 0), uint64(2))
	assert.Equal(t, borKeyValueConfigHelper(backupMultiplier, 1), uint64(2))
	assert.Equal(t, borKeyValueConfigHelper(backupMultiplier, 25275000-1), uint64(2))
	assert.Equal(t, borKeyValueConfigHelper(backupMultiplier, 25275000), uint64(5))
	assert.Equal(t, borKeyValueConfigHelper(backupMultiplier, 25275000+1), uint64(5))
	assert.Equal(t, borKeyValueConfigHelper(backupMultiplier, 29638656-1), uint64(5))
	assert.Equal(t, borKeyValueConfigHelper(backupMultiplier, 29638656), uint64(2))
	assert.Equal(t, borKeyValueConfigHelper(backupMultiplier, 29638656+1), uint64(2))

	config := map[string]uint64{
		"0":         1,
		"90000000":  2,
		"100000000": 3,
	}
	assert.Equal(t, borKeyValueConfigHelper(config, 0), uint64(1))
	assert.Equal(t, borKeyValueConfigHelper(config, 1), uint64(1))
	assert.Equal(t, borKeyValueConfigHelper(config, 90000000-1), uint64(1))
	assert.Equal(t, borKeyValueConfigHelper(config, 90000000), uint64(2))
	assert.Equal(t, borKeyValueConfigHelper(config, 90000000+1), uint64(2))
	assert.Equal(t, borKeyValueConfigHelper(config, 100000000-1), uint64(2))
	assert.Equal(t, borKeyValueConfigHelper(config, 100000000), uint64(3))
	assert.Equal(t, borKeyValueConfigHelper(config, 100000000+1), uint64(3))

	burntContract := map[string]string{
		"22640000": "0x70bcA57F4579f58670aB2d18Ef16e02C17553C38",
		"41824608": "0x617b94CCCC2511808A3C9478ebb96f455CF167aA",
	}
	assert.Equal(t, borKeyValueConfigHelper(burntContract, 22640000), "0x70bcA57F4579f58670aB2d18Ef16e02C17553C38")
	assert.Equal(t, borKeyValueConfigHelper(burntContract, 22640000+1), "0x70bcA57F4579f58670aB2d18Ef16e02C17553C38")
	assert.Equal(t, borKeyValueConfigHelper(burntContract, 41824608-1), "0x70bcA57F4579f58670aB2d18Ef16e02C17553C38")
	assert.Equal(t, borKeyValueConfigHelper(burntContract, 41824608), "0x617b94CCCC2511808A3C9478ebb96f455CF167aA")
	assert.Equal(t, borKeyValueConfigHelper(burntContract, 41824608+1), "0x617b94CCCC2511808A3C9478ebb96f455CF167aA")
}

func TestDescriptionValenciaBanner(t *testing.T) {
	t.Parallel()

	scheduled := &ChainConfig{ChainID: big.NewInt(1), Bor: &BorConfig{ValenciaBlock: big.NewInt(100)}}
	if got := scheduled.Description(); !strings.Contains(got, "Valencia:") {
		t.Errorf("expected Valencia banner when ValenciaBlock is set, got:\n%s", got)
	}

	unset := &ChainConfig{ChainID: big.NewInt(1), Bor: &BorConfig{}}
	if got := unset.Description(); strings.Contains(got, "Valencia:") {
		t.Errorf("did not expect Valencia banner when ValenciaBlock is nil, got:\n%s", got)
	}
}

func TestIsValencia(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		fork   *big.Int
		number int64
		want   bool
	}{
		{"unset fork never active", nil, 0, false},
		{"unset fork never active at height", nil, 1_000_000, false},
		{"genesis activation at 0", big.NewInt(0), 0, true},
		{"genesis activation above 0", big.NewInt(0), 1, true},
		{"scheduled fork before activation", big.NewInt(100), 99, false},
		{"scheduled fork at activation", big.NewInt(100), 100, true},
		{"scheduled fork after activation", big.NewInt(100), 101, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &BorConfig{ValenciaBlock: tt.fork}
			assert.Equal(t, c.IsValencia(big.NewInt(tt.number)), tt.want)
		})
	}
}

// TestIsAustin covers nil, genesis, and scheduled activation boundaries.
func TestIsAustin(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		fork   *big.Int
		number int64
		want   bool
	}{
		{"unset fork never active", nil, 0, false},
		{"unset fork never active at height", nil, 1_000_000, false},
		{"genesis activation at 0", big.NewInt(0), 0, true},
		{"genesis activation above 0", big.NewInt(0), 1, true},
		{"scheduled fork before activation", big.NewInt(100), 99, false},
		{"scheduled fork at activation", big.NewInt(100), 100, true},
		{"scheduled fork after activation", big.NewInt(100), 101, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &BorConfig{AustinBlock: tt.fork}
			assert.Equal(t, c.IsAustin(big.NewInt(tt.number)), tt.want)
		})
	}
}

func TestIsHampi(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		fork   *big.Int
		number int64
		want   bool
	}{
		{"unset fork never active", nil, 0, false},
		{"unset fork never active at height", nil, 1_000_000, false},
		{"genesis activation at 0", big.NewInt(0), 0, true},
		{"genesis activation above 0", big.NewInt(0), 1, true},
		{"scheduled fork before activation", big.NewInt(100), 99, false},
		{"scheduled fork at activation", big.NewInt(100), 100, true},
		{"scheduled fork after activation", big.NewInt(100), 101, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &BorConfig{HampiBlock: tt.fork}
			assert.Equal(t, c.IsHampi(big.NewInt(tt.number)), tt.want)
		})
	}
}

func TestOverrideStateSyncRecordsInRange(t *testing.T) {
	t.Parallel()

	// Test cases for GetOverrideStateSyncRecord method
	tests := []struct {
		name          string
		config        *BorConfig
		blockNumber   uint64
		expectedValue int
		expectedFound bool
		description   string
	}{
		{
			name: "Empty configuration",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{},
			},
			blockNumber:   100,
			expectedValue: 0,
			expectedFound: false,
			description:   "Should return 0, false when no ranges are configured",
		},
		{
			name: "Single range - block within range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
				},
			},
			blockNumber:   150,
			expectedValue: 5,
			expectedFound: true,
			description:   "Should return configured value when block is within range",
		},
		{
			name: "Single range - block at start boundary",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
				},
			},
			blockNumber:   100,
			expectedValue: 5,
			expectedFound: true,
			description:   "Should return configured value when block is at start boundary",
		},
		{
			name: "Single range - block at end boundary",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
				},
			},
			blockNumber:   200,
			expectedValue: 5,
			expectedFound: true,
			description:   "Should return configured value when block is at end boundary",
		},
		{
			name: "Single range - block before range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
				},
			},
			blockNumber:   50,
			expectedValue: 0,
			expectedFound: false,
			description:   "Should return 0, false when block is before range",
		},
		{
			name: "Single range - block after range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
				},
			},
			blockNumber:   250,
			expectedValue: 0,
			expectedFound: false,
			description:   "Should return 0, false when block is after range",
		},
		{
			name: "Multiple ranges - block in first range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
					{StartBlock: 300, EndBlock: 400, Value: 10},
					{StartBlock: 500, EndBlock: 600, Value: 15},
				},
			},
			blockNumber:   150,
			expectedValue: 5,
			expectedFound: true,
			description:   "Should return value from first range when block is in first range",
		},
		{
			name: "Multiple ranges - block in second range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
					{StartBlock: 300, EndBlock: 400, Value: 10},
					{StartBlock: 500, EndBlock: 600, Value: 15},
				},
			},
			blockNumber:   350,
			expectedValue: 10,
			expectedFound: true,
			description:   "Should return value from second range when block is in second range",
		},
		{
			name: "Multiple ranges - block in third range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
					{StartBlock: 300, EndBlock: 400, Value: 10},
					{StartBlock: 500, EndBlock: 600, Value: 15},
				},
			},
			blockNumber:   550,
			expectedValue: 15,
			expectedFound: true,
			description:   "Should return value from third range when block is in third range",
		},
		{
			name: "Multiple ranges - block between ranges",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 5},
					{StartBlock: 300, EndBlock: 400, Value: 10},
					{StartBlock: 500, EndBlock: 600, Value: 15},
				},
			},
			blockNumber:   250,
			expectedValue: 0,
			expectedFound: false,
			description:   "Should return 0, false when block is between ranges",
		},
		{
			name: "Overlapping ranges - should return first match",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 300, Value: 5},
					{StartBlock: 200, EndBlock: 400, Value: 10},
				},
			},
			blockNumber:   250,
			expectedValue: 5,
			expectedFound: true,
			description:   "Should return value from first matching range when ranges overlap",
		},
		{
			name: "Zero value range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: 0},
				},
			},
			blockNumber:   150,
			expectedValue: 0,
			expectedFound: true,
			description:   "Should return 0, true when range value is 0",
		},
		{
			name: "Negative value range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 200, Value: -5},
				},
			},
			blockNumber:   150,
			expectedValue: -5,
			expectedFound: true,
			description:   "Should return negative value when range value is negative",
		},
		{
			name: "Single block range",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 100, EndBlock: 100, Value: 5},
				},
			},
			blockNumber:   100,
			expectedValue: 5,
			expectedFound: true,
			description:   "Should work correctly with single block range",
		},
		{
			name: "Large block numbers",
			config: &BorConfig{
				OverrideStateSyncRecordsInRange: []BlockRangeOverride{
					{StartBlock: 1000000, EndBlock: 2000000, Value: 25},
				},
			},
			blockNumber:   1500000,
			expectedValue: 25,
			expectedFound: true,
			description:   "Should work correctly with large block numbers",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, found := tt.config.GetOverrideStateSyncRecord(tt.blockNumber)

			if value != tt.expectedValue {
				t.Errorf("GetOverrideStateSyncRecord(%d) returned value = %d, want %d",
					tt.blockNumber, value, tt.expectedValue)
			}

			if found != tt.expectedFound {
				t.Errorf("GetOverrideStateSyncRecord(%d) returned found = %v, want %v",
					tt.blockNumber, found, tt.expectedFound)
			}
		})
	}
}

func TestBlockRangeOverrideStruct(t *testing.T) {
	t.Parallel()

	// Test BlockRangeOverride struct creation and field access
	override := BlockRangeOverride{
		StartBlock: 100,
		EndBlock:   200,
		Value:      5,
	}

	if override.StartBlock != 100 {
		t.Errorf("Expected StartBlock to be 100, got %d", override.StartBlock)
	}

	if override.EndBlock != 200 {
		t.Errorf("Expected EndBlock to be 200, got %d", override.EndBlock)
	}

	if override.Value != 5 {
		t.Errorf("Expected Value to be 5, got %d", override.Value)
	}

	// Test edge case where StartBlock equals EndBlock
	singleBlockOverride := BlockRangeOverride{
		StartBlock: 100,
		EndBlock:   100,
		Value:      10,
	}

	if singleBlockOverride.StartBlock != singleBlockOverride.EndBlock {
		t.Errorf("Expected StartBlock and EndBlock to be equal for single block range")
	}
}

func TestOverrideStateSyncRecordsInRangeIntegration(t *testing.T) {
	t.Parallel()

	// Test integration with actual BorConfig usage
	borConfig := &BorConfig{
		OverrideStateSyncRecordsInRange: []BlockRangeOverride{
			{StartBlock: 1000, EndBlock: 2000, Value: 3},
			{StartBlock: 3000, EndBlock: 4000, Value: 7},
			{StartBlock: 5000, EndBlock: 6000, Value: 0},
		},
	}

	// Test various scenarios
	testCases := []struct {
		blockNumber   uint64
		expectedValue int
		expectedFound bool
	}{
		{500, 0, false},  // Before all ranges
		{1000, 3, true},  // At start of first range
		{1500, 3, true},  // Middle of first range
		{2000, 3, true},  // At end of first range
		{2500, 0, false}, // Between ranges
		{3000, 7, true},  // At start of second range
		{3500, 7, true},  // Middle of second range
		{4000, 7, true},  // At end of second range
		{4500, 0, false}, // Between ranges
		{5000, 0, true},  // At start of third range (value is 0)
		{5500, 0, true},  // Middle of third range (value is 0)
		{6000, 0, true},  // At end of third range (value is 0)
		{6500, 0, false}, // After all ranges
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("Block_%d", tc.blockNumber), func(t *testing.T) {
			value, found := borConfig.GetOverrideStateSyncRecord(tc.blockNumber)

			if value != tc.expectedValue {
				t.Errorf("Block %d: expected value %d, got %d",
					tc.blockNumber, tc.expectedValue, value)
			}

			if found != tc.expectedFound {
				t.Errorf("Block %d: expected found %v, got %v",
					tc.blockNumber, tc.expectedFound, found)
			}
		})
	}
}

func TestOverrideStateSyncRecordsInRangeExample(t *testing.T) {
	t.Parallel()

	// Example: Configure state sync record overrides for specific block ranges
	// This simulates a real-world scenario where you want to limit state sync records
	// for certain block ranges to control gas usage or processing time
	borConfig := &BorConfig{
		OverrideStateSyncRecordsInRange: []BlockRangeOverride{
			// Limit to 5 state sync records for blocks 1000-2000
			{StartBlock: 1000, EndBlock: 2000, Value: 5},
			// Disable state sync records for blocks 3000-4000 (maintenance period)
			{StartBlock: 3000, EndBlock: 4000, Value: 0},
			// Allow up to 10 state sync records for blocks 5000-6000
			{StartBlock: 5000, EndBlock: 6000, Value: 10},
			// Normal operation resumes after block 6000 (no override)
		},
	}

	// Test the configuration
	testCases := []struct {
		blockNumber   uint64
		expectedValue int
		expectedFound bool
		scenario      string
	}{
		{500, 0, false, "Before any overrides - normal operation"},
		{1000, 5, true, "Start of first override range - limit to 5 records"},
		{1500, 5, true, "Middle of first override range - limit to 5 records"},
		{2000, 5, true, "End of first override range - limit to 5 records"},
		{2500, 0, false, "Between ranges - normal operation"},
		{3000, 0, true, "Start of maintenance period - no state sync records"},
		{3500, 0, true, "Middle of maintenance period - no state sync records"},
		{4000, 0, true, "End of maintenance period - no state sync records"},
		{4500, 0, false, "Between ranges - normal operation"},
		{5000, 10, true, "Start of high-capacity range - allow up to 10 records"},
		{5500, 10, true, "Middle of high-capacity range - allow up to 10 records"},
		{6000, 10, true, "End of high-capacity range - allow up to 10 records"},
		{6500, 0, false, "After all overrides - normal operation"},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("Block_%d_%s", tc.blockNumber, tc.scenario), func(t *testing.T) {
			value, found := borConfig.GetOverrideStateSyncRecord(tc.blockNumber)

			if value != tc.expectedValue {
				t.Errorf("Block %d (%s): expected value %d, got %d",
					tc.blockNumber, tc.scenario, tc.expectedValue, value)
			}

			if found != tc.expectedFound {
				t.Errorf("Block %d (%s): expected found %v, got %v",
					tc.blockNumber, tc.scenario, tc.expectedFound, found)
			}
		})
	}

	// Demonstrate how this would be used in practice
	t.Run("Practical Usage Example", func(t *testing.T) {
		// Simulate processing a block and checking for overrides
		blockNumber := uint64(1500)
		overrideValue, hasOverride := borConfig.GetOverrideStateSyncRecord(blockNumber)

		if !hasOverride {
			t.Fatal("Expected to find override for block 1500")
		}

		if overrideValue != 5 {
			t.Fatalf("Expected override value 5, got %d", overrideValue)
		}

		// In practice, this value would be used to limit the number of state sync records
		// processed for this block, e.g.:
		// eventRecords = eventRecords[:overrideValue]
		t.Logf("Block %d: Processing maximum %d state sync records due to override",
			blockNumber, overrideValue)
	})
}

func TestCalculateCoinbase(t *testing.T) {
	t.Parallel()

	// Test case 1: Nil coinbase configuration
	t.Run("Nil coinbase configuration", func(t *testing.T) {
		config := &BorConfig{}

		result := config.CalculateCoinbase(100)
		expected := "0x0000000000000000000000000000000000000000"

		if result != expected {
			t.Errorf("Expected %s, got %s", expected, result)
		}
	})

	// Test case 4: Multiple coinbase addresses with block transitions
	t.Run("Multiple coinbase addresses", func(t *testing.T) {
		config := &BorConfig{
			Coinbase: map[string]string{
				"0":     "0x1111111111111111111111111111111111111111",
				"1000":  "0x2222222222222222222222222222222222222222",
				"5000":  "0x3333333333333333333333333333333333333333",
				"10000": "0x4444444444444444444444444444444444444444",
			},
		}

		testCases := []struct {
			blockNumber uint64
			expected    string
			description string
		}{
			{0, "0x1111111111111111111111111111111111111111", "At genesis block"},
			{500, "0x1111111111111111111111111111111111111111", "Before first transition"},
			{999, "0x1111111111111111111111111111111111111111", "Just before first transition"},
			{1000, "0x2222222222222222222222222222222222222222", "At first transition"},
			{1001, "0x2222222222222222222222222222222222222222", "Just after first transition"},
			{3000, "0x2222222222222222222222222222222222222222", "Between first and second transition"},
			{4999, "0x2222222222222222222222222222222222222222", "Just before second transition"},
			{5000, "0x3333333333333333333333333333333333333333", "At second transition"},
			{7500, "0x3333333333333333333333333333333333333333", "Between second and third transition"},
			{9999, "0x3333333333333333333333333333333333333333", "Just before third transition"},
			{10000, "0x4444444444444444444444444444444444444444", "At third transition"},
			{15000, "0x4444444444444444444444444444444444444444", "After final transition"},
			{999999, "0x4444444444444444444444444444444444444444", "Far beyond final transition"},
		}

		for _, tc := range testCases {
			result := config.CalculateCoinbase(tc.blockNumber)
			if result != tc.expected {
				t.Errorf("Block %d (%s): expected %s, got %s",
					tc.blockNumber, tc.description, tc.expected, result)
			}
		}
	})
}

// TestBlockAlloc_NoPrecisionLoss makes sure that
// the current BlockAlloc balances (updated at Oct 22, 2025) fit in 256 bits
// and do not change numerically when moving from Uint64() to MustFromBig.
func TestBlockAlloc_NoPrecisionLoss(t *testing.T) {
	blockAllocs := currentBlockAllocs()
	maxU64 := new(big.Int).SetUint64(^uint64(0))

	for network, baBlock := range blockAllocs {
		for blockNum, alloc := range baBlock {
			for addr, account := range alloc {
				acct, ok := account.(map[string]interface{})
				if !ok {
					t.Fatalf("[%s @ %s] addr %s: unexpected account type %T", network, blockNum, addr, account)
				}
				rawBal, ok := acct["balance"]
				if !ok {
					t.Fatalf("[%s @ %s] addr %s: missing balance", network, blockNum, addr)
				}
				bal, err := parseBalance(rawBal)
				if err != nil {
					t.Fatalf("[%s @ %s] addr %s: parse balance error: %v", network, blockNum, addr, err)
				}
				// 256-bit fit check
				if bal.BitLen() > 256 {
					t.Fatalf("[%s @ %s] addr %s: balance bitlen=%d exceeds 256 bits",
						network, blockNum, addr, bal.BitLen())
				}
				// Compare NewInt(bal.Uint64()) and uint256.FromBig(bal)
				oldValue := uint256.NewInt(bal.Uint64())
				newValue, overflow := uint256.FromBig(bal)
				if overflow {
					t.Fatalf("[%s @ %s] addr %s: overflow converting to uint256", network, blockNum, addr)
				}
				if newValue.Cmp(oldValue) != 0 {
					// bock alloc balance truncated (bal > MaxUint64)
					t.Fatalf("[%s @ %s] addr %s: precision loss (balance %s > MaxUint64)",
						network, blockNum, addr, bal.String())
				}
				// same numeric conditions
				if bal.Cmp(maxU64) > 0 {
					t.Fatalf("[%s @ %s] addr %s: balance %s > MaxUint64 (would truncate)",
						network, blockNum, addr, bal.String())
				}
			}
		}
	}
}

// parseBalance converts a 0x-value from blockAlloc's balance into *big.Int.
func parseBalance(v interface{}) (*big.Int, error) {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil, fmt.Errorf("empty balance string")
		}
		z := new(big.Int)
		if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
			if _, ok := z.SetString(s[2:], 16); !ok {
				return nil, fmt.Errorf("invalid hex balance: %q", s)
			}
			return z, nil
		} else {
			return nil, fmt.Errorf("unsupported balance type %T (%v)", v, v)
		}
	default:
		return nil, fmt.Errorf("unsupported balance type %T (%v)", v, v)
	}
}

// currentBlockAllocs returns the allocs pasted from config.go.
func currentBlockAllocs() map[string]map[string]map[string]interface{} {
	return map[string]map[string]map[string]interface{}{
		// Mumbai
		"mumbai": {
			"22244000": {
				"0000000000000000000000000000000000001010": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
			},
			"41874000": {
				"0x0000000000000000000000000000000000001001": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
			},
		},
		// Amoy
		"amoy": {
			"11865856": {
				"0000000000000000000000000000000000001001": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
				"0000000000000000000000000000000000001010": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
				"360ad4f9a9A8EFe9A8DCB5f461c4Cc1047E1Dcf9": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
			},
			"12121856": {
				"360ad4f9a9A8EFe9A8DCB5f461c4Cc1047E1Dcf9": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
			},
		},
		// Mainnet
		"mainnet": {
			"22156660": {
				"0000000000000000000000000000000000001010": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
			},
			"50523000": {
				"0x0000000000000000000000000000000000001001": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
			},
			"62278656": {
				"0000000000000000000000000000000000001001": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
				"0000000000000000000000000000000000001010": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
				"0d500B1d8E8eF31E21C99d1Db9A6444d3ADf1270": map[string]interface{}{
					"balance": "0x0",
					"code":    "...",
				},
			},
		},
	}
}

func TestGetTargetGasPercentage(t *testing.T) {
	t.Parallel()

	t.Run("Pre-Dandeli block returns 0", func(t *testing.T) {
		config := &BorConfig{
			DandeliBlock: big.NewInt(1000),
		}

		// Test before Dandeli fork
		result := config.GetTargetGasPercentage(big.NewInt(500))
		if result != 0 {
			t.Errorf("Pre-Dandeli: expected 0, got %d", result)
		}

		result = config.GetTargetGasPercentage(big.NewInt(999))
		if result != 0 {
			t.Errorf("Pre-Dandeli (block 999): expected 0, got %d", result)
		}
	})

	t.Run("Post-Dandeli with nil TargetGasPercentage returns default", func(t *testing.T) {
		config := &BorConfig{
			DandeliBlock:        big.NewInt(1000),
			TargetGasPercentage: nil,
		}

		result := config.GetTargetGasPercentage(big.NewInt(1000))
		if result != TargetGasPercentagePostDandeli {
			t.Errorf("Post-Dandeli with nil: expected %d, got %d", TargetGasPercentagePostDandeli, result)
		}

		result = config.GetTargetGasPercentage(big.NewInt(2000))
		if result != TargetGasPercentagePostDandeli {
			t.Errorf("Post-Dandeli with nil (block 2000): expected %d, got %d", TargetGasPercentagePostDandeli, result)
		}
	})

	t.Run("Post-Lisovo with valid custom values", func(t *testing.T) {
		testCases := []struct {
			customValue uint64
			description string
		}{
			{1, "minimum valid value"},
			{50, "mid-range value"},
			{100, "maximum valid value"},
			{65, "default value"},
		}

		for _, tc := range testCases {
			t.Run(tc.description, func(t *testing.T) {
				val := tc.customValue
				config := &BorConfig{
					DandeliBlock:        big.NewInt(1000),
					LisovoBlock:         big.NewInt(1000), // Configurable params require Lisovo
					TargetGasPercentage: &val,
				}

				result := config.GetTargetGasPercentage(big.NewInt(1000))
				if result != tc.customValue {
					t.Errorf("Post-Lisovo with custom value %d: expected %d, got %d",
						tc.customValue, tc.customValue, result)
				}
			})
		}
	})

	t.Run("Post-Dandeli with invalid value 0 falls back to default", func(t *testing.T) {
		invalidVal := uint64(0)
		config := &BorConfig{
			DandeliBlock:        big.NewInt(1000),
			TargetGasPercentage: &invalidVal,
		}

		result := config.GetTargetGasPercentage(big.NewInt(1000))
		if result != TargetGasPercentagePostDandeli {
			t.Errorf("Post-Dandeli with invalid value 0: expected %d, got %d",
				TargetGasPercentagePostDandeli, result)
		}
	})

	t.Run("Post-Dandeli with invalid value >100 falls back to default", func(t *testing.T) {
		testCases := []uint64{101, 200, 1000}

		for _, invalidVal := range testCases {
			t.Run(fmt.Sprintf("value_%d", invalidVal), func(t *testing.T) {
				val := invalidVal
				config := &BorConfig{
					DandeliBlock:        big.NewInt(1000),
					TargetGasPercentage: &val,
				}

				result := config.GetTargetGasPercentage(big.NewInt(1000))
				if result != TargetGasPercentagePostDandeli {
					t.Errorf("Post-Dandeli with invalid value %d: expected %d, got %d",
						invalidVal, TargetGasPercentagePostDandeli, result)
				}
			})
		}
	})
}

func TestGetBaseFeeChangeDenominator(t *testing.T) {
	t.Parallel()

	t.Run("Pre-Delhi returns DefaultBaseFeeChangeDenominator", func(t *testing.T) {
		config := &BorConfig{
			DelhiBlock:  big.NewInt(1000),
			BhilaiBlock: nil,
		}

		result := BaseFeeChangeDenominator(config, big.NewInt(500))
		if result != DefaultBaseFeeChangeDenominator {
			t.Errorf("Pre-Delhi: expected %d, got %d", DefaultBaseFeeChangeDenominator, result)
		}

		result = BaseFeeChangeDenominator(config, big.NewInt(999))
		if result != DefaultBaseFeeChangeDenominator {
			t.Errorf("Pre-Delhi (block 999): expected %d, got %d", DefaultBaseFeeChangeDenominator, result)
		}
	})

	t.Run("Post-Delhi Pre-Bhilai returns BaseFeeChangeDenominatorPostDelhi", func(t *testing.T) {
		config := &BorConfig{
			DelhiBlock:   big.NewInt(1000),
			BhilaiBlock:  big.NewInt(2000),
			DandeliBlock: nil,
		}

		result := BaseFeeChangeDenominator(config, big.NewInt(1000))
		if result != BaseFeeChangeDenominatorPostDelhi {
			t.Errorf("Post-Delhi, Pre-Bhilai (block 1000): expected %d, got %d",
				BaseFeeChangeDenominatorPostDelhi, result)
		}

		result = BaseFeeChangeDenominator(config, big.NewInt(1500))
		if result != BaseFeeChangeDenominatorPostDelhi {
			t.Errorf("Post-Delhi, Pre-Bhilai (block 1500): expected %d, got %d",
				BaseFeeChangeDenominatorPostDelhi, result)
		}

		result = BaseFeeChangeDenominator(config, big.NewInt(1999))
		if result != BaseFeeChangeDenominatorPostDelhi {
			t.Errorf("Post-Delhi, Pre-Bhilai (block 1999): expected %d, got %d",
				BaseFeeChangeDenominatorPostDelhi, result)
		}
	})

	t.Run("Post-Bhilai Pre-Dandeli returns BaseFeeChangeDenominatorPostBhilai", func(t *testing.T) {
		config := &BorConfig{
			DelhiBlock:   big.NewInt(1000),
			BhilaiBlock:  big.NewInt(2000),
			DandeliBlock: big.NewInt(3000),
		}

		result := BaseFeeChangeDenominator(config, big.NewInt(2000))
		if result != BaseFeeChangeDenominatorPostBhilai {
			t.Errorf("Post-Bhilai, Pre-Dandeli (block 2000): expected %d, got %d",
				BaseFeeChangeDenominatorPostBhilai, result)
		}

		result = BaseFeeChangeDenominator(config, big.NewInt(2500))
		if result != BaseFeeChangeDenominatorPostBhilai {
			t.Errorf("Post-Bhilai, Pre-Dandeli (block 2500): expected %d, got %d",
				BaseFeeChangeDenominatorPostBhilai, result)
		}

		result = BaseFeeChangeDenominator(config, big.NewInt(2999))
		if result != BaseFeeChangeDenominatorPostBhilai {
			t.Errorf("Post-Bhilai, Pre-Dandeli (block 2999): expected %d, got %d",
				BaseFeeChangeDenominatorPostBhilai, result)
		}
	})

	t.Run("Post-Lisovo with nil custom value falls back to Bhilai default", func(t *testing.T) {
		config := &BorConfig{
			DelhiBlock:               big.NewInt(1000),
			BhilaiBlock:              big.NewInt(2000),
			DandeliBlock:             big.NewInt(3000),
			LisovoBlock:              big.NewInt(3000), // Configurable params require Lisovo
			BaseFeeChangeDenominator: nil,
		}

		result := BaseFeeChangeDenominator(config, big.NewInt(3000))
		if result != BaseFeeChangeDenominatorPostBhilai {
			t.Errorf("Post-Lisovo with nil custom value: expected %d, got %d",
				BaseFeeChangeDenominatorPostBhilai, result)
		}

		result = BaseFeeChangeDenominator(config, big.NewInt(4000))
		if result != BaseFeeChangeDenominatorPostBhilai {
			t.Errorf("Post-Lisovo with nil custom value (block 4000): expected %d, got %d",
				BaseFeeChangeDenominatorPostBhilai, result)
		}
	})

	t.Run("Post-Lisovo with valid custom value", func(t *testing.T) {
		testCases := []uint64{1, 8, 16, 32, 64, 128}

		for _, customVal := range testCases {
			t.Run(fmt.Sprintf("value_%d", customVal), func(t *testing.T) {
				val := customVal
				config := &BorConfig{
					DelhiBlock:               big.NewInt(1000),
					BhilaiBlock:              big.NewInt(2000),
					DandeliBlock:             big.NewInt(3000),
					LisovoBlock:              big.NewInt(3000), // Configurable params require Lisovo
					BaseFeeChangeDenominator: &val,
				}

				result := BaseFeeChangeDenominator(config, big.NewInt(3000))
				if result != customVal {
					t.Errorf("Post-Lisovo with custom value %d: expected %d, got %d",
						customVal, customVal, result)
				}
			})
		}
	})

	t.Run("Post-Lisovo with invalid value 0 falls back to Bhilai default", func(t *testing.T) {
		invalidVal := uint64(0)
		config := &BorConfig{
			DelhiBlock:               big.NewInt(1000),
			BhilaiBlock:              big.NewInt(2000),
			DandeliBlock:             big.NewInt(3000),
			LisovoBlock:              big.NewInt(3000), // Configurable params require Lisovo
			BaseFeeChangeDenominator: &invalidVal,
		}

		result := BaseFeeChangeDenominator(config, big.NewInt(3000))
		if result != BaseFeeChangeDenominatorPostBhilai {
			t.Errorf("Post-Lisovo with invalid value 0: expected %d, got %d",
				BaseFeeChangeDenominatorPostBhilai, result)
		}
	})

	t.Run("Pre-Lisovo with custom value ignores it", func(t *testing.T) {
		customVal := uint64(999)
		config := &BorConfig{
			DelhiBlock:               big.NewInt(1000),
			BhilaiBlock:              big.NewInt(2000),
			DandeliBlock:             big.NewInt(3000),
			LisovoBlock:              big.NewInt(4000), // Lisovo after Dandeli
			BaseFeeChangeDenominator: &customVal,
		}

		// Before Lisovo, custom value should be ignored
		result := BaseFeeChangeDenominator(config, big.NewInt(3500))
		if result != BaseFeeChangeDenominatorPostBhilai {
			t.Errorf("Pre-Lisovo with custom value (block 3500): expected %d, got %d",
				BaseFeeChangeDenominatorPostBhilai, result)
		}
	})

	t.Run("Post-Dandeli but Pre-Bhilai falls back to Delhi default", func(t *testing.T) {
		config := &BorConfig{
			DelhiBlock:   big.NewInt(1000),
			BhilaiBlock:  nil,
			DandeliBlock: big.NewInt(2000),
		}

		result := BaseFeeChangeDenominator(config, big.NewInt(2000))
		if result != BaseFeeChangeDenominatorPostDelhi {
			t.Errorf("Post-Dandeli, Pre-Bhilai: expected %d, got %d",
				BaseFeeChangeDenominatorPostDelhi, result)
		}
	})

	t.Run("Post-Dandeli but Pre-Delhi falls back to default", func(t *testing.T) {
		config := &BorConfig{
			DelhiBlock:   nil,
			BhilaiBlock:  nil,
			DandeliBlock: big.NewInt(1000),
		}

		result := BaseFeeChangeDenominator(config, big.NewInt(1000))
		if result != DefaultBaseFeeChangeDenominator {
			t.Errorf("Post-Dandeli, Pre-Delhi: expected %d, got %d",
				DefaultBaseFeeChangeDenominator, result)
		}
	})
}

func TestGetDynamicTargetGasPercentage(t *testing.T) {
	t.Parallel()

	const (
		desiredBaseFee   = uint64(30_000_000_000) // 30 gwei
		buffer           = uint64(5_000_000_000)  // 5 gwei → upper=35g, lower=25g
		targetGasMin     = uint64(50)             // 50%
		targetGasMax     = uint64(80)             // 80%
		staticPercentage = TargetGasPercentagePostDandeli
		lisovoBlockNum   = int64(100)
		dandeliBlockNum  = int64(50)
	)

	// Helper to build a config with dynamic target gas enabled
	newConfig := func(enabled bool) *BorConfig {
		en := enabled
		min := targetGasMin
		max := targetGasMax
		dbf := desiredBaseFee
		buf := buffer
		return &BorConfig{
			DandeliBlock:           big.NewInt(dandeliBlockNum),
			LisovoBlock:            big.NewInt(lisovoBlockNum),
			EnableDynamicTargetGas: &en,
			TargetGasMinPercentage: &min,
			TargetGasMaxPercentage: &max,
			TargetBaseFee:          &dbf,
			BaseFeeBuffer:          &buf,
		}
	}

	tests := []struct {
		name           string
		config         *BorConfig
		number         *big.Int
		parentBaseFee  *big.Int
		expectedResult uint64
	}{
		{
			name:           "disabled_returns_static",
			config:         newConfig(false),
			number:         big.NewInt(101),
			parentBaseFee:  big.NewInt(50_000_000_000),
			expectedResult: staticPercentage,
		},
		{
			name:           "pre_lisovo_returns_static",
			config:         newConfig(true),
			number:         big.NewInt(99),
			parentBaseFee:  big.NewInt(50_000_000_000),
			expectedResult: staticPercentage,
		},
		{
			name:           "nil_base_fee_returns_static",
			config:         newConfig(true),
			number:         big.NewInt(101),
			parentBaseFee:  nil,
			expectedResult: staticPercentage,
		},
		{
			name:           "high_base_fee_returns_max",
			config:         newConfig(true),
			number:         big.NewInt(101),
			parentBaseFee:  big.NewInt(40_000_000_000), // 40 gwei > upper(35 gwei)
			expectedResult: targetGasMax,
		},
		{
			name:           "low_base_fee_returns_min",
			config:         newConfig(true),
			number:         big.NewInt(101),
			parentBaseFee:  big.NewInt(20_000_000_000), // 20 gwei < lower(25 gwei)
			expectedResult: targetGasMin,
		},
		{
			name:           "within_buffer_at_target_returns_static",
			config:         newConfig(true),
			number:         big.NewInt(101),
			parentBaseFee:  big.NewInt(30_000_000_000), // 30 gwei == desired
			expectedResult: staticPercentage,
		},
		{
			name:           "at_upper_bound_returns_static",
			config:         newConfig(true),
			number:         big.NewInt(101),
			parentBaseFee:  big.NewInt(35_000_000_000), // 35 gwei == desired+buffer
			expectedResult: staticPercentage,
		},
		{
			name:           "at_lower_bound_returns_static",
			config:         newConfig(true),
			number:         big.NewInt(101),
			parentBaseFee:  big.NewInt(25_000_000_000), // 25 gwei == desired-buffer
			expectedResult: staticPercentage,
		},
		{
			name:           "just_above_upper_returns_max",
			config:         newConfig(true),
			number:         big.NewInt(101),
			parentBaseFee:  big.NewInt(35_000_000_001), // just above upper bound
			expectedResult: targetGasMax,
		},
		{
			name:           "just_below_lower_returns_min",
			config:         newConfig(true),
			number:         big.NewInt(101),
			parentBaseFee:  big.NewInt(24_999_999_999), // just below lower bound
			expectedResult: targetGasMin,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := tc.config.GetDynamicTargetGasPercentage(tc.parentBaseFee, tc.number)
			if result != tc.expectedResult {
				t.Errorf("GetDynamicTargetGasPercentage() = %d, want %d", result, tc.expectedResult)
			}
		})
	}
}

func TestGetDynamicTargetGasPercentage_BufferUnderflow(t *testing.T) {
	t.Parallel()

	// buffer > desiredBaseFee → lowerBound clamps to 0, so no base fee triggers the "low" branch
	en := true
	min := uint64(50)
	max := uint64(80)
	desiredBaseFee := uint64(10_000_000_000) // 10 gwei
	buffer := uint64(50_000_000_000)         // 50 gwei — larger than desired

	config := &BorConfig{
		DandeliBlock:           big.NewInt(50),
		LisovoBlock:            big.NewInt(100),
		EnableDynamicTargetGas: &en,
		TargetGasMinPercentage: &min,
		TargetGasMaxPercentage: &max,
		TargetBaseFee:          &desiredBaseFee,
		BaseFeeBuffer:          &buffer,
	}

	// 5 gwei: upperBound = 10+50 = 60 gwei, lowerBound = 0 (underflow guard)
	// baseFee(5g) is NOT < lowerBound(0) and NOT > upperBound(60g) → within buffer → static
	result := config.GetDynamicTargetGasPercentage(big.NewInt(5_000_000_000), big.NewInt(101))
	if result != TargetGasPercentagePostDandeli {
		t.Errorf("buffer underflow, 5 gwei: expected %d (static), got %d", TargetGasPercentagePostDandeli, result)
	}

	// 0 wei: still not < 0 → within buffer → static
	result = config.GetDynamicTargetGasPercentage(big.NewInt(0), big.NewInt(101))
	if result != TargetGasPercentagePostDandeli {
		t.Errorf("buffer underflow, 0 wei: expected %d (static), got %d", TargetGasPercentagePostDandeli, result)
	}

	// 65 gwei: exceeds upperBound(60 gwei) → returns max
	result = config.GetDynamicTargetGasPercentage(big.NewInt(65_000_000_000), big.NewInt(101))
	if result != max {
		t.Errorf("buffer underflow, 65 gwei (above upper): expected %d (max), got %d", max, result)
	}
}

func TestGetDynamicTargetGasPercentage_NilDesiredBaseFee(t *testing.T) {
	t.Parallel()

	en := true
	min := uint64(50)
	max := uint64(80)

	config := &BorConfig{
		DandeliBlock:           big.NewInt(50),
		LisovoBlock:            big.NewInt(100),
		EnableDynamicTargetGas: &en,
		TargetGasMinPercentage: &min,
		TargetGasMaxPercentage: &max,
		TargetBaseFee:          nil, // not set — misconfiguration
	}

	// Should fall back to static with log.Error
	result := config.GetDynamicTargetGasPercentage(big.NewInt(40_000_000_000), big.NewInt(101))
	if result != TargetGasPercentagePostDandeli {
		t.Errorf("nil TargetBaseFee: expected static %d, got %d", TargetGasPercentagePostDandeli, result)
	}
}

func TestGetDynamicTargetGasPercentage_InvalidMinMax(t *testing.T) {
	t.Parallel()

	en := true
	desiredBaseFee := uint64(30_000_000_000)

	t.Run("nil_TargetGasMaxPercentage_falls_back_to_static", func(t *testing.T) {
		t.Parallel()

		min := uint64(50)
		config := &BorConfig{
			DandeliBlock:           big.NewInt(50),
			LisovoBlock:            big.NewInt(100),
			EnableDynamicTargetGas: &en,
			TargetGasMinPercentage: &min,
			TargetGasMaxPercentage: nil, // nil
			TargetBaseFee:          &desiredBaseFee,
		}

		// base fee above upper → should return TargetGasMaxPercentage, but it's nil → static fallback
		result := config.GetDynamicTargetGasPercentage(big.NewInt(40_000_000_000), big.NewInt(101))
		if result != TargetGasPercentagePostDandeli {
			t.Errorf("nil TargetGasMaxPercentage: expected static %d, got %d", TargetGasPercentagePostDandeli, result)
		}
	})

	t.Run("nil_TargetGasMinPercentage_falls_back_to_static", func(t *testing.T) {
		t.Parallel()

		max := uint64(80)
		config := &BorConfig{
			DandeliBlock:           big.NewInt(50),
			LisovoBlock:            big.NewInt(100),
			EnableDynamicTargetGas: &en,
			TargetGasMinPercentage: nil, // nil
			TargetGasMaxPercentage: &max,
			TargetBaseFee:          &desiredBaseFee,
		}

		// base fee below lower → should return TargetGasMinPercentage, but it's nil → static fallback
		result := config.GetDynamicTargetGasPercentage(big.NewInt(10_000_000_000), big.NewInt(101))
		if result != TargetGasPercentagePostDandeli {
			t.Errorf("nil TargetGasMinPercentage: expected static %d, got %d", TargetGasPercentagePostDandeli, result)
		}
	})

	t.Run("TargetGasMaxPercentage_zero_falls_back_to_static", func(t *testing.T) {
		t.Parallel()

		min := uint64(50)
		zero := uint64(0)
		config := &BorConfig{
			DandeliBlock:           big.NewInt(50),
			LisovoBlock:            big.NewInt(100),
			EnableDynamicTargetGas: &en,
			TargetGasMinPercentage: &min,
			TargetGasMaxPercentage: &zero,
			TargetBaseFee:          &desiredBaseFee,
		}

		result := config.GetDynamicTargetGasPercentage(big.NewInt(40_000_000_000), big.NewInt(101))
		if result != TargetGasPercentagePostDandeli {
			t.Errorf("TargetGasMaxPercentage=0: expected static %d, got %d", TargetGasPercentagePostDandeli, result)
		}
	})

	t.Run("TargetGasMaxPercentage_over_100_falls_back_to_static", func(t *testing.T) {
		t.Parallel()

		min := uint64(50)
		over := uint64(101)
		config := &BorConfig{
			DandeliBlock:           big.NewInt(50),
			LisovoBlock:            big.NewInt(100),
			EnableDynamicTargetGas: &en,
			TargetGasMinPercentage: &min,
			TargetGasMaxPercentage: &over,
			TargetBaseFee:          &desiredBaseFee,
		}

		result := config.GetDynamicTargetGasPercentage(big.NewInt(40_000_000_000), big.NewInt(101))
		if result != TargetGasPercentagePostDandeli {
			t.Errorf("TargetGasMaxPercentage=101: expected static %d, got %d", TargetGasPercentagePostDandeli, result)
		}
	})
}

func TestCheckCompatibleBorForks(t *testing.T) {
	t.Parallel()

	bor := func(rio, madhugiri *big.Int) *ChainConfig {
		return &ChainConfig{Bor: &BorConfig{RioBlock: rio, MadhugiriBlock: madhugiri}}
	}

	tests := []struct {
		name          string
		stored, newer *ChainConfig
		head          uint64
		want          *ConfigCompatError
	}{
		{"unchanged", bor(big.NewInt(10), big.NewInt(20)), bor(big.NewInt(10), big.NewInt(20)), 100, nil},
		{"future fork moved", bor(big.NewInt(10), big.NewInt(20)), bor(big.NewInt(10), big.NewInt(30)), 15, nil},
		{"no bor config on either side", &ChainConfig{}, &ChainConfig{}, 100, nil},
		{
			"bor config removed", bor(big.NewInt(10), nil), &ChainConfig{}, 100,
			&ConfigCompatError{What: "Bor config", StoredBlock: new(big.Int), NewBlock: new(big.Int), RewindToBlock: 0},
		},
		{
			"bor config added", &ChainConfig{}, bor(big.NewInt(10), nil), 100,
			&ConfigCompatError{What: "Bor config", StoredBlock: new(big.Int), NewBlock: new(big.Int), RewindToBlock: 0},
		},
		{
			"active fork moved", bor(big.NewInt(10), big.NewInt(20)), bor(big.NewInt(10), big.NewInt(25)), 22,
			&ConfigCompatError{What: "Bor Madhugiri fork block", StoredBlock: big.NewInt(20), NewBlock: big.NewInt(25), RewindToBlock: 19},
		},
		{
			"active fork dropped", bor(big.NewInt(10), big.NewInt(20)), bor(big.NewInt(10), nil), 22,
			&ConfigCompatError{What: "Bor Madhugiri fork block", StoredBlock: big.NewInt(20), NewBlock: nil, RewindToBlock: 19},
		},
		{
			"newly scheduled in the past", bor(big.NewInt(10), nil), bor(big.NewInt(10), big.NewInt(20)), 22,
			&ConfigCompatError{What: "Bor Madhugiri fork block", StoredBlock: nil, NewBlock: big.NewInt(20), RewindToBlock: 19},
		},
		{
			"earliest conflict wins", bor(big.NewInt(10), big.NewInt(20)), bor(big.NewInt(12), big.NewInt(25)), 30,
			&ConfigCompatError{What: "Bor Rio fork block", StoredBlock: big.NewInt(10), NewBlock: big.NewInt(12), RewindToBlock: 9},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.stored.CheckCompatible(tt.newer, tt.head, 0)
			if !reflect.DeepEqual(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestCheckCompatibleBorRules(t *testing.T) {
	t.Parallel()

	addr := common.HexToAddress("0x01")
	base := func() *BorConfig {
		return &BorConfig{
			Period:                          map[string]uint64{"0": 2, "100": 1},
			Sprint:                          map[string]uint64{"0": 16},
			Coinbase:                        map[string]string{"0": "0xaa"},
			BlockAlloc:                      map[string]interface{}{"50": map[string]interface{}{"0x01": map[string]interface{}{"code": "0x00"}}},
			OverrideStateSyncRecords:        map[string]int{"60": 0},
			OverrideStateSyncRecordsInRange: []BlockRangeOverride{{StartBlock: 70, EndBlock: 80, Value: 1}},
			OverrideValidatorSetInRange:     []BlockRangeOverrideValidatorSet{{StartBlock: 90, EndBlock: 95, Validators: []common.Address{addr}}},
			ValidatorContract:               "0x000000000000000000000000000000000000000a",
			StateReceiverContract:           "0x000000000000000000000000000000000000000b",
			SkipValidatorByteCheck:          []uint64{65, 66},
			ProducerDelay:                   map[string]uint64{"5": 3, "8": 4},
			IndoreBlock:                     new(big.Int),
			RioBlock:                        new(big.Int),
		}
	}

	const none = -1
	tests := []struct {
		name   string
		mutate func(*BorConfig)
		head   uint64
		want   int64 // rewind target
	}{
		{"unchanged", func(*BorConfig) {}, 1000, none},
		{"same schedule, redundant key", func(c *BorConfig) { c.Period["40"] = 2 }, 1000, none},
		{"same value under two aliases", func(c *BorConfig) { c.Period["00"] = 2 }, 1000, none},
		{"same schedule, non-canonical key", func(c *BorConfig) { delete(c.Period, "100"); c.Period["0100"] = 1 }, 1000, none},
		{"schedule changed above head", func(c *BorConfig) { c.Period["100"] = 3 }, 99, none},
		{"schedule changed below head", func(c *BorConfig) { c.Period["100"] = 3 }, 150, 99},
		{"schedule changed at genesis", func(c *BorConfig) { c.Sprint["0"] = 32 }, 150, 0},
		{"schedule key moved", func(c *BorConfig) { delete(c.Period, "100"); c.Period["120"] = 1 }, 150, 99},
		{"string schedule changed", func(c *BorConfig) { c.Coinbase["30"] = "0xbb" }, 150, 29},
		{"validator contract changed", func(c *BorConfig) { c.ValidatorContract = "0x1001" }, 150, 0},
		{"state receiver contract changed", func(c *BorConfig) { c.StateReceiverContract = "0x1000" }, 150, 0},
		{"contract address case ignored", func(c *BorConfig) { c.ValidatorContract = "0x000000000000000000000000000000000000000A" }, 150, none},
		{"coinbase case and padding ignored", func(c *BorConfig) { c.Coinbase["0"] = "0x00000000000000000000000000000000000000AA" }, 150, none},
		{"coinbase without 0x ignored", func(c *BorConfig) { c.Coinbase["0"] = "aa" }, 150, none},
		{"coinbase changed", func(c *BorConfig) { c.Coinbase["0"] = "0xab" }, 150, 0},
		{"overrides are left out", func(c *BorConfig) {
			c.SkipValidatorByteCheck = nil
			c.BlockAlloc = nil
			c.OverrideStateSyncRecords = nil
			c.OverrideStateSyncRecordsInRange = nil
			c.OverrideValidatorSetInRange = nil
		}, 150, none},
		{"schedule read below its first key", func(c *BorConfig) { c.Period = map[string]uint64{"5": 2, "100": 3} }, 150, 0},
		{"lowest change wins", func(c *BorConfig) { c.Period["100"] = 3; c.Sprint["40"] = 32 }, 150, 39},
		{"lowest schedule key wins", func(c *BorConfig) { c.Period["100"] = 3; c.Period["40"] = 5; c.Period["45"] = 2 }, 150, 39},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			newer := base()
			tt.mutate(newer)
			london := new(big.Int)
			err := (&ChainConfig{LondonBlock: london, Bor: base()}).CheckCompatible(&ChainConfig{LondonBlock: london, Bor: newer}, tt.head, 0)
			switch {
			case tt.want == none && err != nil:
				t.Fatalf("got %v, want none", err)
			case tt.want != none && (err == nil || int64(err.RewindToBlock) != tt.want):
				t.Fatalf("got %v, want a rewind to block %d", err, tt.want)
			}
		})
	}
}

func TestBorOverrideChanges(t *testing.T) {
	t.Parallel()

	addr := common.HexToAddress("0x01")
	base := func() *BorConfig {
		return &BorConfig{
			BlockAlloc:                      map[string]interface{}{"50": map[string]interface{}{"0x01": map[string]interface{}{"code": "0x00"}}},
			OverrideStateSyncRecords:        map[string]int{"60": 0},
			OverrideStateSyncRecordsInRange: []BlockRangeOverride{{StartBlock: 70, EndBlock: 80, Value: 1}},
			OverrideValidatorSetInRange:     []BlockRangeOverrideValidatorSet{{StartBlock: 90, EndBlock: 95, Validators: []common.Address{addr}}},
			SkipValidatorByteCheck:          []uint64{65, 66},
		}
	}

	tests := []struct {
		name   string
		mutate func(*BorConfig)
		head   uint64
		want   []BorOverrideChange
	}{
		{"unchanged", func(*BorConfig) {}, 1000, nil},
		{"skipped byte check added", func(c *BorConfig) { c.SkipValidatorByteCheck = append(c.SkipValidatorByteCheck, 35) }, 150, []BorOverrideChange{{"skipped validator byte checks", 35}}},
		{"skipped byte check dropped", func(c *BorConfig) { c.SkipValidatorByteCheck = c.SkipValidatorByteCheck[:1] }, 150, []BorOverrideChange{{"skipped validator byte checks", 66}}},
		{"lowest added skipped byte check reported", func(c *BorConfig) { c.SkipValidatorByteCheck = append(c.SkipValidatorByteCheck, 40, 30) }, 150, []BorOverrideChange{{"skipped validator byte checks", 30}}},
		{"skipped byte checks reordered", func(c *BorConfig) { slices.Reverse(c.SkipValidatorByteCheck) }, 150, nil},
		{"code swap changed", func(c *BorConfig) { c.BlockAlloc["50"] = map[string]interface{}{} }, 150, []BorOverrideChange{{"block alloc", 50}}},
		{"code swap above head", func(c *BorConfig) { c.BlockAlloc["200"] = map[string]interface{}{} }, 150, nil},
		{"non-canonical code swap ignored", func(c *BorConfig) { c.BlockAlloc["055"] = map[string]interface{}{} }, 150, nil},
		{"zero override dropped", func(c *BorConfig) { delete(c.OverrideStateSyncRecords, "60") }, 150, []BorOverrideChange{{"state-sync record overrides", 60}}},
		{"range override changed", func(c *BorConfig) { c.OverrideStateSyncRecordsInRange[0].Value = 2 }, 150, []BorOverrideChange{{"state-sync record range overrides", 70}}},
		{"validator override dropped", func(c *BorConfig) { c.OverrideValidatorSetInRange = nil }, 150, []BorOverrideChange{{"validator set range overrides", 90}}},
		{"each field reported", func(c *BorConfig) {
			c.SkipValidatorByteCheck = nil
			c.BlockAlloc["40"] = 1
		}, 150, []BorOverrideChange{{"skipped validator byte checks", 65}, {"block alloc", 40}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			newer := base()
			tt.mutate(newer)
			if got := BorOverrideChanges(base(), newer, new(big.Int).SetUint64(tt.head)); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			if err := (&ChainConfig{Bor: base()}).CheckCompatible(&ChainConfig{Bor: newer}, tt.head, 0); err != nil {
				t.Fatalf("an override change must not need a rewind: %v", err)
			}
		})
	}

	if got := BorOverrideChanges(nil, base(), big.NewInt(1000)); got != nil {
		t.Fatalf("no stored Bor config: got %v", got)
	}
}

// A schedule only matters from the block its consumer starts reading it, so a
// change that only shows before that block isn't a conflict.
func TestCheckCompatibleBorScheduleActivation(t *testing.T) {
	t.Parallel()

	const head = 1000
	// Stored and new configs differ only at genesis, before key 100.
	configs := func(activation *big.Int, set func(*BorConfig, int)) (*ChainConfig, *ChainConfig) {
		cfg := func(side int) *ChainConfig {
			b := &BorConfig{IndoreBlock: activation, RioBlock: activation}
			set(b, side)
			return &ChainConfig{LondonBlock: activation, Bor: b}
		}
		return cfg(0), cfg(1)
	}
	addrs := []string{"0x0a", "0x0b"}
	schedules := map[string]func(*BorConfig, int){
		"state-sync delay": func(c *BorConfig, side int) {
			c.StateSyncConfirmationDelay = map[string]uint64{"0": uint64(10 + side), "100": 1}
		},
		"burnt contract": func(c *BorConfig, side int) { c.BurntContract = map[string]string{"0": addrs[side], "100": "0x0c"} },
		"coinbase":       func(c *BorConfig, side int) { c.Coinbase = map[string]string{"0": addrs[side], "100": "0x0c"} },
	}
	for name, set := range schedules {
		for _, tt := range []struct {
			activation *big.Int
			want       int64
		}{
			{big.NewInt(99), 98},
			{big.NewInt(100), -1},
			{big.NewInt(101), -1},
			{nil, -1},
			{big.NewInt(2000), -1},
		} {
			stored, newer := configs(tt.activation, set)
			err := stored.CheckCompatible(newer, head, 0)
			switch {
			case tt.want < 0 && err != nil:
				t.Errorf("%s, active from %v: got %v, want none", name, tt.activation, err)
			case tt.want >= 0 && (err == nil || int64(err.RewindToBlock) != tt.want):
				t.Errorf("%s, active from %v: got %v, want a rewind to %d", name, tt.activation, err, tt.want)
			}
		}
	}

	rio := &BorConfig{RioBlock: new(big.Int)}
	zero := &BorConfig{RioBlock: new(big.Int), Coinbase: map[string]string{"0": "0x0000000000000000000000000000000000000000"}}
	if err := (&ChainConfig{Bor: rio}).CheckCompatible(&ChainConfig{Bor: zero}, head, 0); err != nil {
		t.Errorf("nil coinbase vs zero address: %v", err)
	}
	empty := &BorConfig{RioBlock: new(big.Int), Coinbase: map[string]string{}}
	if err := (&ChainConfig{Bor: rio}).CheckCompatible(&ChainConfig{Bor: empty}, head, 0); err == nil {
		t.Error("nil coinbase vs empty schedule: got none, want a change")
	}
}

// The producer delay and backup multiplier stop being read at Rio, and the
// producer delay and state-sync delay are only read at sprint starts.
func TestCheckCompatibleBorReadWindows(t *testing.T) {
	t.Parallel()

	const none = -1
	tests := []struct {
		name   string
		rio    *big.Int
		sprint map[string]uint64
		set    func(c *BorConfig, v uint64)
		want   int64
	}{
		{"backup multiplier before rio", big.NewInt(100), nil, backupFrom("99"), 98},
		{"backup multiplier at rio", big.NewInt(100), nil, backupFrom("100"), none},
		{"backup multiplier after rio", big.NewInt(100), nil, backupFrom("101"), none},
		{"backup multiplier without rio", nil, nil, backupFrom("101"), 100},
		{"backup multiplier dropped", nil, nil, func(c *BorConfig, v uint64) {
			if v == 0 {
				c.BackupMultiplier = map[string]uint64{"0": 0}
			}
		}, 0},
		{"backup multiplier dropped after rio, still read at sealing", new(big.Int), nil, func(c *BorConfig, v uint64) {
			if v == 0 {
				c.BackupMultiplier = map[string]uint64{"0": 0}
			}
		}, 0},
		{"producer delay dropped after rio, never read", new(big.Int), map[string]uint64{"0": 4}, func(c *BorConfig, v uint64) {
			if v == 0 {
				c.ProducerDelay = map[string]uint64{"0": 0}
			}
		}, none},
		{"producer delay dropped, read at the first sprint start", nil, map[string]uint64{"0": 4}, func(c *BorConfig, v uint64) {
			if v == 0 {
				c.ProducerDelay = map[string]uint64{"0": 0}
			}
		}, 3},
		{"producer delay changed only at genesis", nil, map[string]uint64{"0": 4}, func(c *BorConfig, v uint64) {
			c.ProducerDelay = map[string]uint64{"0": 1 + v, "1": 1}
		}, none},
		{"backup multiplier with an unparsable key", nil, nil, func(c *BorConfig, v uint64) {
			c.BackupMultiplier = map[string]uint64{"0": 1}
			if v == 1 {
				c.BackupMultiplier["x"] = 1
			}
		}, 0},
		{"backup multiplier with rio at genesis", new(big.Int), nil, func(c *BorConfig, v uint64) { c.BackupMultiplier = map[string]uint64{"0": 1 + v} }, none},
		{"producer delay at a sprint start before rio", big.NewInt(100), map[string]uint64{"0": 4}, producerDelayFrom("96"), 95},
		{"producer delay up to rio between sprint starts", big.NewInt(100), map[string]uint64{"0": 4}, producerDelayFrom("97"), none},
		{"producer delay read at the next sprint start", nil, map[string]uint64{"0": 4}, producerDelayFrom("97"), 99},
		{"producer delay with an empty sprint schedule", nil, nil, producerDelayFrom("97"), 96},
		{"state-sync delay across a sprint change", nil, map[string]uint64{"0": 4, "20": 16}, stateSyncDelayFrom("18"), 31},
		{"state-sync delay at a sprint change", nil, map[string]uint64{"0": 4, "20": 16}, stateSyncDelayFrom("32"), 31},
		{"state-sync delay before a sprint change", nil, map[string]uint64{"0": 4, "20": 16}, stateSyncDelayFrom("13"), 15},
		{"state-sync delay between sprint starts", nil, map[string]uint64{"0": 16}, func(c *BorConfig, v uint64) {
			c.StateSyncConfirmationDelay = map[string]uint64{"0": 1, "17": 1 + v, "20": 1}
		}, none},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := func(v uint64) *ChainConfig {
				b := &BorConfig{IndoreBlock: new(big.Int), RioBlock: tt.rio, Sprint: tt.sprint}
				tt.set(b, v)
				return &ChainConfig{Bor: b}
			}
			err := cfg(0).CheckCompatible(cfg(1), 1000, 0)
			switch {
			case tt.want == none && err != nil:
				t.Fatalf("got %v, want none", err)
			case tt.want != none && (err == nil || int64(err.RewindToBlock) != tt.want):
				t.Fatalf("got %v, want a rewind to block %d", err, tt.want)
			}
		})
	}
}

func backupFrom(key string) func(*BorConfig, uint64) {
	return func(c *BorConfig, v uint64) { c.BackupMultiplier = map[string]uint64{"0": 1, key: 1 + v} }
}

func producerDelayFrom(key string) func(*BorConfig, uint64) {
	return func(c *BorConfig, v uint64) { c.ProducerDelay = map[string]uint64{"0": 1, key: 1 + v} }
}

func stateSyncDelayFrom(key string) func(*BorConfig, uint64) {
	return func(c *BorConfig, v uint64) { c.StateSyncConfirmationDelay = map[string]uint64{"0": 1, key: 1 + v} }
}

// Every persisted BorConfig field must be checked, so a new one can't be left
// out. Only the listed runtime knobs, which a stored config never has, are
// exempt.
func TestCheckCompatibleCoversEveryBorField(t *testing.T) {
	t.Parallel()

	runtimeOnly := []string{
		"TargetGasPercentage", "BaseFeeChangeDenominator", "EnableDynamicTargetGas",
		"TargetGasMinPercentage", "TargetGasMaxPercentage", "TargetBaseFee", "BaseFeeBuffer", "BaseFeeFloor",
	}
	overrides := []string{"OverrideStateSyncRecords", "OverrideStateSyncRecordsInRange", "OverrideValidatorSetInRange", "BlockAlloc", "SkipValidatorByteCheck"}
	mutations := map[string]func(*BorConfig){
		"Period":                          func(c *BorConfig) { c.Period = map[string]uint64{"0": 0, "10": 1} },
		"ProducerDelay":                   func(c *BorConfig) { c.ProducerDelay = map[string]uint64{"0": 0, "10": 1} },
		"Sprint":                          func(c *BorConfig) { c.Sprint = map[string]uint64{"0": 0, "10": 1} },
		"BackupMultiplier":                func(c *BorConfig) { c.BackupMultiplier = map[string]uint64{"0": 0, "10": 1} },
		"StateSyncConfirmationDelay":      func(c *BorConfig) { c.StateSyncConfirmationDelay = map[string]uint64{"0": 0, "10": 1} },
		"BurntContract":                   func(c *BorConfig) { c.BurntContract = map[string]string{"0": "", "10": "0x01"} },
		"Coinbase":                        func(c *BorConfig) { c.Coinbase = map[string]string{"0": "", "10": "0x01"} },
		"ValidatorContract":               func(c *BorConfig) { c.ValidatorContract = "0x01" },
		"StateReceiverContract":           func(c *BorConfig) { c.StateReceiverContract = "0x01" },
		"OverrideStateSyncRecords":        func(c *BorConfig) { c.OverrideStateSyncRecords = map[string]int{"10": 0} },
		"OverrideStateSyncRecordsInRange": func(c *BorConfig) { c.OverrideStateSyncRecordsInRange = []BlockRangeOverride{{StartBlock: 10}} },
		"OverrideValidatorSetInRange":     func(c *BorConfig) { c.OverrideValidatorSetInRange = []BlockRangeOverrideValidatorSet{{StartBlock: 10}} },
		"BlockAlloc":                      func(c *BorConfig) { c.BlockAlloc = map[string]interface{}{"10": 1} },
		"SkipValidatorByteCheck":          func(c *BorConfig) { c.SkipValidatorByteCheck = []uint64{10} },
	}

	kind := reflect.TypeFor[BorConfig]()
	for i := 0; i < kind.NumField(); i++ {
		field := kind.Field(i)
		if slices.Contains(runtimeOnly, field.Name) {
			if field.Tag.Get("json") != "-" {
				t.Errorf("%s: runtime-only fields must not be persisted", field.Name)
			}
			continue
		}
		newer := withSchedules(&BorConfig{})
		switch mutate, ok := mutations[field.Name]; {
		case ok:
			mutate(newer)
		case field.Type == reflect.TypeFor[*big.Int]() && strings.HasSuffix(field.Name, "Block"):
			reflect.ValueOf(newer).Elem().Field(i).Set(reflect.ValueOf(big.NewInt(10)))
		default:
			t.Errorf("%s: not covered by the Bor compatibility check", field.Name)
			continue
		}

		if slices.Contains(overrides, field.Name) {
			if got := BorOverrideChanges(&BorConfig{}, newer, big.NewInt(30)); len(got) != 1 || got[0].Block != 10 {
				t.Errorf("%s: got %v, want an override change at block 10", field.Name, got)
			}
			continue
		}

		// Activate the fork-gated schedules from genesis on both sides. Rio
		// starts the coinbase and ends the producer delay and backup multiplier.
		stored := withSchedules(&BorConfig{IndoreBlock: new(big.Int)})
		if newer.IndoreBlock == nil {
			newer.IndoreBlock = new(big.Int)
		}
		if field.Name == "Coinbase" {
			stored.RioBlock, newer.RioBlock = new(big.Int), new(big.Int)
		}
		london := new(big.Int)
		err := (&ChainConfig{LondonBlock: london, Bor: stored}).CheckCompatible(&ChainConfig{LondonBlock: london, Bor: newer}, 30, 0)
		genesisRule := slices.Contains([]string{"ValidatorContract", "StateReceiverContract", "IndoreBlock", "RioBlock"}, field.Name)
		if err == nil || (!genesisRule && err.RewindToBlock != 9) {
			t.Errorf("%s: got %v, want a compatibility error", field.Name, err)
		}
	}
}

// A schedule the consensus code can't read (empty, a key it can't parse,
// aliases with different values) is a change against a usable one from the
// window start on, even past the window's end.
func TestCheckCompatibleBorUnusableSchedules(t *testing.T) {
	t.Parallel()

	usable := map[string]uint64{"0": 1}
	for _, tt := range []struct {
		name   string
		period map[string]uint64
		want   bool
	}{
		{"usable", map[string]uint64{"0": 1}, false},
		{"equal aliases", map[string]uint64{"0": 1, "00": 1}, false},
		{"missing", nil, true},
		{"empty", map[string]uint64{}, true},
		{"unparsable key", map[string]uint64{"0": 1, "x": 1}, true},
		{"aliases with different values", map[string]uint64{"0": 1, "00": 2}, true},
	} {
		for _, rio := range []*big.Int{nil, new(big.Int)} {
			for _, field := range []string{"Period", "BackupMultiplier"} {
				cfg := func(m map[string]uint64) *ChainConfig {
					b := &BorConfig{RioBlock: rio}
					reflect.ValueOf(b).Elem().FieldByName(field).Set(reflect.ValueOf(m))
					return &ChainConfig{Bor: b}
				}
				for range 8 {
					err := cfg(usable).CheckCompatible(cfg(tt.period), 1000, 0)
					if got := err != nil && err.RewindToBlock == 0; got != tt.want {
						t.Errorf("%s %s, rio %v: got %v, want a change %v", field, tt.name, rio, err, tt.want)
						break
					}
				}
			}
		}
	}
}

// The lowest change wins whatever order the schedule keys come out of the map.
func TestCheckCompatibleBorScheduleKeyOrder(t *testing.T) {
	t.Parallel()

	stored := &ChainConfig{Bor: &BorConfig{Period: map[string]uint64{"0": 2, "100": 1}}}
	newer := &ChainConfig{Bor: &BorConfig{Period: map[string]uint64{"0": 2, "40": 5, "45": 6, "100": 3}}}
	for range 64 {
		if err := stored.CheckCompatible(newer, 1000, 0); err == nil || err.RewindToBlock != 39 {
			t.Fatalf("got %v, want a rewind to block 39", err)
		}
	}
}

// Aliases with different values read either one, in map order, so the
// schedule is unusable whichever value a single read happens to pick.
func TestCheckCompatibleBorScheduleAliases(t *testing.T) {
	t.Parallel()

	stored := &ChainConfig{Bor: &BorConfig{Period: map[string]uint64{"0": 2}}}
	newer := &ChainConfig{Bor: &BorConfig{Period: map[string]uint64{"0": 2, "00": 3}}}
	for range 32 {
		if err := stored.CheckCompatible(newer, 1000, 0); err == nil || err.RewindToBlock != 0 {
			t.Fatalf("got %v, want a rewind to block 0", err)
		}
	}
}

// withSchedules gives c the schedules a Bor config can't run without, all
// zero from genesis.
func withSchedules(c *BorConfig) *BorConfig {
	for _, m := range []*map[string]uint64{&c.Period, &c.ProducerDelay, &c.Sprint, &c.BackupMultiplier, &c.StateSyncConfirmationDelay} {
		*m = map[string]uint64{"0": 0}
	}
	c.BurntContract = map[string]string{"0": ""}

	return c
}

// A stored config is a JSON round trip of the one that wrote it.
func TestCheckCompatibleBorRulesSurviveJSON(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]*ChainConfig{"mainnet": BorMainnetChainConfig, "amoy": AmoyChainConfig} {
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var stored ChainConfig
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		if err := stored.CheckCompatible(cfg, math.MaxUint64, math.MaxUint64); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
