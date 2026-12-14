# Feature Specification: Done-column archive scan stops re-reading the same items' label events every poll

**Feature Branch**: `fabrik/issue-2673`
**Created**: 2026-12-13
**Status**: Specified
**Input**: User description: "## Problem

On the Fantasy daemon (dev build 28dc221, which includes #2664 and #2670), the Done-column archive scan (`settleArchiveDoneItems`, `engine/archive_done_settle.go`) makes about 99% of all label-time reads. It is about 38 `GET /repos/{o}/{r}/issues/{n}/events` reads per poll, on every poll, all with scope `label-time:archive-done`. In one hour: 2,965 reads, of which 2,926 came back as 304.

`archiveEligibleAt` is designed to read each Done item's `stage:Done:complete` applied time **once** and cache `applied + ArchiveAfter` as the `archive-eligible-at` cooldown entry. The 304s show it is re-reading the same unchanged event pages every poll, so the cache is never filled for these items. Since #2670 these reads are mostly unbilled. They are still wasted calls, they are bounded only by `maxArchiveLabelFetchesPerPoll` (20 per poll, and the measured rate is above that), and they show the archive decision is not being made for these items.

Unconfirmed hypotheses (Research must establish which, if either, holds):
1. `FetchLabelAppliedAt` returns zero for these items (the labelled event is not found: label applied before some history change, a renamed label, an event shape not matched, …). Zero is deliberately not cached, so the next poll reads again.
2. The `CooldownRecorded` write is dropped, or `store.Get` does not hold the Done item, so the cached value is never seen on the next poll.
3. Something else, for example the per-poll budget accounting, or two calls per item.

## Requirements

- R1: Find out why the archive scan re-reads the same items every poll, with evidence from Fantasy (item numbers, what `FetchLabelAppliedAt` returned, and the Store state for those items).
- R2: Each Done item's applied time is read at most once per daemon lifetime when it is found. When it cannot be found, the item is not re-read on every poll: back off (for example to `githubRecheckInterval()` or longer), and make the "not found" case visible (one log line per item per episode).
- R3: Archive decisions are unchanged: an item is archived only once `stage:<Done>:complete` has been applied for at least `ArchiveAfter`. An unknown time never archives (fail-open as today).
- R4: The fix is measurable: after it, `label-time:archive-done` requests per poll drop to near zero on a steady-state board.

## Scope

- In: `engine/archive_done_settle.go` and whatever the root cause turns out to be (Store, label-time reader).
- Out: moving reads to GraphQL (#2665), poll frequency (the sibling issue on early wakes).

## Acceptance

- The root cause is recorded in the ADR with the Fantasy evidence.
- A test reproduces the repeated reads and fails with the fix neutralised.
- A sim twin, if the cause can be modelled in `tests/sim`; otherwise the ADR says why.
- `docs/state-machine.md`'s archive section and CLAUDE.md are updated if behaviour changes."

## Background

Fabrik's Done-item archival (documented in `docs/state-machine.md` §6.12) archives a Done item once its `stage:Done:complete` label has been applied for at least `ArchiveAfter` (default one week). To avoid reading an item's label event history on every poll, the scan is meant to read the label-applied time once, cache the computed eligible-at time, and from then on compare against the cache with no network call. The documented design also treats an unknown applied time (the lookup returns "not found") as "retry next poll", and caps cache-miss reads at a per-poll budget.

On the Fantasy daemon this design is not working. The archive scan accounts for about 99% of all label-time reads: roughly 38 label-event reads per poll, every poll. In one hour that was 2,965 reads, of which 2,926 came back "not modified". The unchanged responses show the same items are being re-read with nothing new to learn. The measured rate also exceeds the documented 20-per-poll cap. Since #2670 most of these reads are unbilled, but they are still wasted requests, and they suggest the archive decision is never being reached for these items.

The cause is unknown. Three hypotheses are on the table, and Research must establish which holds:

1. The lookup returns "not found" for these items. By design that is not cached, so every poll retries it. The documented "retry next poll" behaviour would then be the defect for items whose time can never be found.
2. The cached eligible-at value is lost: the cache write is dropped, or the item is not held in the Store when the next poll looks for it.
3. Something else, such as the per-poll budget accounting, or more than one read per item.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Steady-state board makes no archive label reads (Priority: P1)

An operator runs a daemon on a board with many items in Done, all still inside their grace period. After the daemon has seen each Done item once, the archive scan stops reading label events for them.

**Why this priority**: This is the observed defect and the measurable outcome of the issue. The reads are about 99% of all label-time traffic.

**Independent Test**: Seed a board with N Done items whose completion label is recent. Poll repeatedly and count label-time requests under the archive scope. After the first poll that resolves each item, further polls make none.

**Acceptance Scenarios**:

1. **Given** a Done item whose completion-label applied time is found, **When** the archive scan runs on consecutive polls, **Then** that time is read at most once for the daemon's lifetime and later polls make no read for that item.
2. **Given** a steady-state board where every Done item has already been resolved, **When** a poll runs, **Then** the archive scope makes near-zero label-time requests.

---

### User Story 2 - Items whose applied time cannot be found back off and are visible (Priority: P1)

For a Done item whose label-applied time cannot be found, the scan does not retry on every poll. It backs off and tells the operator once.

**Why this priority**: Whichever hypothesis proves true, an item that never resolves must not generate a request on every poll indefinitely, and the operator needs to see which items are affected.

**Independent Test**: Make the label-time lookup return "not found" for an item. Poll many times. Count reads and log lines for that item.

**Acceptance Scenarios**:

1. **Given** an item whose applied time is not found, **When** consecutive polls run within the back-off interval, **Then** no further read is made for that item.
2. **Given** the same item, **When** the back-off interval has elapsed, **Then** the scan may read again, and the interval applies again on a further miss.
3. **Given** an item whose time is not found, **When** the scan first sees the miss, **Then** exactly one log line per item per episode records that the time was not found, and repeated misses within the episode log nothing more.
4. **Given** an item whose time was not found earlier, **When** a later read finds it, **Then** it is cached, the episode ends, and the item then follows the normal path.

---

### User Story 3 - Archive decisions are unchanged (Priority: P1)

Whatever is fixed, archival happens exactly when it did before: only after the completion label has been applied for at least `ArchiveAfter`.

**Why this priority**: Archival is terminal and visible to users. Archiving too early is worse than the wasted reads.

**Independent Test**: Run the existing archive scenarios (inside grace, past grace, unknown time) before and after the change and compare outcomes.

**Acceptance Scenarios**:

1. **Given** a Done item whose label was applied less than `ArchiveAfter` ago, **When** the scan runs, **Then** it is not archived.
2. **Given** a Done item whose label was applied at least `ArchiveAfter` ago and whose time is known, **When** the scan runs, **Then** it is archived.
3. **Given** a Done item whose applied time is unknown, **When** the scan runs, **Then** it is never archived on that basis, and backing off only delays any later archival.

---

### User Story 4 - The root cause is established and recorded (Priority: P2)

A maintainer reading the ADR can see why the scan re-read the same items, backed by evidence from the Fantasy daemon.

**Why this priority**: The fix targets a cause nobody has confirmed yet. Without evidence, the change could mask the problem rather than fix it.

**Independent Test**: The ADR names the root cause and cites Fantasy evidence: affected item numbers, what the lookup returned for them, and the Store state for those items.

**Acceptance Scenarios**:

1. **Given** the finished change, **When** the ADR is read, **Then** it names which hypothesis held, or the actual cause, with Fantasy item numbers, the lookup result and the Store state.
2. **Given** the finished change, **When** the ADR is read, **Then** it says whether the cause is modelled in the sim, or why it cannot be.

---

### Edge Cases

- The applied time is found, but the cached value is lost on daemon restart. One re-read per item after a restart is acceptable, and the per-poll budget still spreads it across polls.
- Every Done item has an unknown time, for example after a label rename. The scan must not issue reads for all of them on every poll.
- A Done item is held in the board listing but not in the Store, or is missing from it between polls. The scan must not re-read on every poll because of that.
- An item's applied time is found only after several misses. The back-off must not delay archival of items with a known time.
- The same item is evaluated twice in one poll, or a single evaluation makes more than one read. The per-poll accounting must count each real request.
- An item carries 30 or more labels, so the shallow listing truncates its labels and the completion label is not seen. This is a documented accepted residual and is unchanged here.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: The root cause of the archive scan's repeated label-event reads is identified, with evidence from the Fantasy daemon: the numbers of affected items, what the label-applied lookup returned for them, and the Store state for those items.
- **FR-002**: When a Done item's completion-label applied time is found, it is read at most once per daemon lifetime, and later polls make no label-event read for that item.
- **FR-003**: When a Done item's applied time cannot be found, the scan does not read it again on every poll. It backs off for a bounded interval of at least the engine's GitHub recheck interval before reading again.
- **FR-004**: A "not found" result for a Done item is logged once per item per episode. An episode ends when the time is later found, or when the item leaves the Done column or the board.
- **FR-005**: An item is archived only once `stage:<Done>:complete` has been applied for at least `ArchiveAfter`. An unknown applied time never causes archival.
- **FR-006**: The per-poll cap on archive label reads keeps working, and counts each real request.
- **FR-007**: A test reproduces the repeated reads on the unfixed behaviour and fails when the fix is neutralised.
- **FR-008**: If the cause can be modelled in the sim, a sim twin covers it. Otherwise the ADR states why not.
- **FR-009**: The root cause and the Fantasy evidence are recorded in an ADR for this issue.
- **FR-010**: `docs/state-machine.md`'s archive section (§6.12) and CLAUDE.md are updated if behaviour changes, and the docs bundle is regenerated in the same change.

### Key Entities

- **Done item**: A board item in the cleanup (Done) stage that carries `stage:<Done>:complete`. It is the unit the archive scan evaluates.
- **Eligible-at time**: The completion label's applied time plus `ArchiveAfter`. It is cached once known, and an item is archived when the clock passes it.
- **Not-found episode**: A run of consecutive polls in which an item's applied time cannot be found. It is logged once and rate-limited by back-off.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: On a steady-state board, requests in the archive label-time scope drop from about 38 per poll to near zero.
- **SC-002**: Over an hour on a board comparable to Fantasy's, archive-scope label-event requests fall from about 2,965 to a small number bounded by the number of items whose time was first resolved in that hour plus back-off retries for unresolved ones.
- **SC-003**: Every archival that occurs after the change would also have occurred under the previous behaviour, at the same or a later poll. Nothing is archived earlier than `ArchiveAfter` after the label was applied.
- **SC-004**: For an item whose time cannot be found, an operator sees exactly one log line per episode identifying the item.
- **SC-005**: With the fix neutralised, the reproducing test fails.

## Assumptions

- The back-off for an unfound time uses at least the engine's GitHub recheck interval. The exact value is chosen in Plan and is not tuned beyond "not every poll".
- "At most once per daemon lifetime" excludes the single re-read after a restart that the existing design already accepts, and excludes back-off retries for items whose time is not found.
- The root cause may be a defect in the Store or the label-time reader rather than in the archive scan itself. The fix goes wherever the cause is, within the scope below.
- The existing fail-open contract holds: an unknown applied time delays archival and never causes it.
- The Fantasy daemon is reachable by the maintainer, so the Fantasy evidence can be gathered during Research.

## Out of Scope *(optional)*

- Moving label-time reads to GraphQL (#2665).
- Poll frequency and early wakes (the sibling issue).
- Changing `ArchiveAfter`, the archive grace period, or what archival does.
- The accepted shallow-label truncation residual for items with 30 or more labels.
- Changing how other scans read label times.

## Source References *(optional)*

- `docs/state-machine.md` §6.12 (Done-Item Archival), including "Bounding the REST cost", "Bounding the restart burst" and "Fail-open on unknown timestamp".
- `engine/archive_done_settle.go` (`settleArchiveDoneItems`, `maybeArchiveDoneItem`, `maxArchiveLabelFetchesPerPoll`).
- #2664 (API usage accounting), #2670 (label-time read cost), #2665 (GraphQL label reads).
