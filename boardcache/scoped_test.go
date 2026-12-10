package boardcache

import (
	"testing"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

// A cache miss read through a scoped view reaches the view's fallback (so the
// request is attributed to the scan), never the cache's own, and a hit reaches
// neither (#2664).
func TestScoped_MissGoesToScopedFallback(t *testing.T) {
	own := &mockClient{checkRunsResult: []gh.CheckRun{{Name: "ci", Status: "completed", Conclusion: "success"}}}
	scoped := &mockClient{checkRunsResult: []gh.CheckRun{{Name: "ci", Status: "completed", Conclusion: "success"}}}
	c := NewCacheImpl(own, itemstate.NewStore(nil), nopLog)

	view := c.Scoped(scoped)
	if _, err := view.FetchCheckRuns("o", "r", "sha1"); err != nil {
		t.Fatal(err)
	}
	if scoped.fetchCheckRunsCount != 1 || own.fetchCheckRunsCount != 0 {
		t.Fatalf("scoped=%d own=%d, want 1/0", scoped.fetchCheckRunsCount, own.fetchCheckRunsCount)
	}
	// The unscoped cache still uses its own fallback.
	if _, err := c.FetchLinkedPR("o", "r", 1); err != nil {
		t.Fatal(err)
	}
	if own.fetchLinkedPRCount != 1 || scoped.fetchLinkedPRCount != 0 {
		t.Fatalf("own=%d scoped=%d, want 1/0", own.fetchLinkedPRCount, scoped.fetchLinkedPRCount)
	}
	if c.Scoped(nil) != ReadClient(c) {
		t.Fatal("nil scoped fallback must return the cache itself")
	}
}
