package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// truncServer is a wire-faithful stand-in for the three endpoints the label-time
// read touches: the issue events pages, the issue's labels and the GraphQL
// timeline (#2679). It counts requests per endpoint.
type truncServer struct {
	mu          sync.Mutex
	pages       []string
	labels      string
	gql         string
	gqlStatus   int
	events, lbl int
	graphql     int
}

func newTruncServer(t *testing.T, pages []string, labels, gql string) (*truncServer, *Client) {
	t.Helper()
	ts := &truncServer{pages: pages, labels: labels, gql: gql, gqlStatus: 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/graphql"):
			ts.graphql++
			w.WriteHeader(ts.gqlStatus)
			fmt.Fprint(w, ts.gql)
		case strings.HasSuffix(r.URL.Path, "/labels"):
			ts.lbl++
			fmt.Fprint(w, ts.labels)
		default:
			ts.events++
			page := 1
			if p := r.URL.Query().Get("page"); p != "" {
				page, _ = strconv.Atoi(p)
			}
			body := "[]"
			if page >= 1 && page <= len(ts.pages) {
				body = ts.pages[page-1]
			}
			fmt.Fprint(w, body)
		}
	}))
	t.Cleanup(srv.Close)
	return ts, NewClientWithBaseURL("token", srv.URL)
}

func (ts *truncServer) counts() (events, labels, graphql int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.events, ts.lbl, ts.graphql
}

const doneLabel = "stage:Done:complete"

func ev(kind, at, label string) string {
	return fmt.Sprintf(`{"event":%q,"created_at":%q,"label":{"name":%q}}`, kind, at, label)
}

func gqlTimeline(nodes ...string) string {
	return `{"data":{"repository":{"issue":{"timelineItems":{"nodes":[` + strings.Join(nodes, ",") + `]}}},"rateLimit":{"cost":1}}}`
}

func gqlEv(typename, at, label string) string {
	return fmt.Sprintf(`{"__typename":%q,"createdAt":%q,"label":{"name":%q}}`, typename, at, label)
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A history cut off before the event that applied a label the issue carries
// returns the GraphQL time, not zero.
func TestLabelTime_TruncatedHistory_AppliedAtUsesGraphQL(t *testing.T) {
	ts, c := newTruncServer(t,
		[]string{"[" + ev("closed", "2026-12-01T00:00:00Z", "") + "]"}, // no event for the label
		`[{"name":"stage:Done:complete"}]`,
		gqlTimeline(gqlEv("LabeledEvent", "2026-12-04T10:00:00Z", doneLabel), gqlEv("LabeledEvent", "2026-12-05T10:00:00Z", "other")),
	)
	got, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := mustTime(t, "2026-12-04T10:00:00Z"); !got.Equal(want) {
		t.Errorf("applied = %v, want %v", got, want)
	}
	if _, lbl, gql := ts.counts(); lbl != 1 || gql != 1 {
		t.Errorf("labels reads = %d, graphql = %d; want 1 and 1", lbl, gql)
	}
}

// The older-time failure mode: an earlier cycle's labeled event survived the
// cutoff, the re-application did not.
func TestLabelTime_TruncatedHistory_OlderTimeIsNeverReturned(t *testing.T) {
	pages := []string{"[" + ev("labeled", "2026-11-01T00:00:00Z", "fabrik:paused") + "," + ev("unlabeled", "2026-11-02T00:00:00Z", "fabrik:paused") + "]"}
	labels := `[{"name":"fabrik:paused"}]`
	gql := gqlTimeline(gqlEv("LabeledEvent", "2026-11-01T00:00:00Z", "fabrik:paused"), gqlEv("UnlabeledEvent", "2026-11-02T00:00:00Z", "fabrik:paused"), gqlEv("LabeledEvent", "2026-12-03T00:00:00Z", "fabrik:paused"))
	_, c := newTruncServer(t, pages, labels, gql)

	got, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatal(err)
	}
	if want := mustTime(t, "2026-12-03T00:00:00Z"); !got.Equal(want) {
		t.Errorf("applied = %v, want the re-application %v", got, want)
	}

	// Neutralised: the old behaviour returns the older time (SC-004).
	_, c2 := newTruncServer(t, pages, labels, gql)
	c2.SetLabelTimeConsistencyCheckDisabledForTest(true)
	old, err := c2.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatal(err)
	}
	if want := mustTime(t, "2026-11-01T00:00:00Z"); !old.Equal(want) {
		t.Errorf("neutralised applied = %v, want the stale %v", old, want)
	}
}

