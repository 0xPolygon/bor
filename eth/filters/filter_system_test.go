// Copyright 2016 The go-ethereum Authors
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

package filters

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/filtermaps"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/triedb"
)

type testBackend struct {
	db              ethdb.Database
	fm              *filtermaps.FilterMaps
	txFeed          event.Feed
	logsFeed        event.Feed
	rmLogsFeed      event.Feed
	pendingLogsFeed event.Feed
	chainFeed       event.Feed
	pendingBlock    *types.Block
	pendingReceipts types.Receipts
	pendingError    error

	stateSyncFeed event.Feed
	chainConfig   *params.ChainConfig
}

func (b *testBackend) SubscribeStateSyncEvent(ch chan<- core.StateSyncEvent) event.Subscription {
	return b.stateSyncFeed.Subscribe(ch)
}

func (b *testBackend) ChainConfig() *params.ChainConfig {
	if b.chainConfig != nil {
		return b.chainConfig
	}

	return params.TestChainConfig
}

func (b *testBackend) CurrentHeader() *types.Header {
	hdr, _ := b.HeaderByNumber(context.TODO(), rpc.LatestBlockNumber)
	return hdr
}

func (b *testBackend) CurrentBlock() *types.Header {
	return b.CurrentHeader()
}

func (b *testBackend) ChainDb() ethdb.Database {
	return b.db
}

func (b *testBackend) GetCanonicalHash(number uint64) common.Hash {
	return rawdb.ReadCanonicalHash(b.db, number)
}

func (b *testBackend) GetHeader(hash common.Hash, number uint64) *types.Header {
	hdr, _ := b.HeaderByHash(context.Background(), hash)
	return hdr
}

func (b *testBackend) GetReceiptsByHash(hash common.Hash) types.Receipts {
	r, _ := b.GetReceipts(context.Background(), hash)
	return r
}

func (b *testBackend) GetRawReceipts(hash common.Hash, number uint64) types.Receipts {
	return rawdb.ReadRawReceipts(b.db, hash, number)
}

func (b *testBackend) HeaderByNumber(ctx context.Context, blockNr rpc.BlockNumber) (*types.Header, error) {
	var (
		hash common.Hash
		num  uint64
	)

	// nolint:exhaustive
	switch blockNr {
	case rpc.LatestBlockNumber:
		hash = rawdb.ReadHeadBlockHash(b.db)
		number, ok := rawdb.ReadHeaderNumber(b.db, hash)
		if !ok {
			//nolint:nilnil
			return nil, nil
		}
		num = number
	case rpc.FinalizedBlockNumber:
		hash = rawdb.ReadFinalizedBlockHash(b.db)
		number, ok := rawdb.ReadHeaderNumber(b.db, hash)
		if !ok {
			return nil, nil
		}
		num = number
	case rpc.SafeBlockNumber:
		return nil, errors.New("safe block not found")
	case rpc.PendingBlockNumber:
		if b.pendingBlock == nil {
			return nil, nil
		}
		return b.pendingBlock.Header(), nil
	default:
		num = uint64(blockNr)
		hash = rawdb.ReadCanonicalHash(b.db, num)
	}

	return rawdb.ReadHeader(b.db, hash, num), nil
}

func (b *testBackend) HeaderByHash(_ context.Context, hash common.Hash) (*types.Header, error) {
	number, ok := rawdb.ReadHeaderNumber(b.db, hash)
	if !ok {
		//nolint:nilnil
		return nil, nil
	}
	return rawdb.ReadHeader(b.db, hash, number), nil
}

func (b *testBackend) GetBody(ctx context.Context, hash common.Hash, number rpc.BlockNumber) (*types.Body, error) {
	if body := rawdb.ReadBody(b.db, hash, uint64(number)); body != nil {
		return body, nil
	}

	return nil, errors.New("block body not found")
}

func (b *testBackend) GetReceipts(_ context.Context, hash common.Hash) (types.Receipts, error) {
	if b.pendingError != nil {
		return nil, b.pendingError
	}
	if b.pendingBlock != nil && b.pendingBlock.Hash() == hash {
		return b.pendingReceipts, nil
	}
	if number, ok := rawdb.ReadHeaderNumber(b.db, hash); ok {
		if header := rawdb.ReadHeader(b.db, hash, number); header != nil {
			return rawdb.ReadReceipts(b.db, hash, number, header.Time, params.TestChainConfig), nil
		}
	}

	return nil, nil
}

func (b *testBackend) GetLogs(_ context.Context, hash common.Hash, number uint64) ([][]*types.Log, error) {
	logs := rawdb.ReadLogs(b.db, hash, number)
	return logs, nil
}

func (b *testBackend) SubscribeNewTxsEvent(ch chan<- core.NewTxsEvent) event.Subscription {
	return b.txFeed.Subscribe(ch)
}

func (b *testBackend) SubscribeRemovedLogsEvent(ch chan<- core.RemovedLogsEvent) event.Subscription {
	return b.rmLogsFeed.Subscribe(ch)
}

func (b *testBackend) SubscribeLogsEvent(ch chan<- []*types.Log) event.Subscription {
	return b.logsFeed.Subscribe(ch)
}

func (b *testBackend) SubscribePendingLogsEvent(ch chan<- []*types.Log) event.Subscription {
	return b.pendingLogsFeed.Subscribe(ch)
}

func (b *testBackend) SubscribeChainEvent(ch chan<- core.ChainEvent) event.Subscription {
	return b.chainFeed.Subscribe(ch)
}

func (b *testBackend) CurrentView() *filtermaps.ChainView {
	head := b.CurrentBlock()
	return filtermaps.NewChainView(b, head.Number.Uint64(), head.Hash())
}

func (b *testBackend) NewMatcherBackend() filtermaps.MatcherBackend {
	return b.fm.NewMatcherBackend()
}

func (b *testBackend) GetBorBlockReceipt(_ context.Context, blockHash common.Hash) (*types.Receipt, error) {
	number, ok := rawdb.ReadHeaderNumber(b.db, blockHash)
	if !ok {
		return &types.Receipt{}, nil
	}

	receipt := rawdb.ReadBorReceipt(b.db, blockHash, number, nil)
	if receipt == nil {
		return &types.Receipt{}, nil
	}

	return receipt, nil
}

func (b *testBackend) GetBorBlockLogs(ctx context.Context, blockHash common.Hash) ([]*types.Log, error) {
	receipt, err := b.GetBorBlockReceipt(ctx, blockHash)
	if err != nil {
		return []*types.Log{}, err
	}

	if receipt == nil {
		return []*types.Log{}, nil
	}

	return receipt.Logs, nil
}

func (b *testBackend) startFilterMaps(history uint64, disabled bool, params filtermaps.Params) {
	head := b.CurrentBlock()
	chainView := filtermaps.NewChainView(b, head.Number.Uint64(), head.Hash())
	config := filtermaps.Config{
		History:        history,
		Disabled:       disabled,
		ExportFileName: "",
	}
	b.fm, _ = filtermaps.NewFilterMaps(b.db, chainView, 0, 0, params, config)
	b.fm.Start()
	b.fm.WaitIdle()
}

func (b *testBackend) stopFilterMaps() {
	b.fm.Stop()
	b.fm = nil
}

func (b *testBackend) setPending(block *types.Block, receipts types.Receipts) {
	b.pendingBlock = block
	b.pendingReceipts = receipts
}

func (b *testBackend) HistoryPruningCutoff() uint64 {
	return 0
}

func newTestFilterSystem(db ethdb.Database, cfg Config) (*testBackend, *FilterSystem) {
	backend := &testBackend{db: db}
	sys := NewFilterSystem(backend, cfg)

	return backend, sys
}

