# Feature Specification: Deny `gh event listen` to workers and decide on the `CLAUDECODE`/`AI_AGENT` agent variables

**Feature Branch**: `fabrik/issue-2682`
**Created**: 2026-12-16
**Status**: Specified
**Input**: User description:

> ## Problem
>
> `gh` 2.105.0 (2026-11-17) prints an agent hint on stderr after PR commands whenever `CLAUDECODE` or `AI_AGENT` is set. Fabrik workers run under Claude Code, so their `gh pr view`/`gh pr list` calls carry the hint, and the model reads it. It tells the model to run `gh event listen --resource <PR> --event … [--timeout …]`, a command that **blocks** until a PR event arrives.
>
> Seen in production: on Fantasy (`shadoworg/fantasy#2225`, Validate comment review, 2026-12-07) a worker followed the hint and ran `gh event listen … --timeout 8m`. It failed straight away only because event subscriptions are a preview not enabled for the App installation (HTTP 403). If GitHub enables it, a headless worker can wait idle on a PR event for as long as the timeout it picks (bounded only by the inactivity and wall-time kills), costing a slot and its wall time. The pattern is the same as `ScheduleWakeup`/`Monitor`, which Fabrik already denies (ADR-1365): waiting for a future event a headless stage cannot use.
>
> ## Requirements
>
> - R1: Deny `gh event listen` to every worker invocation (stage, comment review, CI-fix, review, rebase reinvokes, merge-train conflict resolution) through the existing unconditional `--disallowedTools` list (`engine/claude.go` `disallowedTools`) as `Bash(gh event listen:*)`, or the equivalent rule the CLI honours. Research must confirm against the real CLI that the rule blocks it under both `--permission-mode dontAsk` and `--dangerously-skip-permissions` (`fabrik:unrestricted`). If it does not hold under skip-permissions, record that in the ADR.
> - R2: Decide, and record in the ADR, whether the worker environment should also drop `CLAUDECODE`/`AI_AGENT` for the worker's own `gh` calls (it removes the hint at the source). Research must check what Claude Code or skills rely on those variables before removing them. If they are removed, it is done in `buildClaudeEnv` with removal sentinels, the `workerenv` classification test updated.
> - R3: Pruefer: audit its `gh`/subprocess use for any stdout+stderr parsing that the hint could corrupt, and whether its reviewer can run `gh event listen`. Fix or record.
> - R4: The stage skills (`plugin/fabrik-workflows`) say nothing that steers a worker towards waiting on PR events. If any wording invites polling or waiting for CI or review inside a stage, adjust it.
>
> ## Scope
>
> - In: `engine/claude.go` (`disallowedTools`, `buildClaudeEnv`), `internal/workerenv`, Pruefer's review invocation, shipped skills wording.
> - Out: the test harness (sibling issue).
>
> ## Acceptance
>
> - A test asserts the denial is in the args on every invocation path, plus a non-vacuity test with it removed.
> - If R2 removes the variables, a test asserts the worker env has neither variable.
> - ADR records the `gh` behaviour (version, trigger variables, stderr), the Fantasy occurrence and the decisions.

## Background

`gh` 2.105.0 (released 2026-11-17) prints an "agent hint" on stderr after PR commands (`gh pr view`, `gh pr list`, …) whenever the `CLAUDECODE` or `AI_AGENT` environment variable is set. Fabrik workers run under Claude Code, so every worker's `gh` PR call carries the hint and the model reads it. The hint tells the model to run `gh event listen --resource <PR> --event … [--timeout …]`, a command that blocks until a PR event arrives.

This has already happened. On Fantasy (`shadoworg/fantasy#2225`, Validate comment review, 2026-12-07) a worker followed the hint and ran `gh event listen … --timeout 8m`. It failed immediately only because event subscriptions are a preview not enabled for that App installation (HTTP 403). If GitHub enables the preview, a headless worker could sit idle on a PR event for as long as the timeout it chooses, bounded only by the inactivity and wall-time kills. That costs a worker slot and wall time for nothing, since a headless stage cannot receive a future event.

Fabrik already treats this class of tool as unusable by workers: `ScheduleWakeup`, `Monitor`, `Workflow` and `CronCreate` are removed through the unconditional `--disallowedTools` list (ADR-1365), because their contract requires delivery to a future turn or callback that a headless stage cannot receive. `gh event listen` is the same pattern reached through Bash instead of a harness tool.

Two further surfaces are affected by the hint. Fabrik's own `gh` use may parse combined stdout and stderr, and Pruefer's reviewer is also a Claude-driven process that runs `gh`. The shipped stage skills might also invite a worker to wait on PR events.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A worker can never block on `gh event listen` (Priority: P1)

