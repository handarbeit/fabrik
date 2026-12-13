package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/stages"
)

// checkCIGate interprets the pre-fetched settle result to determine whether the
// CI gate is blocking stage advancement or merge.
//
// The gate is only active when stage.WaitForCI is true. All PR state (mergeable
// fields, check runs) is consumed from the settle parameter — no additional
// GitHub API calls are made by this function (a store lookup for the liveness
// signal is not a GitHub call).
//
// Returns (blocked, ciFailure, timedOut, terminated):
//
//   - (false, false, false, false) — gate cleared; stage:X:complete added, fabrik:awaiting-ci removed.
//     This includes: no PR, PR merged, all checks green, ADR-033/ADR-1441 shortcut
//     (mergeable_state=="clean" only — "unstable" no longer short-circuits; see PRMergeReady below).
//
//   - (true, false, false, false)  — gate blocked but no confirmed failure; re-evaluate on next poll.
//     Covers: checks still pending and progressing, transient/unsettled state, R3/mergeable-state
//     dwell not elapsed. fabrik:awaiting-ci is NOT modified.
//
//   - (true, true, false, false)   — CI failed (check-run or required-context verdict); fabrik:awaiting-ci
//     applied; caller should dispatch CI-fix. Fires unconditionally regardless of elapsed time (R3) —
//     never conflated with timedOut.
//
//   - (false, false, true, false)  — a genuine liveness dwell elapsed: check runs are pending but have
//     shown no observable progress for ciWaitTimeout (classifyCIFromCheckRuns), or
//     R3/mergeable-state-blocks-with-no-checks (classifyCIFromMergeableState) — never for a confirmed
//     failure or for merely-elapsed time on healthy, progressing CI (R1). Caller should pause the issue.
//     fabrik:awaiting-ci is removed before returning.
//
//   - (false, false, false, true)  — processing already terminated via a direct pauseIssue call
//     (e.g. PR closed without merging, or R3's required-check-never-runs case). The caller MUST
//     claim the item (do not treat this as "gate cleared") so Phase 2 does not advance an item
//     that was just paused in this same pass. See ADR-1223.
//
// IMPORTANT — production reachability: this function is never reached at all for a
// merely-pending CI state via the async settle pipeline. checkMergeabilityGate
// (merge_gate.go) unconditionally claims settlePRMergeState's PRMergeUnsettled
// classification — which is the *only* classification "CI checks pending" ever
// produces (pr_settle.go) — and handleMergeAndCIGates returns before ever calling
// checkCIGate. classifyCIFromCheckRuns's pending-liveness-dwell branch is therefore
// exercised only by a direct unit-level call to checkCIGate (as engine/ci_test.go
// does), never by real poll traffic. What actually bounds a stalled-but-pending CI
// state in production is settleAwaitingCIScan's own unconditional CIBackstopTimeout
// backstop (ci_settle.go) — an elapsed-time cap, not the liveness dwell described
// above. See ADR-1410's "Architectural discovery during implementation" section for
// the full analysis and why this was accepted rather than restructured.
//
// See ADR-1410 for the liveness-vs-elapsed-time redesign this outcome table reflects.
func (e *Engine) checkCIGate(board *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, settle PRSettleResult) (blocked, ciFailure, timedOut, terminated bool) {
	if stage.WaitForCI == nil || !*stage.WaitForCI {
		return false, false, false, false
	}

	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	pr := settle.PR

	prNum := 0
	if pr != nil {
		prNum = pr.Number
	}

	switch settle.Status {
	case PRMergeNoPR:
		e.logf(item.Number, "ci-gate", "no linked PR found; CI gate clears (no PR to check)\n")
		e.addCompleteLabelAndRemoveCI(owner, repo, item, stage)
		return false, false, false, false

	case PRMergeTerminal:
		// R1: merged; R2: closed without merging.
		if pr != nil && pr.Merged {
			e.logf(item.Number, "ci-gate", "linked PR #%d is merged — CI gate clears; advancing to Done\n", prNum)
			e.addCompleteLabelAndRemoveCI(owner, repo, item, stage)
			return false, false, false, false
		}
		e.logf(item.Number, "ci-gate", "linked PR #%d closed without merging — pausing\n", prNum)
		e.pauseForPRClosedNotMerged(board, item, stage, prNum)
		return false, false, false, true

	case PRMergeReady:
		// ADR-033/ADR-1441 shortcut (mergeable_state=="clean") or all CI checks
		// (and required contexts) passed — gate clears. "unstable" is no
		// longer a shortcut into this case; settlePRMergeState only reaches
		// PRMergeReady for "unstable" via the full per-check classification
		// chain below finding nothing blocking.
		e.logf(item.Number, "ci-gate", "CI gate clears (%s)\n", settle.Reason)
		e.addCompleteLabelAndRemoveCI(owner, repo, item, stage)
		return false, false, false, false

	case PRMergeConflicting:
		// Merge gate already applied fabrik:rebase-needed; CI gate just blocks.
		return true, false, false, false

	case PRMergeQueued:
		// ADR-058 D4 FR-1: the PR is in GitHub's merge queue — a transient hand-off.
		// Block with no fabrik:awaiting-ci churn (mirrors the PRMergeUnsettled
		// fall-through) so the queue owns the merge decision while it waits.
		return true, false, false, false
	}

	// R4 (ADR-1441): log once per repo/stage when this gate's coverage looks
	// degenerate — informational only, never affects the classification below.
	e.warnIfCIGateCoverageDegenerate(owner, repo, item, stage, settle)

	// ADR-933: a confirmed required-context failure takes precedence over
	// check-run/mergeable_state classification below — it can be driven
	// solely by a classic commit status with no corresponding check run,
	// which classifyCIFromCheckRuns' checkRuns-only view can never see.
	if blocked, ciFailure, timedOut := e.classifyCIFromRequiredContexts(owner, repo, item, settle); ciFailure || timedOut {
		return blocked, ciFailure, timedOut, false
	}

	// PRMergeUnsettled or PRMergeBlocked: detailed classification using settle.CheckRuns
	// and settle.MergeableState.
	if len(settle.CheckRuns) > 0 {
		blocked, ciFailure, timedOut := e.classifyCIFromCheckRuns(owner, repo, item, settle.CheckRuns)
		return blocked, ciFailure, timedOut, false
	}

	// No check runs. Use settle.MergeableState to discriminate R3 and
	// branch-protection signals. settle.MergeableState is intentionally empty
	// for hadChecks/dwell/HeadSHA-empty cases so those always reach the generic
	// Unsettled fallback without triggering R3 or timeout paths.
	return e.classifyCIFromMergeableState(board, item, stage, owner, repo, prNum, settle.MergeableState)
}

