package exp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/metrics"
)

func TestExpHandlerOmitsCmdline(t *testing.T) {
	rec := httptest.NewRecorder()
	ExpHandler(metrics.NewRegistry()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d", rec.Code)
	}

	if strings.Contains(rec.Body.String(), `"cmdline"`) {
		t.Fatalf("metrics output contains cmdline: %s", rec.Body.String())
	}

	if !strings.Contains(rec.Body.String(), `"memstats"`) {
		t.Fatalf("metrics output lacks other expvars: %s", rec.Body.String())
	}
}
