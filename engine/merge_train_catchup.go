package engine

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/channelevents"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

// Singleton catch-up (#2044, ADR-2044).
//
// A merge-train batch of exactly one member whose own branch is BEHIND the pinned base
// cannot take the singleton fast path (ADR-1644 requires the pinned base to be an
// ancestor of the member's head). Before this feature it built a trial branch, opened a
// draft integration PR and ran 10-25 minutes of CI on it — then discarded the trial and
// left the member's branch as stale as before. trySingletonCatchUp instead merges the
// pinned base SHA into the member's OWN branch (a merge commit — no rebase, no force
// push), pushes it, waits for the member PR's own CI on the new head and lands the member
// through the existing fast path. Anything it cannot do safely falls back to today's
// trial, uncharged.

const (
	// defaultCatchUpNoCIDwell is how long a pushed catch-up head may show zero check
	// runs before the engine concludes CI is not running on it and falls back to the
	// trial. The fast path rejects zero check runs anyway, so this only bounds a wasted
	// wait; a repo whose CI does not trigger on the catch-up push costs this dwell once.
	defaultCatchUpNoCIDwell = 10 * time.Minute
	// defaultCatchUpHeadSyncDwell is how long GitHub may take to report the pushed commit
	// as the PR head before the engine stops waiting for it.
	defaultCatchUpHeadSyncDwell = 3 * time.Minute

	// catchUpEditingLabel mirrors comments.go's literal: a comment-processing session
	// brackets its work with it, so its presence means the member's worktree is in use.
	catchUpEditingLabel = "fabrik:editing"
)

// catchUpTiming holds the dwells above so a test can shrink them. A zero field means
// "use the default".
type catchUpTiming struct {
	noCIDwell     time.Duration
	headSyncDwell time.Duration
}

func (e *Engine) catchUpTimingOrDefault() catchUpTiming {
	t := e.trainCatchUp.timing
	if t.noCIDwell <= 0 {
		t.noCIDwell = defaultCatchUpNoCIDwell
	}
	if t.headSyncDwell <= 0 {
		t.headSyncDwell = defaultCatchUpHeadSyncDwell
	}
	return t
}

// SetCatchUpTimingForTest overrides the catch-up CI-wait dwells. Test-only.
func (e *Engine) SetCatchUpTimingForTest(noCIDwell, headSyncDwell time.Duration) {
	e.trainCatchUp.timing = catchUpTiming{noCIDwell: noCIDwell, headSyncDwell: headSyncDwell}
}

// catchUpState is the Engine's catch-up bookkeeping.
type catchUpState struct {
	mu sync.Mutex
	// attempts counts catch-up pushes per (trainKey, issue) since the member last landed
	// or was ejected. In-memory only: a restart merely allows another bounded set of
	// attempts. It bounds a member on a very busy base — each attempt is a push, a CI run
	// and a review — and past effectiveMaxTrainRebaseCycles the trial path takes over.
	attempts map[string]int
	timing   catchUpTiming
	// markers caches the catch-up marker lookup per (PR, live head), so the gates'
	// recognition read (catchUpFeedbackFilterFor) is not repeated on every poll for a
	// head a review bot has already reviewed. See catchUpMarkerCache.
	markers map[string]catchUpMarkerEntry
	// policy remembers, per repo ("owner/repo"), that catch-up pushes are rejected by
	// repo policy, so singletons there skip the catch-up until the memo expires (#2065,
	// ADR-2065). In-memory only: a restart re-probes.
	policy map[string]catchUpPolicyMemo
	// pushing counts catch-ups between "about to push" and "marker posted", per PR
	// (catchUpPRKey). The head moves at the push and the marker follows it, so in that
	// window a live head has no marker yet; the SHA-invalidation scan (#2158) defers on
	// it rather than reading the unmarked head as external. In-memory only.
	pushing map[string]int
	// deferrals counts, per (trainKey, issue), consecutive formations in which the git half
	// deferred the member because its own worktree was busy (#2615, ADR 2615). In memory only:
	// a restart can lengthen the wait by at most catchUpBusyBound formations, never shorten it.
	deferrals map[string]*catchUpDeferral

	boundDisabled      atomic.Bool // test seam: neutralises the bounded deferral (#2615 R3)
	cooldownDisabled   atomic.Bool // test seam: neutralises the re-poll cooldown of a counted deferral (#2615 R3)
	visibilityDisabled atomic.Bool // test seam: neutralises the partition idle_reason naming (#2615 R4)
}

// catchUpDeferral is one member's run of worktree-busy deferrals.
type catchUpDeferral struct {
	trainKey string
	issue    int
	count    int
	reason   string
	last     time.Time
	// operation marks a record made by a rebase, merge or cherry-pick really in progress
	// (#2615 R4): visible in idle_reason, never counted toward the bound (FR-007).
	operation bool
}

// catchUpBusyBound is how many consecutive worktree-busy deferrals (with no worker in
// flight) a Queued member gets before the train stops waiting and moves it off Queued
// (#2615, ADR 2615). Two, because the first can be a worker that exited a moment ago; a
// leftover that survives two formations is not going to clear itself.
const catchUpBusyBound = 2

// catchUpDeferralGap is how long a deferral may be followed by silence before the run is
// no longer "consecutive": the member left the train for a while and came back. A counted
// deferral records catchUpDeferredCooldownReason, so the poll comes back within about half a
// poll interval; the gap is deliberately wider than the longest idle cadence (webhookIdleCap,
// 60 min, for a webhook-healthy board) so that, even when that cap is skipped (GraphQL
// rate-limit backoff), a run is not silently restarted between two deferrals (#2615 R3).
func (e *Engine) catchUpDeferralGap() time.Duration {
	gap := webhookIdleCap + 10*time.Minute
	if p := 12 * time.Duration(e.cfg.PollSeconds) * time.Second; p > gap {
		gap = p
	}
	return gap
}

