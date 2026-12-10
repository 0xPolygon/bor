package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/internal/cli/flagset"
	"github.com/ethereum/go-ethereum/internal/cli/server/proto"
	"github.com/ethereum/go-ethereum/rpc"
)

// DebugBlockCommand is the command to group the peers commands
type DebugBlockCommand struct {
	*Meta2

	output string
}

func (c *DebugBlockCommand) MarkDown() string {
	items := []string{
		"# Debug trace",
		"The ```bor debug block <number>``` command will create an archive containing traces of a bor block.",
		c.Flags().MarkDown(),
	}

	return strings.Join(items, "\n\n")
}

// Help implements the cli.Command interface
func (c *DebugBlockCommand) Help() string {
	return `Usage: bor debug block <number>

  This command is used get traces of a bor block`
}

func (c *DebugBlockCommand) Flags() *flagset.Flagset {
	flags := c.NewFlagSet("trace")

	flags.StringFlag(&flagset.StringFlag{
		Name:  "output",
		Value: &c.output,
		Usage: "Output directory",
	})

	return flags
}

// Synopsis implements the cli.Command interface
func (c *DebugBlockCommand) Synopsis() string {
	return "Get trace of a bor block"
}

// parseArgs parses the flags and returns the number of the block to trace,
// which may come before, between or after the flags. Without a number, the
// latest block is traced.
func (c *DebugBlockCommand) parseArgs(args []string) (int64, error) {
	flags := c.Flags()

	var positional []string

	for {
		if err := flags.Parse(args); err != nil {
			return 0, err
		}

		// The flag parser stops at the first non-flag argument, so set it
		// aside and parse the flags that follow it.
		args = flags.Args()
		if len(args) == 0 {
			break
		}

		positional = append(positional, args[0])
		args = args[1:]
	}

	switch len(positional) {
	case 0:
		return int64(rpc.LatestBlockNumber), nil
	case 1:
		number, err := strconv.ParseInt(positional[0], 10, 64)
		if err != nil || number < 0 {
			return 0, fmt.Errorf("invalid block number %q", positional[0])
		}

		return number, nil
	default:
		return 0, fmt.Errorf("expected a single block number, got %q", positional)
	}
}

// Run implements the cli.Command interface
func (c *DebugBlockCommand) Run(args []string) int {
	number, err := c.parseArgs(args)
	if err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	borClt, err := c.BorConn()
	if err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	dEnv := &debugEnv{
		output: c.output,
		prefix: "bor-block-trace-",
	}
	if err := dEnv.init(); err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	c.UI.Output("Starting block tracer...")
	c.UI.Output("")

	// send the request and receive a grpc stream of debug block responses
	stream, err := borClt.DebugBlock(context.Background(), &proto.DebugBlockRequest{Number: number})
	if err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	if err := dEnv.writeFromStream("block.json", stream); err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	if err := dEnv.finish(); err != nil {
		c.UI.Error(err.Error())
		return 1
	}

	if c.output != "" {
		c.UI.Output(fmt.Sprintf("Created debug directory: %s", dEnv.dst))
	} else {
		c.UI.Output(fmt.Sprintf("Created block trace archive: %s", dEnv.tarName()))
	}

	return 0
}
