package boardcache

import (
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

// ReadClient is the subset of engine.GitHubClient covering read-only board/item/PR/check-run state.
// engine.GitHubClient is a strict superset; the concrete gh.Client satisfies this interface.
type ReadClient interface {
	FetchProjectBoard(owner, repo string, projectNum int, ownerType string) (*gh.ProjectBoard, error)
	FetchItemDetails(item *gh.ProjectItem) error
	FetchCheckRuns(owner, repo, sha string) ([]gh.CheckRun, error)
	FetchCombinedStatus(owner, repo, ref string) ([]gh.CommitStatus, error)
	FetchCheckSuites(owner, repo, sha string) ([]gh.CheckSuite, error)
	FetchLinkedPR(owner, repo string, issueNumber int) (*gh.PRDetails, error)
	FetchPRMergeableFields(owner, repo string, prNumber int) (mergeable *bool, mergeableState string, err error)
	FetchPRMergeable(owner, repo string, prNumber int) (*bool, error)
	FetchPRMerged(owner, repo string, prNumber int) (bool, error)
	FetchPRMergeableState(owner, repo string, prNumber int) (string, error)
	FetchLabels(owner, repo string, issueNumber int) ([]string, error)
	FetchStatusField(projectID string) (*gh.StatusField, error)
	FetchPRClosingIssues(owner, repo string, prNumber int) ([]int, error)
	FetchPRReviews(owner, repo string, prNumber int) ([]gh.PRReview, error)
	FetchPRReviewHistory(owner, repo string, prNumber int) ([]gh.PRReview, error)
	FetchPRReviewRequests(owner, repo string, prNumber int) ([]gh.ReviewRequest, error)
	FetchPRReviewDecision(owner, repo string, prNumber int) (string, error)
	FetchPRsForSHA(owner, repo, sha string) ([]int, error)
	FetchProjectItem(owner, repo string, issueNumber int) (*gh.ProjectItem, error)
	RateLimitStats() (rest, graphql gh.RateLimitStats)
}

// GitHubAdapter wraps a ReadClient with pass-through implementations.
// Used as the fallback inside CacheImpl (cache miss → forward to GitHub) and
// directly in NewWithDeps test wiring (engine tests bypass CacheImpl).
type GitHubAdapter struct {
	client ReadClient
}

// NewGitHubAdapter wraps any ReadClient as a pass-through GitHubAdapter.
func NewGitHubAdapter(client ReadClient) *GitHubAdapter {
	return &GitHubAdapter{client: client}
}

func (a *GitHubAdapter) FetchProjectBoard(owner, repo string, projectNum int, ownerType string) (*gh.ProjectBoard, error) {
	return a.client.FetchProjectBoard(owner, repo, projectNum, ownerType)
}

func (a *GitHubAdapter) FetchItemDetails(item *gh.ProjectItem) error {
	return a.client.FetchItemDetails(item)
}

func (a *GitHubAdapter) FetchCheckRuns(owner, repo, sha string) ([]gh.CheckRun, error) {
	return a.client.FetchCheckRuns(owner, repo, sha)
}

func (a *GitHubAdapter) FetchCombinedStatus(owner, repo, ref string) ([]gh.CommitStatus, error) {
	return a.client.FetchCombinedStatus(owner, repo, ref)
}

func (a *GitHubAdapter) FetchCheckSuites(owner, repo, sha string) ([]gh.CheckSuite, error) {
	return a.client.FetchCheckSuites(owner, repo, sha)
}

func (a *GitHubAdapter) FetchLinkedPR(owner, repo string, issueNumber int) (*gh.PRDetails, error) {
	return a.client.FetchLinkedPR(owner, repo, issueNumber)
}

func (a *GitHubAdapter) FetchPRMergeableFields(owner, repo string, prNumber int) (*bool, string, error) {
	return a.client.FetchPRMergeableFields(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchPRMergeable(owner, repo string, prNumber int) (*bool, error) {
	return a.client.FetchPRMergeable(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchPRMerged(owner, repo string, prNumber int) (bool, error) {
	return a.client.FetchPRMerged(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchPRMergeableState(owner, repo string, prNumber int) (string, error) {
	return a.client.FetchPRMergeableState(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchLabels(owner, repo string, issueNumber int) ([]string, error) {
	return a.client.FetchLabels(owner, repo, issueNumber)
}

func (a *GitHubAdapter) FetchStatusField(projectID string) (*gh.StatusField, error) {
	return a.client.FetchStatusField(projectID)
}

func (a *GitHubAdapter) FetchPRClosingIssues(owner, repo string, prNumber int) ([]int, error) {
	return a.client.FetchPRClosingIssues(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchPRReviews(owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return a.client.FetchPRReviews(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchPRReviewHistory(owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return a.client.FetchPRReviewHistory(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchPRReviewRequests(owner, repo string, prNumber int) ([]gh.ReviewRequest, error) {
	return a.client.FetchPRReviewRequests(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchPRReviewDecision(owner, repo string, prNumber int) (string, error) {
	return a.client.FetchPRReviewDecision(owner, repo, prNumber)
}

func (a *GitHubAdapter) FetchPRsForSHA(owner, repo, sha string) ([]int, error) {
	return a.client.FetchPRsForSHA(owner, repo, sha)
}

func (a *GitHubAdapter) FetchProjectItem(owner, repo string, issueNumber int) (*gh.ProjectItem, error) {
	return a.client.FetchProjectItem(owner, repo, issueNumber)
}

func (a *GitHubAdapter) RateLimitStats() (rest, graphql gh.RateLimitStats) {
	return a.client.RateLimitStats()
}

// ItemKey returns the cache key for an issue item: "owner/repo#number".
// Exported so callers in other packages (e.g. engine) can construct keys
// without duplicating the format string.
func ItemKey(repo string, number int) string {
	return repo + "#" + strconv.Itoa(number)
}

// itemKey is the package-internal alias for ItemKey.
func itemKey(repo string, number int) string {
	return ItemKey(repo, number)
}

// prKey returns the cache key for a PR: "owner/repo#pr<prNumber>".
func prKey(repo string, prNumber int) string {
	return repo + "#pr" + strconv.Itoa(prNumber)
}

// missKey returns the negative-cache key for a PR number: "miss:owner/repo#prN".
func missKey(repo string, prNumber int) string {
	return "miss:" + repo + "#" + strconv.Itoa(prNumber)
}

// missKeyForSHA returns the negative-cache key for a commit SHA: "miss:sha:SHA".
func missKeyForSHA(sha string) string {
	return "miss:sha:" + sha
}

const recentMissTTL = 10 * time.Minute

// linkedPRCacheTTL bounds how long CacheImpl.FetchLinkedPR trusts a
// Store-served LinkedPR record without confirming it live via GitHub.
//
// #1303: FetchLinkedPR previously served a fully-populated Store record
// (Title != "" && HeadSHA != "") forever, with no expiry — unlike its sibling
// mergeability calls (FetchPRMergeableFields, FetchPRMergeable,
// FetchPRMergeableState, FetchCombinedStatus), which always delegate to
// GitHub. HeadSHA changes on every force-push/rebase, but nothing in this
// cache's invalidation surface reliably observes that: check-run completion
// lives on the commit, not the PR, so it never bumps the PR's updatedAt; and
// a force-push's own pull_request webhook can be missed on a webhook-less or
// webhook-degraded deployment (no periodic reconciliation covers this SHA
// specifically — the board Reconcile pass only runs hourly). A stale HeadSHA
// silently redirects every downstream check-run query at an abandoned
// pre-rebase commit indefinitely, which can source a completely silent
// stall (see settlePRMergeState's unlogged CheckRunsPending branch).
//
// A short TTL, not full cache removal, is used because FetchLinkedPR is
// called from many hot paths across the engine (reviews, PR creation, merge
// gates, stage dispatch) every poll; bounding trust to roughly one poll cycle
// preserves the within-poll caching benefit (multiple callers for the same
// item in one pass still share a single fetch) while ensuring staleness
// cannot compound across polls the way it did in the incident.
//
// This TTL's meaning depends on linkedPRFetchedAt recording LIVE CONFIRMATION
// ONLY (see that field's doc comment): "within linkedPRCacheTTL" means "within
// linkedPRCacheTTL of the last live GitHub fetch," not "within linkedPRCacheTTL
// of the record's last mutation of any kind." Webhook deltas (opened, closed,
// synchronize, reopened, and the review/review-comment/check-run auto-heal
// paths in delta.go) update the Store's HeadSHA correctly and immediately, but
// deliberately do not stamp linkedPRFetchedAt — so a webhook-refreshed record
// is still judged stale by this TTL and gets refetched. That is the intended
// behavior, not a bug: if a delta stamp were added instead, this TTL would
// bound time since last refresh-by-any-means, including a webhook delivery
// that may silently have been dropped. The failure mode that reintroduces is
// exactly what motivated this TTL in the first place: a stale HeadSHA
// redirects every downstream check-run query at an abandoned pre-rebase
// commit indefinitely, with the resulting stall producing no log output (see
// settlePRMergeState's unlogged CheckRunsPending branch above). See ADR-1551
// for the full rationale and the rejected alternative of stamping this field
// from a delta path.
const linkedPRCacheTTL = 45 * time.Second

// parseItemKey parses "owner/repo#N" into (repo, number, true).
// Returns ("", 0, false) on invalid input.
func parseItemKey(key string) (repo string, number int, ok bool) {
	idx := strings.LastIndex(key, "#")
	if idx < 0 {
		return "", 0, false
	}
	repo = key[:idx]
	numStr := key[idx+1:]
	n, err := strconv.Atoi(numStr)
	if err != nil {
		return "", 0, false
	}
	return repo, n, true
}

// snapshotToProjectItem converts a Store Snapshot to a gh.ProjectItem.
func snapshotToProjectItem(snap itemstate.Snapshot) gh.ProjectItem {
	s := snap.State()
	pi := gh.ProjectItem{
		ID:              s.ID,
		ItemID:          s.ItemID,
		Number:          s.Number,
		Title:           s.Title,
		Body:            s.Body,
		Status:          s.Status,
		StatusEnteredAt: s.StatusEnteredAt,
		StatusAtGitHub:  s.StatusAtGitHub,
		URL:             s.URL,
		Repo:            s.Repo,
		IsPR:            s.IsPR,
		IsClosed:        s.IsClosed,
		UpdatedAt:       s.UpdatedAt,

		IssueLayerUpdatedAt:    s.IssueLayerUpdatedAt,
		LinkedPRUpdatedAt:      s.LinkedPRUpdatedAt,
		IssueCommentTotal:      s.IssueCommentTotal,
		IssueCommentTotalKnown: s.IssueCommentTotalKnown,

		Labels:         s.Labels,
		Assignees:      s.Assignees,
		Comments:       s.Comments,
		Author:         s.Author,
		BlockedBy:      s.BlockedBy,
		Milestone:      s.Milestone,
		MilestoneKnown: s.MilestoneKnown,
	}
	if s.LinkedPR != nil {
		pi.LinkedPRNumber = s.LinkedPR.Number
		pi.LinkedPRReviews = s.LinkedPR.Reviews
		pi.LinkedPRReviewRequests = s.LinkedPR.ReviewRequests
		pi.LinkedPRReviewThreadComments = s.LinkedPR.ThreadComments
		pi.LinkedPRResolvedThreadCount = s.LinkedPR.ResolvedThreadCount
		pi.LinkedPRThreadsOmitted = s.LinkedPR.ThreadsOmitted
		pi.LinkedPRIsMergeQueueEnabled = s.LinkedPR.IsMergeQueueEnabled
		pi.LinkedPRIsInMergeQueue = s.LinkedPR.IsInMergeQueue
		pi.LinkedPRMergeQueueEntry = cloneMergeQueueEntry(s.LinkedPR.MergeQueueEntry)
	}
	return pi
}

// noteProjectID records the board's project ID. An empty ID is ignored, so a
// known ID is never blanked (#2396). Never call it with c.mu held.
func (c *CacheImpl) noteProjectID(id string) {
	if id == "" || c.projectIDRecordingDisabledForTest.Load() {
		return
	}
	c.mu.Lock()
	c.projectID = id
	c.mu.Unlock()
}

// NoteProjectID records the project ID a probe or board returned. Empty is a no-op.
func (c *CacheImpl) NoteProjectID(id string) { c.noteProjectID(id) }

// SetProjectIDRecordingDisabledForTest neutralises project-ID recording (#2396).
func (c *CacheImpl) SetProjectIDRecordingDisabledForTest(v bool) {
	c.projectIDRecordingDisabledForTest.Store(v)
}

// SetEmptyIDBoardGuardDisabledForTest neutralises the empty-ID board guard (#2396).
func (c *CacheImpl) SetEmptyIDBoardGuardDisabledForTest(v bool) {
	c.emptyIDBoardGuardDisabledForTest.Store(v)
}

// CacheImpl is a goroutine-safe in-memory board cache. Webhook delta functions write
// to it; the poll loop reads from it via the ReadClient interface. Falls back to a
// fallback ReadClient on cache miss.
//
// Internal ownership split:
//   - store owns: items, shaToKey, itemIDToKey, prToKey, pendingCheckRuns
//   - CacheImpl owns: paused, recentMissCache, projectID/Title/OwnerType, localDeltaAt
//
// Locking invariant: mu guards CacheImpl-local fields only. Store has its own
// internal mutex. NEVER hold mu while calling any Store method — this prevents
// deadlock if Store observers call back into CacheImpl.
type CacheImpl struct {
	// mu guards CacheImpl-local fields only. Never held during Store calls.
	mu sync.RWMutex

	// Board metadata (from last Bootstrap/Reconcile).
	projectID        string
	projectTitle     string
	projectOwnerType string

	// paused is a stream-health control flag. When true, ApplyDelta is a no-op.
	paused bool

	// statusFieldID is this board's Status field node ID, used to tell a Status
	// edit from an edit to any other single-select field (#2345). Guarded by mu.
	// Set by the engine once resolved; resolved lazily from the fallback client
	// by the first Status edit that finds it unknown.
	statusFieldID string

	// projectIDRecordingDisabledForTest is the neutralisation seam for project-ID
	// recording (#2396): when set, noteProjectID records nothing.
	projectIDRecordingDisabledForTest atomic.Bool

	// emptyIDBoardGuardDisabledForTest is the neutralisation seam for the
	// FetchProjectBoard guard against serving a cached board with an empty
	// ProjectID (#2396).
	emptyIDBoardGuardDisabledForTest atomic.Bool

	// projectFieldFilterDisabledForTest is the neutralisation seam for the
	// projects_v2_item project and field filters (#2345): when set,
	// applyProjectsV2ItemDelta applies every event as it did before the filters.
	projectFieldFilterDisabledForTest atomic.Bool

	// prHealGuardDisabledForTest is the neutralisation seam for the webhook PR
	// auto-heal guards (#2483): the merge-train head-branch skip and the
	// multi-closing-issue refusal. When set, the heal behaves as it did before.
	prHealGuardDisabledForTest atomic.Bool

	// textEditSuppressionDisabledForTest is the neutralisation seam for the
	// display-field echo suppression (#2048): when set, applyProjectsV2ItemDelta
	// stops ignoring non-single-select edits, so the test that pins the
	// suppression can be shown to fail without it.
	textEditSuppressionDisabledForTest atomic.Bool

	// pauseObsMu guards pauseObservers. Separate from mu to avoid deadlock
	// when observers call back into CacheImpl (which acquires mu).
	pauseObsMu sync.Mutex
	// pauseObservers are called outside mu after every Pause/Resume transition.
	// Each func receives true on Pause and false on Resume.
	pauseObservers []func(bool)

	// recentMissCache is a negative cache preventing repeated REST lookups.
	// Keys are "miss:owner/repo#prN" or "miss:sha:SHA".
	recentMissCache map[string]time.Time

	// linkedPRFetchedAt records, per item key ("owner/repo#N"), the wall-clock
	// time of the last successful live FetchLinkedPR fallback fetch. FetchLinkedPR
	// consults this to bound how long a fully-populated Store record is trusted
	// before being treated as a miss (see linkedPRCacheTTL for the failure mode
	// this guards against).
	//
	// This field records LIVE CONFIRMATION ONLY, by design. It has exactly one
	// writer in this file (the assignment immediately below the fallback fetch
	// in FetchLinkedPR) and must never gain a second one. In particular, no
	// webhook/delta handler in delta.go may stamp it — not even the ones that
	// mutate the very PR head state (HeadSHA) this field's TTL exists to bound.
	// A delta-path stamp would make freshness a function of webhook delivery,
	// which this cache's own event-sourced design (ADR-034) admits is
	// unconfirmed until the next reconciliation (up to 60 min). That is
	// precisely the channel this field exists not to trust. See ADR-1551 for
	// the full rationale, the rejected alternative (stamping on delta), and why
	// this field is deliberately not a Store-migration candidate of the kind
	// ADR-036's Phase 5 F2/F4 addenda record for its siblings.
	linkedPRFetchedAt map[string]time.Time

	// localDeltaAt records the last time a webhook bumped an item.
	// FetchProjectBoard uses max(ItemState.UpdatedAt, localDeltaAt[key]) so that
	// webhook-driven changes are visible to itemMayNeedWork before the next Reconcile.
	localDeltaAt map[string]time.Time

	// checkRunsConfirmedAt records when FetchCheckRuns last confirmed a head's
	// check runs live (#2180); guarded by mu.
	checkRunsConfirmedAt map[string]time.Time

	// store owns per-item state (items, shaToKey, itemIDToKey, prToKey, pendingCheckRuns).
	store *itemstate.Store

	fallback    ReadClient
	logFn       func(format string, args ...any)
	matchEchoFn func(eventType, action, key string) // injected by engine; nil when cache disabled
	// matchEchoReportedFn is matchEchoFn that reports whether an echo entry
	// matched. Optional; used only to attribute label webhooks to Fabrik (#1968).
	matchEchoReportedFn func(eventType, action, key string) bool
	// matchEchoViaFn is matchEchoReportedFn that also returns the overseer
	// requester recorded with the echo ("" when none). Preferred over
	// matchEchoReportedFn for label deltas when set (#2125).
	matchEchoViaFn func(eventType, action, key string) (bool, string)
}

// SetMatchEchoViaFn injects the echo matcher that reports whether the inbound
// webhook matched a pending echo entry and which overseer requester (if any)
// registered it (#2125). Preferred over SetMatchEchoReportedFn for label deltas.
func (c *CacheImpl) SetMatchEchoViaFn(fn func(eventType, action, key string) (bool, string)) {
	c.matchEchoViaFn = fn
}

// SetMatchEchoReportedFn injects the echo matcher that reports whether the
// inbound webhook matched one of the engine's own writes. When set it replaces
// matchEchoFn for label deltas.
func (c *CacheImpl) SetMatchEchoReportedFn(fn func(eventType, action, key string) bool) {
	c.matchEchoReportedFn = fn
}

// SetMatchEchoFn injects the MatchEcho function from the webhook manager.
func (c *CacheImpl) SetMatchEchoFn(fn func(eventType, action, key string)) {
	c.matchEchoFn = fn
}

// NewCacheImpl creates an empty cache backed by fallback for misses.
// store must be the shared *itemstate.Store owned by the engine — passing nil panics.
func NewCacheImpl(fallback ReadClient, store *itemstate.Store, logFn func(format string, args ...any)) *CacheImpl {
	if store == nil {
		panic("boardcache.NewCacheImpl: store must not be nil")
	}
	return &CacheImpl{
		localDeltaAt:      make(map[string]time.Time),
		recentMissCache:   make(map[string]time.Time),
		linkedPRFetchedAt: make(map[string]time.Time),
		store:             store,
		fallback:          fallback,
		logFn:             logFn,
	}
}

// BootstrapFromProbe populates the cache from a ProbeProjectBoard result instead
// of a full FetchProjectBoard. This is the preferred cold-start path: probe costs
// ~250 nodes vs ~2350 for a full shallow fetch on a 47-item board.
//
// Labels are absent from probe results; startup scans that rely on label data
// (runStartupTransientLabelScan, runStartupTerminalScan) will see empty label sets
// and silently become no-ops after this bootstrap path. This is an accepted
// trade-off: stale transient labels on closed terminal items will not be detected
// at startup (very low probability; requires a crash mid-Done-stage). Active items
// are deep-fetched on the first probe cycle, populating their labels normally.
//
// Sets LinkedPR.Number from each probe item's LinkedPRNumber so the subsequent
// probe cycle does not see spurious linkage-drift on items that already have a PR.
//
// Must be called before any engine mutations flow through the shared store.
func (c *CacheImpl) BootstrapFromProbe(items []gh.BoardProbeItem, projectID string) {
	// Construct synthetic ProjectItems from probe data.
	// applyProjectItem (called by Reset) populates LinkedPR.Number from LinkedPRNumber,
	// which prevents the subsequent probe from seeing spurious "linkage drift".
	syntheticItems := make([]gh.ProjectItem, 0, len(items))
	for _, pi := range items {
		syntheticItems = append(syntheticItems, gh.ProjectItem{
			ID:             pi.ContentID,
			ItemID:         pi.ItemID,
			Number:         pi.Number,
			IsPR:           pi.IsPR,
			IsClosed:       pi.IsClosed,
			Status:         pi.Status,
			StatusAtGitHub: pi.StatusAtGitHub,
			Repo:           pi.Repo,
			UpdatedAt:      pi.EffectiveUpdatedAt,
			LinkedPRNumber: pi.LinkedPRNumber,
			// The probe carries no labels: the first label-bearing population
			// (deep fetch or reconcile) is then a silent baseline (#2123).
			LabelsAbsent: true,

			IssueLayerUpdatedAt:    pi.IssueLayerUpdatedAt,
			LinkedPRUpdatedAt:      pi.LinkedPRUpdatedAt,
			IssueCommentTotal:      pi.IssueCommentTotal,
			IssueCommentTotalKnown: pi.IssueCommentTotalKnown,
		})
	}

	// Reset Store atomically — clears all prior item state and indexes.
	c.store.Reset(syntheticItems)

	c.noteProjectID(projectID)
	c.mu.Lock()
	// projectTitle and projectOwnerType are not available from probe results;
	// they remain empty until the next Reconcile. The engine reads OwnerType
	// from e.cfg.OwnerType directly, not from cache, so this is safe.
	c.localDeltaAt = make(map[string]time.Time)
	c.mu.Unlock()

	c.logFn("[cache] probe bootstrap complete: %d items\n", len(items))
}

// Reconcile replaces shallow board state from a fresh board fetch.
// Preserves deep fields (Comments, LinkedPRReviews, etc.) for items that have
// already been deep-fetched. Logs the drift count when items differ.
// Shallow drift in linkage (LinkedPRNumber) invalidates deep cache for the
// affected key, forcing a fresh FetchItemDetails on next access.
func (c *CacheImpl) Reconcile(board *gh.ProjectBoard) {
	newKeys := make(map[string]bool, len(board.Items))
	drifted := 0

	for i := range board.Items {
		pi := &board.Items[i]
		key := itemKey(pi.Repo, pi.Number)
		newKeys[key] = true

		snap, err := c.store.Get(pi.Repo, pi.Number)
		if err != nil {
			// New item not in Store — add it fully.
			drifted++
			c.store.Apply(itemstate.IssueOpened{Item: *pi})
			// Record the listing's observation of the new item's facts (#2348).
			c.store.Apply(itemstate.ShallowBoardItemUpdated{Repo: pi.Repo, Number: pi.Number, Item: *pi, FetchedAt: board.FetchedAt})
			continue
		}

		s := snap.State()

		// Detect shallow drift to count items that differ, discounting engine
		// writes the listing cannot have seen (#2159).
		eff, active, _ := c.store.EffectiveShallow(*pi, board.FetchedAt)
		if s.Status != eff.Status ||
			len(s.Labels) != len(eff.Labels) ||
			(!active && !s.UpdatedAt.Equal(pi.UpdatedAt)) {
			drifted++
		}

		// Apply shallow update to Store (preserves deep fields).
		c.store.Apply(itemstate.ShallowBoardItemUpdated{
			Repo:      pi.Repo,
			Number:    pi.Number,
			Item:      *pi,
			FetchedAt: board.FetchedAt,
		})

		// Propagate HeadSHA from the shallow board query when present. The reconcile
		// path runs every 60 min and acts as a backstop repair path for stale-SHA state.
		if pi.LinkedPRHeadSHA != "" && pi.LinkedPRNumberShallow != 0 {
			c.store.Apply(itemstate.PRHeadSHAUpdated{
				Repo:        pi.Repo,
				Number:      pi.Number,
				LinkedPRNum: pi.LinkedPRNumberShallow,
				SHA:         pi.LinkedPRHeadSHA,
				// The listing's fetch start orders the head against newer observations
				// (a webhook push, a live read), #2348.
				At:             board.FetchedAt,
				AtIsFetchStart: true,
			})
		}

		// Note: linkage drift detection (LinkedPRNumber changes) was previously
		// performed here using LinkedPRNumberShallow. It has moved to the probe
		// loop in engine/poll.go (runProbeAndDeepFetch), which compares the probe's
		// closedByPullRequestsReferences[0].number against the cache's LinkedPR.Number.
	}

	// Remove items no longer on the board.
	// Store.Remove handles cleanup of the prToKey index automatically.
	for _, snap := range c.store.All() {
		key := itemKey(snap.Repo(), snap.Number())
		if !newKeys[key] {
			// An item added after this listing's fetch started (a webhook, a spawn)
			// cannot be in it: its absence says nothing, so it stays (#2348, R4).
			if c.store.RemoveIfNotAddedAfter(snap.Repo(), snap.Number(), board.FetchedAt) {
				continue
			}
			drifted++
		}
	}

	c.noteProjectID(board.ProjectID)
	c.mu.Lock()
	c.projectTitle = board.Title
	c.projectOwnerType = board.OwnerType
	c.mu.Unlock()

	if drifted > 0 {
		c.logFn("[reconciliation] %d items differed\n", drifted)
	}
}

// ApplyBoardMilestones copies each item's milestone from a freshly fetched
// board into the Store, for items already cached and whose milestone the board
// query captured (#1967 R10). It touches nothing else, so it is safe on a
// zero-drift reconcile tick where the full Reconcile is deliberately skipped:
// without it a quiet board would never learn any milestone after startup. The
// board is already in hand, so this makes no GitHub call.
func (c *CacheImpl) ApplyBoardMilestones(board *gh.ProjectBoard) {
	if board == nil {
		return
	}
	for i := range board.Items {
		pi := &board.Items[i]
		if !pi.MilestoneKnown {
			continue
		}
		if _, ok := c.store.Peek(pi.Repo, pi.Number); !ok {
			continue
		}
		c.store.Apply(itemstate.IssueMilestoneUpdated{Repo: pi.Repo, Number: pi.Number, Milestone: pi.Milestone})
	}
}

// RecordPRLinkage records an authoritative PR→issue mapping in the Store index.
// fullRepo must be in "owner/repo" format. Called by the engine immediately after
// CreateDraftPR succeeds, so all subsequent webhooks for this PR resolve to the
// correct issue without consulting the regex.
// No-op when the mapping is already present (avoids clobbering real webhook data)
// or when the issue is not yet in the Store (cold-cache bootstrap not yet complete).
func (c *CacheImpl) RecordPRLinkage(fullRepo string, prNumber, issueNumber int) {
	// Skip if already indexed — avoids clobbering a real PRDetailsUpdated from a webhook.
	if _, found := c.store.GetByPRKey(fullRepo, prNumber); found {
		return
	}
	// Guard: do not create a phantom Store entry for an issue that was never bootstrapped.
	if _, err := c.store.Get(fullRepo, issueNumber); err != nil {
		return
	}
	c.store.Apply(itemstate.PRDetailsUpdated{
		Repo:     fullRepo,
		Number:   issueNumber,
		PRNumber: prNumber,
	})
}

// resolvePRLinkage looks up which cached issue is closed by the given PR.
// It first checks the authoritative Store index (prToKey), which is populated by
// RecordPRLinkage at CreateDraftPR time. Only falls back to REST + regex when no
// authoritative mapping is present. Must be called without c.mu held (the REST call
// is a network operation). Returns the cache key and issue number of the first
// closing issue found in the Store. On a transient REST error the error is returned
// and callers should NOT record a negative-miss entry (a retry on the next webhook
// may succeed). Returns ("", 0, false, false, nil) when the PR body has no recognized
// closing reference or none of the referenced issues are in this cache.
//
// healed is true only when the REST+regex fallback path was taken (a real auto-heal
// occurred). It is false on an authoritative index hit; callers must NOT apply
// DeepFetchInvalidated or log "auto-heal" when healed is false.
func (c *CacheImpl) resolvePRLinkage(owner, repo string, prNumber int) (key string, issueNumber int, found bool, healed bool, err error) {
	fullRepo := owner + "/" + repo

	// Authoritative path: engine pre-recorded the mapping at CreateDraftPR time.
	// No heal occurred — the index already had the correct answer.
	if k, ok := c.store.GetByPRKey(fullRepo, prNumber); ok {
		_, issNum, parseOk := parseItemKey(k)
		if parseOk {
			return k, issNum, true, false, nil
		}
	}

	// Fallback: fetch PR body via REST and scan for closing keywords.
	issues, err := c.fallback.FetchPRClosingIssues(owner, repo, prNumber)
	if err != nil {
		c.logFn("[cache] resolvePRLinkage: fetch closing issues for PR #%d: %v\n", prNumber, err)
		return "", 0, false, false, err
	}
	if len(issues) == 0 {
		return "", 0, false, false, nil
	}

	// Store has nil fallback — Get returns ErrNotFound on miss without calling GitHub.
	var cached []int
	for _, issNum := range issues {
		if _, storeErr := c.store.Get(fullRepo, issNum); storeErr == nil {
			cached = append(cached, issNum)
		}
	}
	if len(cached) == 0 {
		return "", 0, false, false, nil
	}
	// A PR that closes several cached issues belongs to none of them in
	// particular (a merge-train integration PR names every member): attaching it
	// to the first-named one is arbitrary and rewrites that item's linked PR
	// (#2483, ADR 2483). Refuse; the PR stays unlinked.
	if len(cached) > 1 && !c.prHealGuardDisabledForTest.Load() {
		c.logFn("[cache] auto-heal: PR #%d closes %d cached issues %v — not attaching it to any one of them\n", prNumber, len(cached), cached)
		return "", 0, false, false, nil
	}
	return itemKey(fullRepo, cached[0]), cached[0], true, true, nil
}

// TrainBranchPrefix is the head-branch prefix of every merge-train trial,
// integration and singleton landing PR. It mirrors engine.trainBranchPrefix
// (boardcache cannot import engine; a pin test in engine keeps them equal).
const TrainBranchPrefix = "fabrik/merge-train/"

// isTrainBranch reports whether a PR head branch belongs to a merge-train PR.
func isTrainBranch(ref string) bool {
	return strings.HasPrefix(ref, TrainBranchPrefix)
}

// skipTrainPR reports whether a delivery for a PR on headRef must be dropped
// because it is a merge-train PR, which belongs to no single member (#2483, ADR
// 2483). Nothing reads the train PR's facts from the Store: the train works from
// live reads and its own persisted run record.
func (c *CacheImpl) skipTrainPR(event string, prNumber int, headRef string) bool {
	if c.prHealGuardDisabledForTest.Load() || !isTrainBranch(headRef) {
		return false
	}
	c.logFn("[cache] %s: PR #%d is a merge-train PR (%s) — ignoring\n", event, prNumber, headRef)
	return true
}

// Pause stops delta application (called on WebhookStreamUnhealthy transition).
// Observers are called after the lock is released, and only on an actual
// false→true transition to avoid spamming observers on repeated Pause calls.
func (c *CacheImpl) Pause() {
	c.mu.Lock()
	prior := c.paused
	c.paused = true
	c.mu.Unlock()
	if !prior {
		c.callPauseObservers(true)
	}
}

// Resume re-enables delta application (called after reconciliation on stream recovery).
// Observers are called after the lock is released, and only on an actual
// true→false transition to avoid spamming observers on repeated Resume calls.
func (c *CacheImpl) Resume() {
	c.mu.Lock()
	prior := c.paused
	c.paused = false
	c.mu.Unlock()
	if prior {
		c.callPauseObservers(false)
	}
}

// callPauseObservers snapshots and calls all registered pause observers.
// Must be called outside c.mu to avoid deadlock.
func (c *CacheImpl) callPauseObservers(paused bool) {
	c.pauseObsMu.Lock()
	obs := make([]func(bool), len(c.pauseObservers))
	copy(obs, c.pauseObservers)
	c.pauseObsMu.Unlock()
	for _, fn := range obs {
		if fn != nil {
			fn(paused)
		}
	}
}

// SubscribePause registers a function that is called after every Pause/Resume
// transition. The function receives true when the cache is paused and false when
// resumed. Observers run outside c.mu, so calling other CacheImpl methods from an
// observer is safe. Calling Pause or Resume re-entrantly from within an observer
// is semantically wrong (double-fire, inconsistent state) and must be avoided.
// The returned func unsubscribes the observer.
func (c *CacheImpl) SubscribePause(fn func(bool)) func() {
	c.pauseObsMu.Lock()
	c.pauseObservers = append(c.pauseObservers, fn)
	idx := len(c.pauseObservers) - 1
	c.pauseObsMu.Unlock()
	return func() {
		c.pauseObsMu.Lock()
		// Nil the slot; callPauseObservers skips nils on next call.
		if idx < len(c.pauseObservers) {
			c.pauseObservers[idx] = nil
		}
		c.pauseObsMu.Unlock()
	}
}

// IsPaused returns true when delta application is paused.
func (c *CacheImpl) IsPaused() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.paused
}

// IsBootstrapped returns true when the Store contains at least one cached item.
// Uses HasItems (O(1), non-allocating) rather than All to avoid a full snapshot
// allocation that would otherwise duplicate the one inside FetchProjectBoard.
// Called outside c.mu per the "NEVER hold mu while calling Store" invariant.
func (c *CacheImpl) IsBootstrapped() bool {
	return c.store.HasItems()
}

// IsItemDeepFetched returns true when the cache holds deep-fetched details for
// the given item (LastDeepFetchAt is non-zero). Called outside c.mu.
//
// Note: this only reports whether a deep fetch ever happened; it does not check
// freshness. Callers that need to know whether the cache is currently
// authoritative should use IsItemCacheFresh.
func (c *CacheImpl) IsItemDeepFetched(repo string, number int) bool {
	snap, err := c.store.Get(repo, number)
	if err != nil {
		return false
	}
	return !snap.State().LastDeepFetchAt.IsZero()
}

// Evidence is what a board read says about one item's current state, in the
// layers the cache judges separately (#2180). The zero value of a field means
// "this producer did not capture it"; cacheIsStale then falls back to the
// coarser signals it does have.
type Evidence struct {
	// Overall is the item's single updatedAt: the later of the issue, the
	// project item and the linked PR. Zero means the board read carried no
	// signal at all, which reads as fresh (no hot-loop refetch).
	Overall time.Time
	// IssueLayer is Overall without the linked PR: the issue and project item.
	IssueLayer time.Time
	// PRLayer is the first linked PR's own updatedAt.
	PRLayer time.Time
	// CommentTotal is GitHub's comment count for the issue (not the PR);
	// meaningful only when CommentTotalKnown.
	CommentTotal      int
	CommentTotalKnown bool
}

// EvidenceFromItem reads the evidence off a board-listing ProjectItem.
func EvidenceFromItem(item *gh.ProjectItem) Evidence {
	return Evidence{
		Overall:           item.UpdatedAt,
		IssueLayer:        item.IssueLayerUpdatedAt,
		PRLayer:           item.LinkedPRUpdatedAt,
		CommentTotal:      item.IssueCommentTotal,
		CommentTotalKnown: item.IssueCommentTotalKnown,
	}
}

// EvidenceFromProbe reads the evidence off a probe-loop item.
func EvidenceFromProbe(pi gh.BoardProbeItem) Evidence {
	return Evidence{
		Overall:           pi.EffectiveUpdatedAt,
		IssueLayer:        pi.IssueLayerUpdatedAt,
		PRLayer:           pi.LinkedPRUpdatedAt,
		CommentTotal:      pi.IssueCommentTotal,
		CommentTotalKnown: pi.IssueCommentTotalKnown,
	}
}

// IsItemCacheFresh returns true when the cache has deep-fetched details for the
// given item AND those details are not stale relative to the supplied board
// evidence (see cacheIsStale). When the cache is stale, FetchItemDetails will
// fall through to a GraphQL deep-fetch. Called outside c.mu.
func (c *CacheImpl) IsItemCacheFresh(repo string, number int, ev Evidence) bool {
	snap, err := c.store.Get(repo, number)
	if err != nil {
		return false
	}
	s := snap.State()
	if s.LastDeepFetchAt.IsZero() {
		return false
	}
	return !cacheIsStale(ev, s)
}

// issueCommentCap is the deep fetch's first page of issue comments. At or past
// it the comment-total check is skipped (fail-open to the updatedAt rule).
const issueCommentCap = 100

// cachedIssueComments counts the issue's own comments in the cached copy,
// excluding the linked PR's comments and review-thread comments.
func cachedIssueComments(s itemstate.ItemState) int {
	n := 0
	for _, cm := range s.Comments {
		if cm.FromPR == 0 && cm.Path == "" {
			n++
		}
	}
	return n
}

// cacheIsStale reports whether the cached deep state is stale relative to the
// board's current evidence (#2180). The cached copy is fresh only if all of:
//
//  1. Issue layer: the issue/project-item updatedAt is not after
//     LastSeenSourceUpdatedAt. This is the baseline SelfWriteObserved advances,
//     and the only layer the engine writes.
//  2. PR layer: the linked PR's updatedAt is not after LastSeenPRUpdatedAt,
//     which is set from GitHub values only. An engine write on the issue can
//     therefore never hide a review, thread comment or PR comment.
//  3. Comment evidence: GitHub's issue comment total equals the cached issue
//     comment count (skipped at or past the first-page cap). A self-write keeps
//     the two equal because the engine's own comments are written through the
//     cache; a human comment hidden by the issue-layer baseline makes them
//     differ, which no timestamp compare can see.
//
// Edge cases:
//   - LastSeenSourceUpdatedAt is zero (never fetched, or invalidated): stale,
//     so the next FetchItemDetails refreshes once and re-anchors every
//     baseline.
//   - ev.Overall is zero (the board read carried no signal): fresh, to avoid a
//     hot-loop refetch.
//   - A linked PR on the board that the cache has no record of (no PR baseline
//     and no cached PR): stale, since a PR appeared after the fetch.
//   - Layers not captured (zero IssueLayer, or no PR baseline for a cached
//     PR): fall back to comparing Overall against LastSeenSourceUpdatedAt, as
//     before #2180.
//
// Every refetch re-anchors all baselines to GitHub's values and rebuilds the
// cached comment list, so no mismatch can persist across polls.
func cacheIsStale(ev Evidence, s itemstate.ItemState) bool {
	if ev.Overall.IsZero() {
		return false
	}
	lastSeen := s.LastSeenSourceUpdatedAt
	if lastSeen.IsZero() {
		return true
	}
	// A linked PR the cached copy knows nothing about (no PR baseline and no
	// cached PR) appeared after the fetch. Its changes are unseen, and the
	// overall compare below would let an issue-side self-write mask them. The
	// refetch caches the PR, so this cannot repeat.
	if !ev.PRLayer.IsZero() && s.LastSeenPRUpdatedAt.IsZero() && (s.LinkedPR == nil || s.LinkedPR.Number == 0) {
		return true
	}
	if !ev.IssueLayer.IsZero() && !s.LastSeenPRUpdatedAt.IsZero() {
		if ev.IssueLayer.After(lastSeen) {
			return true
		}
		if !ev.PRLayer.IsZero() && ev.PRLayer.After(s.LastSeenPRUpdatedAt) {
			return true
		}
	} else if ev.Overall.After(lastSeen) {
		return true
	}
	if ev.CommentTotalKnown {
		if cached := cachedIssueComments(s); cached < issueCommentCap && ev.CommentTotal != cached {
			return true
		}
	}
	return false
}

// Subscribe registers an observer on the underlying Store. The returned func
// unsubscribes the observer. Safe to call from any goroutine.
func (c *CacheImpl) Subscribe(o itemstate.Observer) func() {
	return c.store.Subscribe(o)
}

// FetchProjectBoard returns a *gh.ProjectBoard reconstructed from the Store.
// Falls back to GitHub when the cache has not been bootstrapped or is paused.
func (c *CacheImpl) FetchProjectBoard(owner, repo string, projectNum int, ownerType string) (*gh.ProjectBoard, error) {
	return c.fetchProjectBoardVia(c.fallback, owner, repo, projectNum, ownerType)
}

// fetchProjectBoardVia is FetchProjectBoard with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchProjectBoardVia(fb ReadClient, owner, repo string, projectNum int, ownerType string) (*gh.ProjectBoard, error) {
	// Check paused first; Store.All is called outside any c.mu hold.
	c.mu.RLock()
	paused := c.paused
	c.mu.RUnlock()

	snaps := c.store.All()

	if len(snaps) == 0 || paused {
		if len(snaps) == 0 {
			c.logFn("[cache] miss: FetchProjectBoard not yet bootstrapped — fetching from GitHub\n")
		}
		board, err := fb.FetchProjectBoard(owner, repo, projectNum, ownerType)
		if err == nil && board != nil {
			// Remember the ID the board carries (#2396): the first board of a
			// start whose virgin probe failed arrives here, and the cache would
			// otherwise serve an empty ID once the store fills.
			c.noteProjectID(board.ProjectID)
		}
		return board, err
	}

	c.mu.RLock()
	projectID := c.projectID
	c.mu.RUnlock()

	if projectID == "" && !c.emptyIDBoardGuardDisabledForTest.Load() {
		// The store holds items but no project ID was ever recorded: a cached board
		// would carry ProjectID "" and every board write would fail (#2396). Read
		// GitHub for this poll and remember the ID it returns.
		c.logFn("[cache] miss: FetchProjectBoard has no project ID — fetching from GitHub\n")
		board, err := fb.FetchProjectBoard(owner, repo, projectNum, ownerType)
		if err == nil && board != nil {
			c.noteProjectID(board.ProjectID)
		}
		return board, err
	}

	c.mu.RLock()
	projectTitle := c.projectTitle
	projectOwnerType := c.projectOwnerType
	// Snapshot localDeltaAt for consistent max(UpdatedAt, deltaAt) computation.
	localDeltaAtCopy := make(map[string]time.Time, len(c.localDeltaAt))
	for k, v := range c.localDeltaAt {
		localDeltaAtCopy[k] = v
	}
	c.mu.RUnlock()

	items := make([]gh.ProjectItem, 0, len(snaps))
	for _, snap := range snaps {
		pi := snapshotToProjectItem(snap)
		// Override UpdatedAt if a webhook has bumped it more recently than GitHub's timestamp.
		key := itemKey(snap.Repo(), snap.Number())
		if t, ok := localDeltaAtCopy[key]; ok && t.After(pi.UpdatedAt) {
			pi.UpdatedAt = t
		}
		// A webhook stamp counts as an issue-layer change too (#2180): the cache
		// compares layers, not the overall value.
		if t, ok := localDeltaAtCopy[key]; ok && t.After(pi.IssueLayerUpdatedAt) && !pi.IssueLayerUpdatedAt.IsZero() {
			pi.IssueLayerUpdatedAt = t
		}
		items = append(items, pi)
	}

	return &gh.ProjectBoard{
		ProjectID: projectID,
		Title:     projectTitle,
		OwnerType: projectOwnerType,
		Items:     items,
	}, nil
}

// FetchItemDetails copies cached deep fields into the passed item pointer.
// Deep fields: Body, URL, Author, Assignees, BlockedBy, Comments, LinkedPRNumber,
// LinkedPRHeadSHA, LinkedPRReviewRequests, LinkedPRReviews, LinkedPRReviewThreadComments,
// LinkedPRResolvedThreadCount, LinkedPRThreadsOmitted.
//
// Cache freshness contract: the cache is treated as authoritative only while the
// fresh board's pi.UpdatedAt has not advanced past LastSeenSourceUpdatedAt (the
// pi.UpdatedAt observed at the moment of the last successful deep fetch). When
// the board's updatedAt is newer, the cache is stale and we fall through to a
// real GraphQL fetch. pi.UpdatedAt is computed by FetchProjectBoard as
// max(issue.updatedAt, projectItem.updatedAt, linkedPR.updatedAt), so PR-side
// changes (new reviews, comments, draft toggles) bump it. Webhooks remain a
// pure optimization that mutate the cache between polls; in their absence (or
// when they're unhealthy), the board's updatedAt correctly forces a re-fetch.
//
// Falls back to GitHub on cache miss or when the cache is stale, and populates
// the cache with the result.
func (c *CacheImpl) FetchItemDetails(item *gh.ProjectItem) error {
	return c.fetchItemDetails(c.fallback, item, false)
}

// FetchItemDetailsFromProbe is FetchItemDetails for the per-poll probe loop
// (#2080): identical behavior, but the Store writes it makes are tagged
// OriginProbe so they never wake the poll loop — the probe runs at the start of
// the poll that dispatches, so its own writes are already seen by that poll.
// Deliberately not on the ReadClient interface; only the probe loop calls it.
func (c *CacheImpl) FetchItemDetailsFromProbe(item *gh.ProjectItem) error {
	return c.fetchItemDetails(c.fallback, item, true)
}

func (c *CacheImpl) fetchItemDetails(fb ReadClient, item *gh.ProjectItem, fromProbe bool) error {
	apply := func(m itemstate.Mutation) {
		if fromProbe {
			m = itemstate.FromProbe{Inner: m}
		}
		c.store.Apply(m)
	}
	c.mu.RLock()
	paused := c.paused
	c.mu.RUnlock()

	if paused {
		return fb.FetchItemDetails(item)
	}

	snap, err := c.store.Get(item.Repo, item.Number)
	if err == nil {
		s := snap.State()
		if !s.LastDeepFetchAt.IsZero() {
			if !cacheIsStale(EvidenceFromItem(item), s) {
				// Cache hit — copy deep fields into item.
				copyDeepFieldsFromState(item, s)
				return nil
			}
			c.logFn("[cache] stale for #%d (board updatedAt %s > last-seen %s) — refetching from GitHub\n",
				item.Number, item.UpdatedAt.Format(time.RFC3339), s.LastSeenSourceUpdatedAt.Format(time.RFC3339))
		} else {
			c.logFn("[cache] miss for #%d — fetching from GitHub\n", item.Number)
		}
	} else {
		c.logFn("[cache] miss for #%d — fetching from GitHub\n", item.Number)
	}
	if err := fb.FetchItemDetails(item); err != nil {
		return err
	}

	// Write back to Store via ItemDeepFetched.
	// ItemDeepFetched → applyProjectItem → ensureLinkedPR sets lpr.Number = pi.LinkedPRNumber,
	// which then triggers updateIndexes to populate the prToKey index automatically.
	// No explicit prNumToKey backfill needed.
	apply(itemstate.ItemDeepFetched{
		Repo:       item.Repo,
		Number:     item.Number,
		FreshState: *item,
	})
	// Apply the head SHA separately: applyProjectItem deliberately skips HeadSHA to avoid
	// clobbering a webhook-populated SHA with an empty value from the shallow path.
	// The deep fetch always carries an authoritative headRefOid from the GraphQL query.
	if item.LinkedPRHeadSHA != "" && item.LinkedPRNumber != 0 {
		apply(itemstate.PRHeadSHAUpdated{
			Repo:        item.Repo,
			Number:      item.Number,
			LinkedPRNum: item.LinkedPRNumber,
			SHA:         item.LinkedPRHeadSHA,
			// The request's issue time orders this read against newer observations
			// (a webhook push, a worker's push) that landed while it was in flight
			// (#2348, FR-011). Zero when the fallback stamped none.
			At:             item.DeepFetchStartedAt,
			AtIsFetchStart: item.DeepFetchLive,
		})
	}
	return nil
}

// FetchCheckRuns returns cached check runs for a SHA; falls back to GitHub on miss.
// Reads from Store.CheckRunsBySHA, which covers both pre-linkage (pendingCheckRuns)
// and post-linkage (LinkedPR.CheckRuns) runs. On total miss, fetches from GitHub and
// populates the Store via CheckRunCompleted mutations so subsequent calls are served
// from cache.
func (c *CacheImpl) FetchCheckRuns(owner, repo, sha string) ([]gh.CheckRun, error) {
	return c.fetchCheckRunsVia(c.fallback, owner, repo, sha)
}

// fetchCheckRunsVia is FetchCheckRuns with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchCheckRunsVia(fb ReadClient, owner, repo, sha string) ([]gh.CheckRun, error) {
	c.mu.RLock()
	paused := c.paused
	c.mu.RUnlock()

	if paused {
		return fb.FetchCheckRuns(owner, repo, sha)
	}

	if runs := c.store.CheckRunsBySHA(sha); len(runs) > 0 {
		// Only a cached READY set is served on trust (#2180). Check completion
		// does not move any updatedAt, so no freshness baseline can reveal a
		// stale cached PENDING set; on a webhook-less deployment nothing else
		// supersedes it either (#1303). A cached FAILED set has the identical
		// hazard — a superseded/rerun check would keep shadowing its own fresh
		// rerun (#958 leg 3). Both are confirmed live. A PENDING set that was
		// confirmed live moments ago is served, so one poll's repeated reads of
		// the same head cost one REST call, not one per reader. A NON-PASSING set
		// (cancelled/stale/unrecognised latest run, #2296) is likewise not READY: a
		// cancelled run is never served on trust, so a superseding rerun is seen.
		status, _, _ := gh.ClassifyCheckRuns(runs)
		switch {
		case status == gh.CheckRunsReady:
			return runs, nil
		case status == gh.CheckRunsPending && c.checkRunsConfirmedRecently(sha):
			return runs, nil
		}
		c.logFn("[cache] cached check runs for sha=%s are not READY — confirming live before trusting them\n", sha)
	}

	c.logFn("[cache] miss: FetchCheckRuns sha=%s — fetching from GitHub\n", sha)
	fullRepo := owner + "/" + repo
	runs, err := fb.FetchCheckRuns(owner, repo, sha)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		c.store.Apply(itemstate.CheckRunCompleted{Repo: fullRepo, SHA: sha, Run: run})
	}
	c.noteCheckRunsConfirmed(sha)
	return runs, nil
}

// checkRunsConfirmTTL bounds how long a live-confirmed PENDING check-run set is
// served from cache: long enough to cover the repeated reads within one poll,
// far shorter than the poll interval.
const checkRunsConfirmTTL = 15 * time.Second

func (c *CacheImpl) checkRunsConfirmedRecently(sha string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	at, ok := c.checkRunsConfirmedAt[sha]
	return ok && time.Since(at) < checkRunsConfirmTTL
}

func (c *CacheImpl) noteCheckRunsConfirmed(sha string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkRunsConfirmedAt == nil {
		c.checkRunsConfirmedAt = make(map[string]time.Time)
	}
	// Bound the map: drop expired entries once it grows past a small size.
	if len(c.checkRunsConfirmedAt) > 256 {
		for k, t := range c.checkRunsConfirmedAt {
			if time.Since(t) >= checkRunsConfirmTTL {
				delete(c.checkRunsConfirmedAt, k)
			}
		}
	}
	c.checkRunsConfirmedAt[sha] = time.Now()
}

// FetchLinkedPR returns cached PR details for an issue; falls back to GitHub
// on miss or once the cached record exceeds linkedPRCacheTTL (#1303).
func (c *CacheImpl) FetchLinkedPR(owner, repo string, issueNumber int) (*gh.PRDetails, error) {
	return c.fetchLinkedPRVia(c.fallback, owner, repo, issueNumber)
}

// fetchLinkedPRVia is FetchLinkedPR with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchLinkedPRVia(fb ReadClient, owner, repo string, issueNumber int) (*gh.PRDetails, error) {
	fullRepo := owner + "/" + repo
	key := itemKey(fullRepo, issueNumber)

	c.mu.RLock()
	paused := c.paused
	fetchedAt, hasFetchedAt := c.linkedPRFetchedAt[key]
	c.mu.RUnlock()

	if paused {
		return fb.FetchLinkedPR(owner, repo, issueNumber)
	}

	// Get LinkedPR state from Store (Store has its own mutex; no c.mu held).
	var linkedPRNum int
	snap, snapErr := c.store.Get(fullRepo, issueNumber)
	if snapErr == nil {
		if lpr := snap.LinkedPR(); lpr != nil {
			linkedPRNum = lpr.Number
		}
	}

	// Cache-hit: PR details are in the Store (Title is non-empty once PRDetailsUpdated fires,
	// HeadSHA is non-empty once PRHeadSHAUpdated fires). Require both to prevent serving an
	// incomplete record — a non-empty Title with empty HeadSHA would force checkCIGate to
	// block indefinitely (empty HeadSHA → blocked, not cleared) and trigger a REST fallback
	// on every poll until the SHA is populated. Requiring HeadSHA here ensures the cache only
	// serves fully-populated records, keeping the REST fallback path rare.
	//
	// Additionally require the record to be within linkedPRCacheTTL of its last live
	// confirmation (#1303): HeadSHA changes on force-push/rebase with no reliable signal
	// elsewhere in this cache's invalidation surface (see linkedPRCacheTTL's doc comment),
	// so an otherwise fully-populated record can silently go stale forever without this.
	fresh := hasFetchedAt && time.Since(fetchedAt) < linkedPRCacheTTL
	if linkedPRNum != 0 && snapErr == nil && fresh {
		if lpr := snap.LinkedPR(); lpr != nil && lpr.Title != "" && lpr.HeadSHA != "" {
			return &gh.PRDetails{
				Number:              lpr.Number,
				Title:               lpr.Title,
				State:               lpr.State,
				Merged:              lpr.Merged,
				Draft:               lpr.Draft,
				HeadSHA:             lpr.HeadSHA,
				MergeableState:      lpr.MergeableState,
				IsMergeQueueEnabled: lpr.IsMergeQueueEnabled,
				IsInMergeQueue:      lpr.IsInMergeQueue,
				MergeQueueEntry:     lpr.MergeQueueEntry,
			}, nil
		}
	}

	if linkedPRNum != 0 && snapErr == nil && !fresh {
		c.logFn("[cache] stale: FetchLinkedPR #%d — cached record older than %s — refetching from GitHub\n", issueNumber, linkedPRCacheTTL)
	} else {
		c.logFn("[cache] miss: FetchLinkedPR #%d — fetching from GitHub\n", issueNumber)
	}
	reqStart := time.Now()
	pr, err := fb.FetchLinkedPR(owner, repo, issueNumber)
	if err != nil {
		return nil, err
	}
	if pr != nil {
		// Write PR details into the Store via PRDetailsUpdated. This fires LinkedPRChanged
		// so observers see the change, and updates the prToKey reverse index automatically.
		c.store.Apply(itemstate.PRDetailsUpdated{
			Repo:     fullRepo,
			Number:   issueNumber,
			PRNumber: pr.Number,
			Title:    pr.Title,
			State:    pr.State,
			Merged:   pr.Merged,
			Draft:    pr.Draft,
			// The time the read was issued orders it against newer observations
			// (#2348).
			At:             reqStart,
			AtIsFetchStart: true,
		})
		// Always write the fresh HeadSHA from the REST response. This fires on every
		// fallback (not just at link-establishment) so any prior empty-SHA state is
		// repaired immediately. PRHeadSHAUpdated is idempotent; the REST-fresh SHA is
		// always authoritative. prToKey is maintained by PRDetailsUpdated above.
		c.store.Apply(itemstate.PRHeadSHAUpdated{
			Repo:           fullRepo,
			Number:         issueNumber,
			LinkedPRNum:    pr.Number,
			SHA:            pr.HeadSHA,
			At:             reqStart,
			AtIsFetchStart: true,
		})
	}
	// This is linkedPRFetchedAt's single writer, by design — see its doc
	// comment for why no delta path may join it here.
	c.mu.Lock()
	c.linkedPRFetchedAt[key] = time.Now()
	c.mu.Unlock()
	return pr, nil
}

// FetchPRMergeableFields always delegates to GitHub — mergeability changes without webhooks.
func (c *CacheImpl) FetchPRMergeableFields(owner, repo string, prNumber int) (*bool, string, error) {
	return c.fetchPRMergeableFieldsVia(c.fallback, owner, repo, prNumber)
}

// fetchPRMergeableFieldsVia is FetchPRMergeableFields with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRMergeableFieldsVia(fb ReadClient, owner, repo string, prNumber int) (*bool, string, error) {
	return fb.FetchPRMergeableFields(owner, repo, prNumber)
}

// FetchCombinedStatus always delegates to GitHub — classic commit statuses change
// without webhooks, same reasoning as FetchPRMergeableFields above.
func (c *CacheImpl) FetchCombinedStatus(owner, repo, ref string) ([]gh.CommitStatus, error) {
	return c.fetchCombinedStatusVia(c.fallback, owner, repo, ref)
}

// fetchCombinedStatusVia is FetchCombinedStatus with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchCombinedStatusVia(fb ReadClient, owner, repo, ref string) ([]gh.CommitStatus, error) {
	return fb.FetchCombinedStatus(owner, repo, ref)
}

// FetchCheckSuites always delegates to GitHub and is never cached (#1822): the
// check_suite webhook is a deliberate no-op (see applyCheckSuite in delta.go —
// coarse aggregates), so the store holds no suite state to serve. A suite read
// is the only signal that a job still queued for a runner — which has no check
// run yet — is outstanding, so a stale answer would reopen the very race it
// exists to close.
func (c *CacheImpl) FetchCheckSuites(owner, repo, sha string) ([]gh.CheckSuite, error) {
	return c.fetchCheckSuitesVia(c.fallback, owner, repo, sha)
}

// fetchCheckSuitesVia is FetchCheckSuites with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchCheckSuitesVia(fb ReadClient, owner, repo, sha string) ([]gh.CheckSuite, error) {
	return fb.FetchCheckSuites(owner, repo, sha)
}

// FetchPRMergeable always delegates to GitHub — mergeability changes without webhooks.
func (c *CacheImpl) FetchPRMergeable(owner, repo string, prNumber int) (*bool, error) {
	return c.fetchPRMergeableVia(c.fallback, owner, repo, prNumber)
}

// fetchPRMergeableVia is FetchPRMergeable with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRMergeableVia(fb ReadClient, owner, repo string, prNumber int) (*bool, error) {
	return fb.FetchPRMergeable(owner, repo, prNumber)
}

// FetchPRMerged always delegates to GitHub — the authoritative merged flag must be
// fresh (the cache/list-endpoint copy lags right after a merge).
func (c *CacheImpl) FetchPRMerged(owner, repo string, prNumber int) (bool, error) {
	return c.fetchPRMergedVia(c.fallback, owner, repo, prNumber)
}

// fetchPRMergedVia is FetchPRMerged with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRMergedVia(fb ReadClient, owner, repo string, prNumber int) (bool, error) {
	return fb.FetchPRMerged(owner, repo, prNumber)
}

// FetchPRMergeableState always delegates to GitHub — mergeability changes without webhooks.
func (c *CacheImpl) FetchPRMergeableState(owner, repo string, prNumber int) (string, error) {
	return c.fetchPRMergeableStateVia(c.fallback, owner, repo, prNumber)
}

// fetchPRMergeableStateVia is FetchPRMergeableState with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRMergeableStateVia(fb ReadClient, owner, repo string, prNumber int) (string, error) {
	return fb.FetchPRMergeableState(owner, repo, prNumber)
}

// FetchLabels returns the cached label list for an issue; falls back to GitHub on miss.
func (c *CacheImpl) FetchLabels(owner, repo string, issueNumber int) ([]string, error) {
	return c.fetchLabelsVia(c.fallback, owner, repo, issueNumber)
}

// fetchLabelsVia is FetchLabels with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchLabelsVia(fb ReadClient, owner, repo string, issueNumber int) ([]string, error) {
	fullRepo := owner + "/" + repo

	c.mu.RLock()
	paused := c.paused
	c.mu.RUnlock()

	if paused {
		return fb.FetchLabels(owner, repo, issueNumber)
	}

	snap, err := c.store.Get(fullRepo, issueNumber)
	if err == nil {
		return cloneStrings(snap.Labels()), nil
	}

	c.logFn("[cache] miss: FetchLabels #%d — fetching from GitHub\n", issueNumber)
	return fb.FetchLabels(owner, repo, issueNumber)
}

// FetchStatusField always delegates to GitHub — project metadata, not board-item state.
func (c *CacheImpl) FetchStatusField(projectID string) (*gh.StatusField, error) {
	return c.fetchStatusFieldVia(c.fallback, projectID)
}

// fetchStatusFieldVia is FetchStatusField with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchStatusFieldVia(fb ReadClient, projectID string) (*gh.StatusField, error) {
	return fb.FetchStatusField(projectID)
}

// FetchPRClosingIssues always delegates to GitHub — used by the auto-heal path in delta handlers.
func (c *CacheImpl) FetchPRClosingIssues(owner, repo string, prNumber int) ([]int, error) {
	return c.fetchPRClosingIssuesVia(c.fallback, owner, repo, prNumber)
}

// fetchPRClosingIssuesVia is FetchPRClosingIssues with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRClosingIssuesVia(fb ReadClient, owner, repo string, prNumber int) ([]int, error) {
	return fb.FetchPRClosingIssues(owner, repo, prNumber)
}

// FetchPRReviews always delegates to GitHub, no caching — review state is highly
// time-sensitive and is only consulted while a base:<branch> item's review gate is
// actively open.
func (c *CacheImpl) FetchPRReviews(owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return c.fetchPRReviewsVia(c.fallback, owner, repo, prNumber)
}

// fetchPRReviewsVia is FetchPRReviews with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRReviewsVia(fb ReadClient, owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return fb.FetchPRReviews(owner, repo, prNumber)
}

// FetchPRReviewHistory always delegates to GitHub, no caching — same rationale as
// FetchPRReviews (#2465).
func (c *CacheImpl) FetchPRReviewHistory(owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return c.fetchPRReviewHistoryVia(c.fallback, owner, repo, prNumber)
}

// fetchPRReviewHistoryVia is FetchPRReviewHistory with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRReviewHistoryVia(fb ReadClient, owner, repo string, prNumber int) ([]gh.PRReview, error) {
	return fb.FetchPRReviewHistory(owner, repo, prNumber)
}

// FetchPRReviewRequests always delegates to GitHub, no caching — same rationale as
// FetchPRReviews.
func (c *CacheImpl) FetchPRReviewRequests(owner, repo string, prNumber int) ([]gh.ReviewRequest, error) {
	return c.fetchPRReviewRequestsVia(c.fallback, owner, repo, prNumber)
}

// fetchPRReviewRequestsVia is FetchPRReviewRequests with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRReviewRequestsVia(fb ReadClient, owner, repo string, prNumber int) ([]gh.ReviewRequest, error) {
	return fb.FetchPRReviewRequests(owner, repo, prNumber)
}

