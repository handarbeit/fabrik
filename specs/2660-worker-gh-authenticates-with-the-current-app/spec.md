# Feature Specification: Worker `gh` authenticates with the current App installation token

**Feature Branch**: `fabrik/issue-2660`
**Created**: 2026-12-05
**Status**: Specified
**Input**: User description: "## Problem

Under GitHub App auth, a worker's `gh` gets its token once, at spawn. `buildClaudeEnv` sets `GH_TOKEN`/`GITHUB_TOKEN` from `claudeGHTokenOverrideFn` (`engine/claude.go`, which is `ghAppClient.Token`, `engine/engine.go`). A running child never sees a refreshed value. Worker `git` is unaffected: the ADR 1846 credential helper reads `.fabrik/state/github-app-git-token`, which `runAppGitTokenWriter` (`engine/app_git_credential.go`) rewrites on every rotation. `gh` reads only the environment.

The refresh loop renews about 5 minutes before expiry (`tokenRefreshMargin`, `internal/githubauth/tokenauth.go`). So a worker started just before a refresh inherits a token with as little as ~5 minutes left, and the 401 is not limited to stages over an hour long. When it happens, `gh` fails with `HTTP 401: Bad credentials` and the worker silently skips steps: resolving fixed review threads, updating the PR description, reading the merge state. ADR 1713 accepted this as a known gap. The report shows its consequences are not acceptable.

Community report: #2659 (mention it in the PR body for context; do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — next to #2659).

## Requirements

