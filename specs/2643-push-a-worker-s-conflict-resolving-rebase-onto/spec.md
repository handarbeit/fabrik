# Feature Specification: Push a worker's conflict-resolving rebase onto base with a lease on its start head instead of pausing as diverged

**Feature Branch**: `fabrik/issue-2643`
**Created**: 2026-12-01
**Status**: Specified
**Input**: User description: "## Problem

When a PR has a base conflict, the engine's own rebase fails ("rebase conflicts with origin/main — staying on current base"). The worker that runs next (a comment-review or rebase reinvoke) resolves the conflict by rebasing the issue branch onto the base itself. The engine's verified-lease push (`Engine.pushVerified`, `engine/branch_sync.go`, ADR 2295) classifies local against remote:
- the remote holds the pre-rebase copies of the series;
- the conflict resolutions changed the content of some commits, so neither patch-id nor #2517's replay-equivalence (`engine/worktree_replay.go`) matches them.

The push is therefore refused as diverged, and the next `syncIssueBranch` pauses the item as "issue branch diverged". The rebase reinvoke is refunded with `branch-diverged`, and the merge gate keeps asking for a rebase. ADR 2517 explicitly left conflict-resolved rebases paused. In the report the item paused twice in one day, and it does so on every base conflict.

Community report: #2636 (mention it in the PR body for context; do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — near it).

## Requirements

1. **Record the starting head:** when the engine hands a worker an issue branch, it records the remote head the worker started from. That is the reconciled head at worker start: a `git ls-remote` result after the sync, or `WorktreeManager.reconciled`.
2. **Push the worker's rebase with a lease:** after the worker exits, if all of the following hold, the engine pushes with `--force-with-lease=<branch>:<recorded start head>` instead of refusing as diverged:
   - the local branch contains the current `origin/<base>` (base from `baseBranchForItem`);
   - the remote head still equals the recorded start head (a fresh read; any doubt is refusal);
   - every commit the remote holds that the local lacks is reachable from the remote start head and absent from the base, i.e. the remote holds nothing new since the worker started;
   - the worktree is clean, with no operation in progress (`worktreeBusyReason`).
