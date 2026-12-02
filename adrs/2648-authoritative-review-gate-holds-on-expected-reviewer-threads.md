# ADR 2648: The authoritative review gate holds on unresolved expected-reviewer threads

## Status

Accepted. Builds on ADR 1250/1375/1518 (authority, reinvoke-first, the never-refunded cycle counter), ADR 1953-a (the feedback gate), ADR 2465 (head-aware verdict), ADR 2466 (declined at-head finding), ADR 2491 (the shared verdict on every route) and ADR 2645 (thread paging). Community report #2641 (part 3) is mentioned for context.

## Context

Under `review_authority: authoritative` the review gate's verdict looked at review *state*, and the feedback gate held only on feedback the engine had not yet *processed*. Once a worker took a round on a review thread, the thread's comments were 🚀-reacted and `CommentProcessed`, so nothing held the item even when the worker neither fixed nor resolved the thread. In the report 35 threads were unresolved at one point, some for over a day, while the stage advanced after every round. The thread-fetch cap (#2645) made it worse and is fixed separately.

## Decision

1. **The rule.** Under an effective `review_authority: authoritative` (`effectiveReviewAuthority`) the review gate holds while any review thread is unresolved, not outdated (`IsOutdated`) and opened by a reviewer in the effective `expected_reviewers` (`effectiveExpectedReviewers`, `reviewerIdentityMatches`). "Opened by" is the author of the thread's first comment; replies do not count. It holds whether or not a worker processed the thread: processed is not resolved.
2. **One verdict, every route.** The pure `heldExpectedReviewerThreads` and the live read `Engine.expectedReviewerThreadHold` (`engine/review_threads_hold.go`) are consulted after `authorityVerdict` is satisfied by `checkReviewGate` and `reviewGateHoldFor`, so the advance gate, the landing gate, the catch-up Phase 2 advance and `fabrik_advance` agree. The rule sits beside the verdict, not inside `reviewerStandings`, which consumes reviews, not threads.
3. **Live and fail closed.** The read is `liveItem` on a copy (the feedback gate's pattern; no interface, boardcache or sim change; threads past 50 arrive through #2645). A failed read holds; so does `LinkedPRThreadsOmitted > 0`. The cheap gates (seam, authority, non-empty expected reviewers, `wait_for_reviews`) run before any read, so advisory/unset authority makes no extra read and its verdict is unchanged.
4. **Reported.** The hold names the count and reviewer(s) and is recorded as a `gate-hold:review` gate hold with that text. In `checkReviewGate` it is surfaced through `authorityReason`, which keeps the bot re-prompt ladder off (an @mention does not make a bot resolve its own threads).
5. **Bounded; never idle when threads were read.** `handleReviewGate` merges the held threads' comments (bypassing the processed filters) into the dispatch set, and `dispatchReviewReinvoke`'s `build` re-reads them fresh. The reinvoke is charged to `ReviewBlockedCycles` (ADR 1518, never refunded), so `MaxReviewCycles` ends in today's `pauseForReviewCycleLimit`. No new pause, counter, label or timeout. The two fail-closed holds (a failed live read, and threads left unread by the paging bound) carry no comments, so nothing is dispatched for them: they behave like any other review hold with nothing to dispatch (`review-blocked` cooldown, then `pauseForReviewTimeout` at the review-wait timeout) and are not bounded by `MaxReviewCycles`.
6. **No memo.** A per-poll memo of the read was considered and rejected: it must be bypassed in the dispatch and after a worker exit, and a clock-keyed memo can serve a thread resolved moments ago. The cost is one item read per route per poll, only for authoritative stages with declared reviewers on a waiting gate.
7. **`stage:<X>:complete`.** The gate has never controlled the label (`handleStageComplete`/`endStageRework` add and restore it); the hold withholds the advance, the landing and `fabrik_advance`. Withholding the label would need a `wait_for_ci`-style conjunctive deferral and is out of scope.

## Consequences

- An authoritative item with an unresolved expected-reviewer thread no longer advances or lands; an unfixable thread costs up to `MaxReviewCycles` worker rounds, then the usual pause.
- A visible change for authoritative Validate items with unresolved bot threads: landing now waits.
- Residuals: a `base:<branch>` PR's thread list is structurally empty (as for the existing thread feedback path), so the rule is blind there; failing closed would wedge every such item. Beyond the 2000-thread bound the rule holds with the unread count.
- Seam: `SetReviewThreadHoldDisabledForTest`. Tests: `engine/review_threads_hold_test.go`; sim twin `tests/sim/review_thread_hold_test.go` (fails with the seam on; the engine resolves threads it addresses, so the sim makes `ResolveReviewThread` fail to leave one processed but open).
