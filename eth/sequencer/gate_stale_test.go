package sequencer

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xPolygon/sequence-store-proto/commitment"
	"github.com/0xPolygon/sequence-store-proto/devstore"
	pb "github.com/0xPolygon/sequence-store-proto/sequencestore/v1"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/miner"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// gatedSealItem returns the journal's seal entry for the block just sealed.
func gatedSealItem(t *testing.T, p *Publisher) journalItem {
	t.Helper()

	p.mu.Lock()
	defer p.mu.Unlock()

	item := p.journal.items[len(p.journal.items)-1]
	if item.kind != entrySeal || item.height != p.gate.height {
		t.Fatalf("trailing journal item (kind %d, height %d) is not the gated seal", item.kind, item.height)
	}

	return item
}

// gatedOpenItem returns the journal's open entry for the block just sealed.
func gatedOpenItem(t *testing.T, p *Publisher) journalItem {
	t.Helper()

	p.mu.Lock()
	defer p.mu.Unlock()

	for i := len(p.journal.items) - 1; i >= 0; i-- {
		if it := p.journal.items[i]; it.kind == entryOpen && it.height == p.gate.height {
			return it
		}
	}

	t.Fatal("the journal holds no open for the gated block")

	return journalItem{}
}

// landAck delivers one ack the way the stream's receive side does.
func landAck(p *Publisher, item journalItem, status pb.AckStatus) (streamResult, bool) {
	inflight := []sent{{item: item, at: time.Now()}}

	return p.handleAck(ackResult{status: status}, &inflight)
}

// readPause holds a read open until the test releases it, so an ack can land
// while the gate's read is in flight.
type readPause struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newReadPause() *readPause {
	return &readPause{entered: make(chan struct{}), release: make(chan struct{})}
}

func (r *readPause) hold() {
	r.once.Do(func() { close(r.entered) })
	<-r.release
}

// stubConsumer is the gate's view of the store, fixed by the test: the tail
// read answers with tail and the per-height fetch with generation, and
// either fails when its answer is nil. A pause holds the tail read open.
type stubConsumer struct {
	pb.ConsumerServiceClient

	pause      *readPause
	tail       *pb.RangeResponse
	generation []*pb.Entry
}

func (c *stubConsumer) Range(context.Context, *pb.RangeRequest, ...grpc.CallOption) (*pb.RangeResponse, error) {
	if c.pause != nil {
		c.pause.hold()
	}

	if c.tail == nil {
		return nil, status.Error(codes.Unavailable, "tail read unavailable")
	}

	return c.tail, nil
}

func (c *stubConsumer) GetBlock(context.Context, *pb.GetBlockRequest, ...grpc.CallOption) (*pb.GetBlockResponse, error) {
	if c.generation == nil {
		return nil, status.Error(codes.Unavailable, "block fetch unavailable")
	}

	return &pb.GetBlockResponse{Entries: c.generation}, nil
}

// pausedChain holds the gate's canonical lookup open.
type pausedChain struct {
	chainReader

	pause *readPause
}

func (c *pausedChain) GetCanonicalHash(number uint64) common.Hash {
	c.pause.hold()

	return c.chainReader.GetCanonicalHash(number)
}

// heldAckStore is a devstore whose publish stream holds the first rejection
// it issues until the test releases it, the way a loaded ingress delays an
// ack, and then ends that stream as the publisher ends its session. The
// entry pipelined behind the rejection is dropped, or with applyLate taken
// only once the publisher's next session starts sending: after its reconcile
// has read the store, in time to reject its resend.
type heldAckStore struct {
	*devstore.Store

	applyLate bool
	held      atomic.Bool
	rejected  chan struct{}
	release   chan struct{}
	pipelined chan *pb.Entry
}

func (s *heldAckStore) Publish(stream pb.PublisherService_PublishServer) error {
	for {
		req, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return err
		}

		select {
		case late := <-s.pipelined:
			s.Append(late)
		default:
		}

		status := s.Append(req.GetEntry())
		if status == pb.AckStatus_ACK_STATUS_STALE_COMMITMENT && s.held.CompareAndSwap(false, true) {
			return s.holdRejection(stream)
		}

		if err := stream.Send(&pb.PublishResponse{Status: status}); err != nil {
			return err
		}
	}
}

func (s *heldAckStore) holdRejection(stream pb.PublisherService_PublishServer) error {
	close(s.rejected)

	select {
	case <-s.release:
	case <-stream.Context().Done():
		return stream.Context().Err()
	}

	if s.applyLate {
		next, err := stream.Recv()
		if err != nil {
			return err
		}

		s.pipelined <- next.GetEntry()
	}

	return stream.Send(&pb.PublishResponse{Status: pb.AckStatus_ACK_STATUS_STALE_COMMITMENT})
}

