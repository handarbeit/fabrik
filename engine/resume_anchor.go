package engine

import (
	"errors"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

// anchorUnknownEpisode is one run of unknown removal-time reads for a (item,
// purpose): when it began and when effectiveAnchor last consulted it.
type anchorUnknownEpisode struct{ since, last time.Time }

// effectiveAnchor returns the instant a label-anchored CI/merge-gate timeout
// measures elapsed time from: the later of appliedAt (when the timeout's anchor
// label was applied) and the item's latest fabrik:paused removal, so paused time
// never counts toward the timeout (#2059 R1 for the CIBackstopTimeout backstop,
// extended to the sibling timeouts by #2064). It is the one definition every
// such site shares: the backstop in settleAwaitingCIScan, the two CIWaitTimeout
// dwells in classifyCIFromMergeableState, the merge-queue stall dwell and
// ConvergenceBudget in checkAutoMergeConvergence.
//
// Callers must first establish that the timeout is already exceeded on the
// cheap label anchor (appliedAt non-zero, time.Since(appliedAt) over the
// timeout) and only then call this, so the event-log read is paid only by items
// already past their timeout (#2064 R4). The comparison operator stays at each
// call site; this returns only a time, always >= appliedAt.
//
// The removal time is read from GitHub's issue event log through
// FetchLabelRemovedAt, never from the record-on-write label cache, so it
// survives restarts and sees removals made in the UI (the same reasoning as
// resumeAuthorised, ADR-1813). A read error or a missing event falls back to
// appliedAt — the direction that still escalates; a timeout must never fail
// open into "never escalate".
//
// window is the calling site's own timeout. A memoised resume still inside that
// window is returned without a read, so a recently resumed item costs one events
// page-through per episode rather than one per poll. The memo stores only the raw
// removal time and is shared across sites, so each call tests it against its own
// window: a resume that is "recent" for a 4h backstop is long past a 30m dwell.
// The memo can only be older than the truth, so it can only produce a skip, never
// an escalation: an escalation always follows a live read.
func (e *Engine) effectiveAnchor(item gh.ProjectItem, owner, repoName, logTag, purpose string, appliedAt time.Time, window time.Duration) time.Time {
	key := ciBackstopKey(itemOwnerRepoString(item, e.defaultRepo()), item.Number)
	if v, ok := e.ciBackstopResumeSeen.Load(key); ok {
		if memo, _ := v.(time.Time); memo.After(appliedAt) && time.Since(memo) < window {
			return memo
		}
	}
	resumedAt, err := e.labelTimeClient(readerCIBackstop).FetchLabelRemovedAt(owner, repoName, item.Number, ciBackstopResumeLabel)
	if err != nil {
		if errors.Is(err, gh.ErrLabelTimeUnknown) && !e.unknownAnchorBoundOff.Load() {
			// A truncated event history (#2679, ADR 2679) hides the resume time, so
			// paused time may be wrongly counted toward the timeout. Treat the
			// anchor as "not yet established" for one window from the first
			// unknown, then fall back to the label anchor: it neither escalates
			// early nor fails open into never escalating (#2059).
			// The clock is per (item, purpose): each call site has its own window, so
			// a shared clock would let a long-window site's first unknown shorten a
			// short-window site's grace (or the reverse). An episode restarts when
			// the label was re-applied after it began or when it was last consulted
			// more than one window ago, so a later pause never inherits a stale one.
			uk := key + "|" + purpose
			now := time.Now()
			ep := anchorUnknownEpisode{since: now, last: now}
			if v, ok := e.anchorUnknownSince.Load(uk); ok {
				if prev, _ := v.(anchorUnknownEpisode); !prev.since.Before(appliedAt) && now.Sub(prev.last) <= window {
					ep = anchorUnknownEpisode{since: prev.since, last: now}
				}
			}
			e.anchorUnknownSince.Store(uk, ep)
			if now.Sub(ep.since) < window {
				e.logf(item.Number, logTag, "%s removal time unknown for %s — treating the anchor as not yet established for %s\n", ciBackstopResumeLabel, purpose, window)
				return ep.since
			}
			e.logf(item.Number, logTag, "%s removal time still unknown for %s after %s — using the label anchor\n", ciBackstopResumeLabel, purpose, window)
			return appliedAt
		}
		e.logf(item.Number, logTag, "could not read %s removal time for %s (using the label anchor): %v\n", ciBackstopResumeLabel, purpose, err)
		return appliedAt
	}
	e.anchorUnknownSince.Delete(key + "|" + purpose)
	if resumedAt.After(appliedAt) {
		e.ciBackstopResumeSeen.Store(key, resumedAt)
		return resumedAt
	}
	return appliedAt
}

// SetUnknownAnchorBoundDisabledForTest restores the pre-#2679 behaviour of
// effectiveAnchor on an unknown removal time (the label anchor). Non-vacuity seam.
func (e *Engine) SetUnknownAnchorBoundDisabledForTest(disabled bool) {
	e.unknownAnchorBoundOff.Store(disabled)
}

// SetUnknownPauseFallbackDisabledForTest restores the pre-#2679 behaviour of
// resumeAuthorised on an unknown pause time (resume). Non-vacuity seam.
func (e *Engine) SetUnknownPauseFallbackDisabledForTest(disabled bool) {
	e.unknownPauseFallbackOff.Store(disabled)
}
