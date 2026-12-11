package eth

// Lab-only live shadow wiring (see core/blockchain_shadow.go, miner/shadow.go
// and eth/protocols/shadow). Off unless [shadow] role is set.

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/blockstm"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/shadow"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/miner"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

const (
	shadowRoleProducer = "producer"
	shadowRoleImporter = "importer"

	shadowStatsKeep    = 2048             // records kept for shadow_stats
	shadowParentWait   = 3 * time.Second  // importer: wait for the real parent
	shadowSignerMaxAge = 10 * time.Minute // ecrecover remap entries older than this are pruned
)

var shadowSignersRecvMeter = metrics.NewRegisteredMeter("shadow/signers/received", nil)

// ShadowRecord is one producer build or importer import, for shadow_stats.
type ShadowRecord struct {
	Role     string      `json:"role"`
	Number   uint64      `json:"number"`
	Hash     common.Hash `json:"hash"`
	Txs      int         `json:"txs"`
	Gas      uint64      `json:"gas"`
	GasLimit uint64      `json:"gasLimit"`
	Bytes    int         `json:"bytes"` // producer: block RLP; importer: wire message
	Error    string      `json:"error,omitempty"`

	// Producer
	BuildMs          float64 `json:"buildMs,omitempty"`
	IntRootMs        float64 `json:"intRootMs,omitempty"`
	FinalizeMs       float64 `json:"finalizeMs,omitempty"`
	FillActiveMs     float64 `json:"fillActiveMs,omitempty"`
	FillPasses       int     `json:"fillPasses,omitempty"`
	NewHeadCut       bool    `json:"newHeadCut,omitempty"`
	Synthetic        int     `json:"synthetic,omitempty"`
	SynthReverted    int     `json:"synthReverted,omitempty"`
	SynthGas         uint64  `json:"synthGas,omitempty"`
	SentTo           int     `json:"sentTo,omitempty"`
	SendMs           float64 `json:"sendMs,omitempty"`
	HandoffToSendMs  float64 `json:"handoffToSendMs,omitempty"`
	SlackMs          float64 `json:"slackMs,omitempty"`          // deadline - build done (negative = missed)
	Replaced         int     `json:"replaced,omitempty"`         // earlier builds of this height dropped
	ReleasedEarly    bool    `json:"releasedEarly,omitempty"`    // a higher height arrived before the deadline
	DeadlineToSendMs float64 `json:"deadlineToSendMs,omitempty"` // send start - deadline (encode + dry commit + lateness)

	// Importer
	TransitMs    float64 `json:"transitMs,omitempty"`
	ParentWaitMs float64 `json:"parentWaitMs,omitempty"`
	LockWaitMs   float64 `json:"lockWaitMs,omitempty"`
	ProcessMs    float64 `json:"processMs,omitempty"`
	TotalMs      float64 `json:"totalMs,omitempty"`

	// Both
	WitnessBytes int                  `json:"witnessBytes,omitempty"`
	WitnessEncMs float64              `json:"witnessEncMs,omitempty"`
	DryCommitMs  float64              `json:"dryCommitMs,omitempty"`
	Commit       state.DryCommitStats `json:"commit"`

	// Block-owned measurements (reader hit/miss, prefetch readiness, VM counters)
	Build  *miner.ShadowBuildMeasure `json:"build,omitempty"`  // producer
	Import *ShadowImportMeasure      `json:"import,omitempty"` // importer
	At     time.Time                 `json:"at"`
}