// TestBlockSubscription tests if a block subscription returns block hashes for posted chain events.
// It creates multiple subscriptions:
// - one at the start and should receive all posted chain events and a second (blockHashes)
// - one that is created after a cutoff moment and uninstalled after a second cutoff moment (blockHashes[cutoff1:cutoff2])
// - one that is created after the second cutoff moment (blockHashes[cutoff2:])
func TestBlockSubscription(t *testing.T) {
	t.Parallel()

	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{})
		api          = NewFilterAPI(sys, true)
		genesis      = &core.Genesis{
			Config:  params.TestChainConfig,
			BaseFee: big.NewInt(params.InitialBaseFee),
		}
		_, chain, _ = core.GenerateChainWithGenesis(genesis, ethash.NewFaker(), 10, func(i int, gen *core.BlockGen) {})
		chainEvents []core.ChainEvent
	)

	for _, blk := range chain {
		chainEvents = append(chainEvents, core.ChainEvent{Header: blk.Header()})
	}

	chan0 := make(chan *types.Header)
	sub0 := api.events.SubscribeNewHeads(chan0)
	chan1 := make(chan *types.Header)
	sub1 := api.events.SubscribeNewHeads(chan1)

	go func() { // simulate client
		i1, i2 := 0, 0
		for i1 != len(chainEvents) || i2 != len(chainEvents) {
			select {
			case header := <-chan0:
				if chainEvents[i1].Header.Hash() != header.Hash() {
					t.Errorf("sub0 received invalid hash on index %d, want %x, got %x", i1, chainEvents[i1].Header.Hash(), header.Hash())
				}

				i1++
			case header := <-chan1:
				if chainEvents[i2].Header.Hash() != header.Hash() {
					t.Errorf("sub1 received invalid hash on index %d, want %x, got %x", i2, chainEvents[i2].Header.Hash(), header.Hash())
				}

				i2++
			}
		}

		sub0.Unsubscribe()
		sub1.Unsubscribe()
	}()

	time.Sleep(1 * time.Second)

	for _, e := range chainEvents {
		backend.chainFeed.Send(e)
	}

	<-sub0.Err()
	<-sub1.Err()
}

