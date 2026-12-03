# Feature Specification: Publish the head a comment or reinvoke pass produced instead of pausing as diverged

**Feature Branch**: `fabrik/issue-2643`
**Created**: 2026-12-01
**Status**: Rescoped (2026-12-03)
**Input**: User description: "## Problem

When a PR has a base conflict, the engine's own rebase fails (\"rebase conflicts with origin/main — staying on current base\"). The worker that runs next (a comment-review pass, or a review, CI-fix or rebase reinvoke) resolves the conflict by rebasing the issue branch onto the base itself and does not push. The engine's verified-lease push (`Engine.pushVerified`, `engine/branch_sync.go`, ADR 2295) is never reached on that path: a comment pass pushes only through `finalizeComments` → `markPRReady` (stages with `mark_pr_ready_on_complete`, which are Implement and Review, not Validate) or `publishCommentOutput` after a spec commit, and `RestoreUnpushedRebase` (ADR 2150) applies only when HEAD did not move. The local branch is then a rewritten series beside a remote holding the pre-rebase series. The conflict resolutions changed the content of some commits, so neither patch-id nor #2517's replay-equivalence (`engine/worktree_replay.go`) matches them, and the next `syncIssueBranch` pauses the item as \"issue branch diverged\". ADR 2517 explicitly left conflict-resolved rebases paused. In the report the item paused twice in one day.

Community report: #2636 (mention it in the PR body for context; do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — near it)."

## Rescope

The first scope was a new lease rule in `verifyForPush` (a lease on a recorded worker start head). An audit on PR #2651 found it unreachable in production: every site that records the start head also records `reconciled`, so the existing `reconciled == remote` shortcut leases first. The maintainer agreed (2026-12-03) to replace it with the scope below, to rework PR #2651 in place, and that the "never push on their own" code comment was not a recorded decision. Starting CI when HEAD actually moved is the intended cost.

## Requirements

1. **Push after the pass:** after a comment-review or reinvoke pass, if HEAD moved during the pass and the worktree is clean and idle (`worktreeBusyReason`), the engine pushes through `pushBranchUnlessQueued` (so `pushVerified`).
2. **Existing guards stay in front, unchanged:** the merge-queue skip, the merged-PR skip and the #2089 zero-ahead guard.
3. **No new lease rule:** the push relies on the existing `remote == reconciled` lease (the sync records the remote head it handed the worker). The `workerRebaseLeaseOK` rule and its start-head record are removed.
4. **Unchanged cases:** a pass that leaves HEAD unchanged pushes nothing (`RestoreUnpushedRebase` still covers it). A moved HEAD on a dirty or busy tree pushes nothing and does not change the pause state. A cancelled context pushes nothing. A worker that errored without completing pushes nothing: an unfinished pass's HEAD is not published.
5. **Real divergence still fails closed:** a remote that moved during the pass and holds work the local lacks is refused as diverged and paused as today; an unreadable remote is `ErrPushUnverified`; a second lease rejection is `ErrPushLeaseRejected`. Nothing is ever pushed with a plain force.
6. **Seam:** a per-Engine seam, `SetCommentPassPushDisabledForTest`, restores the previous behaviour.

## Scope

In scope: the push after a comment or reinvoke pass that moved HEAD. Out of scope: the engine's own rebase conflict handling, the #2517 fallback, stage-run pushes and merge-train pushes.

## Acceptance

- A sim twin in `tests/sim`: a Validate item with a pending comment hits an engine rebase conflict, and the worker rebases without pushing. Without the fix it ends paused as diverged; with the fix it ends pushed with a lease and not paused. It fails with the fix neutralised by the seam.
- A twin where someone else pushes to the remote during the pass: still refused and paused, remote untouched.
- A twin where the pass moves HEAD on a dirty tree: no push, no pause change.
- A twin where the pass leaves HEAD unchanged: no push.
- `docs/state-machine.md` "Issue-branch sync and verified-lease push", the `CLAUDE.md` bullet and ADR 2643 (amends ADR 2150, 2295 and 2517) describe the push; `docs/llms-full.txt` is regenerated.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A worker's conflict-resolving rebase is published, not paused (Priority: P1)

An item's PR conflicts with its base. The engine's own rebase fails, so a comment or reinvoke pass runs and its worker rebases the issue branch onto the current base, resolving conflicts that change the content of some commits, and does not push. After the pass, the engine publishes the rebased branch and the item continues through the pipeline.

