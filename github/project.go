package github

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// commentSelectionFragment is the GraphQL field selection for a plain issue/PR
// comment, decoded into commentNodeData. It is hand-inlined into every query
// that fetches a comment list (GraphQL has no query-level fragment reuse
// across separately-constructed query strings, so this is Go-level dedup).
// It intentionally does not include the extra location fields (diffHunk,
// path, line, originalLine) that PR review-thread comments carry — that
// selection is a strict superset and stays hand-written where it's used.
const commentSelectionFragment = `id databaseId author { __typename login } body createdAt reactionGroups { content reactors { totalCount } }`

// commentNodeData holds the raw data for a comment returned from the API.
type commentNodeData struct {
	ID         string `json:"id"`
	DatabaseID int    `json:"databaseId"`
	Author     *struct {
		Typename string `json:"__typename"`
		Login    string `json:"login"`
	} `json:"author"`
	Body           string `json:"body"`
	CreatedAt      string `json:"createdAt"`
	ReactionGroups []struct {
		Content  string `json:"content"`
		Reactors struct {
			TotalCount int `json:"totalCount"`
		} `json:"reactors"`
	} `json:"reactionGroups"`
	// Location fields — populated only for PR review thread comments.
	// Line and OriginalLine are *int because the GitHub API returns null for
	// file-level comments and outdated comments.
	DiffHunk     string `json:"diffHunk"`
	Path         string `json:"path"`
	Line         *int   `json:"line"`
	OriginalLine *int   `json:"originalLine"`
	// OriginalCommit is the commit the review-thread comment was originally
	// posted against (GraphQL PullRequestReviewComment.originalCommit) —
	// populated only for review-thread comments, and nil when GitHub returns
	// null (#2044: attributes a finding to a PR head).
	OriginalCommit *struct {
		OID string `json:"oid"`
	} `json:"originalCommit"`
}

// mergeQueueEntryData holds the raw merge-queue state/position/enqueuer for a
// linked pull request, shared by the two response shapes (itemNode's shallow
// LinkedPRs and FetchItemDetails' LinkedPRs) that both decode a
// mergeQueueEntry field with this exact shape.
type mergeQueueEntryData struct {
	State    string `json:"state"`
	Position int    `json:"position"`
	Enqueuer *struct {
		Login string `json:"login"`
	} `json:"enqueuer"`
}

// toMergeQueueEntry converts raw merge-queue data decoded from the GraphQL
// response into the public MergeQueueEntry type. Returns nil if raw is nil.
func toMergeQueueEntry(raw *mergeQueueEntryData) *MergeQueueEntry {
	if raw == nil {
		return nil
	}
	entry := &MergeQueueEntry{
		State:    raw.State,
		Position: raw.Position,
	}
	if raw.Enqueuer != nil {
		entry.EnqueuerLogin = raw.Enqueuer.Login
	}
	return entry
}

