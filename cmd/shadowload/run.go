package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	mrand "math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
)

// ---------------------------------------------------------------- operators

// Operator role slots (FACTS.md §4, verified with eth_getStorageAt):
//   - ExV3 (Solady OwnableRoles, OPERATOR = 2): keccak(addr20 ‖ 0x00×8 ‖ 0x8b78c6d8) = 2
//   - CTFExV2 / NegRiskV2 (Auth, operators mapping at slot 2): keccak(pad32(addr) ‖ pad32(2)) = 1
func roleSlotV3(a common.Address) common.Hash {
	b := make([]byte, 0, 32)
	b = append(b, a[:]...)
	b = append(b, make([]byte, 8)...)
	b = append(b, 0x8b, 0x78, 0xc6, 0xd8)

	return crypto.Keccak256Hash(b)
}

func roleSlotV2(a common.Address) common.Hash {
	return crypto.Keccak256Hash(common.LeftPadBytes(a[:], 32), common.LeftPadBytes([]byte{2}, 32))
}

type keyFile struct {
	// Pools maps an exchange name (V3, CTFV2, NegRiskV2) to hex private keys.
	// Each operator has the role slot of its own exchange only, so the overlay
	// stays small (it is written into every shadow block's state).
	Pools    map[string][]string `json:"pools"`
	OrderKey string              `json:"orderKey"`
}