type shadowNode struct {
	role      string
	chain     *core.BlockChain
	table     *vm.ShadowEcrecoverTable
	overlay   *state.ShadowOverlay
	mulmodOff bool
	source    *miner.ShadowSource // producer only
	miner     *miner.Miner        // producer only (warm gate switch)
	hub       *shadow.Hub
	peers     []*enode.Node

	mu      sync.Mutex
	records []ShadowRecord

	warmReader *headReader // importer calldata warm-up (receive loop only)

	quit chan struct{}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// setupShadow builds the shadow node from config, after the miner exists and
// before protocols and APIs are registered. It refuses unsafe setups.
func setupShadow(eth *Ethereum, cfg ethconfig.ShadowConfig) (*shadowNode, error) {
	if cfg.Role == "" {
		return nil, nil
	}
	if cfg.Role != shadowRoleProducer && cfg.Role != shadowRoleImporter {
		return nil, fmt.Errorf("shadow: unknown role %q", cfg.Role)
	}

	// Startup asserts: the shadow must never reach real paths.
	switch {
	case eth.config.SyncWithWitnesses:
		return nil, errors.New("shadow: witness.syncwithwitnesses must be off")
	case eth.config.EnablePipelinedImportSRC:
		return nil, errors.New("shadow: pipelined import SRC must be off")
	case eth.config.SequencerRole != "":
		return nil, errors.New("shadow: sequencer must be off")
	case eth.blockchain.GetVMConfig().ShadowEcrecover != nil:
		return nil, errors.New("shadow: chain VM config must not carry the ecrecover remap")
	case len(cfg.Peers) == 0:
		return nil, errors.New("shadow: peers must list the other shadow node")
	case cfg.OverlayFile == "":
		return nil, errors.New("shadow: overlay file is required (same file on both nodes)")
	}

	overlay, err := state.LoadShadowOverlay(cfg.OverlayFile)
	if err != nil {
		return nil, err
	}

	n := &shadowNode{
		role:      cfg.Role,
		chain:     eth.blockchain,
		table:     vm.NewShadowEcrecoverTable(),
		overlay:   overlay,
		mulmodOff: cfg.MulmodMemoOff,
		quit:      make(chan struct{}),
	}
	n.warmReader = &headReader{chain: n.chain}

	allow := make([]enode.ID, 0, len(cfg.Peers))
	for _, url := range cfg.Peers {
		node, err := enode.Parse(enode.ValidSchemes, url)
		if err != nil {
			return nil, fmt.Errorf("shadow: bad peer %q: %w", url, err)
		}
		n.peers = append(n.peers, node)
		allow = append(allow, node.ID())
	}

	switch cfg.Role {
	case shadowRoleProducer:
		if eth.miner == nil {
			return nil, errors.New("shadow: producer needs the miner (not stateless sync)")
		}
		if cfg.OperatorsFile == "" {
			return nil, errors.New("shadow: producer needs an operators file")
		}
		ops, err := loadShadowOperators(cfg.OperatorsFile)
		if err != nil {
			return nil, err
		}
		n.hub = shadow.NewHub(allow, nil)
		pmx := make([]common.Address, 0, len(cfg.PMExchanges))
		for _, a := range cfg.PMExchanges {
			if !common.IsHexAddress(a) {
				return nil, fmt.Errorf("shadow: bad pmexchanges address %q", a)
			}
			pmx = append(pmx, common.HexToAddress(a))
		}
		if cfg.DropRealPM && len(pmx) == 0 {
			return nil, errors.New("shadow: dropreal needs pmexchanges")
		}
		n.source = miner.NewShadowSource(miner.ShadowConfig{
			Overlay:       overlay,
			Table:         n.table,
			GasLimit:      cfg.GasLimit,
			FillPoll:      cfg.FillPoll,
			MulmodMemoOff: cfg.MulmodMemoOff,
			PMExchanges:   pmx,
			DropRealPM:    cfg.DropRealPM,
			Signer:        types.LatestSigner(eth.blockchain.Config()),
			Operators:     ops,
			Send:          n.send,
		})
		eth.miner.SetShadow(n.source)
		n.miner = eth.miner

	case shadowRoleImporter:
		n.hub = shadow.NewHub(allow, n.receive)
		n.hub.OnSigners(func(entries []shadow.Signer) {
			for _, e := range entries {
				n.table.Register(e.Digest, e.Address)
			}
			shadowSignersRecvMeter.Mark(int64(len(entries)))
		})
	}

	log.Warn("LIVE SHADOW ENABLED (lab only)", "role", cfg.Role, "peers", len(allow),
		"overlayAccounts", overlay.Len(), "overlayHash", overlay.Hash(), "gasLimit", cfg.GasLimit, "fillPoll", cfg.FillPoll, "mulmodMemoOff", cfg.MulmodMemoOff, "pmExchanges", len(cfg.PMExchanges), "dropRealPM", cfg.DropRealPM)

	return n, nil
}

func loadShadowOperators(path string) ([]common.Address, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("shadow: operators: %w", err)
	}
	defer f.Close()

	var ops []common.Address
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !common.IsHexAddress(line) {
			return nil, fmt.Errorf("shadow: operators: bad address %q", line)
		}
		ops = append(ops, common.HexToAddress(line))
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("shadow: operators: %w", err)
	}
	if len(ops) == 0 {
		return nil, errors.New("shadow: operators file is empty")
	}

	return ops, nil
}

