# `tests/sim` — the simulation test layer

This directory holds a simulated GitHub that Fabrik's engine can be driven
against in an ordinary `go test` run.

It exists because Fabrik had two test layers and nothing between them.

## The three tiers

| | `engine/mocks_test.go` | **`tests/sim`** | `tests/e2e` |
|---|---|---|---|
| What it is | Per-call function hooks | Stateful model, real git backing | Real daemon, real GitHub |
| State across calls | None | Full | Real |
| Multi-poll sequences | No | Yes | Yes |
| Adversarial paths | Hard | On demand | Barely reachable |
| Cost per run | Milliseconds | Seconds | Claude tokens, GraphQL budget, wall clock, a maintained live test bed |
| Catches wire bugs | No | **No** | Yes |

`engine/mocks_test.go` hands each test a set of hooks — `fetchProjectBoardFn`,
`fetchLinkedPRFn`, `fetchCheckRunsFn` — and the test hand-builds the exact
snapshot it wants the engine to see. Nothing carries across poll cycles, so no
test in `engine/` can assert a *sequence* of transitions. The engine is a state
machine; that layer can only photograph one frame at a time.

`tests/e2e` drives a real fabrik daemon against real GitHub, real Claude
workers, and real review bots. It is the only place a multi-poll sequence runs
end to end, and it costs real money and wall-clock time to find out.

The consequence was that every state-machine behaviour — label lifecycles,
conjunctive gates, settle-scan escalation and its `MaxRetries` cutover, cycle
limits, restart recovery — was either asserted one frozen frame at a time, or
cost a live e2e run. Adversarial paths (confirmed CI failure, non-mergeable PR,
API error, engine killed mid-stage) were barely covered at all, because the live
bed cannot be made to produce them on demand.

`tests/sim` is the missing middle: faithful enough that a transition *sequence*
means something, cheap enough to run on every commit.

## What is here

- **[`simgh/`](simgh/)** — a stateful model of a GitHub project (issues, project
  items, PRs, check runs, commit statuses, reviews, labels, comments, blockedBy
  links) implementing the full `engine.GitHubClient` interface, backed by a real
  local bare git repository for everything git can genuinely answer.
- **[`simgh/FIDELITY.md`](simgh/FIDELITY.md)** — every place the model knowingly
  departs from real GitHub, and what each divergence costs. **Read it before
  trusting a sim-backed test to cover a subtle behaviour.**
- **[`simgh/nonvacuity.sh`](simgh/nonvacuity.sh)** — a mutation sweep that
  neutralises each modelled behaviour and asserts the suite goes red.

## The instrumentation layer

A faithful model is a GitHub stand-in; it is not yet a test *instrument*. Three
capabilities turn it into one, and they are what let a scenario reach behaviour
the live bed cannot be made to produce on demand:

- **Clock-driven schedules** (`simgh/schedule.go`). `SeedCheckRunsAfter`,
  `SeedReviewsAfter` and their siblings enqueue a mutation for a future instant
  on the injected clock — "CI goes red thirty minutes in", "the reviewer
  responds on the third poll". Sequencing is driven by the clock rather than by
  a read count, because **one poll is not one read**: `settleAwaitingCIScan`
  reads a SHA's check runs twice in a single poll, and whether it does depends
  on harness configuration. A read-count sequence would not correspond to poll
  boundaries at all.
- **Check suites** (#1822, `simgh/ci.go`, `SeedCheckSuite`/`SeedCheckSuitesAt`/
  `SeedCheckSuitesAfter`). A third SHA-keyed collection alongside check runs and
  commit statuses, on the same clock-driven `ciSchedule`. It is independent of
  check runs by design — the defect it models is a suite `in_progress` while
  every check run that exists is green (a job queued for a runner has no check
  run yet) — and `deriveMergeableState` deliberately ignores it, so a green
  prefix still reads `clean` exactly as GitHub reports. `ci_suite_gate_test.go`
  holds the incident reproduction and its companions.
- **Fault injection** (`simgh/fault.go`). Any `engine.GitHubClient` method can
  be made to fail once, N times then succeed, always, on the Kth call, or only
  for calls matching a predicate. The five settle scans' retry loops and
  `MaxRetries` escalation cutovers are reachable no other way. The error shape
  is the caller's choice and it matters — `simgh/ghfault` supplies the
  rate-limit and abuse-detection shapes the engine classifies specially.
- **An ordered mutation log** (`simgh/mutationlog.go`). Several engine
  guarantees are *ordering* claims rather than state claims, and reading
  terminal labels cannot assert one. It records every intercepted call with its
  outcome — attempts, not just mutations — so "N failures then the success" is
  expressible, and doubles as the harness's debugging output.

Fault injection and the log live in a decorator, `simgh.Instrument(sim)`, which
holds its `*Sim` as a **named field and never an embedded one** — embedding
would satisfy the interface assertion by method promotion and let a forgotten
wrapper silently bypass both instruments.

`Sim.Snapshot`/`Restore` (`simgh/snapshot.go`) round-trip the model, the git
repositories, the fault schedule and the log, so a restart scenario can discard
the engine and rebuild against exactly the state GitHub would have retained.