// FetchPRReviewDecision always delegates to GitHub, no caching — same rationale as
// FetchPRReviews.
func (c *CacheImpl) FetchPRReviewDecision(owner, repo string, prNumber int) (string, error) {
	return c.fetchPRReviewDecisionVia(c.fallback, owner, repo, prNumber)
}

// fetchPRReviewDecisionVia is FetchPRReviewDecision with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRReviewDecisionVia(fb ReadClient, owner, repo string, prNumber int) (string, error) {
	return fb.FetchPRReviewDecision(owner, repo, prNumber)
}

// FetchPRsForSHA always delegates to GitHub — used by the auto-heal path in applyCheckRunCompleted.
func (c *CacheImpl) FetchPRsForSHA(owner, repo, sha string) ([]int, error) {
	return c.fetchPRsForSHAVia(c.fallback, owner, repo, sha)
}

// fetchPRsForSHAVia is FetchPRsForSHA with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchPRsForSHAVia(fb ReadClient, owner, repo, sha string) ([]int, error) {
	return fb.FetchPRsForSHA(owner, repo, sha)
}

// FetchProjectItem always delegates to GitHub — used by ensureIssueInStore for the fallback fetch path.
func (c *CacheImpl) FetchProjectItem(owner, repo string, issueNumber int) (*gh.ProjectItem, error) {
	return c.fetchProjectItemVia(c.fallback, owner, repo, issueNumber)
}

