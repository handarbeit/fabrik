# Feature Specification: Per-endpoint REST and GraphQL usage accounting, attributed to the scan that made the call

**Feature Branch**: `fabrik/issue-2664`
**Created**: 2026-12-07
**Status**: Specified
**Input**: User description:

> ## Problem
>
> The Fantasy daemon (installation 167848602, Team-plan org, flat 5,000 REST requests/hour) runs out of REST budget every hour. On 2026-12-06/07, four hourly windows in a row went from about 4,700 to 0 at about 85 requests a minute. While the limit lasted, rate-limit 403s broke label and comment writes (#2663 is one result). GraphQL used at most about 1,300 of its 5,000 points in the same hours.
>
> We cannot tell where the REST budget goes:
> - The engine logs only the remaining totals (`[poll] rate limit REST: …`).
> - In the 23:15–00:14Z window the log shows about 100 GitHub fetches and 79 polls on an 89-item board (75 of the polls came from early wakes). That leaves about 60 unattributed REST calls per poll.
> - Worker `gh` calls share the installation token, but the transcripts account for under 10% of the spend.
>
> Without counts per call, any change to reduce the spend is guesswork.
>
> ## Requirements
>
> - R1: The `github` client counts every request it makes, by:
>   - API: REST or GraphQL.
>   - Operation: the REST method plus a route template with IDs replaced (for example `GET /repos/{o}/{r}/commits/{sha}/check-runs`), or the GraphQL operation's name.
>   - Outcome: 2xx, 304 (conditional hit, which does not count against the REST limit), 403/429 rate-limited, other error.
> - R2: GraphQL counts include the query's point cost from `rateLimit { cost }` when the query selects it, else "unknown". They never estimate it.
> - R3: Each count is also attributed to the engine call site or scan that caused it: the poll phase (`setPollStep`) or a named scan (`settleAwaitingCIScan`, the deep fetch, the merge train, the overseer, …). Use a context value or an equivalent mechanism; no stack walking. Requests without attribution go to an `unattributed` bucket, which must be visible.
> - R4: The counts are in memory, use rolling 1-hour windows, and cost nothing on the request path beyond an atomic or mutex-guarded increment. They are exposed in:
>   - `fabrik_health` (a new `api_usage` block: the top N operations and scans per API, plus totals), read-only and from memory.
>   - one `[api-usage]` log line per hour with the top operations and scans.
> - R5: Polls per hour and early wakes per hour (by reason) are reported alongside, so the spend per poll can be computed.
> - R6: Counting never changes a request, its retries or its error handling. Nothing new reaches a worker's environment.
> - R7: Pruefer is unaffected unless it opts in. This is additive in `github`.
>
> ## Scope
>
> - In: counting and reporting only.
> - Out: changing which calls are made (that is the follow-up rebalance issue, blocked by this one) and worker `gh` usage.
>
> ## Acceptance
>
> - Unit tests with an `httptest` server cover: route templating (no raw IDs or SHAs in keys), counting of 304s and rate-limit responses, GraphQL cost capture, the attribution bucket, and the rolling window.
> - A sim or engine test shows a poll's requests attributed to their scans, with `unattributed` at zero for the scans covered.
> - A test pins that `fabrik_health` reads the counters without making any GitHub call (the existing `TestLocalAPISourceDoesNotReachGitHub` stays green).
> - `go test -race ./...` passes.

## Background

The Fantasy daemon exhausts its hourly REST budget (flat 5,000 requests/hour for the installation) in four consecutive hourly windows on 2026-12-06/07, at roughly 85 requests a minute. While the limit is exhausted, rate-limit 403s break label and comment writes (#2663 is one consequence). GraphQL in the same hours used at most about 1,300 of its 5,000 points, so the problem is REST-specific.

Today the operator can see only the remaining-budget totals in the `[poll] rate limit REST: …` log line. In the 23:15–00:14Z window the log shows about 100 GitHub fetches across 79 polls on an 89-item board, and 75 of those polls came from early wakes. That leaves about 60 REST calls per poll that nothing explains. Worker `gh` calls share the installation token, but the transcripts account for under 10% of the spend, so the engine's own client is the main consumer.

Without per-call counts, every proposal to lower the spend is guesswork. This issue adds only the measurement. Changing which calls are made is a separate follow-up (the "rebalance" issue), blocked by this one.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - See which endpoints spend the REST budget (Priority: P1)

An operator whose daemon is running out of REST budget asks the daemon where the requests of the last hour went, and gets a ranked list of operations (method plus route template for REST, operation name for GraphQL) with their request counts split by outcome.

**Why this priority**: This is the core of the issue. Every other part depends on it, and on its own it already tells the operator which calls to examine.

**Independent Test**: Make a mix of REST calls against an `httptest` server (several different routes with different IDs/SHAs, a 304, a 403/429, a 5xx) and read the counters. Each route appears once as a template, with no raw IDs or SHAs in any key, and each outcome is counted under the right class.

**Acceptance Scenarios**:

1. **Given** two calls to `GET /repos/o/r/commits/<sha1>/check-runs` and `GET /repos/o/r/commits/<sha2>/check-runs`, **When** the counters are read, **Then** one operation `GET /repos/{o}/{r}/commits/{sha}/check-runs` has a count of 2.
2. **Given** a conditional request that returns 304, **When** the counters are read, **Then** it is counted under the 304 outcome and is distinguishable from the 2xx count, so the operator can tell it did not count against the REST limit.
3. **Given** responses of 403 with a rate-limit signal and 429, **When** the counters are read, **Then** both are counted as rate-limited and a non-rate-limit 403 or a 5xx is counted as "other error".
4. **Given** a GraphQL request, **When** the counters are read, **Then** it is counted under the GraphQL API by operation name.

---

### User Story 2 - Know which scan or call site caused each request (Priority: P1)

The operator sees the same requests grouped by the engine scan or poll phase that caused them (for example the awaiting-CI settle scan, the deep fetch, the merge train, the overseer), so the spend can be traced to the code path that should change.

**Why this priority**: Per-endpoint counts alone do not say why a call is made. The roughly 60 unexplained calls per poll can only be traced by attributing them to scans.

**Independent Test**: Run a sim or engine poll over a board that exercises several scans. Each scan's requests are counted under that scan's name, and the `unattributed` count is zero for the scans covered by the test.

**Acceptance Scenarios**:

1. **Given** a poll in which a named scan makes REST and GraphQL requests, **When** the counters are read, **Then** those requests appear under that scan's name for the right API.
2. **Given** a request made with no attribution, **When** the counters are read, **Then** it appears under an `unattributed` bucket that is shown alongside the named scans, never dropped or merged into another scan.
3. **Given** concurrent workers each making requests under different attributions, **When** the counters are read, **Then** each request is attributed to its own caller and never to another worker's.

---

### User Story 3 - Read the figures from the running daemon without cost (Priority: P1)

An operator or an overseer session reads current usage from `fabrik_health` (a new `api_usage` block) and finds the same top operations and scans in one `[api-usage]` log line per hour, so the information is available live and also in retained logs.

**Why this priority**: Counting is useless if it cannot be read where operators already look, and the read path must not add GitHub traffic to a budget that is already exhausted.

**Independent Test**: Read `fabrik_health` with no GitHub client reachable; the `api_usage` block is returned from memory and no request is made (the existing `TestLocalAPISourceDoesNotReachGitHub` stays green).

**Acceptance Scenarios**:

1. **Given** counted traffic in the last hour, **When** `fabrik_health` is read, **Then** the `api_usage` block lists, per API, the top operations and top scans plus totals.
2. **Given** the daemon has run for an hour, **When** the hour ends, **Then** one `[api-usage]` log line is written with the top operations and scans.
3. **Given** a GitHub client that fails every call, **When** `fabrik_health` is read, **Then** the read still succeeds and makes no GitHub call.

---

### User Story 4 - Compute spend per poll (Priority: P2)

The operator sees polls per hour and early wakes per hour (broken down by reason) next to the request counts, and can divide one by the other to get requests per poll.

**Why this priority**: The incident analysis was framed as requests per poll (about 60 unexplained per poll, 75 of 79 polls from early wakes). The figures needed to repeat that analysis should be in the same place as the counts.

**Independent Test**: Run several polls, some triggered by early wakes of different reasons, and read the poll and wake counters. They match the number of polls run and wakes triggered, by reason.

**Acceptance Scenarios**:

1. **Given** N polls in the last hour of which M were early wakes with known reasons, **When** `api_usage` is read, **Then** it reports N polls and M early wakes, with M split by reason.

---

### User Story 5 - Rolling one-hour view (Priority: P2)

The figures describe the last hour as a rolling window, so the operator sees current behaviour, not a figure that resets at an arbitrary boundary.

**Why this priority**: The REST limit itself is an hourly budget. A rolling hour lets the operator match the figures against the remaining-budget line at any moment.

**Independent Test**: Record requests at known times against a controllable clock; requests older than one hour no longer appear in any count, and newer ones still do.

**Acceptance Scenarios**:

1. **Given** requests recorded 61 minutes ago and 10 minutes ago, **When** the counters are read now, **Then** only the 10-minute-old request is included.

---

### Edge Cases

- Route templating must not let raw IDs, SHAs, branch names, logins or other variable path parts into a key. A route that matches no known template still yields a bounded, ID-free key rather than creating an unbounded number of keys.
- A GraphQL query that does not select `rateLimit { cost }` records its cost as "unknown", never an estimate, and is never added into a cost total as zero.
- An anonymous GraphQL operation (no operation name) is counted under a stable placeholder key instead of being dropped.
- A request that fails before any response (network error, timeout, cancelled context) is counted as "other error".
- A request retried by the client's existing retry logic is counted once per request actually sent, so the counts match the budget actually consumed.
- Many goroutines issue requests at the same time; counts must be exact under `-race`, with no lost updates.
- A request made with no attribution available (for example from a path that was not annotated) lands in `unattributed` and stays visible, so missing coverage shows up instead of hiding.
- Counters are in memory only; a daemon restart starts empty and the figures say how long they have been observing, so a short observation period is not read as a quiet hour.
- Pruefer, which shares the `github` package, behaves exactly as before unless it opts in.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: The `github` client counts every request it makes, keyed by API (REST or GraphQL), operation, and outcome.
- **FR-002**: For REST, the operation is the HTTP method plus a route template with variable parts (owner, repo, numbers, SHAs, IDs and similar) replaced by placeholders, for example `GET /repos/{o}/{r}/commits/{sha}/check-runs`. No raw ID or SHA appears in any key.
- **FR-003**: For GraphQL, the operation is the operation's name.
- **FR-004**: Outcome is one of: 2xx; 304 (conditional hit, reported as not counting against the REST limit); rate-limited (403 with a rate-limit signal, or 429); other error (any other non-2xx/304 status and any request that failed without a response).
- **FR-005**: Each GraphQL count also records the query's point cost taken from `rateLimit { cost }` when the query selects it, and records the cost as "unknown" otherwise. The cost is never estimated.
- **FR-006**: Each count is also attributed to the engine call site or scan that caused the request: the poll phase (as set by `setPollStep`) or a named scan (for example `settleAwaitingCIScan`, the deep fetch, the merge train, the overseer). Attribution travels by a context value or an equivalent explicit mechanism, not by inspecting the call stack.
- **FR-007**: A request with no attribution is counted in an `unattributed` bucket, which is reported alongside the named attributions.
- **FR-008**: Counts are kept in memory over a rolling one-hour window. Recording a request adds no more to the request path than an atomic or mutex-guarded increment; no I/O, allocation-heavy work or blocking on the request path.
- **FR-009**: `fabrik_health` gains a read-only `api_usage` block, served from memory with no GitHub call. For each API it lists the top N operations and the top N scans and gives totals (requests, by outcome, and GraphQL cost where known, with the unknown-cost request count). It also shows how long the counters have been observing.
- **FR-010**: One `[api-usage]` log line is written per hour listing the top operations and scans.
- **FR-011**: `api_usage` also reports polls per hour and early wakes per hour, with the wakes split by reason, so the requests spent per poll can be computed.
- **FR-012**: Counting does not change any request, its retries, its error handling or its timing semantics, and nothing new is added to a worker's environment.
- **FR-013**: The change is additive in the `github` package. Pruefer's behaviour is unchanged unless Pruefer opts in.
- **FR-014**: Worker `gh` calls are not counted (they do not pass through the engine's client), and the report does not claim to cover them.

### Key Entities *(if applicable)*

- **Usage count**: the number of requests for one (API, operation, outcome) combination, for one attribution, over the rolling window; for GraphQL also the summed known cost and the number of requests with unknown cost.
- **Attribution**: the name of the poll phase or scan that caused a request, or `unattributed`.
- **Route template**: the method plus path with variable parts replaced by placeholders, used as the REST operation key.
- **`api_usage` block**: the read-only summary exposed through `fabrik_health`.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: From the daemon's own health output or hourly log line alone, an operator can name the ten operations and the scans that account for the largest share of the last hour's REST requests, without reading raw logs or transcripts.
- **SC-002**: Across a test that issues requests with differing IDs and SHAs, the number of distinct operation keys equals the number of distinct route shapes, and no key contains a raw ID or SHA.
- **SC-003**: In a sim or engine test of a poll over the covered scans, 100% of the poll's requests are attributed to a named scan or poll phase, and the `unattributed` count for those scans is zero.
- **SC-004**: Reading `fabrik_health` performs zero GitHub requests, and `TestLocalAPISourceDoesNotReachGitHub` stays green.
- **SC-005**: Requests per poll for the last hour can be computed from the reported figures (requests divided by polls), and early wakes can be seen by reason.
- **SC-006**: With counting enabled, every existing request test passes unchanged and `go test -race ./...` passes, so no retry or error-handling behaviour has changed.

## Assumptions

- "Top N" is a small fixed number (about 10). The exact value is not user-visible behaviour to challenge here.
- The hourly `[api-usage]` line is written once per hour of daemon uptime, not aligned to the clock hour. It covers the rolling window at that moment.
- The rolling window is approximated with fixed sub-buckets (for example one-minute buckets), so "last hour" is accurate to about one bucket. Exact-to-the-second windows are not required.
- Every HTTP request actually sent is counted, including retries and requests that do not count against the installation's limit (shown separately by outcome, such as 304), so totals reflect what the client did rather than what GitHub billed.
- A request whose response is a 403 is "rate-limited" only when the response carries a rate-limit signal; other 403s are "other error". The existing client logic for recognising rate-limit responses is the authority and is not changed.
- Operation keys for REST routes the templating does not recognise fall back to a generic placeholder form, so the number of keys stays bounded.
- Early-wake reasons are the reasons the engine already distinguishes; this issue reports them and does not add new ones.
- Counters reset on daemon restart. Persisting them across restarts is not needed for this diagnosis.
- Reducing the spend is judged from this data in the follow-up rebalance issue, not here.

## Out of Scope *(optional)*

- Changing which calls the engine makes, caching, batching, or any other change that reduces the request count (the follow-up rebalance issue, blocked by this one).
- Counting or limiting worker `gh` usage.
- Persisting usage data across restarts, or exporting it to an external metrics system.
- Alerting or automatic throttling when the budget runs low.
- Adopting the counters in Pruefer's own reporting.
- Estimating GraphQL cost when a query does not report it.

## Source References *(optional)*

- Mentioned for context: #2663 (label and comment write failures caused by rate-limit 403s).
- Existing log line `[poll] rate limit REST: …` (current only source of budget information).
- Existing test `TestLocalAPISourceDoesNotReachGitHub` (read-only local API guard that must stay green).
