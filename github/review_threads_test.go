package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// pagedThreadServer is a cursor-aware fake of the GraphQL endpoint for the
// review-thread reads (#2645). It serves a PR with `total` threads, the first
// `resolvedFirst` of them resolved and the rest unresolved, oldest-first, and
// honours first/after the way GitHub does. Existing fixtures answer every
// request with the same body; a paged test needs a handler that switches on
// the cursor, or a paging bug passes vacuously.
type pagedThreadServer struct {
	total         int
	resolvedFirst int
	// longThread is the index of a thread with longComments comments (-1 none).
	longThread   int
	longComments int
	// failThreadPage fails the nth (1-based) follow-up thread page with a 500.
	failThreadPage int

	mu           sync.Mutex
	itemReads    int
	prunerReads  int
	threadPages  int
	commentPages int
	pageSizes    []int
}

func newPagedThreadServer(total, resolvedFirst int) *pagedThreadServer {
	return &pagedThreadServer{total: total, resolvedFirst: resolvedFirst, longThread: -1}
}

func (p *pagedThreadServer) commentsOf(i int) int {
	if i == p.longThread {
		return p.longComments
	}
	return 1
}

func (p *pagedThreadServer) comment(thread, k int) map[string]interface{} {
	return map[string]interface{}{
		"id":             fmt.Sprintf("PRC_%d_%d", thread, k),
		"databaseId":     thread*10000 + k + 1,
		"author":         map[string]interface{}{"__typename": "User", "login": "reviewer"},
		"body":           fmt.Sprintf("finding %d.%d", thread, k),
		"createdAt":      "2026-01-15T10:30:00Z",
		"diffHunk":       "@@",
		"path":           "a.go",
		"line":           thread + 1,
		"originalLine":   thread + 1,
		"reactionGroups": []interface{}{},
	}
}

func pageOf(start, size, total int) (end int, info map[string]interface{}) {
	end = start + size
	if end > total {
		end = total
	}
	info = map[string]interface{}{"hasNextPage": end < total, "endCursor": ""}
	if end < total {
		info["endCursor"] = "c" + strconv.Itoa(end)
	}
	return end, info
}

func cursorStart(v map[string]interface{}) int {
	s, _ := v["cursor"].(string)
	if s == "" {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(s, "c"))
	return n
}

func (p *pagedThreadServer) thread(i, commentFirst int) map[string]interface{} {
	n := p.commentsOf(i)
	end, info := pageOf(0, commentFirst, n)
	var nodes []interface{}
	for k := 0; k < end; k++ {
		nodes = append(nodes, p.comment(i, k))
	}
	return map[string]interface{}{
		"id":           fmt.Sprintf("RT_%d", i),
		"isResolved":   i < p.resolvedFirst,
		"isOutdated":   false,
		"path":         "a.go",
		"line":         i + 1,
		"originalLine": i + 1,
		"diffSide":     "RIGHT",
		"comments":     map[string]interface{}{"totalCount": n, "nodes": nodes, "pageInfo": info},
	}
}

func (p *pagedThreadServer) threadConn(start, size int) map[string]interface{} {
	end, info := pageOf(start, size, p.total)
	var nodes []interface{}
	for i := start; i < end; i++ {
		nodes = append(nodes, p.thread(i, 20))
	}
	return map[string]interface{}{"totalCount": p.total, "nodes": nodes, "pageInfo": info}
}

