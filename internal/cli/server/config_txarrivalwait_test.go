package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTxArrivalWaitConfig(t *testing.T) {
	const hclBase = "gpo {}\nminer {}\njsonrpc {\nhttp {}\nws {}\ntimeouts {}\n}\n"
	for _, tc := range []struct {
		name    string
		ext     string
		content string
		want    time.Duration
	}{
		{name: "hcl no p2p block", ext: ".hcl", content: hclBase, want: 500 * time.Millisecond},
		{name: "hcl empty p2p block", ext: ".hcl", content: hclBase + "p2p {}", want: 500 * time.Millisecond},
		{name: "hcl omitted", ext: ".hcl", content: hclBase + "p2p { maxpeers = 10 }", want: 500 * time.Millisecond},
		{name: "hcl explicit zero", ext: ".hcl", content: hclBase + "p2p { txarrivalwait = \"0s\" }", want: 0},
		{name: "hcl explicit value", ext: ".hcl", content: hclBase + "p2p { txarrivalwait = \"1s\" }", want: time.Second},
		{name: "toml omitted", ext: ".toml", content: "[p2p]\nmaxpeers = 10\n", want: 500 * time.Millisecond},
		{name: "toml explicit zero", ext: ".toml", content: "[p2p]\ntxarrivalwait = '0s'\n", want: 0},
		{name: "toml explicit value", ext: ".toml", content: "[p2p]\ntxarrivalwait = '1s'\n", want: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config"+tc.ext)
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := readConfigFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.P2P.TxArrivalWait != tc.want {
				t.Fatalf("TxArrivalWait = %v, want %v", cfg.P2P.TxArrivalWait, tc.want)
			}
		})
	}
}