// start dials the shadow peers and starts pruning the signer table.
func (n *shadowNode) start(eth *Ethereum) {
	for _, p := range n.peers {
		eth.p2pServer.AddTrustedPeer(p)
		eth.p2pServer.AddPeer(p)
	}

	if n.source != nil {
		go n.warmPoolLoop(eth)
	}

	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()

		for {
			select {
			case <-t.C:
				n.table.Prune(time.Now().Add(-shadowSignerMaxAge))
			case <-n.quit:
				return
			}
		}
	}()
}

func (n *shadowNode) stop() { close(n.quit) }

// headReader returns a state reader of the current head, reused while the
// head does not change. Lab calldata warm-up only.
type headReader struct {
	mu    sync.Mutex
	chain *core.BlockChain
	root  common.Hash
	r     state.Reader
}

func (h *headReader) get() state.Reader {
	h.mu.Lock()
	defer h.mu.Unlock()

	head := h.chain.CurrentBlock()
	if head == nil {
		return nil
	}
	if h.r != nil && head.Root == h.root {
		return h.r
	}
	st, err := h.chain.StateAt(head.Root)
	if err != nil {
		return nil
	}
	h.root, h.r = head.Root, st.Reader()
	return h.r
}

// warmPoolLoop warms the calldata-derived keys of txs at pool admission
// (producer only; a no-op unless the warm switch is on).
func (n *shadowNode) warmPoolLoop(eth *Ethereum) {
	ch := make(chan core.NewTxsEvent, 256)
	sub := eth.txPool.SubscribeTransactions(ch, false)
	defer sub.Unsubscribe()

	hr := &headReader{chain: n.chain}
	signer := types.LatestSigner(n.chain.Config())
	for {
		select {
		case ev := <-ch:
			if core.CalldataWarm.Enabled() {
				core.CalldataWarm.Warm(ev.Txs, signer, hr.get())
			}
		case <-sub.Err():
			return
		case <-n.quit:
			return
		}
	}
}

func (n *shadowNode) record(r ShadowRecord) {
	r.At = time.Now()

	n.mu.Lock()
	defer n.mu.Unlock()

	n.records = append(n.records, r)
	if len(n.records) > shadowStatsKeep {
		n.records = n.records[len(n.records)-shadowStatsKeep:]
	}
}

