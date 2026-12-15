package engine

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/handarbeit/fabrik/internal/itemstate"

	gh "github.com/handarbeit/fabrik/github"
)

// archiveEligibleAtCooldownReason is the itemstate.CooldownAt reason key used to
// cache the computed "archive eligible at" time (stage-complete label's
// FetchLabelAppliedAt timestamp + ArchiveAfter) for a Done item, so
// FetchLabelAppliedAt — a full issue-events REST page-through, not cheap — is
// called at most once per item per engine lifetime (twice across a restart),
// rather than once per poll for every item still waiting out its grace period.
const archiveEligibleAtCooldownReason = itemstate.ArchiveEligibleCooldown

// maxArchiveLabelFetchesPerPoll bounds how many FetchLabelAppliedAt calls
// (cache misses) settleArchiveDoneItems will issue within a single poll. Without
// a cap, the first poll after a restart — when the CooldownAt cache is empty —
// would fire one synchronous FetchLabelAppliedAt (a full issue-events REST
// page-through) per waiting Done item; on a bloated board (the exact scenario
// this feature targets) that's a burst of sequential REST calls blocking the
// poll loop, working against the API-cost goal this feature exists to serve.
// Items beyond the budget are simply left uncached and retried on the next
// poll — identical, safe fallback to the existing "FetchLabelAppliedAt returned
// zero" path, so this never causes early, stuck, or duplicate archival, only a
// spread-out one. Var, not const, so tests can lower it. See ADR-068.
var maxArchiveLabelFetchesPerPoll = 20

// settleArchiveDoneItems is the per-poll settle scan that archives board items
// once they have been visibly settled in the Done (cleanup) column for at least
// ArchiveAfter (default 168h = 1 week). It re-implements the deliberately-disabled
// archiveDoneCompleteItems (removed dead by #1025) with corrected timing: the
// original archived Done items immediately, so work appeared to vanish the
// moment it completed; this version anchors the grace period to the GitHub-side,
// restart-safe stage:<Done>:complete label-applied timestamp (FetchLabelAppliedAt),
// following the same idiom as the CI-wait, review-wait, and convergence-budget
// gates (engine/ci.go, engine/reviews.go, engine/merge_gate.go). See ADR-068.
//
// Sourced directly from board.Items, not deepFetchCandidates, for the same
// reason as settleClosedItemsToDone and the other settle scans: once a Done
// item's worktree is removed, it never passes itemMayNeedWork's dispatch guard
// and is never deep-fetched again (engine/item.go worktreeExistsForItem). Done
// items must stay cheap to skip (requirement 9 / ADR-021's housekeeping-mutation
// exemption test), so this scan never deep-fetches and never requires a durable
// marker beyond the CooldownAt cache described above.
//
// cleanupStage(e.cfg) resolves only the single lowest-Order CleanupWorktree
// stage (same helper settleClosedItemsToDone uses) — a board configured with a
// second cleanup-marked column would have items sitting there silently never
// evaluated for archival. This mirrors an existing, accepted assumption shared
// with settleClosedItemsToDone; Fabrik's stage config convention is a single
// terminal Done/cleanup stage.
func (e *Engine) settleArchiveDoneItems(board *gh.ProjectBoard) {
	if e.cfg.ArchiveDone == "off" {
		return
	}
	cleanup := cleanupStage(e.cfg)
	if cleanup == nil {
		return
	}
	completeLabel := fmt.Sprintf("stage:%s:complete", cleanup.Name)
	poll := &archivePoll{budget: maxArchiveLabelFetchesPerPoll, seen: map[string]struct{}{}}

	for _, item := range board.Items {
		if item.Status != cleanup.Name {
			continue
		}
		if !hasLabel(item.Labels, completeLabel) {
			continue
		}
		poll.seen[archiveKey(itemOwnerRepoString(item, e.defaultRepo()), item.Number)] = struct{}{}
		e.maybeArchiveDoneItem(board, item, completeLabel, poll)
	}
	e.archive.prune(poll.seen)
	if line := poll.summary(); line != "" {
		e.logf(0, "archive", "%s\n", line)
	}
}