// warnIfCIGateCoverageDegenerate logs a one-time-per-repo/stage warning (R4,
// ADR-1441) when a stage configured with wait_for_ci: true is gating a PR
// whose observed check runs the operator's opt-in RequiredStatusContexts
// config (ADR-933) does not cover — either nothing is configured for the repo
// at all, or none of the configured names match a check name actually
// observed on this settle pass. This is Fabrik's only notion of "required
// check": a live read of GitHub's own branch-protection required-checks list
// is not viable (ADR-933 found it 403s for non-admin classic PATs), so this
// is a config-vs-observed-checks comparison, not a live branch-protection
// audit. A gate with no coverage still gates correctly post-ADR-1441 (any
// confirmed check-run failure blocks, required or not — R5's strict policy),
// but the operator loses the ability to tell "this failure is on a check I
// consider load-bearing" from "this failure is on a check I don't" — worth
// surfacing rather than passing silently.
//
// Gated on len(settle.CheckRuns) > 0 so it costs nothing beyond data already
// fetched by settlePRMergeState for this poll — it never fires for a repo
// whose CI is entirely classic-commit-status-based with zero check runs (a
// known, accepted limitation rather than a false negative worth an
// unconditional extra FetchCombinedStatus call to close — see ADR-1441).
// Log-only, deduplicated per "owner/repo|stage" for the lifetime of the
// process (mirrors baseBranchWarnedSet) — re-warns after a restart, which is
// acceptable (arguably desirable: an operator who just restarted wants
// visibility, not silence).
func (e *Engine) warnIfCIGateCoverageDegenerate(owner, repo string, item gh.ProjectItem, stage *stages.Stage, settle PRSettleResult) {
	if len(settle.CheckRuns) == 0 {
		return
	}

	required := e.requiredContextsForRepo(owner, repo)
	covered := false
	if len(required) > 0 {
		observed := make(map[string]bool, len(settle.CheckRuns))
		for _, cr := range settle.CheckRuns {
			observed[cr.Name] = true
		}
		for _, name := range required {
			if observed[name] {
				covered = true
				break
			}
		}
	}
	if covered {
		return
	}

	warnKey := owner + "/" + repo + "|" + stage.Name
	if _, already := e.ciGateCoverageWarnedSet.LoadOrStore(warnKey, true); already {
		return
	}

	names := make([]string, 0, len(settle.CheckRuns))
	for _, cr := range settle.CheckRuns {
		names = append(names, cr.Name)
	}
	if len(required) == 0 {
		e.logf(item.Number, "warn", "stage %q has wait_for_ci: true but no required_status_contexts are configured for %s/%s (ADR-933) — the CI gate cannot distinguish a required check from an optional one; observed checks: %s\n",
			stage.Name, owner, repo, strings.Join(names, ", "))
	} else {
		e.logf(item.Number, "warn", "stage %q has wait_for_ci: true but none of the configured required_status_contexts %v for %s/%s match any check observed on this PR (%s) — the CI gate cannot confirm required-check coverage\n",
			stage.Name, required, owner, repo, strings.Join(names, ", "))
	}
}

// ciWaitTimeout returns the configured CI liveness-stall dwell, defaulting to
// 30 minutes when unconfigured. Despite the name (kept for R8 config
// compatibility — see ADR-1410), this no longer bounds total CI wait time: it
// governs only the two genuine liveness dwells left after the redesign —
// "check runs present but showing no observable progress"
// (ciProgressStalledSince, classifyCIFromCheckRuns/classifyCIFromRequiredContexts)
// and "no check runs ever, or a blocking mergeable_state with none visible"
// (classifyCIFromMergeableState, unchanged). See ciBackstopTimeout for the
// separate, much larger absolute cap on how long an item may sit in
// fabrik:awaiting-ci regardless of classification (R5).
func (e *Engine) ciWaitTimeout() time.Duration {
	if e.cfg.CIWaitTimeout > 0 {
		return e.cfg.CIWaitTimeout
	}
	return 30 * time.Minute
}

// ciBackstopTimeout returns the configured absolute backstop (R5), defaulting
// to 4 hours when unconfigured. Used only by settleAwaitingCIScan's
// unconditional guard and merge-train's blocking polls (R6) — it exists
// purely to bound per-poll cost (or, for merge-train, worker-goroutine
// lifetime) for an item that never resolves under any classification, not to
// bound how long a healthy CI suite may legitimately run. Sized independently
// of, and much larger than, ciWaitTimeout's liveness-stall dwell — see
// ADR-1410.
func (e *Engine) ciBackstopTimeout() time.Duration {
	if e.cfg.CIBackstopTimeout > 0 {
		return e.cfg.CIBackstopTimeout
	}
	return 4 * time.Hour
}

// mergeStateUnknownTimeout returns the configured bound on a continuously
// unknown PR merge state at the merge gate (#2302), defaulting to 30 minutes
// when unconfigured. Deliberately much shorter than ciBackstopTimeout: GitHub
// resolves a null mergeability on request within seconds to minutes.
func (e *Engine) mergeStateUnknownTimeout() time.Duration {
	if e.cfg.MergeStateUnknownTimeout > 0 {
		return e.cfg.MergeStateUnknownTimeout
	}
	return 30 * time.Minute
}

// ciProgressStalledSince returns the time CI was last observed to make
// progress for item's linked PR (LinkedPRState.LastCIProgressAt), and whether
// that value is meaningful. "Progress" is set by applyCheckRunCompleted
// (internal/itemstate/store.go) whenever upsertCheckRunByID's
// reflect.DeepEqual reports the upserted gh.CheckRun differs at all from the
// prior entry for that ID — not just a Status/Conclusion transition, but also
// OutputSummary/OutputText/DetailsURL/HTMLURL changing on an otherwise-unchanged
// run (weaker evidence of liveness, but still a GitHub-reported change) — plus
// a new check-run ID appearing, or the head SHA advancing. ok is false when no
// progress has ever been recorded for this item in the current process's
// lifetime — a cold start after restart, or a store lookup miss — which is
// the safe default (ADR-1410): never escalate on an absent signal, only keep
// re-observing. The itemstate store is entirely in-memory and has no
// persistence across a restart, and GitHub exposes no change-history
// equivalent to backfill it from (unlike labelAppliedAt's REST fallback).
func (e *Engine) ciProgressStalledSince(owner, repo string, item gh.ProjectItem) (time.Time, bool) {
	snap, err := e.store.Get(owner+"/"+repo, item.Number)
	if err != nil {
		return time.Time{}, false
	}
	lpr := snap.LinkedPR()
	if lpr == nil || lpr.LastCIProgressAt.IsZero() {
		return time.Time{}, false
	}
	return lpr.LastCIProgressAt, true
}