func (p *pagedThreadServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string                 `json:"query"`
		Variables map[string]interface{} `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	var data map[string]interface{}
	switch {
	case strings.Contains(req.Query, "PullRequestReviewThread"):
		p.commentPages++
		var idx int
		fmt.Sscanf(fmt.Sprint(req.Variables["id"]), "RT_%d", &idx)
		start := cursorStart(req.Variables)
		n := p.commentsOf(idx)
		end, info := pageOf(start, 100, n)
		var nodes []interface{}
		for k := start; k < end; k++ {
			nodes = append(nodes, p.comment(idx, k))
		}
		data = map[string]interface{}{"node": map[string]interface{}{
			"comments": map[string]interface{}{"nodes": nodes, "pageInfo": info},
		}}
	case strings.Contains(req.Query, "reviewThreads(first: 100"):
		p.threadPages++
		if p.failThreadPage > 0 && p.threadPages == p.failThreadPage {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		start := cursorStart(req.Variables)
		p.pageSizes = append(p.pageSizes, 100)
		data = map[string]interface{}{"node": map[string]interface{}{"reviewThreads": p.threadConn(start, 100)}}
	case strings.Contains(req.Query, "repository(owner"):
		p.prunerReads++
		data = map[string]interface{}{"repository": map[string]interface{}{"pullRequest": map[string]interface{}{
			"id": "PR_1", "reviewThreads": p.threadConn(0, 50),
		}}}
	default:
		p.itemReads++
		data = map[string]interface{}{"node": map[string]interface{}{
			"comments": map[string]interface{}{"nodes": []interface{}{}, "pageInfo": map[string]interface{}{"hasNextPage": false, "endCursor": ""}},
			"closedByPullRequestsReferences": map[string]interface{}{"nodes": []interface{}{map[string]interface{}{
				"id": "PR_1", "number": 10,
				"comments":       map[string]interface{}{"nodes": []interface{}{}, "pageInfo": map[string]interface{}{"hasNextPage": false, "endCursor": ""}},
				"reviewRequests": map[string]interface{}{"nodes": []interface{}{}},
				"latestReviews":  map[string]interface{}{"nodes": []interface{}{}},
				"reviewThreads":  p.threadConn(0, 50),
			}}},
		}}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"data": data})
}

func (p *pagedThreadServer) client(t *testing.T) (*Client, func()) {
	srv := httptest.NewServer(p)
	return NewClientWithBaseURL("token", srv.URL), srv.Close
}

func unresolvedThreadIDs(item *ProjectItem) map[string]bool {
	ids := map[string]bool{}
	for _, c := range item.LinkedPRReviewThreadComments {
		ids[c.ReviewThreadID] = true
	}
	return ids
}

// TestFetchItemDetails_PagesReviewThreads is the #2645 reproduction: 85
// threads, the oldest 50 resolved, the newest 35 unresolved. Every unresolved
// thread must reach LinkedPRReviewThreadComments.
func TestFetchItemDetails_PagesReviewThreads(t *testing.T) {
	p := newPagedThreadServer(85, 50)
	c, closeFn := p.client(t)
	defer closeFn()

	item := &ProjectItem{ID: "I_1", Number: 1}
	if err := c.FetchItemDetails(item); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}
	ids := unresolvedThreadIDs(item)
	if len(ids) != 35 {
		t.Fatalf("unresolved threads delivered = %d, want 35", len(ids))
	}
	for i := 50; i < 85; i++ {
		if !ids[fmt.Sprintf("RT_%d", i)] {
			t.Errorf("thread RT_%d (past the first page) missing", i)
		}
	}
	if item.LinkedPRResolvedThreadCount != 50 {
		t.Errorf("LinkedPRResolvedThreadCount = %d, want 50", item.LinkedPRResolvedThreadCount)
	}
	if item.LinkedPRThreadsOmitted != 0 {
		t.Errorf("LinkedPRThreadsOmitted = %d, want 0", item.LinkedPRThreadsOmitted)
	}
	if p.threadPages != 1 {
		t.Errorf("follow-up thread pages = %d, want 1 (ceil(85/100)... one page of 100 covers the remaining 35)", p.threadPages)
	}
}

// TestFetchItemDetails_PagingNeutralised proves the test above is not
// vacuous: with paging disabled the 35 later threads are lost.
func TestFetchItemDetails_PagingNeutralised(t *testing.T) {
	p := newPagedThreadServer(85, 50)
	c, closeFn := p.client(t)
	defer closeFn()
	c.SetReviewThreadPagingDisabledForTest(true)

	item := &ProjectItem{ID: "I_1", Number: 1}
	if err := c.FetchItemDetails(item); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}
	if got := len(unresolvedThreadIDs(item)); got != 0 {
		t.Errorf("with paging neutralised %d unresolved threads arrived, want 0 (first 50 are all resolved)", got)
	}
	if p.threadPages != 0 {
		t.Errorf("neutralised read made %d follow-up requests", p.threadPages)
	}
}

// TestFetchItemDetails_NoExtraRequestAtOrBelowFirstPage covers SC-002.
func TestFetchItemDetails_NoExtraRequestAtOrBelowFirstPage(t *testing.T) {
	for _, total := range []int{0, 1, 49, 50} {
		p := newPagedThreadServer(total, 0)
		c, closeFn := p.client(t)
		item := &ProjectItem{ID: "I_1", Number: 1}
		if err := c.FetchItemDetails(item); err != nil {
			t.Fatalf("total %d: %v", total, err)
		}
		closeFn()
		if p.threadPages != 0 || p.commentPages != 0 || p.itemReads != 1 {
			t.Errorf("total %d: item=%d threadPages=%d commentPages=%d, want 1/0/0", total, p.itemReads, p.threadPages, p.commentPages)
		}
		if got := len(unresolvedThreadIDs(item)); got != total {
			t.Errorf("total %d: got %d threads", total, got)
		}
	}
}

// TestFetchItemDetails_ExtraRequestsProportionalToExtraPages covers SC-003.
func TestFetchItemDetails_ExtraRequestsProportionalToExtraPages(t *testing.T) {
	p := newPagedThreadServer(250, 0)
	c, closeFn := p.client(t)
	defer closeFn()
	item := &ProjectItem{ID: "I_1", Number: 1}
	if err := c.FetchItemDetails(item); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}
	// 50 on the first page, then 100 + 100.
	if p.threadPages != 2 {
		t.Errorf("follow-up thread pages = %d, want 2", p.threadPages)
	}
	if got := len(unresolvedThreadIDs(item)); got != 250 {
		t.Errorf("threads = %d, want 250", got)
	}
}

// TestFetchItemDetails_PagesThreadComments covers FR-003: a thread with more
// comments than the first page of 20.
func TestFetchItemDetails_PagesThreadComments(t *testing.T) {
	p := newPagedThreadServer(3, 0)
	p.longThread, p.longComments = 1, 45
	c, closeFn := p.client(t)
	defer closeFn()
	item := &ProjectItem{ID: "I_1", Number: 1}
	if err := c.FetchItemDetails(item); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}
	var n int
	for _, cm := range item.LinkedPRReviewThreadComments {
		if cm.ReviewThreadID == "RT_1" {
			n++
		}
	}
	if n != 45 {
		t.Errorf("comments of the long thread = %d, want 45", n)
	}
	if p.commentPages != 1 {
		t.Errorf("comment pages = %d, want 1", p.commentPages)
	}
}

// TestFetchItemDetails_MidPageFailureIsAnError covers FR-013: a failed later
// page is an error, never a short list reported as complete.
func TestFetchItemDetails_MidPageFailureIsAnError(t *testing.T) {
	p := newPagedThreadServer(300, 50)
	p.failThreadPage = 2
	c, closeFn := p.client(t)
	defer closeFn()
	item := &ProjectItem{ID: "I_1", Number: 1}
	if err := c.FetchItemDetails(item); err == nil {
		t.Fatal("FetchItemDetails succeeded with a failed later page; want an error")
	}
}

// TestFetchItemDetails_ThreadBound covers FR-006/FR-007: at the bound the
// read stops, the omitted count is recorded and every delivered thread is
// kept.
func TestFetchItemDetails_ThreadBound(t *testing.T) {
	total := maxReviewThreadsFetched + 300
	p := newPagedThreadServer(total, 0)
	c, closeFn := p.client(t)
	defer closeFn()
	item := &ProjectItem{ID: "I_1", Number: 1}
	if err := c.FetchItemDetails(item); err != nil {
		t.Fatalf("FetchItemDetails: %v", err)
	}
	got := len(unresolvedThreadIDs(item))
	if got < maxReviewThreadsFetched || got > maxReviewThreadsFetched+reviewThreadFollowUpPage {
		t.Errorf("delivered %d threads, want about %d", got, maxReviewThreadsFetched)
	}
	if item.LinkedPRThreadsOmitted != total-got {
		t.Errorf("LinkedPRThreadsOmitted = %d, want %d", item.LinkedPRThreadsOmitted, total-got)
	}
	if item.LinkedPRThreadsOmitted <= 0 {
		t.Errorf("expected a positive omitted count")
	}
}

// TestFetchItemDetails_DeduplicatesThreads: a thread that appears twice in one
// result (one shifted onto a later page by a mid-read resolve) must not be
// delivered twice.
func TestFetchItemDetails_DeduplicatesThreads(t *testing.T) {
	c := NewClientWithBaseURL("token", "http://unused.invalid")
	first := reviewThreadConn{Nodes: []reviewThreadNode{{ID: "RT_1"}, {ID: "RT_2"}}}
	// No next page, so the dedup is exercised through the add helper path
	// with a repeated ID inside the first page.
	first.Nodes = append(first.Nodes, reviewThreadNode{ID: "RT_1"})
	threads, _, err := c.completeReviewThreads("PR_1", first, func(reviewThreadNode) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if len(threads) != 2 {
		t.Errorf("threads = %d, want 2 after dedup", len(threads))
	}
}

// TestFetchPRReviewThreads_PagesPastFifty covers FR-002 / US2.
func TestFetchPRReviewThreads_PagesPastFifty(t *testing.T) {
	p := newPagedThreadServer(85, 50)
	c, closeFn := p.client(t)
	defer closeFn()
	threads, truncated, err := c.FetchPRReviewThreads("o", "r", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(threads) != 85 {
		t.Fatalf("threads = %d, want 85", len(threads))
	}
	if truncated {
		t.Errorf("threadsTruncated = true below the bound")
	}
	// Unresolved first.
	for i, th := range threads {
		if i < 35 && th.IsResolved {
			t.Fatalf("thread %d resolved but sorted among the first 35", i)
		}
		if i >= 35 && !th.IsResolved {
			t.Fatalf("thread %d unresolved but sorted after the resolved ones", i)
		}
	}
}

func TestFetchPRReviewThreads_PagingNeutralised(t *testing.T) {
	p := newPagedThreadServer(85, 50)
	c, closeFn := p.client(t)
	defer closeFn()
	c.SetReviewThreadPagingDisabledForTest(true)
	threads, truncated, err := c.FetchPRReviewThreads("o", "r", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(threads) != 50 || !truncated {
		t.Errorf("neutralised read = %d threads truncated=%v, want 50/true (the pre-ADR-2645 behaviour)", len(threads), truncated)
	}
}

func TestFetchPRReviewThreads_PagesThreadCommentsAndFailsClosed(t *testing.T) {
	p := newPagedThreadServer(2, 0)
	p.longThread, p.longComments = 0, 30
	c, closeFn := p.client(t)
	threads, _, err := c.FetchPRReviewThreads("o", "r", 10)
	closeFn()
	if err != nil {
		t.Fatal(err)
	}
	var long PRReviewThread
	for _, th := range threads {
		if th.ID == "RT_0" {
			long = th
		}
	}
	if len(long.Comments) != 30 || long.CommentsTruncated {
		t.Errorf("long thread comments = %d truncated=%v, want 30/false", len(long.Comments), long.CommentsTruncated)
	}

	p2 := newPagedThreadServer(300, 0)
	p2.failThreadPage = 1
	c2, closeFn2 := p2.client(t)
	defer closeFn2()
	if _, _, err := c2.FetchPRReviewThreads("o", "r", 10); err == nil {
		t.Error("expected an error when a later page fails")
	}
}

func TestFetchPRReviewThreads_ThreadBoundSetsTruncated(t *testing.T) {
	p := newPagedThreadServer(maxReviewThreadsFetched+500, 0)
	c, closeFn := p.client(t)
	defer closeFn()
	threads, truncated, err := c.FetchPRReviewThreads("o", "r", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Error("threadsTruncated = false at the bound")
	}
	if len(threads) < maxReviewThreadsFetched {
		t.Errorf("threads = %d, want at least %d", len(threads), maxReviewThreadsFetched)
	}
}