// send runs on the miner's hand-off goroutine (producer).
func (n *shadowNode) send(b *miner.ShadowBuild) {
	start := time.Now()
	sent := n.hub.Broadcast(b.Block)

	r := ShadowRecord{
		Role: shadowRoleProducer, Number: b.Block.NumberU64(), Hash: b.Block.Hash(),
		Txs: len(b.Block.Transactions()), Gas: b.Block.GasUsed(), GasLimit: b.Block.GasLimit(), Bytes: b.BlockRLPBytes,
		BuildMs: ms(b.ProductionElapsed), IntRootMs: ms(b.IntermediateRootTime), FinalizeMs: ms(b.FinalizeElapsed),
		FillActiveMs: ms(b.FillActive), FillPasses: b.FillPasses, NewHeadCut: b.NewHeadCut,
		Synthetic: b.SyntheticIncluded, SynthReverted: b.SyntheticReverted, SynthGas: b.SyntheticGas, SentTo: sent, SendMs: ms(time.Since(start)),
		HandoffToSendMs: ms(start.Sub(b.HandoffAt)),
		SlackMs:         ms(b.Slack), Replaced: b.Replaced, ReleasedEarly: b.ReleasedEarly,
		DeadlineToSendMs: ms(start.Sub(b.Deadline)),
		WitnessBytes:     b.WitnessBytes, WitnessEncMs: ms(b.WitnessEncode),
		DryCommitMs: ms(b.DryCommitTime), Commit: b.Commit,
		Build: b.Measure,
	}
	if sent == 0 {
		r.Error = "no shadow peer connected"
	}
	n.record(r)

	log.Info("Shadow block built", "number", r.Number, "txs", r.Txs, "synthetic", r.Synthetic, "synthReverted", r.SynthReverted, "gas", r.Gas, "gasLimit", r.GasLimit,
		"bytes", r.Bytes, "buildMs", r.BuildMs, "witnessBytes", r.WitnessBytes,
		"commitBytes", r.Commit.TotalWriteBytes, "sentTo", sent, "sendMs", r.SendMs,
		"slackMs", r.SlackMs, "replaced", r.Replaced, "early", r.ReleasedEarly, "deadlineToSendMs", r.DeadlineToSendMs)
	logShadowBuildMeasure(r.Number, b.Measure)
}

// receive runs on the shadow/1 read loop (importer), one block at a time.
func (n *shadowNode) receive(rcv shadow.Received) {
	b := rcv.Block
	r := ShadowRecord{
		Role: shadowRoleImporter, Number: b.NumberU64(), Hash: b.Hash(),
		Txs: len(b.Transactions()), Gas: b.GasUsed(), GasLimit: b.GasLimit(), Bytes: int(rcv.Size),
		TransitMs: ms(rcv.RecvAt.Sub(rcv.SentAt)),
	}

	// Lab: warm calldata-derived keys before the parent wait and processing.
	core.CalldataWarm.Warm(b.Transactions(), types.LatestSigner(n.chain.Config()), n.warmReader.get())

	// The producer builds as soon as it has the real parent; this node may
	// still be importing it.
	waitStart := time.Now()
	for !n.chain.HasBlockAndState(b.ParentHash(), b.NumberU64()-1) && time.Since(waitStart) < shadowParentWait {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-n.quit:
			return
		}
	}
	r.ParentWaitMs = ms(time.Since(waitStart))

	st, err := n.chain.ProcessShadowBlock(b, core.ShadowImportOpts{Table: n.table, Overlay: n.overlay, MulmodMemoOff: n.mulmodOff})
	r.LockWaitMs, r.ProcessMs, r.TotalMs = ms(st.LockWait), ms(st.Process), ms(st.Total)
	r.WitnessBytes, r.WitnessEncMs = st.WitnessBytes, ms(st.WitnessEncode)
	r.DryCommitMs, r.Commit = ms(st.DryCommit), st.Commit
	if err != nil {
		r.Error = err.Error()
		if errors.Is(err, core.ErrShadowSprintStart) {
			log.Debug("Shadow block skipped", "number", r.Number, "err", err)
		} else {
			log.Warn("Shadow import failed", "number", r.Number, "hash", r.Hash, "err", err)
		}
	} else {
		log.Info("Shadow block imported", "number", r.Number, "txs", r.Txs, "gas", r.Gas, "gasLimit", r.GasLimit, "bytes", r.Bytes,
			"transitMs", r.TransitMs, "parentWaitMs", r.ParentWaitMs, "lockWaitMs", r.LockWaitMs,
			"processMs", r.ProcessMs, "totalMs", r.TotalMs, "commitBytes", r.Commit.TotalWriteBytes)
		r.Import = newShadowImportMeasure(st)
		logShadowImportMeasure(r.Number, r.Import)
	}
	n.record(r)
}

