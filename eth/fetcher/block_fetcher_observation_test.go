// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
// The go-ethereum library is distributed under the GNU Lesser General Public License v3.0.

package fetcher

import (
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/peerpolicy"
	"github.com/stretchr/testify/require"
)

type observedImport struct {
	peer string
	err  error
}

func TestBlockContributionRequiresNewImport(t *testing.T) {
	for _, tc := range []struct {
		name                string
		known, stored, want bool
	}{
		{"imported", false, true, true},
		{"already known", true, true, false},
		{"skipped", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := invalidHeaderFetcher(func(*types.Header) error { return nil }, nil)
			peer := eth.NewPeer(eth.ETH69, p2p.NewPeer(enode.ID{1}, "", nil), nil, nil)
			t.Cleanup(peer.Close)
			var useful bool
			peer.SetObserver(func(event peerpolicy.Evidence) { useful = event.Activity.UsefulBlock })
			block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}})
			block.ReceivedFrom = peer
			hasBlock := tc.known
			f.getBlock = func(hash common.Hash) *types.Block {
				if hash == block.Hash() && !hasBlock {
					return nil
				}
				return block
			}
			f.insertChain = func(types.Blocks, []*stateless.Witness) (int, error) {
				hasBlock = tc.stored
				return 0, nil
			}
			f.runBlockImport(&blockOrHeaderInject{origin: peer.ID(), block: block})
			if useful != tc.want {
				t.Fatalf("useful = %v, want %v", useful, tc.want)
			}
		})
	}
}

func TestFetchedBlockCreditsSupplier(t *testing.T) {
	hashes, blocks := makeChain(2, 0, genesis)
	tester := newTester(false)
	t.Cleanup(tester.fetcher.Stop)
	local, remote := p2p.MsgPipe()
	t.Cleanup(func() { local.Close(); remote.Close() })
	peer := eth.NewPeer(eth.ETH69, p2p.NewPeer(enode.ID{1}, "", nil), local, nil)
	t.Cleanup(peer.Close)
	credited := make(chan struct{}, 2)
	peer.SetObserver(func(event peerpolicy.Evidence) {
		if event.Activity.UsefulBlock {
			credited <- struct{}{}
		}
	})
	done := make(chan error, 1)
	go func() { done <- eth.Handle(nil, peer) }()
	serve := func() error {
		msg, err := remote.ReadMsg()
		if err != nil {
			return err
		}
		switch msg.Code {
		case eth.GetBlockHeadersMsg:
			var req eth.GetBlockHeadersPacket
			if err := msg.Decode(&req); err != nil {
				return err
			}
			return p2p.Send(remote, eth.BlockHeadersMsg, &eth.BlockHeadersPacket{
				RequestId: req.RequestId, BlockHeadersRequest: eth.BlockHeadersRequest{blocks[req.Origin.Hash].Header()},
			})
		case eth.GetBlockBodiesMsg:
			var req eth.GetBlockBodiesPacket
			if err := msg.Decode(&req); err != nil {
				return err
			}
			body := blocks[req.GetBlockBodiesRequest[0]].Body()
			return p2p.Send(remote, eth.BlockBodiesMsg, &eth.BlockBodiesPacket{
				RequestId: req.RequestId, BlockBodiesResponse: eth.BlockBodiesResponse{{Transactions: body.Transactions, Uncles: body.Uncles}},
			})
		default:
			return fmt.Errorf("unexpected request code %d", msg.Code)
		}
	}
	serveDone := make(chan error, 1)
	go func() {
		for range 3 {
			if err := serve(); err != nil {
				serveDone <- err
				return
			}
		}
		serveDone <- nil
	}()
	for _, hash := range []common.Hash{hashes[1], hashes[0]} {
		block := blocks[hash]
		if err := tester.fetcher.Notify(peer.ID(), hash, block.NumberU64(), time.Now().Add(-arriveTimeout), peer.RequestOneHeader, peer.RequestBodies, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-credited:
			if tester.getBlock(hash) == nil {
				t.Fatal("credited before block import")
			}
		case err := <-done:
			t.Fatalf("ETH handler stopped: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatalf("no contribution credit for fetched block %d", block.NumberU64())
		}
	}
	if err := <-serveDone; err != nil {
		t.Fatal(err)
	}
}

func invalidHeaderFetcher(verify func(*types.Header) error, insert error) (*BlockFetcher, *[]observedImport) {
	var observed []observedImport

	parent := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)})
	f := &BlockFetcher{
		done:           make(chan common.Hash, 1),
		getHeader:      func(common.Hash) *types.Header { return parent.Header() },
		getBlock:       func(common.Hash) *types.Block { return parent },
		verifyHeader:   verify,
		broadcastBlock: func(*types.Block, *stateless.Witness, bool) {},
		insertHeaders:  func([]*types.Header) (int, error) { return 0, insert },
		insertChain:    func(types.Blocks, []*stateless.Witness) (int, error) { return 0, insert },
		dropPeer:       func(string) {},
	}
	f.SetInvalidHeaderObserver(func(peer string, err error) {
		observed = append(observed, observedImport{peer: peer, err: err})
	})

	return f, &observed
}

