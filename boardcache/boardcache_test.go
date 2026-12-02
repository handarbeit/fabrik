package boardcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

// ---------------------------------------------------------------------------
// Mock ReadClient for testing
// ---------------------------------------------------------------------------

type mockClient struct {
	fetchItemDetailsCount      int
	fetchCheckRunsCount        int
	fetchLinkedPRCount         int
	fetchLabelsCount           int
	fetchPRClosingIssuesCount  int
	fetchPRReviewsCount        int
	fetchPRReviewRequestsCount int
	fetchPRReviewDecisionCount int
	fetchPRsForSHACount        int
	fetchProjectItemCount      int

	// fetchProjectBoardHook, when set, runs inside FetchProjectBoard (after the
	// call is accepted, before it returns) to simulate a write during the fetch.
	fetchProjectBoardHook func()

	itemDetailsResult  *gh.ProjectItem
	checkRunsResult    []gh.CheckRun
	checkRunsErr       error // returned by FetchCheckRuns when non-nil
	linkedPRResult     *gh.PRDetails
	labelsResult       []string
	projectBoardResult *gh.ProjectBoard
	projectBoardErr    error // returned by FetchProjectBoard when non-nil
	projectItemResult  *gh.ProjectItem

	fetchPRClosingIssuesFn  func(owner, repo string, prNumber int) ([]int, error)
	fetchPRReviewsFn        func(owner, repo string, prNumber int) ([]gh.PRReview, error)
	fetchPRReviewRequestsFn func(owner, repo string, prNumber int) ([]gh.ReviewRequest, error)
	fetchPRReviewDecisionFn func(owner, repo string, prNumber int) (string, error)
	fetchPRsForSHAFn        func(owner, repo, sha string) ([]int, error)
	fetchProjectItemFn      func(owner, repo string, issueNumber int) (*gh.ProjectItem, error)
}

func (m *mockClient) FetchProjectBoard(owner, repo string, projectNum int, ownerType string) (*gh.ProjectBoard, error) {
	if m.fetchProjectBoardHook != nil {
		m.fetchProjectBoardHook()
	}
	if m.projectBoardErr != nil {
		return nil, m.projectBoardErr
	}
	if m.projectBoardResult != nil {
		return m.projectBoardResult, nil
	}
	return &gh.ProjectBoard{ProjectID: "PID", Items: nil}, nil
}

func (m *mockClient) FetchItemDetails(item *gh.ProjectItem) error {
	m.fetchItemDetailsCount++
	if m.itemDetailsResult != nil {
		// Mirror the real FetchItemDetails behaviour: populate Number and Repo only
		// when the caller hasn't already set them (e.g. projects_v2_item.created path
		// passes a bare ProjectItem{ID: nodeID} with Number=0 and Repo="").
		if item.Number == 0 && m.itemDetailsResult.Number > 0 {
			item.Number = m.itemDetailsResult.Number
		}
		if item.Repo == "" && m.itemDetailsResult.Repo != "" {
			item.Repo = m.itemDetailsResult.Repo
		}
		item.Title = m.itemDetailsResult.Title
		item.Body = m.itemDetailsResult.Body
		item.Comments = cloneComments(m.itemDetailsResult.Comments)
		item.LinkedPRNumber = m.itemDetailsResult.LinkedPRNumber
		item.LinkedPRHeadSHA = m.itemDetailsResult.LinkedPRHeadSHA
		item.LinkedPRReviews = clonePRReviews(m.itemDetailsResult.LinkedPRReviews)
		item.LinkedPRReviewRequests = cloneReviewRequests(m.itemDetailsResult.LinkedPRReviewRequests)
		item.LinkedPRReviewThreadComments = cloneComments(m.itemDetailsResult.LinkedPRReviewThreadComments)
		item.LinkedPRResolvedThreadCount = m.itemDetailsResult.LinkedPRResolvedThreadCount
		item.LinkedPRThreadsOmitted = m.itemDetailsResult.LinkedPRThreadsOmitted
		item.Author = m.itemDetailsResult.Author
		item.Assignees = cloneStrings(m.itemDetailsResult.Assignees)
		item.BlockedBy = cloneDependencies(m.itemDetailsResult.BlockedBy)
	}
	return nil
}

func (m *mockClient) FetchCheckRuns(owner, repo, sha string) ([]gh.CheckRun, error) {
	m.fetchCheckRunsCount++
	if m.checkRunsErr != nil {
		return nil, m.checkRunsErr
	}
	return m.checkRunsResult, nil
}

func (m *mockClient) FetchCombinedStatus(owner, repo, ref string) ([]gh.CommitStatus, error) {
	return nil, nil
}

func (m *mockClient) FetchCheckSuites(owner, repo, sha string) ([]gh.CheckSuite, error) {
	return nil, nil
}

func (m *mockClient) FetchLinkedPR(owner, repo string, issueNumber int) (*gh.PRDetails, error) {
	m.fetchLinkedPRCount++
	return m.linkedPRResult, nil
}

func (m *mockClient) FetchPRMergeable(owner, repo string, prNumber int) (*bool, error) {
	return nil, nil
}

func (m *mockClient) FetchPRMergeableState(owner, repo string, prNumber int) (string, error) {
	return "", nil
}

func (m *mockClient) FetchPRMerged(owner, repo string, prNumber int) (bool, error) {
	return false, nil
}

func (m *mockClient) FetchPRMergeableFields(owner, repo string, prNumber int) (*bool, string, error) {
	return nil, "", nil
}

func (m *mockClient) FetchLabels(owner, repo string, issueNumber int) ([]string, error) {
	m.fetchLabelsCount++
	return m.labelsResult, nil
}

func (m *mockClient) FetchStatusField(projectID string) (*gh.StatusField, error) {
	return &gh.StatusField{FieldID: "SF1", Options: map[string]string{"Research": "opt1"}}, nil
}

func (m *mockClient) RateLimitStats() (rest, graphql gh.RateLimitStats) {
	return gh.RateLimitStats{}, gh.RateLimitStats{}
}

func (m *mockClient) FetchPRClosingIssues(owner, repo string, prNumber int) ([]int, error) {
	m.fetchPRClosingIssuesCount++
	if m.fetchPRClosingIssuesFn != nil {
		return m.fetchPRClosingIssuesFn(owner, repo, prNumber)
	}
	return nil, nil
}

func (m *mockClient) FetchPRReviewHistory(owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return nil, nil
}

func (m *mockClient) FetchPRReviews(owner, repo string, prNumber int) ([]gh.PRReview, error) {
	m.fetchPRReviewsCount++
	if m.fetchPRReviewsFn != nil {
		return m.fetchPRReviewsFn(owner, repo, prNumber)
	}
	return nil, nil
}

func (m *mockClient) FetchPRReviewRequests(owner, repo string, prNumber int) ([]gh.ReviewRequest, error) {
	m.fetchPRReviewRequestsCount++
	if m.fetchPRReviewRequestsFn != nil {
		return m.fetchPRReviewRequestsFn(owner, repo, prNumber)
	}
	return nil, nil
}

func (m *mockClient) FetchPRReviewDecision(owner, repo string, prNumber int) (string, error) {
	m.fetchPRReviewDecisionCount++
	if m.fetchPRReviewDecisionFn != nil {
		return m.fetchPRReviewDecisionFn(owner, repo, prNumber)
	}
	return "", nil
}

func (m *mockClient) FetchProjectItem(owner, repo string, issueNumber int) (*gh.ProjectItem, error) {
	m.fetchProjectItemCount++
	if m.fetchProjectItemFn != nil {
		return m.fetchProjectItemFn(owner, repo, issueNumber)
	}
	if m.projectItemResult != nil {
		cp := *m.projectItemResult
		return &cp, nil
	}
	return nil, nil
}

func (m *mockClient) FetchPRsForSHA(owner, repo, sha string) ([]int, error) {
	m.fetchPRsForSHACount++
	if m.fetchPRsForSHAFn != nil {
		return m.fetchPRsForSHAFn(owner, repo, sha)
	}
	return nil, nil
}

// ---------------------------------------------------------------------------
// Test helpers — Store-based accessors
// ---------------------------------------------------------------------------

var nopLog = func(format string, args ...any) {}

// testGetState returns a deep-copy of the ItemState for (repo, number).
// Fails the test immediately if not found.
func testGetState(t *testing.T, c *CacheImpl, repo string, number int) itemstate.ItemState {
	t.Helper()
	snap, err := c.store.Get(repo, number)
	if err != nil {
		t.Fatalf("testGetState: %s#%d: %v", repo, number, err)
	}
	return snap.State()
}

// testBootstrapFromBoard adapts a *gh.ProjectBoard to BootstrapFromProbe format,
// seeding labels separately via ApplyLabelAdded. Used to migrate tests from the
// removed Bootstrap method without rewriting every individual test call site.
func testBootstrapFromBoard(c *CacheImpl, board *gh.ProjectBoard) {
	probeItems := make([]gh.BoardProbeItem, 0, len(board.Items))
	for _, item := range board.Items {
		probeItems = append(probeItems, gh.BoardProbeItem{
			ContentID:          item.ID,
			ItemID:             item.ItemID,
			Number:             item.Number,
			IsPR:               item.IsPR,
			IsClosed:           item.IsClosed,
			Status:             item.Status,
			Repo:               item.Repo,
			EffectiveUpdatedAt: item.UpdatedAt,
			LinkedPRNumber:     item.LinkedPRNumber,
		})
	}
	c.BootstrapFromProbe(probeItems, board.ProjectID)
	// Apply labels separately — probe results carry no labels.
	for _, item := range board.Items {
		key := ItemKey(item.Repo, item.Number)
		for _, l := range item.Labels {
			c.ApplyLabelAdded(key, l)
		}
	}
}

// testGetSnap returns the Snapshot for (repo, number), exposing Snapshot methods
// like IsTerminal(). Fails the test immediately if not found.
func testGetSnap(t *testing.T, c *CacheImpl, repo string, number int) itemstate.Snapshot {
	t.Helper()
	snap, err := c.store.Get(repo, number)
	if err != nil {
		t.Fatalf("testGetSnap: %s#%d: %v", repo, number, err)
	}
	return snap
}

// testSetDeepFetched marks an item as deep-fetched in the Store by applying
// an ItemDeepFetched mutation with the item's current shallow state.
func testSetDeepFetched(c *CacheImpl, repo string, number int) {
	snap, err := c.store.Get(repo, number)
	if err != nil {
		return
	}
	pi := snapshotToProjectItem(snap)
	c.store.Apply(itemstate.ItemDeepFetched{Repo: repo, Number: number, FreshState: pi})
}

// testIsDeepFetched returns whether the item has a non-zero LastDeepFetchAt.
func testIsDeepFetched(c *CacheImpl, repo string, number int) bool {
	snap, err := c.store.Get(repo, number)
	if err != nil {
		return false
	}
	return !snap.State().LastDeepFetchAt.IsZero()
}

// testSetLinkedPR sets up item (repo, issNum) as linked to prNum in the Store
// so delta handlers can route events by PR number via store.GetByPRKey.
func testSetLinkedPR(c *CacheImpl, repo string, issNum, prNum int) {
	c.store.Apply(itemstate.PRHeadSHAUpdated{Repo: repo, Number: issNum, LinkedPRNum: prNum})
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func seedCache(t *testing.T) *CacheImpl {
	t.Helper()
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
	probeItems := []gh.BoardProbeItem{
		{ContentID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo", Status: "Research"},
		{ContentID: "I_002", ItemID: "PVTI_002", Number: 2, Repo: "owner/repo", Status: "Plan"},
	}
	c.BootstrapFromProbe(probeItems, testProjectID)
	c.SetStatusFieldID(testStatusFieldID)
	return c
}

// ---------------------------------------------------------------------------
// Bootstrap / FetchProjectBoard tests
// ---------------------------------------------------------------------------

// TestBootstrapNotifiesObserver verifies that BootstrapFromProbe fires observer
// notifications for every item, matching production ordering in engine/poll.go
// where observers are subscribed before bootstrap is called.
func TestBootstrapNotifiesObserver(t *testing.T) {
	store := itemstate.NewStore(nil)

	var mu sync.Mutex
	var received []itemstate.Change
	// Subscribe BEFORE bootstrap — matching production ordering in engine/poll.go.
	store.Subscribe(itemstate.ObserverFunc(func(c itemstate.Change, _ itemstate.Snapshot) {
		mu.Lock()
		received = append(received, c)
		mu.Unlock()
	}))

	mc := &mockClient{}
	c := NewCacheImpl(mc, store, nopLog)

	// Use non-closed items so no TerminalFlagSet mutations fire (which would add
	// extra notifications and complicate the count assertion).
	probeItems := []gh.BoardProbeItem{
		{ContentID: "I_1", ItemID: "PVTI_1", Number: 1, Repo: "owner/repo", Status: "Research"},
		{ContentID: "I_2", ItemID: "PVTI_2", Number: 2, Repo: "owner/repo", Status: "Implement"},
	}
	c.BootstrapFromProbe(probeItems, "PID")

	mu.Lock()
	got := len(received)
	mu.Unlock()

	if got != 2 {
		t.Fatalf("expected 2 observer Changes after BootstrapFromProbe, got %d", got)
	}
	for _, ch := range received {
		if ch.Fields == 0 {
			t.Errorf("Change for #%d has zero Fields; want non-zero", ch.Number)
		}
	}
}

func TestNewCacheImplNilStorePanic(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("NewCacheImpl(adapter, nil, logFn) should have panicked")
		}
		msg, ok := r.(string)
		if !ok || msg != "boardcache.NewCacheImpl: store must not be nil" {
			t.Errorf("unexpected panic value: %v", r)
		}
	}()
	NewCacheImpl(&mockClient{}, nil, nopLog)
}

func TestFetchProjectBoardFallsBackWhenEmpty(t *testing.T) {
	mc := &mockClient{projectBoardResult: &gh.ProjectBoard{
		ProjectID: "PID", Items: []gh.ProjectItem{{Number: 5, Repo: "o/r"}},
	}}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	board, err := c.FetchProjectBoard("o", "r", 1, "organization")
	if err != nil {
		t.Fatalf("FetchProjectBoard: %v", err)
	}
	if len(board.Items) != 1 || board.Items[0].Number != 5 {
		t.Error("expected fallback board item #5")
	}
}

// ---------------------------------------------------------------------------
// FetchItemDetails — cache miss → fallback → populate
// ---------------------------------------------------------------------------

