# Feature Specification: Pruefer "diff too large" notice from an expected reviewer is not feedback

**Feature Branch**: `fabrik/issue-2647`
**Created**: 2026-12-01
**Status**: Specified
**Input**: User description: "## Problem

When a PR's diff exceeds Pruefer's `max_diff_bytes`, Pruefer posts a notice comment on each push (marker `<!-- pruefer:diff-too-large:<head sha> -->`, `pruefer/notice.go`; also the diff-unavailable notice). Because Pruefer is an expected reviewer, its conversation comments count as feedback (#2552, `botCommentOptIn`). So each notice starts a comment-review worker that finds nothing to do, and it is charged a review cycle. In the community report this made the item pause at the review cycle limit about once an hour. #2489 handles a clean *review* from an expected reviewer, but not this notice.

Community report: #2641, part 2 (mention it in the PR body for context; do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — near it).

## Requirements

1. **Pure skip predicate:** a conversation comment from an expected reviewer or `feedback_bots` bot whose body carries a Pruefer notice marker (`<!-- pruefer:diff-too-large:` or the diff-unavailable marker) is not feedback. Match the marker strictly, in the same spirit as `parseFindingsMarker`. The skip is derived state: no reaction, no `CommentProcessed`, no comment, no label, as in ADR 2552's skip.
2. **Same rule everywhere:** every reader of `filterNewComments` gets the rule through the same opt-in or skip builder, so admission, the feedback gate, the channel and the dispatcher agree (extend `TestBotCommentOptInAgreesAcrossReaders` or an equivalent).
3. **No review cycle charged:** such a notice never starts a worker and never charges `ReviewCycles`.
4. **Unchanged:** Pruefer's notice text and marker stay as they are; the marker is the contract, and a test pins it on the Pruefer side.

## Acceptance

- A sim twin in `tests/sim`: an expected reviewer posts a diff-too-large notice → no worker, no cycle charged; a later review with findings still dispatches. It fails with the skip neutralised by a per-Engine seam.
- `docs/state-machine.md` §6.6.6 is updated, with an ADR numbered for this issue."

## Background

Pruefer, when a pull request's diff is larger than its configured `max_diff_bytes` (or GitHub refuses to render the diff at all), posts one informational comment on the PR for each head commit saying it could not review, or reviewed only part of, the change. The comment carries a hidden marker naming the head commit so Pruefer posts at most one per head.

Fabrik treats conversation comments from a bot as feedback only when that bot is opted in — either declared in the stage's `expected_reviewers` or listed in `feedback_bots` (#2552). Pruefer is normally declared as an expected reviewer, so its notice is read as something a worker must act on. The notice asks for no action, so the worker started for it finds nothing to change, yet the pass is still charged against the item's review-cycle budget. On a PR whose diff stays over the limit, every push produces a new notice and so another empty worker pass. In the community report (#2641, part 2) this drove an item to the review cycle limit and paused it about once an hour.

#2489 already stopped a *clean review* from an expected reviewer from counting as actionable. The notice is a different artifact (a conversation comment, not a review) and is not covered by that rule.

Findings from a read of the Pruefer side (`pruefer/notice.go`): both the "diff unavailable" notice and the "diff too large after fetch" notice embed the same marker form, `<!-- pruefer:diff-too-large:<head sha> -->`, as the last line of the body. There is no separate diff-unavailable marker; one marker covers both notices.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A Pruefer size notice does not start work (Priority: P1)

An operator has Pruefer declared as an expected reviewer. A PR's diff exceeds Pruefer's limit, and Pruefer posts its notice on each push. The operator wants the item to carry on through its pipeline without a worker being started, and without the review-cycle budget being spent, for each notice.

**Why this priority**: This is the reported defect: unproductive worker passes and a spurious pause at the cycle limit.

**Independent Test**: Seed an item with a linked PR and an expected-reviewer bot; have that bot post a notice comment ending in the diff-too-large marker; run polls. Verify no comment-review worker starts, no review cycle is counted, and the comment receives no reaction and no label or reply from Fabrik.

**Acceptance Scenarios**:

1. **Given** an item whose stage declares the bot in `expected_reviewers`, **When** that bot posts a diff-too-large notice, **Then** the engine starts no worker for it and `ReviewCycles` is unchanged.
2. **Given** a bot listed only in `feedback_bots`, **When** it posts a comment ending in the diff-too-large marker, **Then** the same holds.
3. **Given** the notice was skipped, **When** the engine next evaluates the item, **Then** Fabrik has added no 🚀/👀 reaction, recorded no processed state, and posted no comment or label because of it.
4. **Given** a notice for one head SHA and a new push producing a notice for a new head SHA, **When** each arrives, **Then** each is skipped.

---

### User Story 2 - Real feedback from the same bot still works (Priority: P1)

The same reviewer later posts a review with findings, or an ordinary conversation comment. These must still be acted on.

**Why this priority**: The skip must be narrow. Silencing real feedback from an expected reviewer would be worse than the original bug.

**Independent Test**: In the same scenario as Story 1, after the notice, have the bot submit a review containing findings (and separately, a conversation comment without the marker). Verify a worker is dispatched for each as it is today.

**Acceptance Scenarios**:

1. **Given** a skipped notice on the PR, **When** the expected reviewer later posts a review with findings, **Then** a review worker is dispatched and a cycle is charged as usual.
2. **Given** an opted-in bot, **When** it posts a conversation comment that does not carry the marker, **Then** it is feedback exactly as before.
3. **Given** a comment that merely mentions the marker text in the middle of prose (not as the strict trailing marker), **When** it comes from an opted-in bot, **Then** it is not skipped.

---

### User Story 3 - Every reader of comment feedback agrees (Priority: P2)

Admission, the feedback gate that holds advances and landings, the channel events and the dispatcher all decide what counts as unprocessed feedback from the same comment rules.

**Why this priority**: If one reader still counted the notice, the item could be held at a gate or woken forever by something no worker will act on. Consistency is what makes the fix real.

**Independent Test**: A test that feeds one set of comments (including a notice) through each reader and asserts they return the same verdict.

**Acceptance Scenarios**:

1. **Given** a notice from an opted-in bot as the only new comment, **When** each reader evaluates the item, **Then** none reports unprocessed feedback.
2. **Given** a notice plus a genuine human comment, **When** each reader evaluates the item, **Then** all report exactly the human comment.

---

### Edge Cases

- A comment that is not from an opted-in bot (a human, or a non-opted-in bot) quoting the marker: the existing rules for that author class apply unchanged; the new rule is only about opted-in bots.
- A comment whose body has the marker followed by more text, or more than one marker, or a malformed head identifier: not treated as a notice; it stays feedback.
- A notice from an opted-in bot for an old head SHA: still skipped; the rule does not depend on the head matching the current PR head.
- A notice whose review "proceeded on the remainder" (the notice says Pruefer reviewed the files that fit): still a notice and skipped; any review Pruefer posted separately is judged by the existing review rules.
- The diff-unavailable and diff-too-large-after-fetch notices carry the same marker and are both skipped.
- A restart: the skip is derived from the comment body and author each time, so it needs no stored state and behaves the same after a restart.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: A conversation comment from a bot that is opted in for the item's stage (in the effective `expected_reviewers` or in `feedback_bots`) whose body strictly carries a Pruefer diff-too-large marker is not feedback.
- **FR-002**: The marker match is strict in the manner of the findings-marker parser: the marker appears once, as the last non-empty line of the body, in the exact form `<!-- pruefer:diff-too-large:<head sha> -->` with a well-formed head identifier; anything looser (marker mid-body, repeated, trailing text, malformed identifier) is not a notice.
- **FR-003**: The skip is a pure function of the comment's author opt-in and body. It writes no reaction, no processed-comment record, no comment and no label.
- **FR-004**: Every code path that filters new conversation comments for feedback applies this rule through the same builder, so admission, the feedback gate, channel events and the dispatcher return the same verdict; a test pins that agreement for a notice comment.
- **FR-005**: A skipped notice never causes a worker to be started and never increments the item's review-cycle count.
- **FR-006**: Reviews with findings, review threads, `CHANGES_REQUESTED`, human comments and comments from opted-in bots that do not carry the strict marker keep their current behaviour.
- **FR-007**: Pruefer's notice text and the marker format remain unchanged. A test on the Pruefer side pins the marker format (including that both notice kinds end with it) so a change there cannot silently break the Fabrik rule.
- **FR-008**: The rule can be switched off for tests through a per-engine test seam, so a test can show the unwanted behaviour returns when the rule is absent.
- **FR-009**: `docs/state-machine.md` §6.6.6 describes the rule, and an ADR numbered after this issue (2647) records the decision.

### Key Entities *(if applicable)*

- **Pruefer notice comment**: an informational conversation comment from Pruefer, ending in the diff-too-large marker for one head commit, asking for no action.
- **Opted-in bot**: a bot whose conversation comments count as feedback for a stage, via `expected_reviewers` or `feedback_bots`.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: With Pruefer as an expected reviewer and a PR over the size limit, N consecutive pushes (N ≥ 3), each producing a notice, start zero comment-review workers and charge zero review cycles.
- **SC-002**: An item in that situation is not paused at the review cycle limit because of notices alone.
- **SC-003**: After a skipped notice, a later review with findings from the same bot is dispatched as a worker exactly as it would have been with no notice present.
- **SC-004**: With the rule disabled by the test seam, the simulated scenario starts a worker and charges a cycle for the notice (the test demonstrably detects the defect).
- **SC-005**: All readers of comment feedback return the same answer for a notice-only comment set.

## Assumptions

- The two Pruefer notices (diff unavailable, diff too large after fetch) share the single marker `<!-- pruefer:diff-too-large:<head sha> -->`; the issue's phrase "the diff-unavailable marker" is therefore covered by the same match and no second marker is needed.
- The marker is always the final line of a notice body, as Pruefer writes it today, so a strict last-line match is compatible with the existing notices.
- The skip applies only to authors already opted in; a notice-shaped comment from anyone else is handled by the existing rules.
- Skipped notices do not need to be acknowledged to anyone (no reaction or reply); this mirrors the existing skip for non-opted-in bot comments.
- The notice is not made to count for the review-wait gate or to satisfy an expected-reviewer wait; this work only removes it as a source of feedback.

## Out of Scope *(optional)*

- Changing Pruefer's notice wording, marker format, idempotency or posting behaviour.
- Other notice types from Pruefer or other bots.
- Any change to how clean or non-clean *reviews* are classified (#2489).
- Part 1 of community report #2641 and any other part of it; this issue covers part 2 only. The PR should mention #2641 for context only, without a closing keyword.
- Changing the review cycle limit or how cycles are charged for genuine feedback.

## Source References *(optional)*

- Community report #2641, part 2 (mentioned for context).
- `pruefer/notice.go` — notice bodies and the shared marker.
- ADR 2552 (bot comment opt-in), ADR 2488 / ADR 2489 (findings marker and clean-review skip), `docs/state-machine.md` §6.6.6.