// archiveKey is the key of the per-item archive memo and miss maps, the same
// repo-string/number pair archiveEligibleAt uses for the Store.
func archiveKey(repoStr string, number int) string { return fmt.Sprintf("%s#%d", repoStr, number) }

// archiveNotFoundBackoffCap bounds the doubling not-found backoff (#2673).
const archiveNotFoundBackoffCap = 6 * time.Hour

// archiveMiss is one item's not-found episode: how many reads came back without
// the completion label's applied time and when the next read may be made.
type archiveMiss struct {
	misses int
	next   time.Time
}

// archiveState is the archive scan's in-memory, engine-lifetime state (#2673,
// ADR 2673): a memo of every eligible-at time the scan found, independent of the
// itemstate Store (so an eviction of a Done item cannot cost a second read), and
// the per-item not-found backoff. Zero value usable; never persisted — one
// re-read per item after a restart is the accepted cost (ADR 068).
type archiveState struct {
	mu       sync.Mutex
	eligible map[string]time.Time
	miss     map[string]*archiveMiss
}

func (a *archiveState) memoised(key string) (time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.eligible[key]
	return at, ok
}

func (a *archiveState) remember(key string, at time.Time) (episodeMisses int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.eligible == nil {
		a.eligible = map[string]time.Time{}
	}
	a.eligible[key] = at
	if m := a.miss[key]; m != nil {
		episodeMisses = m.misses
		delete(a.miss, key)
	}
	return episodeMisses
}

// backedOff reports whether key is inside a not-found backoff at now.
func (a *archiveState) backedOff(key string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.miss[key]
	return m != nil && now.Before(m.next)
}

// recordMiss notes a zero (not found) read: the interval starts at base and
// doubles on every further miss up to archiveNotFoundBackoffCap. It returns the
// miss count and the interval just set.
func (a *archiveState) recordMiss(key string, now time.Time, base time.Duration) (int, time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.miss == nil {
		a.miss = map[string]*archiveMiss{}
	}
	m := a.miss[key]
	if m == nil {
		m = &archiveMiss{}
		a.miss[key] = m
	}
	m.misses++
	d := base
	for i := 1; i < m.misses && d < archiveNotFoundBackoffCap; i++ {
		d *= 2
	}
	if d > archiveNotFoundBackoffCap {
		d = archiveNotFoundBackoffCap
	}
	if d < base {
		d = base // a base above the cap is never shortened
	}
	m.next = now.Add(d)
	return m.misses, d
}

// holdFor sets a flat hold (a transport error: not evidence the item is
// unfindable, so no doubling and no episode).
func (a *archiveState) holdFor(key string, now time.Time, d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.miss == nil {
		a.miss = map[string]*archiveMiss{}
	}
	m := a.miss[key]
	if m == nil {
		m = &archiveMiss{}
		a.miss[key] = m
	}
	m.next = now.Add(d)
}

// prune drops state for items the scan did not see as Done+complete this poll:
// that ends their episodes and bounds memory.
func (a *archiveState) prune(seen map[string]struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k := range a.eligible {
		if _, ok := seen[k]; !ok {
			delete(a.eligible, k)
		}
	}
	for k := range a.miss {
		if _, ok := seen[k]; !ok {
			delete(a.miss, k)
		}
	}
}

// archivePoll is one poll's budget and counters for the summary line.
type archivePoll struct {
	budget int
	seen   map[string]struct{}

	cached, memo, fetched, found, zero, errs, backedOff, budgetSkipped, fallback int
}

// summary is the single per-poll line, empty in steady state (every item cached
// or memoised, nothing read, nothing backed off or skipped). It is the
// observable that tells an operator why the scan reads (#2673).
func (p *archivePoll) summary() string {
	if p.fetched == 0 && p.backedOff == 0 && p.budgetSkipped == 0 {
		return ""
	}
	return fmt.Sprintf("archive-done scan: %d done item(s): %d cached, %d from memo, %d fetched (%d found, %d not found, %d error), %d backed off, %d deferred by budget, %d from closedAt",
		len(p.seen), p.cached, p.memo, p.fetched, p.found, p.zero, p.errs, p.backedOff, p.budgetSkipped, p.fallback)
}

