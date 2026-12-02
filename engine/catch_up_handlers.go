package engine

import (
	"context"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/stages"
)

// phase1Ctx carries all state shared across Phase 1 handler calls for a single
// catch-up loop item. Using a struct avoids wide function signatures and makes
// it easy to add future handlers without changing call sites.
type phase1Ctx struct {
	ctx           context.Context
	board         *gh.ProjectBoard
	item          gh.ProjectItem
	stage         *stages.Stage
	hasComplete   bool
	advancedItems map[string]bool
	// priorInQueue is the item's previous-poll merge-queue membership, captured
	// in poll.go before ItemDeepFetched overwrites the store. checkAutoMergeConvergence
	// uses it to detect the poll-native "left the queue" edge (ADR-058 D4 OQ-3).
	priorInQueue bool
	// reachedCIGate is set true by handleMergeAndCIGates immediately before it
	// calls checkCIGate — the one call site that matters. #1303: settleAwaitingCIScan's
	// gateReached counter previously incremented unconditionally at the end of every
	// loop iteration regardless of which handler claimed the item (or whether any
	// did), so its log line ("N reached the CI gate") reported a count that did not
	// match what it claimed to measure. Reading this field after the handler loop
	// instead makes the count accurate.
	reachedCIGate bool
}

// catchUpHandler is a named Phase 1 gate/recovery handler. The name field lets
// tests assert handler precedence by position — a future reorder is a test
// failure, not a silent behavioral change (ADR-056 D3).
type catchUpHandler struct {
	name string
	run  func(*Engine, *phase1Ctx) bool
}

// catchUpPhase1Handlers is the ordered list of Phase 1 catch-up handlers.
// Each handler returns true to claim the item (no further handlers run, Phase 2
// is skipped for this item) or false to pass through to the next handler.
//
// Ordering is structurally enforced by slice position:
//   - dependencies: blocked items bypass all gates
//   - reviewGate: review threads addressed before any merge/CI gate evaluation
//   - autoMergeConvergence: items in GitHub native auto-merge call settlePRMergeState
//     for merge/CI state (eliminating split-brain) but bypass the merge/CI gates
//     (GitHub owns the merge decision)
//   - mergeAndCIGates: merge-conflict gate runs before the CI gate (ADR-028)
var catchUpPhase1Handlers = []catchUpHandler{
	{name: "engineUnpause", run: (*Engine).handleEngineUnpause},
	{name: "dependencies", run: (*Engine).handleDependencies},
	{name: "reviewGate", run: (*Engine).handleReviewGate},
	{name: "autoMergeConvergence", run: (*Engine).handleAutoMergeConvergence},
	{name: "mergeAndCIGates", run: (*Engine).handleMergeAndCIGates},
}