// ShadowAPI is the lab-only shadow_* RPC namespace. It is registered only
// when a shadow role is set; expose it on a private endpoint only.
type ShadowAPI struct{ n *shadowNode }

// SubmitResult is the answer of shadow_submitTransactions.
type SubmitResult struct {
	Accepted int      `json:"accepted"`
	Errors   []string `json:"errors,omitempty"`
}

// SubmitTransactions queues synthetic transactions on the producer.
func (api *ShadowAPI) SubmitTransactions(raw []hexutil.Bytes) (SubmitResult, error) {
	if api.n.source == nil {
		return SubmitResult{}, errors.New("shadow: not a producer")
	}

	txs := make([]*types.Transaction, 0, len(raw))
	var res SubmitResult
	for i, b := range raw {
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(b); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("tx %d: %v", i, err))
			continue
		}
		txs = append(txs, tx)
	}

	// Lab: synthetic txs bypass the txpool, so warm them at submission.
	if core.CalldataWarm.Enabled() {
		core.CalldataWarm.Warm(txs, types.LatestSigner(api.n.chain.Config()), api.n.warmReader.get())
	}

	accepted, errs := api.n.source.Submit(txs)
	res.Accepted = accepted
	for _, err := range errs {
		res.Errors = append(res.Errors, err.Error())
	}

	return res, nil
}

// SetAB switches the live A/B knobs on this node (lab-only). Each value is
// "on", "off", "config" or "" (unchanged). Takes effect from the next block.
func (api *ShadowAPI) SetAB(precompileCache, mulmodMemo string) (map[string]string, error) {
	mode := func(s string) (int32, error) {
		switch s {
		case "":
			return -1, nil
		case "config":
			return vm.ShadowModeConfig, nil
		case "on":
			return vm.ShadowModeOn, nil
		case "off":
			return vm.ShadowModeOff, nil
		}
		return 0, fmt.Errorf("bad mode %q (on|off|config)", s)
	}

	pc, err := mode(precompileCache)
	if err != nil {
		return nil, err
	}
	mm, err := mode(mulmodMemo)
	if err != nil {
		return nil, err
	}
	vm.ShadowSetAB(pc, mm)

	name := map[int32]string{vm.ShadowModeConfig: "config", vm.ShadowModeOn: "on", vm.ShadowModeOff: "off"}
	p, m := vm.ShadowABModes()
	log.Warn("Shadow A/B switch", "precompileCache", name[p], "mulmodMemo", name[m])

	return map[string]string{"precompileCache": name[p], "mulmodMemo": name[m]}, nil
}

// SetPrefetchGate switches the experimental builder prefetch gate (lab A/B).
func (api *ShadowAPI) SetPrefetchGate(on bool, graceMs, tailMs int) map[string]interface{} {
	miner.SetPrefetchGate(on, time.Duration(graceMs)*time.Millisecond, time.Duration(tailMs)*time.Millisecond)
	o, g, t := miner.PrefetchGateConfig()
	log.Warn("Shadow prefetch gate switch", "on", o, "grace", g, "tail", t)

	return map[string]interface{}{"on": o, "graceMs": g.Milliseconds(), "tailMs": t.Milliseconds()}
}

// SetCalldataWarm switches the lab calldata warm-up: learn recipes from
// traced prefetch runs, and warm derived keys (pool admission on the
// producer, block arrival on the importer).
func (api *ShadowAPI) SetCalldataWarm(learn, warm bool) core.CalldataWarmStats {
	core.CalldataWarm.SetMode(learn, warm)
	log.Warn("Shadow calldata warm switch", "learn", learn, "warm", warm)

	return core.CalldataWarm.Stats()
}