- **R1 — `gh` reads the current token for the whole life of the worker.** Under App auth, every `gh` process a worker starts (including from a Bash command session and from plugin hooks) authenticates with the token that is current when that process starts, not the one current at worker spawn. The recommended approach is a `gh` shim first on the worker's `PATH`. It sets `GH_TOKEN`/`GITHUB_TOKEN` from the token file `runAppGitTokenWriter` maintains, then execs the real `gh`, which is resolved once by the engine and passed by absolute path, so the shim never finds itself. Any design that meets R1 is acceptable.
- **R2 — fail closed and loud.** If the token file is missing or unreadable, the shim falls back to the environment value (today's behaviour) and writes one line to stderr naming the problem. It never hangs and never prints the token.
- **R3 — PAT mode is byte-identical.** No shim, no `PATH` change, and the same environment as today.
- **R4 — spawn-time token freshness.** A worker started when the current installation token has less than 10 minutes left first triggers a refresh and gets the new token. This protects anything that reads `GH_TOKEN` directly rather than through `gh`. It is bounded: one refresh, and a failed refresh still spawns with the current token, logged.
- **R5 — the token never reaches argv, logs or the stage output.** It is never written outside the existing 0600 token file. This is covered by tests.
- **R6 — docs.** Update the residual-limitation text in `engine/claude.go`, `engine/app_git_credential.go`, ADR 1713/1846 references, `docs/USER_GUIDE.md` \"GitHub App Authentication\" and `CLAUDE.md` (the \"Known gap\" sentence), and regenerate `docs/llms-full.txt`.

## Scope

Out of scope:
- Pruefer's review processes.
- Rewriting `GH_CONFIG_DIR/hosts.yml`.
- A worker-output detector for `gh` 401s. That is optional: add it only if cheap, as a log line, never a pause.

## Acceptance

- A test spawns a worker environment under App auth, rotates the token file, and shows a `gh`-shaped child started afterwards sees the new token. Neutralising the shim makes the test fail.
- A test shows a PAT-mode worker environment is unchanged.
- A test of R4 at <10 min remaining shows that one refresh happens.
- A sim twin, or a recorded reason in `tests/sim` that there is none: the sim injects a `ClaudeInvoker` and never builds the real worker environment, which is the same reasoning as #2470.
- `go test -race ./...` passes."

## Background

Under GitHub App auth the engine mints short-lived installation tokens (about one hour) and renews them in the background roughly 5 minutes before expiry. A worker (a Claude Code process running a stage, comment pass, or review/CI-fix/rebase round) receives `GH_TOKEN`/`GITHUB_TOKEN` in its environment exactly once, when it is spawned. A running process's environment cannot be updated, so a long-lived worker keeps using a token that eventually expires.

The failure is not limited to stages that run longer than an hour. Because the refresh happens about 5 minutes before expiry, a worker started just before a refresh inherits a token with as little as roughly 5 minutes left. Once that token expires, every `gh` call the worker makes fails with `HTTP 401: Bad credentials`. The worker does not stop. It silently skips the steps that need `gh`, such as resolving review threads that its fix addressed, updating the PR description, or reading the PR's merge state. The community report (#2659) shows this is not an acceptable residual risk, which ADR 1713 had accepted as a known gap.

Worker `git` is not affected. The HTTPS credential helper (ADR 1846) reads the installation token from a 0600 file under `.fabrik/state/`, and the engine rewrites that file whenever the token rotates (checked every 30 s). `gh` has no equivalent and reads only its environment.

Code observation that shapes the requirements: that token file is currently written only when App auth is combined with HTTPS git. Under App auth with SSH git (a configured `git_ssh` or a global HTTPS→SSH rewrite), no file exists and any leftover one is removed at startup. A fix that reads the file must therefore make the file available whichever git transport is in use (see FR-005 and the assumptions).

This work was raised from community report #2659, mentioned here for context only.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A long-running worker's `gh` keeps working past a token rotation (Priority: P1)

An operator runs Fabrik under GitHub App auth. A stage worker is spawned, runs for a long time (or is spawned shortly before a token refresh), and during its run the installation token rotates. Every `gh` command the worker starts after the rotation authenticates successfully with the new token, including commands run from a Bash command session and from plugin hooks.

**Why this priority**: This is the defect. Without it, workers silently skip review-thread resolution, PR description updates and merge-state reads, with no signal to anyone.

**Independent Test**: Build a worker environment under App auth, rotate the token file after spawn, then start a `gh`-shaped child process using that environment and check it sees the new token. Neutralise the mechanism and the same check must fail.

**Acceptance Scenarios**:

1. **Given** App auth and a worker spawned with token A, **When** the token rotates to B and the worker then starts `gh`, **Then** that `gh` process authenticates with B.
2. **Given** the same worker, **When** `gh` is started from a Bash command session or a plugin hook rather than directly, **Then** it also authenticates with the current token.
3. **Given** a worker started when the token had only about 5 minutes left, **When** the token expires and `gh` is then run, **Then** the call succeeds instead of returning `HTTP 401`.

---

### User Story 2 - A missing or unreadable token source degrades visibly, never hangs (Priority: P1)

If the source of the current token cannot be read, `gh` still runs with the token the worker was spawned with, and the operator gets one clear line saying why. Nothing hangs and the token is never printed.

**Why this priority**: The mechanism sits in front of every `gh` call a worker makes. A failure there must not turn into worker hangs or a credential leak.

**Independent Test**: Remove or make unreadable the token file, run a `gh`-shaped child, and check it ran with the spawn-time token, wrote exactly one line to stderr naming the problem, and that line does not contain the token.

**Acceptance Scenarios**:

1. **Given** a missing token file, **When** the worker runs `gh`, **Then** `gh` runs with the spawn-time environment token and one stderr line names the missing file.
2. **Given** an unreadable or empty token file, **When** the worker runs `gh`, **Then** the same fallback and one line naming the problem apply.
3. **Given** any failure, **Then** the wrapper exits or proceeds without waiting indefinitely, and no output contains the token value.

---

### User Story 3 - A worker spawned close to expiry starts with a fresh token (Priority: P2)

A worker spawned when the installation token has less than 10 minutes left first triggers a refresh and receives the new token. This protects anything that reads `GH_TOKEN` directly rather than through `gh` (scripts, other tools).

**Why this priority**: It closes the same window for consumers the `gh` mechanism cannot reach, but it is secondary because it does not help a worker that outlives even a fresh token.

**Independent Test**: With a token whose remaining life is under 10 minutes, build a worker environment and verify exactly one refresh was requested and the environment carries the new token; with a refresh that fails, verify the worker still spawns with the current token and the failure is logged.

**Acceptance Scenarios**:

1. **Given** less than 10 minutes of token life left, **When** a worker is spawned, **Then** one refresh occurs before the environment is built and the worker gets the refreshed token.
2. **Given** 10 minutes or more left, **When** a worker is spawned, **Then** no extra refresh is triggered.
3. **Given** the refresh fails, **When** a worker is spawned, **Then** it spawns with the current token, the failure is logged, and no retry loop runs.

---

### User Story 4 - PAT mode is untouched (Priority: P1)

An operator using a personal access token sees no change: same environment, same `PATH`, no wrapper.

**Why this priority**: PAT mode is the default and has no rotation problem; any change there is pure risk.

**Independent Test**: Build a PAT-mode worker environment and compare it with the environment produced before this change.

**Acceptance Scenarios**:

1. **Given** PAT auth, **When** a worker environment is built, **Then** it is identical to today's, including `PATH`, and no wrapper is installed.

---

### Edge Cases

- App auth with SSH git: the token file does not exist today. The `gh` path must still get a current-token source (FR-005).
- The real `gh` is not installed or cannot be found at startup: workers behave as they do today (spawn-time token) and the engine logs this once; the missing tool must not break worker spawn.
- A worker whose own `PATH` handling places other directories first, or a command that calls `gh` by absolute path, can bypass a `PATH`-based mechanism. This is a documented limit, not a failure of the requirements.
- The token file is replaced between the moment it is read and the moment `gh` starts (rotation mid-start): either the old or the new complete token is acceptable, never a partial one.
- A stale token file left by a previous engine run: it must not be preferred over a newer live token.
- Concurrent `gh` invocations from parallel Bash command sessions all read the file safely.
- A `GH_HOST`/GHES configuration: the host environment passed to `gh` is unchanged.
- Multiple concurrent workers: each uses the same engine-wide token source; no per-worker state is shared or leaked between them.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: Under App auth, every `gh` process started by a worker, including from a Bash command session and from plugin hooks, MUST authenticate with the installation token that is current when that `gh` process starts, not the token current at worker spawn.
- **FR-002**: If the current-token source is missing, empty, or unreadable, `gh` MUST still run with the token present in its environment (today's behaviour) and exactly one line MUST be written to stderr naming the problem. It MUST NOT hang and MUST NOT print the token.
- **FR-003**: In PAT mode the worker environment (including `PATH`) MUST be byte-identical to today's, and no wrapper may be installed.
- **FR-004**: When a worker is spawned under App auth and the current installation token has less than 10 minutes of life left, the engine MUST first trigger one token refresh and give the worker the new token. At most one refresh is attempted per spawn; a failed refresh MUST NOT prevent the spawn, which proceeds with the current token and a logged failure.
- **FR-005**: The mechanism in FR-001 MUST work regardless of whether git uses HTTPS or SSH under App auth, so the current-token source must be maintained in both cases.
- **FR-006**: The installation token MUST NOT appear in any process argument list, engine log line, or stage output, and MUST NOT be written anywhere other than the existing owner-only (0600) token file. Tests MUST cover this.
- **FR-007**: The real `gh` the mechanism executes MUST be resolved once by the engine and referenced by absolute path, so that the mechanism can never resolve to itself and loop.
- **FR-008**: The residual-limitation text describing the known gap MUST be updated or removed in `engine/claude.go`, `engine/app_git_credential.go`, the ADR 1713 and ADR 1846 references, `docs/USER_GUIDE.md` ("GitHub App Authentication") and `CLAUDE.md`, and `docs/llms-full.txt` MUST be regenerated.
- **FR-009**: Acceptance tests MUST include: (a) App-auth worker environment + token rotation + a `gh`-shaped child sees the new token, failing when the mechanism is neutralised; (b) a PAT-mode environment unchanged; (c) FR-004 at under 10 minutes remaining performs exactly one refresh. A `tests/sim` twin MUST exist, or the reason there is none MUST be recorded (the sim injects a `ClaudeInvoker` and never builds the real worker environment, as with #2470).
- **FR-010**: `go test -race ./...` MUST pass.

### Key Entities

- **Installation token**: the short-lived GitHub App credential (about one hour) minted and renewed by the engine.
- **Token file**: the owner-only file under `.fabrik/state/` that holds the current installation token and is rewritten on rotation.
- **Worker environment**: the environment built for each Claude worker process at spawn.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A `gh` process started by a worker at any time after a token rotation authenticates with the rotated token (0 `HTTP 401: Bad credentials` attributable to a spawn-time token).
- **SC-002**: With the token file missing or unreadable, 100% of `gh` invocations still run with the spawn-time token and produce exactly one stderr line naming the problem, with no hang and no token in any output.
- **SC-003**: A PAT-mode worker environment is byte-identical before and after the change.
- **SC-004**: A worker spawned with under 10 minutes of token life left triggers exactly one refresh; a worker spawned with 10 or more minutes left triggers none.
- **SC-005**: A scan of argv, engine logs and stage output in the acceptance tests finds the token value 0 times outside the 0600 token file.
- **SC-006**: Neutralising the mechanism makes the acceptance test fail (the test is not vacuous).

## Assumptions

- The token file is the source of truth for "current token" at `gh` start; its rewrite cadence (currently every 30 s) is acceptable because the refresh happens about 5 minutes before expiry, so a lag of that size never serves an expired token.
- Under App auth with SSH git, the token file will be maintained anyway so the `gh` mechanism has a source (FR-005). The current behaviour of deleting it at startup in that mode is changed accordingly. This is an internal, reversible choice.
- The mechanism may be implemented in any way that meets FR-001; a `gh` wrapper placed first on the worker's `PATH` is the recommended approach, not a requirement.
- Callers that invoke `gh` by absolute path, or reset `PATH` themselves, can bypass the mechanism; this is accepted and documented.
- The optional worker-output detector for `gh` 401s is added only if trivial, as a log line and never a pause.
- The threshold of 10 minutes in FR-004 is a fixed default, not an operator setting.

## Out of Scope *(optional)*

- Pruefer's review processes.
- Rewriting `GH_CONFIG_DIR/hosts.yml`.
- A pausing or otherwise behaviour-changing detector for `gh` 401s in worker output.
- Changing the installation token's lifetime or the refresh margin.

## Source References *(optional)*

- Community report #2659 (mentioned for context only; the PR must not use a closing keyword next to it).
- ADR 1713 (known-gap acceptance), ADR 1846 (git credential helper and token file), `engine/claude.go` (`claudeGHTokenOverrideFn`), `engine/app_git_credential.go` (`runAppGitTokenWriter`, `setUpAppGitCredential`), `internal/githubauth/tokenauth.go` (`tokenRefreshMargin`).
