package sequencer

import (
	"context"
	"math/big"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	"github.com/0xPolygon/sequence-store-proto/commitment"
	pb "github.com/0xPolygon/sequence-store-proto/sequencestore/v1"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// classifierPublisher reads the harness store but runs no transport loop,
// so the state a classification sets stays put for assertions.
func classifierPublisher(t *testing.T, h *harness, chain chainReader) *Publisher {
	t.Helper()

	conn, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	p := barePublisher()
	p.chain = chain
	p.read.setClient(pb.NewConsumerServiceClient(conn))

	return p
}

func modeKind(p *Publisher) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.mode.kind
}

func holdKind(p *Publisher) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.hold.kind
}

// Each build-start store shape classifies to its designed action: hold when
// blind or behind, mute over sealed ground, recover a dead sealer's height.
func TestBuildStartStoreShapes(t *testing.T) {
	t.Run("unreadable store holds the build", func(t *testing.T) {
		h := startHarness(t)
		p := newTestPublisher(t, h, nil)
		sealed := publishBlock(t, p, 1, common.Hash{0xef}, 1)
		waitHead(t, h, p, 5*time.Second)

		h.stop()

		if w := p.AdoptWindow(2, sealed.Hash()); w != nil {
			t.Fatal("a blind build start must not adopt")
		}

		if holdKind(p) != holdBuild {
			t.Fatal("a blind build start must hold and buffer")
		}
	})

	t.Run("own flush still draining holds the build", func(t *testing.T) {
		h := startHarness(t)

		fresh := classifierPublisher(t, h, nil)
		sealed := publishBlock(t, fresh, 1, common.Hash{0xef}, 1)

		if w := fresh.AdoptWindow(2, sealed.Hash()); w != nil {
			t.Fatal("a build behind our own flush must not adopt")
		}

		if holdKind(fresh) != holdBuild {
			t.Fatal("a build behind our own undelivered seal must hold until it lands")
		}
	})

	t.Run("empty store is a clean boundary", func(t *testing.T) {
		h := startHarness(t)

		fresh := classifierPublisher(t, h, nil)
		if w := fresh.AdoptWindow(1, common.Hash{0x01}); w != nil {
			t.Fatal("an empty store must not adopt")
		}

		if holdKind(fresh) != holdNone {
			t.Fatal("a clean boundary must not hold: the open publishes")
		}
	})

	t.Run("live window above a young height is behind", func(t *testing.T) {
		h := startHarness(t)
		appendForeignOpen(t, h, 10, common.Hash{0x0a})

		fresh := classifierPublisher(t, h, nil)
		if w := fresh.AdoptWindow(5, common.Hash{0x05}); w != nil {
			t.Fatal("a store without our history must not adopt")
		}

		if holdKind(fresh) != holdBuild {
			t.Fatal("a behind store must hold and buffer")
		}
	})

	t.Run("seal edge below the parent is behind", func(t *testing.T) {
		h := startHarness(t)
		p := newTestPublisher(t, h, nil)
		first := publishBlock(t, p, 1, common.Hash{0xef}, 1)
		publishBlock(t, p, 2, first.Hash(), 1)
		waitHead(t, h, p, 5*time.Second)

		fresh := classifierPublisher(t, h, &fakeChain{})
		if w := fresh.AdoptWindow(5, common.Hash{0x05}); w != nil {
			t.Fatal("an owed gap must not adopt")
		}

		if holdKind(fresh) != holdBuild {
			t.Fatal("an owed gap must hold and buffer")
		}

		fresh.mu.Lock()
		from, to := fresh.pendingFrom, fresh.pendingTo
		fresh.mu.Unlock()

		if from != 2 || to != 4 {
			t.Fatalf("the gap [seal edge, parent] must be primed as debt: %d..%d", from, to)
		}

		// A later prime merges its gap into the standing debt rather than
		// clobbering it.
		fresh.mu.Lock()
		fresh.primeBackfillLocked(tailInfo{haveSeal: true, lastSealHeight: 3}, 7)
		from, to = fresh.pendingFrom, fresh.pendingTo
		fresh.mu.Unlock()

		if from != 2 || to != 6 {
			t.Fatalf("debt must merge across build starts: %d..%d", from, to)
		}
	})

	t.Run("probes find the seal edge", func(t *testing.T) {
		h := startHarness(t)
		p := newTestPublisher(t, h, nil)
		parent := common.Hash{0xef}

		for n := uint64(1); n <= 3; n++ {
			parent = publishBlock(t, p, n, parent, 1).Hash()
		}

		waitHead(t, h, p, 5*time.Second)

		r := classifierPublisher(t, h, nil).read
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		if hgt, found, err := r.probeDown(ctx, 9); err != nil || !found || hgt != 3 {
			t.Fatalf("probeDown(9) = %d %v %v, want the edge 3", hgt, found, err)
		}

		if hgt, found, err := r.probeDown(ctx, 3); err != nil || !found || hgt != 3 {
			t.Fatalf("probeDown(3) = %d %v %v, want the direct hit", hgt, found, err)
		}

		if edge, err := r.probeUp(ctx, 1); err != nil || edge != 3 {
			t.Fatalf("probeUp(1) = %d %v, want the edge 3", edge, err)
		}

		if edge, err := r.probeUp(ctx, 3); err != nil || edge != 3 {
			t.Fatalf("probeUp(3) = %d %v, want itself", edge, err)
		}
	})

	t.Run("sealed height the chain has is muted over", func(t *testing.T) {
		h := startHarness(t)
		p := newTestPublisher(t, h, nil)
		sealed := publishBlock(t, p, 1, common.Hash{0xef}, 1)
		waitHead(t, h, p, 5*time.Second)

		fc := &fakeChain{canonical: map[uint64]common.Hash{1: sealed.Hash()}}

		fresh := newTestPublisher(t, h, fc)
		if w := fresh.AdoptWindow(1, common.Hash{0xef}); w != nil {
			t.Fatal("a store-sealed height must mute, not adopt")
		}

		if modeKind(fresh) != modeOverSealed {
			t.Fatal("sealing over a closed height must run gate-tolerated")
		}
	})

	t.Run("freshly sealed height waits out the grace", func(t *testing.T) {
		h := startHarness(t)
		parent := common.Hash{0xef}

		header := testHeader(1, parent)
		header.Time = uint64(time.Now().Unix())
		appendForeignOpenAt(t, h, 1, parent, header.Time)
		appendForeignSeal(t, h, header)

		fc := &fakeChain{canonical: map[uint64]common.Hash{}}

		fresh := newTestPublisher(t, h, fc)
		if w := fresh.AdoptWindow(1, parent); w != nil {
			t.Fatal("a seal inside its grace must not be rebuilt yet")
		}

		if modeKind(fresh) != modeSealedWait {
			t.Fatal("a seal inside its grace must refuse divergent broadcasts")
		}
	})

	t.Run("dead sealer's height is recovered exactly", func(t *testing.T) {
		h := startHarness(t)
		p := newTestPublisher(t, h, nil)
		// testHeader timestamps are ancient, so the grace has long elapsed.
		sealed := publishBlock(t, p, 1, common.Hash{0xef}, 2)
		waitHead(t, h, p, 5*time.Second)

		fc := &fakeChain{canonical: map[uint64]common.Hash{}}

		fresh := newTestPublisher(t, h, fc)

		w := fresh.AdoptWindow(1, common.Hash{0xef})
		if w == nil {
			t.Fatal("an elapsed sealed height must offer its rebuild")
		}

		if w.Number != 1 || w.ParentHash != (common.Hash{0xef}) || len(w.Txs) != 2 {
			t.Fatalf("recovered window must mirror the sealed generation: %+v", w)
		}

		if w.Timestamp != sealed.Time {
			t.Fatalf("recovered timestamp %d, want the sealed block's %d", w.Timestamp, sealed.Time)
		}

		if modeKind(fresh) != modeRecover {
			t.Fatal("a recovery build must publish nothing")
		}
	})
}

