package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/handarbeit/fabrik/boardcache"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

const (
	heartbeatInterval       = 30 * time.Second
	staleWorkerScanInterval = 60 * time.Second

	// legacyLockMinAge is how old a legacy fabrik:locked:<user> label must be
	// before the App-mode startup sweep removes it (#1893) — comfortably longer
	// than a stage's wall time, so a lock a live PAT-mode instance is holding
	// under that user is never stripped.
	legacyLockMinAge = 2 * time.Hour
)

// workerStaleTimeout returns the configured WorkerStaleTimeout, defaulting to
// 5 minutes when zero. Must be longer than heartbeatInterval×2.
func (e *Engine) workerStaleTimeout() time.Duration {
	if e.cfg.WorkerStaleTimeout > 0 {
		return e.cfg.WorkerStaleTimeout
	}
	return 5 * time.Minute
}

// isWorkerStale reports whether a WorkerHandle should be treated as dead.
// Returns true only when ALL of the following hold:
//   - w is non-nil
//   - w.PID > 0 (PID has been set; skip freshly-entered workers)
//   - time.Since(w.LastSignAt) > threshold (heartbeat is stale)
//   - !isProcessAlive(w.PID) (signal-0 confirms the process is dead)
//
// The "both conditions" requirement prevents spurious clearing of live workers
// whose heartbeat goroutine is merely delayed under system load (EC-2).
func isWorkerStale(w *itemstate.WorkerHandle, threshold time.Duration) bool {
	if w == nil || w.PID <= 0 {
		return false
	}
	if time.Since(w.LastSignAt) <= threshold {
		return false
	}
	return !isProcessAlive(w.PID)
}

// startHeartbeat runs a goroutine that sends WorkerHeartbeat mutations every
// heartbeatInterval until done is closed or ctx is cancelled. The goroutine
// exits cleanly when the dispatch goroutine's defer closes done.
func (e *Engine) startHeartbeat(ctx context.Context, repo string, number int, done <-chan struct{}) {
	interval := heartbeatInterval
	if e.heartbeatIntervalOverride > 0 {
		interval = e.heartbeatIntervalOverride
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				e.store.Apply(itemstate.WorkerHeartbeat{
					Repo:   repo,
					Number: number,
					At:     time.Now(),
				})
			}
		}
	}()
}

// startWorkerDetector starts a background goroutine that scans for stale
// workers (workers whose LastSignAt is older than staleWorkerThreshold).
// For each stale worker, it verifies liveness via signal 0:
//   - PID dead: removes lock and in-progress labels, clears Worker in store.
//   - PID alive but heartbeat stale: logs a warning; does not remove labels.
func (e *Engine) startWorkerDetector(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(staleWorkerScanInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				e.runWorkerDetectorScan()
			}
		}
	}()
}

func (e *Engine) runWorkerDetectorScan() {
	lockLabel := e.lockLabel()
	threshold := e.workerStaleTimeout()
	for _, snap := range e.store.All() {
		w := snap.Worker()
		if w == nil {
			continue
		}
		if w.Queued {
			// A queued worker (#2121) holds no worker slot, process or lock — there
			// is nothing to be stale about. Its goroutine's deferred WorkerExited
			// ends the record; the wait for a slot is deliberately not bounded.
			continue
		}
		if w.PID <= 0 {
			// PID not yet set (or invalid). Normally this is just a freshly-entered
			// worker still on its way to onPIDReady — skip this cycle and let it
			// arrive. #1303: but if the dispatch goroutine hangs BEFORE onPIDReady
			// fires (e.g. stuck in ensureRepoReady, before processComments starts the
			// child process), no PID is ever recorded — isWorkerStale's signal-0
			// liveness check can never run for it, so an unconditional skip here would
			// let the WorkerEntered marker (and the fabrik:locked:<user> /
			// stage:<name>:in_progress labels it gates) outlive that goroutine
			// indefinitely, permanently suppressing dispatch for the item. Apply the
			// same staleness threshold against w.StartedAt instead (LastSignAt never
			// starts ticking for a worker that never reached PID assignment, so it
			// cannot be used here) and clear on timeout — this can't be confirmed dead
			// via signal-0, so it is a timeout-based clear, not a confirmed-dead clear.
			if time.Since(w.StartedAt) > threshold {
				repo := snap.Repo()
				number := snap.Number()
				e.handleUnverifiablePIDWorker(repo, number, lockLabel, w, threshold)
			}
			continue
		}
		// A real PID is now known — this item can no longer be in the R4
		// unverifiable-cycles bookkeeping state (#1779), whether it got here via
		// the normal onPIDReady callback or via sentinel-probe PID adoption below.
		e.clearSentinelProbeFailures(snap.Repo(), snap.Number())
		if time.Since(w.LastSignAt) <= threshold {
			continue
		}
		// Stale heartbeat detected. Verify liveness via signal 0.
		repo := snap.Repo()
		number := snap.Number()
		if !isWorkerStale(w, threshold) {
			// Process is alive but heartbeat is stale. Log warning; do not kill.
			e.logf(number, "worker-detector", "stale heartbeat for PID %d (stage %q) — process alive, waiting for natural exit\n", w.PID, w.StageName)
		} else {
			// Signal 0 failed — process is dead. Clear so the item can be re-dispatched.
			e.logf(number, "worker-liveness", "stale worker handle (pid=%d last_sign=%v) — clearing\n", w.PID, w.LastSignAt)
			e.cleanupStaleWorker(repo, number, lockLabel, w.StageName)
		}
	}
}

