package pprof

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/log"
)

func TestStartPProfServes(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := l.Addr().String()
	l.Close()

	StartPProf(addr)

	var resp *http.Response
	for i := 0; i < 50; i++ {
		resp, err = http.Get(fmt.Sprintf("http://%s/debug/pprof/", addr))
		if err == nil {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("index: got status %d", resp.StatusCode)
	}

	resp, err = http.Get(fmt.Sprintf("http://%s/debug/pprof/cmdline", addr))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cmdline: got status %d, want 404", resp.StatusCode)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func TestStartPProfWarnsAndLogsListenErrors(t *testing.T) {
	buf := new(syncBuffer)
	prev := log.Root()
	log.SetDefault(log.NewLogger(log.NewTerminalHandlerWithLevel(buf, log.LevelTrace, false)))
	t.Cleanup(func() { log.SetDefault(prev) })

	StartPProf("0.0.0.0:-1")

	if !strings.Contains(buf.String(), "non-loopback") {
		t.Fatalf("missing non-loopback warning: %s", buf.String())
	}

	for i := 0; i < 50 && !strings.Contains(buf.String(), "Failure in running pprof server"); i++ {
		time.Sleep(20 * time.Millisecond)
	}

	if !strings.Contains(buf.String(), "Failure in running pprof server") {
		t.Fatalf("missing listen error: %s", buf.String())
	}
}