// Both sources short: unknown, never zero.
func TestLabelTime_BothSourcesShort_Unknown(t *testing.T) {
	ts, c := newTruncServer(t,
		[]string{"[" + ev("closed", "2026-12-01T00:00:00Z", "") + "]"},
		`[{"name":"stage:Done:complete"}]`,
		gqlTimeline(gqlEv("LabeledEvent", "2026-12-05T10:00:00Z", "other")), // window holds nothing for the label
	)
	got, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel)
	if !errors.Is(err, ErrLabelTimeUnknown) {
		t.Fatalf("err = %v, want ErrLabelTimeUnknown", err)
	}
	if !got.IsZero() {
		t.Errorf("unknown must carry no time, got %v", got)
	}
	if IsTransportError(err) {
		t.Error("unknown must not read as a transport error")
	}

	// Neutralised: the old behaviour is a silent zero.
	_, c2 := newTruncServer(t, []string{"[" + ev("closed", "2026-12-01T00:00:00Z", "") + "]"}, `[{"name":"stage:Done:complete"}]`, "")
	c2.SetLabelTimeConsistencyCheckDisabledForTest(true)
	z, err := c2.FetchLabelAppliedAt("o", "r", 1, doneLabel)
	if err != nil || !z.IsZero() {
		t.Errorf("neutralised = (%v, %v), want silent zero", z, err)
	}

	// The memo answers the repeat without any request.
	e0, l0, g0 := ts.counts()
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel); !errors.Is(err, ErrLabelTimeUnknown) {
		t.Fatalf("repeat err = %v", err)
	}
	if e, l, g := ts.counts(); e != e0 || l != l0 || g != g0 {
		t.Errorf("memoised repeat made requests: events %d->%d labels %d->%d graphql %d->%d", e0, e, l0, l, g0, g)
	}
}

func TestLabelTime_UnknownMemoExpires(t *testing.T) {
	ts, c := newTruncServer(t, []string{"[]"}, `[{"name":"stage:Done:complete"}]`, gqlTimeline())
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	c.SetLabelTimeClockForTest(func() time.Time { return now })
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel); !errors.Is(err, ErrLabelTimeUnknown) {
		t.Fatal(err)
	}
	_, _, g1 := ts.counts()
	now = now.Add(labelUnknownMemoTTL + time.Second)
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel); !errors.Is(err, ErrLabelTimeUnknown) {
		t.Fatal(err)
	}
	if _, _, g2 := ts.counts(); g2 != g1+1 {
		t.Errorf("graphql after expiry = %d, want %d", g2, g1+1)
	}
}

// A failed second source is unknown and is memoised only for the shorter
// error TTL, so a persistently failing item does not re-pay the three reads on
// every poll and a recovered source is retried soon.
func TestLabelTime_GraphQLFailure_UnknownMemoisedBriefly(t *testing.T) {
	ts, c := newTruncServer(t, []string{"[]"}, `[{"name":"stage:Done:complete"}]`, `{"message":"boom"}`)
	ts.gqlStatus = 502
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	c.SetLabelTimeClockForTest(func() time.Time { return now })
	for i := 0; i < 2; i++ {
		if _, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel); !errors.Is(err, ErrLabelTimeUnknown) {
			t.Fatalf("call %d err = %v", i, err)
		}
	}
	if _, _, g := ts.counts(); g != 1 {
		t.Errorf("graphql calls = %d, want 1 (the repeat is memoised)", g)
	}
	now = now.Add(labelUnknownErrMemoTTL + time.Second)
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel); !errors.Is(err, ErrLabelTimeUnknown) {
		t.Fatal(err)
	}
	if _, _, g := ts.counts(); g != 2 {
		t.Errorf("graphql calls after the error TTL = %d, want 2", g)
	}
}

// Mirror rule: a label the issue no longer carries whose newest seen event is
// a labeled one (the removal was cut off).
func TestLabelTime_RemovedAtMirror(t *testing.T) {
	pages := []string{"[" + ev("labeled", "2026-12-01T00:00:00Z", "fabrik:paused") + "]"}
	gql := gqlTimeline(gqlEv("LabeledEvent", "2026-12-01T00:00:00Z", "fabrik:paused"), gqlEv("UnlabeledEvent", "2026-12-02T00:00:00Z", "fabrik:paused"))
	_, c := newTruncServer(t, pages, `[]`, gql)
	got, err := c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatal(err)
	}
	if want := mustTime(t, "2026-12-02T00:00:00Z"); !got.Equal(want) {
		t.Errorf("removed = %v, want %v", got, want)
	}

	_, c2 := newTruncServer(t, pages, `[]`, gqlTimeline())
	if _, err := c2.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused"); !errors.Is(err, ErrLabelTimeUnknown) {
		t.Errorf("both short: err = %v, want ErrLabelTimeUnknown", err)
	}

	_, c3 := newTruncServer(t, pages, `[]`, "")
	c3.SetLabelTimeConsistencyCheckDisabledForTest(true)
	z, err := c3.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
	if err != nil || !z.IsZero() {
		t.Errorf("neutralised = (%v, %v), want silent zero", z, err)
	}
}

