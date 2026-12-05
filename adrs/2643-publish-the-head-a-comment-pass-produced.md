# ADR 2643: The engine publishes the head a comment or reinvoke pass produced

## Status

Accepted. Amends [ADR 2150](2150-restore-unpushed-engine-rebase-and-tolerate-pure-rebase.md) (a pass that commits nothing restores the branch; a pass that commits was assumed to push itself), [ADR 2295](2295-worktree-sync-and-verified-lease-push.md) (the verified-lease push now also runs after a comment pass) and [ADR 2517](2517-replay-equivalence-for-branch-subsumption.md) (which left conflict-resolved rebases paused).

## Context

When a PR conflicts with its base, the engine's own rebase fails and leaves the branch on its old base. The worker that runs next (a comment-review pass, or a review, CI-fix or rebase reinvoke, which share `processCommentsClassified`) resolves the conflict by rebasing the issue branch onto base itself. The conflict resolutions change the content of some commits, so neither the patch-id test nor ADR 2517's replay equivalence can show the remote's pre-rebase copies are subsumed. If the worker does not push, the local branch is a rewritten series beside a remote still holding the old one, and the next branch sync classifies the pair as diverged and pauses the item ("issue branch diverged"). Community report #2636 is mentioned for context.

A comment pass never pushed on its own: its only engine pushes are `finalizeComments` → `markPRReady` (for `mark_pr_ready_on_complete` stages, which are Implement and Review, not Validate) and `publishCommentOutput` after a spec commit. `RestoreUnpushedRebase` (ADR 2150) covers a pass that leaves HEAD unchanged only, since it needs `!headChanged`. The code comment that said comment rounds "never push on their own" described the code at the time; it was not a recorded decision (confirmed by the maintainer on issue #2643). Starting CI when HEAD actually moved is the intended cost.

An earlier revision of this ADR proposed a new lease rule in `verifyForPush`'s diverged arm (a lease on a recorded worker start head). An audit on PR 2651 found it unreachable in production: every site that records the start head also records `reconciled`, so the existing `reconciled == remote` shortcut leases first. That rule was removed; this ADR replaces it.

## Decision

1. **Push after the pass when HEAD moved.** `processCommentsClassified` calls `pushCommentPassHead` (`engine/comment_pass_push.go`) right after it computes `headChanged` and after the ADR 2150 restore, before either editing-label removal, so every exit path of the pass is covered. It does nothing when HEAD is unchanged (the restore still covers that case), nothing when the context is cancelled, and nothing when the worker errored without completing (`err != nil && !invCompleted`): the call site is gated on `err == nil || invCompleted`, so an unfinished pass's HEAD (a turn-limit or failed run that committed partial work) is not published and CI does not start on it. A pass that completed with a non-zero exit (marker found) is published like any completed pass. A worker that rebased and then failed is left as before: the next branch sync decides.
2. **Clean tree only.** The push is attempted only when `WorktreeManager.BusyReason` (a wrapper over `worktreeBusyReason`, the check the sync and the catch-up share) reports the worktree clean, on its branch and with no operation in progress. A dirty or busy tree logs `comment pass moved HEAD but the worktree is not clean and idle — not pushing`, pushes nothing and changes no pause state. An unreadable state is doubt and also pushes nothing.
3. **Existing guards stay in front.** The push goes through `pushBranchUnlessQueued`: the merge-queue skip, the merged-PR skip, the zero-ahead guard (ADR 2089) and then `pushVerified` (ADR 2295), unchanged.
4. **No new lease rule.** `EnsureWorktree`'s sync records `reconciled`, the remote head it handed the worker. After a worker's rebase the local head differs and the remote still equals `reconciled`, so `PushVerified` pushes with `--force-with-lease=<ref>:<reconciled head>`. A remote that moved during the pass is classified as before: when it holds work the local lacks it is refused as diverged (the usual pause), an unreadable remote is `ErrPushUnverified`, a second lease rejection is `ErrPushLeaseRejected`. Nothing is ever pushed with a plain force. A worker that already pushed its own commits leaves local equal to remote, which `verifyForPush` reports as nothing to publish, so no extra CI run starts.
5. **Seam.** `Engine.SetCommentPassPushDisabledForTest` (per-Engine) restores the previous behaviour, so the sim twin fails with the fix neutralised.

## Consequences

- A base conflict resolved by a worker during a comment or reinvoke pass is published and the item continues, with no diverged pause.
- A push now happens after a pass that moved HEAD without pushing, which starts CI on the new head. That is the intended cost.
- Divergence caused by a remote change the worker did not see still pauses, exactly as before; the pause is raised by the push (`pause=true` wrapper) and deduplicated against the next sync's.
- The stage-run push path, the merge-train pushes and the engine's own rebase conflict handling are unchanged, as is the ADR 2517 fallback.
- Whether #2636's production sequence was a comment pass was not confirmed from a daemon log; the reproduction is the sim twin of the described shape (`tests/sim/comment_pass_push_test.go`).
