# Feature Specification: Classify an expired Claude login as an account-wide auth hold, not a transient api_error

**Feature Branch**: `fabrik/issue-2642`
**Created**: 2026-12-01
**Status**: Specified
**Input**: User description: the original issue body, verbatim:

> ## Problem
>
> When the worker's Claude login has expired, every invocation ends with `terminal_reason: "api_error"`, `error: "authentication_failed"`, and a result text like "Failed to authenticate: this login reached its time limit…". `classifyAPIErrorExit` (`engine/claude.go`) splits `api_error` only on `api_error_status` 429 (the usage-limit path, ADR-1811). Everything else, an auth failure included, is a transient `api_error`: uncharged and retried on cooldown with no limit. In the community report, two items looped for about 13 hours (~150 invocations) while `fabrik_situation` reported `nothing_needs_you: true`. The worker profile was a dedicated `CLAUDE_CONFIG_DIR`, so the operator renewed the wrong login at first.
>
> Community report: #2632 (mention it in the PR body for context; do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — near it).
>
> ## Requirements
>
> 1. **Classification:** a result whose structured `error` field is `authentication_failed` is classified as a Claude auth failure, distinct from `api_error` and from the usage limit. Decide structurally from the result object, never from stage-written prose. If no structured field is present, a result-text match is acceptable only on the CLI's own `result` field of an `is_error` result with `num_turns <= 1`; the ADR must record that choice.
> 2. **Account-wide hold:** an auth failure suspends dispatch account-wide, like the Claude usage-limit hold. No stage, comment-review or reinvoke worker starts while it holds. The triggering invocation is not charged against `max_retries`, and no item is paused or marked failed.
> 3. **Operator surface:**
>    - a warnings-panel entry (via `warnings.Report`) that names the resolved worker profile (`claudeprofile.Current()`: the path and its source, or "default") and the exact fix: `CLAUDE_CONFIG_DIR=<path> claude auth login`, or `claude setup-token` plus `CLAUDE_CODE_OAUTH_TOKEN` for unattended daemons;
>    - a `fabrik_health` field;
>    - an anomaly in `fabrik_situation`;
>    - one account-wide channel event.
> 4. **Resume:** the hold lifts without a restart, either through a bounded periodic probe (one cheap invocation at most every few minutes, logged) or through an operator action mirroring `fabrik:clear-claude-limit` / `fabrik_clear_claude_limit`. Prefer the probe and keep the action as an override. Once it lifts, the panel entry is resolved and the items dispatch normally.
> 5. **Unchanged:** transient API errors (5xx, overloaded) and the 429 usage-limit path keep today's behaviour.
>
> ## Scope
>
> In scope: classification, the hold, its surfaces, and its lift. Out of scope: a startup auth pre-check (optional; file it separately if wanted).
>
> ## Acceptance
>
> - A test injects an `authentication_failed` result and shows:
>   - dispatch is suspended account-wide, and no further worker invocations happen while the hold stands;
>   - the warning names the profile and the fix;
>   - after auth is restored (probe success or the clear action), items resume.
> - The neutralised fix (no classification) reproduces the loop, so the test is not vacuous.
> - A sim twin covers it in `tests/sim`.
> - A 5xx `api_error` still retries as today.
> - The docs are updated (`docs/state-machine.md`, `docs/USER_GUIDE.md`), with an ADR numbered for this issue.

## Background

When the Claude login used by Fabrik's workers expires, every worker invocation ends with a result whose terminal reason is `api_error` and whose structured `error` field is `authentication_failed` (result text such as "Failed to authenticate: this login reached its time limit…"). Fabrik today separates `api_error` results only on HTTP status 429, which is the account usage-limit hold (ADR-1811). Every other `api_error`, an authentication failure included, is treated as a transient fault: it is not charged against `max_retries` and is retried on a cooldown with no upper bound.

The consequences, seen in community report #2632:

- Two items looped for about 13 hours, roughly 150 invocations, each failing immediately.
- `fabrik_situation` reported `nothing_needs_you: true` throughout, so nothing told the operator that action was required.
- The worker profile was a dedicated `CLAUDE_CONFIG_DIR`, so the operator first renewed the wrong login (the interactive default) and the failure continued.

An expired login is not transient and not per-item. It affects every worker on the account, and only an operator action (re-authenticating the right profile) fixes it. The Claude usage-limit hold already models "the whole account cannot run work right now"; this change adds the same kind of account-wide hold for an authentication failure, with an operator-visible explanation that names the profile to renew.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Stop the retry loop when the login has expired (Priority: P1)

An operator runs the Fabrik daemon unattended. The worker's Claude login expires. The first invocation that hits the failure is recognised as an authentication failure rather than a transient error, and dispatch of all worker types stops account-wide until auth is restored. No item is paused, marked failed, or charged a retry.

**Why this priority**: This is the defect. Without it the daemon burns invocations indefinitely and gives no signal.

**Independent Test**: Inject a worker result with `terminal_reason: "api_error"` and `error: "authentication_failed"`. Verify that no further stage, comment-review, or reinvoke worker starts while the hold stands, that the triggering item has no retry charged and carries no failed or paused state, and that with the classification neutralised the same scenario loops.

**Acceptance Scenarios**:

1. **Given** several items eligible for dispatch, **When** one invocation returns an `authentication_failed` result, **Then** the engine enters an auth hold and starts no further workers of any kind (stage, comment-review, CI-fix, review or rebase reinvoke) while the hold stands.
2. **Given** the auth hold is active, **When** the triggering item is inspected, **Then** its `max_retries` count is unchanged and it has neither `fabrik:paused` nor a `stage:<name>:failed` label.
3. **Given** the classification is neutralised, **When** the same injected result is replayed, **Then** the item is retried repeatedly on cooldown (the original loop), proving the test is not vacuous.

---

### User Story 2 - Tell the operator exactly what to fix (Priority: P1)

While the hold is active, the operator sees on every surface they already use that Claude authentication has failed, which worker profile is affected, and the exact command to renew it.

**Why this priority**: The hold alone would trade a noisy loop for a silent stall, which is the failure the report describes. The operator also needs to renew the correct login.

**Independent Test**: With the hold active, read the warnings panel, `fabrik_health`, and `fabrik_situation`, and subscribe to channel events. Each shows the condition, and the panel entry names the resolved profile and the fix commands.

**Acceptance Scenarios**:

1. **Given** the hold is active with a dedicated `CLAUDE_CONFIG_DIR`, **When** the operator reads the warnings panel, **Then** the entry names that path and where it came from (flag, environment, `.env`, or config) and gives `CLAUDE_CONFIG_DIR=<path> claude auth login`, plus `claude setup-token` with `CLAUDE_CODE_OAUTH_TOKEN` as the option for unattended daemons.
2. **Given** no profile is configured, **When** the entry is shown, **Then** it names the profile as the default.
3. **Given** the hold is active, **When** `fabrik_health` and `fabrik_situation` are read, **Then** health carries an auth-hold field and the situation view carries an anomaly for it, so `nothing_needs_you` is not reported true.
4. **Given** the hold begins, **When** channel subscribers are listening, **Then** exactly one account-wide channel event announces it, not one per failed invocation or item.

---

### User Story 3 - Resume automatically once auth is restored (Priority: P1)

After the operator renews the login, the daemon notices without a restart, lifts the hold, resolves the panel entry, and dispatches items normally. An operator action is available as an override.

**Why this priority**: A hold that needs a restart would be a regression in operability for an unattended daemon.

**Independent Test**: With the hold active, make a bounded probe invocation succeed (or apply the clear action) and verify that the hold lifts, the panel entry resolves, and items dispatch on the following poll.

**Acceptance Scenarios**:

1. **Given** the hold is active, **When** the periodic probe runs and succeeds, **Then** the hold lifts, the panel entry is resolved, the health field clears, and items dispatch normally.
2. **Given** the hold is active, **When** the probe runs and fails with authentication again, **Then** the hold stands and the next probe is deferred by the bounded interval.
3. **Given** the hold is active, **When** the operator uses the clear action mirroring `fabrik:clear-claude-limit` / `fabrik_clear_claude_limit`, **Then** the hold lifts immediately without waiting for the probe.
4. **Given** the hold is active for a long time, **When** probes run, **Then** there is at most one probe invocation every few minutes and each is logged.

---

### User Story 4 - Existing error handling is untouched (Priority: P2)

Transient API errors and the 429 usage-limit path behave exactly as before.

**Why this priority**: The change must not widen into other error classes.

**Independent Test**: Inject a 5xx `api_error`, an overloaded error, and a 429 result; verify each follows today's path and none enters the auth hold.

**Acceptance Scenarios**:

1. **Given** an `api_error` result with a 5xx status, **When** it is processed, **Then** it is retried on cooldown, uncharged, as today.
2. **Given** a 429 `api_error`, **When** it is processed, **Then** it enters the usage-limit hold as today and not the auth hold.

---

### Edge Cases

- A result carries no structured `error` field but the CLI's own `result` text reads as an authentication failure: classified as an auth failure only when the result is an `is_error` result with `num_turns <= 1` and the text is the CLI's own `result` field; never from text a stage wrote.
- A stage's own output mentions "authentication_failed" or "Failed to authenticate" (for example in a discussion of this very bug): must not trigger the hold.
- The usage-limit hold and the auth hold are active at the same time: both stand independently, and lifting one does not lift the other.
- A worker already running when the hold begins: it is left to finish or fail on its own. Only new starts are suspended.
- The probe fails for a reason other than authentication (network, 5xx): the hold is not lifted on an inconclusive probe, and the cause is logged.
- The daemon restarts while the hold is active: the next authentication failure re-establishes the hold. Persisting it across restarts is not required.
- The resolved worker profile is the default (no `CLAUDE_CONFIG_DIR`) or comes from a bare inherited `CLAUDE_CONFIG_DIR`: the panel entry still names it correctly.
- The auth failure arrives on a comment-review or reinvoke invocation rather than a stage invocation: classified and held identically.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: A worker result whose structured `error` field is `authentication_failed` MUST be classified as a Claude authentication failure, distinct from a transient `api_error` and from the usage-limit (429) case.
- **FR-002**: Classification MUST be decided from the structure of the CLI's result object, never from prose a stage wrote. If, and only if, no structured field is present, a text match on the CLI's own `result` field is acceptable, and only for an `is_error` result with `num_turns <= 1`; the ADR MUST record this choice.
- **FR-003**: An authentication failure MUST suspend dispatch account-wide: while the hold stands, no stage, comment-review, or reinvoke (review, CI-fix, rebase) worker starts, and no merge-train conflict-resolution invocation starts.
- **FR-004**: The invocation that triggers the hold MUST NOT be charged against `max_retries`, and no item MUST be paused or marked `stage:<name>:failed` because of it.
- **FR-005**: While the hold stands, the engine MUST register one warnings-panel entry via `warnings.Report` that names the resolved worker profile (the `claudeprofile.Current()` path and its source, or "default") and gives the fix: `CLAUDE_CONFIG_DIR=<path> claude auth login`, or `claude setup-token` plus `CLAUDE_CODE_OAUTH_TOKEN` for unattended daemons.
- **FR-006**: `fabrik_health` MUST expose a field reporting whether the authentication hold is active.
- **FR-007**: `fabrik_situation` MUST surface the hold as an anomaly, so a held daemon never reports `nothing_needs_you: true`.
- **FR-008**: Entering the hold MUST publish one account-wide channel event, not one per failed invocation.
- **FR-009**: The hold MUST lift without a restart through a bounded periodic probe: at most one cheap invocation every few minutes, each logged. A successful probe lifts the hold.
- **FR-010**: An operator action mirroring `fabrik:clear-claude-limit` / `fabrik_clear_claude_limit` MUST be available to lift the hold immediately, as an override to the probe.
- **FR-011**: When the hold lifts, the panel entry MUST be resolved (via `warnings.Resolve`), the health and situation signals MUST clear, and items MUST dispatch normally on the following poll.
- **FR-012**: Transient API errors (5xx, overloaded) and the 429 usage-limit path MUST keep their current behaviour and MUST NOT enter the auth hold.
- **FR-013**: A test MUST inject an `authentication_failed` result and show account-wide suspension with no further invocations, the warning naming profile and fix, and resumption after restore (probe success or clear action). A neutralisation seam MUST reproduce the loop when classification is disabled.
- **FR-014**: A sim twin covering the scenario MUST exist in `tests/sim`.
- **FR-015**: `docs/state-machine.md` and `docs/USER_GUIDE.md` MUST be updated (with `docs/llms-full.txt` regenerated), and an ADR numbered for this issue (`adrs/2642-…`) MUST record the classification choice, the hold, and the probe design.