// handleEngineUnpause is the actual resume trigger for the four cycle-limit
// pause sites (pauseForReviewCycleLimit, pauseForCIFixCycleLimit,
// pauseForRebaseCycleLimit, pauseForEnqueueCycleLimit — #1460 R2). It must run
// first, unconditionally, ahead of every other Phase 1 handler, so a
// just-reset counter is what the rest of this same pass evaluates.
//
// Why this can't live in processItem's existing wasPaused-gate instead
// (engine/item.go, around the clearFailedStage call): that gate is reachable
// only when processItem itself is dispatched for the item, and itemNeedsWork
// returns false the moment stage:<name>:complete is already present and there
// is no new comment — which is exactly the state all four cycle-limit pause
// sites leave the item in. They fire from this very handler chain
// (handleReviewGate / handleMergeAndCIGates), which — per poll.go's
// deepFetchCandidates loop and settleAwaitingCIScan's identical loop — is
// only reached for items that are NOT currently paused (both entry points
// skip fabrik:paused items outright) but ARE already stage-complete. So the
// instant a human removes fabrik:paused, the item re-enters this chain
// directly; processItem is never invoked for it, and its unpause gate is
// unreachable. Without a reset trigger inside this chain, the freshly
// unpaused item hits the same stuck cycleCount >= maxCycles check on its very
// next pass and re-pauses immediately (confirmed live on #1208: five seconds
// from unpause to re-pause, with no comment involved).
//
// PausedByEngine being true here means: this item reached the handler chain
// (so fabrik:paused is currently absent, per both admission filters above)
// while still carrying a stale EnginePaused record from before the label was
// removed. That is precisely "a human unpaused a cycle-limit-paused item" —
// clearFailedStage is safe to reuse as-is: it removes stage:<name>:failed (a
// harmless no-op, since these four sites never apply it), clears
// PausedByEngine, resets LastAttemptAt, zeroes ReviewCycles/ReviewBlockedCycles/
// CIFixCycles/RebaseCycles/EnqueueCycles via EngineCyclesCleared, and resets
// the comment circuit breaker — the identical reset already used by
// escalateFailedStage/escalatePRCreationFailure/handleBoundaryViolation via
// processItem's gate, and by pauseForSliceLimit via that same gate (a
// different call path — slice-limit pauses mid-stage, before completion, so
// processItem's gate remains reachable for it; see pauseForSliceLimit's doc
// comment).
//
// Always returns false: this handler only resets state, it never claims the
// item — the rest of the chain (including the cycle-limit checks that would
// otherwise re-pause) must still run in the same pass so a genuine resume
// converges in one poll (AC2), not two.
//
// Scope note (#1460 review finding): the check below is `snap.PausedByEngine`
// for the item's current stage, not specifically one of the four named sites
// — it fires for *any* stage whose EnginePaused record is stale when the item
// reaches this chain, including escalateFailedStage/escalatePRCreationFailure/
// handleBoundaryViolation/pauseForSliceLimit's own EnginePaused applications.
// This is currently safe, not merely idempotent-by-luck: every one of those
// other appliers pauses strictly *before* stage:<name>:complete is set for
// that stage (mid-invocation, on a non-terminal Claude exit), and this chain
// is reachable only for items that are already stage-complete (or carrying
// fabrik:awaiting-ci) — see the reachability argument above. So a stage
// paused by one of those sites can never simultaneously be in the
// stage-complete-or-awaiting-ci state this chain requires; by the time such a
// stage does reach stage:<name>:complete, processItem's own gate has already
// cleared its EnginePaused record on the resuming dispatch, well before this
// chain would ever see it. If a future pause site ever applies EnginePaused
// after its stage is already marked complete, it would be picked up here too
// — which is the intended, general behavior (any stale EnginePaused record on
// a stage-complete item should reset), not a defect to guard against.
//
// This safety argument is enforced by convention (every current applier's own
// call-site ordering), not by a compile-time or runtime assertion — nothing
// stops a future EnginePaused applier from being added after a stage's
// completion point. That gap is deliberately not closed here: the reset
// behavior in that case is still correct by design (see the paragraph above),
// so there is nothing to guard against, only a scenario to keep verified.
// TestHandleEngineUnpause_PausedByEngine_ResetsAndReturnsFalse exercises
// exactly that shape directly (EnginePaused applied to a stage that is
// simultaneously stage:<name>:complete) and asserts the reset still lands
// cleanly, regardless of which applier produced the record. A future site
// that violates today's "pause before completion" convention would still
// pass through this handler correctly — this doc note exists so the next
// person adding an EnginePaused applier sees this discussion rather than
// rediscovering it (#1460 review finding).
//
// Cost note (#1460 review finding): this handler adds one unconditional
// e.store.Get per stage-complete-or-awaiting-ci item, per poll pass, ahead of
// every other Phase 1 handler. store.Get's fast path (the overwhelming
// majority of calls, since these items are already tracked) is an in-memory
// RLock + map lookup + snapshot copy — no GitHub API call — and every
// downstream handler in this same chain (handleReviewGate, handleMergeAndCIGates,
// etc.) already performs its own store.Get calls per item per pass, so this is
// not a new class of cost, just one more instance of an existing pattern.
// Accounted for explicitly in ADR-1460's Consequences/Negative section, not an
// oversight.
func (e *Engine) handleEngineUnpause(pctx *phase1Ctx) bool {
	repoStr := itemOwnerRepoString(pctx.item, e.defaultRepo())
	snap, err := e.store.Get(repoStr, pctx.item.Number)
	if err != nil || !snap.PausedByEngine(pctx.stage.Name) {
		return false
	}
	e.logf(pctx.item.Number, "unpause", "stale engine-pause record found for stage %q with fabrik:paused absent — clearing (#1460)\n", pctx.stage.Name)
	e.clearFailedStage(pctx.item, pctx.stage)
	return false
}

// handleDependencies claims the item when it has unresolved blocking
// dependencies. checkDependencies handles label mutation and comment posting.
func (e *Engine) handleDependencies(pctx *phase1Ctx) bool {
	return e.checkDependenciesMode(pctx.board, pctx.item, pctx.stage, depCacheOnly)
}

