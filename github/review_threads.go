package github

import (
	"fmt"
	"sort"
)

// Review-thread paging (#2645, ADR 2645; amends ADR 1497).
//
// Both review-thread reads (the engine's item-details query and Pruefer's
// FetchPRReviewThreads) ask for a first page of 50 threads. GitHub returns
// threads oldest-first with no filter or ordering argument, so on a long PR
// the first page fills with early, usually resolved, threads and every newer
// thread falls outside it. These helpers follow pageInfo for the remainder.
//
// Paging is keyed on hasNextPage, never on totalCount alone: totalCount only
// feeds the omitted-thread count when a bound is reached.
const (
	// maxReviewThreadsFetched bounds the threads read per PR. It is a cost
	// bound, not a selection: GitHub offers no way to fetch unresolved threads
	// first, so the threads left unread when it is reached are the newest.
	maxReviewThreadsFetched = 2000
	// maxThreadCommentsFetched bounds the comments read per thread.
	maxThreadCommentsFetched = 200
	// reviewThreadFollowUpPage is the page size for every request after the
	// first (GraphQL's maximum).
	reviewThreadFollowUpPage = 100
)

// threadPageInfo is GraphQL's pageInfo for a connection.
type threadPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

// reviewThreadNode is one PullRequestReviewThread as both reads decode it.
// Comment nodes use commentNodeData; the Pruefer read simply leaves the
// location and reaction fields unset.
type reviewThreadNode struct {
	ID           string  `json:"id"`
	IsResolved   bool    `json:"isResolved"`
	IsOutdated   bool    `json:"isOutdated"`
	Path         string  `json:"path"`
	Line         *int    `json:"line"`
	OriginalLine *int    `json:"originalLine"`
	DiffSide     *string `json:"diffSide"`
	Comments     struct {
		TotalCount int               `json:"totalCount"`
		Nodes      []commentNodeData `json:"nodes"`
		PageInfo   threadPageInfo    `json:"pageInfo"`
	} `json:"comments"`

	// commentsTruncated is set when the per-thread comment bound was reached
	// with comments still unread.
	commentsTruncated bool
}

// reviewThreadConn is a reviewThreads connection page.
type reviewThreadConn struct {
	TotalCount int                `json:"totalCount"`
	Nodes      []reviewThreadNode `json:"nodes"`
	PageInfo   threadPageInfo     `json:"pageInfo"`
}

// reviewThreadCommentSelection is the comment selection used when paging a
// thread's comments. It is a superset of what the engine and Pruefer need.
const reviewThreadCommentSelection = `
          id
          databaseId
          author { __typename login }
          body
          createdAt
          diffHunk
          path
          line
          originalLine
          originalCommit { oid }
          reactionGroups {
            content
            reactors { totalCount }
          }`

