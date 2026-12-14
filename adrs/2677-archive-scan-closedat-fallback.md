# ADR 2677: Archive scan falls back to closedAt when an issue's event history is too large to read

## Status

Accepted. Amends ADR 068 ("anchored to the label-applied timestamp") and ADR 2673 ("an unreadable time never archives").

## Context

The Done-column archive scan anchors the grace period on the time `stage:<Done>:complete` was applied, read from the issue's event history. For an issue with more than 10,000 events GitHub refuses that endpoint with a 422. The label time can never be read, so the item never archives. Seen on shadoworg/fantasy#2013 (closed and labelled 2026-12-04, still on the board 2026-12-14). ADR 2673 stopped the scan re-reading such an item every poll but could not make it archivable.

## Decisions

1. **Classify at the HTTP layer, narrowly.** `doWithHeadersInner`'s 422 case returns an error matching both the new `ErrEventHistoryTooLarge` and `ErrUnprocessableEntity` when the JSON `message` contains `more than 10,000 events` (case-insensitive). Every other 422 is unchanged, so `ensureLabel` and `seedOneLabel` still see `ErrUnprocessableEntity` only. The sentinel is on `IsTransportError`'s allow-list.
2. **The discriminator is the status plus the message phrase.** No structured field (`errors[].code`) is known for this refusal, and a real response body could not be captured while implementing (the issue quotes only the message). The test fixture is built from the quoted message and says so. If a captured body shows a structured field, add it alongside the phrase. Rejected: matching `err.Error()` in the engine, which couples the engine to wire text.
3. **`closedAt` comes from one `FetchIssue`, not the board or Store.** Neither holds a close time; adding it to the GraphQL queries, `ItemState` and the webhook paths is a much wider change for a rare case. `IssueData` gains `ClosedAt`. The read happens only after the refusal and only when the board item is closed, and its `state == closed` plus non-zero `closed_at` are authoritative, so a reopened issue never archives from a stale board flag.
4. **The result is cached like a found label time** (Store `archive-eligible-at` plus the ADR 2673 memo). The grace, backoff and memo are unchanged, and the log line (`archive-done: event history unreadable for <key> — using closedAt <time>`) appears once per engine lifetime; a restart re-pays one refused read and one `FetchIssue`, as ADR 2673 accepts.
5. **Any failure keeps today's behaviour.** An open item, a missing `closed_at`, or a failed `FetchIssue` falls through to the existing transport-error hold. Not found, transport errors, 403/404 and other 422s never use the fallback.
6. **The anchor can precede the label time, by a bounded and accepted gap.** The cleanup stage applies `stage:<Done>:complete` after the item has reached Done, which follows the close (a PR merge or an engine close), so the close time is normally *earlier* than the label time, by the close-to-label gap: seconds to minutes in the normal flow, longer if the cleanup was delayed (a forge hold, a restart) or a human closed the issue long before moving it to Done. For such an item the fallback archives up to that gap earlier than a label-anchored scan would, and in the worst case (closed long ago, moved to Done later) immediately once the label is present. Only a reopen and re-close moves the anchor later. The grace period is a courtesy window, not a safety bound, and the alternative is an item that never archives, so this is accepted. It is limited to issues whose history exceeds 10,000 events, and the log line names the anchor used. Rejected: anchoring on a later time (the Store's `StatusEnteredAt` is an in-memory observation, lost on restart, and not GitHub's clock).

## Consequences

- Very busy completed issues archive like any other Done item.
- The scan summary line gains a `from closedAt` count.
- Seam `SetArchiveClosedAtFallbackDisabledForTest` and sim fixtures `SeedClosedAt`/`SeedEventHistoryTooLarge` keep the tests non-vacuous.
- The real 422 body remains unverified; the first live occurrence should confirm the phrase.
