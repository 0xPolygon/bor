package tracers

import (
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestTraceCallVMTraceUsesConfiguredCaps(t *testing.T) {
	t.Parallel()

	latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	for _, tc := range []struct {
		name               string
		callCap, totalCap  uint64
		wantLimitExhausted bool
	}{
		{"defaults", 0, 0, false},
		{"lower call cap", 8 << 20, 0, true},
		{"lower total cap", 0, 8 << 20, true},
		{"raised caps", 64 << 20, 128 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			api, from, contract := newLoopCallerAPI(t)
			backend := api.backend.(*testBackend)
			backend.vmTraceCallCap, backend.vmTraceTotalCap = tc.callCap, tc.totalCap

			// About 10 MiB of call regions.
			item := loopCallItem(from, contract, 40)
			_, err := api.Call(t.Context(), item.args, item.traceTypes, latest)
			if got := err != nil && strings.Contains(err.Error(), errVMTraceMemLimit.Error()); got != tc.wantLimitExhausted {
				t.Fatalf("error = %v, want limit error %v", err, tc.wantLimitExhausted)
			}
		})
	}
}

// traceChainProbeName is a tracer that records the highest block whose
// transactions traceChain has started tracing.
const traceChainProbeName = "traceChainProbe"

var (
	traceChainProbeOnce sync.Once
	traceChainProbeMax  atomic.Uint64
)

func registerTraceChainProbe() {
	traceChainProbeOnce.Do(func() {
		DefaultDirectory.Register(traceChainProbeName, func(ctx *Context, _ json.RawMessage, _ *params.ChainConfig) (*Tracer, error) {
			for n := ctx.BlockNumber.Uint64(); ; {
				cur := traceChainProbeMax.Load()
				if n <= cur || traceChainProbeMax.CompareAndSwap(cur, n) {
					break
				}
			}
			return &Tracer{
				Hooks:     &tracing.Hooks{},
				GetResult: func() (json.RawMessage, error) { return json.RawMessage(`null`), nil },
				Stop:      func(error) {},
			}, nil
		}, false)
	})
}

// startProbedVMTraceChain traces blocks 1-6 (block 3 empty) with vmTrace and
// the probe, and returns a receive func that fails the test on a stall.
func startProbedVMTraceChain(t *testing.T, closed <-chan error) func() (*blockTraceResult, bool) {
	t.Helper()
	registerTraceChainProbe()
	traceChainProbeMax.Store(0)

	accounts := newAccounts(2)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc:  types.GenesisAlloc{accounts[0].addr: {Balance: big.NewInt(params.Ether)}},
	}
	const blocks = 6
	var nonce uint64
	backend := newTestBackend(t, blocks, genesis, func(i int, b *core.BlockGen) {
		if i == 2 {
			return // an empty block is never delivered and must not stall the chain
		}
		tx, _ := types.SignTx(types.NewTransaction(nonce, accounts[1].addr, big.NewInt(1), params.TxGas, b.BaseFee(), nil), types.HomesteadSigner{}, accounts[0].key)
		b.AddTx(tx)
		nonce++
	})
	t.Cleanup(backend.teardown)
	api := NewAPI(backend)

	mux := "muxTracer"
	config := &TraceConfig{
		Tracer:       &mux,
		TracerConfig: json.RawMessage(`{"` + vmTraceName + `":{},"` + traceChainProbeName + `":{}}`),
	}
	from, _ := api.blockByNumber(t.Context(), 0)
	to, _ := api.blockByNumber(t.Context(), blocks)
	resCh := api.traceChain(from, to, config, closed)

	return func() (*blockTraceResult, bool) {
		select {
		case res, ok := <-resCh:
			return res, ok
		case <-time.After(10 * time.Second):
			t.Fatal("traceChain stalled")
			return nil, false
		}
	}
}

func TestTraceChainVMTraceHoldsOneBlockForSlowConsumer(t *testing.T) {
	receive := startProbedVMTraceChain(t, nil)

	first, ok := receive()
	if !ok || first.Block != 1 {
		t.Fatalf("first result = %+v", first)
	}
	// While the consumer still holds block 1, nothing else may be traced.
	time.Sleep(200 * time.Millisecond)
	if got := traceChainProbeMax.Load(); got != 1 {
		t.Fatalf("traced up to block %d while the consumer held block 1", got)
	}
	first.delivered()

	got := []uint64{1}
	for {
		res, ok := receive()
		if !ok {
			break
		}
		if top := traceChainProbeMax.Load(); top != uint64(res.Block) {
			t.Fatalf("traced up to block %d while the consumer held block %d", top, res.Block)
		}
		got = append(got, uint64(res.Block))
		res.delivered()
	}
	if want := []uint64{1, 2, 4, 5, 6}; !slices.Equal(got, want) {
		t.Fatalf("delivered blocks = %v, want %v", got, want)
	}
}

func TestTraceChainVMTraceStopsWaitingWhenClosed(t *testing.T) {
	closed := make(chan error)
	receive := startProbedVMTraceChain(t, closed)

	if first, ok := receive(); !ok || first.Block != 1 {
		t.Fatalf("first result = %+v", first)
	}
	time.Sleep(100 * time.Millisecond)
	close(closed)
	for {
		if _, ok := receive(); !ok {
			break
		}
	}
	if got := traceChainProbeMax.Load(); got != 1 {
		t.Fatalf("traced up to block %d after the subscription closed", got)
	}
}

func TestNotifyChainResultsMarksDeliveryAfterNotify(t *testing.T) {
	t.Parallel()

	var events []string
	resCh := make(chan *blockTraceResult, 2)
	for i := range 2 {
		n := hexutil.Uint64(i)
		resCh <- &blockTraceResult{Block: n, done: func() { events = append(events, "done "+n.String()) }}
	}
	close(resCh)
	notifyChainResults(resCh, func(r *blockTraceResult) { events = append(events, "notify "+r.Block.String()) })

	want := "notify 0x0,done 0x0,notify 0x1,done 0x1"
	if got := strings.Join(events, ","); got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
}

func TestTraceChainGate(t *testing.T) {
	t.Parallel()

	vm, call := vmTraceName, "callTracer"
	if newTraceChainGate(nil) != nil || newTraceChainGate(&TraceConfig{Tracer: &call}) != nil {
		t.Fatal("gate for a non-vmTrace tracer")
	}
	var none traceChainGate
	if !none.acquire(nil) {
		t.Fatal("nil gate must not block")
	}
	none.release()

	g := newTraceChainGate(&TraceConfig{Tracer: &vm})
	if g == nil || !g.acquire(nil) {
		t.Fatal("first acquire failed")
	}
	closed := make(chan error, 1)
	closed <- errors.New("closed")
	if g.acquire(closed) {
		t.Fatal("acquired a held gate")
	}
	g.release()
	g.release() // releasing an open gate is a no-op
	if !g.acquire(nil) {
		t.Fatal("acquire after release failed")
	}
}