func TestFetchItemDetailsFallbackPopulatesCache(t *testing.T) {
	mc := &mockClient{
		itemDetailsResult: &gh.ProjectItem{
			Body:           "body text",
			Author:         "alice",
			LinkedPRNumber: 99,
			Comments: []gh.Comment{
				{ID: "C1", DatabaseID: 1, Author: "bob", Body: "hello"},
			},
		},
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items:     []gh.ProjectItem{{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}},
	})

	item := gh.ProjectItem{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}
	if err := c.FetchItemDetails(&item); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}
	if item.Body != "body text" {
		t.Errorf("want body 'body text', got %q", item.Body)
	}
	if len(item.Comments) != 1 {
		t.Errorf("want 1 comment, got %d", len(item.Comments))
	}
	if item.LinkedPRNumber != 99 {
		t.Errorf("want LinkedPRNumber 99, got %d", item.LinkedPRNumber)
	}
	if mc.fetchItemDetailsCount != 1 {
		t.Errorf("expected exactly 1 fallback call, got %d", mc.fetchItemDetailsCount)
	}

	// Second call — must be served from cache without another fallback call.
	item2 := gh.ProjectItem{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}
	if err := c.FetchItemDetails(&item2); err != nil {
		t.Fatalf("FetchItemDetails second: %v", err)
	}
	if mc.fetchItemDetailsCount != 1 {
		t.Errorf("expected no additional fallback calls, got %d", mc.fetchItemDetailsCount)
	}
	if item2.Body != "body text" {
		t.Errorf("second call: want body 'body text', got %q", item2.Body)
	}
}

// ---------------------------------------------------------------------------
// FetchItemDetails — staleness gate (item.UpdatedAt vs LastSeenSourceUpdatedAt)
// ---------------------------------------------------------------------------

// When the board's pi.UpdatedAt advances past LastSeenSourceUpdatedAt, the
// cache must fall through to a real GraphQL fetch instead of serving frozen
// deep state. This guards against the regression where bot reviews land on
// the linked PR after the first deep-fetch and the cache serves the empty
// LinkedPRReviews slice forever, leaving the review gate permanently unmet.
func TestFetchItemDetailsCacheStaleRefetches(t *testing.T) {
	t0 := time.Date(2026, 5, 9, 2, 47, 0, 0, time.UTC)
	t1 := t0.Add(7 * time.Minute) // simulates a PR review submitted later
	mc := &mockClient{
		itemDetailsResult: &gh.ProjectItem{
			Number: 12, Repo: "owner/repo",
			Body:           "body v1",
			LinkedPRNumber: 33,
		},
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{{
			ID: "I_12", Number: 12, Repo: "owner/repo", Status: "Review",
			UpdatedAt: t0,
		}},
	})

	// First call: cache miss → fallback populates and records LastSeen=t0.
	item := gh.ProjectItem{ID: "I_12", Number: 12, Repo: "owner/repo", Status: "Review", UpdatedAt: t0}
	if err := c.FetchItemDetails(&item); err != nil {
		t.Fatalf("FetchItemDetails(first): %v", err)
	}
	if mc.fetchItemDetailsCount != 1 {
		t.Fatalf("first call: want 1 fallback, got %d", mc.fetchItemDetailsCount)
	}

	// Second call with same UpdatedAt: cache hit, no extra fallback.
	item2 := gh.ProjectItem{ID: "I_12", Number: 12, Repo: "owner/repo", Status: "Review", UpdatedAt: t0}
	if err := c.FetchItemDetails(&item2); err != nil {
		t.Fatalf("FetchItemDetails(second): %v", err)
	}
	if mc.fetchItemDetailsCount != 1 {
		t.Fatalf("second call (fresh): want 1 fallback, got %d", mc.fetchItemDetailsCount)
	}

	// Third call with bumped UpdatedAt: cache stale, fallback must be re-invoked.
	mc.itemDetailsResult.Body = "body v2"
	mc.itemDetailsResult.LinkedPRReviews = []gh.PRReview{{Author: "copilot", State: "COMMENTED"}}
	item3 := gh.ProjectItem{ID: "I_12", Number: 12, Repo: "owner/repo", Status: "Review", UpdatedAt: t1}
	if err := c.FetchItemDetails(&item3); err != nil {
		t.Fatalf("FetchItemDetails(third): %v", err)
	}
	if mc.fetchItemDetailsCount != 2 {
		t.Fatalf("third call (stale): want 2 fallback, got %d", mc.fetchItemDetailsCount)
	}
	if item3.Body != "body v2" {
		t.Errorf("third call: stale data served, want body 'body v2', got %q", item3.Body)
	}
	if len(item3.LinkedPRReviews) != 1 || item3.LinkedPRReviews[0].State != "COMMENTED" {
		t.Errorf("third call: stale reviews served, got %+v", item3.LinkedPRReviews)
	}

	// Fourth call with same UpdatedAt as third: now fresh again, no extra fallback.
	item4 := gh.ProjectItem{ID: "I_12", Number: 12, Repo: "owner/repo", Status: "Review", UpdatedAt: t1}
	if err := c.FetchItemDetails(&item4); err != nil {
		t.Fatalf("FetchItemDetails(fourth): %v", err)
	}
	if mc.fetchItemDetailsCount != 2 {
		t.Errorf("fourth call (re-fresh): want 2 fallback, got %d", mc.fetchItemDetailsCount)
	}
}

// TestFetchItemDetailsCacheHit_PopulatesLinkedPRHeadSHA is the #1325 regression
// test: on a genuine cache hit, copyDeepFieldsFromState must populate
// LinkedPRHeadSHA from the store's ItemState.LinkedPR.HeadSHA, not leave it at
// its zero value. Before the fix, copyDeepFieldsFromState copied
// LinkedPRNumber from the same s.LinkedPR struct but never LinkedPRHeadSHA,
// so this test fails against unmodified main (item2.LinkedPRHeadSHA == "").
func TestFetchItemDetailsCacheHit_PopulatesLinkedPRHeadSHA(t *testing.T) {
	t0 := time.Date(2026, 5, 9, 2, 47, 0, 0, time.UTC)
	mc := &mockClient{
		itemDetailsResult: &gh.ProjectItem{
			Number: 12, Repo: "owner/repo",
			Body:            "body v1",
			LinkedPRNumber:  33,
			LinkedPRHeadSHA: "sha_first",
		},
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{{
			ID: "I_12", Number: 12, Repo: "owner/repo", Status: "Review",
			UpdatedAt: t0,
		}},
	})

	// First call: cache miss → fallback populates LinkedPRHeadSHA, which
	// FetchItemDetails separately persists into the store via PRHeadSHAUpdated.
	item := gh.ProjectItem{ID: "I_12", Number: 12, Repo: "owner/repo", Status: "Review", UpdatedAt: t0}
	if err := c.FetchItemDetails(&item); err != nil {
		t.Fatalf("FetchItemDetails(first): %v", err)
	}
	if mc.fetchItemDetailsCount != 1 {
		t.Fatalf("first call: want 1 fallback, got %d", mc.fetchItemDetailsCount)
	}
	if item.LinkedPRHeadSHA != "sha_first" {
		t.Fatalf("first call: want LinkedPRHeadSHA %q, got %q", "sha_first", item.LinkedPRHeadSHA)
	}

	// Second call, same UpdatedAt, a fresh/zeroed *gh.ProjectItem — must be a
	// genuine cache hit (no extra fallback call) whose returned
	// LinkedPRHeadSHA still matches the seeded value, sourced from the store's
	// cached ItemState.LinkedPR.HeadSHA rather than a re-fetch.
	item2 := gh.ProjectItem{ID: "I_12", Number: 12, Repo: "owner/repo", Status: "Review", UpdatedAt: t0}
	if err := c.FetchItemDetails(&item2); err != nil {
		t.Fatalf("FetchItemDetails(second): %v", err)
	}
	if mc.fetchItemDetailsCount != 1 {
		t.Fatalf("second call (cache hit): want 1 fallback, got %d", mc.fetchItemDetailsCount)
	}
	if item2.LinkedPRHeadSHA != "sha_first" {
		t.Errorf("second call (cache hit): want LinkedPRHeadSHA %q, got %q", "sha_first", item2.LinkedPRHeadSHA)
	}
	if item2.LinkedPRNumber != 33 {
		t.Errorf("second call (cache hit): want LinkedPRNumber 33, got %d", item2.LinkedPRNumber)
	}
}

// IsItemCacheFresh is the public probe used by the poll loop's log line. It
// must agree with FetchItemDetails on what counts as a cache hit.
func TestIsItemCacheFreshAgreesWithFetch(t *testing.T) {
	t0 := time.Date(2026, 5, 9, 2, 47, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	mc := &mockClient{itemDetailsResult: &gh.ProjectItem{Number: 5, Repo: "owner/repo"}}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, &gh.ProjectBoard{ProjectID: "PID", Items: []gh.ProjectItem{{
		ID: "I_5", Number: 5, Repo: "owner/repo", Status: "Plan", UpdatedAt: t0,
	}}})

	// Pre-deep-fetch: never deep-fetched → not fresh.
	if c.IsItemCacheFresh("owner/repo", 5, Evidence{Overall: t0}) {
		t.Error("pre-fetch: want stale, got fresh")
	}

	// Populate cache.
	item := gh.ProjectItem{ID: "I_5", Number: 5, Repo: "owner/repo", Status: "Plan", UpdatedAt: t0}
	if err := c.FetchItemDetails(&item); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}

	// Same UpdatedAt → fresh.
	if !c.IsItemCacheFresh("owner/repo", 5, Evidence{Overall: t0}) {
		t.Error("post-fetch same updatedAt: want fresh, got stale")
	}
	// Bumped UpdatedAt → stale.
	if c.IsItemCacheFresh("owner/repo", 5, Evidence{Overall: t1}) {
		t.Error("post-fetch bumped updatedAt: want stale, got fresh")
	}
	// Zero source updatedAt → fresh (no signal to invalidate).
	if !c.IsItemCacheFresh("owner/repo", 5, Evidence{}) {
		t.Error("zero source updatedAt: want fresh (no signal), got stale")
	}
}

