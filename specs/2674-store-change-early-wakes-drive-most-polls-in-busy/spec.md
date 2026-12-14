# Feature Specification: Attribute and reduce no-op store-change early wakes of the poll loop

**Feature Branch**: `fabrik/issue-2674`
**Created**: 2026-12-13
**Status**: Specified
**Input**: User description: "## Problem

With #2664's accounting on the Fantasy daemon (dev build 28dc221), busy hours are driven by early wakes, not by the configured poll cadence:

- In one busy hour: 79 polls, 68 of them from wake. `wakes_requested`: `store-change/other` 158, `store-change/engine` 43. `wake_polls`: `store-change/other` 67, `store-change/engine` 20.
- In quiet hours: 5–9 polls, 0–1 from wake.

Each poll makes a fixed set of reads (probe, `FetchProjectUpdatedAt`, the Layer 2 status sweep, check-runs/check-suites/pulls for open PRs, and the label-time reads), so poll count is now what sets API cost. After #2670 billed REST is well within budget (about 855 billed in that hour), so this is efficiency, not an outage. But it is also the case that preceded the earlier REST exhaustion: 105 polls in an hour, 96 from wake.

`store-change/other` is the catch-all bucket for Store changes whose origin is neither webhook nor engine. It is unknown which Store changes produce it, and whether the resulting polls do any work.

## Requirements

- R1: Attribute `store-change/other` wakes to the change that caused them: the `itemstate` mutation type or `Change` origin/path (probe, reconcile, deep fetch, live read, status refresh, …). Expose it in `fabrik_health.api_usage.polls` and the hourly `[api-usage]` line, like the existing reasons.
- R2: Using that data from a real daemon (Fantasy or the dev daemon), identify the wakes whose polls do no work: no dispatch, no gate decision, no write. Stop those changes from requesting a wake, or coalesce them, without delaying any change the engine must act on.
- R3: No change the engine acts on is delayed by more than one configured poll interval compared with today. The ADR lists every wake source with whether it is kept, coalesced or dropped, and why.
- R4: Measured result: on Fantasy, polls per busy hour drop substantially (target: wake polls no more than about 2× the cadence polls) with no increase in stage latency.

## Scope