// fetchNodeReviewThreadsQuery pages a pull request's review threads.
const fetchNodeReviewThreadsQuery = `
query($id: ID!, $cursor: String) {
  node(id: $id) {
    ... on PullRequest {
      reviewThreads(first: 100, after: $cursor) {
        totalCount
        nodes {
          id
          isResolved
          isOutdated
          path
          line
          originalLine
          diffSide
          comments(first: 20) {
            totalCount
            nodes {` + reviewThreadCommentSelection + `
            }
            pageInfo {
              hasNextPage
              endCursor
            }
          }
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

// fetchThreadCommentsQuery pages one review thread's comments.
const fetchThreadCommentsQuery = `
query($id: ID!, $cursor: String) {
  node(id: $id) {
    ... on PullRequestReviewThread {
      comments(first: 100, after: $cursor) {
        nodes {` + reviewThreadCommentSelection + `
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

// SetReviewThreadPagingDisabledForTest makes both review-thread reads behave
// as they did before ADR 2645: the first page only, with no follow-up
// requests and no omission signal. It is the non-vacuity seam for the paging
// tests (FR-015).
func (c *Client) SetReviewThreadPagingDisabledForTest(disabled bool) {
	c.reviewThreadPagingDisabled.Store(disabled)
}

// completeReviewThreads returns every review thread of the PR with node ID
// prID, given the connection's first page, following pageInfo for the rest.
// needComments reports which threads need their comments completed too (the
// engine keeps only unresolved threads' comments; Pruefer needs all).
//
// Any failed page is an error: a partial list is never returned as complete.
// Threads are deduplicated by ID, since a thread resolved mid-read can shift a
// later page. omitted is the number of threads left unread because
// maxReviewThreadsFetched was reached (0 otherwise, and always 0 with paging
// disabled for test, where the caller reports truncation as before).
func (c *Client) completeReviewThreads(prID string, first reviewThreadConn, needComments func(reviewThreadNode) bool) (threads []reviewThreadNode, omitted int, err error) {
	seen := make(map[string]bool, len(first.Nodes))
	add := func(nodes []reviewThreadNode) {
		for _, n := range nodes {
			if n.ID != "" {
				if seen[n.ID] {
					continue
				}
				seen[n.ID] = true
			}
			threads = append(threads, n)
		}
	}
	add(first.Nodes)

	if !c.reviewThreadPagingDisabled.Load() {
		page := first.PageInfo
		for page.HasNextPage && len(threads) < maxReviewThreadsFetched {
			if page.EndCursor == "" {
				return nil, 0, fmt.Errorf("fetching review threads for node %s: hasNextPage=true but endCursor is empty", prID)
			}
			var result struct {
				Data struct {
					Node *struct {
						ReviewThreads *reviewThreadConn `json:"reviewThreads"`
					} `json:"node"`
				} `json:"data"`
			}
			vars := map[string]interface{}{"id": prID, "cursor": page.EndCursor}
			if err := c.graphqlRequest("completeReviewThreads", fetchNodeReviewThreadsQuery, vars, &result); err != nil {
				return nil, 0, fmt.Errorf("fetching review threads for node %s: %w", prID, err)
			}
			if result.Data.Node == nil || result.Data.Node.ReviewThreads == nil {
				return nil, 0, fmt.Errorf("fetching review threads for node %s: node not found or unsupported type", prID)
			}
			add(result.Data.Node.ReviewThreads.Nodes)
			page = result.Data.Node.ReviewThreads.PageInfo
		}
		if page.HasNextPage {
			// Bound reached with threads still unread. The bound is checked
			// between pages, so the last page may overshoot it: trim to the
			// bound so it is exact, then report how many are unread.
			if len(threads) > maxReviewThreadsFetched {
				threads = threads[:maxReviewThreadsFetched]
			}
			omitted = first.TotalCount - len(threads)
			if omitted < 1 {
				omitted = 1
			}
		}
	}

	if c.reviewThreadPagingDisabled.Load() {
		return threads, 0, nil
	}
	for i := range threads {
		if !needComments(threads[i]) || !threads[i].Comments.PageInfo.HasNextPage {
			continue
		}
		if err := c.completeThreadComments(&threads[i]); err != nil {
			return nil, 0, err
		}
	}
	return threads, omitted, nil
}

// completeThreadComments pages the remaining comments of one thread, up to
// maxThreadCommentsFetched, setting commentsTruncated when the bound is hit.
func (c *Client) completeThreadComments(t *reviewThreadNode) error {
	page := t.Comments.PageInfo
	for page.HasNextPage {
		if len(t.Comments.Nodes) >= maxThreadCommentsFetched {
			t.commentsTruncated = true
			return nil
		}
		if page.EndCursor == "" {
			return fmt.Errorf("fetching comments for review thread %s: hasNextPage=true but endCursor is empty", t.ID)
		}
		var result struct {
			Data struct {
				Node *struct {
					Comments *struct {
						Nodes    []commentNodeData `json:"nodes"`
						PageInfo threadPageInfo    `json:"pageInfo"`
					} `json:"comments"`
				} `json:"node"`
			} `json:"data"`
		}
		vars := map[string]interface{}{"id": t.ID, "cursor": page.EndCursor}
		if err := c.graphqlRequest("completeThreadComments", fetchThreadCommentsQuery, vars, &result); err != nil {
			return fmt.Errorf("fetching comments for review thread %s: %w", t.ID, err)
		}
		if result.Data.Node == nil || result.Data.Node.Comments == nil {
			return fmt.Errorf("fetching comments for review thread %s: node not found or unsupported type", t.ID)
		}
		t.Comments.Nodes = append(t.Comments.Nodes, result.Data.Node.Comments.Nodes...)
		page = result.Data.Node.Comments.PageInfo
		if len(t.Comments.Nodes) > maxThreadCommentsFetched {
			// The last page overshot the bound: trim so it is exact.
			t.Comments.Nodes = t.Comments.Nodes[:maxThreadCommentsFetched]
			t.commentsTruncated = true
			return nil
		}
	}
	t.Comments.PageInfo = threadPageInfo{}
	return nil
}

// sortUnresolvedFirst stable-sorts threads so unresolved ones precede
// resolved ones, preserving the connection's order within each group.
func sortUnresolvedFirst(threads []PRReviewThread) {
	sort.SliceStable(threads, func(i, j int) bool {
		return !threads[i].IsResolved && threads[j].IsResolved
	})
}