// Healthy histories cost exactly what they did before: no presence read and no
// GraphQL request (FR-011, SC-006).
func TestLabelTime_ConsistentReadsAddNoRequests(t *testing.T) {
	cases := []struct {
		name string
		fn   func(*Client) (time.Time, error)
		page string
		want string
	}{
		{"applied, present", func(c *Client) (time.Time, error) { return c.FetchLabelAppliedAt("o", "r", 1, doneLabel) },
			"[" + ev("labeled", "2026-12-04T10:00:00Z", doneLabel) + "]", "2026-12-04T10:00:00Z"},
		{"removed, history says removed", func(c *Client) (time.Time, error) { return c.FetchLabelRemovedAt("o", "r", 1, doneLabel) },
			"[" + ev("labeled", "2026-12-01T10:00:00Z", doneLabel) + "," + ev("unlabeled", "2026-12-04T10:00:00Z", doneLabel) + "]", "2026-12-04T10:00:00Z"},
		{"removed, no events at all", func(c *Client) (time.Time, error) { return c.FetchLabelRemovedAt("o", "r", 1, doneLabel) },
			"[]", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, c := newTruncServer(t, []string{tc.page}, `[{"name":"unrelated"}]`, gqlTimeline())
			got, err := tc.fn(c)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if !got.IsZero() {
					t.Errorf("got %v, want zero", got)
				}
			} else if want := mustTime(t, tc.want); !got.Equal(want) {
				t.Errorf("got %v, want %v", got, want)
			}
			if _, lbl, gql := ts.counts(); lbl != 0 || gql != 0 {
				t.Errorf("extra requests: labels=%d graphql=%d", lbl, gql)
			}
		})
	}
}

// Applied-at of a label the issue does not carry, with no event for it, is not a
// contradiction: it is one presence read and a zero.
func TestLabelTime_AppliedAtOfAbsentLabelIsConsistentZero(t *testing.T) {
	ts, c := newTruncServer(t, []string{"[]"}, `[]`, gqlTimeline())
	got, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel)
	if err != nil || !got.IsZero() {
		t.Fatalf("got (%v, %v), want zero and no error", got, err)
	}
	if _, lbl, gql := ts.counts(); lbl != 1 || gql != 0 {
		t.Errorf("labels=%d graphql=%d, want 1 and 0", lbl, gql)
	}
}

// A presence read that fails leaves the check unable to run: an error, never a
// guess.
func TestLabelTime_PresenceReadFailureIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			w.WriteHeader(500)
			return
		}
		fmt.Fprint(w, "[]")
	}))
	t.Cleanup(srv.Close)
	c := NewClientWithBaseURL("token", srv.URL)
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, doneLabel); err == nil || errors.Is(err, ErrLabelTimeUnknown) {
		t.Errorf("err = %v, want a read error", err)
	}
}

// R5: inconsistent reads are counted by reader and outcome, and logged once per
// item per episode.
func TestLabelTime_CountersAndEpisodeLog(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	old := Logf
	Logf = func(n int, tag, format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if tag == "label-time" {
			lines = append(lines, fmt.Sprintf(format, args...))
		}
	}
	t.Cleanup(func() { Logf = old })

	ts, c := newTruncServer(t, []string{"[]"}, `[{"name":"stage:Done:complete"}]`,
		gqlTimeline(gqlEv("LabeledEvent", "2026-12-04T10:00:00Z", doneLabel)))
	rec := c.EnableUsageAccounting(nil)
	sc := c.ScopedView("label-time:archive")
	c.SetLabelTimeUnknownMemoDisabledForTest(true)

	for i := 0; i < 3; i++ {
		if _, err := sc.FetchLabelAppliedAt("o", "r", 1, doneLabel); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	n := len(lines)
	first := ""
	if n > 0 {
		first = lines[0]
	}
	mu.Unlock()
	if n != 1 {
		t.Fatalf("log lines = %d, want 1 per episode: %v", n, lines)
	}
	for _, want := range []string{"archive", doneLabel, "GraphQL"} {
		if !strings.Contains(first, want) {
			t.Errorf("log line %q lacks %q", first, want)
		}
	}
	got := map[LabelTimeOutcome]int64{}
	for _, e := range rec.Snapshot().LabelTime {
		if e.Reader != "archive" {
			t.Errorf("reader = %q", e.Reader)
		}
		got[e.Outcome] += e.Count
	}
	if got[LabelTimeInconsistent] != 3 || got[LabelTimeGraphQL] != 3 || got[LabelTimeUnknown] != 0 {
		t.Errorf("counts = %v, want 3 inconsistent, 3 graphql", got)
	}
	// The GraphQL requests themselves are counted as requests under their op.
	found := false
	for _, e := range rec.Snapshot().Entries {
		if e.Operation == "FetchLabelTimeline" && e.Scope == "label-time:archive" {
			found = true
		}
	}
	if !found {
		t.Error("FetchLabelTimeline request not attributed to the label-time scope")
	}

	// A consistent read ends the episode; the next inconsistency logs again.
	ts.mu.Lock()
	ts.pages = []string{"[" + ev("labeled", "2026-12-04T10:00:00Z", doneLabel) + "]"}
	ts.mu.Unlock()
	if _, err := sc.FetchLabelAppliedAt("o", "r", 1, doneLabel); err != nil {
		t.Fatal(err)
	}
	ts.mu.Lock()
	ts.pages = []string{"[]"}
	ts.mu.Unlock()
	if _, err := sc.FetchLabelAppliedAt("o", "r", 1, doneLabel); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 2 {
		t.Errorf("log lines after a second episode = %d, want 2", len(lines))
	}
}