// TestPendingTxFilter tests whether pending tx filters retrieve all pending transactions that are posted to the event mux.
func TestPendingTxFilter(t *testing.T) {
	t.Parallel()

	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{})
		api          = NewFilterAPI(sys, true)

		transactions = []*types.Transaction{
			types.NewTransaction(0, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
			types.NewTransaction(1, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
			types.NewTransaction(2, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
			types.NewTransaction(3, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
			types.NewTransaction(4, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
		}

		hashes []common.Hash
	)

	fid0, err := api.NewPendingTransactionFilter(nil)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(1 * time.Second)
	backend.txFeed.Send(core.NewTxsEvent{Txs: transactions})

	timeout := time.Now().Add(1 * time.Second)

	for {
		results, err := api.GetFilterChanges(fid0)
		if err != nil {
			t.Fatalf("Unable to retrieve logs: %v", err)
		}

		h := results.([]common.Hash)

		hashes = append(hashes, h...)
		if len(hashes) >= len(transactions) {
			break
		}
		// check timeout
		if time.Now().After(timeout) {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	if len(hashes) != len(transactions) {
		t.Errorf("invalid number of transactions, want %d transactions(s), got %d", len(transactions), len(hashes))
		return
	}

	for i := range hashes {
		if hashes[i] != transactions[i].Hash() {
			t.Errorf("hashes[%d] invalid, want %x, got %x", i, transactions[i].Hash(), hashes[i])
		}
	}
}

// TestPendingTxFilterFullTx tests whether pending tx filters retrieve all pending transactions that are posted to the event mux.
func TestPendingTxFilterFullTx(t *testing.T) {
	t.Parallel()

	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{})
		api          = NewFilterAPI(sys, true)

		transactions = []*types.Transaction{
			types.NewTransaction(0, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
			types.NewTransaction(1, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
			types.NewTransaction(2, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
			types.NewTransaction(3, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
			types.NewTransaction(4, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil),
		}

		txs []*ethapi.RPCTransaction
	)

	fullTx := true
	fid0, err := api.NewPendingTransactionFilter(&fullTx)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(1 * time.Second)
	backend.txFeed.Send(core.NewTxsEvent{Txs: transactions})

	timeout := time.Now().Add(1 * time.Second)

	for {
		results, err := api.GetFilterChanges(fid0)
		if err != nil {
			t.Fatalf("Unable to retrieve logs: %v", err)
		}

		tx := results.([]*ethapi.RPCTransaction)

		txs = append(txs, tx...)
		if len(txs) >= len(transactions) {
			break
		}
		// check timeout
		if time.Now().After(timeout) {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	if len(txs) != len(transactions) {
		t.Errorf("invalid number of transactions, want %d transactions(s), got %d", len(transactions), len(txs))
		return
	}

	for i := range txs {
		if txs[i].Hash != transactions[i].Hash() {
			t.Errorf("hashes[%d] invalid, want %x, got %x", i, transactions[i].Hash(), txs[i].Hash)
		}
	}
}

// TestLogFilterCreation test whether a given filter criteria makes sense.
// If not it must return an error.
func TestLogFilterCreation(t *testing.T) {
	var (
		db     = rawdb.NewMemoryDatabase()
		_, sys = newTestFilterSystem(db, Config{})
		api    = NewFilterAPI(sys, true)

		testCases = []struct {
			crit    FilterCriteria
			success bool
		}{
			// defaults
			{FilterCriteria{}, true},
			// valid block number range
			{FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(2)}, true},
			// "mined" block range to pending
			{FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(rpc.LatestBlockNumber.Int64())}, true},
			// earliest block range
			{FilterCriteria{FromBlock: big.NewInt(rpc.EarliestBlockNumber.Int64()), ToBlock: big.NewInt(rpc.EarliestBlockNumber.Int64())}, true},
			// from block "higher" than to block
			{FilterCriteria{FromBlock: big.NewInt(2), ToBlock: big.NewInt(1)}, false},
			// from block "higher" than earliest to block
			{FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(rpc.EarliestBlockNumber.Int64())}, false},
			// from block "higher" than to block
			{FilterCriteria{FromBlock: big.NewInt(rpc.LatestBlockNumber.Int64()), ToBlock: big.NewInt(100)}, false},
			// from block "higher" than to block
			{FilterCriteria{FromBlock: big.NewInt(rpc.PendingBlockNumber.Int64()), ToBlock: big.NewInt(100)}, false},
			// from block "higher" than to block
			{FilterCriteria{FromBlock: big.NewInt(rpc.PendingBlockNumber.Int64()), ToBlock: big.NewInt(rpc.LatestBlockNumber.Int64())}, false},
			// topics more than 4
			{FilterCriteria{Topics: [][]common.Hash{{}, {}, {}, {}, {}}}, false},
		}
	)

	for i, test := range testCases {
		id, err := api.NewFilter(test.crit)
		if err != nil && test.success {
			t.Errorf("expected filter creation for case %d to success, got %v", i, err)
		}

		if err == nil {
			api.UninstallFilter(id)

			if !test.success {
				t.Errorf("expected testcase %d to fail with an error", i)
			}
		}
	}
}

// TestInvalidLogFilterCreation tests whether invalid filter log criteria results in an error
// when the filter is created.
func TestInvalidLogFilterCreation(t *testing.T) {
	t.Parallel()

	var (
		db     = rawdb.NewMemoryDatabase()
		_, sys = newTestFilterSystem(db, Config{LogQueryLimit: 1000})
		api    = NewFilterAPI(sys, true)
	)

	// different situations where log filter creation should fail.
	// Reason: fromBlock > toBlock
	testCases := []FilterCriteria{
		0: {FromBlock: big.NewInt(rpc.PendingBlockNumber.Int64()), ToBlock: big.NewInt(rpc.LatestBlockNumber.Int64())},
		1: {FromBlock: big.NewInt(rpc.PendingBlockNumber.Int64()), ToBlock: big.NewInt(100)},
		2: {FromBlock: big.NewInt(rpc.LatestBlockNumber.Int64()), ToBlock: big.NewInt(100)},
		3: {Topics: [][]common.Hash{{}, {}, {}, {}, {}}},
		4: {Addresses: make([]common.Address, api.logQueryLimit+1)},
	}

	for i, test := range testCases {
		if _, err := api.NewFilter(test); err == nil {
			t.Errorf("Expected NewFilter for case #%d to fail", i)
		}
	}
}

// TestInvalidGetLogsRequest tests invalid getLogs requests
func TestInvalidGetLogsRequest(t *testing.T) {
	t.Parallel()

	var (
		genesis = &core.Genesis{
			Config:  params.TestChainConfig,
			BaseFee: big.NewInt(params.InitialBaseFee),
		}
		db, blocks, _    = core.GenerateChainWithGenesis(genesis, ethash.NewFaker(), 10, func(i int, gen *core.BlockGen) {})
		backend, sys     = newTestFilterSystem(db, Config{LogQueryLimit: 10})
		api              = NewFilterAPI(sys, true)
		blockHash        = blocks[0].Hash()
		unknownBlockHash = common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	)

	backend.chainConfig = params.BorUnittestChainConfig

	// Insert the blocks into the chain so filter can look them up
	blockchain, err := core.NewBlockChain(db, genesis, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatalf("failed to create tester chain: %v", err)
	}
	if n, err := blockchain.InsertChain(blocks, false); err != nil {
		t.Fatalf("block %d: failed to insert into chain: %v", n, err)
	}

	type testcase struct {
		f   FilterCriteria
		err error
	}
	testCases := []testcase{
		{
			f:   FilterCriteria{BlockHash: &blockHash, FromBlock: big.NewInt(100)},
			err: errBlockHashWithRange,
		},
		{
			f:   FilterCriteria{BlockHash: &blockHash, ToBlock: big.NewInt(500)},
			err: errBlockHashWithRange,
		},
		{
			f:   FilterCriteria{BlockHash: &blockHash, FromBlock: big.NewInt(rpc.LatestBlockNumber.Int64())},
			err: errBlockHashWithRange,
		},
		{
			f:   FilterCriteria{BlockHash: &unknownBlockHash},
			err: errUnknownBlock,
		},
		{
			f:   FilterCriteria{BlockHash: &blockHash, Topics: [][]common.Hash{{}, {}, {}, {}, {}}},
			err: errExceedMaxTopics,
		},
		{
			f:   FilterCriteria{BlockHash: &blockHash, Topics: [][]common.Hash{{}, {}, {}, {}, {}}},
			err: errExceedMaxTopics,
		},
		{
			f:   FilterCriteria{BlockHash: &blockHash, Addresses: make([]common.Address, api.logQueryLimit+1)},
			err: errExceedLogQueryLimit,
		},
	}

	for i, test := range testCases {
		_, err := api.GetLogs(t.Context(), test.f)
		if !errors.Is(err, test.err) {
			t.Errorf("case %d: wrong error: %q\nwant: %q", i, err, test.err)
		}
	}

	// eth_getBorBlockLogs applies the same LogQueryLimit.
	for i, f := range []FilterCriteria{
		{Addresses: make([]common.Address, api.logQueryLimit+1)},
		{Topics: [][]common.Hash{nil, make([]common.Hash, api.logQueryLimit+1)}},
	} {
		if _, err := api.GetBorBlockLogs(t.Context(), f); !errors.Is(err, errExceedLogQueryLimit) {
			t.Errorf("bor case %d: wrong error: %q\nwant: %q", i, err, errExceedLogQueryLimit)
		}
	}
}

// TestInvalidGetRangeLogsRequest tests getLogs with invalid block range
func TestInvalidGetRangeLogsRequest(t *testing.T) {
	t.Parallel()

	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{})
		api          = NewFilterAPI(sys, true)
	)

	backend.chainConfig = params.BorTestChainConfig

	if _, err := api.GetLogs(t.Context(), FilterCriteria{FromBlock: big.NewInt(2), ToBlock: big.NewInt(1)}); err != errInvalidBlockRange {
		t.Errorf("Expected Logs for invalid range return error, but got: %v", err)
	}

	// GetBorBlockLogs has the same range guard (fromBlock > toBlock → error) and
	// must reject it independently — the previous branch only covered GetLogs.
	// This is reached before the backend.CurrentHeader() call, so the empty-DB
	// fixture above is sufficient.
	if _, err := api.GetBorBlockLogs(t.Context(), FilterCriteria{FromBlock: big.NewInt(2), ToBlock: big.NewInt(1)}); err != errInvalidBlockRange {
		t.Errorf("Expected GetBorBlockLogs for invalid range to return errInvalidBlockRange, but got: %v", err)
	}
}

// TestExceedLogQueryLimit tests getLogs with too many addresses or topics
func TestExceedLogQueryLimit(t *testing.T) {
	t.Parallel()

	// Test with custom config (LogQueryLimit = 5 for easier testing)
	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{LogQueryLimit: 5})
		api          = NewFilterAPI(sys, true)
		gspec        = &core.Genesis{
			Config:  params.TestChainConfig,
			Alloc:   types.GenesisAlloc{},
			BaseFee: big.NewInt(params.InitialBaseFee),
		}
	)

	_, err := gspec.Commit(db, triedb.NewDatabase(db, nil))
	if err != nil {
		t.Fatal(err)
	}
	chain, _ := core.GenerateChain(gspec.Config, gspec.ToBlock(), ethash.NewFaker(), db, 1000, func(i int, gen *core.BlockGen) {})

	options := core.DefaultConfig().WithStateScheme(rawdb.HashScheme)
	options.TxLookupLimit = 0 // index all txs
	bc, err := core.NewBlockChain(db, gspec, ethash.NewFaker(), options)
	if err != nil {
		t.Fatal(err)
	}
	_, err = bc.InsertChain(chain[:600], false)
	if err != nil {
		t.Fatal(err)
	}

	backend.startFilterMaps(200, false, filtermaps.RangeTestParams)
	defer backend.stopFilterMaps()

	addresses := make([]common.Address, 6)
	for i := range addresses {
		addresses[i] = common.HexToAddress("0x1234567890123456789012345678901234567890")
	}

	topics := make([]common.Hash, 6)
	for i := range topics {
		topics[i] = common.HexToHash("0x123456789012345678901234567890123456789001234567890012345678901234")
	}

	// Test that 5 addresses do not result in error
	// Add FromBlock and ToBlock to make it similar to other invalid tests
	if _, err := api.GetLogs(t.Context(), FilterCriteria{
		FromBlock: big.NewInt(0),
		ToBlock:   big.NewInt(100),
		Addresses: addresses[:5],
	}); err != nil {
		t.Errorf("Expected GetLogs with 5 addresses to return with no error, got: %v", err)
	}

	// Test that 6 addresses fails with correct error
	if _, err := api.GetLogs(t.Context(), FilterCriteria{
		FromBlock: big.NewInt(0),
		ToBlock:   big.NewInt(100),
		Addresses: addresses,
	}); err != errExceedLogQueryLimit {
		t.Errorf("Expected GetLogs with 6 addresses to return errExceedLogQueryLimit, got: %v", err)
	}

	// Test that 5 topics at one position do not result in error
	if _, err := api.GetLogs(t.Context(), FilterCriteria{
		FromBlock: big.NewInt(0),
		ToBlock:   big.NewInt(100),
		Addresses: addresses[:1],
		Topics:    [][]common.Hash{topics[:5]},
	}); err != nil {
		t.Errorf("Expected GetLogs with 5 topics at one position to return with no error, got: %v", err)
	}

	// Test that 6 topics at one position fails with correct error
	if _, err := api.GetLogs(t.Context(), FilterCriteria{
		FromBlock: big.NewInt(0),
		ToBlock:   big.NewInt(100),
		Addresses: addresses[:1],
		Topics:    [][]common.Hash{topics},
	}); err != errExceedLogQueryLimit {
		t.Errorf("Expected GetLogs with 6 topics at one position to return errExceedLogQueryLimit, got: %v", err)
	}
}

// TestLogFilter tests whether log filters match the correct logs that are posted to the event feed.
func TestLogFilter(t *testing.T) {
	t.Parallel()

	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{})
		api          = NewFilterAPI(sys, true)

		firstAddr      = common.HexToAddress("0x1111111111111111111111111111111111111111")
		secondAddr     = common.HexToAddress("0x2222222222222222222222222222222222222222")
		thirdAddress   = common.HexToAddress("0x3333333333333333333333333333333333333333")
		notUsedAddress = common.HexToAddress("0x9999999999999999999999999999999999999999")
		firstTopic     = common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
		secondTopic    = common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222")
		notUsedTopic   = common.HexToHash("0x9999999999999999999999999999999999999999999999999999999999999999")

		allLogs = []*types.Log{
			{Address: firstAddr},
			{Address: firstAddr, Topics: []common.Hash{firstTopic}, BlockNumber: 1},
			{Address: secondAddr, Topics: []common.Hash{firstTopic}, BlockNumber: 1},
			{Address: thirdAddress, Topics: []common.Hash{secondTopic}, BlockNumber: 2},
			{Address: thirdAddress, Topics: []common.Hash{secondTopic}, BlockNumber: 3},
		}
		pendingLogs = []*types.Log{{Address: secondAddr, Topics: []common.Hash{secondTopic}}}

		testCases = []struct {
			crit     FilterCriteria
			expected []*types.Log
			id       rpc.ID
		}{
			// match all
			0: {FilterCriteria{}, allLogs, ""},
			// match none due to no matching addresses
			1: {FilterCriteria{Addresses: []common.Address{{}, notUsedAddress}, Topics: [][]common.Hash{nil}}, []*types.Log{}, ""},
			// match logs based on addresses, ignore topics
			2: {FilterCriteria{Addresses: []common.Address{firstAddr}}, allLogs[:2], ""},
			// match none due to no matching topics (match with address)
			3: {FilterCriteria{Addresses: []common.Address{secondAddr}, Topics: [][]common.Hash{{notUsedTopic}}}, []*types.Log{}, ""},
			// match logs based on addresses and topics
			4: {FilterCriteria{Addresses: []common.Address{thirdAddress}, Topics: [][]common.Hash{{firstTopic, secondTopic}}}, allLogs[3:5], ""},
			// match logs based on multiple addresses and "or" topics
			5: {FilterCriteria{Addresses: []common.Address{secondAddr, thirdAddress}, Topics: [][]common.Hash{{firstTopic, secondTopic}}}, allLogs[2:5], ""},
			// all "mined" logs with block num >= 2
			6: {FilterCriteria{FromBlock: big.NewInt(2), ToBlock: big.NewInt(rpc.LatestBlockNumber.Int64())}, allLogs[3:], ""},
			// all "mined" logs
			7: {FilterCriteria{ToBlock: big.NewInt(rpc.LatestBlockNumber.Int64())}, allLogs, ""},
			// all "mined" logs with 1>= block num <=2 and topic secondTopic
			8: {FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(2), Topics: [][]common.Hash{{secondTopic}}}, allLogs[3:4], ""},
			// match all logs due to wildcard topic
			9:  {FilterCriteria{Topics: [][]common.Hash{nil}}, allLogs[1:], ""},
			10: {FilterCriteria{Pending: true}, pendingLogs, ""},
			// "mined" logs in the earliest..earliest range, same as 0x0..0x0
			11: {FilterCriteria{FromBlock: big.NewInt(rpc.EarliestBlockNumber.Int64()), ToBlock: big.NewInt(rpc.EarliestBlockNumber.Int64())}, allLogs[:1], ""},
		}
	)

	// create all filters
	for i := range testCases {
		testCases[i].id, _ = api.NewFilter(testCases[i].crit)
	}

	// raise events
	time.Sleep(1 * time.Second)

	if nsend := backend.logsFeed.Send(allLogs); nsend == 0 {
		t.Fatal("Logs event not delivered")
	}

	if nsend := backend.pendingLogsFeed.Send(pendingLogs); nsend == 0 {
		t.Fatal("Pending logs event not delivered")
	}

	for i, tt := range testCases {
		var fetched []*types.Log

		timeout := time.Now().Add(1 * time.Second)

		for { // fetch all expected logs
			results, err := api.GetFilterChanges(tt.id)
			if err != nil {
				t.Fatalf("test %d: unable to fetch logs: %v", i, err)
			}

			fetched = append(fetched, results.([]*types.Log)...)
			if len(fetched) >= len(tt.expected) {
				break
			}
			// check timeout
			if time.Now().After(timeout) {
				break
			}

			time.Sleep(100 * time.Millisecond)
		}

		if len(fetched) != len(tt.expected) {
			t.Errorf("invalid number of logs for case %d, want %d log(s), got %d", i, len(tt.expected), len(fetched))
			return
		}

		for l := range fetched {
			if fetched[l].Removed {
				t.Errorf("expected log not to be removed for log %d in case %d", l, i)
			}

			if !reflect.DeepEqual(fetched[l], tt.expected[l]) {
				t.Errorf("invalid log on index %d for case %d", l, i)
			}
		}
	}
}