// itemNode mirrors one element of items.nodes in the FetchProjectBoard query.
// This is the shallow version — only fields needed for pre-filtering are
// included. Body, URL, Author, Assignees, and BlockedBy are fetched in the
// deep phase via FetchItemDetails to reduce GraphQL rate limit cost.
type itemNode struct {
	ID               string           `json:"id"`
	UpdatedAt        string           `json:"updatedAt"` // Project item updatedAt (bumped by column moves)
	FieldValueByName *statusValue     `json:"fieldValueByName"`
	StatusLine       *statusLineValue `json:"statusLine"` // display field's own updatedAt (#2048); nil when off or unset
	// LastActivity / LastRun: the other display fields' own updatedAt (#2049).
	LastActivity *statusLineValue `json:"lastActivity"`
	LastRun      *statusLineValue `json:"lastRun"`
	Content      struct {
		Typename   string `json:"__typename"`
		ID         string `json:"id"`
		Number     int    `json:"number"`
		Title      string `json:"title"`
		State      string `json:"state"`
		UpdatedAt  string `json:"updatedAt"`
		Repository *struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		// Milestone is raw so an absent key (never captured) stays
		// distinguishable from an explicit null (no milestone) — #1967 R10.
		Milestone json.RawMessage `json:"milestone"`
		// Comments is the issue's comment count only (#2180). Nil when the
		// content node is not an Issue or the response omitted it.
		Comments *struct {
			TotalCount int `json:"totalCount"`
		} `json:"comments"`
		Labels struct {
			Nodes []struct {
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"labels"`
		LinkedPRs *struct {
			Nodes []struct {
				UpdatedAt           string               `json:"updatedAt"`
				Number              int                  `json:"number"`
				HeadRefOid          string               `json:"headRefOid"`
				IsMergeQueueEnabled bool                 `json:"isMergeQueueEnabled"`
				IsInMergeQueue      bool                 `json:"isInMergeQueue"`
				MergeQueueEntry     *mergeQueueEntryData `json:"mergeQueueEntry"`
			} `json:"nodes"`
		} `json:"closedByPullRequestsReferences"`
	} `json:"content"`
}

// blockedByNode holds raw data for a single "blocked by" relationship from the API.
type blockedByNode struct {
	Number     int    `json:"number"`
	State      string `json:"state"`
	Repository *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
}

// FetchProjectBoard pulls the project board with shallow item data (no comments
// or linked PRs). Use FetchItemDetails to populate comments for specific items.
// This two-phase approach dramatically reduces GraphQL rate limit cost.
//
// When ownerType is non-empty ("user" or "organization"), the board is fetched
// directly using that type, skipping the try-org-then-user fallback. When
// ownerType is empty, the original fallback behavior is preserved.
func (c *Client) FetchProjectBoard(owner, repo string, projectNum int, ownerType string) (*ProjectBoard, error) {
	if ownerType != "" {
		return c.fetchProjectBoard(owner, repo, projectNum, ownerType)
	}
	// Try organization first, then user. GitHub Projects v2 live at the
	// user or org level. We can't know which without checking, so we try
	// org first then fall back to user.
	board, err := c.fetchProjectBoard(owner, repo, projectNum, "organization")
	if err != nil {
		board, err = c.fetchProjectBoard(owner, repo, projectNum, "user")
	}
	return board, err
}

// projectBoardFetchAttempts is the maximum number of times fetchProjectBoard
// will retry the entire pagination if GitHub returns a response that disagrees
// with itself: fewer raw items than totalCount claims, or zero items at all.
//
// Empirically, the GitHub Projects v2 GraphQL endpoint can return inconsistent
// responses during indexer degradation — the same query, hit back-to-back
// within a single second, returned 100 items or 0 items at random. The 0-item
// responses came back with totalCount=0 and HTTP 200, indistinguishable at the
// API level from a genuinely empty project. Without retry, Fabrik silently
// goes idle every poll until GitHub recovers. With retry, transient bad
// indexer hits get masked.
const projectBoardFetchAttempts = 3

// projectBoardFetchBackoff returns the sleep before retry attempt n (1-indexed):
// 0 for the first attempt, then linear (1s, 2s, ...).
func projectBoardFetchBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return 0
	}
	return time.Duration(attempt-1) * time.Second
}

// retryOnEmpty wraps a single-pass fetch with the project-board empty/
// inconsistent-response retry policy: if fetch reports fewer raw items than
// the server's totalCount (or zero items and zero totalCount — an indexer
// hiccup indistinguishable at the API level from a genuinely empty project),
// retry with linear backoff up to projectBoardFetchAttempts times before
// accepting the last observed result. Errors from fetch return immediately —
// retry is for empty/inconsistent successes, not transport failures. opLabel
// only affects the recovery log line's wording.
//
// Retries are silent unless one recovers real items (#1894): a zero that
// exhausts every attempt is indistinguishable here from a genuinely empty
// board, and only the caller knows whether that is plausible, so it reports
// (or deliberately does not) itself.
func retryOnEmpty[T any](opLabel string, fetch func(attempt int) (result T, rawCount, totalCount int, err error)) (T, error) {
	return retryOnEmptyN(opLabel, projectBoardFetchAttempts, fetch)
}

// retryOnEmptyN is retryOnEmpty with an explicit attempt bound. attempts <= 1
// makes a single attempt with no sleep (the quiet mode used while the engine
// has concluded the board is empty).
func retryOnEmptyN[T any](opLabel string, attempts int, fetch func(attempt int) (result T, rawCount, totalCount int, err error)) (T, error) {
	if attempts < 1 {
		attempts = 1
	}
	var lastResult T
	for attempt := 1; attempt <= attempts; attempt++ {
		if d := projectBoardFetchBackoff(attempt); d > 0 {
			time.Sleep(d)
		}
		result, rawCount, totalCount, err := fetch(attempt)
		if err != nil {
			var zero T
			return zero, err
		}
		lastResult = result
		if (totalCount > 0 && rawCount >= totalCount) || rawCount > 0 {
			if attempt > 1 {
				logf(0, "warn",
					"%s recovered %d items after %d attempts (indexer hiccup)\n",
					opLabel, rawCount, attempt)
			}
			return result, nil
		}
	}
	return lastResult, nil
}

// boardAttempts returns the retry bound for the board fetch and probe: one
// attempt while the engine has asked for quiet mode (SetBoardRetryQuiet),
// otherwise projectBoardFetchAttempts.
func (c *Client) boardAttempts() int {
	if c.boardRetryQuiet.Load() {
		return 1
	}
	return projectBoardFetchAttempts
}

// SetBoardRetryQuiet switches the board fetch and probe between the full
// empty-result retry policy (false, the default) and a single attempt with no
// backoff (true). The engine turns it on once it has concluded that the board
// is genuinely empty (#1894) so an idle poll costs one round trip instead of
// three plus 3 s of sleep, and turns it off again the moment items appear.
func (c *Client) SetBoardRetryQuiet(quiet bool) {
	c.boardRetryQuiet.Store(quiet)
}

// paginateGraphQL accumulates all nodes across a cursor-paginated GraphQL
// query. fetchPage is called once per page with the current cursor ("" for
// the first page) and must return that page's nodes plus the pagination
// envelope (hasNextPage, endCursor) and the totalCount the server reported
// for this query (0 if the query doesn't report one). Returns the
// concatenated nodes and the largest totalCount observed across pages.
// opLabel is used only to build the hasNextPage-with-no-cursor error message.
func paginateGraphQL[T any](opLabel string, fetchPage func(cursor string) (nodes []T, hasNextPage bool, endCursor string, totalCount int, err error)) ([]T, int, error) {
	var allNodes []T
	maxTotalCount := 0
	cursor := ""
	for {
		nodes, hasNextPage, endCursor, totalCount, err := fetchPage(cursor)
		if err != nil {
			return nil, 0, err
		}
		if totalCount > maxTotalCount {
			maxTotalCount = totalCount
		}
		allNodes = append(allNodes, nodes...)

		if !hasNextPage {
			break
		}
		if endCursor == "" {
			return nil, 0, fmt.Errorf("%s: hasNextPage=true but endCursor is empty", opLabel)
		}
		cursor = endCursor
	}
	return allNodes, maxTotalCount, nil
}

func (c *Client) fetchProjectBoard(owner, repo string, projectNum int, ownerType string) (*ProjectBoard, error) {
	return retryOnEmptyN("project board fetch", c.boardAttempts(), func(attempt int) (*ProjectBoard, int, int, error) {
		return c.fetchProjectBoardOnce(owner, repo, projectNum, ownerType)
	})
}

// fetchProjectBoardQueryTemplate is the GraphQL query used by fetchProjectBoardOnce
// to fetch one page of project board items. The %s placeholder is filled with
// "organization" or "user" depending on ownerType.
const fetchProjectBoardQueryTemplate = `
query($owner: String!, $projectNum: Int!, $cursor: String, $statusLine: String!, $withStatusLine: Boolean!, $lastActivity: String!, $withLastActivity: Boolean!, $lastRun: String!, $withLastRun: Boolean!) {
  %s(login: $owner) {
    projectV2(number: $projectNum) {
      id
      title
      items(first: 100, after: $cursor) {
        totalCount
        pageInfo {
          hasNextPage
          endCursor
        }
        nodes {
          id
          updatedAt
          fieldValueByName(name: "Status") {
            ... on ProjectV2ItemFieldSingleSelectValue {
              name
              updatedAt
            }
          }
          statusLine: fieldValueByName(name: $statusLine) @include(if: $withStatusLine) {
            ... on ProjectV2ItemFieldTextValue {
              updatedAt
            }
          }
          lastActivity: fieldValueByName(name: $lastActivity) @include(if: $withLastActivity) {
            ... on ProjectV2ItemFieldDateValue {
              updatedAt
            }
          }
          lastRun: fieldValueByName(name: $lastRun) @include(if: $withLastRun) {
            ... on ProjectV2ItemFieldTextValue {
              updatedAt
            }
          }
          content {
            __typename
            ... on Issue {
              id
              number
              title
              state
              updatedAt
              milestone {
                title
                number
              }
              comments {
                totalCount
              }
              repository {
                nameWithOwner
              }
              labels(first: 30) {
                nodes {
                  name
                }
              }
              closedByPullRequestsReferences(first: 5) {
                nodes {
                  updatedAt
                  number
                  headRefOid
                  isMergeQueueEnabled
                  isInMergeQueue
                  mergeQueueEntry {
                    state
                    position
                    enqueuer { login }
                  }
                }
              }
            }
            ... on PullRequest {
              id
              number
              title
              updatedAt
              repository {
                nameWithOwner
              }
              labels(first: 30) {
                nodes {
                  name
                }
              }
            }
          }
        }
      }
    }
  }
  rateLimit { cost }
}`

// fetchProjectBoardOnce performs one full pagination pass and returns the
// resulting board, the raw GraphQL node count (before Fabrik's drafts/repo
// filtering), and the maximum totalCount observed across pages. Callers
// compare rawNodeCount to totalCount to detect indexer-degraded responses
// and decide whether to retry.
func (c *Client) fetchProjectBoardOnce(owner, repo string, projectNum int, ownerType string) (*ProjectBoard, int, int, error) {
	query := fmt.Sprintf(fetchProjectBoardQueryTemplate, ownerType)

	var projectID string
	var projectTitle string

	allNodes, maxTotalCount, err := paginateGraphQL("fetching project board", func(cursor string) ([]itemNode, bool, string, int, error) {
		vars := map[string]interface{}{
			"owner":      owner,
			"projectNum": projectNum,
		}
		c.addDisplayFieldVars(vars)
		if cursor != "" {
			vars["cursor"] = cursor
		}

		var result struct {
			Data map[string]struct {
				ProjectV2 struct {
					ID    string `json:"id"`
					Title string `json:"title"`
					Items struct {
						TotalCount int `json:"totalCount"`
						PageInfo   struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []itemNode `json:"nodes"`
					} `json:"items"`
				} `json:"projectV2"`
			} `json:"data"`
		}

		if err := c.graphqlRequest("fetchProjectBoardOnce", query, vars, &result); err != nil {
			return nil, false, "", 0, fmt.Errorf("fetching project board: %w", err)
		}

		ownerData, ok := result.Data[ownerType]
		if !ok {
			return nil, false, "", 0, fmt.Errorf("fetching project board: no %s data in response", ownerType)
		}
		proj := ownerData.ProjectV2
		if projectID == "" {
			projectID = proj.ID
			projectTitle = proj.Title
		}
		return proj.Items.Nodes, proj.Items.PageInfo.HasNextPage, proj.Items.PageInfo.EndCursor, proj.Items.TotalCount, nil
	})
	if err != nil {
		return nil, 0, 0, err
	}

	board := &ProjectBoard{ProjectID: projectID, Title: projectTitle, OwnerType: ownerType}

	for _, node := range allNodes {
		// Skip items whose content was not returned (empty content ID, e.g. draft issues)
		if node.Content.ID == "" {
			continue
		}

		item := ProjectItem{
			ID:       node.Content.ID,
			ItemID:   node.ID,
			Number:   node.Content.Number,
			Title:    node.Content.Title,
			IsPR:     node.Content.Typename == "PullRequest",
			IsClosed: node.Content.Typename != "PullRequest" && node.Content.State == "CLOSED",
		}
		if node.Content.Repository != nil {
			item.Repo = node.Content.Repository.NameWithOwner
		}

		if t, err := parseTime(node.Content.UpdatedAt); err == nil {
			item.UpdatedAt = t
		}
		// Project item updatedAt is bumped by board column moves, which don't
		// affect the issue's own updatedAt. Use whichever is later.
		if t, ok := projectItemUpdatedAt(node.UpdatedAt, node.StatusLine, node.LastActivity, node.LastRun); ok && t.After(item.UpdatedAt) {
			item.UpdatedAt = t
		}
		// The issue and project-item layers, before the linked PR is folded in
		// (#2180): the cache compares each layer against its own baseline.
		item.IssueLayerUpdatedAt = item.UpdatedAt
		if node.Content.Comments != nil {
			item.IssueCommentTotal = node.Content.Comments.TotalCount
			item.IssueCommentTotalKnown = true
		}
		// Use the latest updatedAt across the issue, project item, and linked PRs
		// so that comments on a linked PR are detected as changes even though the
		// issue itself doesn't update.
		if node.Content.LinkedPRs != nil {
			for i, pr := range node.Content.LinkedPRs.Nodes {
				if t, err := parseTime(pr.UpdatedAt); err == nil {
					if i == 0 {
						item.LinkedPRUpdatedAt = t
					}
					if t.After(item.UpdatedAt) {
						item.UpdatedAt = t
					}
				}
			}
			if len(node.Content.LinkedPRs.Nodes) > 0 {
				pr0 := node.Content.LinkedPRs.Nodes[0]
				item.LinkedPRNumberShallow = pr0.Number
				item.LinkedPRHeadSHA = pr0.HeadRefOid
				item.LinkedPRIsMergeQueueEnabled = pr0.IsMergeQueueEnabled
				item.LinkedPRIsInMergeQueue = pr0.IsInMergeQueue
				item.LinkedPRMergeQueueEntry = toMergeQueueEntry(pr0.MergeQueueEntry)
			}
		}

		if node.FieldValueByName != nil {
			item.Status = node.FieldValueByName.Name
			item.StatusAtGitHub = node.FieldValueByName.movedAt()
		}

		item.Milestone, item.MilestoneKnown = parseMilestone(node.Content.Milestone)

		// Populate minimal label set (first:5) for cleanupClosedIssueLocks on
		// closed items (which are never deep-fetched). Open items receive a full,
		// authoritative label set from FetchItemDetails.
		for _, l := range node.Content.Labels.Nodes {
			item.Labels = append(item.Labels, l.Name)
		}

		board.Items = append(board.Items, item)
	}

	return board, len(allNodes), maxTotalCount, nil
}

// parseMilestone decodes the raw `milestone` field of an Issue content node.
// An absent key (len(raw)==0) is unknown; an explicit null is known-none; an
// object is known-set. A malformed value is treated as unknown (never "none").
func parseMilestone(raw json.RawMessage) (*Milestone, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if string(raw) == "null" {
		return nil, true
	}
	var m struct {
		Title  string `json:"title"`
		Number int    `json:"number"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, false
	}
	return &Milestone{Title: m.Title, Number: m.Number}, true
}

// probeItemNode mirrors one element of items.nodes in the ProbeProjectBoard query.
// No labels are included; only scalar identity fields and one linked-PR node,
// which is sufficient to detect updatedAt drift without the per-item label cost.
type probeItemNode struct {
	ID               string           `json:"id"`
	UpdatedAt        string           `json:"updatedAt"` // Project item updatedAt (bumped by column moves)
	FieldValueByName *statusValue     `json:"fieldValueByName"`
	StatusLine       *statusLineValue `json:"statusLine"` // display field's own updatedAt (#2048); nil when off or unset
	// LastActivity / LastRun: the other display fields' own updatedAt (#2049).
	LastActivity *statusLineValue `json:"lastActivity"`
	LastRun      *statusLineValue `json:"lastRun"`
	Content      struct {
		Typename   string `json:"__typename"`
		ID         string `json:"id"`
		Number     int    `json:"number"`
		State      string `json:"state"`
		UpdatedAt  string `json:"updatedAt"`
		Repository *struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		// Comments is the issue's comment count only (#2180).
		Comments *struct {
			TotalCount int `json:"totalCount"`
		} `json:"comments"`
		// first: 1 is sufficient — each issue has at most one Fabrik-managed PR.
		LinkedPRs *struct {
			Nodes []struct {
				Number     int    `json:"number"`
				UpdatedAt  string `json:"updatedAt"`
				HeadRefOid string `json:"headRefOid"`
				// Scalars for the overseer PR facts (#2122); no connection added.
				State            string `json:"state"`
				IsDraft          bool   `json:"isDraft"`
				Merged           bool   `json:"merged"`
				Mergeable        string `json:"mergeable"`
				MergeStateStatus string `json:"mergeStateStatus"`
			} `json:"nodes"`
		} `json:"closedByPullRequestsReferences"`
	} `json:"content"`
}

// ProbeProjectBoard fetches a minimal probe of the project board — only scalar
// identity fields and one linked-PR node per item, no labels. Used by the
// per-poll refresh path to detect updatedAt drift without the GraphQL cost of
// labels(first:30) and closedByPullRequestsReferences(first:5).
//
// Returns []BoardProbeItem (one per non-draft item), the projectID string, and
// any error. Items whose content node ID is empty (draft issues) are skipped.
//
// When ownerType is non-empty ("user" or "organization"), the board is fetched
// directly using that type, skipping the try-org-then-user fallback.
func (c *Client) ProbeProjectBoard(owner, repo string, projectNum int, ownerType string) ([]BoardProbeItem, string, error) {
	if ownerType != "" {
		return c.probeProjectBoard(owner, repo, projectNum, ownerType)
	}
	items, projectID, err := c.probeProjectBoard(owner, repo, projectNum, "organization")
	if err != nil {
		items, projectID, err = c.probeProjectBoard(owner, repo, projectNum, "user")
	}
	return items, projectID, err
}

// probeBoardResult bundles probeProjectBoardOnce's two success values so
// retryOnEmpty's single-result-type contract can carry both through retries.
type probeBoardResult struct {
	Items     []BoardProbeItem
	ProjectID string
}

func (c *Client) probeProjectBoard(owner, repo string, projectNum int, ownerType string) ([]BoardProbeItem, string, error) {
	result, err := retryOnEmptyN("project board probe", c.boardAttempts(), func(attempt int) (probeBoardResult, int, int, error) {
		items, projectID, rawNodeCount, totalCount, err := c.probeProjectBoardOnce(owner, repo, projectNum, ownerType)
		return probeBoardResult{Items: items, ProjectID: projectID}, rawNodeCount, totalCount, err
	})
	if err != nil {
		return nil, "", err
	}
	return result.Items, result.ProjectID, nil
}

// probeProjectBoardQueryTemplate is the GraphQL query used by probeProjectBoardOnce.
// The %s placeholder is filled with "organization" or "user" depending on ownerType.
const probeProjectBoardQueryTemplate = `
query($owner: String!, $projectNum: Int!, $cursor: String, $statusLine: String!, $withStatusLine: Boolean!, $lastActivity: String!, $withLastActivity: Boolean!, $lastRun: String!, $withLastRun: Boolean!) {
  %s(login: $owner) {
    projectV2(number: $projectNum) {
      id
      items(first: 100, after: $cursor) {
        totalCount
        pageInfo {
          hasNextPage
          endCursor
        }
        nodes {
          id
          updatedAt
          fieldValueByName(name: "Status") {
            ... on ProjectV2ItemFieldSingleSelectValue {
              name
              updatedAt
            }
          }
          statusLine: fieldValueByName(name: $statusLine) @include(if: $withStatusLine) {
            ... on ProjectV2ItemFieldTextValue {
              updatedAt
            }
          }
          lastActivity: fieldValueByName(name: $lastActivity) @include(if: $withLastActivity) {
            ... on ProjectV2ItemFieldDateValue {
              updatedAt
            }
          }
          lastRun: fieldValueByName(name: $lastRun) @include(if: $withLastRun) {
            ... on ProjectV2ItemFieldTextValue {
              updatedAt
            }
          }
          content {
            __typename
            ... on Issue {
              id
              number
              state
              updatedAt
              comments {
                totalCount
              }
              repository {
                nameWithOwner
              }
              closedByPullRequestsReferences(first: 1) {
                nodes {
                  number
                  updatedAt
                  headRefOid
                  state
                  isDraft
                  merged
                  mergeable
                  mergeStateStatus
                  isMergeQueueEnabled
                  isInMergeQueue
                  mergeQueueEntry {
                    state
                    position
                    enqueuer { login }
                  }
                }
              }
            }
            ... on PullRequest {
              id
              number
              updatedAt
              repository {
                nameWithOwner
              }
            }
          }
        }
      }
    }
  }
  rateLimit { cost }
}`

func (c *Client) probeProjectBoardOnce(owner, repo string, projectNum int, ownerType string) ([]BoardProbeItem, string, int, int, error) {
	query := fmt.Sprintf(probeProjectBoardQueryTemplate, ownerType)

	var projectID string

	allNodes, maxTotalCount, err := paginateGraphQL("probing project board", func(cursor string) ([]probeItemNode, bool, string, int, error) {
		vars := map[string]interface{}{
			"owner":      owner,
			"projectNum": projectNum,
		}
		c.addDisplayFieldVars(vars)
		if cursor != "" {
			vars["cursor"] = cursor
		}

		var result struct {
			Data map[string]struct {
				ProjectV2 struct {
					ID    string `json:"id"`
					Items struct {
						TotalCount int `json:"totalCount"`
						PageInfo   struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []probeItemNode `json:"nodes"`
					} `json:"items"`
				} `json:"projectV2"`
			} `json:"data"`
		}

		if err := c.graphqlRequest("probeProjectBoardOnce", query, vars, &result); err != nil {
			return nil, false, "", 0, fmt.Errorf("probing project board: %w", err)
		}

		ownerData, ok := result.Data[ownerType]
		if !ok {
			return nil, false, "", 0, fmt.Errorf("probing project board: no %s data in response", ownerType)
		}
		proj := ownerData.ProjectV2
		if projectID == "" {
			projectID = proj.ID
		}
		return proj.Items.Nodes, proj.Items.PageInfo.HasNextPage, proj.Items.PageInfo.EndCursor, proj.Items.TotalCount, nil
	})
	if err != nil {
		return nil, "", 0, 0, err
	}

	var items []BoardProbeItem
	for _, node := range allNodes {
		if node.Content.ID == "" {
			continue
		}

		item := BoardProbeItem{
			ItemID:    node.ID,
			ContentID: node.Content.ID,
			Number:    node.Content.Number,
			IsPR:      node.Content.Typename == "PullRequest",
			IsClosed:  node.Content.Typename != "PullRequest" && node.Content.State == "CLOSED",
			State:     node.Content.State,
		}
		if node.Content.Repository != nil {
			item.Repo = node.Content.Repository.NameWithOwner
		}
		if node.FieldValueByName != nil {
			item.Status = node.FieldValueByName.Name
			item.StatusAtGitHub = node.FieldValueByName.movedAt()
		}

		// effectiveUpdatedAt = max(content.updatedAt, projectItem.updatedAt, linkedPR.updatedAt)
		if t, err := parseTime(node.Content.UpdatedAt); err == nil {
			item.EffectiveUpdatedAt = t
		}
		if t, ok := projectItemUpdatedAt(node.UpdatedAt, node.StatusLine, node.LastActivity, node.LastRun); ok && t.After(item.EffectiveUpdatedAt) {
			item.EffectiveUpdatedAt = t
		}
		item.IssueLayerUpdatedAt = item.EffectiveUpdatedAt
		if node.Content.Comments != nil {
			item.IssueCommentTotal = node.Content.Comments.TotalCount
			item.IssueCommentTotalKnown = true
		}
		if node.Content.LinkedPRs != nil && len(node.Content.LinkedPRs.Nodes) > 0 {
			pr := node.Content.LinkedPRs.Nodes[0]
			item.LinkedPRNumber = pr.Number
			item.LinkedPRHeadSHA = pr.HeadRefOid
			item.LinkedPRFacts = probePRFacts(pr.State, pr.IsDraft, pr.Merged, pr.Mergeable, pr.MergeStateStatus)
			if t, err := parseTime(pr.UpdatedAt); err == nil {
				item.LinkedPRUpdatedAt = t
				if t.After(item.EffectiveUpdatedAt) {
					item.EffectiveUpdatedAt = t
				}
			}
		}

		items = append(items, item)
	}

	return items, projectID, len(allNodes), maxTotalCount, nil
}

// fetchItemDetailsQuery is the GraphQL query used by FetchItemDetails to fetch
// full item data (labels, comments, blockedBy, linked PRs) via a single node query.
const fetchItemDetailsQuery = `
query($id: ID!) {
  node(id: $id) {
    ... on Issue {
      number
      title
      body
      url
      closed
      repository { nameWithOwner }
      author { __typename login }
      labels(first: 20) {
        nodes { name }
        pageInfo { hasNextPage endCursor }
      }
      assignees(first: 10) {
        nodes { login }
      }
      blockedBy(first: 10) {
        pageInfo { hasNextPage endCursor }
        nodes {
          number
          state
          repository { nameWithOwner }
        }
      }
      comments(first: 100) {
        nodes { ` + commentSelectionFragment + ` }
        pageInfo { hasNextPage endCursor }
      }
      closedByPullRequestsReferences(first: 10) {
        nodes {
          id
          number
          headRefOid
          isMergeQueueEnabled
          isInMergeQueue
          mergeQueueEntry {
            state
            position
            enqueuer { login }
          }
          comments(first: 100) {
            nodes { ` + commentSelectionFragment + ` }
            pageInfo { hasNextPage endCursor }
          }
          reviewRequests(first: 10) {
            nodes {
              requestedReviewer {
                __typename
                ... on User { login }
                ... on Bot { login }
              }
            }
          }
          latestReviews(first: 10) {
            nodes {
              id
              databaseId
              author { __typename login }
              state
              body
              submittedAt
              commit { oid }
            }
          }
          reviewThreads(first: 50) {
            totalCount
            pageInfo {
              hasNextPage
              endCursor
            }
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
                pageInfo {
                  hasNextPage
                  endCursor
                }
                nodes {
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
                  }
                }
              }
            }
          }
        }
      }
    }
    ... on PullRequest {
      title
      body
      url
      author { __typename login }
      labels(first: 20) {
        nodes { name }
        pageInfo { hasNextPage endCursor }
      }
      assignees(first: 10) {
        nodes { login }
      }
      comments(first: 100) {
        nodes { ` + commentSelectionFragment + ` }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
  rateLimit { cost }
}`

// fetchItemDetailsResult is the decoded response shape for fetchItemDetailsQuery.
type fetchItemDetailsResult struct {
	Data struct {
		Node *fetchItemDetailsNode `json:"node"`
	} `json:"data"`
}

// fetchItemDetailsNode is the node payload within fetchItemDetailsResult.
type fetchItemDetailsNode struct {
	Number     int    `json:"number"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	URL        string `json:"url"`
	Closed     bool   `json:"closed"`
	Repository *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	Author *struct {
		Typename string `json:"__typename"`
		Login    string `json:"login"`
	} `json:"author"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"labels"`
	Assignees struct {
		Nodes []struct {
			Login string `json:"login"`
		} `json:"nodes"`
	} `json:"assignees"`
	BlockedBy *struct {
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []blockedByNode `json:"nodes"`
	} `json:"blockedBy"`
	Comments struct {
		Nodes    []commentNodeData `json:"nodes"`
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"comments"`
	LinkedPRs *struct {
		Nodes []struct {
			ID                  string               `json:"id"`
			Number              int                  `json:"number"`
			HeadRefOid          string               `json:"headRefOid"`
			IsMergeQueueEnabled bool                 `json:"isMergeQueueEnabled"`
			IsInMergeQueue      bool                 `json:"isInMergeQueue"`
			MergeQueueEntry     *mergeQueueEntryData `json:"mergeQueueEntry"`
			Comments            struct {
				Nodes    []commentNodeData `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"comments"`
			ReviewRequests struct {
				Nodes []struct {
					RequestedReviewer struct {
						Typename string `json:"__typename"`
						Login    string `json:"login"`
					} `json:"requestedReviewer"`
				} `json:"nodes"`
			} `json:"reviewRequests"`
			LatestReviews struct {
				Nodes []struct {
					ID         string `json:"id"`
					DatabaseID int    `json:"databaseId"`
					Author     *struct {
						Typename string `json:"__typename"`
						Login    string `json:"login"`
					} `json:"author"`
					State       string `json:"state"`
					Body        string `json:"body"`
					SubmittedAt string `json:"submittedAt"`
					Commit      *struct {
						OID string `json:"oid"`
					} `json:"commit"`
				} `json:"nodes"`
			} `json:"latestReviews"`
			ReviewThreads reviewThreadConn `json:"reviewThreads"`
		} `json:"nodes"`
	} `json:"closedByPullRequestsReferences"`
}

// FetchItemDetails populates the Comments, Labels, Body, URL, Author, Assignees,
// BlockedBy, and (Issue-typed items only) IsClosed fields of a ProjectItem by
// fetching full item data via individual node queries. This is the "deep" phase
// of the two-phase fetch approach. If item.Number is zero (e.g., for
// projects_v2_item.created with only a node_id), it is populated from the
// GraphQL response.
func (c *Client) FetchItemDetails(item *ProjectItem) error {
	// Stamped before the request, like ProjectBoard.FetchedAt: an engine write
	// that lands after this instant may not be in the response (#2344).
	startedAt := time.Now()
	vars := map[string]interface{}{
		"id": item.ID,
	}

	var result fetchItemDetailsResult
	if err := c.graphqlRequest("FetchItemDetails", fetchItemDetailsQuery, vars, &result); err != nil {
		return fmt.Errorf("fetching details for item #%d: %w", item.Number, err)
	}
	item.DeepFetchLive = true
	item.DeepFetchStartedAt = startedAt
	if result.Data.Node == nil {
		return fmt.Errorf("fetching details for item #%d: node not found", item.Number)
	}

	node := result.Data.Node

	// Populate item.Number from GraphQL response if it was zero (e.g., projects_v2_item.created
	// provides only a node_id, so the caller sets item.Number=0 and we fill it in here).
	if item.Number == 0 && node.Number > 0 {
		item.Number = node.Number
	}

	// Populate item.Repo when not yet set (e.g. projects_v2_item.created path where
	// the caller constructs a bare ProjectItem with only ID set).
	if item.Repo == "" && node.Repository != nil {
		item.Repo = node.Repository.NameWithOwner
	}

	// Populate scalar fields
	item.Title = node.Title
	item.Body = node.Body
	item.URL = node.URL
	// IsClosed is documented (types.go) and tested (TestFetchProjectBoard_IsClosed_PRItem,
	// TestProbeProjectBoard_IsClosed) as always false for PR-typed items; several
	// callers (e.g. engine/item.go) rely on that invariant without an explicit
	// !IsPR guard of their own. The `closed` query field above is scoped to the
	// Issue fragment only (not PullRequest) to match, but guard here too in case
	// that ever changes.
	if !item.IsPR {
		item.IsClosed = node.Closed
	}
	if node.Author != nil {
		item.Author = restShapedLogin(node.Author.Login, node.Author.Typename)
	}

	// Populate assignees
	item.Assignees = nil
	for _, a := range node.Assignees.Nodes {
		item.Assignees = append(item.Assignees, a.Login)
	}

	if err := c.applyLabels(item, node); err != nil {
		return err
	}
	if err := c.applyBlockedBy(item, node); err != nil {
		return err
	}
	if err := c.applyComments(item, node); err != nil {
		return err
	}
	if err := c.applyLinkedPRs(item, node); err != nil {
		return err
	}

	return nil
}

// applyLabels resets and repopulates item.Labels from the deep-fetch response,
// which is authoritative (unlike the shallow board-fetch label set).
func (c *Client) applyLabels(item *ProjectItem, node *fetchItemDetailsNode) error {
	item.Labels = nil
	for _, l := range node.Labels.Nodes {
		item.Labels = append(item.Labels, l.Name)
	}
	if node.Labels.PageInfo.HasNextPage {
		extra, err := c.fetchNodeLabels(item.ID, node.Labels.PageInfo.EndCursor)
		if err != nil {
			return err
		}
		item.Labels = append(item.Labels, extra...)
	}
	return nil
}

// applyBlockedBy resets and repopulates item.BlockedBy (Issues only; PRs will
// have a nil BlockedBy node). Paginates past the initial first-10 page the
// same way applyLabels does for labels — a parent issue block-spawning more
// than 10 children (ADR-1583) would otherwise have its later blockedBy edges
// silently dropped, which can make a resumed spawn's already-linked check
// wrongly report "not linked" and re-issue AddBlockedByIssue for an edge
// that's already wired (see #1583 review discussion).
func (c *Client) applyBlockedBy(item *ProjectItem, node *fetchItemDetailsNode) error {
	item.BlockedBy = nil
	if node.BlockedBy == nil {
		return nil
	}
	nodes := node.BlockedBy.Nodes
	if node.BlockedBy.PageInfo.HasNextPage {
		extra, err := c.fetchNodeBlockedBy(item.ID, node.BlockedBy.PageInfo.EndCursor)
		if err != nil {
			return err
		}
		nodes = append(nodes, extra...)
	}
	for _, dep := range nodes {
		d := Dependency{
			Number: dep.Number,
			State:  dep.State,
		}
		if dep.Repository != nil {
			d.Repo = dep.Repository.NameWithOwner
		}
		item.BlockedBy = append(item.BlockedBy, d)
	}
	return nil
}

// applyComments resets item.Comments and repopulates it from the item's own
// (non-linked-PR) comments. Reset happens here (rather than in FetchItemDetails)
// so repeated FetchItemDetails calls (e.g. during progress detection in the
// turn-extension loop) are idempotent.
func (c *Client) applyComments(item *ProjectItem, node *fetchItemDetailsNode) error {
	item.Comments = nil
	commentNodes := node.Comments.Nodes
	if node.Comments.PageInfo.HasNextPage {
		extra, err := c.fetchNodeComments(item.ID, node.Comments.PageInfo.EndCursor)
		if err != nil {
			return err
		}
		commentNodes = append(commentNodes, extra...)
	}
	for _, cm := range commentNodes {
		item.Comments = append(item.Comments, toComment(cm, 0))
	}
	return nil
}

// applyLinkedPRs resets the LinkedPR* fields and repopulates them by merging
// comments, review requests, reviews, and unresolved review-thread comments
// from every linked PR into item.Comments and the LinkedPR* fields.
func (c *Client) applyLinkedPRs(item *ProjectItem, node *fetchItemDetailsNode) error {
	item.LinkedPRNumber = 0
	item.LinkedPRReviewRequests = nil
	item.LinkedPRReviews = nil
	item.LinkedPRReviewThreadComments = nil
	item.LinkedPRResolvedThreadCount = 0
	item.LinkedPRThreadsOmitted = 0
	item.LinkedPRIsMergeQueueEnabled = false
	item.LinkedPRIsInMergeQueue = false
	item.LinkedPRMergeQueueEntry = nil

	if node.LinkedPRs == nil {
		return nil
	}
	for i, pr := range node.LinkedPRs.Nodes {
		// Record the first linked PR's number, head SHA, and queue state for
		// REST re-request, CI gate calls, and merge-queue integration.
		if i == 0 {
			item.LinkedPRNumber = pr.Number
			item.LinkedPRHeadSHA = pr.HeadRefOid
			item.LinkedPRIsMergeQueueEnabled = pr.IsMergeQueueEnabled
			item.LinkedPRIsInMergeQueue = pr.IsInMergeQueue
			item.LinkedPRMergeQueueEntry = toMergeQueueEntry(pr.MergeQueueEntry)
		}
		prCommentNodes := pr.Comments.Nodes
		if pr.Comments.PageInfo.HasNextPage {
			extra, err := c.fetchNodeComments(pr.ID, pr.Comments.PageInfo.EndCursor)
			if err != nil {
				return err
			}
			prCommentNodes = append(prCommentNodes, extra...)
		}
		for _, cm := range prCommentNodes {
			item.Comments = append(item.Comments, toComment(cm, pr.Number))
		}
		for _, rr := range pr.ReviewRequests.Nodes {
			if login := rr.RequestedReviewer.Login; login != "" {
				isBot := rr.RequestedReviewer.Typename == "Bot" || isBotLogin(login)
				item.LinkedPRReviewRequests = append(item.LinkedPRReviewRequests, ReviewRequest{Login: login, IsBot: isBot})
			}
		}
		for _, rev := range pr.LatestReviews.Nodes {
			if rev.Author != nil && rev.Author.Login != "" {
				author := rev.Author.Login
				// GraphQL's Bot.login omits the "[bot]" suffix that REST's
				// user.login includes for the same account (see
				// stripBotSuffix's doc comment in engine/reviews.go) —
				// normalize it in here so PRReview.Author is canonically
				// REST-shaped regardless of ingestion path. Without this,
				// gh.IsBotLogin(review.Author) silently returns false for
				// every review fetched via the default GraphQL path (the
				// common case — the REST fallback only applies to
				// base:<branch> items), so a self-submitting review bot
				// that has no other recognizable login pattern (e.g.
				// handarbeit-pruefer, #1045) would never be recognized as
				// a bot in a rendered comment prompt.
				author = restShapedLogin(author, rev.Author.Typename)
				review := PRReview{
					Author:     author,
					State:      rev.State,
					Body:       rev.Body,
					DatabaseID: rev.DatabaseID,
					NodeID:     rev.ID,
				}
				if rev.Commit != nil {
					review.CommitID = rev.Commit.OID
				}
				if t, err := parseTime(rev.SubmittedAt); err == nil {
					review.SubmittedAt = t
				}
				item.LinkedPRReviews = append(item.LinkedPRReviews, review)
			}
		}
		threads, omitted, err := c.completeReviewThreads(pr.ID, pr.ReviewThreads, func(t reviewThreadNode) bool { return !t.IsResolved })
		if err != nil {
			return err
		}
		if omitted > 0 {
			item.LinkedPRThreadsOmitted += omitted
			logf(item.Number, "review-threads", "PR #%d has more than %d review threads; %d not read (the newest)", pr.Number, maxReviewThreadsFetched, omitted)
		}
		for _, thread := range threads {
			if thread.commentsTruncated {
				logf(item.Number, "review-threads", "PR #%d thread %s has more than %d comments; the rest were not read", pr.Number, thread.ID, maxThreadCommentsFetched)
			}
			if thread.IsResolved {
				item.LinkedPRResolvedThreadCount++
				continue
			}
			for _, cm := range thread.Comments.Nodes {
				c := toComment(cm, pr.Number)
				c.ReviewThreadID = thread.ID
				c.IsOutdated = thread.IsOutdated
				item.LinkedPRReviewThreadComments = append(item.LinkedPRReviewThreadComments, c)
			}
		}
	}
	return nil
}

// toComment converts raw commentNodeData into a domain Comment.
func toComment(cm commentNodeData, fromPR int) Comment {
	var line, originalLine int
	if cm.Line != nil {
		line = *cm.Line
	}
	if cm.OriginalLine != nil {
		originalLine = *cm.OriginalLine
	}
	c := Comment{
		ID:           cm.ID,
		DatabaseID:   cm.DatabaseID,
		Body:         cm.Body,
		FromPR:       fromPR,
		Path:         cm.Path,
		Line:         line,
		OriginalLine: originalLine,
		DiffHunk:     cm.DiffHunk,
	}
	if cm.OriginalCommit != nil {
		c.CommitOID = cm.OriginalCommit.OID
	}
	if cm.Author != nil {
		c.Author = restShapedLogin(cm.Author.Login, cm.Author.Typename)
	}
	if t, err := parseTime(cm.CreatedAt); err == nil {
		c.CreatedAt = t
	}
	for _, rg := range cm.ReactionGroups {
		c.Reactions = append(c.Reactions, ReactionGroup{
			Content: rg.Content,
			Count:   rg.Reactors.TotalCount,
		})
	}
	return c
}

// fetchNodeCommentsQuery is the GraphQL query used by fetchNodeComments.
const fetchNodeCommentsQuery = `
query($id: ID!, $cursor: String) {
  node(id: $id) {
    ... on Issue {
      comments(first: 100, after: $cursor) {
        nodes { ` + commentSelectionFragment + ` }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
    ... on PullRequest {
      comments(first: 100, after: $cursor) {
        nodes { ` + commentSelectionFragment + ` }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

// fetchNodeComments fetches all remaining comments for an issue or PR node,
// starting from the given cursor.
func (c *Client) fetchNodeComments(nodeID, startCursor string) ([]commentNodeData, error) {
	query := fetchNodeCommentsQuery

	var allNodes []commentNodeData
	cursor := startCursor
	for {
		vars := map[string]interface{}{
			"id":     nodeID,
			"cursor": cursor,
		}

		var result struct {
			Data struct {
				Node *struct {
					Comments struct {
						Nodes    []commentNodeData `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"comments"`
				} `json:"node"`
			} `json:"data"`
		}

		if err := c.graphqlRequest("fetchNodeComments", query, vars, &result); err != nil {
			return nil, fmt.Errorf("fetching comments for node %s: %w", nodeID, err)
		}
		if result.Data.Node == nil {
			return nil, fmt.Errorf("fetching comments for node %s: node not found or unsupported type", nodeID)
		}

		page := result.Data.Node.Comments
		allNodes = append(allNodes, page.Nodes...)
		if !page.PageInfo.HasNextPage {
			break
		}
		if page.PageInfo.EndCursor == "" {
			return nil, fmt.Errorf("fetching comments for node %s: hasNextPage=true but endCursor is empty", nodeID)
		}
		cursor = page.PageInfo.EndCursor
	}
	return allNodes, nil
}

// fetchNodeLabelsQuery is the GraphQL query used by fetchNodeLabels.
const fetchNodeLabelsQuery = `
query($id: ID!, $cursor: String) {
  node(id: $id) {
    ... on Issue {
      labels(first: 100, after: $cursor) {
        nodes {
          name
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
    ... on PullRequest {
      labels(first: 100, after: $cursor) {
        nodes {
          name
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

// fetchNodeLabels fetches all remaining labels for an issue or PR node,
// starting from the given cursor.
func (c *Client) fetchNodeLabels(nodeID, startCursor string) ([]string, error) {
	query := fetchNodeLabelsQuery

	var allLabels []string
	cursor := startCursor
	for {
		vars := map[string]interface{}{
			"id":     nodeID,
			"cursor": cursor,
		}

		var result struct {
			Data struct {
				Node *struct {
					Labels struct {
						Nodes []struct {
							Name string `json:"name"`
						} `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"labels"`
				} `json:"node"`
			} `json:"data"`
		}

		if err := c.graphqlRequest("fetchNodeLabels", query, vars, &result); err != nil {
			return nil, fmt.Errorf("fetching labels for node %s: %w", nodeID, err)
		}
		if result.Data.Node == nil {
			return nil, fmt.Errorf("fetching labels for node %s: node not found or unsupported type", nodeID)
		}

		page := result.Data.Node.Labels
		for _, n := range page.Nodes {
			allLabels = append(allLabels, n.Name)
		}
		if !page.PageInfo.HasNextPage {
			break
		}
		if page.PageInfo.EndCursor == "" {
			return nil, fmt.Errorf("fetching labels for node %s: hasNextPage=true but endCursor is empty", nodeID)
		}
		cursor = page.PageInfo.EndCursor
	}
	return allLabels, nil
}

// fetchNodeBlockedByQuery is the GraphQL query used by fetchNodeBlockedBy.
const fetchNodeBlockedByQuery = `
query($id: ID!, $cursor: String) {
  node(id: $id) {
    ... on Issue {
      blockedBy(first: 100, after: $cursor) {
        nodes {
          number
          state
          repository { nameWithOwner }
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

// fetchNodeBlockedBy fetches all remaining blockedBy dependencies for an
// issue node, starting from the given cursor. Mirrors fetchNodeLabels.
func (c *Client) fetchNodeBlockedBy(nodeID, startCursor string) ([]blockedByNode, error) {
	query := fetchNodeBlockedByQuery

	var allDeps []blockedByNode
	cursor := startCursor
	for {
		vars := map[string]interface{}{
			"id":     nodeID,
			"cursor": cursor,
		}

		var result struct {
			Data struct {
				Node *struct {
					BlockedBy struct {
						Nodes    []blockedByNode `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"blockedBy"`
				} `json:"node"`
			} `json:"data"`
		}

		if err := c.graphqlRequest("fetchNodeBlockedBy", query, vars, &result); err != nil {
			return nil, fmt.Errorf("fetching blockedBy for node %s: %w", nodeID, err)
		}
		if result.Data.Node == nil {
			return nil, fmt.Errorf("fetching blockedBy for node %s: node not found or unsupported type", nodeID)
		}

		page := result.Data.Node.BlockedBy
		allDeps = append(allDeps, page.Nodes...)
		if !page.PageInfo.HasNextPage {
			break
		}
		if page.PageInfo.EndCursor == "" {
			return nil, fmt.Errorf("fetching blockedBy for node %s: hasNextPage=true but endCursor is empty", nodeID)
		}
		cursor = page.PageInfo.EndCursor
	}
	return allDeps, nil
}

func parseTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339, s)
}

// fetchProjectUpdatedAtQuery is the GraphQL query used by FetchProjectUpdatedAt.
const fetchProjectUpdatedAtQuery = `
query($id: ID!) {
  node(id: $id) {
    ... on ProjectV2 {
      updatedAt
    }
  }
  rateLimit { cost }
}`

// FetchProjectUpdatedAt returns the updatedAt timestamp for the given project node ID.
// Used as a cheap gate in the poll loop to skip the full status batch when the project
// hasn't changed since the last cycle.
func (c *Client) FetchProjectUpdatedAt(projectID string) (time.Time, error) {
	query := fetchProjectUpdatedAtQuery
	vars := map[string]interface{}{"id": projectID}

	var result struct {
		Data struct {
			Node *struct {
				UpdatedAt string `json:"updatedAt"`
			} `json:"node"`
		} `json:"data"`
	}

	if err := c.graphqlRequest("FetchProjectUpdatedAt", query, vars, &result); err != nil {
		return time.Time{}, fmt.Errorf("fetching project updatedAt for %s: %w", projectID, err)
	}
	if result.Data.Node == nil {
		return time.Time{}, fmt.Errorf("fetching project updatedAt for %s: node not found or not a ProjectV2", projectID)
	}
	if result.Data.Node.UpdatedAt == "" {
		return time.Time{}, fmt.Errorf("fetching project updatedAt for %s: node is not a ProjectV2 (updatedAt field absent)", projectID)
	}
	t, err := parseTime(result.Data.Node.UpdatedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing project updatedAt for %s: %w", projectID, err)
	}
	return t, nil
}

// fetchProjectItemStatusQuery is the GraphQL query used by FetchProjectItemStatus.
const fetchProjectItemStatusQuery = `
query($id: ID!) {
  node(id: $id) {
    ... on ProjectV2Item {
      fieldValueByName(name: "Status") {
        ... on ProjectV2ItemFieldSingleSelectValue {
          name
        }
      }
    }
  }
  rateLimit { cost }
}`

// FetchProjectItemStatus fetches only the Status field value for a single project
// item identified by its node ID (PVTI_...). Returns "" when no status is set.
func (c *Client) FetchProjectItemStatus(itemID string) (string, error) {
	query := fetchProjectItemStatusQuery
	vars := map[string]interface{}{"id": itemID}

	var result struct {
		Data struct {
			Node *struct {
				FieldValueByName *struct {
					Name string `json:"name"`
				} `json:"fieldValueByName"`
			} `json:"node"`
		} `json:"data"`
	}

	if err := c.graphqlRequest("FetchProjectItemStatus", query, vars, &result); err != nil {
		return "", fmt.Errorf("fetching status for item %s: %w", itemID, err)
	}
	if result.Data.Node == nil {
		return "", fmt.Errorf("fetching status for item %s: item not found or not a ProjectV2Item", itemID)
	}
	if result.Data.Node.FieldValueByName == nil {
		return "", nil
	}
	return result.Data.Node.FieldValueByName.Name, nil
}

// fetchProjectItemStatusBatchQuery is the GraphQL query used by FetchProjectItemStatusBatch.
const fetchProjectItemStatusBatchQuery = `
query($id: ID!, $cursor: String) {
  node(id: $id) {
    ... on ProjectV2 {
      items(first: 100, after: $cursor) {
        pageInfo {
          hasNextPage
          endCursor
        }
        nodes {
          id
          fieldValueByName(name: "Status") {
            ... on ProjectV2ItemFieldSingleSelectValue {
              name
            }
          }
        }
      }
    }
  }
  rateLimit { cost }
}`

// FetchProjectItemStatusBatch fetches a map of projectItemNodeID → statusName for
// every item in the project. Dramatically cheaper than FetchProjectBoard because it
// fetches no nested fields. Paginates identically to fetchProjectBoardOnce.
func (c *Client) FetchProjectItemStatusBatch(projectID string) (map[string]string, error) {
	query := fetchProjectItemStatusBatchQuery

	type statusNode struct {
		ID               string `json:"id"`
		FieldValueByName *struct {
			Name string `json:"name"`
		} `json:"fieldValueByName"`
	}

	nodes, _, err := paginateGraphQL("fetching project item status batch", func(cursor string) ([]statusNode, bool, string, int, error) {
		vars := map[string]interface{}{"id": projectID}
		if cursor != "" {
			vars["cursor"] = cursor
		}

		var result struct {
			Data struct {
				Node *struct {
					Items struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []statusNode `json:"nodes"`
					} `json:"items"`
				} `json:"node"`
			} `json:"data"`
		}

		if err := c.graphqlRequest("FetchProjectItemStatusBatch", query, vars, &result); err != nil {
			return nil, false, "", 0, fmt.Errorf("fetching project item status batch: %w", err)
		}
		if result.Data.Node == nil {
			return nil, false, "", 0, fmt.Errorf("fetching project item status batch: project not found or not a ProjectV2")
		}

		return result.Data.Node.Items.Nodes, result.Data.Node.Items.PageInfo.HasNextPage, result.Data.Node.Items.PageInfo.EndCursor, 0, nil
	})
	if err != nil {
		return nil, err
	}

	out := make(map[string]string)
	for _, n := range nodes {
		if n.FieldValueByName != nil {
			out[n.ID] = n.FieldValueByName.Name
		} else {
			out[n.ID] = ""
		}
	}

	return out, nil
}

// FetchProjectItem fetches a minimal ProjectItem for an issue via REST GET
// /repos/{owner}/{repo}/issues/{number}. Used by the boardcache fallback path
// when a webhook event arrives for an issue not yet in the cache.
func (c *Client) FetchProjectItem(owner, repo string, issueNumber int) (*ProjectItem, error) {
	url := c.baseURL + "/repos/" + owner + "/" + repo + "/issues/" + strconv.Itoa(issueNumber)

	var raw struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		NodeID  string `json:"node_id"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
		User *struct {
			Login string `json:"login"`
		} `json:"user"`
		// PullRequest is present exactly when the number is a pull request
		// (#2385): the issues endpoint serves both.
		PullRequest json.RawMessage `json:"pull_request"`
	}

	if err := c.restGetJSON(url, &raw); err != nil {
		return nil, fmt.Errorf("fetching project item for %s/%s#%d: %w", owner, repo, issueNumber, err)
	}

	pi := &ProjectItem{
		ID:       raw.NodeID,
		Number:   raw.Number,
		Title:    raw.Title,
		Body:     raw.Body,
		IsClosed: raw.State == "closed",
		IsPR:     len(raw.PullRequest) > 0 && string(raw.PullRequest) != "null",
		URL:      raw.HTMLURL,
		Repo:     owner + "/" + repo,
	}
	for _, l := range raw.Labels {
		pi.Labels = append(pi.Labels, l.Name)
	}
	for _, a := range raw.Assignees {
		pi.Assignees = append(pi.Assignees, a.Login)
	}
	if raw.User != nil {
		// REST logins already carry the "[bot]" suffix (#1893).
		pi.Author = raw.User.Login
	}
	return pi, nil
}

// lookupIssueProjectItemQuery is the GraphQL query used by LookupIssueProjectItem.
const lookupIssueProjectItemQuery = `
query($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) {
    issue(number: $number) {
      projectItems(first: 20) {
        nodes {
          id
          project {
            id
          }
          fieldValueByName(name: "Status") {
            ... on ProjectV2ItemFieldSingleSelectValue {
              name
            }
          }
        }
      }
    }
  }
}`

// LookupIssueProjectItem fetches the project-item node ID and current Status for
// a given issue, filtered to the specified projectID. It queries
// repository.issue.projectItems (first: 20), iterating nodes until one whose
// project.id matches projectID is found. Returns ("", "", nil) when the issue is
// not in the specified project. Returns an error on any GraphQL failure.
//
// Note: first:20 covers issues in up to 20 GitHub Projects. Issues belonging to
// more than 20 projects are not supported (vanishingly rare in practice).
func (c *Client) LookupIssueProjectItem(projectID, repo string, issueNumber int) (itemID string, status string, err error) {
	slash := strings.LastIndex(repo, "/")
	if slash < 0 {
		return "", "", fmt.Errorf("LookupIssueProjectItem: invalid repo %q (expected owner/name)", repo)
	}
	owner := repo[:slash]
	repoName := repo[slash+1:]

	query := lookupIssueProjectItemQuery

	vars := map[string]interface{}{
		"owner":  owner,
		"repo":   repoName,
		"number": issueNumber,
	}

	var result struct {
		Data struct {
			Repository *struct {
				Issue *struct {
					ProjectItems struct {
						Nodes []struct {
							ID      string `json:"id"`
							Project struct {
								ID string `json:"id"`
							} `json:"project"`
							FieldValueByName *struct {
								Name string `json:"name"`
							} `json:"fieldValueByName"`
						} `json:"nodes"`
					} `json:"projectItems"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
	}

	if err := c.graphqlRequest("LookupIssueProjectItem", query, vars, &result); err != nil {
		return "", "", fmt.Errorf("LookupIssueProjectItem for %s#%d: %w", repo, issueNumber, err)
	}
	if result.Data.Repository == nil || result.Data.Repository.Issue == nil {
		return "", "", nil
	}
	for _, node := range result.Data.Repository.Issue.ProjectItems.Nodes {
		if node.Project.ID == projectID {
			st := ""
			if node.FieldValueByName != nil {
				st = node.FieldValueByName.Name
			}
			return node.ID, st, nil
		}
	}
	return "", "", nil
}

// addProjectV2ItemByIdMutation is the GraphQL mutation used by AddProjectV2ItemById.
const addProjectV2ItemByIdMutation = `
mutation($projectId: ID!, $contentId: ID!) {
  addProjectV2ItemById(input: {projectId: $projectId, contentId: $contentId}) {
    item {
      id
    }
  }
}`

// AddProjectV2ItemById adds an issue or PR (identified by its GraphQL node ID)
// to a GitHub Projects v2 board. Returns the new project item's node ID.
func (c *Client) AddProjectV2ItemById(projectID, contentNodeID string) (string, error) {
	query := addProjectV2ItemByIdMutation
	vars := map[string]interface{}{
		"projectId": projectID,
		"contentId": contentNodeID,
	}

	var result struct {
		Data struct {
			AddProjectV2ItemById struct {
				Item struct {
					ID string `json:"id"`
				} `json:"item"`
			} `json:"addProjectV2ItemById"`
		} `json:"data"`
	}
	if err := c.graphqlRequest("AddProjectV2ItemById", query, vars, &result); err != nil {
		return "", fmt.Errorf("adding item to project %s: %w", projectID, err)
	}
	return result.Data.AddProjectV2ItemById.Item.ID, nil
}

// addBlockedByMutation is the GraphQL mutation used by AddBlockedByIssue.
//
// NOTE: GitHub's API is asymmetrically named: the read field is Issue.blockedBy
// but the write mutation is addBlockedBy (not addBlockedByIssue). The input
// field is blockingIssueId (not blockedById). Verified via schema introspection
// against api.github.com/graphql on 2026-05-24, and independently confirmed by
// github/wire_contract_test.go against the vendored schema (see #1453).
const addBlockedByMutation = `
mutation($issueId: ID!, $blockingIssueId: ID!) {
  addBlockedBy(input: {issueId: $issueId, blockingIssueId: $blockingIssueId}) {
    issue { id }
  }
}`

// AddBlockedByIssue creates a "blocked by" dependency edge: issueNodeID is
// blocked by blockerNodeID. After this call, blockerNodeID will appear in
// issueNodeID's blockedBy(first: N) GraphQL field.
func (c *Client) AddBlockedByIssue(issueNodeID, blockerNodeID string) error {
	query := addBlockedByMutation
	vars := map[string]interface{}{
		"issueId":         issueNodeID,
		"blockingIssueId": blockerNodeID,
	}

	var result struct{}
	if err := c.graphqlRequest("AddBlockedByIssue", query, vars, &result); err != nil {
		return fmt.Errorf("adding blocked-by edge %s -> %s: %w", issueNodeID, blockerNodeID, err)
	}
	return nil
}

// removeBlockedByMutation is the GraphQL mutation used by RemoveBlockedByIssue.
// The write name is removeBlockedBy and its input carries the same two fields
// as addBlockedBy (issueId, blockingIssueId); validated against the vendored
// schema by github/wire_contract_test.go (#1453).
const removeBlockedByMutation = `
mutation($issueId: ID!, $blockingIssueId: ID!) {
  removeBlockedBy(input: {issueId: $issueId, blockingIssueId: $blockingIssueId}) {
    issue { id }
  }
}`

// RemoveBlockedByIssue deletes the "blocked by" edge created by
// AddBlockedByIssue: issueNodeID is no longer blocked by blockerNodeID (#2385).
func (c *Client) RemoveBlockedByIssue(issueNodeID, blockerNodeID string) error {
	vars := map[string]interface{}{
		"issueId":         issueNodeID,
		"blockingIssueId": blockerNodeID,
	}

	var result struct{}
	if err := c.graphqlRequest("RemoveBlockedByIssue", removeBlockedByMutation, vars, &result); err != nil {
		return fmt.Errorf("removing blocked-by edge %s -> %s: %w", issueNodeID, blockerNodeID, err)
	}
	return nil
}

// probePRFacts maps the probe's linked-PR scalars onto the REST vocabulary the
// engine uses elsewhere (#2122): state OPEN/CLOSED/MERGED becomes "open"/
// "closed" plus Merged, mergeable MERGEABLE/CONFLICTING becomes true/false
// (UNKNOWN is nil, never "conflicting"), and mergeStateStatus is lower-cased
// (UNKNOWN becomes empty). An empty state means the probe did not carry the
// scalars, which yields Known=false.
func probePRFacts(state string, isDraft, merged bool, mergeable, mergeStateStatus string) ProbePRFacts {
	f := ProbePRFacts{Draft: isDraft}
	switch strings.ToUpper(state) {
	case "OPEN":
		f.State, f.Known = "open", true
	case "CLOSED":
		f.State, f.Known = "closed", true
	case "MERGED":
		f.State, f.Merged, f.Known = "closed", true, true
	default:
		return ProbePRFacts{}
	}
	if merged {
		f.Merged = true
	}
	switch strings.ToUpper(mergeable) {
	case "MERGEABLE":
		t := true
		f.Mergeable = &t
	case "CONFLICTING":
		t := false
		f.Mergeable = &t
	}
	if ms := strings.ToLower(mergeStateStatus); ms != "" && ms != "unknown" {
		f.MergeableState = ms
	}
	return f
}
