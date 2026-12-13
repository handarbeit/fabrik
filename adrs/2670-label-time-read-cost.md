# ADR 2670: Cut the REST cost of label-time reads — stop on a short page, revalidate unchanged pages, attribute the reader

Status: accepted. Builds on ADR 2664 (usage accounting, scopes) and ADR 1952 (conditional requests);
amends ADR 2664's "no query selects `rateLimit`". Freshness constraints from ADR 1813, 2059, 2064,
2120, 2467, 2486, 2550, 2551.

## Context

The accounting from #2664, run for 24 hours on a GitHub App daemon (5,000 REST/hour), showed
`GET /repos/{o}/{r}/issues/{n}/events` at 75–100% of every hour's REST requests, all `200`, a near-constant
55–61 per poll, 98% of it `unattributed`. The calls are `FetchLabelAppliedAt` / `FetchLabelRemovedAt`
(`fetchLatestLabelEvent`). Two avoidable costs: every read paged until an *empty* page (an issue with under
100 events cost 2 requests), and the same unchanged histories were re-read every poll with no memory.

## Decisions

1. **Stop on a short page (R1).** A page with fewer than `restPageSize` events is the last one. A full
   page still triggers another request, `restMaxPages` and its fail-open bound are unchanged, and the
   answer (the max over all pages) is identical. This matches `paginateREST` and `checksuites.go`.
