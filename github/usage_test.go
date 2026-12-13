package github

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

func total(s UsageSnapshot, pred func(UsageEntry) bool) int64 {
	var n int64
	for _, e := range s.Entries {
		if pred(e) {
			n += e.Requests
		}
	}
	return n
}

func TestUsageRecorder_RollingWindow(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)}
	r := NewUsageRecorder(clk.now)
	r.Record(UsageREST, "GET /a", "s", OutcomeOK, -1)
	clk.advance(51 * time.Minute)
	r.Record(UsageREST, "GET /b", "s", OutcomeOK, -1)
	clk.advance(10 * time.Minute) // first sample is now 61 minutes old, second 10
	snap := r.Snapshot()
	if got := total(snap, func(e UsageEntry) bool { return e.Operation == "GET /a" }); got != 0 {
		t.Fatalf("61-minute-old request still counted: %d", got)
	}
	if got := total(snap, func(e UsageEntry) bool { return e.Operation == "GET /b" }); got != 1 {
		t.Fatalf("10-minute-old request lost: %d", got)
	}
	if snap.Observed != 61*time.Minute && snap.Observed != UsageWindow {
		t.Fatalf("observed = %v", snap.Observed)
	}
	// A bucket reused an hour later starts empty.
	clk.advance(50 * time.Minute)
	r.Record(UsageREST, "GET /c", "s", OutcomeOK, -1)
	if got := total(r.Snapshot(), func(UsageEntry) bool { return true }); got != 1 {
		t.Fatalf("stale bucket leaked into the window: %d", got)
	}
}

func TestUsageRecorder_ObservedShortAfterStart(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)}
	r := NewUsageRecorder(clk.now)
	clk.advance(90 * time.Second)
	if got := r.Snapshot().Observed; got != 90*time.Second {
		t.Fatalf("observed = %v, want 90s", got)
	}
}

func TestUsageRecorder_Concurrent(t *testing.T) {
	r := NewUsageRecorder(nil)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				r.Record(UsageREST, "GET /x", "s", OutcomeOK, -1)
			}
		}()
	}
	wg.Wait()
	if got := total(r.Snapshot(), func(UsageEntry) bool { return true }); got != 16*500 {
		t.Fatalf("lost updates: %d", got)
	}
}

func TestUsageRecorder_BoundedScopesAndOps(t *testing.T) {
	r := NewUsageRecorder(nil)
	for i := 0; i < usageMaxScopes+50; i++ {
		r.Record(UsageREST, "GET /x", "scope-"+string(rune('a'+i%26))+time.Duration(i).String(), OutcomeOK, -1)
	}
	scopes := map[string]bool{}
	for _, e := range r.Snapshot().Entries {
		scopes[e.Scope] = true
	}
	if len(scopes) > usageMaxScopes+1 {
		t.Fatalf("scope keys unbounded: %d", len(scopes))
	}
}

func TestUsageRecorder_NilIsInert(t *testing.T) {
	var r *UsageRecorder
	r.Record(UsageREST, "x", "", OutcomeOK, -1)
	if len(r.Snapshot().Entries) != 0 {
		t.Fatal("nil recorder returned entries")
	}
}

func newUsageClient(t *testing.T, h http.HandlerFunc) (*Client, *UsageRecorder) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClientWithBaseURL("tok", srv.URL)
	return c, c.EnableUsageAccounting(nil)
}

func entryFor(s UsageSnapshot, op string, outcome UsageOutcome) (UsageEntry, bool) {
	var out UsageEntry
	found := false
	for _, e := range s.Entries {
		if e.Operation == op && e.Outcome == outcome {
			out.Requests += e.Requests
			out.Operation, out.Outcome, out.Scope, out.API = e.Operation, e.Outcome, e.Scope, e.API
			found = true
		}
	}
	return out, found
}

func TestUsage_RESTRoutesAndOutcomes(t *testing.T) {
	c, rec := newUsageClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/o/r/issues/1":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/repos/o/r/issues/2":
			w.WriteHeader(304)
		case r.URL.Path == "/repos/o/r/issues/3":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		case r.URL.Path == "/repos/o/r/issues/4":
			w.WriteHeader(429)
		case r.URL.Path == "/repos/o/r/issues/5":
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible"}`))
		default:
			w.WriteHeader(500)
		}
	})
	for i := 1; i <= 6; i++ {
		_, _, _ = c.do("GET", c.baseURL+"/repos/o/r/issues/"+string(rune('0'+i))+"?page=3", nil)
	}
	snap := rec.Snapshot()
	op := "GET /repos/{o}/{r}/issues/{n}"
	for outcome, want := range map[UsageOutcome]int64{OutcomeOK: 1, OutcomeNotModified: 1, OutcomeRateLimited: 2, OutcomeError: 2} {
		e, ok := entryFor(snap, op, outcome)
		if !ok || e.Requests != want {
			t.Errorf("outcome %s: got %d (found=%v), want %d", outcome, e.Requests, ok, want)
		}
		if e.API != UsageREST {
			t.Errorf("api = %s", e.API)
		}
	}
	for _, e := range snap.Entries {
		if e.Scope != UnattributedScope {
			t.Errorf("unscoped client attributed to %q", e.Scope)
		}
	}
}

