package legacypool

// Lab-only mempool stress test (live-shadow investigation). Skipped unless
// SHADOW_TXPOOL_STRESS=1. It drives the real LegacyPool with BP txpool
// settings and Polymarket-shaped load:
//
//   - ingress: RATE tx/s, each tx delivered DUP times (p2p duplicates), every
//     delivery decoded from RLP so sender recovery is paid like on the wire,
//     in batches of BATCH from W concurrent "peers";
//   - miner: Pending() every 100 ms (sequencer fill poll);
//   - chain: a block every 1.5 s includes up to CAP txs from Pending() (nonce
//     order per sender), advances the senders' nonces and resets the pool.
//
// Output: one line per 10 s window plus a summary (pool size, add / Pending /
// reset latency, errors by kind, inclusion latency, heap).

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

type stressChain struct {
	cfg   *params.ChainConfig
	mu    sync.Mutex
	state *state.StateDB
	head  atomic.Pointer[types.Header]
	feed  event.Feed
}

func (c *stressChain) Config() *params.ChainConfig { return c.cfg }
func (c *stressChain) CurrentBlock() *types.Header  { return c.head.Load() }
func (c *stressChain) GetBlock(hash common.Hash, number uint64) *types.Block {
	if h := c.head.Load(); h.Hash() == hash {
		return types.NewBlock(h, nil, nil, trie.NewStackTrie(nil))
	}
	return nil
}
func (c *stressChain) StateAt(common.Hash) (*state.StateDB, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.Copy(), nil
}
func (c *stressChain) PostExecState(*types.Header) (*state.StateDB, error) { return c.StateAt(common.Hash{}) }
func (c *stressChain) SubscribeChainHeadEvent(ch chan<- core.ChainHeadEvent) event.Subscription {
	return c.feed.Subscribe(ch)
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

type latRec struct {
	mu sync.Mutex
	v  []float64 // ms
}

func (l *latRec) add(d time.Duration) {
	l.mu.Lock()
	l.v = append(l.v, float64(d.Microseconds())/1000)
	l.mu.Unlock()
}

func (l *latRec) take() []float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := l.v
	l.v = nil
	return v
}

func pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[int(p*float64(len(s)-1))]
}

func errKind(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, txpool.ErrAlreadyKnown):
		return "known"
	case errors.Is(err, txpool.ErrUnderpriced):
		return "underpriced"
	case errors.Is(err, ErrTxPoolOverflow):
		return "overflow"
	case errors.Is(err, core.ErrNonceTooLow):
		return "nonceLow"
	case errors.Is(err, txpool.ErrReplaceUnderpriced):
		return "replace"
	default:
		return "other:" + err.Error()
	}
}

