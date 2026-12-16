# ADR 2682: Deny `gh event listen` to workers; keep `CLAUDECODE`/`AI_AGENT`

## Status

Accepted (2026-12-16). Amends ADR 1365 (`--disallowedTools` also carries permission rules).

## Context

`gh` 2.105.0 (released 2026-11-17) prints an agent hint on **stderr only** after PR commands when
either `CLAUDECODE` or `AI_AGENT` is set (any non-empty value). Checked against the real CLI:

- `gh pr view <open PR>` prints an ~800-byte hint, also with `--json state`; stdout is unchanged.
- No hint for a merged/closed PR, or for `gh pr list`, `gh pr status`, `gh pr diff`; none with neither variable set.
- The hint tells the model to run `gh event listen --resource <PR> --event … [--timeout …]`. That command blocks until a PR event arrives (it exits on the first event by default; `--timeout`, `--count`, `--follow`). It is a preview available to accounts enabled for event subscriptions.

Fabrik workers run under Claude Code, so every worker's `gh pr view` carries the hint. It happened in
production: `shadoworg/fantasy#2225` (Validate comment review, 2026-12-07) ran `gh event listen … --timeout 8m`.
It failed at once only because the preview is not enabled for that App installation (HTTP 403). Where it is
enabled, a headless worker would hold a slot idle for the timeout it picks, bounded only by the inactivity and
wall-time kills, waiting for an event no headless stage can use. This is the `ScheduleWakeup`/`Monitor` pattern
(ADR 1365) reached through Bash.

## Decisions

1. **Deny `Bash(gh event listen:*)`** by adding it to the unconditional `disallowedTools` slice
   (`engine/claude.go`), emitted on both argument-building paths. Those are stage dispatch (`InvokeClaude`) and
   `InvokeClaudeForComments`, which comment review, CI-fix/review/rebase reinvokes and merge-train conflict
   resolution all use. The rule is the narrow `listen` form; `gh event subscription …` management is not a blocking wait.
2. **Real-CLI verification** (Claude Code 2.1.348, `gh` 2.105.0). With `--allowedTools Bash(gh:*)` plus the deny rule,
   `gh event listen` was refused under `--permission-mode dontAsk` **and** under `--dangerously-skip-permissions`
   (`fabrik:unrestricted`); without the rule it ran in both. Variants denied: plain, `cd x && …`, `env gh …`,
   `FOO=1 gh …`, an absolute path (including the App-mode `gh` shim path). **Not denied:** `bash -c 'gh event listen …'`,
   scripts, a copied binary. This residual is accepted; the prefix mechanism cannot close it. The denial is by
   command, so future hint wording changes do not affect it.
3. **The denial is a runtime refusal, not a schema exclusion.** The four existing entries are absent from the tool
   schema and never reach `permission_denials`. This one is offered and refused, so it appears there. ADR 1365's
   statement that `--disallowedTools` only operates on whole tool names is amended accordingly. To keep a harmless
   refusal from looking like a mode/allowlist problem, `classifyToolsDenied` skips denials whose Bash command is
   `gh event listen` (`isGHEventListenDenial`: the command line is split at `&&`, `||`, `;`, `|` and newlines and any one simple command matches, tolerating `NAME=value`, `env`, `timeout [-s SIG] DURATION`, `time`, `nohup`, `nice` and an absolute `gh` path; the CLI's compound-command denial of these forms was not re-verified, so the classifier errs towards skipping. A listen hidden in `bash -c '…'` is not recognised and stays an ordinary denial, as it is not denied by the rule either).
   Otherwise a worker that tried it and did not finish would get `fabrik:tools-denied`, a misleading remediation
   comment and up to `MaxToolsDeniedRetries` exempt retries. Every other denial classifies as before.
4. **Keep `CLAUDECODE`/`AI_AGENT` in the worker environment (no removal sentinels).** Claude Code injects both into
   every Bash child itself: with `env -u CLAUDECODE -u AI_AGENT` on the `claude` process, and with a `--settings`
   env override, its Bash tool still showed `CLAUDECODE=1` and `AI_AGENT=claude-code_<version>_agent`. A sentinel in
   `buildClaudeEnv` would be a silent no-op that no worker-env test could prove, since the CLI re-adds them after
   Fabrik builds the env. Nothing in Fabrik or the shipped skills reads either variable. A `gh` shim that unsets them
   was rejected: it exists only under App auth, an absolute-path `gh` bypasses it, and it is beyond this issue's scope.
   The denial is therefore the only mitigation. `internal/workerenv` is unchanged (neither is a `FABRIK_*` name).
5. **Pruefer: no change.** It never runs `gh`; its subprocesses are `claude` and `git` (`git` prints no hint; its
   `CombinedOutput` use is unaffected). The reviewer grant does not include `gh`, so `gh event listen` is already
   refused under `dontAsk`, and `validateReviewToolRule` refuses `gh` as an operator `review_tools` extra. No stdout
   and stderr parsing is exposed to the hint. A deny entry in `reviewShellDeny` would be unreachable and was not added.
6. **Skills: no change.** No shipped skill mentions `gh event` or tells a worker to wait for a PR, CI or review event
   in a stage; existing wording forbids backgrounding and polling and says to emit `FABRIK_STAGE_COMPLETE` rather than
   wait on CI. The one bounded wait ("wait 10 seconds and re-query once", validate) is unrelated to events.
   `plugin/shipped_files.json` is untouched.

## Consequences

- A worker's attempt to run `gh event listen` is refused on every invocation path and permission mode.
- A worker can still reach it through `bash -c`/scripts; the inactivity and wall-time kills remain the bound.
- A future `gh` subcommand with the same blocking behaviour would need its own rule.
- The behaviour depends on the CLI's rule matching and denial reporting, verified on Claude Code 2.1.348 only.
- Tests: `engine/gh_event_listen_deny_test.go` (per-path args on dontAsk and unrestricted, non-vacuity with the slice
  emptied, classifier table, `interpretClaudeResult` case).
