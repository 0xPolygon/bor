//go:build integration
// +build integration

package bor

import (
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor"
	borSpan "github.com/ethereum/go-ethereum/consensus/bor/heimdall/span"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth"
)

var depositTokenAddr = common.HexToAddress("0x0000000000000000000000000000000000002000")

// depositTokenCode spends about 4.93M gas, then stores a balance keyed by the
// state ID (onStateReceive's first argument), a new slot per event. With PIP-88
// pricing that fits the 5M StateReceiver gives the receiver; with EIP-8037
// pricing it only fits when the state gas comes from the reservoir.
var depositTokenCode = []byte{
	0x62, 0x02, 0xe4, 0xa0, // PUSH3 189600
	0x5b,                   // loop: JUMPDEST
	0x60, 0x01, 0x90, 0x03, // PUSH1 1, SWAP1, SUB
	0x80, 0x60, 0x04, 0x57, // DUP1, PUSH1 loop, JUMPI
	0x50,                         // POP
	0x60, 0x01, 0x60, 0x04, 0x35, // PUSH1 1, CALLDATALOAD(4)
	0x55, 0x00, // SSTORE, STOP
}

// Under Chicago + Amsterdam, state syncs that deposit to new holders commit through both
// the serial and the parallel block processor.
func TestStateSyncDepositToNewHolderAmsterdam(t *testing.T) {
	t.Parallel()

	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%v", parallel), func(t *testing.T) {
			t.Parallel()
			testStateSyncDepositAmsterdam(t, parallel)
		})
	}
}

func testStateSyncDepositAmsterdam(t *testing.T, parallel bool) {
	stateSyncConfirmationDelay := int64(128)
	updateGenesis := func(gen *core.Genesis) {
		gen.Config.Bor.StateSyncConfirmationDelay = map[string]uint64{"0": uint64(stateSyncConfirmationDelay)}
		gen.Config.Bor.Sprint = map[string]uint64{"0": sprintSize}
		gen.Config.Bor.MadhugiriBlock = big.NewInt(0)
		gen.Config.Bor.MadhugiriProBlock = big.NewInt(0)
		// Amsterdam is layered onto the Chicago table, with PIP-88 storage pricing.
		gen.Config.Bor.LisovoBlock = big.NewInt(4)
		gen.Config.Bor.LisovoProBlock = big.NewInt(4)
		gen.Config.Bor.ChicagoBlock = big.NewInt(4)
		gen.Config.AmsterdamBlock = big.NewInt(4)
		gen.Alloc[depositTokenAddr] = types.Account{Code: depositTokenCode, Balance: new(big.Int)}
	}

	var ethConf eth.Config
	if parallel {
		ethConf.ParallelEVM = core.ParallelEVMConfig{Enable: true, Enforce: true, SpeculativeProcesses: 4}
	}
	init := buildEthereumInstanceWithConfig(t, rawdb.NewMemoryDatabase(), ethConf, updateGenesis)
	chain := init.ethereum.BlockChain()
	_bor := init.ethereum.Engine().(*bor.Bor)
	defer _bor.Close()

	block := init.genesis.ToBlock()
	span0 := createMockSpan(addr, chain.Config().ChainID.String())
	borValSet := borSpan.ConvertHeimdallValSetToBorValSet(span0.ValidatorSet)
	currentValidators := borValSet.Validators
	_bor.SetSpanner(getMockedSpanner(t, currentValidators))

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	h := createMockHeimdall(ctrl, &span0, loadSpanFromFile(t))

	// See TestFetchStateSyncEvents_PostMadhugiriHF for how to is derived.
	fromID := uint64(1)
	to := int64(chain.GetHeaderByNumber(0).Time) + 9 - stateSyncConfirmationDelay
	eventCount := 3

	sample := getSampleEventRecord(t)
	sample.Contract = depositTokenAddr
	sample.Time = time.Unix(to-int64(eventCount+1), 0)
	eventRecords := generateFakeStateSyncEvents(sample, eventCount)

	h.EXPECT().StateSyncEvents(gomock.Any(), fromID, to).Return(eventRecords, nil).AnyTimes()
	h.EXPECT().StateSyncEvents(gomock.Any(), fromID+uint64(eventCount), to).Return(nil, nil).AnyTimes()
	h.EXPECT().GetLatestSpan(gomock.Any()).Return(nil, fmt.Errorf("span not found")).AnyTimes()
	_bor.SetHeimdallClient(h)

	for i := uint64(1); i <= sprintSize; i++ {
		block = buildNextBlock(t, _bor, chain, block, nil, init.genesis.Config.Bor, nil, currentValidators, false, nil, nil)
		insertNewBlock(t, chain, block)
	}
	require.True(t, chain.Config().IsAmsterdam(block.Number()))
	require.True(t, chain.Config().Bor.IsChicago(block.Number()))

	txs := chain.GetBlockByNumber(block.NumberU64()).Transactions()
	require.Len(t, txs, 1)
	require.Equal(t, uint8(types.StateSyncTxType), txs[0].Type())

	statedb, err := chain.State()
	require.NoError(t, err)
	for _, ev := range eventRecords {
		require.Equal(t, common.BigToHash(big.NewInt(1)), statedb.GetState(depositTokenAddr, common.BigToHash(new(big.Int).SetUint64(ev.ID))), "deposit %d", ev.ID)
	}
}