// TestPendingTxFilterDeadlock tests if the event loop hangs when pending
// txes arrive at the same time that one of multiple filters is timing out.
// Please refer to #22131 for more details.
func TestPendingTxFilterDeadlock(t *testing.T) {
	t.Parallel()

	timeout := 100 * time.Millisecond

	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{Timeout: timeout})
		api          = NewFilterAPI(sys, true)
		done         = make(chan struct{})
	)

	go func() {
		// Bombard feed with txes until signal was received to stop
		i := uint64(0)

		for {
			select {
			case <-done:
				return
			default:
			}

			tx := types.NewTransaction(i, common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268"), new(big.Int), 0, new(big.Int), nil)
			backend.txFeed.Send(core.NewTxsEvent{Txs: []*types.Transaction{tx}})

			i++
		}
	}()

	// Create a bunch of filters that will
	// timeout either in 100ms or 200ms
	subs := make([]*Subscription, 20)
	for i := range subs {
		fid, err := api.NewPendingTransactionFilter(nil)
		if err != nil {
			t.Fatal(err)
		}
		api.filtersMu.Lock()
		f, ok := api.filters[fid]
		api.filtersMu.Unlock()
		if !ok {
			t.Fatalf("Filter %s should exist", fid)
		}
		subs[i] = f.s
		// Wait for at least one tx to arrive in filter
		for {
			hashes, err := api.GetFilterChanges(fid)
			if err != nil {
				t.Fatalf("Filter should exist: %v\n", err)
			}

			if len(hashes.([]common.Hash)) > 0 {
				break
			}

			runtime.Gosched()
		}
	}

	// Wait until filters have timed out and have been uninstalled.
	for _, sub := range subs {
		select {
		case <-sub.Err():
		case <-time.After(1 * time.Second):
			t.Fatalf("Filter timeout is hanging")
		}
	}
}