func TestBlockFetcherInvalidHeaderObservation(t *testing.T) {
	sentinel := consensus.ErrInvalidNumber
	wrapped := fmt.Errorf("verify header: %w", sentinel)

	for _, tc := range []struct {
		name          string
		verify        error
		insert        error
		wantErrs      []error
		missingParent bool
	}{
		{name: "valid header imports silently"},
		{name: "future block is not the supplier's doing", verify: consensus.ErrFutureBlock},
		{name: "unknown ancestor is not the supplier's doing", verify: consensus.ErrUnknownAncestor, wantErrs: []error{consensus.ErrUnknownAncestor}},
		{name: "refused header reaches the observer", verify: wrapped, wantErrs: []error{wrapped}},
		{name: "insertion failure is not a verification verdict", insert: errors.New("database closed")},
		{name: "missing parent prevents verification", verify: sentinel, missingParent: true},
	} {
		for _, mode := range []string{"header", "block"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				f, observed := invalidHeaderFetcher(func(*types.Header) error { return tc.verify }, tc.insert)
				if tc.missingParent {
					f.getHeader = func(common.Hash) *types.Header { return nil }
					f.getBlock = func(common.Hash) *types.Block { return nil }
				}
				header := &types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}}

				if mode == "header" {
					f.importHeaders("supplier", header)
					<-f.done
				} else {
					f.runBlockImport(&blockOrHeaderInject{origin: "supplier", block: types.NewBlockWithHeader(header)})
				}

				if len(*observed) != len(tc.wantErrs) {
					t.Fatalf("observed %v, want %d reports", *observed, len(tc.wantErrs))
				}
				for i, want := range tc.wantErrs {
					if (*observed)[i].peer != "supplier" || !errors.Is((*observed)[i].err, want) {
						t.Fatalf("observed %+v, want supplier/%v", (*observed)[i], want)
					}
				}
			})
		}
	}
}

// Header faults belong to the header supplier, not a separate witness server.
func TestBlockFetcherInvalidHeaderBlamesHeaderSupplier(t *testing.T) {
	f, observed := invalidHeaderFetcher(func(*types.Header) error { return errors.New("non empty uncle hash") }, nil)
	f.runBlockImport(&blockOrHeaderInject{
		origin:      "supplier",
		block:       types.NewBlockWithHeader(&types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}}),
		witnessPeer: "witness-server",
	})

	if len(*observed) != 1 || (*observed)[0].peer != "supplier" {
		t.Fatalf("observed %v, want a single report against the header supplier", *observed)
	}
}

func TestBlockFetcherInvalidHeaderObserverOptional(t *testing.T) {
	dropped := ""
	f, _ := invalidHeaderFetcher(func(*types.Header) error { return errors.New("non empty uncle hash") }, nil)
	f.SetInvalidHeaderObserver(nil)
	f.dropPeer = func(peer string) { dropped = peer }

	if f.runBlockImport(&blockOrHeaderInject{origin: "supplier", block: types.NewBlockWithHeader(&types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}})}) {
		t.Fatal("invalid header requested witness retry")
	}

	if dropped != "supplier" {
		t.Fatalf("existing drop changed: %q", dropped)
	}
}

