package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/rpc"
)

func TestDiscv4RPCHandlerScope(t *testing.T) {
	h := discv4RPCHandler(rpc.NewServer("", 0, 0))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/cmdline", nil))

	if strings.Contains(rec.Body.String(), os.Args[0]) {
		t.Fatalf("cmdline served through rpc handler: %s", rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"rpc_modules"}`))
	req.Header.Set("Content-Type", "application/json")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"result"`) {
		t.Fatalf("rpc request failed: %d %s", rec.Code, rec.Body.String())
	}
}
