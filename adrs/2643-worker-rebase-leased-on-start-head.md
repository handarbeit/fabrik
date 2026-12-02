# ADR 2643: A worker's conflict-resolving rebase is pushed with a lease on its start head

## Status

Accepted. Amends [ADR 2295](2295-worktree-sync-and-verified-lease-push.md) (the verified-lease push: a diverged branch is always refused) and [ADR 2517](2517-replay-equivalence-for-branch-subsumption.md) (which left conflict-resolved rebases paused).

## Context

When a PR conflicts with its base, the engine's own rebase fails and the worker that runs next rebases the issue branch onto base itself. The conflict resolutions change the content of some commits, so neither the patch-id test nor ADR 2517's replay equivalence can show the remote's pre-rebase copies are subsumed. The push classified as diverged and was refused, and the next branch sync paused the item (community report #2636, mentioned for context). The engine knows more than the content comparison uses: which remote head the worker started from. If the remote still sits there, the remote holds nothing the worker has not seen, and replacing it cannot lose anyone's work.

## Decision

1. **Record a start head.** `WorktreeManager.startHeads` (per issue, in memory, under `wm.mu`) holds the remote head the branch was reconciled against at hand-out. It is written where `reconciled` is written by the sync (equal, fast-forwarded, reset, kept-local) and at adoption, forgotten by a skipped or diverged sync and by worktree cleanup, and set to the pushed head after a successful push. A dedicated record is used rather than `reconciled`, which every push and equal verification overwrites. A skipped sync records nothing, so the rule does not apply to that run.
2. **Only the diverged arm changes.** In `verifyForPush`, after `classifyBranch` reports diverged, `workerRebaseLeaseOK` returns the start head as the lease when: the live remote head and the fetched tracking ref equal it; the local branch contains `origin/<base>`; every remote commit the local lacks is reachable from the start head and not in base; and the worktree is clean with no operation in progress. Any git error is doubt and refuses. Every other outcome keeps today's behaviour, and the zero-ahead guard, merge-queue and merged-PR skips run before it in the wrappers.
3. **Never a plain force.** The push is `--force-with-lease=refs/heads/<branch>:<start head>`. A rejected lease retries once, then `ErrPushLeaseRejected`; an unreadable remote stays `ErrPushUnverified`.
4. **One log line per use**, after the push succeeds: `worker rebase onto base: leased on start head <sha>`.
5. **Seam.** `Engine.SetWorkerRebaseLeaseDisabledForTest` restores the refusal; `ForgetReconciledHeadsForTest` lets the sim reach the state the rule exists for.

## Consequences

- A base conflict resolved by a worker is published and the item continues, with no pause.
- A worker that pushes its own intermediate head (the skills' bare `--force-with-lease`) moves the remote off the start head; the rule refuses and today's behaviour applies. A remote rewritten back to the same SHA, or a restart between hand-out and push, behaves as documented in `docs/state-machine.md`.
- **Reach (audited, review finding on PR 2651).** The existing `reconciled == remote` shortcut already pushes a rebase with a lease when the engine's record is intact, and it runs before this rule. Every production site that sets the start head sets `reconciled` to the same value (`syncIssueBranch` outcomes, adoption, a successful push); the sites that move only `reconciled` (the `verifyForPush` equal paths, `PushCatchUp`) leave the start head different from the remote, and the sites that clear only the start head (a skipped or diverged sync) leave it empty. So no production sequence found leaves `reconciled` different from the remote while the start head still equals it: the rule is a defence-in-depth restatement of the shortcut's safety argument (the remote still sits where the worker started) that does not depend on the engine's reconciled record, and is reached in tests only by dropping that record (`ForgetReconciledHeadsForTest`). **This ADR therefore does not claim to have found or fixed the production cause of the reported pauses.** Candidate causes it does not cover: a worker that pushes its own intermediate head and then rewrites the series again (the remote moved off the start head, so the rule refuses by design), and a hand-out whose sync was skipped. Those need a reproduction against a real daemon log before any further change.
- Merge-train pushes and the engine's own rebase handling are unchanged.
