// Copyright 2026 The go-ethereum Authors
// This file is part of go-ethereum.
//
// go-ethereum is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// go-ethereum is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with go-ethereum. If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A config dumped before the PIP-15 conditional transaction fields were
// removed from legacypool.Config must still load.
func TestLoadConfigRemovedConditionalTxPoolFields(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.toml")
	content := "[Eth.TxPool]\nConditionalTxs = false\nConditionalLifetime = 300000000000\nConditionalSlots = 10000\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfg gethConfig
	if err := loadConfig(path, &cfg); err != nil {
		t.Fatalf("loading a config with removed fields: %v", err)
	}
	if err := os.WriteFile(path, []byte("[Eth.TxPool]\nNotAField = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadConfig(path, &cfg); err == nil {
		t.Fatal("unknown fields must still be rejected")
	}
}
