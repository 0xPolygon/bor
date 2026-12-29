package core

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/triedb"
)

func TestChain2HeadEvent(t *testing.T) {
	var (
		db      = rawdb.NewMemoryDatabase()
		key1, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		addr1   = crypto.PubkeyToAddress(key1.PublicKey)
		gspec   = &Genesis{
			Config: params.TestChainConfig,
			Alloc:  GenesisAlloc{addr1: {Balance: big.NewInt(10000000000000000)}},
		}
		genesis = gspec.MustCommit(db, triedb.NewDatabase(db, triedb.HashDefaults))
		signer  = types.LatestSigner(gspec.Config)
	)

	blockchain, _ := NewBlockChain(db, gspec, ethash.NewFaker(), DefaultConfig())
	defer blockchain.Stop()

	chain2HeadCh := make(chan Chain2HeadEvent, 64)
	blockchain.SubscribeChain2HeadEvent(chain2HeadCh)

	chain, _ := GenerateChain(gspec.Config, genesis, ethash.NewFaker(), db, 3, func(i int, gen *BlockGen) {})
	if _, err := blockchain.InsertChain(chain, false); err != nil {
		t.Fatalf("failed to insert chain: %v", err)
	}

	replacementBlocks, _ := GenerateChain(gspec.Config, genesis, ethash.NewFaker(), db, 4, func(i int, gen *BlockGen) {
		tx, err := types.SignTx(types.NewContractCreation(gen.TxNonce(addr1), new(big.Int), 1000000, gen.header.BaseFee, nil), signer, key1)

		if i == 2 {
			gen.OffsetTime(-9)
		}

		if err != nil {
			t.Fatalf("failed to create tx: %v", err)
		}

		gen.AddTx(tx)
	})

	if _, err := blockchain.InsertChain(replacementBlocks, false); err != nil {
		t.Fatalf("failed to insert chain: %v", err)
	}

	type eventTest struct {
		Type    string
		Added   []common.Hash
		Removed []common.Hash
	}

	readEvent := func(expect *eventTest) {
		select {
		case ev := <-chain2HeadCh:
			if ev.Type != expect.Type {
				t.Fatal("Type mismatch")
			}

			if len(ev.NewChain) != len(expect.Added) {
				t.Fatal("Newchain and Added Array Size don't match")
			}

			if len(ev.OldChain) != len(expect.Removed) {
				t.Fatal("Oldchain and Removed Array Size don't match")
			}

			for j := 0; j < len(ev.OldChain); j++ {
				if ev.OldChain[j].Hash() != expect.Removed[j] {
					t.Fatal("Oldchain hashes Do Not Match")
				}
			}

			for j := 0; j < len(ev.NewChain); j++ {
				if ev.NewChain[j].Hash() != expect.Added[j] {
					t.Fatalf("Newchain hashes Do Not Match %s %s", ev.NewChain[j].Hash(), expect.Added[j])
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timeout")
		}
	}

	// head event
	readEvent(&eventTest{
		Type: Chain2HeadCanonicalEvent,
		Added: []common.Hash{
			chain[0].Hash(),
			chain[1].Hash(),
			chain[2].Hash(),
		}})

	// fork event
	readEvent(&eventTest{
		Type: Chain2HeadForkEvent,
		Added: []common.Hash{
			replacementBlocks[0].Hash(),
		}})

	// fork event
	readEvent(&eventTest{
		Type: Chain2HeadForkEvent,
		Added: []common.Hash{
			replacementBlocks[1].Hash(),
		}})

	// reorg event
	//In this event the channel receives an array of Blocks in NewChain and OldChain
	readEvent(&eventTest{
		Type: Chain2HeadReorgEvent,
		Added: []common.Hash{
			replacementBlocks[2].Hash(),
			replacementBlocks[1].Hash(),
			replacementBlocks[0].Hash(),
		},
		Removed: []common.Hash{
			chain[2].Hash(),
			chain[1].Hash(),
			chain[0].Hash(),
		},
	})

	// head event
	readEvent(&eventTest{
		Type: Chain2HeadCanonicalEvent,
		Added: []common.Hash{
			replacementBlocks[2].Hash(),
			replacementBlocks[3].Hash(),
		}})
}

// stateSyncIDs returns the IDs of the given state-sync records.
func stateSyncIDs(records []*types.StateSyncData) []uint64 {
	var ids []uint64
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	return ids
}

// TestBlockStateSyncs checks which records the state-sync feed publishes for a
// block around the Madhugiri activation: before it the ones the engine stored
// for the block, from it on the ones the block's state-sync transaction
// carries, never the stored ones.
func TestBlockStateSyncs(t *testing.T) {
	var (
		carried   = []*types.StateSyncData{{ID: 1}, {ID: 2}}
		finalized = []*types.StateSyncData{{ID: 9}}
		stateSync = types.NewTx(&types.StateSyncTx{StateSyncData: carried})
		transfer  = types.NewTx(&types.LegacyTx{Nonce: 1, Gas: params.TxGas})
		borChain  = &params.ChainConfig{ChainID: big.NewInt(1), Bor: &params.BorConfig{MadhugiriBlock: big.NewInt(10)}}
	)
	tests := []struct {
		name   string
		config *params.ChainConfig
		number int64
		txs    types.Transactions
		want   []uint64
	}{
		{name: "not a bor chain", config: params.TestChainConfig, number: 10, txs: types.Transactions{transfer}, want: []uint64{9}},
		{name: "pre-Madhugiri", config: borChain, number: 9, txs: types.Transactions{transfer}, want: []uint64{9}},
		{name: "Madhugiri with state-sync tx", config: borChain, number: 10, txs: types.Transactions{transfer, stateSync}, want: []uint64{1, 2}},
		{name: "Madhugiri without state-sync tx", config: borChain, number: 10, txs: types.Transactions{transfer}, want: nil},
		{name: "Madhugiri empty block", config: borChain, number: 11, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bc := &BlockChain{chainConfig: tt.config}
			block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(tt.number)}).WithBody(types.Body{Transactions: tt.txs})
			require.Equal(t, tt.want, stateSyncIDs(bc.blockStateSyncs(block, finalized)))
		})
	}
}

