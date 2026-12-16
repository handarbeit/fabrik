package github

import (
	"strings"
	"sync"
	"testing"
	"time"
)

const evURI = "/repos/o/r/issues/1/events?per_page=100&page=1"
const labelsURI = "/repos/o/r/issues/1/labels"

func pausedEvent(kind, at string) string {
	return `{"event":"` + kind + `","created_at":"` + at + `","label":{"name":"fabrik:paused"}}`
}

// R2 (#2670): a repeat read of an unchanged history costs no billed request
// (a 304); a history that gained an event is re-read and returns the new time.
func TestFetchLatestLabelEvent_UnchangedHistoryIsNotBilledTwice(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		es, c := newETagServer(t)
		c.EnableLabelEventRevalidation()
		c.SetLabelEventRevalidationDisabledForTest(disabled)
		es.set(evURI, `"v1"`, "["+pausedEvent("unlabeled", "2026-10-05T10:00:00Z")+"]")

		read := func() time.Time {
			got, err := c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		first := read()
		before := c.RequestStats()
		again := read()
		after := c.RequestStats()
		if !first.Equal(again) {
			t.Fatalf("disabled=%v: answer changed %v -> %v", disabled, first, again)
		}
		billed := (after.Total - before.Total) - (after.NotModified - before.NotModified)
		if disabled {
			if billed != 1 { // non-vacuity: neutralised, the repeat is a full billed read
				t.Errorf("neutralised repeat billed %d, want 1", billed)
			}
			continue
		}
		if billed != 0 || after.NotModified-before.NotModified != 1 {
			t.Errorf("repeat read: billed=%d notModified=%d, want 0 and 1", billed, after.NotModified-before.NotModified)
		}

		// An event is added (new content, new ETag): the next read sees it.
		es.set(evURI, `"v2"`, "["+pausedEvent("unlabeled", "2026-10-05T10:00:00Z")+","+pausedEvent("unlabeled", "2026-10-06T09:00:00Z")+"]")
		got := read()
		if want := time.Date(2026, 10, 6, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
			t.Errorf("after a new event: got %v, want %v", got, want)
		}
	}
}

// Applied and removed reads, and different labels, share the cached pages.
func TestFetchLatestLabelEvent_KindsAndLabelsSharePages(t *testing.T) {
	es, c := newETagServer(t)
	c.EnableLabelEventRevalidation()
	es.set(evURI, `"v1"`, "["+pausedEvent("labeled", "2026-10-05T10:00:00Z")+","+pausedEvent("unlabeled", "2026-10-05T11:00:00Z")+"]")
	es.set(labelsURI, "", "[]") // the history says removed; the presence read agrees
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused"); err != nil {
		t.Fatal(err)
	}
	before := c.RequestStats()
	rem, err := c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 10, 5, 11, 0, 0, 0, time.UTC); !rem.Equal(want) {
		t.Errorf("removed = %v, want %v", rem, want)
	}
	after := c.RequestStats()
	if after.Total-before.Total != after.NotModified-before.NotModified {
		t.Errorf("second kind read billed: %+v -> %+v", before, after)
	}
}

// A server that returns no validator gives live reads every time.
func TestFetchLatestLabelEvent_NoETagMeansLiveReads(t *testing.T) {
	es, c := newETagServer(t)
	c.EnableLabelEventRevalidation()
	es.set(evURI, "", "["+pausedEvent("labeled", "2026-10-05T10:00:00Z")+"]")
	for i := 0; i < 3; i++ {
		if _, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused"); err != nil {
			t.Fatal(err)
		}
	}
	if st := c.RequestStats(); st.Total != 3 || st.NotModified != 0 {
		t.Errorf("stats = %+v, want 3 live reads", st)
	}
	for _, r := range es.requests() {
		if r.inm != "" {
			t.Errorf("sent If-None-Match %q with no stored validator", r.inm)
		}
	}
}

