package miner

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestPendingSnapshotParent(t *testing.T) {
	engine := ethash.NewFaker()
	backend := newTestWorkerBackend(t, ethashChainConfig, engine, rawdb.NewMemoryDatabase())
	defer backend.chain.Stop()
	defer backend.txPool.Close()
	statedb, err := backend.chain.State()
	require.NoError(t, err)
	head := backend.chain.CurrentBlock()
	for _, offset := range []int64{0, 1, 2} {
		t.Run(big.NewInt(offset).String(), func(t *testing.T) {
			block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(offset), ParentHash: head.Hash()})
			w := &worker{chain: backend.chain, snapshotBlock: block, snapshotState: statedb}
			got, _, state := w.pending()
			if offset == 1 {
				require.Equal(t, block, got)
				require.NotNil(t, state)
				require.NotSame(t, statedb, state)
				require.Equal(t, block, w.pendingBlock())
			} else {
				require.Nil(t, got)
				require.Nil(t, state)
				require.Nil(t, w.pendingBlock())
			}
		})
	}
	_, blocks, _ := core.GenerateChainWithGenesis(backend.genesis, engine, 1, nil)
	w := &worker{chain: backend.chain, snapshotBlock: types.NewBlockWithHeader(&types.Header{
		Number: big.NewInt(1), ParentHash: head.Hash(),
	}), snapshotState: statedb}
	_, err = backend.chain.InsertChain(blocks, false)
	require.NoError(t, err)
	block, receipts, state := w.pending()
	require.Nil(t, block)
	require.Nil(t, receipts)
	require.Nil(t, state)
	require.Nil(t, w.pendingBlock())
}

func TestPendingSnapshotSameHeightReorg(t *testing.T) {
	engine := ethash.NewFaker()
	backend := newTestWorkerBackend(t, ethashChainConfig, engine, rawdb.NewMemoryDatabase())
	defer backend.chain.Stop()
	defer backend.txPool.Close()
	_, original, _ := core.GenerateChainWithGenesis(backend.genesis, engine, 1, nil)
	_, err := backend.chain.InsertChain(original, false)
	require.NoError(t, err)
	statedb, err := backend.chain.State()
	require.NoError(t, err)
	w := &worker{chain: backend.chain, snapshotBlock: types.NewBlockWithHeader(&types.Header{
		Number: big.NewInt(2), ParentHash: original[0].Hash(),
	}), snapshotState: statedb}
	require.NotNil(t, w.pendingBlock())
	_, replacement, _ := core.GenerateChainWithGenesis(backend.genesis, engine, 1, func(_ int, b *core.BlockGen) {
		b.OffsetTime(-9)
	})
	_, err = backend.chain.InsertChain(replacement, false)
	require.NoError(t, err)
	require.Equal(t, replacement[0].Hash(), backend.chain.CurrentBlock().Hash())
	block, receipts, state := w.pending()
	require.Nil(t, block)
	require.Nil(t, receipts)
	require.Nil(t, state)
	require.Nil(t, w.pendingBlock())
}

func TestPendingSnapshotAbsent(t *testing.T) {
	snapshot, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	w := &worker{snapshotState: snapshot}
	require.Nil(t, w.pendingBlock())
	block, receipts, statedb := w.pending()
	require.Nil(t, block)
	require.Nil(t, receipts)
	require.Nil(t, statedb)
	w.chain = new(core.BlockChain)
	w.snapshotBlock = types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)})
	require.Nil(t, w.pendingBlock())
}