// headerChainStateSyncer is an ethash faker whose Finalize, like Bor's, stores
// the state syncs a block commits on the header chain it finalizes against:
// records for block number at, none for any other block.
type headerChainStateSyncer struct {
	consensus.Engine
	at      uint64
	records []*types.StateSyncData
}

func (e *headerChainStateSyncer) Finalize(chain consensus.ChainHeaderReader, header *types.Header, state vm.StateDB, body *types.Body, receipts []*types.Receipt) ([]*types.Receipt, error) {
	var records []*types.StateSyncData
	if header.Number.Uint64() == e.at {
		records = e.records
	}
	if hc, ok := chain.(*HeaderChain); ok {
		hc.SetStateSync(records)
	}
	return e.Engine.Finalize(chain, header, state, body, receipts)
}

// newRacingProcessorsChain is NewBlockChain with both block processors
// executing, and finalizing, every block.
func newRacingProcessorsChain(db ethdb.Database, genesis *Genesis, engine consensus.Engine, cfg *BlockChainConfig) (*BlockChain, error) {
	return NewParallelBlockChain(db, genesis, engine, cfg, 2, false)
}

// TestInsertChainPublishesImportedStateSyncs checks that importing blocks
// publishes, once, the state syncs their Finalize stored on the header chain,
// on the normal, pipelined and parallel import paths, and not what local block
// production left in the BlockChain's own slot.
func TestInsertChainPublishesImportedStateSyncs(t *testing.T) {
	tests := []struct {
		name      string
		newChain  func(ethdb.Database, *Genesis, consensus.Engine, *BlockChainConfig) (*BlockChain, error)
		pipelined bool
	}{
		{name: "normal import", newChain: NewBlockChain},
		{name: "pipelined import", newChain: NewBlockChain, pipelined: true},
		{name: "parallel import", newChain: newRacingProcessorsChain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			genesis := &Genesis{Config: params.AllEthashProtocolChanges, BaseFee: big.NewInt(params.InitialBaseFee)}
			_, blocks, _ := GenerateChainWithGenesis(genesis, ethash.NewFaker(), 3, nil)

			engine := &headerChainStateSyncer{Engine: ethash.NewFaker(), at: 2, records: []*types.StateSyncData{{ID: 1}, {ID: 2}}}
			cfg := DefaultConfig()
			cfg.EnablePipelinedImportSRC = tt.pipelined
			chain, err := tt.newChain(rawdb.NewMemoryDatabase(), genesis, engine, cfg)
			require.NoError(t, err)
			defer chain.Stop()

			// What local block production would have left behind.
			chain.SetStateSync([]*types.StateSyncData{{ID: 9}})
			events := make(chan StateSyncEvent, 8)
			sub := chain.SubscribeStateSyncEvent(events)
			defer sub.Unsubscribe()

			_, err = chain.InsertChain(blocks, false)
			require.NoError(t, err)
			require.Equal(t, tt.pipelined, chain.GetLastFlatDiff() != nil, "pipelined import")
			// Feed sends are synchronous, so every event is queued by now.
			var got []uint64
			for len(events) > 0 {
				got = append(got, (<-events).Data.ID)
			}
			require.Equal(t, []uint64{1, 2}, got, "published state syncs")
		})
	}
}

// TestHeaderChainStateSyncConcurrentAccess lets the race detector check that
// the header chain's state-sync slot can be written from two goroutines at
// once, as the racing block processors and RPC re-executions do, while import
// reads it.
func TestHeaderChainStateSyncConcurrentAccess(t *testing.T) {
	hc := new(HeaderChain)
	records := []*types.StateSyncData{{ID: 1}}

	var writers sync.WaitGroup
	for range 2 {
		writers.Go(func() { hc.SetStateSync(records) })
	}
	hc.GetStateSync()
	writers.Wait()

	require.Equal(t, []uint64{1}, stateSyncIDs(hc.GetStateSync()))
}
