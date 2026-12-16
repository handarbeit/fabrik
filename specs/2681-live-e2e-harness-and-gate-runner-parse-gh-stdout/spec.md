# Feature Specification: Live e2e harness and gate runner parse `gh` stdout only and strip agent variables

**Feature Branch**: `fabrik/issue-2681`
**Created**: 2026-12-16
**Status**: Specified
**Input**: User description: "Live e2e harness and gate runner: parse gh stdout only and strip agent variables (gh 2.105 hint)

## Problem

`gh` 2.105.0 (2026-11-17) prints an agent hint on **stderr** after PR commands (`gh pr view`, `gh pr create`, `gh pr list`, …) whenever `CLAUDECODE` or `AI_AGENT` is set in its environment. The hint is a multi-line block starting `hint: if you need to wait for this pull request … use this instead of polling: gh event listen …`. Verified by setting each environment variable alone under `env -i`: only those two variables trigger it.

The live e2e harness reads `gh` output with `CombinedOutput()` (`tests/e2e/harness.go` `ghOutput`, `ghOutputWithToken`), so the hint becomes part of parsed values. The 0.0.95 gate, started from a Claude Code session, failed many tests in its first live leg because of it, for example:

> comment_landing_gate_test.go:88: could not parse member PR number from "https://github.com/handarbeit/fabrik-test-alpha/pull/12235\nhint: if you need to wait …"

The workaround used for the 0.0.95 gate was `env -u CLAUDECODE -u AI_AGENT scripts/e2e/run.sh …`.

## Requirements

- R1: Every `gh` subprocess the live harness (`tests/e2e`) and the gate runner (`tests/gate`) start parses **stdout only**. stderr is kept for error messages, never mixed into values. Audit every call site, including `tests/gate/{budget,delivery_probe,identity,ledger_skips,probes,reset}.go`.
- R2: Those `gh` subprocesses run with `CLAUDECODE` and `AI_AGENT` removed from their environment, so the output is the same whatever session starts the gate. Use one shared helper per package; a test fails if a `gh` call site does not use it.
- R3: The bed daemons the gate starts are not changed by this issue; the worker side is its sibling issue.

## Scope

- In: `tests/e2e`, `tests/gate`, `scripts/e2e` if any shell call parses `gh` output.
- Out: engine and worker behaviour (sibling issue).

## Acceptance

- A unit test (untagged, so it runs in CI) runs the helper against a fake `gh` that writes the hint to stderr and a value to stdout, and gets the clean value. With the helper neutralised to the old `CombinedOutput`, the test fails.
- A static scan test fails on any `exec.Command("gh", …)` / `Cmd{Name: "gh"}` in `tests/e2e` or `tests/gate` that bypasses the helper.
- No engine (non-test) file changes, so the 0.0.95 gate's coverage for the engine SHA stays valid."

## Background

Starting with `gh` 2.105.0, a `gh` run whose environment carries `CLAUDECODE` or `AI_AGENT` appends a multi-line agent hint to **stderr** after PR commands. The live e2e harness merges stderr into stdout when it reads `gh` output, so the hint ends up inside values the tests parse: PR URLs, PR numbers, JSON. When the 0.0.95 release gate was started from a Claude Code session, many tests failed in the first live leg with errors such as "could not parse member PR number from `<url>\nhint: …`". Those failures say nothing about the engine. They only show that the harness's output handling is fragile.

The gate was rescued by wrapping it in `env -u CLAUDECODE -u AI_AGENT`. That depends on the operator remembering to do it, and it breaks again whenever someone starts the gate from an agent session. The fix is to make the harness and gate runner independent of how they were started. Parsed values must come from stdout alone, and `gh` subprocesses must not see the agent variables. The harness and gate runner are test infrastructure, not engine code, so the fix must not change the engine and so must not invalidate the engine-SHA coverage already accumulated for the 0.0.95 gate.

A scan of `tests/` shows `gh` subprocess call sites in the harness (`tests/e2e/harness.go`) and in several gate runner files (`budget.go`, `delivery_probe.go`, `identity.go`, `ledger_skips.go`, `probes.go`, `reset.go`). `scripts/e2e` contains no `gh` calls today.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - The gate gives the same result whichever session starts it (Priority: P1)

