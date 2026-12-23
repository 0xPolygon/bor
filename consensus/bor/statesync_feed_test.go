package bor

import (
	"crypto/ecdsa"
	"math/big"
	"testing"
	"time"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	stakeTypes "github.com/0xPolygon/heimdall-v2/x/stake/types"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor/clerk"
	"github.com/ethereum/go-ethereum/consensus/bor/valset"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// stateSyncFeedSprint makes block 4 the first sprint start, the block that
// commits the test's state-sync records.
const stateSyncFeedSprint = 4

// stateSyncFeedNode is a Bor node with a subscriber on its chain's state-sync
// feed, the feed eth_subscribe("newDeposits") reads.
type stateSyncFeedNode struct {
	chain  *core.BlockChain
	engine *Bor
	events chan core.StateSyncEvent
}

// newStateSyncFeedNode returns a node whose mocked Heimdall serves records and
// names producer as the only block producer.
func newStateSyncFeedNode(t *testing.T, cfg *params.ChainConfig, producer stakeTypes.Validator, genesisTime uint64, records []*clerk.EventRecordWithTime) *stateSyncFeedNode {
	t.Helper()

	sp := &fakeSpanner{vals: []*valset.Validator{{Address: common.HexToAddress(producer.Signer), VotingPower: 1}}}
	chain, engine := newChainAndBorForTestWithConfig(t, sp, cfg, false, common.Address{}, genesisTime, func(g *core.Genesis) {
		g.GasLimit = 30_000_000
		g.BaseFee = big.NewInt(params.InitialBaseFee)
	})
	t.Cleanup(chain.Stop)

	engine.GenesisContractsClient = &mockGenesisContractForCommitStatesIndore{}
	engine.SetHeimdallClient(&mockHeimdallClient{
		span: &borTypes.Span{
			Id: 0, StartBlock: 0, EndBlock: 255, BorChainId: cfg.ChainID.String(),
			ValidatorSet:      stakeTypes.ValidatorSet{Validators: []*stakeTypes.Validator{&producer}},
			SelectedProducers: []stakeTypes.Validator{producer},
		},
		events: records,
	})

	node := &stateSyncFeedNode{chain: chain, engine: engine, events: make(chan core.StateSyncEvent, 64)}
	sub := chain.SubscribeStateSyncEvent(node.events)
	t.Cleanup(sub.Unsubscribe)

	return node
}

// produce builds, seals and writes the next block the way the miner does:
// FinalizeAndAssemble, then WriteBlockAndSetHead with the head event on.
func (n *stateSyncFeedNode) produce(t *testing.T, key *ecdsa.PrivateKey) *types.Block {
	t.Helper()

	parent := n.chain.CurrentBlock()
	cfg := n.chain.Config()
	number := new(big.Int).Add(parent.Number, common.Big1)
	header := &types.Header{
		ParentHash: parent.Hash(),
		Number:     number,
		Time:       parent.Time + cfg.Bor.CalculatePeriod(number.Uint64()),
		Difficulty: big.NewInt(1),
		GasLimit:   parent.GasLimit,
		BaseFee:    eip1559.CalcBaseFee(cfg, parent),
	}

	statedb, err := n.chain.StateAt(parent.Root)
	require.NoError(t, err)

	block, receipts, _, err := n.engine.FinalizeAndAssemble(n.chain, header, statedb, &types.Body{}, nil)
	require.NoError(t, err)

	sealed := block.Header()
	signHeader(t, sealed, key, cfg.Bor)
	block = block.WithSeal(sealed)

	_, err = n.chain.WriteBlockAndSetHead(block, receipts, nil, statedb, true)
	require.NoError(t, err)

	return block
}

// delivered returns the IDs of the state syncs the feed has delivered since the
// last call. Feed sends are synchronous, so whatever a block write emitted is
// already queued when the write returns.
func (n *stateSyncFeedNode) delivered() []uint64 {
	var ids []uint64

	for {
		select {
		case ev := <-n.events:
			ids = append(ids, ev.Data.ID)
		default:
			return ids
		}
	}
}

// stateSyncFeedConfig returns a chain config whose first sprint start commits
// state syncs, with Madhugiri active from block madhugiri (nil: never).
func stateSyncFeedConfig(madhugiri *big.Int) *params.ChainConfig {
	return newAllForksChainConfig(&params.BorConfig{
		Sprint:                     map[string]uint64{"0": stateSyncFeedSprint},
		Period:                     map[string]uint64{"0": 2},
		IndoreBlock:                big.NewInt(0),
		StateSyncConfirmationDelay: map[string]uint64{"0": 0},
		RioBlock:                   big.NewInt(0),
		MadhugiriBlock:             madhugiri,
	})
}

// stateSyncFeedRecords returns count Heimdall records with IDs 1..count, all
// old enough for the first sprint start to commit them.
func stateSyncFeedRecords(genesisTime uint64, count int) []*clerk.EventRecordWithTime {
	records := make([]*clerk.EventRecordWithTime, count)
	for i := range records {
		records[i] = &clerk.EventRecordWithTime{
			EventRecord: clerk.EventRecord{
				ID:       uint64(i + 1),
				Contract: common.HexToAddress("0x1001"),
				Data:     []byte{byte(i + 1)},
				ChainID:  "1",
			},
			Time: time.Unix(int64(genesisTime)-100, 0),
		}
	}

	return records
}

// TestStateSyncFeedDeliversBlockRecords checks that the state-sync feed behind
// eth_subscribe("newDeposits") delivers the records a sprint-start block
// commits, once, both on the node that produced the block and on a node that
// imported it, before and after Madhugiri moved the records into a state-sync
// transaction.
func TestStateSyncFeedDeliversBlockRecords(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		madhugiri *big.Int
	}{
		{name: "pre-Madhugiri", madhugiri: nil},
		{name: "Madhugiri", madhugiri: big.NewInt(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			require.NoError(t, err)

			producer := stakeTypes.Validator{ValId: 1, Signer: crypto.PubkeyToAddress(key.PublicKey).Hex(), VotingPower: 1}
			cfg := stateSyncFeedConfig(tt.madhugiri)
			genesisTime := uint64(time.Now().Add(-10 * time.Minute).Unix())
			records := stateSyncFeedRecords(genesisTime, 3)

			builder := newStateSyncFeedNode(t, cfg, producer, genesisTime, records)
			importer := newStateSyncFeedNode(t, cfg, producer, genesisTime, records)

			var (
				built, imported []uint64
				block           *types.Block
			)
			for range stateSyncFeedSprint {
				block = builder.produce(t, key)
				built = append(built, builder.delivered()...)

				_, err := importer.chain.InsertChain(types.Blocks{block}, false)
				require.NoError(t, err)
				require.Equal(t, block.Hash(), importer.chain.CurrentBlock().Hash())
				imported = append(imported, importer.delivered()...)
			}
			require.Equal(t, tt.madhugiri != nil, len(block.Transactions()) == 1, "sprint start carries a state-sync tx")

			want := []uint64{1, 2, 3}
			require.Equal(t, want, built, "producing node")
			require.Equal(t, want, imported, "importing node")
		})
	}
}
