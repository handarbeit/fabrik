package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tui"
)

// lockVerifyDelay is the time to wait after acquiring a lock before re-fetching
// labels to detect competing locks from other Fabrik instances. Declared as a
// var (not const) so tests can set it to 0 without a 2-second sleep per test.
var lockVerifyDelay = 2 * time.Second

// editingLabelRetryDelay is the base delay for removeEditingLabel's and
// removeReworkingLabelRetrying's retry backoff. Declared as a var so tests
// can set it to 0 to avoid sleeping.
var editingLabelRetryDelay = 500 * time.Millisecond

// isEngineManagedPath returns true for paths that are written by the Fabrik
// engine itself and should never be treated as user-generated dirty content.
// These paths must not block cleanup or worktree updates.
func isEngineManagedPath(path string) bool {
	return strings.HasPrefix(path, ".fabrik-context/") || path == ".fabrik/issue.md"
}

// isAwaitingInput returns true iff the item has both fabrik:paused and
// fabrik:awaiting-input labels, indicating it was paused waiting for user input
// (as opposed to a failure-escalation pause).
func isAwaitingInput(item gh.ProjectItem) bool {
	var hasPaused, hasAwaitingInput bool
	for _, label := range item.Labels {
		if label == "fabrik:paused" {
			hasPaused = true
		}
		if label == "fabrik:awaiting-input" {
			hasAwaitingInput = true
		}
	}
	return hasPaused && hasAwaitingInput
}

// worktreeExistsForItem reports whether a worktree directory exists on disk
// for item. It uses the registered WorktreeManager when available, or falls
// back to the conventional filesystem path when no WM is registered (e.g.,
// after a restart when only cleanup items remain). This is a local-only check
// with no GraphQL cost.
func (e *Engine) worktreeExistsForItem(item gh.ProjectItem) bool {
	key := item.Repo
	if key == "" {
		key = e.defaultRepo()
	}
	e.mu.Lock()
	wm, ok := e.worktreeManagers[key]
	e.mu.Unlock()
	var wtDir string
	if ok {
		wtDir = wm.WorktreeDir(item.Number)
	} else {
		owner, repo := parseOwnerRepo(key)
		dirName := owner + "-" + repo
		wtDir = e.layout().WorktreePath(dirName, item.Number)
	}
	_, err := os.Stat(wtDir)
	return err == nil
}

// hasLabel reports whether labels contains want.
func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

// commitsAheadOfBase returns the number of commits in workDir's HEAD that are
// not on origin/baseBranch. It fails safe: any git or parse error is returned
// as a non-nil error rather than assumed to mean zero commits, so callers must
// treat an error as "unknown" and not short-circuit to a no-commits outcome.
//
// A commit touching only the item's own persisted spec (specs/<issueNumber>-*/spec.md,
// ADR 2034) is not counted: Specify's engine-written spec commit is on every
// branch and must not defeat the empty-coordinator rule (#921).
func commitsAheadOfBase(workDir, baseBranch string, issueNumber int) (int, error) {
	// One record per commit: a NUL-prefixed SHA line followed by the files it touches.
	cmd := exec.Command("git", "log", "--format=%x00%H", "--name-only", "origin/"+baseBranch+"..HEAD")
	cmd.Dir = workDir
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("counting commits ahead of origin/%s: %w", baseBranch, err)
	}
	count := 0
	for _, rec := range strings.Split(string(out), "\x00") {
		if strings.TrimSpace(rec) == "" {
			continue
		}
		lines := strings.Split(strings.TrimSpace(rec), "\n")
		if !isSpecOnlyCommit(lines[1:], issueNumber) {
			count++
		}
	}
	return count, nil
}

// itemMayNeedWork does cheap pre-checks using only shallow board data (no comments).
// Items that pass this filter will have their details fetched via FetchItemDetails
// before the full itemNeedsWork check. This avoids expensive deep fetches for items
// that can be ruled out by status, labels, or updatedAt alone.
func (e *Engine) itemMayNeedWork(item gh.ProjectItem) bool {
	// No matching stage = nothing to do
	stage := stages.FindStage(e.cfg.Stages, item.Status)

	// Closed issues are never dispatched to a Claude stage invocation (R1,
	// ADR-1387) — the sole exception is a cleanup stage, where dispatch
	// legitimately performs worktree reaping rather than computation. A closed
	// item has no computable work left; everything it legitimately needs
	// (advancing to Done, clearing stale labels, reaping a worktree, retrying a
	// failed close) is a board/label reconciliation, not a Claude invocation —
	// and belongs to one of the board-sourced settle scans in poll.go
	// (settleClosedItemsToDone, settleClosedValidateAdvance, etc.), never to
	// dispatch admission. In particular, a closed item at a gate-checked stage
	// (Validate) lacking stage:<stage>:complete is healed exclusively by
	// settleClosedValidateAdvance (ADR-1387) — admitting it here to reach that
	// healing logic was the mechanism behind an unbounded post-close dispatch
	// loop (#874-class healing conflated with dispatch eligibility); it is no
	// longer necessary since the settle-owner has its own board.Items-sourced
	// feed, independent of this admission guard.
	if item.IsClosed {
		if stage == nil {
			return false
		}
		if !stage.CleanupWorktree && !hasLabel(item.Labels, fmt.Sprintf("stage:%s:complete", stage.Name)) {
			return false
		}
	}

	if stage == nil {
		return false
	}

	// A pending no-work-needed decision suppresses all further dispatch,
	// independent of item.Status — the board move to Done may still be
	// outstanding (retried by the settle scan in poll.go), but the decision has
	// already been made and must not be re-litigated by the normal pipeline.
	// Cleanup stages are exempt so Done's worktree cleanup can still run once the
	// settle scan finally lands the move.
	if !stage.CleanupWorktree && hasLabel(item.Labels, "fabrik:awaiting-done") {
		return false
	}

	// A recorded stage outcome that is not yet published (#2394, ADR 2394): the stage
	// already ran, so it is published by settleStageOutcomes, never produced again.
	if e.stageOutcomePending(item, stage) {
		return false
	}

	// Holding stages are batch-scoped (handled by handleMergeTrainBatch in poll.go),
	// not per-item. Never dispatch individual items at a holding stage. Unmanaged
	// stages (e.g. Backlog) are parking columns Fabrik never dispatches at all —
	// items sit until a human moves them to a real stage.
	if stage.HoldingStage || stage.Unmanaged {
		return false
	}

	// A repo the configured token has no write access to is never dispatched
	// (R6): nearly every stage past Specify/Research needs to push commits and
	// open/update PRs against this repo, which requires the very write access
	// already determined to be absent — partial (read-only) processing would
	// just fail later, less clearly. The access cache is populated by
	// resolveRepoAccess, always resolved earlier in poll() for every board-
	// discovered repo before this function is reached; a repo not yet in the
	// cache is admitted (fail-open on "unknown"), never gated on "unknown".
	//
	// Deliberately NOT exempted for stage.CleanupWorktree, unlike the
	// fabrik:awaiting-done gate above: handleCleanupStage is not a pure local
	// filesystem operation — it calls addLabel/removeLabel (stage:*:complete,
	// fabrik:extend-turns) and acquireLockAndVerify writes lock/in_progress
	// labels before that, all real GitHub mutations. Admitting cleanup here
	// would reopen exactly the unwanted write against an unmanaged repo this
	// gate exists to close. Accepted trade-off: a worktree that already exists
	// on disk for an issue whose repo is later resolved as CanPush:false is
	// never auto-cleaned (a disk-space leak, not a correctness issue); removing
	// it is a manual, out-of-scope operation, same as this issue's other
	// manual-cleanup carve-outs. See ADR-1347.
	if access, ok := e.cachedRepoAccess(itemOwnerRepoString(item, e.defaultRepo())); ok && !access.CanPush {
		return false
	}

	// Cleanup stages bypass the updatedAt cache — their trigger is worktree
	// existence (a local filesystem check), not issue/PR changes. Board column
	// moves (Validate→Done by a human) don't always bump updatedAt, so cleanup
	// items would be permanently skipped if subject to the cache. The cost is
	// minimal: a local Stat call, no GraphQL impact. Once cleanup runs and
	// removes the worktree, subsequent polls see no worktree and return false.
	//
	// A closed, non-PR item can also reach a cleanup stage with no worktree at
	// all — settleClosedItemsToDone (ADR-064) advances closed items straight to
	// Done without ever creating one. Admit those too (until labelled complete)
	// so handleCleanupStage still applies the completion label; otherwise the
	// item is stranded, un-labelled and un-archivable, forever (#1224). PR items
	// are excluded — handleCleanupStage's worktree removal already special-cases
	// !item.IsPR, and PR-item admission is a separate, deferred concern.
	//
	// No pause check here by design: itemNeedsWork vetoes an open paused item but
	// admits a closed non-PR one (#2459), so the two agree for closed items.
	if stage.CleanupWorktree {
		completeLabel := fmt.Sprintf("stage:%s:complete", stage.Name)
		if hasLabel(item.Labels, completeLabel) {
			return false
		}
		if e.worktreeExistsForItem(item) {
			return true
		}
		return item.IsClosed && !item.IsPR
	}

	// Don't check blockedBy here — that requires full label/dependency data which
	// is only available after deep fetch. Labels ARE available shallowly (the
	// board query fetches labels(first:30) per item), as used above and in the
	// CleanupWorktree branch. Lock/dep-gate checks are in itemNeedsWork, which
	// runs after FetchItemDetails populates the full comment/blockedBy data.
	// The "has this item changed since last poll?" gate was previously implemented
	// here via seenUpdatedAt. It is now handled by the mayNeedWork pre-filter in
	// poll.go (see poll() function), which is populated by Store observers.

	// Apply a cooldown for items whose last FetchItemDetails call failed.
	// Without this, a persistent failure (e.g. deleted issue, permission error)
	// would cause an API call on every poll cycle. The cooldown duration matches
	// the retry window used by LastAttemptAt and CooldownAt.
	if snap, snapErr := e.store.Get(itemOwnerRepoString(item, e.defaultRepo()), item.Number); snapErr == nil {
		if lastFailure := snap.State().LastDeepFetchFailureAt; !lastFailure.IsZero() {
			cooldown := e.githubRecheckInterval()
			if time.Since(lastFailure) < cooldown {
				return false
			}
		}
	}

	return true
}

// itemNeedsWork does full checks including comment inspection.
// This runs AFTER FetchItemDetails has populated the item's Comments.
func (e *Engine) itemNeedsWork(item gh.ProjectItem) bool {
	needs, _ := e.itemNeedsWorkRetryAt(item)
	return needs
}

// itemNeedsWorkRetryAt is itemNeedsWork plus, when the ONLY reason the item is
// refused is that LastAttemptAt is still inside stageRetryBackoff(), the
// remaining wait (retryIn > 0). The backoff is the last gate, so a non-zero
// retryIn means every other gate passed. The caller records a "retry-backoff"
// cooldown for it so the expiry re-admits the item (#2096, ADR 2096): the backoff
// records no cooldown of its own, and consumed expiries no longer re-admit.
//
// retryIn is measured on the real clock because LastAttemptAt is (ADR 1831);
// the caller converts it onto the e.now() domain the cooldown map uses.
func (e *Engine) itemNeedsWorkRetryAt(item gh.ProjectItem) (needs bool, retryIn time.Duration) {
	stage := stages.FindStage(e.cfg.Stages, item.Status)

	// Mirror of the itemMayNeedWork closed-issue gate (R1, ADR-1387): a closed
	// issue is never dispatched to a Claude stage invocation except at a
	// cleanup stage (worktree reaping). Healing a closed item at a gate-checked
	// stage (Validate) is the exclusive responsibility of the board-sourced
	// settleClosedValidateAdvance settle scan, not this dispatch guard.
	if item.IsClosed {
		if stage == nil {
			return false, 0
		}
		if !stage.CleanupWorktree && !hasLabel(item.Labels, fmt.Sprintf("stage:%s:complete", stage.Name)) {
			return false, 0
		}
	}

	if stage == nil {
		return false, 0
	}

	// A pending no-work-needed decision suppresses all further dispatch,
	// independent of item.Status — mirrors the itemMayNeedWork gate above. The
	// settle scan in poll.go (not the normal dispatch path) is the only thing
	// that may act on the item while this marker is present.
	if !stage.CleanupWorktree && hasLabel(item.Labels, "fabrik:awaiting-done") {
		return false, 0
	}

	// Mirror of the itemMayNeedWork gate: a recorded, unpublished outcome (#2394).
	if e.stageOutcomePending(item, stage) {
		return false, 0
	}

	// Holding stages are batch-scoped; never dispatch individual items. Unmanaged
	// stages (e.g. Backlog) are parking columns never dispatched at all.
	if stage.HoldingStage || stage.Unmanaged {
		return false, 0
	}

	// Cleanup stages bypass comment processing and cooldown checks.
	if stage.CleanupWorktree {
		// An open paused item's worktree may hold unfinished work, so it is
		// skipped; a closed non-PR item has nothing left to protect (#2459,
		// ADR 2459). itemMayNeedWork has no pause check and so already agrees.
		if hasLabel(item.Labels, "fabrik:paused") && !e.closedCleanupItem(item, stage) {
			return false, 0
		}
		if hasLabel(item.Labels, fmt.Sprintf("stage:%s:complete", stage.Name)) {
			return false, 0
		}
		return e.worktreeExistsForItem(item) || (item.IsClosed && !item.IsPR), 0
	}

	// Awaiting-input items (paused + awaiting-input) bypass the paused guard but
	// still respect the lock — items locked by another user must not be processed
	// by this instance even when awaiting input.
	awaitingInput := isAwaitingInput(item)

	// Items locked by another user are not our work — checked before the
	// awaiting-input early return so locks are always respected.
	lockLabel := e.lockLabel()
	otherLockPrefix := lockLabelPrefix
	for _, label := range item.Labels {
		if strings.HasPrefix(label, otherLockPrefix) && label != lockLabel {
			return false, 0
		}
	}

	// Items being edited by a comment-processing worker must not receive a new
	// stage dispatch — pre-dispatch gate symmetric with fabrik:locked:<other-user>.
	if hasLabel(item.Labels, "fabrik:editing") {
		return false, 0
	}

	// Items with fabrik:blocked have an open dependency; suppress re-dispatch
	// unless the dep-blocked cooldown has expired. While the cooldown is active
	// the pre-filter skips deep-fetch in the normal case (no cycleSet entry, no
	// bypass labels) — no wake-loop, no GraphQL burn (#576). When the cooldown
	// expires, admit the item once so processItem → checkDependencies can
	// re-evaluate: if still blocked it re-stamps the cooldown; if resolved it
	// removes the label. No store entry (cold-start or restart) also admits,
	// since no active cooldown exists yet.
	if hasLabel(item.Labels, "fabrik:blocked") {
		repo := itemOwnerRepoString(item, e.defaultRepo())
		if snap, err := e.store.Get(repo, item.Number); err == nil {
			if cooldown := snap.CooldownAt("dep-blocked"); !cooldown.IsZero() && e.now().Before(cooldown) {
				return false, 0 // cooldown active — #576 short-circuit still holds
			}
			// Cooldown expired: fall through to admit for one re-check.
		}
		// No store entry (first dispatch or restart): admit.
	}

	// A closed item admitted by the gate at the top of this function via
	// stage:<stage>:complete must never reach a real Claude invocation (R1,
	// ADR-1387). A cleanup stage is the only other way through that gate and is
	// R1's sole exception (worktree reaping, not computation), so it is excluded
	// here. Every remaining path out of this function that
	// can return true for such an item is comment-triggered — the awaiting-input
	// resume, the paused-unpause resume, and the plain new-comment path below —
	// so a single guard here closes all three.
	//
	// The plain new-comment path was originally the only one guarded, on the
	// reasoning that the "already completed this stage" check further down
	// rejects a closed item anyway. That reasoning does not hold for the two
	// resume branches: both return before reaching it, so a closed item carrying
	// stage:<stage>:complete together with fabrik:paused / fabrik:awaiting-input
	// was still dispatched on a new human comment (Pruefer, PR #1388). That
	// combination is reachable — the pause paths (comment_breaker.go, reviews.go)
	// apply the pause labels without touching the completion label, and
	// settleClosedItemsToDone deliberately treats closed+paused as a normal state
	// (TestSettleClosedItemsToDone_IgnoresLabelState). Guarding once, ahead of
	// all three, is what actually establishes the invariant.
	if item.IsClosed && !stage.CleanupWorktree {
		return false, 0
	}

	// Awaiting-input items: new human comment = resume trigger; no human
	// comment (or bot-only chatter) = skip.
	if awaitingInput {
		ok, raw, refused := e.resumeAuthorised(item)
		if refused > 0 {
			e.logf(item.Number, "skip", "awaiting-input: %d human comment(s) predate the pause — still waiting\n", refused)
		} else if !ok && len(raw) > 0 {
			e.logf(item.Number, "skip", "awaiting-input: %d new comment(s), none human-authored — still waiting\n", len(raw))
		}
		return ok, 0
	}

	// Paused items: a new human comment is an implicit "resume and handle
	// this." Without one — including bot-only chatter — respect the pause.
	isPaused := hasLabel(item.Labels, "fabrik:paused")
	if isPaused {
		ok, raw, refused := e.resumeAuthorised(item)
		if ok {
			return true, 0 // comment triggers unpause — processItem handles label removal
		}
		if refused > 0 {
			e.logf(item.Number, "skip", "paused: %d human comment(s) predate the pause — pause retained\n", refused)
		} else if len(raw) > 0 {
			e.logf(item.Number, "skip", "paused: %d new comment(s), none human-authored — pause retained\n", len(raw))
		}
		return false, 0
	}

	// New comments are always worth processing (even on completed stages) —
	// except on a closed item (R1, ADR-1387). The guard above already returns
	// for every closed item other than one at a cleanup stage, so this check
	// covers only that remaining case: a cleanup stage's dispatch exception
	// exists for worktree reaping, which the fall-through below reaches; it is
	// not a licence to route a closed item into comment processing.
	if !item.IsClosed {
		newComments := e.findNewComments(item)
		if len(newComments) > 0 && !item.IsClosed {
			// A stage that has not run on this entry runs first (#2220); mirror
			// processItem's routing so admission and dispatch agree. Falls through
			// to the ordinary complete-label / cooldown checks below otherwise.
			if e.pendingCommentRoutesToCommentPath(item, stage) {
				return true, 0
			}
		}
	}

	// Dependency gate: on the first dispatch (fabrik:blocked not yet set),
	// processItem → checkDependencies applies the label and CooldownAt["dep-blocked"].
	// Subsequent dispatches are intercepted by the fabrik:blocked gate above,
	// so this comment path is only reached when the item is not yet labelled blocked.

	// PRs only support comment processing
	if item.IsPR {
		return false, 0
	}

	// Already completed this stage
	completeLabel := fmt.Sprintf("stage:%s:complete", stage.Name)
	for _, label := range item.Labels {
		if label == completeLabel {
			return false, 0
		}
	}

	// CI gate in-flight: catch-up loop evaluates CI via checkCIGate; dispatcher
	// must not re-invoke while CI is being awaited (R3). Scoped to wait_for_ci
	// stages so a stale label on a non-CI-gated stage does not permanently
	// suppress dispatch (e.g., if a user manually moves an item to a different stage).
	if stage.WaitForCI != nil && *stage.WaitForCI && hasLabel(item.Labels, "fabrik:awaiting-ci") {
		return false, 0
	}

	// Check dispatch cooldown: suppress re-dispatch while LastAttemptAt is within the
	// retry window. Unlike CooldownAt (deep-fetch suppression), LastAttemptAt is only
	// written when Claude actually runs — never refreshed by mere observation — so it
	// accurately reflects real invocation recency.
	repo := itemOwnerRepoString(item, e.defaultRepo())
	if snap, snapErr := e.store.Get(repo, item.Number); snapErr == nil {
		lastAttempt := snap.LastAttemptAt(stage.Name)
		// A time slice (turn-cap / max_wall_time stop) is not a fast failure: the
		// retry backoff does not apply (#2232).
		if !lastAttempt.IsZero() && !snap.BackoffExempt(stage.Name) {
			cooldown := e.stageRetryBackoff()
			if elapsed := time.Since(lastAttempt); elapsed < cooldown {
				return false, cooldown - elapsed
			}
		}
	}

	// A stage that failed to start owns a consecutive-failure hold (#2499); it is
	// not LastAttemptAt-based because the stage never ran.
	if remaining := e.startFailureRetryIn(item); remaining > 0 {
		return false, remaining
	}

	return true, 0
}

// pendingCommentRoutesToCommentPath is itemNeedsWork's mirror of the routing
// condition in processItem for a pending comment on an item that is neither
// paused nor awaiting input (both returned earlier). It reads only what
// processItem reads before its own decision.
func (e *Engine) pendingCommentRoutesToCommentPath(item gh.ProjectItem, stage *stages.Stage) bool {
	enginePaused := false
	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	if snap, err := e.store.Get(repoStr, item.Number); err == nil {
		enginePaused = snap.PausedByEngine(stage.Name)
	}
	return e.stageRanOnEntry(item, stage, enginePaused, false)
}