func startHeldAckHarness(t *testing.T, applyLate bool) (*harness, *heldAckStore) {
	t.Helper()

	store := &heldAckStore{
		Store:     devstore.New(testChainID),
		applyLate: applyLate,
		rejected:  make(chan struct{}),
		release:   make(chan struct{}),
		pipelined: make(chan *pb.Entry, 1),
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	h := &harness{t: t, store: store.Store, addr: lis.Addr().String(), srv: grpc.NewServer()}
	pb.RegisterPublisherServiceServer(h.srv, store)
	pb.RegisterConsumerServiceServer(h.srv, store.Store)

	go func() { _ = h.srv.Serve(lis) }()

	t.Cleanup(h.srv.Stop)

	return h, store
}

// The loss side of TestLateAckForAnotherSealDoesNotConfirmTheGate. A refused
// block and its rebuild share a height, and the session that sent the first
// attempt's seal outlives the refusal, so that seal's STALE can arrive with
// the rebuild's gate pending. It contests the gate, as any STALE does; only
// a STALE on the gated block's own seal loses it.
func TestStaleLosesTheGateOnlyOnTheGatedSeal(t *testing.T) {
	first := testHeader(2, common.Hash{0xaa})
	rebuild := testHeader(2, common.Hash{0xaa})
	rebuild.Extra = []byte("rebuild")

	seal := func(raw []byte, height uint64) journalItem {
		return journalItem{kind: entrySeal, height: height, entry: sealEntry(raw, commitment.Head{})}
	}

	cases := []struct {
		name string
		item journalItem
		want gateVerdict
	}{
		{
			name: "a record of the flush",
			item: journalItem{kind: entryRecord, height: 2, entry: recordEntry(nil, commitment.Head{})},
			want: gatePending,
		},
		{
			name: "a seal at another height",
			item: seal(encodeHeader(t, testHeader(3, rebuild.Hash())), 3),
			want: gatePending,
		},
		{
			name: "the first attempt's seal",
			item: seal(encodeHeader(t, first), 2),
			want: gatePending,
		},
		{
			name: "a seal that does not decode",
			item: seal([]byte{0xff}, 2),
			want: gatePending,
		},
		{
			name: "the gated block's own seal",
			item: seal(encodeHeader(t, rebuild), 2),
			want: gateLost,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := barePublisher()

			p.mu.Lock()
			p.gate = sealGate{height: 2, hash: rebuild.Hash()}
			p.mu.Unlock()

			if res, done := landAck(p, tc.item, pb.AckStatus_ACK_STATUS_STALE_COMMITMENT); !done || res.reason != endStale {
				t.Fatalf("a STALE did not end the session for reconciliation (done=%v reason=%v)", done, res.reason)
			}

			p.mu.Lock()
			defer p.mu.Unlock()

			if !p.gate.contested {
				t.Fatal("a STALE while the gate was pending did not contest it")
			}

			if p.gate.verdict != tc.want {
				t.Fatalf("gate verdict = %d, want %d", p.gate.verdict, tc.want)
			}
		})
	}
}

