# Feature Specification: Archive scan falls back to closedAt when an issue's event history is too large to read

**Feature Branch**: `fabrik/issue-2677`
**Created**: 2026-12-14
**Status**: Specified
**Input**: User description: "## Problem

The Done-column archive scan (`settleArchiveDoneItems`, `engine/archive_done_settle.go`) decides when to archive from the time `stage:<Done>:complete` was applied, read from the issue's event history (`FetchLabelAppliedAt`). For an issue with more than 10,000 events GitHub refuses that endpoint:

> 422 — This issue has more than 10,000 events. Its complete event history cannot be returned by this endpoint.

So the label time can never be read and the item is never archived. Seen on Fantasy: shadoworg/fantasy#2013, closed and labelled `stage:Done:complete` on 2026-12-04, still on the board on 2026-12-14. After #2673 the scan stops re-reading it every poll, but it still never archives.

## Requirements

- R1: When the label-time read fails with this specific refusal (event history too large — classify on the 422 status plus GitHub's documented condition, not on free prose alone; Research must confirm the exact response shape), fall back to the issue's `closedAt` as the anchor: eligible at `closedAt + ArchiveAfter`.
- R2: The fallback applies only to an item that is closed, in the Done/cleanup column and carries `stage:<Done>:complete`. An open item, a missing `closedAt` or any other error keeps today's behaviour (no archive; #2673's backoff).
- R3: The anchor actually used is logged once per item: `archive-done: event history unreadable for <key> — using closedAt <time>`.
- R4: Any other cause of a zero or failed label-time read (not found, transport error, 404/403) does not use the fallback.

## Scope

- In: the archive scan's eligibility computation and a `closedAt` read for the fallback case only (prefer the value the board or Store already holds; at most one extra read per item).
- Out: any other label-time reader; the Done-archive grace period; #2673's backoff and memo, which this builds on.

## Acceptance

- A unit test with a recorded or wire-faithful 422 response archives the item from `closedAt` once the grace period has elapsed, and does not archive it before.
- Non-vacuity: with the fallback neutralised, the same test leaves the item unarchived.
- A test shows a non-422 error and a not-found result do not use the fallback.
- `docs/state-machine.md` (archive section) and the CLAUDE.md bullet note the fallback."

## Background

The Done-column archive scan archives a completed item once `ArchiveAfter` (default one week) has elapsed since `stage:<Done>:complete` was applied. It learns that time by reading the issue's event history from GitHub. GitHub refuses that read for an issue with more than 10,000 events: the response is a 422 stating that the complete event history cannot be returned by that endpoint. For such an issue the label time can never be learned, so the scan never finds it eligible and the item stays on the board indefinitely.

This was observed on a live board: shadoworg/fantasy#2013 was closed and labelled `stage:Done:complete` on 2026-12-04 and was still on the board on 2026-12-14, past the one-week grace period. The earlier change #2673 stopped the scan from re-reading such an item on every poll (backoff and memo), but it did not make the item archivable.

For an item that is closed, in the Done column and already marked complete, the time it was closed is a close substitute for the time the completion label was applied, and it does not depend on the event history. Using it as a fallback anchor only for this specific refusal lets very busy issues archive like any other, without changing behaviour for any other kind of failed read.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A very busy completed issue is archived (Priority: P1)

An operator has a Done-column item whose issue has more than 10,000 events. The archive scan cannot read its event history. Once the grace period has elapsed since the issue was closed, the item is archived like any other Done item.

**Why this priority**: This is the defect: such items are never archived and accumulate on the board.

**Independent Test**: Seed a closed Done item carrying `stage:<Done>:complete`, with a known close time, whose label-time read returns the "event history too large" refusal. Advance past `closedAt + ArchiveAfter` and confirm it is archived; confirm it is not archived before.

**Acceptance Scenarios**:

1. **Given** a closed Done item with the completion label whose label-time read returns the event-history-too-large refusal, **When** the scan runs after `closedAt + ArchiveAfter`, **Then** the item is archived.
2. **Given** the same item, **When** the scan runs before `closedAt + ArchiveAfter`, **Then** the item is not archived.
3. **Given** the same item, **When** the scan first uses the fallback, **Then** one log line `archive-done: event history unreadable for <key> — using closedAt <time>` is written, and it is not repeated for that item on later scans.

---

### User Story 2 - Every other failure behaves as before (Priority: P1)

An operator whose item has an ordinary unreadable label time (not found, transport error, 403, 404, or any other error) sees no change: the item is not archived on a guess, and the existing backoff applies.

**Why this priority**: The fallback must not widen archiving beyond the one case where the label time is provably unobtainable; archiving too early is the worse failure.

**Independent Test**: Run the scan with a not-found result, a transport error, a 403, a 404 and a non-matching 422 for the label-time read, and confirm none uses the fallback or archives the item.

**Acceptance Scenarios**:

1. **Given** a label-time read that finds nothing, **When** the scan runs, **Then** the fallback is not used and the existing backoff applies.
2. **Given** a transport error, 403 or 404 on the label-time read, **When** the scan runs, **Then** the fallback is not used.
3. **Given** a 422 whose condition is not the event-history-too-large one, **When** the scan runs, **Then** the fallback is not used.