func TestBlockFetcherPendingAuthorizationDoesNotDropPeer(t *testing.T) {
	for _, mode := range []string{"header", "block"} {
		t.Run(mode, func(t *testing.T) {
			f, observed := invalidHeaderFetcher(func(*types.Header) error { return consensus.ErrAuthorizationPending }, nil)
			dropped := false
			inserted := false
			f.dropPeer = func(string) { dropped = true }
			f.insertHeaders = func([]*types.Header) (int, error) { inserted = true; return 0, nil }
			f.insertChain = func(types.Blocks, []*stateless.Witness) (int, error) { inserted = true; return 0, nil }
			header := &types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}}

			if mode == "header" {
				if !f.importHeader("supplier", header, 0) {
					t.Fatal("pending authorization did not request a header retry")
				}
			} else {
				if f.runBlockImport(&blockOrHeaderInject{origin: "supplier", block: types.NewBlockWithHeader(header)}) {
					t.Fatal("pending authorization requested witness retry")
				}
			}

			if dropped || inserted || len(*observed) != 0 {
				t.Fatalf("pending authorization dropped=%v inserted=%v observed=%v", dropped, inserted, *observed)
			}
		})
	}
}

func TestBlockFetcherRetriesPendingAuthorization(t *testing.T) {
	for _, mode := range []string{"header", "block"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			f, _ := invalidHeaderFetcher(func(*types.Header) error {
				calls++
				if calls <= 2 {
					return consensus.ErrAuthorizationPending
				}
				return nil
			}, nil)
			inserted := make(chan struct{}, 1)
			imported := make(chan struct{}, 1)
			f.insertHeaders = func([]*types.Header) (int, error) { inserted <- struct{}{}; return 0, nil }
			f.insertChain = func(types.Blocks, []*stateless.Witness) (int, error) { inserted <- struct{}{}; return 0, nil }
			f.importedHook = func(*types.Header, *types.Block) { imported <- struct{}{} }
			header := &types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}}

			if mode == "header" {
				f.importHeaders("supplier", header)
			} else {
				f.importBlocks(&blockOrHeaderInject{origin: "supplier", block: types.NewBlockWithHeader(header)})
			}
			select {
			case <-inserted:
			case <-time.After(time.Second):
				t.Fatal("pending authorization import was not retried")
			}
			select {
			case <-imported:
			case <-time.After(time.Second):
				t.Fatal("retried authorization import did not invoke imported hook")
			}
			if calls != 3 {
				t.Fatalf("verification calls=%d, want 3", calls)
			}
		})
	}
}

func TestAuthorizationRetryStopsAtShutdown(t *testing.T) {
	f := &BlockFetcher{quit: make(chan struct{})}
	close(f.quit)
	if f.waitAuthorizationRetry() {
		t.Fatal("authorization retry continued after shutdown")
	}
}

func TestPendingHeaderRetryStopsAtShutdown(t *testing.T) {
	var calls atomic.Int32
	f, _ := invalidHeaderFetcher(func(*types.Header) error {
		calls.Add(1)
		return consensus.ErrAuthorizationPending
	}, nil)
	f.quit = make(chan struct{})
	close(f.quit)
	f.importHeaders("supplier", &types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}})
	require.Eventually(t, func() bool { return calls.Load() == 1 }, time.Second, 10*time.Millisecond)
	time.Sleep(authorizationRetryInterval * 2)
	if got := calls.Load(); got != 1 {
		t.Fatalf("verification calls=%d after shutdown, want 1", got)
	}
}

func TestPendingAuthorizationRetryBounds(t *testing.T) {
	dropped := false
	f := &BlockFetcher{
		dropPeer: func(string) { dropped = true },
		pendingAuthorization: map[string]pendingAuthorizationState{
			"supplier": {count: maxPendingAuthorizations - 1, last: time.Now()},
		},
	}
	if f.retryPendingAuthorization("supplier", 2, common.Hash{1}, 0) || !dropped {
		t.Fatalf("capped retry returned true or did not drop peer: dropped=%v", dropped)
	}
	if !f.retryPendingAuthorization("supplier", 2, common.Hash{1}, maxAuthorizationRetries-1) {
		t.Fatal("last bounded retry was rejected")
	}
	if f.retryPendingAuthorization("supplier", 2, common.Hash{1}, maxAuthorizationRetries) {
		t.Fatal("retry beyond bound was accepted")
	}
}

