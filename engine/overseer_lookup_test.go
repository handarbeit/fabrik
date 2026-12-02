package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/localapi"
)

// liveBoard models GitHub for a not-yet-cached issue: FetchProjectItem (REST,
// never a Status or board item id) and LookupIssueProjectItem (membership and
// Status), which is the only read that carries them.
func liveBoard(c *mockGitHubClient, it gh.ProjectItem, itemID, status string) {
	c.fetchProjectItemFn = func(_, _ string, n int) (*gh.ProjectItem, error) {
		x := it
		x.Number = n
		return &x, nil
	}
	c.lookupIssueProjectItemFn = func(_, _ string, _ int) (string, string, error) { return itemID, status, nil }
}

func TestOverseerLookup_SeedsStoreAndSetAutonomySucceeds(t *testing.T) {
	client := &mockGitHubClient{}
	liveBoard(client, gh.ProjectItem{ID: "I_9", Title: "new", URL: "u"}, "PVTI_9", "Backlog")
	liveLabels(client)
	eng, _, act := overseerEngine(t, client, ovItem{number: 5, status: "Backlog"})

	res, err := act.SetAutonomy(localapi.SetAutonomyParams{Subscriber: "s", Issue: "owner/repo#9", Mode: "cruise"})
	if err != nil {
		t.Fatalf("set_autonomy on an uncached board item: %v", err)
	}
	if res == nil {
		t.Fatal("nil result")
	}
	snap, ok := eng.store.Peek("owner/repo", 9)
	if !ok {
		t.Fatal("item was not seeded")
	}
	st := snap.State()
	if st.ItemID != "PVTI_9" || st.Status != "Backlog" || st.ID != "I_9" {
		t.Errorf("seeded state wrong: item=%q status=%q id=%q", st.ItemID, st.Status, st.ID)
	}
	if !hasLabelStr(st.Labels, labelCruise) {
		t.Errorf("write-through after seeding missed the label: %v", st.Labels)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.fetchProjectItemCalls) != 1 || len(client.lookupIssueProjectItemCalls) != 1 {
		t.Fatalf("want exactly one of each read, got %d / %d", len(client.fetchProjectItemCalls), len(client.lookupIssueProjectItemCalls))
	}
	if c := client.lookupIssueProjectItemCalls[0]; c.projectID != ovProjectID || c.repo != "owner/repo" || c.issueNumber != 9 {
		t.Errorf("membership lookup arguments: %+v", c)
	}
	if c := client.fetchProjectItemCalls[0]; c.owner != "owner" || c.repo != "repo" || c.issueNumber != 9 {
		t.Errorf("issue read arguments: %+v", c)
	}
}

func TestOverseerLookup_CacheHitMakesNoReads(t *testing.T) {
	client := &mockGitHubClient{}
	liveLabels(client)
	_, _, act := overseerEngine(t, client, ovItem{number: 5, status: "Implement"})
	if _, err := act.SetAutonomy(localapi.SetAutonomyParams{Subscriber: "s", Issue: "5", Mode: "cruise"}); err != nil {
		t.Fatal(err)
	}
	if n := len(client.fetchProjectItemCalls) + len(client.lookupIssueProjectItemCalls); n != 0 {
		t.Errorf("a cache hit made %d live lookups", n)
	}
}