A maintainer starts the release gate from inside a Claude Code session, or from any other session that exports `CLAUDECODE` or `AI_AGENT`. The live legs behave exactly as they do from a plain terminal. No test fails because of text `gh` printed for agents, and nobody has to remember an `env -u` wrapper.

**Why this priority**: This is the failure that broke the 0.0.95 gate. Without it, release gating from an agent session is unreliable.

**Independent Test**: Run a harness `gh` call against a fake `gh` that prints a value on stdout and an agent hint on stderr whenever `CLAUDECODE` or `AI_AGENT` is set. The parsed value must equal the stdout value exactly, with and without those variables set in the parent environment.

**Acceptance Scenarios**:

1. **Given** `CLAUDECODE=1` in the gate's environment and a `gh` that prints a hint on stderr, **When** the harness reads a PR URL or number, **Then** the parsed value is exactly the stdout value.
2. **Given** `AI_AGENT` set and `CLAUDECODE` unset, **When** any harness or gate-runner `gh` call runs, **Then** the subprocess environment contains neither variable.
3. **Given** a `gh` command that fails with a message on stderr, **When** the harness reports the failure, **Then** the error message includes the stderr text, and no value parsed from stdout includes it.

---

### User Story 2 - Gate runner `gh` calls are equally robust (Priority: P1)

The gate runner's own `gh` calls (budget, delivery probe, identity resolution, ledger skip classification, environment probes, bed reset) parse stdout only and run without the agent variables. Preflights and probes therefore do not misread a hint as data. For example, a budget JSON or identity login must not be corrupted into an "unavailable" or wrong answer.

**Why this priority**: The runner decides whether live budget is spent and which identities are free. A corrupted read here can wrongly block or wrongly admit a leg.

**Independent Test**: Each gate-runner call site is exercised, or its shared helper is, against the fake `gh`. The result is the clean stdout value.

**Acceptance Scenarios**:

1. **Given** the fake `gh` emitting a hint on stderr, **When** the gate reads the bed identity or a rate-limit budget, **Then** the parsed result is the same as with a silent `gh`.
2. **Given** the gate runner's `gh` subprocess, **When** its environment is inspected, **Then** `CLAUDECODE` and `AI_AGENT` are absent, and all other variables (including token variables) are unchanged.

---

### User Story 3 - A new `gh` call that skips the helper is caught in CI (Priority: P2)

A future contributor adds a `gh` call to `tests/e2e` or `tests/gate` and uses `exec.Command("gh", …)` directly. Plain `go test ./...` fails and points at the offending call site, so the same bug cannot come back unnoticed.

**Why this priority**: Without a guard the fix decays; the next call site added reintroduces the problem, probably during a release gate.

**Independent Test**: A static scan test over the two packages' non-test sources reports a deliberately bypassing call site in a fixture, and reports none in the real tree.

**Acceptance Scenarios**:

1. **Given** a source file containing `exec.Command("gh", …)` or a `Cmd{Name: "gh"}` literal outside the shared helper, **When** the scan test runs, **Then** it fails and names the file and line.
2. **Given** the current tree after this change, **When** the scan test runs, **Then** it passes.

---

### Edge Cases

