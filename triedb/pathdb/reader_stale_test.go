package pathdb

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
)

// TestNodeReaderFlattenedPastState is a regression test for a long-lived
// NodeReader (e.g. a trace) opened on the disk layer state S while block
// import flattens newer diff layers into a new base. Reading a node through
// the stale reader must report errSnapshotStale instead of serving a node of
// the newer base (which failed the hash check with "unexpected node"), and the
// same state must remain readable through the historical reader.
func TestNodeReaderFlattenedPastState(t *testing.T) {
	// Not parallel: mutates the package-level maxDiffLayers.
	maxDiffLayers = 4
	t.Cleanup(func() { maxDiffLayers = 128 })

	env := newTester(t, &testerConfig{layers: 8, enableIndex: true})
	t.Cleanup(env.release)

	state := env.db.tree.bottom().rootHash()
	nr, err := env.db.NodeReader(state)
	require.NoError(t, err)

	// Sanity: the account trie root node is served while S is the disk layer.
	_, err = nr.Node(common.Hash{}, nil, state)
	require.NoError(t, err)

	env.extend(maxDiffLayers + 2)
	require.NotEqual(t, state, env.db.tree.bottom().rootHash())

	_, err = nr.Node(common.Hash{}, nil, state)
	require.ErrorIs(t, err, errSnapshotStale)
	require.NotContains(t, err.Error(), "unexpected node")

	waitIndexing(env.db)
	hr, err := env.db.HistoricReader(state)
	require.NoError(t, err)
	require.NotEmpty(t, env.snapAccounts[state])
	for addrHash, want := range env.snapAccounts[state] {
		got, err := hr.AccountRLP(env.accountPreimage(addrHash))
		require.NoError(t, err)
		require.Equal(t, want, got, "account %x", addrHash)
	}
}

// TestNodeFallbackAncestorCheck covers the ancestry gate of nodeFallback
// against a real layer tree: the base disk layer serves the node only when it
// is the reader's state or an ancestor of it.
func TestNodeFallbackAncestorCheck(t *testing.T) {
	// Not parallel: mutates the package-level maxDiffLayers.
	maxDiffLayers = 4
	t.Cleanup(func() { maxDiffLayers = 128 })

	env := newTester(t, &testerConfig{layers: 8})
	t.Cleanup(env.release)

	base := env.db.tree.bottom().rootHash()
	stale := &readerTestLayer{
		nodeFn: func(common.Hash, []byte, int) ([]byte, common.Hash, *nodeLoc, error) {
			return nil, common.Hash{}, nil, errSnapshotStale
		},
	}
	tests := []struct {
		name    string
		state   common.Hash
		wantErr error
	}{
		{name: "state is base", state: base},
		{name: "state descends from base", state: env.lastHash()},
		{name: "state not related to base", state: common.HexToHash("0xdead"), wantErr: errSnapshotStale},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := &reader{db: env.db, layer: stale, state: test.state}
			// Request the base's account trie root node: the walk hits the
			// stale stub and must resolve through nodeFallback.
			blob, err := r.nodeWalk(common.Hash{}, nil, base)
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				require.Nil(t, blob)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, blob)
		})
	}
}