// classifyCIFromCheckRuns classifies the CI gate when check runs are
// available. A confirmed failure (status == CheckRunsFailed) is a verdict,
// not a wait: it always returns ciFailure=true immediately, regardless of how
// long the gate has been open, routing to the existing CI-fix reinvocation
// path (R3) rather than ever being reported as a timeout. Otherwise checks
// are still pending, and the only clock that can fire is the liveness-stall
// dwell: escalate only once CI has shown no observable progress
// (ciProgressStalledSince) for ciWaitTimeout, never merely because elapsed
// time has passed while CI is alive and reporting (R1).
//
// NOT REACHED VIA REAL POLL TRAFFIC for the pending branch specifically: see
// checkCIGate's doc comment above ("production reachability") and ADR-1410's
// "Architectural discovery during implementation" — checkMergeabilityGate
// claims settlePRMergeState's PRMergeUnsettled classification (which is what
// "CI checks pending" always produces) before this function is ever called
// from the async settle pipeline. This pending-liveness-dwell code remains
// correct and tested at the unit level, and is defensive against a future
// change to the merge-gate claim priority, but settleAwaitingCIScan's
// unconditional CIBackstopTimeout backstop — not this dwell — is what
// actually bounds a stalled pending-CI item in production today.
func (e *Engine) classifyCIFromCheckRuns(owner, repo string, item gh.ProjectItem, checkRuns []gh.CheckRun) (blocked, ciFailure, timedOut bool) {
	status, pending, failed := gh.ClassifyCheckRuns(checkRuns)

	if status == gh.CheckRunsNonPassing {
		// #2296: a cancelled/stale/unrecognised latest run is a verdict, never a
		// wait (FR-006, ADR-1410): it has no result and none is coming. Same
		// routing as a failure — flake re-run, then the CI-fix path — with the
		// real conclusion in the log.
		e.logf(item.Number, "ci-gate", "CI check(s) did not pass: %s\n", describeNonPassing(gh.NonPassingCheckRuns(checkRuns)))
		if !hasLabel(item.Labels, "fabrik:awaiting-ci") {
			e.applyLabelAdd(item, "fabrik:awaiting-ci", false)
		}
		return true, true, false
	}

	if status == gh.CheckRunsFailed {
		// CI failed — apply fabrik:awaiting-ci idempotently. A verdict, never
		// a timeout (R3): fires unconditionally regardless of elapsed time.
		failedNames := make([]string, 0, len(failed))
		for _, cr := range failed {
			failedNames = append(failedNames, fmt.Sprintf("%s (%s)", cr.Name, cr.Conclusion))
		}
		e.logf(item.Number, "ci-gate", "CI check(s) failed: %s\n", strings.Join(failedNames, ", "))

		if !hasLabel(item.Labels, "fabrik:awaiting-ci") {
			e.applyLabelAdd(item, "fabrik:awaiting-ci", false)
		}

		return true, true, false
	}

	// Checks still running (pending takes precedence over any failed
	// run, whether a sibling check or a stale entry for the same
	// name superseded by a fresh rerun).
	names := make([]string, 0, len(pending))
	for _, cr := range pending {
		names = append(names, cr.Name)
	}
	e.logf(item.Number, "ci-gate", "CI still running — pending: %s\n", strings.Join(names, ", "))

	if stalledSince, ok := e.ciProgressStalledSince(owner, repo, item); ok {
		// #2471: time spent waiting for the fabrik/review status is a review wait,
		// not a CI stall — the stall is measured from its end.
		stalledSince = e.anchorAfterReviewWait(item, stalledSince)
		if time.Since(stalledSince) >= e.ciWaitTimeout() {
			e.logf(item.Number, "warn", "CI progress stalled for %s (no check-run change since); pausing issue — checks: %s\n", e.ciWaitTimeout(), strings.Join(names, ", "))
			e.removeAwaitingCILabel(owner, repo, item)
			return false, false, true
		}
		// #2532: wake a poll at the liveness-stall deadline.
		e.noteTimerDeadline(owner+"/"+repo, item.Number, timerCIWait, e.ciWaitTimeout()-time.Since(stalledSince))
	}

	return true, false, false
}

// classifyCIFromRequiredContexts classifies the CI gate when a configured
// required status context (ADR-933) has a confirmed failure on settle's head
// SHA. This can be driven solely by a classic commit status with no
// corresponding check run — a signal classifyCIFromCheckRuns' checkRuns-only
// view never sees — so it must be checked ahead of (not folded into) that
// classification. This is a verdict, not a wait (R3): applies
// fabrik:awaiting-ci idempotently and always returns ciFailure=true
// unconditionally, regardless of elapsed time — never reported as a timeout.
// A required context that is merely missing/pending (not failed) is left to
// the normal check-run/mergeable_state fallback below, since nothing has
// regressed.
func (e *Engine) classifyCIFromRequiredContexts(owner, repo string, item gh.ProjectItem, settle PRSettleResult) (blocked, ciFailure, timedOut bool) {
	if settle.RequiredContextsStatus != gh.RequiredContextsFailed {
		return false, false, false
	}

	e.logf(item.Number, "ci-gate", "required status context(s) failed: %s\n", strings.Join(settle.RequiredFailed, ", "))
	if !hasLabel(item.Labels, "fabrik:awaiting-ci") {
		e.applyLabelAdd(item, "fabrik:awaiting-ci", false)
	}
	return true, true, false
}

// classifyCIFromMergeableState classifies the CI gate when no check runs are
// visible, using settle.MergeableState to discriminate R3 (a required check
// configured in branch protection but never triggered by PR events) from
// other branch-protection blocking signals Fabrik cannot see via check_runs
// (e.g. Commit Status / legacy Statuses API), applying CIWaitTimeout as a
// false-positive guard in both cases before falling through to the generic
// Unsettled case. Unlike classifyCIFromCheckRuns/classifyCIFromRequiredContexts
// (whose dwell now anchors on observed CI progress), both cases here have no
// check-run signal to observe progress on at all — there is nothing coming
// without human intervention — so they keep the original labelAppliedAt-anchored
// elapsed-time dwell (ADR-1410): the only classifier for which a plain elapsed
// clock remains the right instrument. The dwell is measured from the later of
// that label anchor and the item's latest fabrik:paused removal
// (effectiveAnchor, #2064), so paused time never counts; the event-log read is
// paid only once the label anchor is already past the timeout.
//
// The R3 pause branch reports terminated=true (rather than reusing the
// all-false "gate cleared" tuple) since it calls pauseForRequiredNeverRunningCheck
// directly — see checkCIGate's doc comment for the full outcome table.
func (e *Engine) classifyCIFromMergeableState(board *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, owner, repo string, prNum int, mergeableState string) (blocked, ciFailure, timedOut, terminated bool) {
	if mergeableState == "blocked" {
		// R3: OPEN+BLOCKED+no check runs ever observed — a required check is
		// configured but never triggered by PR events.
		if hasLabel(item.Labels, "fabrik:awaiting-ci") {
			appliedAt, err := e.labelAppliedAt(item, owner, repo, "fabrik:awaiting-ci", readerCIWait)
			if err != nil {
				e.logf(item.Number, "warn", "R3: could not fetch awaiting-ci label timestamp: %v\n", err)
			} else if !appliedAt.IsZero() {
				anchor := appliedAt
				if time.Since(appliedAt) >= e.ciWaitTimeout() {
					anchor = e.effectiveAnchor(item, owner, repo, "ci-gate", "the CIWaitTimeout never-checked dwell", appliedAt, e.ciWaitTimeout())
				}
				// #2471: a review wait (the fabrik/review status pending) is not CI time.
				anchor = e.anchorAfterReviewWait(item, anchor)
				if time.Since(anchor) >= e.ciWaitTimeout() {
					e.logf(item.Number, "ci-gate", "R3: PR #%d OPEN+BLOCKED with no check runs ever — required check likely never triggers on PRs; pausing\n", prNum)
					e.pauseForRequiredNeverRunningCheck(board, item, stage, prNum)
					return false, false, false, true
				}
				// #2532: wake a poll at the dwell's deadline.
				e.noteTimerDeadline(itemOwnerRepoString(item, e.defaultRepo()), item.Number, timerCIWait, e.ciWaitTimeout()-time.Since(anchor))
			}
		}
		e.logf(item.Number, "ci-gate", "R3: PR #%d OPEN+BLOCKED with no check runs — dwell not yet elapsed; waiting\n", prNum)
		return true, false, false, false
	}

	if mergeableState != "" && mergeableState != "unknown" {
		if hasLabel(item.Labels, "fabrik:awaiting-ci") {
			appliedAt, err := e.labelAppliedAt(item, owner, repo, "fabrik:awaiting-ci", readerCIWait)
			if err != nil {
				e.logf(item.Number, "warn", "could not fetch awaiting-ci label timestamp: %v\n", err)
			} else if !appliedAt.IsZero() {
				anchor := appliedAt
				if time.Since(appliedAt) >= e.ciWaitTimeout() {
					anchor = e.effectiveAnchor(item, owner, repo, "ci-gate", "the CIWaitTimeout mergeable-state dwell", appliedAt, e.ciWaitTimeout())
				}
				// #2471: a review wait (the fabrik/review status pending) is not CI time.
				anchor = e.anchorAfterReviewWait(item, anchor)
				if time.Since(anchor) >= e.ciWaitTimeout() {
					e.logf(item.Number, "warn", "CI wait timeout elapsed for mergeable_state=%q with no check_runs — pausing issue\n", mergeableState)
					e.removeAwaitingCILabel(owner, repo, item)
					return false, false, true, false
				}
				// #2532: wake a poll at the dwell's deadline.
				e.noteTimerDeadline(itemOwnerRepoString(item, e.defaultRepo()), item.Number, timerCIWait, e.ciWaitTimeout()-time.Since(anchor))
			}
		}
		e.logf(item.Number, "ci-gate", "mergeable_state=%q blocks merge but no check_runs visible — branch protection likely requires a Commit Status or external signal; blocking\n", mergeableState)
		return true, false, false, false
	}

	// Generic Unsettled: hadChecks/dwell/HeadSHA-empty/mergeable=nil/unknown.
	// Block and re-evaluate on next poll. #1303: every other branch in this
	// function already logs its claim; this fallback previously did not.
	e.logf(item.Number, "ci-gate", "PR #%d mergeable_state=%q, no check_runs — CI state unsettled; blocking\n", prNum, mergeableState)
	return true, false, false, false
}