// catchUpDeferredCooldownReason is the short admission cooldown a counted worktree-busy
// deferral records on its member (#2615 R3). A deferral ends the run and writes nothing
// else, so on a quiet, webhook-healthy board the idle backoff (about 10 x poll + poll)
// would space two deferrals further apart than the run's gap and the count would never
// reach catchUpBusyBound. The cooldown makes PollWithBackoff cap the idle interval at its
// due (the earliestShortCooldown rule), so the next formation, and with it the bound,
// arrives within about half a poll interval. A Queued member is never dispatched
// individually, so the entry holds nothing back; it is simply expired by the next poll.
const catchUpDeferredCooldownReason = "catch-up-deferred"

// recordCatchUpDeferralCooldown keeps the poll coming back while a member's counted
// deferral run is open.
func (e *Engine) recordCatchUpDeferralCooldown(item gh.ProjectItem) {
	if e.trainCatchUp.cooldownDisabled.Load() {
		return
	}
	d := e.mergeGateRecheckInterval()
	e.store.Apply(itemstate.CooldownRecorded{
		Repo:   itemOwnerRepoString(item, e.defaultRepo()),
		Number: item.Number,
		Reason: catchUpDeferredCooldownReason,
		Until:  e.now().Add(d),
	})
	// The deferral is recorded by a worker goroutine after the poll that dispatched it
	// has already chosen its next interval, and a train worker's exit wakes nothing, so
	// the cooldown alone would only shorten the sleep after the one that follows. Wake
	// the poll loop at the due (a dropped wake under rate-limit backoff falls back to
	// the cooldown cap and the wide gap).
	if e.wakeCh != nil {
		time.AfterFunc(d+time.Second, func() { e.requestWake(wakeReasonCatchUp) })
	}
}

// noteCatchUpDeferral records one worktree-busy deferral of the member and returns the
// length of the consecutive run including this one.
func (e *Engine) noteCatchUpDeferral(trainKey string, issue int, reason string) int {
	now := e.now()
	e.trainCatchUp.mu.Lock()
	defer e.trainCatchUp.mu.Unlock()
	if e.trainCatchUp.deferrals == nil {
		e.trainCatchUp.deferrals = make(map[string]*catchUpDeferral)
	}
	k := catchUpKey(trainKey, issue)
	d := e.trainCatchUp.deferrals[k]
	if d == nil || d.operation || now.Sub(d.last) > e.catchUpDeferralGap() {
		d = &catchUpDeferral{trainKey: trainKey, issue: issue}
		e.trainCatchUp.deferrals[k] = d
	}
	d.count++
	d.reason = reason
	d.last = now
	return d.count
}

// noteCatchUpOperationDeferral records, for the partition's idle_reason only, that the
// member's worktree has a rebase, merge or cherry-pick really in progress (#2615 R4). It
// never counts toward the bound: a real operation waits for a human (FR-007), but the
// human is told which member and why instead of reading `unknown`.
func (e *Engine) noteCatchUpOperationDeferral(trainKey string, issue int, reason string) {
	now := e.now()
	e.trainCatchUp.mu.Lock()
	defer e.trainCatchUp.mu.Unlock()
	if e.trainCatchUp.deferrals == nil {
		e.trainCatchUp.deferrals = make(map[string]*catchUpDeferral)
	}
	e.trainCatchUp.deferrals[catchUpKey(trainKey, issue)] = &catchUpDeferral{
		trainKey: trainKey, issue: issue, reason: reason, last: now, operation: true,
	}
}

// clearCatchUpDeferral ends the member's run of deferrals (progress, a different kind of
// deferral, a worker or editing label seen, the member left Queued).
func (e *Engine) clearCatchUpDeferral(trainKey string, issue int) {
	e.trainCatchUp.mu.Lock()
	defer e.trainCatchUp.mu.Unlock()
	delete(e.trainCatchUp.deferrals, catchUpKey(trainKey, issue))
}

// catchUpDeferralPeek is the non-mutating read the health path uses (#2615 R4, like
// infraCooldownPeek): the lowest-numbered member of the partition that is currently
// deferred as busy, accepted only when inPartition says it is still queued there, with
// its reason. A run older than the gap is not reported.
func (e *Engine) catchUpDeferralPeek(trainKey string, inPartition func(issue int) bool) (issue int, reason string, ok bool) {
	if e.trainCatchUp.visibilityDisabled.Load() {
		return 0, "", false
	}
	now := e.now()
	e.trainCatchUp.mu.Lock()
	defer e.trainCatchUp.mu.Unlock()
	for _, d := range e.trainCatchUp.deferrals {
		// An operation record is not refreshed by a poll cadence of its own (it waits for
		// a human), so it does not age out: the next formation clears or replaces it.
		if d.trainKey != trainKey || (!d.operation && now.Sub(d.last) > e.catchUpDeferralGap()) || !inPartition(d.issue) {
			continue
		}
		if !ok || d.issue < issue {
			issue, reason, ok = d.issue, d.reason, true
		}
	}
	return issue, reason, ok
}

// SetCatchUpDeferralCooldownDisabledForTest neutralises the re-poll cooldown a counted
// deferral records (#2615 R3).
func (e *Engine) SetCatchUpDeferralCooldownDisabledForTest(disabled bool) {
	e.trainCatchUp.cooldownDisabled.Store(disabled)
}

// SetCatchUpBusyBoundDisabledForTest neutralises the bounded deferral (#2615 R3).
func (e *Engine) SetCatchUpBusyBoundDisabledForTest(disabled bool) {
	e.trainCatchUp.boundDisabled.Store(disabled)
}

// SetCatchUpDeferralVisibilityDisabledForTest neutralises the partition idle_reason naming
// of a deferred member (#2615 R4).
func (e *Engine) SetCatchUpDeferralVisibilityDisabledForTest(disabled bool) {
	e.trainCatchUp.visibilityDisabled.Store(disabled)
}

// catchUpStuckFragment is the stable prose the bounded-deferral comment starts with
// (hasPauseComment dedup).
const catchUpStuckFragment = "Catching this branch up with the merge-train base was deferred"