---

### User Story 3 - The fallback is limited to eligible items (Priority: P2)

The fallback applies only to an item that is closed, in the Done column and carrying the completion label, and only when a close time is available.

**Why this priority**: Guards against archiving an open or incomplete item from a stale or missing close time.

**Independent Test**: Give an item that is open, or has no close time, the too-large refusal and confirm it is not archived.

**Acceptance Scenarios**:

1. **Given** an open item whose label-time read returns the too-large refusal, **When** the scan runs, **Then** it is not archived and the existing behaviour applies.
2. **Given** a closed item with no known close time, **When** the scan runs, **Then** it is not archived and no extra read loop is started.

---

### Edge Cases

- The label-time read succeeds for an item with a large but readable history: the real label time is used, never the fallback.
- The close time is later than the label time in reality (reopened and re-closed): the fallback anchors on the current close time, which is later than the first close and so delays archiving. This is the only case where the anchor moves later; in the normal flow the close precedes the label (the cleanup stage applies `stage:<Done>:complete` after the item reaches Done), so the fallback can archive earlier than a label-anchored scan by the close-to-label gap (ADR 2677 decision 6).
- The close time is not already held by the board or Store: at most one extra read per item, and none for items that never hit the refusal.
- The same item is evaluated on many polls: the fallback log line appears once per item, and the existing backoff and memo (#2673) continue to prevent repeated reads.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: When the archive scan's label-time read for an item is refused because the issue's event history exceeds GitHub's 10,000-event limit, the scan MUST use the issue's closed-at time as the anchor, making the item eligible at closed-at plus `ArchiveAfter`.
- **FR-002**: The refusal MUST be recognised from the 422 status together with GitHub's documented condition for this refusal (as confirmed by Research against the real response shape), not from free prose alone.
- **FR-003**: The fallback MUST apply only to an item that is closed, in the Done (cleanup) column and carrying `stage:<Done>:complete`, and only when a close time is available. An open item, a missing close time, or any other error MUST keep today's behaviour (not archived; #2673's backoff applies).
- **FR-004**: Any other cause of a zero or failed label-time read (not found, transport error, 403, 404, any other status, or a 422 for another reason) MUST NOT use the fallback.
- **FR-005**: The first time the fallback anchor is used for an item, the scan MUST log `archive-done: event history unreadable for <key> — using closedAt <time>` exactly once per item.
- **FR-006**: The close time MUST come from a value the board or Store already holds when one is available, with at most one extra read per item otherwise, and no extra read for items that do not hit the refusal.
- **FR-007**: The grace period, the backoff and memo from #2673, and every other label-time reader MUST be unchanged.
- **FR-008**: `docs/state-machine.md` (archive section) and the corresponding CLAUDE.md bullet MUST describe the fallback, and `docs/llms-full.txt` MUST be regenerated with the doc change.

### Key Entities *(if applicable)*

- **Done-archive eligibility time**: the instant from which `ArchiveAfter` is counted for a Done item; normally the time `stage:<Done>:complete` was applied, and under this change the close time when the event history is too large to read.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: An item whose label-time read returns the event-history-too-large refusal is archived once `closedAt + ArchiveAfter` has elapsed and is not archived before, as shown by a test using a recorded or wire-faithful 422 response.
- **SC-002**: With the fallback neutralised, the same test leaves the item unarchived (the test fails without the feature).
- **SC-003**: A not-found result, a transport error, a 403, a 404 and a non-matching 422 each leave the item on today's behaviour, never using the fallback.
- **SC-004**: The fallback log line appears once per affected item no matter how many scans run.
- **SC-005**: The Fantasy case (an item closed 2026-12-04 with an unreadable history) is archived on the next scan after this change ships, since the grace period has already elapsed.

## Assumptions

- GitHub's refusal for this case is a 422 whose message states the issue has more than 10,000 events; Research will confirm the exact status and body shape and whether a more structured discriminator than the message exists.
- Using the close time rather than the label time is acceptable for these items: for a closed Done item the close normally precedes the label by seconds to minutes (longer after a delayed cleanup or a human move to Done), so the fallback can archive earlier than a label-anchored scan by that gap. This is accepted: the grace period is a courtesy window, not a safety bound, and the alternative is an item that never archives (ADR 2677 decision 6).
- The board or Store usually already holds the close time for a closed item, so the extra-read allowance is rarely, if ever, used.
- The fallback is evaluated lazily, only after the label-time read has actually returned the refusal, so ordinary items pay nothing.

## Out of Scope *(optional)*

- Any other reader of label times (review wait, CI backstop, pause anchors and the like).
- Changing the Done-archive grace period or its configuration.
- Changes to the #2673 backoff and memo, beyond building on them.
- Making the label-time read itself work for histories over 10,000 events (for example through the timeline API).

## Source References *(optional)*

- #2673 — the archive scan backoff and memo this change builds on
- `docs/state-machine.md` §6.12 — Done-column archive
- shadoworg/fantasy#2013 — the observed case (closed and labelled 2026-12-04, still on the board 2026-12-14)