// handleReviewGate runs the review gate and review reinvoke dispatch.
//
// Feedback detection and the gate are separate jobs (#1953 R1). The gate half —
// checkReviewGate, whose job includes writing fabrik:awaiting-review and running
// the reviewer timeout — is only run when the stage has genuinely completed
// (hasComplete == true). During the CI-await window (fabrik:awaiting-ci &&
// !hasComplete) it stays skipped, which is what #617 actually needed: a stale
// LinkedPRReviewRequests snapshot must never re-apply fabrik:awaiting-review.
// The detection-and-dispatch half, however, runs in every state: skipping it
// too (the original #617 fix) blinded the engine to review feedback from stage
// start through CI wait, so a body-only COMMENTED review that landed there was
// never processed and the item then advanced or landed past it (#616). With
// !hasComplete this handler therefore resolves reviews itself, passes
// blocked=timedOut=false, writes no label, and returns false when nothing was
// dispatched so the rest of the chain (the CI gate) still runs.
//
// Reinvoke-governs-working, authoritative-governs-merging (R1, #1375,
// amending ADR-1250): actionable review feedback (buildReviewFeedbackComments —
// unresolved inline thread comments plus unaddressed review bodies, Finding 4)
// is checked and dispatched *before* consuming checkReviewGate's blocked/timedOut
// return values, not after. This is what makes the reinvoke reachable at all
// under review_authority: authoritative — an unresolved CHANGES_REQUESTED verdict
// keeps checkReviewGate returning blocked=true (or, once its own timeout has
// separately elapsed, timedOut=true) indefinitely, which used to short-circuit
// this function before the reinvoke path was ever reached (Finding 1). A
// CHANGES_REQUESTED review always has a body per GitHub's REST contract, so
// there is always something actionable to reinvoke on; only a bare "nobody has
// reviewed yet" block (nothing actionable) still falls through to the original
// cooldown-record/pause tail below, unchanged. The reinvoke loop is bounded by
// MaxReviewCycles/dispatchWithCycleLimit exactly as it was for the
// naturally-cleared case — R7's dedup (buildReviewFeedbackComments only
// returns unprocessed feedback) is what stops this from firing every poll for
// the same review.
func (e *Engine) handleReviewGate(pctx *phase1Ctx) bool {
	var (
		blocked, timedOut bool
		resolvedReviews   []gh.PRReview
	)
	if pctx.hasComplete {
		var terminated bool
		blocked, timedOut, terminated, resolvedReviews = e.checkReviewGate(pctx.board, pctx.item, pctx.stage)
		if terminated {
			// checkReviewGate already paused the item directly via
			// handleBrokenReviewLinkage — claim it so Phase 2 does not advance an
			// item that was just paused in this same pass. Checked ahead of the
			// other branches for the same reason as handleMergeAndCIGates's
			// ciTerminated check. See ADR-1223.
			return true
		}
		// A stage without wait_for_reviews never runs the gate, so
		// checkReviewGate returns no reviews — but review bodies are still
		// actionable feedback (#1953 R1). Resolve them here.
		if pctx.stage.WaitForReviews == nil || !*pctx.stage.WaitForReviews {
			resolvedReviews = e.resolveReviewsForFeedback(pctx.item)
		}
	} else {
		resolvedReviews = e.resolveReviewsForFeedback(pctx.item)
	}
	// Actionable review feedback (thread comments and/or review bodies) is
	// dispatched regardless of blocked/timedOut — see the doc comment above.
	//
	// Delegates to buildReviewFeedbackCommentsFromReviews/
	// currentHeadReviewFeedbackCommentsFromReviews (reviews.go) rather than
	// hand-rolling the thread+body composition here (Pruefer review finding,
	// #1375) — one definition of "actionable feedback" shared with
	// dispatchReviewReinvoke's build(), instead of two that could silently
	// drift. resolvedReviews is checkReviewGate's own already-resolved
	// reviews slice (a second Pruefer finding, #1375): for a base:<branch>
	// item, checkReviewGate — called two lines above — already issued the
	// live FetchPRReviews REST call needed to compute blocked/timedOut, so
	// resolving again here would silently repeat that exact same call for an
	// answer that cannot have changed since (nothing async runs between the
	// two calls). dispatchReviewReinvoke's build() deliberately does not
	// reuse this value — it runs inside the reinvoke goroutine after an
	// unbounded semaphore wait, where review state may genuinely have moved
	// on, so it resolves fresh via the no-arg buildReviewFeedbackComments.
	syntheticComments := e.buildReviewFeedbackCommentsFromReviews(pctx.item, resolvedReviews)
	// #2648: under an authoritative gate, unresolved threads opened by an expected
	// reviewer are outstanding work even when a worker already processed them. Add
	// them to the dispatch set so the hold reinvokes (bounded by MaxReviewCycles)
	// instead of idling. Only once the stage has completed, i.e. when the gate half ran.
	var th threadHold
	if pctx.hasComplete && (blocked || timedOut) {
		if th = e.expectedReviewerThreadHold(pctx.item, pctx.stage); th.Blocked {
			if len(th.Comments) > 0 {
				e.logf(pctx.item.Number, "review-gate", "holding on %s — dispatching to address them\n", th.Reason)
			}
			syntheticComments = mergeHeldThreadComments(syntheticComments, th.Comments)
		}
	}
	if len(syntheticComments) > 0 && !e.chanTest.reviewReinvokeOff.Load() {
		// Observability (Pruefer review finding, #1375): when timedOut is also
		// true here, checkAwaitingReviewTimeout has already removed
		// fabrik:awaiting-review as its own side effect, but the reinvoke below
		// — not pauseForReviewTimeout — is what actually happens. Without this
		// line, a real ReviewWaitTimeout elapsing produces no visible signal in
		// the logs; only the eventual MaxReviewCycles pause would. blocked is
		// not logged the same way — it is the common, expected steady state
		// while a reinvoke is outstanding, not a noteworthy transition.
		if timedOut {
			e.logf(pctx.item.Number, "review-gate", "review wait timeout reached, but actionable feedback exists — dispatching reinvoke instead of pausing\n")
		}
		// #1207 guard 2: an item already in the GitHub auto-merge convergence
		// flow (fabrik:auto-merge-enabled present) that has grown fresh
		// unresolved feedback on its current head must have auto-merge disabled
		// now — on this same poll, before the dispatch below — so GitHub
		// cannot merge underneath the reinvoke this handler is about to fire.
		// Scoped to current-head feedback (excludes GitHub-marked isOutdated
		// thread comments; review-body comments are always treated as
		// current-head per R8) so a thread against a superseded commit never
		// triggers a needless disable. handleAutoMergeConvergence (Handler 3)
		// never runs this poll for this item regardless — Handler 2 always
		// claims and stops the chain below — so the disable must happen here,
		// not there.
		if hasLabel(pctx.item.Labels, "fabrik:auto-merge-enabled") {
			if blocking := e.currentHeadReviewFeedbackCommentsFromReviews(pctx.item, resolvedReviews); len(blocking) > 0 {
				e.disableAutoMergeForReviewThreads(pctx.item, len(blocking))
			}
		}
		// Guard: if a goroutine from a previous poll cycle is still running
		// dispatchReviewReinvoke for this item, skip the entire reinvoke path —
		// including cycle-limit checks — to avoid pausing an item while valid
		// work is still in progress. The store Worker field is the semantic
		// source of truth for in-flight state. (Enforced by
		// dispatchWithCycleLimit's in-flight bail.)
		chargeBlocked := blocked || timedOut || e.feedbackHoldsProgress(pctx)
		return e.dispatchWithCycleLimit(
			pctx,
			"review-reinvoke",
			func(snap itemstate.Snapshot) int {
				// max, not ReviewCycles alone (ADR-1518): #1045's ReviewCycleDecremented
				// refund can hold ReviewCycles below MaxReviewCycles indefinitely when
				// every reinvoke happens to land no new commit. ReviewBlockedCycles is
				// the never-refunded counterpart incremented below whenever a reinvoke
				// is dispatched while the gate itself is still blocked/timed-out, so a
				// refund-masked loop still reaches the limit here.
				return max(snap.ReviewCycles(pctx.stage.Name), snap.ReviewBlockedCycles(pctx.stage.Name))
			},
			e.cfg.MaxReviewCycles,
			nil,
			func(repoStr string) {
				e.store.Apply(itemstate.ReviewCycleIncremented{Repo: repoStr, Number: pctx.item.Number, StageName: pctx.stage.Name})
				if chargeBlocked {
					// Genuine non-convergence evidence (ADR-1518): this reinvoke is
					// being dispatched while the gate itself is still failing to
					// clear, so unlike ReviewCycles this counter is never refunded
					// for a no-op on HEAD (only for a reinvoke that provably never
					// ran, #1812 — dispatchReinvoke compensates that). A
					// reinvoke dispatched with the gate already clear and nothing
					// pending behind it (the #1045 junk-overview shape) never
					// reaches this branch, so it stays forgivable. #1953: the
					// same holds for a reinvoke dispatched while feedback is
					// what stands between the item and its advance or landing —
					// see feedbackHoldsProgress.
					e.store.Apply(itemstate.ReviewBlockedCycleIncremented{Repo: repoStr, Number: pctx.item.Number, StageName: pctx.stage.Name})
				}
			},
			func() {
				e.dispatchReviewReinvoke(pctx.ctx, pctx.board, pctx.item, pctx.stage, syntheticComments, chargeBlocked)
			},
			func(cycleCount int) {
				// escalated return value intentionally discarded — this claim
				// (dispatchWithCycleLimit always returns true) is correct whether the
				// call posted a fresh pause or reused an existing one (#1460 R4).
				e.pauseForReviewCycleLimit(pctx.board, pctx.item, pctx.stage, cycleCount, e.cfg.MaxReviewCycles)
			},
		)
	}
	// Nothing was dispatched and the stage has not completed: there is no gate
	// state to act on (#1953 R1) — leave the item to the CI gate.
	if !pctx.hasComplete {
		return false
	}
	// Nothing actionable to reinvoke on this poll — fall back to the
	// pre-existing blocked/timedOut handling (the plain "waiting for a
	// response" cases where there is genuinely nothing to reinvoke on).
	//
	// Terminal check independent of this poll's dedup outcome (R1/R2,
	// ADR-1518). Without it, a gate that is still blocked/timed-out but whose
	// currently-outstanding feedback has already been deduped as processed
	// (snap.CommentProcessed, via buildReviewFeedbackCommentsFromReviews)
	// falls through to the timedOut branch below and pauses with
	// pauseForReviewTimeout — the wrong diagnosis once cycles have actually
	// been spent trying to converge. Gated on blocked||timedOut so the
	// naturally-cleared case (both false) is untouched; cycleCount is read
	// fresh from the store (defaulting to 0, hence a no-op, on a read error)
	// so a genuine "nobody has ever reviewed" block — which can only have
	// cycleCount == 0 — is structurally unaffected (R4).
	if blocked || timedOut {
		// A declared bot's at-head CHANGES_REQUESTED that Review already answered
		// without a commit cannot be re-reviewed: surface the decision now, ahead of
		// both the cycle-limit and the timeout diagnoses (#2466, ADR 2466).
		if findings, head := e.declinedAtHeadFindings(pctx.item, pctx.stage); len(findings) > 0 {
			e.pauseForDeclinedReviewFinding(pctx.item, pctx.stage, head, findings)
			return true
		}
		repoStr := itemOwnerRepoString(pctx.item, e.defaultRepo())
		if snap, err := e.store.Get(repoStr, pctx.item.Number); err == nil {
			cycleCount := max(snap.ReviewCycles(pctx.stage.Name), snap.ReviewBlockedCycles(pctx.stage.Name))
			if cycleCount >= e.cfg.MaxReviewCycles {
				e.pauseForReviewCycleLimit(pctx.board, pctx.item, pctx.stage, cycleCount, e.cfg.MaxReviewCycles)
				return true
			}
		}
	}
	if blocked {
		holdReason := "waiting for reviewers to respond"
		if th.Blocked {
			holdReason = th.Reason
		}
		e.noteGateHold(pctx.item, gateReview, holdReason, nil)
		// Record CooldownAt["review-blocked"] so itemMayNeedWork's expiry path
		// re-evaluates this item every 10 × PollSeconds even when nothing bumps
		// updatedAt. This lets Phase 1/Phase 2 review-reprompt timers fire on a
		// non-responsive bot reviewer (issue #495).
		cooldown := e.githubRecheckInterval()
		e.store.Apply(itemstate.CooldownRecorded{
			Repo:   itemOwnerRepoString(pctx.item, e.defaultRepo()),
			Number: pctx.item.Number,
			Reason: reasonReviewBlocked,
			Until:  e.now().Add(cooldown),
		})
		return true
	}
	if timedOut {
		e.pauseForReviewTimeout(pctx.board, pctx.item, pctx.stage)
		return true
	}
	// The review gate is not holding the item any more: end the recorded hold so
	// status does not keep naming it until the lapse (#2121).
	e.noteGateClear(pctx.item, gateReview)
	return false
}

