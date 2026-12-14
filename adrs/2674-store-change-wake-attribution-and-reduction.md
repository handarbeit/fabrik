# ADR 2674: Attribute store-change early wakes and drop the ones that only echo the poll

Status: accepted. Amends ADR 2664 decision 7 (wake reasons). Builds on ADR 2080 and ADR 2350
(`OriginProbe` / `OriginLiveRead` never wake), ADR 039 (cycleSet excludes worker lifecycle),
ADR 1716 (wake gate), ADR 2528/2532/2542 (idle-interval caps and deadline timers).

## Context

With #2664's accounting on the Fantasy daemon (dev build 28dc221), busy hours were driven by
early wakes rather than by the configured cadence: 79 polls in one hour, 68 of them started
by a wake. `store-change/other` accounted for 158 requested wakes and 67 polls, and nobody could say
what filled it. It was documented as "neither webhook nor engine", but `Change.Origin` is
set only for label writes, engine status/close/body writes and a few webhook events, so the
bucket also held worker enter/exit, lock acquire/release, the engine's own comments, every
webhook delta that carries no sender, and every reconcile, deep-fetch and status-refresh
apply. Each poll makes a fixed set of reads, so the poll count sets API cost.

## Decisions

1. **`itemstate.Change.Kind`.** The Store tags every `Change` with its mutation type in
   kebab-case (`worker-exited`, `local-lock-acquired`, `item-deep-fetched`, ...), after
   unwrapping `FromProbe`/`FromLiveRead`; the multi-item paths use `board-reconciled`,
   `project-v2-item-edited`, `repo-fanout`, `check-run-completed` and `reset`. The vocabulary
   is exactly the set of Mutation types, a bound that lives in the code and never depends on
   an item, repo or label. `Origin` is **not** re-tagged: `store-change/webhook` and
   `store-change/engine` keep their meaning and their counts.
2. **Reason form `store-change/other:<kind>`.** An `OriginOther` wake is counted under its
   kind; an empty kind is the named residual `store-change/other:unclassified`. The bare
   `store-change/other` key no longer appears. Attribution alone changes no wake or poll count.
3. **Reporting.** `fabrik_health.api_usage.polls.wakes_requested` and `wake_polls` carry the new
   keys with no schema change. New `idle_wake_polls` and `wakes_suppressed` maps are
   `omitempty`. The hourly `[api-usage]` line gains a `wakes[requested ...; polls ...; idle ...;
   suppressed ...]` segment (top five of each).
4. **Idle wake polls.** `Engine.actionSeq` counts engine actions: engine-origin writes, worker
   dispatch, lock acquisition, the engine's own comments and every gate decision that changes the
   recorded hold (a new hold, a changed reason or gate, a hold that lapsed unconfirmed, or a clear
   that removes a standing hold). A gate that only re-confirms a standing hold, or clears a hold
   that is not there, runs on every poll for any item waiting on CI or review and is not counted:
   counting it would make nearly every poll look productive.
   The poll loop samples it around a wake-started poll; if it did not move, the poll is
   counted under `wake-poll-idle:<reason>` for every reason that started it. It is a **lower
   bound** on work (a worker that writes during the poll makes it look productive), so it can
   only hide reduction candidates, never invent one.
5. **Dispositions act only inside the wake observer** (`wake_class.go`). A suppressed change
   keeps its `Fields`, so `newMayNeedWorkObserver` and `cycleSet` admission are untouched. A
   reduction applies only to an `OriginOther` change whose wake bits are a subset of the rule's
   allowed set; any other wake bit keeps the wake. Every reduction has a per-kind per-Engine
   neutralisation (`SetWakeReductionDisabledForTest`).
6. **Initial dispositions come only from what the code proves.** Self-caused dispatch writes
   are dropped; writes applied inside a poll or gate that is already deciding on the item are
   coalesced into a deadline (`noteTimerDeadline`, one configured interval, so the item is
   re-admitted by then even when idle backoff has stretched the interval); everything that may
   reflect an outside change is kept. Anything not proven stays `keep`.
7. **The R3 bound.** A dropped kind carries no information the poll that caused it lacks: the
   dispatching poll applied it, and the worker's exit is a separate, kept wake. A coalesced
   kind is re-admitted no later than `PollSeconds` after the change, through the deadline
   registry, which caps `PollWithBackoff` and re-queues the item into `mayNeedWork` (it is not
   an admission cooldown, so ADR 2096 and ADR 039 hold). Today the same change would have been
   acted on at the next poll that its wake started; the worst case is one configured interval later.
   The bound has two non-production exceptions: the deadline registry is bypassed when
   `SetTimerWakeDisabledForTest` is on (a test seam) and when it holds 20000 entries, and in both
   cases the item stays in `cycleSet` and the periodic re-evaluation covers it. The registry's
   floor is `PollSeconds/2` (at least 1 s), which is never above the `PollSeconds` deadline
   requested here.