// handleUnverifiablePIDWorker is reached once a PID<=0 worker has exceeded
// workerStaleTimeout against its StartedAt (#1303's original trigger). Before
// clearing it blind, it probes for a live process carrying the worker's
// deterministic sessionNameSentinel (R1, #1779) — the same --name value
// passed on every worker invocation (claude.go), previously observational
// only. Three outcomes:
//   - sentinel found live (R2): mirror the PID-recorded path's posture — log
//     and wait for natural exit, adopting the discovered PID (if any) into
//     the worker handle so ordinary signal-0 liveness governs from the next
//     scan cycle onward.
//   - sentinel affirmatively not found (R3): clear exactly as before #1779 —
//     the #1303 regression guard.
//   - the probe itself failed, e.g. no `ps`, non-zero exit, timeout, or an
//     unsupported platform (R4): defer the clear for a bounded number of
//     consecutive scan cycles (sentinelProbeUnverifiableCycleLimit) rather
//     than clearing immediately or deferring forever; once the bound is
//     reached, clear anyway, logged as unverified.
//
// When no worker in this process could ever carry a sentinel at all
// (claudeNameFlagSupported == false, a one-time process-lifetime capability
// probe — see claude.go), the sentinel probe is skipped entirely: it could
// only ever report "not found," so skipping avoids a needless subprocess
// spawn every scan cycle and falls straight through to R3's plain clear.
func (e *Engine) handleUnverifiablePIDWorker(repo string, number int, lockLabel string, w *itemstate.WorkerHandle, threshold time.Duration) {
	elapsed := time.Since(w.StartedAt).Round(time.Second)
	if !claudeNameFlagSupported {
		e.logf(number, "worker-liveness", "worker never reached PID assignment (started %v ago) — clearing, could not verify liveness\n", elapsed)
		e.cleanupStaleWorker(repo, number, lockLabel, w.StageName)
		return
	}

	sentinel := sessionNameSentinel(repo, number, w.StageName)
	result := sentinelProbeFn(sentinel)

	switch {
	case result.Err != nil:
		failures := e.recordSentinelProbeFailure(repo, number)
		if failures < sentinelProbeUnverifiableCycleLimit {
			e.logf(number, "worker-liveness", "sentinel probe unverifiable (worker started %v ago, %d/%d consecutive failures) — deferring clear: %v\n", elapsed, failures, sentinelProbeUnverifiableCycleLimit, result.Err)
			return
		}
		e.logf(number, "worker-liveness", "worker never reached PID assignment (started %v ago) — clearing UNVERIFIED after %d consecutive sentinel-probe failures: %v\n", elapsed, failures, result.Err)
		e.cleanupStaleWorker(repo, number, lockLabel, w.StageName)
	case result.Live:
		e.clearSentinelProbeFailures(repo, number)
		if result.PID > 0 {
			e.store.Apply(itemstate.WorkerPIDSet{Repo: repo, Number: number, PID: result.PID})
			// Give the newly-adopted PID a fresh heartbeat baseline so the
			// ordinary signal-0 path (which requires BOTH a stale heartbeat
			// AND a failed signal-0) does not immediately treat it as
			// already-stale on the very next scan cycle.
			e.store.Apply(itemstate.WorkerHeartbeat{Repo: repo, Number: number, At: time.Now()})
			e.logf(number, "worker-liveness", "sentinel %q found live (pid=%d, worker started %v ago) — adopting PID, signal-0 liveness now governs\n", sentinel, result.PID, elapsed)
		} else {
			e.logf(number, "worker-liveness", "sentinel %q found live (worker started %v ago) — waiting for natural exit\n", sentinel, elapsed)
		}
	default:
		e.clearSentinelProbeFailures(repo, number)
		e.logf(number, "worker-liveness", "worker never reached PID assignment (started %v ago) — clearing, could not verify liveness (sentinel %q not found)\n", elapsed, sentinel)
		e.cleanupStaleWorker(repo, number, lockLabel, w.StageName)
	}
}