- A `gh` command exits non-zero: the error must still carry the stderr text so failures stay diagnosable. Stdout parsing is not attempted on the error path.
- A `gh` command succeeds but writes warnings or the hint to stderr: the warnings are neither parsed nor treated as failures.
- `gh` is invoked with an explicit token (the harness's token-bearing variant): token handling is unchanged; only the two agent variables are removed.
- `gh` is invoked through a `Commander` seam in the gate runner (tests use fakes): the helper must work through that seam, and fakes must see the sanitised environment.
- Both variables set, only one set, or neither set: all three produce identical output.
- Variables that merely resemble the two (for example `CLAUDE_CODE_*` or `AI_AGENT_FOO`) are not removed. Only the exact names are in scope (see Assumptions).
- A `gh` call made through a shell string (for example `sh -c "gh …"`) must not slip past the guard (see FR-008).

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: Every `gh` subprocess started by the live e2e harness (`tests/e2e`) must have its value parsed from stdout only; stderr must never be merged into the value.
- **FR-002**: Every `gh` subprocess started by the gate runner (`tests/gate`), including the call sites in `budget.go`, `delivery_probe.go`, `identity.go`, `ledger_skips.go`, `probes.go` and `reset.go`, must have its value parsed from stdout only.
- **FR-003**: When a `gh` subprocess fails, the reported error must include its stderr text, so diagnostics are not lost by the stdout-only rule.
- **FR-004**: Every `gh` subprocess started by `tests/e2e` and `tests/gate` must run with `CLAUDECODE` and `AI_AGENT` removed from its environment. All other environment variables, including token variables the call sites set, must be preserved.
- **FR-005**: Each of the two packages must have exactly one shared helper that implements FR-001, FR-003 and FR-004, and every `gh` call site in that package must go through it.
- **FR-006**: An untagged unit test (so it runs in CI) must run the helper against a fake `gh` that prints a hint on stderr and a value on stdout and must assert that the clean value is returned. The test must fail when the helper is neutralised back to combined-output reading.
- **FR-007**: A unit test must assert that the helper's subprocess environment lacks `CLAUDECODE` and `AI_AGENT` when the parent has them set, and fail when the stripping is neutralised.
- **FR-008**: An untagged static scan test must fail on any `exec.Command("gh", …)`, `exec.CommandContext(…, "gh", …)` or `Cmd{Name: "gh"}` in non-test sources of `tests/e2e` or `tests/gate` that bypasses the shared helper, naming the offending location. The scan must itself be shown to detect a bypass (deliberate-violation fixture).
- **FR-009**: If any shell script under `scripts/e2e` parses `gh` output, it must follow the same rules (stdout only, agent variables removed). If none does, no change is made there.
- **FR-010**: The change must touch no engine (non-test) file, and must not change how bed daemons the gate starts are launched or what environment they receive.

### Key Entities *(if applicable)*

- **Agent hint**: The multi-line `hint:` block `gh` 2.105+ writes to stderr when `CLAUDECODE` or `AI_AGENT` is set.
- **Shared `gh` helper**: One per package (`tests/e2e`, `tests/gate`); the only sanctioned way to start `gh` in that package.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: Starting the gate from a session with `CLAUDECODE` and/or `AI_AGENT` set produces the same live-test outcomes as starting it with both unset, with no `env -u` wrapper (zero tests failing because of hint text).
- **SC-002**: With a fake `gh` that emits the hint on stderr, every harness and gate-runner `gh` read returns the clean stdout value; with the helper's stdout-only handling neutralised, the helper unit test fails.
- **SC-003**: Plain `go test ./...` fails for a `gh` call site added in `tests/e2e` or `tests/gate` that bypasses the helper, and passes on the real tree.
- **SC-004**: The diff contains no non-test engine files, so engine-SHA coverage already recorded for the 0.0.95 gate remains valid for the release.

## Assumptions

- Only the exact variable names `CLAUDECODE` and `AI_AGENT` are stripped. They are the only two verified to trigger the hint; other agent-style variables are left alone. If a later `gh` release adds more, extending the helper's list is a one-line change.
- Stripping is done for `gh` subprocesses only; other subprocesses (`git`, `go test`, the bed daemon) keep their environment. Stripping those would be out of this issue's scope, and the bed daemon is explicitly excluded by FR-010.
- Stdout-only parsing is applied unconditionally, not only when the agent variables are set, so behaviour does not depend on the environment.
- The two packages each get their own helper because `tests/e2e` is built under the `e2e` tag and `tests/gate` must compile without it; a shared helper across them would couple the two.
- Where the gate runner uses a `Commander` seam, the helper builds on it rather than bypassing it, so existing fakes keep working.
- The helper's name and location are left to the Plan stage.

## Out of Scope *(optional)*

- Engine and worker behaviour, including the `gh` calls workers make and the worker environment (the sibling issue).
- Changing the environment of bed daemons the gate starts (R3).
- Handling any other `gh` output change not related to the agent hint.
- Reworking the gate to detect agent sessions or warn the operator.

## Source References *(optional)*

- `tests/e2e/harness.go` (`ghOutput`, `ghOutputWithToken`), the `CombinedOutput` call sites the issue names
- `tests/gate/{budget,delivery_probe,identity,ledger_skips,probes,reset}.go`, the gate-runner `gh` call sites
- The 0.0.95 gate failure in `comment_landing_gate_test.go` and the `env -u CLAUDECODE -u AI_AGENT scripts/e2e/run.sh` workaround