// feedbackHoldsProgress reports whether the review feedback being dispatched is
// what currently stands between the item and an advance or landing (#1953 R4):
// either the stage has not completed (a CI wait ends in completion and then an
// advance/landing, both feedback-gated), or it has and the engine would advance
// or land it automatically (yolo, cruise or auto_advance, mirroring
// runCatchUpPhase2's own gate; Validate lands only under yolo).
//
// Such a reinvoke must be charged to the never-refunded ReviewBlockedCycles
// counter. Feedback now holds progress, so a reviewer that keeps producing
// fresh non-actionable bodies would otherwise loop forever: each no-op
// reinvoke refunds ReviewCycles (#1045), and one that signals
// FABRIK_STAGE_COMPLETE counts as progress for the no-op and frequency comment
// breakers and resets them. Charging it makes MaxReviewCycles a hard cap on
// feedback reinvokes exactly where they can stall an advance. Where nothing is
// pending behind the feedback (a stage that stops for a human), the #1045
// forgiveness is unchanged.
func (e *Engine) feedbackHoldsProgress(pctx *phase1Ctx) bool {
	if !pctx.hasComplete {
		return true
	}
	item, stage := pctx.item, pctx.stage
	isAuto := hasYoloLabel(item) || hasCruiseLabel(item)
	if !e.cfg.Yolo && !isAuto && !(stage.AutoAdvance != nil && *stage.AutoAdvance) {
		return false
	}
	if !isAuto && stage.AutoAdvance != nil && !*stage.AutoAdvance {
		return false
	}
	if stage.Name == "Validate" {
		return e.cfg.Yolo || hasYoloLabel(item)
	}
	return true
}