func TestPendingBlockRetryBounds(t *testing.T) {
	f := &BlockFetcher{}
	op := &blockOrHeaderInject{authorizationPending: true, authorizationRetries: maxAuthorizationRetries - 1}
	start := time.Now()
	if !f.retryPendingBlock(op) {
		t.Fatal("last bounded block retry was rejected")
	}
	if op.authorizationRetries != maxAuthorizationRetries {
		t.Fatalf("authorization retries=%d, want %d", op.authorizationRetries, maxAuthorizationRetries)
	}
	if elapsed := time.Since(start); elapsed < authorizationRetryInterval/2 {
		t.Fatalf("authorization retry waited %s, want at least %s", elapsed, authorizationRetryInterval/2)
	}
	if f.retryPendingBlock(op) {
		t.Fatal("block retry beyond bound was accepted")
	}
}

func TestPendingBlockRetryStopsWhenParentDisappears(t *testing.T) {
	f, _ := invalidHeaderFetcher(func(*types.Header) error { return nil }, nil)
	f.getBlock = func(common.Hash) *types.Block { return nil }
	op := &blockOrHeaderInject{
		origin:               "supplier",
		block:                types.NewBlockWithHeader(&types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}}),
		authorizationPending: true,
		authorizationRetries: 1,
	}

	if f.runBlockImport(op) {
		t.Fatal("missing parent requested witness retry")
	}
	if op.authorizationPending || f.retryPendingBlock(op) {
		t.Fatal("missing parent retained pending authorization retry")
	}
}

func TestHeaderInsertionFailureDoesNotImport(t *testing.T) {
	f, _ := invalidHeaderFetcher(func(*types.Header) error { return nil }, errors.New("insert failed"))
	imported := false
	f.importedHook = func(*types.Header, *types.Block) { imported = true }

	f.importHeader("supplier", &types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}}, 0)

	if imported {
		t.Fatal("failed header insertion invoked imported hook")
	}
}

func TestBlockFetcherDropsPeerAtPendingAuthorizationLimit(t *testing.T) {
	for _, mode := range []string{"header", "block"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := invalidHeaderFetcher(func(*types.Header) error { return consensus.ErrAuthorizationPending }, nil)
			drops := 0
			f.dropPeer = func(string) { drops++ }
			header := &types.Header{Number: big.NewInt(2), ParentHash: common.Hash{1}}

			for range maxPendingAuthorizations {
				if mode == "header" {
					f.importHeader("supplier", header, 0)
				} else {
					if f.runBlockImport(&blockOrHeaderInject{origin: "supplier", block: types.NewBlockWithHeader(header)}) {
						t.Fatal("pending authorization requested witness retry")
					}
				}
			}

			if drops != 1 {
				t.Fatalf("drops=%d, want 1", drops)
			}
			if _, ok := f.pendingAuthorization["supplier"]; ok {
				t.Fatal("pending authorization count retained after peer drop")
			}
		})
	}
}

func TestPendingAuthorizationLimitExpires(t *testing.T) {
	f := &BlockFetcher{pendingAuthorization: map[string]pendingAuthorizationState{
		"supplier": {count: maxPendingAuthorizations - 1, last: time.Now().Add(-pendingAuthorizationWindow - time.Second)},
		"stale":    {count: 1, last: time.Now().Add(-pendingAuthorizationWindow - time.Second)},
	}}

	if !f.deferPendingAuthorization("supplier") {
		t.Fatal("expired pending authorizations counted against peer")
	}
	if got := f.pendingAuthorization["supplier"].count; got != 1 {
		t.Fatalf("pending count=%d, want 1", got)
	}
	if _, ok := f.pendingAuthorization["stale"]; ok {
		t.Fatal("expired pending peer was retained")
	}
	now := time.Now()
	if !pendingAuthorizationExpired(now.Add(-pendingAuthorizationWindow), now) {
		t.Fatal("pending authorization window did not expire at its boundary")
	}
}

func TestPendingAuthorizationPeersAreBounded(t *testing.T) {
	now := time.Now()
	f := &BlockFetcher{pendingAuthorization: make(map[string]pendingAuthorizationState)}
	for i := range maxPendingAuthorizationPeers {
		peer := fmt.Sprintf("peer-%03d", i)
		f.pendingAuthorization[peer] = pendingAuthorizationState{count: 1, last: now.Add(time.Duration(i) * time.Millisecond)}
	}

	if !f.deferPendingAuthorization("new-peer") {
		t.Fatal("new peer was rejected below its per-peer limit")
	}
	if len(f.pendingAuthorization) != maxPendingAuthorizationPeers {
		t.Fatalf("pending peer count=%d, want %d", len(f.pendingAuthorization), maxPendingAuthorizationPeers)
	}
	if _, ok := f.pendingAuthorization["peer-000"]; ok {
		t.Fatal("oldest pending peer was retained")
	}
	if _, ok := f.pendingAuthorization["new-peer"]; !ok {
		t.Fatal("new pending peer was not retained")
	}
}