func TestBehindReadTrailingOurSeal(t *testing.T) {
	const (
		open = iota
		record
		seal
		none = -1
	)

	cases := []struct {
		name        string
		ackTo       int
		readAt      int
		otherParent bool
		owed        bool
		wantHold    bool
	}{
		{name: "replica behind our acked seal", ackTo: seal, readAt: record},
		{name: "read at our acked seal", ackTo: seal, readAt: seal},
		{name: "parent seal unacked", ackTo: none, readAt: record, wantHold: true},
		{name: "acked through the record only", ackTo: record, readAt: open, wantHold: true},
		{name: "foreign window at parent", ackTo: seal, readAt: none, wantHold: true},
		{name: "acked seal is not our parent", ackTo: seal, readAt: record, otherParent: true, wantHold: true},
		{name: "backfill already owed", ackTo: seal, readAt: record, owed: true, wantHold: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := barePublisher()
			sealed := publishBlock(t, p, 1, common.Hash{0xef}, 1)

			items, _ := p.journal.after(0)
			if tc.ackTo != none {
				p.ackedSeq, p.anchor = items[tc.ackTo].seq, items[tc.ackTo].post
			}

			if tc.owed {
				p.pendingFrom, p.pendingTo = 1, 1
			}

			info := tailInfo{
				s:             commitment.Head{0xaa},
				tipOpen:       true,
				tipOpenHeight: 1,
				tipOpenParent: common.Hash{0xef},
				window:        []*pb.Entry{items[open].entry, items[record].entry},
			}
			if tc.readAt != none {
				info.s = items[tc.readAt].post
			}

			parent := sealed.Hash()
			if tc.otherParent {
				parent = common.Hash{0x99}
			}

			p.mu.Lock()
			_, handled := p.stateWindowLocked(info, buildBehind, 2, parent)
			p.mu.Unlock()

			if !handled {
				t.Fatal("buildBehind not handled")
			}

			p.OpenBlock(2, sealed.Time+1, parent, sealed.GasLimit, sealed.BaseFee)

			sendable, _, _ := p.sendableAfter(p.ackedSeq, maxInflightEntries)

			streamed := false
			for _, it := range sendable {
				if it.kind == entryOpen && it.height == 2 {
					streamed = true
				}
			}

			if streamed == tc.wantHold {
				t.Fatalf("open streamed = %v, want %v", streamed, !tc.wantHold)
			}
		})
	}
}

