# ADR 2663: Recorded stage-outcome publication clears the stage's in_progress label

Status: Accepted. Amends ADR 2394.

## Context

A stage that finishes while GitHub refuses the engine's writes (observed: the REST rate limit of
the `shadoworg` installation on 2026-12-07, `fantasy#2259`, `#2256`, `#2225`) kept a stale
`stage:<Stage>:in_progress` label through every later stage. `finalizeStageOutcome` removes that label
in `acquireLockAndVerify`'s release (`releaseLock`), which runs *before* the record's steps, and the
removal goes through `applyLabelRemove`, which only logs a failure; a rate-limit 403 is not
transport-class, so the ADR 2550 re-read does not run. The record (ADR 2394) kept the comment, push and
completion label, never the removal, so `settleStageOutcomes` / `publishStageOutcome` replayed everything
but it. Neither the ADR 2550 runtime reclaim (which excludes `in_progress` on purpose) nor anything else
clears it while the daemon runs; only the startup sweep does.

## Decisions

1. **One idempotent step in `publishStageOutcome`**, `clearOutcomeInProgress`, between mark-ready and
   `handleStageComplete`. It removes `stage:<rec.Stage>:in_progress` and nothing else; the name is built from
   the record's stage, never from a scan of the item's labels (R4).
2. **Placement.** Just before the completion signal, outside the `Kind == stage` block. It runs after every step
   that can fail first, so a failing removal returns `outcomeRetry` with the signal unapplied; it also covers
   `completion` records. The `outcomeDiscarded` early returns (push refused, linkage heal failed, mark-ready
   pause) are untouched: a discarded publication clears no label.
3. **Guarded on the refreshed item's labels** rather than an unconditional call. `settleStageOutcome` has
   already skipped items with a worker or `fabrik:editing` and refreshed the item, and `stageOutcomePending`
   blocks a re-dispatch of the stage while the record lives, so a remaining label is stale by construction. A
   failed removal does not sync the cache, so the incident case reads the label as present. An unconditional call
   would add a REST call to every publication, which is what hurts during a rate-limit outage. The cost: a cache
   that hides a label GitHub still has skips the step (rare; a restart rebuilds the cache and the startup sweep
   still applies).
4. **`removeLabelChecked`**, not `removeLabel`: errors must propagate to give `outcomeRetry`; `gh.ErrNotFound`
   is success (R1) and the echo reservation / write-through bookkeeping stays consistent.
5. **Retry accounting follows ADR 2394 unchanged** (R2): a transport failure or rate limit does not count
   against `attempts`; any other failure counts and, at `MaxRetries`, pauses the item. That is a behaviour
   change only for a permission-class failure of the removal, which was previously swallowed (the comment step
   would have failed first).
6. **No new record field.** The step is idempotent, so a restart between the failed removal and publication
   is harmless: the startup sweep may already have removed the label and the step then sees it absent.
7. **Seam**: `SetOutcomeInProgressClearDisabledForTest` (per-Engine) disables only this step, for the sim
   non-vacuity twin.

## Not changed

- The inline removal in `releaseLock` (R3), and the startup sweep.
- No general runtime sweep of stale `in_progress` labels (out of scope).
- Residual: if the inline path publishes everything and only the release's removal failed, no record exists and
  the label stays until restart (the `outcomeSignalPresent` drop in `settleStageOutcome` has the same shape).

## Tests

`engine/stage_outcome_test.go` `TestClearOutcomeInProgress`; sim twins in `tests/sim/stage_outcome_test.go`
(`PublicationClearsInProgressLabel`, `NeutralisedLeavesInProgressLabel`, `FailingRemovalHoldsTheCompletionSignal`,
`PublicationLeavesOtherStagesInProgressAlone`).