// dispatchWithCycleLimit implements the cycle-limit dispatch pattern shared
// by the review, rebase, and CI-fix reinvoke paths: read the item's store
// snapshot, bail if a reinvoke is already in-flight, read the current cycle
// count, apply an optional short-circuit (CI-fix's no-op-SHA debounce; nil
// for review/rebase, which have no such check), then either pause at the
// cycle limit or increment-and-dispatch. shortCircuit and the snapshot read
// are skipped together on a store-read error, mirroring each original
// block's behavior (cycleCount defaults to 0, and a short-circuit keyed off
// snapshot state can never fire without a snapshot). Always returns true —
// callers only reach this after already deciding a reinvoke condition holds
// (blocked review, merge conflict, CI failure).
//
// Landed work is never re-invoked or cycle-limit-paused (#1934): once the
// item's PR has landed (itemPRAlreadyLanded), a reinvoke can only hit the
// post-merge guard (#1862), which runs nothing and leaves the triggering
// feedback unprocessed — so it would be re-dispatched every poll. Worse, each
// dispatch marks the item in advancedItems, which advanceValidateTerminalItem
// treats as "already advanced this poll", so the merged-PR advance to Done
// never runs for an item whose issue stays open (a base:<branch> PR, where
// GitHub never auto-closes it). The item is claimed without dispatching and
// without marking it advanced, leaving the terminal advance free to run later
// in the same poll. The landed check sits after the in-flight bail and
// costs one live PR read, only when a reinvoke is about to be dispatched or
// a cycle-limit pause applied.
func (e *Engine) dispatchWithCycleLimit(
	pctx *phase1Ctx,
	tag string,
	cycles func(itemstate.Snapshot) int,
	maxCycles int,
	shortCircuit func(itemstate.Snapshot) bool,
	increment func(repoStr string),
	dispatch func(),
	pause func(cycleCount int),
) bool {
	iKey := issueKey(pctx.item, e.defaultRepo())
	repoStr := itemOwnerRepoString(pctx.item, e.defaultRepo())

	var cycleCount int
	if snap, snapErr := e.store.Get(repoStr, pctx.item.Number); snapErr == nil {
		if snap.Worker() != nil {
			e.logf(pctx.item.Number, tag, "skipping dispatch — reinvoke already in-flight\n")
			return true
		}
		cycleCount = cycles(snap)
		if shortCircuit != nil && shortCircuit(snap) {
			return true
		}
	}

	if landed, prNumber := e.itemPRAlreadyLanded(pctx.item); landed {
		e.logf(pctx.item.Number, tag, "PR #%d already landed — not re-invoking; leaving the item to the terminal advance\n", prNumber)
		return true
	}

	if cycleCount >= maxCycles {
		pause(cycleCount)
	} else {
		increment(repoStr)
		dispatch()
		pctx.advancedItems[iKey] = true
	}
	return true
}

