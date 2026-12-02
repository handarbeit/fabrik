# Feature Specification: Authoritative review gate holds while an expected reviewer's review threads are unresolved

**Feature Branch**: `fabrik/issue-2648`
**Created**: 2026-12-02
**Status**: Specified
**Input**: User description: "## Problem

With `review_authority: authoritative`, the Review stage can complete (`stage:Review:complete`) and advance while the PR still has unresolved review threads from an expected reviewer. The feedback gate (`feedbackGateBlocks`, ADR-1953-a) holds only on feedback the engine has not yet *processed*. Once a worker has had a round on a thread, that thread no longer holds the gate, even if the worker neither fixed nor resolved it. In the community report, 35 threads were unresolved at one point, some for over a day, while the label was set after every round. The cap on fetched threads (separate work issue) made this worse.

Community report: #2641, part 3 (mention it in the PR body for context; do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — near it).

## Requirements

1. **Hold on unresolved threads:** under an effective `review_authority: authoritative` (`effectiveReviewAuthority`), the review gate verdict (`reviewGateHold`, shared by `checkReviewGate`, `reviewGateBlocksLanding` and `fabrik_advance`) holds while any unresolved, non-outdated review thread was opened by a reviewer in the effective `expected_reviewers`. The read is live, and an unreadable read holds.
2. **Reported reason:** the hold names the count and the reviewer, and is reported as a gate hold (attention `gate-hold:review`).
3. **Bounded:** the hold is bounded by the existing review-cycle machinery: a held gate with outstanding threads reinvokes the stage to address them, under `MaxReviewCycles`, with today's terminal pause. It never sits idle.
4. **Advisory unchanged:** advisory authority keeps today's behaviour.
5. **Depends on paging:** depends on the thread-paging work issue, so that threads past 50 are counted.

## Acceptance

- A sim twin in `tests/sim`: authoritative Review, a worker round that leaves an expected reviewer's thread unresolved → no `stage:Review:complete` and a reinvoke; resolving it clears the gate. It fails with the rule neutralised by a per-Engine seam.
- Advisory is unchanged (test).
- `docs/state-machine.md` §6.6.6 / §6.1.1 is updated, with an ADR numbered for this issue."

## Background

An operator running a stage with `review_authority: authoritative` expects that "authoritative" means a reviewer's open findings stop the item from advancing. Today that is only partly true. The review gate's verdict looks at review *state* (approvals, change requests, head-aware standings), and the separate feedback gate holds only on feedback the engine has not yet processed. Once a worker has taken a round on a review thread, the thread counts as processed. If the worker neither fixed nor resolved it, nothing holds the item any more, and the Review stage completes with the thread still open.

This was reported in community report #2641 (part 3; mentioned for context only). On that PR, 35 review threads were unresolved at one point, some for over a day, while the stage-complete label was set after every worker round. The thread-fetch cap (fixed by the separate paging work, #2645, now closed) made the problem worse, because threads beyond the first 50 were never seen at all.

The intent of this work: for an authoritative stage, **an unresolved, current review thread from a reviewer the stage expects is itself a reason to hold**, whether or not a worker has already looked at it. The hold must lead to more work (a reinvoke to fix or resolve the thread) within the existing bounded review-cycle budget, never to an idle wait.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Unresolved expected-reviewer thread holds the gate (Priority: P1)

An operator has a stage with `wait_for_reviews`, `review_authority: authoritative` and a declared expected reviewer (for example a review bot). The bot leaves inline threads on the PR. A worker round runs and finishes without fixing or resolving one of them. The item must not advance, and must not receive the stage-complete label, while that thread stays unresolved.

**Why this priority**: This is the defect. Without it, authoritative mode lets visibly open findings through.

**Independent Test**: In the sim, run an authoritative Review stage where an expected reviewer's thread remains unresolved after a worker round. Confirm the stage is not completed and a reinvoke is dispatched. Resolve the thread and confirm the gate clears. Repeat with the rule neutralised by its per-Engine seam and confirm the test then fails (non-vacuity).

**Acceptance Scenarios**:

1. **Given** an authoritative stage with a declared expected reviewer and an unresolved, non-outdated thread opened by that reviewer that a worker has already processed, **When** the review gate verdict is evaluated (stage advance, landing decision, or `fabrik_advance`), **Then** the verdict is "hold" and the item does not advance.
2. **Given** that hold, **When** the next poll runs, **Then** the stage is reinvoked to address the outstanding thread (counted against `MaxReviewCycles`), not left idle.
3. **Given** the same state, **When** the thread is resolved (by the worker or by a person), **Then** the hold clears and the gate otherwise behaves as it does today.

---

### User Story 2 - Hold reason is visible and specific (Priority: P2)

An operator looking at the item (status, attention view, gate-hold report, pause comment if one is eventually posted) needs to know why it is held.

**Why this priority**: A hold with no named cause looks like a wedge; naming the count and reviewer lets the operator act.

**Independent Test**: With the hold active, read the item's reported gate-hold and wait reason and confirm it states the number of unresolved threads and the reviewer.

**Acceptance Scenarios**:

1. **Given** 3 unresolved threads from the declared reviewer `handarbeit-pruefer`, **When** the hold is reported, **Then** the reason names the count (3) and the reviewer.
2. **Given** the hold is recorded as a gate hold, **When** the item's attention state is read, **Then** it appears as `gate-hold:review`.

---

### User Story 3 - Hold is bounded and ends in today's terminal pause (Priority: P2)

If a worker keeps failing to fix or resolve a thread, the item must not loop forever or wait idle forever.

**Why this priority**: The hold adds a new reason to wait; without a bound it would create a new wedge.

**Independent Test**: Keep a thread unresolved across rounds up to `MaxReviewCycles` and confirm the existing terminal review-cycle pause fires, with no additional idle wait.

**Acceptance Scenarios**:

1. **Given** an unresolved expected-reviewer thread that no worker round resolves, **When** review cycles reach `MaxReviewCycles`, **Then** the item ends in the same terminal pause the review-cycle machinery produces today.
2. **Given** the hold is active and no worker is running, **When** the poll evaluates the item, **Then** a reinvoke is scheduled rather than the item simply waiting.

---

### User Story 4 - Advisory authority is unchanged (Priority: P1)

Stages configured as advisory (or defaulted) must see no behaviour change and no extra reads.

**Why this priority**: The change must be opt-in by authority mode; existing deployments must not be affected.

**Independent Test**: With advisory authority and an unresolved expected-reviewer thread already processed by a worker, confirm the gate verdict is identical to today's, and that no thread read is made for the new rule.

**Acceptance Scenarios**:

1. **Given** an advisory (or unset) `review_authority` and an unresolved processed thread, **When** the gate verdict is evaluated, **Then** the verdict is the same as before this change.

---

### Edge Cases