// TestTransactionReceiptsSubscription tests the transaction receipts subscription functionality
func TestTransactionReceiptsSubscription(t *testing.T) {
	t.Parallel()

	const txNum = 5

	// Setup test environment
	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{})
		api          = NewFilterAPI(sys, true)
		key1, _      = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		addr1        = crypto.PubkeyToAddress(key1.PublicKey)
		signer       = types.NewLondonSigner(big.NewInt(1))
		genesis      = &core.Genesis{
			Alloc:   types.GenesisAlloc{addr1: {Balance: big.NewInt(1000000000000000000)}}, // 1 ETH
			Config:  params.TestChainConfig,
			BaseFee: big.NewInt(params.InitialBaseFee),
		}
		_, chain, _ = core.GenerateChainWithGenesis(genesis, ethash.NewFaker(), 1, func(i int, gen *core.BlockGen) {
			// Add transactions to the block
			for j := 0; j < txNum; j++ {
				toAddr := common.HexToAddress("0xb794f5ea0ba39494ce83a213fffba74279579268")
				tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
					Nonce:    uint64(j),
					GasPrice: gen.BaseFee(),
					Gas:      21000,
					To:       &toAddr,
					Value:    big.NewInt(1000),
					Data:     nil,
				}), signer, key1)
				gen.AddTx(tx)
			}
		})
	)

	// Insert the blocks into the chain
	blockchain, err := core.NewBlockChain(db, genesis, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatalf("failed to create tester chain: %v", err)
	}
	if n, err := blockchain.InsertChain(chain, false); err != nil {
		t.Fatalf("block %d: failed to insert into chain: %v", n, err)
	}

	// Prepare test data
	receipts := blockchain.GetReceiptsByHash(chain[0].Hash())
	if receipts == nil {
		t.Fatalf("failed to get receipts")
	}

	chainEvent := core.ChainEvent{
		Header:       chain[0].Header(),
		Receipts:     receipts,
		Transactions: chain[0].Transactions(),
	}

	txHashes := make([]common.Hash, txNum)
	for i := 0; i < txNum; i++ {
		txHashes[i] = chain[0].Transactions()[i].Hash()
	}

	testCases := []struct {
		name                    string
		filterTxHashes          []common.Hash
		expectedReceiptTxHashes []common.Hash
		expectError             bool
	}{
		{
			name:                    "no filter - should return all receipts",
			filterTxHashes:          nil,
			expectedReceiptTxHashes: txHashes,
			expectError:             false,
		},
		{
			name:                    "single tx hash filter",
			filterTxHashes:          []common.Hash{txHashes[0]},
			expectedReceiptTxHashes: []common.Hash{txHashes[0]},
			expectError:             false,
		},
		{
			name:                    "multiple tx hashes filter",
			filterTxHashes:          []common.Hash{txHashes[0], txHashes[1], txHashes[2]},
			expectedReceiptTxHashes: []common.Hash{txHashes[0], txHashes[1], txHashes[2]},
			expectError:             false,
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			receiptsChan := make(chan []*ReceiptWithTx)
			sub := api.events.SubscribeTransactionReceipts(tc.filterTxHashes, receiptsChan)

			// Send chain event
			backend.chainFeed.Send(chainEvent)

			// Wait for receipts
			timeout := time.After(1 * time.Second)
			var receivedReceipts []*types.Receipt
			for {
				select {
				case receiptsWithTx := <-receiptsChan:
					for _, receiptWithTx := range receiptsWithTx {
						receivedReceipts = append(receivedReceipts, receiptWithTx.Receipt)
					}
				case <-timeout:
					t.Fatalf("timeout waiting for receipts")
				}
				if len(receivedReceipts) >= len(tc.expectedReceiptTxHashes) {
					break
				}
			}

			// Verify receipt count
			if len(receivedReceipts) != len(tc.expectedReceiptTxHashes) {
				t.Errorf("Expected %d receipts, got %d", len(tc.expectedReceiptTxHashes), len(receivedReceipts))
			}

			// Verify specific transaction hashes are present
			if tc.expectedReceiptTxHashes != nil {
				receivedHashes := make(map[common.Hash]bool)
				for _, receipt := range receivedReceipts {
					receivedHashes[receipt.TxHash] = true
				}

				for _, expectedHash := range tc.expectedReceiptTxHashes {
					if !receivedHashes[expectedHash] {
						t.Errorf("Expected receipt for tx %x not found", expectedHash)
					}
				}
			}

			// Cleanup
			sub.Unsubscribe()
			<-sub.Err()
		})
	}
}