func TestCacheIsStale(t *testing.T) {
	t0 := time.Date(2026, 5, 9, 2, 47, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	cases := []struct {
		name             string
		source, lastSeen time.Time
		wantStale        bool
	}{
		{"both zero", time.Time{}, time.Time{}, false},
		{"source zero, lastSeen set", time.Time{}, t0, false},
		{"source set, lastSeen zero (legacy)", t0, time.Time{}, true},
		{"source equals lastSeen", t0, t0, false},
		{"source before lastSeen", t0, t1, false},
		{"source after lastSeen", t1, t0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := itemstate.ItemState{LastSeenSourceUpdatedAt: tc.lastSeen}
			if got := cacheIsStale(Evidence{Overall: tc.source}, s); got != tc.wantStale {
				t.Errorf("cacheIsStale(%v, %v) = %v, want %v", tc.source, tc.lastSeen, got, tc.wantStale)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Delta: issue_comment.created — idempotent by DatabaseID
// ---------------------------------------------------------------------------

func issueCommentPayloadJSON(action, repo string, issueNum int, nodeID string, dbID int, body, user string) []byte {
	p := issueCommentPayload{Action: action}
	p.Repository.FullName = repo
	p.Issue.Number = issueNum
	p.Comment.NodeID = nodeID
	p.Comment.DatabaseID = dbID
	p.Comment.Body = body
	p.Comment.User.Login = user
	p.Comment.CreatedAt = time.Now().Format(time.RFC3339)
	b, _ := json.Marshal(p)
	return b
}

func TestDeltaIssueCommentCreated(t *testing.T) {
	c := seedCache(t)

	payload := issueCommentPayloadJSON("created", "owner/repo", 1, "C_abc", 100, "test comment", "alice")
	c.ApplyDelta("issue_comment", payload)

	s := testGetState(t, c, "owner/repo", 1)
	if len(s.Comments) != 1 || s.Comments[0].ID != "C_abc" {
		t.Errorf("expected comment C_abc, got %+v", s.Comments)
	}
}

func TestDeltaIssueCommentCreatedIdempotent(t *testing.T) {
	c := seedCache(t)

	payload := issueCommentPayloadJSON("created", "owner/repo", 1, "C_abc", 100, "test", "alice")
	c.ApplyDelta("issue_comment", payload)
	c.ApplyDelta("issue_comment", payload) // duplicate

	s := testGetState(t, c, "owner/repo", 1)
	if len(s.Comments) != 1 {
		t.Errorf("expected exactly 1 comment after duplicate, got %d", len(s.Comments))
	}
}

// ---------------------------------------------------------------------------
// Delta: issues.labeled / unlabeled — set membership
// ---------------------------------------------------------------------------

func issuesLabeledPayloadJSON(action, repo string, issueNum int, label string) []byte {
	p := issuesPayload{Action: action}
	p.Repository.FullName = repo
	p.Issue.Number = issueNum
	p.Label.Name = label
	b, _ := json.Marshal(p)
	return b
}

func TestDeltaIssuesLabeled(t *testing.T) {
	c := seedCache(t)
	payload := issuesLabeledPayloadJSON("labeled", "owner/repo", 1, "bug")
	c.ApplyDelta("issues", payload)

	s := testGetState(t, c, "owner/repo", 1)
	labels := cloneStrings(s.Labels)

	found := false
	for _, l := range labels {
		if l == "bug" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected label 'bug', got %v", labels)
	}
}

func TestDeltaIssuesLabeledIdempotent(t *testing.T) {
	c := seedCache(t)
	payload := issuesLabeledPayloadJSON("labeled", "owner/repo", 1, "enhancement")
	c.ApplyDelta("issues", payload)
	c.ApplyDelta("issues", payload) // add same label twice

	s := testGetState(t, c, "owner/repo", 1)
	count := 0
	for _, l := range s.Labels {
		if l == "enhancement" {
			count++
		}
	}

	if count != 1 {
		t.Errorf("label 'enhancement' should appear exactly once, got %d", count)
	}
}

func TestDeltaIssuesUnlabeled(t *testing.T) {
	c := seedCache(t)
	c.ApplyLabelAdded(ItemKey("owner/repo", 1), "enhancement")
	payload := issuesLabeledPayloadJSON("unlabeled", "owner/repo", 1, "enhancement")
	c.ApplyDelta("issues", payload)

	s := testGetState(t, c, "owner/repo", 1)
	for _, l := range s.Labels {
		if l == "enhancement" {
			t.Error("label 'enhancement' should have been removed")
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Delta: pull_request — update PR details (LinkedPRState) and SHA index in Store
// ---------------------------------------------------------------------------

func pullRequestPayloadJSON(action, repo string, prNum int, sha, state string, merged, draft bool) []byte {
	p := pullRequestPayload{Action: action}
	p.Repository.FullName = repo
	p.PullRequest.Number = prNum
	p.PullRequest.Title = "Test PR Title"
	p.PullRequest.Head.SHA = sha
	p.PullRequest.State = state
	p.PullRequest.Merged = merged
	p.PullRequest.Draft = draft
	b, _ := json.Marshal(p)
	return b
}

func TestDeltaPullRequestOpened(t *testing.T) {
	c := seedCache(t)
	// Set item #1 as linked to PR #42 so the delta handler routes correctly.
	testSetLinkedPR(c, "owner/repo", 1, 42)

	payload := pullRequestPayloadJSON("opened", "owner/repo", 42, "sha123", "open", false, false)
	c.ApplyDelta("pull_request", payload)

	s := testGetState(t, c, "owner/repo", 1)
	if s.LinkedPR == nil || s.LinkedPR.Number != 42 {
		t.Fatalf("expected LinkedPR.Number=42 after pull_request.opened, got %v", s.LinkedPR)
	}
	if s.LinkedPR.HeadSHA != "sha123" {
		t.Errorf("expected HeadSHA sha123, got %q", s.LinkedPR.HeadSHA)
	}
	if s.LinkedPR.Title == "" {
		t.Errorf("expected non-empty LinkedPR.Title after pull_request.opened")
	}
}

func TestDeltaPullRequestSynchronizeUpdatesShaTKey(t *testing.T) {
	c := seedCache(t)
	testSetLinkedPR(c, "owner/repo", 1, 42)

	// Initial SHA.
	c.ApplyDelta("pull_request", pullRequestPayloadJSON("opened", "owner/repo", 42, "sha_old", "open", false, false))
	// New push — SHA changes.
	c.ApplyDelta("pull_request", pullRequestPayloadJSON("synchronize", "owner/repo", 42, "sha_new", "open", false, false))

	s := testGetState(t, c, "owner/repo", 1)
	if s.LinkedPR != nil && s.LinkedPR.HeadSHA == "sha_old" {
		t.Error("old SHA should have been replaced in item's LinkedPR.HeadSHA")
	}
	if s.LinkedPR == nil || s.LinkedPR.HeadSHA != "sha_new" {
		t.Error("new SHA should be stored in item's LinkedPR.HeadSHA")
	}
}

// ---------------------------------------------------------------------------
// Delta: pull_request_review.submitted — upsert by DatabaseID
// ---------------------------------------------------------------------------

func pullRequestReviewPayloadJSON(action, repo string, prNum, reviewID int, state, login string) []byte {
	p := pullRequestReviewPayload{Action: action}
	p.Repository.FullName = repo
	p.PullRequest.Number = prNum
	p.Review.DatabaseID = reviewID
	p.Review.State = state
	p.Review.User.Login = login
	b, _ := json.Marshal(p)
	return b
}

func TestDeltaPullRequestReviewSubmitted(t *testing.T) {
	c := seedCache(t)
	testSetLinkedPR(c, "owner/repo", 1, 42)

	payload := pullRequestReviewPayloadJSON("submitted", "owner/repo", 42, 1001, "approved", "alice")
	c.ApplyDelta("pull_request_review", payload)

	s := testGetState(t, c, "owner/repo", 1)
	var reviews []gh.PRReview
	if s.LinkedPR != nil {
		reviews = clonePRReviews(s.LinkedPR.Reviews)
	}

	if len(reviews) != 1 || reviews[0].Author != "alice" || reviews[0].State != "APPROVED" {
		t.Errorf("unexpected reviews: %+v", reviews)
	}
}

func TestDeltaPullRequestReviewSubmittedUpsert(t *testing.T) {
	c := seedCache(t)
	testSetLinkedPR(c, "owner/repo", 1, 42)

	// First review: changes_requested.
	c.ApplyDelta("pull_request_review", pullRequestReviewPayloadJSON("submitted", "owner/repo", 42, 1001, "changes_requested", "alice"))
	// Second review with same ID: approve (author re-reviews).
	c.ApplyDelta("pull_request_review", pullRequestReviewPayloadJSON("submitted", "owner/repo", 42, 1001, "approved", "alice"))

	s := testGetState(t, c, "owner/repo", 1)
	var reviews []gh.PRReview
	if s.LinkedPR != nil {
		reviews = clonePRReviews(s.LinkedPR.Reviews)
	}

	if len(reviews) != 1 {
		t.Errorf("upsert: expected 1 review after re-review, got %d", len(reviews))
	}
	if len(reviews) > 0 && reviews[0].State != "APPROVED" {
		t.Errorf("expected APPROVED state after upsert, got %q", reviews[0].State)
	}
}

// ---------------------------------------------------------------------------
// Delta: pull_request_review_comment.created — idempotent by NodeID
// ---------------------------------------------------------------------------

func pullRequestReviewCommentPayloadJSON(action, repo string, prNum, dbID int, nodeID, body, user string) []byte {
	p := pullRequestReviewCommentPayload{Action: action}
	p.Repository.FullName = repo
	p.PullRequest.Number = prNum
	p.Comment.NodeID = nodeID
	p.Comment.DatabaseID = dbID
	p.Comment.Body = body
	p.Comment.User.Login = user
	p.Comment.CreatedAt = time.Now().Format(time.RFC3339)
	p.Comment.DiffHunk = "@@ -1,3 +1,4 @@"
	p.Comment.Path = "main.go"
	b, _ := json.Marshal(p)
	return b
}

func TestDeltaPullRequestReviewCommentCreated(t *testing.T) {
	c := seedCache(t)
	testSetLinkedPR(c, "owner/repo", 1, 42)

	payload := pullRequestReviewCommentPayloadJSON("created", "owner/repo", 42, 200, "RC_node_1", "looks good", "bob")
	c.ApplyDelta("pull_request_review_comment", payload)

	s := testGetState(t, c, "owner/repo", 1)
	var comments []gh.Comment
	if s.LinkedPR != nil {
		comments = cloneComments(s.LinkedPR.ThreadComments)
	}

	if len(comments) != 1 || comments[0].ID != "RC_node_1" || comments[0].Author != "bob" {
		t.Errorf("unexpected review thread comments: %+v", comments)
	}
}

func TestDeltaPullRequestReviewCommentCreatedIdempotent(t *testing.T) {
	c := seedCache(t)
	testSetLinkedPR(c, "owner/repo", 1, 42)

	payload := pullRequestReviewCommentPayloadJSON("created", "owner/repo", 42, 200, "RC_node_1", "looks good", "bob")
	c.ApplyDelta("pull_request_review_comment", payload)
	c.ApplyDelta("pull_request_review_comment", payload) // duplicate

	s := testGetState(t, c, "owner/repo", 1)
	var count int
	if s.LinkedPR != nil {
		count = len(s.LinkedPR.ThreadComments)
	}

	if count != 1 {
		t.Errorf("expected exactly 1 review thread comment after duplicate, got %d", count)
	}
}

// ---------------------------------------------------------------------------
// Delta: check_run.completed — upsert by ID
// ---------------------------------------------------------------------------

func checkRunPayloadJSON(action, repo string, id int64, name, status, conclusion, sha string) []byte {
	p := checkRunPayload{Action: action}
	p.Repository.FullName = repo
	p.CheckRun.ID = id
	p.CheckRun.Name = name
	p.CheckRun.Status = status
	p.CheckRun.Conclusion = conclusion
	p.CheckRun.HeadSHA = sha
	b, _ := json.Marshal(p)
	return b
}

func TestDeltaCheckRunCompleted(t *testing.T) {
	c := seedCache(t)
	payload := checkRunPayloadJSON("completed", "owner/repo", 9001, "build", "completed", "success", "sha_abc")
	c.ApplyDelta("check_run", payload)

	// Runs are now held in Store.pendingCheckRuns (pre-linkage) — read via CheckRunsBySHA.
	runs := c.store.CheckRunsBySHA("sha_abc")

	if len(runs) != 1 || runs[0].ID != 9001 || runs[0].Conclusion != "success" {
		t.Errorf("unexpected check runs: %+v", runs)
	}
}

func TestDeltaCheckRunUpsertById(t *testing.T) {
	c := seedCache(t)
	// First run: failure.
	c.ApplyDelta("check_run", checkRunPayloadJSON("completed", "owner/repo", 9001, "build", "completed", "failure", "sha_abc"))
	// Same ID: success (re-run).
	c.ApplyDelta("check_run", checkRunPayloadJSON("completed", "owner/repo", 9001, "build", "completed", "success", "sha_abc"))

	// Runs are now held in Store.pendingCheckRuns — read via CheckRunsBySHA.
	runs := c.store.CheckRunsBySHA("sha_abc")

	if len(runs) != 1 {
		t.Errorf("upsert: expected 1 run after re-run, got %d", len(runs))
	}
	if len(runs) > 0 && runs[0].Conclusion != "success" {
		t.Errorf("expected success after upsert, got %q", runs[0].Conclusion)
	}
}

// ---------------------------------------------------------------------------
// Delta: projects_v2_item.edited — updates Status via ItemID
// ---------------------------------------------------------------------------

// Identifiers the test cache is seeded with (seedCache): the board's own
// project node ID and Status field node ID. Payload builders carry them the way
// a real delivery does (#2345); an event without them is not applied.
const (
	testProjectID     = "PID"
	testStatusFieldID = "SFID"
)

func projectsV2ItemPayloadJSON(action, itemID, statusName string) []byte {
	p := projectsV2ItemPayload{Action: lenientString(action)}
	p.ProjectsV2Item.NodeID = lenientString(itemID)
	p.ProjectsV2Item.ProjectNodeID = testProjectID
	p.Changes.FieldValue.FieldNodeID = testStatusFieldID
	p.Changes.FieldValue.FieldType = "single_select"
	p.Changes.FieldValue.To, _ = json.Marshal(map[string]string{"name": statusName})
	b, _ := json.Marshal(p)
	return b
}

func TestDeltaProjectsV2ItemEdited(t *testing.T) {
	c := seedCache(t)
	// Item #1 has ItemID "PVTI_001", status "Research".
	payload := projectsV2ItemPayloadJSON("edited", "PVTI_001", "Plan")
	c.ApplyDelta("projects_v2_item", payload)

	s := testGetState(t, c, "owner/repo", 1)
	if s.Status != "Plan" {
		t.Errorf("expected status 'Plan', got %q", s.Status)
	}
}

// ---------------------------------------------------------------------------
// FetchCheckRuns — cache miss → fallback → populate
// ---------------------------------------------------------------------------

func TestFetchCheckRunsFallback(t *testing.T) {
	mc := &mockClient{checkRunsResult: []gh.CheckRun{{ID: 42, Name: "test", Status: "completed", Conclusion: "success"}}}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)

	runs, err := c.FetchCheckRuns("owner", "repo", "sha_xyz")
	if err != nil {
		t.Fatalf("FetchCheckRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != 42 {
		t.Errorf("unexpected runs: %+v", runs)
	}
	if mc.fetchCheckRunsCount != 1 {
		t.Errorf("expected 1 fallback call, got %d", mc.fetchCheckRunsCount)
	}

	// Second call — from cache.
	runs2, err := c.FetchCheckRuns("owner", "repo", "sha_xyz")
	if err != nil {
		t.Fatalf("FetchCheckRuns second: %v", err)
	}
	if mc.fetchCheckRunsCount != 1 {
		t.Errorf("expected no additional fallback, got %d", mc.fetchCheckRunsCount)
	}
	if len(runs2) != 1 {
		t.Errorf("expected 1 cached run, got %d", len(runs2))
	}
}

// TestFetchPRReviewDecisionAlwaysDelegates verifies CacheImpl.FetchPRReviewDecision
// never caches — every call must reach the fallback, mirroring FetchPRReviews'/
// FetchPRReviewRequests' "review state is highly volatile" no-caching rationale.
func TestFetchPRReviewDecisionAlwaysDelegates(t *testing.T) {
	mc := &mockClient{fetchPRReviewDecisionFn: func(owner, repo string, prNumber int) (string, error) {
		return "APPROVED", nil
	}}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)

	decision, err := c.FetchPRReviewDecision("owner", "repo", 42)
	if err != nil {
		t.Fatalf("FetchPRReviewDecision: %v", err)
	}
	if decision != "APPROVED" {
		t.Errorf("decision = %q, want APPROVED", decision)
	}
	if mc.fetchPRReviewDecisionCount != 1 {
		t.Errorf("expected 1 fallback call, got %d", mc.fetchPRReviewDecisionCount)
	}

	// Second call must also hit the fallback — no caching.
	if _, err := c.FetchPRReviewDecision("owner", "repo", 42); err != nil {
		t.Fatalf("FetchPRReviewDecision second: %v", err)
	}
	if mc.fetchPRReviewDecisionCount != 2 {
		t.Errorf("expected 2 fallback calls (no caching), got %d", mc.fetchPRReviewDecisionCount)
	}
}

// TestFetchCheckRuns_StaleCachedFailure_RefetchesLive is the #958 leg 3
// regression: a cached failed check run must not be trusted blindly.
// FetchCheckRuns must refetch live before returning a FAILED classification,
// so a stale cached failure can't shadow a fresh green/pending status
// forever on a webhook-less deployment (no check_run webhook to refresh it).
func TestFetchCheckRuns_StaleCachedFailure_RefetchesLive(t *testing.T) {
	store := itemstate.NewStore(nil)
	store.Apply(itemstate.CheckRunCompleted{
		Repo: "owner/repo",
		SHA:  "sha_stale",
		Run:  gh.CheckRun{ID: 1, Name: "build", Status: "completed", Conclusion: "failure"},
	})

	// Live GitHub now reports the same failed run superseded by a fresh
	// pending rerun of the same name.
	mc := &mockClient{checkRunsResult: []gh.CheckRun{
		{ID: 1, Name: "build", Status: "completed", Conclusion: "failure"},
		{ID: 2, Name: "build", Status: "in_progress"},
	}}
	c := NewCacheImpl(mc, store, nopLog)

	runs, err := c.FetchCheckRuns("owner", "repo", "sha_stale")
	if err != nil {
		t.Fatalf("FetchCheckRuns: %v", err)
	}
	if mc.fetchCheckRunsCount != 1 {
		t.Errorf("expected a live refetch when the cached classification is FAILED, got %d calls", mc.fetchCheckRunsCount)
	}
	if len(runs) != 2 {
		t.Errorf("expected the live (refreshed) run set, got %+v", runs)
	}
}

// TestFetchCheckRuns_CachedPending_ConfirmedLive pins #2180 (superseding the
// #1303 per-caller prime): a cached PENDING set is not trusted on its own — a
// check completion moves no updatedAt and, without a webhook, nothing else
// supersedes the snapshot. The read goes live and the fresh result is served.
func TestFetchCheckRuns_CachedPending_ConfirmedLive(t *testing.T) {
	store := itemstate.NewStore(nil)
	store.Apply(itemstate.CheckRunCompleted{
		Repo: "owner/repo",
		SHA:  "sha_pending",
		Run:  gh.CheckRun{ID: 1, Name: "build", Status: "in_progress"},
	})

	mc := &mockClient{checkRunsResult: []gh.CheckRun{
		{ID: 1, Name: "build", Status: "completed", Conclusion: "success"},
	}}
	c := NewCacheImpl(mc, store, nopLog)

	runs, err := c.FetchCheckRuns("owner", "repo", "sha_pending")
	if err != nil {
		t.Fatalf("FetchCheckRuns: %v", err)
	}
	if mc.fetchCheckRunsCount != 1 {
		t.Fatalf("a cached PENDING set must be confirmed live, got %d GitHub calls", mc.fetchCheckRunsCount)
	}
	if status, _, _ := gh.ClassifyCheckRuns(runs); status != gh.CheckRunsReady {
		t.Errorf("expected the live (completed) run set, got status=%v runs=%+v", status, runs)
	}
	// The completed set is now READY in the store: served without another call.
	if _, err := c.FetchCheckRuns("owner", "repo", "sha_pending"); err != nil {
		t.Fatalf("second FetchCheckRuns: %v", err)
	}
	if mc.fetchCheckRunsCount != 1 {
		t.Errorf("a cached READY set must be served from cache, got %d calls", mc.fetchCheckRunsCount)
	}
}

// TestFetchCheckRuns_PendingConfirmedRecently_NotRefetched pins the cost bound:
// a PENDING set that was live-confirmed moments ago is served, so several
// readers in one poll cost one REST call.
func TestFetchCheckRuns_PendingConfirmedRecently_NotRefetched(t *testing.T) {
	mc := &mockClient{checkRunsResult: []gh.CheckRun{
		{ID: 1, Name: "build", Status: "in_progress"},
	}}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)

	for i := 0; i < 4; i++ {
		if _, err := c.FetchCheckRuns("owner", "repo", "sha_pending"); err != nil {
			t.Fatalf("FetchCheckRuns #%d: %v", i, err)
		}
	}
	if mc.fetchCheckRunsCount != 1 {
		t.Errorf("repeated reads of a recently confirmed PENDING head cost %d GitHub calls, want 1", mc.fetchCheckRunsCount)
	}
}

// ---------------------------------------------------------------------------
// FetchLabels — from cache
// ---------------------------------------------------------------------------

func TestFetchLabelsFromCache(t *testing.T) {
	c := seedCache(t)
	c.ApplyLabelAdded(ItemKey("owner/repo", 1), "enhancement")
	labels, err := c.FetchLabels("owner", "repo", 1)
	if err != nil {
		t.Fatalf("FetchLabels: %v", err)
	}
	if len(labels) != 1 || labels[0] != "enhancement" {
		t.Errorf("unexpected labels: %v", labels)
	}
}

func TestFetchLabelsFallbackOnMiss(t *testing.T) {
	mc := &mockClient{labelsResult: []string{"foo"}}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	// No bootstrap — empty cache.
	labels, err := c.FetchLabels("owner", "repo", 99)
	if err != nil {
		t.Fatalf("FetchLabels: %v", err)
	}
	if mc.fetchLabelsCount != 1 {
		t.Errorf("expected 1 fallback call, got %d", mc.fetchLabelsCount)
	}
	if len(labels) != 1 || labels[0] != "foo" {
		t.Errorf("unexpected labels: %v", labels)
	}
}

// ---------------------------------------------------------------------------
// Reconcile — wholesale replace, drift logging
// ---------------------------------------------------------------------------

func TestReconcileReplacesShallowData(t *testing.T) {
	var logBuf strings.Builder
	logFn := func(format string, args ...any) {
		logBuf.WriteString(format)
	}
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), logFn)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			{ID: "I_1", ItemID: "PVTI_1", Number: 1, Repo: "owner/repo", Status: "Research"},
		},
	})

	// Reconcile with updated status.
	c.Reconcile(&gh.ProjectBoard{
		ProjectID: "PID", Title: "T", OwnerType: "organization",
		Items: []gh.ProjectItem{
			{ID: "I_1", ItemID: "PVTI_1", Number: 1, Repo: "owner/repo", Status: "Plan"},
		},
	})

	s := testGetState(t, c, "owner/repo", 1)
	if s.Status != "Plan" {
		t.Errorf("expected status 'Plan' after reconcile, got %q", s.Status)
	}
	if !strings.Contains(logBuf.String(), "reconciliation") {
		t.Errorf("expected [reconciliation] log, got: %q", logBuf.String())
	}
}

func TestReconcilePreservesDeepFields(t *testing.T) {
	c := seedCache(t)
	// Set comments and mark as deep-fetched via ItemDeepFetched mutation.
	snap, _ := c.store.Get("owner/repo", 1)
	pi := snapshotToProjectItem(snap)
	pi.Comments = []gh.Comment{{ID: "C1", Body: "preserved"}}
	c.store.Apply(itemstate.ItemDeepFetched{Repo: "owner/repo", Number: 1, FreshState: pi})

	c.Reconcile(&gh.ProjectBoard{
		ProjectID: "PID", Title: "T", OwnerType: "organization",
		Items: []gh.ProjectItem{
			{ID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo", Status: "Plan"},
		},
	})

	s := testGetState(t, c, "owner/repo", 1)
	preserved := len(s.Comments) == 1 && s.Comments[0].ID == "C1"
	deepFetched := !s.LastDeepFetchAt.IsZero()

	if !preserved {
		t.Error("expected deep-fetched comments to be preserved after reconcile")
	}
	if !deepFetched {
		t.Error("expected LastDeepFetchAt to be preserved after reconcile")
	}
}

func TestReconcilePreservesDeepCacheOnLinkageChange(t *testing.T) {
	// Linkage drift detection (LinkedPRNumberShallow ≠ cached LinkedPR.Number)
	// was removed from Reconcile and moved to the probe loop (runProbeAndDeepFetch).
	// Reconcile must now preserve the deep cache even when LinkedPRNumberShallow changes.
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			{ID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo", Status: "Research",
				LinkedPRNumber: 0, LinkedPRNumberShallow: 0},
		},
	})

	testSetDeepFetched(c, "owner/repo", 1)

	// Reconcile with new LinkedPRNumberShallow value — should NOT invalidate deep cache.
	c.Reconcile(&gh.ProjectBoard{
		ProjectID: "PID", Title: "T", OwnerType: "organization",
		Items: []gh.ProjectItem{
			{ID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo", Status: "Research",
				LinkedPRNumberShallow: 502},
		},
	})

	// Deep cache must still be considered fresh — linkage drift is probe loop's responsibility.
	if !testIsDeepFetched(c, "owner/repo", 1) {
		t.Error("Reconcile must not invalidate deep cache on LinkedPRNumberShallow change; linkage drift detection moved to probe loop")
	}
}

