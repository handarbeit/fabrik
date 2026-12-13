# Feature Specification: Cut the REST cost of label-time reads — stop on a short page, reuse unchanged answers, attribute the callers

**Feature Branch**: `fabrik/issue-2670`
**Created**: 2026-12-11
**Status**: Specified
**Input**: User description (verbatim from the original issue):

> ## Problem
>
> The per-endpoint accounting from #2664, running on the Fantasy daemon (shadoworg, GitHub App installation, Team plan, 5,000 REST/hour) as `dev(377e26d)` for 24 hours, shows that one endpoint dominates the REST budget:
>
> - `GET /repos/{o}/{r}/issues/{n}/events` is **75–100% of REST requests in every hour**, all `200` (no `304`), so every one is billed.
> - It is a near-constant **~55–61 requests per poll**, busy or quiet: 11 polls → 671 requests; 17 polls → 918 requests; 105 polls (96 from wake) → 5,616 of 7,679 REST (over the 5,000 budget). Everything else together is ~50–2,000/hour.
> - The calls come from `FetchLabelAppliedAt` / `FetchLabelRemovedAt` (`github/labels.go`, `fetchLatestLabelEvent`).
>
> Two causes:
>
> 1. **Every read fetches a trailing empty page.** `fetchLatestLabelEvent` stops only on an empty page, so an issue with fewer than 100 events (all Fantasy open items but one) costs 2 requests per read, and one with 100–199 costs 3.
> 2. **The same answers are re-read every poll.** About 25 label-time reads per poll across ~a dozen labelled items (paused + `fabrik:awaiting-ci` items such as fantasy#2414/#2417; Validate-settled items such as #2411/#2415/#2416), with no memory between polls. The engine's record-on-write cache (`Engine.labelAppliedAt`, `ItemState.LabelAppliedAt`) covers only labels this process wrote, and several callers deliberately read live (e.g. the #2059 CI backstop's `fabrik:paused` removal time, `resumeAuthorised`'s pause anchor, #1813).
>
> The accounting cannot say *which* callers: 98% of REST lands in the `unattributed` scope, because the per-poll settle scans that make these reads take no ctx.
>
> ## Requirements
>
> **R1 — Stop on a short page.** `fetchLatestLabelEvent` stops after a page with fewer than `restPageSize` events. Same answer, one fewer request per read. Fail-open bounds (`restMaxPages`) unchanged.
>
> **R2 — Do not re-read an unchanged event history.** A label-time answer for (repo, issue, label, kind) may be reused only while it is provably still current. Specify must choose the invalidation evidence and justify it, for example:
> - a conditional request (ETag / `If-None-Match`) on the events pages, so an unchanged history costs a free `304`; or
> - an answer keyed to evidence that changes whenever an event is added (e.g. GitHub's issue `updated_at`, or a label webhook delivery for that issue), with the live read repeated when the evidence moved or is unknown.
>
> Constraints:
> - **Every answer the engine acts on must be at least as fresh as today's for the decisions that read live on purpose** — the pause anchor (`resumeAuthorised`, ADR-1813), the CI backstop anchor (ADR-2059), clean-stop resume (ADR-2486), lock-orphan grace (ADR-2550), review-wait anchor (ADR-2467), decision anchors (ADR-2120). Research must list every caller, what it decides, and whether R2 changes the age of what it reads. A cached answer must never be used where an event could have been added since without the evidence moving.
> - An unreadable or ambiguous evidence value means re-read live (fail toward today's behaviour).
> - In memory only is acceptable; a restart re-reads.
>
> **R3 — Attribute the callers.** The per-poll scans that make label-time reads stamp a usage scope (`scopedClientNamed`/`pollStepCtx`, #2664), so `fabrik_health.api_usage` shows which scan spends the reads. The `unattributed` share of `issues/{n}/events` should drop to a small residual.
>
> **R4 — Select GraphQL cost.** Where a query can select `rateLimit { cost }` without changing what it returns, select it so the accounting reports GraphQL points instead of `unknown` for the daemon's per-poll queries (`probeProjectBoardOnce`, `fetchProjectBoardOnce`, `FetchItemDetails`, `FetchProjectUpdatedAt`, `FetchProjectItemStatus*`). Wire-contract fixtures updated.
>
> ## Scope
>
> - No change to any gate's decision, threshold or fail direction.
> - No move of reads to GraphQL (that is #2665, still gated on data).
> - Poll cadence and early wakes are out of scope (a separate issue if the post-fix data shows they still dominate).
>
> ## Acceptance
>
> - Unit test: a history of N < 100 events costs exactly 1 request per read (non-vacuous: fails with R1 neutralised).
> - A repeated read of an unchanged history costs no billed REST request (a `304` or no request), proven by a test that fails with R2 neutralised; a history that gained an event is re-read and returns the new time.
> - Per-caller audit table in the ADR (caller → decision → freshness before/after).
> - Sim twin where a label event added between two polls is seen by the deciding gate on the next poll exactly as today.
> - Measured on a real daemon after merge: `issues/{n}/events` requests per poll down by at least half, with the remainder attributed to named scans.

## Background

The per-endpoint API usage accounting shipped in #2664 was run for 24 hours on a production daemon (a GitHub App installation on a Team plan, 5,000 REST requests/hour). It showed that a single endpoint, the per-issue events listing, accounts for 75–100% of all REST requests in every hour. Every one of those requests returns `200`, so every one is billed. The count is a near-constant ~55–61 requests per poll whether the board is busy or quiet, and in a busy hour it pushed the daemon past its budget (5,616 of 7,679 REST requests in one hour, against a 5,000 limit). Everything else together costs roughly 50–2,000 requests/hour.

The calls come from the label-time reads that tell the engine *when* a label was last applied or removed. Many timeouts, anchors and resume decisions hang on those times. Two avoidable costs stack up:

1. **A wasted trailing request on every read.** The read pages through an issue's events and stops only when it receives an empty page. An issue with fewer than 100 events therefore costs 2 requests per read instead of 1, and one with 100–199 events costs 3 instead of 2.
2. **No memory between polls.** About 25 label-time reads happen per poll across about a dozen labelled items (paused items, items awaiting CI, items settled at Validate). The same unchanged histories are fetched in full every poll. The engine's existing record-on-write cache only covers labels this process itself wrote. Several decisions deliberately read the live event log, so their freshness must not regress: a paused item's resume anchor, the CI-backstop anchor that depends on when a pause was removed, and similar.

The accounting also cannot say *which* scan makes these reads: about 98% of the REST traffic is in the `unattributed` scope, because the per-poll settle scans that issue them carry no usage scope. The same accounting reports GraphQL cost as `unknown` for the daemon's main per-poll queries, so the GraphQL side of the budget cannot be read either.

Findings from a light consistency check against the repository:

- The REST client already has an **opt-in conditional-request mechanism** (ETag / `If-None-Match`, per-client bounded cache, #1952). GitHub does not bill a `304 Not Modified`. It is disabled for engine clients today and is used by Pruefer. The events reads do not go through it.
- The known callers of the label-time reads are spread over the CI gate, the auto-merge budget, the review wait and bot re-prompt anchors, the pause/resume anchors, the CI-backstop resume anchor, clean-stop resume, lock-orphan reclaim, the Claude usage-limit label sweep, decision anchors, archive-Done settle, worker-liveness legacy labels and label repair. Research is to enumerate them exhaustively. The list is a starting point, not a finished audit.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A label-time read costs only the pages it needs (Priority: P1)

An operator running a daemon on a rate-limited installation wants each label-time read to spend as few billed requests as the issue's event history requires, with no change in the answer.

**Why this priority**: It is the cheapest change and removes about half of the dominant cost with no new state and no freshness risk.

**Independent Test**: Against a stubbed events endpoint, read a label time from a history of fewer than a full page and count requests.

**Acceptance Scenarios**:

1. **Given** an issue with fewer than one full page of events, **When** a label-applied or label-removed time is read, **Then** exactly one request is made and the returned time is the same as before.
2. **Given** an issue with exactly one full page of events, **When** the time is read, **Then** a second request is made (the page was full, so more may follow) and the answer is the newest matching event across both pages.
3. **Given** a history that is never short and never empty, **When** the read runs, **Then** it still stops at the existing page bound and returns the newest value seen, as today.

---

### User Story 2 - An unchanged event history is not billed twice (Priority: P1)

An operator wants the daemon to stop paying for the same unchanged event histories every poll, without any decision acting on an answer that is staler than today's.

**Why this priority**: Together with Story 1 this is what brings the daemon back under budget. Its risk is freshness, so it has the strictest acceptance.

**Independent Test**: Read the same history twice against a server that supports validators and count billed requests. Then add an event between reads and confirm the new time is returned.

**Acceptance Scenarios**:

1. **Given** a label-time read just completed for an issue, **When** the same read (same or a different label or kind on the same issue) is repeated and the history has not changed, **Then** no billed REST request is made (a `304` or no request).
2. **Given** a cached history, **When** an event is added (for example the pause label is removed) and the read repeats, **Then** the read observes the change and returns the new time. A cached answer is never returned once an event has been added.
3. **Given** the server returns no validator, or returns something the engine cannot interpret, **When** a read repeats, **Then** it is a full live read exactly as today.
4. **Given** the daemon restarts, **When** the first read for an issue happens, **Then** it is a live read (no persisted answers).

---

### User Story 3 - Decisions that read live on purpose are unchanged (Priority: P1)

A maintainer wants proof that no gate acts on an older answer than it does today.

**Why this priority**: The label times anchor timeouts and resume decisions. A silently stale answer could skip a pause, miss a resume or fire a timeout early or late.

**Independent Test**: A sim scenario adds a label event between two polls and asserts the deciding gate sees it on the next poll exactly as it does today. The per-caller audit table is reviewed alongside.

**Acceptance Scenarios**:

1. **Given** a paused item whose pause anchor was read last poll, **When** a human removes and re-applies the pause label before the next poll, **Then** the next poll decides on the new anchor (as today).
2. **Given** any caller listed in the audit, **When** the freshness it requires is compared before and after this change, **Then** the table records "same" for every row, or the row is justified explicitly.

---

### User Story 4 - The operator can see which scan spends the reads (Priority: P2)

An operator reading `fabrik_health.api_usage` wants the label-time reads attributed to the scan that made them, so that future budget work targets the right place.

**Why this priority**: It is needed to measure the effect of Stories 1–2 and to decide whether more work is warranted, but it changes no behaviour.

**Independent Test**: Run the per-poll scans against a recording client and assert each label-time read carries its scan's scope.

**Acceptance Scenarios**:

1. **Given** a poll that runs the settle scans which read label times, **When** `fabrik_health.api_usage` is read, **Then** the `issues/{n}/events` requests are split over named scans, and the `unattributed` share is a small residual.
2. **Given** a new engine read of label times added in a covered scan without a scope, **When** the existing attribution guard test runs, **Then** it fails.

---

### User Story 5 - GraphQL cost is reported, not `unknown` (Priority: P3)

An operator wants the accounting to report GraphQL points for the daemon's per-poll queries.

**Why this priority**: Useful for the next budget decision, but independent of the REST fix.

**Independent Test**: Run each named query against a fixture and confirm the cost is captured and the returned data is unchanged.

**Acceptance Scenarios**:

1. **Given** each per-poll GraphQL query, **When** it runs, **Then** the accounting records its `rateLimit.cost` instead of `unknown`.
2. **Given** the selection is added, **When** the query results are compared with before, **Then** they are identical.

---

### Edge Cases

- A history of 0 events: one request, zero time, no error.
- A history of exactly 100 events (one full page, second page empty): two requests live; the second is free when unchanged.
- An issue whose last page gained an event while earlier full pages did not change: only the last page must be re-fetched.
- An event that lands on a new, previously nonexistent page: the previous last page was short, so the new content is detected on revalidation.
- Several labels or kinds read on the same issue within one poll share the same fetched pages. The reuse is per issue history, not per (label, kind) answer.
- An issue that was transferred, deleted or became unreadable (404/403): the error propagates as today; nothing is cached from an error.
- GitHub returns a `200` with no validator: treated as uncacheable; every read is live.
- The cache grows without bound on a board with many issues: it must be bounded, with eviction meaning a live read.
- A credential or identity change (for example App token rotation or a switch of installation): cached validators must not survive it, or must remain valid under it; prove which.
- The history changes during a read (event added between page 1 and page 2): the result must be one the live algorithm could also have produced.
- Same-second events: reuse must never depend on timestamp resolution.
- GHES hosts and PAT mode behave the same way as github.com.
- `fetchLatestLabelEvent` hits the existing `restMaxPages` bound: unchanged fail-open behaviour.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: A label-time read (applied or removed) stops paging as soon as a page holds fewer events than the page size. A full page still triggers a further request. The existing page bound and its fail-open behaviour are unchanged, and the returned time is identical to today's for every history.
- **FR-002**: An unchanged event history is not billed again. A repeat read of an issue's event history costs no billed REST request when, and only when, it can be proven that no event has been added since the data was read.
- **FR-003**: The evidence for FR-002 is GitHub's own response validator (ETag with `If-None-Match`) on each events page, applied only to the label-event reads of the engine's client. It is chosen over keying reuse to the issue's `updated_at` or to label webhooks because the validator moves whenever the page content changes. It does not depend on webhook delivery (absent in poll-only mode), is unaffected by the engine's own writes, and is not subject to the one-second timestamp ties documented for `updated_at`. If research shows the events endpoint does not honour validators reliably, FR-002 falls back to live reads, never to an unproven reuse.
- **FR-004**: Every decision that reads label times live today must receive an answer at least as fresh as today's. The decisions are: the pause/resume anchor (ADR-1813), the CI-backstop anchor (ADR-2059), clean-stop resume (ADR-2486), lock-orphan grace (ADR-2550), the review-wait anchor (ADR-2467) and the decision anchors (ADR-2120). The same holds for every other caller found by the audit.
- **FR-005**: Any validator that is missing, unreadable, ambiguous, or from a previous identity or generation results in a full live read, as today.
- **FR-006**: Reuse state is held in memory only and is bounded in size. A restart performs live reads. No decision state is persisted by this change.
- **FR-007**: Every per-poll scan that makes label-time reads stamps a usage scope on those reads (the existing scoped-client mechanism of #2664), so `fabrik_health.api_usage` attributes `issues/{n}/events` to named scans. The existing guard that forbids unscoped raw-client calls in covered scans is extended to the scans touched.
- **FR-008**: Each of the daemon's per-poll GraphQL queries (board probe, shallow board fetch, item details, project updated-at, project item status reads) selects `rateLimit { cost }` where doing so does not change what the query returns, so the accounting reports GraphQL points instead of `unknown`. A query that cannot take the selection harmlessly is left unchanged and listed with the reason.
- **FR-009**: The recorded wire-contract fixtures and schema validation are updated for the changed GraphQL selections and the new request shapes.
- **FR-010**: No gate's decision, threshold, timeout or fail direction changes. The only observable differences are fewer billed requests and richer accounting.
- **FR-011**: The ADR for this change contains a per-caller audit table: caller, what it decides, whether it reads live on purpose, and its freshness before and after.
- **FR-012**: A unit test proves FR-001 (a history of N < 100 events costs exactly one request per read) and fails when FR-001 is neutralised. A test proves FR-002 (a repeat read of an unchanged history costs no billed request; a history that gained an event returns the new time) and fails when the reuse is neutralised.
- **FR-013**: A sim twin proves that a label event added between two polls is seen by the deciding gate on the next poll exactly as it is without the change.

### Key Entities *(if applicable)*

- **Label-time read**: a request for the newest applied or removed time of one label on one issue, derived from that issue's event history.
- **Event history page**: one page of an issue's events, with its response validator, reusable only while the validator proves it unchanged.
- **Usage scope**: the label the accounting attaches to a request to say which scan made it.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A label-time read of an issue with fewer than one page of events costs exactly one request (down from two).
- **SC-002**: A repeated read of an unchanged history costs zero billed REST requests.
- **SC-003**: Measured on a real daemon after merge, `issues/{n}/events` requests per poll fall by at least half relative to the ~55–61 per poll baseline, and the rest are attributed to named scans.
- **SC-004**: The `unattributed` share of `issues/{n}/events` requests in `fabrik_health.api_usage` is a small residual (target: under 10%).
- **SC-005**: `fabrik_health.api_usage` reports GraphQL points rather than `unknown` for each of the per-poll queries named in FR-008.
- **SC-006**: Every row of the audit table shows "same" freshness, or an explicitly justified difference, and the full sim suite passes with no gate decision changed.

## Assumptions

- GitHub does not bill a `304 Not Modified`, and the events listing returns a usable ETag per page. This is a documented property of conditional requests; research must confirm that the events endpoint specifically behaves this way (including any caching or polling-interval header that could delay a visible change) before the plan relies on it.
- The existing conditional-request machinery can serve this case. Its current opt-in, per-client cache and eviction behaviour are adequate or can be adjusted without changing other reads.
- The events endpoint lists events oldest to newest, so a new event changes only the last page. Page revalidation therefore costs nothing for unchanged earlier pages.
- A reuse that is correct per page is correct for the derived answer, because the answer is recomputed from the (cached or fresh) pages on every read.
- A small per-poll memory of the pages is acceptable. A bounded cache and a restart-clears-everything policy are acceptable.
- The queries named in FR-008 can take `rateLimit { cost }` without changing their returned data.
- The REST and GraphQL budgets are the only costs in scope. Event-driven refresh via webhooks is not relied on, because poll-only operation must also be correct.

## Out of Scope *(optional)*

- Moving label-time reads to GraphQL (tracked in #2665, still gated on data).
- Poll cadence, early wakes (96 of 105 polls in the sample came from wake) and idle backoff. A separate issue if post-fix data shows they still dominate.
- Persisting label-time answers across restarts.
- Changing any gate's threshold, timeout, fail direction or the set of labels that get read.
- Enabling conditional requests for other engine reads.
- Reducing the number of label-time reads per poll by restructuring callers, beyond the reuse in FR-002.

## Source References *(optional)*

- #2664 / ADR 2664 — per-endpoint API usage accounting and scoped clients.
- #1952 / ADR 1952 — conditional-request support (ETag, `If-None-Match`).
- Decisions reading label times: ADR-1813 (pause anchor), ADR-2059 (CI backstop), ADR-2486 (clean-stop resume), ADR-2550 (lock-orphan grace), ADR-2467 (review-wait anchor), ADR-2120 (decision anchors).
- `github/labels.go` (`FetchLabelAppliedAt`, `FetchLabelRemovedAt`, `fetchLatestLabelEvent`) and `github/conditional.go`.