// fetchProjectItemVia is FetchProjectItem with the network fallback made explicit, so a scoped view
// can attribute cache-miss traffic to its scan (#2664).
func (c *CacheImpl) fetchProjectItemVia(fb ReadClient, owner, repo string, issueNumber int) (*gh.ProjectItem, error) {
	return fb.FetchProjectItem(owner, repo, issueNumber)
}

// RateLimitStats always delegates to GitHub.
func (c *CacheImpl) RateLimitStats() (rest, graphql gh.RateLimitStats) {
	return c.fallback.RateLimitStats()
}

// applyKeyedMutation is the shared preamble for the key-addressed engine
// write-through mutators below: parse key → log and no-op on invalid key → guard
// against creating a phantom Store entry for a key that was never bootstrapped →
// apply the mutation built by build(repo, number). opName is used only in the
// invalid-key log line.
//
// It does NOT stamp localDeltaAt (#1945, ADR 1945). An engine write-through is a
// self-write: its effect on GitHub's updatedAt is covered by the GitHub-anchored
// baseline (SelfWriteObserved), and a daemon-clock stamp here would be compared
// with that GitHub-clock baseline — it would read as newer than the baseline on
// every self-write and force the redundant deep fetch #1090 exists to prevent,
// or, with the clocks skewed the other way, depend on the skew. localDeltaAt
// stays what its comment says: the record of a *webhook* having touched the item.
func (c *CacheImpl) applyKeyedMutation(key, opName string, build func(repo string, number int) itemstate.Mutation) {
	c.applyKeyedMutationBump(key, opName, false, build)
}