func TestReconcileRemovesStaleItems(t *testing.T) {
	c := seedCache(t) // has items #1 and #2

	c.Reconcile(&gh.ProjectBoard{
		ProjectID: "PID", Title: "T", OwnerType: "organization",
		Items: []gh.ProjectItem{
			{ID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo", Status: "Research"},
			// Item #2 removed from board.
		},
	})

	_, err := c.store.Get("owner/repo", 2)
	if err == nil {
		t.Error("item #2 should have been removed from cache after reconcile")
	}
}

// ---------------------------------------------------------------------------
// Pause / Resume — delta application gate
// ---------------------------------------------------------------------------

func TestPauseStopsDeltaApplication(t *testing.T) {
	c := seedCache(t)
	c.Pause()

	payload := issuesLabeledPayloadJSON("labeled", "owner/repo", 1, "blocked")
	c.ApplyDelta("issues", payload)

	s := testGetState(t, c, "owner/repo", 1)
	for _, l := range s.Labels {
		if l == "blocked" {
			t.Error("delta should not have been applied when paused")
			return
		}
	}
}

func TestResumeReenablesDeltaApplication(t *testing.T) {
	c := seedCache(t)
	c.Pause()
	c.Reconcile(&gh.ProjectBoard{
		ProjectID: "PID", Title: "T", OwnerType: "organization",
		Items: []gh.ProjectItem{
			{ID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo", Status: "Research", Labels: []string{"enhancement"}},
			{ID: "I_002", ItemID: "PVTI_002", Number: 2, Repo: "owner/repo", Status: "Plan"},
		},
	})
	c.Resume()

	payload := issuesLabeledPayloadJSON("labeled", "owner/repo", 1, "newlabel")
	c.ApplyDelta("issues", payload)

	s := testGetState(t, c, "owner/repo", 1)
	found := false
	for _, l := range s.Labels {
		if l == "newlabel" {
			found = true
		}
	}

	if !found {
		t.Error("delta should have been applied after resume")
	}
}

// ---------------------------------------------------------------------------
// Delta: UpdatedAt bumped so itemMayNeedWork picks up webhook-changed items
// ---------------------------------------------------------------------------

func TestDeltaBumpsUpdatedAt(t *testing.T) {
	c := seedCache(t)
	key := itemKey("owner/repo", 1)

	// Record initial localDeltaAt (zero before any webhook).
	c.mu.RLock()
	before := c.localDeltaAt[key]
	c.mu.RUnlock()

	payload := issuesLabeledPayloadJSON("labeled", "owner/repo", 1, "newlabel")
	c.ApplyDelta("issues", payload)

	c.mu.RLock()
	after := c.localDeltaAt[key]
	c.mu.RUnlock()

	if !after.After(before) {
		t.Errorf("expected localDeltaAt to advance after labeled delta; before=%v after=%v", before, after)
	}
}

// ---------------------------------------------------------------------------
// Delta: pull_request_review_comment resets deep cache for ReviewThreadID
// ---------------------------------------------------------------------------

func TestDeltaReviewCommentResetsDeepFetched(t *testing.T) {
	c := seedCache(t)
	testSetLinkedPR(c, "owner/repo", 1, 42)
	// Mark as already deep-fetched.
	testSetDeepFetched(c, "owner/repo", 1)

	payload := pullRequestReviewCommentPayloadJSON("created", "owner/repo", 42, 200, "RC_node_2", "inline comment", "alice")
	c.ApplyDelta("pull_request_review_comment", payload)

	if testIsDeepFetched(c, "owner/repo", 1) {
		t.Error("expected deep cache to be reset after review comment delta so next FetchItemDetails fetches ReviewThreadID from GitHub")
	}
}

// ---------------------------------------------------------------------------
// Paused read methods fall through to GitHub (stream-health failover)
// ---------------------------------------------------------------------------

func TestFetchProjectBoardFallsThroughWhenPaused(t *testing.T) {
	mc := &mockClient{projectBoardResult: &gh.ProjectBoard{
		ProjectID: "PID2", Items: []gh.ProjectItem{{Number: 42, Repo: "o/r"}},
	}}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items:     []gh.ProjectItem{{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}},
	})
	c.Pause()

	board, err := c.FetchProjectBoard("o", "r", 1, "organization")
	if err != nil {
		t.Fatalf("FetchProjectBoard: %v", err)
	}
	// Should return the fallback's board (ProjectID: "PID2"), not the cached one.
	if board.ProjectID != "PID2" {
		t.Errorf("expected fallback board (PID2) when paused, got %q", board.ProjectID)
	}
}

func TestFetchLabelsFallsThroughWhenPaused(t *testing.T) {
	mc := &mockClient{labelsResult: []string{"live-label"}}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items:     []gh.ProjectItem{{ID: "I_1", Number: 1, Repo: "owner/repo", Labels: []string{"cached-label"}}},
	})
	c.Pause()

	labels, err := c.FetchLabels("owner", "repo", 1)
	if err != nil {
		t.Fatalf("FetchLabels: %v", err)
	}
	if len(labels) != 1 || labels[0] != "live-label" {
		t.Errorf("expected live-label from fallback when paused, got %v", labels)
	}
	if mc.fetchLabelsCount != 1 {
		t.Errorf("expected exactly 1 fallback call, got %d", mc.fetchLabelsCount)
	}
}

func TestFetchCheckRunsFallsThroughWhenPaused(t *testing.T) {
	mc := &mockClient{checkRunsResult: []gh.CheckRun{{ID: 99, Name: "live", Status: "completed", Conclusion: "success"}}}
	store := itemstate.NewStore(nil)
	c := NewCacheImpl(mc, store, nopLog)
	// Pre-populate Store's pendingCheckRuns so we can verify the paused path bypasses them.
	store.Apply(itemstate.CheckRunCompleted{Repo: "owner/repo", SHA: "sha_x", Run: gh.CheckRun{ID: 1, Name: "cached"}})
	c.Pause()

	runs, err := c.FetchCheckRuns("owner", "repo", "sha_x")
	if err != nil {
		t.Fatalf("FetchCheckRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != 99 {
		t.Errorf("expected live run (ID=99) from fallback when paused, got %+v", runs)
	}
}

// ---------------------------------------------------------------------------
// UpdateItemStatus tests
// ---------------------------------------------------------------------------

func TestUpdateItemStatusSetsStatusAndUpdatedAt(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	before := time.Now()
	c.UpdateItemStatus(key, "Plan")
	after := time.Now()

	s := testGetState(t, c, "owner/repo", 1)
	if s.Status != "Plan" {
		t.Errorf("want Status %q, got %q", "Plan", s.Status)
	}
	// An engine write-through does not stamp localDeltaAt (#1945): the write's
	// GitHub updatedAt bump is covered by the GitHub-anchored baseline, and a
	// daemon-clock stamp would read as an external change on every self-write.
	c.mu.RLock()
	_, stamped := c.localDeltaAt[key]
	c.mu.RUnlock()

	if stamped {
		t.Errorf("UpdateItemStatus stamped localDeltaAt; an engine write-through must not (window [%v, %v])", before, after)
	}
}

func TestUpdateItemStatusNoopForUnknownKey(t *testing.T) {
	c := seedCache(t)
	// Should not panic; just log and return.
	c.UpdateItemStatus("nonexistent/repo#999", "Done")
}

func TestUpdateItemStatusIsIdempotent(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)
	c.UpdateItemStatus(key, "Plan")
	c.UpdateItemStatus(key, "Plan")

	s := testGetState(t, c, "owner/repo", 1)
	if s.Status != "Plan" {
		t.Errorf("want Status %q after repeated calls, got %q", "Plan", s.Status)
	}
}

func TestApplyStatusRefreshAppliesReadWithoutBumpOrEngineWrite(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	c.ApplyStatusRefresh(key, "Plan", time.Now())

	s := testGetState(t, c, "owner/repo", 1)
	if s.Status != "Plan" {
		t.Errorf("want Status %q, got %q", "Plan", s.Status)
	}
	if len(s.EngineWriteAt) != 0 {
		t.Errorf("a refresh must not record an engine write: %v", s.EngineWriteAt)
	}
	c.mu.RLock()
	_, bumped := c.localDeltaAt[key]
	c.mu.RUnlock()
	if bumped {
		t.Error("a refresh is a read and must not bump localDeltaAt")
	}
}

func TestApplyStatusRefreshNoopForUnknownAndInvalidKey(t *testing.T) {
	c := seedCache(t)
	c.ApplyStatusRefresh("nonexistent/repo#999", "Done", time.Now())
	c.ApplyStatusRefresh("not-a-key", "Done", time.Now())
	if _, err := c.store.Get("nonexistent/repo", 999); err == nil {
		t.Error("a refresh must not create a phantom Store entry")
	}
}

// ---------------------------------------------------------------------------
// ApplyStatusBatch tests
// ---------------------------------------------------------------------------

func TestApplyStatusBatchUpdatesDriftedItems(t *testing.T) {
	c := seedCache(t)
	// PVTI_001 is item #1 (status "Research"); drift it to "Plan".
	c.ApplyStatusBatch(map[string]string{"PVTI_001": "Plan"})

	s := testGetState(t, c, "owner/repo", 1)
	if s.Status != "Plan" {
		t.Errorf("want Status %q, got %q", "Plan", s.Status)
	}
}