// resolveStuckCatchUp is R3: the member has been deferred as busy catchUpBusyBound times
// in a row with nothing working on it. It re-checks that no worker is in flight, reroutes
// the member off Queued (uncharged), says why in one comment and pauses it with the reason
// named. It returns false — writing nothing — when the member is not eligible or the
// reroute failed; the caller then defers as before and the next formation retries.
func (e *Engine) resolveStuckCatchUp(state *mergeTrainWorkerState, p trialParams, m trainMember, reason string, count int) bool {
	if snap, ok := e.store.Peek(p.owner+"/"+p.repo, m.item.Number); ok {
		if w := snap.Worker(); w != nil && !isWorkerStale(w, e.workerStaleTimeout()) {
			return false
		}
	}
	if !e.rerouteQueuedMemberOffHolding(state.projectID, m.item) {
		e.logf(m.item.Number, "merge-train", "singleton catch-up: #%d deferred %d times (%s) but could not be rerouted off Queued — will retry on the next formation\n", m.item.Number, count, reason)
		return false
	}
	targetName := "the preceding stage"
	if target := stageBeforeHolding(e.cfg, holdingStage(e.cfg)); target != nil {
		targetName = target.Name
	}
	e.logf(m.item.Number, "merge-train", "singleton catch-up: #%d deferred %d times in a row (%s) with no worker on it — rerouted to %s and pausing, nothing charged\n", m.item.Number, count, reason, targetName)
	if !hasPauseComment(m.item, catchUpStuckFragment) {
		msg := fmt.Sprintf("🏭 **Fabrik — merge-train catch-up stopped**\n\n"+
			"%s on %d formations in a row because its worktree is busy (%s), and nothing is working on it. "+
			"Fabrik will not keep waiting for ever, so #%d was moved back to %s and paused. Nothing was charged against it.\n\n"+
			"To resume, clear what the worktree is holding (for example commit or remove the files `git status` lists, or finish or abort the rebase) and comment on this issue.",
			catchUpStuckFragment, count, reason, m.item.Number, targetName)
		if _, err := e.scopedClientNamed("merge-train").AddComment(p.owner, p.repo, m.item.Number, msg); err != nil {
			e.logf(m.item.Number, "merge-train", "warn: could not post the catch-up stopped comment: %v\n", err)
		}
	}
	e.pauseMergeTrainMember(p.owner, p.repo, m.item.Number, pauseCauseOther)
	e.setStatusLine(m.item, statusLinePaused("catch-up worktree busy"))
	p.episode.noteAbandoned(fmt.Sprintf("catch-up of #%d stopped after %d busy deferrals (%s); paused", m.item.Number, count, reason))
	e.clearCatchUpDeferral(p.trainKey, m.item.Number)
	return true
}

func catchUpPRKey(owner, repo string, pr int) string { return fmt.Sprintf("%s/%s#%d", owner, repo, pr) }

// beginCatchUpPush marks a catch-up of the PR as in flight and returns the idempotent
// function that clears it. The caller must clear it once the marker is posted (or the
// attempt is abandoned), never while waiting on CI.
func (e *Engine) beginCatchUpPush(owner, repo string, pr int) (end func()) {
	key := catchUpPRKey(owner, repo, pr)
	e.trainCatchUp.mu.Lock()
	if e.trainCatchUp.pushing == nil {
		e.trainCatchUp.pushing = make(map[string]int)
	}
	e.trainCatchUp.pushing[key]++
	e.trainCatchUp.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			e.trainCatchUp.mu.Lock()
			defer e.trainCatchUp.mu.Unlock()
			if e.trainCatchUp.pushing[key] <= 1 {
				delete(e.trainCatchUp.pushing, key)
			} else {
				e.trainCatchUp.pushing[key]--
			}
		})
	}
}

// catchUpPushInFlight reports whether a catch-up of the PR is between its push and its
// marker post.
func (e *Engine) catchUpPushInFlight(owner, repo string, pr int) bool {
	e.trainCatchUp.mu.Lock()
	defer e.trainCatchUp.mu.Unlock()
	return e.trainCatchUp.pushing[catchUpPRKey(owner, repo, pr)] > 0
}

func catchUpKey(trainKey string, issue int) string { return fmt.Sprintf("%s#%d", trainKey, issue) }

func (e *Engine) catchUpAttemptCount(trainKey string, issue int) int {
	e.trainCatchUp.mu.Lock()
	defer e.trainCatchUp.mu.Unlock()
	return e.trainCatchUp.attempts[catchUpKey(trainKey, issue)]
}

func (e *Engine) recordCatchUpAttempt(trainKey string, issue int) {
	e.trainCatchUp.mu.Lock()
	defer e.trainCatchUp.mu.Unlock()
	if e.trainCatchUp.attempts == nil {
		e.trainCatchUp.attempts = make(map[string]int)
	}
	e.trainCatchUp.attempts[catchUpKey(trainKey, issue)]++
}

func (e *Engine) resetCatchUpAttempts(trainKey string, issue int) {
	e.trainCatchUp.mu.Lock()
	defer e.trainCatchUp.mu.Unlock()
	delete(e.trainCatchUp.attempts, catchUpKey(trainKey, issue))
	delete(e.trainCatchUp.deferrals, catchUpKey(trainKey, issue))
}

// catchUpGitKind classifies what the git half of a catch-up produced.
type catchUpGitKind int

const (
	// catchUpPushed: the catch-up commit was created and pushed.
	catchUpPushed catchUpGitKind = iota
	// catchUpDefer: the member is not ours to touch right now (busy worktree, moved
	// remote, a stage session, or the Claude usage-limit hold). It stays Queued,
	// nothing is charged and no trial is built this poll.
	catchUpDefer
	// catchUpFallback: the catch-up cannot be done safely or was refused (push rejected,
	// local branch carries unpushed work, unexpected merge shape, git error). The caller
	// builds today's trial, uncharged. A push the repo's rules positively rejected also
	// carries policyReason, which makes the caller remember the repo (#2065).
	catchUpFallback
	// catchUpConflict: the base conflicts with the member's branch and the conflict could
	// not be resolved. The member is ejected exactly as a trial would eject it.
	catchUpConflict
)