func TestUsage_TransportErrorCountsAsError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := NewClientWithBaseURL("tok", url)
	rec := c.EnableUsageAccounting(nil)
	if _, _, err := c.do("GET", url+"/repos/o/r/issues/1", nil); err == nil {
		t.Fatal("want transport error")
	}
	if e, ok := entryFor(rec.Snapshot(), "GET /repos/{o}/{r}/issues/{n}", OutcomeError); !ok || e.Requests != 1 {
		t.Fatalf("transport error not counted once: %+v", e)
	}
}

func TestUsage_GHESBasePrefixStripped(t *testing.T) {
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.Path
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := NewClientWithBaseURL("tok", srv.URL+"/api/v3")
	rec := c.EnableUsageAccounting(nil)
	_, _, _ = c.do("GET", c.baseURL+"/repos/o/r/issues/1", nil)
	if seen != "/api/v3/repos/o/r/issues/1" {
		t.Fatalf("request path changed: %s", seen)
	}
	if _, ok := entryFor(rec.Snapshot(), "GET /repos/{o}/{r}/issues/{n}", OutcomeOK); !ok {
		t.Fatalf("GHES prefix leaked into key: %+v", rec.Snapshot().Entries)
	}
}

func TestUsage_ConditionalHitIs304(t *testing.T) {
	var n int
	c, rec := newUsageClient(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		if r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(`{"a":1}`))
	})
	c.EnableConditionalRequests()
	var out map[string]any
	for i := 0; i < 2; i++ {
		if err := condGetJSON(c, c.baseURL+"/repos/o/r/pulls/9", &out); err != nil {
			t.Fatal(err)
		}
	}
	snap := rec.Snapshot()
	if e, _ := entryFor(snap, "GET /repos/{o}/{r}/pulls/{n}", OutcomeNotModified); e.Requests != 1 {
		t.Fatalf("304 not counted: %+v", snap.Entries)
	}
	if e, _ := entryFor(snap, "GET /repos/{o}/{r}/pulls/{n}", OutcomeOK); e.Requests != 1 {
		t.Fatalf("200 not counted: %+v", snap.Entries)
	}
}

func TestUsage_GraphQLNameAndCost(t *testing.T) {
	var bodies []string
	c, rec := newUsageClient(t, func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		nn, _ := r.Body.Read(buf)
		bodies = append(bodies, string(buf[:nn]))
		switch r.URL.Query().Get("case") {
		default:
		}
		switch len(bodies) {
		case 1:
			_, _ = w.Write([]byte(`{"data":{"x":1,"rateLimit":{"cost":7}}}`))
		case 2:
			_, _ = w.Write([]byte(`{"data":{"x":1}}`))
		case 3:
			_, _ = w.Write([]byte(`{"data":{"rateLimit":{"cost":"abc"}}}`))
		case 4:
			w.WriteHeader(502)
		}
	})
	var res map[string]any
	_ = c.graphqlRequest("OpA", "query { x }", nil, &res)
	_ = c.graphqlRequest("OpA", "query { x }", nil, &res)
	_ = c.graphqlRequest("OpB", "query { x }", nil, &res)
	_ = c.graphqlRequest("", "query { x }", nil, &res)
	snap := rec.Snapshot()
	var a UsageEntry
	for _, e := range snap.Entries {
		if e.API == UsageGraphQL && e.Operation == "OpA" && e.Outcome == OutcomeOK {
			a = e
		}
	}
	if a.Requests != 2 || a.CostSum != 7 || a.CostKnown != 1 || a.CostUnknown != 1 {
		t.Fatalf("OpA = %+v", a)
	}
	if b, _ := entryFor(snap, "OpB", OutcomeOK); b.Requests != 1 {
		t.Fatalf("OpB: %+v", snap.Entries)
	}
	for _, e := range snap.Entries {
		if e.Operation == "OpB" && (e.CostKnown != 0 || e.CostUnknown != 1) {
			t.Fatalf("malformed cost must be unknown: %+v", e)
		}
	}
	if e, _ := entryFor(snap, UnknownGraphQLOp, OutcomeError); e.Requests != 1 {
		t.Fatalf("anonymous op / 502 not counted: %+v", snap.Entries)
	}
	for _, b := range bodies {
		if containsAny(b, "OpA", "OpB", "operationName") {
			t.Fatalf("operation name leaked into the wire body: %s", b)
		}
	}
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		for i := 0; i+len(x) <= len(s); i++ {
			if s[i:i+len(x)] == x {
				return true
			}
		}
	}
	return false
}

