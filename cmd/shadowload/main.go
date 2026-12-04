// Command shadowload is the live-shadow load generator (lab only).
//
// The load is a replay of REAL Polymarket matches: real makers, takers,
// tokens, amounts and signature types, taken from the last hours of mainnet
// blocks, so the state the builder reads is the real users' state (real cold
// reads). Only the order salt changes (new order hashes, so orderStatus does
// not block re-fills); the replayed orders are signed with our key and the
// ecrecover remap returns the real signer. Senders are our operator keys,
// funded and given the operator role by the overlay.
//
// Subcommands:
//
//	extract -rpc URL -from N -to M -out corpus.jsonl   decode real successful match txs
//	verify  -rpc URL -in corpus.jsonl                  check order hashing against real signatures
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

var chainID = big.NewInt(137)

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: shadowload extract|verify [flags]")
		os.Exit(2)
	}

	switch os.Args[1] {
	case "extract":
		extract(os.Args[2:])
	case "verify":
		verify(os.Args[2:])
	case "operators":
		operators(os.Args[2:])
	case "selftest":
		selftest(os.Args[2:])
	case "run":
		run(os.Args[2:])
	default:
		fmt.Fprintln(os.Stderr, "unknown subcommand", os.Args[1])
		os.Exit(2)
	}
}

// corpusLine is one real successful match tx.
type corpusLine struct {
	Exchange common.Address `json:"ex"`
	Block    uint64         `json:"b"`
	Tx       common.Hash    `json:"tx"`
	GasUsed  uint64         `json:"gu"`
	GasLimit uint64         `json:"gl"`
	Input    hexutil.Bytes  `json:"in"`
	Tip      *hexutil.Big   `json:"tip,omitempty"`
	FeeCap   *hexutil.Big   `json:"cap,omitempty"`
}

type rpcTx struct {
	Hash  common.Hash     `json:"hash"`
	To    *common.Address `json:"to"`
	Input hexutil.Bytes   `json:"input"`
	Gas   hexutil.Uint64  `json:"gas"`
	Tip   *hexutil.Big    `json:"maxPriorityFeePerGas"`
	Cap   *hexutil.Big    `json:"maxFeePerGas"`
	Price *hexutil.Big    `json:"gasPrice"`
}

type rpcBlock struct {
	Txs []rpcTx `json:"transactions"`
}

type rpcReceipt struct {
	TxHash  common.Hash    `json:"transactionHash"`
	Status  hexutil.Uint64 `json:"status"`
	GasUsed hexutil.Uint64 `json:"gasUsed"`
}