// removeAwaitingCILabel removes fabrik:awaiting-ci if present on the item.
func (e *Engine) removeAwaitingCILabel(owner, repo string, item gh.ProjectItem) {
	for _, l := range item.Labels {
		if l == "fabrik:awaiting-ci" {
			e.applyLabelRemove(item, "fabrik:awaiting-ci", false)
			return
		}
	}
}

// addCompleteLabelAndRemoveCI adds stage:X:complete and, only after that succeeds,
// removes fabrik:awaiting-ci when the CI gate clears. If adding the completion label
// fails, fabrik:awaiting-ci is preserved so the next poll cycle retries (R3 — the
// in-flight marker must not be dropped while CI is still being gated).
func (e *Engine) addCompleteLabelAndRemoveCI(owner, repo string, item gh.ProjectItem, stage *stages.Stage) {
	completeLabel := fmt.Sprintf("stage:%s:complete", stage.Name)
	// A waiting item that is already complete is re-evaluated by the periodic safety
	// net. Re-adding a present label records no event but bumps the issue's
	// updated_at, which showed up as light-reconcile drift (#2530, ADR 2530). Skip the
	// add and its write-through (no write happened, so no engine-write record should
	// shield a listing); the SHA record and the awaiting-ci removal below still run.
	alreadyComplete := hasLabel(item.Labels, completeLabel) && !e.completeLabelSkipOff.Load()
	if !alreadyComplete {
		if err := e.addLabelChecked(item, completeLabel); err != nil {
			e.logf(item.Number, "warn", "could not add completion label %s: %v\n", completeLabel, err)
			return // preserve fabrik:awaiting-ci so the next poll retries
		}
	}
	if stage.Name == "Validate" {
		repoStr := owner + "/" + repo
		if snap, snapErr := e.store.Get(repoStr, item.Number); snapErr == nil {
			if lpr := snap.LinkedPR(); lpr != nil && lpr.HeadSHA != "" {
				e.store.Apply(itemstate.ValidateCompletedAtSHA{Repo: repoStr, Number: item.Number, SHA: lpr.HeadSHA})
				e.logf(item.Number, "validate-sha", "recorded CI-completion SHA %s\n", lpr.HeadSHA)
			}
		}
	}
	e.removeAwaitingCILabel(owner, repo, item)
}

// CI-fix prompt failure-context bounds (#1991). The detail is advisory context
// for the reinvoked agent, not a log mirror, so it is capped hard per annotation,
// per check and in annotation count.
const (
	ciFixMaxAnnotations       = 5
	ciFixAnnotationMax        = 500
	ciFixPerCheckDetailMax    = 2000
	ciFixPromptLogMax         = 4096
	ciFixDetailIndent         = "  "
	ciFixGenericAnnotationMsg = "Process completed with exit code"
)

// checkRunAnnotationFetcher is the optional capability of a GitHubClient that can
// read a check run's annotations. It is asserted for rather than added to
// GitHubClient so the interface and every mock/sim implementer stay unchanged;
// a client without it simply yields no annotations.
type checkRunAnnotationFetcher interface {
	FetchCheckRunAnnotations(owner, repo string, checkRunID int64) ([]gh.CheckRunAnnotation, error)
}

// ciFailureDetail renders the failure context of one failing check run for the
// CI-fix prompt: its non-empty annotations (an Actions job's `::error::` text only
// reaches the API this way — $GITHUB_STEP_SUMMARY never populates output.summary,
// #916) plus any output.summary/output.text the check set. Annotations are read
// live through e.client, never the board cache. Every failure is soft: a fetch
// error is logged and the prompt degrades to the check name and conclusion.
// Returns "" or a string beginning with a newline.
func (e *Engine) ciFailureDetail(item gh.ProjectItem, owner, repo string, cr gh.CheckRun) string {
	return e.checkRunFailureDetail(item, "ci-fix-reinvoke", owner, repo, cr, true)
}

// checkRunFailureDetail is ciFailureDetail with the log tag supplied by the
// caller, so the ci-status.md writer (#2116) shares the CI-fix prompt's
// annotation rendering and bounds (ADR-1991) rather than keeping a second set.
//
// fetchAnnotations false skips the annotation read (one REST call) and renders
// only what the check run itself carries.
func (e *Engine) checkRunFailureDetail(item gh.ProjectItem, logTag, owner, repo string, cr gh.CheckRun, fetchAnnotations bool) string {
	var parts []string
	if t := strings.TrimSpace(cr.OutputTitle); t != "" {
		parts = append(parts, "title: "+truncateMiddle(t, ciFixAnnotationMax, ciFixAnnotationMax*3/4, ciFixAnnotationMax/4))
	}
	if f, ok := e.client.(checkRunAnnotationFetcher); ok && cr.ID != 0 && fetchAnnotations {
		anns, err := f.FetchCheckRunAnnotations(owner, repo, cr.ID)
		if err != nil {
			e.logf(item.Number, logTag, "warn: could not fetch annotations for check %q (run %d): %v\n", cr.Name, cr.ID, err)
		}
		generic := []string{}
		n := 0
		for _, a := range anns {
			msg := strings.TrimSpace(a.Message)
			if msg == "" {
				continue
			}
			if a.Title != "" {
				msg = a.Title + ": " + msg
			}
			if strings.HasPrefix(strings.TrimSpace(a.Message), ciFixGenericAnnotationMsg) {
				// Actions' own boilerplate: keep only if nothing better turns up.
				generic = append(generic, msg)
				continue
			}
			if n >= ciFixMaxAnnotations {
				break
			}
			parts = append(parts, "annotation: "+truncateMiddle(msg, ciFixAnnotationMax, ciFixAnnotationMax*3/4, ciFixAnnotationMax/4))
			n++
		}
		if n == 0 && len(generic) > 0 {
			parts = append(parts, "annotation: "+truncateMiddle(generic[0], ciFixAnnotationMax, ciFixAnnotationMax*3/4, ciFixAnnotationMax/4))
		}
	}
	if s := strings.TrimSpace(cr.OutputSummary); s != "" {
		parts = append(parts, "summary: "+truncateMiddle(s, ciFixAnnotationMax, ciFixAnnotationMax*3/4, ciFixAnnotationMax/4))
	}
	if t := strings.TrimSpace(cr.OutputText); t != "" {
		parts = append(parts, "output: "+truncateMiddle(t, ciFixAnnotationMax, ciFixAnnotationMax*3/4, ciFixAnnotationMax/4))
	}
	if len(parts) == 0 {
		return ""
	}
	detail := strings.Join(parts, "\n")
	detail = truncateMiddle(detail, ciFixPerCheckDetailMax, ciFixPerCheckDetailMax*3/4, ciFixPerCheckDetailMax/4)
	var b strings.Builder
	for _, l := range strings.Split(detail, "\n") {
		b.WriteString("\n" + ciFixDetailIndent + l)
	}
	return b.String()
}

