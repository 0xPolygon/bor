package core

import (
	"context"
	"errors"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
)

func TestPipelinedPreconfLifecycleUsesInnerWritePath(t *testing.T) {
	chain, _, blocks := newPipelineHelperChain(t)
	statedb, err := chain.StateAt(chain.CurrentBlock().Root)
	require.NoError(t, err)
	provider := &testPreconfProvider{invalidation: "canonical_mismatch"}
	chain.SetPreconfProvider(provider)

	status, err := chain.WriteBlockAndSetHeadPipelined(blocks[0], nil, nil, statedb, false, nil)
	require.NoError(t, err)
	require.Equal(t, CanonStatTy, status)
	require.Equal(t, 1, provider.committed)
	require.Equal(t, []rawdb.InvalidPreconfRecord{{Number: blocks[0].NumberU64(), Reason: "canonical_mismatch"}}, rawdb.ReadInvalidPreconfs(chain.DB(), 1))
}

func TestPipelinedCanonicalImportCompletesObservedLifecycleOnce(t *testing.T) {
	chain, _, blocks := newPipelineHelperChain(t)
	provider := new(testPreconfProvider)
	chain.SetPreconfProvider(provider)

	if _, err := chain.InsertChain(types.Blocks{blocks[0]}, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if provider.begun != 1 || provider.begunBlock != blocks[0].Hash() || provider.committed != 1 || provider.failed != 0 {
		t.Fatalf("provider=%+v", provider)
	}
}

type testPreconfProvider struct {
	block           common.Hash
	execution       *PreconfExecution
	prefixBlock     common.Hash
	prefixExecution *PreconfExecution
	begun           int
	begunBlock      common.Hash
	claims          int
	prefixClaims    int
	committed       int
	failed          int
	invalidation    string
}

func (p *testPreconfProvider) BeginPreconfImport(block *types.Block) {
	p.begun++
	p.begunBlock = block.Hash()
}

func (p *testPreconfProvider) ClaimPreconfPrefix(block *types.Block) (*PreconfExecution, bool) {
	p.prefixClaims++
	if block.Hash() != p.prefixBlock || p.prefixExecution == nil {
		return nil, false
	}
	return &PreconfExecution{StateDB: p.prefixExecution.StateDB.Copy(), Result: p.prefixExecution.Result}, true
}

func (p *testPreconfProvider) ClaimPreconf(block *types.Block) (*PreconfExecution, bool) {
	p.claims++
	if block.Hash() != p.block || p.execution == nil {
		return nil, false
	}
	return &PreconfExecution{StateDB: p.execution.StateDB.Copy(), Result: p.execution.Result}, true
}

func (p *testPreconfProvider) RejectClaimedPreconf(block *types.Block) {
	p.failed++
}

func (p *testPreconfProvider) CompletePreconf(block *types.Block, receipts types.Receipts, committed bool) string {
	if committed {
		p.committed++
		return p.invalidation
	}
	p.failed++
	return ""
}

type countingProcessor struct {
	inner Processor
	calls int
}

type failingPreconfProcessor struct {
	err error
}

func (p *failingPreconfProcessor) Process(*types.Block, *state.StateDB, vm.Config, *common.Address, context.Context) (*ProcessResult, error) {
	return nil, p.err
}

func (p *countingProcessor) Process(block *types.Block, statedb *state.StateDB, cfg vm.Config, author *common.Address, interrupt context.Context) (*ProcessResult, error) {
	p.calls++
	return p.inner.Process(block, statedb, cfg, author, interrupt)
}

func TestCanonicalImportReusesPreconfExecution(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	block := blocks[0]
	receipts, logs, usedGas, statedb, _, err := blockchain.ProcessBlock(block, blockchain.GetHeaderByHash(block.ParentHash()), nil, nil, nil)
	if err != nil {
		t.Fatalf("pre-execute: %v", err)
	}
	result := &ProcessResult{Receipts: receipts, Logs: logs, GasUsed: usedGas}
	provider := &testPreconfProvider{
		block: block.Hash(),
		execution: &PreconfExecution{
			StateDB: statedb,
			Result:  result,
		},
	}
	blockchain.SetPreconfProvider(provider)
	counter := &countingProcessor{inner: blockchain.processor}
	blockchain.processor = counter
	blockchain.parallelProcessor = nil

	if _, err := blockchain.InsertChain(blocks, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if counter.calls != 0 || provider.claims != 1 || provider.committed != 1 || provider.failed != 0 {
		t.Fatalf("calls=%d provider=%+v", counter.calls, provider)
	}
}

func TestCanonicalImportFallsBackOnPreconfMiss(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	provider := &testPreconfProvider{}
	blockchain.SetPreconfProvider(provider)
	counter := &countingProcessor{inner: blockchain.processor}
	blockchain.processor = counter
	blockchain.parallelProcessor = nil

	if _, err := blockchain.InsertChain(blocks, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if counter.calls != 1 || provider.begun != 1 || provider.begunBlock != blocks[0].Hash() || provider.claims != 1 || provider.committed != 1 {
		t.Fatalf("calls=%d provider=%+v", counter.calls, provider)
	}
}

func TestCanonicalImportSignalsPreconfLifecycleWhenReuseDisabled(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	provider := new(testPreconfProvider)
	blockchain.SetPreconfProvider(provider)
	blockchain.cfg.VmConfig.EnablePreimageRecording = true
	counter := &countingProcessor{inner: blockchain.processor}
	blockchain.processor = counter
	blockchain.parallelProcessor = nil

	if _, err := blockchain.InsertChain(blocks, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if counter.calls != 1 || provider.begun != 1 || provider.begunBlock != blocks[0].Hash() ||
		provider.claims != 0 || provider.prefixClaims != 0 || provider.committed != 1 || provider.failed != 0 {
		t.Fatalf("calls=%d provider=%+v", counter.calls, provider)
	}
}

func TestStagedImportDefersPreconfInvalidation(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	provider := new(testPreconfProvider)
	blockchain.SetPreconfProvider(provider)
	if _, err := blockchain.InsertBlockWithoutSetHead(blocks[0], false); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if provider.committed != 0 {
		t.Fatalf("staged import finalized preconfirmation: %+v", provider)
	}
	if provider.begun != 0 {
		t.Fatalf("staged import started canonical preconfirmation lifecycle: %+v", provider)
	}
}

func TestCanonicalImportReusesCompletedPreconfPrefix(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	block := blocks[0]
	receipts, logs, usedGas, statedb, _, err := blockchain.ProcessBlock(block, blockchain.GetHeaderByHash(block.ParentHash()), nil, nil, nil)
	if err != nil {
		t.Fatalf("pre-execute: %v", err)
	}
	provider := &testPreconfProvider{
		prefixBlock: block.Hash(),
		prefixExecution: &PreconfExecution{
			StateDB: statedb,
			Result:  &ProcessResult{Receipts: receipts, Logs: logs, GasUsed: usedGas},
		},
	}
	blockchain.SetPreconfProvider(provider)
	counter := &countingProcessor{inner: blockchain.processor}
	blockchain.processor = counter
	blockchain.parallelProcessor = nil

	if _, err := blockchain.InsertChain(blocks, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if counter.calls != 0 || provider.claims != 1 || provider.prefixClaims != 1 || provider.failed != 0 {
		t.Fatalf("calls=%d provider=%+v", counter.calls, provider)
	}
}

func TestCanonicalImportWithSuppliedWitnessSkipsPreconf(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	block := blocks[0]
	witness, err := stateless.NewWitness(block.Header(), blockchain, false)
	if err != nil {
		t.Fatalf("witness: %v", err)
	}
	provider := &testPreconfProvider{block: block.Hash(), prefixBlock: block.Hash()}
	blockchain.SetPreconfProvider(provider)
	counter := &countingProcessor{inner: blockchain.processor}
	blockchain.processor = counter
	blockchain.parallelProcessor = nil

	if _, err := blockchain.InsertChainWithWitnesses(blocks, false, []*stateless.Witness{witness}); err != nil {
		t.Fatalf("insert with witness: %v", err)
	}
	if counter.calls != 1 || provider.claims != 0 || provider.prefixClaims != 0 {
		t.Fatalf("calls=%d provider=%+v", counter.calls, provider)
	}
}

func TestCanonicalImportRejectsInvalidPreconfExecution(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	block := blocks[0]
	_, _, _, statedb, _, err := blockchain.ProcessBlock(block, blockchain.GetHeaderByHash(block.ParentHash()), nil, nil, nil)
	if err != nil {
		t.Fatalf("pre-execute: %v", err)
	}
	provider := &testPreconfProvider{
		block: block.Hash(),
		execution: &PreconfExecution{
			StateDB: statedb,
			Result:  &ProcessResult{GasUsed: block.GasUsed() + 1},
		},
	}
	blockchain.SetPreconfProvider(provider)
	counter := &countingProcessor{inner: blockchain.processor}
	blockchain.processor = counter
	blockchain.parallelProcessor = nil

	if _, err := blockchain.InsertChain(blocks, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if counter.calls != 1 || provider.failed != 1 || provider.committed != 1 {
		t.Fatalf("calls=%d provider=%+v", counter.calls, provider)
	}
}

func TestFailedFallbackReleasesRejectedPreconf(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	block := blocks[0]
	_, _, _, statedb, _, err := blockchain.ProcessBlock(block, blockchain.GetHeaderByHash(block.ParentHash()), nil, nil, nil)
	if err != nil {
		t.Fatalf("pre-execute: %v", err)
	}
	provider := &testPreconfProvider{
		block: block.Hash(),
		execution: &PreconfExecution{
			StateDB: statedb,
			Result:  &ProcessResult{GasUsed: block.GasUsed() + 1},
		},
	}
	blockchain.SetPreconfProvider(provider)
	processErr := errors.New("fallback failed")
	blockchain.processor = &failingPreconfProcessor{err: processErr}
	blockchain.parallelProcessor = nil

	if _, err := blockchain.InsertChain(blocks, false); !errors.Is(err, processErr) {
		t.Fatalf("insert error = %v, want %v", err, processErr)
	}
	if provider.begun != 1 || provider.failed != 2 || provider.committed != 0 {
		t.Fatalf("provider=%+v", provider)
	}
}

func TestFailedCanonicalImportReleasesPreconfLifecycle(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, blockchain, err := newCanonical(engine, 0, true, "hash")
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	defer blockchain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	provider := new(testPreconfProvider)
	blockchain.SetPreconfProvider(provider)
	blockchain.cfg.VmConfig.EnablePreimageRecording = true
	processErr := errors.New("canonical execution failed")
	blockchain.processor = &failingPreconfProcessor{err: processErr}
	blockchain.parallelProcessor = nil

	if _, err := blockchain.InsertChain(blocks, false); !errors.Is(err, processErr) {
		t.Fatalf("insert error = %v, want %v", err, processErr)
	}
	if provider.begun != 1 || provider.begunBlock != blocks[0].Hash() || provider.failed != 1 || provider.committed != 0 {
		t.Fatalf("provider=%+v", provider)
	}
}

func TestPreconfCompatibility(t *testing.T) {
	if !(&BlockChain{cfg: DefaultConfig()}).canClaimPreconf(false) {
		t.Fatal("default canonical import rejected preconfirmation reuse")
	}
	for _, test := range []struct {
		name    string
		witness bool
		mutate  func(*BlockChain)
	}{
		{name: "witness", witness: true, mutate: func(*BlockChain) {}},
		{name: "stateless", mutate: func(chain *BlockChain) { chain.cfg.Stateless = true }},
		{name: "enforced parallel", mutate: func(chain *BlockChain) { chain.enforceParallelProcessor = true }},
		{name: "tracer", mutate: func(chain *BlockChain) { chain.cfg.VmConfig.Tracer = &tracing.Hooks{} }},
		{name: "no base fee", mutate: func(chain *BlockChain) { chain.cfg.VmConfig.NoBaseFee = true }},
		{name: "preimages", mutate: func(chain *BlockChain) { chain.cfg.VmConfig.EnablePreimageRecording = true }},
		{name: "extra eip", mutate: func(chain *BlockChain) { chain.cfg.VmConfig.ExtraEips = []int{1153} }},
		{name: "self validation", mutate: func(chain *BlockChain) { chain.cfg.VmConfig.StatelessSelfValidation = true }},
		{name: "witness stats", mutate: func(chain *BlockChain) { chain.cfg.VmConfig.EnableWitnessStats = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			chain := &BlockChain{cfg: DefaultConfig()}
			test.mutate(chain)
			if chain.canClaimPreconf(test.witness) {
				t.Fatal("unsafe import mode accepted preconfirmation reuse")
			}
			provider := new(testPreconfProvider)
			chain.preconfProvider = provider
			chain.claimPreconf(types.NewBlockWithHeader(&types.Header{}), nil, test.witness, true, true)
			if provider.claims != 0 || provider.prefixClaims != 0 {
				t.Fatalf("unsafe import mode attempted claims: full=%d prefix=%d", provider.claims, provider.prefixClaims)
			}
		})
	}
}

// blockingPrefetcher records its call and runs until interrupted.
type blockingPrefetcher struct {
	started chan struct{}
	stopped chan struct{}
	block   common.Hash
	root    common.Hash
	tries   bool
}

func newBlockingPrefetcher() *blockingPrefetcher {
	return &blockingPrefetcher{started: make(chan struct{}), stopped: make(chan struct{})}
}

func (p *blockingPrefetcher) Prefetch(block *types.Block, statedb *state.StateDB, _ vm.Config, tries bool, interrupt *atomic.Bool) *PrefetchResult {
	p.block, p.root, p.tries = block.Hash(), statedb.IntermediateRoot(params.Rules{}), tries
	close(p.started)
	for !interrupt.Load() {
		time.Sleep(time.Millisecond)
	}
	close(p.stopped)
	return nil
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func closesWithin(ch <-chan struct{}, wait time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(wait):
		return false
	}
}

type prefixPrefetchProvider struct {
	full         bool
	prefetcher   *blockingPrefetcher
	await        bool
	claims       int
	prefixClaims int
	running      bool
}

func (p *prefixPrefetchProvider) ClaimPreconf(*types.Block) (*PreconfExecution, bool) {
	p.claims++
	return nil, p.full
}

func (p *prefixPrefetchProvider) ClaimPreconfPrefix(*types.Block) (*PreconfExecution, bool) {
	p.prefixClaims++
	if p.await {
		p.running = closesWithin(p.prefetcher.started, 10*time.Second) && !isClosed(p.prefetcher.stopped)
	}
	return nil, false
}

func (p *prefixPrefetchProvider) RejectClaimedPreconf(*types.Block) {}

func (p *prefixPrefetchProvider) CompletePreconf(*types.Block, types.Receipts, bool) string {
	return ""
}

func TestPrefixClaimPrefetch(t *testing.T) {
	engine := ethash.NewFaker()
	_, genesis, chain, err := newCanonical(engine, 0, true, "hash")
	require.NoError(t, err)
	defer chain.Stop()

	_, blocks := makeBlockChainWithGenesis(genesis, 1, engine, canonicalSeed)
	block := blocks[0]
	parent := chain.GetHeaderByHash(block.ParentHash())

	for _, test := range []struct {
		name         string
		full         bool
		allowPrefix  bool
		noPrefix     bool
		parent       *types.Header
		prefetch     bool
		prefixClaims int
		claimed      bool
	}{
		{name: "prefix claim", allowPrefix: true, parent: parent, prefetch: true, prefixClaims: 1},
		{name: "full claim", full: true, allowPrefix: true, parent: parent, claimed: true},
		{name: "prefix not allowed", parent: parent},
		{name: "no prefix support", allowPrefix: true, noPrefix: true, parent: parent},
		{name: "no parent", allowPrefix: true, prefixClaims: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			prefetcher := newBlockingPrefetcher()
			chain.prefetcher = prefetcher
			provider := &prefixPrefetchProvider{full: test.full, prefetcher: prefetcher, await: test.prefetch}
			chain.preconfProvider = provider
			if test.noPrefix {
				chain.preconfProvider = struct{ PreconfProvider }{provider}
			}

			_, _, claimed := chain.claimPreconf(block, test.parent, false, true, test.allowPrefix)

			require.Equal(t, test.claimed, claimed)
			require.Equal(t, 1, provider.claims)
			require.Equal(t, test.prefixClaims, provider.prefixClaims)
			if !test.prefetch {
				require.False(t, closesWithin(prefetcher.started, 50*time.Millisecond), "prefetch started")
				return
			}
			require.True(t, provider.running, "prefetch not running during the prefix claim")
			require.True(t, closesWithin(prefetcher.stopped, 10*time.Second), "prefetch not stopped after the prefix claim")
			require.Equal(t, block.Hash(), prefetcher.block)
			require.Equal(t, parent.Root, prefetcher.root)
			require.True(t, prefetcher.tries)
		})
	}
}

type capturingPrefetcher struct {
	inner  Prefetcher
	calls  int
	result *PrefetchResult
}

func (p *capturingPrefetcher) Prefetch(block *types.Block, statedb *state.StateDB, cfg vm.Config, tries bool, interrupt *atomic.Bool) *PrefetchResult {
	p.calls++
	p.result = p.inner.Prefetch(block, statedb, cfg, tries, interrupt)
	return p.result
}

func TestPrefetchPrefixBlock(t *testing.T) {
	genesis := &Genesis{
		Config:  params.AllEthashProtocolChanges,
		BaseFee: big.NewInt(params.InitialBaseFee),
		Alloc:   types.GenesisAlloc{benchRootAddr: {Balance: big.NewInt(params.Ether)}},
	}
	engine := ethash.NewFaker()
	signer := types.LatestSigner(genesis.Config)
	_, blocks, _ := GenerateChainWithGenesis(genesis, engine, 1, func(_ int, gen *BlockGen) {
		for nonce := uint64(0); nonce < 3; nonce++ {
			gen.AddTx(types.MustSignNewTx(benchRootKey, signer, &types.LegacyTx{
				Nonce:    nonce,
				To:       &common.Address{0xaa},
				Value:    big.NewInt(1),
				Gas:      params.TxGas,
				GasPrice: gen.BaseFee(),
			}))
		}
	})
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, DefaultConfig().WithStateScheme(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	block := blocks[0]
	parent := chain.GetHeaderByHash(block.ParentHash())
	interrupted := new(atomic.Bool)
	interrupted.Store(true)

	for _, test := range []struct {
		name      string
		parent    *types.Header
		interrupt *atomic.Bool
		calls     int
		warmed    int
	}{
		{name: "runs every transaction", parent: parent, interrupt: new(atomic.Bool), calls: 1, warmed: 3},
		{name: "interrupted", parent: parent, interrupt: interrupted, calls: 1},
		{name: "parent state missing", parent: &types.Header{Root: common.Hash{1}}, interrupt: new(atomic.Bool)},
	} {
		t.Run(test.name, func(t *testing.T) {
			capture := &capturingPrefetcher{inner: NewStatePrefetcher(chain.Config(), chain.hc)}
			chain.prefetcher = capture

			chain.prefetchPrefixBlock(block, test.parent, test.interrupt)

			require.Equal(t, test.calls, capture.calls)
			if test.calls > 0 {
				require.Len(t, capture.result.SuccessfulTxs, test.warmed)
			}
		})
	}
}
