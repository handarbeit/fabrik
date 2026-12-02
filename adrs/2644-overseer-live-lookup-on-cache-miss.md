# ADR 2644: Overseer promote/set_autonomy/move_parked look up a not-yet-cached board item live

## Status

Accepted. Amends ADR 1966-c ("the target is resolved from `Store.Peek` only"). Makes a scoped exception to ADR 2350 ("the live-read helpers never create a record"). Builds on ADR 2348 (observed-at ordering).

## Context

An item added to a parking column is not in the Store until the next poll: parking-column items are not deep-fetched and their webhooks create no record. On an idle daemon the poll can be 20 minutes away, so `fabrik_set_autonomy` and `fabrik_promote` answered `not_found` for the documented flow (add to Backlog, set autonomy, promote). The workaround, editing labels and Status with `gh`, bypasses the audit comment.

## Decisions

1. **Live lookup on a miss, three actions only.** `promote`, `set_autonomy` and `move_parked` resolve through `resolveOrLookup` (`engine/overseer_lookup.go`). `revalidate`, `advance` and `set_blocked_by` act on items already in the pipeline, so they keep the strict cache-only `resolve`, and ADR 2385's refuse-unknown polarity is untouched.
2. **Two reads.** `FetchProjectItem` (REST) gives open/closed, pull request and labels but neither the board item ID nor the Status; `LookupIssueProjectItem` against the board's project ID gives both and is the only membership read. The project ID comes from the board cache, else the engine. Both are required on the real client whatever the sim returns, so a unit test on the mock client asserts both calls and their arguments.
3. **Fail closed, no retry.** Any read error refuses, naming the error; nothing is written or seeded. One lookup per miss; a transient failure is retried by the caller.
4. **Refusals.** Pull request: `not_found`, as for a cached one. Closed: refused. No project item on this board: refused with "is not on the board" (distinct from the strict "is not an item this daemon manages"). No Status or a column that is neither a configured stage nor a parking column: refused. Nothing is seeded in any refusal.
5. **Seeding.** An accepted result is applied as `ShallowBoardItemUpdated{FetchedAt: request start}` through `applyLive` (`FromLiveRead`), so ADR 2348's observed-at rule orders it against a poll or webhook that seeded the item in between, and it wakes nothing. This is a deliberate exception to ADR 2350's helpers never creating a record: the cache write-through helpers are a silent no-op for an unknown key, so without a record the label or Status write would reach GitHub while the Store, the attribution and the wake missed it. The wake that dispatches a promoted item is `Promote`'s own `LocalStatusUpdated`.
6. **Recognised column.** A configured stage (pipeline, holding or cleanup) or an unmanaged parking column (`stages.IsParkingColumn`). A holding or cleanup column is seeded and then refused by `promote`'s own `parkingRefusal`.
7. **Read tools stay cache-only.** Their `not_found` text says the issue may be a board item not yet polled and gives the health mirror's next-poll time (none invented when unknown). The live read lives in an `overseer_*.go` file, so the `localapi*.go` / `channel_*.go` scans stay unweakened; `overseer_lookup.go` is added to the surface scan with zero comments.
8. **Seam.** `SetOverseerLiveLookupDisabledForTest` (per-Engine) restores the strict `not_found`; the sim twin fails with it set.

## Consequences

- The documented overseer flow works on an idle daemon, with audit comments.
- An unauthenticated local socket (mode 0600) can now trigger up to two GitHub reads per call for an arbitrary `owner/repo#N`. Calls are serialised by the actor mutex; no negative cache is added (accepted residual).
- Seeding a new record can announce the item once on the channel (`item-added`); it is genuinely new to the Store, and this is accepted.
- A bare `N` on a multi-repo daemon with an empty Store is still rejected by the resolver before any lookup.