func (e *Engine) processItem(ctx context.Context, board *gh.ProjectBoard, item gh.ProjectItem) error {
	// Find the stage config for this item's current status
	stage := stages.FindStage(e.cfg.Stages, item.Status)
	if stage == nil {
		return nil
	}

	// Holding stage: batch-managed by handleMergeTrainBatch in poll.go, never per-item.
	// Unmanaged stage: a parking column (e.g. Backlog) Fabrik never dispatches at all.
	// itemMayNeedWork/itemNeedsWork should have filtered these out; this is a safety net.
	// Placed immediately after the stage == nil check — before ensureRepoReady (bare-clones
	// the repo), the awaiting-input branch (invokes Claude via processComments), the
	// paused-unpause branch (mutates labels), and checkDependencies (can add fabrik:blocked
	// and post a comment) — so a holding/unmanaged item never reaches any of that as a
	// "safety net" fires too late to actually prevent it. Sharing this check between the
	// two flags means the hoist also moves the HoldingStage case ahead of those same
	// branches; today that's provably a no-op (processItem is only reachable via
	// dispatchCandidates, poll.go, gated on itemNeedsWork, which already returns false for
	// HoldingStage — see engine/item.go's own itemNeedsWork), so this guard's correctness
	// for HoldingStage rests entirely on that unreachability, not on this placement.
	if stage.HoldingStage || stage.Unmanaged {
		return nil
	}

	// Ensure the repo's WorktreeManager is registered; bare-clones on first access.
	if err := e.ensureRepoReady(ctx, item); err != nil {
		if errors.Is(err, ErrSkipItem) {
			return nil
		}
		return err
	}

	// Derive per-issue owner/repo for all API calls.
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	// "owner/repo" string for store operations.
	repoStr := itemOwnerRepoString(item, e.defaultRepo())

	// Check if this issue is locked by another driver instance
	lockLabel := e.lockLabel()
	otherLockPrefix := lockLabelPrefix
	for _, label := range item.Labels {
		if strings.HasPrefix(label, otherLockPrefix) && label != lockLabel {
			e.logf(item.Number, "skip", "locked by another user\n")
			return nil
		}
	}

	// Skip if currently being edited
	for _, label := range item.Labels {
		if label == "fabrik:editing" {
			e.logf(item.Number, "skip", "is being edited\n")
			return nil
		}
	}

	// Closed non-PR item at a cleanup stage (#2459, ADR 2459): clean it up
	// before any of the pause/awaiting-input resume gates below. Those gates
	// would skip it ("is paused") or, on a human comment, run Claude on a closed
	// item via processComments (ADR 1387). A closed item is terminal, so neither
	// resumeAuthorised (ADR 1813) nor checkDependencies applies. Placed after the
	// lock and editing checks so an item owned by someone else is still skipped.
	if e.closedCleanupItem(item, stage) {
		e.handleCleanupStage(item, stage, repoStr)
		return nil
	}

	// Mirror of itemNeedsWork's closed-item guard (R1, ADR-1387): the two
	// comment-triggered resume branches below (awaiting-input, paused-unpause)
	// each call processComments directly — a real Claude invocation — and
	// neither is reached via the plain new-comment path further down that
	// already carries an !item.IsClosed check. itemNeedsWork's guard prevents
	// processItem from being invoked at all for this case, so this is a
	// redundant-but-explicit ownership boundary rather than a load-bearing
	// filter, matching the same idiom used elsewhere in ADR-1387 (e.g.
	// runValidatePRTerminalAdvance's own IsClosed skip). Cleanup stages are
	// excluded for the same reason as in itemNeedsWork: their dispatch
	// exception is for worktree reaping, reached below, not comment processing.
	if item.IsClosed && !stage.CleanupWorktree {
		e.logf(item.Number, "skip", "closed issue — comment-triggered resume suppressed (ADR-1387)\n")
		return nil
	}

	// Awaiting-input: paused because Claude needs user input. If the user has
	// responded with a new comment, unblock and route to comment processing.
	// resumeAuthorised only gates the resume decision (a human comment created
	// at or after the pause, ADR-1813); once authorized, the
	// full raw comment set (including any bot chatter that accumulated while
	// awaiting input) is handed to processComments in this same pass —
	// mirroring the paused-unpause branch below, so a resume never leaves a
	// bot-comment backlog to be picked up as a separate invocation next poll.
	if isAwaitingInput(item) {
		if ok, raw, refused := e.resumeAuthorised(item); ok {
			if !e.unblockAwaitingInput(item, stage) {
				// The pause could not be lifted: leave the comment unprocessed so
				// the next poll resumes it, rather than marking it done and
				// leaving the item paused with nothing to resume it (#1970).
				return nil
			}
			return e.processComments(ctx, board, item, stage, raw)
		} else if refused > 0 {
			e.logf(item.Number, "skip", "awaiting user input: %d human comment(s) predate the pause — resume refused (ADR-1813)\n", refused)
			return nil
		}
		e.logf(item.Number, "skip", "awaiting user input\n")
		return nil
	}

	// Paused items: if a human commented, unpause and fall through to
	// comment processing. Otherwise skip. A human comment on a paused issue
	// is an implicit "resume and handle this." Bot-only chatter does not
	// unpause (#1083 — pause must remain an effective operator kill-switch).
	resumedFromPause := false
	for _, label := range item.Labels {
		if label == "fabrik:paused" {
			ok, _, refused := e.resumeAuthorised(item)
			if ok {
				resumedFromPause = true
				e.logf(item.Number, "unpause", "user commented on paused issue — unpausing\n")
				if err := e.removeLabelChecked(item, "fabrik:paused"); err != nil {
					e.logf(item.Number, "warn", "could not remove paused label, retrying next poll: %v\n", err)
					return nil
				}
				// Also clear any failed label so the stage retries cleanly
				e.clearFailedStage(item, stage)
				break // fall through to comment processing below
			}
			if refused > 0 {
				e.logf(item.Number, "skip", "is paused: %d human comment(s) predate the pause — resume refused (ADR-1813)\n", refused)
			} else {
				e.logf(item.Number, "skip", "is paused\n")
			}
			return nil
		}
	}

	// Both pause gates have passed: a bare fabrik:awaiting-input (the operator
	// removed only fabrik:paused) is an orphan, not a pause (#1970).
	if hasLabel(item.Labels, "fabrik:awaiting-input") && !hasLabel(item.Labels, "fabrik:paused") {
		e.clearOrphanAwaitingInput(item)
	}

	// Dependency gate: block stage start if open blockers exist. This check runs
	// before any stage work (worktree setup, Claude invocation) so blocked issues
	// do not burn Claude turns. checkDependencies handles the fabrik:blocked label
	// and comment idempotently. Returns nil (silent skip) consistent with other
	// skip paths above. Applies uniformly to every stage, including the first.
	if e.checkDependencies(board, item, stage) {
		// Record CooldownAt["dep-blocked"] so itemMayNeedWork's CooldownAt expiry
		// path triggers periodic re-evaluation. Without this, a blocked item whose
		// updatedAt never changes (GitHub may not propagate a dependency's closure
		// to the blocked item) would be permanently filtered and never unblocked.
		cooldown := e.githubRecheckInterval()
		e.store.Apply(itemstate.CooldownRecorded{
			Repo:   repoStr,
			Number: item.Number,
			Reason: reasonDepBlocked,
			Until:  e.now().Add(cooldown),
		})
		return nil
	}

	// Cleanup stage: remove the worktree (no lock, no Claude, no comment processing needed).
	// Runs before new-comment check — cleanup stages are terminal and should not route
	// comments to processComments. Also handles PR items (no worktree to remove, just label).
	if stage.CleanupWorktree {
		e.handleCleanupStage(item, stage, repoStr)
		return nil
	}

	// Unpause detection: if this stage has a stage:<name>:failed label but
	// fabrik:paused is gone, the user has investigated — reset state. We check
	// the label (not just the in-memory map) so cleanup works across restarts.
	failedLabel := fmt.Sprintf("stage:%s:failed", stage.Name)
	var hasFailedLabel bool
	for _, label := range item.Labels {
		if label == failedLabel {
			hasFailedLabel = true
			break
		}
	}
	var wasPaused bool
	if snap, snapErr := e.store.Get(repoStr, item.Number); snapErr == nil {
		wasPaused = snap.PausedByEngine(stage.Name)
	}
	if wasPaused || hasFailedLabel {
		e.clearFailedStage(item, stage)
	}

	// Check for new comments from our user
	newComments := e.findNewComments(item)

	// If there are new comments, process them (even if stage is complete) —
	// except on a closed item (R1, ADR-1387): itemNeedsWork's mirrored gate
	// already prevents processItem from being invoked at all for this case,
	// so this is a redundant-but-explicit ownership boundary, not a
	// load-bearing filter — matching the same idiom used elsewhere in
	// ADR-1387 (e.g. runValidatePRTerminalAdvance's own IsClosed skip).
	//
	// A stage that has not yet run on this entry runs first (#2220, ADR 2220): the
	// comment skills assume the stage already produced its output, and would
	// otherwise complete it alone. The comments stay unprocessed through the
	// stage run (markCommentsSeenByStage skips them); feedbackGateBlocks holds
	// the advance, and the comment pass follows.
	if len(newComments) > 0 && !item.IsClosed {
		if e.stageRanOnEntry(item, stage, wasPaused, resumedFromPause) {
			return e.processComments(ctx, board, item, stage, newComments)
		}
		e.logf(item.Number, "stage-first", "%d pending comment(s) but stage %q has not run — running the stage first (#2220)\n", len(newComments), stage.Name)
	}

	// PRs only support comment processing — skip stage invocation
	if item.IsPR {
		return nil
	}

	// Check for stage completion label — already done
	completeLabel := fmt.Sprintf("stage:%s:complete", stage.Name)
	for _, label := range item.Labels {
		if label == completeLabel {
			return nil
		}
	}

	// Determine if we need to run the stage. LastAttemptAt is set only when Claude
	// actually runs — never refreshed by observation — so it accurately reflects
	// real invocation recency and prevents hot-looping after an incomplete run.
	//
	// lastAttempt stays the true last-attempt time: "has run before" drives the
	// session resume and the worktree-sync skip below. backoffExempt is separate
	// and gates only the cooldown — a time slice skips the backoff (#2232) but
	// must still resume its session (#2292).
	var lastAttempt time.Time
	var backoffExempt bool
	if snap, snapErr := e.store.Get(repoStr, item.Number); snapErr == nil {
		lastAttempt = snap.LastAttemptAt(stage.Name)
		backoffExempt = snap.BackoffExempt(stage.Name)
	}
	if !lastAttempt.IsZero() && !backoffExempt {
		// If stage completed, the completion label above would have caught it.
		// If we're here, the stage was attempted but didn't complete.
		// Apply a cooldown to avoid hot-looping.
		cooldown := e.stageRetryBackoff()
		if time.Since(lastAttempt) < cooldown {
			return nil
		}
		e.logf(item.Number, "retry", "cooldown expired for stage %q, retrying\n", stage.Name)
		e.removeFailedLabel(owner, repo, item.Number, stage.Name)
	}

	// Start-failure hold (#2499): the stage never ran, so LastAttemptAt is unset;
	// the hold keeps a persistent failure from re-dispatching at poll rate through
	// any admission route.
	if remaining := e.startFailureRetryIn(item); remaining > 0 {
		e.logf(item.Number, "wait", "stage %q failed to start recently — holding %v before retrying\n", stage.Name, remaining.Round(time.Second))
		return nil
	}

	// Per-episode dispatch bound (#2395): before the lock is taken, so a stage is
	// never dispatched more than max_stage_dispatches times without a human.
	if e.dispatchLimitReached(item, stage) {
		return nil
	}

	// Bail early if context was cancelled before starting new work.
	select {
	case <-ctx.Done():
		e.logf(item.Number, "skip", "shutdown requested, skipping\n")
		return nil
	default:
	}
	e.logf(item.Number, "process", "%q — stage: %s\n", item.Title, stage.Name)

	// Acquire lock and in_progress label. These are released only when
	// the stage completes or is permanently abandoned — NOT on every
	// processItem return. This keeps the issue locked through cooldown
	// retries so other instances don't pick it up.
	if e.forgeHeld() {
		// Backstop for the dispatch-site gate (#2393): the forge went unreachable
		// between admission and here. Admission already consumed the item's
		// expired cooldowns (ADR 2096), so record the short cooldown that
		// re-admits it after the hold lifts. Nothing else is recorded.
		e.logf(item.Number, "forge-hold", "GitHub is unreachable; not starting stage %q\n", stage.Name)
		e.recordLockWriteCooldown(item)
		return nil
	}
	releaseLock, workerStartedAt, workerDone, ok, lockErr := e.acquireLockAndVerify(ctx, item, stage, owner, repo, repoStr, lockLabel)
	defer func() {
		if workerDone != nil {
			close(workerDone)
		}
	}()
	defer e.store.Apply(itemstate.WorkerExited{Repo: repoStr, Number: item.Number})

	e.emitStructural(tui.JobStartedEvent{
		IssueNumber: item.Number,
		Repo:        repoStr,
		Title:       item.Title,
		StageName:   stage.Name,
		IsComment:   false,
		StartedAt:   workerStartedAt,
	})
	defer e.emitStructural(tui.JobCompletedEvent{
		IssueNumber: item.Number,
		Repo:        repoStr,
		Title:       item.Title,
		StageName:   stage.Name,
		IsComment:   false,
		Skipped:     true,
	})

	if lockErr != nil {
		// The lock label could not be written (#2393, ADR 2393): without it the
		// worker's results cannot be recorded and the next poll would dispatch
		// the item again. No worker, no in_progress write, no StageAttempted and
		// no retry charge — only a short admission cooldown.
		e.logf(item.Number, "lock", "could not add lock label %q for stage %q: %v — not starting a worker; retrying after a short cooldown\n", lockLabel, stage.Name, lockErr)
		e.recordLockWriteCooldown(item)
		return nil
	}
	if !ok {
		// Lock-then-verify tie-break was lost — acquireLockAndVerify already
		// released whatever it had acquired.
		return nil
	}
	e.noteJobStarted(item, workerStartedAt) // display-only Last activity (#2049)

	// Ensure the WorktreeManager for this item's repo is ready.
	wm := e.worktreesFor(item.Repo)

	// Ensure worktree exists for this issue.
	// On retries (resume=true), skip rebasing onto main — the worktree already
	// has context from the previous attempt and pulling in unrelated changes
	// mid-session confuses Claude.
	baseBranch, err := e.baseBranchForItem(item, wm)
	if err != nil {
		releaseLock()
		return fmt.Errorf("setting up worktree for %s/%s: %w", owner, repo, err)
	}
	// Merge-queue awareness (ADR-058 D3): skip the preemptive rebase in
	// updateWorktreeFromMain when the PR is in the queue (FR-1: a push/rebase ejects
	// it) or when the repo is queue-enabled (FR-2: the queue enforces up-to-date at
	// merge time, so preemptive rebasing is redundant). Both signals come from the
	// GraphQL-populated ProjectItem fields; both are false-by-default (FR-3 no-op on
	// non-queue repos). EnsureWorktree's existing skipUpdate arg bypasses the rebase.
	skipUpdate := !lastAttempt.IsZero() || prInMergeQueue(item) || e.suppressPreemptiveRebase(item)
	wtOpts := e.worktreeAdoptionOptions(item)
	if prInMergeQueue(item) {
		// No push can happen for a queued PR (ADR-058), so a divergence pause would be noise (#2295).
		wtOpts = append(wtOpts, WithoutIssueBranchSync())
	}
	workDir, err := wm.EnsureWorktree(item.Number, baseBranch, skipUpdate, wtOpts...)
	if err != nil {
		var diverged *BranchDivergedError
		if errors.As(err, &diverged) {
			// #2295 R3: the branch and its remote each hold something the other lacks. Pause
			// before any work; no retry or failure bookkeeping — nothing ran.
			e.pauseForBranchDivergence(item, diverged)
			releaseLock()
			return nil
		}
		releaseLock()
		return fmt.Errorf("setting up worktree for %s/%s: %w", owner, repo, err)
	}

	// If a PR exists and its base branch doesn't match the resolved base, update it.
	e.syncPRBase(item, baseBranch)
	// Ensure .env is excluded from git stash before any stash runs, so the symlink
	// created by symlinkEnvIfEnabled is never captured and never causes stash-pop conflicts.
	e.ensureEnvExcluded(item.Number, workDir)

	// R5: If Claude already completed (commits exist) but PR creation failed in the
	// previous invocation, attempt PR creation before re-invoking Claude. This avoids
	// running Claude redundantly when the worktree already has the necessary commits.
	if stage.CreateDraftPR {
		if r5Snap, r5Err := e.store.Get(repoStr, item.Number); r5Err == nil && r5Snap.PRCreationFailed(stage.Name) {
			// Empty-coordinator self-heal (issue #921): reaching this branch already
			// proves Claude completed this Implement stage at least once and still
			// produced zero commits, so — unlike the primary finalizeStageOutcome
			// guard — there is no hybrid-parent risk in checking unconditionally here.
			// This lets an issue already stuck mid-retry-cycle (e.g. from before this
			// fix shipped) recover to Done on its next poll instead of continuing to
			// hammer ensureDraftPR toward escalation.
			if stage.Name == "Implement" && hasLabel(item.Labels, "fabrik:children-spawned") {
				if ahead, aErr := commitsAheadOfBase(workDir, baseBranch, item.Number); aErr == nil && ahead == 0 {
					releaseLock()
					e.store.Apply(itemstate.StageRetryCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
					e.store.Apply(itemstate.EngineUnpaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
					e.handleNoWorkNeeded(board, item, stage)
					return nil
				}
			}
			r5PRNum, r5PRErr := e.ensureDraftPR(item, baseBranch)
			if r5PRErr == nil && r5PRNum > 0 {
				// PR created successfully — advance without re-running Claude.
				releaseLock()
				e.store.Apply(itemstate.StageRetryCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
				e.store.Apply(itemstate.EngineUnpaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
				if stage.MarkPRReadyOnComplete && e.markPRReady(item, r5PRNum) {
					// Zero-ahead push guard (#2089) paused the item: skip completion.
					return nil
				}
				e.handleStageComplete(ctx, board, item, stage)
				return nil
			}
			// PR still failing — count against MaxRetries and potentially escalate.
			if e.cfg.MaxRetries > 0 {
				e.store.Apply(itemstate.StageRetryIncremented{Repo: repoStr, Number: item.Number, StageName: stage.Name})
				var count int
				if r5CountSnap, r5CountErr := e.store.Get(repoStr, item.Number); r5CountErr == nil {
					count = r5CountSnap.Attempts(stage.Name)
				}
				if count >= e.cfg.MaxRetries {
					e.escalatePRCreationFailure(item, stage, baseBranch)
					releaseLock()
					return nil
				}
			}
			// Below threshold — release lock and let cooldown expire before next retry.
			releaseLock()
			return nil
		}
	}

	// If this is a read-only stage, stash any unexpected dirty state (including
	// untracked files) before invocation so the stage sees a clean worktree, and
	// restore it afterward.
	stashed := false
	if stage.ReadOnly {
		statusCmd := exec.Command("git", "status", "--porcelain")
		statusCmd.Dir = workDir
		if out, err := statusCmd.Output(); err == nil && len(strings.TrimSpace(string(out))) > 0 {
			e.logf(item.Number, "warn", "worktree dirty before read-only stage %q — stashing changes\n", stage.Name)
			msg := fmt.Sprintf("fabrik: auto-stash before stage %q for issue #%d", stage.Name, item.Number)
			stashCmd := exec.Command("git", "stash", "push", "-u", "-m", msg)
			stashCmd.Dir = workDir
			if stashOut, stashErr := stashCmd.CombinedOutput(); stashErr != nil {
				e.logf(item.Number, "warn", "could not stash: %s\n", strings.TrimSpace(string(stashOut)))
			} else {
				e.logf(item.Number, "info", "stashed: %s\n", strings.TrimSpace(string(stashOut)))
				stashed = true
			}
		}
	}

	// Decide whether this run resumes the stage's saved session (ADR 2300). It is
	// computed here so a fresh re-entry also gets the stage's own previous output
	// as context (R4), and logged just before the invoke below.
	//
	// stageInputs fingerprints what this run will see, so an unchanged re-dispatch
	// of an oversized session starts fresh (#2395); dispatching this stage also
	// ends any other stage's episode (the column-change reset).
	runInputs := computeStageInputs(item, workDir)
	e.clearOtherStageDispatches(item, stage.Name)
	sessDecision := e.decideSessionResumeWith(item, stage, sessionStageDispatch, !lastAttempt.IsZero(), &runInputs)

	// Write context files after any stash so they are present for Claude but
	// not captured in the stash. Errors are non-fatal.
	e.writeContextFilesWithCurrent(item, stage, workDir, false, sessDecision.freshOverSaved())
	e.symlinkEnvIfEnabled(item.Number, workDir)

	// Pre-Implement step: spawn child issues declared in the Plan output before
	// invoking Claude. Only runs for the Implement stage.
	if stage.Name == "Implement" {
		spawned, spawnErr := e.preImplement(ctx, board, item)
		if spawnErr != nil {
			releaseLock()
			// Either a fatal error (preImplement already added fabrik:paused;
			// wait for user to re-advance) or errPreImplementDeferred (recovery
			// of the #982 stale-snapshot inconsistency was inconclusive; the
			// parent is not paused and will be retried on a subsequent poll).
			return nil
		}
		if spawned {
			// Children just created. checkDependencies will apply fabrik:blocked
			// on the next poll cycle; skip the Claude invocation for now.
			releaseLock()
			return nil
		}
	}

	// Review and Validate may declare a mid-flight spawn in their output, and
	// spawnChildren needs a board project ID. Both IDs empty is a deferral, but
	// discovering that after Claude has run would drop the stage's output, so
	// defer before invoking (#2396). The engine's ID is never cleared once set,
	// so a check that passes here cannot fail later in spawnChildren.
	if stage.Name == "Review" || stage.Name == "Validate" {
		if _, pidErr := e.writeProjectID(board); pidErr != nil {
			releaseLock()
			return nil
		}
	}

	// Invoke Claude Code in the issue's worktree.
	resume := sessDecision.Resume
	e.applySessionDecision(item, sessDecision)

	// Pre-audit snapshot: capture refs in all registered repos before Claude runs.
	// Only taken for non-read-only, non-unrestricted stages (write-capable stages).
	// In single-repo projects this produces a one-entry map; crossRepoViolations
	// filters out the active repo, so no false positives are generated.
	var preAuditSnapshot map[string]map[string]string
	if !stage.ReadOnly && !hasUnrestrictedLabel(item) && e.cfg.WorktreeBoundaryAudit {
		preAuditSnapshot = e.snapshotAllRepoRefs(item.Number)
	}

	output, completed, usage, totalMultiple, err := e.runInvocationWithExtension(ctx, item, stage, baseBranch, workDir, resume)

	// Post-audit: compare ref snapshot taken before Claude ran against current state.
	// Any new or changed ref in a non-active repo is a boundary violation.
	if preAuditSnapshot != nil {
		postAuditSnapshot := e.snapshotAllRepoRefs(item.Number)
		if violations := crossRepoViolations(preAuditSnapshot, postAuditSnapshot, repoStr); len(violations) > 0 {
			e.handleBoundaryViolation(owner, repo, repoStr, item, stage, violations, releaseLock)
			return nil
		}
	}
	// Report cumulative budget across all extensions in stats footer.
	usage.MaxTurns = totalMultiple * stage.MaxTurns

	e.finalizeStageOutcome(stageOutcomeParams{
		ctx:             ctx,
		board:           board,
		item:            item,
		stage:           stage,
		owner:           owner,
		repo:            repo,
		repoStr:         repoStr,
		baseBranch:      baseBranch,
		workDir:         workDir,
		output:          output,
		completed:       completed,
		usage:           usage,
		invokeErr:       err,
		release:         releaseLock,
		stashed:         stashed,
		workerStartedAt: workerStartedAt,
		inputs:          runInputs,
	})

	return nil
}

// handleCleanupStage handles a cleanup-stage item: removes the worktree (if this is
// an issue, not a PR), marks the stage complete, and clears the fabrik:extend-turns
// label (this is the designated removal site — the label persists across all
// intermediate stages so the operator can apply it once and have it take effect
// until Done). No lock, no Claude invocation, no comment processing is needed for
// cleanup stages; the caller returns immediately after this call.
func (e *Engine) handleCleanupStage(item gh.ProjectItem, stage *stages.Stage, repoStr string) {
	completeLabel := fmt.Sprintf("stage:%s:complete", stage.Name)
	for _, label := range item.Labels {
		if label == completeLabel {
			return
		}
	}

	// A closed item's pause pair is cleared first (#2459): the completion label
	// is the only stop on re-admission, so applying it before a failed removal
	// would strand the pause labels for good. On failure, back off and retry the
	// whole cleanup next poll.
	if e.closedCleanupItem(item, stage) && !e.clearPauseOnClosedCleanup(item) {
		e.deferClosedCleanup(repoStr, item)
		return
	}

	// A PR merged outside Fabrik closes the item and the board moves it to Done
	// before the Validate terminal path can run, so record the landing here
	// (#2628): after the pause clearing and before the worktree removal and the
	// completion label, for the same retry reason.
	if e.closedCleanupItem(item, stage) && !e.fillMergedLandingLabelsOnClosedCleanup(item) {
		e.deferClosedCleanup(repoStr, item)
		return
	}

	// Issues have worktrees; PRs on the board do not — skip the removal for PRs.
	if !item.IsPR {
		wm := e.worktreesFor(item.Repo)
		wtDir := wm.WorktreeDir(item.Number)
		statusCmd := exec.Command("git", "status", "--porcelain")
		statusCmd.Dir = wtDir
		if out, err := statusCmd.Output(); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if line == "" {
					continue
				}
				path := strings.TrimSpace(line[2:])
				if isEngineManagedPath(path) {
					continue
				}
				e.logf(item.Number, "warn", "worktree dirty at cleanup — uncommitted changes will be discarded\n")
				break
			}
		}

		if err := wm.CleanupWorktree(item.Number, false); err != nil {
			e.logf(item.Number, "warn", "could not clean up worktree: %v\n", err)
		}
	}

	e.removeStageDispatches(item)

	e.addLabel(item, completeLabel)

	// Called unconditionally (not guarded by hasLabel) because cleanup items are
	// dispatched from shallow board items (labels(first:15)) and the label may be
	// present on GitHub without appearing in item.Labels. ErrNotFound = already gone
	// (removeLabel treats it as success and still syncs the cache).
	e.removeLabel(item, "fabrik:extend-turns")

	// Auto-archiving of Done items is not currently performed (see #1035).

	// Record CooldownAt["periodic-re-eval"] so itemMayNeedWork suppresses
	// deep-fetches for this terminal item during the cooldown window.
	cooldown := e.githubRecheckInterval()
	e.store.Apply(itemstate.CooldownRecorded{
		Repo:   repoStr,
		Number: item.Number,
		Reason: reasonPeriodicReEval,
		Until:  e.now().Add(cooldown),
	})
	e.store.Apply(itemstate.InvocationRecorded{
		Repo:      itemOwnerRepoString(item, e.defaultRepo()),
		Number:    item.Number,
		Completed: true,
	})
}

// acquireLockAndVerify acquires the per-issue lock label and starts the heartbeat,
// resolves any lock conflict via lock-then-verify lexicographic tie-break, and
// finally adds the stage's in_progress label. release is idempotent and removes
// whichever of the lock/in_progress labels were actually acquired; the caller must
// invoke it when fully done with this issue+stage (completed, permanently failed,
// or paused) — NOT on every processItem return, so the issue stays locked through
// cooldown retries. workerDone is non-nil only when the lock label was acquired;
// the caller owns closing it (heartbeat shutdown) once processing ends. When ok is
// false, this instance lost the lock-then-verify tie-break against a competing
// instance and release has already been called — the caller must return immediately
// without calling release again.
//
// lockErr is non-nil (with ok=false and a no-op release) when the lock label
// could not be written: the caller must not spawn a worker (#2393, ADR 2393). It
// is checked before any other side effect, so no in_progress write is attempted.
func (e *Engine) acquireLockAndVerify(ctx context.Context, item gh.ProjectItem, stage *stages.Stage, owner, repo, repoStr, lockLabel string) (release func(), workerStartedAt time.Time, workerDone chan struct{}, ok bool, lockErr error) {
	lockAcquired := false
	workerStartedAt = time.Now()
	lockEcho := e.reserveLabelAdd(item, lockLabel, "")
	lockAddErr := e.client.AddLabelToIssue(owner, repo, item.Number, lockLabel)
	if lockAddErr != nil && e.reconcileLabelWrite(item, lockLabel, true, lockAddErr) == labelWriteApplied {
		lockAddErr = nil // the lock landed behind a 5xx: proceed as its holder (#2550)
	}
	if err := lockAddErr; err != nil {
		lockEcho.Cancel()
		if !e.lockWriteRefusalDisabled.Load() {
			return func() {}, workerStartedAt, nil, false, err
		}
		e.logf(item.Number, "warn", "could not add lock label: %v\n", err)
	} else {
		lockAcquired = true
		e.store.Apply(itemstate.LocalLockAcquired{
			Repo:       repoStr,
			Number:     item.Number,
			User:       e.lockIdentity(),
			AcquiredAt: workerStartedAt,
			Worker:     &itemstate.WorkerHandle{StageName: stage.Name, StartedAt: workerStartedAt, LastSignAt: workerStartedAt, Kind: itemstate.WorkerKindStageRun},
		})
		e.syncLabelAdd(item, lockLabel, true)
		workerDone = make(chan struct{})
		e.startHeartbeat(ctx, repoStr, item.Number, workerDone)
	}

	inProgressLabel := fmt.Sprintf("stage:%s:in_progress", stage.Name)
	inProgressAdded := false

	// release is called when we're truly done with this issue+stage (completed,
	// permanently failed, or paused). Defined here (before in_progress is added)
	// so the lock-then-verify loser path can call it safely with inProgressAdded
	// still false.
	release = func() {
		if lockAcquired {
			e.removeLockLabel(owner, repo, item.Number, lockLabel)
			e.store.Apply(itemstate.LocalLockReleased{
				Repo:   itemOwnerRepoString(item, e.defaultRepo()),
				Number: item.Number,
			})
		}
		if inProgressAdded {
			e.removeInProgressLabel(owner, repo, item.Number, stage.Name)
		}
		// The worker is done. If nothing replaced "<Stage> · running" (the stage
		// ended into a state with no line of its own: a failure, an auto-advance
		// still pending), the card is idle, not running — drop the stale line.
		// Display-only (#2048).
		e.clearStatusLineIfShowing(item, statusLineStageRunning(stage.Name))
	}

	// Lock-then-verify: after acquiring our lock, wait briefly to let a
	// competing instance place its own lock, then re-check. If another
	// fabrik:locked:* label is present, apply lexicographic tie-breaking:
	// lower username wins (keeps lock and proceeds); higher username loses
	// (releases lock and skips this cycle). This is deterministic — exactly
	// one instance wins any conflict. Note: identical usernames are unsupported
	// and treated as "win" (both proceed), consistent with single-instance use.
	if lockAcquired {
		time.Sleep(lockVerifyDelay)
		// Lock verification needs live labels, not cached state — another instance
		// may have written its lock label in the window since we read from cache.
		labels, err := e.liveLabels(owner, repo, item.Number)
		if err != nil {
			e.logf(item.Number, "warn", "could not re-fetch labels for lock verify: %v\n", err)
		} else {
			for _, label := range labels {
				if strings.HasPrefix(label, "fabrik:locked:") && label != lockLabel {
					competing := strings.TrimPrefix(label, "fabrik:locked:")
					if e.lockIdentity() > competing {
						e.logf(item.Number, "skip", "lock conflict with %q — yielding (lexicographic tie-break)\n", competing)
						release()
						return release, workerStartedAt, workerDone, false, nil
					}
					e.logf(item.Number, "info", "lock conflict with %q — proceeding as winner\n", competing)
					break
				}
			}
		}
	}

	inProgressEcho := e.reserveLabelAdd(item, inProgressLabel, "")
	inProgressErr := e.client.AddLabelToIssue(owner, repo, item.Number, inProgressLabel)
	if inProgressErr != nil && e.reconcileLabelWrite(item, inProgressLabel, true, inProgressErr) == labelWriteApplied {
		inProgressErr = nil // landed behind a 5xx: release() must remove it (#2550)
	}
	if err := inProgressErr; err != nil {
		inProgressEcho.Cancel()
		e.logf(item.Number, "warn", "could not add in_progress label: %v\n", err)
	} else {
		inProgressAdded = true
		e.syncLabelAdd(item, inProgressLabel, true)
	}
	// Display-only status line (#2048). Cleanup stages never reach here (they
	// return from handleCleanupStage earlier); the Done move itself clears the
	// line, so this guard is only defensive.
	if !stage.CleanupWorktree {
		e.setStatusLine(item, statusLineStageRunning(stage.Name))
	}

	return release, workerStartedAt, workerDone, true, nil
}

// runInvocationWithExtension resolves invocation options (model/effort overrides,
// kill-grace windows, initial turn budget) and runs the Claude invocation loop,
// re-invoking with --resume when max_turns is hit and progress is detected. The
// hard cap is 3× stage.MaxTurns total across all invocations. totalMultiple
// reports how many budget multiples were ultimately used, so the caller can
// compute a cumulative-budget stats footer.
func (e *Engine) runInvocationWithExtension(ctx context.Context, item gh.ProjectItem, stage *stages.Stage, baseBranch, workDir string, resume bool) (output string, completed bool, usage TokenUsage, totalMultiple int, err error) {
	// Check the account-wide usage-limit hold gate before building InvokeOptions
	// or consuming any armed stall hint (#1146) — consumeStallHint destructively clears
	// StallHintPending, so it must not run on a dispatch that will never actually invoke
	// Claude. Otherwise a detected stall's one-shot corrective hint would be silently
	// discarded here and never reach any invocation at all.
	if _, usageLimited := e.claudeUsageLimitedUntilTime(e.now()); usageLimited {
		e.logf(item.Number, "claude-limit", "Claude usage limited; dispatch held account-wide; skipping invocation")
		err = &claudeUsageLimitError{Message: "account usage limit active"}
		return output, completed, usage, totalMultiple, err
	}

	// R13: the worktree's own .claude/settings.json (and settings.local.json,
	// mirroring the startup preflight's file coverage for the user/project
	// layers — Claude Code's own settings resolution merges both) is
	// repo-resident content Fabrik cannot see at engine startup
	// (checkAPIKeyHelper only covers the managed-policy/user/fabrikDir-project
	// layers). Check it here, before building InvokeOptions or consuming the
	// stall hint, for the same reason as the usage-limit hold gate above — this
	// dispatch will never actually invoke Claude if apiKeyHelper is set.
	// Detection here fails only this invocation (via apiKeyHelperDetectedError,
	// mirroring claudeUsageLimitError's shape); it is deliberately not a stage
	// failure — see handleAPIKeyHelperDetected.
	if found, warns := findAPIKeyHelper([]settingsLayer{
		{layer: "worktree", path: filepath.Join(workDir, ".claude", "settings.json")},
		{layer: "worktree", path: filepath.Join(workDir, ".claude", "settings.local.json")},
	}); found != nil {
		e.logf(item.Number, "warn", "apiKeyHelper detected in worktree settings %s; skipping invocation\n", found.path)
		err = &apiKeyHelperDetectedError{Layer: found.layer, Path: found.path}
		return output, completed, usage, totalMultiple, err
	} else {
		for _, w := range warns {
			e.logf(item.Number, "warn", "%s\n", w)
		}
	}

	// ADR 2137: qualify the stage's skill reference against the plugins loaded
	// for the worker, so the prompt names exactly what Claude Code registered.
	// An unresolved reference means this dispatch can never succeed: refuse it
	// before the worker is spawned (did-not-run, like the gates above).
	resolvedStage, resolvedRefs, resolveErr := e.resolveStageSkills(stage, skillKeySkill)
	if resolveErr != nil {
		err = resolveErr
		return output, completed, usage, totalMultiple, err
	}
	stage = resolvedStage
	for _, r := range resolvedRefs {
		e.clearSkillUnresolved(stage.Name, r.Key)
	}

	// #1786: detect declared-vs-resolved toolchain drift (.nvmrc, package.json
	// engines, go.mod toolchain/go directive, .tool-versions) before invoking
	// Claude. Unlike the two checks above, this never skips the invocation —
	// it's a warn-and-continue signal, not a gate. See checkToolchainDrift.
	e.checkToolchainDrift(ctx, item, workDir)

	modelOverride := e.extractModelOverride(item.Number, item.Labels)
	if modelOverride != "" {
		e.logf(item.Number, "model", "using model override %q\n", modelOverride)
	}
	effortOverride := e.extractEffortOverride(item.Number, item.Labels)
	if effortOverride != "" {
		e.logf(item.Number, "effort", "using effort override %q\n", effortOverride)
	}
	// Resolve effective kill-grace windows for this stage. Stage-level values override
	// engine defaults; -1 is the sentinel for "skip this signal step" (sigint: 0s in YAML).
	sigIntGrace := stage.KillGrace.SigInt
	if stage.KillGrace.SigIntRaw == "" {
		sigIntGrace = 0 // let effectiveKillGrace apply engine default
	} else if sigIntGrace == 0 {
		sigIntGrace = -1 // "0s" explicit → skip SIGINT (sentinel)
	}
	sigTermGrace := stage.KillGrace.SigTerm
	if stage.KillGrace.SigTermRaw == "" {
		sigTermGrace = 0 // let effectiveKillGrace apply engine default
	} else if sigTermGrace == 0 {
		sigTermGrace = -1 // "0s" explicit → skip SIGTERM (sentinel)
	}
	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	opts := InvokeOptions{
		ModelOverride:     modelOverride,
		EffortOverride:    effortOverride,
		BaseBranch:        baseBranch,
		SigIntGrace:       sigIntGrace,
		SigTermGrace:      sigTermGrace,
		OnPIDReady:        func(pid int) { e.store.Apply(itemstate.WorkerPIDSet{Repo: repoStr, Number: item.Number, PID: pid}) },
		OnTurn:            e.liveTurnRecorder(repoStr, item.Number),
		CorrectiveHint:    e.consumeStallHint(repoStr, item.Number, stage.Name),
		FabrikRepo:        e.defaultRepo(),
		MaxResumeFailures: e.cfg.MaxResumeFailures,
	}

	// Snapshot extend-turns presence before any FetchItemDetails re-fetches (which
	// refresh item.Labels). Using a stable boolean ensures the first-budget calc is
	// consistent regardless of what a mid-loop re-fetch changes in item.Labels.
	hadExtendTurnsLabel := hasExtendTurnsLabel(item)

	// Determine initial turn budget. When fabrik:extend-turns is present the first
	// invocation gets a 2× budget (pre-granted extension, no progress check needed).
	firstBudget := stage.MaxTurns
	totalMultiple = 1
	if hadExtendTurnsLabel && stage.MaxTurns > 0 {
		firstBudget = 2 * stage.MaxTurns
		totalMultiple = 2
	}
	baseline := snapshotBaseline(stage, item, workDir)

	currentBudget := firstBudget
	for {
		opts.MaxTurnsOverride = currentBudget
		// Re-resolve on every iteration, not just once before the loop: resume
		// flips to true below (#1288) once the extend-turns loop continues a
		// session, and resolveFabrikEnvOpts's CreateDraftPR gate is resume-aware
		// specifically so a PR that came to exist between iterations (e.g. a
		// human or bot pushed one to fabrik/issue-N while this loop was still
		// running) is picked up on the next invocation rather than staying
		// pinned to the pre-loop resolution for the rest of this call.
		opts.FabrikRoot, opts.PRNumber = e.resolveFabrikEnvOpts(item, stage, resume)
		// The account-wide Claude authentication hold (ADR 2642): the innermost gate,
		// where the half-open probe is claimed. A refusal is a pre-spawn did-not-run.
		admit, authProbe := e.claudeAuthGate(e.now())
		if !admit {
			e.logf(item.Number, "claude-auth", "Claude authentication hold active; skipping invocation\n")
			err = authHeldRefusal()
			break
		}
		var invOutput string
		var invUsage TokenUsage
		invOutput, completed, invUsage, err = e.claude.Invoke(ctx, stage, item, nil, resume, workDir, opts)
		output += invOutput
		usage = addTokenUsage(usage, invUsage)
		if claudeProcessStarted(err) {
			e.noteClaudeStarted(item)
		}
		e.observeAuthOutcome(item.Number, authObservedErr(err, completed), authProbe)

		var limitErr *claudeUsageLimitError
		if errors.As(err, &limitErr) {
			e.activateClaudeUsageLimit(item.Number, limitErr, e.now())
		} else if err == nil {
			// Only a successful invocation is evidence the limit has cleared (ADR-1120's
			// "early clear on success"). A generic, unrelated error proves nothing about
			// account-wide usage-limit state and must not clear it — doing so unconditionally
			// would race with a concurrently-running worker that just activated the
			// usage-limit hold, undoing it moments after detection.
			e.clearClaudeUsageLimit("stage invocation reached Claude")
		}

		hitLimit := !completed && err == nil && stage.MaxTurns > 0 && invUsage.TurnsUsed >= currentBudget
		if !hitLimit || totalMultiple >= 3 {
			break
		}
		issueLogf := func(tag, format string, args ...any) {
			e.logf(item.Number, tag, format, args...)
		}
		hasProgress, progressErr := detectProgress(ctx, stage, &item, baseline, workDir, e.client, issueLogf)
		if progressErr != nil {
			e.logf(item.Number, "extend-turns", "progress check failed: %v\n", progressErr)
			break
		}
		if !hasProgress {
			break
		}
		totalMultiple++
		currentBudget = stage.MaxTurns
		e.logf(item.Number, "extend-turns", "extending to %d× budget (%d turns used)\n", totalMultiple, usage.TurnsUsed)
		resume = true
	}

	return output, completed, usage, totalMultiple, err
}

// stageOutcomeParams bundles the inputs finalizeStageOutcome needs to interpret a
// completed Claude invocation and drive the issue to its next state (PR creation,
// stage completion, blocked-on-input, or retry/escalation).
type stageOutcomeParams struct {
	ctx             context.Context
	board           *gh.ProjectBoard
	item            gh.ProjectItem
	stage           *stages.Stage
	owner, repo     string
	repoStr         string
	baseBranch      string
	workDir         string
	output          string
	completed       bool
	usage           TokenUsage
	invokeErr       error
	release         func()
	stashed         bool
	workerStartedAt time.Time
	inputs          stageInputs // what the run saw, recorded with the dispatch (#2395)
}

// finalizeStageOutcome runs everything that happens after a Claude invocation
// returns: stats logging, restoring any stash, recording attempt/invocation state,
// posting output, handling the FABRIK_PR_CREATE marker, and routing to PR
// creation, stage completion, blocked-on-input, or retry/escalation depending on
// how the stage concluded.
func (e *Engine) finalizeStageOutcome(p stageOutcomeParams) {
	item := p.item
	stage := p.stage
	owner, repo := p.owner, p.repo
	repoStr := p.repoStr
	baseBranch := p.baseBranch
	workDir := p.workDir
	output := p.output
	completed := p.completed
	usage := p.usage
	err := p.invokeErr
	releaseLock := p.release

	// R3 detection (#1782): computed on the raw, pre-strip output — before the
	// ISSUE_UPDATE/PR_CREATE/spawn-block stripping below removes structural
	// content unrelated to this defect (e.g. Specify's updated-body block,
	// which is deliberately moved to the issue body and stripped from the
	// posted comment; that legitimate emptiness must not be misreported as a
	// missing artifact). interpretClaudeResult already forced completed=false
	// upstream when this is true; this recomputation exists only to drive the
	// distinct first-detection comment and escalation cause below, using the
	// exact same predicate so the two can never disagree.
	artifactMissing := artifactMissingOnComplete(output)

	if line := formatStatsLogLine(usage); line != "" {
		e.logf(item.Number, "stats", "%s\n", line)
	}
	func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.totalTokens = addTokenUsage(e.totalTokens, usage)
	}()

	// Restore any stashed changes now that the read-only stage has finished.
	if p.stashed {
		popCmd := exec.Command("git", "stash", "pop")
		popCmd.Dir = workDir
		if popOut, popErr := popCmd.CombinedOutput(); popErr != nil {
			e.logf(item.Number, "warn", "could not pop stash: %s\n", strings.TrimSpace(string(popOut)))
		} else {
			e.logf(item.Number, "info", "stash restored after read-only stage\n")
		}
	}
	// Record attempt time only if Claude actually ran.
	// Known start failures (binary not found, command not found, etc.) do not
	// stamp StageAttempted; their retry owns its own admission cooldown and
	// consecutive-failure hold instead (start_failure.go, #2499).
	//
	// Hoisted above the cancellation early-out below (R8/#1393): a
	// shutdown-triggered cancellation needs claudeRan to decide whether to
	// commit-and-push in-progress work before returning, using the same test
	// the ordinary claudeRan && !completed && !stage.ReadOnly gate uses later
	// in this function.
	claudeRan := err == nil
	if err != nil {
		// Default to "Claude ran" for errors, and only treat specific
		// start-failure types as "did not run" (isClaudeStartFailure).
		claudeRan = !isClaudeStartFailure(err)
	}

	if err != nil {
		// Several outcomes below return before the end-of-run bookkeeping that
		// records the durable continuation signal (ADR 2300). A run that really
		// executed Claude and ended without the stage-complete marker leaves the
		// session open, so record that here too: otherwise a stage re-entered
		// under resume_session: fresh/auto whose new session dies on a usage
		// limit, an api_error, a skill load failure or a cancellation would still
		// read as closed and discard the new session again. A pre-spawn refusal
		// (apiKeyHelper, unresolved skill) touched no session and is left alone.
		var preSpawnAPIKey *apiKeyHelperDetectedError
		var preSpawnSkill *skillUnresolvedError
		if claudeRan && !errors.As(err, &preSpawnAPIKey) && !errors.As(err, &preSpawnSkill) && !isAuthHeldRefusal(err) {
			e.markSessionClosed(item, stage.Name, false)
		}
		if p.ctx.Err() != nil {
			e.logf(item.Number, "skip", "cancelled during claude invocation\n")
			// R8 (#1393): commit and push any uncommitted work before releasing
			// the lock, so a shutdown-triggered cancellation (daemon_shutdown,
			// user_stop, or any future cancellation reason) doesn't silently
			// discard in-progress changes the way it did before this issue.
			// completed is always false here — the invocation never reached a
			// FABRIK_STAGE_COMPLETE marker — so this mirrors the
			// claudeRan && !completed && !stage.ReadOnly gate used by the
			// ordinary (non-cancelled) path further down. Read-only stages have
			// nothing to commit: any dirty state was already restored by the
			// stash pop above.
			if claudeRan && !stage.ReadOnly {
				e.commitWIP(workDir, item.Number, stage.Name)
				wm := e.worktreesFor(item.Repo)
				if pushErr := e.pushBranchOnCancel(item, wm); errors.Is(pushErr, ErrPushSkippedPRMerged) {
					e.logf(item.Number, "push", "branch not pushed after cancellation: %v\n", pushErr)
				} else if pushErr != nil {
					e.logf(item.Number, "warn", "could not push branch after cancellation: %v\n", pushErr)
				}
			}
			releaseLock()
			return
		}
		e.logf(item.Number, "warn", "claude invocation issue: %v\n", err)

		// A Claude usage-limit exit is not a stage failure — the stage never ran.
		// Route to a dedicated handler that records StageAttempted (so the normal
		// dispatch cooldown applies, preventing a tight retry loop against the
		// limit) but never StageRetryIncremented, and never stage:<name>:failed
		// or fabrik:paused. See claudeUsageLimitError in claude.go.
		var limitErr *claudeUsageLimitError
		if errors.As(err, &limitErr) {
			e.handleUsageLimitExit(p, limitErr)
			return
		}

		// An unusable Claude login (ADR 2642) is account-wide and not a stage
		// failure either: no retry is charged, nothing is paused or labelled.
		var authErr *claudeAuthFailedError
		if errors.As(err, &authErr) {
			e.handleAuthFailedExit(p, authErr)
			return
		}

		// apiKeyHelper detected in the worktree's own settings (R13) is likewise
		// not a stage failure — see apiKeyHelperDetectedError in this file.
		var apiKeyErr *apiKeyHelperDetectedError
		if errors.As(err, &apiKeyErr) {
			e.handleAPIKeyHelperDetected(p, apiKeyErr)
			return
		}

		// A stage skill reference no loaded plugin provides (ADR 2137) is
		// likewise a did-not-run: no retry consumed, no failed/paused label.
		var skillErr *skillUnresolvedError
		if errors.As(err, &skillErr) {
			e.handleSkillUnresolved(item, stage, repoStr, skillErr, true)
			p.release()
			return
		}

		// The stage's own skill ran but failed to load in the worker (#2138,
		// ADR-2138): the worker had no instructions, so whatever marker it printed
		// is not a completion. Did-not-run shape — no retry consumed, no
		// stage:<name>:failed, no commitWIP/push — but, unlike the pre-flight case
		// above, it cannot self-heal, so the item is paused for a human. The
		// read-only stash restore already ran above this switch.
		var skillLoadErr *claudeSkillLoadError
		if errors.As(err, &skillLoadErr) {
			e.handleSkillLoadFailed(item, stage, skillKeySkill, skillLoadErr)
			p.release()
			return
		}

		// A transient Anthropic-side api_error exit is likewise not a stage
		// failure — the stage never ran. See claudeAPIErrorExit in claude.go
		// and #1458.
		var apiErrExit *claudeAPIErrorExit
		if errors.As(err, &apiErrExit) {
			e.handleAPIErrorExit(p, apiErrExit)
			return
		}
	}

	// A Claude turn-limit exit (CLI subtype error_max_turns) is not a genuine
	// fault — it is an incomplete, resumable run that made real progress and
	// will continue via the existing retry/cooldown path. Unlike the
	// usage-limit case above, this does NOT short-circuit: StageAttempted,
	// commitWIP, the branch push, and StageRetryIncremented/MaxRetries
	// escalation all still run exactly as they do today for any other
	// incomplete run. turnLimited only changes what feeds the
	// InvocationRecorded write below, so history/TUI can render this as
	// incomplete-but-resumable rather than as an error. See claudeTurnLimitError
	// in claude.go and ADR-1178.
	var turnLimitErr *claudeTurnLimitError
	turnLimited := errors.As(err, &turnLimitErr)

	// A consecutive resume-failure exit (#1414) is likewise not a genuine
	// fault in the sense max_retries exists to catch — the session pointer,
	// not the stage's own work, is the suspected cause. Unlike the
	// usage-limit/api_error "did-not-run" family, this does NOT short-circuit
	// either: a resume failure may follow real work, so commitWIP, the
	// branch push, and InvocationRecorded all still run exactly as they do
	// for any other incomplete run — mirroring turnLimited's shape, not
	// handleUsageLimitExit's early return. It IS exempted from
	// StageRetryIncremented below, for every consecutive failure up to
	// MaxResumeFailures (not only the one that abandons the session) — the
	// mechanism exists to guarantee a cold-start attempt, so it must not be
	// starved by the very failures it is counting. See claudeResumeFailureError
	// in claude.go and ADR-1414.
	var resumeFailErr *claudeResumeFailureError
	resumeFailed := errors.As(err, &resumeFailErr)

	// A tool-permission-denial exit (#1523) is likewise not a genuine fault in
	// the sense max_retries exists to catch — a local permission
	// misconfiguration, not the stage's own work, is the cause. Unlike the
	// usage-limit/api_error "did-not-run" family, this does NOT short-circuit
	// either: the CLI exits cleanly and real work may have happened before the
	// denial, so commitWIP, the branch push, and InvocationRecorded all still
	// run exactly as they do for any other incomplete run — mirroring
	// turnLimited/resumeFailed's shape. It IS exempted from
	// StageRetryIncremented below, bounded instead by its own
	// ToolsDeniedRetries/MaxToolsDeniedRetries counter (R2/R5). See
	// claudeToolsDeniedError in claude.go and ADR-1523.
	var toolsDeniedErr *claudeToolsDeniedError
	toolsDenied := errors.As(err, &toolsDeniedErr)

	// Any invocation reaching this point actually ran Claude and was not itself
	// classified as a usage-limit exit (success, blocked-on-input, no-work-needed,
	// genuine failure/retry, and PR-creation failure alike) — clear the gate label
	// if present. A subsequent genuine failure is still tracked independently via
	// stage:<name>:failed/MaxRetries, so clearing here rather than only on success
	// is safe and correctly signals "not currently limited."
	if hasLabel(item.Labels, "fabrik:claude-limit") {
		e.removeLabel(item, "fabrik:claude-limit")
	}
	if hasLabel(item.Labels, "fabrik:api-key-helper-detected") {
		e.removeLabel(item, "fabrik:api-key-helper-detected")
	}
	// This invocation only proved the stage's own `skill` resolves; the label is
	// stage-wide and may stand for a bad comment_skill/ci_fix_skill/rebase_skill.
	// Clear it only when every reference resolves (as the comment path does), or
	// the comment-once gate would re-post the failure on each later comment cycle.
	if hasLabel(item.Labels, skillUnresolvedLabel) {
		if _, _, allErr := e.resolveStageSkills(stage); allErr == nil {
			e.removeLabel(item, skillUnresolvedLabel)
		}
	}
	// A skill-load failure short-circuited above, so this invocation's skill
	// loaded (or none was configured): drop a stale warnings-panel entry (#2138).
	if stage.Skill != "" {
		e.clearSkillLoadFailed(stage.Name, skillKeySkill)
	}
	// fabrik:tools-denied is gated on !toolsDenied — unlike the two labels
	// above, this invocation itself may BE the condition (toolsDenied does not
	// short-circuit), so clearing unconditionally here would immediately erase
	// the label the branch below is about to apply. R3: cleared only on the
	// next invocation that is not itself classified this way.
	if !toolsDenied && hasLabel(item.Labels, "fabrik:tools-denied") {
		e.removeLabel(item, "fabrik:tools-denied")
	}

	// Capture git metadata for the comment header
	branch, commit, mainSHA, timestamp := captureGitMeta(workDir, baseBranch)

	// Recorded stage outcome (#2394, ADR 2394): a run that finished with the completion
	// marker is recorded durably before its first GitHub write. The record is dropped when
	// this function leaves it unneeded (everything published, or the item paused/failed
	// for another reason) and kept only when publication is incomplete, so the next poll
	// publishes it instead of running the stage again.
	outcomeRec := e.beginStageOutcome(p, output, completed)
	keepOutcome := false
	if outcomeRec != nil {
		defer func() {
			if !keepOutcome {
				e.stageOutcomes.remove(outcomeRec.key())
			}
		}()
	}

	// Check for issue body update markers in stage output.
	bodyFailed := false
	if output != "" {
		if updatedBody := extractUpdatedBody(output); updatedBody != "" {
			e.logf(item.Number, "edit", "updating issue body from stage output\n")
			// Same shared write as the comment-review path (#2346): Store write-through,
			// baseline advance and echo in one step.
			if err := e.updateIssueBody(item, owner, repo, updatedBody); err != nil {
				e.logf(item.Number, "warn", "could not update issue body: %v\n", err)
				bodyFailed = true
			} else if outcomeRec != nil {
				outcomeRec.BodyDone = true
				e.persistOutcome(outcomeRec)
			}
			// Persist the same canonical body as specs/<N>-<slug>/spec.md (ADR 2034).
			// Runs on every round that updates the body — including a blocked one —
			// but not on FABRIK_NO_WORK_NEEDED, where the item goes to Done with no PR.
			// The existing claudeRan push below carries the commit to the remote.
			if !CheckNoWorkNeeded(output) {
				e.persistSpec(item, stage, workDir, updatedBody)
			}
			output = stripMarkers(output, "FABRIK_ISSUE_UPDATE_BEGIN", "FABRIK_ISSUE_UPDATE_END")
		}
	}

	// Process FABRIK_PR_CREATE marker — the Implement skill emits this block to signal
	// that the engine should create the draft PR (with "Closes #N" prepended mechanically).
	// Fires unconditionally (not gated on completed) when CreateDraftPR is enabled.
	var prNumber int
	if stage.CreateDraftPR && output != "" {
		prBlock, prBlockErr := ParsePRCreateBlock(output)
		if prBlockErr != nil {
			// #2091: the stage's work must reach the remote before the pause, so an
			// un-pause resumes on pushed commits instead of redoing them.
			workNote := e.preserveWorkOnMarkerFailure(item, stage, workDir, claudeRan)
			msg := fmt.Sprintf("🏭 **Fabrik — malformed FABRIK_PR_CREATE marker**\n\n%v\n\n%sRemove `fabrik:paused` after fixing the skill output to retry.", prBlockErr, workNote)
			e.postComment(item, msg, false, false) //nolint:errcheck // failure already logged by postComment
			e.addPausedLabelToItem(owner, repo, item, pauseCauseFailed)
			releaseLock()
			return
		} else if prBlock != nil {
			createdPRNum, createErr := e.processPRCreateMarker(p.ctx, item, prBlock, owner, repo, baseBranch, repoStr)
			if createErr != nil {
				// processPRCreateMarker already paused the issue and posted a comment.
				releaseLock()
				return
			}
			prNumber = createdPRNum
			// Strip the marker block from output so it is not posted as a comment.
			output = stripMarkers(output, "FABRIK_PR_CREATE_BEGIN", "FABRIK_PR_CREATE_END")
		}
	}

	// Process FABRIK_SPAWN_CHILD markers on Review/Validate output — the
	// sanctioned route (ADR-1419) for a stage that discovers a blocker
	// mid-flight to declare a spawned child, instead of calling `gh issue
	// create` directly (which the engine would never observe). Parsed
	// directly from this dispatch's own raw output, mirroring the
	// FABRIK_PR_CREATE handling immediately above — Review/Validate are
	// post_to_pr: true stages, so nothing later re-reads their comment the
	// way preImplement re-reads Plan's, and output is this dispatch's own
	// fresh content, never replayed, so a block is processed exactly once by
	// construction (no new idempotency label needed). Routed through the
	// same e.spawnChildren every other spawn origin uses, so board
	// registration, assignment, and the blocked_by edge are identical
	// regardless of which stage originated the spawn (requirement 2).
	//
	// resumable=false (ADR-1583): unlike Plan's immutable, already-posted
	// comment, output here is this dispatch's own fresh Claude generation. A
	// retry of a failed mid-flight spawn redispatches Claude rather than
	// reparsing stored content, so blocks is not guaranteed stable in count,
	// order, or title across that retry — keying a resume marker on
	// blockIndex alone would risk silently resuming the wrong child under a
	// same-numbered but different block (caught in review, PR #1708). This
	// origin therefore always takes the fresh-CreateIssue path, unchanged
	// from before ADR-1583.
	if (stage.Name == "Review" || stage.Name == "Validate") && output != "" {
		blocks, blockErrs := ParseSpawnBlocksDetailed(output)
		if len(blockErrs) > 0 {
			// #2091: a malformed block is surfaced, not dropped. Hold the whole
			// declaration (no spawn), keep the stage's work, then pause —
			// mirroring the FABRIK_PR_CREATE failure branch above.
			workNote := e.preserveWorkOnMarkerFailure(item, stage, workDir, claudeRan)
			_ = e.pauseForMalformedSpawn(item, blockErrs, spawnOriginMidflight, workNote)
			releaseLock()
			return
		}
		if len(blocks) > 0 {
			spawnedIDs, _, spawnErr := e.spawnChildren(p.ctx, p.board, item, owner, repo, blocks, false)
			if spawnErr != nil {
				// spawnChildren already paused the issue and posted its own
				// failure comment — do not also post this stage's own output.
				// (A missing project ID is deferred before Claude runs, above,
				// so it never reaches this branch with output to lose.)
				releaseLock()
				return
			}
			// Strip the raw BEGIN/TITLE/END block(s) before prepending the
			// receipt note — unlike Plan's comment (whose "declared above"
			// note depends on the raw block staying visible), this note is
			// self-contained and already names what was spawned, so leaving
			// the internal marker syntax in a human-facing PR/issue comment
			// would only duplicate that information verbatim.
			output = formatMidflightSpawnReceiptNote(spawnedIDs) + stripSpawnBlocks(output)
		}
	}

	// Strip all Fabrik markers from output before posting as a comment.
	// This must happen after extractUpdatedBody (above) but the raw output is
	// still needed for CheckBlockedOnInput (below), so we strip into a separate
	// variable for posting.
	postOutput := output
	if postOutput != "" {
		postOutput = stripLine(postOutput, "FABRIK_STAGE_COMPLETE")
		postOutput = stripLine(postOutput, "FABRIK_BLOCKED_ON_INPUT")
		postOutput = stripLine(postOutput, "FABRIK_NO_WORK_NEEDED")
		postOutput = stripLine(postOutput, "FABRIK_SUMMARY_BEGIN")
		postOutput = stripLine(postOutput, "FABRIK_SUMMARY_END")
		postOutput = strings.TrimSpace(postOutput)
	}

	// Degenerate-output guard (defense-in-depth for issue #1065): a stage output that
	// reduces to nothing but a bare @file reference or absolute path is never useful to
	// post and must not be treated as a completion, regardless of whether the marker was
	// present. Suppress the post and force completed=false so none of the four downstream
	// branches (no-work, complete-and-advance, blocked-on-input, retry) can advance the
	// stage on this output — it instead falls through to the existing retry/escalate path.
	var degenerateReason string
	if isDegenerateOutput(postOutput) {
		degenerateReason = postOutput
		e.logf(item.Number, "warn", "stage %q produced degenerate output (bare file reference: %q) — not posting, not advancing\n", stage.Name, degenerateReason)
		postOutput = ""
		completed = false
	}

	// Only honor the blocked-on-input and no-work-needed markers if Claude ran without
	// error. If there was an error, treat the run as a retry/failure rather than
	// silently pausing the issue.
	//
	// Computed here (before the eager pre-post ensureDraftPR call below) rather than
	// after it, so the empty-coordinator check folded into noWorkNeeded also gates
	// that eager call — otherwise it fires unconditionally whenever completed &&
	// stage.CreateDraftPR && stage.PostToPR (true for the real Implement stage
	// config) and attempts the doomed CreateDraftPR before this function ever
	// reaches the noWorkNeeded-gated completion branch further down.
	blockedOnInput := err == nil && CheckBlockedOnInput(output)
	noWorkNeeded := err == nil && CheckNoWorkNeeded(output)

	// Empty-coordinator completion (issue #921): a fully-delegated parent that spawned
	// children has no deliverable of its own — its Implement invocation legitimately
	// produces zero commits. Detect that deterministically (rather than relying on
	// Claude to notice and emit FABRIK_NO_WORK_NEEDED, which the skill prompt never
	// taught it to do) and treat it exactly like the no-work-needed path so the
	// existing Done/cleanup machinery handles it instead of attempting a doomed
	// CreateDraftPR call. Gated on completed && stage.Name == "Implement" so this never
	// fires before Claude has had a chance to run — a hybrid parent (children spawned
	// AND its own pending implementation work) must always get that chance; checking
	// commit count only after a completed run is what makes this safe for both cases.
	// commitsAheadOfBase fails safe: any git error leaves noWorkNeeded untouched and
	// falls through to the normal PR-creation path.
	if !noWorkNeeded && completed && stage.Name == "Implement" && hasLabel(item.Labels, "fabrik:children-spawned") {
		if ahead, aErr := commitsAheadOfBase(workDir, baseBranch, item.Number); aErr == nil && ahead == 0 {
			noWorkNeeded = true
		}
	}

	// When completing a stage that posts output to a PR and creates a draft PR,
	// ensure the PR exists before posting so postOutputToPR can find it.
	// Error is intentionally ignored here — failure is caught and escalated in
	// the completion block below, which also retries with the full retry/backoff logic.
	// prNumber may already be set if the FABRIK_PR_CREATE marker path ran above.
	// Skipped for the empty-coordinator case (noWorkNeeded true here) — that path
	// never creates a PR at all.
	if prNumber == 0 && completed && !noWorkNeeded && stage.CreateDraftPR && stage.PostToPR {
		prNumber, _ = e.ensureDraftPR(item, baseBranch)
	}

	// Post Claude's output
	var commentErr error
	if postOutput != "" {
		footer := formatStatsFooter(usage, completed)
		// Gated to the Plan stage because preImplement only ever reads the
		// most-recent comment literally named "Plan" (engine/spawn.go,
		// findStageComment(item.Comments, "Plan")) — a note posted on any
		// other stage's comment would promise a spawn that mechanism will
		// never perform. Later stages receive the Plan comment verbatim as
		// context (.fabrik-context/stage-Plan.md); if a later stage quotes
		// its spawn blocks back, this gate stops that quote from producing a
		// spurious, already-stale note on the wrong stage's comment (#1338
		// review finding). preImplement's own lookup is equally hardcoded to
		// "Plan", so generalizing either one always requires touching both
		// together — there is no silent-drop scenario this gate creates.
		if stage.Name == "Plan" {
			footer = formatSpawnReceiptNote(postOutput) + footer
		}
		// The ready checkpoint (#2394): everything the publication needs is now
		// known, so a retry can post the same comment without Claude.
		e.readyStageOutcome(outcomeRec, workDir, postOutput, footer, branch, commit, mainSHA, timestamp, prNumber)
		commentErr = e.postStageOutput(item, stage.Name, stage.PostToPR, postOutput, footer, branch, commit, mainSHA, timestamp, outcomeRec, false)
	} else {
		e.readyStageOutcome(outcomeRec, workDir, "", "", branch, commit, mainSHA, timestamp, prNumber)
		if outcomeRec != nil {
			outcomeRec.PRCommentDone, outcomeRec.IssueCommentDone = true, true
			e.persistOutcome(outcomeRec)
		}
	}

	// claudeRan was computed above, ahead of the cancellation early-out (R8/#1393).
	if claudeRan {
		// Record that Claude ran. LastAttemptAt is the ONLY write site for this
		// field — it is never refreshed by the deep-fetch defer or any other
		// observation path, which is the structural fix for the #504 regression.
		e.store.Apply(itemstate.StageAttempted{
			Repo:      repoStr,
			Number:    item.Number,
			StageName: stage.Name,
			At:        time.Now(),
			Slice:     isTimeSlice(err, turnLimited),
		})
		// Durable continuation-vs-re-entry signal (ADR 2300): a run that ended
		// without the stage-complete marker leaves the session open, so the next
		// run of this stage resumes it whatever resume_session says — also after
		// a restart, which the in-memory LastAttemptAt cannot promise.
		e.markSessionClosed(item, stage.Name, completed)
		// Count the dispatch whatever its outcome (#2395). Durable completion, not
		// this branch, resets the count.
		e.recordStageDispatch(item, stage.Name, stageDispatchOutcome(completed, err == nil && CheckBlockedOnInput(output), isTimeSlice(err, turnLimited), err), p.inputs)
	}

	// Warn the user when Claude ran without error but produced no output at all.
	// This makes silent stalls visible on the issue without waiting for MaxRetries.
	if claudeRan && err == nil && strings.TrimSpace(output) == "" {
		e.logf(item.Number, "warn", "stage %q ran without error but produced no output\n", stage.Name)
		warnComment := fmt.Sprintf("🏭 **Fabrik — empty stage output**\n\nStage **%s** ran without error but produced no output.", stage.Name)
		e.postItemComment(item, warnComment, true)
	}

	// Commit any uncommitted changes so partial work isn't lost (e.g., max_turns reached).
	// Skip for read-only stages: those don't produce commits, and any dirty state was
	// restored by stash pop above — committing it would misattribute the stash contents.
	if claudeRan && !completed && !stage.ReadOnly {
		e.commitWIP(workDir, item.Number, stage.Name)
	}

	// Always push the branch after a stage runs — preserves work even on failure/max_turns.
	// Merge-queue awareness (ADR-058 D3 FR-1): skip the push when the PR is in the queue —
	// pushing ejects it. The WIP-preservation push is forgone in that case, which is
	// acceptable: queue entry happens at Validate completion, so stages rarely run while
	// queued. No-op on non-queue repos (FR-3).
	pushRefused := false
	pushFailed := false
	if claudeRan {
		wm := e.worktreesFor(item.Repo)
		if pushErr := e.pushBranchUnlessQueued(item, wm); errors.Is(pushErr, ErrPushSkippedPRMerged) {
			// #2299 R5: the linked PR already merged — nothing to push and nothing to
			// warn about. handleStageComplete's live check takes the terminal path.
			e.logf(item.Number, "push", "post-stage push skipped: %v\n", pushErr)
		} else if pushErr != nil {
			e.logf(item.Number, "warn", "could not push branch: %v\n", pushErr)
			// The zero-ahead guard (#2089) or the divergence check (#2295) has already paused the item.
			pushRefused = errors.Is(pushErr, ErrPushRefused)
			pushFailed = true
		}
		if outcomeRec != nil && !pushFailed {
			outcomeRec.PushDone = true
			e.persistOutcome(outcomeRec)
		}
	}

	// Mark any pre-existing user comments as "seen" by adding a rocket reaction.
	// These comments were included in the prompt as context — they should not
	// trigger the awaiting-input unblock logic on subsequent polls.
	if claudeRan {
		e.markCommentsSeenByStage(item, item.Comments)
		// InvocationChanged is in neither the poll wake set nor cycleSet, so nothing
		// here re-admits the item: a stage that ends incomplete records its own
		// retry-backoff cooldown below (#2232), and feedback already cached is
		// admitted by postRunFeedbackAdmission.
	}

	// Store completion/blocked/usage state for TUI event emission in poll.go.
	e.store.Apply(itemstate.InvocationRecorded{
		Repo:        itemOwnerRepoString(item, e.defaultRepo()),
		Number:      item.Number,
		Completed:   completed,
		Blocked:     blockedOnInput,
		Errored:     err != nil && !turnLimited && !toolsDenied,
		TurnLimited: turnLimited,
		Usage:       usage,
		Duration:    time.Since(p.workerStartedAt),
		// Same precedence buildClaudeArgs applied for --model (ADR-1411).
		RequestedModel: requestedModelFor(item.Labels, stage.Model),
	})
	// Display-only Last activity / Last run (#2049): one write per real stage
	// run, from the same values just recorded. The Done-cleanup record above is
	// deliberately not hooked — it is not a run.
	e.noteJobFinished(item, time.Now(), runOutcome{
		StageName:   stage.Name,
		Completed:   completed,
		TurnLimited: turnLimited,
		Blocked:     blockedOnInput,
		Errored:     err != nil && !turnLimited && !toolsDenied,
		TurnsUsed:   usage.TurnsUsed,
		MaxTurns:    usage.MaxTurns,
		Duration:    time.Since(p.workerStartedAt),
	})

	if pushRefused {
		// Zero-ahead push guard (#2089): the item is paused with awaiting-input.
		// Do not run the completion/blocked/retry chain — handleStageComplete would
		// strip awaiting-input and could advance or auto-merge a paused item. The
		// stage stays incomplete and resumes through the normal human-comment path.
		releaseLock()
		return
	}

	if completed && noWorkNeeded {
		// No-work path: stage declared itself complete AND signaled no code/doc changes
		// are needed. Skip all remaining pipeline stages, move directly to Done, no PR.
		releaseLock()
		e.store.Apply(itemstate.StageRetryCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
		e.store.Apply(itemstate.EngineUnpaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
		e.handleNoWorkNeeded(p.board, item, stage)
	} else if completed {
		// Post-stage: create draft PR and/or mark ready now that commits exist.
		// prNumber may already be set if the early guard above ran (PostToPR + CreateDraftPR path).
		if stage.CreateDraftPR {
			if prNumber == 0 {
				var prErr error
				prNumber, prErr = e.ensureDraftPR(item, baseBranch)
				if prErr != nil {
					// PR creation failed — route through retry/escalation machinery.
					// StageRetryCleared must NOT fire so retries count against MaxRetries.
					if e.cfg.MaxRetries > 0 {
						e.store.Apply(itemstate.StageRetryIncremented{Repo: repoStr, Number: item.Number, StageName: stage.Name})
						var count int
						if snap, snapErr := e.store.Get(repoStr, item.Number); snapErr == nil {
							count = snap.Attempts(stage.Name)
						}
						if count >= e.cfg.MaxRetries {
							e.escalatePRCreationFailure(item, stage, baseBranch)
							releaseLock()
							return
						}
					}
					// Below MaxRetries threshold — record flag so next poll retries PR creation
					// before re-invoking Claude, then release lock and let cooldown expire.
					e.store.Apply(itemstate.PRCreationFailedRecorded{Repo: repoStr, Number: item.Number, StageName: stage.Name})
					// StageAttempted was stamped above, so the retry waits out the
					// backoff; own its admission (#2232).
					e.recordPostRunRetryCooldown(item, e.stageRetryBackoff())
					releaseLock()
					return
				}
			}
			e.updatePRVerification(item, prNumber, extractSummary(output))
			// Verify that the PR's closingIssuesReferences includes this issue.
			// If missing, attempt one auto-heal before advancing to handleStageComplete.
			// Returns false only when linkage cannot be established — issue is already paused.
			if !e.verifyAndHealLinkage(p.ctx, item, prNumber, stage, owner, repo, repoStr) {
				releaseLock()
				return
			}
		}
		// PR creation succeeded (or not required) — advance the stage.
		releaseLock()
		e.store.Apply(itemstate.StageRetryCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
		e.store.Apply(itemstate.EngineUnpaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
		// Recorded outcome (#2394): the completion signal goes last, only once the comment
		// and the push have landed. Otherwise the record stays and the publication scan
		// retries the missing steps in order — the stage is not run again.
		if outcomeRec != nil && (commentErr != nil || pushFailed || bodyFailed) {
			keepOutcome = true
			cause := commentErr
			if cause == nil && pushFailed {
				cause = errors.New("branch push failed")
			}
			if cause == nil {
				cause = errors.New("issue body update failed")
			}
			e.logf(item.Number, "outcome", "stage %q finished but its output is not fully published (%v) — recorded, will retry without re-running\n", stage.Name, cause)
			return
		}
		if stage.MarkPRReadyOnComplete && e.markPRReady(item, prNumber) {
			// Zero-ahead push guard (#2089) paused the item: skip completion.
			return
		}
		if cerr := e.handleStageComplete(p.ctx, p.board, item, stage); cerr != nil && outcomeRec != nil {
			keepOutcome = true
			outcomeRec.LastError = cerr.Error()
			e.persistOutcome(outcomeRec)
			e.logf(item.Number, "outcome", "stage %q completion not written (%v) — recorded, will retry without re-running\n", stage.Name, cerr)
		}
	} else if blockedOnInput {
		releaseLock()
		e.blockOnInput(item, stage, output)
	} else {
		cooldown := e.stageRetryBackoff()
		slice := claudeRan && isTimeSlice(err, turnLimited)
		if slice {
			// A full slice just ran (turn cap or max_wall_time), so the backoff that
			// stops a fast failure from looping does not apply; SliceRetries and
			// max_retries still bound it (#2232).
			cooldown = 0
			e.logf(item.Number, "wait", "stage %q did not complete — will retry on the next poll (time slice)\n", stage.Name)
		} else if claudeRan {
			e.logf(item.Number, "wait", "stage %q did not complete — will retry after %v\n", stage.Name, cooldown)
		} else {
			// No StageAttempted was recorded, so the stage backoff does not apply;
			// the retry's own delay grows with consecutive start failures and is
			// the one value the log, the channel event and the recorded cooldown
			// share (#2499).
			cooldown = e.recordStartFailure(item, err)
			if cooldown == 0 {
				e.logf(item.Number, "wait", "stage %q did not start — will retry on the next poll\n", stage.Name)
			} else {
				e.logf(item.Number, "wait", "stage %q did not start — will retry after %v (consecutive start failure)\n", stage.Name, cooldown)
			}
		}
		// Escalation is decided before stall-hint arming (see below) so arming can be
		// skipped on the attempt that triggers it.
		//
		// A turn-cap preemption (turnLimited) is routed to the SliceRetries counter
		// instead of Attempts/MaxRetries: the CLI's own structural signal (subtype
		// error_max_turns) says the session ended by running out of turns, not by
		// failing — it is a resumable time-slice of a job that is still progressing,
		// and must not count toward "this keeps breaking, stop." A non-turn-limited
		// outcome (genuine error, or a clean run that never emitted
		// FABRIK_STAGE_COMPLETE) has no equivalent structural signal distinguishing
		// it from a failure, so both continue to count against Attempts/MaxRetries
		// exactly as before (#1199).
		willEscalateFailure := false
		willEscalateSlice := false
		willEscalateToolsDenied := false
		var sliceCount int
		var toolsDeniedCount int
		if claudeRan {
			if turnLimited {
				if e.cfg.MaxSliceRetries > 0 {
					e.store.Apply(itemstate.SliceRetryIncremented{Repo: repoStr, Number: item.Number, StageName: stage.Name})
					if snap, snapErr := e.store.Get(repoStr, item.Number); snapErr == nil {
						sliceCount = snap.SliceRetries(stage.Name)
					}
					willEscalateSlice = sliceCount >= e.cfg.MaxSliceRetries
				}
			} else if resumeFailed {
				// Deliberately does NOT call StageRetryIncremented (#1414):
				// every consecutive resume failure up to MaxResumeFailures is
				// exempted, not only the one that abandons the session,
				// mirroring the fabrik:claude-limit precedent (ADR-1119) —
				// StageAttempted above already recorded the cooldown, so this
				// cannot hot-loop. No label, no comment: this is a
				// self-healing condition (see resumeFailErr's doc comment).
				// If the subsequent cold-started attempt also fails, that IS
				// a genuine failure and falls into the branch below
				// unexempted, exactly as designed.
			} else if toolsDenied {
				// Deliberately does NOT call StageRetryIncremented (R2): the
				// stage was blocked by an environmental permission
				// misconfiguration, not a genuine defect, so it must not
				// count against max_retries. Bounded instead by its own
				// ToolsDeniedRetries/MaxToolsDeniedRetries counter (R5), and
				// the explanatory comment is posted exactly once per episode,
				// gated on the label's own absence (R4). The bookkeeping
				// itself is shared with processComments's identical branch
				// (#1704) via recordToolsDeniedDetection, so the two
				// consumers of interpretClaudeResult's classification can
				// never drift.
				toolsDeniedCount, willEscalateToolsDenied = e.recordToolsDeniedDetection(item, stage, toolsDeniedErr.ToolNames, toolsDeniedErr.Denials)
			} else if e.cfg.MaxRetries > 0 {
				e.store.Apply(itemstate.StageRetryIncremented{Repo: repoStr, Number: item.Number, StageName: stage.Name})
				var count int
				if snap, snapErr := e.store.Get(repoStr, item.Number); snapErr == nil {
					count = snap.Attempts(stage.Name)
				}
				if degenerateReason != "" && count == 1 && count < e.cfg.MaxRetries {
					// Surface the problem immediately on first detection rather than staying
					// silent until MaxRetries is hit — matches the existing empty-output
					// warning's visibility level.
					warnComment := fmt.Sprintf(
						"🏭 **Fabrik — degenerate stage output**\n\nStage **%s** produced output that was just a bare file reference (`%s`) instead of real content, likely because the model wrote its output to a file and returned a dangling reference. The comment was not posted and the stage did not advance; it will be retried.",
						stage.Name, degenerateReason,
					)
					e.postItemComment(item, warnComment, true)
				} else if artifactMissing && count == 1 && count < e.cfg.MaxRetries {
					// R3 first-detection comment (#1782): mirrors the degenerate-output
					// warning's visibility level and gating (fire once, on first
					// detection, not on every retry up to escalation).
					warnComment := fmt.Sprintf(
						"🏭 **Fabrik — no artifact harvested**\n\nStage **%s** signaled `FABRIK_STAGE_COMPLETE`, but no content could be harvested from the terminal result or any assistant turn — likely because the model made a further tool call after emitting its real output, leaving only the wrap-up behind. The comment was not posted and the stage did not advance; it will be retried.",
						stage.Name,
					)
					e.postItemComment(item, warnComment, true)
				}
				willEscalateFailure = count >= e.cfg.MaxRetries
			}
		}
		willEscalate := willEscalateFailure || willEscalateSlice || willEscalateToolsDenied
		// Stall detection/recording is independent of MaxRetries: max_retries: 0 is a
		// first-class "unlimited retries" config, not an edge case, and is exactly the
		// setting where a stalled stage would otherwise grind identical retries forever
		// with no mitigation at all. Only escalation (immediately above) needs the
		// MaxRetries > 0 guard. Arming is skipped when this attempt is about to be
		// escalated: detectAndArmStallHint's comment promises the hint will reach "the
		// next invocation," but an escalated issue pauses immediately after, and a
		// human's later clearFailedStage() applies StageRetryCleared, which wipes any
		// pending hint before any further invocation happens — the promise would go
		// unfulfilled and the state would exist only to be thrown away.
		//
		// clean (err == nil || turnLimited) is passed through rather than gating the call
		// itself: the declining-turns heuristic only means what it claims when both
		// attempts being *compared* stopped cleanly — genuinely ran out of runway rather
		// than erroring out partway through. But recording must still happen for a
		// non-clean attempt (network blip, git-push failure, malformed CLI output) —
		// otherwise its predecessor's turn-usage/clean state survives untouched, and a
		// later clean attempt would wrongly compare against a non-consecutive prior
		// clean attempt across the gap, misattributing an intervening crash as part of a
		// declining-turns stall (see adrs/1146-*.md "Consequences" for the incident that
		// prompted this). detectAndArmStallHint always records this attempt's own turn
		// usage with Clean=false when !clean, which invalidates the "previous clean"
		// precondition for the very next comparison — arming itself still only ever
		// considers a clean current attempt. clean is not simply err == nil: a turn-cap
		// exit is itself reported as a non-nil *claudeTurnLimitError (see claude.go /
		// ADR-1178), which is exactly the shape this feature must still classify as a
		// clean, capped stop. turnLimited (already computed above for the
		// InvocationRecorded write) is reused so both attempt-classification paths agree
		// on what counts as clean.
		if claudeRan && !willEscalate {
			e.detectAndArmStallHint(item, stage, repoStr, usage, err == nil || turnLimited)
		}
		if willEscalateFailure {
			var causeNote string
			if degenerateReason != "" {
				causeNote = fmt.Sprintf(
					"\n\n**Cause:** the stage's final output was a bare file reference (`%s`) instead of real content — the model likely wrote its output to a file and returned a dangling reference instead of emitting it inline.",
					degenerateReason,
				)
			} else if artifactMissing {
				causeNote = "\n\n**Cause:** the stage signaled `FABRIK_STAGE_COMPLETE`, but no harvestable artifact was found in the terminal result or any assistant turn — the model's last turn was likely a wrap-up following a trailing tool call, and the real content from an earlier turn could not be recovered either."
			}
			e.escalateFailedStage(item, stage, causeNote)
			releaseLock() // permanently giving up — release the lock
		} else if willEscalateSlice {
			e.pauseForSliceLimit(item, stage, sliceCount, e.cfg.MaxSliceRetries)
			releaseLock() // permanently giving up — release the lock
		} else if willEscalateToolsDenied {
			e.pauseForToolsDenied(item, stage, toolsDeniedCount, toolsDeniedErr.ToolNames, toolsDeniedErr.Denials)
			releaseLock() // permanently giving up — release the lock
		} else {
			// The retry will happen: tell the channel deriver why and when it is due
			// (#2170), so a retry that then waits for a slot can be reported.
			e.emitRetryScheduled(item, stage, retryCause(err, turnLimited, resumeFailed, toolsDenied, !claudeRan), e.now().Add(cooldown))
			// The same value as the log line above (FR-004): record the instant the
			// retry falls due, so its expiry admits the item rather than leaving it
			// to the periodic re-evaluation (FR-001, #2232). Only when the backoff
			// actually applies; a start failure's delay is its own (#2499, 0 = due).
			e.recordPostRunRetryCooldown(item, cooldown)
		}
	}
}

// retryCause names why a stage run ended without completing, for the
// retry-starved event (#2170). It only labels the outcome; no decision reads it.
func retryCause(err error, turnLimited, resumeFailed, toolsDenied, startFailed bool) string {
	var killed *claudeKilledError
	switch {
	case errors.As(err, &killed):
		return killed.Cause
	case startFailed:
		return "start-failure"
	case turnLimited:
		return "max-turns"
	case resumeFailed:
		return "resume-failure"
	case toolsDenied:
		return "tools-denied"
	case err != nil:
		return "error"
	}
	return "incomplete"
}

// detectAndArmStallHint compares this incomplete invocation's turn usage against
// the previous incomplete attempt's, recording the trend for the next comparison
// and arming a one-shot corrective hint when a stall is detected (#1146). Called
// whenever claudeRan, independent of MaxRetries — max_retries: 0 ("unlimited
// retries") must still get the detection/hint mitigation; only the surrounding
// retry-count/escalation bookkeeping needs the MaxRetries > 0 guard.
//
// clean reports whether this attempt stopped cleanly (err == nil or a
// *claudeTurnLimitError — see the call site) rather than erroring out partway
// through (network blip, git-push failure, malformed CLI output). Recording
// (StageTurnUsageRecorded) always happens, clean or not, so that a non-clean
// attempt is never silently invisible to the trend: it is recorded with
// Capped=false and Clean=false regardless of its actual turn count, which
// invalidates the "previous clean" precondition (below) for the next comparison.
// Without this, a generic-error attempt between two clean ones would leave the
// last clean attempt's turns/clean state untouched, and a later clean attempt
// would wrongly compare against that non-consecutive predecessor across the gap —
// misattributing an intervening crash as part of a declining-turns stall. Arming
// itself is skipped entirely when !clean: an errored attempt cannot be the
// "declining, no completion" half of the pattern this feature targets.
//
// The signature (for a clean attempt): a clean incomplete predecessor — capped
// (TurnsUsed >= MaxTurns) or not — followed by an incomplete, NOT-capped attempt
// using strictly fewer turns (#1767; originally the predecessor had to be
// turn-capped, see ADR-1146). A genuinely progressing retry does not shrink like
// that — remaining work only running out of turns faster than a fuller attempt is
// a strong indicator the worker re-derived the same stall (e.g. backgrounded a
// long command and waited for a notification that never arrives) rather than
// making less progress toward completion. This is true whether the predecessor
// burned its full budget before giving up or, more subtly, recognized the stall
// and stopped deliberately under budget — the latter is textually the #1142
// incident that #1767 fixes: a worker that says "I'll wait for the background
// test run to complete" and ends its turn early never hit a turn cap, so gating
// on predecessor capped-ness alone made this exact case invisible. The current
// attempt must NOT itself be capped: the pre-existing progress-based
// turn-extension loop (runInvocationWithExtension) can widen the effective
// budget on one dispatch (e.g. to 2x/3x stage.MaxTurns) without that widening
// persisting to the next, separate dispatch — so two consecutive capped attempts
// can show a smaller absolute TurnsUsed on the second purely because its budget
// reset lower, not because it "declined" in the stalled sense this pattern is
// meant to catch.
//
// One-shot per episode: unlike the pre-#1767 mechanism (whose self-limiting was
// an emergent side effect of requiring a capped predecessor — the arming attempt
// was itself always uncapped, which cleared the precondition for the very next
// comparison), a clean predecessor is arm-eligible whether capped or not, so the
// arming attempt no longer clears its own precondition automatically. alreadyArmed
// (StageState.StallEpisodeArmed) is the explicit replacement guard: set the first
// time a hint arms, checked before arming again, and cleared only by
// StageRetryCleared — the same episode boundary (stage success or operator
// unpause) every other field in this feature already uses.
func (e *Engine) detectAndArmStallHint(item gh.ProjectItem, stage *stages.Stage, repoStr string, usage TokenUsage, clean bool) {
	var prevTurns int
	var prevCapped bool
	var prevClean bool
	var alreadyArmed bool
	if snap, err := e.store.Get(repoStr, item.Number); err == nil {
		prevTurns = snap.LastTurnsUsed(stage.Name)
		prevCapped = snap.LastTurnsCapped(stage.Name)
		prevClean = snap.LastTurnsClean(stage.Name)
		alreadyArmed = snap.StallEpisodeArmed(stage.Name)
	}

	capped := clean && usage.MaxTurns > 0 && usage.TurnsUsed >= usage.MaxTurns
	e.store.Apply(itemstate.StageTurnUsageRecorded{
		Repo:      repoStr,
		Number:    item.Number,
		StageName: stage.Name,
		TurnsUsed: usage.TurnsUsed,
		Capped:    capped,
		Clean:     clean,
	})

	if !clean || !prevClean || alreadyArmed || capped || usage.TurnsUsed <= 0 || usage.TurnsUsed >= prevTurns {
		return
	}

	e.store.Apply(itemstate.StallHintArmed{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	e.logf(item.Number, "stall", "detected likely stall on stage %q (turns %d -> %d, declining) — arming corrective hint for next attempt\n", stage.Name, prevTurns, usage.TurnsUsed)
	predecessorDesc := fmt.Sprintf("stopped after %d turns", prevTurns)
	if prevCapped {
		predecessorDesc = fmt.Sprintf("hit its turn limit (%d turns)", prevTurns)
	}
	stallComment := fmt.Sprintf(
		"🏭 **Fabrik — possible stall detected**\n\nStage **%s** %s without completing, and the following attempt used only %d turns without completing either. This pattern often indicates the worker backgrounded a long-running command and stalled waiting for a completion notification that never arrives in this headless environment. The next invocation will receive a corrective hint to run any long-running command in the foreground instead.",
		stage.Name, predecessorDesc, usage.TurnsUsed,
	)
	e.postItemComment(item, stallComment, true)
}

// consumeStallHint returns the stall corrective hint text if one is armed for this
// stage (see detectAndArmStallHint), consuming it so it is injected exactly once
// per detected episode (#1146). Returns "" when no hint is pending or the store
// read fails.
func (e *Engine) consumeStallHint(repoStr string, issueNumber int, stageName string) string {
	snap, err := e.store.Get(repoStr, issueNumber)
	if err != nil || !snap.StallHintPending(stageName) {
		return ""
	}
	e.store.Apply(itemstate.StallHintConsumed{Repo: repoStr, Number: issueNumber, StageName: stageName})
	return stallCorrectiveHintText
}

// escalatePRCreationFailure is called when create_draft_pr: true and ensureDraftPR
// fails after MaxRetries attempts. It adds fabrik:paused and stage:<name>:failed labels,
// posts an explanatory comment naming PR creation as the cause (not Claude), and
// records the escalation.
func (e *Engine) escalatePRCreationFailure(item gh.ProjectItem, stage *stages.Stage, baseBranch string) {
	e.logf(item.Number, "escalate", "PR creation for stage %q failed %d time(s) — pausing issue\n", stage.Name, e.cfg.MaxRetries)

	owner, repo := itemOwnerRepo(item, e.defaultRepo())

	comment := fmt.Sprintf(
		"🏭 **Fabrik — PR creation failed**\n\nStage **%s** completed successfully but the draft PR could not be created after %d attempt(s). The issue has been paused.\n\nManual fix:\n```\ngh pr create --head fabrik/issue-%d --base %s --body \"Closes #%d\"\n```\n\nThen remove the `fabrik:paused` label to resume.",
		stage.Name, e.cfg.MaxRetries, item.Number, baseBranch, item.Number,
	)
	e.pauseIssue(item, comment, pauseOpts{
		reactRocket: true,
		labelEcho:   true,
		commentEcho: true,
		labelFirst:  true,
		cause:       pauseCauseFailed,
	})
	e.addFailedLabel(owner, repo, item.Number, stage.Name)

	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	e.store.Apply(itemstate.EnginePaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
}

// escalateFailedStage is called when a stage has failed MaxRetries times. It adds
// fabrik:paused and stage:<name>:failed labels, posts an explanatory comment, and
// records the escalation so clearFailedStage can detect when the user unpauses.
// causeNote, when non-empty, is a complete pre-formatted paragraph (typically
// starting "\n\n**Cause:** ...") appended verbatim to the pause comment; pass
// "" for the generic message. Message construction lives at each call site
// rather than here, since different callers name unrelated causes (a
// degenerate bare-file-reference output vs. a stage-complete marker with no
// harvestable artifact, #1782) and a single hardcoded narrative here would
// misdescribe whichever cause it wasn't written for.
func (e *Engine) escalateFailedStage(item gh.ProjectItem, stage *stages.Stage, causeNote string) {
	e.logf(item.Number, "escalate", "stage %q failed %d time(s) — pausing issue\n", stage.Name, e.cfg.MaxRetries)

	owner, repo := itemOwnerRepo(item, e.defaultRepo())

	comment := fmt.Sprintf(
		"🏭 **Fabrik — stage failed**\n\nStage **%s** failed to complete after %d attempt(s). The issue has been paused (`fabrik:paused`).\n\nTo retry: investigate the failure, make any needed fixes, then remove the `fabrik:paused` label.",
		stage.Name, e.cfg.MaxRetries,
	)
	comment += causeNote
	e.pauseIssue(item, comment, pauseOpts{
		reactRocket: true,
		labelEcho:   true,
		commentEcho: true,
		labelFirst:  true,
		cause:       pauseCauseFailed,
	})
	e.addFailedLabel(owner, repo, item.Number, stage.Name)

	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	e.store.Apply(itemstate.EnginePaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
}

// pauseForSliceLimit pauses the issue when a stage has hit its turn cap
// (subtype error_max_turns) too many times in a row — the job is not failing,
// it is simply larger than its per-invocation slice budget allows within
// MaxSliceRetries resumptions. Modeled directly on pauseForRebaseCycleLimit:
// a distinct, independently-bounded counter with its own non-failure message,
// fabrik:paused + fabrik:awaiting-input, and deliberately no stage:<name>:failed
// label — the stage has not failed (#1199).
//
// Unlike pauseForRebaseCycleLimit, this DOES apply itemstate.EnginePaused. The
// rebase-cycle counter has an independent path back to progress: a human fixes
// the underlying conflict directly, which changes settle.Status and lets the
// poll loop advance without ever re-checking RebaseCycles. SliceRetries has no
// such independent signal — the job simply needs more slices than the budget
// allowed, and there is nothing to "fix" except widening the budget or
// resetting the counter. Without EnginePaused, processItem's unpause guard
// (wasPaused || hasFailedLabel, both false for this pause) never fires
// clearFailedStage, SliceRetries never resets, and the documented "remove
// fabrik:paused to resume" recovery is a no-op: the very next dispatch takes
// exactly one more slice, re-hits a counter already at MaxSliceRetries, and
// re-pauses immediately. Applying EnginePaused makes wasPaused true on the
// next pass, so clearFailedStage's StageRetryCleared genuinely resets
// SliceRetries — clearFailedStage's stage:<name>:failed removal is a
// harmless no-op here since that label was never applied (#1199 review).
func (e *Engine) pauseForSliceLimit(item gh.ProjectItem, stage *stages.Stage, sliceCount, maxSliceRetries int) {
	e.logf(item.Number, "slice-limit", "slice limit %d reached for stage %q — pausing (not a failure)\n", maxSliceRetries, stage.Name)

	comment := fmt.Sprintf(
		"🏭 **Fabrik — slice budget exceeded**\n\nStage **%s** has hit its turn cap %d time(s), which has reached the configured limit of %d "+
			"(override with `--max-slice-retries` or `FABRIK_MAX_SLICE_RETRIES`).\n\n"+
			"This is not a failure — each turn-cap exit resumes from where it left off, and the cost/turns-used trend rising across "+
			"slices is exactly what accumulating progress looks like. The work is simply larger than its per-invocation turn budget "+
			"allows within this many resumptions.\n\n"+
			"Fabrik has paused this issue. To continue: add `fabrik:extend-turns` to grant larger per-invocation slices, or split the "+
			"issue into smaller pieces, then remove the `fabrik:paused` and `fabrik:awaiting-input` labels to resume.",
		stage.Name, sliceCount, maxSliceRetries,
	)
	e.pauseIssue(item, comment, pauseOpts{
		awaitingInput: true,
		reactRocket:   true,
		cause:         pauseCauseCycleLimit,
	})

	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	e.store.Apply(itemstate.EnginePaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
}

// recordToolsDeniedDetection records one tool-permission-denial detection
// (ADR-1523) for stage: it increments the ToolsDeniedRetries counter,
// applies the fabrik:tools-denied label and posts the once-per-episode
// explanatory comment (gated on the label's own absence — R4), and computes
// whether this detection has reached MaxToolsDeniedRetries. It is shared by
// both finalizeStageOutcome (the stage-dispatch path) and processComments
// (the reinvoke/comment-review family, #1704) so a mode-denial's bookkeeping
// cannot drift between the two consumers of interpretClaudeResult's shared
// classification — pauseForToolsDeniedLimit itself stays unforked; callers
// decide independently whether to invoke it once willEscalate is true.
func (e *Engine) recordToolsDeniedDetection(item gh.ProjectItem, stage *stages.Stage, toolNames []string, denials []toolDenial) (count int, willEscalate bool) {
	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	e.store.Apply(itemstate.ToolsDeniedRetryIncremented{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	if snap, snapErr := e.store.Get(repoStr, item.Number); snapErr == nil {
		count = snap.ToolsDeniedRetries(stage.Name)
	}
	// An ungrantable denial (#2301) pauses on its first occurrence with its own
	// comment, so the explanatory comment and the fabrik:tools-denied label
	// ("the engine retries") are skipped for it.
	if ungrantable := e.ungrantableDenials(denials); len(ungrantable) > 0 {
		e.logUngrantableDenials(item, ungrantable)
		// A label left by an earlier bounded-retry denial of the same episode
		// would keep claiming the engine retries while the issue is paused.
		if hasLabel(item.Labels, "fabrik:tools-denied") {
			e.removeLabel(item, "fabrik:tools-denied")
		}
		return count, true
	}
	if !hasLabel(item.Labels, "fabrik:tools-denied") {
		toolsJoined := strings.Join(toolNames, ", ")
		commandDetail := ""
		scopeTool := toolsJoined
		if toolName, command, ok := firstToolsDeniedCommand(denials); ok {
			commandDetail = fmt.Sprintf(" (command: `%s`)", command)
			scopeTool = toolName
		} else if toolName, path, ok := firstToolsDeniedPath(denials); ok {
			commandDetail = fmt.Sprintf(" (path: `%s`)", path)
			scopeTool = toolName
		}
		comment := fmt.Sprintf(
			"🏭 **Fabrik — tool permission denied**\n\nStage **%s** had a tool call denied by the CLI's permission configuration: **%s**%s. This is not a stage failure — it does not count against `max_retries`.\n\n"+
				"The denial is scoped to that one command, not to %s for the rest of the session — other calls to the same tool are unaffected. Re-running the step as separate, simpler commands (or adding a matching `allowed_tools` rule) usually resolves it; `fabrik:unrestricted` is available as a last resort, but it removes all tool restrictions, not just the denied one.\n\n"+
				"Fabrik will keep retrying (bounded independently, up to %d consecutive detections) before pausing for human intervention. The `fabrik:tools-denied` label clears automatically on the next invocation not classified this way.",
			stage.Name, toolsJoined, commandDetail, scopeTool, e.cfg.MaxToolsDeniedRetries,
		)
		e.postItemComment(item, comment, false)
		e.addLabel(item, "fabrik:tools-denied")
	}
	if e.cfg.MaxToolsDeniedRetries > 0 {
		willEscalate = count >= e.cfg.MaxToolsDeniedRetries
	}
	return count, willEscalate
}

// pauseForToolsDeniedLimit pauses the issue when a stage has hit a
// tool-permission-denial exit (claudeToolsDeniedError) too many consecutive
// times — each denial is scoped to the specific command denied (#1775), so a
// bound retry ladder that reshapes the command or adds an allowlist rule is
// often enough on its own, but repeated hits still warrant a human look,
// bounded independently of MaxRetries by ToolsDeniedRetries/
// MaxToolsDeniedRetries (R5). Modeled directly on pauseForSliceLimit: a
// distinct, independently-bounded counter with its own non-failure message,
// fabrik:paused + fabrik:awaiting-input, EnginePaused applied (so the
// documented "remove fabrik:paused to resume" recovery genuinely resets
// ToolsDeniedRetries via clearFailedStage's StageRetryCleared, rather than
// re-hitting an already-maxed counter on the very next dispatch), and
// deliberately no stage:<name>:failed label — the stage did not fail (#1523).
// Called identically from the stage-dispatch path (finalizeStageOutcome) and
// the reinvoke/comment-review family (processComments, #1704) — the outcome
// of a mode denial does not depend on which invocation type detected it (R3).
func (e *Engine) pauseForToolsDeniedLimit(item gh.ProjectItem, stage *stages.Stage, toolsDeniedCount, maxToolsDeniedRetries int, toolNames []string, denials []toolDenial) {
	e.logf(item.Number, "tools-denied-limit", "tools-denied limit %d reached for stage %q — pausing (not a failure)\n", maxToolsDeniedRetries, stage.Name)

	toolsJoined := strings.Join(toolNames, ", ")
	commandDetail := ""
	if _, command, ok := firstToolsDeniedCommand(denials); ok {
		commandDetail = fmt.Sprintf(" (command: `%s`)", command)
	} else if _, path, ok := firstToolsDeniedPath(denials); ok {
		commandDetail = fmt.Sprintf(" (path: `%s`)", path)
	}
	comment := fmt.Sprintf(
		"🏭 **Fabrik — tool permission denial limit reached**\n\nStage **%s** has had a tool call denied by the CLI's permission configuration (%s)%s %d consecutive time(s), which has reached the configured limit of %d "+
			"(override with `--max-tools-denied-retries` or `FABRIK_MAX_TOOLS_DENIED_RETRIES`).\n\n"+
			"This is not a stage failure. Each denial is scoped to the specific command that was denied, not to that tool for the rest of the session — but %d consecutive detections suggests the same command shape keeps recurring. "+
			"Try re-running the step as separate, simpler commands, or add a matching `allowed_tools` rule for the command that keeps getting denied. "+
			"If neither resolves it, add the `fabrik:unrestricted` label as a last resort — it removes all tool restrictions for future invocations "+
			"(caveat: it bypasses the default tool allowlist entirely, not just the denied tool, so use it deliberately).\n\n"+
			"Fabrik has paused this issue. Once resolved, remove the `fabrik:paused` and `fabrik:awaiting-input` labels to resume.",
		stage.Name, toolsJoined, commandDetail, toolsDeniedCount, maxToolsDeniedRetries, toolsDeniedCount,
	)
	e.pauseIssue(item, comment, pauseOpts{
		awaitingInput: true,
		reactRocket:   true,
		cause:         pauseCauseCycleLimit,
	})

	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	e.store.Apply(itemstate.EnginePaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
}

// clearFailedStage is called when the user removes fabrik:paused from an issue
// that was paused by the engine — either due to max retries (stage:<name>:failed
// present) or a turn-cap slice budget exceeded (no failed label, only
// PausedByEngine set by pauseForSliceLimit; #1199). It removes the
// stage:<name>:failed label (a harmless no-op when it was never applied) and
// resets both the failure and slice counters so the stage can be attempted again.
func (e *Engine) clearFailedStage(item gh.ProjectItem, stage *stages.Stage) {
	e.logf(item.Number, "unpause", "clearing failed stage %q after manual unpause\n", stage.Name)
	e.discardOutcomeForFreshStart(item, stage.Name, "the stage is re-run after a manual unpause")

	failedLabel := fmt.Sprintf("stage:%s:failed", stage.Name)
	e.removeLabel(item, failedLabel)
	// fabrik:paused is already gone on every path that reaches here, so the
	// cause label that lived with it goes too (#2487).
	e.clearPauseCause(item)

	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	e.store.Apply(itemstate.StageRetryCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	e.store.Apply(itemstate.EngineUnpaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	e.store.Apply(itemstate.StageLastAttemptCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	e.markSessionReset(item, stage.Name)
	e.resetStageDispatches(item, stage.Name)
	e.store.Apply(itemstate.EngineCyclesCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})

	// Circuit breaker (#1089): a manual unpause is "a human investigated and is
	// giving this another shot" — the same reset already applied to the other
	// cycle counters above.
	e.resetCommentBreaker(item)
}

// handleRevalidateLabel processes the fabrik:revalidate operator label by removing
// all gate and completion labels that would block Validate re-entry, then removing
// the trigger label itself. Called from the revalidate-scan loop in poll.go after
// the in-flight worker guard passes. Mirrors clearFailedStage's pattern.
// If any blocking label removal fails (non-404), defers trigger removal and store
// resets to the next poll cycle so the operator label remains and retries automatically.
func (e *Engine) handleRevalidateLabel(item gh.ProjectItem, owner, repo string) {
	e.reenterValidate(item, owner, repo)
}

// reenterValidate is the body of handleRevalidateLabel, also used by the merge
// train's red-singleton auto-repair (#2045, ADR-2045), which performs the same
// effect without an operator-applied trigger label. It reports whether re-entry
// completed (every blocking label cleared, the trigger label absent and the
// store reset); false means it deferred to the next poll, leaving whatever
// labels it could not remove in place.
func (e *Engine) reenterValidate(item gh.ProjectItem, owner, repo string) bool {
	e.logf(item.Number, "revalidate", "clearing gate/completion labels for Validate re-entry\n")

	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	// Mark the forced re-run before any label comes off (#2378); see
	// handleValidateSHAInvalidation.
	if !e.markValidateRerun(item) {
		return false
	}
	// The re-run replaces any finished-but-unpublished Validate outcome (ADR 2394): replaying
	// it would complete Validate without the re-run.
	e.discardOutcomeForFreshStart(item, "Validate", "Validate is re-run (fabrik:revalidate / auto-repair)")
	blockingLabels := []string{
		"stage:Validate:complete",
		"stage:Validate:failed",
		"fabrik:paused",
		"fabrik:awaiting-input",
		"fabrik:awaiting-ci",
		"fabrik:auto-merge-enabled",
	}
	blockingLabels = append(blockingLabels, e.currentPauseCauseLabels(item)...) // lives with fabrik:paused (#2487)
	hasError := false
	for _, lbl := range blockingLabels {
		res := e.reserveLabelRemoval(item, lbl, "")
		if err := e.client.RemoveLabelFromIssue(owner, repo, item.Number, lbl); err != nil {
			res.Cancel()
			if errors.Is(err, gh.ErrNotFound) {
				// Label already absent — desired state achieved; sync cache.
				e.syncLabelRemoval(item, lbl, false)
				continue
			}
			e.logf(item.Number, "warn", "revalidate: could not remove %s: %v\n", lbl, err)
			hasError = true
			continue
		}
		e.logf(item.Number, "revalidate", "removed label %s\n", lbl)
		e.syncLabelRemoval(item, lbl, true)
	}

	if hasError {
		e.logf(item.Number, "warn", "revalidate: some labels failed to remove; deferring trigger removal and store reset to next poll\n")
		return false
	}

	triggerEcho := e.reserveLabelRemoval(item, "fabrik:revalidate", "")
	if err := e.client.RemoveLabelFromIssue(owner, repo, item.Number, "fabrik:revalidate"); err != nil {
		triggerEcho.Cancel()
		if errors.Is(err, gh.ErrNotFound) {
			e.syncLabelRemoval(item, "fabrik:revalidate", false)
		} else {
			e.logf(item.Number, "warn", "revalidate: could not remove trigger label: %v\n", err)
			return false
		}
	} else {
		e.logf(item.Number, "revalidate", "removed trigger label fabrik:revalidate\n")
		e.syncLabelRemoval(item, "fabrik:revalidate", true)
	}

	e.store.Apply(itemstate.StageRetryCleared{Repo: repoStr, Number: item.Number, StageName: "Validate"})
	e.store.Apply(itemstate.EngineUnpaused{Repo: repoStr, Number: item.Number, StageName: "Validate"})
	e.store.Apply(itemstate.StageLastAttemptCleared{Repo: repoStr, Number: item.Number, StageName: "Validate"})
	e.markSessionReset(item, "Validate")
	e.resetStageDispatches(item, "Validate")
	e.store.Apply(itemstate.EngineCyclesCleared{Repo: repoStr, Number: item.Number, StageName: "Validate"})
	// Circuit breaker (#1089, #1575): reset together with the cycle counters,
	// on the success side of the deferral returns above (as clearFailedStage).
	e.resetCommentBreaker(item)
	e.logf(item.Number, "revalidate", "store reset complete; Validate will dispatch on next poll\n")
	return true
}

// handleValidateSHAInvalidation clears stale Validate completion labels when the
// linked PR's HEAD SHA changed after stage:Validate:complete was recorded. Called
// from the SHA-invalidation scan in poll.go after the in-flight worker guard passes.
// Mirrors handleRevalidateLabel's deferral-on-error pattern: on partial failure
// the scan retries on the next poll without leaving a partially-cleared state. It
// returns true only when every label removal succeeded and the store was reset; false
// means stage:Validate:complete may still be on GitHub and the attempt is deferred.
func (e *Engine) handleValidateSHAInvalidation(item gh.ProjectItem, owner, repo string) bool {
	e.logf(item.Number, "validate-sha", "SHA changed after Validate completion — clearing stale completion labels\n")

	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	// Mark the forced re-run before any label comes off (#2378): only a Validate
	// stage run may restore stage:Validate:complete from here on.
	if !e.markValidateRerun(item) {
		return false
	}
	e.discardOutcomeForFreshStart(item, "Validate", "the head moved after Validate completed, so Validate is re-run")
	// stage:Validate:complete is last: it's the scan sentinel. If any prior removal
	// fails we break early, keeping stage:Validate:complete on GitHub so the next
	// poll re-runs the scan and retries — no permanently-stuck partial state.
	labelsToRemove := []string{
		"fabrik:rebase-needed",
		"fabrik:auto-merge-enabled",
		"fabrik:awaiting-ci",
		"fabrik:awaiting-review",
		"stage:Validate:complete",
	}
	hasError := false
	failedLabel := ""
	for _, lbl := range labelsToRemove {
		res := e.reserveLabelRemoval(item, lbl, "")
		if err := e.client.RemoveLabelFromIssue(owner, repo, item.Number, lbl); err != nil {
			res.Cancel()
			if errors.Is(err, gh.ErrNotFound) {
				e.syncLabelRemoval(item, lbl, false)
				continue
			}
			e.logf(item.Number, "warn", "validate-sha: could not remove %s: %v\n", lbl, err)
			hasError = true
			failedLabel = lbl
			break
		}
		e.logf(item.Number, "validate-sha", "removed label %s\n", lbl)
		e.syncLabelRemoval(item, lbl, true)
	}

	if hasError {
		e.logf(item.Number, "warn", "validate-sha: some labels failed to remove; deferring store reset to next poll\n")
		// The strip stopped before reaching stage:Validate:complete, so the item is
		// still Validate-complete and the retry that would force the re-run is only
		// as durable as the scan's own condition (the head can return to the verified
		// SHA). Roll the marker back so a lapsed retry cannot leave it set with the
		// label still on, which would refuse every landing with nothing to clear it.
		// A failure on the completion label itself is ambiguous (the label may be
		// gone), so there the marker stays.
		if failedLabel != "stage:Validate:complete" {
			e.clearValidateRerun(item, false)
		}
		return false
	}

	e.store.Apply(itemstate.ValidateCompletedAtSHACleared{Repo: repoStr, Number: item.Number})
	e.store.Apply(itemstate.StageRetryCleared{Repo: repoStr, Number: item.Number, StageName: "Validate"})
	e.store.Apply(itemstate.EngineUnpaused{Repo: repoStr, Number: item.Number, StageName: "Validate"})
	e.store.Apply(itemstate.StageLastAttemptCleared{Repo: repoStr, Number: item.Number, StageName: "Validate"})
	e.markSessionReset(item, "Validate")
	e.resetStageDispatches(item, "Validate")
	e.store.Apply(itemstate.EngineCyclesCleared{Repo: repoStr, Number: item.Number, StageName: "Validate"})
	// Circuit breaker (#1089, #1575): every resume path clears both breakers
	// together; this sits after the hasError return so a deferred attempt
	// resets neither.
	e.resetCommentBreaker(item)
	e.logf(item.Number, "validate-sha", "store reset complete; Validate will dispatch on next poll\n")
	return true
}

// buildAwaitingInputComment builds the notification comment body for a
// blocked-on-input event. The body starts with the canonical "🏭 **Fabrik"
// prefix so findNewComments skips it and Fabrik does not treat it as user input.
// If users is non-empty the comment @mentions each of them so GitHub delivers a
// mobile push notification; an empty list omits the mention. If summary is
// non-empty it is embedded as a blockquote (the specific question Claude needs
// answered); otherwise a generic message is used.
func buildAwaitingInputComment(users []string, stageName, summary string) string {
	var b strings.Builder
	if len(users) > 0 {
		mentions := make([]string, len(users))
		for i, u := range users {
			mentions[i] = "@" + u
		}
		fmt.Fprintf(&b, "🏭 **Fabrik** — %s: awaiting your input on **%s**.\n\n", strings.Join(mentions, " "), stageName)
	} else {
		fmt.Fprintf(&b, "🏭 **Fabrik** — awaiting your input on **%s**.\n\n", stageName)
	}
	if summary != "" {
		for _, line := range strings.Split(strings.TrimSpace(neutralizeBotMentions(summary)), "\n") {
			b.WriteString("> " + line + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("Reply on this issue to resume.")
	return b.String()
}

// blockOnInput is called when Claude outputs FABRIK_BLOCKED_ON_INPUT. It pauses
// the issue with fabrik:paused + fabrik:awaiting-input labels so the engine
// knows to auto-unblock when the user responds with a comment. It also posts a
// dedicated @mention notification comment so GitHub delivers a mobile push.
// It does NOT add a stage:<name>:failed label and does NOT touch Attempts.
func (e *Engine) blockOnInput(item gh.ProjectItem, stage *stages.Stage, output string) {
	e.logf(item.Number, "block", "stage %q needs user input — pausing with awaiting-input\n", stage.Name)

	e.applyPauseLabels(item, pauseCauseQuestion, true)
	e.setStatusLine(item, statusLinePaused("waiting for your input")) // display-only (#2048)

	// Post a dedicated @mention notification comment so GitHub delivers a mobile
	// push to the operator (PAT mode) or to the issue's assignees/author under
	// App auth (#1893, R4 — see mentionTargets). No rocket reaction — this is engine-generated, not
	// Claude output, so the reaction-based reprocessing guard should not apply.
	summary := extractSummary(output)
	comment := buildAwaitingInputComment(e.mentionTargets(item), stage.Name, summary)
	e.postItemComment(item, comment, false)
}

// unblockAwaitingInput is called when a user comment arrives on an issue that
// was paused via blockOnInput. It removes both labels and clears LastAttemptAt
// so the stage re-runs promptly after comment processing. It returns false,
// touching no counters, when fabrik:paused could not be removed (#1970): the
// caller must not process the comment then, or it would be marked processed
// with the pause still in force. A failed awaiting-input removal alone is
// tolerated; clearOrphanAwaitingInput strips the bare label later.
func (e *Engine) unblockAwaitingInput(item gh.ProjectItem, stage *stages.Stage) bool {
	e.logf(item.Number, "unblock", "user comment received — removing awaiting-input pause\n")

	if err := e.removeLabelChecked(item, "fabrik:paused"); err != nil {
		e.logf(item.Number, "warn", "could not remove paused label, retrying next poll: %v\n", err)
		return false
	}
	if err := e.removeLabelChecked(item, "fabrik:awaiting-input"); err != nil {
		e.logf(item.Number, "warn", "could not remove awaiting-input label (orphan rule will clear it): %v\n", err)
	}
	e.clearPauseCause(item) // the cause label lives and dies with fabrik:paused (#2487)

	// Clear LastAttemptAt so the stage re-runs immediately after comment processing,
	// and reset retry/pause state that may have accumulated before the block.
	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	e.discardOutcomeForFreshStart(item, stage.Name, "the stage resumes after a human comment lifted its pause")
	e.store.Apply(itemstate.StageLastAttemptCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	e.markSessionReset(item, stage.Name)
	e.resetStageDispatches(item, stage.Name)
	e.store.Apply(itemstate.StageRetryCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	e.store.Apply(itemstate.EngineUnpaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})

	// Also clear the cycle counters (ReviewCycles, ReviewBlockedCycles,
	// CIFixCycles, RebaseCycles, EnqueueCycles, NoOpCommentCycles) and the
	// #1089 comment-processing breaker, exactly as clearFailedStage does for
	// its own pause family. This resume path is reached whenever a stage is
	// paused specifically via fabrik:paused + fabrik:awaiting-input (e.g.
	// tripNoOpCommentCycleBreaker, tripCommentBreaker, pauseForReviewCycleLimit) —
	// without this, a never-time-pruned counter like NoOpCommentCycles
	// survives the unpause at its tripped value and can re-trip the breaker
	// on the very next cycle even when the human's reply is exactly the
	// forward progress the pause was waiting for (#1555 review finding).
	e.store.Apply(itemstate.EngineCyclesCleared{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	e.resetCommentBreaker(item)
	return true
}

// extractModelOverride scans item labels for the first "model:<name>" label and returns <name>.
// If multiple model labels exist, it uses the first and logs a warning.
// Returns "" if no model label is found.
func (e *Engine) extractModelOverride(issueNumber int, labels []string) string {
	found, ignored := modelOverrideFromLabels(labels)
	for _, name := range ignored {
		e.logf(issueNumber, "warn", "multiple model: labels found, using %q (ignoring %q)\n", found, name)
	}
	return found
}

// modelOverrideFromLabels is the pure, non-logging core of extractModelOverride:
// it returns the first "model:<name>" label's name and the names of any later
// model labels it ignored.
func modelOverrideFromLabels(labels []string) (found string, ignored []string) {
	const prefix = "model:"
	for _, label := range labels {
		if !strings.HasPrefix(label, prefix) {
			continue
		}
		name := strings.TrimPrefix(label, prefix)
		if name == "" {
			continue
		}
		if found == "" {
			found = name
		} else {
			ignored = append(ignored, name)
		}
	}
	return found, ignored
}

// effortLevelRank lists effort levels from lowest to highest priority.
// Iterating from the end returns the highest-ranked level (max > high > medium > low).
var effortLevelRank = []string{"low", "medium", "high", "max"}

// extractEffortOverride scans item labels for "effort:<level>" labels and returns the
// highest-priority level found. If multiple effort: labels are present, it picks the
// highest-ranked value (max > high > medium > low) and logs a warning listing all found labels.
// Returns "" if no effort: label is found.
func (e *Engine) extractEffortOverride(issueNumber int, labels []string) string {
	const prefix = "effort:"
	found := make(map[string]bool)
	for _, label := range labels {
		if strings.HasPrefix(label, prefix) {
			level := strings.TrimPrefix(label, prefix)
			if level != "" {
				found[level] = true
			}
		}
	}
	if len(found) == 0 {
		return ""
	}
	if len(found) > 1 {
		all := make([]string, 0, len(found))
		for l := range found {
			all = append(all, "effort:"+l)
		}
		e.logf(issueNumber, "warn", "multiple effort: labels found (%s); using highest-ranked\n", strings.Join(all, ", "))
	}
	// Return highest-ranked level present.
	for i := len(effortLevelRank) - 1; i >= 0; i-- {
		if found[effortLevelRank[i]] {
			return effortLevelRank[i]
		}
	}
	// Unknown level — return the single value if only one was found.
	for l := range found {
		return l
	}
	return ""
}

// itemHasBaseLabel reports whether item carries any non-empty "base:<branch>" label.
// This is a zero-cost (no git/API call) signal that the item's PR targets a
// non-default base branch, used to detect when closingIssuesReferences /
// closedByPullRequestsReferences will be structurally empty (GitHub only populates
// those fields for PRs targeting the repository's default branch).
func itemHasBaseLabel(item gh.ProjectItem) bool {
	const prefix = "base:"
	for _, label := range item.Labels {
		if strings.HasPrefix(label, prefix) && len(label) > len(prefix) {
			return true
		}
	}
	return false
}

// baseLabelFor selects the "base:<branch>" label an item resolves to: the first
// non-empty one in label order. It returns that label's branch value ("" when
// there is none) and the branch values of any further base: labels it ignored.
// It is the single selection rule shared by baseBranchForItem and the spawn
// step that copies a parent's base to its same-repo children (#2090), so a
// parent and the children inheriting from it can never pick different labels.
func baseLabelFor(labels []string) (branch string, extras []string) {
	const prefix = "base:"
	for _, label := range labels {
		if !strings.HasPrefix(label, prefix) {
			continue
		}
		b := strings.TrimPrefix(label, prefix)
		if b == "" {
			continue
		}
		if branch == "" {
			branch = b
		} else {
			extras = append(extras, b)
		}
	}
	return branch, extras
}

// baseBranchForItem scans item labels for a "base:<branch>" label and returns the
// named branch if it exists on the remote. If multiple base: labels are present, it
// uses the first and logs a warning. If the named branch does not exist on the remote,
// it logs a warning, posts an issue comment, and falls back to DefaultBaseBranch.
// Returns an error only when DefaultBaseBranch itself fails.
func (e *Engine) baseBranchForItem(item gh.ProjectItem, wm *WorktreeManager) (string, error) {
	candidate, extras := baseLabelFor(item.Labels)
	for _, branch := range extras {
		e.logf(item.Number, "warn", "multiple base: labels found, using %q (ignoring %q)\n", candidate, branch)
	}

	if candidate == "" {
		return wm.DefaultBaseBranch()
	}

	if wm.resolveBaseLabelBranch(candidate, item.Number) {
		e.logf(item.Number, "base", "using base branch %q from label\n", candidate)
		return candidate, nil
	}

	// Branch genuinely absent on the remote (confirmed via ls-remote) — log
	// warning, post comment once, fall back to default.
	e.logf(item.Number, "warn", "base: label branch %q not found on remote (verified via ls-remote), falling back to default\n", candidate)
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	warnKey := fmt.Sprintf("%s/%s#%d:%s", owner, repo, item.Number, candidate)
	if _, alreadyWarned := e.baseBranchWarnedSet.LoadOrStore(warnKey, true); !alreadyWarned {
		body := fmt.Sprintf("🏭 **Fabrik — base branch not found**\n\nFabrik checked the remote (`git ls-remote`) and could not find branch `%s` (from `base:%s` label). Falling back to the repository default branch.", candidate, candidate)
		e.postItemComment(item, body, true)
	}
	return wm.DefaultBaseBranch()
}

// isTransientError reports whether err represents a transient failure that is
// safe to retry: network-layer errors, unexpected EOF on partial responses, HTTP
// 5xx responses from GitHub, or connection-reset/i/o-timeout strings.
func isTransientError(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := err.Error()
	if strings.Contains(msg, "GitHub API returned 5") {
		return true
	}
	if strings.Contains(msg, "connection reset") || strings.Contains(msg, "i/o timeout") {
		return true
	}
	return false
}

// rateLimitErrorPatterns are substrings observed in GitHub's own GraphQL and
// REST error text for rate-limit/quota-exhaustion conditions: the REST
// primary rate limit ("API rate limit exceeded for ..."), the GraphQL primary
// rate limit ("API rate limit already exceeded for user ID ..."), and the
// REST secondary/abuse-detection rate limit ("You have exceeded a secondary
// rate limit..."). Matched case-insensitively against the full err.Error()
// string, which covers both GraphQL's "GraphQL error: %s" framing and REST's
// "GitHub API returned %d: %s" framing without needing to parse status codes.
// Deliberately specific multi-word phrases rather than a bare "rate limit" or
// "api rate limit" substring — see botServiceNoticePatterns (comments.go) for
// this codebase's prior experience with over-broad rate-limit substrings
// colliding with unrelated prose. "api rate limit exceeded" and "api rate
// limit already exceeded" (rather than a shared bare "api rate limit" prefix)
// were split out deliberately (PR review, pruefer): "api rate limit" alone
// would also match unrelated text that merely mentions the concept (e.g. a
// permissions error whose body quotes rate-limit documentation) without
// actually reporting an exhaustion, silently deferring an error that should
// have escalated. No bare "rate limit exceeded" entry: it would be a strict
// substring of both "api rate limit..." phrases above (PR review, pruefer)
// and adds no coverage they don't already provide.
var rateLimitErrorPatterns = []string{
	"api rate limit exceeded",
	"api rate limit already exceeded",
	"secondary rate limit",
	"abuse detection",
}

// isTransientAPIError reports whether err represents a transient, global
// GitHub API failure that should be retried without consuming a per-item
// escalation budget: everything isTransientError already recognizes (network
// errors, unexpected EOF, 5xx, connection reset, i/o timeout), plus GraphQL/
// REST rate-limit and secondary-rate-limit/abuse-detection exhaustion, which
// isTransientError does not cover. Unlike isTransientError, this predicate is
// scoped to callers deciding whether a failure is safe to defer indefinitely
// (#1313) rather than safe to retry a bounded number of times — anything not
// confidently recognized here must default to false (structural), never true.
func isTransientAPIError(err error) bool {
	if err == nil {
		return false
	}
	if isTransientError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	// GitHub's REST framing is "GitHub API returned %d: %s" (client.go) — 429
	// (Too Many Requests) is used exclusively for rate-limiting by GitHub's
	// API, unlike 403 (shared with permission errors), so a bare status-code
	// match is safe here without also checking body text. Added (PR review,
	// pruefer) because the phrase table alone would miss a future response
	// that returns 429 with body wording that doesn't match any known phrase.
	if strings.Contains(msg, "github api returned 429") {
		return true
	}
	for _, pattern := range rateLimitErrorPatterns {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}

// removeEditingLabel removes fabrik:editing, retrying up to 3 times with
// exponential backoff on transient errors. The GitHub mutation is performed
// directly here (not via removeLabel) so the retry loop can inspect the raw
// error and decide whether to retry; the shared cache write-through + echo
// tail is delegated to syncLabelRemoval so the idiom itself isn't re-typed.
func (e *Engine) removeEditingLabel(owner, repo string, issueNumber int) {
	item := gh.ProjectItem{Number: issueNumber, Repo: owner + "/" + repo}
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		res := e.reserveLabelRemoval(item, "fabrik:editing", "")
		err := e.client.RemoveLabelFromIssue(owner, repo, issueNumber, "fabrik:editing")
		if err == nil {
			e.syncLabelRemoval(item, "fabrik:editing", true)
			return
		}
		res.Cancel()
		if errors.Is(err, gh.ErrNotFound) {
			// Label already absent — treat as success and sync cache (no echo).
			e.syncLabelRemoval(item, "fabrik:editing", false)
			return
		}
		if !isTransientError(err) {
			if e.reconcileLabelWrite(item, "fabrik:editing", false, err) == labelWriteApplied {
				e.syncLabelRemoval(item, "fabrik:editing", false)
				return
			}
			e.logf(issueNumber, "warn", "could not remove editing label: %v\n", err)
			return
		}
		lastErr = err
		if attempt < maxAttempts-1 {
			delay := editingLabelRetryDelay << attempt
			time.Sleep(delay)
		}
	}
	if e.reconcileLabelWrite(item, "fabrik:editing", false, lastErr) == labelWriteApplied {
		e.syncLabelRemoval(item, "fabrik:editing", false)
		return
	}
	e.logf(issueNumber, "warn", "could not remove editing label after %d attempts: %v\n", maxAttempts, lastErr)
}

func (e *Engine) removeLockLabel(owner, repo string, issueNumber int, label string) {
	e.removeLabel(gh.ProjectItem{Number: issueNumber, Repo: owner + "/" + repo}, label)
}

func (e *Engine) removeInProgressLabel(owner, repo string, issueNumber int, stageName string) {
	e.removeLabel(gh.ProjectItem{Number: issueNumber, Repo: owner + "/" + repo}, fmt.Sprintf("stage:%s:in_progress", stageName))
}

func (e *Engine) addFailedLabel(owner, repo string, issueNumber int, stageName string) {
	e.addLabel(gh.ProjectItem{Number: issueNumber, Repo: owner + "/" + repo}, fmt.Sprintf("stage:%s:failed", stageName))
}

func (e *Engine) removeFailedLabel(owner, repo string, issueNumber int, stageName string) {
	e.removeLabel(gh.ProjectItem{Number: issueNumber, Repo: owner + "/" + repo}, fmt.Sprintf("stage:%s:failed", stageName))
}

// preserveWorkOnMarkerFailure commits and pushes the stage's work before
// finalizeStageOutcome pauses on a malformed FABRIK_PR_CREATE or
// FABRIK_SPAWN_CHILD marker (#2091, ADR 2091), so un-pausing resumes on the
// remote branch instead of redoing the stage's work. It mirrors the R8
// cancellation path (#1393): commitWIP (a no-op on the clean tree a completed
// Implement normally leaves) then pushBranchOnCancel, which never pauses — the
// caller is about to post the parse-failure pause itself, and the zero-ahead
// guard (#2089) must not add a second one. Failures, including a zero-ahead
// refusal, are logged only: they never suppress the parse-error comment or the
// pause. Read-only stages have nothing to commit.
//
// It returns a sentence for the pause comment describing what actually
// happened ("" when there was nothing to preserve), so the comment never
// claims a push that did not land.
func (e *Engine) preserveWorkOnMarkerFailure(item gh.ProjectItem, stage *stages.Stage, workDir string, claudeRan bool) string {
	if !claudeRan || stage.ReadOnly {
		return ""
	}
	e.commitWIP(workDir, item.Number, stage.Name)
	if prInMergeQueue(item) {
		// pushBranchOnCancel skips (returning nil) for a queued PR, so a nil
		// return would not mean the work landed on the remote.
		return "The stage's work was committed locally but not pushed: the PR is in the merge queue and a push would eject it.\n\n"
	}
	wm := e.worktreesFor(item.Repo)
	if pushErr := e.pushBranchOnCancel(item, wm); errors.Is(pushErr, ErrPushSkippedPRMerged) {
		// #2299 R5: the linked PR already merged; pushing would re-create its deleted branch.
		e.logf(item.Number, "push", "branch not pushed after marker parse failure: %v\n", pushErr)
		return "The stage's work was committed locally but not pushed: the linked PR has already merged.\n\n"
	} else if pushErr != nil {
		e.logf(item.Number, "warn", "could not push branch after marker parse failure: %v\n", pushErr)
		return "The stage's work could not be pushed (see the engine log); it remains in the local worktree.\n\n"
	}
	return "The stage's work was committed and pushed.\n\n"
}

// commitWIP commits any uncommitted changes in the worktree as a partial-progress
// commit. This preserves partial work when Claude hits max_turns or errors out.
func (e *Engine) commitWIP(workDir string, issueNumber int, stageName string) {
	dirty, err := isWorkingTreeDirty(workDir)
	if err != nil || !dirty {
		return // clean worktree or error checking, nothing to commit
	}

	// Stage all changes
	addCmd := exec.Command("git", "add", "-A")
	addCmd.Dir = workDir
	if _, err := addCmd.CombinedOutput(); err != nil {
		e.logf(issueNumber, "warn", "could not stage partial changes: %v\n", err)
		return
	}

	// Unstage any context files that were picked up by git add -A above.
	// This covers the case where context files were previously committed
	// (making them tracked) and then modified — the .gitignore inside
	// .fabrik-context/ only protects untracked files.
	resetCmd := exec.Command("git", "reset", "HEAD", "--", ".fabrik-context/")
	resetCmd.Dir = workDir
	if _, err := resetCmd.CombinedOutput(); err != nil {
		e.logf(issueNumber, "warn", "could not unstage context files: %v\n", err)
		return
	}

	// Commit
	msg := fmt.Sprintf("chore: partial %s stage progress (incomplete)", stageName)
	commitCmd := exec.Command("git", "commit", "-m", msg)
	commitCmd.Dir = workDir
	if _, err := commitCmd.CombinedOutput(); err != nil {
		e.logf(issueNumber, "warn", "could not commit partial progress: %v\n", err)
		return
	}

	e.logf(issueNumber, "info", "committed partial progress for incomplete %s stage\n", stageName)
}

// progressBaseline captures observable progress signals at the start of a stage
// invocation. Used by detectProgress to determine whether extension is warranted
// when Claude hits max_turns.
type progressBaseline struct {
	gitHeadSHA          string // HEAD commit SHA in the worktree (Implement, Review)
	commentCount        int    // total comment count on item (Validate)
	resolvedThreadCount int    // resolved PR review threads (Review)
	workingTreeDirty    bool   // true if worktree had uncommitted changes at baseline (Implement)
}

// hasExtendTurnsLabel returns true if item carries the "fabrik:extend-turns" label.
func hasExtendTurnsLabel(item gh.ProjectItem) bool {
	return hasLabel(item.Labels, "fabrik:extend-turns")
}

// snapshotBaseline captures observable progress state for stage before the first invocation.
func snapshotBaseline(stage *stages.Stage, item gh.ProjectItem, workDir string) progressBaseline {
	var b progressBaseline
	switch stage.Name {
	case "Implement":
		if sha, err := gitHeadSHA(workDir); err == nil {
			b.gitHeadSHA = sha
		}
		if dirty, err := isWorkingTreeDirty(workDir); err == nil {
			b.workingTreeDirty = dirty
		}
	case "Review":
		if sha, err := gitHeadSHA(workDir); err == nil {
			b.gitHeadSHA = sha
		}
		b.resolvedThreadCount = item.LinkedPRResolvedThreadCount
	case "Validate":
		b.commentCount = len(item.Comments)
	}
	return b
}

// gitHeadSHA runs "git rev-parse HEAD" in dir and returns the trimmed SHA.
func gitHeadSHA(dir string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitCommitCountBetween returns the number of commits reachable from after
// but not from before — i.e. how many commits landed on dir's branch between
// two HEAD captures. Used by runClaude (#1743) to report a measured commit
// count for a tools-denied invocation instead of asserting no progress was
// made without having checked.
func gitCommitCountBetween(dir, before, after string) (int, error) {
	cmd := exec.Command("git", "rev-list", "--count", before+".."+after)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("git rev-list --count %s..%s: %w", before, after, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parsing git rev-list output: %w", err)
	}
	return n, nil
}

// isWorkingTreeDirty returns true if dir has uncommitted changes other than
// engine-managed files (.fabrik-context/, .fabrik/issue.md).
func isWorkingTreeDirty(dir string) (bool, error) {
	cmd := exec.Command("git", "status", "--porcelain")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("git status --porcelain: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		path := strings.TrimSpace(line[2:])
		if isEngineManagedPath(path) {
			continue
		}
		return true, nil
	}
	return false, nil
}

// detectProgress checks whether measurable progress was made since baseline.
// Implement: new commits OR (baseline was clean AND working tree is now dirty).
// Review: new commits OR resolved reviewer thread count increased (GitHub re-fetch).
// Validate: total comment count increased (GitHub re-fetch).
// All other stages return false — no extension.
// logfFn is called exactly once per invocation with the verdict and evaluated signals.
// If a GitHub re-fetch fails, returns false and the error (conservative: fail as today).
func detectProgress(_ context.Context, stage *stages.Stage, item *gh.ProjectItem, baseline progressBaseline, workDir string, client GitHubClient, logfFn func(tag, format string, args ...any)) (bool, error) {
	switch stage.Name {
	case "Implement":
		sha, err := gitHeadSHA(workDir)
		if err != nil {
			logfFn("extend-turns", "progress check: git HEAD lookup failed: %v, has_progress=false — no extension\n", err)
			return false, err
		}
		if sha != baseline.gitHeadSHA {
			logfFn("extend-turns", "progress check: HEAD %s → %s (new commits), has_progress=true\n", baseline.gitHeadSHA, sha)
			return true, nil
		}
		// HEAD unchanged — check for uncommitted working-tree changes, but only
		// if the baseline was clean. A pre-existing dirty worktree does not count.
		dirty, err := isWorkingTreeDirty(workDir)
		if err != nil {
			logfFn("extend-turns", "progress check: HEAD %s (unchanged), working-tree check failed: %v, has_progress=false — no extension\n", sha, err)
			return false, nil
		}
		if !baseline.workingTreeDirty && dirty {
			logfFn("extend-turns", "progress check: HEAD %s (unchanged), working-tree dirty (baseline was clean), has_progress=true\n", sha)
			return true, nil
		}
		reason := "working-tree clean"
		if baseline.workingTreeDirty {
			reason = "baseline already dirty"
		}
		logfFn("extend-turns", "progress check: HEAD %s (unchanged), %s, has_progress=false — no extension\n", sha, reason)
		return false, nil
	case "Review":
		sha, err := gitHeadSHA(workDir)
		if err != nil {
			logfFn("extend-turns", "progress check: git HEAD lookup failed: %v, has_progress=false — no extension\n", err)
			return false, err
		}
		if sha != baseline.gitHeadSHA {
			logfFn("extend-turns", "progress check: HEAD %s → %s (new commits), has_progress=true\n", baseline.gitHeadSHA, sha)
			return true, nil
		}
		// No new commits — re-fetch to check resolved reviewer threads.
		// live-read-audited: extend-turns progress measurement on the caller's item copy; compares against a baseline, decides nothing about Store state
		if err := client.FetchItemDetails(item); err != nil {
			logfFn("extend-turns", "progress check: HEAD %s (unchanged), re-fetch failed: %v, has_progress=false — no extension\n", sha, err)
			return false, fmt.Errorf("re-fetching item for progress check: %w", err)
		}
		progress := item.LinkedPRResolvedThreadCount > baseline.resolvedThreadCount
		if progress {
			logfFn("extend-turns", "progress check: HEAD %s (unchanged), resolved threads %d → %d, has_progress=true\n",
				sha, baseline.resolvedThreadCount, item.LinkedPRResolvedThreadCount)
		} else {
			logfFn("extend-turns", "progress check: HEAD %s (unchanged), resolved threads %d (unchanged), has_progress=false — no extension\n",
				sha, baseline.resolvedThreadCount)
		}
		return progress, nil
	case "Validate":
		// live-read-audited: extend-turns progress measurement on the caller's item copy; compares against a baseline, decides nothing about Store state
		if err := client.FetchItemDetails(item); err != nil {
			fetchErr := fmt.Errorf("re-fetching item for progress check: %w", err)
			logfFn("extend-turns", "progress check: comments %d (fetch failed), has_progress=false, err=%v\n", baseline.commentCount, fetchErr)
			return false, fetchErr
		}
		progress := len(item.Comments) > baseline.commentCount
		if progress {
			logfFn("extend-turns", "progress check: comments %d → %d, has_progress=true\n", baseline.commentCount, len(item.Comments))
		} else {
			logfFn("extend-turns", "progress check: comments %d (unchanged), has_progress=false — no extension\n", baseline.commentCount)
		}
		return progress, nil
	}
	logfFn("extend-turns", "progress check: stage %s has no progress signal, has_progress=false\n", stage.Name)
	return false, nil
}

// snapshotAllRepoRefs snapshots branch refs in every registered bare-clone repository.
// It reads the worktreeManagers map under e.mu, then runs git for-each-ref outside the
// lock. Returns a map of "owner/repo" → (refname → SHA). Errors for individual repos
// are logged and silently skipped so a transient git failure in one repo does not block
// the audit for others.
func (e *Engine) snapshotAllRepoRefs(issueNumber int) map[string]map[string]string {
	// Collect repo→baseDir pairs under lock.
	e.mu.Lock()
	type repoDirPair struct {
		repo    string
		baseDir string
	}
	pairs := make([]repoDirPair, 0, len(e.worktreeManagers))
	for repo, wm := range e.worktreeManagers {
		pairs = append(pairs, repoDirPair{repo: repo, baseDir: wm.baseDir})
	}
	e.mu.Unlock()

	result := make(map[string]map[string]string, len(pairs))
	for _, p := range pairs {
		refs, err := snapshotRepoRefs(p.baseDir)
		if err != nil {
			// Skip rather than store an empty map: an empty baseline would cause all
			// refs found in the post-audit snapshot to be flagged as "new ref" violations.
			// crossRepoViolations skips repos absent from the before snapshot.
			e.logf(issueNumber, "audit", "warn: could not snapshot refs for %s: %v\n", p.repo, err)
			continue
		}
		result[p.repo] = refs
	}
	return result
}

// handleBoundaryViolation posts a comment describing cross-repo ref mutations,
// pauses the issue (fabrik:paused + stage:<name>:failed), records the failure
// state, and releases the lock. Called after detecting violations from the
// post-run audit.
func (e *Engine) handleBoundaryViolation(owner, repo string, repoStr string, item gh.ProjectItem, stage *stages.Stage, violations []string, releaseLock func()) {
	e.logf(item.Number, "audit", "worktree boundary violation detected in stage %q: %d unauthorized ref mutation(s)\n", stage.Name, len(violations))

	violationList := strings.Join(violations, "\n- ")
	comment := fmt.Sprintf(
		"🏭 **Fabrik — worktree boundary violation**\n\nStage **%s** mutated refs in repositories outside its assigned worktree. The stage has been failed and the issue has been paused. No automatic cleanup was performed — human review is required.\n\n**Detected violations:**\n- %s\n\nTo retry after investigating: remove the `fabrik:paused` label.",
		stage.Name, violationList,
	)

	e.postItemComment(item, comment, false)

	// Add fabrik:paused so itemNeedsWork skips this issue until the user
	// removes it. Without fabrik:paused the clearFailedStage path in
	// processItem would auto-clear the failed label on the next poll cycle.
	e.applyPauseLabels(item, pauseCauseFailed, false)
	e.setStatusLine(item, statusLinePaused("worktree boundary violation")) // display-only (#2048)

	e.addFailedLabel(owner, repo, item.Number, stage.Name)

	// Record StageAttempted so cooldown applies; do NOT call StageRetryIncremented.
	// Record EnginePaused so clearFailedStage fires (and removes the failed label)
	// when the user removes fabrik:paused.
	e.store.Apply(itemstate.StageAttempted{
		Repo:      repoStr,
		Number:    item.Number,
		StageName: stage.Name,
		At:        time.Now(),
	})
	e.store.Apply(itemstate.EnginePaused{
		Repo:      repoStr,
		Number:    item.Number,
		StageName: stage.Name,
	})

	releaseLock()
}

// apiKeyHelperDetectedError signals that a Claude invocation was skipped
// because the worktree's own .claude/settings.json or settings.local.json
// sets apiKeyHelper (R13).
// This mirrors claudeUsageLimitError's shape exactly: the stage never ran, so
// this must be excluded from max_retries — see handleAPIKeyHelperDetected in
// this file, the sole consumer (via errors.As). Unlike the startup-time
// checkAPIKeyHelper (engine/startup.go, R10-R12), this is a repo-resident
// setting that doesn't exist until a worktree is materialized, so it can only
// be checked per-invocation, not once at engine startup.
type apiKeyHelperDetectedError struct {
	// Layer is always "worktree" — kept as a field (rather than a hardcoded
	// string in the error message) so this stays structurally parallel to
	// settingsLayer/findAPIKeyHelper in startup.go.
	Layer string
	// Path is the worktree settings file that set apiKeyHelper, for logging
	// and for the comment posted to the issue.
	Path string
}

func (e *apiKeyHelperDetectedError) Error() string {
	return fmt.Sprintf("apiKeyHelper detected in %s settings %s", e.Layer, e.Path)
}

// handleUsageLimitExit is called by finalizeStageOutcome when a Claude
// invocation exited because the account's usage limit was hit (see
// claudeUsageLimitError in claude.go), not because the stage genuinely
// failed. It mirrors handleBoundaryViolation's "StageAttempted without
// StageRetryIncremented" split (ADR-1119): the invocation is recorded so the
// normal per-issue dispatch cooldown applies, but nothing that implies a
// genuine failed run happens — no commitWIP/push (nothing was produced), no
// markCommentsSeenByStage, no StageRetryIncremented, no stage:<name>:failed,
// no fabrik:paused. The actual hammering prevention is the account-wide
// Claude dispatch usage-limit hold activated by runInvocationWithExtension (see
// activateClaudeUsageLimit in usage_limit_backoff.go, ADR-1120) before this
// is even called — the per-issue cooldown here is a secondary guard. The
// explanatory comment and fabrik:claude-limit label are applied only on the
// transition into the condition (label absent -> applied); while the label
// remains set across repeated poll cycles, this is a no-op, matching the
// non-spamming behavior of other gate labels such as fabrik:awaiting-ci.
func (e *Engine) handleUsageLimitExit(p stageOutcomeParams, limitErr *claudeUsageLimitError) {
	item := p.item
	stage := p.stage
	repoStr := p.repoStr

	resetSuffix := usageLimitResetSuffix(limitErr, time.Now())
	e.logf(item.Number, "claude-limit", "stage %q did not run — Claude account usage limit hit%s\n", stage.Name, resetSuffix)

	// Record StageAttempted so the normal dispatch cooldown applies — this is
	// the fix for "don't simply set claudeRan=false", which would otherwise
	// retry on the very next poll and hammer the limit in a tight loop.
	// StageRetryIncremented is deliberately never called: the stage never ran.
	e.store.Apply(itemstate.StageAttempted{
		Repo:      repoStr,
		Number:    item.Number,
		StageName: stage.Name,
		At:        time.Now(),
	})
	// The retry waits out the dispatch cooldown and, on top of it, the account-wide
	// usage-limit hold; the deriver measures starvation from the hold's lift (#2170).
	retryAt := e.now().Add(e.stageRetryBackoff())
	e.emitRetryScheduled(item, stage, "claude-usage-limit", retryAt)
	// Admit the item when both the dispatch cooldown and the account-wide hold
	// have passed, so an expiry during the hold is not admitted only to be
	// refused (#2232).
	if hold, held := e.claudeUsageLimitedUntilTime(e.now()); held && hold.After(retryAt) {
		retryAt = hold
	}
	if !postRunRetryRecordDisabled.Load() {
		e.recordStageRetryCooldownUntil(item, retryAt)
	}

	if !hasLabel(item.Labels, "fabrik:claude-limit") {
		comment := fmt.Sprintf(
			"🏭 **Fabrik — Claude usage limit hit**\n\nStage **%s** did not run because the Claude account usage limit was reached%s. This is not a stage failure — it does not count against `max_retries`. Fabrik has held Claude dispatch account-wide (not just for this issue) and will resume automatically once the backoff passes, or as soon as any invocation succeeds — no operator action is required. If this looks like a false positive, apply `fabrik:clear-claude-limit` to any open board item to end the usage-limit hold immediately, with no engine restart needed. The `fabrik:claude-limit` label clears once the usage-limit hold lifts, both on this issue (next non-limit invocation) and account-wide (every open issue still carrying it).",
			stage.Name, resetSuffix,
		)
		e.postItemComment(item, comment, false)
		e.addLabel(item, "fabrik:claude-limit")
		// Only the item whose invocation hit the limit is written (#2048): the
		// usage-limit hold is account-wide, but one write per detection keeps volume low
		// and the per-item label sweep already clears the label.
		if until, ok := e.claudeUsageLimitedUntilTime(e.now()); ok {
			e.setStatusLine(item, statusLineClaudeLimit(until))
		}
	}

	p.release()
}

// handleAuthFailedExit is finalizeStageOutcome's arm for an unusable Claude login
// (ADR 2642), whether this invocation hit it or the hold's own gate refused it.
// The same "StageAttempted, never StageRetryIncremented" split as
// handleUsageLimitExit, but with no item comment, label, status line or pause:
// the condition is account-wide and is surfaced once on the operator surfaces
// (warnings panel, health, situation, channel), not on every item the daemon
// touches. The item gets an admission cooldown until the next probe, so it is
// neither hot-looped nor stranded (ADR-2407).
func (e *Engine) handleAuthFailedExit(p stageOutcomeParams, authErr *claudeAuthFailedError) {
	item := p.item
	stage := p.stage

	e.logf(item.Number, "claude-auth", "stage %q did not run — Claude authentication failed; not charged against max_retries\n", stage.Name)
	e.store.Apply(itemstate.StageAttempted{
		Repo:      p.repoStr,
		Number:    item.Number,
		StageName: stage.Name,
		At:        time.Now(),
	})
	retryAt := e.now().Add(e.stageRetryBackoff())
	if info, held := e.claudeAuthHeldInfo(); held && info.NextProbeAt.After(retryAt) {
		retryAt = info.NextProbeAt
	}
	e.emitRetryScheduled(item, stage, "claude-auth", retryAt)
	if !postRunRetryRecordDisabled.Load() {
		e.recordStageRetryCooldownUntil(item, retryAt)
	}
	p.release()
}

// handleAPIKeyHelperDetected is called by finalizeStageOutcome when a Claude
// invocation was skipped because the worktree's own .claude/settings.json or
// settings.local.json sets apiKeyHelper (see apiKeyHelperDetectedError above,
// R13). It mirrors
// handleUsageLimitExit exactly: StageAttempted is recorded so the normal
// dispatch cooldown applies, but StageRetryIncremented is never called — the
// stage never ran, so this must not count against max_retries, and no
// stage:<name>:failed/fabrik:paused is applied. The explanatory comment and
// fabrik:api-key-helper-detected label are applied only on the transition
// into the condition (label absent -> applied); a human fixing the worktree
// file is enough to self-resolve on the next poll — see the label clear in
// finalizeStageOutcome, structurally identical to fabrik:claude-limit's.
func (e *Engine) handleAPIKeyHelperDetected(p stageOutcomeParams, apiKeyErr *apiKeyHelperDetectedError) {
	item := p.item
	stage := p.stage
	repoStr := p.repoStr

	e.logf(item.Number, "warn", "stage %q did not run — apiKeyHelper detected in %s\n", stage.Name, apiKeyErr.Path)

	// Record StageAttempted so the normal dispatch cooldown applies — the
	// stage never ran, so StageRetryIncremented is deliberately never called.
	e.store.Apply(itemstate.StageAttempted{
		Repo:      repoStr,
		Number:    item.Number,
		StageName: stage.Name,
		At:        time.Now(),
	})

	if !hasLabel(item.Labels, "fabrik:api-key-helper-detected") {
		comment := fmt.Sprintf(
			"🏭 **Fabrik — apiKeyHelper refused**\n\nStage **%s** did not run because `%s` sets `apiKeyHelper`. Fabrik refuses to invoke Claude while apiKeyHelper is configured anywhere in the resolved settings chain, since it can supply API credentials outside Fabrik's control regardless of environment scrubbing. This is not a stage failure — it does not count against `max_retries`. Remove `apiKeyHelper` from `%s` to resolve; the `fabrik:api-key-helper-detected` label clears automatically on the next successful invocation. See docs/USER_GUIDE.md.",
			stage.Name, apiKeyErr.Path, apiKeyErr.Path,
		)
		e.postItemComment(item, comment, false)
		e.addLabel(item, "fabrik:api-key-helper-detected")
	}

	p.release()
}

// handleAPIErrorExit is called by finalizeStageOutcome when a Claude
// invocation exited on a transient Anthropic-side API error (see
// claudeAPIErrorExit in claude.go, #1458), not because the stage genuinely
// failed. Structurally the same "StageAttempted, never StageRetryIncremented"
// split as handleUsageLimitExit/handleAPIKeyHelperDetected, but deliberately
// a fifth, more minimal shape (#1458 R4): no durable label, no issue
// comment. The condition is per-invocation and self-resolving on the next
// attempt, so a label would be indistinguishable from the orphaned-durable-
// state leak ADR-1183's sweep exists to clean up, and a comment for a
// self-healing event is noise — log only. The dispatch cooldown that
// StageAttempted activates (via LastAttemptAt) is the mechanism that bounds
// the stage-dispatch retry loop (#1458 R6); see ADR-1458 for why the
// comment-triggered dispatch path is bounded differently (the existing
// comment-processing circuit breaker, not this handler).
func (e *Engine) handleAPIErrorExit(p stageOutcomeParams, apiErr *claudeAPIErrorExit) {
	item := p.item
	stage := p.stage
	repoStr := p.repoStr

	e.logf(item.Number, "claude", "stage %q did not run — transient api_error (num_turns=%d, cost=$%.4f); not charged against max_retries\n", stage.Name, apiErr.NumTurns, apiErr.CostUSD)

	// Record StageAttempted so the normal dispatch cooldown applies — the
	// stage never ran, so StageRetryIncremented is deliberately never called.
	e.store.Apply(itemstate.StageAttempted{
		Repo:      repoStr,
		Number:    item.Number,
		StageName: stage.Name,
		At:        time.Now(),
	})
	e.emitRetryScheduled(item, stage, "api-error", e.now().Add(e.stageRetryBackoff()))
	e.recordPostRunRetryCooldown(item, e.stageRetryBackoff())

	p.release()
}

// handleStopRequest is called by the stop handler goroutine when the TUI sends a
// StopRequest. It cancels the in-flight per-issue context (if any), clears
// stage:<Name>:in_progress directly (R2/#1393 — not left to the cancelled
// worker goroutine's own release(), which is a race, not a guarantee), then
// routes fabrik:paused + fabrik:awaiting-input + the audit comment through the
// shared pauseInterruptedIssue primitive (R3/#1393, ADR-1393) — the same one
// the daemon-wide clean-stop pause uses (shutdown.go). All errors are logged
// and do not prevent subsequent steps from running.
func (e *Engine) handleStopRequest(ctx context.Context, req tui.StopRequest) {
	repoStr := req.Repo
	if repoStr == "" {
		repoStr = e.defaultRepo()
	}
	iKey := fmt.Sprintf("%s#%d", repoStr, req.IssueNumber)

	// Cancel the per-issue context if the worker is still in flight.
	if v, ok := e.issueCtxs.Load(iKey); ok {
		entry := v.(issueCtxEntry)
		entry.holder.val.Store("user_stop")
		entry.cancel()
	} else {
		e.logf(req.IssueNumber, "stop", "no in-flight worker for %s — applying labels only\n", iKey)
	}

	item := gh.ProjectItem{Number: req.IssueNumber, Repo: repoStr}

	// R2 (#1393): clear stage:<Name>:in_progress directly, independent of
	// whether the cancelled worker goroutine ever reaches its own release().
	// Safe against a race with that goroutine — applyLabelRemove already
	// treats gh.ErrNotFound as success, so a second removal of an
	// already-removed label is a no-op, not an error.
	if req.StageName != "" {
		owner, repo := parseOwnerRepo(repoStr)
		e.removeInProgressLabel(owner, repo, req.IssueNumber, req.StageName)
	}

	// AC2 idempotency (exactly-one-comment) guard now lives inside
	// pauseInterruptedIssue itself, under a per-issue mutex, rather than
	// being precomputed here — see pauseInterruptedIssue's doc comment
	// (review finding: a concurrent daemon shutdown pause for the same issue
	// could otherwise race this same "not yet paused" check and double-post).
	stoppedBy := "stopped from TUI"
	if who := e.operatorNote(); who != "" {
		stoppedBy += " by " + who
	}
	comment := fmt.Sprintf(
		"🏭 **Fabrik — %s**\n\nStage **%s** was stopped manually from the TUI. Remove `fabrik:paused` to resume.",
		stoppedBy, req.StageName,
	)
	e.pauseInterruptedIssue(item, pauseCauseOther, comment)
}