3. **Real divergence still fails closed:** a remote that moved after the worker started, a lease rejection, or an unreadable remote keeps today's behaviour: `ErrPushLeaseRejected` / `ErrPushUnverified`, and the diverged pause on the next sync. Nothing is ever pushed with plain `--force`.
4. **Placement:** the decision sits in the existing push path (`pushVerified` / `verifyForPush`), so every push wrapper gets it, and the #2089 zero-ahead guard stays in front of it, unchanged.
5. **Logging:** one log line names the rule used (\"worker rebase onto base: leased on start head <sha>\").

## Scope

In scope: the push decision after a worker run. Out of scope: changing the engine's own rebase conflict handling, and the #2517 fallback.

## Acceptance

- A sim twin in `tests/sim`: base conflict, worker rebases with a conflict resolution → pushed, not paused. It fails with the fix neutralised by a per-Engine seam.
- A second twin: someone else pushes to the remote during the worker's run → still paused as diverged.
- Unit tests for each condition in R2.
- `docs/state-machine.md` \"Issue-branch sync and verified-lease push\" is updated, with an ADR numbered for this issue (amending ADR 2295/2517)."

## Background

When a PR's branch conflicts with its base, the engine's own automatic rebase fails and leaves the branch on its old base. The worker that runs next (a comment-review or rebase reinvoke) resolves the conflict by rebasing the issue branch onto the base itself. This rewrites the series: the remote still holds the pre-rebase commits, and some of the local commits now differ in content because of the conflict resolutions.

The engine's verified-lease push compares local against remote to decide whether a push is safe. Neither its patch-identity check nor the later replay-equivalence fallback (ADR 2517) recognises a conflict-resolved commit as the same work, because its content really did change. The push is refused as diverged, and the next branch sync pauses the item as "issue branch diverged". The rebase reinvoke is refunded as `branch-diverged`, and the merge gate keeps asking for a rebase.

ADR 2517 deliberately left conflict-resolved rebases paused. The result is that every base conflict ends in a human-resolved pause; in the community report (#2636) one item paused twice in a single day. This is mentioned for context only.

The engine has more information than the content comparison uses. It knows which remote head the worker started from. If the remote still sits at that head after the worker exits, the remote holds nothing the worker has not seen, and replacing it with the worker's rebased series cannot lose anyone's work. A lease on that start head states exactly this.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A worker's conflict-resolving rebase is published, not paused (Priority: P1)

An item's PR conflicts with its base. The engine's own rebase fails, so a worker is dispatched and rebases the issue branch onto the current base, resolving conflicts that change the content of some commits. After the worker exits, the engine publishes the rebased branch and the item continues through the pipeline.

**Why this priority**: This is the reported failure. It happens on every base conflict and costs a human intervention each time.

**Independent Test**: In the sim, seed a PR whose branch conflicts with an advanced base. Run a worker that rebases onto the base with a conflict resolution. Assert that the remote branch ends up equal to the worker's rebased head and the item is not paused.

**Acceptance Scenarios**:

1. **Given** a PR with a base conflict, a worker that started from remote head H, and a remote still at H after the worker exits, **When** the worker's local branch contains the current base and the worktree is clean, **Then** the engine pushes the branch with a lease on H, the remote head becomes the worker's head, and the item is not paused as diverged.
2. **Given** the scenario above, **When** the push succeeds, **Then** one log line states "worker rebase onto base: leased on start head <sha>".
3. **Given** the scenario above, **When** the item next goes through a branch sync, **Then** local and remote agree and no diverged pause occurs.

---

### User Story 2 - Real divergence still fails closed (Priority: P1)

Someone else (a human or another actor) pushes to the issue branch while the worker is running. The engine must not overwrite that work.

**Why this priority**: The new rule loosens a safety check. It is only acceptable if every case it does not positively prove safe keeps today's refusal.

**Independent Test**: In the sim, have a third party push to the remote branch during the worker's run. Assert that the engine does not push, and that the item pauses as diverged on the next sync, exactly as today.

**Acceptance Scenarios**:

1. **Given** a worker started from remote head H, **When** the remote head differs from H when the worker exits, **Then** the engine does not use the new rule, pushes nothing, and the item pauses as diverged on the next sync.
2. **Given** the remote holds a commit the local lacks that is not reachable from H or that is already part of the base, **When** the worker exits, **Then** the new rule does not apply.
3. **Given** the remote cannot be read, **When** the worker exits, **Then** the push is refused as unverified and nothing is pushed.
4. **Given** the leased push is rejected by the remote, **When** the engine handles the result, **Then** it reports a lease rejection and never retries with a plain force.

---

### User Story 3 - Preconditions of the rule are each enforced (Priority: P2)

The leased push applies only when the worker's result is a clean rebase onto the current base. Each precondition can fail independently, and each failure must fall back to today's behaviour.

**Why this priority**: The four preconditions are the safety argument. Each needs its own test so a later change cannot silently drop one.

**Independent Test**: Unit tests, one per precondition, each failing exactly one condition while the others hold.

**Acceptance Scenarios**:

1. **Given** a local branch that does not contain the current base, **When** the push is decided, **Then** the new rule does not apply.
2. **Given** a worktree that is dirty or has an operation in progress, **When** the push is decided, **Then** the new rule does not apply.
3. **Given** no recorded start head for this worker run, **When** the push is decided, **Then** the new rule does not apply.
4. **Given** all four preconditions hold, **When** the push is decided, **Then** the new rule applies.

---

### Edge Cases

- The remote branch was force-pushed by someone else back to the same start head during the run: the head is unchanged, so the rule cannot tell. It is indistinguishable from "nothing happened" and is acceptable (the lease semantics are the same).
- The remote branch no longer exists (deleted during the run): there is no remote head to equal the start head, so the rule does not apply.
- The worker ran but did not rebase (the branch is merely ahead of the remote): the existing push paths already handle it. The new rule must not change their outcome.
- The base moved again after the worker rebased: the local branch no longer contains the current base, so the rule does not apply.
- The branch is in a merge queue or the linked PR is merged: the existing queue and merged-PR skips run before the new rule and are unchanged.
- A zero-ahead local branch: the existing zero-ahead guard refuses before the new rule is reached.
- Restart between worker start and worker exit: the in-memory start head is lost; the rule does not apply and behaviour is today's.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: When the engine hands a worker an issue branch, it MUST record the remote head the worker starts from, taken from the head reconciled at worker start (after the branch sync).
- **FR-002**: After a worker exits, the engine MUST push the issue branch with a lease on the recorded start head, instead of refusing as diverged, when all of the following hold: (a) the local branch contains the current remote head of the item's base branch; (b) a fresh read of the remote shows its head still equals the recorded start head, with any doubt treated as refusal; (c) every commit the remote holds that the local lacks is reachable from the recorded start head and is not part of the base; (d) the worktree is clean and no git operation is in progress.
- **FR-003**: If any condition in FR-002 fails, the remote has moved since the worker started, the lease is rejected, or the remote cannot be read, the engine MUST keep today's behaviour: an unverified or lease-rejected push result, and the diverged pause on the next branch sync.
- **FR-004**: The engine MUST NOT push with an unconditional force in any path, including this one.
- **FR-005**: The decision MUST live in the existing push decision path used by every engine push wrapper, so all of them gain it, and the existing zero-ahead push guard MUST still run before it, unchanged.
- **FR-006**: When the new rule is used, the engine MUST log exactly one line naming it: "worker rebase onto base: leased on start head <sha>".
- **FR-007**: The new rule MUST be switchable off per Engine instance through a test seam, so a test can show that a scenario fails without it.
- **FR-008**: The engine's own rebase conflict handling and the ADR 2517 replay-equivalence fallback MUST be unchanged.
- **FR-009**: The behaviour MUST be documented in `docs/state-machine.md` under "Issue-branch sync and verified-lease push", with an ADR numbered for this issue (2643) that amends ADR 2295 and ADR 2517; the documentation bundle `docs/llms-full.txt` MUST be regenerated with the doc change.

### Key Entities

- **Start head**: The remote branch head the engine recorded when it gave a worker the issue branch; the value the lease is taken on.
- **Worker run**: One stage, comment-review, review, CI-fix or rebase invocation that edits the issue branch between hand-out and exit.
- **Conflict-resolved rebase**: A rewritten series on top of the current base in which resolving conflicts changed the content of some commits, so no content-based equivalence check matches the remote's copies.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: In a base-conflict scenario with a worker that resolves the conflict, the rebased branch is published and the item is not paused as diverged, with zero operator intervention.
- **SC-002**: With the rule disabled by its seam, the same scenario still ends in the diverged pause (the test is non-vacuous).
- **SC-003**: When another actor pushes to the branch during the worker's run, 100% of such cases remain refused and paused; no remote commit is overwritten.
- **SC-004**: Each of the four preconditions has a test that fails the rule when only that precondition is violated.
- **SC-005**: No code path introduced or changed pushes with an unconditional force.
- **SC-006**: Exactly one log line per use of the rule identifies the start head.

## Assumptions

- The reconciled head the engine already tracks at worker start is an adequate record of the start head; no new remote read at worker start is required if that value is available.
- The start head is kept in memory only. A restart during a worker run drops it, and the fallback is today's refusal. This is safe, and the case is rare.
- "Reachable from the start head and not part of the base" is judged against the engine's up-to-date view of the remote and base after a fetch, with any fetch failure treated as doubt and refusal.
- The rule applies to every worker kind that edits the issue branch, since it lives in the shared push path; no per-kind configuration is added.
- No new user-facing setting is needed; only a per-Engine test seam.

## Out of Scope *(optional)*

- Changing the engine's own rebase and its handling of conflicts.
- Changing or extending the ADR 2517 replay-equivalence fallback.
- Resolving divergence caused by remote changes the worker did not see (these stay paused for a human).
- Merge-train trial, catch-up and write-back pushes, which have their own lease logic.

## Source References *(optional)*

- Community report #2636 (mentioned for context)
- ADR 2295 (issue-branch sync and verified-lease push), ADR 2517 (replay-equivalence fallback), ADR 2089 (zero-ahead push guard)
- `docs/state-machine.md` "Issue-branch sync and verified-lease push"