// sentinelProbeFailureKey builds the sentinelProbeFailures map key for a
// given (repo, issueNumber) pair.
func sentinelProbeFailureKey(repo string, number int) string {
	return fmt.Sprintf("%s#%d", repo, number)
}

// recordSentinelProbeFailure increments and returns the consecutive
// sentinel-probe-failure count for (repo, number) — see sentinelProbeFailures'
// doc comment on the Engine struct (R4, #1779).
func (e *Engine) recordSentinelProbeFailure(repo string, number int) int {
	key := sentinelProbeFailureKey(repo, number)
	e.sentinelProbeFailuresMu.Lock()
	defer e.sentinelProbeFailuresMu.Unlock()
	e.sentinelProbeFailures[key]++
	return e.sentinelProbeFailures[key]
}

// clearSentinelProbeFailures resets the consecutive sentinel-probe-failure
// count for (repo, number). Safe to call unconditionally (harmless no-op) —
// called whenever a worker leaves the unverifiable state: sentinel found
// live, sentinel confirmed not found, cleared after the R4 bound, or a real
// PID reaches the store via the ordinary onPIDReady callback.
func (e *Engine) clearSentinelProbeFailures(repo string, number int) {
	key := sentinelProbeFailureKey(repo, number)
	e.sentinelProbeFailuresMu.Lock()
	defer e.sentinelProbeFailuresMu.Unlock()
	delete(e.sentinelProbeFailures, key)
}

// cleanupStaleWorker removes the lock and in-progress labels for a dead worker
// and clears the Worker and Lock entries in the store.
func (e *Engine) cleanupStaleWorker(repo string, number int, lockLabel string, stageName string) {
	e.store.Apply(itemstate.WorkerExited{Repo: repo, Number: number})
	// Also release the lock state so cleanupLockedIssues() on graceful shutdown
	// does not try to remove already-absent labels and log spurious warnings.
	e.store.Apply(itemstate.LocalLockReleased{Repo: repo, Number: number})
	// Every clear path terminates this worker's R4 unverifiable-cycles bookkeeping
	// (#1779), whether the clear originated from confirmed-dead signal-0, the
	// #1303 plain timeout, a confirmed-not-found sentinel, or the R4 bound itself.
	e.clearSentinelProbeFailures(repo, number)

	owner, repoName := parseOwnerRepo(repo)
	e.removeLockLabel(owner, repoName, number, lockLabel)
	e.removeInProgressLabel(owner, repoName, number, stageName)
	e.logf(number, "worker-detector", "stale worker cleanup complete for stage %q\n", stageName)
}

// forEachStaleUnworkedItem iterates store items that have no active Worker
// (grace period for in-session workers) and carry label, invoking fn for each.
func (e *Engine) forEachStaleUnworkedItem(label string, fn func(snap itemstate.Snapshot, owner, repoName string, number int)) {
	for _, snap := range e.store.All() {
		if snap.Worker() != nil {
			continue
		}
		if !hasLabel(snap.Labels(), label) {
			continue
		}
		owner, repoName := parseOwnerRepo(snap.Repo())
		fn(snap, owner, repoName, snap.Number())
	}
}

