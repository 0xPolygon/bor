package eth

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
)

// TestGetProofPipelinedImport checks eth_getProof at the chain head while
// pipelined import SRC is enabled. In that mode StateAt(head) returns a
// FlatDiff overlay whose account storage roots are not recomputed, so the
// response must not take storageHash from it. Every response is compared to a
// chain without pipelining and its proofs are verified against the header root.
func TestGetProofPipelinedImport(t *testing.T) {
	for _, scheme := range []string{rawdb.HashScheme, rawdb.PathScheme} {
		t.Run(scheme, func(t *testing.T) { testGetProofPipelinedImport(t, scheme) })
	}
}

func testGetProofPipelinedImport(t *testing.T, scheme string) {
	var (
		key, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender = crypto.PubkeyToAddress(key.PublicKey)
		// NUMBER PUSH1 0 SSTORE STOP: writes the block number to slot 0.
		code = []byte{0x43, 0x60, 0x00, 0x55, 0x00}
		// withStorage has storage before the first block, emptyStorage has none.
		withStorage  = common.Address{0xaa}
		emptyStorage = common.Address{0xbb}
		missing      = common.Address{0xcc}
		// killable has storage before the first block and self-destructs when
		// called in block 3: CALLER SELFDESTRUCT.
		killable = common.Address{0xdd}
		slot1    = common.HexToHash("0x1")
		keys     = []string{"0x0", "0x1", "0x2"}
		// created gets storage in its constructor in block 2: PUSH1 1 PUSH1 0 SSTORE STOP.
		createCode = []byte{0x60, 0x01, 0x60, 0x00, 0x55, 0x00}
		// destroyed writes storage and self-destructs in its constructor in
		// block 3: PUSH1 1 PUSH1 0 SSTORE CALLER SELFDESTRUCT.
		destroyCode = []byte{0x60, 0x01, 0x60, 0x00, 0x55, 0x33, 0xff}
		created     common.Address
		destroyed   common.Address
	)
	genesis := &core.Genesis{
		Config:  params.AllEthashProtocolChanges,
		BaseFee: big.NewInt(params.InitialBaseFee),
		Alloc: types.GenesisAlloc{
			sender:       {Balance: big.NewInt(params.Ether)},
			withStorage:  {Code: code, Storage: map[common.Hash]common.Hash{slot1: {0x07}}},
			emptyStorage: {Code: code},
			killable:     {Code: []byte{0x33, 0xff}, Storage: map[common.Hash]common.Hash{slot1: {0x07}}},
		},
	}
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, ethash.NewFaker(), 4, func(i int, gen *core.BlockGen) {
		signer := types.LatestSigner(genesis.Config)
		for _, to := range []common.Address{withStorage, emptyStorage} {
			tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(sender), to, common.Big0, 100000, gen.BaseFee(), nil), signer, key)
			require.NoError(t, err)
			gen.AddTx(tx)
		}
		deploy := func(initCode []byte) common.Address {
			nonce := gen.TxNonce(sender)
			tx, err := types.SignTx(types.NewContractCreation(nonce, common.Big0, 100000, gen.BaseFee(), initCode), signer, key)
			require.NoError(t, err)
			gen.AddTx(tx)
			return crypto.CreateAddress(sender, nonce)
		}
		switch i {
		case 1:
			created = deploy(createCode)
		case 2:
			destroyed = deploy(destroyCode)
			tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(sender), killable, common.Big0, 100000, gen.BaseFee(), nil), signer, key)
			require.NoError(t, err)
			gen.AddTx(tx)
		}
	})
	accounts := []common.Address{withStorage, emptyStorage, missing, created, destroyed, killable}

	newAPI := func(cfg *core.BlockChainConfig) (*ethapi.BlockChainAPI, *core.BlockChain) {
		chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), cfg)
		require.NoError(t, err)
		t.Cleanup(chain.Stop)
		return ethapi.NewBlockChainAPI(&EthAPIBackend{eth: &Ethereum{blockchain: chain}}), chain
	}
	pipelinedCfg := core.DefaultConfig().WithStateScheme(scheme)
	pipelinedCfg.EnablePipelinedImportSRC = true
	refAPI, refChain := newAPI(core.DefaultConfig().WithStateScheme(scheme))
	api, chain := newAPI(pipelinedCfg)
	batchAPI, batchChain := newAPI(pipelinedCfg)

	ctx := context.Background()
	compare := func(api *ethapi.BlockChainAPI, block *types.Block, blockRef rpc.BlockNumberOrHash) {
		t.Helper()
		for _, addr := range accounts {
			want, err := refAPI.GetProof(ctx, addr, keys, blockRef)
			require.NoError(t, err)
			got, err := api.GetProof(ctx, addr, keys, blockRef)
			require.NoError(t, err)

			require.Equalf(t, want, got, "block %d, account %x", block.NumberU64(), addr)
			verifyAccountResult(t, block.Root(), got)
		}
	}
	for _, block := range blocks {
		_, err := refChain.InsertChain(types.Blocks{block}, false)
		require.NoError(t, err)
		_, err = chain.InsertChain(types.Blocks{block}, false)
		require.NoError(t, err)

		// No explicit wait: GetProof itself waits for the pending state commit.
		for _, blockRef := range []rpc.BlockNumberOrHash{
			rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber),
			rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(block.NumberU64())),
			rpc.BlockNumberOrHashWithHash(block.Hash(), true),
		} {
			compare(api, block, blockRef)
		}
	}

	// Import all blocks in one batch: the head overlay is then built on top
	// of the previous blocks' overlays.
	_, err := batchChain.InsertChain(blocks, false)
	require.NoError(t, err)
	compare(batchAPI, blocks[len(blocks)-1], rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber))

	// Make sure the cases check what they claim at the head.
	latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	res, err := api.GetProof(ctx, withStorage, keys, latest)
	require.NoError(t, err)
	require.Equal(t, new(big.Int).SetBytes(common.Hash{0x07}.Bytes()), res.StorageProof[1].Value.ToInt(), "untouched slot 1 of withStorage")
	res, err = api.GetProof(ctx, created, keys, latest)
	require.NoError(t, err)
	require.NotEqual(t, common.Hash{}, res.StorageHash, "created account must exist")
	require.NotEqual(t, types.EmptyRootHash, res.StorageHash, "created account must have storage")
	require.Equal(t, big.NewInt(1), res.StorageProof[0].Value.ToInt())
	for _, gone := range []common.Address{destroyed, killable} {
		res, err = api.GetProof(ctx, gone, keys, latest)
		require.NoError(t, err)
		require.Equal(t, common.Hash{}, res.StorageHash, "account %x must be gone", gone)
	}
}

