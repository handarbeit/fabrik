# ADR 2664: Per-endpoint API usage accounting, attributed to the scan that made the call

Status: accepted. Builds on ADR 1952 (request counters), ADR 2124 (poll liveness), ADR 2393
(result observer) and ADR 1716 (wake gate). Mentioned for context: #2663.

## Context

A Team-plan installation has a flat 5,000 REST requests an hour. The Fantasy daemon spent all
of it four hours running, while GraphQL stayed near a quarter of its budget. The daemon logged
only remaining totals, so nothing said which endpoint or which scan spent the budget, and every
proposal to lower the spend was guesswork. This ADR adds measurement only. It changes no call,
retry, error path or worker environment.

## Decisions

1. **An opt-in recorder on the `github` client.** `github.UsageRecorder` counts every request
   by API (REST/GraphQL), operation, outcome and scope over a rolling hour in 60 one-minute
   buckets. The request path pays one mutex-guarded map increment. `Client.EnableUsageAccounting`
   attaches it; `NewClient*` does not, so Pruefer counts nothing and `RequestStats` is untouched.
2. **REST operations are route templates** (`GET /repos/{o}/{r}/commits/{sha}/check-runs`) built
   from a literal allowlist, with `{x}` for anything unrecognised, the query string and the GHES
   `/api/v3` prefix stripped, and the tail of `contents/`, `git/ref/heads/` and `branches/`
   collapsed. Keys and scopes are bounded (the template is computed per request, with no memo), so no ID, SHA, branch, path or login
   becomes a key.
3. **Outcomes** are `ok`, `not_modified` (304, not counted against the REST limit), `rate_limited`
   (the existing `classifyRateLimit` is the authority) and `error` (everything else, including a
   request that got no response). A GraphQL 200 with `errors[]` counts as `ok`: counts reflect
   what the client sent, not what GitHub billed.
4. **GraphQL operation names are an explicit argument** to `graphqlRequest`, set to the calling
   method's name. All 42 queries are anonymous, and naming them in the body would change the
   request bytes. **Cost** is read from `data.rateLimit.cost` only when the response carries it;
   otherwise it is counted as unknown, never estimated. No query selects it today, so every
   GraphQL cost is unknown until the rebalance follow-up decides which heavy queries should.
5. **Attribution is a scope on a scoped client view, not `context.Context` threaded through the
   interfaces.** Threading ctx through `GitHubClient` (about 80 methods), `ReadClient`, `simgh`,
   every fake and about 300 call sites was rejected as too large and too conflict-prone, and a
   single "current poll step" label would attribute worker, train and webhook requests to
   whatever poll phase is current: confident, wrong numbers. `Client` is split into a shared
   `clientCore` plus a scope; `ScopedView(scope)` shares the token, rate-limit state, cache,
   observer and recorder. `Engine.scopedClientNamed`/`scopedClient(ctx)` return a cached view (and
   the client unchanged for a fake). `boardcache.CacheImpl.Scoped` attributes cache-miss traffic.
   The poll phases stamp `poll:<phase>` through `pollStepCtx`, which also calls `setPollStep`.
6. **Coverage is explicit and bounded.** Attributed: the requests `pollCycle` itself makes, under
   `poll:<phase>` (the layer 2 sweep, the board and status-field reads, label seeding), `settleAwaitingCIScan`,
   the deep fetch and probe, the one project-board read `dispatchCandidates` makes itself (scope `dispatchCandidates`), the merge train (`merge-train`), the overseer actions
   (`overseer`), the reconcile, the webhook intake and the review-status and clean-stop scans.
   `TestAPIUsage_CoveredScansUseNoRawClient` fails if one of those files or functions regains a
   raw `e.client.`/`e.readClient.` call. Everything else (shared helpers and worker roots that
   take no ctx) lands in `unattributed`, which every report shows. A `poll:<phase>` scope reaches
   only calls made with that ctx: the board-only settle helpers that `pollCycle` runs under the
   `settle scans`, `post-dispatch settle scans`, `pr-facts` and `cleanup` phases
   (`runValidatePRTerminalAdvance`, `settleMergeTrainMemberCloses`, `settlePRFacts`,
   `cleanupClosedIssueLocks`, `cleanupClosedIssueTransientLabels`, and the other settle scans that
   take only `board`) are not covered, so whatever they request is `unattributed`. The same holds for dispatch: only the call `dispatchCandidates` makes directly is attributed. The per-item gating reads on the dispatch path and the worker roots it starts (live label, review, CI and merge-gate reads in `live_read.go`, `reviews.go`, `merge_gate.go`, `ci.go`, `spawn.go` and similar) call `e.client` in helpers that take no scope, so they are `unattributed`, and the raw-call scan pins only the body of `dispatchCandidates`. Scoping them
   is the first step of the rebalance follow-up if `unattributed` turns out to be large. Widening coverage means
   changing a call site to a scoped accessor; the report itself needs no change.
7. **Polls and early wakes.** `wakeCh` carries no reason, so every Go sender now calls
   `requestWake(reason)`: `store-change/{webhook,engine,other}`, `webhook-reliability-lost`,
   `trial-ci-event`, `catch-up-deferral`, `graphql-recovery`. A wake the engine did not send
   (the TUI key) is `external`. The channel coalesces, so the report gives requested wakes per
   reason, polls started by a wake (crediting each reason pending at the receive), and wakes
   dropped by the ADR 1716 gate. Polls are counted at `poll()` entry.
8. **Reporting.** `fabrik_health.api_usage` is built by `Engine.apiUsageHealth` from memory only
   (the read-path scan stays green). It lists, per API, totals by outcome, the unattributed
   count, GraphQL cost known/unknown, the top 10 operations and scopes, how long the counters
   have observed (so a restart is not read as a quiet hour) and a plain-text `covers` note. A
   tracked goroutine logs one `[api-usage]` line per hour of uptime; the first is at +1h. The line prints each API's
   `unattributed` count explicitly, so the bucket shows even when named scopes outrank it.
9. **Not counted, and said so:** worker `gh`, GitHub App JWT calls (`github/app.go`),
   self-upgrade downloads and Pruefer. `covers` and the docs state it.

## Consequences

The ~60 unexplained REST requests per poll can be traced to an endpoint and, for covered scans,
to the scan. Unattributed volume is a visible to-do list. The `clientCore` split touches only
the three constructors. The wake senders changed from raw sends to `requestWake`.

## Follow-up

Choose which heavy GraphQL queries should select `rateLimit { cost }`, and rebalance the calls
this data identifies (the issue this one blocks). The sim cannot test any of this: `simgh`
implements `GitHubClient` directly and has no HTTP layer (noted in its `FIDELITY.md`).