// TestRangeLimit verifies that RangeLimit is enforced for both GetLogs and GetBorBlockLogs.
func TestRangeLimit(t *testing.T) {
	t.Parallel()

	const limit = 100

	gspec := &core.Genesis{
		Config:  params.TestChainConfig,
		Alloc:   types.GenesisAlloc{},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}

	// Shared setup: small chain with limit=100.
	db := rawdb.NewMemoryDatabase()
	_, err := gspec.Commit(db, triedb.NewDatabase(db, nil))
	if err != nil {
		t.Fatal(err)
	}
	chain, _ := core.GenerateChain(gspec.Config, gspec.ToBlock(), ethash.NewFaker(), db, 200, func(i int, gen *core.BlockGen) {})
	bc, err := core.NewBlockChain(db, gspec, ethash.NewFaker(), core.DefaultConfig().WithStateScheme(rawdb.HashScheme))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bc.InsertChain(chain[:200], false); err != nil {
		t.Fatal(err)
	}

	backend, sys := newTestFilterSystem(db, Config{RangeLimit: limit})
	api := NewFilterAPI(sys, true)
	backend.chainConfig = params.BorUnittestChainConfig

	backend.startFilterMaps(0, false, filtermaps.RangeTestParams)
	defer backend.stopFilterMaps()

	// Numeric ranges exceeding the limit must be rejected.
	overLimitCases := []FilterCriteria{
		{FromBlock: big.NewInt(0), ToBlock: big.NewInt(int64(limit) + 1)},
		{FromBlock: big.NewInt(0), ToBlock: big.NewInt(10000)},
	}

	for i, crit := range overLimitCases {
		_, err := api.GetLogs(t.Context(), crit)
		if !errors.Is(err, errExceedBlockRangeLimit) {
			t.Errorf("GetLogs over-limit case %d: got %v, want errExceedBlockRangeLimit", i, err)
		}

		_, err = api.GetBorBlockLogs(t.Context(), crit)
		if !errors.Is(err, errExceedBlockRangeLimit) {
			t.Errorf("GetBorBlockLogs over-limit case %d: got %v, want errExceedBlockRangeLimit", i, err)
		}
	}

	// Symbolic "latest" as toBlock must also be caught when the chain is longer than the limit.
	// The chain has 200 blocks, limit is 100, so fromBlock=0 to toBlock=latest spans 200 > 100.
	latestCrit := FilterCriteria{FromBlock: big.NewInt(0), ToBlock: big.NewInt(rpc.LatestBlockNumber.Int64())}
	if _, err := api.GetLogs(t.Context(), latestCrit); !errors.Is(err, errExceedBlockRangeLimit) {
		t.Errorf("GetLogs with fromBlock=0 toBlock=latest on 200-block chain: got %v, want errExceedBlockRangeLimit", err)
	}
	if _, err := api.GetBorBlockLogs(t.Context(), latestCrit); !errors.Is(err, errExceedBlockRangeLimit) {
		t.Errorf("GetBorBlockLogs with fromBlock=0 toBlock=latest on 200-block chain: got %v, want errExceedBlockRangeLimit", err)
	}

	// GetFilterLogs (eth_getFilterLogs) must also respect the limit.
	filterID, err := api.NewFilter(FilterCriteria{
		FromBlock: big.NewInt(0),
		ToBlock:   big.NewInt(int64(limit) + 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.GetFilterLogs(t.Context(), filterID); !errors.Is(err, errExceedBlockRangeLimit) {
		t.Errorf("GetFilterLogs over-limit: got %v, want errExceedBlockRangeLimit", err)
	}

	// A range exactly at the limit (end - begin == limit) must succeed.
	atLimitCrit := FilterCriteria{FromBlock: big.NewInt(0), ToBlock: big.NewInt(int64(limit))}
	if _, err := api.GetLogs(t.Context(), atLimitCrit); errors.Is(err, errExceedBlockRangeLimit) {
		t.Error("GetLogs at exact limit should not return errExceedBlockRangeLimit")
	}
	if _, err := api.GetBorBlockLogs(t.Context(), atLimitCrit); errors.Is(err, errExceedBlockRangeLimit) {
		t.Error("GetBorBlockLogs at exact limit should not return errExceedBlockRangeLimit")
	}

	// With RangeLimit=0 (unlimited), large ranges must not trigger errExceedBlockRangeLimit.
	db2 := rawdb.NewMemoryDatabase()
	if _, err = gspec.Commit(db2, triedb.NewDatabase(db2, nil)); err != nil {
		t.Fatal(err)
	}
	chain2, _ := core.GenerateChain(gspec.Config, gspec.ToBlock(), ethash.NewFaker(), db2, 200, func(i int, gen *core.BlockGen) {})
	bc2, err := core.NewBlockChain(db2, gspec, ethash.NewFaker(), core.DefaultConfig().WithStateScheme(rawdb.HashScheme))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bc2.InsertChain(chain2[:200], false); err != nil {
		t.Fatal(err)
	}

	backend2, sys2 := newTestFilterSystem(db2, Config{RangeLimit: 0})
	api2 := NewFilterAPI(sys2, true)
	backend2.chainConfig = params.BorUnittestChainConfig

	backend2.startFilterMaps(0, false, filtermaps.RangeTestParams)
	defer backend2.stopFilterMaps()

	bigRangeCrit := FilterCriteria{FromBlock: big.NewInt(0), ToBlock: big.NewInt(int64(limit) * 10)}
	if _, err := api2.GetLogs(t.Context(), bigRangeCrit); errors.Is(err, errExceedBlockRangeLimit) {
		t.Error("GetLogs with RangeLimit=0 should not return errExceedBlockRangeLimit")
	}
	if _, err := api2.GetBorBlockLogs(t.Context(), bigRangeCrit); errors.Is(err, errExceedBlockRangeLimit) {
		t.Error("GetBorBlockLogs with RangeLimit=0 should not return errExceedBlockRangeLimit")
	}

	// Suppress unused variable warnings.
	_ = bc
	_ = bc2
}

// waitFor polls cond until it holds. It must not use state-changing API calls.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	for deadline := time.Now().Add(2 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (api *FilterAPI) withLock(fn func() bool) bool {
	api.filtersMu.Lock()
	defer api.filtersMu.Unlock()

	return fn()
}

// Tests that the number of installed polling filters is capped, and that uninstalling a
// filter frees a slot.
func TestPollingFilterLimit(t *testing.T) {
	t.Parallel()

	const maxFilters = 3

	var (
		_, sys = newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{MaxFilters: maxFilters})
		api    = NewFilterAPI(sys, false)

		creators = map[string]func() (rpc.ID, error){
			"logs":   func() (rpc.ID, error) { return api.NewFilter(FilterCriteria{}) },
			"blocks": api.NewBlockFilter,
			"txs":    func() (rpc.ID, error) { return api.NewPendingTransactionFilter(nil) },
		}
		first rpc.ID
	)

	for i := range maxFilters {
		id, err := api.NewBlockFilter()
		if err != nil {
			t.Fatalf("failed to create filter below the limit: %v", err)
		}

		if i == 0 {
			first = id
		}
	}

	for name, create := range creators {
		if _, err := create(); !errors.Is(err, errTooManyFilters) {
			t.Errorf("%s filter: error mismatch: have %v, want %v", name, err, errTooManyFilters)
		}
	}

	if api.reserved != 0 {
		t.Fatalf("rejected creations left %d slots reserved", api.reserved)
	}

	if !api.UninstallFilter(first) {
		t.Fatal("filter not found")
	}

	if _, err := api.NewFilter(FilterCriteria{}); err != nil {
		t.Fatalf("failed to create filter after freeing a slot: %v", err)
	}
}

// pollingCase creates a polling filter of one type and delivers events to it.
type pollingCase struct {
	name   string
	create func() (rpc.ID, error)
	send   func(n int) // delivers n events, as one batch where the feed allows it
}

func pollingCases(backend *testBackend, api *FilterAPI) []pollingCase {
	tx := types.NewTransaction(0, common.Address{}, new(big.Int), 0, new(big.Int), nil)

	return []pollingCase{
		{"logs", func() (rpc.ID, error) { return api.NewFilter(FilterCriteria{}) }, func(n int) {
			logs := make([]*types.Log, n)
			for i := range logs {
				logs[i] = &types.Log{}
			}

			backend.logsFeed.Send(logs)
		}},
		{"blocks", api.NewBlockFilter, func(n int) {
			for range n {
				backend.chainFeed.Send(core.ChainEvent{Header: &types.Header{Number: big.NewInt(1)}})
			}
		}},
		{"txs", func() (rpc.ID, error) { return api.NewPendingTransactionFilter(nil) }, func(n int) {
			txs := make([]*types.Transaction, n)
			for i := range txs {
				txs[i] = tx
			}

			backend.txFeed.Send(core.NewTxsEvent{Txs: txs})
		}},
	}
}

func (api *FilterAPI) subscription(id rpc.ID) *Subscription {
	api.filtersMu.Lock()
	defer api.filtersMu.Unlock()

	return api.filters[id].s
}

func (api *FilterAPI) buffered() uint64 {
	api.filtersMu.Lock()
	defer api.filtersMu.Unlock()

	return api.bufferedBytes
}

func (api *FilterAPI) hasFilter(id rpc.ID) bool {
	return api.withLock(func() bool { _, ok := api.filters[id]; return ok })
}

func subscriptionEnded(sub *Subscription) bool {
	select {
	case <-sub.Err():
		return true
	default:
		return false
	}
}

// Tests that a polling filter exceeding its item limit releases its buffer, is cancelled
// and reports the overflow on the next poll, without dropping events below the limit.
func TestPollingFilterOverflow(t *testing.T) {
	t.Parallel()

	const maxItems = 3

	backend, sys := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{MaxPendingItems: maxItems})
	api := NewFilterAPI(sys, false)

	for _, test := range pollingCases(backend, api) {
		id, err := test.create()
		if err != nil {
			t.Fatalf("%s: failed to create filter: %v", test.name, err)
		}

		sub := api.subscription(id)

		// Events up to the limit are delivered.
		test.send(maxItems)
		waitFor(t, test.name+" buffer", func() bool {
			return api.withLock(func() bool {
				f := api.filters[id]

				return len(f.logs)+len(f.hashes)+len(f.txs) == maxItems
			})
		})

		if _, err := api.GetFilterChanges(id); err != nil {
			t.Fatalf("%s: poll at the limit failed: %v", test.name, err)
		}

		if subscriptionEnded(sub) {
			t.Fatalf("%s: subscription cancelled at the limit", test.name)
		}

		// One event more than the limit overflows the filter, which holds nothing afterwards.
		test.send(maxItems + 1)
		waitFor(t, test.name+" overflow", func() bool {
			return api.withLock(func() bool { return api.filters[id].overflowed })
		})

		if n := api.withLock(func() bool { return api.bufferedBytes == 0 && api.filters[id].size == 0 }); !n {
			t.Fatalf("%s: overflowed filter still holds buffered events", test.name)
		}

		waitFor(t, test.name+" subscription cancelled", func() bool { return subscriptionEnded(sub) })

		if !api.hasFilter(id) {
			t.Fatalf("%s: overflowed filter removed before its client was told", test.name)
		}

		if _, err := api.GetFilterChanges(id); !errors.Is(err, errFilterOverflow) {
			t.Fatalf("%s: poll error mismatch: have %v, want %v", test.name, err, errFilterOverflow)
		}

		if _, err := api.GetFilterChanges(id); !errors.Is(err, errFilterNotFound) {
			t.Fatalf("%s: second poll error mismatch: have %v, want %v", test.name, err, errFilterNotFound)
		}
	}
}