// buildCIFixComment constructs the synthetic comment body for a CI-fix reinvocation.
// It uses PR check runs from the settle result and fetches base branch CI status for
// comparison. The base-branch fetch (different SHA) remains a direct API call.
func (e *Engine) buildCIFixComment(item gh.ProjectItem, stage *stages.Stage, workDir string, settle PRSettleResult) gh.Comment {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())

	// Use PR-head check runs already fetched by settlePRMergeState, reduced to
	// the latest run per check name: the raw list also holds superseded runs
	// (a cancelled run whose rerun succeeded must not be reported, #2296).
	prFailures := gh.LatestCheckRuns(settle.CheckRuns)
	var baseRuns []gh.CheckRun
	var baseBranch string

	// Fetch base branch check runs for comparison (different SHA — not covered by settle).
	wm := e.worktreesFor(item.Repo)
	bb, err := e.baseBranchForItem(item, wm)
	if err == nil {
		baseBranch = bb
		if baseSHA, err := gitRevParse(workDir, "origin/"+baseBranch); err == nil && baseSHA != "" {
			baseRuns, _ = e.readClient.FetchCheckRuns(owner, repo, baseSHA)
			// #2614: a fail-fast-cancelled base run with a failed step is a base failure.
			baseRuns = e.promoteFailFast(owner, repo, baseSHA, baseRuns)
		}
	}

	// Classify PR failures.
	var failedLines, nonPassingLines []string
	baseFailedNames := make(map[string]bool)
	for _, cr := range baseRuns {
		if cr.Status == "completed" && gh.IsFailureConclusion(cr.Conclusion) {
			baseFailedNames[cr.Name] = true
		}
	}
	for _, cr := range prFailures {
		if cr.Status != "completed" {
			continue
		}
		switch {
		case gh.IsFailureConclusion(cr.Conclusion):
			note := "NEW REGRESSION"
			if baseFailedNames[cr.Name] {
				note = "pre-existing (also fails on base branch)"
			}
			line := fmt.Sprintf("- **%s**: %s [%s]", cr.Name, cr.Conclusion, note)
			if t := failedStepText(cr); t != "" {
				// #2614: the check run read `cancelled`, the failure is in a step.
				line += " — " + t
			}
			if !baseFailedNames[cr.Name] {
				// Only NEW REGRESSION checks get failure detail: the
				// instructions tell the agent not to touch pre-existing ones.
				line += e.ciFailureDetail(item, owner, repo, cr)
			}
			failedLines = append(failedLines, line)
		case !gh.IsPassingConclusion(cr.Conclusion):
			// #2296: cancelled/stale/unrecognised — no result, not a failure.
			// Shown under its real conclusion with no regression framing.
			nonPassingLines = append(nonPassingLines, fmt.Sprintf("- **%s**: %s — %s", cr.Name, nonPassingConclusion(cr), nonPassingNote))
		}
	}

	// Format base branch status.
	var baseLines []string
	for _, cr := range baseRuns {
		if cr.Status == "completed" {
			baseLines = append(baseLines, fmt.Sprintf("- %s: %s", cr.Name, cr.Conclusion))
		}
	}

	requiredFailed := settle.RequiredContextsStatus == gh.RequiredContextsFailed && len(settle.RequiredFailed) > 0
	// A set with only cancelled/stale runs and no other failing signal.
	nonPassingOnly := len(failedLines) == 0 && len(nonPassingLines) > 0 && !requiredFailed

	branchName := fmt.Sprintf("fabrik/issue-%d", item.Number)
	var sb strings.Builder
	sb.WriteString("🏭 **Fabrik — CI Fix Required**\n\n")
	switch {
	case nonPassingOnly:
		sb.WriteString(fmt.Sprintf("The following CI check runs did not produce a passing result for this PR (branch: `%s`) — they were cancelled or otherwise did not complete, which is not a test failure:\n\n", branchName))
	default:
		sb.WriteString(fmt.Sprintf("The following CI check runs failed for this PR (branch: `%s`):\n\n", branchName))
	}

	if len(failedLines) > 0 || len(nonPassingLines) > 0 || requiredFailed {
		if len(failedLines) > 0 {
			sb.WriteString("**Failed checks on PR branch:**\n")
			for _, l := range failedLines {
				sb.WriteString(l + "\n")
			}
			sb.WriteString("\n")
		}
		if len(nonPassingLines) > 0 {
			sb.WriteString("**Checks with no result on PR branch (cancelled/stale — not failures):**\n")
			for _, l := range nonPassingLines {
				sb.WriteString(l + "\n")
			}
			sb.WriteString("\n")
		}
		if requiredFailed && len(failedLines) == 0 {
			// ADR-933: the failure may have no check-run footprint at all — its
			// only producer can be a classic commit status (the local-CI-takeover
			// case #933 was filed for). Naming it here, instead of the generic
			// "check GitHub Actions" fallback below, points the reinvoked stage
			// at the actual failing signal rather than a place it will never find it.
			// Shown even beside a cancelled run: that must not mask a real failure.
			sb.WriteString("**Required status context(s) failed (not a GitHub Actions check run):**\n")
			for _, name := range settle.RequiredFailed {
				sb.WriteString(fmt.Sprintf("- **%s**: failed [required, reported via commit status or check run]\n", name))
			}
			sb.WriteString("\n")
		}
	} else {
		sb.WriteString("*(Could not determine specific failed checks — check GitHub Actions for details)*\n\n")
	}

	if len(baseLines) > 0 && baseBranch != "" {
		sb.WriteString(fmt.Sprintf("**Base branch (`%s`) check run status:**\n", baseBranch))
		for _, l := range baseLines {
			sb.WriteString(l + "\n")
		}
		sb.WriteString("\n")
	}

	sb.WriteString("**Instructions:**\n")
	if nonPassingOnly {
		sb.WriteString("1. The check(s) above were cancelled or otherwise produced no result — there is no failure to fix. Do NOT invent a code change. Check whether the PR head already has a fresh run (`gh run list --branch " + branchName + " --limit 5`); if not, push a commit that is actually warranted or re-run the check (`gh run rerun <run-id>`).\n")
		sb.WriteString("2. After any push, the engine will re-evaluate CI on the next poll cycle.\n")
		sb.WriteString("3. Do not signal `FABRIK_STAGE_COMPLETE` — the engine will advance once CI passes.\n")
	} else {
		sb.WriteString("1. Checks marked **NEW REGRESSION** were introduced by this PR — fix these.\n")
		sb.WriteString("2. Checks marked **pre-existing** also fail on the base branch — note them but do NOT attempt to fix them.\n")
		if len(nonPassingLines) > 0 {
			sb.WriteString("   Checks listed as cancelled/stale produced no result: they are not failures to fix; a fresh run (push, or re-run the check) is what they need.\n")
		}
		sb.WriteString(fmt.Sprintf("3. To investigate failure logs: `gh run list --branch %s --limit 5` then `gh run view <run-id> --log-failed`\n", branchName))
		sb.WriteString("4. After fixing, commit and push. The engine will re-evaluate CI on the next poll cycle.\n")
		sb.WriteString("5. Do not signal `FABRIK_STAGE_COMPLETE` — the engine will advance once CI passes.\n")
	}

	return gh.Comment{
		ID:         "ci-fix-synthetic",
		DatabaseID: 0, // synthetic — no GitHub comment to react to
		Body:       sb.String(),
		Author:     "fabrik",
	}
}

