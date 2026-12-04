package blockstm

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

type shadowTask struct {
	V2Task // only To is used
	to     *common.Address
}

func (t shadowTask) To() *common.Address { return t.to }

type keyerState struct {
	V2TxState
	keys []string
}

func (k keyerState) ShadowConflictKeys() []string { return k.keys }

func TestShadowToChainModes(t *testing.T) {
	a, b := common.HexToAddress("0xa"), common.HexToAddress("0xb")
	tasks := []V2Task{shadowTask{to: &a}, shadowTask{to: &a}, shadowTask{to: &a}, shadowTask{to: &b}, shadowTask{to: &b}}
	conflict := map[common.Address]bool{b: true}

	chained := func() int {
		n := 0
		for _, p := range computeToPrev(tasks, conflict) {
			if p >= 0 {
				n++
			}
		}
		return n
	}
	defer ShadowToChain.Store(0)

	ShadowToChain.Store(0)
	if got := chained(); got != 3 { // a: 2 same-To links, b: 1 conflict link
		t.Fatalf("stock: chained = %d, want 3", got)
	}
	ShadowToChain.Store(1)
	if got := chained(); got != 1 { // only the conflict chain on b
		t.Fatalf("mode 1: chained = %d, want 1", got)
	}
	ShadowToChain.Store(2)
	if got := chained(); got != 0 {
		t.Fatalf("mode 2: chained = %d, want 0", got)
	}
}

func TestShadowExecConflicts(t *testing.T) {
	ShadowStats.Store(true)
	defer ShadowStats.Store(false)

	s := newShadowExec()
	if s == nil {
		t.Fatal("collector is nil with ShadowStats on")
	}
	s.noteConflicts(keyerState{keys: []string{"storage 0xa 0x1", "balance 0xb"}})
	s.noteConflicts(keyerState{keys: []string{"storage 0xa 0x1"}})
	s.noteConflicts(nil)

	x := &v2ExecCtx{n: 2, toPrev: []int{-1, 0}}
	out := s.result(x, &V2ExecutionResult{ExecCount: 3, VFailCount: 2})
	if out.Conflicts != 3 || out.ConflictKeys != 2 || out.Chained != 1 {
		t.Fatalf("got conflicts=%d keys=%d chained=%d", out.Conflicts, out.ConflictKeys, out.Chained)
	}
	if out.Top[0].Key != "storage 0xa 0x1" || out.Top[0].N != 2 {
		t.Fatalf("top = %+v", out.Top[0])
	}

	ShadowStats.Store(false)
	if newShadowExec() != nil {
		t.Fatal("collector must be nil with ShadowStats off")
	}
}