// A takeover after its predecessor died between a parent's records and its
// seal owes the store that parent: the canonical block supersedes the
// dangling window before the new height publishes.
func TestBuildStartBackfillsDanglingParentWindow(t *testing.T) {
	h := startHarness(t)

	first := newTestPublisher(t, h, nil)
	sealed := publishBlock(t, first, 1, common.Hash{0xef}, 1)
	waitHead(t, h, first, 5*time.Second)

	parentTx := testTx(t, 0)
	first.OpenBlock(2, 1700000002, sealed.Hash(), 30_000_000, fee25())
	first.PublishTx(parentTx)
	waitHead(t, h, first, 5*time.Second)
	first.Close()

	parent := testHeader(2, sealed.Hash())
	chain := &fakeChain{
		canonical: map[uint64]common.Hash{1: sealed.Hash(), 2: parent.Hash()},
		current:   parent,
		blocks: map[uint64]*types.Block{
			1: blockFor(sealed, []*types.Transaction{testTx(t, 0)}),
			2: blockFor(parent, []*types.Transaction{parentTx}),
		},
	}

	second := newTestPublisher(t, h, chain)
	waitFor(t, 5*time.Second, second.isAnchored)

	if w := second.AdoptWindow(3, parent.Hash()); w != nil {
		t.Fatal("a dangling parent window must not adopt")
	}

	second.mu.Lock()
	from, to, kind := second.pendingFrom, second.pendingTo, second.hold.kind
	second.mu.Unlock()

	if from != 2 || to != 2 || kind != holdBuild {
		t.Fatalf("the dangling parent must be owed and the build held: debt %d..%d hold %d", from, to, kind)
	}

	child := testHeader(3, parent.Hash())
	childTx := testTx(t, 1)
	second.OpenBlock(3, child.Time, child.ParentHash, child.GasLimit, child.BaseFee)
	second.PublishTx(childTx)

	if !second.AwaitSequenced(5*time.Second, 3, []*types.Transaction{childTx}) {
		t.Fatal("the child was not sequenced behind the parent backfill")
	}

	second.SealBlock(blockFor(child, []*types.Transaction{childTx}))

	sealedAt := func(n uint64) bool {
		g, err := h.store.GetBlock(context.Background(), &pb.GetBlockRequest{BlockNumber: n})
		if err != nil || len(g.GetEntries()) == 0 {
			return false
		}

		return g.GetEntries()[len(g.GetEntries())-1].GetBlockSeal() != nil
	}

	waitFor(t, 10*time.Second, func() bool { return sealedAt(3) })

	if !sealedAt(2) {
		t.Fatal("the parent generation must be sealed before its child")
	}
}