An operator runs Fabrik on a repository whose GitHub App later gains access to the event-subscription preview. A worker on any stage reads the `gh` agent hint and tries `gh event listen`. The attempt is refused by the permission layer, and the worker carries on without holding a slot idle.

**Why this priority**: This is the failure that costs slots and wall time, and it is latent today (hidden only by a 403 on one installation). Denying the command removes it regardless of what GitHub enables.

**Independent Test**: Build the CLI args for each worker invocation path and assert the `gh event listen` denial is present in each. Remove the denial and assert the same test fails.

**Acceptance Scenarios**:

1. **Given** any worker invocation (stage dispatch, comment review, CI-fix, review, or rebase reinvoke, or merge-train conflict resolution), **When** its CLI arguments are built, **Then** they include a `--disallowedTools` entry denying `gh event listen`.
2. **Given** a stage that runs under `fabrik:unrestricted` (`--dangerously-skip-permissions`), **When** its arguments are built, **Then** the denial is still present.
3. **Given** a worker attempts `gh event listen` on the real CLI, **When** the rule is in force, **Then** the command does not run, under `--permission-mode dontAsk` and, where the CLI honours it, under `--dangerously-skip-permissions`.

---

### User Story 2 - A recorded decision on the agent variables (Priority: P2)

A maintainer wants to know whether workers should keep `CLAUDECODE`/`AI_AGENT` in the environment for their own `gh` calls, and why. The ADR gives the decision with evidence about what Claude Code and the skills rely on those variables for.

**Why this priority**: Dropping the variables removes the hint at its source, but could break something that depends on them. The choice needs evidence, not a guess, and either outcome must be written down.

**Independent Test**: Read the ADR for the decision and its evidence. If the decision is to remove them, start a worker environment through the real env builder and assert neither variable is present. If the decision is to keep them, assert the denial from User Story 1 is the sole mitigation.

**Acceptance Scenarios**:

1. **Given** Research has checked what Claude Code and the shipped skills use `CLAUDECODE`/`AI_AGENT` for, **When** the ADR is written, **Then** it states the decision (remove or keep) and the evidence.
2. **Given** the decision is to remove them, **When** a worker environment is built, **Then** neither variable is present and the worker-env classification test passes with the new entries classified.
3. **Given** the decision is to keep them, **When** the ADR is read, **Then** it states why, and the worker environment is unchanged.

---

### User Story 3 - Pruefer and the shipped skills do not invite waiting on PR events (Priority: P3)

An operator relies on Pruefer for reviews and on the shipped stage skills for worker behaviour. Neither parses `gh` output in a way the stderr hint could corrupt, Pruefer's reviewer cannot run `gh event listen`, and no skill wording tells a stage to poll or wait for CI or review.

**Why this priority**: These are audits of adjacent surfaces. They matter, but nothing is known to be broken there.

**Independent Test**: Review the audit findings recorded in the ADR. For any fix, run the affected package tests. For any skill wording change, run the plugin tests that pin skill content.

**Acceptance Scenarios**:

1. **Given** Pruefer's `gh` and subprocess use, **When** audited, **Then** every place that reads combined stdout and stderr is either shown not to be affected by an extra stderr line or fixed, and the result is recorded.
2. **Given** Pruefer's review invocation, **When** audited, **Then** the ADR states whether the reviewer can run `gh event listen`, and it is denied if it can.
3. **Given** the shipped stage skills, **When** read for wording that tells a worker to poll or wait for CI or review events inside a stage, **Then** any such wording is adjusted, and if none exists that is recorded.

---

### Edge Cases