// applyKeyedMutationBump is applyKeyedMutation with the local-delta bump
// optional. A mutation that is a GitHub read rather than a local write passes
// bump=false: it must not anchor the freshness baseline (ADR 2180, #2347).
func (c *CacheImpl) applyKeyedMutationBump(key, opName string, bump bool, build func(repo string, number int) itemstate.Mutation) {
	repo, number, ok := parseItemKey(key)
	if !ok {
		c.logFn("[cache] %s: key %q invalid — no-op\n", opName, key)
		return
	}
	// Guard: do not create a phantom Store entry for a key that was never bootstrapped.
	if _, err := c.store.Get(repo, number); err != nil {
		return
	}
	_, changes, _ := c.store.Apply(build(repo, number))
	if len(changes) == 0 || !bump {
		return
	}
	c.bumpLocalDeltaAt(key)
}

// ApplyStatusRefresh applies a Status the engine read live from GitHub (the
// Layer 1 status refresh, #2347) as a read-sourced mutation, not an engine
// write: fetchedAt is the wall-clock instant the read was started, the Store
// applies the same engine-write protection it applies to a listing, drops a read
// older than a move it has already observed, records no engine write and does
// not bump the local-delta freshness baseline. No-op when the key is not in the
// cache. Safe for concurrent use.
func (c *CacheImpl) ApplyStatusRefresh(key, status string, fetchedAt time.Time) {
	c.applyKeyedMutationBump(key, "ApplyStatusRefresh", false, func(repo string, number int) itemstate.Mutation {
		return itemstate.StatusRefreshed{Repo: repo, Number: number, Status: status, FetchedAt: fetchedAt}
	})
}