**Acceptance Scenarios**:

1. **Given** a PR with a base conflict, a comment pass that moved HEAD, a clean worktree and a remote still at the head the sync handed the worker, **When** the pass ends, **Then** the engine pushes with a lease on that head and the item is not paused as diverged.
2. **Given** the scenario above, **When** the item next goes through a branch sync, **Then** local and remote agree and no diverged pause occurs.

### User Story 2 - Real divergence still fails closed (Priority: P1)

Someone else pushes to the issue branch during the pass. The engine must not overwrite that work.

**Acceptance Scenarios**:

1. **Given** the remote moved during the pass and holds work the local lacks, **When** the pass ends, **Then** the push is refused as diverged, nothing is overwritten and the item pauses as today.
2. **Given** the remote cannot be read, **When** the pass ends, **Then** the push is refused as unverified.

### User Story 3 - Unchanged and unsafe cases push nothing (Priority: P2)

**Acceptance Scenarios**:

1. **Given** a pass that leaves HEAD where it started, **Then** nothing is pushed and `RestoreUnpushedRebase` behaves as before.
2. **Given** a pass that moved HEAD but left the worktree dirty or mid-operation, **Then** nothing is pushed and the pause state is unchanged.
3. **Given** a worker that pushed its own commits, **Then** local equals remote, there is nothing to publish and no extra CI run starts.

### Edge Cases

- The PR is in a merge queue or already merged: the existing skips run first and are unchanged.
- A zero-ahead local branch: the zero-ahead guard refuses before the verified-lease push.
- A restart drops the in-memory reconciled head: the push fetches and classifies as ADR 2295 already does.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: After a comment or reinvoke pass in which HEAD moved, the engine MUST push the issue branch through `pushBranchUnlessQueued` when the worktree is clean and idle.
- **FR-002**: The merge-queue skip, merged-PR skip and zero-ahead guard MUST run before this push, unchanged.
- **FR-003**: The engine MUST NOT add a new lease rule; the existing `remote == reconciled` lease and the ADR 2295 fetch-and-classify path apply.
- **FR-004**: A moved HEAD on a dirty or busy worktree, an unchanged HEAD, a cancelled context, and a worker that errored without completing MUST push nothing; the first MUST NOT change the pause state.
- **FR-005**: The engine MUST NOT push with an unconditional force in any path.
- **FR-006**: The behaviour MUST be switchable off per Engine through `SetCommentPassPushDisabledForTest`.
- **FR-007**: The behaviour MUST be documented in `docs/state-machine.md`, `CLAUDE.md` and an ADR numbered for this issue (2643, amending ADR 2150, 2295 and 2517); `docs/llms-full.txt` MUST be regenerated.

## Success Criteria *(mandatory)*

- **SC-001**: In the base-conflict scenario, the worker's rebased branch is published and the item is not paused as diverged, with no operator intervention.
- **SC-002**: With the seam disabling the push, the same scenario ends paused as diverged (the test is non-vacuous).
- **SC-003**: When another actor pushes during the pass, 100% of such cases remain refused and nothing is overwritten.
- **SC-004**: A moved HEAD on a dirty tree and an unmoved HEAD each push nothing.
- **SC-005**: No code path introduced or changed pushes with an unconditional force.

## Assumptions

- The reconciled head recorded by the sync at hand-out is the lease value; no new remote read at hand-out is needed.
- Starting CI when HEAD actually moved is the intended cost.
- Whether #2636's production sequence was a comment pass was not confirmed from a daemon log; the sim twin reproduces the described shape.

## Out of Scope *(optional)*

- Changing the engine's own rebase and its conflict handling.
- Changing or extending the ADR 2517 replay-equivalence fallback.
- Divergence caused by remote changes the worker did not see (these stay paused for a human).
- Merge-train trial, catch-up and write-back pushes.

## Source References *(optional)*

- Community report #2636 (mentioned for context)
- ADR 2150 (restore of an unpushed rebase), ADR 2295 (issue-branch sync and verified-lease push), ADR 2517 (replay-equivalence fallback), ADR 2089 (zero-ahead push guard)
- `docs/state-machine.md` "Issue-branch sync and verified-lease push"