func TestApplyStatusBatchLeavesUndriftedItemsUnchanged(t *testing.T) {
	c := seedCache(t)
	key2 := ItemKey("owner/repo", 2)

	c.mu.RLock()
	origDeltaAt := c.localDeltaAt[key2]
	c.mu.RUnlock()

	// Item 2 already has Status "Plan" — sending same value should not bump localDeltaAt.
	c.ApplyStatusBatch(map[string]string{"PVTI_002": "Plan"})

	c.mu.RLock()
	newDeltaAt := c.localDeltaAt[key2]
	c.mu.RUnlock()

	if newDeltaAt != origDeltaAt {
		t.Error("localDeltaAt should not change when Status is already up to date")
	}
}

func TestApplyStatusBatchSkipsUnknownItemIDs(t *testing.T) {
	c := seedCache(t)
	// Should not panic or add entries for unknown PVTI IDs.
	c.ApplyStatusBatch(map[string]string{"PVTI_UNKNOWN": "Done"})
	if len(c.store.All()) != 2 {
		t.Errorf("item count should remain 2, got %d", len(c.store.All()))
	}
}

func TestRemoveItemRemovesCachedItem(t *testing.T) {
	c := seedCache(t)

	c.RemoveItem("PVTI_001")

	if _, err := c.store.Get("owner/repo", 1); !errors.Is(err, itemstate.ErrNotFound) {
		t.Errorf("expected item 1 to be removed (ErrNotFound), got err=%v", err)
	}
	// Item 2 must remain untouched.
	if _, err := c.store.Get("owner/repo", 2); err != nil {
		t.Errorf("expected item 2 to remain cached, got err=%v", err)
	}
	if len(c.store.All()) != 1 {
		t.Errorf("item count should be 1 after removal, got %d", len(c.store.All()))
	}
}

func TestRemoveItemUnknownItemIDIsNoOp(t *testing.T) {
	c := seedCache(t)

	c.RemoveItem("PVTI_UNKNOWN")

	if len(c.store.All()) != 2 {
		t.Errorf("item count should remain 2, got %d", len(c.store.All()))
	}
}

// ---------------------------------------------------------------------------
// GetItemID and ProjectID tests
// ---------------------------------------------------------------------------

func TestGetItemIDReturnsNodeID(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)
	itemID, ok := c.GetItemID(key)
	if !ok {
		t.Fatal("GetItemID returned !ok for known key")
	}
	if itemID != "PVTI_001" {
		t.Errorf("want %q, got %q", "PVTI_001", itemID)
	}
}

func TestGetItemIDReturnsFalseForUnknownKey(t *testing.T) {
	c := seedCache(t)
	_, ok := c.GetItemID("nonexistent/repo#999")
	if ok {
		t.Error("expected !ok for unknown key")
	}
}

func TestProjectIDReturnsBootstrappedID(t *testing.T) {
	c := seedCache(t)
	if got := c.ProjectID(); got != "PID" {
		t.Errorf("want %q, got %q", "PID", got)
	}
}

func TestProjectIDReturnsEmptyBeforeBootstrap(t *testing.T) {
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
	if got := c.ProjectID(); got != "" {
		t.Errorf("want empty string before bootstrap, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// Auto-heal: PR-targeted delta handlers repair stale LinkedPRNumber
// ---------------------------------------------------------------------------

// seedCacheWithStalePRLink seeds a cache with item #1 at LinkedPRNumber=0 and deep-fetched.
func seedCacheWithStalePRLink(t *testing.T, mc *mockClient) *CacheImpl {
	t.Helper()
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			{ID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo",
				Status: "Implement", LinkedPRNumber: 0},
		},
	})
	// Mark as deep-fetched so we can verify deep cache is cleared by heal.
	testSetDeepFetched(c, "owner/repo", 1)
	return c
}

func TestAutoHealPullRequestReviewSubmitted(t *testing.T) {
	mc := &mockClient{
		fetchPRClosingIssuesFn: func(owner, repo string, prNumber int) ([]int, error) {
			return []int{1}, nil // PR #42 closes issue #1
		},
	}
	c := seedCacheWithStalePRLink(t, mc)

	payload := pullRequestReviewPayloadJSON("submitted", "owner/repo", 42, 2001, "approved", "reviewer")
	c.ApplyDelta("pull_request_review", payload)

	s := testGetState(t, c, "owner/repo", 1)
	var linkedPR int
	var reviews []gh.PRReview
	if s.LinkedPR != nil {
		linkedPR = s.LinkedPR.Number
		reviews = clonePRReviews(s.LinkedPR.Reviews)
	}
	df := testIsDeepFetched(c, "owner/repo", 1)

	if linkedPR != 42 {
		t.Errorf("expected LinkedPRNumber=42 after heal, got %d", linkedPR)
	}
	if len(reviews) != 1 || reviews[0].Author != "reviewer" || reviews[0].State != "APPROVED" {
		t.Errorf("unexpected reviews after heal: %+v", reviews)
	}
	if df {
		t.Error("expected deep cache to be cleared after auto-heal")
	}
	if mc.fetchPRClosingIssuesCount != 1 {
		t.Errorf("expected exactly 1 REST call, got %d", mc.fetchPRClosingIssuesCount)
	}
}

func TestAutoHealPullRequestReviewCommentCreated(t *testing.T) {
	mc := &mockClient{
		fetchPRClosingIssuesFn: func(owner, repo string, prNumber int) ([]int, error) {
			return []int{1}, nil
		},
	}
	c := seedCacheWithStalePRLink(t, mc)

	payload := pullRequestReviewCommentPayloadJSON("created", "owner/repo", 42, 300, "RC_heal_1", "inline comment", "reviewer")
	c.ApplyDelta("pull_request_review_comment", payload)

	s := testGetState(t, c, "owner/repo", 1)
	var linkedPR int
	var comments []gh.Comment
	if s.LinkedPR != nil {
		linkedPR = s.LinkedPR.Number
		comments = cloneComments(s.LinkedPR.ThreadComments)
	}
	df := testIsDeepFetched(c, "owner/repo", 1)

	if linkedPR != 42 {
		t.Errorf("expected LinkedPRNumber=42 after heal, got %d", linkedPR)
	}
	if len(comments) != 1 || comments[0].ID != "RC_heal_1" {
		t.Errorf("unexpected comments after heal: %+v", comments)
	}
	if df {
		t.Error("expected deep cache to be cleared after auto-heal")
	}
	if mc.fetchPRClosingIssuesCount != 1 {
		t.Errorf("expected exactly 1 REST call, got %d", mc.fetchPRClosingIssuesCount)
	}
}

func TestAutoHealCheckRunCompleted(t *testing.T) {
	mc := &mockClient{
		fetchPRsForSHAFn: func(owner, repo, sha string) ([]int, error) {
			return []int{42}, nil
		},
		fetchPRClosingIssuesFn: func(owner, repo string, prNumber int) ([]int, error) {
			return []int{1}, nil
		},
	}
	c := seedCacheWithStalePRLink(t, mc)

	before := time.Now()
	payload := checkRunPayloadJSON("completed", "owner/repo", 5001, "ci", "completed", "success", "sha_heal")
	c.ApplyDelta("check_run", payload)

	s := testGetState(t, c, "owner/repo", 1)
	var linkedPR int
	if s.LinkedPR != nil {
		linkedPR = s.LinkedPR.Number
	}
	// SHA indexed in Store when item's LinkedPR.HeadSHA is set.
	shaIndexed := s.LinkedPR != nil && s.LinkedPR.HeadSHA == "sha_heal"
	df := testIsDeepFetched(c, "owner/repo", 1)
	c.mu.RLock()
	deltaAt := c.localDeltaAt[itemKey("owner/repo", 1)]
	c.mu.RUnlock()

	if linkedPR != 42 {
		t.Errorf("expected LinkedPRNumber=42 after heal, got %d", linkedPR)
	}
	if !shaIndexed {
		t.Errorf("expected SHA sha_heal to be stored in item's LinkedPR.HeadSHA")
	}
	if df {
		t.Error("expected deep cache to be cleared after auto-heal")
	}
	if !deltaAt.After(before) {
		t.Error("expected localDeltaAt to be bumped after auto-heal")
	}
	if mc.fetchPRsForSHACount != 1 {
		t.Errorf("expected 1 FetchPRsForSHA call, got %d", mc.fetchPRsForSHACount)
	}
	if mc.fetchPRClosingIssuesCount != 1 {
		t.Errorf("expected 1 FetchPRClosingIssues call, got %d", mc.fetchPRClosingIssuesCount)
	}
}

func TestAutoHealDropsWhenNoPRClosingKeyword(t *testing.T) {
	var logBuf strings.Builder
	logFn := func(format string, args ...any) { fmt.Fprintf(&logBuf, format, args...) }

	mc := &mockClient{
		fetchPRClosingIssuesFn: func(owner, repo string, prNumber int) ([]int, error) {
			return nil, nil // PR body has no closing reference
		},
	}
	c := seedCacheWithStalePRLink2(t, logFn)
	c.fallback = mc

	payload := pullRequestReviewPayloadJSON("submitted", "owner/repo", 99, 3001, "approved", "bot")
	c.ApplyDelta("pull_request_review", payload)

	s := testGetState(t, c, "owner/repo", 1)
	var linkedPR int
	var reviews []gh.PRReview
	if s.LinkedPR != nil {
		linkedPR = s.LinkedPR.Number
		reviews = clonePRReviews(s.LinkedPR.Reviews)
	}

	if linkedPR != 0 {
		t.Errorf("expected LinkedPRNumber=0 (no mutation), got %d", linkedPR)
	}
	if len(reviews) != 0 {
		t.Errorf("expected no reviews appended on drop, got %+v", reviews)
	}
	if !strings.Contains(logBuf.String(), "dropped") {
		t.Errorf("expected 'dropped' in log, got: %q", logBuf.String())
	}
}

func TestAutoHealDropsSilentlyWhenIssuNotInCache(t *testing.T) {
	mc := &mockClient{
		fetchPRClosingIssuesFn: func(owner, repo string, prNumber int) ([]int, error) {
			return []int{999}, nil // issue #999 not in cache
		},
	}
	c := seedCacheWithStalePRLink(t, mc)

	payload := pullRequestReviewPayloadJSON("submitted", "owner/repo", 77, 4001, "approved", "bot")
	c.ApplyDelta("pull_request_review", payload)

	s := testGetState(t, c, "owner/repo", 1)
	var linkedPR int
	var reviews []gh.PRReview
	if s.LinkedPR != nil {
		linkedPR = s.LinkedPR.Number
		reviews = clonePRReviews(s.LinkedPR.Reviews)
	}

	if linkedPR != 0 {
		t.Errorf("expected no mutation (issue not in cache), got LinkedPRNumber=%d", linkedPR)
	}
	if len(reviews) != 0 {
		t.Errorf("expected no reviews appended for unmanaged issue, got %+v", reviews)
	}
}

func TestAutoHealNegativeCachePreventsRepeatedRESTCall(t *testing.T) {
	mc := &mockClient{
		fetchPRClosingIssuesFn: func(owner, repo string, prNumber int) ([]int, error) {
			return nil, nil // no closing reference — will populate negative cache
		},
	}
	c := seedCacheWithStalePRLink(t, mc)

	// First delta — triggers REST call and populates negative cache.
	payload := pullRequestReviewPayloadJSON("submitted", "owner/repo", 55, 5001, "approved", "bot")
	c.ApplyDelta("pull_request_review", payload)
	if mc.fetchPRClosingIssuesCount != 1 {
		t.Fatalf("expected 1 REST call after first delta, got %d", mc.fetchPRClosingIssuesCount)
	}

	// Second delta for same PR — negative cache should suppress the REST call.
	payload2 := pullRequestReviewPayloadJSON("submitted", "owner/repo", 55, 5002, "approved", "bot2")
	c.ApplyDelta("pull_request_review", payload2)
	if mc.fetchPRClosingIssuesCount != 1 {
		t.Errorf("expected negative cache to suppress second REST call, got %d calls total", mc.fetchPRClosingIssuesCount)
	}
}

func TestAutoHealPullRequestDelta(t *testing.T) {
	mc := &mockClient{
		fetchPRClosingIssuesFn: func(owner, repo string, prNumber int) ([]int, error) {
			return []int{1}, nil // PR #42 closes issue #1
		},
	}
	c := seedCacheWithStalePRLink(t, mc)

	before := time.Now()
	payload := pullRequestPayloadJSON("opened", "owner/repo", 42, "sha_heal_pr", "open", false, false)
	c.ApplyDelta("pull_request", payload)

	s := testGetState(t, c, "owner/repo", 1)
	var linkedPR int
	if s.LinkedPR != nil {
		linkedPR = s.LinkedPR.Number
	}
	shaIndexed := s.LinkedPR != nil && s.LinkedPR.HeadSHA == "sha_heal_pr"
	df := testIsDeepFetched(c, "owner/repo", 1)
	c.mu.RLock()
	deltaAt := c.localDeltaAt[itemKey("owner/repo", 1)]
	c.mu.RUnlock()

	if linkedPR != 42 {
		t.Errorf("expected LinkedPRNumber=42 after heal, got %d", linkedPR)
	}
	if !shaIndexed {
		t.Errorf("expected SHA sha_heal_pr to be stored in item's LinkedPR.HeadSHA")
	}
	if df {
		t.Error("expected deep cache to be cleared after auto-heal")
	}
	if !deltaAt.After(before) {
		t.Error("expected localDeltaAt to be bumped after auto-heal")
	}
	if mc.fetchPRClosingIssuesCount != 1 {
		t.Errorf("expected exactly 1 REST call, got %d", mc.fetchPRClosingIssuesCount)
	}
}

// seedCacheWithStalePRLink variant accepting a custom logFn for log-capture tests.
func seedCacheWithStalePRLink2(t *testing.T, logFn func(string, ...any)) *CacheImpl {
	t.Helper()
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), logFn)
	testBootstrapFromBoard(c, &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			{ID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo",
				Status: "Implement", LinkedPRNumber: 0},
		},
	})
	testSetDeepFetched(c, "owner/repo", 1)
	return c
}

// ---------------------------------------------------------------------------
// ApplyLabelAdded tests
// ---------------------------------------------------------------------------

func TestApplyLabelAdded(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	before := time.Now()
	c.ApplyLabelAdded(key, "fabrik:awaiting-ci")

	labels, err := c.FetchLabels("owner", "repo", 1)
	if err != nil {
		t.Fatalf("FetchLabels: %v", err)
	}
	found := false
	for _, l := range labels {
		if l == "fabrik:awaiting-ci" {
			found = true
		}
	}
	if !found {
		t.Errorf("want fabrik:awaiting-ci in labels after ApplyLabelAdded, got %v", labels)
	}

	// An engine write-through must not stamp localDeltaAt (#1945).
	c.mu.RLock()
	deltaAt := c.localDeltaAt[key]
	c.mu.RUnlock()
	if deltaAt.After(before) {
		t.Error("ApplyLabelAdded stamped localDeltaAt; an engine write-through must not")
	}
}

