package main

import (
	"flag"
	"fmt"

	"github.com/ethereum/go-ethereum/crypto"
)

// selftest runs the replay offline on a corpus and checks every rewritten tx:
// unchanged repack == original input, and after replay each order's new
// signature recovers our order key on the digest computed from the NEW
// calldata, with the registered digest equal to that digest.
func selftest(argv []string) {
	fs := flag.NewFlagSet("selftest", flag.ExitOnError)
	corpusPath := fs.String("corpus", "corpus.jsonl", "real matches")
	must(fs.Parse(argv))

	key, err := crypto.GenerateKey()
	must(err)
	me := crypto.PubkeyToAddress(key.PublicKey)

	fails := map[string]int{}
	var txs, orders, ok, batch int

	readCorpus(*corpusPath, func(l corpusLine) {
		txs++
		mt, err := decodeMatch(l.Exchange, l.Input)
		if err != nil {
			fails["decode"]++
			return
		}
		if err := mt.roundTrip(); err != nil {
			fails["roundtrip"]++
			return
		}
		if same, err := mt.repack(); err != nil || !bytesEqual(same, l.Input) {
			fails["repack-unchanged"]++
			return
		}

		var regs []Signer
		all := append([]*Order{&mt.Taker}, nil...)
		for i := range mt.Makers {
			all = append(all, &mt.Makers[i])
		}
		for _, o := range all {
			e, err := replayOrder(o, l.Exchange, key)
			if err != nil {
				fails["replay:"+err.Error()]++
				return
			}
			regs = append(regs, e)
		}
		data, err := mt.repack()
		if err != nil {
			fails["repack"]++
			return
		}
		if len(data) != len(l.Input) {
			fails["len-changed"]++
		}

		re, err := decodeMatch(l.Exchange, data)
		if err != nil {
			fails["redecode"]++
			return
		}
		got := append([]Order{re.Taker}, re.Makers...)
		version := "2"
		if l.Exchange == exV3 {
			version = "3"
		}
		dom := domainSeparator("Polymarket CTF Exchange", version, chainID, l.Exchange)
		for i, o := range got {
			orders++
			var d [32]byte
			var sig []byte
			if o.SignatureType != sig1271 {
				d, sig = eip712(dom, o.structHash()), o.Signature
			} else {
				p, err := parse1271(o.Signature)
				if err != nil || p.Contents != o.structHash() || p.AppDomain != dom {
					fails["1271-reparse"]++
					continue
				}
				d, sig = typedDataSignDigest(p, o.structHash(), chainID, o.Signer), p.ECDSA
			}
			a, err := recoverAddr(d, sig)
			if err != nil || a != me {
				fails["recover-not-ours"]++
				continue
			}
			if regs[i].Digest != d {
				fails["registered-digest-differs"]++
				continue
			}
			ok++
		}
		if l.Exchange == exV3 {
			if _, _, err := batchItem(data, len(mt.Makers)); err != nil {
				fails["batch"]++
			} else {
				batch++
			}
		}
	})

	fmt.Printf("selftest: txs %d orders %d ok %d batchable %d fails %v\n", txs, orders, ok, batch, fails)
}