// A token change drops the validators: the next read is a full 200.
func TestFetchLatestLabelEvent_TokenChangeDropsPages(t *testing.T) {
	es, c := newETagServer(t)
	c.EnableLabelEventRevalidation()
	es.set(evURI, `"v1"`, "["+pausedEvent("labeled", "2026-10-05T10:00:00Z")+"]")
	for i := 0; i < 2; i++ {
		if _, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused"); err != nil {
			t.Fatal(err)
		}
	}
	c.SetToken("rotated")
	before := c.RequestStats()
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused"); err != nil {
		t.Fatal(err)
	}
	after := c.RequestStats()
	if after.NotModified != before.NotModified {
		t.Errorf("read after token change was a 304")
	}
	reqs := es.requests()
	if last := reqs[len(reqs)-1]; last.inm != "" {
		t.Errorf("sent If-None-Match %q after token change", last.inm)
	}
}

// Enabling the label-event cache must not make any other read conditional.
func TestLabelEventRevalidation_DoesNotEnableOtherConditionalReads(t *testing.T) {
	es, c := newETagServer(t)
	c.EnableLabelEventRevalidation()
	if c.condCache() != nil {
		t.Fatal("EnableLabelEventRevalidation enabled the client-wide conditional cache")
	}
	es.set("/x", `"e1"`, `[{"n":1}]`)
	for i := 0; i < 2; i++ {
		var out []item
		if err := condGetJSON(c, c.baseURL+"/x", &out); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range es.requests() {
		if r.inm != "" {
			t.Fatalf("unrelated read sent If-None-Match %q", r.inm)
		}
	}
}

// An error never stores and never serves a cached page.
func TestFetchLatestLabelEvent_ErrorNeverStores(t *testing.T) {
	_, c := newETagServer(t) // no body registered: 404
	c.EnableLabelEventRevalidation()
	if _, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused"); err == nil {
		t.Fatal("expected an error for a 404")
	}
	if n := c.eventsCond.len(); n != 0 {
		t.Errorf("cache holds %d entries after an error", n)
	}
}

// A multi-page history revalidates every page; an unchanged one is all 304s and
// a change on the last page is picked up.
func TestFetchLatestLabelEvent_MultiPageRevalidation(t *testing.T) {
	es, c := newETagServer(t)
	c.EnableLabelEventRevalidation()
	p1 := fullLabelEventsPage("labeled", "fabrik:paused", "2026-10-05T10:00:00Z")
	es.set("/repos/o/r/issues/1/events?per_page=100&page=1", `"p1"`, p1)
	es.set("/repos/o/r/issues/1/events?per_page=100&page=2", `"p2a"`, "["+pausedEvent("labeled", "2026-10-06T10:00:00Z")+"]")
	read := func() time.Time {
		got, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	read()
	before := c.RequestStats()
	read()
	after := c.RequestStats()
	if d := after.Total - before.Total; d != 2 || after.NotModified-before.NotModified != 2 {
		t.Errorf("repeat of 2-page history: %d requests, %d not modified; want 2 and 2", d, after.NotModified-before.NotModified)
	}
	es.set("/repos/o/r/issues/1/events?per_page=100&page=2", `"p2b"`, "["+pausedEvent("labeled", "2026-10-06T10:00:00Z")+","+pausedEvent("labeled", "2026-10-07T10:00:00Z")+"]")
	if got, want := read(), time.Date(2026, 10, 7, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Concurrent reads of one issue are race-free (run under -race).
func TestFetchLatestLabelEvent_ConcurrentReads(t *testing.T) {
	es, c := newETagServer(t)
	c.EnableLabelEventRevalidation()
	es.set(evURI, `"v1"`, "["+strings.Join([]string{pausedEvent("labeled", "2026-10-05T10:00:00Z"), pausedEvent("unlabeled", "2026-10-05T11:00:00Z")}, ",")+"]")
	es.set(labelsURI, "", "[]")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if _, err := c.FetchLabelAppliedAt("o", "r", 1, "fabrik:paused"); err != nil {
					t.Error(err)
				}
				c.FetchLabelRemovedAt("o", "r", 1, "fabrik:paused")
			}
		}()
	}
	wg.Wait()
}