### Key Entities

- **Auth hold**: an account-wide, in-memory suspension of worker dispatch caused by an authentication failure. It has a start time, a next-probe time, and the resolved profile it concerns. It is independent of the Claude usage-limit hold.
- **Worker profile**: the Claude configuration directory used by workers, as resolved by `claudeprofile.Current()` (path plus source, or default). It is what the operator must re-authenticate.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: After an authentication failure, the number of worker invocations started while the hold stands is zero, apart from the bounded probes (at most one every few minutes). The ~150 invocations in 13 hours of the original report cannot recur.
- **SC-002**: Within one poll of the first authentication failure, an operator reading the warnings panel, `fabrik_health`, or `fabrik_situation` can see that Claude authentication has failed, which profile is affected, and the exact command to run.
- **SC-003**: After the operator restores auth, items resume dispatching without a daemon restart, within one probe interval, or immediately when the clear action is used.
- **SC-004**: No item is paused, labelled failed, or charged a retry as a result of an authentication failure.
- **SC-005**: Existing behaviour for 5xx/overloaded `api_error` and 429 usage-limit results is unchanged, as shown by the existing tests passing and new regression cases for each.
- **SC-006**: The test fails (reproduces the loop) when the classification is neutralised and passes when it is enabled.

## Assumptions

- The CLI's `authentication_failed` value appears in the result object's structured `error` field, as described in the report. The Research stage confirms the exact shape against a captured fixture.
- The hold is kept in memory only and re-established by the next authentication failure after a restart. Persisting it is not required, since a failure recurs immediately if auth is still broken.
- The probe interval is a few minutes (the exact default is a Plan decision) and the probe is one minimal invocation using the worker's own profile and environment, so its success is a faithful signal that workers will authenticate.
- Workers already running when the hold begins are not cancelled; only new starts are suspended.
- The clear action follows the existing overseer-action and command-label pattern for the usage-limit hold; its exact surface (label, MCP tool, or both) is a Plan decision.
- The auth hold and the usage-limit hold are separate holds that can be active together.
- Mention of community report #2632 in the PR is for context only, and the report is closed by hand after a release.

## Out of Scope *(optional)*

- A startup authentication pre-check (optional; file separately if wanted).
- Persisting the hold across daemon restarts.
- Automatically renewing the login or running `claude auth login` on the operator's behalf.
- Changing how transient API errors or the 429 usage-limit path are classified or retried.
- Other credential problems, such as an invalid `ANTHROPIC_API_KEY` or the `apiKeyHelper` refusal, which have their own handling.

## Source References *(optional)*

- Community report #2632
- ADR-1811 (usage-limit classification of `api_error` 429) and ADR-1183 / ADR-1119 (the account-wide usage-limit hold and its clear command)
- ADR-2293 (`claudeprofile` layered `CLAUDE_CONFIG_DIR` resolver)
- `docs/state-machine.md` §7.3d (worker failure classification) and §7.11 (operator warnings panel)
