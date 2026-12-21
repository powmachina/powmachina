package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"powmachina/internal/blocksync"
	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/rpc"
)

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	body, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, string(body)
}

// The profiler is on the metrics listener and nowhere else: not on RPC, not on the block mirror,
// and not on http.DefaultServeMux by way of a server with no handler of its own.
func TestPprofOnlyOnMetrics(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()

	if code, body := get(t, node.metricsHandler(), "/debug/pprof/"); code != http.StatusOK || !strings.Contains(body, "goroutine") {
		t.Fatalf("/debug/pprof/ on the metrics listener: %d", code)
	}
	if code, body := get(t, node.metricsHandler(), "/debug/pprof/goroutine?debug=1"); code != http.StatusOK || !strings.Contains(body, "goroutine profile") {
		t.Fatalf("a goroutine profile on the metrics listener: %d", code)
	}
	others := map[string]http.Handler{
		"rpc":          rpc.NewServer(node, "").HTTPServer("127.0.0.1:0").Handler,
		"block mirror": blocksync.LimitedHandler(node.store, 1, 0),
	}
	for name, h := range others {
		if h == nil {
			t.Fatalf("%s serves http.DefaultServeMux", name)
		}
		for _, path := range []string{"/debug/pprof/", "/debug/pprof/goroutine?debug=1", "/debug/pprof/cmdline"} {
			if code, body := get(t, h, path); code == http.StatusOK && (strings.Contains(body, "goroutine") || strings.Contains(body, "powmachinad")) {
				t.Fatalf("%s answers %s with the profiler", name, path)
			}
		}
	}
}

// The stratum submit times reach /metrics as a histogram.
func TestStratumSubmitHistogram(t *testing.T) {
	node := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer node.Close()
	node.stats.submitted(3 * time.Millisecond)
	node.stats.submitted(2 * time.Second)
	m := node.metrics(time.Now())
	for _, want := range []string{
		"# TYPE powm_stratum_submit_seconds histogram",
		`powm_stratum_submit_seconds_bucket{le="0.005"} 1`,
		`powm_stratum_submit_seconds_bucket{le="2.5"} 2`,
		"powm_stratum_submit_seconds_count 2",
	} {
		if !strings.Contains(m, want) {
			t.Fatalf("/metrics lacks %q", want)
		}
	}
}