// dispatchCIFixReinvoke re-invokes the stage agent via processComments with a
// synthetic CI-failure context comment. A thin wrapper over dispatchReinvoke,
// supplying only the CI-fix-specific comment builder (which also snapshots
// HEAD before the reinvoke), the CIFixSkill stage variant, and the post-run
// no-op-SHA recording — the shared goroutine scaffold lives in reinvoke.go.
func (e *Engine) dispatchCIFixReinvoke(ctx context.Context, board *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, settle PRSettleResult) {
	itemRepo := itemOwnerRepoString(item, e.defaultRepo())
	var headBefore string

	e.dispatchReinvoke(ctx, board, item, stage, reinvokeOpts{
		tag:  "ci-fix-reinvoke",
		kind: itemstate.WorkerKindCIFixReinvoke,
		// #1812: refunded by dispatchReinvoke when the invocation provably never
		// ran; the after hook (and its no-op-SHA debounce) is skipped then.
		cycle: cycleCharge{
			label: "ci-fix",
			refund: func(repo string, number int, stageName string) []itemstate.Mutation {
				return []itemstate.Mutation{itemstate.CIFixCycleDecremented{Repo: repo, Number: number, StageName: stageName}}
			},
		},
		build: func(workDir string) []gh.Comment {
			// Snapshot HEAD before reinvoking so a no-op reinvoke (nothing to
			// push because the fix is already in) can be recorded and debounced
			// on the next poll instead of burning further CI-fix cycle budget
			// while the current head's CI is still resolving (#958 leg 2).
			headBefore, _ = gitHeadSHA(workDir)
			comment := e.buildCIFixComment(item, stage, workDir, settle)
			// The synthetic comment is never posted to GitHub, so without this
			// the prompt's content — the CI failure the agent was handed — is
			// unobservable. Bounded and %q-rendered so it stays one log line;
			// the live e2e asserts on it (#1991).
			e.logf(item.Number, "ci-fix-reinvoke", "prompt (%d bytes): %q\n", len(comment.Body),
				truncateMiddle(comment.Body, ciFixPromptLogMax, ciFixPromptLogMax*3/4, ciFixPromptLogMax/4))
			return []gh.Comment{comment}
		},
		stageVariant: func(s *stages.Stage) *stages.Stage {
			// Use ci_fix_skill if configured; fall back to comment_skill.
			if s.CIFixSkill == "" {
				return s
			}
			variant := *s
			variant.CommentSkill = s.CIFixSkill
			variant.CommentPrompt = ""
			return &variant
		},
		after: func(workDir string, err error) {
			// Only record a no-op when the reinvoke actually completed: a failed
			// processComments (transient network issue, rate limit, workspace
			// lock) also leaves HEAD unchanged, but recording a no-op for that
			// case would wrongly debounce a retry that never got a chance to push
			// a real fix.
			if err != nil {
				return
			}
			if headAfter, hErr := gitHeadSHA(workDir); hErr == nil && headBefore != "" && headAfter == headBefore {
				e.logf(item.Number, "ci-fix-reinvoke", "no new commit pushed (HEAD still %s) — recording no-op for this head\n",
					headAfter[:min(8, len(headAfter))])
				e.store.Apply(itemstate.CIFixNoOpRecorded{Repo: itemRepo, Number: item.Number, SHA: headAfter})
			}
		},
	})
}

// hasCIGatePauseComment reports whether item already carries a Fabrik CI-gate
// pause comment (CI wait timeout or CI-fix cycle limit) for the given stage.
// The match is unscoped by time — it scans the issue's entire comment
// history, not just "this poll" — so it identifies a single timeout/cycle-
// limit *episode* rather than a single call. That's deliberate: it's what
// lets pauseForCITimeout/pauseForCIFixCycleLimit (below) tell a genuine
// same-poll duplicate call (e.g. the two-call label-swap race in
// addCompleteLabelAndRemoveCI — see settleAwaitingCIScan's doc comment) apart
// from a later re-escalation of the *same* unresolved episode after a human
// resumed the item by removing fabrik:paused (issue #1408) — both hit this
// same check, but only the fix's caller-side context decides which one it is.
// Mirrors hasSkippedComment's precedent (no_work_needed_settle.go): match on
// the stable prose fragment rather than the full message, since cycleCount can
// differ between the two posts.
func hasCIGatePauseComment(item gh.ProjectItem, stage *stages.Stage) bool {
	timeoutWant := fmt.Sprintf("The CI gate for stage **%s** timed out", stage.Name)
	cycleWant := fmt.Sprintf("The stage **%s** has been re-invoked to fix CI failures", stage.Name)
	// #2302: the CIBackstopTimeout comment for an item that never reached the CI
	// gate names the gate that held it instead (pauseForCIBackstop).
	backstopWant := fmt.Sprintf("The awaiting-CI wait for stage **%s** timed out", stage.Name)
	// #2471: the same backstop while the fabrik/review status was pending.
	reviewWaitWant := fmt.Sprintf("The review wait for stage **%s** timed out", stage.Name)
	return hasPauseComment(item, timeoutWant, cycleWant, backstopWant, reviewWaitWant)
}

// pauseForCITimeout pauses the issue when the CI wait timeout in the catch-up
// loop elapses. It posts an explanatory comment and applies fabrik:paused +
// fabrik:awaiting-input, unless hasCIGatePauseComment finds this episode
// already has a pause comment — in which case (issue #1408) it reapplies the
// pause labels only, reusing the existing comment rather than reposting.
// Every caller of this function has already done a live CI read this poll
// (either the settleAwaitingCIScan backstop's own fresh-episode branch, or
// checkCIGate/classifyCIFrom* via handleMergeAndCIGates) — reapplying labels
// unconditionally here would be wrong the moment CI actually went green,
// which is why the backstop itself never calls this in the suppressed case
// (see ci_settle.go).
//
// Returns escalated: true when a fresh pause comment was posted (a genuine
// new episode), false when an existing episode's pause was merely reapplied.
func (e *Engine) pauseForCITimeout(board *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage) (escalated bool) {
	return e.pauseForCITimeoutNoted(board, item, stage, "")
}