// catchUpGitOutcome is the result of the git half of a catch-up.
type catchUpGitOutcome struct {
	kind    catchUpGitKind
	newHead string // the pushed merge commit (catchUpPushed)
	pure    bool   // true: only base commits were brought in — no conflict-resolution edits
	reason  string // log text for defer/fallback; the ejection reason for catchUpConflict
	// policyReason, set only on a catchUpFallback, is the one-line rejection text GitHub
	// returned for a push positively identified as repo policy (classifyCatchUpPushRejection).
	// Empty for every other fallback, which sets no memo.
	policyReason string
	// worktreeBusy, set only on a catchUpDefer, marks a deferral whose cause is the member's
	// own worktree and not an operation in progress (PrepareCatchUp's CatchUpBusyError.Worktree
	// without .Operation): the only kind that counts toward the bounded deferral (#2615). A
	// moved remote, a rebase/merge really in progress, the usage-limit hold and the
	// post-merge ownership re-check leave it false.
	worktreeBusy bool
	// operation, set only on a catchUpDefer, marks a deferral caused by a rebase, merge or
	// cherry-pick really in progress: visible in idle_reason, never counted (#2615).
	operation bool
}

// catchUpBusyReason reports why the member's branch is not ours to push to right now, or
// "" when it is. R4: a stage session in flight, a live fabrik:editing label (read live —
// never the batch snapshot — because a comment-processing session sets it between polls)
// or an unreadable label set all defer. The dirty-worktree half lives in
// WorktreeManager.PrepareCatchUp.
func (e *Engine) catchUpBusyReason(p trialParams, m trainMember) string {
	repoStr := p.owner + "/" + p.repo
	if snap, ok := e.store.Peek(repoStr, m.item.Number); ok {
		if w := snap.Worker(); w != nil && !isWorkerStale(w, e.workerStaleTimeout()) {
			return "a stage session is in flight on the member"
		}
	}
	// live-read-audited: singleton catch-up ownership check on a batch member (ADR 2044)
	labels, err := e.scopedClientNamed("merge-train").FetchLabels(p.owner, p.repo, m.item.Number)
	if err != nil {
		return fmt.Sprintf("could not read the member's labels: %v", err)
	}
	if hasLabel(labels, catchUpEditingLabel) {
		return "the member carries " + catchUpEditingLabel
	}
	return ""
}