// The same rule through a live stream. A rival's window takes the height, so
// the first block's seal is rejected, but its STALE is still in flight when
// the gate's last look refuses the block. The rebuild adopts the rival's
// window and seals with that session still up, and the old seal's STALE then
// lands on the rebuild's gate: a contest, not a loss. The store takes the
// rebuild's seal either way, from the resend or from the copy pipelined on
// the old session. The second is rejected on resend when the reconcile's
// read did not show it yet, and that loss gives way to the seal standing in
// the store. The gate confirms in both.
func TestRebuildConfirmsAfterLateStaleForTheRefusedSeal(t *testing.T) {
	cases := []struct {
		name           string
		resendRejected bool
	}{
		{name: "the resend delivers the rebuild's seal"},
		{name: "the pipelined copy lands first and the resend is rejected", resendRejected: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, store := startHeldAckHarness(t, tc.resendRejected)
			p := newTestPublisher(t, h, &fakeChain{canonical: map[uint64]common.Hash{}})

			sealed := publishBlock(t, p, 1, common.Hash{0xef}, 1)
			waitHead(t, h, p, 5*time.Second)
			parent := sealHash(t, sealed)

			header := testHeader(2, parent)
			p.OpenBlock(2, header.Time, parent, header.GasLimit, header.BaseFee)

			tx := testTx(t, 0)
			p.PublishTx(tx)
			waitDrained(t, p, 5*time.Second)

			// The rival's window lands as we go to seal, with a record ours lacks.
			appendForeignOpenAt(t, h, 2, parent, header.Time+1)
			appendForeignRecord(t, h, testTx(t, 7))

			p.SealBlock(blockFor(header, []*types.Transaction{tx}))

			select {
			case <-store.rejected:
			case <-time.After(5 * time.Second):
				t.Fatal("the store never rejected the first seal")
			}

			if v := p.ConfirmSeal(50 * time.Millisecond); v != miner.SealRefused {
				t.Fatalf("first verdict = %v, want Refused: the rival's records stand at this height", v)
			}

			adopted := p.AdoptWindow(2, parent)
			if adopted == nil || len(adopted.Txs) != 1 {
				t.Fatalf("the rebuild did not adopt the rival's window: %+v", adopted)
			}

			p.OpenBlock(2, adopted.Timestamp, parent, adopted.GasLimit, adopted.BaseFee)
			p.PublishTx(adopted.Txs[0])

			rebuild := testHeader(2, parent)
			rebuild.Time = adopted.Timestamp
			rebuild.GasLimit = adopted.GasLimit
			rebuild.BaseFee = adopted.BaseFee
			p.SealBlock(blockFor(rebuild, adopted.Txs))

			gate := func() sealGate {
				p.mu.Lock()
				defer p.mu.Unlock()

				return p.gate
			}

			if g := gate(); g.hash != rebuild.Hash() || g.verdict != gatePending || g.contested {
				t.Fatal("the rebuild's gate is not pending and uncontested")
			}

			// The first seal's STALE arrives only now.
			close(store.release)
			waitFor(t, 5*time.Second, func() bool { return gate().contested })

			if tc.resendRejected {
				waitFor(t, 5*time.Second, func() bool { return gate().verdict == gateLost })
			} else if gate().verdict == gateLost {
				t.Fatal("the STALE for the refused block's seal lost the rebuild's gate")
			}

			if v := p.ConfirmSeal(sealGateBudget); v != miner.SealConfirmed {
				t.Fatalf("rebuild verdict = %v, want Confirmed: the store took this block's seal", v)
			}
		})
	}
}