## Wake sources and dispositions

| Source (reason) | Kind | Disposition | Why |
|---|---|---|---|
| `store-change/webhook` | webhook deltas | kept | an outside change; the engine must act on it |
| `store-change/engine` | engine label/status/close/body writes | kept | its effects (a column move, a gating label) are what the next poll acts on |
| `store-change/other:worker-entered` | `worker-entered` | dropped | applied by the dispatch that starts the worker; the item is owned until its exit |
| `store-change/other:local-lock-acquired` | `local-lock-acquired` | dropped | taken by the worker the item was already dispatched to |
| `store-change/other:item-deep-fetched` | `item-deep-fetched` | coalesced | applied in a poll or gate already deciding on the item; item stays in cycleSet |
| `store-change/other:local-comment-added` | `local-comment-added` | coalesced | the engine's own comment write-through; effects arrive by webhook or the next poll |
| `store-change/other:worker-exited` | `worker-exited` | kept | the fast path for review, CI and rebase follow-ups; not proven idle |
| `store-change/other:local-lock-released` | `local-lock-released` | kept | frees the item for dispatch; not proven idle |
| `store-change/other:board-reconciled`, `shallow-board-item-updated`, `status-refreshed` | refresh applies | kept | they discover drift GitHub made; delaying them delays real work |
| `store-change/other:<webhook delta kinds>` | `issue-comment-created`, `pr-review-submitted`, `pr-head-sha-updated`, ... | kept | outside changes with no sender attached |
| `store-change/other:unclassified` | residual | kept | stays visible until named |
| `webhook-reliability-lost` | health watch | kept | restores polling cadence; rare |
| `trial-ci-event` | open merge-train trial | kept | ADR 2542: act on a trial's CI verdict within one poll |
| `catch-up-deferral` | catch-up busy bound | kept | the bound is reached by the wake (ADR 2615) |
| `graphql-recovery` | GraphQL back online | kept | legitimate rate-limit-recovery self-wake (ADR 1716) |
| `external` | TUI key, untagged send | kept | an operator asked |
| deadline timers (`noteTimerDeadline`) | review, CI, merge, lock-orphan, coalesced-wake | kept | cap the idle interval rather than send a wake |
| idle-interval caps (`PollWithBackoff`) | short and long cooldowns, open trial | kept | unchanged |

`TestWakeRulesAreDocumentedAndReachable` requires every kind in `wakeRules` to appear in this table in backticks.

## Measurement (to be recorded by the operator)

The implementation could not measure a real daemon: no Fantasy or dev-daemon data is reachable from the
development worktree. The numbers below are therefore **not** claimed and must be recorded
after deploying this build. Nothing here is an invented figure.

Baseline (from the issue, dev build 28dc221, one busy hour): 79 polls, 68 from wake;
`store-change/other` 158 requested / 67 polls; `store-change/engine` 43 / 20.

To record: over one busy hour on the new build, read `fabrik_health.api_usage.polls` (or the
`[api-usage]` line): `from_wake` against `polls - from_wake`, `wakes_requested` and `wake_polls`
per reason, `idle_wake_polls` per reason, and `wakes_suppressed`. Target: wake-started polls
no more than about 2x cadence polls, with stage latency (time from an item becoming actionable
to the engine acting on it) unchanged.

| Window | polls | from wake | cadence polls | top idle reasons | stage latency vs baseline |
|---|---|---|---|---|---|
| (pending) | | | | | |

**Promoting a kind from `keep`.** A kind whose `idle_wake_polls` is close to its `wake_polls`
over several busy hours, and whose change cannot be the first signal of work, may be added to
`wakeRules` as a one-line change with its own neutralisation test and ADR table row. A kind
that cannot be shown safe stays `keep`.

## Consequences

- `store-change/other` readers see the key replaced by `store-change/other:<kind>` entries; the
  residual name is stable.
- Fewer early polls: two wakes per dispatched worker (`worker-entered`, `local-lock-acquired`)
  disappear, and in-poll deep-fetch and engine-comment writes no longer start another poll.
- The kind vocabulary grows with the Mutation types; a new type wakes the poll loop until a
  rule says otherwise.
- Headless runs (no wake channel) register no wake observer, so attribution and reductions are
  no-ops there by construction.
