package sequencer

import (
	"context"
	"math/big"
	"testing"

	"github.com/0xPolygon/sequence-store-proto/commitment"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// startHeadWriteHarness is the exec harness with a head block that pays an
// account no later test block touches, so a state view missing the head's
// writes produces a different root.
func startHeadWriteHarness(t *testing.T) *execHarness {
	t.Helper()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	addr := crypto.PubkeyToAddress(key.PublicKey)

	config := *params.TestChainConfig
	config.Bor = &params.BorConfig{
		Sprint:        map[string]uint64{"0": 16},
		RioBlock:      big.NewInt(0),
		Coinbase:      map[string]string{"0": "0x000000000000000000000000000000000000ba5e"},
		BurntContract: map[string]string{"0": "0x000000000000000000000000000000000000dead"},
	}
	genesis := &core.Genesis{
		Config:   &config,
		GasLimit: 30_000_000,
		Alloc: types.GenesisAlloc{
			addr: {Balance: new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(params.Ether))},
		},
	}
	signer := types.LatestSigner(&config)
	untouched := common.HexToAddress("0x00000000000000000000000000000000000c0ffe")

	engine := &partialReuseEngine{Ethash: ethash.NewFullFaker()}
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, engine, 3, func(i int, gen *core.BlockGen) {
		if i != 2 {
			return
		}
		gen.AddTx(types.MustSignNewTx(key, signer, &types.LegacyTx{
			To:       &untouched,
			Gas:      21000,
			GasPrice: gen.BaseFee(),
			Value:    big.NewInt(1),
		}))
	})

	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), genesis, engine, core.DefaultConfig())
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	t.Cleanup(chain.Stop)
	if _, err := chain.InsertChain(blocks, false); err != nil {
		t.Fatalf("insert: %v", err)
	}

	return &execHarness{chain: chain, config: &config, key: key, addr: addr, signer: signer}
}

// installHeadOverlay leaves the chain as pipelined import does after writing
// the head: StateAt(head.Root) serves the head's FlatDiff over its parent's
// committed root instead of the committed head trie.
func installHeadOverlay(t *testing.T, h *execHarness) {
	t.Helper()

	head := h.chain.CurrentBlock()
	parent := h.chain.GetHeaderByHash(head.ParentHash)
	statedb, err := state.New(parent.Root, h.chain.StateCache())
	if err != nil {
		t.Fatalf("open parent state: %v", err)
	}
	block := h.chain.GetBlockByHash(head.Hash())
	if _, err := h.chain.Processor().Process(block, statedb, vm.Config{}, nil, context.Background()); err != nil {
		t.Fatalf("process head: %v", err)
	}
	diff := statedb.CommitSnapshot(h.config.IsEIP158(head.Number))
	h.chain.SetLastFlatDiff(diff, head.Number.Uint64(), parent.Root, head.Root)

	overlay, err := h.chain.StateAt(head.Root)
	if err != nil {
		t.Fatalf("open overlay: %v", err)
	}
	if overlay.IntermediateRoot(params.Rules{IsEIP158: true}) == head.Root {
		t.Fatal("overlay must omit the head's writes for this test to mean anything")
	}
}

func TestSessionReproducesSealOnPipelinedParent(t *testing.T) {
	h := startHeadWriteHarness(t)
	head := h.chain.CurrentBlock()
	raw := h.rawTransfer(t, 1)

	// Seal on the committed parent state, as the producer does.
	producer := h.session()
	cur := handleOK(t, producer, openOn(head, h.config, commitment.Head{0xa1}))
	handleOK(t, producer, recordEntry(raw, cur))
	sealed := sealedFromEnv(t, producer)

	installHeadOverlay(t, h)

	s := h.session()
	cur = handleOK(t, s, openOn(head, h.config, commitment.Head{0xa1}))
	cur = handleOK(t, s, recordEntry(raw, cur))
	handleOK(t, s, sealEntry(encodeHeader(t, sealed), cur))

	if s.parked == nil || s.tip != sealed.Hash() {
		t.Fatalf("seal on a pipelined parent was not reproduced: parked=%v tip=%s want %s",
			s.parked != nil, s.tip, sealed.Hash())
	}
}