// pauseForCITimeoutNoted is pauseForCITimeout with an optional extra paragraph
// (ending in a blank line) inserted after the fixed text; the backstop uses it
// to name the recorded hold when a check genuinely failed (#2302 R5).
func (e *Engine) pauseForCITimeoutNoted(board *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, extra string) (escalated bool) {
	if hasCIGatePauseComment(item, stage) {
		e.logf(item.Number, "ci-timeout", "CI-gate pause comment already exists for this episode — reapplying pause without reposting\n")
		e.reapplyPauseLabels(item, pauseCauseCITimeout)
		return false
	}
	e.logf(item.Number, "ci-timeout", "CI wait timeout elapsed — pausing for human intervention\n")

	msg := fmt.Sprintf(
		"🏭 **Fabrik — CI wait timeout**\n\nThe CI gate for stage **%s** timed out waiting for checks to pass.\n\n"+
			"%s%s"+
			"Fabrik has paused this issue. Please check the PR's CI status, address any failures, and then remove the `fabrik:paused` label to resume.",
		stage.Name, e.suiteTimeoutNote(item), extra,
	)
	e.pauseIssue(item, msg, pauseOpts{
		awaitingInput: true,
		reactRocket:   true,
		cause:         pauseCauseCITimeout,
	})
	e.emitCITimeout(item, stage) // observation only (#1968)
	return true
}

// recordedGateHold returns the gate hold the engine recorded for item, or nil
// when there is none or it lapsed unconfirmed (the same rule the attention
// classifier applies), so a hold the gate stopped confirming never names a
// blocker that is no longer holding.
func (e *Engine) recordedGateHold(item gh.ProjectItem) *itemstate.GateHold {
	snap, ok := e.store.Peek(itemOwnerRepoString(item, e.defaultRepo()), item.Number)
	if !ok {
		return nil
	}
	h := snap.State().GateHold
	if h == nil || e.now().Sub(h.ConfirmedAt) > e.wedgeLapseFor(h.Gate) {
		return nil
	}
	cp := *h
	return &cp
}

// pauseForCIBackstop is the CIBackstopTimeout backstop's pause, for an item that
// never reached the CI gate (#2302 R5). pauseForCITimeout's text blames CI
// ("timed out waiting for checks to pass… address any failures"), which is wrong
// when the recorded hold was another gate: in the #1809 incident every check had
// been green for hours. So:
//
//   - the recorded hold is the CI gate → today's text (the gate was in fact waiting on CI);
//   - a check failed → today's text, plus one sentence naming the hold;
//   - otherwise → a body that names the gate that held the item, its reason and
//     how long it was observed holding, and the check-run state, and neither
//     claims the wait was for checks nor asks for failures to be addressed.
//
// The hold's Since is bounded by daemon uptime, so the wording says "at least",
// and the total awaiting-ci time comes from the label's own timestamp.
func (e *Engine) pauseForCIBackstop(board *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, appliedAt time.Time) (escalated bool) {
	if hasCIGatePauseComment(item, stage) {
		return e.pauseForCITimeout(board, item, stage) // reapply branch, unchanged (#1408)
	}
	// #2471, R3/FR-006: while the fabrik/review status is pending the item is held
	// on a reviewer, not on CI. The bound is the same CIBackstopTimeout (no new
	// timeout), but the comment names the review wait.
	if head, waiting := e.reviewWaitPending(item); waiting {
		return e.pauseForReviewWaitBackstop(item, stage, appliedAt, head)
	}
	hold := e.recordedGateHold(item)
	if hold != nil && hold.Gate == gateCI {
		return e.pauseForCITimeout(board, item, stage)
	}
	headSHA := item.LinkedPRHeadSHA
	counts, countsErr := e.checkRunCounts(item, headSHA)
	if countsErr == nil && counts.Failed > 0 {
		extra := ""
		if hold != nil {
			extra = fmt.Sprintf("The %s gate was holding the item (%s), and %d check(s) failed.\n\n", hold.Gate, hold.Reason, counts.Failed)
		}
		return e.pauseForCITimeoutNoted(board, item, stage, extra)
	}

	e.logf(item.Number, "ci-timeout", "CIBackstopTimeout elapsed while the item never reached the CI gate — pausing for human intervention\n")
	var what string
	if hold != nil {
		what = fmt.Sprintf(" while the PR was held by the %s gate: %s.\n\nThe %s gate was observed holding this item for at least %s (since %s UTC).",
			hold.Gate, hold.Reason, hold.Gate, e.now().Sub(hold.Since).Round(time.Second), hold.Since.UTC().Format("2006-01-02 15:04"))
	} else {
		what = "; Fabrik has no recorded gate holding the PR (the hold may have lapsed, or another handler claimed the item)."
	}
	total := ""
	if !appliedAt.IsZero() {
		total = fmt.Sprintf("\n\n`fabrik:awaiting-ci` has been set for %s.", time.Since(appliedAt).Round(time.Minute))
	}
	state := "check-run state could not be read"
	if countsErr == nil {
		state = formatCheckRunCounts(counts)
	}
	msg := fmt.Sprintf(
		"🏭 **Fabrik — awaiting-CI wait timeout**\n\nThe awaiting-CI wait for stage **%s** timed out%s%s\n\n"+
			"Check-run state at escalation: %s. The CI gate itself was never reached.\n\n"+
			"%s"+
			"Fabrik has paused this issue. Open the PR to see what is holding it (mergeability, required checks, check suites), then comment or remove the `fabrik:paused` label to resume.",
		stage.Name, what, total, state, e.suiteTimeoutNote(item),
	)
	e.pauseIssue(item, msg, pauseOpts{awaitingInput: true, reactRocket: true, cause: pauseCauseCITimeout})
	e.emitCITimeout(item, stage) // observation only (#1968)
	return true
}

// suiteTimeoutNote returns a paragraph naming any check suite still holding the
// gate at timeout (#1822), or "" when none is or the read fails. Without it a
// timeout caused by a suite stuck in_progress while every check run is green
// would read as "waiting for checks" with no indication of which workflow is
// stuck. Best-effort by design: it runs once, on escalation, and must never
// block or change the pause itself — so an error yields no note rather than a
// hold.
func (e *Engine) suiteTimeoutNote(item gh.ProjectItem) string {
	if item.LinkedPRHeadSHA == "" {
		return ""
	}
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	suites, err := e.readClient.FetchCheckSuites(owner, repo, item.LinkedPRHeadSHA)
	if err != nil {
		e.logf(item.Number, "ci-timeout", "could not read check suites for the timeout note: %v\n", err)
		return ""
	}
	out := gh.OutstandingCheckSuites(suites, e.now(), e.postPushDwell())
	if len(out) == 0 {
		return ""
	}
	return "The head commit's " + describeOutstandingSuites(out) + " — all check runs that exist may be green, " +
		"but a workflow that never finished (or a job that never got a runner) keeps the suite open.\n\n"
}