// RunStartupCleanup runs the five one-shot startup recovery scans Run() has
// always run, in order, immediately after the first successful poll cycle:
// runStartupCleanup (stale fabrik:locked:<user>/fabrik:editing/fabrik:reworking labels),
// runStartupOrphanedInProgressScan, runStartupBareInProgressScan (both
// engine/worker_liveness.go), runStartupTransientLabelScan
// (engine/startup.go), and runStartupTerminalScan (engine/terminal.go).
// Run() itself now calls this method instead of the five separate calls —
// same functions, same order, same behavior.
//
// This is a test seam (ADR-1592, mirroring PollOnce/ADR-1449 and
// PollWithBackoff/RegisterObservers above): all five scans are unexported
// and called only from Run(), so gap 3 (#1592) — stale-worker-label reaping
// N polls after the owning worker dies — is otherwise 100% unreachable from
// tests/sim, the same shape of gap the other two seams close for their own
// target code. A scenario calls this once after RestartEnv rebuilds the
// Engine, mirroring where Run() calls it in production: immediately after
// the store is first populated.
//
// Deliberately excludes the periodic runWorktreeJanitor/runLogJanitor/
// runSessionJanitor calls Run() makes alongside these scans (gated
// separately on cfg.JanitorIntervalHours > 0) — those are a distinct,
// ongoing concern, not part of the one-shot startup recovery pass this
// method names.
func (e *Engine) RunStartupCleanup() {
	e.runStartupCleanup()
	e.runStartupOrphanedInProgressScan()
	e.runStartupBareInProgressScan()
	e.runStartupTransientLabelScan()
	e.runStartupTerminalScan()
}

