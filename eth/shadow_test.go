package eth

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
)

func TestLoadShadowOperators(t *testing.T) {
	dir := t.TempDir()

	good := filepath.Join(dir, "ops.txt")
	if err := os.WriteFile(good, []byte("# operators\n0x00000000000000000000000000000000000000a1\n\n0x00000000000000000000000000000000000000a2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ops, err := loadShadowOperators(good)
	if err != nil || len(ops) != 2 || ops[1] != common.HexToAddress("0xa2") {
		t.Fatalf("ops %v err %v", ops, err)
	}

	bad := filepath.Join(dir, "bad.txt")
	if err := os.WriteFile(bad, []byte("not-an-address\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadShadowOperators(bad); err == nil {
		t.Fatal("bad address accepted")
	}

	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, []byte("# nothing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadShadowOperators(empty); err == nil {
		t.Fatal("empty file accepted")
	}
}

func TestShadowStatsRingAndSigners(t *testing.T) {
	n := &shadowNode{table: vm.NewShadowEcrecoverTable()}
	api := &ShadowAPI{n: n}

	for i := 0; i < shadowStatsKeep+10; i++ {
		n.record(ShadowRecord{Number: uint64(i)})
	}
	if all := api.Stats(0); len(all) != shadowStatsKeep || all[0].Number != 10 {
		t.Fatalf("ring kept %d, first %d", len(all), all[0].Number)
	}
	if last := api.Stats(3); len(last) != 3 || last[2].Number != uint64(shadowStatsKeep+9) {
		t.Fatalf("last 3 = %v", last)
	}

	if got := api.RegisterSigners([]ShadowSigner{{Digest: common.Hash{1}, Address: common.Address{2}}}); got != 1 {
		t.Fatalf("registered %d", got)
	}

	if _, err := api.SubmitTransactions(nil); err == nil {
		t.Fatal("importer must refuse submissions")
	}
}

func TestSetupShadowOffAndBadRole(t *testing.T) {
	if n, err := setupShadow(nil, ethconfig.ShadowConfig{}); n != nil || err != nil {
		t.Fatal("empty role must be off")
	}
	if _, err := setupShadow(nil, ethconfig.ShadowConfig{Role: "validator"}); err == nil {
		t.Fatal("unknown role accepted")
	}
}
