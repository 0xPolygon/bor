package bor

import (
	"context"
	"errors"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"github.com/jellydator/ttlcache/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	borTypes "github.com/0xPolygon/heimdall-v2/x/bor/types"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/bor/heimdallgrpc"
	"github.com/ethereum/go-ethereum/consensus/bor/valset"
	"github.com/ethereum/go-ethereum/core/types"
)

type stalledLatestSpanServer struct {
	borTypes.UnimplementedQueryServer
	entered chan struct{}
	once    sync.Once
}

func (s *stalledLatestSpanServer) GetLatestSpan(ctx context.Context, _ *borTypes.QueryLatestSpanRequest) (*borTypes.QueryLatestSpanResponse, error) {
	s.once.Do(func() { close(s.entered) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestWaitForNewSpanCloseClassifiesGRPCShutdown(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &stalledLatestSpanServer{entered: make(chan struct{})}
	grpcServer := grpc.NewServer()
	borTypes.RegisterQueryServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	client, err := heimdallgrpc.NewHeimdallGRPCClient(listener.Addr().String(), "http://127.0.0.1:1", 15*time.Second)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	signatures, err := lru.NewARC(inmemorySignatures)
	require.NoError(t, err)
	engine := &Bor{
		config:         defaultBorConfig(),
		HeimdallClient: client,
		signatures:     signatures,
		quit:           make(chan struct{}),
		ctx:            ctx,
		ctxCancel:      cancel,
	}
	engine.spanStore = NewSpanStore(nil, nil, "1337", nil)
	engine.spanStore.setHeimdallClient(client)
	engine.spanStore.heimdallStatus.Store(&ctypes.SyncInfo{CatchingUp: false})
	defer engine.Close()

	target := &types.Header{Number: big.NewInt(100), ParentHash: common.Hash{0x01}}
	engine.signatures.Add(target.Hash(), common.Address{})
	importDone := make(chan error, 1)
	go func() {
		importDone <- engine.shutdownError(engine.performSpanCheck(nil, target, []*types.Header{nil}))
	}()

	select {
	case <-server.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("span check did not reach GetLatestSpan")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- engine.Close() }()
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("engine Close remained blocked behind GetLatestSpan")
	}

	select {
	case err := <-importDone:
		require.Error(t, err)
		require.Equal(t, codes.Canceled, status.Code(err))
		require.True(t, errors.Is(err, consensus.ErrEngineStopped), "gRPC shutdown was not classified as engine shutdown: %v", err)
		require.True(t, errors.Is(err, context.Canceled), "engine cancellation cause was not preserved: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("span check did not return after engine Close")
	}
}

type stalledSpanByIDServer struct {
	borTypes.UnimplementedQueryServer
	latest  borTypes.Span
	entered chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (s *stalledSpanByIDServer) GetLatestSpan(context.Context, *borTypes.QueryLatestSpanRequest) (*borTypes.QueryLatestSpanResponse, error) {
	return &borTypes.QueryLatestSpanResponse{Span: s.latest}, nil
}

func (s *stalledSpanByIDServer) GetSpanById(ctx context.Context, req *borTypes.QuerySpanByIdRequest) (*borTypes.QuerySpanByIdResponse, error) {
	if req.Id != "1" {
		return nil, status.Error(codes.InvalidArgument, "unexpected span id")
	}
	if s.calls.Add(1) == 1 {
		return &borTypes.QuerySpanByIdResponse{Span: &s.latest}, nil
	}
	s.once.Do(func() { close(s.entered) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestSnapshotApplyEngineCancellationClassifiesGRPCShutdown(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &stalledSpanByIDServer{
		latest:  *makeTestSpan(1, 63, 64, "0x0000000000000000000000000000000000001001"),
		entered: make(chan struct{}),
	}
	server.latest.SelectedProducers = nil
	grpcServer := grpc.NewServer()
	borTypes.RegisterQueryServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	client, err := heimdallgrpc.NewHeimdallGRPCClient(listener.Addr().String(), "http://127.0.0.1:1", 15*time.Second)
	require.NoError(t, err)
	setup := setupApplyTest(t, 62, nil)
	setup.snapshot.ValidatorSet = valset.NewValidatorSet([]*valset.Validator{{Address: setup.signer, VotingPower: 1}})
	ctx, cancel := context.WithCancel(context.Background())
	setup.bor.HeimdallClient = client
	setup.bor.quit = make(chan struct{})
	setup.bor.ctx = ctx
	setup.bor.ctxCancel = cancel
	setup.bor.spanStore = NewSpanStore(nil, nil, "1337", nil)
	setup.bor.spanStore.setHeimdallClient(client)
	setup.bor.spanStore.heimdallStatus.Store(&ctypes.SyncInfo{CatchingUp: false})
	defer setup.bor.Close()

	header := createSignedHeader(t, 63, setup.privKey, setup.borConfig)
	applyDone := make(chan error, 1)
	go func() {
		_, err := setup.snapshot.apply([]*types.Header{header}, setup.bor)
		applyDone <- setup.bor.shutdownError(err)
	}()

	select {
	case <-server.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot apply did not reach GetSpanById")
	}
	setup.bor.closed.Store(true)
	setup.bor.ctxCancel()

	select {
	case err := <-applyDone:
		require.Error(t, err)
		require.True(t, errors.Is(err, consensus.ErrEngineStopped), "gRPC shutdown was not classified as engine shutdown: %v", err)
		require.True(t, errors.Is(err, context.Canceled), "engine cancellation cause was not preserved: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot apply did not return after engine cancellation")
	}
}

type deadlineCapturingClient struct {
	*dynamicHeimdallClient
	remaining chan time.Duration
}

func (c *deadlineCapturingClient) GetLatestSpan(ctx context.Context) (*borTypes.Span, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil, errors.New("latest-span request has no deadline")
	}
	c.remaining <- time.Until(deadline)
	return nil, errors.New("stop after deadline check")
}

func TestPerformSpanCheckWaitDeadline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		missingParent bool
	}{
		{name: "missing parent", missingParent: true},
		{name: "same author"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &deadlineCapturingClient{
				dynamicHeimdallClient: newDynamicHeimdallClient(),
				remaining:             make(chan time.Duration, 1),
			}
			signatures, err := lru.NewARC(inmemorySignatures)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			engine := &Bor{
				config:                defaultBorConfig(),
				signatures:            signatures,
				recentVerifiedHeaders: ttlcache.New[common.Hash, *types.Header](),
				ctx:                   ctx,
			}
			engine.spanStore = NewSpanStore(nil, nil, "1337", nil)
			engine.spanStore.setHeimdallClient(client)
			engine.spanStore.heimdallStatus.Store(&ctypes.SyncInfo{CatchingUp: false})
			defer engine.spanStore.Close()

			target := &types.Header{Number: big.NewInt(100), ParentHash: common.Hash{0x01}}
			parents := []*types.Header{nil}
			if !tc.missingParent {
				parent := &types.Header{Number: big.NewInt(99)}
				target.ParentHash = parent.Hash()
				engine.signatures.Add(parent.Hash(), common.Address{})
				parents = []*types.Header{parent}
			}
			engine.signatures.Add(target.Hash(), common.Address{})
			require.Error(t, engine.performSpanCheck(nil, target, parents))
			select {
			case remaining := <-client.remaining:
				require.Greater(t, remaining, 15*time.Second)
				require.LessOrEqual(t, remaining, 16*time.Second)
			case <-time.After(time.Second):
				t.Fatal("latest-span request did not report its deadline")
			}
		})
	}
}
