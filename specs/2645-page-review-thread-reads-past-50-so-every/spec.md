# Feature Specification: Page review-thread reads past 50 so every unresolved thread reaches the worker and the feedback gate

**Feature Branch**: `fabrik/issue-2645`
**Created**: 2026-12-01
**Status**: Specified
**Input**: User description: "## Problem

Both review-thread reads are unpaged:
- `reviewThreads(first: 50)` in the item-details query (`github/project.go`), which feeds the comment-review prompt and the feedback gate;
- `FetchPRReviewThreads` (`github/prs.go`), which feeds Pruefer's prior-thread context.

`first:` returns the oldest threads, so on a long PR the page fills with resolved threads and every new thread falls outside it. In the community report, a PR with 85 threads from the expected reviewer had threads 1–50 resolved and 51–85 never shown to the worker. Eleven of those described defects still present at head. ADR 1497 named the ceiling and left it out of scope.

Community report: #2640 (mention it in the PR body for context; do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — near it).

## Requirements

1. **Page both reads** with `pageInfo { hasNextPage endCursor }`, so every thread reaches the engine whatever the count. Each comment inside a thread is paged too, if it has the same cap.
2. **Bound the cost:** page only when `totalCount` exceeds the first page. Keep the shallow and probe queries unchanged.
3. **Bounded cap:** if any bound is kept (a large hard bound for safety), unresolved threads are kept ahead of resolved ones. A truncation is logged and written into the worker's context file / prompt (\"N threads omitted\"), as `selectPromptThreads` does for Pruefer.
4. **Downstream readers:** the feedback gate (`unprocessedFeedback`), `queuedReviewFindings`, the cache (`boardcache`) and the sim (`simgh`) carry the full set. The wire-contract fixtures and tests cover a paged response.

## Scope

In scope: the two queries and their consumers. Out of scope: the review-gate semantics for unresolved threads (separate work issue).

## Acceptance

- A unit or wire-contract test with more than 50 threads (resolved first, unresolved after) shows every unresolved thread reaching `unprocessedFeedback` and the comment-review prompt. It fails with paging neutralised.
- A sim twin in `tests/sim` with more than 50 threads.
- Pruefer's prior-thread context sees threads past 50.
- ADR numbered for this issue (amending ADR 1497)."

## Background

Fabrik reads a PR's review threads in two places, and both ask GitHub for only the first 50 threads (`first: 50`), with no follow-up pages:

1. The item-details query, which supplies the unresolved review feedback to the comment-review worker's prompt and to the feedback gate. The gate holds every advance and landing while any feedback is unprocessed.
2. Pruefer's prior-thread read, which tells the reviewer what is already open or resolved on the PR (ADR 1497).

GitHub returns threads oldest-first. On a long-running PR the first page therefore fills with early threads, which are usually resolved, and every newer thread falls outside it. Nothing downstream can tell that the list was cut off.

The failure was observed on a real PR with 85 review threads from the expected reviewer. Threads 1–50 were all resolved and threads 51–85 were never shown to the worker. Eleven of the defects those later threads described were still present at the PR head. The feedback gate saw no unprocessed feedback, so it treated the PR as clean while open findings sat past the page boundary.

ADR 1497 recorded this ceiling and deliberately left it out of scope. The community report that surfaced it is #2640, mentioned here for context only.

The wrong outcome is silent. A reviewer's open findings are invisible to the worker that is supposed to address them and to the gate that is supposed to hold the PR. The same ceiling applies to the comments inside a single thread if they are capped the same way.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Worker and feedback gate see every unresolved thread (Priority: P1)

An operator runs a PR through Review or Validate that has more than 50 review threads, where the oldest 50 are resolved and the newer ones are unresolved. The comment-review worker is dispatched, and the feedback gate evaluates the PR before an advance or landing.

**Why this priority**: This is the reported defect. Unresolved findings are silently dropped, so the worker never addresses them and the gate lets the PR through.

**Independent Test**: Build a PR fixture with more than 50 threads, resolved first and unresolved after. Confirm that the feedback gate reports every unresolved thread as unprocessed feedback and that the comment-review prompt lists every one of them. Repeat with paging neutralised and confirm the test fails.

**Acceptance Scenarios**:

1. **Given** a PR with 85 threads where threads 1–50 are resolved and 51–85 are unresolved, **When** the engine reads the item's details, **Then** all 35 unresolved threads are present in the item's review feedback.
2. **Given** that same PR, **When** the feedback gate evaluates it, **Then** the gate holds the advance or landing and names the unresolved feedback.
3. **Given** that same PR, **When** a comment-review prompt is built, **Then** every unresolved thread appears in it.
4. **Given** a PR with 50 or fewer threads, **When** the item's details are read, **Then** no extra page request is made.

---

### User Story 2 - Pruefer's prior-thread context includes threads past 50 (Priority: P1)

Pruefer reviews a long PR that already has more than 50 threads. It needs to see the existing threads, open and resolved, so it does not restate resolved findings or miss that a finding is already open.

**Why this priority**: The same truncation blinds Pruefer. On a long PR it re-raises findings it cannot see are already open, which burns review cycles.

**Independent Test**: Provide a PR with more than 50 threads and confirm the prior-thread context handed to the review prompt includes threads beyond the 50th, subject to the prompt's own prioritisation.

**Acceptance Scenarios**:

1. **Given** a PR with 85 threads, **When** Pruefer fetches prior threads, **Then** all 85 are returned to the review-prompt builder.
2. **Given** more threads than the prompt's own cap, **When** the prompt is built, **Then** the existing selection still prefers unresolved threads and states how many were omitted.

---

### User Story 3 - Any remaining bound is visible, and unresolved threads win (Priority: P2)

If a large hard bound is kept for safety, truncation must never be silent and must never drop unresolved threads while keeping resolved ones.

**Why this priority**: A safety bound is acceptable only if it fails in the right direction and says so. This protects against a pathological PR without reintroducing the original silent loss.

**Independent Test**: Exceed the bound with a mix of resolved and unresolved threads. Confirm that unresolved threads are kept first, that the log records the truncation, and that the worker's context states the number omitted.

**Acceptance Scenarios**:

1. **Given** a PR whose thread count exceeds the safety bound, **When** the threads are read, **Then** unresolved threads are retained ahead of resolved ones.
2. **Given** that truncation happened, **When** the worker's context file or prompt is written, **Then** it states the number of threads omitted.
3. **Given** that truncation happened, **When** the engine logs the read, **Then** one log line records it.

---

### User Story 4 - Cached and simulated paths carry the full set (Priority: P2)

The board cache, the queued-member review check and the simulation bed must all carry the paged result, not just the live reader.

**Why this priority**: The gate and the Queued settle scan decide from the cache as well as from live reads. If any reader still holds a 50-thread view, the defect persists on that path, and the sim could not catch it.

**Independent Test**: Run a sim scenario with more than 50 threads and confirm the gate, the Queued review-finding check and the cache all agree on the full unresolved set.

**Acceptance Scenarios**:

1. **Given** a Queued merge-train member whose PR has unresolved threads past the 50th, **When** the Queued review-finding scan runs, **Then** it detects the finding.
2. **Given** a cached item, **When** it is served after a deep fetch, **Then** it carries every unresolved thread.
3. **Given** the sim bed seeded with more than 50 threads, **When** the engine runs against it, **Then** the sim returns them across pages the way GitHub does.

---

### Edge Cases