- The deny rule does not hold under `--dangerously-skip-permissions`: the ADR records this as a known limit and the story's third scenario is satisfied by the recorded finding.
- A worker invokes `gh` through an alias, a wrapper, an absolute path, or via `env`: the rule matches the command prefix and may not cover these; the ADR records the residual.
- The `gh` shim installed for App-mode workers sits ahead of the real `gh` on `PATH`: the denial and any env decision must hold with the shim in place.
- `CLAUDECODE`/`AI_AGENT` are set in the daemon's own environment (the daemon itself runs under Claude Code in some setups): removal, if chosen, applies to the worker environment only.
- Future `gh` versions may change the hint wording or trigger variables: the denial is by command, not by hint text, so it is unaffected.
- Merge-train conflict resolution and comment-review invocations take different code paths from stage dispatch: the test must cover every path, not only the stage path.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: Every worker invocation (stage dispatch, comment review, CI-fix, review, rebase reinvokes, and merge-train conflict resolution) MUST pass a `--disallowedTools` rule denying `gh event listen` (`Bash(gh event listen:*)` or the equivalent rule the CLI honours), through the existing unconditional disallowed-tools list.
- **FR-002**: The denial MUST apply regardless of permission mode, including `fabrik:unrestricted`, to the extent the CLI honours it. Research MUST confirm against the real CLI whether the rule blocks the command under `--permission-mode dontAsk` and under `--dangerously-skip-permissions`, and the ADR MUST record the outcome, including any case where it does not hold.
- **FR-003**: The ADR MUST record a decision on whether the worker environment drops `CLAUDECODE` and `AI_AGENT` for the worker's own `gh` calls. Before any removal, Research MUST establish what Claude Code and the shipped skills rely on those variables for.
- **FR-004**: If the decision in FR-003 is to remove the variables, they MUST be removed from the worker environment in the worker env builder using the existing removal-sentinel mechanism, and the worker-env classification (including its completeness test) MUST be updated to cover them.
- **FR-005**: Pruefer's `gh` and subprocess use MUST be audited for any parsing of combined stdout and stderr that the hint could corrupt, and for whether its reviewer can run `gh event listen`. Any defect found MUST be fixed or explicitly recorded as accepted, with the reason.
- **FR-006**: The shipped stage skills MUST NOT contain wording that tells a worker to poll or wait for CI or review events inside a stage. Any such wording MUST be adjusted, and the audit result recorded either way.
- **FR-007**: A test MUST assert that the denial is present in the built arguments on every invocation path, and a non-vacuity test MUST show that the assertion fails when the denial is removed.
- **FR-008**: If FR-004 applies, a test MUST assert that the built worker environment has neither `CLAUDECODE` nor `AI_AGENT`.
- **FR-009**: An ADR MUST record the `gh` behaviour (version 2.105.0, the trigger variables, that the hint goes to stderr), the Fantasy occurrence (`shadoworg/fantasy#2225`, 2026-12-07), and each decision taken under FR-001 to FR-006. It is numbered after this issue (`adrs/2682-…`). If `docs/state-machine.md`, `docs/stage-lifecycle.md` or `docs/USER_GUIDE.md` describe the worker's tool restrictions or environment and change as a result, they are updated in the same change set and `docs/llms-full.txt` is regenerated.

### Key Entities *(if applicable)*

- **Disallowed-tools list**: the unconditional set of tools every worker invocation is denied, today holding the harness tools from ADR-1365.
- **Worker environment**: the scrubbed environment each worker process is started with, built with removal sentinels for variables workers must not see.
- **`gh` agent hint**: the stderr text `gh` 2.105.0 prints after PR commands when `CLAUDECODE` or `AI_AGENT` is set.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: On every worker invocation path, an attempt to run `gh event listen` is refused and never starts a blocking wait. Coverage is shown by a test per path, with a non-vacuity test showing the test fails without the denial.
- **SC-002**: The ADR states, with evidence, the outcome of the real-CLI check of the denial under both permission modes.
- **SC-003**: The ADR states the decision on `CLAUDECODE`/`AI_AGENT` and what Claude Code and the skills rely on them for; if removed, a test shows a worker environment contains neither.
- **SC-004**: The Pruefer audit and the skill-wording audit each have a recorded result, with any defect fixed or explicitly accepted.
- **SC-005**: No existing worker behaviour changes other than the refusal of `gh event listen` (and the variable removal if chosen); the full test suite passes.

## Assumptions

- The rule `Bash(gh event listen:*)` is the intended form; Research may substitute an equivalent rule the CLI honours if the prefix form does not match.
- Adding an entry to the existing `--disallowedTools` list is sufficient to cover every invocation path, since that list is applied on both argument-building paths; the per-path test verifies this rather than assuming it.
- The `gh` hint is on stderr and is triggered by `CLAUDECODE` or `AI_AGENT`; this comes from the report and is confirmed during Research against `gh` 2.105.0 before it is written into the ADR.
- Removing the variables, if chosen, affects only worker processes and not the daemon's own environment.
- The test harness (live e2e and sim) is handled by a sibling issue and is not changed here.

## Out of Scope *(optional)*

- Changes to the test harness (sibling issue).
- Denying other `gh` subcommands, or restricting `gh` generally.
- Enabling or testing the `gh event` preview for any App installation.
- Changing how Fabrik itself ingests events (webhooks and polling are unchanged).
- Suppressing the hint for human users of `gh` outside Fabrik workers.

## Source References *(optional)*

- ADR-1365 (`adrs/1365-suppress-cross-turn-tools.md`): the existing denial of cross-turn harness tools through `--disallowedTools`.
- `engine/claude.go` `disallowedTools` and its use on both argument-building paths.
- `shadoworg/fantasy#2225`: the 2026-12-07 occurrence.
- `gh` 2.105.0 release (2026-11-17): the agent hint.