func TestOverseerLookup_Refusals(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(c *mockGitHubClient)
		code    string
		contain string
	}{
		{"off board", func(c *mockGitHubClient) { liveBoard(c, gh.ProjectItem{ID: "I"}, "", "") }, localapi.CodeRefused, "not on the board"},
		{"issue read error", func(c *mockGitHubClient) {
			c.fetchProjectItemFn = func(_, _ string, _ int) (*gh.ProjectItem, error) { return nil, errors.New("boom1") }
		}, localapi.CodeRefused, "boom1"},
		{"membership read error", func(c *mockGitHubClient) {
			liveBoard(c, gh.ProjectItem{ID: "I"}, "PVTI", "Backlog")
			c.lookupIssueProjectItemFn = func(_, _ string, _ int) (string, string, error) { return "", "", errors.New("boom2") }
		}, localapi.CodeRefused, "boom2"},
		{"closed", func(c *mockGitHubClient) { liveBoard(c, gh.ProjectItem{ID: "I", IsClosed: true}, "PVTI", "Backlog") }, localapi.CodeRefused, "is closed"},
		{"pull request", func(c *mockGitHubClient) { liveBoard(c, gh.ProjectItem{ID: "I", IsPR: true}, "PVTI", "Backlog") }, localapi.CodeNotFound, "pull request"},
		{"unrecognised column", func(c *mockGitHubClient) { liveBoard(c, gh.ProjectItem{ID: "I"}, "PVTI", "Icebox") }, localapi.CodeRefused, "does not recognise"},
		{"empty status", func(c *mockGitHubClient) { liveBoard(c, gh.ProjectItem{ID: "I"}, "PVTI", "") }, localapi.CodeRefused, "no Status"},
	}
	for _, tc := range cases {
		for _, action := range []string{"set_autonomy", "promote"} {
			t.Run(tc.name+"/"+action, func(t *testing.T) {
				client := &mockGitHubClient{}
				tc.setup(client)
				liveStatus(client, "Backlog")
				liveLabels(client)
				eng, _, act := overseerEngine(t, client)
				var err error
				if action == "promote" {
					_, err = act.Promote(localapi.PromoteParams{Subscriber: "s", Issue: "owner/repo#9", To: "Specify"})
				} else {
					_, err = act.SetAutonomy(localapi.SetAutonomyParams{Subscriber: "s", Issue: "owner/repo#9", Mode: "cruise"})
				}
				var pe *localapi.Error
				if !errors.As(err, &pe) || pe.Code != tc.code || !strings.Contains(pe.Message, tc.contain) {
					t.Fatalf("want %s containing %q, got %v", tc.code, tc.contain, err)
				}
				if _, ok := eng.store.Peek("owner/repo", 9); ok {
					t.Error("a refused lookup seeded the Store")
				}
				wantNoWrites(t, client)
			})
		}
	}
}

func TestOverseerLookup_NeutralisedGivesStrictNotFound(t *testing.T) {
	client := &mockGitHubClient{}
	liveBoard(client, gh.ProjectItem{ID: "I"}, "PVTI_9", "Backlog")
	eng, _, act := overseerEngine(t, client)
	eng.SetOverseerLiveLookupDisabledForTest(true)
	_, err := act.SetAutonomy(localapi.SetAutonomyParams{Subscriber: "s", Issue: "owner/repo#9", Mode: "cruise"})
	var pe *localapi.Error
	if !errors.As(err, &pe) || pe.Code != localapi.CodeNotFound || !strings.Contains(pe.Message, "is not an item this daemon manages") {
		t.Fatalf("neutralised lookup: %v", err)
	}
	if len(client.fetchProjectItemCalls)+len(client.lookupIssueProjectItemCalls) != 0 {
		t.Error("neutralised lookup still read GitHub")
	}
}

func TestOverseerLookup_StrictActionsStayCacheOnly(t *testing.T) {
	client := &mockGitHubClient{}
	liveBoard(client, gh.ProjectItem{ID: "I"}, "PVTI_9", "Implement")
	_, _, act := overseerEngine(t, client)
	_, err1 := act.Revalidate(localapi.RevalidateParams{Subscriber: "s", Issue: "owner/repo#9"})
	_, err2 := act.Advance(localapi.AdvanceParams{Subscriber: "s", Issue: "owner/repo#9"})
	for _, err := range []error{err1, err2} {
		var pe *localapi.Error
		if !errors.As(err, &pe) || pe.Code != localapi.CodeNotFound || !strings.Contains(pe.Message, "is not an item this daemon manages") {
			t.Errorf("strict action: %v", err)
		}
	}
	if len(client.fetchProjectItemCalls)+len(client.lookupIssueProjectItemCalls) != 0 {
		t.Error("a strict action made a live lookup")
	}
}

func TestNotYetPolledHint(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if h := notYetPolledHint(now, time.Time{}); !strings.Contains(h, "not polled yet") || strings.Contains(h, "next poll due") {
		t.Errorf("unknown time: %q", h)
	}
	if h := notYetPolledHint(now, now.Add(time.Minute)); !strings.Contains(h, "next poll due ~2026-12-01T10:01:00Z") {
		t.Errorf("future time: %q", h)
	}
	if h := notYetPolledHint(now, now.Add(-time.Minute)); !strings.Contains(h, "due or running") || strings.Contains(h, "2026") {
		t.Errorf("past time: %q", h)
	}
}
