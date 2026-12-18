# tests/gate — the live e2e gate runner

The Go program behind `scripts/e2e/run.sh` and `scripts/e2e/reset.sh` (#1994,
[ADR-1994](../../adrs/1994-go-gate-runner.md)). Both scripts are now thin shims that
build `./tests/gate/cmd/gate` and `exec` it (`gate run …` / `gate reset …`).

It orchestrates the release gate: operational preconditions → the free pre-gate (sim +
wire-contract tests) → bed preflight → optional `--clean` reset → bed start → the auth × train
legs, each a bed restart (`TestSwitchTrainMode`) plus `go test -tags=e2e -json` over
`./tests/e2e/...`. What each step does and why is documented in
[`tests/e2e/README.md`](../e2e/README.md); this file is the porting reference.

- Compiles **without** the `e2e` build tag, so `go test -race ./...` builds and tests it on
  every PR. The live tests it drives stay tag-gated.
- Lives at `tests/gate`, **not** under `tests/e2e`: the live legs run `./tests/e2e/...`, and
  anything beneath that pattern would be swept into every leg and its outcome report.
- Not part of the `fabrik` binary. Stdlib plus `internal/sessionreap` (#1989) and
  `tests/e2e/registry` (#1933).
- Its tests need no bed, network or `gh` login: a fake `Commander`, recorded `go test -json`
  streams, real `git` on scratch repos (`skipIfNoGit`), and real child processes for the
  hang-protection cases.

## Where the follow-on chain plugs in (R5)

The seams below are all in use: #1972 (ledger), #1973 (INCONCLUSIVE), #1974 (probes),
#1975 (the sparse plan), #1976 (multi-bed) and #1977 (the phase seam) plug into them.

| Seam | Where | Used by |
|---|---|---|
| `Cell` (auth, train, **events**, **poll cadence**, parallel, args) and `PlanCells` (`PlanInput.Sparse` selects the sparse plan) | `schedule.go` | **#1975's sparse matrix** (below), #1976's bed assignment |
| `Scheduler` interface on `Gate` (`SerialScheduler` for one bed, `MultiBedScheduler` for two or more) | `schedule.go`, `multibed.go` | **#1976 multi-bed** (below) |
| `Phase`, `PlanPhases`, `retryPhases` — a cell's shared / default-base-train / exclusive `go test` invocations | `phases.go` | **#1977's two-phase leg** (below) |
| `LegResult` (cell, exit code, log path, decoded `[]Event`, budget before/after) delivered to `Gate.OnLeg` | `leg.go` | other observers. **#1972's ledger does not use it** — it records from `suiteWriter`'s event sink (`ledger_recorder.go`), because `OnLeg` never fires for a killed, RUN INVALID, watchdog or restart-failed leg |
| `Classification` (pass/fail/skip/**inconclusive**/running/never-started) | `events.go` | #1973 added INCONCLUSIVE — see "INCONCLUSIVE and bounded retry" below |
| `Ledger`, `Evaluator`, `Report` and `RequiredTests`/`ResumeCells` over `PlanCells` output | `ledger*.go`, `coverage.go`, `resume.go` | #1972; #1975's sparse plan changed the required set with no change here — `Report` only gained the `Matrix`/`FullMatrixPairs` fields for the summary |
| `[]Preflight` (`Gate.Preflights`, ordered, each returns an `*ExitError`) | `gate.go` | #1974's host-load probe (`host-load-probe`) |
| `[]Preflight` (`Gate.LivePreflights`, run **after** the pre-gate, before the bed is built) | `gate.go` | #1974's board-lag probe — a live write, so it cannot precede the pre-gate (ADR-1454) |
| `[]Preflight` again: `bed-topology` (static) and `bed-identity` (live) | `beds.go`, `identity.go` | #1976 |
| `bed-webhook-provisioning` (static, when the plan has a webhook cell) and the **per-leg webhook delivery preflight** `ProbeWebhookDelivery` (live, called from `RunLeg` after the bed restart and identity check — not a `LivePreflights` entry, because it needs the running bed daemon) | `webhook_provisioning.go`, `delivery_probe.go`, `leg.go` | #2408 (below) |
| `DeliveryOps` on `Gate.Delivery` (`TransportRow`, `AppHookURL`, `AppDeliveries`) | `delivery_probe.go` | #2408's delivery preflight; `nil` (a hand-built `Gate`) disables it |
| `Commander` (`Run`/`Start`), `Gate.Env`, `Sleep`, `Now`, `ProcCwd` | `exec.go`, `gate.go` | every test; #1976's per-bed views |
| `IdentityOps` (`ResolveLogin`, `Budget`, `MintAppToken`) on `Gate.Identity` | `identity.go` | #1976's identity scheduling and budget lines; `nil` (a hand-built `Gate`) disables both |

## The sparse plan and `E2E_MATRIX` (#1975, ADR-1975)

`PlanCells` has two modes. With `PlanInput.Sparse == nil` it is the full auth × train matrix
above, byte-for-byte. With `Sparse` set (`SparseInput{Live, Entries}` — the live set and each
test's registry entry) it plans four logical cells in run order, grouped by auth:

| Cell | Selected tests |
|---|---|
| `app/on` (baseline) | every live test (the caller's arguments pass through; the exclusive runaway-guard test is the last phase of this cell, #1977) |
| `app/off` | `train: sensitive` |
| `pat/on` | `auth: sensitive` |
| `pat/off` | sensitive on both axes |

A non-baseline cell drops the pairs a test's `skip_ok_legs` matches, selects the rest with one
anchored `-run ^(…)$` (`narrowArgs`, keeping other passthrough arguments and any caller subtest
filter), and is dropped
entirely — bed restart included — when nothing is left. A caller `-run` is intersected with each
cell's selection; `E2E_AUTH_MODE` / `E2E_TRAIN_MODE` filter the finished plan, so a `pat`-only or
`off`-only invocation omits the baseline and is a partial run. A forced train mode other than
`on`/`off` falls through to the full plan (the restart step rejects it). A live test with no
registry entry is planned in every cell.

`Config.Matrix` (`E2E_MATRIX`, `sparse` default, `full`, anything else an error → `ExitUsage`; the
zero value means full so hand-built test `Config`s keep the full shapes) decides whether `Gate`
passes `Sparse`. `Gate.buildPlanInput` is the one place a `PlanInput` is built, shared by `gate run`
and `gate coverage`, and the registry is loaded for the plan whether or not the ledger is enabled.
The required set is still `RequiredTests(PlanCells(…))` with no caller arguments — the plan and the
set cannot diverge. `gate run` prints `== E2E_MATRIX=<mode>: N cell(s): …` before the first leg, and
the coverage summary ends with `required set (E2E_MATRIX=<mode>): N (test, leg) pairs of M in the
full matrix` (also on the release-notes line; the full matrix is the four poll cells plus the two webhook cells, 6 × tests). `sparse_test.go` covers the plan, the filters, the
the gate-level agreement of plan and required set, and `--resume` over
a sparse plan, all with the fake `Commander`.

## The events axis (#2426, ADR-2426)

Event ingestion — poll-only vs webhook — is the third planned dimension. `Cell.Events` is `poll`
(the zero value) or `webhook`; `Cell.Label()` stays `auth/train` for a poll cell (`app/on`, so every
earlier ledger record, `app-on.jsonl` file and `app-on` archive directory keeps its key) and is
`auth/train/webhook` for a webhook cell (`app-on-webhook`). Webhook cells are App-auth only.

* **Sparse plan:** the four existing cells unchanged, plus `app/on/webhook` (planned last) running
  every registry `events: sensitive` test, minus pairs `skip_ok_legs` marks structural there.
  **`E2E_MATRIX=full`:** the four poll cells plus `app/on/webhook` and `app/off/webhook`, both over the
  *whole* suite — use it for a release that changes ingestion.
* **`E2E_EVENTS`** (`poll`, `webhook`, unset for both) restricts the plan; a filtered run is partial.
  `E2E_EVENT_SOURCE=tailscale` is a deprecated alias for `E2E_EVENTS=webhook`. `Gate.buildPlanInput`
  carries the filter, so `gate run` and `gate coverage` agree.
* **Cadence is part of the cell:** `Cell.PollSeconds` (always `PlannedPollSeconds`, 60) is printed with the
  plan, passed to the leg as `E2E_CELL_POLL_SECONDS` and archived (`bed.json`, `phases.json`). No planned
  cell runs at 180 s. `E2E_BED_POLL_SECONDS` is the operator override: a value that differs from the plan
  prints a banner, is recorded as `poll_override`, and the leg records **nothing** in the ledger.
* **Scheduling:** `bed-webhook-provisioning` is per bed; a bed with its own hostname, secret and auth key
  (or stored login) is webhook-capable. No capable bed → exit 7 up front; otherwise `MultiBedScheduler`
  gives a webhook cell only to a capable bed. The identity set is unchanged.
* **Preflight:** `RunLeg` runs the delivery preflight when `cell.Webhook()`; a failure ends the leg with
  exit 4 and leaves the webhook pairs uncovered, with the poll cells (ordered first) unaffected.
* **Leg summary:** `phases.json` `events` block — dimension, cadence, override and, for a webhook leg,
  `deliveries` (App delivery log over the leg window), `deduped` and `dropped` (intake log lines). `gate
  report` prints them; a rotated log or a very busy leg under-reports.
* **Ledger:** `legFromFile` and `cellDirName` understand the three-part form; `registry.MatchLeg` treats a
  two-part `skip_ok_legs` pattern as matching a webhook label on its first two parts.
  `events_axis_test.go` covers env, override, counts, coverage/`--resume` over webhook labels and
  pre-change records.

## `run.sh` function → Go

All 29 functions of the bash `run.sh`, plus its top-level code.

| `run.sh` | Go |
|---|---|
| top level: `TEST_BED`, `ENGINE_LOG`, `BED_TOKEN`, `PRUEFER_DIR`, exit-code constants, `TIMEOUT`/`PARALLEL`/`PARALLEL_ON`/`GH_API_TIMEOUT`/`POST_SUITE_*`/`STALL_*`/`BED_POLL_SECONDS` | `config.go`: `Config`, `LoadConfig`, `EnvFileValue`, the `Exit*` constants |
| `resolve_auth_modes` | `authmode.go`: `ResolveAuthModes` |
| `auth_modes_include` | `authmode.go`: `authModesInclude` |
| `env_file_value` | `config.go`: `envFileLastValue` (the last-wins, unquoting variant; `EnvFileValue` is the first-wins one `BED_TOKEN` used) |
| `auth_mode_problems` | `authmode.go`: `AuthModeProblems` |
| `check_auth_mode_preconditions` | `authmode.go`: `Gate.CheckAuthModePreconditions` |
| `run_reaped` | `exec.go`: `OSExec.Run` with `Cmd.Session` (session reap through `internal/sessionreap`) |
| `disarm_deadline_signal` | gone — `OSExec.Run` owns its deadline timer and tracker |
| `with_timeout` | `exec.go`: `Cmd.Timeout` / `Result.TimedOut`; the `with_timeout: command exceeded Ns, killed:` line is produced in `budget.go` |
| `_report_gh_probe_failure` | `budget.go`: `Gate.reportProbeFailure` |
| `resolve_pid_cwd` | `consumers.go`: `ResolvePIDCwd` (`/proc` on Linux, `lsof -Fn` elsewhere) |
| `discover_fabrik_process_dirs` | `consumers.go`: `Gate.DiscoverFabrikProcessDirs` |
| `find_competing_token_consumers` | `consumers.go`: `FindCompetingTokenConsumers` |
| `check_competing_token_consumers` | `consumers.go`: `Gate.CheckCompetingTokenConsumers` |
| `check_reviewer_reachable` | `consumers.go`: `Gate.CheckReviewerReachable` |
| (new, #2536) reviewer-token budget guard | `reviewer.go`: `Gate.CheckReviewerBudget` (live preflight), `Gate.reviewerCellGate` (cell start), `Gate.logReviewerBudget` (budget lines); `consumers.go`: `FindCompetingReviewerConsumers` |
| `run_pregate` | `pregate.go`: `Gate.RunPregate` |
| `preflight_bed` | `bed.go`: `Gate.PreflightBed` |
| `stop_bed_instance` | `bed.go`: `Gate.StopBedInstance` (preflight/idle stop, SIGTERM); the exit-time stop is `teardown.go` (below) |
| `write_isolated_bed_gitconfig` | `bed.go`: `Gate.WriteIsolatedBedGitconfig` |
| `preflight_bed_start` | `bed.go`: `Gate.StartBed` and `Gate.BedStartCmd` — which also enables the test-only poll hold/trigger seam (#1978) via `pollctl.Env`; `lifecycle.go`'s `StartFabrikTestBed` appends the same entry so a restarted bed keeps it |
| `prepare_bed_and_reset` | `bed.go`: `Gate.PrepareBedAndReset` |
| `drain_output_consumer` | `exec.go`: `Cmd.WaitDelay` / `Result.PipeWedged`; the warning is printed in `leg.go` |
| `graphql_budget_remaining` | `budget.go`: `Gate.GraphQLBudgetRemaining` |
| `report_test_outcomes` | `events.go`: `Classify` + `Classification.Report` |
| `report_test_timings` | `events.go`: `Timings` + `FormatTimings` (header printed in `leg.go`) |
| `last_completed_test_name` | `events.go`: `LastCompletedTest` |
| `detect_rate_limit_backoff` | `backoff.go`: `DetectRateLimitBackoff` |
| `stop_post_suite_watchdog` | gone — the watchdog is a timer inside `RunLeg`, torn down by `defer` |
| `_post_suite_watchdog_signal` | `leg.go`: the `timer.C` branch of `RunLeg`'s `select` |
| `switch_and_run` | `leg.go`: `Gate.RunLeg`, `postSuiteTail`, `watchStall`, `suiteWriter` |
| `print_sim_parity_summary` | `parity.go`: `Gate.PrintSimParitySummary` (reads the registry through `tests/e2e/registry`) |
| dispatch guard: precondition order, `TRAIN_ISOLATED_RE`, `caller_has_run`, the auth × train loop | `gate.go`: `Gate.Run`; `schedule.go`: `PlanCells`, `SerialScheduler`; `args.go`: `ParseRunArgs`, `HasRunFlag`. `TRAIN_ISOLATED_RE` and its separate cell are gone (#1977): the runaway-guard test is `exclusive` in the registry and the last phase of its cell (`phases.go`) |
| `reset.sh` (`gh_`, `close_open_prs_in`, `close_open_issues_in`, `delete_fabrik_branches_in`, `resolve_project_id`, `drain_board`, `--worktrees`) | `reset.go`: `Gate.Reset` (`gate reset [--worktrees]`) |

## Bash test case → Go test

The nine `scripts/e2e/*_test.sh` files (about 80 assertions) are deleted; their CI steps are
gone, and the Go tests run in the existing `go test -race ./...` step. Cases that tested a bash
workaround rather than gate behaviour have no counterpart, and are listed with the reason.

| Bash test | Case | Go test |
|---|---|---|
| `auth_mode_check_test.sh` | `resolve_auth_modes` ×7 (unset, pat, app, APP, trimmed, internal whitespace, invalid) | `TestResolveAuthModes` |
| | `auth_mode_problems` ×8 (neutral, missing id/installation id, full identity, unreadable key, key irrelevant for pat-only, commented-out key, config.yaml key) | `TestAuthModeProblems` |
| | `check_competing_token_consumers` with no pat leg: warns, not refused | `TestCheckCompetingTokenConsumers/an app-only run…` |
| | …with a pat leg: refused, exit 7, names the pid | `TestCheckCompetingTokenConsumers/a competitor with a pat leg…` |
| `token_consumer_check_test.sh` | matching token; mismatched; the bed's own dir excluded; no `.env`; empty list; mixed | `TestFindCompetingTokenConsumers` (+ a symlink-to-the-bed case) |
| | `E2E_SKIP_TOKEN_CHECK`; empty `BED_TOKEN` degrades; orchestrator match → exit 7 naming pid and dir | `TestCheckCompetingTokenConsumers` |
| (new, #2536) | reviewer budget: `core` 0/5000 → exit 7 naming login and reset, no token; GraphQL below minimum; exhausted-GraphQL read; overrides and 0; login fallback; shared token read once; unreadable probe warns; disabled-seam control | `TestCheckReviewerBudget`, `TestRunRefusesAnExhaustedReviewerTokenBeforeAnyLivePreflight` |
| | reviewer cell start: hold then start, not started (bound / past / missing reset), between-cells drop, unreadable probe, cancel, running leg untouched, no engine-identity poisoning, disabled-seam control | `TestReviewerCellGate*`, `TestMultiBedReviewer*` |
| | reviewer budget lines at leg start/end; reviewer competing consumers | `TestLogReviewerBudget`, `TestReviewerConsumers` |
| `reviewer_reachable_check_test.sh` | live pid; missing lock; dead pid; skip env; missing `PRUEFER_DIR` warns; `-run`; `--run=` | `TestCheckReviewerReachable` (+ garbled lock, `-run=`, `--run X`) |
| `pregate_test.sh` | skip; both layers pass; sim fails (exit 5, one call); matching SHA skips; mismatched runs full; matching SHA + dirty tree runs full; allowlisted dirt skips; non-allowlisted dirt runs full | `TestPregate` (+ wire-contract failure, RE2 against the exact `cut-release.sh` regex, bad-regex fail-closed) |
| | structural: `run_pregate` precedes `prepare_bed_and_reset` in the dispatch guard (a grep of the script) | `TestRunExitCode5PregateFailureSpendsNothing`, `TestRunOrderAndCleanHandling` (asserted by running it, not by grepping) |
| `parity_summary_test.sh` | counts; prints when the pre-gate is skipped; missing registry; bad registry; real registry well-formed; called before and outside the pre-gate | `TestPrintSimParitySummary`, `TestSimParityIsInformationalAndOutsideThePregate`, `TestRunOrderAndCleanHandling` |
| | **dropped:** no `jq` on `PATH` | Go needs no `jq` |
| `backoff_detection_test.sh` | no activity; the per-poll "is low" line alone; activation line; activation only after a mid-leg truncation (#1547); the byte-offset neutralisation twin | `TestDetectRateLimitBackoff` (+ `TestReaderContainsAcrossChunkBoundaries`) |
| `bed_gitconfig_isolation_test.sh` | credential kept, `insteadOf` and `user.*` dropped; no credentials gives an empty file | `TestWriteIsolatedBedGitconfig` |
| `preflight_bed_ref_test.sh` | single-branch refspec fixture; never-fetched branch; force-pushed branch; bogus ref → exit 4 + wrapped message; unset → `origin/main` | `TestPreflightBedRefResolution` (+ dirty tracked files, not-a-checkout) |
| `hang_hardening_test.sh` | `with_timeout` kills at its deadline; non-vacuous (no timeout keeps running); passes exit 0 and 1 through; output captured under a deadline; group-kills background children | `TestExecTimeoutKillsAHangingCommand`, `TestExecWithoutATimeoutKeepsRunning`, `TestExecPassesExitCodesThroughUnmodified`, `TestExecCapturesOutputUnderADeadline`, `TestExecTimeoutReapsBackgroundChildren` |
| | `last_completed_test_name` ×4 (none, realistic stream, subtests excluded, skip counts) | `TestLastCompletedTest` |
| | watchdog external-signal branch and fired branch both tear down the suite, consumer and watcher | `TestLegPostSuiteWatchdogFires`, `TestLegWatchdogTwinHangIsNotCutShortWithoutIt`, `TestExecCancelReapsTheSession`, `TestSignalReapsTheChildTree` (the real binary, INT and TERM) |
| | `_report_gh_probe_failure` ×2 (relays the timeout diagnostic; silent when empty) | `TestLegBudgetProbeFailuresAreWarningsNeverGates` |
| | bounded drain against a wedged consumer holding the pipe (#1694); healthy drain not slowed | `TestExecBoundsAWedgedOutputPipe` (success and failing exit), `TestExecWedgeReallyBlocksWithoutABound` (the non-vacuous premise), `TestExecHealthyDrainIsPromptAndNotWedged`, `TestLegWedgedPipeWarnsAndContinues` |
| | **dropped:** `$(with_timeout …)` command substitution does not enforce the deadline | a bash job-control pitfall; there is no equivalent in Go |
| | **dropped:** the deadline-watcher job pattern fires / does not fire | the watcher was a backgrounded `sleep`; replaced by a `time.Timer` (covered by the watchdog tests above) |
| `pregate_test.sh` | the PATH-shadowed fake `go` | replaced by the fake `Commander` in `helpers_test.go` |

New coverage with no bash counterpart: the leg executor's happy path, argv/env contract,
failure classification, timeout teardown and RUN INVALID (`leg_test.go`); every exit code end
to end (`gate_test.go`); the reset port and its pagination bounds (`reset_test.go`); the leg
shape table (`schedule_test.go`); the golden reports (`events_test.go`).

## Coverage ledger (#1972, ADR-1972)

The gate is coverage-based: outcomes are recorded per leg under the engine SHA and `--resume`
runs only what is missing. `tests/e2e/README.md`'s "Coverage ledger, `--resume`, and suspending
a run" is the operator's view; this is the map.

| File | What |
|---|---|
| `ledger.go` | `Ledger`: layout, append-only fsynced JSONL, tolerant reader (torn tail skipped, unknown version = corrupt leg), `void`, `invocations.jsonl`, `Snapshot.Covered` |
| `ledger_recorder.go` | `legRecorder`: terminal-event recording from the stream, skip message and `#N` extraction |
| `ledger_hash.go` | `HashTests`: per-test source hash over the same-package reference closure |
| `ledger_drift.go` | `Gate.DriftCheck` (R2) against the engine SHA |
| `ledger_skips.go` | `ClassifySkip` (known / structural / missing), `gh issue view` via the `Commander` |
| `ledger_wire.go` | coverage inputs, `openCoverage`, preflight tee, pre-gate record |
| `resume.go` | `SelectedTests` (Go `-run`/`-skip` rules), `RequiredTests`, `ResumeCells`, regex builder + size guard |
| `coverage.go`, `coverage_cmd.go` | `Evaluator`, `Report`, `gate coverage` (exit 0 / `ExitCoverageIncomplete` 8) |
| `archive.go`, `loadavg*.go` | per-leg archive, engine-log segment sampler, bed-config hash, load average, retention |
| `report.go` | `gate report` (#1992): measured per-test runtime from the archive's per-phase `go-test.<phase>.json` streams and their `go-test.retry-N.<phase>.json` retries (bare `go-test.json` for the no-registry / pre-#1977 layout), plus each invocation's per-phase wall-clock from `phases.json` (#2257), joined with the registry's `entry`/`traversal` fields; `--baseline` prints the before/after delta. Model quota is not recorded anywhere, so it reports a labelled proxy (pipeline stages not driven) |

Deltas this adds to the port: `ParseRunArgs` consumes `--clean` **and** `--resume` as leading flags
in either order; exit code 8 exists (only under `--resume` and `coverage`); the per-leg `-json` log
moves into the archive when the ledger is on (the `$TMPDIR` name remains when it is off; a multi-phase leg suffixes each phase, `go-test.shared.json`); and `RunLeg` starts an archive/sampler before the restart step.

## The two-phase leg (#1977, ADR-1977)

One cell is still one bed restart (`TestSwitchTrainMode`), but the `go test` after it is split by
the registry's isolation class (`exclusive`, `default_base_train`, else shared) into up to three
invocations run in this order: **shared** at the cell's `-parallel` (`E2E_PARALLEL` /
`E2E_PARALLEL_ON`, defaults 4 / 2 — unchanged from before #1977; 8 / 4 is the value to try once the bed's `max_concurrent` is 10 and a measured leg supports it; INCONCLUSIVE-retry spend is its own `retry` entry in `phases.json`), then **default-base-train** at `-parallel 1`, then **exclusive** at
`-parallel 1`. Exclusive last means a shared test never inherits what an exclusive one left, with no
extra bed restart; default-base-train follows shared because shared yolo tests also enqueue on
`RepoAlpha/main` under train `on`.

| Piece | Where | Notes |
|---|---|---|
| `PlanPhases(cell, live, classes)` | `phases.go` | pure; runs *after* every selection mechanism (caller `-run`/`-skip`, `--resume` rewrite, sparse narrowing) via `SelectedTests`, then one `narrowArgs` per phase (a caller subtest suffix survives). Excludes `TestSwitchTrainMode` (the leg's own restart step); an unknown test is exclusive; nil `classes` is the single undivided phase |
| `RunLeg` | `leg.go` | phases run in order into **one** `legRecorder` (ledger keys and the required set are unchanged; a killed leg keeps what finished). Every phase runs even after a red one, the first non-zero exit is the leg's; it stops early only on cancel, an incomplete phase (timeout kill) or the rate-limit backoff. RUN INVALID, the watchdog and the budget report stay once per leg in `postSuiteTail` |
| `retryPhases` | `phases.go` | a #1973 retry regroups the inconclusive set through the same phase builder, so a retried exclusive test is re-run serially and a retried shared test at the shared `-parallel`, in phase order |
| `Gate.liveTests`/`isolation` | `gate.go`, `ledger_wire.go` | set by `setPhaseInputs` from the registry the plan already loads; unavailable → loud warning and one undivided `go test` per leg |
| `PeakConcurrent`, `PhaseStat`, `LegSummary` | `events.go`, `metrics.go` | per-phase wall-clock, peak concurrent tests (from stream order: `run`/`cont` +1, `pause`/terminal −1), GraphQL spend (a budget probe at each phase boundary) and the host's peak load; printed after the suite and archived as `phases.json` |
| load sampler | `archive.go` | `legArchive` samples the load average on the archive cadence; `load.json` gains `peak_1m` and `samples` |
| `BedMaxConcurrent`, `noteBedConcurrency` | `bedconcurrency.go` | reads the bed's effective `max_concurrent` (`.env` `FABRIK_MAX_CONCURRENT`, then `config.yaml`, then 5), archives it as `bed-concurrency.json` and warns — never blocks — when it is below the widest `-parallel` |

Tests (`phases_test.go`, fake `Commander`, no bed or network): phase order and the "shared never
follows a serial phase" rule, selection by `-run` / `--resume` rewrite / subtest suffix, retry
classification, first-non-zero-exit, early stop on an incomplete phase, killed-leg recording, the
summary and peak-concurrent derivations, the load sampler and the `max_concurrent` precedence.

## INCONCLUSIVE and bounded retry (#1973, ADR-1973)

`tests/e2e/README.md`'s "The INCONCLUSIVE outcome and bounded retry" is the operator's view and
the guard audit; this is the map.

| File | What |
|---|---|
| `tests/e2e/inconclusive` (untagged) | the marker contract: `Marker`, `Message`, `IsMarked` (prefix match only), shared by the tagged live tests and this package |
| `events.go` | `Classification.Inconclusive`; `isInconclusiveSkip`, the **one** predicate shared by `Classify` and the recorder; the report line appears only when non-empty |
| `ledger_recorder.go` | a marked skip is recorded `OutcomeInconclusive` (reason in `SkipMsg`), never `SKIP` |
| `retry.go` | `retryLogPath`, `mergeAttempts` (last attempt wins per test), `summarizeRetries`, the per-leg summary and `#1974` warning |
| `leg.go` | `runSuiteAttempt` (one `go test -json` invocation: log, stall watcher, recorder), `retryInconclusive` (the bounded in-leg loop and its stop conditions), the tail's `anyFileContains` timeout scan over every attempt's log |
| `gate.go` | `leftInconclusive` / `withLeftInconclusive`: a clean run that left inconclusives exits `ExitCoverageIncomplete` (8) |
| `config.go` | `Matrix` (`E2E_MATRIX`: `sparse` default, `full`, else `ExitUsage`; zero value = full), `InconclusiveRetries` (`E2E_INCONCLUSIVE_RETRIES`, default 2, 0 disables), `InconclusiveWarn` (`E2E_INCONCLUSIVE_WARN`, default 3) |
| `pregate_signature.go`, `pregate.go` | `crashScanner`/`IsTSanForkCrash` (streamed, per-line, vetoed by any panic / `fatal error:` / `WARNING: DATA RACE` / goroutine dump) and `runPregateStep`'s one-shot retry |
| `ledger_wire.go` | `pregateRetryNote` → `pregate/<head>.retries.jsonl`; `retried`/`load_avg` on the pass record; the pre-gate line in the coverage summary |

### Sim pre-gate diagnostics (#2247, ADR-2247)

The sim step runs `scripts/sim/run.sh --all -json` (`runSimSuite`, shared by `RunPregate` and the `gate sim` subcommand `scripts/cut-release.sh` runs) and decodes the stream as it arrives.

| File | Holds |
|---|---|
| `sim_stream.go` | `simTracker` (per top-level test: running since when — the clock restarts on `cont`, since `-parallel` queueing is not run time —, queued, ended; subtests fold into the parent) and `simStreamWriter` (raw JSONL, rendered timeline, terminal, and the **decoded** output text fed to `crashScanner`) |
| `sim_run.go` | `runSimSuite`/`RunSim`; the heartbeat (`PregateHeartbeat`, 3 min, advisory only — never changes the exit code); `simThreshold` (SLOW past 3× the last recorded duration, at least 1 min, 5 min with no history); the failure summary (still-running tests with elapsed, the ceiling message, the dump path, the archive) and the passing run's slowest-10 table |
| `sim_archive.go` | `.e2e-coverage/pregate/<head>.sim[.aN].{jsonl,log,dump.<pid>.txt,timings.json}` (one dump per hung test binary; a TSan-crash retry is `.a2`); `prunePregateSimArchive` keeps the newest `CoverageKeepSHAs` heads' files and never touches `<head>.json`, `<head>.retries.jsonl` or `sim-timings.json` (the rolling baseline, written by passing runs only). With the ledger disabled the files go to a fresh temp directory whose path is printed |
| `sim_reaper*.go` | the stuck-binary reaper: ADR-2128's positive-evidence rule applied from outside the process (member of the sim's own session, `.test` command, same start token seen for `SIM_TEST_CEILING` + `PregateReapGrace` (2 min), start token re-read immediately before a single-PID SIGKILL). It is wired by `Cmd.OnStart`, which hands it the child's PID (= SID) |

Deliberate deltas: the terminal no longer shows every test's output — it shows non-JSON lines, package-level output, only the first line of a goroutine dump, and a failed test's own output (the full stream is in the archive, whose path is printed); `crashScanner` is fed decoded text and additionally vetoes the testlife ceiling message and dump header (a hang that hit its ceiling is never a TSan crash). A hang can be forced locally by adding a temporary `t.Parallel()` test that blocks forever and running `SIM_TEST_CEILING=15s gate sim -run <Test>`: the summary names the test and `<head>.sim.dump.<pid>.txt` shows where it blocked. The `-race` exit hang itself cannot be unit-tested; the reaper's rule is covered with a fake process table.

Deltas this adds: the suite step of `RunLeg` is now `runSuiteAttempt` and may run more than once
per leg (only for the leg's own inconclusive tests, before the post-suite watchdog and the RUN
INVALID scan); a clean run can now exit `8` without `--resume`; `RunPregate` captures (scans, never
buffers) its steps' output. The `3/4/5/6/7` exit-code contract of `scripts/cut-release.sh` is
unchanged. `testdata/pregate/` holds **synthetic** crash logs (see its README) — add a real one if
a crashed gate run is ever captured.

## Environment probes (#1974, ADR-1974)

Two probes run before live budget is spent. `tests/e2e/README.md` has the knobs; this is the map.

| File | What |
|---|---|
| `probes.go` | `ProbeHostLoad`, `ProbeBoardLag`, the shared bounded `reprobe` loop, `parseOrphans`/`listOrphans`, `lagBoard` (draft-item add / listing / delete / leftover sweep), `ProbeReport` and `writeProbes` |
| `gate.go` | `DefaultPreflights` gains `host-load-probe` (host-only, **before** the pre-gate); `Gate.LivePreflights`/`DefaultLivePreflights` hold `board-lag-probe`, run in `run()` **after** `RunPregate` and before `PrepareBedAndReset` |
| `archive.go` | `beginArchive` writes `probes.json` beside `load.json` in every leg's archive directory |
| `config.go` | `LagProbeThreshold`, `LoadProbeFactor`, `LoadProbeThreshold`, `ProbeWaitMax`, `ProbeInterval`, `LagPollInterval`; `floatEnv` |
| `reset.go` | `resolveProjectNodeID`, extracted so `Reset` and the lag probe name the same board |

* **Load probe.** Reuses `Gate.loadAvg` (the reading the leg archive already takes — no second parser)
  against `E2E_LOAD_PROBE_THRESHOLD`, else `E2E_LOAD_PROBE_FACTOR` × CPU count. It also lists orphaned
  `sim.test` / `e2e.test` / `fabrik.test` processes (`ppid` 1, from `ps -axo pid=,ppid=,comm=`) with
  their working directory (`ResolvePIDCwd`; unresolvable → `unknown`, never an error), so it is clear
  which tree they came from. The list is informational and never gates; Linux orphans re-parented to a
  per-user subreaper, a truncated `comm` or a missing `lsof` can hide one.
* **Lag probe.** Adds a temporary **draft** project item (`addProjectV2DraftIssue`, title prefix
  `e2e-lag-probe-`) to the bed's own board, polls the same `projectV2.items` listing until it appears,
  and removes it again on success, timeout, error **and cancel** (on a context detached from the
  cancelled one). A draft creates no repository issue, so it cannot trip the bed's stale-Queued-member
  checks. A leftover from a SIGKILL mid-probe is swept by title prefix at the start of the next run.
  Every `gh` call is `Session`, `Timeout: GHAPITimeout`, scoped to the bed token (the `budget.go`
  routing shape).
* **Waiting.** A reading above its threshold pauses `E2E_PROBE_INTERVAL` and re-probes, at most
  `E2E_PROBE_WAIT_MAX` / interval times (counted in attempts, so the bound is deterministic). Still
  above at the bound → preflight fails with exit **4** naming the probe. A probe that cannot take a
  reading (no load source, no bed token, add/list failing) reports `unavailable` and never blocks.
* **Never kills.** There is no signalling code path: `TestProbeSourceHasNoSignallingCodePath` pins on
  `probes.go`'s AST that it imports no `syscall`/`os/signal`/`sessionreap` and names no `Kill`/`Signal`/
  `termPID`/`pkill`/`killall`, and the runner tests assert the `Commander` fake never sees a kill
  invocation. The operator decides what to do about an orphan.
* **Archive.** `probes.json` records, per probe: status (`ok`, `recovered`, `exceeded`, `unavailable`,
  `cancelled`, `skipped`), every reading, the threshold, attempts and seconds waited, and the orphan
  list / swept-leftover count. A zero threshold (a hand-built `Config`) disables a probe, so the
  existing runner tests are undisturbed.

## Webhook beds (#2408, ADR-2408; planned per cell since #2426)

The bed's event source is chosen **per cell** (see "The events axis" above), not by a run-wide
variable. It is launch-injected: `BedStartCmd` strips the ambient event-source and receiver variables
and injects `FABRIK_EVENT_SOURCE=poll` for the gate's initial start, and each leg's restart
(`TestSwitchTrainMode` → the harness's `StartFabrikTestBed`) injects the cell's source — `tailscale` only
for a webhook cell, which is App-auth only — with the cell's planned cadence (60 s for every planned
cell; `E2E_BED_POLL_SECONDS` is the operator override and still wins). The single definition is
`tests/e2e/bedevents`, an untagged package shared by both launch sites and the tests.

* **`bed-webhook-provisioning`** (exit 7): per bed, a hostname distinct across beds, the webhook
  secret variable, and an auth key variable or a stored tailscale login. Presence only. A bed that has
  all three is webhook-capable; the check fails only when the plan has a webhook cell and no bed is.
* **Delivery preflight** (exit 4, `RunLeg`, webhook cells only): the daemon's tailscale transport
  must be up (`transport-not-up`), the App's `GET /app/hook/config` URL must be the bed's Funnel URL
  as its startup log named it (`hook-url-mismatch`), and a label write on a scratch issue must
  advance the transport's `last_delivery_at` past a baseline taken just before the write
  (`no-delivery`, with the App's delivery log used to say whether GitHub sent it and got an HTTP
  error; a probe that cannot make its own write — no bed token, scratch issue not creatable — is the
  separate `probe-setup` step, and only a `labeled` `issues` delivery for the probe's own write counts).
  It uses one fixed scratch label, `e2e-delivery-probe`, so labels never accumulate on the alpha repo. It retries within `E2E_DELIVERY_PROBE_WAIT` (default 300 s) to let a fresh Funnel
  settle, **blocks on an unreadable reading** (a deliberate difference from the ADR-1974 probes) and
  closes its scratch issue on every path. One `DeliveryProbeResult` per leg and bed lands in
  `probes.json` under `delivery`; no token, auth key or secret is ever printed or archived.

## Multi-bed runs (#1976, ADR-1976)

`E2E_BEDS` is a comma-separated list of bed directories; the first is **bed A**. Unset — the
default — it is the single `FABRIK_TEST_DIR` bed and the run is the single-bed gate described
everywhere else in this file. With two or more beds the gate runs them **concurrently in one
process**, serialized only where they share a GitHub identity.

| File | What |
|---|---|
| `config.go` | `Config.BedDirs`, `parseBeds` (absolute paths; an empty entry, a duplicate by real path — symlinks included — or more than 26 beds is `ExitUsage`) |
| `beds.go` | `BedSpec`, `resolveBedSpec`, the per-bed views (`buildBedGates`/`newBedGate`), `bedEnv`, `envBedSpec`, `prefixWriter`, `CheckBedTopology`, `prepareBeds` |
| `identity.go` | `Identity` + `Role` (engine/harness, #2263), `IdentityOps`/`osIdentityOps` (`Budget` returns the limit too), `ResolveBedIdentities`, `identitySet`, `parseBedAppBanner`/`verifyBedAppIdentity`, `logIdentityBudget` |
| `multibed.go` | `MultiBedScheduler`: assignment, the role-aware identity registry (`idHold`/`resv`), the shared-identity budget floor and its epoch-versioned probe, D8 failure semantics, the closing summary |
| `consumers.go` | `FindCompetingTokenConsumersExcluding`; the #1684 check per bed |
| `reset.go`, `cmd/gate/main.go` | `ResetBeds`, `gate reset --bed <dir>` |
| `ledger.go`, `ledger_recorder.go`, `archive.go` | `Record.Bed`, `VoidBed`, `bed.json`, per-bed `NoteBedConfig` |

* **Per-bed views.** Every piece of bed state already derives from `Cfg.TestBed`, `Cfg.EngineLog`,
  `Cfg.BedToken` and `resetConfig()`: the lock, `bed-run.log`, the isolated gitconfig, build, start
  and stop, the archive's engine-log sampler and `bed-run.log` copy, the RUN INVALID scan, the
  board-lag probe and the reset. So a bed is a **view** of the invocation's `Gate` with its own
  values of those (`newBedGate` copies every field explicitly; a field added to `Gate` must be
  classified there). Shared mutable state is reached through `parent` (the INCONCLUSIVE list) or a
  pointer (`cov`, the one ledger). With one bed there are no views: `beds()` is the root `Gate`.
* **Per-bed resolution (D1).** A bed's `FABRIK_TEST_REPO_ALPHA`/`_BETA`/`FABRIK_TEST_PROJECT_OWNER`/
  `_NUMBER` come from its own `.env`, else the environment, else the defaults; its token is the
  `.env` `FABRIK_TOKEN`; its App installation is the `.env` `E2E_APP_INSTALLATION_ID`. Each leg's
  restart and suite invocations get `FABRIK_TEST_DIR` and those four (`bedEnv`, D2), and the live
  harness honours `FABRIK_TEST_PROJECT_NUMBER`. A single bed named by `E2E_BEDS` resolves the same
  way (#2440, `envBedSpec` → `resolveBedSpec`, without making it a view): `bedEnv` and `resetConfig`
  — and so the delivery preflight, the board-lag probe and reset — use its `.env` repos and board.
  A single bed named by `FABRIK_TEST_DIR` alone is unchanged (environment, then defaults).
* **Order (ADR-1454 kept).** Static preflights once per bed where bed-scoped — auth mode over every
  bed, then `bed-topology`, then the competing-consumer check per bed; the reviewer check, parity
  summary and host-load probe once. The pre-gate once (its record is repo-scoped, D10). Then the live
  preflights: `reviewer-budget` first (below), then `bed-identity` (each bed token's login, one `gh api user` per distinct token) and the
  board-lag probe on each bed's own board. Then `prepareBeds`: `PrepareBedAndReset` per bed,
  **serially**, followed by the engine-SHA check. Nothing live runs before the pre-gate.
* **Topology refusal (exit 7, before the pre-gate).** Two beds with the same App installation (when an
  app leg is planned), the same board, or a shared repo, or a bed with no `FABRIK_TOKEN`. Two beds
  sharing a harness login are **not** refused — their harness use of it is shared (#2263, below).
* **Competing consumers (D5).** The #1684 check runs per bed against that bed's token with **every**
  configured bed's directory excluded, over one process listing, using all requested auth modes
  (the greedy fallback can send any cell to any bed). Another bed's engine is never a competitor; any
  other process on a bed's token — the dev daemon — still refuses.
* **Engine SHA (D11).** `E2E_BED_REF`, `E2E_BED_NO_BUILD` and `E2E_SKIP_PREP` apply to every bed;
  beds resolving to different engine SHAs (including `E2E_SKIP_PREP`'s bed-HEAD path) refuse with
  exit 7, because the ledger is per SHA.
* **Identities (D3/D4, roles #2263).** A cell charges a **set**: `app:<installation id>` on an app leg, plus
  `user:<login>` of the bed's `FABRIK_TOKEN` (the engine's PAT on a pat leg and the harness's token
  on every leg), deduplicated and sorted. Each carries a **role**: the engine's identity is `engine`, the harness token's user is
  `harness` (shared by any number of cells). An App installation used as `engine` is exclusive: no
  other cell holds it in any role. On a pat leg both are one key and `engine` wins
  (`engine+harness`); that engine use **shares** the user with other beds' harness use (ADR 1990),
  so only a second engine on the same user waits. An unresolvable login refuses (exit 7); with no resolver
  configured, the key falls back to `token:<hash>` so equal tokens still collide. After every app
  leg's restart, `verifyBedAppIdentity` reads the last startup in `bed-run.log` and refuses (exit 7)
  unless its `identity: GitHub App installation <N>` line names the `.env` installation;
  `TestBannerFormatsArePinned` pins the parser to the engine's format strings.
* **Scheduling (R3, D6).** Under the sparse matrix with the baseline in the plan, bed A runs the
  baseline cell (`app/on`) and nothing else; the other beds serve a shared
  queue in `sparseOrder`. Otherwise (`--resume`, a filtered or partial run, `E2E_MATRIX=full`) every
  bed serves the shared queue. A cell starts only when its **whole** identity set is free, acquired
  atomically under one mutex (no partial holds, so no hold-and-wait). A shared-queue bed takes the
  first cell whose set is free now and waits only if none is; bed A's own queue is strict. Beds start
  in order, each after the previous one has claimed a cell or registered a wait, so bed A gets first
  claim on a shared identity, and while bed A's next cell waits it **reserves** that cell's
  identities, so a shared-queue bed cannot keep re-acquiring them ahead of it. Each wait is
  logged once per distinct reason: `== waiting: <cell> on bed B needs <identity> exclusively, held by
  bed A (<cell>) ==` (`… as harness` when the holder only shares it; `needs <identity> (harness),
  held exclusively by …` for a harness use blocked by an App engine holder; `needs <identity> (pat
  engine), held as pat engine by …` for a second engine on one user), `…, reserved for bed A's next
  cell ==`, or the budget floor (below). Reservations carry the use: an exclusive reservation blocks
  every other bed, a pat-engine reservation another engine use, and a harness reservation only an
  exclusive use.
* **Shared-identity budget floor (#2263, ADR-2263).** A cell joining an identity others already hold
  as harness starts only if its remaining GraphQL budget is at least `E2E_SHARED_IDENTITY_FLOOR`
  percent (default 40; `0` disables the floor and its probe; non-numeric or outside 0-100 is
  `ExitUsage`) of its real limit (`rateLimit { limit remaining resetAt }`; 5,000 if GitHub reports
  none). The first holder is never probed. `next()` does no I/O: it returns the identities to read,
  the bed's loop probes them outside the scheduler lock (`probeShared`, bounded by `GHAPITimeout`,
  with the joiner's own harness token) and calls `next()` again; a reading is valid only for the
  epoch it was taken in (the epoch moves on every acquire and release), so one reading admits at
  most one join. A bed waiting on the floor re-probes when the next leg finishes or after
  `Config.SharedIdentityReprobe` (5m) and logs `… shares user:x (harness) with bed A (app/on), but its
  budget is below the floor: 1500 of 5000 remaining (floor 40%), resets <t> …` (or `could not be
  read (<err>)`: an unreadable budget counts as below the floor). Its engine is stopped like in any
  other wait. `Gate.roleSplitDisabledForTest` makes every identity `engine` (the pre-#2263 rule) so
  the tests can show they fail without the split.
* **Idle engines are stopped.** A running engine polls with its identity whether or not a leg is
  using it, so a bed's engine is stopped (`stopIdleEngine`, SIGTERM via `StopBedInstance`) while
  the bed waits for an identity and once it has no more cells; every leg's `TestSwitchTrainMode`
  restart starts it again. This is what keeps D5's exclusion of the beds' own engines from the
  #1684 check safe: no bed's engine spends an identity another bed's leg holds. Every bed's
  engine is also stopped when the gate exits (see "Bed engine teardown on every exit"), cancel
  included.
* **Failure (D8).** A failing leg lets the other beds' **running** legs finish but no new cell starts.
  RUN INVALID (exit 3) is narrower: that bed's records for the cell are voided (`VoidBed`), its
  engine identity is marked exhausted, cells charging it **in either role** are not started, and
  everything else goes on.
  The exit code is the first failure's, by time; a cancel returns 130. The per-identity budget
  probes at a leg's end share one `GHAPITimeout` bound, and the reviewer line has its own, so
  neither can trip the post-suite watchdog and slow identity probes cannot starve the reviewer line. `== multi-bed summary ==` lists
  every bed's cells with their outcome, every cell that never started with why, and any exhausted
  identity.
* **Budget lines (R5, also on one bed).** At leg start and end, one
  `== identity budget (leg: app/on, start): app:12345 fabrik-bed[bot] (engine) — 4210 remaining, resets … ==`
  line per identity in the cell's set, marked `(engine)`, `(harness)` or `(engine+harness)`
  (`rateLimit { limit remaining resetAt }`; App identities mint an
  installation token per probe). A failure warns and never gates; no token text reaches the output.
  The existing `budget_before`/`budget_after` harness-token lines are unchanged.
* **Reviewer-token budget guard (#2536, ADR-2536).** `FABRIK_REVIEWER_TOKEN` (the bed `.env`'s,
  read with the live harness's semantics) is the non-author identity the live tests use for reviews
  and "human" comments. It is not in the identity set (no engine/harness role, no scheduling); a
  read-only facility in `reviewer.go` guards its **REST `core`** bucket (`GET /rate_limit`, free,
  live — the "dead gauge" caveat is GraphQL's only) and its **GraphQL** bucket (the inline
  `rateLimit`, 1 point). Beds sharing a token are read once. Every read is bounded (`GHAPITimeout`);
  one that cannot be read is `unavailable` — a warning, never a block. A GraphQL read that fails
  *because* the bucket is exhausted counts as 0 remaining.
  * **Preflight (R1).** The first live preflight, after the free pre-gate and ahead of `bed-identity`
    and the board-lag probe. Below a minimum → exit 7, naming the login (or the bed and variable when
    an exhausted token cannot answer `GET /user`), remaining/limit and reset, never the token.
  * **Cell start (R2).** `Gate.runLeg` — both schedulers — checks before the cell does anything (no
    invocation noted, no restart, no ledger record). Short with a reset inside the hold bound → the
    cell is held (`== holding <cell>: reviewer … ==`, re-checked every `E2E_PROBE_INTERVAL`) and
    starts on recovery; otherwise (reset beyond the bound, past or unknown, or still short at its end)
    it is **not started**: `*ReviewerBudgetError`, exit 3 ("budget exhausted"), nothing voided,
    pairs stay missing for `--resume`. The multi-bed scheduler records it as `not started (reviewer
    token budget exhausted…)`, starts nothing new and does **not** mark the engine identity exhausted.
    A running leg is never touched. In multi-bed the hold happens after the cell's engine/harness
    identities are acquired (the scheduler does no I/O under its lock); it is bounded and logged.
    **An exhausted GraphQL bucket is never held:** the inline `rateLimit` query of an exhausted bucket
    is refused with a rate-limit error that carries no reset time, so the reset is unknown and the cell
    is declined at once (exit 3). Only an exhausted REST `core` bucket, whose reset
    `GET /rate_limit` reports, can be held. `--resume` picks the cell up after the (hourly) reset.
  * **Budget lines (R3).** `== reviewer budget (leg: L, start|end): <login> — core N/L resets T;
    graphql N/L resets T ==`, per bed, beside the identity lines.
  * **Competing consumers (R4).** `E2E_SKIP_TOKEN_CHECK` also skips this. Local `fabrik` processes
    (not any bed's engine) whose cwd `.env` carries the reviewer token (as `FABRIK_REVIEWER_TOKEN` or
    `FABRIK_TOKEN`) are refused, exit 7, naming pid and directory. No pat-leg downgrade (the reviewer is
    a harness identity on every leg). Like #1684 it reads the `.env`, not live process environments;
    other processes and other machines are covered by R1/R2 only.
  * **Knobs.** `E2E_REVIEWER_MIN_CORE` (default 500), `E2E_REVIEWER_MIN_GRAPHQL` (default 100) —
    absolute remaining counts, `0` disables that bucket — and `E2E_REVIEWER_HOLD_MAX` (seconds,
    default 600). The defaults are provisional: tune them from the new budget lines.
* **Ledger and archive (R4).** Every bed writes the one per-SHA ledger. Records carry `bed` (the
  directory, `omitempty`, so the format version is unchanged); a void line with a bed voids only
  that bed's records; each leg archive has `bed.json`; `bedconfig.json` is keyed
  `<invocation>@<bed>` so two beds' legitimately different configs are not drift (legacy
  invocation-only keys are ignored). `RequiredTests`, `ResumeCells`, the evaluator and
  `gate coverage` are unchanged: a pair covered on any bed counts. **One gate process must drive
  every bed**: `Ledger.mu` is process-local, so two gate processes on one ledger are unsupported.
* **Output (D12).** With two or more beds every bed-scoped line is prefixed `[bed A] ` / `[bed B] `,
  written a whole line at a time under a lock shared per stream, so beds never interleave mid-line.
  One bed: no prefix. With the ledger disabled the per-leg log name gains `-bed<X>`.
* **Reset (D9).** `gate reset` resets every configured bed, each with its own token, repos and board,
  serially, continuing past a failure and returning the first failure's code; `--bed <dir>` (or
  `--bed=<dir>`) resets just that directory.

Single-bed behaviour (R6) is unchanged by construction: no views, `SerialScheduler`, no prefix, no
bed variables in a leg's environment. The only additions are the identity budget lines, the
`bed-identity` live preflight (a warning, not a refusal, when the login cannot be resolved), the
banner cross-check on app legs, and the bed attribution in records and archives (plus, since #2263,
the role marker on a budget line). The live two-bed run, and standing up the second bed, are #1990's.

### Second bed (#2263, #1990)

The prerequisites for bed B, how to verify each, the bed `.env` keys and how to retire a bed are in
`tests/e2e/README.md`, "Second bed: prerequisites, verification, retirement". In short: App
`fabrik-bed-2`, repos `handarbeit/fabrik-test-gamma`/`-delta`, board `handarbeit` #7, checkout
`~/dev/fabrik-test-2`, and a bed `.env` with `FABRIK_TOKEN`, `FABRIK_TEST_REPO_ALPHA`/`_BETA`,
`FABRIK_TEST_PROJECT_OWNER`/`_NUMBER` and `E2E_APP_ID`/`E2E_APP_PRIVATE_KEY_PATH`/
`E2E_APP_INSTALLATION_ID`. Run `E2E_BEDS=~/dev/fabrik-test,~/dev/fabrik-test-2 scripts/e2e/run.sh`.
Tune the sharing with `E2E_SHARED_IDENTITY_FLOOR` (percent of the limit; default 40).

## Bed engine teardown on every exit (#2245, ADR-2245)

`Gate.run` defers `teardown.go`'s stop once it reaches the point where it mutates the bed (after
the pre-gate and live preflights, so a pre-gate or precondition failure still touches nothing,
ADR-1454). It runs on every return from there — suite pass or failure, post-suite watchdog, a
failure after the engine was started, SIGINT/SIGTERM of the gate (on a context detached from the
cancelled one, bounded by counted waits) — and in a multi-bed run covers each bed's view, in
parallel. It never changes the exit code; a failed stop only warns.

* **Ownership (R2).** The engine that outlives a gate is the harness's successor from the
  last `TestSwitchTrainMode` restart, not the PID `StartBed` launched, so a PID recorded at start
  is stale. The gate instead snapshots the lock-holder that existed before it touched the bed
  (`pid` + start token). At exit the engine in `<bed>/.fabrik/fabrik.lock` is stopped only if it
  is live, its start token is readable and differs from the snapshot, and it still holds the
  lock's flock (a stale pid recycled by an unrelated process does not). Anything else is left
  running, with the reason in the log line.
* **Ladder (R1).** SIGINT to the engine, wait `StopWait`; a second SIGINT (the engine's force-quit,
  ADR-1393), wait `KillGrace`; then `sessionreap.SignalGroup` (PID + start token re-checked,
  ADR-1957) SIGTERM and SIGKILL, `KillGrace` each. No new knob.
* **Log line (R3).** One per bed: `== bed engine: stopped pid N (...) ==`, `== bed engine: none
  running at exit, nothing to stop ==`, or `warning: bed engine: left pid N running — <why>`.
* **Seam.** `Gate.Procs` (`procs.go`; real `osProcs`, scripted `fakeProcs` in tests) covers
  liveness, signals, start tokens and the flock probe, which are direct syscalls outside the
  `Commander`.
* **Gaps.** SIGKILL of the gate itself cannot run a `defer`. An engine an operator starts by hand
  in the bed *during* a run is indistinguishable from the harness's and is stopped too.
  `E2E_SKIP_PREP` leaves a pre-existing engine alone unless a leg's restart replaced it.

## Behaviour deltas and quirks

The port changes no behaviour on purpose. What follows is every place it differs, or where a
bash quirk was kept on purpose, so nothing is silent.

Deliberate differences, forced by the process model (all in ADR-1994):

1. **Kill escalation.** `with_timeout`/`run_reaped` sent SIGTERM to a process group. The runner
   reaps the whole **session** with `sessionreap.Escalate` (SIGTERM → grace → SIGKILL, grace
   `Config.KillGrace`, default 10s), which also reaches Bash-tool-style `setsid` command
   sessions (#1989) and has a SIGKILL backstop.
2. **Stall signal.** The stall detector watches the time of the last output write, not the log
   file's mtime. Same thing observed from inside; advisory only.
3. **Exit codes for a bed that cannot be prepared.** A failing `git rev-parse`, `git checkout`
   or bed `go build` inside preflight exited with git's/go's own code under `set -e` (128, 1).
   They now exit `4` (preflight failed), which is what `cut-release.sh` documents for "the suite
   never ran".
4. **An unusable `FABRIK_PREGATE_ALLOWED_DIRTY_REGEX`** failed open in bash (`grep -Ev … || true`
   yielded an empty `dirty`, vouching for any tree). A pattern that does not compile now counts
   every change as dirty, so the full pre-gate runs.
5. **`reset` aborts on a failed `gh pr list` / `gh issue list`** with a clear message and exit 1
   (it aborted silently under `set -e` before); the exit status is unchanged. With several beds
   (#1976) `gate reset` resets each in turn, continues past a failed bed, and takes `--bed <dir>`.
6. **A wedged output pipe is detected for a failing suite too.** `exec.Cmd.WaitDelay` reports it
   only for a successful exit, so the runner copies the pipe itself.

Quirks preserved on purpose:

- The per-leg log is `${TMPDIR:-/tmp}/fabrik-e2e-<auth>-<mode>-<runner pid>.json`, so the two
  "on" sub-legs of an auth mode overwrite each other. (#1972 owns the per-cell archive; a
  multi-bed run, #1976, appends `-bed<X>` so two beds never share a name.)
- The terminal echo of suite output is double-spaced (`jq -r` appended a newline to an `Output`
  that already ended in one).
- The timeout-teardown trigger is still a literal `panic: test timed out after` match against the
  whole log (the KNOWN LIMITATION comment in the old script applies unchanged).
- `cut-release.sh`'s `interpret_e2e_exit_code` has no case for exit `6`; it falls through to its
  generic branch, exactly as before. Not changed here.
- `--clean` is honoured only as the first argument; a `-run` anywhere in the arguments skips the
  reviewer check.
- The restart step (`TestSwitchTrainMode`) still has none of the classification/teardown
  machinery the suite step has (its documented KNOWN GAP).

## Live parity evidence

The acceptance check "one live leg through the shim produces the same outcome report as
`run.sh` did at the same SHA" needs a real bed, ~4,000 GraphQL points and an hour or more. It
is performed by an operator (or in Validate) and recorded on the PR; see the PR description.
The report formats are pinned meanwhile by the golden tests in `events_test.go`, whose
expected output was generated by the original `jq`/`column -t` code over a recorded stream.

## Train caps are cleared at every leg switch and reset (#2482, ADR-2482)

The engine persists the merge-train caps (runaway-guard trial window, ejection
counts, auto-repair attempts) in `<bed>/.fabrik/state/engine-decisions/train-caps.json`
(ADR 2349), so a leg switch — a restart of the same bed — used to carry the previous
leg's tripped guard into the next. `restartBed` (`train_caps.go`) now stops the bed's
engine (two SIGINTs through the `Procs` seam, each bounded by `StopWait` /
`KillGrace`; a PID that does not hold the instance lock is never signalled; a
survivor fails the leg), removes that one file (`tests/e2e/bedstate.ClearTrainCaps`)
and only then runs `TestSwitchTrainMode`. `retryInconclusive`'s restart goes through
the same path. `usage-limit.json` is never touched. `gate reset` removes the file when
no live engine holds the bed and otherwise warns and leaves it. The per-instance seam
`Gate.trainCapsClearDisabledForTest` neutralises both for the non-vacuity tests in
`train_caps_test.go`.

## `gh` is started only through `ghCmd` (#2681, ADR-2681)

`gh` 2.105 prints an agent hint on stderr when `CLAUDECODE` or `AI_AGENT` is set. Every
`gh` call in this package builds its `Cmd` with `ghCmd(env, token, Cmd{…})`
(`gh.go`): it sets `Name: "gh"`, removes exactly those two variables from the
environment (a nil `Env` still inherits `os.Environ()`; an empty token leaves the
ambient identity) and leaves session, timeout, grace and writers to the caller.
Values are parsed from stdout only; stderr is for error messages. A static scan
(`gh_scan_test.go`) fails plain `go test ./...` on any `gh` start that bypasses the
helper, so the `env -u CLAUDECODE -u AI_AGENT` wrapper is no longer needed.