// SetPrefetchWorkers sets the prefetch worker pool size for new streams
// (0 = default). Lab A/B only.
func (api *ShadowAPI) SetPrefetchWorkers(n int) int {
	w := core.SetPrefetchWorkers(n)
	log.Warn("Shadow prefetch workers switch", "requested", n, "workers", w)

	return w
}

// SetPlanGasMul scales the builder prefetch plan's gas budget (0/1 = stock).
func (api *ShadowAPI) SetPlanGasMul(k int) int {
	v := miner.SetPlanGasMul(k)
	log.Warn("Shadow plan gas multiplier switch", "k", v)

	return v
}

// SetDeepStats switches lab deep read attribution (builder miss classes,
// backing read times, prefetch pipeline timing). It slows reads: use it for
// attribution runs only, never for timing A/Bs.
func (api *ShadowAPI) SetDeepStats(on bool) bool {
	state.DeepStats.Store(on)
	log.Warn("Shadow deep stats switch", "on", on)

	return on
}

// SetImportStats switches the parallel executor stats (exec CPU, chain waits,
// re-execution conflict keys) reported in shadow import records.
func (api *ShadowAPI) SetImportStats(on bool) bool {
	blockstm.ShadowStats.Store(on)
	log.Warn("Shadow import stats switch", "on", on)

	return on
}

// SetToChain overrides the parallel executor's dependency prediction:
// 0 = stock, 1 = no same-To chaining, 2 = no prediction chains at all.
func (api *ShadowAPI) SetToChain(mode int) int {
	if mode < 0 || mode > 2 {
		mode = 0
	}
	blockstm.ShadowToChain.Store(int32(mode))
	log.Warn("Shadow to-chain switch", "mode", mode)

	return mode
}

// SetImportSerial switches import to the serial processor only (true) or back
// to the stock serial/parallel race (false).
func (api *ShadowAPI) SetImportSerial(on bool) bool {
	core.ShadowImportSerialOnly.Store(on)
	log.Warn("Shadow import serial-only switch", "on", on)

	return on
}

// SetOverlayFlat switches how the lab overlay reaches prefetch-only states:
// true = shared read-only FlatDiff (cheap per-tx copies, like a real node),
// false = dirty objects (every prefetch copy deep-copies the overlay).
func (api *ShadowAPI) SetOverlayFlat(on bool) bool {
	state.ShadowOverlayFlat.Store(on)
	log.Warn("Shadow overlay flat switch", "on", on)

	return on
}

// SetPlanAdaptive switches the adaptive prefetch plan budget (declared/used
// ratio of the current build, × 1.25). It wins over SetPlanGasMul.
func (api *ShadowAPI) SetPlanAdaptive(on bool) bool {
	miner.SetPlanAdaptive(on)
	log.Warn("Shadow adaptive plan budget switch", "on", on)

	return on
}

// CalldataWarm returns the calldata warm-up counters.
func (api *ShadowAPI) CalldataWarm() core.CalldataWarmStats { return core.CalldataWarm.Stats() }

// ShadowSigner maps an EIP-712 digest to the signer ecrecover must return.
type ShadowSigner struct {
	Digest  common.Hash    `json:"digest"`
	Address common.Address `json:"address"`
}

// RegisterSigners adds ecrecover remap entries. On the producer they are
// also forwarded to the importer over shadow/1, ahead of any later block, so
// the load generator registers on the producer only.
func (api *ShadowAPI) RegisterSigners(entries []ShadowSigner) int {
	fwd := make([]shadow.Signer, 0, len(entries))
	for _, e := range entries {
		api.n.table.Register(e.Digest, e.Address)
		fwd = append(fwd, shadow.Signer{Digest: e.Digest, Address: e.Address})
	}

	if api.n.source != nil && len(fwd) > 0 {
		if sent := api.n.hub.BroadcastSigners(fwd); sent == 0 {
			log.Warn("Shadow signers not forwarded: no importer connected", "entries", len(fwd))
		}
	}

	return len(entries)
}