// pauseForCIFixCycleLimit pauses the issue when the maximum CI-fix
// re-invocation cycle count is reached. See pauseForCITimeout's doc comment
// for the reapply-without-repost behavior on an existing episode (issue
// #1408) — identical shape, applied here for R5.
//
// Applies itemstate.EnginePaused (#1460 R2) in both branches — the fresh
// pause AND the reapply-existing-comment branch. This is one of the four
// confirmed one-way-door sites: CIFixCycles has no reset path other than
// clearFailedStage's EngineCyclesCleared, and clearFailedStage only fires
// when PausedByEngine is true. It must be (re-)applied even on the reapply
// branch: a resume clears PausedByEngine via handleEngineUnpause, so if CI
// keeps failing and the counter climbs back to the limit a second time, this
// function is called again (reapply branch, since the old comment still
// matches) and must re-arm PausedByEngine or the next resume would be a
// no-op.
//
// Returns escalated: true when a fresh pause comment was posted, false when
// an existing episode's pause was merely reapplied.
func (e *Engine) pauseForCIFixCycleLimit(board *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, cycleCount, maxCycles int) (escalated bool) {
	repoStr := itemOwnerRepoString(item, e.defaultRepo())
	if hasCIGatePauseComment(item, stage) {
		e.logf(item.Number, "ci-cycles", "CI-gate pause comment already exists for this episode — reapplying pause without reposting\n")
		e.reapplyPauseLabels(item, pauseCauseCycleLimit)
		e.store.Apply(itemstate.EnginePaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
		return false
	}
	e.logf(item.Number, "ci-cycles", "CI-fix cycle limit %d reached — pausing for human intervention\n", maxCycles)

	diagnosis := "CI checks are still failing after repeated fix attempts. "
	if note, dominant := e.didNotRunPauseNote(repoStr, item.Number, stage.Name, cycleCount); dominant {
		diagnosis = note + " "
	} else if note != "" {
		diagnosis = note + "\n\n" + diagnosis
	}
	msg := fmt.Sprintf(
		"🏭 **Fabrik — CI fix cycle limit reached**\n\nThe stage **%s** has been re-invoked to fix CI failures %d time(s), "+
			"which has reached the maximum configured limit (`FABRIK_MAX_CI_FIX_CYCLES=%d`).\n\n"+
			"%s"+
			"Fabrik has paused this issue for human review. Once the CI situation is resolved, "+
			"remove the `fabrik:paused` label to resume.",
		stage.Name, cycleCount, maxCycles, diagnosis,
	)
	e.pauseIssue(item, msg, pauseOpts{
		awaitingInput: true,
		reactRocket:   true,
		cause:         pauseCauseCycleLimit,
	})
	e.store.Apply(itemstate.EnginePaused{Repo: repoStr, Number: item.Number, StageName: stage.Name})
	return true
}

// pauseForPRClosedNotMerged pauses the issue when the linked PR was closed
// without merging (R2). Posts an explanatory comment naming the PR, applies
// fabrik:paused + fabrik:awaiting-input, and removes all three gate labels
// (fabrik:awaiting-ci, fabrik:awaiting-review, fabrik:rebase-needed) — not
// just fabrik:awaiting-ci — so a closed-unmerged item carrying any one of
// them doesn't get permanently stranded with that label once paused. This
// matters specifically for a closed item at Validate (ADR-1387, R6):
// cleanupClosedIssueTransientLabels now withholds these three labels from its
// generic sweep there on the assumption the settle-owner
// (advanceValidateTerminalItem, which calls this function on the
// closed-and-not-merged branch) clears them atomically as part of its own
// transition. Once fabrik:paused is set, subsequent polls short-circuit
// before ever reaching this function again, so this is the only chance to
// clear them.
func (e *Engine) pauseForPRClosedNotMerged(_ *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, prNumber int) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	e.logf(item.Number, "ci-gate", "PR #%d closed without merging — pausing for human intervention\n", prNumber)

	msg := fmt.Sprintf(
		"🏭 **Fabrik — PR closed without merging**\n\n"+
			"The linked PR #%d was closed without being merged while Fabrik was waiting for CI to pass on stage **%s**.\n\n"+
			"Fabrik has paused this issue. To resume:\n"+
			"- Reopen the PR (or create a new one) and remove the `fabrik:paused` label, or\n"+
			"- Close this issue if the work is no longer needed.",
		prNumber, stage.Name,
	)
	e.pauseIssue(item, msg, pauseOpts{
		awaitingInput: true,
		reactRocket:   true,
		cause:         pauseCauseOther,
	})
	e.removeAwaitingCILabel(owner, repo, item)
	e.removeAwaitingReviewLabel(owner, repo, item)
	e.removeRebaseNeededLabel(owner, repo, item)
}

// pauseForRequiredNeverRunningCheck pauses the issue when the linked PR is
// OPEN with mergeable_state=blocked and no check runs have ever been observed
// for it (R3). This indicates a required check that is configured in branch
// protection but never triggered by PR events (e.g. converted to workflow_dispatch).
// Posts a distinct comment naming the PR, applies fabrik:paused +
// fabrik:awaiting-input, and removes fabrik:awaiting-ci.
func (e *Engine) pauseForRequiredNeverRunningCheck(_ *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, prNumber int) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	e.logf(item.Number, "ci-gate", "R3: required check never triggers on PR #%d — pausing for human intervention\n", prNumber)

	msg := fmt.Sprintf(
		"🏭 **Fabrik — required check never runs on PR**\n\n"+
			"PR #%d is blocked (`mergeable_state: BLOCKED`) but no CI check runs have ever been observed for this PR's HEAD SHA. "+
			"This typically means a required check is configured in branch protection but is not triggered by pull request events "+
			"(for example, it may have been converted to a `workflow_dispatch` trigger).\n\n"+
			"Fabrik has paused this issue after waiting for stage **%s** to complete. To resume:\n"+
			"- Run the required check manually (e.g. via `workflow_dispatch`) and remove the `fabrik:paused` label once CI passes, or\n"+
			"- Remove the check from the branch protection required-status list if it should no longer be required.",
		prNumber, stage.Name,
	)
	e.pauseIssue(item, msg, pauseOpts{
		awaitingInput: true,
		reactRocket:   true,
		cause:         pauseCauseOther,
	})
	e.removeAwaitingCILabel(owner, repo, item)
}

// pauseForCIStartupFailure pauses an item whose PR's CI never started and
// could not be started by retriggering (#2052 R6), naming the startup-failed
// workflow run. It is the CI-timeout pause machinery with a message that says
// what actually happened, rather than blaming branch protection.
func (e *Engine) pauseForCIStartupFailure(_ *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, f *CIStartupFailure) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	e.logf(item.Number, "ci-gate", "CI never started — pausing for human intervention (%s)\n", describeStartupRun(f.Run))

	// What happened to the retrigger. Built first so msg below is a single
	// fmt.Sprintf with a literal "🏭 **Fabrik" prefix (the comment-compliance rule).
	retriggerNote := fmt.Sprintf("Fabrik retriggered CI by closing and reopening the pull request %d time(s); it still did not start.", f.Retriggers)
	if f.ReopenErr != nil {
		retriggerNote = fmt.Sprintf("Fabrik tried to retrigger CI by closing and reopening the pull request, but **the pull request could not be reopened** (%v) — it may still be closed; reopen it by hand.", f.ReopenErr)
	}
	msg := fmt.Sprintf("🏭 **Fabrik — CI never started**\n\n"+
		"The pull request's CI did not start: %s. "+
		"GitHub reports a startup failure — the workflow run was rejected before it created any job, so there are no checks to wait for. "+
		"This is usually a workflow-file error (invalid YAML, a bad reusable-workflow reference) or a GitHub Actions outage, not a code failure.\n\n"+
		"%s\n\n"+
		"Fabrik has paused this issue while waiting for stage **%s** to complete. To resume: fix the workflow (or wait out the outage), and remove the `fabrik:paused` label — Fabrik will then retrigger CI again (up to twice) on the pull request.",
		describeStartupRun(f.Run), retriggerNote, stage.Name)

	e.pauseIssue(item, msg, pauseOpts{
		awaitingInput: true,
		reactRocket:   true,
		cause:         pauseCauseOther,
	})
	e.removeAwaitingCILabel(owner, repo, item)
	// A resume starts with a fresh retrigger budget (see resetStartupState).
	e.resetStartupState(itemOwnerRepoString(item, e.defaultRepo()), f.PRNum)
}