2. **Revalidate pages with `If-None-Match`; do not reuse answers without a request (R2).** Each events
   page is fetched conditionally (ADR 1952's machinery). A `304` is unbilled and returns the decoded page;
   the label time is recomputed from the fresh-or-validated pages on every read. **An answer is therefore
   never older than a live read**: the proof of "no event was added" is GitHub's own statement about the
   response, not the engine's view of the item. Alternatives rejected:
   - *Keying reuse to the issue's `updated_at`*: one-second resolution ties, the engine's own label
     writes bump it, and the Store's `UpdatedAt` is receipt-time-contaminated in places (#2573).
   - *Keying reuse to label webhooks*: absent in poll-only mode and not ordered against the read.
   - *A request-free in-poll memo on top*: saves only unbilled round-trips and adds state and an
     invalidation rule for decisions that read live on purpose (FR-010 forbids changing them).
3. **A dedicated cache, enabled per read type.** `Client.eventsCond` (1024 entries / 16 MiB) is separate
   from the client-wide `cond` cache. The engine calls `EnableLabelEventRevalidation()` beside
   `EnableUsageAccounting`; no other engine read becomes conditional and Pruefer is unaffected. `SetToken`
   clears it on a real credential change (ETags are per credential), so an App installation pays one
   full-price pass per hourly rotation; PAT mode never clears. A `200` without a validator drops the entry,
   an error never stores, eviction costs only a live read, and nothing is persisted (a restart re-reads).
4. **Live probe (2026-12-11).** `GET …/issues/2670/events?per_page=100&page=1` returned `Etag: W/"…"`
   and `Cache-Control: private, max-age=60`; two conditional re-reads returned `304` with
   `x-ratelimit-used` unchanged (6 → 6), confirming a `304` is not billed on this endpoint. (`max-age=60`
   governs shared caches, not a conditional request; the `304` reflects the current server state.)
5. **Attribution by reader, not by scan (R3).** The settle scans that make these reads take no ctx and call
   shared helpers (`labelAppliedAt`, `effectiveAnchor`, `resumeAuthorised`), and an engine-level "current
   scan" field would be racy under concurrent workers. Every read goes through `labelTimeClient(reader)`,
   scope `label-time:<reader>` (`resume-anchor`, `ci-backstop`, `ci-wait`, `merge-gate`, `review-wait`,
   `decision-anchor`, `archive-done`, `claude-limit`, `lock-orphan`, `label-repair`, `clean-stop`,
   `worker-liveness`), which says which *decision* spends the reads. `labelAppliedAt` takes the reader.
   `TestLabelTimeReadsAreScoped` scans every non-test engine file for a bare `client.FetchLabel*At`, which
   `TestAPIUsage_CoveredScansUseNoRawClient` cannot see through helpers. `resumeCleanStopPauses`' label
   reads moved from scope `resumeCleanStopPauses` to `label-time:clean-stop`.
6. **GraphQL cost (R4).** `rateLimit { cost }` is a sibling root selection on `fetchProjectBoardQueryTemplate`,
   `probeProjectBoardQueryTemplate`, `fetchItemDetailsQuery`, `fetchProjectUpdatedAtQuery`,
   `fetchProjectItemStatusQuery` and `fetchProjectItemStatusBatchQuery`. Typed decoders ignore unknown
   keys, so returned data is unchanged. The two recorded board fixtures carry a hand-added
   `rateLimit` flagged `provenance.synthesized`. Not selected (follow-ups): `fetchNodeComments`,
   `fetchNodeLabels`, `fetchNodeBlockedBy`, `LookupIssueProjectItem` and the mutations.
7. **No caller changes.** Callers that re-read per poll because a zero ("no such event") answer is never
   memoised (rows 2, 3b, 3c, 4 below) are left as they are; with R1 and R2 those reads are near-free in
   billed terms.

## Per-caller audit (FR-004, FR-011)

"Live on purpose" = reads the event log directly, bypassing the record-on-write cache.
Freshness is **same** for every row: a `304` serves a page GitHub has just confirmed unchanged, a `200`
replaces it, so the derived time equals what an uncached read would have returned at that instant.

| # | Caller | Decides | Live on purpose | Reader scope | Freshness before → after |
|---|---|---|---|---|---|
| 1 | `resumeAuthorised` (`comments.go`) | resume vs. refuse for a paused item (ADR 1813) | yes | `resume-anchor` | live → live (validated): same |
| 2 | `effectiveAnchor` (`resume_anchor.go`) | CI backstop, CIWait dwells, merge-queue stall, ConvergenceBudget (ADR 2059/2064) | yes | `ci-backstop` | live → live: same |
| 3 | `labelAppliedAt` (`mutate.go`) | helper for 3a–3g; Store-first, live on a miss | no | per caller | cache-first unchanged; miss → live: same |
| 3a | `ci.go`, `ci_settle.go` (`fabrik:awaiting-ci`) | CIWait dwells, CIBackstop gate | no | `ci-wait`, `ci-backstop` | same |
| 3b | `merge_gate.go` (`fabrik:auto-merge-enabled`) | merge-queue stall, ConvergenceBudget | no | `merge-gate` | same |
| 3c | `reviews.go`, `review_wait_anchor.go` (`fabrik:bot-reprompted`) | Phase 2 timeout, ladder reset (ADR 2467) | no | `review-wait` | same |
| 3d | `reviews.go` (`fabrik:awaiting-review`) | review-wait timeout | no | `review-wait` | same |
| 3e | `claude_limit_settle.go` | usage-limit seed | no | `claude-limit` | same |
| 3f | `decision_anchor.go` | ADR 2120 decision age | no | `decision-anchor` | same |
| 4 | `archive_done_settle.go` | archive eligibility | no | `archive-done` | live → live: same |
| 5 | `clean_stop_resume.go` | ADR 2486 clean-stop resume | yes | `clean-stop` | live → live: same |
| 6 | `lock_orphan.go` | ADR 2550 grace restart | yes | `lock-orphan` | live → live: same |
| 7 | `label_repair.go` | ADR 2551 human removal vs. lost write | yes | `label-repair` | live → live: same |
| 8 | `worker_liveness.go` | legacy lock-label age at startup | n/a | `worker-liveness` | same |

## Consequences

- An issue under 100 events costs one request per read (was two); an unchanged one costs one *unbilled*
  request per page for the second and later reads of any (label, kind) on that issue.
- The round-trip remains; only the billing goes. Each App-token rotation re-pays one pass.
- The acceptance measured on a real daemon after merge ("`issues/{n}/events` per poll at least halved,
  remainder attributed to named scans") cannot be proven by CI.
- Tests: `github/labels_test.go`, `github/label_event_cache_test.go` (each fails with its seam on),
  `github/usage_test.go` (cost per query), `engine/api_usage_test.go`, sim twin
  `tests/sim/label_time_freshness_test.go` (engine-level non-regression: the sim has no HTTP layer, so the
  REST proof lives in `github/`).
