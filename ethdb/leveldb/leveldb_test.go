// Copyright 2019 The go-ethereum Authors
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

package leveldb

import (
	"context"
	"log/slog"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"

	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/dbtest"
	"github.com/ethereum/go-ethereum/log"
)

func TestLevelDB(t *testing.T) {
	t.Run("DatabaseSuite", func(t *testing.T) {
		dbtest.TestDatabaseSuite(t, func() ethdb.KeyValueStore {
			db, err := leveldb.Open(storage.NewMemStorage(), nil)
			if err != nil {
				t.Fatal(err)
			}

			return &Database{
				db: db,
			}
		})
	})
}

// openLogHandler passes on the record that NewCustom logs with the options
// goleveldb is opened with.
type openLogHandler struct{ opens chan slog.Record }

func (h openLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h openLogHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h openLogHandler) WithGroup(string) slog.Handler            { return h }

func (h openLogHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "Allocated cache and file handles" {
		select {
		case h.opens <- r.Clone():
		default:
		}
	}
	return nil
}

// captureOpenLogs routes the records that NewCustom logs on open into the
// returned channel until the test ends.
func captureOpenLogs(t *testing.T) <-chan slog.Record {
	t.Helper()

	opens := make(chan slog.Record, 1)
	previous := log.Root()
	log.SetDefault(log.NewLogger(openLogHandler{opens}))
	t.Cleanup(func() { log.SetDefault(previous) })
	return opens
}

// compactionOptions are the goleveldb compaction options as logged on open.
// goleveldb uses its default for a zero option.
type compactionOptions struct {
	tableSize, totalSize             int64
	tableMultiplier, totalMultiplier float64
}

func loggedCompactionOptions(r slog.Record) (o compactionOptions) {
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "compactionTableSize":
			o.tableSize = a.Value.Int64()
		case "compactionTableSizeMultiplier":
			o.tableMultiplier = a.Value.Float64()
		case "compactionTotalSize":
			o.totalSize = a.Value.Int64()
		case "compactionTotalSizeMultiplier":
			o.totalMultiplier = a.Value.Float64()
		}
		return true
	})
	return o
}

func TestNewWithConfigAppliesCompactionSettings(t *testing.T) {
	withConfig := func(config LevelDBConfig) func(string) (*Database, error) {
		return func(file string) (*Database, error) { return NewWithConfig(file, 0, 0, "", false, config) }
	}
	tests := []struct {
		name string
		open func(file string) (*Database, error)
		want compactionOptions
	}{
		{
			name: "New keeps the goleveldb defaults",
			open: func(file string) (*Database, error) { return New(file, 0, 0, "", false) },
		},
		{
			name: "sizes are in mebibytes",
			open: withConfig(LevelDBConfig{CompactionTableSize: 4, CompactionTotalSize: 20}),
			want: compactionOptions{tableSize: 4 * opt.MiB, totalSize: 20 * opt.MiB},
		},
		{
			name: "multipliers are applied as given",
			open: withConfig(LevelDBConfig{CompactionTableSizeMultiplier: 2, CompactionTotalSizeMultiplier: 5}),
			want: compactionOptions{tableMultiplier: 2, totalMultiplier: 5},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opens := captureOpenLogs(t)
			db, err := tt.open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			select {
			case r := <-opens:
				if got := loggedCompactionOptions(r); got != tt.want {
					t.Errorf("goleveldb opened with %+v, want %+v", got, tt.want)
				}
			default:
				t.Fatal("opening the database logged no options")
			}
		})
	}
}

func BenchmarkLevelDB(b *testing.B) {
	dbtest.BenchDatabaseSuite(b, func() ethdb.KeyValueStore {
		db, err := leveldb.Open(storage.NewMemStorage(), nil)
		if err != nil {
			b.Fatal(err)
		}

		return &Database{
			db: db,
		}
	})
}