func TestUsage_ScopedViewsAttributeAndShare(t *testing.T) {
	c, rec := newUsageClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{}`))
	})
	a, b := c.ScopedView("scanA"), c.ScopedView("scanB")
	if a.UsageRecorder() != rec || a.RequestStats() != c.RequestStats() {
		t.Fatal("view does not share core")
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _, _, _ = a.do("GET", c.baseURL+"/repos/o/r/issues/1", nil) }()
		go func() { defer wg.Done(); _, _, _ = b.do("GET", c.baseURL+"/repos/o/r/pulls/1", nil) }()
	}
	_, _, _ = c.do("GET", c.baseURL+"/meta", nil)
	wg.Wait()
	byScope := map[string]int64{}
	for _, e := range rec.Snapshot().Entries {
		byScope[e.Scope+"|"+e.Operation] += e.Requests
	}
	if byScope["scanA|GET /repos/{o}/{r}/issues/{n}"] != 20 || byScope["scanB|GET /repos/{o}/{r}/pulls/{n}"] != 20 || byScope[UnattributedScope+"|GET /meta"] != 1 {
		t.Fatalf("cross-attribution: %v", byScope)
	}
	if got := c.RequestStats().Total; got != 41 {
		t.Fatalf("RequestStats.Total = %d, want 41", got)
	}
}

func TestUsage_NoRecorderChangesNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := NewClientWithBaseURL("tok", srv.URL)
	if c.UsageRecorder() != nil {
		t.Fatal("recorder must be opt-in")
	}
	if _, _, err := c.do("GET", srv.URL+"/meta", nil); err != nil {
		t.Fatal(err)
	}
	if c.RequestStats().Total != 1 {
		t.Fatal("RequestStats must keep counting")
	}
}

func TestScopeContext(t *testing.T) {
	if ScopeFrom(nil) != "" || ScopeFrom(WithScope(nil, "x")) != "x" { //nolint
		t.Fatal("scope context round trip")
	}
}

// R4 (#2670): each per-poll GraphQL query selects rateLimit { cost } and the
// accounting records the cost instead of "unknown".
func TestUsage_PerPollQueriesReportGraphQLCost(t *testing.T) {
	cases := []struct {
		op   string
		body string
		call func(c *Client) error
	}{
		{"FetchProjectUpdatedAt", `{"data":{"node":{"updatedAt":"2026-10-05T10:00:00Z"},"rateLimit":{"cost":1}}}`,
			func(c *Client) error { _, err := c.FetchProjectUpdatedAt("PVT_1"); return err }},
		{"FetchProjectItemStatus", `{"data":{"node":{"fieldValueByName":{"name":"Plan"}},"rateLimit":{"cost":1}}}`,
			func(c *Client) error { _, err := c.FetchProjectItemStatus("PVTI_1"); return err }},
		{"FetchProjectItemStatusBatch", `{"data":{"node":{"items":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}},"rateLimit":{"cost":1}}}`,
			func(c *Client) error { _, err := c.FetchProjectItemStatusBatch("PVT_1"); return err }},
		{"FetchItemDetails", `{"data":{"node":{"number":1,"title":"t"},"rateLimit":{"cost":1}}}`,
			func(c *Client) error { return c.FetchItemDetails(&ProjectItem{ID: "I_1"}) }},
		{"fetchProjectBoardOnce", string(loadRecording(t, "fetch_project_board")),
			func(c *Client) error {
				_, _, _, err := c.fetchProjectBoardOnce("o", "r", 1, "organization")
				return err
			}},
		{"probeProjectBoardOnce", string(loadRecording(t, "probe_project_board")),
			func(c *Client) error {
				_, _, _, _, err := c.probeProjectBoardOnce("o", "r", 1, "organization")
				return err
			}},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			var sent string
			c, rec := newUsageClient(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				sent = string(b)
				_, _ = w.Write([]byte(tc.body))
			})
			_ = tc.call(c) // the decoded result is not the subject here
			if !strings.Contains(sent, "rateLimit { cost }") {
				t.Fatalf("query does not select rateLimit { cost }: %.200s", sent)
			}
			e, ok := entryFor(rec.Snapshot(), tc.op, OutcomeOK)
			if !ok {
				t.Fatalf("no ok entry for %s: %+v", tc.op, rec.Snapshot().Entries)
			}
			var known, unknown int64
			for _, x := range rec.Snapshot().Entries {
				if x.Operation == tc.op {
					known += x.CostKnown
					unknown += x.CostUnknown
				}
			}
			if known < 1 || unknown != 0 {
				t.Errorf("%s: cost known=%d unknown=%d (entry %+v)", tc.op, known, unknown, e)
			}
		})
	}
}
