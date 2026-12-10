// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package eth

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/opt"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
)

// leveldbOpenLogCapture collects the options that LevelDB logs when it opens a
// database, together with the database path carried by the logger.
type leveldbOpenLogCapture struct {
	attrs []slog.Attr
	opens chan map[string]any
}

func (h *leveldbOpenLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *leveldbOpenLogCapture) WithGroup(string) slog.Handler            { return h }

func (h *leveldbOpenLogCapture) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &leveldbOpenLogCapture{attrs: append(slices.Clip(h.attrs), attrs...), opens: h.opens}
}

func (h *leveldbOpenLogCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "Allocated cache and file handles" {
		return nil
	}
	fields := make(map[string]any)
	for _, a := range h.attrs {
		fields[a.Key] = a.Value.Any()
	}
	r.Attrs(func(a slog.Attr) bool {
		fields[a.Key] = a.Value.Any()
		return true
	})
	select {
	case h.opens <- fields:
	default:
	}
	return nil
}

// TestNewAppliesLevelDBCompactionSettings verifies that the LevelDB compaction
// settings in the eth config reach goleveldb when New opens the chain database.
func TestNewAppliesLevelDBCompactionSettings(t *testing.T) {
	opens := make(chan map[string]any, 8)
	previous := log.Root()
	log.SetDefault(log.NewLogger(&leveldbOpenLogCapture{opens: opens}))
	t.Cleanup(func() { log.SetDefault(previous) })

	stack, err := node.New(&node.Config{DataDir: t.TempDir(), DBEngine: rawdb.DBLeveldb, P2P: p2p.Config{NoDiscovery: true}})
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := stack.Close(); err != nil {
			t.Error(err)
		}
	})
	config := ethconfig.Defaults
	config.Genesis = loadBorTestGenesis(t)
	config.WithoutHeimdall = true
	config.LevelDbCompactionTableSize = 4
	config.LevelDbCompactionTableSizeMultiplier = 2
	config.LevelDbCompactionTotalSize = 20
	config.LevelDbCompactionTotalSizeMultiplier = 5
	_, err = New(stack, &config)
	require.NoError(t, err)
	require.NoError(t, stack.Start())

	chaindata := stack.ResolvePath("chaindata")
	for {
		select {
		case got := <-opens:
			if got["database"] != chaindata {
				continue
			}
			require.Equal(t, int64(4*opt.MiB), got["compactionTableSize"])
			require.Equal(t, 2.0, got["compactionTableSizeMultiplier"])
			require.Equal(t, int64(20*opt.MiB), got["compactionTotalSize"])
			require.Equal(t, 5.0, got["compactionTotalSizeMultiplier"])
			return
		default:
			t.Fatalf("no LevelDB options were logged for %s", chaindata)
		}
	}
}