func TestApplyLabelAddedIdempotent(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	c.ApplyLabelAdded(key, "enhancement") // seed the label first
	c.ApplyLabelAdded(key, "enhancement") // re-apply to test idempotency

	labels, err := c.FetchLabels("owner", "repo", 1)
	if err != nil {
		t.Fatalf("FetchLabels: %v", err)
	}
	count := 0
	for _, l := range labels {
		if l == "enhancement" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("want exactly 1 'enhancement' label, got %d; labels=%v", count, labels)
	}
}

// ---------------------------------------------------------------------------
// ApplyLabelRemoved tests
// ---------------------------------------------------------------------------

func TestApplyLabelRemoved(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	c.ApplyLabelAdded(key, "enhancement") // seed the label before removing
	before := time.Now()
	c.ApplyLabelRemoved(key, "enhancement")

	labels, err := c.FetchLabels("owner", "repo", 1)
	if err != nil {
		t.Fatalf("FetchLabels: %v", err)
	}
	for _, l := range labels {
		if l == "enhancement" {
			t.Errorf("want 'enhancement' removed, still present in %v", labels)
		}
	}

	c.mu.RLock()
	deltaAt := c.localDeltaAt[key]
	c.mu.RUnlock()
	if deltaAt.After(before) {
		t.Error("ApplyLabelRemoved stamped localDeltaAt; an engine write-through must not (#1945)")
	}
}

func TestApplyLabelRemovedNoopWhenAbsent(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	before := time.Now()
	c.ApplyLabelRemoved(key, "nonexistent-label")

	// localDeltaAt must NOT be bumped — no state change.
	c.mu.RLock()
	deltaAt := c.localDeltaAt[key]
	c.mu.RUnlock()
	if deltaAt.After(before) {
		t.Error("want localDeltaAt NOT bumped for no-op ApplyLabelRemoved")
	}
}

func TestApplyIssueClosed(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	c.ApplyIssueClosed(key)

	s := testGetState(t, c, "owner/repo", 1)
	if !s.IsClosed {
		t.Error("want IsClosed=true after ApplyIssueClosed")
	}

	// An engine write-through must not stamp localDeltaAt (#1945).
	c.mu.RLock()
	deltaAt := c.localDeltaAt[key]
	c.mu.RUnlock()
	if !deltaAt.IsZero() {
		t.Error("ApplyIssueClosed stamped localDeltaAt; an engine write-through must not")
	}
}

func TestApplyIssueClosedNoopOnUnknownKey(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 99) // never bootstrapped

	c.ApplyIssueClosed(key) // must not panic or create phantom entry

	c.mu.RLock()
	deltaAt := c.localDeltaAt[key]
	c.mu.RUnlock()
	if !deltaAt.IsZero() {
		t.Error("want localDeltaAt NOT bumped for unknown key")
	}
}

func TestApplyIssueBodyUpdated(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)
	before := testGetState(t, c, "owner/repo", 1)

	c.ApplyIssueBodyUpdated(key, "rewritten spec")

	s := testGetState(t, c, "owner/repo", 1)
	if s.Body != "rewritten spec" {
		t.Errorf("Body = %q; want %q", s.Body, "rewritten spec")
	}
	if s.Title != before.Title {
		t.Errorf("Title = %q; want unchanged %q", s.Title, before.Title)
	}
	c.mu.RLock()
	deltaAt := c.localDeltaAt[key]
	c.mu.RUnlock()
	if !deltaAt.IsZero() {
		t.Error("ApplyIssueBodyUpdated stamped localDeltaAt; an engine write-through must not (#1945)")
	}
}

func TestApplyIssueBodyUpdatedNoopOnUnknownKey(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 99) // never bootstrapped

	c.ApplyIssueBodyUpdated(key, "body") // must not create a phantom entry

	if _, err := c.store.Get("owner/repo", 99); err == nil {
		t.Error("ApplyIssueBodyUpdated created a phantom Store entry for an unknown key")
	}
}

// ---------------------------------------------------------------------------
// Subscribe tests
// ---------------------------------------------------------------------------

func TestCacheImplSubscribeReceivesChanges(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	var mu sync.Mutex
	var calls []itemstate.Change
	unsub := c.Subscribe(itemstate.ObserverFunc(func(ch itemstate.Change, _ itemstate.Snapshot) {
		mu.Lock()
		calls = append(calls, ch)
		mu.Unlock()
	}))
	defer unsub()

	c.ApplyLabelAdded(key, "fabrik:awaiting-ci")

	mu.Lock()
	n := len(calls)
	mu.Unlock()
	if n == 0 {
		t.Fatal("want observer called after ApplyLabelAdded, got 0 calls")
	}
	if calls[0].Fields&itemstate.LabelsChanged == 0 {
		t.Errorf("want LabelsChanged flag set, got flags=%b", calls[0].Fields)
	}
}

func TestCacheImplSubscribeUnsubscribeStopsCalls(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	var mu sync.Mutex
	var calls int
	unsub := c.Subscribe(itemstate.ObserverFunc(func(_ itemstate.Change, _ itemstate.Snapshot) {
		mu.Lock()
		calls++
		mu.Unlock()
	}))
	unsub()

	c.ApplyLabelAdded(key, "fabrik:awaiting-ci")

	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 0 {
		t.Errorf("want 0 calls after unsubscribe, got %d", n)
	}
}

// TestPullRequestDeltaFiresLinkedPRChangedObserver verifies the end-to-end
// path: a pull_request "opened" webhook delta emits LinkedPRChanged via the
// Store observer, and the resulting snapshot has LinkedPR.Title populated.
// Mirrors TestCacheImplSubscribeReceivesChanges but exercises the PR-details
// mutation path introduced in Phase 5 F2 (issue #562).
func TestPullRequestDeltaFiresLinkedPRChangedObserver(t *testing.T) {
	c := seedCache(t)
	// Establish PR linkage: item #1 → PR #42.
	testSetLinkedPR(c, "owner/repo", 1, 42)

	var mu sync.Mutex
	var seenLinkedPRChanged bool
	var titleAfterChange string
	unsub := c.Subscribe(itemstate.ObserverFunc(func(ch itemstate.Change, snap itemstate.Snapshot) {
		if ch.Fields&itemstate.LinkedPRChanged != 0 {
			mu.Lock()
			seenLinkedPRChanged = true
			if lpr := snap.LinkedPR(); lpr != nil {
				titleAfterChange = lpr.Title
			}
			mu.Unlock()
		}
	}))
	defer unsub()

	// "opened" delta carries title/state/draft and updates LinkedPR details.
	c.ApplyDelta("pull_request", pullRequestPayloadJSON("opened", "owner/repo", 42, "sha-abc", "open", false, false))

	mu.Lock()
	saw := seenLinkedPRChanged
	title := titleAfterChange
	mu.Unlock()

	if !saw {
		t.Error("want LinkedPRChanged observer fired after pull_request.opened delta; got none")
	}
	if title == "" {
		t.Error("want non-empty LinkedPR.Title in observer snapshot; got empty")
	}
}

// ---------------------------------------------------------------------------
// SubscribePause tests
// ---------------------------------------------------------------------------

func TestSubscribePauseFiresOnPause(t *testing.T) {
	c := seedCache(t)
	var got []bool
	unsub := c.SubscribePause(func(paused bool) { got = append(got, paused) })
	defer unsub()

	c.Pause()
	if len(got) != 1 || !got[0] {
		t.Errorf("want [true] after Pause, got %v", got)
	}
	c.Resume()
	if len(got) != 2 || got[1] {
		t.Errorf("want [true, false] after Resume, got %v", got)
	}
}

func TestSubscribePauseUnsubscribeStopsCalls(t *testing.T) {
	c := seedCache(t)
	var calls int
	unsub := c.SubscribePause(func(bool) { calls++ })
	unsub()

	c.Pause()
	c.Resume()
	if calls != 0 {
		t.Errorf("want 0 calls after unsubscribe, got %d", calls)
	}
}

// ---------------------------------------------------------------------------
// ApplyCommentAdded tests
// ---------------------------------------------------------------------------

func TestApplyCommentAdded(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	// First set up deep-fetch state so FetchItemDetails serves from cache.
	testSetDeepFetched(c, "owner/repo", 1)

	comment := gh.Comment{
		ID:         "C_new",
		DatabaseID: 42,
		Author:     "fabrik-bot",
		Body:       "Stage complete.",
		CreatedAt:  time.Now(),
	}

	before := time.Now()
	c.ApplyCommentAdded(key, comment)

	// FetchItemDetails should now return the comment from cache (no fallback).
	mc := &mockClient{} // empty fallback — fallback hit would panic on nil
	c.fallback = mc
	item := gh.ProjectItem{Number: 1, Repo: "owner/repo"}
	if err := c.FetchItemDetails(&item); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}
	if mc.fetchItemDetailsCount != 0 {
		t.Errorf("want cache hit (no fallback), got %d fallback calls", mc.fetchItemDetailsCount)
	}
	found := false
	for _, cm := range item.Comments {
		if cm.DatabaseID == 42 {
			found = true
		}
	}
	if !found {
		t.Errorf("want comment #42 in item.Comments after ApplyCommentAdded, got %v", item.Comments)
	}

	c.mu.RLock()
	deltaAt := c.localDeltaAt[key]
	c.mu.RUnlock()
	if deltaAt.After(before) {
		t.Error("ApplyCommentAdded stamped localDeltaAt; an engine write-through must not (#1945)")
	}
}

// ---------------------------------------------------------------------------
// Unknown key — no-op tests
// ---------------------------------------------------------------------------

func TestWriteThroughNoopOnUnknownKey(t *testing.T) {
	c := seedCache(t)
	unknownKey := ItemKey("owner/repo", 9999)

	c.ApplyLabelAdded(unknownKey, "foo")
	c.ApplyLabelRemoved(unknownKey, "foo")
	c.ApplyCommentAdded(unknownKey, gh.Comment{DatabaseID: 1, Body: "hello"})

	// localDeltaAt must not contain the unknown key.
	c.mu.RLock()
	_, ok := c.localDeltaAt[unknownKey]
	c.mu.RUnlock()
	if ok {
		t.Error("want localDeltaAt NOT updated for unknown key")
	}
}

// ---------------------------------------------------------------------------
// Concurrent write-through test
// ---------------------------------------------------------------------------

func TestConcurrentWriteThrough(t *testing.T) {
	c := seedCache(t)
	key := ItemKey("owner/repo", 1)

	const iterations = 100
	var wg sync.WaitGroup
	wg.Add(iterations * 2)

	for i := 0; i < iterations; i++ {
		go func() {
			defer wg.Done()
			c.ApplyLabelAdded(key, "concurrent-label")
		}()
		go func() {
			defer wg.Done()
			c.ApplyLabelRemoved(key, "concurrent-label")
		}()
	}
	wg.Wait()

	// Final label state must be consistent (no panic, no data race).
	labels, err := c.FetchLabels("owner", "repo", 1)
	if err != nil {
		t.Fatalf("FetchLabels: %v", err)
	}
	count := 0
	for _, l := range labels {
		if l == "concurrent-label" {
			count++
		}
	}
	if count > 1 {
		t.Errorf("want at most 1 'concurrent-label', got %d; labels=%v", count, labels)
	}
}

// ---------------------------------------------------------------------------
// RegisterItemID
// ---------------------------------------------------------------------------

