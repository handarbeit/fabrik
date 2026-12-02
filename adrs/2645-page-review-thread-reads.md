# ADR 2645: Review-thread reads are paged, bounded and never silently truncated

**Status:** Accepted
**Date:** 2026-12-01
**Issue:** [#2645](https://github.com/handarbeit/fabrik/issues/2645)
**Amends:** [ADR 1497](1497-pruefer-prior-review-thread-context.md)

## Context

Both review-thread reads asked GitHub for `reviewThreads(first: 50)` and never followed a cursor:

- the item-details query (`fetchItemDetailsQuery`, `github/project.go`), which feeds the comment-review prompt, the feedback gate (`unprocessedFeedback`), the Queued review-finding scan (`queuedReviewFindings`), the dispatcher-agreement check (`dispatcherVisibleIDs`) and, through the Store, the board cache;
- `FetchPRReviewThreads` (`github/prs.go`), which feeds Pruefer's prior-thread context (ADR 1497).

GitHub returns threads oldest-first and offers neither an `orderBy` nor an `isResolved` filter on that connection. On a long PR the first page therefore fills with early, usually resolved, threads and every newer thread falls outside it. In the reported case (community report #2640, mentioned for context only) a PR had 85 threads from the expected reviewer: threads 1–50 were resolved, 51–85 were never shown to the worker, eleven of the defects they described were still present at head, and the feedback gate saw no unprocessed feedback, so it treated the PR as clean.

ADR 1497 recorded the ceiling for Pruefer's read and left it out of scope, noting that it matched `fetchItemDetailsQuery`'s. For the engine the ceiling was invisible as well: the connection had no `totalCount` or `pageInfo`, so a truncated read could not even be detected.

## Decision

1. **Both reads page.** The first request is unchanged (first page of 50 threads, comments `first: 20`), so a PR with 50 or fewer threads costs exactly what it did. Everything after it follows `pageInfo { hasNextPage endCursor }` with pages of 100 (GraphQL's maximum), through `node(id: <PR>) { ... on PullRequest { reviewThreads } }` and, for a thread whose comments overflow the first 20, `node(id: <thread>) { ... on PullRequestReviewThread { comments } }`. Both go through `completeReviewThreads` / `completeThreadComments` (`github/review_threads.go`), so the engine and Pruefer cannot disagree. Paging is keyed on `hasNextPage`, never on `totalCount` alone (`totalCount` only sizes the omitted count), and an empty cursor with `hasNextPage` set is an error — the idiom of `fetchNodeComments`. The shallow board and probe queries do not select `reviewThreads` and are unchanged.
2. **A failed page is an error, never a short list.** `FetchItemDetails` returns the error, which every caller already treats as "live read failed" (the feedback gate then fails closed). `FetchPRReviewThreads` returns the error and Pruefer degrades to a cold review exactly as ADR 1497 specifies. Threads are deduplicated by thread ID within one result, since a thread resolved mid-read can shift a later page; the next poll corrects the snapshot.
3. **A fixed safety bound, not configurable.** Paging stops at `maxReviewThreadsFetched` = 2000 threads per PR and `maxThreadCommentsFetched` = 200 comments per thread (ADR 1497's precedent for a fixed constant). Because GitHub offers no way to fetch unresolved threads first, the bound is a *cost* bound on the oldest-first fetch, and the threads left unread when it is reached are the newest. "Unresolved before resolved" holds wherever it can: the engine keeps only unresolved threads' comments (resolved threads are counted), so resolved threads never displace unresolved ones in what it retains, and `FetchPRReviewThreads` returns its list stable-sorted unresolved-first so any later trimming (Pruefer's `selectPromptThreads`, which already prefers unresolved threads) keeps them. Skipping resolved threads past the bound while continuing to fetch was rejected: it is still a full scan, so it saves no cost.
4. **Truncation is never silent.** When the thread bound is reached the read logs one `review-threads` line, and the number of unread threads (`totalCount` − fetched) is carried as `ProjectItem.LinkedPRThreadsOmitted` → `itemstate.LinkedPRState.ThreadsOmitted` → `boardcache` (`snapshotToProjectItem`, `copyDeepFieldsFromState`; `TestCopyDeepFields_CarriesEveryLinkedPRField` enforces the cache copy). `buildCommentReviewPrompt` renders it as a `**Note:** N review thread(s) on this PR were not read …` line, because the worker sees review threads only in that prompt (no `.fabrik-context/` file carries them). A comment bound reached is logged. It is a deep-owned fact: written by the item-details read only, and webhook thread mutations (ADR 2352/2444) operate on whatever set is cached, so a full set stays full.
5. **`FetchPRReviewThreads`'s signature is unchanged.** `threadsTruncated` now means "the thread bound was reached with threads unread", and `PRReviewThread.CommentsTruncated` "the comment bound was reached"; the existing prompt wording in `renderReviewThreads` stays accurate. Pruefer's own prompt cap (`maxPromptThreads` = 20) and selection rules are untouched: this decision only ensures the full set reaches them.
6. **The cache never pages.** A cache hit copies the stored set (`copyDeepFieldsFromState`) and makes no request; the gate (live) and the dispatcher (cache) therefore agree because paging lives in `FetchItemDetails` itself (ADR 2160).
7. **Non-vacuity seams.** `Client.SetReviewThreadPagingDisabledForTest` restores the pre-ADR reader for the unit and wire tests; `Sim.SetReviewThreadPagingDisabledForTest` restores its first-page-of-50 view for the sim twin. Each paging test fails with its seam set.

## Consequences

**Positive**
- Every unresolved thread reaches the worker, the feedback gate, the Queued scan and Pruefer however long the PR is; the reported scenario (35 open findings behind 50 resolved threads) now holds the gate and is handed to the worker in full.
- A PR with 50 or fewer threads costs no extra request; a longer one costs about ⌈N/100⌉ − 1 extra calls per linked PR, plus one per thread whose comments overflow.
- The ceiling that ADR 1497 left open is closed, and what remains (the 2000-thread bound) is visible in the log and the worker's prompt.

**Negative / trade-offs**
- Above 2000 threads the newest are still dropped (GitHub offers no ordering or filter); the omitted count and the prompt note are the mitigation.
- The progress signal `LinkedPRResolvedThreadCount` now counts every resolved thread read, so on the first full read of a long PR it can jump. Progress detection compares a per-invocation baseline against a later read of the same kind, so the effect is small.
- The worker prompt lists every unresolved thread and so grows with them; runtime stays bounded by `max_turns` and the comment breakers, and no prompt cap is added (the spec asks for every unresolved thread or an omission statement).
- The sim sits above `github.Client`'s paging layer and cannot page: wire paging is proved by the cursor-aware `github` tests and the wire-contract documents, the sim twin proves the engine-visible consequence (`tests/sim/simgh/FIDELITY.md`).
- `tests/e2e/webhook_gh_helpers.go` keeps its own `reviewThreads(first: 50)` read; it is a live-test helper, not engine code.

## Out of scope

Review-gate semantics for unresolved threads; Pruefer's prompt cap and selection; other capped lists (issue comments and labels already page); making the bound configurable.