// Tests that slots claimed for filters being created count towards the limit, and that a
// failed creation gives its slot back.
func TestPollingFilterReservation(t *testing.T) {
	t.Parallel()

	_, sys := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{MaxFilters: 1, LogQueryLimit: 1})
	api := NewFilterAPI(sys, false)

	if err := api.reserve(); err != nil {
		t.Fatal(err)
	}

	if err := api.reserve(); !errors.Is(err, errTooManyFilters) {
		t.Fatalf("reserve beyond the limit: have %v, want %v", err, errTooManyFilters)
	}

	api.unreserve()

	if api.reserved != 0 {
		t.Fatalf("reserved mismatch: have %d, want 0", api.reserved)
	}

	// A creation that fails after reserving gives the slot back.
	if _, err := api.NewFilter(FilterCriteria{Addresses: make([]common.Address, 2)}); !errors.Is(err, errExceedLogQueryLimit) {
		t.Fatalf("error mismatch: have %v, want %v", err, errExceedLogQueryLimit)
	}

	if api.reserved != 0 {
		t.Fatalf("failed creation left %d slots reserved", api.reserved)
	}

	id, err := api.NewBlockFilter()
	if err != nil {
		t.Fatalf("creation after a failed one: %v", err)
	}

	api.UninstallFilter(id)
}

// Tests that filters leave the registry, release their events and cancel their subscription
// when they are uninstalled, time out or their subscription ends.
func TestPollingFilterRemoval(t *testing.T) {
	t.Parallel()

	// The default timeout is long enough that only the removal paths under test can act.
	backend, sys := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})
	api := NewFilterAPI(sys, false)

	// A short timeout, with the filters filled directly so that no event has to arrive in time.
	_, shortSys := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{Timeout: 100 * time.Millisecond})
	shortAPI := NewFilterAPI(shortSys, false)

	if api.UninstallFilter("unknown") {
		t.Fatal("uninstalled a filter that does not exist")
	}

	for i, test := range pollingCases(backend, api) {
		// Uninstalling cancels the subscription.
		id, err := test.create()
		if err != nil {
			t.Fatalf("%s: failed to create filter: %v", test.name, err)
		}

		sub := api.subscription(id)

		if !api.UninstallFilter(id) || !subscriptionEnded(sub) {
			t.Fatalf("%s: uninstalled filter is still subscribed", test.name)
		}

		// A subscription that ends removes its filter and releases its events.
		id, err = test.create()
		if err != nil {
			t.Fatalf("%s: failed to create filter: %v", test.name, err)
		}

		test.send(1)
		waitFor(t, test.name+" buffer", func() bool { return api.buffered() > 0 })
		api.subscription(id).Unsubscribe()
		waitFor(t, test.name+" removal", func() bool { return !api.hasFilter(id) })

		if api.buffered() != 0 {
			t.Fatalf("%s: filter of an ended subscription still holds events", test.name)
		}

		// An unpolled filter times out and releases its events.
		id, err = pollingCases(nil, shortAPI)[i].create()
		if err != nil {
			t.Fatalf("%s: failed to create filter: %v", test.name, err)
		}

		if shortAPI.enqueue(id, 1, 7, func(f *filter) { f.hashes = append(f.hashes, common.Hash{}) }) || shortAPI.buffered() != 7 {
			t.Fatalf("%s: failed to fill the filter", test.name)
		}

		waitFor(t, test.name+" timeout", func() bool { return !shortAPI.hasFilter(id) })

		if shortAPI.buffered() != 0 {
			t.Fatalf("%s: timed out filter still holds events", test.name)
		}
	}
}

// Tests the contract of enqueue and removeFailed that the filter goroutines rely on.
func TestPollingFilterEnqueue(t *testing.T) {
	t.Parallel()

	_, sys := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{MaxPendingItems: 2})
	api := NewFilterAPI(sys, false)

	added := 0
	add := func(f *filter) { added++; f.hashes = append(f.hashes, common.Hash{}) }

	if api.enqueue("unknown", 1, 1, add) || added != 0 {
		t.Fatal("events buffered for a filter that does not exist")
	}

	id, err := api.NewBlockFilter()
	if err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if api.enqueue(id, 1, 5, add) {
			t.Fatal("filter overflowed within its limit")
		}
	}

	if added != 2 || api.bufferedBytes != 10 {
		t.Fatalf("buffered mismatch: have %d events, %d bytes", added, api.bufferedBytes)
	}

	if !api.enqueue(id, 1, 5, add) {
		t.Fatal("filter did not report its overflow")
	}

	if added != 2 || api.bufferedBytes != 0 {
		t.Fatalf("overflow kept events: have %d events, %d bytes", added, api.bufferedBytes)
	}

	// Further events of an overflowed filter are ignored, and it outlives its subscription.
	if api.enqueue(id, 1, 5, add) || added != 2 {
		t.Fatal("events buffered for an overflowed filter")
	}

	api.removeFailed(id)

	if !api.hasFilter(id) {
		t.Fatal("overflowed filter removed with its subscription")
	}

	api.UninstallFilter(id)
}

// Tests the memory estimates that the shared budget is charged with.
func TestPollingFilterSizes(t *testing.T) {
	t.Parallel()

	for n, want := range map[int]uint64{0: 0, 1: 4, 3: 4, 4: 6, 10: 15} {
		if have := sliceSlots(n); have != want {
			t.Errorf("sliceSlots(%d): have %d, want %d", n, have, want)
		}
	}

	logs := []*types.Log{{Data: make([]byte, 10), Topics: make([]common.Hash, 2)}, {}}
	if have, want := logsSize(logs), uint64(2*logOverhead+10+2*common.HashLength); have != want {
		t.Errorf("logsSize: have %d, want %d", have, want)
	}

	var (
		authSize  = uint64(reflect.TypeFor[types.SetCodeAuthorization]().Size())
		tupleSize = uint64(reflect.TypeFor[types.AccessTuple]().Size())
	)

	setCode := types.NewTx(&types.SetCodeTx{AuthList: make([]types.SetCodeAuthorization, 10)})
	if have, want := txSize(setCode), txOverhead+setCode.Size()+15*authSize; have != want {
		t.Errorf("set code txSize: have %d, want %d", have, want)
	}

	// Two tuples, without keys and with five, which the decoder gives room for 7.
	accessList := types.NewTx(&types.AccessListTx{AccessList: types.AccessList{{}, {StorageKeys: make([]common.Hash, 5)}}})
	if have, want := txSize(accessList), txOverhead+accessList.Size()+4*tupleSize+7*common.HashLength; have != want {
		t.Errorf("access list txSize: have %d, want %d", have, want)
	}
}