- **Thread opened by someone who is not an expected reviewer** (a human, or an undeclared bot): does not trigger this hold; existing behaviour applies.
- **No expected reviewers declared, or `expected_reviewers: []`** (explicitly none): there is no reviewer to match, so this hold never applies.
- **Per-issue `expected-reviewers:` label override** changes who counts; the effective list (label included) is what the rule uses.
- **Per-issue `review-authority:` label override**: the effective authority (label included) decides whether the rule applies.
- **Outdated threads** (anchor no longer in the diff): not counted.
- **Resolved threads**: not counted.
- **More than 50 threads**: all are counted (relies on the paging work).
- **Thread read fails**: the gate holds conservatively (fail closed), consistent with the other review reads.
- **Reply-only thread participation**: a thread counts for the reviewer who *opened* it, not for reviewers who merely replied.
- **Interaction with the declined at-head finding pause (ADR 2466)**: where both would apply, the existing pauses and terminal conditions keep their meaning; this rule adds a hold and does not change when those pauses fire.
- **Stage without `wait_for_reviews`**: the review gate is not evaluated, so the rule has no effect.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: Under an effective `review_authority` of `authoritative` (stage setting plus per-issue label override), the review gate verdict MUST be "hold" while at least one review thread on the item's PR is unresolved, not outdated, and was opened by a reviewer in the effective `expected_reviewers`.
- **FR-002**: The same verdict MUST be used by every route that consults the review gate: the advance gate, the landing gate and the overseer `fabrik_advance` action, so they cannot disagree.
- **FR-003**: The hold MUST apply regardless of whether the thread has already been processed by a worker (that is, independent of the feedback gate's processed/unprocessed state).
- **FR-004**: The thread state MUST be read live at the time of the decision. If the read cannot be completed, the gate MUST hold.
- **FR-005**: The hold reason MUST state the number of unresolved threads and the reviewer(s) concerned.
- **FR-006**: The hold MUST be reported as a review gate hold, so the item's attention state shows `gate-hold:review`.
- **FR-007**: While the hold is active with outstanding threads and no worker running, the engine MUST reinvoke the stage to address them, counted under the existing `MaxReviewCycles`; it MUST NOT leave the item idle.
- **FR-008**: When the review-cycle limit is reached, the item MUST end in the existing terminal review-cycle pause; this change MUST NOT introduce a new pause, counter, label or timeout.
- **FR-009**: Advisory authority (and unset authority) MUST keep today's behaviour, with no additional thread read.
- **FR-010**: All threads MUST be counted regardless of how many the PR has (no 50-thread cap), using the paging behaviour delivered by #2645.
- **FR-011**: The rule MUST be neutralisable per Engine for tests, so that the sim twin demonstrably fails when the rule is off.
- **FR-012**: `docs/state-machine.md` (§6.6.6 and §6.1.1) MUST describe the rule, and an ADR numbered for this issue (`adrs/2648-…`) MUST record the decision; `docs/llms-full.txt` MUST be regenerated with the doc change.

### Key Entities

- **Review thread**: an inline review discussion on a PR; has an opener, a resolved flag and an outdated flag.
- **Expected reviewer**: a reviewer named in the effective `expected_reviewers` for the stage (stage YAML or per-issue label override).
- **Review gate hold**: the shared verdict deciding whether a stage may advance or an item may land.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: On an authoritative stage, an item with an unresolved current thread from an expected reviewer never receives the stage-complete label and never advances or lands, for any number of worker rounds that leave the thread unresolved.
- **SC-002**: In the sim twin, a round that leaves such a thread unresolved results in a reinvoke; resolving the thread clears the gate; the same scenario with the rule neutralised fails.
- **SC-003**: The item's reported hold reason contains the unresolved-thread count and the reviewer name in 100% of cases where this rule is the cause.
- **SC-004**: An item that cannot get its threads resolved ends in the existing terminal pause after at most `MaxReviewCycles` rounds, with no period in which it is held and neither working nor counting toward that limit.
- **SC-005**: For advisory or unset authority, gate verdicts and the number of GitHub reads are unchanged from before the change (test-verified).

## Assumptions

- "Opened by" means the author of the thread's first comment.
- "Non-outdated" uses the same outdated determination the engine already applies to review threads.
- The expected-reviewer match uses the existing identity matching for `expected_reviewers` (bare handle, bot suffix tolerated), the same one the review gate already uses.
- The paging work (#2645) is complete (the issue is closed), so threads past the first 50 are available to the gate.
- Unresolved threads from reviewers who are not expected reviewers are out of this rule; changing that is a separate decision.
- A reinvoke triggered by this hold can be dispatched even when the thread was already processed once, because the hold itself marks the thread as outstanding work; how it is dispatched is a design matter for Research and Plan.

## Out of Scope *(optional)*

- Thread paging itself (separate work issue #2645).
- Holding on threads from reviewers outside the effective `expected_reviewers`.
- Any change to advisory authority.
- Automatically resolving threads on a reviewer's behalf.
- New pause causes, labels, counters or timeouts; the existing review-cycle bound and terminal pause are reused.
- Closing or editing community report #2641; it is handled by hand after a release ships. The PR must mention #2641 by bare number for context only, with no closing keyword near it.

## Source References *(optional)*

- Community report #2641, part 3 (mentioned for context only)
- #2645 — thread paging (dependency, closed)
- ADR-1953-a (feedback gate), ADR-1250 / ADR 2465 (authoritative verdict), ADR 2466 (declined at-head finding)
- `docs/state-machine.md` §6.1.1 and §6.6.6
