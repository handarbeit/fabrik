# ADR 2642: Classify an expired Claude login as an account-wide authentication hold

## Status

Accepted. Narrows ADR-1458 (an `api_error` is transient and per-invocation) the way ADR-1811 did for
429; mirrors ADR-1120/ADR-1183 (the account-wide usage-limit hold and its clear command); applies
ADR-2407's rule that a refused dispatch owns an admission cooldown. Community report #2632 is the
report behind this (mentioned for context only).

## Context

When the worker's Claude login expires every invocation ends with `terminal_reason: "api_error"` and
the structured `error: "authentication_failed"`. `classifyAPIErrorExit` accepted it as a transient
`api_error`: uncharged, retried on cooldown, no bound. Two items looped for ~13 hours (~150
invocations) while `fabrik_situation` said `nothing_needs_you: true`, and because the worker used a
dedicated `CLAUDE_CONFIG_DIR` the operator renewed the wrong login first.

The result shape was captured live against an empty `CLAUDE_CONFIG_DIR`
(`engine/testdata/auth_failed_not_logged_in_stream.jsonl`): exit status 1; a synthetic **assistant**
line carrying `"error":"authentication_failed"`, `"is_api_error_message":true`; and a result line with
`is_error:true`, `num_turns:1`, `total_cost_usd:0`, `api_error:"no_credential"`, `result:"Not logged in ·
Please run /login"`. The `error` field is **not** on the result line. An *expired* (rather than absent)
login was not capturable; its result text per the report is "Failed to authenticate: this login reached
its time limit…". The assumption that it carries the same structured assistant `error` is unverified.

## Decisions

1. **A distinct error type, `claudeerr.AuthFailedError`.** Neither `APIErrorExit` (transient by
   ADR-1458: it feeds the comment breaker and never holds) nor `UsageLimitError` (deadline,
   persistence, usage-limit labels) has the right semantics, and reusing either would change their
   behaviour (FR-012). The classifier sits after the usage-limit split and before `classifyAPIErrorExit`, so a
   429 can never read as auth and the resume-failure counter is never touched (ADR-1414).

2. **Classification is structural; the text fallback is deliberately narrow (Requirement 1).** In
   order: the result object's own `error` field; the top-level `error` key of an `assistant`/`result`
   stream line (a JSON key lookup, never message content or a substring scan — this is where the CLI
   puts it); and only if **no structured `error` appears anywhere** in the stream, the CLI's own
   `result` text (`Failed to authenticate`, `login reached its time limit`, `Not logged in`), and only
   for an `is_error` result with `num_turns <= 1`. A different structured value (`rate_limit`) stops the
   fallback. The same real-work guard (`invocationGuardUsage`) as the other classifiers applies. Stage-written
   prose can never trigger it. Under-detecting costs retries; over-detecting would hold a healthy account,
   so every ambiguity resolves to "not auth". The clean-exit path (`is_error`, not completed) runs the same
   classifier, because the exit status on an expired login is not verified to be non-zero.

3. **An account-wide, in-memory hold with no deadline** (`claude_auth_hold.go`), independent of the
   usage-limit hold. Not persisted: after a restart the first failing invocation re-establishes it at the
   cost of one failed invocation, and a persisted hold would have to be proven stale on every start.

4. **Gates at every invocation site, pre-lock and innermost.** Read-only pre-lock gates (stage dispatch,
   comment review, reinvoke) avoid lock and worktree churn for the length of a hold and record a
   `retry-backoff` cooldown until the next probe (ADR-2407, ADR-2232); the reinvoke refunds its cycle
   (ADR-1812). The innermost gate, where the probe is claimed, sits before the invocation in the stage,
   comment and merge-train paths. An authentication failure charges nothing and the comment path
   bypasses both breakers. No item is paused, labelled or commented on: the condition is account-level
   and is surfaced once.

5. **Half-open probe, not a spawned probe.** One real invocation is admitted at the innermost gate once
   `nextProbeAt` passes (default 5 minutes, `--claude-auth-probe-interval`). A spawned `claude -p` or
   `claude auth status` would need a new invoker interface, a goroutine lifecycle and a sim fake, and
   `claude auth status` may report "logged in" for an expired token. The half-open probe goes through the
   worker's own environment and scrub, so it is the most faithful signal, costs about nothing when it
   fails and is real work when it succeeds. Its cost is that it needs an eligible item: with none the hold
   simply persists, which is harmless. Only the probe lifts the hold (or the operator): a success from a
   worker that began before the hold must not undo it. An inconclusive probe (network, 5xx) never lifts it.

6. **The operator override extends `fabrik:clear-claude-limit` / `fabrik_clear_claude_limit`** rather than
   adding a label and tool. The operator's intent ("Claude cannot run, retry now") is the same, no new
   `attention.MeaningOf` entry, label sweep or MCP tool is needed, and the action refuses only when neither
   hold is active and names which it cleared. On any lift the items the hold put on cooldown are
   re-admitted at once.

7. **Surfaces.** One `claude_auth:account` warnings-panel entry naming the worker profile
   (`claudeprofile.Current()`, never `os.Getenv`, ADR-2293's provenance invariant), `fabrik_health.claude_auth_hold`
   (present only while held), a `claude-auth-failed` situation anomaly (so `nothing_needs_you` is false)
   and account-wide immediate `claude-auth-failed` / `claude-auth-restored` events, one pair per episode. The
   usage-limit hold is not converted to an anomaly (out of scope).

8. **The advertised unattended remedy needs a passthrough.** `CLAUDE_CODE_OAUTH_TOKEN` is in the scrubbed
   Anthropic auth namespace (ADR-1346), so `claude setup-token` helps workers only when the variable is also
   listed in `FABRIK_ANTHROPIC_ENV_PASSTHROUGH`. The panel text and the User Guide say so; the scrub is unchanged.

## Consequences

- An expired login stops after one failed invocation per worker already in flight; thereafter at most one
  probe per interval.
- Seams: `SetClaudeAuthHoldDisabledForTest` (the neutralisation the sim twin uses to reproduce the loop),
  `SetClaudeAuthProbeIntervalForTest`. Sim twin `tests/sim/claude_auth_hold_test.go`.
- Unverified: the exact shape of an *expired* (not absent) login, and the CLI's exit status for it. Both
  are covered by the two placements and the clean-exit path; a shape with neither would fall through to
  today's transient handling.