// The gate's last reads run outside the lock while the stream keeps
// delivering acks: the store on a spent budget, the chain when the store is
// down. A verdict recorded during such a read is the store's answer and
// decides the broadcast. Only a gate still pending afterwards broadcasts
// without one, and the refusal cap bounds a late loss like any other.
func TestVerdictLandingDuringTheLastReadDecidesTheGate(t *testing.T) {
	type landing int

	const (
		nothing landing = iota
		sealRejected
		sealAcked
		recordRejected
	)

	cases := []struct {
		name      string
		storeDown bool // the write path is down: no wait, one chain lookup
		lagging   bool // the store answers with our own open and nothing else
		lands     landing
		refusals  int // refusals already counted at this height
		want      miner.SealVerdict
	}{
		{name: "seal rejected, store unreadable", lands: sealRejected, want: miner.SealRefused},
		{name: "seal rejected, read lagging", lagging: true, lands: sealRejected, want: miner.SealRefused},
		{name: "seal rejected, store down", storeDown: true, lands: sealRejected, want: miner.SealRefused},
		{name: "seal rejected past the refusal cap", lands: sealRejected, refusals: maxGateRefusals, want: miner.SealUnknown},
		{name: "seal acked, store unreadable", lands: sealAcked, want: miner.SealConfirmed},
		{name: "seal acked, store down", storeDown: true, lands: sealAcked, want: miner.SealConfirmed},
		{name: "record rejected, store unreadable", lands: recordRejected, want: miner.SealUnknown},
		{name: "nothing lands, store unreadable", lands: nothing, want: miner.SealUnknown},
		{name: "nothing lands, store down", storeDown: true, lands: nothing, want: miner.SealUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := lineagePublisher(t, &fakeChain{canonical: map[uint64]common.Hash{}})

			parent := testHeader(1, common.Hash{0xef}).Hash()
			p.SealBlock(blockFor(testHeader(2, parent), nil))

			seal, open := gatedSealItem(t, p), gatedOpenItem(t, p)
			pause := newReadPause()

			p.mu.Lock()
			p.refusals = refusalStreak{height: 2, count: tc.refusals}

			if tc.storeDown {
				p.chain = &pausedChain{chainReader: p.chain, pause: pause}
			}
			p.mu.Unlock()

			if tc.storeDown {
				p.writeDown.Store(true)
			} else {
				consumer := &stubConsumer{pause: pause}
				if tc.lagging {
					consumer.tail = &pb.RangeResponse{Entries: []*pb.Entry{open.entry}, Next: open.post.Bytes(), Live: true}
				}

				p.read.setClient(consumer)
			}

			unknown := gateUnknownCount.Snapshot().Count()
			verdicts := make(chan miner.SealVerdict, 1)

			go func() { verdicts <- p.ConfirmSeal(0) }()

			select {
			case <-pause.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the gate never reached its last read")
			}

			switch tc.lands {
			case sealRejected:
				landAck(p, seal, pb.AckStatus_ACK_STATUS_STALE_COMMITMENT)
			case sealAcked:
				landAck(p, seal, pb.AckStatus_ACK_STATUS_OK)
			case recordRejected:
				landAck(p, journalItem{kind: entryRecord, height: 2}, pb.AckStatus_ACK_STATUS_STALE_COMMITMENT)
			case nothing:
			}

			close(pause.release)

			select {
			case v := <-verdicts:
				if v != tc.want {
					t.Fatalf("verdict = %v, want %v", v, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the gate never resolved")
			}

			p.mu.Lock()
			defer p.mu.Unlock()

			if p.gate.height != 0 {
				t.Fatal("the resolved gate was left armed")
			}

			wantCounted := int64(0)
			if tc.want == miner.SealUnknown {
				wantCounted = 1
			}

			if counted := gateUnknownCount.Snapshot().Count() - unknown; counted != wantCounted {
				t.Fatalf("unknown verdicts counted = %d, want %d", counted, wantCounted)
			}
		})
	}
}

// A STALE on the gated seal carries no header, so the gate fetches the seal
// standing at the height before honoring the loss. Our own seal there means
// the store holds this block after all, as when a resend draws the STALE for
// an entry whose first delivery lost its ack, and the block broadcasts as
// confirmed. A seal consensus rejects owns nothing. Anything else, a seal
// that cannot be inspected included, keeps the refusal.
func TestLostGateChecksTheStandingSeal(t *testing.T) {
	accept := func(*types.Header) error { return nil }
	reject := func(*types.Header) error { return errUnauthorizedTestSigner }

	type standing int

	const (
		noReader standing = iota
		fetchFails
		unsealed
		undecodable
		ownSeal
		foreignSeal
	)

	cases := []struct {
		name     string
		standing standing
		verifier func(*types.Header) error
		want     miner.SealVerdict
	}{
		{name: "no reader", standing: noReader, verifier: accept, want: miner.SealRefused},
		{name: "fetch fails", standing: fetchFails, verifier: accept, want: miner.SealRefused},
		{name: "unsealed generation", standing: unsealed, verifier: accept, want: miner.SealRefused},
		{name: "undecodable seal", standing: undecodable, verifier: reject, want: miner.SealRefused},
		{name: "own seal", standing: ownSeal, verifier: reject, want: miner.SealConfirmed},
		{name: "own seal, no verifier", standing: ownSeal, want: miner.SealConfirmed},
		{name: "foreign seal consensus rejects", standing: foreignSeal, verifier: reject, want: miner.SealUnknown},
		{name: "foreign seal consensus accepts", standing: foreignSeal, verifier: accept, want: miner.SealRefused},
		{name: "foreign seal, no verifier", standing: foreignSeal, want: miner.SealRefused},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := lineagePublisher(t, &fakeChain{canonical: map[uint64]common.Hash{}})
			p.SetSealVerifier(tc.verifier)

			parent := testHeader(1, common.Hash{0xef}).Hash()
			p.SealBlock(blockFor(testHeader(2, parent), nil))

			seal, open := gatedSealItem(t, p), gatedOpenItem(t, p).entry

			foreign := testHeader(2, parent)
			foreign.Extra = []byte("foreign")

			consumer := &stubConsumer{}

			switch tc.standing {
			case unsealed:
				consumer.generation = []*pb.Entry{open}
			case undecodable:
				consumer.generation = []*pb.Entry{open, sealEntry([]byte{0xff}, commitment.Head{})}
			case ownSeal:
				consumer.generation = []*pb.Entry{open, seal.entry}
			case foreignSeal:
				consumer.generation = []*pb.Entry{open, sealEntry(encodeHeader(t, foreign), commitment.Head{})}
			case noReader, fetchFails:
			}

			if tc.standing != noReader {
				p.read.setClient(consumer)
			}

			landAck(p, seal, pb.AckStatus_ACK_STATUS_STALE_COMMITMENT)

			if v := p.ConfirmSeal(sealGateBudget); v != tc.want {
				t.Fatalf("verdict = %v, want %v", v, tc.want)
			}
		})
	}
}