// UpdateItemStatus updates the Status field for the item identified by key.
// No-op when the key is not in the cache. Safe for concurrent use.
func (c *CacheImpl) UpdateItemStatus(key, newStatus string) {
	c.UpdateItemStatusBy(key, newStatus, "")
}

// UpdateItemStatusBy is UpdateItemStatus for a move requested by an overseer
// session: requester (the sanitised subscriber name) rides the mutation onto the
// resulting Change so the column-changed event attributes it (#2123). "" is an
// engine-autonomous advance.
func (c *CacheImpl) UpdateItemStatusBy(key, newStatus, requester string) {
	c.applyKeyedMutation(key, "UpdateItemStatus", func(repo string, number int) itemstate.Mutation {
		return itemstate.LocalStatusUpdated{Repo: repo, Number: number, NewStatus: newStatus, Requester: requester}
	})
}

// ApplyLabelAdded updates the cached label list for the item identified by key,
// appending label if not already present. No-op when the key is not in the cache.
// Safe for concurrent use.
func (c *CacheImpl) ApplyLabelAdded(key, label string) {
	c.ApplyLabelAddedBy(key, label, "")
}

// ApplyLabelAddedBy is ApplyLabelAdded for a write requested by an overseer
// session: requester (the sanitised subscriber name) rides the mutation onto the
// resulting Change so channel events attribute it (#2125). "" is an
// engine-autonomous write.
func (c *CacheImpl) ApplyLabelAddedBy(key, label, requester string) {
	c.applyKeyedMutation(key, "ApplyLabelAdded", func(repo string, number int) itemstate.Mutation {
		return itemstate.LocalLabelAdded{Repo: repo, Number: number, Label: label, Requester: requester}
	})
}

