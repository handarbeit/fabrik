package boardcache

import (
	gh "github.com/handarbeit/fabrik/github"
)

// scopedCache is a read view of a CacheImpl whose cache-miss traffic goes to a
// caller-supplied fallback instead of the cache's own (#2664). The engine hands
// it a scope-stamped GitHub client so requests a scan causes through the cache
// are attributed to that scan. Hits never reach the fallback, so behaviour is
// identical to the underlying cache.
type scopedCache struct {
	c  *CacheImpl
	fb ReadClient
}

// Scoped returns a ReadClient that reads through c but sends misses to fb.
// A nil fb returns c itself.
func (c *CacheImpl) Scoped(fb ReadClient) ReadClient {
	if fb == nil {
		return c
	}
	return &scopedCache{c: c, fb: fb}
}

func (s *scopedCache) FetchProjectBoard(owner, repo string, projectNum int, ownerType string) (*gh.ProjectBoard, error) {
	return s.c.fetchProjectBoardVia(s.fb, owner, repo, projectNum, ownerType)
}

func (s *scopedCache) FetchItemDetails(item *gh.ProjectItem) error {
	return s.c.fetchItemDetails(s.fb, item, false)
}

func (s *scopedCache) FetchCheckRuns(owner, repo, sha string) ([]gh.CheckRun, error) {
	return s.c.fetchCheckRunsVia(s.fb, owner, repo, sha)
}

func (s *scopedCache) FetchCombinedStatus(owner, repo, ref string) ([]gh.CommitStatus, error) {
	return s.c.fetchCombinedStatusVia(s.fb, owner, repo, ref)
}

func (s *scopedCache) FetchCheckSuites(owner, repo, sha string) ([]gh.CheckSuite, error) {
	return s.c.fetchCheckSuitesVia(s.fb, owner, repo, sha)
}

func (s *scopedCache) FetchLinkedPR(owner, repo string, issueNumber int) (*gh.PRDetails, error) {
	return s.c.fetchLinkedPRVia(s.fb, owner, repo, issueNumber)
}

func (s *scopedCache) FetchPRMergeableFields(owner, repo string, prNumber int) (*bool, string, error) {
	return s.c.fetchPRMergeableFieldsVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchPRMergeable(owner, repo string, prNumber int) (*bool, error) {
	return s.c.fetchPRMergeableVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchPRMerged(owner, repo string, prNumber int) (bool, error) {
	return s.c.fetchPRMergedVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchPRMergeableState(owner, repo string, prNumber int) (string, error) {
	return s.c.fetchPRMergeableStateVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchLabels(owner, repo string, issueNumber int) ([]string, error) {
	return s.c.fetchLabelsVia(s.fb, owner, repo, issueNumber)
}

func (s *scopedCache) FetchStatusField(projectID string) (*gh.StatusField, error) {
	return s.c.fetchStatusFieldVia(s.fb, projectID)
}

func (s *scopedCache) FetchPRClosingIssues(owner, repo string, prNumber int) ([]int, error) {
	return s.c.fetchPRClosingIssuesVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchPRReviews(owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return s.c.fetchPRReviewsVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchPRReviewHistory(owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return s.c.fetchPRReviewHistoryVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchPRReviewRequests(owner, repo string, prNumber int) ([]gh.ReviewRequest, error) {
	return s.c.fetchPRReviewRequestsVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchPRReviewDecision(owner, repo string, prNumber int) (string, error) {
	return s.c.fetchPRReviewDecisionVia(s.fb, owner, repo, prNumber)
}

func (s *scopedCache) FetchPRsForSHA(owner, repo, sha string) ([]int, error) {
	return s.c.fetchPRsForSHAVia(s.fb, owner, repo, sha)
}

func (s *scopedCache) FetchProjectItem(owner, repo string, issueNumber int) (*gh.ProjectItem, error) {
	return s.c.fetchProjectItemVia(s.fb, owner, repo, issueNumber)
}

func (s *scopedCache) RateLimitStats() (rest, graphql gh.RateLimitStats) {
	return s.c.RateLimitStats()
}

// Scoped returns a view of a GitHubAdapter whose pass-through calls go to fb.
func (a *GitHubAdapter) Scoped(fb ReadClient) ReadClient {
	if fb == nil {
		return a
	}
	return fb
}

var (
	_ ReadClient = (*scopedCache)(nil)
)