// runStartupCleanup scans the store for items that have a fabrik:locked:<user>
// label but no active Worker (Worker == nil). This catches the restart case where
// a prior Fabrik instance crashed, leaving stale lock labels behind. Two further
// passes follow the same "stale label + no active Worker()" shape for
// fabrik:editing and fabrik:reworking (#1802).
//
// Must be called after the store is populated by the first poll cycle.
func (e *Engine) runStartupCleanup() {
	lockLabel := e.lockLabel()
	var cleaned int
	e.forEachStaleUnworkedItem(lockLabel, func(snap itemstate.Snapshot, owner, repoName string, number int) {
		repo := snap.Repo()

		e.logf(number, "startup", "found stale lock label from prior crash — removing\n")
		e.removeLockLabel(owner, repoName, number, lockLabel)

		// Remove all stage:*:in_progress labels (StageName unavailable after restart).
		for _, label := range snap.Labels() {
			if strings.HasPrefix(label, "stage:") && strings.HasSuffix(label, ":in_progress") {
				if err := e.client.RemoveLabelFromIssue(owner, repoName, number, label); err != nil {
					e.logf(number, "warn", "could not remove stale in_progress label %q: %v\n", label, err)
				} else {
					e.logf(number, "startup", "removed stale label %q\n", label)
					if c := e.localWriter(); c != nil {
						c.ApplyLabelRemoved(boardcache.ItemKey(owner+"/"+repoName, number), label)
					}
				}
			}
		}

		// No-op since Worker is already nil, but applied for idempotency.
		e.store.Apply(itemstate.WorkerExited{Repo: repo, Number: number})
		cleaned++
	})
	if cleaned > 0 {
		e.logf(0, "startup", "startup cleanup: removed stale locks from %d issue(s)\n", cleaned)
	}

	// Legacy-lock migration (#1893, R8): a deployment that switched from PAT/
	// user mode to App auth may have crashed holding fabrik:locked:<user>. The
	// lock identity is now App-derived, so that label reads as "locked by
	// another instance" and would strand the item forever — nothing above
	// removes a label other than our own. Sweep exactly the label the still-
	// configured user: would have produced (this instance's own former lock),
	// on items with no live local Worker. Sweeping every foreign
	// fabrik:locked:* label instead would strip another live instance's lock.
	// The value is read only to name that label; it is never used as an identity.
	// Nothing ties that label to *this* instance, though: a PAT-mode instance
	// still running as the same user legitimately holds it. So only a label
	// older than legacyLockMinAge is swept (a live stage's lock is bounded by
	// its wall time; a crash leftover is older), and one whose age cannot be
	// read is left alone with a log line — stranding an item until a human
	// removes the label is recoverable, stripping a live lock is not.
	if legacy := e.legacyLockLabel(); legacy != "" {
		var swept int
		e.forEachStaleUnworkedItem(legacy, func(snap itemstate.Snapshot, owner, repoName string, number int) {
			applied, err := e.labelTimeClient(readerWorkerLiveness).FetchLabelAppliedAt(owner, repoName, number, legacy)
			if err != nil {
				e.logf(number, "startup", "legacy operator lock label %q: could not read its age (%v) — leaving it; remove it by hand if no other instance holds it\n", legacy, err)
				return
			}
			if !applied.IsZero() && e.now().Sub(applied) < legacyLockMinAge {
				e.logf(number, "startup", "legacy operator lock label %q applied %s ago — may belong to a live instance running as that user; leaving it (remove it by hand if that instance is gone)\n", legacy, e.now().Sub(applied).Round(time.Second))
				return
			}
			e.logf(number, "startup", "found legacy operator lock label %q (pre-App-auth) — removing\n", legacy)
			e.removeLockLabel(owner, repoName, number, legacy)
			swept++
		})
		if swept > 0 {
			e.logf(0, "startup", "startup cleanup: removed legacy operator lock from %d issue(s)\n", swept)
		}
	}

	// Second pass: remove stale fabrik:editing labels left by prior crashes.
	var cleanedEditing int
	e.forEachStaleUnworkedItem("fabrik:editing", func(snap itemstate.Snapshot, owner, repoName string, number int) {
		e.logf(number, "startup", "found stale editing label from prior crash — removing\n")
		e.removeEditingLabel(owner, repoName, number)
		cleanedEditing++
	})
	if cleanedEditing > 0 {
		e.logf(0, "startup", "startup cleanup: attempted stale editing label removal on %d issue(s)\n", cleanedEditing)
	}

	// Third pass (#1802, R3): restore a stage's stale-cleared stage:<Stage>:complete
	// label left behind by a crash mid-rework (beginStageRework landed, but the
	// owning process died before endStageRework could restore it). Mirrors the
	// fabrik:editing pass above structurally — same "stale label + no active
	// Worker()" trigger, startup-only, no per-poll retry/escalation, since this
	// condition can only arise from an in-process crash, not an async external
	// condition. fabrik:reworking:<Stage>'s own mark-first-then-clear invariant
	// (beginStageRework) guarantees the marker's mere presence is always a safe,
	// idempotent restore trigger — regardless of whether the paired removal of
	// stage:<Stage>:complete ever actually landed before the crash.
	//
	// The reworked stage name is read directly from the marker label
	// (fabrik:reworking:<Stage>), NOT from the item's current board Status —
	// a Pruefer review finding (#1802) caught that Status is not a reliable
	// proxy for "which stage was being reworked": a completing rework that
	// also auto-advances the board (yolo/cruise/auto_advance) moves Status to
	// the *next* stage synchronously inside handleStageComplete, before
	// finalizeComments' deferred call to endStageRework ever removes the
	// marker. A crash in that window used to make this pass read the *next*
	// stage's name from Status, find its :complete absent, and wrongly stamp
	// stage:<NextStage>:complete onto an item that never actually ran that
	// stage — which itemNeedsWork then reads as "already done," silently and
	// permanently skipping real dispatch. Encoding the stage name in the
	// label itself removes the ambiguity: the label always names the stage
	// that was actually reworked, regardless of how far Status has since
	// moved.
	//
	// fabrik:reworking:<Stage>'s removal is deferred (finalizeComments,
	// engine/comments.go) until after handleStageComplete has made its
	// durable completion decision on a completing exit, so a crash can also
	// land AFTER that decision was written but BEFORE the marker was cleared.
	// In that case stage:<Stage>:complete (or, for a wait_for_ci stage,
	// fabrik:awaiting-ci) is already correctly present — blindly re-adding
	// stage:<Stage>:complete here would either be harmless (already-present
	// case) or, for the wait_for_ci case, actively wrong: it would bypass the
	// CI gate that handleStageComplete deliberately deferred. Checking for
	// either settled signal first and skipping the restore when one is found
	// makes this pass correct for both crash points, not just the earlier
	// (never-settled) one.
	var cleanedReworking int
	for _, snap := range e.store.All() {
		if snap.Worker() != nil {
			continue
		}
		labels := snap.Labels()
		var reworkingLabel, reworkedStage string
		for _, label := range labels {
			if strings.HasPrefix(label, reworkingLabelPrefix) {
				reworkingLabel = label
				reworkedStage = strings.TrimPrefix(label, reworkingLabelPrefix)
				break
			}
		}
		if reworkingLabel == "" {
			continue
		}
		owner, repoName := parseOwnerRepo(snap.Repo())
		number := snap.Number()
		if reworkedStage == "" {
			// Malformed marker with no stage name encoded — leave it in place
			// rather than silently dropping the only remaining signal that a
			// restore is owed (mirrors ADR-1533's precedent for an
			// unresolvable alert marker).
			e.logf(number, "warn", "found stale reworking label %q from prior crash with no resolvable stage name — leaving it in place\n", reworkingLabel)
			continue
		}
		completeLabel := "stage:" + reworkedStage + ":complete"
		alreadySettled := hasLabel(labels, completeLabel) || hasLabel(labels, "fabrik:awaiting-ci")
		if alreadySettled {
			e.logf(number, "startup", "found stale reworking label from prior crash, but %q is already settled — removing marker only\n", reworkedStage)
		} else {
			e.logf(number, "startup", "found stale reworking label from prior crash — restoring %q\n", completeLabel)
			if err := e.client.AddLabelToIssue(owner, repoName, number, completeLabel); err != nil {
				e.logf(number, "warn", "could not restore label %q: %v\n", completeLabel, err)
				continue
			}
			if c := e.localWriter(); c != nil {
				c.ApplyLabelAdded(boardcache.ItemKey(owner+"/"+repoName, number), completeLabel)
			}
		}
		if err := e.client.RemoveLabelFromIssue(owner, repoName, number, reworkingLabel); err != nil && !errors.Is(err, gh.ErrNotFound) {
			e.logf(number, "warn", "could not remove stale reworking label: %v\n", err)
			continue
		}
		if c := e.localWriter(); c != nil {
			c.ApplyLabelRemoved(boardcache.ItemKey(owner+"/"+repoName, number), reworkingLabel)
		}
		cleanedReworking++
	}
	if cleanedReworking > 0 {
		e.logf(0, "startup", "startup cleanup: restored stage completion labels on %d issue(s)\n", cleanedReworking)
	}
}