func operators(argv []string) {
	fs := flag.NewFlagSet("operators", flag.ExitOnError)
	nV3 := fs.Int("v3", 250, "operators for ExV3")
	nCTF := fs.Int("ctf", 80, "operators for CTFExchangeV2")
	nNR := fs.Int("negrisk", 50, "operators for NegRiskV2")
	out := fs.String("out", "shadowload-ops", "output directory")
	must(fs.Parse(argv))
	must(os.MkdirAll(*out, 0o700))

	kf := keyFile{Pools: map[string][]string{}}
	accounts := map[string]map[string]any{}
	stores := map[common.Address]map[string]string{exV3: {}, ctfV2: {}, negRiskV2: {}}
	bal := hexutil.EncodeBig(new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18)))

	var lines []string
	for _, p := range []struct {
		ex common.Address
		n  int
	}{{exV3, *nV3}, {ctfV2, *nCTF}, {negRiskV2, *nNR}} {
		for i := 0; i < p.n; i++ {
			k, err := crypto.GenerateKey()
			must(err)
			a := crypto.PubkeyToAddress(k.PublicKey)
			kf.Pools[exchangeName[p.ex]] = append(kf.Pools[exchangeName[p.ex]], hexutil.Encode(crypto.FromECDSA(k)))
			lines = append(lines, a.Hex())
			accounts[a.Hex()] = map[string]any{"balance": bal}
			if p.ex == exV3 {
				stores[p.ex][roleSlotV3(a).Hex()] = "0x2"
			} else {
				stores[p.ex][roleSlotV2(a).Hex()] = "0x1"
			}
		}
	}

	ok, err := crypto.GenerateKey()
	must(err)
	kf.OrderKey = hexutil.Encode(crypto.FromECDSA(ok))

	for ex, st := range stores {
		if len(st) > 0 {
			accounts[ex.Hex()] = map[string]any{"storage": st}
		}
	}

	ob, _ := json.Marshal(map[string]any{"accounts": accounts})
	must(os.WriteFile(filepath.Join(*out, "overlay.json"), append(ob, '\n'), 0o644))
	must(os.WriteFile(filepath.Join(*out, "operators.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	kb, _ := json.Marshal(kf)
	must(os.WriteFile(filepath.Join(*out, "keys.json"), kb, 0o600))
	fmt.Println("operators", len(lines), "overlay accounts", len(accounts), "->", *out)
}

// ---------------------------------------------------------------- replay

// replayOrder rewrites one real order: new salt, our signature, and the remap
// entry (new digest -> the address the real signature recovers on the real
// digest, i.e. what the contract's ecrecover returned on mainnet).
func replayOrder(o *Order, exchange common.Address, key *ecdsa.PrivateKey) (Signer, error) {
	version := "2"
	if exchange == exV3 {
		version = "3"
	}
	dom := domainSeparator("Polymarket CTF Exchange", version, chainID, exchange)
	oldStruct := o.structHash()

	// New salt of similar size (similar calldata gas), never equal to the old.
	var r [3]byte
	_, _ = rand.Read(r[:])
	delta := new(big.Int).SetBytes(r[:])
	delta.Add(delta, big.NewInt(1))
	o.Salt = new(big.Int).Xor(o.Salt, delta)
	newStruct := o.structHash()

	sign := func(d common.Hash) ([]byte, error) {
		sig, err := crypto.Sign(d[:], key)
		if err != nil {
			return nil, err
		}
		sig[64] += 27

		return sig, nil
	}

	if o.SignatureType != sig1271 {
		target, err := recoverAddr(eip712(dom, oldStruct), o.Signature)
		if err != nil {
			return Signer{}, fmt.Errorf("recover real: %w", err)
		}
		if len(o.Signature) != 65 {
			return Signer{}, fmt.Errorf("eoa sig len %d", len(o.Signature))
		}
		d := eip712(dom, newStruct)
		sig, err := sign(d)
		if err != nil {
			return Signer{}, err
		}
		o.Signature = sig

		return Signer{Digest: d, Address: target}, nil
	}

	inner, rewrap, err := unwrap6492(o.Signature)
	if err != nil {
		return Signer{}, err
	}
	p, err := parse1271(o.Signature)
	if err != nil {
		return Signer{}, err
	}
	if p.Contents != oldStruct || p.AppDomain != dom {
		return Signer{}, errors.New("1271 contents/domain mismatch")
	}
	target, err := recoverAddr(typedDataSignDigest(p, oldStruct, chainID, o.Signer), p.ECDSA)
	if err != nil {
		return Signer{}, fmt.Errorf("recover real 1271: %w", err)
	}

	d := typedDataSignDigest(p, newStruct, chainID, o.Signer)
	sig, err := sign(d)
	if err != nil {
		return Signer{}, err
	}

	newInner := append([]byte(nil), inner...)
	copy(newInner[0:65], sig)
	copy(newInner[97:129], newStruct[:])
	o.Signature = rewrap(newInner)

	return Signer{Digest: d, Address: target}, nil
}

// Signer is a shadow_registerSigners entry.
type Signer struct {
	Digest  common.Hash    `json:"digest"`
	Address common.Address `json:"address"`
}

// repack re-encodes a match with its (rewritten) orders. It first checks
// that re-encoding the ORIGINAL decoded args gives the original input.
func (m *Match) repack() ([]byte, error) {
	method, tIdx := abiV3.Methods["matchOrders"], 0
	if m.Exchange != exV3 {
		method, tIdx = abiV2.Methods["matchOrders"], 1
	}

	args := append([]interface{}(nil), m.args...)
	args[tIdx] = m.Taker
	args[tIdx+1] = m.Makers

	enc, err := method.Inputs.Pack(args...)
	if err != nil {
		return nil, err
	}

	return append(append([]byte(nil), method.ID...), enc...), nil
}

func (m *Match) roundTrip() error {
	method := abiV3.Methods["matchOrders"]
	if m.Exchange != exV3 {
		method = abiV2.Methods["matchOrders"]
	}
	enc, err := method.Inputs.Pack(m.args...)
	if err != nil {
		return err
	}
	if !bytesEqual(append(append([]byte(nil), method.ID...), enc...), m.Input) {
		return errors.New("abi round trip differs")
	}

	return nil
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }

func batchItem(data []byte, makers int) ([]byte, uint64, error) {
	var id [32]byte
	_, _ = rand.Read(id[:])
	gl := uint64(1_050_000 + 600_000*makers)
	type item struct {
		Id       [32]byte
		GasLimit *big.Int
		Data     []byte
	}
	enc, err := abiV3.Methods["executeBatch"].Inputs.Pack([]item{{Id: id, GasLimit: new(big.Int).SetUint64(gl), Data: data}})
	if err != nil {
		return nil, 0, err
	}

	return append(append([]byte(nil), abiV3.Methods["executeBatch"].ID...), enc...), gl, nil
}

type runStats struct {
	ticks, srcBlocks, matches, txs, orders, skipped, submitErr int
	reasons                                                    map[string]int
	origGas                                                    uint64 // gasUsed of the replayed real txs
}

func run(argv []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "producer RPC (shadow namespace)")
	corpusPath := fs.String("corpus", "corpus.jsonl", "real matches (extract)")
	keysPath := fs.String("keys", "shadowload-ops/keys.json", "operator + order keys")
	m := fs.Float64("m", 1, "load multiplier: source blocks of real matches replayed per shadow block")
	shape := fs.String("shape", "direct", "direct (matchOrders) or batch (V3 wrapped in executeBatch)")
	duration := fs.Duration("duration", 2*time.Minute, "how long to run")
	maxTxs := fs.Int("max", 0, "stop after this many txs (0 = no limit; 1 = gate test)")
	only := fs.String("only", "", "only this exchange: V3, CTFV2 or NegRiskV2")
	tipMul := fs.Float64("tipmul", 1, "multiply the real tip")
	spread := fs.Duration("spread", 1200*time.Millisecond, "send each batch spread over this time (real txs arrive during the block)")
	nChunks := fs.Int("chunks", 8, "number of chunks per batch")
	useBag := fs.Bool("bag", true, "sign all txs before the clock starts (send only during the run)")
	skip := fs.Int("skip", 0, "start at this source-block index (so ramp steps replay fresh users, not the same warm ones)")
	shuffle := fs.Int("shuffle", 0, "shuffle the corpus in groups of this many source blocks (0 = chain order); makes the load stationary for A/B arms")
	seed := fs.Int64("seed", 1, "shuffle seed")
	must(fs.Parse(argv))

	if *shape != "direct" && *shape != "batch" {
		must(errors.New("shape must be direct or batch"))
	}

	var kf keyFile
	kb, err := os.ReadFile(*keysPath)
	must(err)
	must(json.Unmarshal(kb, &kf))
	orderKey, err := crypto.ToECDSA(hexutil.MustDecode(kf.OrderKey))
	must(err)
	pools := map[common.Address][]*ecdsa.PrivateKey{}
	for _, ex := range []common.Address{exV3, ctfV2, negRiskV2} {
		for _, h := range kf.Pools[exchangeName[ex]] {
			k, err := crypto.ToECDSA(hexutil.MustDecode(h))
			must(err)
			pools[ex] = append(pools[ex], k)
		}
	}
	nextOp := map[common.Address]int{}

	// Corpus grouped by source block, in chain order.
	type srcBlock struct {
		n     uint64
		lines []corpusLine
	}
	var blocks []srcBlock
	readCorpus(*corpusPath, func(l corpusLine) {
		if *only != "" && exchangeName[l.Exchange] != *only {
			return
		}
		if len(blocks) == 0 || blocks[len(blocks)-1].n != l.Block {
			blocks = append(blocks, srcBlock{n: l.Block})
		}
		blocks[len(blocks)-1].lines = append(blocks[len(blocks)-1].lines, l)
	})
	if len(blocks) == 0 {
		must(errors.New("empty corpus"))
	}
	fmt.Printf("corpus: %d source blocks %d..%d\n", len(blocks), blocks[0].n, blocks[len(blocks)-1].n)
	if g := *shuffle; g > 0 {
		// Mainnet PM traffic changes a lot over the hours a corpus spans, so
		// chain order makes the load drift during a run. Shuffle groups of g
		// consecutive blocks (keeps the user mix inside a group).
		var groups [][]srcBlock
		for i := 0; i < len(blocks); i += g {
			groups = append(groups, blocks[i:min(i+g, len(blocks))])
		}
		rng := mrand.New(mrand.NewSource(*seed))
		rng.Shuffle(len(groups), func(i, j int) { groups[i], groups[j] = groups[j], groups[i] })
		shuffled := make([]srcBlock, 0, len(blocks))
		for _, gr := range groups {
			shuffled = append(shuffled, gr...)
		}
		blocks = shuffled
		fmt.Printf("corpus shuffled in %d groups of %d blocks (seed %d)\n", len(groups), g, *seed)
	}

	c, err := rpc.Dial(*url)
	must(err)
	ctx := context.Background()
	txSigner := types.LatestSignerForChainID(chainID)

	st := runStats{reasons: map[string]int{}}
	pos := *skip
	if pos >= len(blocks) {
		must(fmt.Errorf("skip %d beyond corpus (%d blocks)", pos, len(blocks)))
	}
	// prepared is one signed synthetic tx and the remap entries it needs.
	type prepared struct {
		raw  hexutil.Bytes
		sigs []Signer
	}

	// prep rewrites and signs one real match. ok=false means skipped.
	prep := func(l corpusLine) (prepared, bool) {
		mt, err := decodeMatch(l.Exchange, l.Input)
		if err != nil {
			st.reasons["decode"]++
			return prepared{}, false
		}
		if err := mt.roundTrip(); err != nil {
			st.reasons["roundtrip"]++
			return prepared{}, false
		}

		var entries []Signer
		all := append([]*Order{&mt.Taker}, nil...)
		for i := range mt.Makers {
			all = append(all, &mt.Makers[i])
		}
		for _, o := range all {
			e, err := replayOrder(o, l.Exchange, orderKey)
			if err != nil {
				st.reasons["order:"+err.Error()]++
				st.skipped++
				return prepared{}, false
			}
			entries = append(entries, e)
		}

		data, err := mt.repack()
		if err != nil {
			st.reasons["repack"]++
			st.skipped++
			return prepared{}, false
		}
		gas := l.GasLimit
		if *shape == "batch" && l.Exchange == exV3 {
			var gl uint64
			data, gl, err = batchItem(data, len(mt.Makers))
			if err != nil {
				st.reasons["batch"]++
				st.skipped++
				return prepared{}, false
			}
			gas = gl + 100_000
		}

		tip, cap := big.NewInt(30e9), big.NewInt(5000e9)
		if l.Tip != nil {
			tip = new(big.Int).Set(l.Tip.ToInt())
			if *tipMul != 1 {
				f, _ := new(big.Float).Mul(new(big.Float).SetInt(tip), big.NewFloat(*tipMul)).Int(nil)
				tip = f
			}
		}
		if l.FeeCap != nil && l.FeeCap.ToInt().Cmp(cap) > 0 {
			cap = new(big.Int).Set(l.FeeCap.ToInt())
		}
		if tip.Cmp(cap) > 0 {
			cap = new(big.Int).Set(tip)
		}

		to := l.Exchange
		pool := pools[l.Exchange]
		if len(pool) == 0 {
			st.reasons["no operator pool for "+exchangeName[l.Exchange]]++
			st.skipped++
			return prepared{}, false
		}
		tx, err := types.SignNewTx(pool[nextOp[l.Exchange]%len(pool)], txSigner, &types.DynamicFeeTx{
			ChainID: chainID, Nonce: 0, GasTipCap: tip, GasFeeCap: cap, Gas: gas, To: &to, Data: data,
		})
		nextOp[l.Exchange]++
		must(err)
		raw, _ := tx.MarshalBinary()
		st.matches++
		st.origGas += l.GasUsed
		st.orders += len(entries)

		return prepared{raw: raw, sigs: entries}, true
	}

	// The bag: every source block from -skip to the corpus end, signed before
	// the clock starts, so the send loop does no signing (no CPU taken from
	// the producer during the measured window, no falling behind at high m).
	var bag [][]prepared
	if *useBag {
		t0 := time.Now()
		bag = make([][]prepared, len(blocks))
		n := 0
		for i := pos; i < len(blocks); i++ {
			for _, l := range blocks[i].lines {
				if pr, ok := prep(l); ok {
					bag[i] = append(bag[i], pr)
					n++
				}
			}
		}
		fmt.Printf("bag: %d txs from %d source blocks signed in %s\n", n, len(blocks)-pos, time.Since(t0).Round(time.Second))
	}

	credit := 0.0
	var lastHead uint64
	end := time.Now().Add(*duration)
	fmt.Printf("clock start %s\n", time.Now().UTC().Format("2006-01-02T15:04:05"))

	for time.Now().Before(end) && (*maxTxs == 0 || st.txs < *maxTxs) {
		var headHex hexutil.Uint64
		if err := c.CallContext(ctx, &headHex, "eth_blockNumber"); err != nil {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		head := uint64(headHex)
		if head == lastHead {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		lastHead = head
		st.ticks++

		credit += *m
		var batch []prepared
		for credit >= 1 {
			i := pos % len(blocks)
			if *useBag && bag[i] != nil {
				batch = append(batch, bag[i]...)
			} else {
				for _, l := range blocks[i].lines {
					if pr, ok := prep(l); ok {
						batch = append(batch, pr)
					}
				}
			}
			pos++
			credit--
			st.srcBlocks++
		}
		if *maxTxs > 0 && len(batch) > *maxTxs-st.txs {
			batch = batch[:*maxTxs-st.txs]
		}

		var signers []Signer
		var raws []hexutil.Bytes
		var nsig []int // signer entries per tx
		for _, pr := range batch {
			raws = append(raws, pr.raw)
			signers = append(signers, pr.sigs...)
			nsig = append(nsig, len(pr.sigs))
		}

		if len(raws) == 0 {
			continue
		}

		// Real txs reach the pool during the block, not all at the head. Send
		// the batch in chunks spread over -spread so prefetch readiness at apply
		// is like real traffic. Each chunk registers its signers (P forwards
		// them to I) before its txs.
		chunks := *nChunks
		if chunks < 1 || *spread <= 0 {
			chunks = 1
		}
		gap := *spread / time.Duration(chunks)
		ti, si := 0, 0
		for k := 0; k < chunks && ti < len(raws); k++ {
			if k > 0 {
				time.Sleep(gap)
			}
			end := len(raws) * (k + 1) / chunks
			if end <= ti {
				continue
			}
			sn := 0
			for _, n := range nsig[ti:end] {
				sn += n
			}
			var nreg int
			if err := c.CallContext(ctx, &nreg, "shadow_registerSigners", signers[si:si+sn]); err != nil {
				st.reasons["register:"+err.Error()]++
				ti, si = end, si+sn
				continue
			}
			var res struct {
				Accepted int      `json:"accepted"`
				Errors   []string `json:"errors"`
			}
			if err := c.CallContext(ctx, &res, "shadow_submitTransactions", raws[ti:end]); err != nil {
				st.reasons["submit:"+err.Error()]++
				st.submitErr += end - ti
			} else {
				st.txs += res.Accepted
				for _, e := range res.Errors {
					st.reasons["rejected:"+e]++
				}
			}
			ti, si = end, si+sn
		}

		if st.ticks%20 == 0 {
			fmt.Printf("head %d ticks %d srcBlocks %d txs %d orders %d skipped %d\n", head, st.ticks, st.srcBlocks, st.txs, st.orders, st.skipped)
		}
	}

	if pos >= len(blocks) {
		fmt.Printf("WARNING: corpus wrapped (pos %d, %d blocks): later blocks replayed warm users\n", pos, len(blocks))
	}
	fmt.Printf("next skip %d, original gasUsed/tx %d\n", pos%len(blocks), st.origGas/uint64(max(st.matches, 1)))
	fmt.Printf("done: ticks %d srcBlocks %d matches %d txs %d orders %d skipped %d submitErr %d\nreasons %v\n",
		st.ticks, st.srcBlocks, st.matches, st.txs, st.orders, st.skipped, st.submitErr, st.reasons)
}