func TestPendingAuthorizationExistingPeerKeepsCounterAtCapacity(t *testing.T) {
	now := time.Now()
	f := &BlockFetcher{pendingAuthorization: make(map[string]pendingAuthorizationState)}
	for i := range maxPendingAuthorizationPeers {
		peer := fmt.Sprintf("peer-%03d", i)
		f.pendingAuthorization[peer] = pendingAuthorizationState{count: 1, last: now.Add(time.Duration(i) * time.Millisecond)}
	}
	f.pendingAuthorization["peer-000"] = pendingAuthorizationState{count: maxPendingAuthorizations - 2, last: now}

	if !f.deferPendingAuthorization("peer-000") {
		t.Fatal("existing peer was dropped before its pending limit")
	}
	if got := f.pendingAuthorization["peer-000"].count; got != maxPendingAuthorizations-1 {
		t.Fatalf("existing peer count=%d, want %d", got, maxPendingAuthorizations-1)
	}
	if f.deferPendingAuthorization("peer-000") {
		t.Fatal("existing peer evaded its pending limit at map capacity")
	}
}

func TestVerifyPropagatedHeaderOutcomes(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		want      propagatedVerification
		wantFault bool
	}{
		{name: "valid", want: propagatedReady},
		{name: "future", err: consensus.ErrFutureBlock, want: propagatedReady},
		{name: "pending", err: consensus.ErrAuthorizationPending, want: propagatedPending},
		{name: "invalid", err: consensus.ErrInvalidNumber, want: propagatedRejected, wantFault: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, observed := invalidHeaderFetcher(func(*types.Header) error { return tc.err }, nil)
			dropped := false
			f.dropPeer = func(string) { dropped = true }

			got := f.verifyPropagatedHeader("supplier", &types.Header{Number: big.NewInt(2)})

			if got != tc.want || dropped != tc.wantFault || (len(*observed) == 1) != tc.wantFault {
				t.Fatalf("got=%v dropped=%v observed=%v", got, dropped, *observed)
			}
		})
	}
}

func TestVerifyPropagatedBlockOutcomes(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		want      propagatedVerification
		wantFault bool
	}{
		{name: "future", err: consensus.ErrFutureBlock, want: propagatedReady},
		{name: "pending", err: consensus.ErrAuthorizationPending, want: propagatedPending},
		{name: "invalid", err: consensus.ErrInvalidNumber, want: propagatedRejected, wantFault: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, observed := invalidHeaderFetcher(func(*types.Header) error { return tc.err }, nil)
			dropped := false
			f.dropPeer = func(string) { dropped = true }
			block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(2)})

			got := f.verifyPropagatedBlock("supplier", block, nil)

			if got != tc.want || dropped != tc.wantFault || (len(*observed) == 1) != tc.wantFault {
				t.Fatalf("got=%v dropped=%v observed=%v", got, dropped, *observed)
			}
		})
	}
}

func TestVerifyPropagatedBlockBroadcastsValidBlock(t *testing.T) {
	if !metrics.Enabled() {
		metrics.Enable()
	}
	previousTimer := blockBroadcastOutTimer
	blockBroadcastOutTimer = metrics.NewTimer()
	t.Cleanup(func() { blockBroadcastOutTimer = previousTimer })
	f, _ := invalidHeaderFetcher(func(*types.Header) error { return nil }, nil)
	broadcast := make(chan bool, 1)
	f.broadcastBlock = func(_ *types.Block, _ *stateless.Witness, propagate bool) { broadcast <- propagate }
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(2)})
	before := blockBroadcastOutTimer.Snapshot().Count()

	if f.verifyPropagatedBlock("supplier", block, nil) != propagatedReady {
		t.Fatal("valid propagated block rejected")
	}
	select {
	case propagate := <-broadcast:
		if !propagate {
			t.Fatal("valid propagated block was announced without propagation")
		}
	case <-time.After(time.Second):
		t.Fatal("valid propagated block was not broadcast")
	}
	if got := blockBroadcastOutTimer.Snapshot().Count(); got != before+1 {
		t.Fatalf("broadcast timer count=%d, want %d", got, before+1)
	}
}
