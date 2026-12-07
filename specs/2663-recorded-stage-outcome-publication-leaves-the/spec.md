# Feature Specification: Recorded stage-outcome publication clears the stage's in_progress label

**Feature Branch**: `fabrik/issue-2663`
**Created**: 2026-12-07
**Status**: Specified
**Input**: User description (verbatim original issue body):

> ## Problem
>
> If a stage finishes while GitHub refuses the engine's writes (for example, the installation's REST rate limit is exhausted), the item is left with a stale `stage:<Stage>:in_progress` label. The label stays through every later stage, until the next daemon restart.
>
> Seen on the Fantasy daemon on 2026-12-07. The `shadoworg` installation hit its REST rate limit between about 00:02 and 00:12Z, and again between about 00:56 and 01:13Z.
>
> - `shadoworg/fantasy#2259`: Plan finished at 00:06:31Z. Removing `stage:Plan:in_progress` failed with a 403 rate-limit error, and so did the stage comment.
> - `shadoworg/fantasy#2256` and `#2225`: Research finished at about 00:57Z, with the same two failures.
>
> Once the limit reset, `settleStageOutcomes` / `publishStageOutcome` (#2394, ADR 2394) published the recorded outcome: the comment, then `stage:<Stage>:complete`, then the advance. It never retries the `in_progress` removal. In the GitHub timelines, each of these stages has a `complete` label but no `unlabeled` event for its `in_progress` label. The three items now sit in Implement carrying `stage:Implement:in_progress` plus the stale `stage:Research:in_progress` or `stage:Plan:in_progress`.
>
> Nothing else clears the label while the daemon runs:
> - `applyLabelRemove` logs `could not remove label` and returns. A rate-limit 403 is not transport-class, so the #2550 re-read (`reconcileLabelWrite`) does not run.
> - The #2550 runtime orphan-lock reclaim excludes `in_progress` labels on purpose.
> - Only the startup sweep (`engine/worker_liveness.go`) removes stale `in_progress` labels.
>
> ## Requirements
>
> - R1: When a recorded stage outcome is published (`publishStageOutcome`), the engine also removes that stage's `stage:<Stage>:in_progress` label if it is still present. Do this before or with the completion signal. Removing a label that is already absent (`ErrNotFound`) counts as success.
> - R2: A failed removal in R1 is handled like the other publication steps: the record stays and the step is retried on a later poll. Whether a transport failure or a rate-limit refusal counts against `attempts` follows the existing rules in `publishStageOutcome`.
> - R3: The `in_progress` removal in the normal inline `finalizeStageOutcome` path is unchanged when it succeeds.
> - R4: No `in_progress` label of any stage other than the record's own is touched.
>
> ## Scope
>
> - In: the stage-outcome publication path (`engine/stage_outcome_publish.go`), plus a sim twin.
> - Out: a general runtime sweep of stale `in_progress` labels, and REST budget usage (investigated separately).
>
> ## Acceptance
>
> - A sim scenario fails the stage's `in_progress` removal and stage comment (for example, a rate-limit fault on the issue-write calls). When the fault clears, the outcome is published, and afterwards the item carries `stage:<Stage>:complete` and no `stage:<Stage>:in_progress`.
> - The test fails when R1 is turned off (non-vacuity).
> - `go test -race ./...` passes.

## Background

When a stage run completes, the engine records the outcome and then publishes it: the stage comment, the completion label, and the advance to the next stage. Part of finishing a stage is removing that stage's `stage:<Stage>:in_progress` label. If GitHub refuses the engine's writes at that moment (for example, the installation's REST rate limit is exhausted), both the `in_progress` removal and the stage comment fail. The recorded outcome is then published later, once writes work again.

That later publication writes the comment, the completion label, and the advance, but never retries the `in_progress` removal. The stale label then stays through every later stage until the next daemon restart.

Observed on the Fantasy daemon on 2026-12-07. The `shadoworg` installation hit its REST rate limit between about 00:02 and 00:12Z, and again between about 00:56 and 01:13Z.

- `shadoworg/fantasy#2259`: Plan finished at 00:06:31Z; the `in_progress` removal and the stage comment both failed with a 403 rate-limit error.
- `shadoworg/fantasy#2256` and `#2225`: Research finished at about 00:57Z, with the same two failures.

All three items later sat in Implement carrying `stage:Implement:in_progress` plus a stale `stage:Research:in_progress` or `stage:Plan:in_progress`. The GitHub timelines show a `complete` label for each earlier stage but no `unlabeled` event for its `in_progress` label.

Nothing else clears the label while the daemon runs. The ordinary label-removal path logs the failure and returns; a rate-limit refusal is not a transport-class failure, so the existing ambiguous-write re-read does not apply. The runtime orphan-lock reclaim deliberately excludes `in_progress` labels. Only the startup sweep removes stale `in_progress` labels.

Operators therefore see items that look as if two stages are running at once, and any logic that reads `in_progress` as "a worker is on this stage" is misled until a restart.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Rate-limited stage finish leaves no stale in_progress label (Priority: P1)

An operator runs the pipeline against a GitHub installation that hits its rate limit just as a stage finishes. After the limit resets and the engine publishes the recorded outcome, the item carries the stage's completion label and no `in_progress` label for that stage, as it would have had without the outage.

**Why this priority**: This is the reported bug. Without it the item carries a misleading state until the next restart.

**Independent Test**: In the sim, let a stage complete while the issue-write calls (the `in_progress` removal and the stage comment) are refused. Clear the fault and poll until the outcome is published. Assert the item has `stage:<Stage>:complete` and no `stage:<Stage>:in_progress`.

**Acceptance Scenarios**:

1. **Given** a stage completed and its outcome is recorded, with the `in_progress` removal and the stage comment having failed, **When** the fault clears and the recorded outcome is published, **Then** the item carries `stage:<Stage>:complete` and does not carry `stage:<Stage>:in_progress`.
2. **Given** the same state but the `in_progress` label was already removed by some other path, **When** the recorded outcome is published, **Then** publication succeeds without error and the result is the same.

---

### User Story 2 - A failing removal is retried like other publication steps (Priority: P2)

If the `in_progress` removal itself keeps failing when the recorded outcome is published, the engine keeps the record and retries on a later poll, instead of dropping the label work silently or completing the stage with the label still present.

**Why this priority**: It keeps the fix consistent with how the other publication steps already behave, and it keeps the label from being left behind by a second outage.

**Independent Test**: In the sim, keep the label removal failing while the other writes succeed. Assert the record is retained and the completion signal is not applied. Then clear the fault and assert the label is gone and the stage completes.

**Acceptance Scenarios**:

1. **Given** a recorded outcome whose `in_progress` removal fails during publication, **When** the poll ends, **Then** the record is retained and the step is retried on a later poll.
2. **Given** the failure was a transport failure or a rate-limit refusal, **When** the failure is counted, **Then** it counts against the record's attempts exactly as the existing publication steps' failures of that class do.

---

### User Story 3 - Other stages and the normal path are untouched (Priority: P3)

The fix touches only the record's own stage label, and the normal path where a stage finishes without an outage behaves as before.

**Why this priority**: It limits the blast radius of the change.

**Independent Test**: Publish a recorded outcome for one stage on an item that also carries an `in_progress` label of a different stage. Assert that other label is unchanged. Separately, run a stage finish with no faults and assert the existing inline behavior is unchanged.

**Acceptance Scenarios**:

1. **Given** an item carrying `stage:Implement:in_progress` and a recorded Plan outcome, **When** the Plan outcome is published, **Then** `stage:Implement:in_progress` is still present.
2. **Given** a stage finishes with no GitHub faults, **When** the inline completion path runs, **Then** its `in_progress` removal happens as before and publication of a recorded outcome does not take a different path.

---

### Edge Cases

- The `in_progress` label is already absent when the recorded outcome is published: counts as success.
- The removal fails again at publication time: the record stays and the step is retried (see FR-003).
- The item carries `in_progress` labels for several stages: only the record's own stage's label is removed.
- The engine restarts between the failed removal and the publication: the persisted record is still published, and the removal happens then (the startup sweep may already have removed the label, which counts as success).

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: When a recorded stage outcome is published, the engine removes that stage's `stage:<Stage>:in_progress` label if it is still present, before or together with applying the completion signal.
- **FR-002**: Removing a label that is already absent counts as success and does not block publication.
- **FR-003**: If the removal in FR-001 fails, the record is retained and the step is retried on a later poll, like the other publication steps. Whether a transport failure or a rate-limit refusal counts against the record's `attempts` follows the existing rules for publication failures.
- **FR-004**: The `in_progress` removal in the normal inline stage-finish path is unchanged when it succeeds.
- **FR-005**: No `in_progress` label of any stage other than the record's own is added or removed by this change.
- **FR-006**: A sim scenario covers the failing-write case: the stage's `in_progress` removal and the stage comment fail, the fault clears, and afterwards the item has `stage:<Stage>:complete` and no `stage:<Stage>:in_progress`.
- **FR-007**: The sim scenario fails when the behavior in FR-001 is turned off (non-vacuity).

### Key Entities *(if applicable)*

- **Recorded stage outcome**: the persisted record of a completed stage run that is published after the run (comment, completion label, advance). It carries its stage and an attempts count.
- **Stage in_progress label**: the per-stage label marking that a worker is running the stage.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: After a stage finishes during a GitHub write outage and the outcome is later published, 0 items carry a stale `stage:<Stage>:in_progress` label for that stage.
- **SC-002**: The sim scenario for FR-006 passes with the change and fails with FR-001's behavior disabled.
- **SC-003**: The full test suite including the race detector passes.
- **SC-004**: An item whose recorded outcome publishes without any fault ends with the same labels as before this change.

## Assumptions

- A rate-limit refusal is a non-transport failure; its attempt-counting follows the existing publication rules and is not redefined here.
- The sim can inject a refusal on the issue-write calls (label removal and comment) and clear it later; if it cannot yet do so for a rate-limit-shaped refusal, any write refusal serves the scenario.
- The startup sweep keeps removing stale `in_progress` labels as today and needs no change.

## Out of Scope *(optional)*

- A general runtime sweep of stale `in_progress` labels (for example, for labels not tied to a recorded outcome).
- REST budget usage and rate-limit avoidance (investigated separately).
- Any change to the inline stage-finish path when its removal succeeds.

## Source References *(optional)*

- Observed on the Fantasy daemon: `shadoworg/fantasy#2259`, `#2256`, `#2225` (2026-12-07).
- Related prior work: #2394 (recorded stage outcome and its publication retry), #2550 (ambiguous lock-label writes; runtime orphan-lock reclaim excludes `in_progress`).