- In: wake attribution (`requestWake`, `newWakeChObserver`, `wakeChFlags`), and the specific sources the data identifies.
- Out: the archive-scan re-reads (sibling issue), moving reads to GraphQL (#2665), changing `poll:` defaults.

## Acceptance

- Each wake change has a test that fails with the change neutralised.
- A sim twin shows a no-op Store change requests no poll while a real one still does.
- ADR, `docs/state-machine.md` (idle backoff / wake sections) and CLAUDE.md are updated."

## Background

Since the per-endpoint API usage accounting (#2664) landed, the daemon reports how many polls were started by an early wake versus the configured cadence. On the Fantasy daemon (dev build 28dc221) busy hours are dominated by wakes: one hour had 79 polls, 68 of them from wake (`store-change/other`: 158 wakes requested, 67 polls; `store-change/engine`: 43 requested, 20 polls), while quiet hours had 5–9 polls with 0–1 from wake. An earlier hour, which preceded a REST budget exhaustion, had 105 polls with 96 from wake.

Every poll performs a fixed set of reads (board probe, project-updated-at check, the status sweep, check-runs/check-suites/pulls for open PRs, label-time reads), so the number of polls is now the main driver of API cost. After #2670, billed REST use in the worst observed hour (about 855) is within budget, so this is an efficiency problem rather than an outage, but the same pattern previously preceded budget exhaustion.

The largest bucket, `store-change/other`, is a catch-all for item-state changes that were neither delivered by a webhook nor written by the engine itself. Today there is no way to tell which kinds of change fill it, nor whether the polls they trigger do any useful work (dispatch an item, make a gate decision, or write to GitHub). Until that is known, wakes cannot be safely reduced.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - See what causes each early wake (Priority: P1)

An operator looking at the daemon's health data or the hourly `[api-usage]` log line wants to know which kind of item-state change woke the poll loop, instead of seeing a single opaque `store-change/other` bucket.

**Why this priority**: Without attribution there is no evidence on which wakes are no-ops; every later change depends on it, and it is useful on its own.

**Independent Test**: Run the daemon (or a sim) through a scenario that produces several different kinds of non-webhook, non-engine item-state change, then read the poll/wake figures from the health data and the hourly log line and confirm each kind is counted under its own reason.

**Acceptance Scenarios**:

1. **Given** an item-state change that is neither a webhook delivery nor an engine write, **When** it requests a wake, **Then** the wake is counted under a reason that names the kind of change (for example probe, reconcile, deep fetch, live read, status refresh), not under a generic `other`.
2. **Given** wakes of several attributed reasons in one hour, **When** the operator reads `fabrik_health.api_usage` and the `[api-usage]` line, **Then** requested wakes and polls started from wake are both shown per reason, in the same form as the existing reasons.
3. **Given** a change kind with no specific attribution, **When** it requests a wake, **Then** it is still counted (under an explicit residual reason) and total wake counts are unchanged by the new attribution.

---

### User Story 2 - Item-state changes that need no action do not start a poll (Priority: P1)

The operator wants busy hours not to be dominated by polls that find nothing to do. Changes whose resulting poll dispatches nothing, makes no gate decision and writes nothing should no longer request an early wake (or should be coalesced into the next poll that is due anyway), while changes the engine must act on still wake it as promptly as today.

**Why this priority**: This is the cost reduction the issue exists for.

**Independent Test**: In the sim, apply one no-op item-state change and one change the engine must act on; verify the first causes no early poll and the second still does.

**Acceptance Scenarios**:

1. **Given** an item-state change identified from real-daemon data as producing a no-op poll, **When** it is applied, **Then** it requests no early wake (or is coalesced with the next scheduled poll).
2. **Given** a change the engine must act on (for example a column move, a label that gates dispatch, a new human comment, a worker exit), **When** it is applied, **Then** the poll starts early, no later than one configured poll interval after the same change would have been acted on today.
3. **Given** any individual wake reduction is disabled in a test, **When** the corresponding no-op change is applied, **Then** the early poll reappears and the test for that reduction fails.

---

### User Story 3 - Every wake source is accounted for and the result is measured (Priority: P2)

A maintainer wants a written record of every source that can wake the poll loop, stating whether it is kept, coalesced or dropped and why, and evidence that the reduction worked on a real busy daemon without slowing stages.

**Why this priority**: Guards against silently delaying a change the engine needs, and documents the decision for future wake sources.

**Independent Test**: Read the decision record and the engine documentation: each wake source appears with a disposition and rationale; compare an hour of busy-daemon accounting before and after.

**Acceptance Scenarios**:

1. **Given** the finished change, **When** the maintainer reads the decision record, **Then** every wake source is listed with kept / coalesced / dropped and a reason.
2. **Given** a busy hour on the Fantasy daemon after the change, **When** polls are compared with the cadence-driven polls, **Then** polls started from wake are no more than about twice the cadence-driven polls.
3. **Given** the same comparison, **When** stage latency is compared with the pre-change baseline, **Then** it has not increased.

---

### Edge Cases

- A change whose poll is a no-op in general but is the last signal before a long idle interval (the engine must not sit on it longer than one poll interval).
- A burst of many no-op changes in a short time: they must not accumulate into a delayed action on a change that does matter in the same burst.
- A single change that is both a no-op for dispatch and the trigger for a gate or timer decision (for example a CI or review timer coming due); it must still be acted on in time.
- Headless/no-TUI runs, where the wake channel may be absent: attribution and reductions must behave identically wherever wake requests are counted.
- A change kind that appears in real data but never in the sim, or vice versa: the residual reason keeps it visible rather than hiding it.
- Restart: counters are in memory only, so attribution starts fresh after restart; no behaviour may depend on them.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: Each early wake that is currently counted as `store-change/other` MUST be counted under a reason identifying the kind of item-state change (its mutation type or origin/path, such as probe, reconcile, deep fetch, live read, status refresh) that caused it.
- **FR-002**: The per-reason counts of wakes requested and polls started from wake MUST be exposed in the daemon's health data (`fabrik_health.api_usage.polls`) and the hourly `[api-usage]` log line, in the same form as the existing reasons.
- **FR-003**: Attribution MUST NOT change which changes wake the engine, and MUST NOT add GitHub calls; total wake and poll counts with attribution only are identical to today.
- **FR-004**: The set of wakes to reduce MUST be chosen from measurements taken from a real daemon (Fantasy or the dev daemon): only changes whose resulting polls performed no dispatch, no gate decision and no write are candidates. The measurements are recorded in the decision record.
- **FR-005**: For each identified no-op change source, the engine MUST either stop it from requesting an early wake or coalesce it into the next poll that is due, without any other behaviour change.
- **FR-006**: No change the engine acts on MUST be acted on later than one configured poll interval after the time it would have been acted on before this change.
- **FR-007**: Each wake reduction MUST be independently neutralisable for testing, and each MUST have a test that fails when that reduction is neutralised.
- **FR-008**: A sim twin MUST show that a no-op item-state change requests no poll while a change the engine must act on still does.
- **FR-009**: The decision record MUST list every wake source (including webhook, engine, worker lifecycle, store-change reasons and any timer or health wakes) with whether it is kept, coalesced or dropped, and why.
- **FR-010**: The decision record, the engine state-machine documentation (idle backoff and wake sections), the generated documentation bundle if those pages change, and the project guide MUST be updated to describe the new attribution reasons and the dispositions.

### Key Entities

- **Wake request**: a request for the poll loop to start early, carrying a reason; counted when requested and when it results in a poll.
- **Wake reason**: the label under which a wake is counted (existing reasons plus the new per-change-kind attribution).
- **Item-state change**: a mutation of the in-memory item state, with a type and an origin (webhook, engine write, probe, reconcile, deep fetch, live read, status refresh, …).

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: On a daemon running the change, no wake is counted under a generic unattributed reason except an explicitly named residual one, and that residual is a small minority of wakes in a busy hour.
- **SC-002**: In a busy hour on the Fantasy daemon, polls started from wake are no more than about 2× the cadence-driven polls (baseline: 68 wake-started versus 11 cadence-driven in one hour).
- **SC-003**: Stage latency (time from an item becoming actionable to the engine acting on it) on the Fantasy daemon does not increase compared with the pre-change baseline, and no acted-on change is delayed by more than one configured poll interval.
- **SC-004**: Every wake reduction has a test that fails when the reduction is neutralised, and the sim twin demonstrates no poll for a no-op change and a poll for an actionable one.
- **SC-005**: A maintainer can find, in one document, the disposition and rationale of every wake source.

## Assumptions

- Attribution reuses the existing wake-reason counters and their exposure paths, adding finer reasons rather than a new reporting surface.
- "Does no work" means the poll that followed dispatched nothing, made no gate decision and wrote nothing to GitHub; the measurement may use the dev daemon if Fantasy data is unavailable, and the data used is recorded in the decision record.
- "One configured poll interval" means the interval configured for the daemon at the time, not the shortened early-wake interval.
- Quiet-hour behaviour (5–9 polls, 0–1 from wake) is acceptable and need not improve.
- Reductions that cannot be shown safe from the data are left as they are (kept) and documented, rather than guessed.

## Out of Scope *(optional)*

- Re-reads performed by the archive scan (tracked in a sibling issue).
- Moving reads to GraphQL (#2665).
- Changing the `poll:` defaults or the configured cadence.
- Changing the per-poll set of reads themselves.

## Source References *(optional)*

- #2664 (API usage accounting), #2670 (label-time read cost), #2665 (GraphQL reads)
- `docs/state-machine.md` — wake and idle-backoff sections (`wakeChFlags`, probe-origin writes never wake)