func TestRegisterItemID(t *testing.T) {
	t.Run("populates itemID and GetItemID returns it", func(t *testing.T) {
		// Bootstrap an item without an itemID (simulates issues.opened path).
		c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
		testBootstrapFromBoard(c, &gh.ProjectBoard{
			ProjectID: "PID",
			Items:     []gh.ProjectItem{{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}},
		})

		key := ItemKey("owner/repo", 1)
		// Item exists but has no itemID.
		if id, ok := c.GetItemID(key); ok || id != "" {
			t.Fatalf("expected no itemID before RegisterItemID, got %q ok=%v", id, ok)
		}

		c.RegisterItemID(key, "PVTI_new")

		id, ok := c.GetItemID(key)
		if !ok {
			t.Fatal("GetItemID returned !ok after RegisterItemID")
		}
		if id != "PVTI_new" {
			t.Errorf("GetItemID = %q, want %q", id, "PVTI_new")
		}
	})

	t.Run("other fields remain intact after RegisterItemID", func(t *testing.T) {
		c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
		testBootstrapFromBoard(c, &gh.ProjectBoard{
			ProjectID: "PID",
			Items: []gh.ProjectItem{
				{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research", Labels: []string{"bug"}},
			},
		})

		key := ItemKey("owner/repo", 1)
		c.RegisterItemID(key, "PVTI_xyz")

		s := testGetState(t, c, "owner/repo", 1)
		if s.ItemID != "PVTI_xyz" {
			t.Errorf("ItemID = %q, want %q", s.ItemID, "PVTI_xyz")
		}
		if s.Status != "Research" {
			t.Errorf("Status = %q, want %q", s.Status, "Research")
		}
		if len(s.Labels) != 1 || s.Labels[0] != "bug" {
			t.Errorf("Labels = %v, want [bug]", s.Labels)
		}
	})

	t.Run("no-op when key not in Store", func(t *testing.T) {
		c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
		// Empty cache — no Bootstrap.
		key := ItemKey("owner/repo", 99)
		c.RegisterItemID(key, "PVTI_phantom") // must not create phantom entry
		if _, ok := c.GetItemID(key); ok {
			t.Error("RegisterItemID created a phantom Store entry for an unknown key")
		}
	})

	t.Run("idempotent when called twice with same value", func(t *testing.T) {
		c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
		testBootstrapFromBoard(c, &gh.ProjectBoard{
			ProjectID: "PID",
			Items:     []gh.ProjectItem{{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}},
		})
		key := ItemKey("owner/repo", 1)

		c.RegisterItemID(key, "PVTI_same")
		c.RegisterItemID(key, "PVTI_same") // second call — same value

		id, ok := c.GetItemID(key)
		if !ok || id != "PVTI_same" {
			t.Errorf("after double call, GetItemID = %q ok=%v, want PVTI_same true", id, ok)
		}
	})

	t.Run("no-op when itemID is empty", func(t *testing.T) {
		c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
		testBootstrapFromBoard(c, &gh.ProjectBoard{
			ProjectID: "PID",
			Items:     []gh.ProjectItem{{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}},
		})
		key := ItemKey("owner/repo", 1)

		c.RegisterItemID(key, "") // empty — must be ignored
		if id, ok := c.GetItemID(key); ok || id != "" {
			t.Errorf("RegisterItemID(\"\") should be no-op, got %q ok=%v", id, ok)
		}
	})
}

// ---------------------------------------------------------------------------
// Additional payload builders for Phase 3-D delta coverage tests
// ---------------------------------------------------------------------------

// issuesOpenedPayloadJSON builds an issues.opened payload with full issue data.
func issuesOpenedPayloadJSON(repo string, issNum int, nodeID, title, body string, labels, assignees []string) []byte {
	p := issuesPayload{Action: "opened"}
	p.Repository.FullName = repo
	p.Issue.Number = issNum
	p.Issue.NodeID = nodeID
	p.Issue.Title = title
	p.Issue.Body = body
	for _, l := range labels {
		p.Issue.Labels = append(p.Issue.Labels, struct {
			Name string `json:"name"`
		}{Name: l})
	}
	for _, a := range assignees {
		p.Issue.Assignees = append(p.Issue.Assignees, struct {
			Login string `json:"login"`
		}{Login: a})
	}
	b, _ := json.Marshal(p)
	return b
}

// issuesActionPayloadJSON builds a simple issues payload (closed/reopened/deleted/transferred)
// with just repo and issue number.
func issuesActionPayloadJSON(action, repo string, issNum int) []byte {
	p := issuesPayload{Action: action}
	p.Repository.FullName = repo
	p.Issue.Number = issNum
	b, _ := json.Marshal(p)
	return b
}

// issuesEditedPayloadJSON builds an issues.edited payload.
func issuesEditedPayloadJSON(repo string, issNum int, title, body string) []byte {
	p := issuesPayload{Action: "edited"}
	p.Repository.FullName = repo
	p.Issue.Number = issNum
	p.Issue.Title = title
	p.Issue.Body = body
	b, _ := json.Marshal(p)
	return b
}

// issuesAssignedPayloadJSON builds an issues.assigned/unassigned payload with
// the post-mutation full assignee list.
func issuesAssignedPayloadJSON(action, repo string, issNum int, assignees []string) []byte {
	p := issuesPayload{Action: action}
	p.Repository.FullName = repo
	p.Issue.Number = issNum
	for _, a := range assignees {
		p.Issue.Assignees = append(p.Issue.Assignees, struct {
			Login string `json:"login"`
		}{Login: a})
	}
	b, _ := json.Marshal(p)
	return b
}

// projectsV2ItemCreatedPayloadJSON builds a projects_v2_item.created payload.
// boardItemID is the PVTI_xxx board-side item ID, delivered as
// projects_v2_item.node_id (the numeric projects_v2_item.id is never read).
func projectsV2ItemCreatedPayloadJSON(contentNodeID, contentType, boardItemID string) []byte {
	p := projectsV2ItemPayload{Action: "created"}
	p.ProjectsV2Item.NodeID = lenientString(boardItemID)
	p.ProjectsV2Item.ProjectNodeID = testProjectID
	p.ProjectsV2Item.ContentNodeID = lenientString(contentNodeID)
	p.ProjectsV2Item.ContentType = lenientString(contentType)
	b, _ := json.Marshal(p)
	return b
}

// projectsV2ItemRemovedPayloadJSON builds a projects_v2_item.deleted or .archived payload.
func projectsV2ItemRemovedPayloadJSON(action, itemID string) []byte {
	p := projectsV2ItemPayload{Action: lenientString(action)}
	p.ProjectsV2Item.NodeID = lenientString(itemID)
	p.ProjectsV2Item.ProjectNodeID = testProjectID
	b, _ := json.Marshal(p)
	return b
}

// pullRequestDraftPayloadJSON builds a pull_request.ready_for_review or .converted_to_draft payload.
func pullRequestDraftPayloadJSON(action, repo string, prNum int) []byte {
	p := pullRequestPayload{Action: action}
	p.Repository.FullName = repo
	p.PullRequest.Number = prNum
	b, _ := json.Marshal(p)
	return b
}

// pullRequestReviewRequestedPayloadJSON builds a pull_request.review_requested payload.
// allReviewers is the full list after adding; singleLogin/singleType is the one being added.
func pullRequestReviewRequestedPayloadJSON(repo string, prNum int, allLogins []string, singleLogin string) []byte {
	p := pullRequestPayload{Action: "review_requested"}
	p.Repository.FullName = repo
	p.PullRequest.Number = prNum
	for _, login := range allLogins {
		p.PullRequest.RequestedReviewers = append(p.PullRequest.RequestedReviewers, struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}{Login: login, Type: "User"})
	}
	p.RequestedReviewer.Login = singleLogin
	p.RequestedReviewer.Type = "User"
	b, _ := json.Marshal(p)
	return b
}

// pullRequestReviewRequestRemovedPayloadJSON builds a pull_request.review_request_removed payload.
func pullRequestReviewRequestRemovedPayloadJSON(repo string, prNum int, removedLogin string) []byte {
	p := pullRequestPayload{Action: "review_request_removed"}
	p.Repository.FullName = repo
	p.PullRequest.Number = prNum
	p.RequestedReviewer.Login = removedLogin
	p.RequestedReviewer.Type = "User"
	b, _ := json.Marshal(p)
	return b
}

// ---------------------------------------------------------------------------
// LightReconcile tests
// ---------------------------------------------------------------------------

func TestLightReconcile_NoDrift(t *testing.T) {
	t1 := time.Now().Truncate(time.Second)
	mc := &mockClient{
		projectBoardResult: &gh.ProjectBoard{
			ProjectID: "PID",
			Items: []gh.ProjectItem{
				{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research", Labels: []string{"l1"}, UpdatedAt: t1},
				{ID: "I_2", Number: 2, Repo: "owner/repo", Status: "Plan", Labels: nil, UpdatedAt: t1},
			},
		},
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, mc.projectBoardResult)

	driftCount, driftedKeys, freshBoard, err := c.LightReconcile("owner", "repo", 1, "organization")
	if err != nil {
		t.Fatalf("LightReconcile returned unexpected error: %v", err)
	}
	if driftCount != 0 {
		t.Errorf("driftCount = %d, want 0; drifted keys: %v", driftCount, driftedKeys)
	}
	if len(driftedKeys) != 0 {
		t.Errorf("driftedKeys = %v, want empty", driftedKeys)
	}
	if freshBoard == nil {
		t.Error("freshBoard should not be nil on success")
	}
}

func TestLightReconcile_DriftDetected(t *testing.T) {
	t1 := time.Now().Truncate(time.Second)
	t2 := t1.Add(time.Second)

	// Seed the cache with two items.
	seedBoard := &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research", Labels: []string{"l1"}, UpdatedAt: t1},
			{ID: "I_2", Number: 2, Repo: "owner/repo", Status: "Plan", Labels: nil, UpdatedAt: t1},
		},
	}
	mc := &mockClient{}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, seedBoard)

	// Fresh board: item 1 has drifted status+updatedAt; item 2 has only a label
	// change (same updatedAt — GitHub always bumps updatedAt on label mutations, but
	// label-count is no longer compared to avoid false positives from shallow queries);
	// item 3 is new.
	mc.projectBoardResult = &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Plan", Labels: []string{"l1"}, UpdatedAt: t2},        // status + updatedAt drifted
			{ID: "I_2", Number: 2, Repo: "owner/repo", Status: "Plan", Labels: []string{"new-label"}, UpdatedAt: t1}, // label only, same updatedAt — NOT drift
			{ID: "I_3", Number: 3, Repo: "owner/repo", Status: "Implement", Labels: nil, UpdatedAt: t1},              // new item
		},
	}

	driftCount, driftedKeys, freshBoard, err := c.LightReconcile("owner", "repo", 1, "organization")
	if err != nil {
		t.Fatalf("LightReconcile returned unexpected error: %v", err)
	}
	// item 2's label change has the same updatedAt — not detected as drift (label-count
	// comparison was dropped to avoid shallow-vs-deep representation false positives).
	if driftCount != 2 {
		t.Errorf("driftCount = %d, want 2; drifted keys: %v", driftCount, driftedKeys)
	}
	if freshBoard == nil {
		t.Error("freshBoard should not be nil on success")
	}
	// Verify items 1 and 3 appear in driftedKeys; item 2 should NOT.
	seen := make(map[string]bool)
	for _, k := range driftedKeys {
		seen[k] = true
	}
	for _, want := range []string{"owner/repo#1", "owner/repo#3"} {
		if !seen[want] {
			t.Errorf("driftedKeys missing %q; got %v", want, driftedKeys)
		}
	}
	if seen["owner/repo#2"] {
		t.Errorf("driftedKeys should not contain owner/repo#2 (same updatedAt); got %v", driftedKeys)
	}
}

// TestLightReconcile_FabrikManagedLabelDriftDetected is the #955 regression: a
// store whose fabrik-managed label set diverged from GitHub (here the store is
// missing fabrik:awaiting-ci) with a MATCHING updatedAt — the exact condition that
// stranded example-org/example-repo#1479 — must be detected as drift so Reconcile repairs
// the label set. A non-fabrik label change with matching updatedAt must NOT drift
// (preserving #641's fix against board-query label truncation false-positives).
func TestLightReconcile_FabrikManagedLabelDriftDetected(t *testing.T) {
	t1 := time.Now().Truncate(time.Second)

	seedBoard := &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			// #1 seeded WITHOUT fabrik:awaiting-ci (the drifted store state).
			{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Validate", Labels: []string{"fabrik:cruise", "stage:Review:complete"}, UpdatedAt: t1},
			// #2 seeded with a user label.
			{ID: "I_2", Number: 2, Repo: "owner/repo", Status: "Plan", Labels: []string{"user-label"}, UpdatedAt: t1},
		},
	}
	mc := &mockClient{}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, seedBoard)

	// Fresh board: SAME status + updatedAt for both. #1 gained fabrik:awaiting-ci
	// (a fabrik-managed gate label) — must be drift. #2 changed a user label only —
	// must NOT be drift (label truncation false-positive guard, #641).
	mc.projectBoardResult = &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Validate", Labels: []string{"fabrik:cruise", "stage:Review:complete", "fabrik:awaiting-ci"}, UpdatedAt: t1},
			{ID: "I_2", Number: 2, Repo: "owner/repo", Status: "Plan", Labels: []string{"different-user-label"}, UpdatedAt: t1},
		},
	}

	driftCount, driftedKeys, freshBoard, err := c.LightReconcile("owner", "repo", 1, "organization")
	if err != nil {
		t.Fatalf("LightReconcile returned unexpected error: %v", err)
	}
	if freshBoard == nil {
		t.Error("freshBoard should not be nil on success")
	}
	seen := make(map[string]bool)
	for _, k := range driftedKeys {
		seen[k] = true
	}
	if !seen["owner/repo#1"] {
		t.Errorf("fabrik-managed label drift on #1 not detected; driftedKeys = %v", driftedKeys)
	}
	if seen["owner/repo#2"] {
		t.Errorf("non-fabrik label change on #2 must not drift (truncation guard); driftedKeys = %v", driftedKeys)
	}
	if driftCount != 1 {
		t.Errorf("driftCount = %d, want 1 (only #1); driftedKeys: %v", driftCount, driftedKeys)
	}
}