// Tests that polling filters share a memory budget: events beyond it overflow the filter,
// and creating filters is refused while the budget is used up.
func TestPollingFilterBufferBudget(t *testing.T) {
	t.Parallel()

	const events = 3

	var (
		backend, sys = newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{MaxBufferBytes: events * hashOverhead})
		api          = NewFilterAPI(sys, false)
		send         = func() { backend.chainFeed.Send(core.ChainEvent{Header: &types.Header{Number: big.NewInt(1)}}) }
	)

	id, err := api.NewBlockFilter()
	if err != nil {
		t.Fatal(err)
	}

	for range events {
		send()
	}

	waitFor(t, "budget use", func() bool { return api.withLock(func() bool { return api.bufferedBytes == events*hashOverhead }) })

	if _, err := api.NewBlockFilter(); !errors.Is(err, errFilterBudgetExhausted) {
		t.Fatalf("creation with exhausted budget: error mismatch: have %v, want %v", err, errFilterBudgetExhausted)
	}

	if _, err := api.GetFilterChanges(id); err != nil {
		t.Fatal(err)
	}

	if api.bufferedBytes != 0 {
		t.Fatalf("poll left %d bytes accounted", api.bufferedBytes)
	}

	other, err := api.NewBlockFilter()
	if err != nil {
		t.Fatalf("creation after the budget was freed: %v", err)
	}

	// The second filter takes the whole budget, so the first one overflows on the next event.
	for range events + 1 {
		send()
	}

	waitFor(t, "overflow", func() bool {
		return api.withLock(func() bool { return api.filters[id].overflowed || api.filters[other].overflowed })
	})

	if !api.UninstallFilter(id) || !api.UninstallFilter(other) {
		t.Fatal("filters not found")
	}

	if api.bufferedBytes != 0 {
		t.Fatalf("uninstalling left %d bytes accounted", api.bufferedBytes)
	}
}

// Tests that the memory charged for a pending transaction covers the variable-size
// structures that decoding allocates.
func TestTxSize(t *testing.T) {
	t.Parallel()

	const n = 512

	var (
		authSize   = uint64(reflect.TypeFor[types.SetCodeAuthorization]().Size())
		tupleSize  = uint64(reflect.TypeFor[types.AccessTuple]().Size())
		auths      = make([]types.SetCodeAuthorization, n)
		accessList = make(types.AccessList, n)
	)

	for i := range accessList {
		accessList[i].StorageKeys = make([]common.Hash, 2)
	}

	tests := []struct {
		name string
		tx   *types.Transaction
		want uint64 // lower bound on the retained memory
	}{
		{"legacy", types.NewTransaction(0, common.Address{}, new(big.Int), 0, new(big.Int), make([]byte, 100)), 100},
		{"set code", types.NewTx(&types.SetCodeTx{AuthList: auths, To: common.Address{}}), n * authSize},
		{"set code, one authorization", types.NewTx(&types.SetCodeTx{AuthList: auths[:1], To: common.Address{}}), 4 * authSize}, // the decoder allocates room for 4
		{"access list", types.NewTx(&types.AccessListTx{AccessList: accessList}), n * (tupleSize + 2*common.HashLength)},
		{"blob", types.NewTx(&types.BlobTx{BlobHashes: make([]common.Hash, 6), Sidecar: &types.BlobTxSidecar{Blobs: make([]kzg4844.Blob, 2)}}), 2 * uint64(len(kzg4844.Blob{}))},
	}
	for _, test := range tests {
		if have := txSize(test.tx); have < test.want {
			t.Errorf("%s: charged %d bytes, retained at least %d", test.name, have, test.want)
		}
	}
}

// Tests that non-positive limits fall back to the defaults instead of rejecting every filter.
func TestConfigNonPositiveLimitsUseDefaults(t *testing.T) {
	t.Parallel()

	cfg := Config{MaxFilters: -1, MaxPendingItems: -1}.withDefaults()
	if want := (Config{}).withDefaults(); cfg.MaxFilters != want.MaxFilters || cfg.MaxPendingItems != want.MaxPendingItems {
		t.Fatalf("limits mismatch: have %d filters, %d items, want %d, %d", cfg.MaxFilters, cfg.MaxPendingItems, want.MaxFilters, want.MaxPendingItems)
	}
}

// Tests that the per-hash overhead covers the spare capacity an appended slice retains.
func TestHashOverheadCoversSliceGrowth(t *testing.T) {
	t.Parallel()

	var hashes []common.Hash
	for i := 1; i <= 100_000; i++ {
		hashes = append(hashes, common.Hash{})
		if held, charged := uint64(cap(hashes))*common.HashLength, uint64(i)*hashOverhead; held > charged {
			t.Fatalf("%d hashes retain %d bytes, charged %d", i, held, charged)
		}
	}
}

// TestLogMatcherAgreesWithFilterLogs checks that the set-based matcher used by
// the event loop selects exactly the logs filterLogs selects.
func TestLogMatcherAgreesWithFilterLogs(t *testing.T) {
	t.Parallel()

	var (
		addr1, addr2 = common.Address{1}, common.Address{2}
		t1, t2, t3   = common.Hash{1}, common.Hash{2}, common.Hash{3}
		from, to     = big.NewInt(2), big.NewInt(3)
	)

	// Criteria above logMatcherSetThreshold take the set path.
	var (
		manyAddrs  = []common.Address{addr2}
		manyTopics = []common.Hash{t1}
	)
	for i := range logMatcherSetThreshold {
		manyAddrs = append(manyAddrs, common.Address{byte(100 + i)})
		manyTopics = append(manyTopics, common.Hash{byte(100 + i)})
	}

	logs := []*types.Log{
		{Address: addr1, BlockNumber: 1, Topics: []common.Hash{t1}},
		{Address: addr1, BlockNumber: 2},
		{Address: addr1, BlockNumber: 2, Topics: []common.Hash{t1}},
		{Address: addr1, BlockNumber: 3, Topics: []common.Hash{t1, t2}},
		{Address: addr2, BlockNumber: 3, Topics: []common.Hash{t2, t1}},
		{Address: addr2, BlockNumber: 3, Topics: []common.Hash{t3, t2, t1}},
		{Address: addr2, BlockNumber: 4, Topics: []common.Hash{t1, t2}},
	}

	for name, crit := range map[string]struct {
		addresses []common.Address
		topics    [][]common.Hash
	}{
		"no criteria":           {},
		"one address":           {addresses: []common.Address{addr1}},
		"two addresses":         {addresses: []common.Address{addr1, addr2}},
		"unknown address":       {addresses: []common.Address{{9}}},
		"one topic":             {topics: [][]common.Hash{{t1}}},
		"topic alternatives":    {topics: [][]common.Hash{{t1, t3}}},
		"wildcard then topic":   {topics: [][]common.Hash{nil, {t2}}},
		"empty then topic":      {topics: [][]common.Hash{{}, {t1}}},
		"all wildcards":         {topics: [][]common.Hash{nil, nil, nil}},
		"address and topics":    {addresses: []common.Address{addr2}, topics: [][]common.Hash{{t2, t3}, {t1, t2}}},
		"more topics than logs": {topics: [][]common.Hash{{t1}, {t2}, {t3}, {t1}}},
		"many addresses":        {addresses: manyAddrs},
		"many topics":           {topics: [][]common.Hash{nil, manyTopics}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			want := filterLogs(logs, from, to, crit.addresses, crit.topics)
			got := filterLogsFunc(logs, from, to, newLogMatcher(crit.addresses, crit.topics).matches)

			if !slices.Equal(got, want) {
				t.Fatalf("matched %d logs, want %d", len(got), len(want))
			}
		})
	}
}

// TestFilterAPIHasNoChainConfigSetter ensures the filter API exposes no RPC
// method that lets a caller replace the chain config.
func TestFilterAPIHasNoChainConfigSetter(t *testing.T) {
	t.Parallel()

	_, sys := newTestFilterSystem(rawdb.NewMemoryDatabase(), Config{})

	server := rpc.NewServer("test", 0, 0)
	defer server.Stop()

	if err := server.RegisterName("eth", NewFilterAPI(sys, true)); err != nil {
		t.Fatal(err)
	}

	client := rpc.DialInProc(server)
	defer client.Close()

	err := client.Call(nil, "eth_setChainConfig", params.BorUnittestChainConfig)

	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != -32601 {
		t.Fatalf("eth_setChainConfig: got %v, want method not found", err)
	}
}
