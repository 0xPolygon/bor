package p2p

import (
	"net"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/internal/testlog"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
)

type trimTestPeer struct {
	name            string
	static, trusted bool
}

type trimTestCase struct {
	name     string
	maxPeers int
	peers    []trimTestPeer // connected in this order
	change   func(srv *Server, nodes map[string]*enode.Node)
	wantMax  int
	want     []string // peers still connected after change
}

// Lowering MaxPeers, or revoking the trust that admitted a peer above it, must
// disconnect only the excess non-trusted peers, ordinary peers before static
// ones, and must keep static peers in the static set.
func TestServerDropExcessPeers(t *testing.T) {
	var (
		static  = trimTestPeer{name: "static", static: true}
		trusted = trimTestPeer{name: "trusted", trusted: true}
		both    = trimTestPeer{name: "static-trusted", static: true, trusted: true}
		a       = trimTestPeer{name: "a"}
		b       = trimTestPeer{name: "b"}
	)
	setMax := func(n int) func(*Server, map[string]*enode.Node) {
		return func(srv *Server, _ map[string]*enode.Node) { srv.SetMaxPeers(n) }
	}
	revoke := func(name string) func(*Server, map[string]*enode.Node) {
		return func(srv *Server, nodes map[string]*enode.Node) { srv.RemoveTrustedPeer(nodes[name]) }
	}
	tests := []trimTestCase{
		{"lower limit drops ordinary peers first", 3, []trimTestPeer{static, a, b}, setMax(1), 1, []string{"static"}},
		{"lower limit keeps static membership", 1, []trimTestPeer{static}, setMax(0), 0, nil},
		{"lower limit keeps trusted peers", 1, []trimTestPeer{a, trusted}, setMax(0), 0, []string{"trusted"}},
		{"limit not exceeded", 3, []trimTestPeer{static, a}, setMax(2), 2, []string{"static", "a"}},
		{"negative limit is ignored", 2, []trimTestPeer{static, a}, setMax(-1), 2, []string{"static", "a"}},
		{"revoked peer goes first", 2, []trimTestPeer{static, a, trusted}, revoke("trusted"), 2, []string{"static", "a"}},
		{"revoked peer within limit stays", 3, []trimTestPeer{a, trusted}, revoke("trusted"), 3, []string{"a", "trusted"}},
		{"revoked static peer outlasts ordinary peers", 1, []trimTestPeer{a, both}, revoke("static-trusted"), 1, []string{"static-trusted"}},
		{"revoked static peer goes before static peers", 1, []trimTestPeer{static, both}, revoke("static-trusted"), 1, []string{"static"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, nodes := startTrimTestServer(t, tt)
			tt.change(srv, nodes)
			checkTrimResult(t, srv, nodes, tt)
		})
	}
}

// startTrimTestServer starts a server that neither dials nor listens, and
// connects the peers of tt to it in order.
func startTrimTestServer(t *testing.T, tt trimTestCase) (*Server, map[string]*enode.Node) {
	t.Helper()
	var (
		nodes           = make(map[string]*enode.Node)
		static, trusted []*enode.Node
	)
	for _, p := range tt.peers {
		n := newNode(randomID(), "")
		nodes[p.name] = n
		if p.static {
			static = append(static, n)
		}
		if p.trusted {
			trusted = append(trusted, n)
		}
	}
	srv := &Server{Config: Config{
		PrivateKey:   newkey(),
		MaxPeers:     tt.maxPeers,
		NoDial:       true,
		NoDiscovery:  true,
		StaticNodes:  static,
		TrustedNodes: trusted,
		Logger:       testlog.Logger(t, log.LvlTrace),
	}}
	if err := srv.Start(); err != nil {
		t.Fatalf("could not start: %v", err)
	}
	t.Cleanup(srv.Stop)
	for _, p := range tt.peers {
		connectTrimTestPeer(t, srv, nodes[p.name].ID())
	}
	return srv, nodes
}

// connectTrimTestPeer passes an inbound connection from id through both
// handshake checkpoints, as setupConn does.
func connectTrimTestPeer(t *testing.T, srv *Server, id enode.ID) {
	t.Helper()
	fd, _ := net.Pipe()
	c := &conn{
		fd:        fd,
		transport: newTestTransport(&newkey().PublicKey, fd, nil),
		flags:     inboundConn,
		node:      enode.SignNull(new(enr.Record), id),
		cont:      make(chan error),
	}
	for _, stage := range []chan *conn{srv.checkpointPostHandshake, srv.checkpointAddPeer} {
		if err := srv.checkpoint(c, stage); err != nil {
			t.Fatalf("could not connect %v: %v", id, err)
		}
	}
}

// checkTrimResult checks which peers are still connected, and that every
// static peer is still in the server's and the dialer's static sets.
func checkTrimResult(t *testing.T, srv *Server, nodes map[string]*enode.Node, tt trimTestCase) {
	t.Helper()
	connected := connectedTrimTestPeers(srv, nodes)
	// The static sets belong to the run loop and the dialer, so they are read
	// after both have exited.
	srv.Stop()
	for _, p := range tt.peers {
		if want := slices.Contains(tt.want, p.name); connected[p.name] != want {
			t.Errorf("peer %s: connected = %v, want %v", p.name, connected[p.name], want)
		}
		id := nodes[p.name].ID()
		member := srv.staticNodes[id] && srv.dialsched.static[id] != nil
		if p.static && !member {
			t.Errorf("peer %s lost its static membership", p.name)
		}
	}
	if got := srv.GetMaxPeers(); got != tt.wantMax {
		t.Errorf("MaxPeers = %d, want %d", got, tt.wantMax)
	}
}

func connectedTrimTestPeers(srv *Server, nodes map[string]*enode.Node) map[string]bool {
	connected := make(map[string]bool)
	srv.doPeerOp(func(peers map[enode.ID]*Peer) {
		for name, n := range nodes {
			connected[name] = peers[n.ID()] != nil
		}
	})
	return connected
}