func TestLightReconcile_RemovedItemIsDrift(t *testing.T) {
	t1 := time.Now().Truncate(time.Second)

	// Seed cache with two items.
	seedBoard := &gh.ProjectBoard{
		ProjectID: "PID",
		Items: []gh.ProjectItem{
			{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research", UpdatedAt: t1},
			{ID: "I_2", Number: 2, Repo: "owner/repo", Status: "Plan", UpdatedAt: t1},
		},
	}
	mc := &mockClient{}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	testBootstrapFromBoard(c, seedBoard)

	// Fresh board: item 2 is gone.
	mc.projectBoardResult = &gh.ProjectBoard{
		ProjectID: "PID",
		Items:     []gh.ProjectItem{{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research", UpdatedAt: t1}},
	}

	driftCount, driftedKeys, _, err := c.LightReconcile("owner", "repo", 1, "organization")
	if err != nil {
		t.Fatalf("LightReconcile returned unexpected error: %v", err)
	}
	if driftCount != 1 {
		t.Errorf("driftCount = %d, want 1; drifted keys: %v", driftCount, driftedKeys)
	}
}

func TestLightReconcile_NetworkError(t *testing.T) {
	mc := &mockClient{
		projectBoardErr: errors.New("simulated network error"),
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)

	driftCount, driftedKeys, freshBoard, err := c.LightReconcile("owner", "repo", 1, "organization")
	if err == nil {
		t.Fatal("LightReconcile should return an error on network failure")
	}
	if driftCount != 0 {
		t.Errorf("driftCount = %d on error, want 0", driftCount)
	}
	if len(driftedKeys) != 0 {
		t.Errorf("driftedKeys = %v on error, want nil", driftedKeys)
	}
	if freshBoard != nil {
		t.Errorf("freshBoard = %v on error, want nil", freshBoard)
	}
}

// ---------------------------------------------------------------------------
// BootstrapFromProbe tests
// ---------------------------------------------------------------------------

// TestBootstrapFromProbe_ProjectIDSet verifies that BootstrapFromProbe stores
// the projectID returned by ProbeProjectBoard.
func TestBootstrapFromProbe_ProjectIDSet(t *testing.T) {
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
	items := []gh.BoardProbeItem{
		{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"},
	}
	c.BootstrapFromProbe(items, "PROJ_XYZ")

	if got := c.ProjectID(); got != "PROJ_XYZ" {
		t.Errorf("ProjectID = %q, want %q", got, "PROJ_XYZ")
	}
}

// TestBootstrapFromProbe_LinkedPRNumberPopulated verifies that LinkedPR.Number is
// populated from probe item's LinkedPRNumber so the subsequent probe cycle does not
// see spurious linkage-drift.
func TestBootstrapFromProbe_LinkedPRNumberPopulated(t *testing.T) {
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
	items := []gh.BoardProbeItem{
		{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research", LinkedPRNumber: 42},
	}
	c.BootstrapFromProbe(items, "PID")

	s := testGetState(t, c, "owner/repo", 1)
	if s.LinkedPR == nil {
		t.Fatal("LinkedPR is nil; want non-nil")
	}
	if s.LinkedPR.Number != 42 {
		t.Errorf("LinkedPR.Number = %d, want 42", s.LinkedPR.Number)
	}
}

// TestBootstrapFromProbe_IsBootstrapped verifies that IsBootstrapped returns true
// after BootstrapFromProbe is called with at least one item.
func TestBootstrapFromProbe_IsBootstrapped(t *testing.T) {
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
	if c.IsBootstrapped() {
		t.Fatal("IsBootstrapped should be false before bootstrap")
	}
	items := []gh.BoardProbeItem{
		{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"},
	}
	c.BootstrapFromProbe(items, "PID")
	if !c.IsBootstrapped() {
		t.Error("IsBootstrapped should be true after BootstrapFromProbe")
	}
}

// TestBootstrapFromProbe_PRInStoreByPRKey verifies that the prToKey reverse index
// is populated when LinkedPRNumber is set, so LinkedPRByNumber lookups work.
func TestBootstrapFromProbe_PRInStoreByPRKey(t *testing.T) {
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
	items := []gh.BoardProbeItem{
		{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research", LinkedPRNumber: 99},
	}
	c.BootstrapFromProbe(items, "PID")

	_, found := c.store.GetByPRKey("owner/repo", 99)
	if !found {
		t.Error("prToKey index should have an entry for PR #99 after BootstrapFromProbe")
	}
}

// TestBootstrapFromProbe_TitlePopulatedAfterDeepFetch verifies the cold-start
// title propagation path: probe seeds an item with no title, then
// FetchItemDetails populates title from the network, and FetchProjectBoard
// returns the item with the correct title.
func TestBootstrapFromProbe_TitlePopulatedAfterDeepFetch(t *testing.T) {
	mc := &mockClient{
		itemDetailsResult: &gh.ProjectItem{
			Number: 5,
			Repo:   "owner/repo",
			Title:  "Issue Title",
		},
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	items := []gh.BoardProbeItem{
		{ContentID: "I_5", ItemID: "PVTI_5", Number: 5, Repo: "owner/repo", Status: "Implement"},
	}
	c.BootstrapFromProbe(items, "PID")

	// Confirm that the bootstrapped item has no title (probe never carries title).
	s := testGetState(t, c, "owner/repo", 5)
	if s.Title != "" {
		t.Errorf("before deep-fetch: Title = %q, want empty", s.Title)
	}

	// Simulate the deep-fetch that runProbeAndDeepFetch triggers on probe drift.
	deepItem := gh.ProjectItem{ID: "I_5", Number: 5, Repo: "owner/repo"}
	if err := c.FetchItemDetails(&deepItem); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}

	// FetchProjectBoard should now return the item with the populated title.
	board, err := c.FetchProjectBoard("owner", "repo", 1, "organization")
	if err != nil {
		t.Fatalf("FetchProjectBoard: %v", err)
	}
	var itemFound bool
	for _, bi := range board.Items {
		if bi.Number == 5 {
			itemFound = true
			if bi.Title != "Issue Title" {
				t.Errorf("board item Title = %q, want %q", bi.Title, "Issue Title")
			}
		}
	}
	if !itemFound {
		t.Error("item #5 not found in board after deep-fetch")
	}
}

// ---------------------------------------------------------------------------
// FetchLinkedPR — HeadSHA regression tests (issues #779)
// ---------------------------------------------------------------------------

// TestFetchLinkedPR_SecondCallUsesStoredSHA is a regression test for Bug 2:
// the FetchLinkedPR fallback path previously wrote a stale (or zero) SHA into
// the store and was gated on linkedPRNum==0 so it only fired once at
// link-establishment. After the fix, the fresh HeadSHA from the REST response
// is written unconditionally on every fallback. The second call must be served
// from cache and must return the same non-empty SHA.
func TestFetchLinkedPR_SecondCallUsesStoredSHA(t *testing.T) {
	mc := &mockClient{
		linkedPRResult: &gh.PRDetails{
			Number:  99,
			Title:   "My PR",
			State:   "OPEN",
			HeadSHA: "abc123def",
		},
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	// Bootstrap item #1 — no LinkedPR yet.
	c.BootstrapFromProbe([]gh.BoardProbeItem{
		{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Validate"},
	}, "PID")

	// First call falls through to GitHub — item has no LinkedPR in the store.
	pr1, err := c.FetchLinkedPR("owner", "repo", 1)
	if err != nil {
		t.Fatalf("first FetchLinkedPR: %v", err)
	}
	if pr1 == nil || pr1.HeadSHA != "abc123def" {
		t.Fatalf("first call: want HeadSHA=abc123def, got %v", pr1)
	}
	if mc.fetchLinkedPRCount != 1 {
		t.Errorf("expected 1 GitHub call, got %d", mc.fetchLinkedPRCount)
	}

	// Verify the store persisted the HeadSHA from the fallback.
	s := testGetState(t, c, "owner/repo", 1)
	if s.LinkedPR == nil || s.LinkedPR.HeadSHA != "abc123def" {
		t.Fatalf("store: want HeadSHA=abc123def, got %v", s.LinkedPR)
	}

	// Second call must be served from cache (no additional GitHub call).
	pr2, err := c.FetchLinkedPR("owner", "repo", 1)
	if err != nil {
		t.Fatalf("second FetchLinkedPR: %v", err)
	}
	if mc.fetchLinkedPRCount != 1 {
		t.Errorf("second call triggered a GitHub fetch; want cache hit (count=1, got %d)", mc.fetchLinkedPRCount)
	}
	if pr2 == nil || pr2.HeadSHA != "abc123def" {
		t.Fatalf("second call: want HeadSHA=abc123def, got %v", pr2)
	}
}

// TestFetchLinkedPR_EmptyHeadSHAForcesRefetch is a regression test for Bug 3:
// the cache-hit eligibility check previously required only lpr.Title != "". A
// record with a populated Title but empty HeadSHA was served as a cache hit,
// making checkCIGate silently disarm the CI gate. After the fix, the guard
// also requires lpr.HeadSHA != "", forcing a GitHub fallback for any stale
// record that lacks a HeadSHA.
func TestFetchLinkedPR_EmptyHeadSHAForcesRefetch(t *testing.T) {
	mc := &mockClient{
		linkedPRResult: &gh.PRDetails{
			Number:  99,
			Title:   "My PR",
			State:   "OPEN",
			HeadSHA: "fresh_sha",
		},
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	c.BootstrapFromProbe([]gh.BoardProbeItem{
		{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Validate"},
	}, "PID")

	// Simulate the pre-fix state: PRDetailsUpdated populates Title/Number but not HeadSHA.
	c.store.Apply(itemstate.PRDetailsUpdated{
		Repo:     "owner/repo",
		Number:   1,
		PRNumber: 99,
		Title:    "My PR",
		State:    "OPEN",
	})
	// Verify the store has Title but no HeadSHA.
	s := testGetState(t, c, "owner/repo", 1)
	if s.LinkedPR == nil || s.LinkedPR.Title == "" {
		t.Fatal("pre-condition: expected LinkedPR.Title to be set")
	}
	if s.LinkedPR.HeadSHA != "" {
		t.Fatalf("pre-condition: expected LinkedPR.HeadSHA to be empty, got %q", s.LinkedPR.HeadSHA)
	}

	// Call FetchLinkedPR — must NOT return the stale cache hit; must fall back to GitHub.
	pr, err := c.FetchLinkedPR("owner", "repo", 1)
	if err != nil {
		t.Fatalf("FetchLinkedPR: %v", err)
	}
	if mc.fetchLinkedPRCount != 1 {
		t.Errorf("want 1 GitHub fallback call (cache miss due to empty HeadSHA), got %d", mc.fetchLinkedPRCount)
	}
	if pr == nil || pr.HeadSHA != "fresh_sha" {
		t.Fatalf("want HeadSHA=fresh_sha from fallback, got %v", pr)
	}

	// The fallback must also have written the fresh HeadSHA into the store.
	s2 := testGetState(t, c, "owner/repo", 1)
	if s2.LinkedPR == nil || s2.LinkedPR.HeadSHA != "fresh_sha" {
		t.Fatalf("store after fallback: want HeadSHA=fresh_sha, got %v", s2.LinkedPR)
	}
}

// TestFetchLinkedPR_StaleRecordForcesRefetch is a regression test for #1303:
// FetchLinkedPR previously trusted a fully-populated Store record (non-empty
// Title and HeadSHA) forever, with no expiry — unlike its sibling
// mergeability calls, which always delegate to GitHub. A force-push/rebase
// changes HeadSHA with no reliable invalidation signal elsewhere in this
// cache's surface (check-run completion lives on the commit, not the PR, so
// it never bumps the PR's updatedAt; a missed pull_request webhook on a
// webhook-degraded deployment leaves nothing else to correct it). An
// unbounded cache could therefore silently redirect every downstream
// check-run query at an abandoned pre-rebase commit indefinitely. After the
// fix, a record older than linkedPRCacheTTL is treated as stale and
// refetched from GitHub even though it still looks like a valid cache hit.
func TestFetchLinkedPR_StaleRecordForcesRefetch(t *testing.T) {
	mc := &mockClient{
		linkedPRResult: &gh.PRDetails{
			Number:  99,
			Title:   "My PR",
			State:   "OPEN",
			HeadSHA: "original_sha",
		},
	}
	c := NewCacheImpl(mc, itemstate.NewStore(nil), nopLog)
	c.BootstrapFromProbe([]gh.BoardProbeItem{
		{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Validate"},
	}, "PID")

	// First call populates the cache.
	pr1, err := c.FetchLinkedPR("owner", "repo", 1)
	if err != nil {
		t.Fatalf("first FetchLinkedPR: %v", err)
	}
	if pr1 == nil || pr1.HeadSHA != "original_sha" {
		t.Fatalf("first call: want HeadSHA=original_sha, got %v", pr1)
	}
	if mc.fetchLinkedPRCount != 1 {
		t.Fatalf("expected 1 GitHub call, got %d", mc.fetchLinkedPRCount)
	}

	// Simulate a rebase: the PR's real head moves on, but nothing invalidates
	// the cache (no webhook delivered on this deployment).
	mc.linkedPRResult = &gh.PRDetails{
		Number:  99,
		Title:   "My PR",
		State:   "OPEN",
		HeadSHA: "rebased_sha",
	}

	// Age the cached fetch past the TTL.
	c.mu.Lock()
	c.linkedPRFetchedAt[itemKey("owner/repo", 1)] = time.Now().Add(-(linkedPRCacheTTL + time.Second))
	c.mu.Unlock()

	// A record with a normal-looking cache-hit shape (Title/HeadSHA both
	// populated) must still be treated as stale and refetched once its TTL
	// has elapsed.
	pr2, err := c.FetchLinkedPR("owner", "repo", 1)
	if err != nil {
		t.Fatalf("second FetchLinkedPR: %v", err)
	}
	if mc.fetchLinkedPRCount != 2 {
		t.Errorf("expected TTL expiry to force a second GitHub call, got %d", mc.fetchLinkedPRCount)
	}
	if pr2 == nil || pr2.HeadSHA != "rebased_sha" {
		t.Fatalf("want fresh HeadSHA=rebased_sha after TTL expiry, got %v", pr2)
	}
}

// TestBootstrapFromProbe_LabelsNotKnown is the producer drift guard for #2123:
// the probe carries no labels, so the bootstrap must leave them unknown. If it
// stopped marking its items LabelsAbsent, the first deep fetch or reconcile would
// diff against an empty label list and flood subscribers with false label events.
func TestBootstrapFromProbe_LabelsNotKnown(t *testing.T) {
	store := itemstate.NewStore(nil)
	c := NewCacheImpl(&mockClient{}, store, nopLog)
	c.BootstrapFromProbe([]gh.BoardProbeItem{{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}}, "PID")
	if s := testGetState(t, c, "owner/repo", 1); s.LabelsKnown {
		t.Fatal("probe-bootstrapped item must not have known labels")
	}
	var deltas int
	store.Subscribe(itemstate.ObserverFunc(func(ch itemstate.Change, _ itemstate.Snapshot) { deltas += len(ch.LabelDeltas) }))
	c.Reconcile(&gh.ProjectBoard{Items: []gh.ProjectItem{{ID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research", Labels: []string{"stage:Specify:complete", "fabrik:cruise"}}}})
	if deltas != 0 {
		t.Fatalf("first reconcile of a probe-seeded item emitted %d label deltas, want 0", deltas)
	}
	if s := testGetState(t, c, "owner/repo", 1); !s.LabelsKnown || len(s.Labels) != 2 {
		t.Fatalf("reconcile did not populate labels: %+v", s.Labels)
	}
}

// TestDeltaIssueClosedCarriesSenderButNoEcho covers the close attribution plumbing.
func TestDeltaIssueClosedCarriesSenderButNoEcho(t *testing.T) {
	store := itemstate.NewStore(nil)
	c := NewCacheImpl(&mockClient{}, store, nopLog)
	c.BootstrapFromProbe([]gh.BoardProbeItem{{ContentID: "I_1", Number: 1, Repo: "owner/repo", Status: "Research"}}, "PID")
	var got itemstate.Change
	store.Subscribe(itemstate.ObserverFunc(func(ch itemstate.Change, _ itemstate.Snapshot) {
		if ch.Closed {
			got = ch
		}
	}))
	// Even a matcher that claims every close is ours must not mark the change as
	// an engine echo: the engine registers no issues/closed echo, so IssueClosed
	// carries the sender only.
	c.SetMatchEchoViaFn(func(typ, action, key string) (bool, string) { return typ == "issues" && action == "closed", "" })
	c.applyIssuesDelta([]byte(`{"action":"closed","sender":{"login":"alice"},"issue":{"number":1},"repository":{"full_name":"owner/repo"}}`), time.Now())
	if !got.Closed || got.Sender != "alice" || got.EchoOfEngine {
		t.Fatalf("closed change = %+v", got)
	}
}

// TestStatusAtGitHubReachesProjectItem (#2246): GitHub's Status-value time
// survives the probe bootstrap and the snapshot-to-ProjectItem translation, so
// the merge-train sort can use it; an item with no time stays zero.
func TestStatusAtGitHubReachesProjectItem(t *testing.T) {
	at := time.Date(2026, 10, 14, 21, 43, 5, 0, time.UTC)
	c := NewCacheImpl(&mockClient{}, itemstate.NewStore(nil), nopLog)
	c.BootstrapFromProbe([]gh.BoardProbeItem{
		{ContentID: "I_001", ItemID: "PVTI_001", Number: 1, Repo: "owner/repo", Status: "Queued", StatusAtGitHub: at},
		{ContentID: "I_002", ItemID: "PVTI_002", Number: 2, Repo: "owner/repo", Status: "Queued"},
	}, "PID")
	board, err := c.FetchProjectBoard("owner", "repo", 1, "organization")
	if err != nil {
		t.Fatalf("FetchProjectBoard: %v", err)
	}
	got := map[int]time.Time{}
	for _, it := range board.Items {
		got[it.Number] = it.StatusAtGitHub
	}
	if !got[1].Equal(at) {
		t.Errorf("#1 StatusAtGitHub = %v, want %v", got[1], at)
	}
	if !got[2].IsZero() {
		t.Errorf("#2 StatusAtGitHub = %v, want zero", got[2])
	}
}

// #2296: a cached set whose latest run is cancelled is not READY, so it is
// confirmed live instead of being served on trust.
func TestFetchCheckRuns_CachedCancelled_ConfirmedLive(t *testing.T) {
	store := itemstate.NewStore(nil)
	store.Apply(itemstate.CheckRunCompleted{
		Repo: "owner/repo",
		SHA:  "sha_cancelled",
		Run:  gh.CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "cancelled"},
	})
	// Live GitHub reports the cancelled run superseded by a successful rerun.
	mc := &mockClient{checkRunsResult: []gh.CheckRun{
		{ID: 1, Name: "test", Status: "completed", Conclusion: "cancelled"},
		{ID: 2, Name: "test", Status: "completed", Conclusion: "success"},
	}}
	c := NewCacheImpl(mc, store, nopLog)

	runs, err := c.FetchCheckRuns("owner", "repo", "sha_cancelled")
	if err != nil {
		t.Fatalf("FetchCheckRuns: %v", err)
	}
	if mc.fetchCheckRunsCount != 1 {
		t.Errorf("a cached cancelled set must be confirmed live, got %d fetches", mc.fetchCheckRunsCount)
	}
	if len(runs) != 2 {
		t.Errorf("expected the live run set, got %+v", runs)
	}
}