// handleAutoMergeConvergence claims items with fabrik:auto-merge-enabled,
// delegating all PR state monitoring to checkAutoMergeConvergence.
// settlePRMergeState is called so the convergence path shares a single settle
// read per poll cycle with no independent mergeable_state interpretation; the
// merge/CI gates remain bypassed — GitHub owns the merge decision for these items.
func (e *Engine) handleAutoMergeConvergence(pctx *phase1Ctx) bool {
	if !hasLabel(pctx.item.Labels, "fabrik:auto-merge-enabled") {
		return false
	}
	settle := e.settlePRMergeState(pctx.item, pctx.stage)
	e.checkAutoMergeConvergence(pctx.ctx, pctx.board, pctx.item, pctx.stage, settle, pctx.priorInQueue)
	return true
}

// mergeUnsettledCooldownReason is the CooldownAt key recorded when the merge
// gate claims an item on transient merge state (#2096).
const mergeUnsettledCooldownReason = "merge-unsettled"

// handleMergeAndCIGates runs the merge-conflict gate followed by the CI gate,
// sharing a single settlePRMergeState call. Merge runs before CI per ADR-028:
// a PR made unmergeable by a base-branch advance must be rebased before the
// engine spins on CI-await polls while the underlying blocker is a conflict.
func (e *Engine) handleMergeAndCIGates(pctx *phase1Ctx) bool {
	// Fetch all PR merge/CI state in a single pass. Both gates below consume
	// this result, ensuring they see identical GitHub state within one poll
	// cycle and eliminating the mergeable vs mergeable_state split-brain that
	// separate REST calls could produce.
	settle := e.settlePRMergeStateForCIGate(pctx.item, pctx.stage)

	// #2052 R6: CI never started and retriggering did not help — escalate through
	// the CI pause machinery, naming the startup failure. Ahead of every other
	// gate: the settle result is PRMergeUnsettled, which the merge gate would
	// otherwise claim and hold until the CI backstop.
	if settle.StartupFailure != nil {
		e.pauseForCIStartupFailure(pctx.board, pctx.item, pctx.stage, settle.StartupFailure)
		return true
	}

	mergeBlocked, mergeConflict := e.checkMergeabilityGate(pctx.item, pctx.stage, settle)
	if settle.MergeObs == MergeObsComputed {
		// GitHub returned a computed merge state: the unknown-state clock ends (#2302).
		e.clearUnknownMergeClock(pctx.item)
	}
	if mergeConflict {
		// Merge-queue awareness (ADR-058 D3 FR-1): never dispatch a rebase reinvoke
		// for a PR the queue currently owns — the synthetic rebase+force-push ejects
		// it. The conflict resolution path stays available for D4's ejection→resolve
		// composition once the PR has left the queue. Guard at dispatch (not in the
		// function body) so D4 can still invoke it. Source the signal from BOTH the
		// poll-native ProjectItem field (always GraphQL-populated, reliable on every
		// cycle) and settle.PR: settle.PR carries the flag only on a fully-populated
		// boardcache hit and reports false on a cache miss (REST fallback), so the
		// ProjectItem field is the authoritative source and settle.PR is a fresher
		// supplement. Non-queue repos are unchanged (FR-3, both signals false-by-default).
		if prInMergeQueue(pctx.item) || (settle.PR != nil && settle.PR.IsInMergeQueue) {
			e.logf(pctx.item.Number, "merge-queue", "PR in merge queue — deferring rebase to queue\n")
			return true
		}
		return e.dispatchWithCycleLimit(
			pctx,
			"rebase-reinvoke",
			func(snap itemstate.Snapshot) int { return snap.RebaseCycles(pctx.stage.Name) },
			e.cfg.MaxRebaseCycles,
			nil,
			func(repoStr string) {
				e.store.Apply(itemstate.RebaseCycleIncremented{Repo: repoStr, Number: pctx.item.Number, StageName: pctx.stage.Name})
			},
			func() { e.dispatchRebaseReinvoke(pctx.ctx, pctx.board, pctx.item, pctx.stage) },
			func(cycleCount int) {
				// escalated return value intentionally discarded — same reasoning as
				// the review-reinvoke pause callback above (#1460 R4).
				e.pauseForRebaseCycleLimit(pctx.board, pctx.item, pctx.stage, cycleCount, e.cfg.MaxRebaseCycles)
			},
		)
	}
	if mergeBlocked {
		// #1303: this claim previously produced no log output — combined with
		// checkMergeabilityGate's own previously-silent PRMergeUnsettled/
		// PRMergeQueued branches, a stuck classification could claim an item
		// every poll with zero trace in the logs. checkCIGate is never
		// reached while this is true.
		e.logf(pctx.item.Number, "ci-gate", "claiming item — merge gate blocked, checkCIGate not reached (%s)\n", settle.Reason)
		e.noteGateHoldFact(pctx.item, gateMerge, settle.Reason, nil, mergeHoldNoConflict(settle))
		// #2096: reached only for PRMergeUnsettled/PRMergeQueued (a conflict is the
		// mergeConflict branch above). The claim sets no awaiting-ci label, and CI
		// completion moves neither a label nor the issue's updatedAt, so without a
		// short cooldown the only thing that re-admits the item is the periodic
		// re-evaluation, 10 × PollSeconds away (#1943). Expiry admits the item once
		// on the next poll and is then consumed (ExpiredCooldownsConsumed).
		e.store.Apply(itemstate.CooldownRecorded{
			Repo:   itemOwnerRepoString(pctx.item, e.defaultRepo()),
			Number: pctx.item.Number,
			Reason: mergeUnsettledCooldownReason,
			Until:  e.now().Add(e.mergeGateRecheckInterval()),
		})
		// #2302: an unknown merge state (mergeable null / state unknown) has its own
		// short bound; the claim holds either way, the bound only adds the pause.
		e.checkUnknownMergeBound(pctx, settle)
		return true // mergeability not yet computed; re-evaluate on next poll
	}
	// Mergeability has settled: the merge gate no longer holds the item (#2121).
	e.noteGateClear(pctx.item, gateMerge)

	// CI gate: evaluate CI status for stages configured with wait_for_ci: true.
	// Runs in Phase 1 (unconditional) so CI failures are fixed regardless of
	// auto-advance setting. checkCIGate returns (blocked, ciFailure, timedOut, terminated).
	pctx.reachedCIGate = true
	ciBlocked, ciFailure, ciTimedOut, ciTerminated := e.checkCIGate(pctx.board, pctx.item, pctx.stage, settle)
	if ciTerminated {
		// checkCIGate already paused the item directly (e.g. PR closed without
		// merging, or R3's required-check-never-runs case) — claim it so Phase 2
		// does not advance an item that was just paused in this same pass. Must
		// be checked ahead of the other branches so a future pause branch that
		// also sets, say, timedOut for logging purposes can't silently change
		// this claim decision. See ADR-1223.
		return true
	}
	if ciTimedOut {
		// escalated return value intentionally discarded here: this claim (return
		// true) is correct whether the call posted a fresh pause or reused an
		// existing one (issue #1408) — the caller doesn't need to distinguish them.
		e.pauseForCITimeout(pctx.board, pctx.item, pctx.stage)
		return true
	}
	if ciFailure {
		// #2072: re-run the failed jobs once per head before (R1) and once after a
		// no-op (R2) CI-fix dispatch; a claimed item is waiting on a re-run.
		if e.ciFlakeRerun(pctx, settle) {
			return true
		}
		return e.dispatchWithCycleLimit(
			pctx,
			"ci-fix-reinvoke",
			func(snap itemstate.Snapshot) int { return snap.CIFixCycles(pctx.stage.Name) },
			e.cfg.MaxCiFixCycles,
			func(snap itemstate.Snapshot) bool {
				lastNoOpSHA := snap.LastCIFixNoOpSHA()
				if settle.PR == nil || lastNoOpSHA == "" || lastNoOpSHA != settle.PR.HeadSHA {
					return false
				}
				// The last CI-fix reinvoke for this exact head SHA pushed no new
				// commit — dispatching again would just repeat the same no-op
				// and burn cycle budget for nothing. Wait for the SHA to advance
				// (a genuine fix) or for settleAwaitingCIScan's CIBackstopTimeout
				// backstop to fire (#958 leg 2; ADR-1410 — a confirmed CI failure
				// never consults CIWaitTimeout, so that's no longer what unsticks
				// this item).
				e.logf(pctx.item.Number, "ci-fix-reinvoke", "skipping dispatch — no-op already recorded for head %s\n",
					lastNoOpSHA[:min(8, len(lastNoOpSHA))])
				return true
			},
			func(repoStr string) {
				e.store.Apply(itemstate.CIFixCycleIncremented{Repo: repoStr, Number: pctx.item.Number, StageName: pctx.stage.Name})
			},
			func() { e.dispatchCIFixReinvoke(pctx.ctx, pctx.board, pctx.item, pctx.stage, settle) },
			func(cycleCount int) {
				// escalated return value intentionally discarded — see the ciTimedOut
				// branch above; this pause callback doesn't need to distinguish a
				// fresh post from a reused one either.
				e.pauseForCIFixCycleLimit(pctx.board, pctx.item, pctx.stage, cycleCount, e.cfg.MaxCiFixCycles)
			},
		)
	}
	if ciBlocked {
		e.noteGateHold(pctx.item, gateCI, "waiting for CI checks", nil)
		return true // CI still pending; re-evaluate on next poll
	}
	// CI is no longer pending: end the recorded hold (#2121).
	e.noteGateClear(pctx.item, gateCI)

	// #2342: remember which head the CI gate cleared, so the landing decision in
	// Phase 2 can refuse a different one. Only a wait_for_ci stage makes a CI claim.
	if pctx.stage.WaitForCI != nil && *pctx.stage.WaitForCI && settle.PR != nil {
		e.noteCIJudgedHead(pctx.item, settle.PR.HeadSHA)
	}

	return false
}