func TestShadowTxpoolStress(t *testing.T) {
	if os.Getenv("SHADOW_TXPOOL_STRESS") != "1" {
		t.Skip("lab stress test; set SHADOW_TXPOOL_STRESS=1")
	}
	var (
		rate     = envInt("RATE", 340)    // tx/s offered (unique)
		dur      = envInt("DUR", 120)     // seconds
		senders  = envInt("SENDERS", 2000)
		dup      = envInt("DUP", 3)       // deliveries per tx
		batch    = envInt("BATCH", 32)    // txs per delivery batch
		workers  = envInt("W", 16)        // concurrent ingress "peers"
		capTx    = envInt("CAP", 455)     // txs per block (160M gas / ~351k gas per PM tx)
		calldata = envInt("CALLDATA", 1800)
		gasLimit = uint64(envInt("TXGAS", 400_000))
	)
	cfg := *params.TestChainConfig
	cfg.BerlinBlock, cfg.LondonBlock = common.Big0, common.Big0
	signer := types.LatestSigner(&cfg)
	baseFee := big.NewInt(30e9)
	feeCap, tip := big.NewInt(100e9), big.NewInt(30e9)

	// Senders and pre-signed load (signing excluded from the clock, like the lab generator).
	keys := make([]*ecdsa.PrivateKey, senders)
	addrs := make([]common.Address, senders)
	sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	for i := range keys {
		keys[i], _ = crypto.GenerateKey()
		addrs[i] = crypto.PubkeyToAddress(keys[i].PublicKey)
		sdb.AddBalance(addrs[i], uint256.MustFromBig(new(big.Int).Exp(big.NewInt(10), big.NewInt(24), nil)), tracing.BalanceChangeTransfer)
	}
	total := rate * dur
	raws := make([][]byte, total)
	hashes := make([]common.Hash, total)
	nonces := make([]uint64, senders)
	data := make([]byte, calldata)
	rand.New(rand.NewSource(1)).Read(data)
	to := common.HexToAddress("0xe111180000d2663c0091e4f400237545b87b996b")
	signStart := time.Now()
	for i := 0; i < total; i++ {
		s := i % senders
		d := append([]byte(nil), data...)
		d[0], d[1], d[2], d[3] = byte(i), byte(i>>8), byte(i>>16), byte(i>>24)
		tx, err := types.SignTx(types.NewTx(&types.DynamicFeeTx{ChainID: cfg.ChainID, Nonce: nonces[s], GasTipCap: tip,
			GasFeeCap: feeCap, Gas: gasLimit, To: &to, Data: d}), signer, keys[s])
		if err != nil {
			t.Fatal(err)
		}
		nonces[s]++
		raws[i], _ = tx.MarshalBinary()
		hashes[i] = tx.Hash()
	}
	t.Logf("signed %d txs in %v (excluded)", total, time.Since(signStart))

	chain := &stressChain{cfg: &cfg, state: sdb}
	chain.head.Store(&types.Header{Number: big.NewInt(1), GasLimit: 160_000_000, BaseFee: baseFee, Difficulty: common.Big0})
	pcfg := DefaultConfig
	pcfg.Journal, pcfg.NoLocals = "", true
	pcfg.PriceLimit = 25e9
	pcfg.AccountSlots, pcfg.GlobalSlots, pcfg.AccountQueue, pcfg.GlobalQueue = 256, 65536, 256, 65536
	pcfg.Lifetime = 90 * time.Minute
	pool := New(pcfg, chain)
	if err := pool.Init(pcfg.PriceLimit, chain.CurrentBlock(), newReserver()); err != nil {
		t.Fatal(err)
	}
	<-pool.initDoneCh
	defer pool.Close()

	var (
		addLat, pendLat, resetLat, inclLat latRec
		errMu                              sync.Mutex
		errs                               = map[string]int{}
		delivered, included                atomic.Int64
		firstSeen                          sync.Map // hash -> time.Time
		stop                               = make(chan struct{})
		wg                                 sync.WaitGroup
	)
	addErr := func(k string, n int) { errMu.Lock(); errs[k] += n; errMu.Unlock() }

	// Ingress: pace RATE unique tx/s, each delivered DUP times, shuffled into batches.
	batches := make(chan []int, 4096)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range batches {
				txs := make([]*types.Transaction, 0, len(b))
				now := time.Now()
				for _, i := range b {
					tx := new(types.Transaction)
					if err := tx.UnmarshalBinary(raws[i]); err != nil {
						panic(err)
					}
					firstSeen.LoadOrStore(hashes[i], now)
					txs = append(txs, tx)
				}
				start := time.Now()
				res := pool.Add(txs, false)
				el := time.Since(start)
				for range txs {
					addLat.add(el / time.Duration(len(txs)))
				}
				kinds := map[string]int{}
				for _, e := range res {
					kinds[errKind(e)]++
				}
				for k, n := range kinds {
					addErr(k, n)
				}
				delivered.Add(int64(len(txs)))
			}
		}()
	}
	go func() {
		defer close(batches)
		rng := rand.New(rand.NewSource(2))
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		next, carry := 0, 0.0
		for next < total {
			<-tick.C
			carry += float64(rate) / 100
			n := int(carry)
			carry -= float64(n)
			if next+n > total {
				n = total - next
			}
			var del []int
			for i := next; i < next+n; i++ {
				for d := 0; d < dup; d++ {
					del = append(del, i)
				}
			}
			next += n
			rng.Shuffle(len(del), func(a, b int) { del[a], del[b] = del[b], del[a] })
			for len(del) > 0 {
				k := batch
				if k > len(del) {
					k = len(del)
				}
				batches <- del[:k]
				del = del[k:]
			}
		}
	}()

	// Miner poll: Pending() every 100 ms.
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				s := time.Now()
				_ = pool.Pending(txpool.PendingFilter{}, nil)
				pendLat.add(time.Since(s))
			}
		}
	}()

	// Chain: block every 1.5 s, include up to capTx in nonce order, advance nonces, reset.
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(1500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				pend := pool.Pending(txpool.PendingFilter{}, nil)
				took := map[common.Address]uint64{}
				n := 0
				for n < capTx {
					progress := false
					for addr, list := range pend {
						if n >= capTx {
							break
						}
						if len(list) == 0 {
							continue
						}
						lt := list[0]
						pend[addr] = list[1:]
						took[addr] = lt.Tx.Nonce() + 1
						if v, ok := firstSeen.Load(lt.Hash); ok {
							inclLat.add(time.Since(v.(time.Time)))
						}
						n++
						progress = true
					}
					if !progress {
						break
					}
				}
				chain.mu.Lock()
				for a, nn := range took {
					chain.state.SetNonce(a, nn, tracing.NonceChangeUnspecified)
				}
				chain.mu.Unlock()
				old := chain.head.Load()
				nh := &types.Header{Number: new(big.Int).Add(old.Number, common.Big1), ParentHash: old.Hash(),
					GasLimit: old.GasLimit, BaseFee: baseFee, Difficulty: common.Big0, Time: old.Time + 1}
				chain.head.Store(nh)
				s := time.Now()
				pool.Reset(old, nh)
				resetLat.add(time.Since(s))
				included.Add(int64(n))
			}
		}
	}()

	// Report every 10 s.
	fmt.Printf("STRESS rate=%d/s dur=%ds senders=%d dup=%d batch=%d workers=%d cap=%d/block calldata=%dB\n",
		rate, dur, senders, dup, batch, workers, capTx, calldata)
	fmt.Printf("%5s %8s %8s %8s %8s | %8s %8s | %8s %8s | %8s %8s | %9s %9s | %s\n", "t", "deliv/s", "incl/s", "pending", "queued",
		"add p50", "add p99", "pend p50", "pend p99", "rst p50", "rst p99", "incl p50", "incl p99", "errors (cumulative)")
	var lastD, lastI int64
	all := map[string][]float64{}
	for sec := 10; sec <= dur+20; sec += 10 {
		time.Sleep(10 * time.Second)
		a, p, r, il := addLat.take(), pendLat.take(), resetLat.take(), inclLat.take()
		all["add"], all["pend"], all["reset"], all["incl"] = append(all["add"], a...), append(all["pend"], p...), append(all["reset"], r...), append(all["incl"], il...)
		pn, qn := pool.Stats()
		d, in := delivered.Load(), included.Load()
		errMu.Lock()
		es := fmt.Sprint(errs)
		errMu.Unlock()
		fmt.Printf("%5d %8d %8d %8d %8d | %8.3f %8.3f | %8.1f %8.1f | %8.1f %8.1f | %9.0f %9.0f | %s\n", sec, (d-lastD)/10, (in-lastI)/10, pn, qn,
			pct(a, .5), pct(a, .99), pct(p, .5), pct(p, .99), pct(r, .5), pct(r, .99), pct(il, .5), pct(il, .99), es)
		lastD, lastI = d, in
	}
	close(stop)
	wg.Wait()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Printf("SUMMARY rate=%d dup=%d senders=%d cap=%d | add/tx p50 %.3f p99 %.3f ms | Pending p50 %.1f p99 %.1f max %.1f ms | reset p50 %.1f p99 %.1f max %.1f ms | incl p50 %.0f p99 %.0f ms | included %d of %d | heap %d MiB | errors %v\n",
		rate, dup, senders, capTx, pct(all["add"], .5), pct(all["add"], .99), pct(all["pend"], .5), pct(all["pend"], .99), pct(all["pend"], 1),
		pct(all["reset"], .5), pct(all["reset"], .99), pct(all["reset"], 1), pct(all["incl"], .5), pct(all["incl"], .99),
		included.Load(), total, ms.HeapAlloc>>20, errs)
}
