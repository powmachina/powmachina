package explorer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The rich list costs the node the same however many people look at it.
func TestRichListIsBuiltOnceForEverybody(t *testing.T) {
	node, calls := countingNode(t, map[string]any{
		"getcredits": map[string]any{"count": 1, "credits": []any{map[string]any{"address": "rpowm1qbig", "amount_cogs": 5}}},
	})
	defer node.Close()
	h := newTestServer(t, node)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if w := get(t, h, "/explorer/richlist"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "rpowm1qbig") {
				t.Errorf("status %d", w.Code)
			}
		})
	}
	wg.Wait()
	for _, m := range []string{"getrichlist", "getcredits", "getaddress"} {
		if n := calls(m); n != 1 {
			t.Errorf("%s was called %d times for 10 visitors", m, n)
		}
	}
}

// A visitor who leaves does not take the answer away from the others, a failure is answered to
// everybody waiting at once and forgotten soon, and a build that dies does not hang the rest.
func TestSharedAnswer(t *testing.T) {
	var c shared[int]
	var builds atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	slow := func(ctx context.Context) (int, error) {
		builds.Add(1)
		close(started)
		<-release
		return 7, ctx.Err()
	}
	leaving, leave := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = c.get(leaving, time.Minute, time.Minute, slow) })
	<-started
	leave()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.get(gone, time.Minute, time.Minute, slow); !errors.Is(err, context.Canceled) {
		t.Fatalf("a visitor who left still waits: %v", err)
	}
	for range 5 {
		wg.Go(func() {
			if v, err := c.get(context.Background(), time.Minute, time.Minute, slow); v != 7 || err != nil {
				t.Errorf("%d, %v", v, err)
			}
		})
	}
	close(release)
	wg.Wait()
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d builds", n)
	}

	var failing shared[int]
	bad := func(context.Context) (int, error) { builds.Add(1); return 0, errors.New("down") }
	builds.Store(0)
	for range 5 {
		if _, err := failing.get(context.Background(), time.Minute, time.Minute, bad); err == nil {
			t.Fatal("no error")
		}
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("a failure was built %d times in a row", n)
	}
	if left := time.Until(failing.until); left > failedFor {
		t.Fatalf("a failure is kept for %v", left)
	}

	var dying shared[int]
	func() {
		defer func() { _ = recover() }()
		_, _ = dying.get(context.Background(), time.Minute, time.Minute, func(context.Context) (int, error) { panic("x") })
	}()
	if _, err := dying.get(context.Background(), time.Minute, time.Minute, bad); !errors.Is(err, errBuild) {
		t.Fatalf("after a build that died: %v", err)
	}
}

// stuckWriter is a visitor that asks and never reads.
type stuckWriter struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *stuckWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.writing) })
	<-w.release
	return len(b), nil
}

func TestAVisitorThatDoesNotReadHoldsNobodyUp(t *testing.T) {
	node := fakeNode(t, map[string]any{"getsharepool": map[string]any{"takes_shares": true}})
	defer node.Close()
	h := newTestServer(t, node)
	w := &stuckWriter{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), release: make(chan struct{})}
	defer close(w.release)
	go h.ServeHTTP(w, httptest.NewRequest("GET", "/explorer/api/sharepool/miners", nil))
	<-w.writing
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/explorer/api/sharepool", nil))
		done <- rec.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the live answer waits for a visitor that does not read")
	}
}

// The address page links to older history when the node says there is some, whatever the number of rows.
func TestAddressPagingFollowsTheNode(t *testing.T) {
	addr := func(next any) map[string]any {
		return map[string]any{"address": "rpowm1qtest", "tx_count": 400, "next_before": next,
			"txs": []any{map[string]any{"txid": strings.Repeat("f", 64), "height": 24, "direction": "in"}}}
	}
	for _, c := range []struct {
		next any
		want bool
	}{{17, true}, {0, false}} {
		node := fakeNode(t, map[string]any{"getaddress": addr(c.next)})
		body := get(t, newTestServer(t, node), "/explorer/address/rpowm1qtest").Body.String()
		if got := strings.Contains(body, "?before=17"); got != c.want {
			t.Errorf("next_before %v: an older link %v, want %v", c.next, got, c.want)
		}
		node.Close()
	}
}