// ApplyLabelRemoved updates the cached label list for the item identified by key,
// removing label if present. No-op when the key is not in the cache or label is absent.
// Safe for concurrent use.
func (c *CacheImpl) ApplyLabelRemoved(key, label string) {
	c.ApplyLabelRemovedBy(key, label, "")
}

// ApplyLabelRemovedBy is ApplyLabelRemoved for an overseer-requested write; see
// ApplyLabelAddedBy.
func (c *CacheImpl) ApplyLabelRemovedBy(key, label, requester string) {
	c.applyKeyedMutation(key, "ApplyLabelRemoved", func(repo string, number int) itemstate.Mutation {
		return itemstate.LocalLabelRemoved{Repo: repo, Number: number, Label: label, Requester: requester}
	})
}

// ApplyIssueClosed marks the item identified by key as closed in the store.
// No-op when the key is not in the cache. Safe for concurrent use.
func (c *CacheImpl) ApplyIssueClosed(key string) {
	c.applyKeyedMutation(key, "ApplyIssueClosed", func(repo string, number int) itemstate.Mutation {
		return itemstate.LocalIssueClosed{Repo: repo, Number: number}
	})
}

// ApplyIssueBodyUpdated sets the cached body of the item identified by key to
// body (#2346). The body feeds .fabrik-context/issue.md, so an engine body write
// must reach the Store in the same step that advances the freshness baseline.
// No-op when the key is not in the cache or the body is unchanged. Safe for
// concurrent use.
func (c *CacheImpl) ApplyIssueBodyUpdated(key, body string) {
	c.applyKeyedMutation(key, "ApplyIssueBodyUpdated", func(repo string, number int) itemstate.Mutation {
		return itemstate.LocalIssueBodyUpdated{Repo: repo, Number: number, Body: body}
	})
}