func extract(argv []string) {
	fs := flag.NewFlagSet("extract", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC")
	from := fs.Uint64("from", 0, "first block")
	to := fs.Uint64("to", 0, "last block (inclusive)")
	out := fs.String("out", "corpus.jsonl", "output file")
	workers := fs.Int("workers", 8, "parallel block fetchers")
	must(fs.Parse(argv))

	c, err := rpc.Dial(*url)
	must(err)

	f, err := os.Create(*out)
	must(err)
	defer f.Close()

	w := bufio.NewWriter(f)
	defer w.Flush()

	ctx := context.Background()
	counts := map[string]int{}

	// fetch returns the corpus lines of one block and its per-class counts.
	fetch := func(n uint64) ([][]byte, map[string]int) {
		cnt := map[string]int{}

		var b rpcBlock
		must(c.CallContext(ctx, &b, "eth_getBlockByNumber", hexutil.EncodeUint64(n), true))

		var wanted []rpcTx
		for _, tx := range b.Txs {
			if tx.To != nil && exchangeName[*tx.To] != "" {
				wanted = append(wanted, tx)
			}
		}
		if len(wanted) == 0 {
			return nil, cnt
		}

		var rcpts []rpcReceipt
		must(c.CallContext(ctx, &rcpts, "eth_getBlockReceipts", hexutil.EncodeUint64(n)))
		status := map[common.Hash]rpcReceipt{}
		for _, r := range rcpts {
			status[r.TxHash] = r
		}

		var lines [][]byte
		for _, tx := range wanted {
			r, ok := status[tx.Hash]
			if !ok || r.Status != 1 {
				cnt["failed"]++
				continue
			}
			if _, err := decodeMatch(*tx.To, tx.Input); err != nil {
				cnt["other:"+exchangeName[*tx.To]]++
				continue
			}
			cnt[exchangeName[*tx.To]]++
			line, _ := json.Marshal(corpusLine{Exchange: *tx.To, Block: n, Tx: tx.Hash, GasUsed: uint64(r.GasUsed), GasLimit: uint64(tx.Gas), Input: tx.Input, Tip: firstBig(tx.Tip, tx.Price), FeeCap: firstBig(tx.Cap, tx.Price)})
			lines = append(lines, append(line, '\n'))
		}

		return lines, cnt
	}

	// Windows of blocks: fetched in parallel, written in block order.
	const window = 500
	for start := *from; start <= *to; start += window {
		end := start + window - 1
		if end > *to {
			end = *to
		}

		res := make([][][]byte, end-start+1)
		cnts := make([]map[string]int, end-start+1)
		next := make(chan uint64)
		var wg sync.WaitGroup
		for i := 0; i < max(*workers, 1); i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := range next {
					res[n-start], cnts[n-start] = fetch(n)
				}
			}()
		}
		for n := start; n <= end; n++ {
			next <- n
		}
		close(next)
		wg.Wait()

		for i := range res {
			for _, l := range res[i] {
				w.Write(l)
			}
			for k, v := range cnts[i] {
				counts[k] += v
			}
		}

		if (start-*from)%2000 == 0 {
			fmt.Fprintln(os.Stderr, "block", start, counts)
		}
	}

	fmt.Println("done", counts)
}

func firstBig(a, b *hexutil.Big) *hexutil.Big {
	if a != nil {
		return a
	}

	return b
}

func readCorpus(path string, fn func(corpusLine)) {
	f, err := os.Open(path)
	must(err)
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var l corpusLine
		must(json.Unmarshal(sc.Bytes(), &l))
		fn(l)
	}
	must(sc.Err())
}