// trySingletonCatchUp is runMergeTrainWorker's step between a declined fast path and the
// trial for a length-1 batch (#2044). It returns (member, true) when the disposition for
// this poll is decided (landed, deferred, ejected, or a landing attempt that must not
// fall through), and (member, false) when the caller should build the trial — with the
// returned member, whose headSHA is the catch-up commit when one was pushed.
func (e *Engine) trySingletonCatchUp(ctx context.Context, state *mergeTrainWorkerState, p trialParams, m trainMember) (trainMember, bool) {
	if !e.singletonCatchUpEnabled() {
		return m, false
	}
	// The trainValidateFn unit-test seam runs no real git; catch-up is skipped there
	// unless a test injects its own git half.
	if e.trainValidateFn != nil && e.trainCatchUpGitFn == nil {
		return m, false
	}
	if p.baseSHA == "" {
		return m, false
	}
	// A repo that rejected a recent catch-up push by policy: skip the attempt entirely — no
	// GitHub call, worktree, merge or push — and take the trial path. Silent by design: the
	// operator was told once when the memo was set (#2065).
	if e.catchUpPolicyBackoff(p.repoKey()) {
		return m, false
	}
	behind, err := e.scopedClientNamed("merge-train").FetchCommitsBehind(p.owner, p.repo, p.baseSHA, m.headSHA)
	if err != nil {
		e.logf(m.item.Number, "merge-train", "singleton catch-up: could not confirm #%d is behind the pinned base: %v — building trial\n", m.item.Number, err)
		return m, false
	}
	if behind <= 0 {
		return m, false
	}
	if n, cap := e.catchUpAttemptCount(p.trainKey, m.item.Number), e.effectiveMaxTrainRebaseCycles(); n >= cap {
		e.logf(m.item.Number, "merge-train", "singleton catch-up: #%d has been caught up %d time(s) without landing (cap %d) — building trial\n", m.item.Number, n, cap)
		return m, false
	}
	if why := e.catchUpBusyReason(p, m); why != "" {
		// A worker, fabrik:editing or unreadable labels: real activity (or doubt), not a
		// leftover — the run of worktree-busy deferrals starts over (#2615 FR-007).
		e.clearCatchUpDeferral(p.trainKey, m.item.Number)
		e.logf(m.item.Number, "merge-train", "singleton catch-up: deferring #%d — %s; leaving it in Queued, nothing charged\n", m.item.Number, why)
		p.episode.noteAbandoned(fmt.Sprintf("catch-up of #%d deferred: %s", m.item.Number, why))
		return m, true
	}

	e.logf(m.item.Number, "merge-train", "singleton catch-up: #%d is %d commit(s) behind pinned base %s — merging the base into its own branch\n", m.item.Number, behind, p.baseSHA)
	// In flight from before the push until the marker is posted: the head moves at the
	// push, and the SHA-invalidation scan must not read it as external in between (#2158).
	endPush := e.beginCatchUpPush(p.owner, p.repo, m.prNum)
	defer endPush()
	var out catchUpGitOutcome
	if e.trainCatchUpGitFn != nil {
		out = e.trainCatchUpGitFn(ctx, p, m)
	} else {
		out = e.runCatchUpGit(ctx, p, m)
	}
	if out.kind != catchUpDefer || (!out.worktreeBusy && !out.operation) {
		e.clearCatchUpDeferral(p.trainKey, m.item.Number)
	}
	switch out.kind {
	case catchUpDefer:
		if out.operation {
			e.noteCatchUpOperationDeferral(p.trainKey, m.item.Number, strings.TrimPrefix(out.reason, ErrCatchUpBusy.Error()+": "))
		}
		if out.worktreeBusy {
			n := e.noteCatchUpDeferral(p.trainKey, m.item.Number, strings.TrimPrefix(out.reason, ErrCatchUpBusy.Error()+": "))
			if n >= catchUpBusyBound && !e.trainCatchUp.boundDisabled.Load() &&
				e.resolveStuckCatchUp(state, p, m, strings.TrimPrefix(out.reason, ErrCatchUpBusy.Error()+": "), n) {
				return m, true
			}
			e.recordCatchUpDeferralCooldown(m.item)
		}
		e.logf(m.item.Number, "merge-train", "singleton catch-up: deferring #%d — %s; leaving it in Queued, nothing charged\n", m.item.Number, out.reason)
		p.episode.noteAbandoned(fmt.Sprintf("catch-up of #%d deferred: %s", m.item.Number, out.reason))
		return m, true
	case catchUpFallback:
		e.logf(m.item.Number, "merge-train", "singleton catch-up not done for #%d: %s — building trial\n", m.item.Number, out.reason)
		if out.policyReason != "" && e.recordCatchUpPolicyRejection(p.repoKey(), out.policyReason) {
			e.logf(m.item.Number, "merge-train", "singleton catch-up: %s rejects catch-up pushes by repository policy (%s) — skipping the catch-up on this repo for %s (singletons build a trial instead); set singleton_catch_up: off (--singleton-catch-up / FABRIK_SINGLETON_CATCH_UP) to stop probing permanently\n", p.repoKey(), out.policyReason, catchUpPolicyMemoTTL)
		}
		return m, false
	case catchUpConflict:
		e.logf(m.item.Number, "merge-train", "singleton catch-up: cannot resolve the conflict between pinned base %s and #%d — ejecting\n", p.baseSHA, m.item.Number)
		e.ejectMemberAtHead(p.owner, p.repo, m.item, m.headSHA, out.reason, nil, nil, true)
		e.noteTrainEjected(p.episode, p.repoKey(), m.item.Number, "unresolvable catch-up conflict", false)
		e.resetCatchUpAttempts(p.trainKey, m.item.Number)
		return m, true
	}

	// Pushed.
	e.recordCatchUpAttempt(p.trainKey, m.item.Number)
	caughtUp := m
	caughtUp.headSHA = out.newHead
	caughtUp.caughtUpFrom = p.baseSHA
	e.postCatchUpMarker(p, caughtUp, m.headSHA, out.pure)
	endPush()

	// The CI being waited on is the member's own PR's (not a trial PR), so the line
	// names that PR.
	e.noteTrainPhase(p.episode, p.repoKey(), []trainMember{caughtUp}, phaseCatchingUp(caughtUp.prNum))
	verdict, diag := e.waitMemberCI(ctx, state, p, caughtUp)
	switch verdict {
	case memberCIGreen:
		// Re-enter the existing fast path, whose eligibility checks (live head ==
		// caughtUp.headSHA — R5's TOCTOU check — pinned base an ancestor, mergeable,
		// non-zero green and complete CI) are the landing gate, unmodified.
		if remaining, ejected := e.applyPendingReviewEjectsEp(p.episode, state, state.projectID, p.repoKey(), []trainMember{caughtUp}); ejected > 0 || len(remaining) == 0 {
			return caughtUp, true
		}
		if e.trySingletonFastPath(ctx, state, p, caughtUp) {
			return caughtUp, true
		}
		e.logf(m.item.Number, "merge-train", "singleton catch-up: #%d is green on its caught-up head but the fast path declined — building trial\n", m.item.Number)
		return caughtUp, false
	case memberCIRed:
		p.episode.noteAbandoned(fmt.Sprintf("#%d is red after catch-up (paused)", caughtUp.item.Number))
		e.noteTrainEjected(p.episode, p.repoKey(), caughtUp.item.Number, "red after catch-up", false)
		e.ejectRedCatchUpSingleton(state.projectID, p, caughtUp, diag)
		e.resetCatchUpAttempts(p.trainKey, m.item.Number)
		return caughtUp, true
	case memberCINoCI:
		e.logf(m.item.Number, "merge-train", "singleton catch-up: CI did not start on the caught-up head %s of #%d — building trial\n", caughtUp.headSHA, m.item.Number)
		return caughtUp, false
	case memberCINotPassed:
		// #2296: cancelled/stale after the one re-run — not red. Fall through to the
		// trial, uncharged; never the red-singleton ejection.
		e.logf(m.item.Number, "merge-train", "singleton catch-up: #%d has no passing CI result on its caught-up head %s — building trial\n", m.item.Number, caughtUp.headSHA)
		return caughtUp, false
	default: // memberCIPending, memberCIMoved, memberCIEjected
		// Decided for this poll: the member stays Queued (or was already ejected) and the
		// next poll re-evaluates it. Nothing is charged.
		if verdict != memberCIEjected {
			p.episode.noteAbandoned(fmt.Sprintf("catch-up of #%d did not finish (CI pending or head moved; left in Queued)", caughtUp.item.Number))
			e.noteTrainPhase(p.episode, p.repoKey(), []trainMember{caughtUp}, phaseReleased())
		} else {
			p.episode.noteAbandoned(fmt.Sprintf("#%d left the train during catch-up", caughtUp.item.Number))
		}
		return caughtUp, true
	}
}