The seam this layer targets is `engine.NewWithDeps(cfg, GitHubClient,
ClaudeInvoker, *WorktreeManager)`, which accepts substituted dependencies.
`simgh` alone only fills the first of those three — the sections below cover
the rest: a scripted `ClaudeInvoker` (`simclaude/`) and the scenario harness
(`tests/sim`, this package's own top-level files) that wires everything
together and drives it with deterministic poll advancement (#1449).

## Wiring a real Engine against it (`tests/sim`, `simclaude/`)

`simgh` is a faithful GitHub stand-in; the other live dependency
`engine.NewWithDeps` takes is the Claude worker, and a Claude worker does not
merely return a string — it runs inside a real worktree, writes files,
commits, and returns marker-bearing output the engine parses. **`simclaude`**
(`simclaude/invoker.go`) is a scripted `engine.ClaudeInvoker` that does the
real thing: `Invoke`/`InvokeForComments` calls dispatch to a `Script`,
selected by stage name and invocation count, that runs inside the real
`workDir` it's handed. `simclaude.DefaultScript` — used for any stage a
scenario doesn't script — writes a small per-stage marker file, commits it
for real via the `git` binary, and signals completion; `simclaude.ForStage`/
`ForStageComments` let a scenario override that for the stage(s) it cares
about. `simclaude/scripts.go` supplies constructors for the failure shapes
the engine treats specially — `TurnLimitExhausted`, `UsageLimitExit`,
`APIErrorExit`, `PartialOutputThenKilled`, `CommentReviewCompleted` — each
returning the exact `(output, completed, usage, err)` contract
`RealClaudeInvoker` documents for that exit condition, reachable from this
external test package only because `internal/claudeerr` (below) exports the
four error types the engine classifies via `errors.As`.

**`Env`/`NewEnv`** (`env.go`) is the harness: it seeds a repo and project in
`simgh`, wraps it with `simgh.Instrument` (load-bearing for `AdvanceUntil`'s
mutation-log diagnostics below, not just for scenarios that inject faults),
reproduces production's git topology by cloning `simgh`'s backing repo as a
local "origin" — exactly as `ensureBareClone` bare-clones the real GitHub
remote, just with a local filesystem path standing in for the network URL —
and boots a real `engine.Engine` via `NewWithDeps` plus the two production
seams below.

**`RunPoll`/`RunPolls`/`AdvanceUntil`** (`poll.go`) drive the engine
deterministically: each call advances a shared `Clock` by one poll interval,
then calls the engine's `PollOnce` seam. `AdvanceUntil(t, env, cond,
maxPolls)` polls until `cond` holds or `maxPolls` is exhausted, in which case
it fails with the board state and the `simgh.Instrumented` mutation log
attached — a failing scenario is diagnosable from CI output alone, no
re-run needed.

**`FileIssue`/`WaitForProjectStatus`/`WaitForIssueLabel`/`IssueLabels`/
`WaitForLabelAbsent`** (`assertions.go`) are named after
[`tests/e2e/harness.go`](../e2e/harness.go)'s vocabulary — see the mapping
table below for where they diverge.

### Production seams, all additive

None changes any existing call site's behavior; all are documented test
seams, not new capabilities:

- **`Engine.PollOnce(ctx) error`** (`engine/poll.go`) — a thin delegation to
  the existing unexported `poll`, added because the only other driver,
  `Engine.Run()`, loops on a real ticker until its context is cancelled.
  Looping `Run()` against a tiny `PollSeconds` and cancelling after a while
  would reintroduce the wall-clock nondeterminism this harness exists to
  eliminate. `PollOnce` deliberately does not replicate `Run()`'s preamble
  (the cross-process `.fabrik/fabrik.lock` flock, the `pollLogFile` package
  global, startup drift warnings) — see its doc comment for why each of
  those would actively break a parallel test run rather than help one.
- **`internal/claudeerr`** — the four Claude failure-classification error
  types (`UsageLimitError`, `TurnLimitError`, `APIErrorExit`,
  `ResumeFailureError`), moved out of `engine/claude.go` into a leaf package
  that `engine` and `tests/sim` both import and that imports neither —
  mirroring `simgh/ghfault`'s precedent. `engine/claude.go` keeps unexported
  type aliases to the moved types, so every existing construction site and
  every existing `errors.As` assertion in `engine`'s own tests keeps
  compiling and behaving unchanged.
- **`Engine.RegisterObservers() (unregister func())`** (`engine/poll.go`,
  #1592/ADR-1592) — moves the reactive `itemstate.Store` observer
  registration block (`mayNeedWorkObserver`, `InvocationObserver`,
  `StageChangeObserver`, `PushUnblockObserver`, `CommentBreakerObserver`,
  the `cacheImpl`-gated `WebhookHealthObserver` subscription) out of `Run()`
  into its own method — `PollOnce` alone never registered any of them,
  which nothing in this package's coverage happened to depend on until
  #1592's dependency-unblock scenario needed `PushUnblockObserver`
  specifically. **`NewEnv`/`RestartEnv` deliberately do NOT call it by
  default** — see `NewEnv`'s own doc comment: registering it unconditionally
  changes dispatch *timing* for every scenario in this package, since
  `mayNeedWorkObserver`'s cycleSet is a fast-path that bypasses
  `itemMayNeedWork`'s cooldown-based admission gate, and wiring it in
  broke several pre-existing, unrelated scenarios whose own timing
  assumptions predate this observer being reachable from `tests/sim` at
  all. A scenario that needs it — currently `dependency_unblock_test.go`
  (gap 1, for `PushUnblockObserver` itself) and
  `reinvoke_cycle_counters_test.go` (gap 4, for a different reason: see
  that file's own doc comment on `reinvokeCycleCountersEnv` — advisory-mode
  multi-round reinvokes have no other cooldown path back to re-admission
  once `dispatchWithCycleLimit`'s `advancedItems` marking suppresses the
  periodic-re-eval stamp) — calls `env.Engine.RegisterObservers()` itself,
  scoping the timing change to exactly the scenarios that require it.
- **`Engine.UseBoardCacheForTest() (*boardcache.CacheImpl, <-chan struct{})`**
  (`engine/engine.go`, #2080/ADR-2080) — swaps the engine's read client for a
  real `boardcache.CacheImpl` over the shared store (what `New()` wires in
  production; `NewWithDeps` uses the bare adapter), so `poll()` runs the
  probe-driven refresh, and subscribes the production wake observer to a
  buffered channel the scenario can read. **Opt-in** via
  `EnvOptions.BoardCache`, which also turns on simgh's
  `WithClosedPRsOmittedFromBoard` (see `simgh/FIDELITY.md`); every other
  scenario still runs the bare adapter. Used by `probe_drift_test.go`.
  `Engine.SetProbeDriftNeutralisationForTest` switches the #2080 fixes off for
  its non-vacuity check.
- **`Engine.PollWithBackoff(ctx, configuredInterval) (PollBackoffResult, error)`**
  (`engine/poll.go`, #1592/ADR-1592) — moves `Run()`'s `doPollCycle` closure
  body (the REST/core rate-limit hard gate, `poll()` itself, idle-timer
  bookkeeping, GraphQL rate-limit hysteresis, the resulting effective
  next-poll interval) into its own method, returning only the computed
  `NextInterval` a caller needs to reset its own ticker. `backoff.go`'s five
  pure functions had no call site outside that closure, so `PollOnce` alone
  never reached any of them. The five backoff-state locals the closure held
  became `Engine` fields (`backoffPrevMultiplier` etc.), mirroring
  `idleStart`'s own precedent, since the method must now be callable
  repeatedly across successive polls from a test.
- **`Engine.RunStartupCleanup()`** (`engine/worker_liveness.go`,
  #1592/ADR-1592) — delegates, in order, to the five one-shot startup
  recovery scans `Run()` has always run once, immediately after its first
  successful poll cycle (`runStartupCleanup` and four siblings) — all
  unexported and `Run()`-only, so `PollOnce` alone never reached them
  either. A scenario calls this once after `RestartEnv` rebuilds the
  `Engine`, mirroring where `Run()` calls it in production.

See `adrs/1592-sim-bed-backoff-and-startup-cleanup-seams.md` for the full
rationale on the three newest seams, including the one behavior widening
that rode along with `PollWithBackoff`'s extraction (the REST hard gate now
compares against `e.now()` instead of `time.Now()` — byte-identical in
production, since `e.now()` falls back to `time.Now()` when no `Clock` is
injected, and necessary for the gate to be observable at all from a
`tests/sim` scenario's injected `Clock`).

Plus one **engine-local clock seam** (`Engine.Clock`/`SetClock`/`now()`,
`engine/clock.go`), structurally identical to `simgh.Clock` so a scenario can
share one `tests/sim.Clock` instance across both via `simgh.WithClock` and
`Engine.SetClock`. Its scope is narrow and specific: most timing gates
(`FABRIK_REVIEW_WAIT_TIMEOUT`, the CI settle scan, the Done-archive scan) are
anchored on a `GitHubClient`-read timestamp (`FetchLabelAppliedAt`) that
`simgh` already controls with no engine change — this seam covers only the
genuinely in-memory timing `simgh` cannot reach: `itemstate.CooldownAt`
(dispatch-suppression cooldowns) and the `#1314` label-applied-at
write-through cache (`recordLabelAppliedAtNow`, discovered while building the
AC6 review-timeout scenario — see `engine/clock.go`'s doc comment for the
full story). See `adrs/1449-sim-harness-engine-seams.md` for the complete
rationale on all three seams.

### What this harness cannot avoid: real wall-clock time

Not everything is clock-controllable. `poll()` dispatches each item's work to
a background goroutine and returns immediately — part of that goroutine's
real behavior is genuinely real-time-bound, independent of the injected
Clock:

- **The multi-instance lock-verify delay** (`engine/item.go`'s
  `lockVerifyDelay`, a real 2s `time.Sleep`) exists to let a *different
  Fabrik process* observe a competing lock — there is nothing for a Clock
  seam to represent here, since it's about wall-clock scheduling across
  processes, not simulated time.
- **The stage retry cooldown** (`processItem`'s `time.Since(lastAttempt) <
  cooldown` check, `cfg.PollSeconds*10` = 10s at this package's default) is
  stamped via real `time.Now()`, deliberately outside the Clock seam's scope
  (see `failure_shapes_test.go`'s `retryCooldownPolls`).

`RunPoll` originally paused for a small, fixed real duration (`workerYield`,
100ms) after every `PollOnce` call so these background goroutines got real
wall-clock time to progress. **Finding (#1450 follow-up, PR #1538/CI run
31459112834):** a fixed pause is not a reliable proxy for "the worker made
progress" under CPU contention — a CI runner failed `TestCIFixReinvokeCycleLimit`
by exhausting its 80-poll `AdvanceUntil` bound, while the same test passed
reliably in local runs. A starved worker goroutine needs more real time per
poll than a fixed sleep assumes, and a poll-count bound has no way to detect
that; it was never a scenario problem, it was a harness problem — the layer
built to remove wall-clock nondeterminism had wall-clock nondeterminism in
its own advance primitive.

The fix is a new engine test seam, `Engine.HasInFlightWorker()` (the same
liveness signal production's own idle-upgrade and shutdown-pause logic treat
as authoritative — `engine/poll.go`'s `dispatched == 0` branch, `shutdown.go`'s
`inFlightSnapshot`), and `RunPoll` now waits for the *dispatched worker's own
completion* rather than a guessed duration whenever a poll cycle actually
dispatched something: `waitForWorkerQuiescence` polls
`Engine.HasInFlightWorker()` at a 5ms interval, bounded by a 180s safety
timeout that fails the test loudly (not a silent proceed) if a worker is
genuinely stuck. This restores the poll-count bound's meaning regardless of
runner load, and tends to be *faster* for the common case (a scripted
`simclaude` response returns synchronously, so most dispatches quiesce in
well under 100ms). A poll cycle that dispatches nothing still takes the old
fixed `workerYield` path — several existing waits (`retryCooldownPolls`, the
real 10s stage-retry cooldown) depend on that wall-clock floor to make a real,
non-Clock-seamed cooldown elapse across "nothing to do" polls, the same way
it would in production; only the previously load-sensitive dispatched-worker
case changed. (The safety timeout started at 15s and was raised to 60s after
an initial validation pass on this same machine — already under severe
external load, see below — produced two spurious timeouts of its own when
the full package's ~30 `t.Parallel()` scenarios ran concurrently under
`-race`; both passed cleanly in isolation, confirming scheduling contention
rather than a logic bug, and a "generous" bound has to survive the condition
it exists to be robust against. It was raised again, to 180s, after load
averages of 15–40 on the gate host pushed a merge-train scenario past 60s in
three pre-gate runs.) See `poll.go`'s doc comments for the full
detail. This is still the dominant contributor to this package's own
runtime; see Runtime below.

## Lost label writes (#2551)

`simgh.Sim.DropLabelWrite(kind, label, times)` makes the next `times` label adds
(`LabelEventLabeled`) or removals (`LabelEventUnlabeled`) of `label` return success
without changing the issue: no label change, no event, no `updatedAt` bump. It is
the only fault that expresses a write that was *reported* successful but did not
stick, as opposed to a failed one. `label_divergence_test.go` uses it for the two
shapes of ADR 2551: a lock add not held while the worker runs, and a completion-label
removal not held during a rework. Both act from inside the worker script (which runs
synchronously on the worker goroutine) and apply the contradicting listing with
`reconcileBoard`, so no sleep is involved. Each twin has a neutralised run
(`SetLabelRepairDisabledForTest`, `SetLabelTrustGateDisabledForTest`) that must fail the
positive assertion. The stale-*read* case has no sim fault; it is covered in
`engine/label_repair_test.go` by feeding the Store a lagging listing.

## Vocabulary mapping: `tests/e2e` ↔ `tests/sim` (R5)

The goal is that a reader of a live scenario can read a sim scenario without
relearning. Names and parameter order match [`tests/e2e/harness.go`](../e2e/harness.go)
wherever the semantics permit; every place they don't is listed here, once,
rather than re-explained per function.

| `tests/e2e` | `tests/sim` | What differs and why |
|---|---|---|
| `FileIssue(t, env, repo, title, body, labels...) int` | `FileIssue(t, env, title, body, status string, labels...) int` | No `repo` param — a sim `Env` manages exactly one repo (`env.OwnerRepo`), where the live harness's `Env` manages two (`RepoAlpha`/`RepoBeta`) and must be told which. Folds in `status` — `simgh.SeedIssue`'s `Status` field places the issue on the board in one seeding call, where live `FileIssue` only creates the issue and needs two more calls (`AddIssueToProject`, `SetIssueStatus`) to place it. |
| `AddIssueToProject(t, env, repo, issueNumber) string` | *(none)* | Folded into `FileIssue` above — no separate step needed. |
| `SetIssueStatus(t, env, itemID, columnName)` | *(none)* | Folded into `FileIssue` above. |
| `WaitForProjectStatus(t, env, repo, issueNumber, columnName, timeout time.Duration)` | `WaitForProjectStatus(t, env, issueNumber, status string, maxPolls int)` | No `repo` param (as above). `timeout time.Duration` → `maxPolls int`: the live harness waits on real GitHub's own clock; the sim harness waits on `AdvanceUntil`'s poll count, driven by the shared `Clock` and each `RunPoll`'s worker-quiescence wait, not wall-clock deadlines. |
| `WaitForIssueLabel(t, env, repo, issueNumber, label, timeout)` | `WaitForIssueLabel(t, env, issueNumber, label, maxPolls int)` | Same two divergences as above. |
| `WaitForLabelAbsent(t, env, repo, issueNumber, label, timeout)` | `WaitForLabelAbsent(t, env, issueNumber, label, maxPolls int)` | Same. |
| `IssueLabels(t, env, repo, issueNumber) []string` | `IssueLabels(t, env, issueNumber) []string` | No `repo` param (as above); otherwise identical. |
| *(none)* | `WaitForIssueClosed(t, env, issueNumber, maxPolls int)` | New — no live-harness equivalent. Added because AC1 requires driving to "a closed issue in the Done column," and every scenario in this package needs to assert that explicitly rather than infer it from a label. |
| *(none)* | `RunPoll(t, env)` / `RunPolls(t, env, n)` / `AdvanceUntil(t, env, cond, maxPolls)` | New — the live harness has no equivalent because it never drives poll cycles itself; it waits on wall-clock timeouts against a daemon it doesn't control. This is R4's deterministic poll-advancement vocabulary. |

## Sim parity registry: the live → sim mapping (#1933)

**The authoritative live → sim mapping is
[`tests/e2e/registry/registry.json`](../e2e/registry/registry.json)** — one entry
per live e2e scenario test (a top-level `Test*` in `tests/e2e/*_test.go` whose
body calls `LoadEnv(t)`), keyed by test name. It is checked in `go test ./...`
(`tests/e2e/registry`, no build tag), so it cannot drift: an unmapped live test, a
stale entry, a dangling sim reference or a malformed entry fails the build.
The e2e gate runner (`scripts/e2e/run.sh`, a shim over `tests/gate`) prints a one-line summary from it before the live legs start
(`sim parity: N covered, M live-only, K gap`).

Each entry's `parity` is exactly one of:

- **`sim`** — `sim` lists the top-level `Test*` function(s) in `tests/sim` (this
  directory only, not `simgh`/`simclaude`/`ghfault`, and not unit tests elsewhere)
  that cover the same engine path. A `t.Run` subtest cannot be referenced; cite its
  parent and say so in `note`. Only *existence* is enforced — whether the sim test
  really asserts the same behaviour stays a review judgement.
- **`live-only`** — no sim twin, with `live_only_reason` from a fixed vocabulary:
  `model-judgement` (depends on what a real model decides), `wire-format` (the
  shape of a GitHub request/response — see the wire-contract layer), `review-bot`
  (real external reviewer behaviour), `real-ci` (real Actions/check-suite timing),
  `app-auth` (real App token minting or installation behaviour), or `other` (a
  `note` is required). Use the narrowest reason; `live-only` is never a way to
  retire a live test (ADR-1454).
- **`gap`** — no sim twin and no legitimate live-only reason. Allowed, but counted.
  A unit test elsewhere (e.g. `engine/stage_rework_test.go`) is *not* a sim twin:
  such a test is a `gap`, with the unit coverage named in `note`.

**Rule for adding a live test:** add its registry entry in the same PR (the
completeness test fails without one), and prefer adding the sim twin in the same
PR too. When you add a sim scenario that closes a `gap`, update that entry to
`sim`. When a sim test is renamed or removed, the dangling-reference check tells
you which entries to fix. See `adrs/1933-per-test-registry-and-sim-parity.md`.

### Historical: the per-file coverage matrix (#1450)

> **Frozen — not maintained.** This table was the hand-written, per-*file* mapping
> written for #1450 (30 entries). It has drifted (it predates most later live
> scenarios and lists support files that are not live scenarios), and the registry
> above supersedes it. It is kept only because its prose records fidelity
> limitations that source comments still point at ("see the coverage matrix").
> Do not extend it; add to the registry instead.

| `tests/e2e` file | Status | Sim counterpart / reason |
|---|---|---|
| `smoke_test.go` | Ported | `smoke_test.go` — `TestSmoke_FullPipelineToDone`. Ported before #1450 as part of the harness-building chain (#1449); the reference pattern every later scenario in this package follows. |
| `cruise_test.go` | Ported | `cruise_test.go` — `TestCruiseFullPipeline` (R1–R5). |
| `blocked_on_input_test.go` | Ported | `blocked_on_input_test.go` — `TestBlockedOnInput`. |
| `no_work_needed_test.go` | Ported | `no_work_needed_test.go` — `TestNoWorkNeeded`, carrying forward the `HasPrefix`-not-`Contains` skip-comment discriminator `no_work_needed_marker_test.go` protects live. |
| `no_work_needed_marker_test.go` | N/A | Pure unit test of a string-matching helper (`hasNoWorkNeededSkipComment`), zero live-bed content per its own doc comment. Nothing to port as a separate sim test — its discriminator is carried into `no_work_needed_test.go`'s sim port directly instead of duplicated as a second no-op unit test. |
| `basebranch_test.go` | Ported | `basebranch_test.go` — `TestBaseBranchPipeline`'s core assertions (PR targets the throwaway base branch, no false pause at Implement, review gate clears naturally). Not regression coverage for the #1046/#1047/#1050 GraphQL-asymmetry defect class itself — see `simgh/FIDELITY.md`'s "Linkage and review data are base-branch-independent" entry; `tests/e2e/basebranch_test.go` remains the only coverage of that. |
| `auto_merge_test.go` | Partially ported | `auto_merge_test.go` — `TestYoloAutoMergeLabel`'s train-mode-**off** leg only (train-on is merge-train, separate issue in the chain). The sim proves the engine's *reaction* to a completed native auto-merge (the scenario itself calls `MergePR` to simulate GitHub finishing the async merge) — it cannot prove GitHub would have completed the merge spontaneously, since `simgh`'s native auto-merge is flag-only. See `simgh/FIDELITY.md`'s "Native auto-merge" entry, amended with this port's concrete finding. |
| `landing_head_pin_test.go` | Sim-only | `landing_head_pin_test.go` (sim) — #2342/ADR-2342: a push committed between the gates clearing and the engine's merge request (injected with `FaultTable.BeforeNthCall`) is refused by the model with `gh.ErrHeadMoved` on the auto-merge enable, the direct-merge fallback (including auto-merge refused as already clean, `SeedAutoMergeRefusedClean`) and the merge-queue enqueue; the engine defers silently (no pause / rebase / failure label) and the new head lands pinned to itself — but only after Validate has re-run on it (the landing decision runs the Validate-SHA invalidation rule against the head it just read live; the scenarios assert Validate had run twice at every successful landing write). Non-vacuity: with the model's head checks removed the scenarios fail, and `TestLandingHeadPin_ValidateSHACheckDisabled_LandsTheUnvalidatedHead` shows the unvalidated head landing when `SetLandingValidateSHACheckDisabledForTest` turns the check off. GitHub's real refusal text is covered only by the live `TestLandingHeadPinRefusedOnMovedHead`. |
| `webhook_reconcile_test.go` | Ported — sim twin of live | `webhook_ordering_test.go` — `TestWebhookOrdering_MoveSurvivesLaggingListing`, `_LateEchoDoesNotResurrectLabel`, `_ReplayedSynchronizeDoesNotRegressHead` (#2348, ADR 2348). Webhook payloads go straight to `env.BoardCache.ApplyDelta`; the stale listing is `simgh.LagBoardStatus`; each runs with and without the ordering rule (`Engine.SetObservedOrderingDisabledForTest`) to show it is not vacuous. The sim cannot model GitHub's real read lag or real webhook delivery — the live case adds both. |
| `ci_fix_reinvoke_test.go` | Ported — sim twin of live | `ci_fix_reinvoke_test.go` — `TestCIFixReinvoke` (positive fail-then-pass path) and `TestCIFixReinvokeCycleLimit`, carrying forward #1320's `HasPrefix` comment discriminator and #1323's "force a genuine commit every cycle" non-vacuity design. The live positive path forces its first CI failure with a run-ID acknowledgement nonce the agent cannot pre-empt (#1991); the sim twin covers dispatch, convergence **and the reinvoke prompt's content** (it asserts the `ci-fix-synthetic` comment names the failing check and embeds its output), while live adds what sim cannot see — real Actions annotations (`live-only: real-ci` for that channel; registry entry to follow when #1933 lands). Sim scripts Claude directly, so it needs no pre-emption-proof device. |
| `ci_fix_reinvoke_marker_test.go` | N/A | Pure unit test of a string-matching helper, zero live-bed content per its own doc comment. Discriminator carried into `ci_fix_reinvoke_test.go`'s sim port, same reasoning as `no_work_needed_marker_test.go` above. |
| `conjunctive_ci_review_gate_test.go` | Ported | `conjunctive_ci_review_gate_test.go` — `TestConjunctiveCIReviewGate` (ADR-056 D2) and `TestConjunctiveCIReviewGate_ReviewNeverArrives` (this port's non-vacuity proof for the review-gate half). R3 (a PR comment posted during CI-await still receives its 👀 reaction) is not ported — it is a property of `itemNeedsWork`'s general new-comment admission, orthogonal to the CI/review conjunction under test, and `simgh`'s comment model does not distinguish a PR's own conversation thread from the linked issue's. |
| `review_authority_test.go` | Ported | `review_authority_test.go` — all 5 scenarios (`TestReviewAuthorityReinvokesOnChangesRequested`, `CycleLimitPauses`, `ClearsOnApproval`, `YoloDoesNotBypassBlock`, `AdvisoryRegressionGuard`), label-driven via `review-authority:<mode>`. Reinvoke-dispatch observability substitutes `env.Claude.CommentCallCount` for the live suite's `WaitForLogLine` (sim has no log-line-waiting primitive — see the "no log-scraping primitive" note below). Scope limitation carried from ADR-1258: only the advance gate (`checkReviewGate`) is exercised, never the landing gate (`reviewGateBlocksLanding`), reachable only through a stage literally named `Validate`. |
| `expected_reviewers_test.go` | Ported | `expected_reviewers_test.go` — all 5 scenarios (`TestExpectedReviewersFastAdvance`, `DeclaredWaitsAndReprompts`, `UndeclaredRegressionGuard`, `FastAdvanceComposesWithAuthoritative`, `TestReviewAuthorityDeclaredBotDoesNotDeferHumanEscalation`), label-driven via `expected-reviewers:<mode>`. `DeclaredWaitsAndReprompts` uses the backdated-`StartTime` technique (`timeout_test.go`'s precedent) to fire both bot-reprompt-ladder phases without waiting out real minutes. Surfaced the `SeedReview`/review-request fidelity fix below. |
| `paused_merged_pr_recovery_test.go` | Ported | `paused_merged_pr_recovery_test.go` — `TestPausedMergedPRRecovery`'s 3 sub-cases as `t.Run` subtests (gate=`fabrik:awaiting-ci`, gate=`fabrik:awaiting-review`, no gate). The live test's fixed 45s real-wall-clock sync-barrier sleep has no port — `RunPoll`/`AdvanceUntil` drive the engine directly against synchronous sim state, so there is no board-cache-refetch race to guard against (R2: sim asserts *more*, deterministically). |
| `convergence_race_test.go` | Live-only | Not in R1's target set (R6 assessment only). Its genuine subject — two concurrently-dispatched engine workers racing a server-side atomic auto-merge — is structurally unreproducible: `simgh`'s native auto-merge is flag-only and never resolves spontaneously (see "Native auto-merge" in `simgh/FIDELITY.md`), and its own compare-and-swap window (`FIDELITY.md`'s "A PR retargeted after the gate cleared it") models a different, sim-only mechanism, not GitHub's server-side atomicity. The conflict-*detection-and-recovery* mechanism it also exercises (`checkMergeabilityGate` → `fabrik:rebase-needed` → `dispatchRebaseReinvoke`) was confirmed exercisable in sim in principle — `simclaude.DefaultScript`'s same-path-different-content collision reproduces a genuine same-anchor git conflict for free, with no custom scripting needed to provoke it — but the planned `convergence_recovery_test.go` (a new, honestly-named, narrower scenario for the recovery mechanism only, per R6) was not completed within this port's time budget. Recorded as a follow-up opportunity, not a regression against R1 (this file was never an R1 obligation). |
| `cross_repo_spawn_test.go` | Ported | `cross_repo_spawn_test.go` — `TestCrossRepoSpawn` (positive path) and `TestCrossRepoSpawn_RefusesUnservedTarget` (this port's AC3 non-vacuity proof, the ADR-1419 board-servability companion). Required extending `Env` with opt-in `EnvOptions.SecondRepo` and a new engine test seam, `Engine.RegisterWorktreeManagerForTest` (`engine/engine.go`) — see the harness note below. The parent's Plan-stage spawn declaration is seeded directly (`SeedComment`) rather than produced by a scripted live Plan invocation — see that file's own doc comment for the git-worktree corruption this sidesteps (below). |
| `spawn_base_inherit_test.go` | New (sim-only) | `spawn_base_inherit_test.go` — `TestSpawnChildInheritsParentBase` (#2090: a `base:<branch>` parent's same-repo child carries the label, written before its Status placement per the mutation log, and its PR targets the parent's base) and its `_NonVacuous` control (no parent `base:` → no child label, default-branch PR). No live twin; the live registry is keyed by live tests only. |
| `train_mode_switch_test.go` | Live-only | Per R6: restarts the bed process to force it to re-read `FABRIK_MERGE_TRAIN` at startup — a process-lifecycle property, not a state-machine one. `Engine.PollOnce` drives an in-process engine directly; there is no subprocess boundary for this package to restart. No sim analogue is possible by construction. (The adjacent state-machine question — does an "off" engine ever drain Queued, and does an "on" one land normally — is covered separately by #1452's `mergetrain_mode_test.go`, construction-time rather than restart-time; see the `mergetrain_helpers.go` row below.) |
| `marker_paths_test.go` | N/A | Per R6/the issue body: a static consistency check over the live harness's own path map. Zero live-bed content, no sim analogue needed. |
| `review_failfast_test.go` | N/A | Per R6/the issue body: a pure boundary-condition unit test of `reviewFailFastDue`, zero live-bed content per its own doc comment. |
| `mergetrain_happy_test.go` | Ported | Superseded by a broader combinatorial matrix rather than a 1:1 port: `mergetrain_assembly_test.go`'s all-green subtest covers the happy path directly, and `mergetrain_mode_test.go`'s `TestMergeTrainMode_On` is a second, minimal positive control. See #1452. |
| `mergetrain_bisect_test.go` | Ported | `mergetrain_assembly_test.go` (R2 poison matrix: real-conflict proof, all-green, single poison at first/middle/last position, two independent poisons, a member poisonous only in combination) + `mergetrain_bisect_bound_test.go` (R3: trial counts asserted against `ceilLog2`/`effectiveBisectCap`, cost-cap-honored proof via forced fallback to `landOneAtATime`) + `mergetrain_ejection_test.go` (R5 ejection half: comment wording, `MaxMergeTrainEjections` pause-after-N, no-Queued-without-comment invariant) + `mergetrain_landing_test.go` (R6: `landOneAtATime`/`landSingleton`, plus the `landMergeTrainBatch` asymmetry pin — no live counterpart). See #1452. |
| `mergetrain_restart_test.go` | Ported | `mergetrain_restart_test.go` (sim) — R7's three `reconstructTrainState` routes (orphaned-branch cleanup, resume from a live trial, deferred landing after a merge) via `RestartEnv` (ADR-1451), direct-seeded rather than goroutine-raced against a real kill signal. Building this scenario surfaced and fixed a real `RestartEnv` defect (stale `origin` remote across a restart) — see ADR-1452. See #1452. |
| `mergetrain_runaway_test.go` | Ported | `mergetrain_runaway_test.go` (sim) — `TestMergeTrainRunaway_TripsAndPausesQueuedMembers` plus its own non-vacuity "does not trip with a generous window" subtest. `recordTrial`/`isRunawayTripped` are real-wall-clock-anchored, not `Clock`-seamed, so this cannot fast-forward the rolling window — mirrors the live suite's own small-window real-time trial-cycling technique. See #1452. |
| `queued_comment_eject_test.go` | Sim-only | `queued_comment_eject_test.go` (sim) — #1863/ADR-1863's Queued comment eject: `TestQueuedCommentEject_WorkerInFlight_BatchContinues` (pending signal applied at the worker's checkpoint; the rest of the batch lands), `TestQueuedCommentEject_NotInLiveBatch_EjectedDirectly` (batch-cap overflow member), `TestQueuedCommentEject_NonActionableComments_NeverEject` and `TestQueuedCommentEject_FailedReroute_RetriesNextPoll`. `tests/sim` never wires in `boardcache.CacheImpl` or the reactive observers, so the scenarios call `Engine.RegisterObservers` and the `SimulateCacheStatusWriteThroughForTest` seam to stand in for the cache's status write-through (otherwise the rerouted member is never re-admitted), start the sim `Clock` at real now (`mergeTrainEnvOptions.StartTime`) so the awaiting-ci backstop does not fire, and hold the CI verdict back 100ms so the scan's pending signal is always set before the worker's checkpoint. |
| `mergetrain_singleton_catchup_test.go` | Sim-only | `mergetrain_singleton_catchup_test.go` (sim) — #2044/ADR-2044's singleton catch-up: a behind singleton is caught up on its own branch (merge commit, `MergePRAtHeadSHA` on the caught-up head, no draft PR/trial); `singleton_catch_up: off` keeps the trial; a bot review of a *pure* catch-up neither ejects nor holds; a review of a conflict-edited catch-up ejects as usual. Uses `startCatchUpCISeeder` (checks and reviews seeded when the member branch head moves) and `pollWithoutWaiting` (RunPoll waits for worker quiescence, which a worker held mid-CI-wait never reaches), and `simgh.SeedReviewThreadCommentAt` for per-commit thread attribution. |
| `mergetrain_resume_test.go` | Sim-only | `mergetrain_resume_test.go` (sim) — #2051/ADR-2051's persisted merge-train runs on the **asynchronous driver** (`mergeTrainEnvOptions.AsyncTrain`; every other merge-train scenario keeps the synchronous driver, whose "whole episode inside one poll" assertions predate it): a restart mid-trial resumes the same trial PR and lands it with no second trial; a restart mid-bisection opens the same next half (same total trial count as an uninterrupted run); a trial with no CI progress is surfaced by the poll right after its deadline; a corrupt record and a member paused while down fall back to a fresh train. `RestartEnv` hands the persisted state directory (`Env.TrainStateDir`) to the rebuilt Engine. |
| `mergetrain_redsingleton_test.go` | Ported | `mergetrain_redsingleton_test.go` (sim) — the #1440/#1545 red-singleton-reroute shape (R2's mandatory batch-size-1 red case), plus R9's two reroute-off-holding scenarios (state-transition dispatchability via `fabrik:revalidate`; failed-reroute ordering via `Instrumented.Log().Precedes`, no comment/count on failure). See #1452. |
| `mergetrain_autorepair_test.go` | Sim-only | `mergetrain_autorepair_test.go` (sim) — #2045/ADR-2045 red-singleton auto-repair: a lone member whose combined Validate is red is rerouted to Validate and re-entered by the engine (no pause) with the train's diagnostic in `.fabrik-context/merge-train-repair.md`; once that Validate completes it re-queues and lands. Neutralised by `max_train_auto_repair_attempts: 0`, which keeps the ADR-1545 pause. Uses `RegisterObservers` + `cacheWriteThrough` for the status write-through the sim does not wire in. The live red-singleton test runs with auto-repair disabled on the bed and keeps asserting the pause. |
| `mergetrain_overlap_test.go` | Sim-only | `mergetrain_overlap_test.go` (sim) — #2047/ADR-2047: overlapping members (same path, different hunks) are batched apart and the deferred one stays Queued, unrerouted; `merge_train_overlap_ignore` lets lockfile-sharing members batch; after a landing a genuinely conflicting Queued member is rerouted to Validate (`fabrik:rebase-needed`, not paused) while one that overlaps but merges cleanly is left alone. Each is paired with a neutralised twin (`SetMergeTrainOverlapDisabledForTest` / `SetMergeTrainInvalidationDisabledForTest`). No starvation scenario: the sim orders Queued members by issue number, so a member cannot be deferred repeatedly behind earlier-ordered arrivals; `engine/merge_train_overlap_test.go` drives the guard. Changed files come from real git via `simgh.FetchPRFiles`. |
| `merge_gate_recheck_test.go` | Sim-only | #2096/ADR-2096 (mentioned for context: #1943): a Validate-complete yolo item with pending CI and no `fabrik:awaiting-ci` (seeded directly — the incident's route into that state is not reproducible) is claimed by the merge gate; CI flips green by clock alone (`SeedCheckRunsAt`, same check-run ID — no label, no `updatedAt` change, asserted each poll) and the item lands within two polls instead of after the 10 × `poll` periodic re-evaluation. Neutralised by dropping the `merge-unsettled` cooldown stamp in `handleMergeAndCIGates` (the test then fails: "landed 7 polls after CI went green"). The consume-once and per-baseline backstop twins are unit tests in `engine/admission_cooldown_test.go`. |
| `mergetrain_helpers.go` | Ported | `mergetrain_helpers.go` (sim) — `mergeTrainStages`/`mergeTrainEnv`/`QueueMember` (mirroring the live file's own idiom) plus `startTrialVerdictSeeder`, the per-SHA poison-declaration mechanism this port's real-git approach needed and the live suite does not (it observes real CI, sim scripts it) — see ADR-1452. Also carries R4's scripted-conflict-resolution `CommentScript` builders (`mergetrain_conflict_resolution_test.go`'s three failure shapes: unresolvable-eject, usage-limit-no-eject, mixed-mode-premature-commit — no live counterpart, since the live suite exercises a real Claude resolver rather than scripting its failure modes) and R8's mode on/off regression guard (`mergetrain_mode_test.go` — a construction-time property in sim, distinct from `train_mode_switch_test.go`'s bed-restart/config-reread property, which stays live-only — see that file's own row above). See #1452. |
| `doc.go` | N/A | Package doc comment only, no scenario content. |
| `harness.go` | N/A | Support/harness code (the live assertion vocabulary this package's `assertions.go`/`poll.go` are deliberately named after), not a scenario itself. |
| `lifecycle.go` | N/A | Support/harness code (bed start/stop, `.env` readers), not a scenario. |
| `harness_test.go` | N/A | Pure unit tests of `jitterWithRand` (`TestJitterWithRand*`) — no GitHub or Claude involved. |
| `review_authority_helpers.go` | N/A | Support code for `review_authority_test.go`/`expected_reviewers_test.go` (`seedReviewGateItem`/`seedReviewGateItemDraft`). Structural analogue: `tests/sim/review_gate_helpers.go`. |
| `README.md` | N/A | Documentation, not a scenario. |
| `testdata` | N/A | Fixture data directory, not a scenario. |

### A log-scraping primitive has no sim analogue, and doesn't need one

The live suite's review-authority/expected-reviewers scenarios assert a
reinvoke *dispatch* (as distinct from its side effects) via `WaitForLogLine`
against the engine's own log output — there is no other way to observe that
decision on a live bed. `tests/sim` has no equivalent primitive, and this port
did not add one: `env.Claude.CommentCallCount(stageName)` incrementing is a
strictly stronger, race-free, GitHub-observable-equivalent signal that
`InvokeForComments` was actually called for that stage, and every scenario
that needed the live test's log-line assertion uses it instead.

### Harness note: multi-repo `Env` needs its own `WorktreeManager` per repo

`EnvOptions.SecondRepo` (added for `cross_repo_spawn_test.go`) sets
`cfg.Repo = ""` to mirror production's multi-repo instance topology. This
exposed a real gap in `NewWithDeps`: its `worktrees` parameter registers at
most one `WorktreeManager`, keyed off `cfg.Owner+"/"+cfg.Repo` — for a
single-repo `Env` that key equals the one real repo under test, so it worked
by construction; for a multi-repo `Env` the key becomes the nonsensical
`"owner/"`, matching no real repo, and *every* repo the engine touches
(including what the test considers its "primary" repo) fell through to
production's dynamic `ensureRepoReady`/`ensureBareClone` path — which tries
to reach the real network. Fixed with a new, additive engine test seam,
`Engine.RegisterWorktreeManagerForTest` (`engine/engine.go`, ADR-1449-style),
that lets a multi-repo `Env` register one pre-built, locally-backed
`WorktreeManager` per repo directly. Single-repo `Env`s are unaffected.

Separately — and still open — a multi-repo `Env` with a **custom, non-default
(non-committing) stage script** for a stage before `Implement` (e.g. a
scripted `Plan` invocation that returns marker text without touching the
worktree) was observed to trigger a reproducible git-worktree corruption
("could not fetch origin", eventually a bare-repo path resolving into
`simgh`'s own internal storage rather than the registered origin) that a
single-repo `Env` with the identical script does not exhibit, and a
multi-repo `Env` using only default (committing) scripts does not exhibit
either. Root cause not identified within this port's time budget.
`cross_repo_spawn_test.go` avoids it entirely by seeding the parent's
Plan-stage spawn declaration directly (`SeedComment`) instead of scripting a
live Plan invocation — see that file's own doc comment. Any future
multi-repo scenario that needs a custom, non-default script on an
early-pipeline stage should be aware of this and prefer the same
direct-seed pattern until the root cause is found.

## Two things make it worth having

**It is stateful.** A mutation is observable by every subsequent read, the way
GitHub behaves. Read projections are computed fresh from the model on every
call and never cached, so that is a structural property rather than something
each test re-asserts.

**It is backed by real git.** Mergeability comes from an actual trial merge of
head into base. `MergePR` writes an actual two-parent merge commit onto the base
ref, and only then flips `merged`. Commits-behind comes from `rev-list`. A fake
that lets a test *declare* mergeability cannot catch a mergeability bug.

## No sim twin for the worker `gh` shim (#2660)

The worker `gh` shim and the spawn-time token refresh (`engine/app_gh_shim.go`,
ADR 2660) have no `tests/sim` twin. The sim injects a `ClaudeInvoker` through
`NewWithDeps` and never builds the real worker environment (`buildClaudeEnv`,
`PATH`, the shim directory) or runs a real worker process, which is the same
reasoning as #2470. The behaviour is pinned instead by `engine/app_gh_shim_test.go`
(a real `sh` shim in front of a fake `gh`, token rotation, every fallback,
argument/stdin/exit-code pass-through, PAT-mode environment identity, the R4
refresh and token-leak checks) and `internal/githubauth/tokenauth_test.go`
(`EnsureFresh`).

## What this layer is permanently blind to

**GraphQL and REST wire correctness.** This is not a gap to be closed later in
this package — it is structural, and worth being blunt about.

`simgh` implements a Go interface. Query documents, mutation names, JSON field
mappings, pagination, and status-code handling are all below it and entirely
invisible.

The concrete example is the `addBlockedBy` regression that shipped broken in
v0.0.66 (see [`../e2e/README.md`](../e2e/README.md)). The bug was a wrong
mutation *name* — a string literal inside a query document. Every
interface-level implementation of `AddBlockedByIssue`, including this one, is
perfectly green against it. A sim-backed suite would have shipped that bug with
full confidence.

Two things close that gap, and neither is replaced by this layer:

- **Wire-contract tests**, covering the query documents themselves.
- **`tests/e2e`**, which is not being retired. It remains the only place the
  whole system runs against the real thing.

Do not read "the sim scenarios pass" as "this works". Read it as "the state
machine behaves, assuming the wire layer does what we think".

**GitHub App auth, beyond dispatch admission.** #1751 gave this layer a way
to construct an `Engine` in App-auth mode and covers the one path that
shipped broken (#1750): the dispatch-admission gate (`resolveRepoAccess` →
`resolveAppRepoAccess`, see "GitHub App auth: dispatch-admission coverage"
below). Everything else App-auth touches remains an honest blind spot here:

- **`checkAllowAutoMerge`'s App-auth skip** (#1750 R5) — under App auth this
  check is a no-op (the real value is unreadable without administration
  scope the App deliberately doesn't request), and nothing in this package
  asserts that skip either fires or stays silent.
- **ADR-1750's first escalation tier** — a hard startup refusal when an
  App-auth installation has zero accessible repos at all
  (`resolveAppAccessibleRepos`'s `noAccessibleReposError` branch) — lives
  entirely inside `New()`, which `NewWithDeps`/`tests/sim` never call by
  design (no real JWT, no network). Structurally unreachable from this
  package, not merely untested.
- **Everything `Run()`-only**: the webhooks-refused-under-App-auth check
  (#1752), the GHES-floor refusal (#1756), the HTTPS git credential helper (#1846), the App-auth
  token refresh loop (`Reconciler.RunRefreshLoops`, #1713), and
  `selfLogin`/`BotLogin` comment-authorship identity — none of these are
  reachable from `Engine.PollOnce`, which is the only entry point
  `tests/sim` drives the engine through.

## Runtime and the `sim` tag decision (R8/AC9)

**This file does not record a current runtime.** `go test`'s own per-package
`ok`/`FAIL` lines report real elapsed time on every run, and
`scripts/sim/run.sh` prints its own total wall-clock time — ask the runner,
not this file. Every previously-recorded figure here went stale, several
within days of being written, and the corrections went stale in turn; a
number in a document cannot track a suite that grows scenarios underneath it.

`tests/sim` carries **no `sim` build tag**: it is part of the default
`go test ./...` (and CI's `go test -race -timeout 5m ./...`), guarded only by
the existing `skipIfNoGit` idiom, exactly like `tests/sim/simgh`.

That decision no longer rests on a runtime threshold, and deliberately so.
R8 originally framed it as "under ~90s, no tag; slower, tag it" — a rule
written when the suite was ~21s and before the live e2e suite's own cost was
being weighed against it. The live suite takes roughly four hours. Against
that, the question is not whether this layer is cheap enough to keep on every
PR; it is how much more coverage is worth adding to it. A pre-gate that
catches a state-machine regression in seconds is worth far more than the
seconds it costs, so the tag decision follows from the layer's purpose (see
`adrs/1454-sim-pre-gate-not-replacement.md`) rather than from a stopwatch.

What *is* worth knowing about cost is structural rather than numeric:
`simgh`'s fidelity comes from real git, so every scenario spawns real
subprocesses, and the merge-train scenarios (#1452) are qualitatively the
heaviest — real repeated `git merge`/push/`gc` work per trial. That pressure
grows with the scenario count, which is why the parallelism cap below exists
and why `mergeTrainSlots` caps concurrent merge-train git activity
independently of `-parallel`. See `adrs/1452-mergetrain-sim-harness-seams.md`
and `adrs/1624-sim-suite-concurrency-and-pregate-dedup.md`.

### Parallelism cap (R1, #1624; ceiling lowered and extended repo-wide, #1677)

`go test`'s default `-parallel` is `GOMAXPROCS` — every core the host has.
On the 28-core machine that produced #1624, that meant dozens of concurrent
`t.Parallel()` scenarios each spawning real `git` children at once:
high-concurrency `fork/exec` from a heavily multi-threaded Go process, which
manifested three ways — a wedged `fork/exec` that stranded a scenario's
`gitMu` until the suite-wide test timeout, a child `git` process killed
outright (SIGSEGV), and even a `-race` (ThreadSanitizer) runtime abort. None
of that is proportional to how much real work the suite is doing; it's
purely a function of host core count, which made the gate's reliability
depend on which machine happened to run it — a bigger machine made the same
suite *less* reliable, backwards from the intended relationship.

`scripts/sim/run.sh` (the sole entry point both manual runs and
the e2e gate runner's pre-gate (behind `scripts/e2e/run.sh`) go through — see that script's own header
comment) passes an explicit `-parallel "$SIM_PARALLEL"`, defaulting to
`scripts/lib/parallel.sh`'s `default_race_parallel` — **`min(4, host
cores)`** when it was written (since #2228 that is the macOS/non-Linux value;
Linux is `min(16, host cores)`, see below), overridable via the environment — not a flat number: a flat cap
would *increase* concurrent git-spawning on any host with fewer cores than
the cap, versus the previous `GOMAXPROCS`-derived default, so a low-core
host is never worse off than before this change, while every host still
caps at the ceiling regardless of how many cores it has above that.

The ceiling was **lowered from 8 to 4 by #1677**, after #1624's original
`min(8, host cores)` default turned out to still reproduce the TSan
fork/exec SIGSEGV roughly **1 run in 5** on the 28-core host — not reliable
enough for a release gate. `-parallel 4` showed zero SIGSEGVs across
multiple consecutive runs on that same host, at the cost of a longer run
(~661s, over `go test`'s undocumented 10-minute default `-timeout`) — which
is why `scripts/sim/run.sh` now also passes an explicit `-timeout
"$SIM_TIMEOUT"` (default `20m`), so the lower, reliable parallelism value
has room to actually finish instead of looking nonviable against a hidden
default.

**The ceiling is now per OS (#2228, ADR 2228).** The 4 above was measured on
macOS. On Linux (GitHub Actions `ubuntu-latest`, x86-64, 4 vCPU; 15 runs, five
each at 4, 8 and 16) every `-race` run was clean at every level and the wall
time fell from ~405 s at 4 to ~182 s at 16, so `default_race_parallel` is
`min(cores, 16)` on Linux and `min(cores, 4)` elsewhere. The crash is treated
as macOS-specific; CI re-validates the Linux value on every PR. Sharding the
sim across CI jobs was measured and rejected in the same ADR.

**This now also applies to a bare `go test -race ./...`** (CI's own
`go test` step, REQ3/REQ4, #1677; `scripts/cut-release.sh` step 4 ran one too
until v0.0.84, when the local race run was removed) — the previous version of this section stated the cap did *not*
apply there, reasoning that CI's 2–4-core runners never hit this class of
contention. That reasoning held for CI while the ceiling was 4 (a no-op on
2–4-core runners); since #2228 CI's Linux value is 16 and is measured, not
assumed. It never held for a bare `go test -race ./...` run by hand on a
high-core-count release-cutting workstation, which exercises the exact same
`tests/sim` package as `scripts/sim/run.sh` and is just as capable of
reproducing the SIGSEGV — confirmed during the same v0.0.81 release cut
that motivated #1677. Both invocations now source
`scripts/lib/parallel.sh` and pass `default_race_parallel`'s value
explicitly, so there is one shared cap, not three drifting ones, across
`scripts/sim/run.sh`, `cut-release.sh`, and CI.

Measured before/after on the 28-core machine that produced #1624
(`scripts/sim/run.sh --all`, `-race`): capping `-parallel` at 8 (from an
unbounded `GOMAXPROCS`=28) showed no material regression, comfortably within
this suite's normal run-to-run variance, while removing the
unbounded-parallelism condition #1624 traces the hang/SIGSEGV/TSan-abort
trio to — the uncapped case's real cost is not a fixed number anyway, since
it also *occasionally hangs to the 10-minute suite timeout* per #1624's own
evidence. Per R6 (#1624), the specific before/after wall-clock figures are
deliberately not recorded here — run `scripts/sim/run.sh --all` to see this
run's own total, per the section above. `scripts/sim/run.sh` also reaps `go test`'s
process group on exit/interrupt (R3, #1624) so an aborted run can't leave
orphaned `sim.test` processes running; see that script's own header comment.

## Settle-scan inventory and recovery-machinery coverage (#1451)

#1451 added the sim layer's first coverage of the engine's recovery
machinery: settle-scan retry-and-escalation, cycle-limit termination, engine
restart across a real process-state boundary, partial-mutation-sequence
recovery, and the account-wide Claude-limit path — the class of behavior the
live e2e bed structurally cannot provoke on demand (a repeatedly-failing
GitHub call, an engine kill at a specific instant, a real usage-limit hit).

### R1 — settle-scan inventory

The in-scope set is defined by property, not enumeration (see the issue's
own R1 text): every per-poll settle scan that owns a `fabrik:awaiting-*`
label and escalates to `fabrik:paused` after `MaxRetries` sustained
failures of the underlying GitHub call. Seven scans match on the `main`
this issue was built against — if an eighth is ever added without a row
here, that is the gap this table exists to make visible instead of leaving
it latent in prose.

| scan function | label | ADR | covering scenario |
|---|---|---|---|
| `settleNoWorkNeeded` (`engine/no_work_needed_settle.go`) | `fabrik:awaiting-done` | ADR-060 | `settle_scan_escalation_test.go`: `TestSettleScan_AwaitingDone`; ordering guarantee: `no_work_needed_test.go`: `TestNoWorkNeeded_AwaitingDoneIsFirstMutation` |
| `settleAwaitingCIScan` (`engine/ci_settle.go`) | `fabrik:awaiting-ci` | ADR-1270 | `settle_scan_escalation_test.go`: `TestSettleScan_AwaitingCI` |
| `settleMergeTrainMemberCloses` (`engine/merge_train_member_close_settle.go`) | `fabrik:awaiting-member-close` | ADR-061 | `settle_scan_escalation_test.go`: `TestSettleScan_AwaitingMemberClose` |
| `settleNonDefaultBaseCloses` (`engine/close_nondefault_base_settle.go`) | `fabrik:awaiting-close` | ADR-1097 | `settle_scan_escalation_test.go`: `TestSettleScan_AwaitingClose` |
| `settleChildPlacement` (`engine/spawn_settle.go`) | `fabrik:awaiting-placement` | ADR-062 | `settle_scan_escalation_test.go`: `TestSettleScan_AwaitingPlacement` |
| `settleAwaitingAdvanceScan` (`engine/advance_settle.go`) | `fabrik:awaiting-advance` | ADR-1422 | `settle_scan_escalation_test.go`: `TestSettleScan_AwaitingAdvance` |
| `settleRunawayGuardAlertScan` (`engine/runaway_alert_settle.go`) | `fabrik:awaiting-runaway-alert` | ADR-1533 | `settle_scan_escalation_test.go`: `TestSettleScan_AwaitingRunawayAlert` |

Explicitly out of R1's scope, and why (mirrors the issue's own Scope
section):

- `settleQueuedReviewFindings` (ADR-1208) — merge-train-specific; #1452's own
  scope covers the *standalone-validation-failure* reroute-off-Queued cause
  (`ejectRedSingleton`/`rerouteQueuedMemberOffHolding`, R9,
  `mergetrain_redsingleton_test.go`), which is `settleQueuedReviewFindings`'s
  structural sibling but not the same scan — the *PR-review-finding* cause
  `settleQueuedReviewFindings` itself owns (`ejectQueuedMemberForReviewFindings`,
  ADR-1208) remains untested at the sim layer, left as a follow-up. (The
  same scan's *comment* cause, #1863/ADR-1863, is covered —
  `queued_comment_eject_test.go`; see its row below.)
- `settleClaudeLimitLabelSweep` / `settleClaudeLimitClearRequests` — no
  `MaxRetries` counter, no escalation arc; covered under R5 instead (below).
- `fabrik:awaiting-review` / `fabrik:awaiting-input` — not settle-scan-owned
  in the R1 sense; the review gate and the blocked-on-input pause own them
  respectively.

Six of the seven scans are covered via direct-seed + fault injection (seed
the marker label plus minimal item state, fault the one call the scan
retries) — no full pipeline dispatch needed. `settleAwaitingCIScan` is the
exception: it runs the full `catchUpPhase1Handlers` chain, so its coverage
uses a real `wait_for_ci` stage and a genuine linked PR instead.

### R2 — cycle limits

| cycle limit | pause function | covering scenario |
|---|---|---|
| Review | `pauseForReviewCycleLimit` | `review_authority_test.go`: `TestReviewAuthorityCycleLimitPauses` (pre-dates #1451; satisfies R2/AC3 for this gate) |
| Rebase | `pauseForRebaseCycleLimit` | `cycle_limit_test.go`: `TestRebaseCycleLimit` |
| CI-fix | `pauseForCIFixCycleLimit` | `ci_fix_reinvoke_test.go`: `TestCIFixReinvokeCycleLimit` (pre-dates #1451) |

All three share one dispatch/pause primitive, `dispatchWithCycleLimit`
(`engine/catch_up_handlers.go`) — identical off-by-one boundary semantics
(`cycleCount >= maxCycles` checked before incrementing, so exactly
`maxCycles` reinvokes dispatch and the pause fires on what would be
reinvoke `maxCycles+1`) — so a scenario proving the exact count for one is a
faithful template for the others.

### R3 — restart recovery

`RestartEnv` (`restart.go`, see `adrs/1451-sim-bed-restart-harness.md`)
discards a scenario's `*engine.Engine` and rebuilds one against a
`simgh.Instrumented.Snapshot`/`RestoreInstrumented` round-trip, reusing the
original `Env`'s `WorktreeManager`/`Clock`/`Claude` invoker — a genuine
process-state boundary, not just another poll of the same process.
`TestRestartEnv_RoundTrip` (`restart_roundtrip_test.go`) is its own
foundation test, proving the harness itself before anything is built on
top of it.

Four kill points (`restart_recovery_test.go`): before any completion-label
write; between the two halves of `addCompleteLabelAndRemoveCI`'s label
pair; after a draft PR is created but before `MarkPRReady` lands; and
mid-`spawnChildren` (`AddBlockedByIssue`, shared with R4 below).

### R4 — partial-mutation sequences

See `partial_mutation_test.go`'s own doc comment for the full sequence
table (which steps are recoverable vs. genuinely unrecoverable-as-found).
Two defects were found and pinned rather than fixed, per the issue's
explicit scope — filed as follow-up issues #1582 (`MarkPRReady` failure
never retried, can permanently strand a draft PR) and #1583
(`spawnChildren` retry after an operator un-pause duplicates
already-created children), linked from the covering scenarios' own doc
comments.

### R5 — Claude-limit path

`claude_limit_sweep_test.go`: `TestClaudeLimitLabelSweep` (the account-wide
sweep, isolated from a per-issue redispatch via a bystander issue that
never itself dispatches again) and
`TestClaudeLimitExit_NeverAccumulatesTowardMaxRetries` (2 consecutive
usage-limit hits with `MaxRetries=1` never escalate). Both use
`fabrik:clear-claude-limit` rather than real time, since
`activateClaudeUsageLimit`/`claudeUsageLimitedUntilTime` are anchored to real
`time.Now()`, not this harness's injected `Clock` — see
`claude_limit_sweep_test.go`'s own doc comment. `fabrik:clear-claude-limit`
lifting a usage-limit hold end-to-end was already covered pre-#1451 by
`failure_shapes_test.go`'s `TestFailureShape_UsageLimitExit`.

### R6 — concurrency under `-race`

`concurrency_test.go`: `TestConcurrency_MultiIssueConvergence` — 6 issues,
`MaxConcurrent` equal to the issue count, driven by one shared
`AdvanceUntil` so all six are genuinely interleaved. Deliberately a
single-dispatch pipeline (`failureShapeStages()`), not a PR-creating one —
see that file's own doc comment for two earlier drafts (a 7-stage and a
3-stage pipeline) that each measured 100+ real wall-clock seconds before
landing on the shallow pipeline that actually isolates R6's target
(dispatch/lock/worktree contention), independent of pipeline depth.

## Fidelity-drift policy (R4, #1454)

The sim bed's entire value as a pre-gate (see
`adrs/1454-sim-pre-gate-not-replacement.md`) depends on one property: it must not pass
what live e2e would fail. A sim that does is worse than no gate at all — it manufactures
false confidence at exactly the point where confidence is being relied on to justify
skipping (or later starting) a full live run.

**Rule:** any live-e2e failure that the sim passed is a fidelity bug in the sim, and is
fixed there as well as in the engine.

**Procedure**, when this happens:

1. **File a fidelity issue** describing the divergence — what live e2e caught that the
   sim's scenarios didn't, and why the sim's model (`simgh`) let it through.
2. **Add the scenario to `tests/sim`** so the same class of bug cannot silently pass here
   again — the same porting discipline #1450–#1452 already established for every other
   scenario in this package.
3. **Update `tests/sim/simgh/FIDELITY.md`** — the permanent, deliberate ledger of every
   place `simgh` knowingly departs from real GitHub — with the divergence found and what
   it costs. If you are relying on a sim-backed test to cover something subtle, check
   that file first; if you change the model, update it in the same commit.

This is a release-checklist step — recorded in `scripts/cut-release.sh`'s own header
comment and its live-gate failure message (a platform-level write restriction on
`.claude/skills/cut-release/SKILL.md` blocks recording it there too; see
`adrs/1454-sim-pre-gate-not-replacement.md`'s R4 section) — not something that depends
on someone remembering it after a bad live run. It does not retroactively
cover every gap the sim has — `simgh/FIDELITY.md`'s "Absent"-labeled entries are known,
accepted blind spots, not violations of this rule — it covers the specific, high-signal
case where live e2e actually caught something in production use that the pre-gate should
have caught first.

## Sequence-shaped coverage (#1592)

#1451 covered settle-scan retry-and-escalation, restart recovery, and
adversarial invoker shapes. #1592 covers a different class the sim exists
for just as much: behavior that only manifests **across multiple polls or
across two interacting items**, where reading a terminal label — the
convention every earlier scenario in this package otherwise follows —
cannot distinguish the correct sequence from a wrong one that happens to
land in the same final state. `TestNoWorkNeeded_AwaitingDoneIsFirstMutation`
(pre-dating #1592) is the canonical example this issue generalizes from: the
unit suite executes the same line and cannot say it came first.

The set below is defined by property, not enumeration, matching R1's own
framing and the settle-scan table above's convention: a mechanism belongs
here if the assertion that actually distinguishes correct from incorrect
behavior is an ordering or sequence claim, not a state claim. Four
mechanisms qualified when #1592 was filed; the comment re-entry rework swap
(#2005) is a fifth and the mid-Validate `fabrik:yolo` removal (#2006) a sixth — if a seventh is ever added without a row here, that is the
gap this table exists to make visible instead of leaving it latent in prose.

| mechanism | covering scenario | seam needed |
|---|---|---|
| Dependency blocking/unblocking (`PushUnblockObserver`, `engine/observers.go`) | `dependency_unblock_test.go`: `TestDependencyUnblock_OnBlockerClose`, `TestDependencyUnblock_EmptyEdgeListDoesNotUnblockViaObserver` | `Engine.RegisterObservers` |
| GraphQL rate-limit backoff / REST hard gate (`engine/backoff.go`) | `backoff_test.go`: `TestBackoff_GraphQLRateLimitIntervalEscalatesAndRecovers`, `TestBackoff_RESTHardGateSkipsPollUntilReset` | `Engine.PollWithBackoff` |
| Stale-worker-label reaping (`forEachStaleUnworkedItem`, `engine/worker_liveness.go`) | `stale_worker_reap_test.go`: `TestStaleWorkerReap_OrphanedLockAndEditingLabels` | `Engine.RunStartupCleanup` + `RestartEnv` |
| Review/no-op reinvoke-cycle counters and their interaction (`ReviewCycleDecremented`/#1045/ADR-1518, `NoOpCommentCycles`/#1555) | `reinvoke_cycle_counters_test.go`: `TestReviewCycleDecremented_NoCommitRefundsIndefinitely`, `TestNoOpCommentCycles_TripsBreakerAndResetsOnProgress`, `TestReviewCycleVsNoOpCommentCycle_Invariant` | no new engine seam, but reuses `Engine.RegisterObservers` — see that file's own doc comment |
| Comment re-entry rework label swap (`beginStageRework`/`endStageRework`, ADR-1802) — the live `TestCommentReentryShowsReworking`'s twin | `comment_reentry_rework_test.go`: `TestCommentReentryShowsReworking_CompletingExit`, `TestCommentReentryShowsReworking_NonCompletingExit` | `simgh.Sim.LabelEvents` (state-change-only label-event log; the mutation log cannot tell a real `labeled` event from a no-op re-add) |
| Live re-read of autonomy labels at the landing decision (`refreshAutonomyLabels`, ADR-1769) — the live `TestYoloRemovedMidValidateBlocksMerge`'s twin | `yolo_removed_mid_validate_test.go`: `TestYoloRemovedMidValidateBlocksMerge_NoWaitForCI`/`_WaitForCI`, each with a `_PositiveControl` (same setup, yolo retained, must merge). The `NoWaitForCI` twin is the discriminating one: the decision runs in `handleStageComplete` on the dispatch-time snapshot, so short-circuiting `refreshAutonomyLabels` makes it fail. The sim board is refetched every poll, so the `WaitForCI` twin (the live bed's shape, decided in `runCatchUpPhase2`) guards the end-to-end outcome and only fails if the catch-up autonomy gate itself is defeated — the same limit the live test documents. Train-off only (mode-invariant: no autonomy label returns before the `advanceToQueued` fork). | none — `Sim.RemoveLabelFromIssue` called from a scripted `ForStage` worker, which runs synchronously, so the removal strictly follows dispatch and precedes `handleStageComplete` |

### Gap 1 — dependency blocking and unblocking

`PushUnblockObserver` fires on two distinct, asymmetric paths (R2): Path 1
(a blocker's own `StateChanged`, scanning the store for dependents) and
Path 2 (`BlockedByChanged` on the dependent's own snapshot, which
deliberately declines to act when the new `BlockedBy` list is empty —
ADR-1419's protection against a stale-empty cache falsely unblocking an
issue). `TestDependencyUnblock_OnBlockerClose` drives the close-and-unblock
sequence; `TestDependencyUnblock_EmptyEdgeListDoesNotUnblockViaObserver`
proves the empty-list guard holds and that recovery instead falls to the
`dep-blocked` cooldown-gated pull path in `checkDependencies` — the
behaviour #1453's chain work hit in practice.

`dependency_unblock_test.go`'s own doc comment records a `tests/sim`-only
wrinkle surfaced while writing the close-and-unblock scenario: without
`boardcache.CacheImpl` (which `tests/sim` deliberately never wires in — see
`NewWithDeps`'s own doc comment), the store's per-item `IsClosed` field is
kept fresh only for items individually admitted for a deep-fetch, not for
every board item the way production's `runProbeAndDeepFetch` keeps it. A
blocker parked on an `Unmanaged` column that later closes can end up with a
store entry that durably reads `IsClosed()==false` despite genuinely being
closed — no production consequence (this exact race cannot occur once
`CacheImpl` is in the loop), but reachable in this harness. The scenario
routes around it by filing the blocker as a plain repo issue never added to
any project board — never touched by any settle scan, and its real
open/closed state is always available via the dependency edge's own
`State` field regardless.

### Gap 2 — GraphQL rate-limit backoff and the REST hard gate

Driven entirely through `Engine.PollWithBackoff` (ADR-1592) — the control
surface question (R3) resolved to `SeedRateLimits`
(`tests/sim/simgh/seed.go`, #1457) over fault injection: `RateLimitStats` is
documented in `simgh/FIDELITY.md` as the one interface method fault
injection cannot fail, and `backoff.go` consumes budget *ratios*, not a
failing call. `TestBackoff_GraphQLRateLimitIntervalEscalatesAndRecovers`
drives the full escalation ladder (`>=10%`: 2x, `>=5%`: 4x, `>=1%`: 6x,
`<1%`: 10x configured interval) plus the two-threshold hysteresis sticky
zone (activates below 20%, clears only above 50%) across successive
`PollWithBackoff` calls. `TestBackoff_RESTHardGateSkipsPollUntilReset`
proves the hard gate skips `poll()` entirely — no `FetchProjectBoard` call
at all — while the REST budget is exhausted, and that a fresh
`SeedRateLimits` call (modelling GitHub's own hourly rollover) resumes it;
simgh's `RateLimitStats` always reports `Reset` relative to the current
injected clock instant, not a fixed timestamp a scenario could wait out.

### Gap 3 — stale-worker-label reaping

`forEachStaleUnworkedItem` reaps an orphaned `fabrik:locked:<user>` or
`fabrik:editing` label left behind when a worker dies mid-dispatch.
`TestStaleWorkerReap_OrphanedLockAndEditingLabels` reuses `RestartEnv`
(#1451) for the genuine process-state boundary the scenario needs — the
label is seeded directly on the pre-restart `Env` (no attempt to kill a
real dispatched goroutine mid-flight, which would be inherently racy to
land deterministically and isn't what `forEachStaleUnworkedItem`'s own
precondition, `Worker() == nil` plus the label present, cares about) —
then `Engine.RunStartupCleanup` (ADR-1592) reaps it on the restarted
engine's first poll. Both seeded issues also carry `stage:<Name>:complete`
from the start, isolating `RunStartupCleanup` as the only mechanism in the
sequence that could touch either label.

Deliberately scoped to the startup-cleanup shape only, not the periodic
`runWorkerDetectorScan` sweep: that scan is real-wall-clock-bound end to
end (`time.Since`, not the injected `Clock`) on both its heartbeat-staleness
and its PID-unset fallback checks, and every `tests/sim`-dispatched worker
has `PID == 0` (`simclaude` never calls `onPIDReady`), routing it
exclusively into the also-wall-clock-bound `StartedAt` branch — reachable
only via a genuine sleep, a narrower and more fragile addition for no real
gain over the startup-cleanup path this issue already needed.

### Gap 4 — the two reinvoke-cycle counters, and the invariant between them

Two distinct, previously-uncovered mechanisms observing the same
`processComments` funnel, plus the interaction between them (R6) — this
issue's largest single piece, requiring no new engine seam (both
mechanisms are reached through the ordinary `PollOnce`/catch-up-handler-
chain path every earlier scenario in this package already exercises). It
does reuse `Engine.RegisterObservers` (ADR-1592), for a reason discovered
only once the scenario was actually driven for more than one round: see
`reinvoke_cycle_counters_test.go`'s own doc comment on
`reinvokeCycleCountersEnv`.

- **4a — `ReviewCycleDecremented`** (#1045, ADR-1518,
  `dispatchReviewReinvoke`'s `after` hook, `engine/reviews.go`): a
  review-reinvoke that lands no new commit refunds its own prior
  `ReviewCycleIncremented` — the forgive-forever guarantee that keeps a
  chatty bot reviewer's non-actionable `COMMENTED` overviews from ever
  accumulating toward `MaxReviewCycles`.
  `TestReviewCycleDecremented_NoCommitRefundsIndefinitely` drives 3 rounds
  at `MaxReviewCycles=1` and proves none of them pause. The other
  direction — a commit-landing reinvoke does *not* refund — is not
  duplicated here: `TestReviewAuthorityCycleLimitPauses`
  (`review_authority_test.go`, pre-dating #1592) already commits a real
  marker file every round via `DefaultCommentScript`, and its own
  exact-`maxCycles`-then-pause behavior is itself the structural proof.
- **4b — `NoOpCommentCycles`** (`checkNoOpCommentCycle`, #1555,
  `engine/comment_noop_breaker.go`): a separate, never-refunded counter
  over the same funnel, resetting to zero (not merely decrementing) on any
  genuine progress. `TestNoOpCommentCycles_TripsBreakerAndResetsOnProgress`
  drives a `[NoOp, NoOp, Commit, NoOp, NoOp, NoOp]` script sequence and
  proves the breaker trips exactly on round 6, not round 5 — the
  round-5-not-yet-paused check is what pins reset-to-zero specifically,
  since a decrement-instead-of-reset regression would trip one round
  earlier while still eventually pausing.
- **4c — the interaction, and this gap's primary deliverable (R6):** the
  invariant that `NoOpCommentCycles`' default (10) is deliberately higher
  than `ReviewCycles`' default (5) *because* one refunds and the other
  never does — stated only in `effectiveMaxNoOpCommentCycles`'s doc comment
  before #1592, with no terminal-state test able to notice a regression
  that collapsed the two thresholds together (the issue would still pause,
  just for the wrong reason and at the wrong count).
  `TestReviewCycleVsNoOpCommentCycle_Invariant` drives one sustained
  no-op-reinvoke sequence through both halves: past `MaxReviewCycles=3`
  without pausing (4a's refund holding), then pausing exactly at
  `MaxNoOpCommentCycles=6` via the no-op breaker specifically — naming
  which limit tripped via each pause comment's own literal prefix, not
  merely that a pause occurred.

Two fidelity notes surfaced while building gap 4, recorded in
`reinvoke_cycle_counters_test.go`'s own doc comments: `simgh`'s
`FetchPRReviews` collapsed same-author `COMMENTED` follow-ups (a fidelity
bug, fixed by #1953: production supersedes a stored `COMMENTED` with a newer
one and only a stored *standing verdict* (`APPROVED`/`CHANGES_REQUESTED`; `DISMISSED` stopped being sticky in #2588) resists it — `latestReviewsByAuthor` now
does the same). A distinct author per round is still harmless but no longer
required; the historical note in `reinvoke_cycle_counters_test.go` predates the fix;
and `dispatchReviewReinvoke`'s `build()` hook captures `headBefore` via
`gitHeadSHA` *before* `processComments` itself calls `EnsureWorktree` (see
`dispatchReinvoke`, `engine/reinvoke.go`), so a zero-Claude-cost
`seedReviewGateItem` construction needs its worktree pre-created
(`preCreateWorktree`) or round 1's own refund is silently skipped — a
confound specific to never having dispatched a real stage for the issue
first, not a defect in the refund mechanism itself.

### Fixture additions

- **`Sim.RemoveBlockedByIssue`** (`tests/sim/simgh/deps.go`, #2385) — the
  interface-level removal behind `fabrik_set_blocked_by`. Like
  `SeedRemoveBlockedBy` it does not bump `updatedAt` (#977); an absent edge is a
  silent no-op. See `simgh/FIDELITY.md`.

- **`Sim.SeedRemoveBlockedBy`** (`tests/sim/simgh/seed.go`) — removes one
  `blockedBy` edge, modelling a human deleting the dependency link directly
  (GitHub UI, or the REST dependencies API). No `GitHubClient` interface
  counterpart: production only ever *adds* an edge (`AddBlockedByIssue`, at
  spawn time), never removes one. Deliberately does not bump the
  dependent's `updatedAt` — mirroring #977's real-API gap, and exactly the
  staleness gap 1's companion scenario needs to exercise the empty-list
  guard rather than the ordinary probe-driven refresh. See
  `simgh/FIDELITY.md`'s own entry for the full rationale.
- **`simclaude.NoOpCommentReview() CommentScript`** — touches nothing in
  `workDir` and signals no progress (`completed=false`, no commit, no
  `FABRIK_ISSUE_UPDATE` body) — the exact shape `processComments`'s own
  `progressed` check treats as a no-op cycle, which both 4a and 4b's
  mechanisms key off. Named distinctly from `DefaultCommentScript`/
  `CommentReviewCompleted` (both of which commit), mirroring
  `simclaude/scripts.go`'s existing naming convention.

## GitHub App auth: dispatch-admission coverage (#1751)

`tests/sim` builds its `Engine` via `engine.NewWithDeps`, which never calls
`resolveGitHubAppAuth` — every sim `Engine` was, until #1751, unconditionally
PAT-shaped (`ghAppAuth == nil`), so no scenario could ever exercise the
App-auth branch of `resolveRepoAccess`. That gap let #1750 — an App-auth
installation token's REST `permissions` object reporting `push: false` for
every field, which the dispatch-admission gate (ADR-1347) then read as
"no write access", gating out every item — ship with the entire sim suite
green.

`Engine.SetGitHubAppModeForTest(accessibleRepos map[string]bool, truncated
bool)` (`engine/engine.go`) closes this without a real JWT, a fake
installation-repositories HTTP server, or any network call. Research
established that `resolveAppRepoAccess` reads only three plain `Engine`
fields at request time (`ghAppAuth`, `appAccessibleRepos`,
`appAccessibleReposReady`/`appAccessibleReposTrunc`) — it never calls a
`*githubauth.Reconciler` method — so the seam is two in-memory field writes,
mirroring the exact pattern `engine/app_repo_access_test.go` already uses
from inside the `engine` package. Call it on `env.Engine` after `NewEnv`
returns, before filing the issue under test.

`github_app_auth_test.go` has two scenarios:

- **`TestGitHubAppAuth_DispatchAdmission_ListedRepoDispatches`** (R3/AC2) —
  a plain item in a repo the installation covers still dispatches at the
  first stage. Non-vacuity: the repo is also seeded, via the existing
  PAT-shaped `Sim.SeedRepoAccess`, with the exact all-false shape that
  caused #1750 (`gh.RepoAccess{CanPush: false, AllowAutoMerge: false}`) —
  the current engine never reads that value once `e.ghAppAuth != nil`, but
  a regression back to unconditionally calling `FetchRepoAccess` would see
  it and fail the dispatch, flipping this test's outcome. Manually
  confirmed by temporarily neutralizing the auth-mode branch in
  `resolveRepoAccess` and observing the test fail, then reverting.
- **`TestGitHubAppAuth_DispatchAdmission_ExcludedRepoBlocksAndWarns`**
  (R4/AC3) — a repo genuinely excluded from the installation's accessible-repo
  list never dispatches, and a `warnings.Record` entry (`Type: "repo_access"`,
  keyed `"repo_access:<owner>/<repo>"`, `Detail` naming the installation ID)
  is asserted directly, not merely inferred from the absence of dispatch.
  Manually confirmed by neutralizing `resolveAppRepoAccess`'s exclusion
  branch and observing the test fail on all three assertions, then
  reverting. Deliberately omits `t.Parallel()`: asserting a real
  `warnings.Load()` read requires pointing the package-level
  `warnings.WarningsPathOverride` global at a `t.TempDir()` path, and every
  scenario in this package's first poll for a new repo already calls
  `warnings.Record`/`warnings.Clear` against whatever that global currently
  holds — running this test concurrently with any `t.Parallel()` sibling
  would be a live `-race` hazard on the global itself, not merely a flaky
  assertion. Go completes every serial top-level test in a package before
  starting the paused parallel batch, so omitting `t.Parallel()` here is
  sufficient on its own.

### App mode without an operator identity (#1893)

The zero-value `Reconciler` `SetGitHubAppModeForTest` installs carries no bot
login, so on its own the App-mode lock identity would be keyed on an empty
slug (the engine substitutes a fallback so it never yields `fabrik:locked:`,
but that is not the identity a real App has). `Engine.SetGitHubAppIdentityForTest(slug,
botUserID, instanceKey)` supplies one; `instanceKey` stands in for the
hostname+directory the lock ID is normally hashed from, so a scenario can model
two local instances of one App. Like `SetGitHubAppModeForTest` it is a seam
only, and `RestartEnv` does not re-apply it.

`NewEnv` still hardcodes `cfg.User = "fabrik-sim-bot"`; under App mode that
value must be *ignored*, so a leak shows up as `fabrik-sim-bot` in a label,
mention or assignee. Three scenarios in `github_app_auth_test.go` cover it:

- **`TestGitHubAppAuth_NoOperator_LockLabelAndMention`** — the lock label seen
  while Specify runs is `fabrik:locked:<slug>-<hash>` (≤ 50 chars, no `[bot]`,
  not the configured user), and the awaiting-input comment mentions the human
  assignee only — not `cfg.User`, not a bot assignee.
- **`TestGitHubAppAuth_NoOperator_MentionsNobodyWhenOnlyBotsAreOnTheIssue`** —
  an issue authored by the App (GraphQL-shaped login, no `[bot]`) with no
  assignees resolves nobody, so the comment carries no `@mention`.
- **`TestGitHubAppAuth_NoOperator_SpawnedChildInheritsParentAssignees`** — a
  spawned child gets the parent's human assignees.

Not covered here (needs real GitHub, see #1861): commit-avatar linking of the
`<id>+<slug>[bot]` email, label creation with the hashed suffix, and GitHub's
422 on an unassignable assignee. Commit identity is unit-tested against real
git in `engine/worktree_extra_test.go` because the sim's `NewEnv` sets the
bare clone's identity itself and never reaches `ensureBareClone`.

Only ADR-1750's second escalation tier (one excluded repo → `warnings.Record`)
is reachable this way — see "What this layer is permanently blind to" above
for the tier and the other App-auth behavior this does not cover.

## Stale board snapshot: `LagBoardStatus` (#1871)

`poll()` reads the board once and can reach merge-train batch formation seconds later,
after the previous worker already moved a member to Done. `simgh.Sim.LagBoardStatus(itemID,
status, labels)` reproduces that lagging read model: `FetchProjectBoard` and
`FetchProjectItemStatusBatch` keep reporting the held Status/labels (and the issue as
open) until `ClearBoardLag`, while the single-node reads (`FetchProjectItemStatus`,
`LookupIssueProjectItem`, `FetchProjectItem`) keep telling the truth — exactly the split
the engine's live-read guard relies on. `RunPoll` waits for worker quiescence, so without
this seam no scenario could dispatch from a pre-landing snapshot.

`mergetrain_stale_snapshot_test.go` lands a member (fast path, then integration PR),
lags the board back to Queued, polls again, and asserts exactly one `Landed via …`
comment. A fresh-formation scenario lands two singletons, queues a third member and lags
both landed members back to Queued, asserting only the genuinely Queued member lands.
Each duplicate scenario also runs with `Engine.SetMergeTrainLandingGuardDisabledForTest(true)`
and must observe the duplicate (non-vacuity). A third scenario merges a member's PR
without the Done move and restarts, asserting the interrupted landing still completes once.
See ADR-1871 and `docs/state-machine.md` §6.28.

`mergetrain_twobase_test.go` (`TestMergeTrainTwoBasesConcurrent`, the twin of the live scenario of the
same name, ADR-1648) queues two members on `main` and two on a seeded `base:<branch>` (via
`QueueMemberOnBase`) before the first poll, then runs exactly **one** `RunPoll` and asserts with no retry
loop that all four land: two distinct merged `fabrik/merge-train/*` PRs, one targeting each base, each
closing only its own partition's members, each base carrying only its own members' files, and no stale
trial branch or open train PR left behind. The single poll is the point — a looser wait would let a
partition that only lands on a later poll pass. Neutralising `groupQueuedByRepoAndBase` (collapse to one
partition) or keying `mergeTrainInFlight` by bare repo instead of `mergeTrainKey` each make it fail. The
in-flight markers themselves are unexported and not read; "independent per-(repo, base) workers" is proven
by proxy (both finish in one poll, distinct trial branches and landing PRs, disjoint member sets).
Fidelity caveat: simgh links PR to issue by head-branch convention, not the base-conditional GraphQL
field, so the live test remains the only cover for that asymmetry.

`mergetrain_batchcap_test.go` (`TestMergeTrainQueuedDeeperThanBatchCap`, the twin of the live scenario of the
same name, #1850 / ADR-1833) seeds **7** clean members against `mergeTrainEnv`'s `MaxBatchSize = 5` before the
first poll (no straddle — the live test's poll-boundary race is closed there by the bed's poll hold/trigger seam, #1978, and does not exist here) and runs exactly
two `RunPoll`s with assertions between. After poll 1 exactly one merged `fabrik/merge-train/*` landing PR
exists, closing the first five; those are Done and closed and the other two are still Queued, unpaused. After
poll 2 a second landing PR closes exactly the remaining two; the two `Closes` sets are disjoint and cover all
seven, there are exactly two `MergePR` calls and two trials (5 then 2), every member has exactly one
`Landed via` comment, and no trial PR is open or closed-unmerged and no trial branch is left. Members are
seeded with `QueueMemberUnplaced` and put on the board with `PlaceQueued` in a **scrambled order**, so the
board's first five differ from the five lowest issue numbers and the ordering assertion can actually fail
(simgh lists the board in insertion order and the pass-through adapter never stamps `StatusEnteredAt`, so
ordering otherwise degenerates to number). `..._SortDisabledPicksBoardOrder` reruns the same fixture with
`SetMergeTrainQueueSortDisabledForTest(true)` and must land the board-order five instead — a permanent
non-vacuity proof of the sort. Neutralising `capBatch` (one batch of 7) or the sort each make the main twin
fail. Limits: the sim cannot reproduce ADR-1833's pre-fix board-cache map-iteration churn (stays covered by
`engine/merge_train_queue_churn_test.go`), and it has no log scraping, so the "batch capped … 7 Queued … max_batch_size=5"
line is proven by proxy (first trial exactly five, second exactly two).

## Guard-testing convention (R1–R4, #1687)

Three times in one working session, a guard (a check that rejects, refuses, or falls
through under some condition) was deletable with no test failing. In every case the
guard's *logic* was thoroughly tested while the *wiring that invokes it* was not — the
neutralization discipline this package's own `nonvacuity.sh` (below) already applies at
package scale, just never asked of an individual guard's own test. None of the three
underlying guards were ever wrong; this is about whether a regression in one would be
noticed, and none would have been caught by reading the tests — every suite looked
thorough until someone actually ran the mutation.

The convention below (R1–R3; R4 is a review-time obligation and lives in the
`review` skill instead) applies identically whether the guard is a Go function
returning `(bool, string)` or a bash function with an exit code and stdout — it is not
specific to this package's own Go-and-`simgh` regime.

**R1 — Assert the reason, not just the outcome.** A test proving a specific guard
rejects must distinguish that guard's rejection from every other possible rejection
reason — e.g. via a shared fixture that makes every earlier condition pass, so the guard
under test is the only thing that can reject, plus an assertion on the returned
reason/error string, not only the boolean/exit-code outcome.

*Worked example:* `engine/merge_train_test.go`'s
`TestSingletonFastPathEligible_BaseNotAncestor_FallsThrough` (part of the
`singletonFastPathEligible` battery, `engine/merge_train.go`) originally asserted only
`eligible == false` — true for *any* rejection. Its own fixture defaulted to zero check
runs, which rejects via an unrelated arm, so deleting the ancestry guard's own
`if behind > 0 { return false }` left the test green: it passed for the wrong reason. The
fix (now in place) rebuilds the fixture so every other guard passes and the ancestry
check is the only thing that can reject, then asserts `strings.Contains(reason, ...)` on
the specific rejection string. Every sibling test in that same battery follows the
identical shape.

**R2 — Make deliberate redundancy accountable.** When a guard is deliberately redundant
with another (defence-in-depth), the code or its test must state how the guard's loss
would be detected. If the honest answer is "it wouldn't," either extract it into a
directly-testable predicate, or record explicitly that it is unreachable-by-construction
and therefore untested.

*Worked example:* the merge train's R8 fail-closed identity check
(`shouldCloseStaleTrainPR`, `engine/merge_train.go`) is deliberately redundant with R7 —
removing either alone changes no observable behavior, which is the point, and which made
the loss of one layer undetectable by outcome alone. It was extracted into its own
directly-testable predicate specifically so it can be asserted in isolation:
`engine/merge_train_test.go`'s test carries the comment "deleting
`shouldCloseStaleTrainPR`'s identity check turns this test red (AC1)" — stating exactly
how the guard's loss would be caught, per this rule.

**R3 — Test the wiring, not only the unit.** Every guard needs at least one test case
where the orchestrator/call site is exercised end to end and the guard's effect is
observable — not only a unit test of the guard's own logic in isolation.

*Worked example:* the e2e gate runner's `CheckCompetingTokenConsumers` orchestrator
(`tests/gate/consumers.go`; it was `check_competing_token_consumers` in `scripts/e2e/run.sh`
before #1994) wraps a well-tested pure detection function (`FindCompetingTokenConsumers`,
the cases in `tests/gate/preconditions_test.go`, ported from the former
`token_consumer_check_test.sh`) but, until #1687, had no test exercising
its own match→refuse path — replacing its body with `return 0` left every existing case
green. The fix added a case that stubs the untestable OS-dependent half
(process discovery) with a canned candidate, then asserts the orchestrator
itself detects the match and exits `ExitPreconditionFailed` — proving the wiring, not
just the detection logic it calls.

**Neutralize before trusting a guard test.** The only way any of the three gaps above
were found was by actually running the mutation the test claims to catch and observing
whether it stayed green — not by reading the test. `tests/sim/simgh/nonvacuity.sh`
applies the identical discipline at package scale (neutralize each modeled `simgh`
behavior in turn, fail loudly if any leaves the suite green); treat a new guard test the
same way before trusting it. The review-time version of this obligation (R4 — state which
mutation a new guard's test catches, and show it turning the test red) is a
`review` skill checklist item, not a sim-bed one, since it's an author obligation
applied during review, not a testing-layer property.

## Running it

```bash
scripts/sim/run.sh                     # on-demand entry point (R8): scenario layer only
scripts/sim/run.sh --all               # full tree (this package + simgh + simclaude + ghfault)
go test -race ./tests/sim/...          # equivalent to --all above, invoked directly
bash tests/sim/simgh/nonvacuity.sh     # the simgh mutation sweep (needs a clean tree)
```

`scripts/sim/run.sh` prints its own total wall-clock time after every run
(R6, #1624) — see "Runtime and the `sim` tag decision" above for why this
file no longer commits a specific number to prose.

The tests use the real `git` binary and skip when it is unavailable, following
the repo-wide `skipIfNoGit` convention.

## Channel events (`channel_events_test.go`, #1968)

Scenarios that drive the real engine through `PollOnce` with the channel hub started through the engine's `StartChannelEventsForTest` seam (and `Engine.SetChannelTimingForTest` to shorten the deriver's debounce), so the validate-settled anchor is exercised against the real gate chain: not emitted at `FABRIK_STAGE_COMPLETE` while `fabrik:awaiting-ci` holds nor while the review gate holds; emitted exactly once when both clear (cruise: `next=waiting-for-human`; yolo: captured before the same-pass merge, `next=auto-merge`); emitted again after `fabrik:revalidate`; and `TestChannelEventsAreObservationOnly` (R10), which runs one scenario with and without a hub and subscriber and requires the same ordered GitHub mutations and the same final labels. These tests are `t.Parallel` (#2210): every channel test seam is scoped to the `Env`'s own `Engine`, so no test sees another's timing or neutralisation (see "Channel test seams are per-Engine" below). The sim delivers no `check_run` webhooks, so a settled event's `ci` is `unknown` here by design.


## Channel test seams are per-Engine, and waits are drain-driven (#2210)

`tests/sim` had grown back to the CI per-package timeout because the channel tests ran serially: their seams were process-globals, and a non-vacuity test that disables a fix globally would corrupt a parallel positive test. They are now fields on the `Engine` (`engine/channel_settings.go`, ADR 2210): `Engine.SetChannelTimingForTest`, `SetChannelReadyTimeoutForTest`, `SetSituationMinForTest`, `SetDecisionAnchorGraceForTest` and the `Set*DisabledForTest` neutralisations (`SetAnomalyDetectorsDisabledForTest`, `SetDecisionPendingDisabledForTest`, `SetSettlementWithdrawalDisabledForTest`, `SetSettleCauseDisabledForTest`, `SetSituationDedupDisabledForTest`, `SetDowntimeDeltasDisabledForTest`, `SetReviewReinvokeDisabledForTest`). Call them on `env.Engine` **before** `StartChannelEventsForTest` for the timing and ready/situation values (they are read at start); the neutralisations are read at use. `RestartEnv` copies them to the rebuilt engine (`CopyChannelTestSettingsFrom`). A new channel seam must be per-Engine too; do not add a package-level variable.

`settleWait(env)` (`channel_events_test.go`) no longer sleeps. It calls `Engine.DrainChannelEventsForTest`, which makes every debounced item due, waits for the channel consumer to go idle (empty queue, no dirty item, no settle candidate, no pass in flight), runs a pending restart readiness pass, and then waits until the hub owes no attached subscriber a deliverable batch (`Hub.Deliverable`; a digest the hub is deliberately holding does not count). A poll's store observers run synchronously, so once `PollOnce` has returned everything it changed is already enqueued. The wait is capped by `drainCap` (30 s) and fails the test naming the stage that did not drain. With no hub running it returns at once.

Some effects have no drain point: scheduled situation digests, reminders, anomaly detectors and the stall events are driven by the deriver's own ticker, and "nothing further is published" assertions need a window to elapse. Those use `waitRealTime(t, d, why)`, whose required `why` documents the reason at the call site. Use it only for those; if the awaited effect follows an enqueued change, use `settleWait`.

## Every sim test file is parallel or exempt (#2210)

`parallel_guard_test.go` (`TestEverySimTestFileIsParallelOrExempt`) parses every `*_test.go` here and fails, naming `file.go:TestName`, when a top-level `Test` function has no `t.Parallel()` in its own body (one inside a `t.Run` closure does not count) and neither it nor its file is on `parallelExempt`. It is per test, ignores comments and strings, and also rejects a stale or reasonless exemption. `TestParallelGuardFixtures` proves it fails on a serial fixture file. Current exemptions, each with its reason in the map: `advance_until_test.go` and `main_guard_test.go` (re-exec the test binary as a subprocess), `display_field_warnings_test.go` and the one `TestGitHubAppAuth_DispatchAdmission_ExcludedRepoBlocksAndWarns` test (both redirect the process-global `warnings.WarningsPathOverride`). A test or file is exempt only for a named process-global or subprocess, never because it is slow.

## Real git ahead of the macOS xcrun shim (#2210 R6)

On macOS `/usr/bin/git` is Apple's `xcrun` shim: every call resolves the developer directory and then execs the real git (about 10-13 ms against about 6 ms for the real binary, measured over 200 runs on the release host). The sim starts real `git` thousands of times, so `TestMain` calls `preferRealGit` (`realgit.go`): on `darwin` it runs `xcrun -f git` once and, when that yields an absolute, executable path and `PATH`'s `git` is Apple's shim (`/usr/bin/git`) or absent, prepends its directory to `PATH` before any test runs and logs one line naming the git chosen. Any failure (no `xcrun`, empty or relative output, a non-executable path, the same git as `PATH`'s, or a non-shim git such as Homebrew's, which is the developer's choice) leaves `PATH` unchanged, and it does nothing off darwin. It runs after `testenv.ScrubProcess` and does not touch the git-config isolation `testenv.IsolateGit` provides. `SIM_REAL_GIT=off` disables it, to measure the difference. `TestRealGitDir` covers the fallback cases against the pure resolver `realGitDir`.

## Test-binary lifetime (#2128)

`tests/sim/main_test.go` installs `internal/testlife.Guard`, so a `sim.test` cannot outlive the run that started it:

- **Hard ceiling.** The binary exits with status 2 and a message naming the ceiling after `SIM_TEST_CEILING` (a Go duration; default `30m`), regardless of `-test.timeout` (0 or huge included). The default is clear of the slowest legitimate full run (~11 min at `-parallel 4` on the 28-core host, CI ~7–8 min, `SIM_TIMEOUT` 20m, so an ordinary `-test.timeout` panic fires first and keeps its goroutine dump); raise it for a deliberately long run or an unusually slow host, never to 0.
- **Owner watch.** Under a Claude worker, `FABRIK_WORKER_OWNER` names the worker's owner file; the binary exits within about 5 s once that worker is gone (PID absent or recycled). A live worker with a background run whose launching shell has exited is left alone, and an unresolved or unreadable owner never causes an exit.
- **Main parent watch (#2226).** Without an owner marker, the binary watches the process that started it (normally `go test`; PID plus start token captured at install) and exits within about a second of that parent being gone, so a reparented `sim.test` cannot run on unnoticed. An owner marker takes precedence (the owner watch is then the lifetime); an unreadable parent identity, or a parent that is already init at start, never causes an exit.
- **Bounded exit (#2226).** Every bail (ceiling, owner watch, parent watches) arms a watchdog before requesting exit; if the process is still alive after 5 s it `SIGKILL`s itself, so an exit that hangs under `-race` still leaves no orphan.
- **Re-exec'd helpers.** Tests that re-exec the test binary (`os.Args[0]`) must use `testlife.ReExecCommand(timeout, args...)`, not a bare `exec.Command`: it adds an explicit `-test.timeout`, a context deadline and a parent-liveness check so the helper dies with its parent.
- **Goroutine dump (#2247).** Before any bail exits it writes every goroutine's stack (`runtime/pprof` goroutine profile, `debug=2`) to a file and then to stderr, so a hang and a merely slow run no longer look the same. The file is `SIM_TEST_DUMP_FILE` when set with the PID inserted before its extension, so test binaries running side by side each keep their own dump (the gate sets it to `.e2e-coverage/pregate/<head>.sim.dump.txt`, so dumps land at `<head>.sim.dump.<pid>.txt`), otherwise `<tmp>/<name>-goroutines-<pid>.txt` — never the working directory, which is this package's source tree. The dump is built in its own goroutine and waited for at most 3 s (inside the 5 s self-kill grace, which it never extends); a dump that is not ready in time is skipped, and a failed write is reported and ignored. `Options.DisableDump` is the neutralisation seam. The dump only matters when the ceiling is below `-test.timeout` (an ordinary timeout panic already dumps).
- **A binary stuck inside exit.** The self-kill above is a Go timer in the process it kills, so it cannot fire when the process is stuck in its exit path — seen on 2026-10-13 with two `-race` binaries spinning for about an hour after "exiting". The gate therefore also reaps from outside (see `tests/gate/README.md`, "Sim pre-gate diagnostics"): it SIGKILLs a `.test` member of the sim's session that has been seen, with the same start token, for ceiling + 2 min. A bare `go test` or a hand-run `scripts/sim/run.sh` has no such cover.

## Log attribution (#2247)

`NewEnv` installs a per-Engine log sink (`engine.SetLogSinkForTest`, `logsink.go`), so every engine log line a sim Env prints reads `2026-10-14T16:11:02.123Z [TestName] [#N tag] message`: wall-clock time and the owning test's name, written in one mutex-guarded `Write` so lines never interleave mid-line. Lines written after the test's cleanup are dropped. `EnvOptions.LogOut` redirects them (default stdout). Only `logEvent` lines are attributed; the engine's few direct prints (`claude.go`, `worktree.go`) and the package-global `gh.Logf` stay anonymous because they have no Engine to route through. With `go test -json` the gate archives these lines in `<head>.sim.log`.