// maybeArchiveDoneItem evaluates and, if the grace period has elapsed, archives
// a single Done+complete item. The eligible-at time (label-applied-at +
// ArchiveAfter) is computed once via FetchLabelAppliedAt and cached in
// itemstate.CooldownAt and the engine memo; subsequent polls just compare
// time.Now() against the cached value until it expires, bounding the REST cost
// of the timing check. poll bounds the number of FetchLabelAppliedAt calls this
// poll will make across all items (see maxArchiveLabelFetchesPerPoll).
func (e *Engine) maybeArchiveDoneItem(board *gh.ProjectBoard, item gh.ProjectItem, completeLabel string, poll *archivePoll) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	repoStr := itemOwnerRepoString(item, e.defaultRepo())

	eligibleAt, cached := e.archiveEligibleAt(owner, repo, repoStr, item, completeLabel, poll)
	if !cached {
		return
	}
	if time.Now().Before(eligibleAt) {
		return
	}

	projectID, pidErr := e.writeProjectID(board)
	if pidErr != nil {
		return // deferred: project ID unknown (#2396); logged once per episode
	}
	e.logf(item.Number, "archive", "Done item settled since %s — archiving\n", completeLabel)
	if err := e.client.ArchiveProjectItem(projectID, item.ItemID); err != nil {
		e.logf(item.Number, "warn", "archive-done: could not archive item: %v — will retry next poll\n", err)
		return
	}
	if c := e.cache(); c != nil {
		c.RemoveItem(item.ItemID)
	}
	// No webhook echo registered: applyProjectsV2ItemDelta's "deleted"/"archived"
	// case (boardcache/delta.go) never calls matchEchoFn — only "edited" does. An
	// echo registered here would simply expire unmatched, and enough concurrent
	// archivals would trip the echo-miss observer's (webhookManager.noteEchoMisses) WebhookStreamUnhealthy threshold for no
	// reason. The RemoveItem write-through above already gives cache coherence
	// immediately; there is nothing for an echo to protect. Mirrors the identical
	// no-echo rationale for issue-close in engine/no_work_needed_settle.go.
}