// runStartupOrphanedInProgressScan scans every item in the store (not just
// items with a stale lock label) for stage:<Name>:in_progress labels whose
// stage <Name> also carries stage:<Name>:complete or stage:<Name>:failed on
// the same item. That co-occurrence is stale by definition — a stage cannot
// be both finished and in progress — so the in_progress label is removed.
//
// Unlike runStartupCleanup's lock-gated sweep, this pass does NOT check
// Worker() or any lock label. This is deliberate, not an oversight: dispatch
// ordering guarantees complete/failed and in_progress never legitimately
// co-occur for the same stage during normal operation (removeFailedLabel
// runs before in_progress is re-added on retry, and complete blocks further
// dispatch entirely), so any occurrence found here is stale regardless of
// whether a worker or lock is present. This makes the predicate self-
// justifying and safe to run unconditionally at startup — see issue #1135.
//
// This sweep is startup-only. Running it mid-poll would additionally need to
// exclude items with a live in-process worker for that stage, which this
// issue's scope does not require (see docs/state-machine.md).
//
// Must be called after the store is populated by the first poll cycle.
func (e *Engine) runStartupOrphanedInProgressScan() {
	var cleaned int
	for _, snap := range e.store.All() {
		labels := snap.Labels()

		terminalStages := make(map[string]bool)
		for _, label := range labels {
			if !strings.HasPrefix(label, "stage:") {
				continue
			}
			if strings.HasSuffix(label, ":complete") {
				terminalStages[strings.TrimSuffix(strings.TrimPrefix(label, "stage:"), ":complete")] = true
			} else if strings.HasSuffix(label, ":failed") {
				terminalStages[strings.TrimSuffix(strings.TrimPrefix(label, "stage:"), ":failed")] = true
			}
		}
		if len(terminalStages) == 0 {
			continue
		}

		owner, repoName := parseOwnerRepo(snap.Repo())
		number := snap.Number()
		for _, label := range labels {
			if !strings.HasPrefix(label, "stage:") || !strings.HasSuffix(label, ":in_progress") {
				continue
			}
			stageName := strings.TrimSuffix(strings.TrimPrefix(label, "stage:"), ":in_progress")
			if !terminalStages[stageName] {
				continue
			}
			if err := e.client.RemoveLabelFromIssue(owner, repoName, number, label); err != nil {
				e.logf(number, "warn", "could not remove orphaned in_progress label %q: %v\n", label, err)
				continue
			}
			e.logf(number, "startup", "removed stale label %q\n", label)
			if c := e.localWriter(); c != nil {
				c.ApplyLabelRemoved(boardcache.ItemKey(owner+"/"+repoName, number), label)
			}
			cleaned++
		}
	}
	if cleaned > 0 {
		e.logf(0, "startup", "orphaned in_progress scan: removed %d stale label(s)\n", cleaned)
	}
}