// A height reopened after its seal, followed by opens above it: the cold
// build-start read is served from the live window and never sees the reopen,
// so the unsealed run under that window is owed as well.
func TestBuildStartOwesAReopenOutOfView(t *testing.T) {
	h := startHarness(t)

	first := newTestPublisher(t, h, nil)
	chain := &fakeChain{canonical: map[uint64]common.Hash{}, blocks: map[uint64]*types.Block{}}

	parent := common.Hash{0xef}

	var headers []*types.Header

	for n := uint64(1); n <= 4; n++ {
		header := publishBlock(t, first, n, parent, 1)
		waitHead(t, h, first, 5*time.Second)
		chain.canonical[n] = header.Hash()
		chain.blocks[n] = blockFor(header, []*types.Transaction{testTx(t, 0)})
		headers = append(headers, header)
		parent = header.Hash()
	}

	first.Close()

	appendForeignOpen(t, h, 4, headers[2].Hash())
	appendForeignOpen(t, h, 5, headers[3].Hash())

	five := testHeader(5, headers[3].Hash())
	chain.canonical[5] = five.Hash()
	chain.blocks[5] = blockFor(five, nil)

	appendForeignOpen(t, h, 6, five.Hash())

	top := testHeader(6, five.Hash())
	chain.canonical[6] = top.Hash()
	chain.blocks[6] = blockFor(top, nil)
	chain.current = top

	second := newTestPublisher(t, h, chain)
	waitFor(t, 5*time.Second, second.isAnchored)

	if w := second.AdoptWindow(7, top.Hash()); w != nil {
		t.Fatal("a dangling parent window must not adopt")
	}

	second.mu.Lock()
	from, to := second.pendingFrom, second.pendingTo
	drained := drainedHeights(second.journal)
	second.mu.Unlock()

	if to != 6 || (from > 4 && !slices.Contains(drained, uint64(4))) {
		t.Fatalf("the reopened height must be owed: debt %d..%d, drained %v", from, to, drained)
	}

	if from != 0 && from < 4 {
		t.Fatalf("the sealed height under the run must not be owed: debt %d..%d", from, to)
	}
}

// The probe lands below the parent on a window over a reopened seal: the
// generation it finds proves nothing about the heights under it, so the
// unsealed run reaching down from it is owed.
func TestBuildStartOwesTheRunUnderAProbedWindow(t *testing.T) {
	h := startHarness(t)

	first := newTestPublisher(t, h, nil)
	chain := &fakeChain{canonical: map[uint64]common.Hash{}, blocks: map[uint64]*types.Block{}}

	parent := common.Hash{0xef}

	var headers []*types.Header

	for n := uint64(1); n <= 3; n++ {
		header := publishBlock(t, first, n, parent, 1)
		waitHead(t, h, first, 5*time.Second)
		headers = append(headers, header)
		parent = header.Hash()
	}

	first.Close()

	appendForeignOpen(t, h, 3, headers[1].Hash())
	appendForeignOpen(t, h, 4, headers[2].Hash())

	for n := uint64(1); n <= 6; n++ {
		var header *types.Header
		if n <= 3 {
			header = headers[n-1]
		} else {
			header = testHeader(n, parent)
		}

		chain.canonical[n] = header.Hash()
		chain.blocks[n] = blockFor(header, nil)
		chain.current = header
		parent = header.Hash()
	}

	second := newTestPublisher(t, h, chain)
	waitFor(t, 5*time.Second, second.isAnchored)

	if w := second.AdoptWindow(7, parent); w != nil {
		t.Fatal("a store behind the parent must not adopt")
	}

	second.mu.Lock()
	from, to := second.pendingFrom, second.pendingTo
	drained := drainedHeights(second.journal)
	second.mu.Unlock()

	if to != 6 || (from > 3 && !slices.Contains(drained, uint64(3))) {
		t.Fatalf("the reopened height under the probed window must be owed: debt %d..%d, drained %v", from, to, drained)
	}

	if from != 0 && from < 3 {
		t.Fatalf("the sealed height under the run must not be owed: debt %d..%d", from, to)
	}
}