// ApplyCommentAdded appends comment to the cached comment list for the item
// identified by key. No-op when the key is not in the cache.
// Safe for concurrent use.
//
// Note: LocalCommentAdded dedups by DatabaseID, mirroring IssueCommentCreated.
// If a webhook echo for the same comment arrives before the next Reconcile,
// the repeated LocalCommentAdded is a no-op rather than a duplicate append.
func (c *CacheImpl) ApplyCommentAdded(key string, comment gh.Comment) {
	c.applyKeyedMutation(key, "ApplyCommentAdded", func(repo string, number int) itemstate.Mutation {
		return itemstate.LocalCommentAdded{Repo: repo, Number: number, Comment: comment}
	})
}

// ApplyStatusBatch updates Status for items identified by project-item node IDs.
// Entries whose itemID is not in the Store's itemIDToKey index are silently skipped.
// Safe for concurrent use.
func (c *CacheImpl) ApplyStatusBatch(updates map[string]string) {
	c.ApplyStatusBatchAt(updates, time.Time{})
}

// ApplyStatusBatchAt is ApplyStatusBatch for a bulk read that began at fetchedAt
// (the Layer 2 status sweep): the Store orders each Status against its record of
// that fact, like a listing, so a sweep that lags a webhook move or an engine
// write cannot undo it (#2348). A zero fetchedAt carries no ordering.
func (c *CacheImpl) ApplyStatusBatchAt(updates map[string]string, fetchedAt time.Time) {
	for itemID, status := range updates {
		snap, changes, _ := c.store.Apply(itemstate.ProjectV2ItemEdited{
			ItemID:               itemID,
			NewStatus:            status,
			Observed:             fetchedAt,
			ObservedIsFetchStart: true,
		})
		if len(changes) == 0 {
			continue
		}
		key := itemKey(snap.Repo(), snap.Number())
		c.bumpLocalDeltaAt(key)
	}
}

// RemoveItem removes the cached item identified by itemID (the GraphQL project-item
// node ID), mirroring the webhook delta path's "deleted"/"archived" handling
// (boardcache/delta.go). Used by the archive-done settle scan (engine/archive_done_settle.go)
// to write through a successful ArchiveProjectItem call so the cache stays consistent
// with GitHub's view without waiting for a webhook echo or the next Reconcile.
// No-op (not an error) when itemID is unknown — safe to call redundantly. Safe for
// concurrent use.
func (c *CacheImpl) RemoveItem(itemID string) {
	c.store.RemoveByItemID(itemID)
}

// RegisterItemID sets the project-item node ID for an existing cache entry that
// was added without one (e.g., via issues.opened before projects_v2_item.created).
// No-op when key is not in the Store or itemID is empty. Safe for concurrent use.
func (c *CacheImpl) RegisterItemID(key, itemID string) {
	if itemID == "" {
		return
	}
	repo, number, ok := parseItemKey(key)
	if !ok {
		c.logFn("[cache] RegisterItemID: key %q invalid — no-op\n", key)
		return
	}
	// Guard: do not create a phantom Store entry for a key that was never bootstrapped.
	if _, err := c.store.Get(repo, number); err != nil {
		return
	}
	_, changes, _ := c.store.Apply(itemstate.ItemIDRegistered{
		Repo:   repo,
		Number: number,
		ItemID: itemID,
	})
	if len(changes) == 0 {
		return
	}
	c.bumpLocalDeltaAt(key)
}

