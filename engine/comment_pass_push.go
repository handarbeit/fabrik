package engine

import (
	"errors"

	gh "github.com/handarbeit/fabrik/github"
)

// Publishing a comment or reinvoke pass's moved head (#2643, ADR 2643; amends ADR 2150,
// ADR 2295 and ADR 2517).
//
// A comment-review pass (and the review, CI-fix and rebase reinvokes, which share it) used
// to publish nothing itself: a worker that committed was expected to push, and a worker that
// rebased the branch onto base to resolve a conflict but did not push left a rebased local
// branch beside a remote still holding the pre-rebase series. Neither patch-id (ADR 2295)
// nor replay-equivalence (ADR 2517) matches a conflict-resolved commit, so the next
// issue-branch sync read the pair as diverged and paused the item (community report #2636,
// mentioned for context only).
//
// pushCommentPassHead closes that gap on the engine's side. When HEAD moved during the pass
// and the tree is clean and idle, it pushes through pushBranchUnlessQueued, so the merge
// queue skip, the merged-PR skip, the zero-ahead guard (#2089) and the verified-lease push
// (#2295) all stay in front of it unchanged. Because EnsureWorktree's sync recorded the
// remote head it handed the worker, the lease is the existing "remote == reconciled" lease:
// a remote that moved during the pass is classified as before and, when it holds work the
// local lacks, refused as diverged. No new lease rule exists and nothing is ever forced.
//
// A pass that leaves HEAD where it started pushes nothing (RestoreUnpushedRebase, ADR 2150,
// still covers that case), and a worker that already pushed its own commits leaves nothing
// to publish, so no extra CI run starts.

// SetCommentPassPushDisabledForTest neutralises the engine's push after a comment or
// reinvoke pass (#2643 non-vacuity seam), restoring the pre-fix behaviour.
func (e *Engine) SetCommentPassPushDisabledForTest(disabled bool) {
	e.commentPassPushDisabled.Store(disabled)
}

// pushCommentPassHead publishes the head a comment or reinvoke pass produced. It is called
// only when HEAD moved during the pass. It never returns an error: a push that is skipped
// or refused is logged, and the divergence pause is applied by pushVerified itself.
func (e *Engine) pushCommentPassHead(item gh.ProjectItem, wm *WorktreeManager) {
	if e.commentPassPushDisabled.Load() {
		return
	}
	busy, err := wm.BusyReason(item.Number)
	if err != nil {
		e.logf(item.Number, "push", "comment pass moved HEAD but the worktree state could not be read — not pushing: %v\n", err)
		return
	}
	if busy != "" {
		e.logf(item.Number, "push", "comment pass moved HEAD but the worktree is not clean and idle — not pushing: %s\n", busy)
		return
	}
	switch pushErr := e.pushBranchUnlessQueued(item, wm); {
	case pushErr == nil:
	case errors.Is(pushErr, ErrPushSkippedPRMerged):
		e.logf(item.Number, "push", "comment pass head not pushed: %v\n", pushErr)
	case errors.Is(pushErr, ErrPushRefused):
		// Zero-ahead and divergence refusals already paused the item and logged why.
	default:
		e.logf(item.Number, "warn", "could not push the comment pass head: %v\n", pushErr)
	}
}
