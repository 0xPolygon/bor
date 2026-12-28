package debug

import (
	"bytes"
	"encoding/json"
	"expvar"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/log"
)

func TestPProfHandlerEndpoints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path        string
		withMetrics bool
		want        int
	}{
		{"/debug/pprof/", false, http.StatusOK},
		{"/debug/pprof/heap?debug=1", false, http.StatusOK},
		{"/debug/pprof/goroutine?debug=1", false, http.StatusOK},
		{"/debug/pprof/symbol", false, http.StatusOK},
		{"/debug/pprof/profile?seconds=1", false, http.StatusOK},
		{"/debug/pprof/trace?seconds=1", false, http.StatusOK},
		{"/debug/pprof/cmdline", false, http.StatusNotFound},
		{"/debug/pprof/cmdline", true, http.StatusNotFound},
		{"/debug/vars", false, http.StatusOK},
		{"/debug/metrics", false, http.StatusNotFound},
		{"/debug/metrics", true, http.StatusOK},
		{"/debug/metrics/prometheus", true, http.StatusOK},
	}

	for _, tt := range tests {
		h := PProfHandler(tt.withMetrics)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))

		if rec.Code != tt.want {
			t.Errorf("%s (metrics=%v): got status %d, want %d", tt.path, tt.withMetrics, rec.Code, tt.want)
		}
	}
}

func TestIsLoopbackAddress(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"127.0.0.1:6060": true,
		"localhost:6060": true,
		"[::1]:6060":     true,
		"0.0.0.0:6060":   false,
		":6060":          false,
		"[::]:6060":      false,
		"10.0.0.5:6060":  false,
		"not-an-address": false,
	}

	for addr, want := range tests {
		if got := IsLoopbackAddress(addr); got != want {
			t.Errorf("IsLoopbackAddress(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestStartPProfServes(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := l.Addr().String()
	l.Close()

	StartPProf(addr, false)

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

func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()

	buf := new(syncBuffer)
	prev := log.Root()
	log.SetDefault(log.NewLogger(log.NewTerminalHandlerWithLevel(buf, log.LevelTrace, false)))
	t.Cleanup(func() { log.SetDefault(prev) })

	return buf
}

func waitForLog(buf *syncBuffer, substr string) bool {
	for i := 0; i < 50; i++ {
		if strings.Contains(buf.String(), substr) {
			return true
		}

		time.Sleep(20 * time.Millisecond)
	}

	return false
}

func TestWarnIfNonLoopback(t *testing.T) {
	buf := captureLogs(t)

	WarnIfNonLoopback("127.0.0.1:6060")
	if strings.Contains(buf.String(), "non-loopback") {
		t.Fatalf("unexpected warning for a loopback address: %s", buf.String())
	}

	WarnIfNonLoopback("0.0.0.0:6060")
	if !strings.Contains(buf.String(), "non-loopback") {
		t.Fatalf("missing warning for a non-loopback address: %s", buf.String())
	}
}

func TestStartPProfWarnsAndLogsListenErrors(t *testing.T) {
	buf := captureLogs(t)

	StartPProf("0.0.0.0:-1", false)

	if !strings.Contains(buf.String(), "non-loopback") {
		t.Fatalf("missing non-loopback warning: %s", buf.String())
	}
	if !waitForLog(buf, "Failure in running pprof server") {
		t.Fatalf("missing listen error: %s", buf.String())
	}
}

func TestExpvarHandlerOmitsCmdline(t *testing.T) {
	t.Parallel()

	v, ok := expvar.Get("pprof_test_var").(*expvar.Int)
	if !ok {
		v = expvar.NewInt("pprof_test_var")
	}
	v.Set(7)

	rec := httptest.NewRecorder()
	PProfHandler(false).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/vars", nil))

	var vars map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &vars); err != nil {
		t.Fatalf("invalid expvar JSON: %v\n%s", err, rec.Body.String())
	}
	if _, ok := vars["cmdline"]; ok {
		t.Fatal("cmdline is exposed on /debug/vars")
	}
	if _, ok := vars["memstats"]; !ok {
		t.Fatal("memstats missing from /debug/vars")
	}
	if string(vars["pprof_test_var"]) != "7" {
		t.Fatalf("pprof_test_var = %s, want 7", vars["pprof_test_var"])
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type %q", ct)
	}
}
