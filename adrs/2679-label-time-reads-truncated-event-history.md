# ADR 2679: Label-time reads must not trust a silently truncated event history

## Status

Accepted. Amends ADR 2670 decision 7 ("no caller changes") and ADR 2677 (one `closedAt` fallback, two triggers). Refines ADR 1813, ADR 2059/2064 and ADR 2550 for the *unknown* case only.

## Context

Every label-time read (`FetchLabelAppliedAt`/`FetchLabelRemovedAt` → `fetchLatestLabelEvent`) took the newest matching event of whatever the issue-events endpoint returned. Under GitHub App authentication that endpoint returns a **silently truncated** history for issues with long histories. Every response is a 200 and nothing marks it incomplete. Measured on `shadoworg/fantasy#2156` with the same endpoint and query:

- a user token gets 481 events (pages of 100/100/100/100/81);
- the daemon's App installation token gets 278 (pages of 100/100/78, then empty): 27 `referenced` events are left out and the history stops near event 305, so the 176 later events never arrive, including the App's own `stage:Done:complete` `labeled` event of 2026-12-04;
- REST `/timeline` also leaves that event out;
- GraphQL `timelineItems(itemTypes:[LABELED_EVENT], last:…)` returns it for #2156 but not for #2013.

The reader then answers **zero** (the label was applied once, after the cutoff) or an **older time** (an earlier cycle's event survived), with no error. Seen: 11 Fantasy Done items that cannot be archived. A stale time looks valid and is acted on, which is worse than no answer. GitHub is being told this is an API bug.

## Decisions

1. **Detect inside the reader, by comparing the answer with the issue's current labels.** `readLabelHistory` keeps the newest `labeled` and the newest `unlabeled` event for the label (the page loop already decoded both kinds; no extra request). The history's own *claim* is "present" when the newest event is a `labeled`, else "absent". A presence read (`FetchLabels`, one request) is made only when the claim could be contradicted:
   - applied-at: the history claims absent or has no event (the label might in fact be present);
   - removed-at: the newest seen event is a `labeled` (the label might in fact be absent).

   A read where the claim cannot be contradicted adds no request (FR-011). `labelHistory.consistent` is the single rule: applied-at of a present label needs a newest `labeled` later than every `unlabeled`; removed-at of an absent label needs a newest `unlabeled` later than every `labeled`.
2. **Second source: GraphQL `issue.timelineItems(itemTypes:[LABELED_EVENT, UNLABELED_EVENT], last: 100)`** (`FetchLabelTimeline`, about 1 point, wire-contract registered). The field has **no label filter argument**, so filtering by `label.name` is client-side and the 100-event window is shared with every other label. The same rule is applied to its result. A window with no event for the label, a failing request or an inconsistent result is *unknown*. It does not page further: more points could still be short, and *unknown* is the safe answer.
3. **Unknown is `gh.ErrLabelTimeUnknown`** (wrapped, `errors.Is`). It is never zero and never an older time. It is on `IsForgeAnswer`'s list and not `IsTransportError`, so a truncated issue cannot engage the forge-unreachable hold (ADR 2393). It is never cached: `labelAppliedAt` stores only non-zero successes and the archive memo only successes.
4. **An unknown memo bounds the cost.** A settled *unknown* is remembered per (issue, label, kind) for 5 minutes on the client, so a persistently truncated issue does not re-pay a presence read and a GraphQL point every poll. Only the safe answer is memoised. An unknown reached because the second source itself failed (a transient error, or an issue number the issue query does not resolve, such as a pull request) is memoised for a shorter 1 minute, so a persistently failing item cannot repeat the events read, the presence read and the GraphQL request on every poll while a recovered source is still retried soon. A consistent read clears the entry.
5. **Removed-at mirror rule, interpreted narrowly (D7).** For a label the issue does not carry, "no `unlabeled` event found" is *consistent* (never applied, or a lost write — `label_repair`'s case); only "the newest seen event is a `labeled`" is a detectable contradiction. The literal mirror would flag every never-paused item in `effectiveAnchor`. For a label that is present, removed-at has no checkable contradiction.
6. **Archive (R4).** `archiveEligibleAt` extends the #2677 trigger: `ErrEventHistoryTooLarge` **or** `ErrLabelTimeUnknown` calls the one `archiveClosedAtFallback`, which gains a `cause` argument for its log line. Open items, items without `closed_at` and a failed `FetchIssue` keep the existing hold. The ADR 2677 decision 6 reasoning about the anchor gap applies unchanged.
7. **Visibility (R5).** One log line per (item, label, kind) per episode (tag `label-time`) names the reader (the `label-time:<reader>` usage scope), the label and whether the GraphQL timeline answered or the time is unknown; a consistent read ends the episode. Counts are a separate counter on `UsageRecorder` (`RecordLabelTime`), not a new `UsageOutcome` (the enum is closed and every report splits on it): `fabrik_health.api_usage.label_time_checks` keyed `<reader>/<inconsistent|graphql|unknown>` and a `label-time[…]` segment on the hourly `[api-usage]` line. The GraphQL requests themselves are already counted as requests under op `FetchLabelTimeline`.
8. **Per-reader behaviour on unknown** (table below). Three readers whose existing fail-safe moved toward the unsafe side get a bounded, explicit rule (D2–D4); the rest already treat any error as "time unreadable" and are unchanged.
   - **D2 — pause-resume anchor (ADR 1813).** On unknown, `resumeAuthorised` uses the Store's engine-recorded `fabrik:paused` time and refuses comments that predate it. With no record it resumes (ADR 1813 R6 preserved: a pause nobody can lift is the failure to avoid). A stale-early record can only make a comment look newer, i.e. resume as today; it never refuses wrongly.
   - **D3 — backstop and dwell anchors (ADR 2059/2064).** On unknown, `effectiveAnchor` treats the removal time as "not yet established" for one window from the first unknown (an in-memory clock per item and call site, restarted when the label is re-applied or the clock has not been consulted for a window) and returns that start as the anchor, then falls back to the label anchor. It cannot escalate early because paused time was counted, and cannot fail open into never escalating. A successful read clears the clock.
   - **D4 — lock-orphan reclaim (ADR 2550).** On unknown label age for the owner-less `fabrik:editing`, the reclaim is held until the in-memory clock shows twice the grace, then proceeds.
9. **Rejected: consulting GraphQL first for labels known to be re-applied (R6).** The candidates (`fabrik:paused`, `fabrik:awaiting-ci`, `fabrik:awaiting-review`, `fabrik:bot-reprompted`, `fabrik:auto-merge-enabled`) are legitimately removed and re-applied. GraphQL is uncached (about 1 point per read against an unbilled REST 304), and it is itself shown to be incomplete (#2013). The Store's engine-written `LabelAppliedAt` already covers labels this process applied. Recorded as a residual.
10. **Presence is read inside the client**, not passed by the caller. Passing it would change `GitHubClient` and its five implementers and every caller; the cost of this choice is one extra REST read in the anomaly cases (and on clean-stop/label-repair removed-at of a currently paused item).

### Per-reader table (ADR 2670's readers)

| Reader | On unknown |
|---|---|
| `resume-anchor` (`resumeAuthorised`) | recorded pause time as anchor, else resume (D2) |
| `ci-backstop`, `ci-wait`, `merge-gate` removal anchor (`effectiveAnchor`) | not yet established for one window, then the label anchor (D3) |
| `labelAppliedAt` helper (Store-first) | error returned, nothing cached |
| `ci-wait` / `awaiting-ci`, `merge-gate` / `auto-merge-enabled` applied | logged and skipped: no dwell, no stall pause, no escalation (unchanged) |
| `review-wait` (`bot-reprompted`, `awaiting-review`) | no timeout fires (unchanged) |
| `claude-limit` | hold of `now + 1h`, conservative (unchanged) |
| `decision-anchor` | logged, backed off, age falls back to the estimate (unchanged) |
| `archive-done` | `closedAt` fallback for a closed item, else the existing hold (R4) |
| `clean-stop` | `return false`, retried then left paused (unchanged) |
| `lock-orphan` | hold the reclaim until twice the grace (D4) |
| `label-repair` | report, no re-apply of the pause pair (unchanged; safer than an older removal time) |
| `worker-liveness` (legacy `fabrik:locked:<user>`) | label left in place (unchanged; safer than zero) |

## Residuals (recorded, not closed)

- **History truncated after an earlier `labeled` event for a label later removed and re-applied** (R6): the earlier `labeled` looks newest and passes the check.
- Truncation after an earlier `unlabeled` event when the label is absent.
- Removed-at of a label that is present: the zero is legitimate, but an older removal time can still be returned if a later removal was cut.
- Applied-at where the history claims present but the label is in fact absent (the removal was cut).
- The `last: 100` GraphQL window is shared across labels, so *unknown* may be common on label-heavy issues. That is the safe answer, and the archive path recovers through `closedAt`.
- A label change between the history read and the presence read can cause a false "inconsistent"; the GraphQL source is fresh and settles it.
- GraphQL `issue(number:)` does not return a pull request, so a PR number resolves to *unknown*.
- If GitHub fixes the truncation the check never fires and the code stays inert.

## Consequences

- A truncated history can no longer produce a zero or an older time: the read is right or *unknown*.
- Healthy issues add no request; the anomaly path adds one `FetchLabels` and, if still inconsistent, one GraphQL point, at most once per 5 minutes per (issue, label, kind).
- Seams: `SetLabelTimeConsistencyCheckDisabledForTest`, `SetLabelTimeUnknownMemoDisabledForTest`, `SetLabelTimeClockForTest` (client); `SetUnknownPauseFallbackDisabledForTest`, `SetUnknownAnchorBoundDisabledForTest`, `SetLockOrphanUnknownHoldDisabledForTest` (engine); sim `SeedLabelTimeUnknown`. The sim keeps no event log, so it models only the consequence; the wire behaviour is proved in `github/label_time_consistency_test.go` over `httptest`.
- Not verified live: the GraphQL window's behaviour on the real Fantasy issues beyond the measurements above.