// runStartupBareInProgressScan (R7/#1393, ADR-1393) scans every item in the
// store for a stage:<Name>:in_progress label that carries neither a
// fabrik:locked:<any-user> label nor a stage:<Name>:complete/failed sibling —
// the "bare in_progress" shape produced when a shutdown-pause's own
// in_progress clear (R2) never landed (write failure, crash before the
// pause-write phase ran, force-quit) while the lock label was already
// removed by cleanupLockedIssues (or never applied at all, e.g. a worker
// killed between the lock-add and the in_progress-add). Neither
// runStartupCleanup (lock-gated) nor runStartupOrphanedInProgressScan
// (terminal-sibling-gated) matches this shape — see Problem gap 2 in #1393.
//
// Deliberately a third, narrow pass rather than a broadened existing one:
// the three passes' predicates are disjoint by construction (lock-gated;
// terminal-sibling-gated; neither), so each stays self-justifying and none
// silently absorbs another's responsibility.
//
// hasLock checks any fabrik:locked:<user> label, not just the current
// process's own (e.lockLabel()) — a bare in_progress with someone else's lock
// label present is a different, already-handled shape (that lock label
// itself is what runStartupCleanup's scan is keyed on, for whichever user it
// names); this pass only owns the case where no lock label survives at all.
//
// Skips items with an active Worker() defensively, mirroring
// forEachStaleUnworkedItem's guard, even though in practice Worker() is
// always nil this early in startup — this scan runs immediately after the
// first poll cycle populates the store, before startWorkerDetector or any
// dispatch goroutine can populate Worker().
//
// Must be called after the store is populated by the first poll cycle.
func (e *Engine) runStartupBareInProgressScan() {
	var cleaned int
	for _, snap := range e.store.All() {
		if snap.Worker() != nil {
			continue
		}
		labels := snap.Labels()

		hasLock := false
		terminalStages := make(map[string]bool)
		for _, label := range labels {
			if strings.HasPrefix(label, "fabrik:locked:") {
				hasLock = true
			}
			if !strings.HasPrefix(label, "stage:") {
				continue
			}
			if strings.HasSuffix(label, ":complete") {
				terminalStages[strings.TrimSuffix(strings.TrimPrefix(label, "stage:"), ":complete")] = true
			} else if strings.HasSuffix(label, ":failed") {
				terminalStages[strings.TrimSuffix(strings.TrimPrefix(label, "stage:"), ":failed")] = true
			}
		}
		if hasLock {
			continue
		}

		owner, repoName := parseOwnerRepo(snap.Repo())
		number := snap.Number()
		for _, label := range labels {
			if !strings.HasPrefix(label, "stage:") || !strings.HasSuffix(label, ":in_progress") {
				continue
			}
			stageName := strings.TrimSuffix(strings.TrimPrefix(label, "stage:"), ":in_progress")
			if terminalStages[stageName] {
				// Already handled by runStartupOrphanedInProgressScan.
				continue
			}
			if err := e.client.RemoveLabelFromIssue(owner, repoName, number, label); err != nil {
				e.logf(number, "warn", "could not remove bare in_progress label %q: %v\n", label, err)
				continue
			}
			e.logf(number, "startup", "removed bare in_progress label %q (no lock, no terminal sibling)\n", label)
			if c := e.localWriter(); c != nil {
				c.ApplyLabelRemoved(boardcache.ItemKey(owner+"/"+repoName, number), label)
			}
			cleaned++
		}
	}
	if cleaned > 0 {
		e.logf(0, "startup", "bare in_progress scan: removed %d stale label(s)\n", cleaned)
	}
}
