# Feature Specification: Overseer promote/set_autonomy look up a not-yet-cached board item live

**Feature Branch**: `fabrik/issue-2644`
**Created**: 2026-12-01
**Status**: Specified
**Input**: User description: "## Problem

The overseer actions resolve their target only from the Store (`overseerActor.resolve`, `engine/overseer_actions.go`, `Store.Peek`). An item freshly added to the board in a parking column (Backlog) is not cached until the next poll, because parking-column items are not deep-fetched and their webhooks do not create a record. On an idle daemon that poll can be 20 or more minutes away. Until then, `fabrik_set_autonomy` and `fabrik_promote` answer `not_found: … is not an item this daemon manages`. The documented flow (add to Backlog, set autonomy, promote) fails, and the workaround (`gh` label and Status edits) bypasses the audit comment.

Mentioned for context: #2639 (do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — near it).

## Requirements

1. **Live lookup on a cache miss:** when `resolve` misses for `promote` or `set_autonomy`, the actor does one live lookup. This reads the issue (`FetchProjectItem`, open/closed, IsPR, labels) and its membership and Status on this daemon's board (`LookupIssueProjectItem` or an equivalent read keyed on the configured project). It fails closed: any read error refuses, naming the error.
2. **Seeding the Store:** if the issue is open, not a PR, and on the board in a column this daemon recognises, the result is applied to the Store with an authority time (the observed-at rule, ADR 2348, via the live-read helpers of ADR 2350), and the action proceeds through its normal guards and audit comment.
3. **Off-board items:** an issue not on the board is refused with a message that says so (\"not on the board\"), distinct from today's message.
4. **Read tools unchanged:** they stay cache-only. When their `not_found` text could be a not-yet-polled board item, it says so and gives the next poll's due time from the health mirror.
5. **Scans stay strict:** the live read lives in an `overseer_*.go` file, so the `localapi*.go` / `channel_*.go` scans keep forbidding GitHub reads.

## Scope

In scope: `promote` and `set_autonomy` (and `move_parked`, if it shares `resolve`). Out of scope: registering parked items from `projects_v2_item` webhooks.

## Acceptance

- A test adds an issue to Backlog with no poll in between; `fabrik_set_autonomy` then `fabrik_promote` both succeed, post their audit comments, and the item is dispatched on the woken poll.
- An off-board issue is refused with the new message.
- The test fails when the live lookup is neutralised.
- A sim twin covers it in `tests/sim`.
- `docs/state-machine.md` §7.15 is updated."

## Background

The overseer actions (`fabrik_promote`, `fabrik_set_autonomy`, `fabrik_move_parked` and the related actions of `docs/state-machine.md` §7.15) find their target item only in the daemon's in-memory item Store. An item newly added to the board in a parking column (such as Backlog) is not in the Store until the next poll: parking-column items are not deep-fetched, and their webhooks do not create a record. On an idle daemon the next poll can be 20 or more minutes away.

Until then, the actions answer `not_found: … is not an item this daemon manages`. This breaks the documented overseer flow of add to Backlog, set autonomy, promote. The only workaround is editing labels and Status by hand with `gh`, which bypasses the audit comment that every overseer action posts.

This issue was filed by the overseer itself and already carries `fabrik:cruise`; it hit the problem it describes. Mentioned for context: #2639.

Related decisions the feature builds on: the overseer actions are the only part of the local API that writes to GitHub, and the read tools (`fabrik_status`, `fabrik_board`, `fabrik_health`, `fabrik_situation`) are deliberately cache-only, enforced by static scans of `localapi*.go` and `channel_*.go`. Live reads are applied to the Store with an authority time under the observed-at ordering rule (ADR 2348) through the live-read helpers (ADR 2350).

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Set autonomy and promote a freshly added Backlog item (Priority: P1)

An overseer session adds a new issue to the board's Backlog column, then immediately sets its autonomy and promotes it into the pipeline, without waiting for a poll.

**Why this priority**: This is the documented flow and the reported failure. Without it the overseer must bypass the audit trail with manual `gh` edits.

**Independent Test**: In the sim, add an issue to Backlog with no poll in between. Call `set_autonomy`, then `promote`. Both succeed and post their audit comments, and the item is dispatched on the poll that the promote wakes.

**Acceptance Scenarios**:

1. **Given** an open, non-PR issue on the board in Backlog that the Store has never seen, **When** the overseer calls `set_autonomy`, **Then** the daemon reads the item live, seeds the Store, applies the autonomy label and posts the audit comment.
2. **Given** the same item, now cached, **When** the overseer calls `promote`, **Then** the existing guards run, the item moves out of Backlog, the audit comment is posted and the item is dispatched on the woken poll.
3. **Given** a not-yet-cached item, **When** `promote` is the first call, **Then** it also succeeds through the same live lookup.

---

### User Story 2 - An issue that is not on the board is refused clearly (Priority: P1)

An overseer targets an issue that exists in the repository but is not on this daemon's board, and is told so rather than getting the generic "not an item this daemon manages".

**Why this priority**: With a live lookup in place, "unknown to the cache" and "not on the board" become distinguishable. The overseer needs to know which one it is, since the remedy differs (add it to the board vs. wait for a poll).

**Independent Test**: Call `promote` and `set_autonomy` on an issue that is not on the board. Both are refused with a message containing "not on the board", distinct from the old message. Nothing is written to GitHub and nothing is seeded into the Store.

**Acceptance Scenarios**:

1. **Given** an open issue that is not a member of the daemon's board, **When** the overseer calls `set_autonomy` or `promote`, **Then** the action is refused with a message saying the issue is not on the board, and no label, Status, comment or Store write is made.

---

### User Story 3 - The live lookup fails closed (Priority: P1)

If the live lookup cannot be completed, the action does not guess.

**Why this priority**: The overseer actions write to GitHub and have no pause-lifting or free-form tool; acting on a doubtful read is the unsafe direction.

**Independent Test**: Inject a failure into the live item read and into the membership read. The action is refused with a message naming the error, and nothing is written.

**Acceptance Scenarios**:

1. **Given** a cache miss, **When** the issue read or the board membership read returns an error, **Then** the action is refused, naming the error, and nothing is written or seeded.
2. **Given** a cache miss, **When** the live read shows the issue is closed or is a pull request, **Then** the action is refused as it would be for a cached closed item or PR, and nothing is seeded as a managed item.
3. **Given** a cache miss, **When** the item is on the board in a column the daemon does not recognise, **Then** the action is refused and nothing is seeded.

---

### User Story 4 - Read tools explain a not-yet-polled item (Priority: P2)

An overseer asking `fabrik_status` for an item that was just added to the board gets an answer that explains why it is not found and when to look again.

**Why this priority**: The read tools stay cache-only, so they will still miss a new item. A message that says "may not have been polled yet; next poll due at T" turns a dead end into a wait.

**Independent Test**: Call a read tool on an uncached issue with the health mirror reporting a next-poll due time. The `not_found` text says the item may not have been polled yet and gives that time. No GitHub call is made.

**Acceptance Scenarios**:

1. **Given** an issue the cache has never seen, **When** a read tool is called, **Then** it answers `not_found`, says the item may be a board item not yet polled, and includes the next poll's due time from the health mirror.
2. **Given** the health mirror has no known next-poll time, **When** a read tool answers `not_found`, **Then** the message still says the item may not have been polled yet and omits the time rather than inventing one.

---

### Edge Cases

- Cache hit: behaviour is unchanged. No live read is made for an item the Store already holds.
- The live read finds the item on the board but with an empty Status. The item is treated as not recognised; the action is refused and nothing is seeded.
- The webhook or a poll seeds the item between the cache miss and the seeding write. The Store's observed-at ordering means a newer record is never overwritten by the live read.
- The same item is looked up twice in quick succession. The second call hits the cache, since the first seeded the Store.
- The issue number is in a repository this daemon does not serve. It is refused as not on the board (or as unreadable), never seeded.
- A pull request number is given. It is refused as a pull request, as today.
- The overseer socket is unauthenticated and advisory; a live lookup adds no new authority, since the guards that follow are the same ones a cached item goes through.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: When the overseer target resolution misses the Store for `promote` or `set_autonomy`, the daemon performs one live lookup of the issue, reading whether it is open or closed, whether it is a pull request, its labels, and its membership and Status on this daemon's configured board.
- **FR-002**: The live lookup fails closed: any read error refuses the action with a message naming the error, and writes nothing to GitHub or to the Store.
- **FR-003**: When the live lookup finds an open, non-PR issue on the board in a column the daemon recognises, the result is applied to the Store with an authority time under the observed-at rule (ADR 2348), through the live-read helpers (ADR 2350), and the action then proceeds through its normal guards and posts its normal audit comment.
- **FR-004**: When the live lookup finds the issue is not on the board, the action is refused with a message that says the issue is not on the board, distinct from the existing "is not an item this daemon manages" text, and nothing is written or seeded.
- **FR-005**: A live-looked-up item that is closed, is a pull request, or sits in a column the daemon does not recognise is refused as the corresponding cached item would be, and is not seeded as a managed item.
- **FR-006**: The live lookup applies to `promote` and `set_autonomy`, and to `move_parked` if it shares the same target resolution. A cache hit never triggers a live read.
- **FR-007**: The read tools (`fabrik_status`, `fabrik_board`, `fabrik_health`, `fabrik_situation`) remain cache-only and make no GitHub call. When one answers `not_found` for an issue that could be a board item not yet polled, the text says so and includes the next poll's due time taken from the health mirror, or omits the time when it is unknown.
- **FR-008**: The live read lives in an `overseer_*.go` file, so the existing static scans over `localapi*.go` and `channel_*.go` continue to forbid GitHub reads there, unweakened.
- **FR-009**: After a successful live lookup and seeding, `set_autonomy` followed by `promote` on a never-polled Backlog item both succeed, each posts its audit comment, and the item is dispatched on the poll the promote wakes.
- **FR-010**: Tests cover the flow in `tests/sim` (a sim twin) and at unit level, including the off-board refusal, the read-error refusal, the closed/PR/unrecognised-column refusals, and a neutralisation seam that disables the live lookup so the tests demonstrably fail without it.
- **FR-011**: `docs/state-machine.md` §7.15 is updated to describe the live lookup, its fail-closed behaviour, the new refusal and the read tools' revised `not_found` text, and `docs/llms-full.txt` is regenerated in the same change.

### Key Entities

- **Overseer target**: the resolved, guarded item an overseer action operates on (state snapshot, reference, minimal item for the write helpers).
- **Board membership record**: the issue's project item ID and Status on the daemon's configured board, read live on a cache miss.
- **Health mirror**: the daemon's in-memory record of poll timing, source of the next-poll due time shown in read-tool `not_found` text.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: An issue added to Backlog and acted on immediately (no poll in between) completes `set_autonomy` then `promote` successfully, with both audit comments posted, in a sim test.
- **SC-002**: An issue that is not on the board is refused with the "not on the board" message in 100% of attempts, with zero GitHub writes.
- **SC-003**: The new tests fail when the live lookup is neutralised and pass when it is enabled.
- **SC-004**: A read tool called on a never-polled issue makes zero GitHub calls and its `not_found` text names the next poll's due time when known.
- **SC-005**: The existing read-path scans (`TestLocalAPISourceDoesNotReachGitHub`, the channel scan) pass unchanged.

## Assumptions

- Only `promote`, `set_autonomy` and (if it shares the resolution) `move_parked` get the live lookup. `revalidate`, `advance` and `set_blocked_by` act on items that are already in the pipeline and therefore cached, so they keep the strict cache-only resolution and the existing `not_found` message.
- "A column this daemon recognises" means a column matching a configured stage, a holding stage or an unmanaged parking stage, the same set the daemon uses for managed items.
- One live lookup per cache miss is enough; no retry loop is added, and a transient failure simply refuses and the overseer calls again.
- The audit comment, autonomy and promote semantics are unchanged; only how the target is found changes.
- The next-poll due time is already available from the health mirror; if it is not known the message omits it.

## Out of Scope *(optional)*

- Registering parked items from `projects_v2_item` webhooks, or any change to how parking-column items are cached by polls.
- Making the read tools perform live reads.
- Live lookup for `revalidate`, `advance` and `set_blocked_by`.
- Any new overseer tool, pause-lifting action or free-form comment surface.

## Source References *(optional)*

- `docs/state-machine.md` §7.15 (overseer actions), §7.23 (live reads, ADR 2350)
- ADR 2348 (observed-at ordering), ADR 2350 (live reads applied to the Store), ADR 1966-c (overseer actions)
- Issue #2639, mentioned for context only