// GetItemID returns the project-item node ID (PVTI_...) for the given cache key.
// Returns ("", false) when the key is not present or has no ItemID.
func (c *CacheImpl) GetItemID(key string) (string, bool) {
	repo, number, ok := parseItemKey(key)
	if !ok {
		return "", false
	}
	snap, err := c.store.Get(repo, number)
	if err != nil {
		return "", false
	}
	s := snap.State()
	if s.ItemID == "" {
		return "", false
	}
	return s.ItemID, true
}

// ProjectID returns the project node ID stored from the last Bootstrap/Reconcile call.
// Returns "" when the cache has not yet been bootstrapped.
func (c *CacheImpl) ProjectID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.projectID
}

// SetStatusFieldID records this board's Status field node ID (#2345). An empty
// id is ignored so a failed resolution never clears a known value.
func (c *CacheImpl) SetStatusFieldID(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	c.statusFieldID = id
	c.mu.Unlock()
}

// StatusFieldID returns the recorded Status field node ID, or "" when unknown.
func (c *CacheImpl) StatusFieldID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.statusFieldID
}

// SetProjectFieldFilterDisabledForTest turns the projects_v2_item project and
// field filters off (#2345). Test-only: it exists so the tests pinning the
// filters can be shown to fail when they are neutralised.
func (c *CacheImpl) SetProjectFieldFilterDisabledForTest(disabled bool) {
	c.projectFieldFilterDisabledForTest.Store(disabled)
}

// SetPRHealGuardDisabledForTest turns the webhook PR auto-heal guards off
// (#2483). Test-only: it exists so the tests pinning the guards can be shown to
// fail when they are neutralised.
func (c *CacheImpl) SetPRHealGuardDisabledForTest(disabled bool) {
	c.prHealGuardDisabledForTest.Store(disabled)
}

// SetTextEditSuppressionDisabledForTest turns the display-field echo
// suppression off (#2048). Test-only: it exists so the test pinning the
// suppression can be shown to fail when it is neutralised.
func (c *CacheImpl) SetTextEditSuppressionDisabledForTest(disabled bool) {
	c.textEditSuppressionDisabledForTest.Store(disabled)
}

// LightReconcile fetches a fresh shallow board snapshot from GitHub and compares
// it against the current cache state on two fields: status and updatedAt.
// Label count is intentionally excluded: the board query returns at most 30 labels
// (shallow), while the cache may hold the full deep-fetched set; comparing counts
// would produce persistent false-positive drift for issues with >30 labels. Label
// mutations are captured by updatedAt, so the two-field check is sufficient.
//
// Note: LightReconcile still calls FetchProjectBoard (full shallow with labels).
// The per-poll probe path (engine/poll.go runProbeAndDeepFetch) is the primary
// cost-reduction mechanism; LightReconcile fires at most 20×/hour in webhook
// mode only, making it a lower-priority optimization target.
//
// Returns the number of drifted items, their keys, and the fresh board
// (to avoid a double-fetch when the caller passes it to Reconcile on drift).
//
// On network error the method returns a non-nil err, nil freshBoard, and 0 drift.
// The caller should log a warning and make no health state change.
//
// LightReconcile must not hold c.mu during the FetchProjectBoard call, following
// the "NEVER hold mu while calling Store" invariant and avoiding slow I/O under lock.
func (c *CacheImpl) LightReconcile(owner, repo string, projectNum int, ownerType string) (driftCount int, driftedKeys []string, freshBoard *gh.ProjectBoard, err error) {
	type entry struct {
		status    string
		updatedAt time.Time
		gateLabel string
	}

	// Fetch fresh board from GitHub (no lock held). The fetch start is recorded
	// on the board so Reconcile and the comparison below can tell which engine
	// writes the listing cannot have seen (#2159).
	//
	// Keys cached before the fetch started are recorded first: an item that
	// enters the cache while the fetch is in flight (a webhook IssueOpened, a
	// newly added item) cannot be on the older listing, so its absence is not
	// drift.
	preFetch := c.store.All()
	preFetchKeys := make(map[string]bool, len(preFetch))
	for _, snap := range preFetch {
		preFetchKeys[itemKey(snap.Repo(), snap.Number())] = true
	}
	fetchStart := time.Now()
	freshBoard, err = c.fallback.FetchProjectBoard(owner, repo, projectNum, ownerType)
	if err != nil {
		return 0, nil, nil, err
	}
	freshBoard.FetchedAt = fetchStart
	c.noteProjectID(freshBoard.ProjectID)

	// Snapshot current cache items AFTER the fetch, so an engine write made
	// during the fetch is visible to the comparison (#2159 R2). Store.All()
	// handles its own locking.
	snaps := c.store.All()
	cached := make(map[string]entry, len(snaps))
	for _, snap := range snaps {
		s := snap.State()
		cached[itemKey(snap.Repo(), snap.Number())] = entry{
			status:    s.Status,
			updatedAt: s.UpdatedAt,
			gateLabel: fabrikManagedLabelKey(s.Labels),
		}
	}

	freshKeys := make(map[string]bool, len(freshBoard.Items))
	for i := range freshBoard.Items {
		pi := &freshBoard.Items[i]
		key := itemKey(pi.Repo, pi.Number)
		freshKeys[key] = true
		e, inCache := cached[key]
		if !inCache {
			driftCount++
			driftedKeys = append(driftedKeys, key)
			continue
		}
		// Compare status, updatedAt, AND the fabrik-managed label set. Label
		// comparison is scoped to fabrik: / stage: labels (the ones that gate
		// dispatch) rather than the full set: the board query truncates labels
		// (first: 30), so comparing all labels would false-positive for issues
		// with many labels (#641). The gate-label subset is small and never
		// truncated. Including it here closes the hole where a store label set
		// diverges from GitHub with a matching updatedAt (e.g. updatedAt laundered
		// by a deep-fetch that syncs updatedAt but not labels), which otherwise
		// strands an item at a gate forever on webhook-less deployments (#955).
		//
		// The listing item is first passed through the same engine-write
		// protection Reconcile applies (Store.EffectiveShallow, #2159 R2), so a
		// difference that is only a recent engine write is not drift; an item
		// still shielded by one also skips the updatedAt comparison, because
		// engine writes never bump the cached updatedAt.
		eff, active, _ := c.store.EffectiveShallow(*pi, freshBoard.FetchedAt)
		if e.status != eff.Status ||
			(!active && !e.updatedAt.Equal(pi.UpdatedAt)) ||
			e.gateLabel != fabrikManagedLabelKey(eff.Labels) {
			driftCount++
			driftedKeys = append(driftedKeys, key)
		}
	}

	// Items in the cache that are no longer on the fresh board are also drift.
	for key := range cached {
		if !freshKeys[key] && preFetchKeys[key] {
			driftCount++
			driftedKeys = append(driftedKeys, key)
		}
	}

	return driftCount, driftedKeys, freshBoard, nil
}

// copyDeepFieldsFromState overlays deep fields from an ItemState onto a *gh.ProjectItem.
// Deep fields: Body, URL, Author, Assignees, BlockedBy, Comments, LinkedPRNumber,
// LinkedPRHeadSHA, LinkedPRReviews, LinkedPRReviewRequests, LinkedPRReviewThreadComments,
// LinkedPRResolvedThreadCount and the merge-queue facts (LinkedPRIsMergeQueueEnabled,
// LinkedPRIsInMergeQueue, LinkedPRMergeQueueEntry). Shallow fields (Labels, Status,
// Title, UpdatedAt) are left unchanged in dst. DeepFetchLive is cleared: this is a
// cache hit, not a read from GitHub (#2344). TestCopyDeepFields_CarriesEveryLinkedPRField
// fails when a LinkedPR* field is added to gh.ProjectItem without being carried here.
func copyDeepFieldsFromState(dst *gh.ProjectItem, s itemstate.ItemState) {
	dst.DeepFetchLive = false
	dst.DeepFetchStartedAt = time.Time{}
	dst.Body = s.Body
	dst.URL = s.URL
	dst.Author = s.Author
	dst.Assignees = cloneStrings(s.Assignees)
	dst.BlockedBy = cloneDependencies(s.BlockedBy)
	dst.Comments = cloneComments(s.Comments)
	if s.LinkedPR != nil {
		dst.LinkedPRNumber = s.LinkedPR.Number
		dst.LinkedPRHeadSHA = s.LinkedPR.HeadSHA
		dst.LinkedPRReviews = clonePRReviews(s.LinkedPR.Reviews)
		dst.LinkedPRReviewRequests = cloneReviewRequests(s.LinkedPR.ReviewRequests)
		dst.LinkedPRReviewThreadComments = cloneComments(s.LinkedPR.ThreadComments)
		dst.LinkedPRResolvedThreadCount = s.LinkedPR.ResolvedThreadCount
		dst.LinkedPRThreadsOmitted = s.LinkedPR.ThreadsOmitted
		dst.LinkedPRIsMergeQueueEnabled = s.LinkedPR.IsMergeQueueEnabled
		dst.LinkedPRIsInMergeQueue = s.LinkedPR.IsInMergeQueue
		dst.LinkedPRMergeQueueEntry = cloneMergeQueueEntry(s.LinkedPR.MergeQueueEntry)
	}
}

// cloneMergeQueueEntry returns an independent copy so the cached state and the
// caller's working item never share the pointer.
func cloneMergeQueueEntry(e *gh.MergeQueueEntry) *gh.MergeQueueEntry {
	if e == nil {
		return nil
	}
	c := *e
	return &c
}

// fabrikManagedLabelKey returns an order-independent canonical key of the
// fabrik-managed labels (fabrik: / stage: prefixes) in the slice — the labels
// that gate dispatch. Used by LightReconcile to detect gate-label drift between
// the cache and GitHub without false-positiving on the board query's label
// truncation (only these few labels are compared, and they never exceed the cap).
func fabrikManagedLabelKey(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	managed := make([]string, 0, len(labels))
	for _, l := range labels {
		if strings.HasPrefix(l, "fabrik:") || strings.HasPrefix(l, "stage:") {
			managed = append(managed, l)
		}
	}
	sort.Strings(managed)
	return strings.Join(managed, "\n")
}

func cloneStrings(s []string) []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

func cloneComments(s []gh.Comment) []gh.Comment {
	if s == nil {
		return nil
	}
	out := make([]gh.Comment, len(s))
	copy(out, s)
	return out
}

func cloneDependencies(s []gh.Dependency) []gh.Dependency {
	if s == nil {
		return nil
	}
	out := make([]gh.Dependency, len(s))
	copy(out, s)
	return out
}

func cloneReviewRequests(s []gh.ReviewRequest) []gh.ReviewRequest {
	if s == nil {
		return nil
	}
	out := make([]gh.ReviewRequest, len(s))
	copy(out, s)
	return out
}

func clonePRReviews(s []gh.PRReview) []gh.PRReview {
	if s == nil {
		return nil
	}
	out := make([]gh.PRReview, len(s))
	copy(out, s)
	return out
}