// runCatchUpGit is the real git half of a catch-up: ready the member's own worktree,
// merge the pinned base into it, resolve conflicts on the trial's path, stamp the audit
// trailer and push. Every failure path restores the worktree to the member's head so a
// later poll finds it clean and equal to the remote.
func (e *Engine) runCatchUpGit(ctx context.Context, p trialParams, m trainMember) catchUpGitOutcome {
	n := m.item.Number
	wtDir, err := p.wm.PrepareCatchUp(n, p.baseBranch, m.headSHA)
	switch {
	case errors.Is(err, ErrCatchUpBusy):
		var busy *CatchUpBusyError
		return catchUpGitOutcome{kind: catchUpDefer, reason: err.Error(), worktreeBusy: errors.As(err, &busy) && busy.Worktree && !busy.Operation, operation: errors.As(err, &busy) && busy.Operation}
	case err != nil:
		return catchUpGitOutcome{kind: catchUpFallback, reason: err.Error()}
	}

	restore := func() {
		for _, args := range [][]string{{"merge", "--abort"}, {"reset", "--hard", m.headSHA}, {"clean", "-fd"}} {
			if out, rerr := gitOutputIn(wtDir, args...); rerr != nil && args[0] != "merge" {
				e.logf(n, "merge-train", "warn: catch-up restore step %v failed: %s\n", args, out)
			}
		}
	}

	mergeMsg := fmt.Sprintf("chore(merge-train): catch up #%d with %s", n, shortSHA(p.baseSHA))
	mergeOut, mergeErr := gitCombined(wtDir, "merge", "--no-ff", "-m", mergeMsg, p.baseSHA)
	pure := mergeErr == nil
	if mergeErr != nil {
		e.logf(n, "merge-train", "catch-up merge conflict for #%d: %s — resolving\n", n, strings.TrimSpace(mergeOut))
		opts := InvokeOptions{BaseBranch: p.baseBranch, MaxTurnsOverride: p.maxTurnsOverride, FabrikRoot: e.fabrikDir, FabrikRepo: e.defaultRepo(), MaxResumeFailures: e.cfg.MaxResumeFailures, NoResume: true, CatchUpBaseSHA: p.baseSHA, trainEpisode: p.episode}
		resolved, diag, resolveErr := e.resolveTrainConflict(ctx, p.repoKey(), m.item, wtDir, p.holdingStg, p.baseSHA, m.headSHA, mergeOut, opts)
		if resolveErr != nil {
			// Resolution could not even be attempted (account-wide usage-limit
			// usage-limit hold, ADR-1120): no verdict on the conflict, so no ejection.
			restore()
			return catchUpGitOutcome{kind: catchUpDefer, reason: fmt.Sprintf("conflict resolution unavailable: %v", resolveErr)}
		}
		if !resolved {
			restore()
			generic := strings.TrimPrefix(buildConflictEjectionReason(diag, m.headSHA), "ejected from merge-train batch — ")
			return catchUpGitOutcome{kind: catchUpConflict, reason: "ejected from merge-train — catching this branch up with the base hit a conflict that could not be resolved: " + generic}
		}
	}

	// The result must be exactly the merge we asked for: a merge commit whose first
	// parent is the member's head and whose second is the pinned base. Anything else
	// (a resolver that committed on top, rebased or aborted) is not a catch-up.
	parents, perr := gitOutputIn(wtDir, "rev-list", "--parents", "-n", "1", "HEAD")
	fields := strings.Fields(parents)
	if perr != nil || len(fields) != 3 || fields[1] != m.headSHA || fields[2] != p.baseSHA {
		restore()
		return catchUpGitOutcome{kind: catchUpFallback, reason: fmt.Sprintf("the catch-up did not produce the expected merge commit (rev-list: %q)", parents)}
	}

	if err := stampCatchUpTrailer(wtDir, p.baseSHA); err != nil {
		restore()
		return catchUpGitOutcome{kind: catchUpFallback, reason: err.Error()}
	}

	// R4, second check: the merge — and a Claude conflict resolution — can take minutes.
	if why := e.catchUpBusyReason(p, m); why != "" {
		restore()
		return catchUpGitOutcome{kind: catchUpDefer, reason: why}
	}

	newHead, herr := gitRevParse(wtDir, "HEAD")
	if herr != nil {
		restore()
		return catchUpGitOutcome{kind: catchUpFallback, reason: fmt.Sprintf("could not read the catch-up commit: %v", herr)}
	}
	if perr := p.wm.PushCatchUp(n, m.headSHA); perr != nil {
		// Branch protection, a signed-commits requirement, or the member moved: nothing
		// was pushed. Reset so the local branch is not left ahead of the remote.
		restore()
		var pushErr *CatchUpPushError
		if errors.As(perr, &pushErr) {
			if reason, policy := classifyCatchUpPushRejection(pushErr.Output); policy {
				return catchUpGitOutcome{kind: catchUpFallback, reason: catchUpPolicyAttemptReason, policyReason: reason}
			}
		}
		return catchUpGitOutcome{kind: catchUpFallback, reason: perr.Error()}
	}
	return catchUpGitOutcome{kind: catchUpPushed, newHead: newHead, pure: pure}
}