- Exactly 50 threads: no extra request is made.
- A thread with more comments than the per-thread first page: the remaining comments are fetched, or the same bound and omission statement apply.
- A page request fails midway: the engine must not treat the partial list as complete. The existing fail-closed behaviour of the feedback gate on a failed read applies.
- Threads resolved or unresolved while paging is in progress: the result may be a slightly inconsistent snapshot. The next poll corrects it, and no thread may be duplicated within one result.
- A PR with a very large thread count: the paging cost is bounded by the safety bound.
- Outdated threads: the existing handling of outdated threads is unchanged.
- Webhook-driven updates to a cached item whose thread list was paged: they must not reduce the cached set to the first page.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: The item-details read must retrieve review threads across all pages, so that every thread on the PR reaches the engine regardless of count.
- **FR-002**: Pruefer's prior-thread read must retrieve review threads across all pages, so that every thread reaches the review-prompt builder regardless of count.
- **FR-003**: Where a thread's comments are capped by the same first-page limit, the comments inside a thread must also be retrieved across all pages.
- **FR-004**: Additional pages must be requested only when the reported total exceeds what the first page returned. A PR whose thread (or comment) count fits in the first page must cost no extra request.
- **FR-005**: The shallow board query and the probe query must remain unchanged.
- **FR-006**: If a hard upper bound on threads is retained for safety, it must be large, and when it is reached unresolved threads must be kept ahead of resolved ones.
- **FR-007**: Any truncation must be logged and must be stated in the worker's context file or prompt as a count of omitted threads, in the same spirit as Pruefer's existing omitted-threads statement. It must never be silent.
- **FR-008**: The feedback gate's check for unprocessed feedback must consider the full set of unresolved threads, so a thread past the first 50 holds the gate.
- **FR-009**: The Queued member review-finding check must consider the full set of unresolved threads.
- **FR-010**: The comment-review prompt and the context files written for the worker must list every unresolved thread, or state the omission under FR-007.
- **FR-011**: The board cache must store and serve the full thread set, and a cache hit must not return a first-page-only view.
- **FR-012**: The simulation bed must return threads (and thread comments) across pages with GitHub's paging semantics, so scenarios with more than one page can be driven.
- **FR-013**: A read failure while fetching a later page must not be reported as a complete result. Existing fail-closed behaviour of the gate and the existing degrade behaviour of Pruefer's prior-thread read must be preserved.
- **FR-014**: The wire-contract fixtures and tests must include a paged response for each of the two reads.
- **FR-015**: Each paging behaviour must be provably tested: for each of FR-001, FR-002 and FR-008 there must be a test that fails when paging is neutralised.
- **FR-016**: A new ADR numbered for this issue must record the decision and state that it amends ADR 1497.
- **FR-017**: User-facing and as-built documentation that describes the 50-thread behaviour must be updated, and if a canonical doc page changes, `docs/llms-full.txt` must be regenerated in the same change.

### Key Entities *(if applicable)*

- **Review thread**: A conversation anchored to a PR file location, with a resolved or unresolved state, an outdated flag and an ordered list of comments.
- **Thread page**: One response page of threads, carrying the continuation information needed to request the next page.
- **Omitted-thread notice**: The statement of how many threads were not delivered, written to the log and the worker's context when a bound is reached.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: For a PR with N threads (for example 85) where the oldest 50 are resolved, 100% of the unresolved threads reach the feedback gate and the comment-review prompt.
- **SC-002**: For a PR with 50 or fewer threads, the number of requests made to read threads is unchanged from today.
- **SC-003**: For a PR with N threads, the number of additional requests is proportional to the number of extra pages (about ⌈N/50⌉ − 1) and not worse.
- **SC-004**: Pruefer's prior-thread context for the same PR contains all N threads before the prompt's own cap is applied.
- **SC-005**: Under a hard bound, no unresolved thread is dropped while a resolved thread is kept, and every truncation appears both in the log and in the worker's context.
- **SC-006**: The new tests (unit or wire-contract, plus the sim twin) fail when paging is neutralised and pass when it is restored.
- **SC-007**: The community PR scenario (35 open findings after 50 resolved threads) now yields a held gate and a worker that sees all 35.

## Assumptions

- The first-page size stays at 50 for the initial request. Only the paging behaviour changes, so a typical PR costs the same as now.
- The hard bound, if retained, is a large fixed constant and is not operator-configurable, following the precedent in ADR 1497 for a fixed prompt cap. A precise value is a planning decision.
- Pruefer's existing prompt-level cap and its unresolved-first selection stay as they are. This issue ensures the full set reaches that selection, not that the prompt grows.
- The cost trade-off (extra requests on unusually long PRs only) is acceptable.
- The reviewer-visible review-gate semantics for unresolved threads are not changed.
- The community report (#2640) is mentioned in the PR body by bare number only, with no closing keyword nearby, per the project's rules for community reports.

## Out of Scope *(optional)*

- Changes to the review-gate semantics for unresolved threads (separate work issue).
- Changes to the shallow board query or the probe query.
- Changing Pruefer's own prompt cap or its selection rules.
- Raising or removing limits on other lists (issue comments, reviews, check runs) unless they are the same thread-comment cap.
- Making the safety bound operator-configurable.
- Closing community report #2640 (done by hand after a release ships the fix).

## Source References *(optional)*

- ADR 1497 (`adrs/1497-pruefer-prior-review-thread-context.md`): named the 50-thread ceiling and left it out of scope; this issue amends it.
- Community report #2640: the PR with 85 threads, 1–50 resolved, 51–85 never shown to the worker.