// archiveEligibleAt returns the cached or freshly-fetched "archive eligible at"
// time for item, and whether one is available yet. Order (#2673, ADR 2673):
// the Store's CooldownAt entry, then the engine memo (re-seeding the Store), then
// the item's not-found backoff, then the per-poll budget, then one
// FetchLabelAppliedAt. A zero result (label-applied timestamp not found —
// FetchLabelAppliedAt's deliberate fail-open contract) is never cached or
// archived on; it starts a bounded, doubling backoff (at least
// githubRecheckInterval, capped at 6h) and one log line per episode, so it is
// not re-read every poll. A transport error holds the item for
// githubRecheckInterval without doubling.
func (e *Engine) archiveEligibleAt(owner, repo, repoStr string, item gh.ProjectItem, completeLabel string, poll *archivePoll) (time.Time, bool) {
	key := archiveKey(repoStr, item.Number)
	if snap, err := e.store.Get(repoStr, item.Number); err == nil {
		if at := snap.CooldownAt(archiveEligibleAtCooldownReason); !at.IsZero() {
			poll.cached++
			return at, true
		}
	}

	if !e.archiveMemoOff.Load() {
		if at, ok := e.archive.memoised(key); ok {
			e.store.Apply(itemstate.CooldownRecorded{
				Repo:   repoStr,
				Number: item.Number,
				Reason: archiveEligibleAtCooldownReason,
				Until:  at,
			})
			poll.memo++
			return at, true
		}
	}

	now := e.now()
	if !e.archiveBackoffOff.Load() && e.archive.backedOff(key, now) {
		poll.backedOff++
		return time.Time{}, false
	}

	if poll.budget <= 0 {
		// Budget exhausted for this poll — retry next poll rather than blocking
		// the poll loop with an unbounded burst of REST calls.
		poll.budgetSkipped++
		return time.Time{}, false
	}
	poll.budget--
	poll.fetched++

	appliedAt, err := e.labelTimeClient(readerArchiveDone).FetchLabelAppliedAt(owner, repo, item.Number, completeLabel)
	if err != nil {
		poll.errs++
		// Two triggers share one fallback: the issue-events endpoint refusing a
		// history over 10,000 events (#2677) and a truncated history the
		// consistency check could not settle (#2679, ADR 2679). Both mean the
		// label time can never be read for this item.
		cause := ""
		switch {
		case errors.Is(err, gh.ErrEventHistoryTooLarge):
			cause = "event history too large"
		case errors.Is(err, gh.ErrLabelTimeUnknown):
			cause = "label time unknown (event history truncated)"
		}
		if cause != "" && !e.archiveClosedAtFallbackOff.Load() {
			if at, ok := e.archiveClosedAtFallback(owner, repo, repoStr, item, key, cause); ok {
				poll.fallback++
				return at, true
			}
		}
		e.logf(item.Number, "warn", "archive-done: could not fetch %s label timestamp: %v\n", completeLabel, err)
		if !e.archiveBackoffOff.Load() {
			e.archive.holdFor(key, now, e.githubRecheckInterval())
		}
		return time.Time{}, false
	}
	if appliedAt.IsZero() {
		// Not found — never cached (a bogus eligible-at would archive early) and
		// never archived on; back off instead of re-reading every poll.
		poll.zero++
		if !e.archiveBackoffOff.Load() {
			misses, d := e.archive.recordMiss(key, now, e.githubRecheckInterval())
			if misses == 1 {
				e.logf(item.Number, "archive", "archive-done: %s label time not found for %s — backing off (next read in %s, growing to at most %s)\n",
					completeLabel, key, d, archiveNotFoundBackoffCap)
			}
		}
		return time.Time{}, false
	}
	poll.found++

	eligibleAt := appliedAt.Add(e.cfg.ArchiveAfter)
	e.store.Apply(itemstate.CooldownRecorded{
		Repo:   repoStr,
		Number: item.Number,
		Reason: archiveEligibleAtCooldownReason,
		Until:  eligibleAt,
	})
	if misses := e.archive.remember(key, eligibleAt); misses > 0 {
		e.logf(item.Number, "archive", "archive-done: %s label time found for %s after %d miss(es)\n", completeLabel, key, misses)
	}
	return eligibleAt, true
}

// archiveClosedAtFallback anchors the archive grace period on the issue's closed
// time when its event history is too large for the label-time read (#2677, ADR
// 2677; extended to ErrLabelTimeUnknown by #2679, ADR 2679). Called only after
// FetchLabelAppliedAt returned one of those errors; cause names which.
// It requires the board to show the item closed (so an open item costs no read)
// and a live FetchIssue to confirm State == "closed" with a non-zero closed_at;
// anything else returns false and the caller keeps today's hold. The result is
// cached in the Store and memo exactly like a found label time, so the issue is
// read at most once and the log line appears once per engine lifetime.
func (e *Engine) archiveClosedAtFallback(owner, repo, repoStr string, item gh.ProjectItem, key, cause string) (time.Time, bool) {
	if !item.IsClosed {
		return time.Time{}, false
	}
	issue, err := e.scopedClientNamed(readerArchiveDone).FetchIssue(owner, repo, item.Number)
	if err != nil {
		e.logf(item.Number, "warn", "archive-done: could not read closedAt for %s: %v\n", key, err)
		return time.Time{}, false
	}
	if issue == nil || issue.State != "closed" || issue.ClosedAt.IsZero() {
		return time.Time{}, false
	}
	e.logf(item.Number, "archive", "archive-done: event history unreadable for %s — using closedAt %s (%s)\n", key, issue.ClosedAt.UTC().Format(time.RFC3339), cause)

	eligibleAt := issue.ClosedAt.Add(e.cfg.ArchiveAfter)
	e.store.Apply(itemstate.CooldownRecorded{
		Repo:   repoStr,
		Number: item.Number,
		Reason: archiveEligibleAtCooldownReason,
		Until:  eligibleAt,
	})
	e.archive.remember(key, eligibleAt)
	return eligibleAt, true
}