// stampCatchUpTrailer adds the `Fabrik-Train-Catch-Up: <base sha>` trailer to the merge
// commit at HEAD (idempotently). The trailer is for audit and a possible future Pruefer
// skip only — the engine never trusts it for review recognition (see catchup_feedback.go).
func stampCatchUpTrailer(wtDir, baseSHA string) error {
	msg, err := gitOutputIn(wtDir, "log", "-1", "--format=%B", "HEAD")
	if err != nil {
		return fmt.Errorf("reading the catch-up commit message: %w", err)
	}
	cmd := exec.Command("git", "interpret-trailers", "--if-exists", "doNothing", "--trailer", catchUpTrailerKey+": "+baseSHA)
	cmd.Dir = wtDir
	cmd.Stdin = strings.NewReader(msg + "\n")
	stamped, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("stamping the catch-up trailer: %w", err)
	}
	amend := exec.Command("git", "commit", "--amend", "--allow-empty", "-F", "-")
	amend.Dir = wtDir
	amend.Stdin = strings.NewReader(string(stamped))
	if out, err := amend.CombinedOutput(); err != nil {
		return fmt.Errorf("amending the catch-up commit with its trailer: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// postCatchUpMarker posts the authenticated catch-up record on the member's PR: a human
// explanation plus the machine marker the review/comment gates read. A failed post (after
// retrying transient errors) is logged and leaves reviews actionable — the fail-closed direction.
func (e *Engine) postCatchUpMarker(p trialParams, caughtUp trainMember, previousHead string, pure bool) {
	mk := catchUpMarker{Head: caughtUp.headSHA, Base: p.baseSHA, Pure: pure}
	// Whatever the gates cached for this head before the marker existed is stale now.
	defer e.forgetCatchUpMarker(p.owner, p.repo, caughtUp.prNum, caughtUp.headSHA)
	var effect string
	if pure {
		effect = "Only base commits were brought in (no conflict-resolution edits), so automated reviews of this push are not treated as actionable for this landing; the PR's own CI decides whether it lands."
	} else {
		effect = "Merge conflicts were resolved in the process, so reviews of this push are actionable as usual."
	}
	body := fmt.Sprintf("🏭 **Fabrik merge-train** — caught up with the base\n\n"+
		"This PR was behind the merge-train's pinned base `%s`. Fabrik merged that base into this branch "+
		"(merge commit `%s`, previously `%s`; a merge commit, so no rebase or force-push) and will land the PR "+
		"directly once its own CI is green and complete on the new head — no trial branch is built. %s\n\n%s",
		shortSHA(p.baseSHA), shortSHA(caughtUp.headSHA), shortSHA(previousHead), effect, formatCatchUpMarker(mk))
	// Retried on transient errors: without the marker every bot review of the pushed head
	// is actionable, and waitMemberCI's eject checkpoint would then eject the very member
	// the catch-up was meant to land.
	if !e.addCommentWithRetry(p.owner, p.repo, caughtUp.item.Number, caughtUp.prNum, body, "the catch-up marker") {
		e.logf(caughtUp.item.Number, "merge-train", "warn: no catch-up marker on PR #%d — reviews of this push stay actionable\n", caughtUp.prNum)
	}
}

// memberCIVerdict is waitMemberCI's outcome.
type memberCIVerdict int

const (
	memberCIGreen   memberCIVerdict = iota // own CI is green and complete on the caught-up head
	memberCIRed                            // a confirmed CI failure (after the one failed-job re-run)
	memberCIPending                        // timed out or cancelled — the member stays Queued
	memberCINoCI                           // no check run appeared within the dwell
	memberCIMoved                          // the PR head moved, the PR closed/merged, or base conflicts again
	memberCIEjected                        // a pending review-finding/comment eject was applied
	// memberCINotPassed: the caught-up head's own latest run is still cancelled/stale/
	// unrecognised after the one re-run (#2296). Not a failure — the caller builds the
	// trial, uncharged, and never reaches the red-singleton ejection. Appended last so
	// existing values do not shift.
	memberCINotPassed
)

// waitMemberCI blocks, in the worker, until the member PR's own CI on the caught-up head
// is decided (R2). It is deliberately in-worker rather than return-and-re-evaluate: only
// the worker keeps the pinned base meaningful — across polls a busy base would catch the
// member up again and again. The CI judgement is classifyLandingCI/ciSuiteHold, unmodified.
//
// It never retriggers (closes and reopens) the member's PR — that is a trial-PR
// technique and unsafe on a real PR — and it reuses #2052's flaky-job handling the same
// way pollTrainCI does: the first confirmed failure re-runs the failed jobs once and a
// second one is red.
func (e *Engine) waitMemberCI(ctx context.Context, state *mergeTrainWorkerState, p trialParams, m trainMember) (memberCIVerdict, *trainCIDiagnostic) {
	logRepo := p.repoKey()
	n := m.item.Number
	timing := e.catchUpTimingOrDefault()
	infra := e.ciInfraTimingOrDefault()
	started := time.Now()
	deadline := started.Add(e.ciBackstopTimeout())
	var rr rerunState

	for {
		select {
		case <-ctx.Done():
			return memberCIPending, nil
		default:
		}
		if time.Now().After(deadline) {
			e.logfRepo(logRepo, "merge-train", "singleton catch-up: CI wait timed out for #%d on %s — leaving it in Queued\n", n, m.headSHA)
			return memberCIPending, nil
		}
		if _, ejected := e.applyPendingReviewEjects(state, state.projectID, logRepo, []trainMember{m}); ejected > 0 {
			return memberCIEjected, nil
		}

		pr, err := e.scopedClientNamed("merge-train").FetchPRDetails(p.owner, p.repo, m.prNum)
		switch {
		case err != nil || pr == nil:
			e.logfRepo(logRepo, "merge-train", "warn: singleton catch-up: FetchPRDetails(#%d) failed: %v\n", m.prNum, err)
		case pr.Merged || pr.State == "closed":
			e.logfRepo(logRepo, "merge-train", "singleton catch-up: PR #%d is no longer open — leaving #%d for the next poll\n", m.prNum, n)
			return memberCIMoved, nil
		case pr.HeadSHA != m.headSHA:
			if time.Since(started) > timing.headSyncDwell {
				e.logfRepo(logRepo, "merge-train", "singleton catch-up: PR #%d head is %s, not the caught-up %s — leaving #%d for the next poll\n", m.prNum, pr.HeadSHA, m.headSHA, n)
				return memberCIMoved, nil
			}
		case pr.MergeableState == "dirty":
			e.logfRepo(logRepo, "merge-train", "singleton catch-up: PR #%d no longer merges cleanly onto the moved base — leaving #%d for the next poll\n", m.prNum, n)
			return memberCIMoved, nil
		default:
			runs, rerr := e.scopedClientNamed("merge-train").FetchCheckRuns(p.owner, p.repo, m.headSHA)
			if rerr != nil {
				e.logfRepo(logRepo, "merge-train", "warn: singleton catch-up: FetchCheckRuns(%s) failed: %v\n", m.headSHA, rerr)
				break
			}
			runs = e.promoteFailFast(p.owner, p.repo, m.headSHA, runs) // #2614
			if len(runs) == 0 {
				if time.Since(started) > timing.noCIDwell {
					return memberCINoCI, nil
				}
				break
			}
			status, _, failed := gh.ClassifyCheckRuns(runs)
			if status == gh.CheckRunsFailed {
				rerunPastDwell := rr.done && infra.now().Sub(rr.at) >= infra.rerunSettleDwell
				rerunWaiting := rerunPastDwell && infra.now().Sub(rr.at) < infra.rerunSettleDwell+infra.rerunMaxWait &&
					e.rerunInFlight(logRepo, p.owner, p.repo, m.headSHA, rr.runIDs)
				if !rr.done {
					if ids, ok := e.rerunFailedWorkflowRuns(logRepo, p.owner, p.repo, failed); ok {
						rr = rerunState{done: true, runIDs: ids, firstFailedIDs: checkRunIDSet(failed), at: infra.now()}
						e.logfRepo(logRepo, "merge-train", "singleton catch-up: #%d failed check(s): %s — re-running the failed jobs once before judging it red\n", n, describeCheckRuns(failed))
						break
					}
					return memberCIRed, catchUpRedDiag(m, failed, nil)
				}
				if hasNewCheckRun(failed, rr.firstFailedIDs) || (rerunPastDwell && !rerunWaiting) {
					return memberCIRed, catchUpRedDiag(m, failed, nil)
				}
				break
			}
			if status == gh.CheckRunsNonPassing {
				// #2296: the same single re-run as a failure, but a still-non-passing
				// head is not red — nothing the member did produced it.
				np := gh.NonPassingCheckRuns(runs)
				rerunPastDwell := rr.done && infra.now().Sub(rr.at) >= infra.rerunSettleDwell
				rerunWaiting := rerunPastDwell && infra.now().Sub(rr.at) < infra.rerunSettleDwell+infra.rerunMaxWait &&
					e.rerunInFlight(logRepo, p.owner, p.repo, m.headSHA, rr.runIDs)
				if !rr.done {
					if ids, ok := e.rerunFailedWorkflowRuns(logRepo, p.owner, p.repo, np); ok {
						rr = rerunState{done: true, runIDs: ids, firstFailedIDs: checkRunIDSet(np), at: infra.now()}
						e.logfRepo(logRepo, "merge-train", "singleton catch-up: #%d check(s) did not pass: %s — re-running them once before building a trial\n", n, describeNonPassing(np))
						break
					}
					return e.memberNonPassingVerdict(logRepo, m, np)
				}
				if hasNewCheckRun(np, rr.firstFailedIDs) || (rerunPastDwell && !rerunWaiting) {
					return e.memberNonPassingVerdict(logRepo, m, np)
				}
				break
			}
			result, detail := e.classifyLandingCI(p.owner, p.repo, pr.MergeableState, m.headSHA, runs)
			switch result {
			case TrainCIGreen:
				e.logfRepo(logRepo, "merge-train", "singleton catch-up: #%d green on caught-up head %s — %s\n", n, m.headSHA, detail)
				return memberCIGreen, nil
			case TrainCIRed:
				return memberCIRed, catchUpRedDiag(m, nil, []string{detail})
			}
		}

		select {
		case <-ctx.Done():
			return memberCIPending, nil
		case <-time.After(e.trainCIPollIntervalOrDefault()):
		}
	}
}

// memberNonPassingVerdict is waitMemberCI's terminal verdict for a caught-up head
// whose latest runs are still cancelled/stale/unrecognised (#2296):
// memberCINotPassed, or — under SetTrainNotPassedAsRedForTest — the pre-fix red.
func (e *Engine) memberNonPassingVerdict(logRepo string, m trainMember, np []gh.CheckRun) (memberCIVerdict, *trainCIDiagnostic) {
	if e.trainNotPassedAsRed.Load() {
		return memberCIRed, catchUpRedDiag(m, np, nil)
	}
	e.logfRepo(logRepo, "merge-train", "singleton catch-up: #%d check(s) still did not pass after the re-run: %s — building trial, nothing charged\n", m.item.Number, describeNonPassing(np))
	return memberCINotPassed, nil
}

// catchUpRedDiag builds the diagnostic for a red caught-up head. The Note says plainly
// that the head includes a Fabrik catch-up merge, so a failure caused by an interaction
// with newer base commits is legible rather than looking like the member's own defect.
func catchUpRedDiag(m trainMember, failed []gh.CheckRun, contexts []string) *trainCIDiagnostic {
	return &trainCIDiagnostic{
		FailedChecks:   failed,
		FailedContexts: contexts,
		PRNum:          m.prNum,
		TrialSHA:       m.headSHA,
		Note:           fmt.Sprintf("The failing head %s includes a Fabrik catch-up merge of base %s, so the failure may come from an interaction between this PR and newer base commits.", shortSHA(m.headSHA), shortSHA(m.caughtUpFrom)),
	}
}

// ejectRedCatchUpSingleton is ejectRedSingleton for a member whose own CI went red on a
// caught-up head: the same reroute-then-pause disposition (R2, "the red-singleton path"),
// with a comment that names the catch-up commit instead of a trial.
func (e *Engine) ejectRedCatchUpSingleton(projectID string, p trialParams, m trainMember, diag *trainCIDiagnostic) {
	if !e.rerouteQueuedMemberOffHolding(projectID, m.item) {
		e.logf(m.item.Number, "merge-train", "#%d is red after a catch-up but could not be rerouted off Queued — leaving untouched for retry on the next poll\n", m.item.Number)
		return
	}
	targetName := "the preceding stage"
	if target := stageBeforeHolding(e.cfg, holdingStage(e.cfg)); target != nil {
		targetName = target.Name
	}
	var detail string
	switch {
	case diag != nil && len(diag.FailedChecks) > 0:
		detail = renderFailedChecks(diag.FailedChecks)
	case diag != nil && len(diag.FailedContexts) > 0:
		detail = renderFailedContexts(diag.FailedContexts)
	}
	sections := []string{
		fmt.Sprintf("#%d's own CI is failing on the head Fabrik pushed when it caught the branch up with the merge-train's base (merge commit `%s`, base `%s`). No trial was built.", m.item.Number, shortSHA(m.headSHA), shortSHA(m.caughtUpFrom)),
	}
	if diag != nil && diag.Note != "" {
		sections = append(sections, diag.Note)
	}
	if detail != "" {
		sections = append(sections, fmt.Sprintf("**Diagnostic** (PR #%d, head %s):\n\n%s", m.prNum, m.headSHA, detail))
	}
	sections = append(sections, reentryInstruction(targetName, "Fix the failing check(s) on this PR (the catch-up merge commit is already on its branch)"))
	msg := fmt.Sprintf("🏭 **Fabrik merge-train — validation failed**\n\n%s", strings.Join(sections, "\n\n"))
	if _, err := e.scopedClientNamed("merge-train").AddComment(p.owner, p.repo, m.item.Number, msg); err != nil {
		e.logf(m.item.Number, "merge-train", "warn: could not post the red catch-up comment: %v\n", err)
	}
	e.logf(m.item.Number, "merge-train", "#%d is red on its caught-up head %s — rerouted to %s and pausing\n", m.item.Number, m.headSHA, targetName)
	e.pauseMergeTrainMember(p.owner, p.repo, m.item.Number, pauseCauseFailed)
	e.setStatusLine(m.item, statusLinePaused("CI failing after catch-up"))
	e.emitTrainEvent(p.owner, p.repo, m.item.Number, channelevents.MergeTrainFailed, "red-singleton",
		"its own CI is failing on the head Fabrik caught up with the base", diag, nil) // observation only (#1968)
}

// shortSHA abbreviates a SHA for human-readable text.
func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// gitCombined runs git in dir and returns the untrimmed combined output.
func gitCombined(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}