// Stats returns the last records (all kept records when last <= 0).
func (api *ShadowAPI) Stats(last int) []ShadowRecord {
	api.n.mu.Lock()
	defer api.n.mu.Unlock()

	recs := api.n.records
	if last > 0 && last < len(recs) {
		recs = recs[len(recs)-last:]
	}

	return append([]ShadowRecord(nil), recs...)
}

// Info reports the role, the overlay hash (must match on both nodes) and peers.
func (api *ShadowAPI) Info() map[string]interface{} {
	return map[string]interface{}{
		"role":        api.n.role,
		"overlayHash": api.n.overlay.Hash(),
		"peers":       api.n.hub.Peers(),
	}
}

// SetHotDry enables the lab-only import "hot-dry" upper bound: every `every`
// imported block (0 = off) is re-executed three times from its pre-state and
// discarded (stock / no chains / no chains + listed hot keys never validated).
// keys: "0xADDR 0xSLOT" storage keys.
func (api *ShadowAPI) SetHotDry(every int, keys []string) error {
	if err := core.SetShadowHotDry(every, keys); err != nil {
		return err
	}
	log.Warn("Shadow hot-dry switch", "every", every, "keys", len(keys))

	return nil
}

// HotDry returns the last n hot-dry results (n <= 0: all buffered).
func (api *ShadowAPI) HotDry(n int) []core.ShadowHotDryResult {
	return core.ShadowHotDryResults(n)
}

// SetPlanAll switches the lab "send every tx once" plan: no gas budget, every
// pending tx not yet prefetched or sent in this build is listed (capPerPass
// per pass, <= 0 = default 4096). Channels grow to 16384 from the next build.
func (api *ShadowAPI) SetPlanAll(on bool, capPerPass int) map[string]any {
	on, c := miner.SetPlanAll(on, capPerPass)
	log.Warn("Shadow planAll switch", "on", on, "cap", c)

	return map[string]any{"on": on, "cap": c}
}

// SetWarmGate switches the lab warm gate ("warm first, contain always") on the
// producer. Durations in ms; 0 keeps the lab default (cold 100, warm 300,
// Wc 300, Ww 300). Needs [miner] heavywarm = true.
func (api *ShadowAPI) SetWarmGate(on bool, coldMs, warmMs, wcMs, wwMs int) (map[string]any, error) {
	if api.n.miner == nil {
		return nil, errors.New("shadow: warm gate needs the producer role")
	}
	ms := func(v int) time.Duration { return time.Duration(v) * time.Millisecond }
	c, ok := api.n.miner.SetWarmGate(on, ms(coldMs), ms(warmMs), ms(wcMs), ms(wwMs))
	if !ok {
		return nil, errors.New("shadow: warm gate needs [miner] heavywarm = true")
	}

	return map[string]any{"on": c.On, "coldBudgetMs": c.ColdBudget.Milliseconds(), "warmBudgetMs": c.WarmBudget.Milliseconds(),
		"coldAllowMs": c.ColdAllow.Milliseconds(), "warmAllowMs": c.WarmAllow.Milliseconds()}, nil
}

// SetDeferNoLimit switches the #2581 rule without defermax (skip a heavy tx
// while its warm is queued or running, no time limit). Lab only.
func (api *ShadowAPI) SetDeferNoLimit(on bool) (bool, error) {
	if api.n.miner == nil {
		return false, errors.New("shadow: needs the producer role")
	}
	v, ok := api.n.miner.SetDeferNoLimit(on)
	if !ok {
		return false, errors.New("shadow: needs [miner] heavywarm = true")
	}
	log.Warn("Shadow deferNoLimit switch", "on", v)

	return v, nil
}

// WarmGate returns the warm gate counters and setting.
func (api *ShadowAPI) WarmGate() map[string]any {
	if api.n.miner == nil {
		return nil
	}
	st, c := api.n.miner.WarmGateStats()

	return map[string]any{"on": c.On, "stats": st}
}
