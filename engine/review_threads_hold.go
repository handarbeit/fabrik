package engine

import (
	"fmt"
	"strings"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
)

// This file is the authoritative review gate's thread rule (#2648, ADR 2648).
//
// The feedback gate (feedbackGateBlocks, ADR 1953-a) holds only on feedback the
// engine has not yet processed. Once a worker has taken a round on a review
// thread, the thread's comments are 🚀-reacted and CommentProcessed, so it no
// longer holds anything, even when the worker neither fixed nor resolved it. Under
// review_authority: authoritative that is the wrong answer: an unresolved, current
// thread opened by a reviewer the stage expects is itself a reason not to advance
// or land, processed or not. "Processed" is not "resolved".
//
// The rule is one pure function (heldExpectedReviewerThreads) and one live read
// (expectedReviewerThreadHold), consulted by every route that asks the review
// verdict: checkReviewGate (the advance gate), reviewGateHoldFor (the landing gate,
// the catch-up Phase 2 advance and the overseer's fabrik_advance). It adds no pause,
// counter, label or timeout: the held threads are dispatched as a review-reinvoke
// through the existing machinery, so MaxReviewCycles and its terminal pause bound it.

// threadHold is expectedReviewerThreadHold's verdict.
type threadHold struct {
	// Blocked says the gate must hold.
	Blocked bool
	// Reason is the one-line cause, naming the count and reviewer(s) (or the fail-closed
	// condition). Empty when not Blocked.
	Reason string
	// Comments are the held threads' comments, regardless of whether a worker has
	// already processed them. They are what the review-reinvoke is dispatched on.
	// Empty for a fail-closed hold (nothing readable to dispatch on).
	Comments []gh.Comment
}

// heldExpectedReviewerThreads is the pure core of the rule. comments are the
// unresolved review-thread comments of a PR (resolved threads are never in the
// list). A thread is held when it is not outdated and its opener — the first
// comment seen for its ReviewThreadID, which GitHub and the sim return oldest
// first and the per-thread cap keeps — is by an author matching one of declared
// (reviewerIdentityMatches: bare handle, [bot] suffix tolerated). A reviewer who
// merely replied on someone else's thread never counts.
//
// It returns the held threads' comments in input order, the number of held threads
// and the openers' logins in first-seen order.
func heldExpectedReviewerThreads(comments []gh.Comment, declared []string) (held []gh.Comment, threads int, reviewers []string) {
	if len(declared) == 0 {
		return nil, 0, nil
	}
	type threadInfo struct {
		opener string
		keep   bool
	}
	infos := make(map[string]*threadInfo)
	var order []string
	for _, c := range comments {
		if c.ReviewThreadID == "" {
			continue
		}
		if _, seen := infos[c.ReviewThreadID]; seen {
			continue
		}
		infos[c.ReviewThreadID] = &threadInfo{
			opener: c.Author,
			keep:   !c.IsOutdated && isDeclaredReviewer(declared, c.Author),
		}
		order = append(order, c.ReviewThreadID)
	}
	seenReviewer := make(map[string]bool)
	for _, id := range order {
		ti := infos[id]
		if !ti.keep {
			continue
		}
		threads++
		key := strings.ToLower(stripBotSuffix(ti.opener))
		if !seenReviewer[key] {
			seenReviewer[key] = true
			reviewers = append(reviewers, ti.opener)
		}
	}
	if threads == 0 {
		return nil, 0, nil
	}
	for _, c := range comments {
		if ti, ok := infos[c.ReviewThreadID]; ok && ti.keep {
			held = append(held, c)
		}
	}
	return held, threads, reviewers
}

// describeThreadHold renders the hold reason: the thread count and the reviewer(s).
func describeThreadHold(threads int, reviewers []string) string {
	return fmt.Sprintf("%d unresolved review thread(s) from %s", threads, strings.Join(reviewers, ", "))
}

// expectedReviewerThreadHold is the rule's live read. The cheap gates run before
// any read, so advisory (or unset) authority, a stage with no declared reviewer and
// a stage that does not wait for reviews pay nothing and see an unchanged verdict
// (FR-009). The read is a live FetchItemDetails on a copy (liveItem), the same one
// the feedback gate makes, so threads past the first 50 are paged in (#2645) and the
// answer is never the poll-start snapshot's (FR-004). A failed read holds, and so
// does a read that left threads unread (LinkedPRThreadsOmitted): "no held thread"
// cannot be trusted there.
func (e *Engine) expectedReviewerThreadHold(item gh.ProjectItem, stage *stages.Stage) threadHold {
	if e.reviewThreadHoldOff.Load() {
		return threadHold{}
	}
	if stage == nil || stage.WaitForReviews == nil || !*stage.WaitForReviews {
		return threadHold{}
	}
	if e.effectiveReviewAuthority(item, stage) != "authoritative" {
		return threadHold{}
	}
	expected := e.effectiveExpectedReviewers(item, stage)
	if expected == nil || len(*expected) == 0 {
		return threadHold{}
	}
	fresh := item
	if err := e.liveItem(&fresh); err != nil {
		e.logf(item.Number, "warn", "review thread hold: live read failed: %v\n", err)
		return threadHold{Blocked: true, Reason: "review threads unreadable (fetch failed), blocking conservatively"}
	}
	held, threads, reviewers := heldExpectedReviewerThreads(fresh.LinkedPRReviewThreadComments, *expected)
	if threads > 0 {
		return threadHold{Blocked: true, Reason: describeThreadHold(threads, reviewers), Comments: held}
	}
	if fresh.LinkedPRThreadsOmitted > 0 {
		return threadHold{Blocked: true, Reason: fmt.Sprintf("%d review thread(s) were not read, blocking conservatively", fresh.LinkedPRThreadsOmitted)}
	}
	return threadHold{}
}

// mergeHeldThreadComments appends the held threads' comments to base, skipping IDs
// base already holds. Held comments bypass the 🚀/CommentProcessed filters on
// purpose: that a worker already processed them is exactly the case this rule exists
// for.
func mergeHeldThreadComments(base, held []gh.Comment) []gh.Comment {
	if len(held) == 0 {
		return base
	}
	have := make(map[string]bool, len(base))
	for _, c := range base {
		have[c.ID] = true
	}
	for _, c := range held {
		if have[c.ID] {
			continue
		}
		have[c.ID] = true
		base = append(base, c)
	}
	return base
}

// SetReviewThreadHoldDisabledForTest neutralises the thread rule on this engine
// (the non-vacuity seam; per-Engine).
func (e *Engine) SetReviewThreadHoldDisabledForTest(off bool) { e.reviewThreadHoldOff.Store(off) }
