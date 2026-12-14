# ADR 2673: The Done-column archive scan backs off unfound label times and memoises found ones

Status: accepted. Amends ADR 068 ("unknown timestamp → retry next poll"). Builds on ADR 2670
(label-time read cost) and ADR 2664 (usage accounting that exposed it).

## Context

On the Fantasy daemon (dev build 28dc221, with #2664 and #2670) `settleArchiveDoneItems` made about
99% of all label-time reads: roughly 38 `GET /repos/{o}/{r}/issues/{n}/events` requests per poll,
every poll, all in scope `label-time:archive-done` (2,965 in one hour, 2,926 of them `304`).
`archiveEligibleAt` is meant to read each Done item's `stage:Done:complete` applied time once and
cache `applied + ArchiveAfter`, so the repeated reads of unchanged pages mean the cache is not
filled for those items.

## Root cause: not established

The deciding evidence is the event pages of the repeatedly read items on Fantasy (#2157, #2159 and
#2160 are still Done, complete and unarchived in the Store; older logs also name #1972, #2013,
#2017, #2156, #2162, #2170 and #2251). Reading them needs credentials this Implement worker does
not have: its `GH_TOKEN` is the daemon's App token and `GET repos/shadoworg/fantasy/issues/2160/events`
answers 404. The only other credential on the host is the maintainer's personal token, which was not
provisioned for this worker and was not used. So, honestly:

- **Hypothesis 2 (cached value lost)** is not contradicted but not shown. The Store paths that
  could drop `CooldownAt` (`engine/terminal.go:352`, `boardcache/boardcache.go:561`,
  `boardcache/delta.go` deleted/archived) all remove a *whole* item; nothing else touches the entry.
  Archival does work on Fantasy for other items (27 archive lines in the current log), so a found
  time is normally cached.
- **Hypothesis 1 (lookup returns zero)** is the leading candidate: zero is silent and uncached, the
  current log has no `could not fetch` warnings (the old ones were 403/5xx/timeouts), and a stable
  set of older items recurs. Why the `labeled` event would be absent from the log is unexplained.
- **Hypothesis 3 (budget)** partly holds, and explains the 38-versus-20 gap: the budget of 20
  counts *items*, and an item whose history spans several pages of 100 events costs several
  requests (a timeout on `issues/2160/events?…page=4` shows 300+ event histories). Items that never
  resolve also keep taking the budget ahead of later uncached ones.

## Decisions

1. **Not-found backoff.** A zero result is never cached and never archives, as before, but the item
   is no longer re-read every poll. It backs off for `githubRecheckInterval()`, doubling per
   further miss up to 6 h, in memory, keyed `repo#N`. One log line per item per episode records
   the miss, one more records the find. A transport error holds the item for
   `githubRecheckInterval()` without doubling (it is not evidence the item is unfindable).
   Rejected: a fixed interval (an unfindable item would still be read every few minutes for ever);
   tying the retry to the item's `updatedAt` (Done items do not keep fresh evidence in the Store
   and the Store's `UpdatedAt` is receipt-time-contaminated in places, ADR 2573).
2. **Memo of found times.** Every found eligible-at is also kept in `Engine.archive`, independent of
   the Store, and re-seeds the Store entry when it is missing. This makes "read once per daemon
   lifetime" hold whatever evicts the Store entry (hypothesis 2), at no cost when the Store entry is
   present. Memory only: one re-read per item after a restart stays accepted (ADR 068).
3. **Backed-off items are skipped before the budget.** Items that cannot resolve no longer starve
   later uncached items (hypothesis 3, starvation half).
4. **The budget still counts items.** `FetchLabelAppliedAt` does not report page counts, so a
   request-level cap would need a change to the label-time reader, which the issue puts out of
   scope. This is recorded so a measurement of "38 requests per poll against a cap of 20" is not
   misread as the cap failing.
5. **A summary line makes the cause observable.** A poll that fetched, missed, backed off or
   deferred by budget logs `archive-done scan: N done item(s): … cached, … from memo, … fetched
   (… found, … not found, … error), … backed off, … deferred by budget`. It is silent in steady
   state. On Fantasy it settles R1: `from memo` above zero means the Store dropped entries
   (hypothesis 2); `not found` above zero means the lookup returns zero (hypothesis 1); `deferred by
   budget` means a backlog. The first run after this ships answers R1; the backoff and memo make
   the scan correct whichever it is.
6. **No new cooldown reason.** An admission cooldown would need a class in `cooldown_class.go`
   (ADR 2532) and would feed the idle-interval cap. The scan has no admission path to wake, so an
   in-memory map is simpler and cannot make the poll loop wake more often.

## Consequences

- Archive decisions are unchanged: an item archives only once `stage:<Done>:complete` has been
  applied for `ArchiveAfter`, and an unknown time never archives. A found-late item can archive up
  to the current backoff (at most 6 h) later; an item whose label never appears never archives and
  is visible only through the episode log line.
- Operator-visible: `docs/state-machine.md` §6.12 and the CLAUDE.md bullet describe the new order.
  No flag, variable or config key is added.
- Memo staleness: if an operator removes and re-adds the completion label the memoised time is
  stale until restart, as the Store entry already was.

## Tests

- `engine/archive_done_settle_test.go` (`TestArchiveScan_*`): backoff and doubling and cap, one
  episode line, found-after-misses, memo survives Store eviction, error hold, budget not consumed
  by backed-off items, prune, summary line. The backoff and memo tests each assert the
  neutralised behaviour too (`SetArchiveNotFoundBackoffDisabledForTest`,
  `SetArchiveEligibleMemoDisabledForTest`), so they fail with the fix off.
- Sim twin `tests/sim/archive_done_backoff_test.go` over `simgh.ForgetLabelAppliedAt` /
  `SeedLabelAppliedAt`. The sim has no event log or pagination, so it models found, not found and
  the cache, but not event-history size or the ETag cache; those stay with the paged `httptest`
  tests in `github/` (ADR 2670).