// A reopen resealed at a lower height, then another reopen, then newer
// windows sealed above it: only the store's newest generation per height
// says which heights are still open, so 5 is owed and the resealed 4 is not.
func TestBuildStartOwesAReopenUnderLaterSeals(t *testing.T) {
	h := startHarness(t)

	first := newTestPublisher(t, h, nil)
	chain := &fakeChain{canonical: map[uint64]common.Hash{}, blocks: map[uint64]*types.Block{}}

	parent := common.Hash{0xef}

	var headers []*types.Header

	for n := uint64(1); n <= 6; n++ {
		header := publishBlock(t, first, n, parent, 1)
		waitHead(t, h, first, 5*time.Second)
		headers = append(headers, header)
		parent = header.Hash()
	}

	first.Close()

	appendForeignOpen(t, h, 4, headers[2].Hash())
	appendForeignSeal(t, h, headers[3])
	appendForeignOpen(t, h, 5, headers[3].Hash())
	appendForeignOpen(t, h, 7, headers[5].Hash())

	seven := testHeader(7, headers[5].Hash())
	appendForeignSeal(t, h, seven)
	appendForeignOpen(t, h, 8, seven.Hash())

	headers = append(headers, seven)
	parent = seven.Hash()

	for n := uint64(8); n <= 9; n++ {
		headers = append(headers, testHeader(n, parent))
		parent = headers[n-1].Hash()
	}

	for i, header := range headers {
		chain.canonical[uint64(i+1)] = header.Hash()
		chain.blocks[uint64(i+1)] = blockFor(header, nil)
		chain.current = header
	}

	second := newTestPublisher(t, h, chain)
	waitFor(t, 5*time.Second, second.isAnchored)

	if w := second.AdoptWindow(10, parent); w != nil {
		t.Fatal("a store behind the parent must not adopt")
	}

	second.mu.Lock()
	from, to := second.pendingFrom, second.pendingTo
	drained := drainedHeights(second.journal)
	second.mu.Unlock()

	if to != 9 || (from > 5 && !slices.Contains(drained, uint64(5))) {
		t.Fatalf("the reopen under later seals must be owed: debt %d..%d, drained %v", from, to, drained)
	}

	if from != 0 && from < 5 {
		t.Fatalf("the resealed height must not be owed: debt %d..%d", from, to)
	}
}

// The scan owes from the lowest height whose newest generation is unsealed,
// nothing when the store is sealed through the parent, and everything from
// the floor when the store can't be read.
func TestLowestUnsealed(t *testing.T) {
	h := startHarness(t)

	first := newTestPublisher(t, h, nil)
	one := publishBlock(t, first, 1, common.Hash{0xef}, 1)
	waitHead(t, h, first, 5*time.Second)
	two := publishBlock(t, first, 2, one.Hash(), 1)
	waitHead(t, h, first, 5*time.Second)
	first.Close()

	appendForeignOpen(t, h, 3, two.Hash())

	p := newTestPublisher(t, h, nil)
	waitFor(t, 5*time.Second, p.isAnchored)

	ctx := context.Background()

	if got := p.lowestUnsealed(ctx, 3); got != 0 {
		t.Fatalf("a store sealed through the parent owes from %d, want nothing", got)
	}

	if got := p.lowestUnsealed(ctx, 5); got != 3 {
		t.Fatalf("an unsealed window at 3 owes from %d, want 3", got)
	}

	h.srv.Stop()

	if got := p.lowestUnsealed(ctx, 5); got != 1 {
		t.Fatalf("an unreadable store owes from %d, want the floor", got)
	}
}

