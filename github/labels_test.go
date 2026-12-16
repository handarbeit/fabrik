package github

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSeedLabels_EmptyRepo verifies that SeedLabels returns ErrNoRepoConfigured
// when repo is empty, without making any HTTP requests.
func TestSeedLabels_EmptyRepo(t *testing.T) {
	var requestCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requestCount, 1)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	err := c.SeedLabels("owner", "", []string{"Research"}, "testuser")
	if !errors.Is(err, ErrNoRepoConfigured) {
		t.Fatalf("expected ErrNoRepoConfigured, got %v", err)
	}
	if n := atomic.LoadInt32(&requestCount); n != 0 {
		t.Errorf("expected zero HTTP requests, got %d", n)
	}
}

// TestSeedLabels_LogAndContinue verifies that a 5xx response on one label does
// not prevent subsequent labels from being attempted.
func TestSeedLabels_LogAndContinue(t *testing.T) {
	var getCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			atomic.AddInt32(&getCount, 1)
		}
		w.WriteHeader(500)
		w.Write([]byte(`{"message":"internal server error"}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	// Pass no stage names so the label count is deterministic: staticLabelDefs + 1 locked.
	err := c.SeedLabels("owner", "repo", nil, "testuser")
	if err != nil {
		t.Fatalf("expected nil error (log-and-continue), got %v", err)
	}

	want := int32(len(staticLabelDefs) + 1) // +1 for fabrik:locked:<user>
	got := atomic.LoadInt32(&getCount)
	if got != want {
		t.Errorf("expected %d GET requests (one per label), got %d", want, got)
	}
}

// labelEventsServer serves /issues/N/events pages from the given pages (1-based);
// any page past the end is empty.
func labelEventsServer(t *testing.T, pages []string, hits *int32) *httptest.Server {
	t.Helper()
	return labelEventsServerWithLabels(t, pages, hits, "[]")
}

// labelEventsServerWithLabels also serves the issue's current labels (the
// presence read of the #2679 consistency check) from labelsBody. Events-page
// hits are counted in hits; labels reads are not.
func labelEventsServerWithLabels(t *testing.T, pages []string, hits *int32, labelsBody string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			w.Write([]byte(labelsBody))
			return
		}
		if hits != nil {
			atomic.AddInt32(hits, 1)
		}
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			page, _ = strconv.Atoi(p)
		}
		body := "[]"
		if page >= 1 && page <= len(pages) {
			body = pages[page-1]
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchLabelRemovedAt_LatestUnlabeledAcrossPages(t *testing.T) {
	// Page 1 is full (restPageSize events) so the read goes on to page 2.
	page1 := padLabelEventsPage(`{"event":"labeled","created_at":"2026-10-05T10:00:00Z","label":{"name":"fabrik:paused"}},
		  {"event":"unlabeled","created_at":"2026-10-05T11:00:00Z","label":{"name":"fabrik:paused"}},
		  {"event":"unlabeled","created_at":"2026-10-05T12:00:00Z","label":{"name":"other"}}`, 3)
	srv := labelEventsServer(t, []string{
		page1,
		`[{"event":"labeled","created_at":"2026-10-06T08:00:00Z","label":{"name":"fabrik:paused"}},
		  {"event":"unlabeled","created_at":"2026-10-06T10:02:56Z","label":{"name":"fabrik:paused"}},
		  {"event":"closed","created_at":"2026-10-07T00:00:00Z"}]`,
	}, nil)
	c := NewClientWithBaseURL("token", srv.URL)

	got, err := c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := time.Date(2026, 10, 6, 10, 2, 56, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("FetchLabelRemovedAt = %v, want %v", got, want)
	}

	// FetchLabelAppliedAt is unchanged: it reads the labeled events.
	applied, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantApplied := time.Date(2026, 10, 6, 8, 0, 0, 0, time.UTC)
	if !applied.Equal(wantApplied) {
		t.Errorf("FetchLabelAppliedAt = %v, want %v", applied, wantApplied)
	}
}

func TestFetchLabelRemovedAt_AbsentIsZeroNoError(t *testing.T) {
	// The label is still on the issue, so a removed-at of zero is legitimate.
	srv := labelEventsServerWithLabels(t, []string{
		`[{"event":"labeled","created_at":"2026-10-05T10:00:00Z","label":{"name":"fabrik:paused"}}]`,
	}, nil, `[{"name":"fabrik:paused"}]`)
	c := NewClientWithBaseURL("token", srv.URL)

	got, err := c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.IsZero() {
		t.Errorf("expected zero time, got %v", got)
	}
}

func TestFetchLabelRemovedAt_HTTPErrorPropagated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`{"message":"boom"}`))
	}))
	defer srv.Close()
	c := NewClientWithBaseURL("token", srv.URL)

	if _, err := c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused"); err == nil {
		t.Fatal("expected an error for an HTTP 500, got nil")
	}
}

func TestFetchLabelRemovedAt_PageCapBounded(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		// Never a short or empty page: the loop must stop at restMaxPages.
		w.Write([]byte(fullLabelEventsPage("unlabeled", "fabrik:paused", "2026-10-06T10:00:00Z")))
	}))
	defer srv.Close()
	c := NewClientWithBaseURL("token", srv.URL)

	got, err := c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatalf("unexpected error (cap is fail-soft): %v", err)
	}
	if got.IsZero() {
		t.Error("expected the newest removal seen before the cap, got zero")
	}
	if n := atomic.LoadInt32(&hits); n != restMaxPages {
		t.Errorf("expected %d page requests, got %d", restMaxPages, n)
	}
}

// fullLabelEventsPage returns a JSON page of exactly restPageSize events, the
// first of which is the given label event and the rest unrelated "closed" ones.
func fullLabelEventsPage(kind, label, at string) string {
	var b strings.Builder
	b.WriteString(`[{"event":"` + kind + `","created_at":"` + at + `","label":{"name":"` + label + `"}}`)
	for i := 1; i < restPageSize; i++ {
		b.WriteString(`,{"event":"closed","created_at":"2026-01-01T00:00:00Z"}`)
	}
	b.WriteString("]")
	return b.String()
}

// R1 (#2670): a history shorter than one page costs exactly one request.
func TestFetchLatestLabelEvent_ShortPageStopsAtOneRequest(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		var hits int32
		srv := labelEventsServer(t, []string{
			`[{"event":"labeled","created_at":"2026-10-05T10:00:00Z","label":{"name":"fabrik:paused"}}]`,
		}, &hits)
		c := NewClientWithBaseURL("token", srv.URL)
		c.SetShortPageStopDisabledForTest(disabled)

		got, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
			t.Errorf("disabled=%v: got %v, want %v", disabled, got, want)
		}
		want := int32(1)
		if disabled {
			want = 2 // non-vacuity: the neutralised read pays the trailing empty page
		}
		if n := atomic.LoadInt32(&hits); n != want {
			t.Errorf("disabled=%v: %d requests, want %d", disabled, n, want)
		}
	}
}

// An empty history is one request and a zero time.
func TestFetchLatestLabelEvent_EmptyHistoryOneRequest(t *testing.T) {
	var hits int32
	srv := labelEventsServer(t, nil, &hits)
	c := NewClientWithBaseURL("token", srv.URL)
	got, err := c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
	if err != nil || !got.IsZero() {
		t.Fatalf("got %v, %v; want zero, nil", got, err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

// Exactly one full page still needs the second request, and the answer is the
// newest matching event across both pages.
func TestFetchLatestLabelEvent_FullPageFetchesNext(t *testing.T) {
	var hits int32
	srv := labelEventsServer(t, []string{
		fullLabelEventsPage("labeled", "fabrik:paused", "2026-10-05T10:00:00Z"),
		`[{"event":"labeled","created_at":"2026-10-06T10:00:00Z","label":{"name":"fabrik:paused"}}]`,
	}, &hits)
	c := NewClientWithBaseURL("token", srv.URL)
	got, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := time.Date(2026, 10, 6, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if n := atomic.LoadInt32(&hits); n != 2 {
		t.Errorf("%d requests, want 2", n)
	}
}

// Exactly 100 events: the full page forces a second request that returns empty.
func TestFetchLatestLabelEvent_ExactlyOnePageThenEmpty(t *testing.T) {
	var hits int32
	srv := labelEventsServer(t, []string{
		fullLabelEventsPage("labeled", "fabrik:paused", "2026-10-05T10:00:00Z"),
	}, &hits)
	c := NewClientWithBaseURL("token", srv.URL)
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused"); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&hits); n != 2 {
		t.Errorf("%d requests, want 2", n)
	}
}

// padLabelEventsPage wraps the given comma-separated event objects (n of them)
// into a JSON page padded with unrelated events to exactly restPageSize.
func padLabelEventsPage(events string, n int) string {
	var b strings.Builder
	b.WriteString("[" + events)
	for i := n; i < restPageSize; i++ {
		b.WriteString(`,{"event":"closed","created_at":"2026-01-01T00:00:00Z"}`)
	}
	b.WriteString("]")
	return b.String()
}
