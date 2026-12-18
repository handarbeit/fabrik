# ADR 2681: The live harness and gate runner start `gh` only through one helper

## Status

Accepted (#2681).

## Context

`gh` 2.105 prints an agent hint on **stderr** after PR commands whenever `CLAUDECODE` or `AI_AGENT` is in its environment. The live harness read `gh` with `CombinedOutput()`, so the hint became part of parsed PR URLs and numbers; the 0.0.95 gate, started from a Claude Code session, failed many tests in its first live leg. The workaround was `env -u CLAUDECODE -u AI_AGENT scripts/e2e/run.sh`, which depends on the operator remembering it.

## Decisions

1. **Exact-name strip.** Every `gh` subprocess in `tests/e2e` and `tests/gate` runs with `CLAUDECODE` and `AI_AGENT` removed (one list per package: `ghcli.AgentVars`, `ghAgentVars`). Look-alikes (`AI_AGENT_FOO`, `CLAUDE_CODE_*`) and token variables are kept. Only `gh` is stripped; `git`, `go test` and the bed daemons (FR-010) keep their environment.
2. **Stdout-only success value; stderr kept for failures.** `ghcli.Run` returns stdout alone on success. On failure it returns stdout followed by stderr in `out`, with the error unchanged, because about 114 callers keep the `(string, error)` shape and several match stderr-only text on failure (`HTTP 404`, `HTTP 502`, `Bad Gateway`, `Base branch was modified`, `isTransientGitHubError`, `inconclusive.IsTransientGitHubWrite`). Moving stderr into the error would have silently broken the retry and 404-skip logic on the release-gate path.
3. **Two helpers, not a shared package.** `tests/e2e` is built under the `e2e` tag and `tests/gate` must compile without it, so each gets its own. The e2e helper lives in the untagged subpackage `tests/e2e/ghcli` (the `awaitvisible`/`inconclusive`/`registry` precedent) so its tests and scan run in plain `go test ./...`; the harness's `ghOutput`/`ghOutputWithToken` are thin wrappers. The gate helper `ghCmd` (`tests/gate/gh.go`) is a `Cmd` builder on the `Commander` seam, so call sites keep their own session, timeout, grace and writers, and every `fakeExec` keeps working.
4. **Nil `Env` inherits.** `withoutEnv(nil, …)` yields an empty environment, which would drop `PATH` and the ambient login, so both helpers materialise `os.Environ()` for a nil base. `ledger_skips.go` passes no token and keeps the ambient identity (empty token sets no `GH_TOKEN`).
5. **Static scans.** Each package has an untagged `go/parser` scan failing on `exec.Command("gh")`, `exec.CommandContext(…, "gh")`, `exec.LookPath("gh")`, `Name: "gh"`, `.Name = "gh"` and `sh|bash -c "… gh …"` outside the helper. A `gh` name held in a variable is not caught (FR-008 is literal). Each scan has a deliberate-violation fixture and asserts it visited a non-trivial tree, so it cannot pass vacuously.
6. **Neutralisation seams** (`ghcli.SetNeutralisedForTest`, `ghKeepAgentEnvForTest`) let the tests show they fail with the old behaviour.

## Consequences

No engine file changes, so engine-SHA coverage already recorded for the gate stays valid. The `env -u` wrapper is no longer needed. A later `gh` release that reacts to more variables needs a one-line addition to each list. `scripts/e2e` contains no `gh` call.
