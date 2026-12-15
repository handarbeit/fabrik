# Feature Specification: Label-time reads must not trust a silently truncated event history

**Feature Branch**: `fabrik/issue-2679`
**Created**: 2026-12-15
**Status**: Specified
**Input**: User description:

> ## Problem
>
> Under GitHub App authentication, GitHub returns an **incomplete, silently truncated** issue event history for issues with long histories (about 300 events or more). Measured on Fantasy, `shadoworg/fantasy#2156`, with the same endpoint and query:
>
> - A user token gets 481 events (pages 100/100/100/100/81).
> - The daemon's App installation token gets 278 (pages 100/100/78, then empty). It leaves out 27 `referenced` events and stops at event ~305. The 176 later events, including the App's own `stage:Done:complete` `labeled` event of 2026-12-04, never arrive.
> - REST `/timeline` also leaves out that event. GraphQL `timelineItems(itemTypes:[LABELED_EVENT], last:…)` returns it for #2156 but not for #2013.
> - Every response is a 200, with nothing marking it incomplete. It is being reported to GitHub as an API bug.
>
> Every label-time read (`FetchLabelAppliedAt`/`FetchLabelRemovedAt` → `fetchLatestLabelEvent`) takes the newest matching event in what it gets back. On a truncated history it returns **zero** (the label was applied once, after the cutoff) or, worse, an **older time** (the label was applied in an earlier cycle before the cutoff), with no error. Seen: 11 Fantasy Done items cannot be archived (`archive-done: … label time not found`). At risk, by the reader table in ADR 2670:
>
> - the pause-resume anchor: an older `fabrik:paused` time lets a comment written before the real pause lift it;
> - the CI backstop, review-wait and lock-orphan anchors: these time out early;
> - the archive scan: the item is never archived.
>
> ## Requirements
>
> - R1: **Consistency check.** A label-time read for a label the issue carries now (from the live labels the caller has, or one live label read) is consistent only if the newest matching `labeled` event is later than any `unlabeled` event for that label in the history read. A read whose result contradicts the current labels (no `labeled` event found, or newest event `unlabeled`) is **inconsistent**. For `FetchLabelRemovedAt`, use the mirror rule for a label the issue no longer carries.
> - R2: **Second source.** On an inconsistent read, try GraphQL `issue.timelineItems(itemTypes:[LABELED_EVENT, UNLABELED_EVENT], last: N)` filtered to the label (newest first; cost about 1 point) and apply the same check.
> - R3: **Unknown, never stale.** If both sources are inconsistent, the read returns a distinct *unknown* outcome (error or sentinel), never zero and never the older time. Each caller treats it as its existing fail-safe for an unreadable time; Research lists every reader (ADR 2670's table) and its unknown behaviour, and none may move toward an *unsafe* outcome (for example, the pause anchor must not resume on unknown, and a backstop must not escalate on unknown).
> - R4: **Archive.** For the archive scan, *unknown* on a closed, Done, `stage:<Done>:complete` item falls back to `closedAt`, the same anchor as #2677's 422 fallback. Extend that fallback, don't duplicate it.
> - R5: **Visibility.** One log line per item per episode names the reader, the label and which source was used or that the time is unknown. Count inconsistent reads in the #2664 usage accounting (operation or outcome) so the size of the problem is measurable.
> - R6: **Residual, recorded.** A history truncated after an *earlier* `labeled` event for a label that was later removed and re-applied can still pass R1 (the earlier `labeled` looks newest). Record this in the ADR. If GraphQL is cheap enough, Research may decide to consult it first for labels that are known to be re-applied.
>
> ## Scope
>
> - In: `github/labels.go` (`fetchLatestLabelEvent` and its callers), a GraphQL label-event reader, `engine` label-time callers' handling of *unknown*, and the archive fallback.
> - Out: moving other reads to GraphQL (#2665); changing what any gate decides on a *known* time.
>
> ## Acceptance
>
> - A wire-faithful test: a truncated event history (labels present, events cut off) makes the reader return the GraphQL time, or *unknown* when GraphQL is also short. With the check neutralised the old zero/older time comes back.
> - Per-reader tests that *unknown* takes each reader's fail-safe branch.
> - A sim twin where `simgh` can serve a truncated history.
> - ADR records the measured GitHub behaviour (the numbers above), the per-reader table and the residual. `docs/state-machine.md` §7.27 and CLAUDE.md are updated.

## Background

Fabrik decides several time-based questions from the moment a label was applied or removed: when a pause began, how long CI or a review has been awaited, whether a lock label is orphaned, and when a Done item is old enough to archive. Each answer comes from the newest matching `labeled`/`unlabeled` event in the issue's event history.

Under GitHub App authentication, GitHub returns a silently truncated history for issues with long event histories (roughly 300 events or more), and every such response is a normal 200 with nothing marking it incomplete. Measured on `shadoworg/fantasy#2156`, with the same endpoint and query:

- A user token receives 481 events (pages of 100/100/100/100/81).
- The daemon's App installation token receives 278 (pages of 100/100/78, then empty). It omits 27 `referenced` events and stops near event 305, so the 176 later events never arrive. These include the App's own `stage:Done:complete` `labeled` event of 2026-12-04.
- REST `/timeline` omits that event too. GraphQL `timelineItems` returns it for #2156 but not for #2013, so the GraphQL source is better but not complete either.
- GitHub is being told this is an API bug.

Because the current reader takes the newest matching event in whatever it receives, a truncated history yields either **zero** (the label was applied once, after the cutoff) or an **older time** (the label was applied in an earlier cycle before the cutoff), with no error. Observed effect: 11 Fantasy Done items cannot be archived (`archive-done: … label time not found`). Latent risks, per the reader table in ADR 2670:

- **Pause-resume anchor:** an older `fabrik:paused` time lets a comment written before the real pause lift the pause.
- **CI backstop, review-wait and lock-orphan anchors:** an older time makes these time out early.
- **Archive scan:** the item is never archived.

The wrong answer is worse than no answer, because a stale time looks valid and is acted on.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A truncated history never produces a wrong time (Priority: P1)

As an operator running Fabrik under App auth against long-lived issues, I want a label-time read whose answer contradicts the labels the issue currently carries to be detected, rechecked against a second source, and never reported as zero or as an older time.

**Why this priority**: It closes the correctness hole. Every other story depends on a read that is either right or explicitly "unknown".

**Independent Test**: Serve an issue whose labels include `stage:Done:complete` but whose event history is cut off before the event that applied it. The read must return the time from the second source, or *unknown* if that is also short. It must never return zero or an earlier time.

**Acceptance Scenarios**:

1. **Given** an issue carrying label L and an event history whose newest matching event for L is an `unlabeled` event or absent, **When** the applied-time of L is read, **Then** the read is treated as inconsistent and the second source is consulted.
2. **Given** an inconsistent first read and a second source that yields a `labeled` event later than any `unlabeled` event for L, **When** the read completes, **Then** it returns that time.
3. **Given** both sources are inconsistent, **When** the read completes, **Then** it returns a distinct *unknown* outcome, not zero and not an older time.
4. **Given** an issue that no longer carries label L and a history whose newest matching event is a `labeled` event, **When** the removed-time of L is read, **Then** the mirror rule applies: the read is inconsistent and is rechecked, then reported unknown if still inconsistent.
5. **Given** a complete, consistent history, **When** a label time is read, **Then** the result and the number of requests are unchanged from today.

---

### User Story 2 - Every reader stays safe when the time is unknown (Priority: P1)

As an operator, I want each place that consumes a label time to treat *unknown* as its existing "time unreadable" case, never toward a riskier outcome.

**Why this priority**: Without it, introducing *unknown* would make behaviour worse in the places where today's wrong answer happens to be harmless.

**Independent Test**: For each reader, force *unknown* and check it takes its existing fail-safe branch.

**Acceptance Scenarios**:

1. **Given** the pause-resume anchor is unknown, **When** a paused item with a human comment is evaluated, **Then** the existing indeterminate-input behaviour applies and the engine does not take a new, riskier path.
2. **Given** a CI-backstop, review-wait or lock-orphan anchor is unknown, **When** the timeout check runs, **Then** the item is not escalated or reclaimed because of the unknown.
3. **Given** the reader table of ADR 2670, **When** each entry is checked, **Then** it has a documented and tested *unknown* behaviour.

---

### User Story 3 - Done items archive even when the label time is unreadable (Priority: P2)

As an operator, I want a closed, Done, `stage:<Done>:complete` item whose label time is *unknown* to be archived on its `closedAt` anchor, so the 11 stuck Fantasy items clear.

**Why this priority**: It is the visible symptom today, but it is safe to leave unfixed longer than the P1 correctness work.

**Independent Test**: Seed a closed Done item whose label time is unknown; the archive scan anchors on `closedAt` and archives it after the grace period.

**Acceptance Scenarios**:

1. **Given** a closed Done item with the complete label and an *unknown* label time, **When** the archive scan runs, **Then** it uses `closedAt` plus the archive grace, as the existing 422 fallback does.
2. **Given** an open item, an item not in Done, or an item with no `closedAt`, **When** the label time is unknown, **Then** the archive scan does not archive it.
3. **Given** the existing event-history-too-large fallback, **When** this story is delivered, **Then** both triggers share one fallback rather than two copies.

---

### User Story 4 - The size of the problem is visible (Priority: P2)

As an operator, I want to see when and how often label-time reads are inconsistent, and which source ended up answering, so I can judge how widespread truncation is and confirm any fix by GitHub.

**Why this priority**: It lets the operator measure the issue and notice when GitHub fixes it, but changes no decision.

**Independent Test**: Trigger an inconsistent read and check for one log line per item per episode and an incremented counter in the API usage accounting.

**Acceptance Scenarios**:

1. **Given** an inconsistent read, **When** it resolves, **Then** one log line per item per episode names the reader, the label and whether the second source answered or the time is unknown.
2. **Given** repeated inconsistent reads of the same item in one episode, **When** they occur, **Then** the log line is not repeated.
3. **Given** inconsistent reads, **When** API usage is reported, **Then** they are counted as a distinct operation or outcome.

---

### Edge Cases

- A label applied, removed, and re-applied, with the history truncated after the earlier `labeled` event: the earlier `labeled` looks newest and passes the consistency check. This is a known residual (see Assumptions and FR-010).
- A label applied once, with every event after the cutoff missing: zero events found, which is inconsistent with the label being present.
- The label's current presence cannot be determined (the caller has no labels and the one live label read fails): the check cannot run. The read is neither confirmed nor refuted, and the outcome follows the existing unreadable-time behaviour.
- The second source fails or is rate-limited: treated as inconsistent, so the outcome is *unknown*, not an error that stops the poll.
- A genuinely complete history in which the label was removed after being applied and the caller asks for the applied time of a label the issue no longer carries: not a contradiction, because the check applies only to the label's current state.
- An issue with no events for the label, and the label is absent too: consistent; no second lookup.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: A label-applied-time read for a label the issue currently carries MUST be checked for consistency: it is consistent only if the newest matching `labeled` event is later than every `unlabeled` event for that label in the history read. No `labeled` event found, or the newest matching event being an `unlabeled`, is inconsistent.
- **FR-002**: A label-removed-time read for a label the issue no longer carries MUST apply the mirror rule: it is consistent only if a matching `unlabeled` event is found and is the newest matching event.
- **FR-003**: The label's current presence MUST be taken from live labels the caller already holds, or else from a single live label read.
- **FR-004**: When a read is inconsistent, the system MUST consult a second source — the issue's labeled/unlabeled timeline events for that label, newest first, via GraphQL — and apply the same consistency check to its result. A consistent second-source result is returned.
- **FR-005**: When both sources are inconsistent, the read MUST return a distinct *unknown* outcome. It MUST NOT return zero, and MUST NOT return an older time.
- **FR-006**: Every consumer of a label time MUST treat *unknown* as its existing "time unreadable" fail-safe. No consumer may move toward a riskier outcome as a result: the pause-resume anchor must not lift a pause on unknown, and no backstop, review-wait or lock-orphan timeout may escalate or reclaim on unknown. The per-reader table of ADR 2670 MUST be listed with each reader's *unknown* behaviour.
- **FR-007**: For the archive scan, an *unknown* label time on a closed Done item with the `stage:<Done>:complete` label MUST fall back to `closedAt` as the anchor, through the same fallback the event-history-too-large case already uses (extended, not duplicated).
- **FR-008**: Each inconsistent read MUST produce one log line per item per episode naming the reader, the label and which source answered, or that the time is unknown.
- **FR-009**: Inconsistent reads MUST be counted in the API usage accounting as a distinct operation or outcome, so the volume is measurable.
- **FR-010**: The residual case (history truncated after an earlier `labeled` event for a label later removed and re-applied) MUST be recorded in the decision record. Whether to consult the second source first for labels known to be re-applied is left to Research.
- **FR-011**: Reads that pass the consistency check MUST behave as today, with no added requests, and no gate's decision on a *known* time may change.
- **FR-012**: The behaviour MUST be testable on the wire: a truncated history served through the real reader returns the second-source time, or *unknown* when that source is also short; with the check neutralised the old zero or older time returns. A sim twin MUST be able to serve a truncated history.
- **FR-013**: The decision record MUST state the measured GitHub behaviour (the figures in Background), the per-reader table and the residual; the as-built state-machine documentation and CLAUDE.md MUST be updated.

### Key Entities

- **Label-time read**: A request for when a named label was last applied to, or removed from, an issue, answered from the event history.
- **Consistency check**: Comparing a label-time read with the issue's current labels to detect that the history was cut short.
- **Second source**: The issue's GraphQL label timeline, consulted only after an inconsistent read.
- **Unknown outcome**: A distinct result meaning "the time could not be established", separate from zero and from any real time.
- **Label-time reader**: Each engine feature that consumes a label time (pause-resume anchor, CI backstop, review-wait, lock-orphan, archive scan, and the others in ADR 2670's table).

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: For a truncated history in which the label is present, a label-time read returns either the correct time or *unknown* in 100% of test cases — never zero and never an earlier time.
- **SC-002**: Every reader in ADR 2670's table has a test showing that *unknown* takes its existing fail-safe branch, and none escalates, resumes or reclaims because of it.
- **SC-003**: The 11 Fantasy Done items that currently cannot be archived are archived after the grace period once their label time is unknown.
- **SC-004**: With the consistency check disabled, the truncation tests reproduce the old wrong results; with it enabled they pass.
- **SC-005**: An operator can read from the logs and the API usage report how many label-time reads were inconsistent and how each was resolved.
- **SC-006**: Healthy, untruncated issues show no change in request count or in any gate's decision.

## Assumptions

- Truncation is a GitHub bug that applies to App installation tokens and long histories; the fix does not rely on GitHub fixing it, but should keep working when it does.
- The second source is cheap (about one point of GraphQL cost) and is consulted only after an inconsistent read, so steady-state cost is unchanged.
- The second source can also be truncated (as for #2013), so *unknown* is a real, expected outcome rather than a rare error.
- Each reader already has a fail-safe for an unreadable time; this work reuses it rather than inventing new behaviour per reader. Where a reader has no such fail-safe, Research will identify it.
- The residual in FR-010 is accepted and documented; it is not closed by this issue.
- `closedAt` is an acceptable archive anchor because an issue is closed at or before the label that completes Done, so it only archives marginally early at worst. This matches the earlier #2677 decision.
- Logging is per item per episode, using the same episode notion as the existing archive-scan log lines.

## Out of Scope *(optional)*

- Moving other reads to GraphQL (tracked as #2665).
- Changing what any gate decides on a *known* time.
- Detecting or repairing truncation of reads that are not label-time reads.
- Working around GitHub's truncation for any use other than label times.
- Reporting the API bug to GitHub (already in progress).

## Source References *(optional)*

- ADR 2670 (label-time reads, per-reader table); ADR 2664 (API usage accounting); ADR 2673 and ADR 2677 (archive scan and its `closedAt` fallback).
- Measurements on `shadoworg/fantasy#2156` and #2013, as recorded in Background.