// The behind scan runs only for a behind read that asked for it and doesn't
// merely trail our own acked parent seal; a probed height stays owed.
func TestScanBehind(t *testing.T) {
	ctx := context.Background()

	bare := barePublisher()
	sealed := publishBlock(t, bare, 1, common.Hash{0xef}, 1)
	items, _ := bare.journal.after(0)
	bare.ackedSeq, bare.anchor = items[2].seq, items[2].post

	trailing := tailInfo{s: items[1].post, tipOpen: true, tipOpenHeight: 1, scanBelow: true}
	if got := bare.scanBehind(ctx, trailing, buildBehind, 2, sealed.Hash()); got.unsealedFrom != 0 || got.tipOpenHeight != 1 {
		t.Fatalf("a read trailing our acked seal must pass through unscanned: %+v", got)
	}

	h := startHarness(t)
	first := newTestPublisher(t, h, nil)
	one := publishBlock(t, first, 1, common.Hash{0xef}, 1)
	waitHead(t, h, first, 5*time.Second)
	first.Close()
	appendForeignOpen(t, h, 2, one.Hash())

	p := newTestPublisher(t, h, nil)
	waitFor(t, 5*time.Second, p.isAnchored)

	for name, tc := range map[string]struct {
		info  tailInfo
		state buildStartState
		want  uint64
	}{
		"dangling window":   {tailInfo{tipOpen: true, tipOpenHeight: 2, scanBelow: true}, buildBehind, 2},
		"probed below":      {tailInfo{haveSeal: true, lastSealHeight: 1, scanBelow: true}, buildBehind, 1},
		"decoded seal kept": {tailInfo{haveSeal: true, sealDecoded: true, lastSealHeight: 1, scanBelow: true}, buildBehind, 2},
		"not asked":         {tailInfo{tipOpen: true, tipOpenHeight: 2}, buildBehind, 0},
		"not behind":        {tailInfo{tipOpen: true, tipOpenHeight: 2, scanBelow: true}, buildAtBoundary, 0},
	} {
		t.Run(name, func(t *testing.T) {
			if got := p.scanBehind(ctx, tc.info, tc.state, 3, common.Hash{0x03}); got.unsealedFrom != tc.want {
				t.Fatalf("unsealedFrom = %d, want %d", got.unsealedFrom, tc.want)
			}
		})
	}

	p.mu.Lock()
	p.pendingFrom, p.pendingTo = 2, 2
	p.mu.Unlock()

	dangling := tailInfo{tipOpen: true, tipOpenHeight: 2, scanBelow: true}
	if got := p.scanBehind(ctx, dangling, buildBehind, 3, common.Hash{0x03}); got.unsealedFrom != 0 {
		t.Fatalf("the scan read into the standing debt: %d", got.unsealedFrom)
	}
}

// A build held behind our own draining flush keeps the debt its behind scan
// found; the flush's ack must not release it over the hole.
func TestHoldForFlushKeepsScannedDebt(t *testing.T) {
	for name, tc := range map[string]struct {
		state    buildStartState
		acked    bool
		held     bool
		from, to uint64
	}{
		"behind, flushing":   {buildBehind, false, true, 2, 3},
		"boundary, flushing": {buildAtBoundary, false, true, 0, 0},
		"no flush":           {buildBehind, true, false, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			p := barePublisher()
			p.chain = &fakeChain{}
			publishBlock(t, p, 1, common.Hash{0xef}, 1)

			if tc.acked {
				p.ackedSeq = p.journal.nextSeq - 1
			}

			p.mu.Lock()
			held := p.holdForFlushLocked(tailInfo{unsealedFrom: 2}, tc.state, 4)
			from, to, kind := p.pendingFrom, p.pendingTo, p.hold.kind
			p.mu.Unlock()

			if held != tc.held || from != tc.from || to != tc.to {
				t.Fatalf("held %v debt %d..%d, want %v %d..%d", held, from, to, tc.held, tc.from, tc.to)
			}

			if held && kind != holdBuild {
				t.Fatalf("a held build must gate its entries, hold %d", kind)
			}
		})
	}
}

// A generation past gRPC's default receive cap reads back whole, so a behind
// scan doesn't owe it forever.
func TestReaderTakesALargeGeneration(t *testing.T) {
	h := startHarness(t)
	p := newTestPublisher(t, h, nil)

	header := testHeader(1, common.Hash{0xef})
	p.OpenBlock(1, header.Time, header.ParentHash, header.GasLimit, header.BaseFee)

	var body []*types.Transaction

	for i := uint64(0); i < 40; i++ {
		tx := largeTx(t, i, 128*1024)
		body = append(body, tx)
		p.PublishTx(tx)
	}

	p.SealBlock(blockFor(header, body))
	waitHead(t, h, p, 10*time.Second)

	entries, err := p.read.generation(context.Background(), 1)
	if err != nil {
		t.Fatalf("large generation unreadable: %v", err)
	}

	size := 0
	for _, e := range entries {
		size += proto.Size(e)
	}

	if size <= 4<<20 || entries[len(entries)-1].GetBlockSeal() == nil {
		t.Fatalf("want a whole sealed generation past 4MiB, got %d bytes in %d entries", size, len(entries))
	}
}

func largeTx(t *testing.T, nonce uint64, size int) *types.Transaction {
	t.Helper()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(testChainID)), &types.DynamicFeeTx{
		ChainID:   big.NewInt(testChainID),
		Nonce:     nonce,
		GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(30_000_000_000),
		Gas:       21000,
		To:        &common.Address{0x01},
		Data:      make([]byte, size),
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	return tx
}