// verifyAccountResult checks that the account proof matches root, that
// storageHash is the storage root committed in that account, and that every
// storage proof matches storageHash and proves the returned value.
func verifyAccountResult(t *testing.T, root common.Hash, res *ethapi.AccountResult) {
	t.Helper()

	blob, err := trie.VerifyProof(root, crypto.Keccak256(res.Address.Bytes()), proofDB(t, res.AccountProof))
	require.NoError(t, err, "account proof")
	if blob == nil {
		require.Equal(t, common.Hash{}, res.StorageHash, "missing account")
		for _, sp := range res.StorageProof {
			require.Empty(t, sp.Proof)
			require.Zero(t, sp.Value.ToInt().Sign())
		}
		return
	}
	account, err := types.FullAccount(blob)
	require.NoError(t, err)
	require.Equal(t, account.Root, res.StorageHash, "storageHash must match the account proof")

	for _, sp := range res.StorageProof {
		slot := common.HexToHash(sp.Key)
		if account.Root == types.EmptyRootHash {
			require.Empty(t, sp.Proof, "slot %s", sp.Key)
			require.Zero(t, sp.Value.ToInt().Sign(), "slot %s", sp.Key)
			continue
		}
		enc, err := trie.VerifyProof(account.Root, crypto.Keccak256(slot.Bytes()), proofDB(t, sp.Proof))
		require.NoError(t, err, "storage proof of slot %s", sp.Key)

		proven := new(big.Int)
		if len(enc) > 0 {
			_, content, _, err := rlp.Split(enc)
			require.NoError(t, err)
			proven.SetBytes(content)
		}
		require.Zerof(t, proven.Cmp(sp.Value.ToInt()), "slot %s: proof proves %v, response says %v", sp.Key, proven, sp.Value.ToInt())
	}
}

func proofDB(t *testing.T, proof []string) *memorydb.Database {
	t.Helper()
	db := memorydb.New()
	for _, node := range proof {
		blob, err := hexutil.Decode(node)
		require.NoError(t, err)
		require.NoError(t, db.Put(crypto.Keccak256(blob), blob))
	}
	return db
}

// zeroRootStateBackend serves the head state with a header whose Root is
// zero, like the miner's pending block, which is assembled before its state
// root is known.
type zeroRootStateBackend struct {
	*EthAPIBackend
}

func (b zeroRootStateBackend) StateAndHeaderByNumberOrHash(ctx context.Context, _ rpc.BlockNumberOrHash) (*state.StateDB, *types.Header, error) {
	statedb, header, err := b.EthAPIBackend.StateAndHeaderByNumberOrHash(ctx, rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber))
	if err != nil {
		return nil, nil, err
	}
	header = types.CopyHeader(header)
	header.Root = common.Hash{}
	return statedb, header, nil
}

// TestGetProofZeroHeaderRoot checks eth_getProof when the header has no state
// root, as for the pending block. The account trie at header.Root is empty
// there, so storageHash must still come from the statedb, and a storage query
// must not silently return zero values.
func TestGetProofZeroHeaderRoot(t *testing.T) {
	var (
		contract = common.Address{0xaa}
		slot     = common.Hash{0x01}
		genesis  = &core.Genesis{
			Config:  params.AllEthashProtocolChanges,
			BaseFee: big.NewInt(params.InitialBaseFee),
			Alloc: types.GenesisAlloc{
				contract: {Code: []byte{0x00}, Storage: map[common.Hash]common.Hash{slot: {0x07}}},
			},
		}
	)
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), genesis, ethash.NewFaker(), core.DefaultConfig().WithStateScheme(rawdb.HashScheme))
	require.NoError(t, err)
	defer chain.Stop()

	var (
		api   = ethapi.NewBlockChainAPI(zeroRootStateBackend{&EthAPIBackend{eth: &Ethereum{blockchain: chain}}})
		ctx   = context.Background()
		block = rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber)
	)
	statedb, err := chain.StateAt(chain.CurrentBlock().Root)
	require.NoError(t, err)

	res, err := api.GetProof(ctx, contract, nil, block)
	require.NoError(t, err)
	require.Equal(t, statedb.GetStorageRoot(contract), res.StorageHash)

	// The storage trie cannot be opened under a zero state root, so an error
	// is fine here. A zero value without an error is not.
	res, err = api.GetProof(ctx, contract, []string{slot.Hex()}, block)
	if err == nil {
		require.Len(t, res.StorageProof, 1)
		require.Equal(t, statedb.GetState(contract, slot).Big(), res.StorageProof[0].Value.ToInt())
	}
}