func verify(argv []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC (for deposit wallet code)")
	in := fs.String("in", "corpus.jsonl", "corpus")
	limit := fs.Int("limit", 2000, "max txs")
	must(fs.Parse(argv))

	c, err := rpc.Dial(*url)
	must(err)

	// Candidate EIP-712 domains per exchange; verify reports which one recovers.
	names := []string{"Polymarket CTF Exchange", "Polymarket Neg Risk CTF Exchange", "Polymarket Exchange"}
	versions := []string{"1", "2", "3"}

	type key struct {
		ex  string
		sig uint8
	}
	ok, bad := map[key]int{}, map[key]int{}
	badWhy := map[string]int{}
	domainHit := map[string]int{}
	owners := map[common.Address]common.Address{}
	recovered := map[common.Address]map[common.Address]int{}
	parseErr := map[int]int{}
	why1271 := map[string]int{}
	mismatch := map[common.Address]map[common.Address]int{}

	walletOwner := func(w common.Address) (common.Address, error) {
		if o, ok := owners[w]; ok {
			return o, nil
		}
		var code hexutil.Bytes
		if err := c.CallContext(context.Background(), &code, "eth_getCode", w, "latest"); err != nil {
			return common.Address{}, err
		}
		if len(code) != 146 {
			return common.Address{}, fmt.Errorf("wallet code len %d", len(code))
		}
		o := common.BytesToAddress(code[82+32+12 : 82+64])
		owners[w] = o
		return o, nil
	}

	n := 0
	readCorpus(*in, func(l corpusLine) {
		if n >= *limit {
			return
		}
		n++

		m, err := decodeMatch(l.Exchange, l.Input)
		must(err)
		exn := exchangeName[l.Exchange]

		for _, o := range append([]Order{m.Taker}, m.Makers...) {
			k := key{exn, o.SignatureType}
			sh := o.structHash()
			found := ""

			for _, nm := range names {
				for _, v := range versions {
					dom := domainSeparator(nm, v, chainID, l.Exchange)
					switch o.SignatureType {
					case sig1271:
						p, err := parse1271(o.Signature)
						if err != nil {
							if nm == names[0] && v == versions[0] {
								parseErr[len(o.Signature)]++
								if parseErr[len(o.Signature)] == 1 {
									fmt.Printf("sample sig len %d signer %s: %x\n", len(o.Signature), o.Signer.Hex(), o.Signature)
								}
							}
							continue
						}
						if p.Contents != sh {
							if nm == names[0] && v == versions[0] {
								why1271["contents!=structHash"]++
							}
							continue
						}
						if p.AppDomain != dom {
							continue
						}
						rec, rerr := recoverAddr(typedDataSignDigest(p, sh, chainID, o.Signer), p.ECDSA)
						if rerr != nil {
							continue
						}
						owner, err := walletOwner(o.Signer)
						if err != nil {
							// Other wallet type: owner not in code. Accept the
							// recovered owner, checked for consistency below.
							if recovered[o.Signer] == nil {
								recovered[o.Signer] = map[common.Address]int{}
							}
							recovered[o.Signer][rec]++
							found = nm + "/" + v + " (recovered)"
							continue
						}
						if rec == owner {
							found = nm + "/" + v
						} else {
							why1271["recovered!=codeOwner"]++
							if mismatch[o.Signer] == nil {
								mismatch[o.Signer] = map[common.Address]int{}
							}
							mismatch[o.Signer][rec]++
							if len(mismatch) == 1 && mismatch[o.Signer][rec] == 1 {
								fmt.Println("mismatch sample wallet", o.Signer.Hex(), "codeOwner", owner.Hex(), "recovered", rec.Hex())
							}
						}
					default:
						if a, err := recoverAddr(eip712(dom, sh), o.Signature); err == nil && a == o.Signer {
							found = nm + "/" + v
						}
					}
				}
			}

			if found != "" {
				ok[k]++
				domainHit[exn+" "+found]++
			} else {
				bad[k]++
				if len(badWhy) < 20 {
					badWhy[fmt.Sprintf("%s sig%d siglen%d tx %s", exn, o.SignatureType, len(o.Signature), l.Tx.Hex()[:12])]++
				}
			}
		}
	})

	var keys []key
	for k := range ok {
		keys = append(keys, k)
	}
	for k := range bad {
		if _, seen := ok[k]; !seen {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ex != keys[j].ex {
			return keys[i].ex < keys[j].ex
		}
		return keys[i].sig < keys[j].sig
	})

	fmt.Println("txs checked", n)
	for _, k := range keys {
		fmt.Printf("%-10s sigType %d  verified %6d  failed %6d\n", k.ex, k.sig, ok[k], bad[k])
	}
	fmt.Println("domains:", domainHit)
	multi, consistent := 0, 0
	for _, set := range recovered {
		total := 0
		for _, c := range set {
			total += c
		}
		if total > 1 {
			multi++
			if len(set) == 1 {
				consistent++
			}
		}
	}
	fmt.Printf("recovered-owner wallets: %d, with >1 order: %d, one owner across all orders: %d\n", len(recovered), multi, consistent)
	fmt.Println("1271 parse errors by sig length:", parseErr)
	fmt.Println("1271 reasons:", why1271)
	mm, mmc := 0, 0
	for _, set := range mismatch {
		t := 0
		for _, c := range set {
			t += c
		}
		if t > 1 {
			mm++
			if len(set) == 1 {
				mmc++
			}
		}
	}
	fmt.Printf("mismatch wallets: %d, with >1 order: %d, one recovered owner: %d\n", len(mismatch), mm, mmc)
	if len(badWhy) > 0 {
		fmt.Println("failures (sample):", badWhy)
	}
}
