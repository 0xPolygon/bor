package cli

import (
	"testing"

	"github.com/mitchellh/cli"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/internal/cli/server"
)

func TestPeersStatusCommand_UnknownPeer(t *testing.T) {
	t.Parallel()

	// A node in developer mode does not connect to any peer.
	config := server.DefaultConfig()
	config.Developer.Enabled = true

	srv, err := server.CreateMockServer(config)
	require.NoError(t, err)

	defer server.CloseMockServer(srv)

	ui := cli.NewMockUi()
	command := &PeersStatusCommand{Meta2: &Meta2{UI: ui}}

	code := command.Run([]string{"--address", srv.GetGrpcAddr(), "0123abcd"})

	require.Equal(t, 1, code)
	require.Contains(t, ui.ErrorWriter.String(), `No connected peer matches "0123abcd"`)
	require.Empty(t, ui.OutputWriter.String())
}
