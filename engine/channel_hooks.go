package engine

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/channelevents"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/stages"
)

// Transition hooks for the channel-event deriver (#1968). Each is called from
// an engine transition point *after* the engine's own writes, is a void call
// that cannot change a return value or a decision (R10), reads item state
// through Store.Peek only (R9), and is a no-op when no hub is running. A panic
// is recovered and logged.

// hookEvent runs fn under recover when a hub is running and hands every event
// it returns to the deriver's queue.
func (e *Engine) hookEvent(item gh.ProjectItem, what string, fn func(st *itemstate.ItemState) []channelevents.Event) {
	ce := e.channelEvents()
	if ce == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			e.logf(item.Number, "channel", "%s hook panic recovered: %v\n", what, r)
		}
	}()
	snap, ok := e.store.Peek(itemOwnerRepoString(item, e.defaultRepo()), item.Number)
	if !ok {
		return
	}
	st := snap.State()
	ce.enqueue(fn(&st)...)
}

// emitCITimeout reports a fresh CI-gate timeout pause (not a reapplied one: the
// episode already announced itself).
func (e *Engine) emitCITimeout(item gh.ProjectItem, stage *stages.Stage) {
	e.hookEvent(item, "ci-timeout", func(st *itemstate.ItemState) []channelevents.Event {
		ev := e.baseEvent(st, channelevents.CITimeout)
		if stage != nil {
			ev.Stage = stage.Name
		}
		wait := e.ciWaitTimeout()
		ev.Meta["timeout"] = wait.String()
		ev.Meta["ci"] = cachedCIVerdict(st.LinkedPR)
		ev.Content = fmt.Sprintf("%s: the CI gate timed out after %s waiting for checks on PR #%d; paused for a human",
			issueRef(st.Repo, st.Number), wait, ev.PR)
		return []channelevents.Event{ev}
	})
}

// emitReviewTimeout reports a review-gate timeout pause, noting reviews
// submitted before the gate started waiting. The wait start is the engine's own
// record-on-write label timestamp, empty after a restart: then the note says
// "unknown" rather than guessing.
func (e *Engine) emitReviewTimeout(item gh.ProjectItem, stage *stages.Stage) {
	e.hookEvent(item, "review-timeout", func(st *itemstate.ItemState) []channelevents.Event {
		ev := e.baseEvent(st, channelevents.ReviewTimeout)
		if stage != nil {
			ev.Stage = stage.Name
		}
		ev.Meta["timeout"] = e.cfg.ReviewWaitTimeout.String()
		var pending []string
		var reviews []gh.PRReview
		if lpr := st.LinkedPR; lpr != nil {
			for _, rr := range lpr.ReviewRequests {
				if rr.Login != "" {
					pending = append(pending, rr.Login)
				}
			}
			reviews = lpr.Reviews
		}
		sort.Strings(pending)
		if len(pending) == 0 {
			ev.Meta["pending_reviewers"] = "none"
		} else {
			ev.Meta["pending_reviewers"] = strings.Join(pending, ",")
		}
		before := "unknown"
		if started := st.LabelAppliedAt["fabrik:awaiting-review"]; !started.IsZero() {
			var who []string
			for _, r := range reviews {
				if r.State == "DISMISSED" || r.State == "PENDING" || r.SubmittedAt.IsZero() {
					continue
				}
				if r.SubmittedAt.Before(started) {
					who = append(who, r.Author)
				}
			}
			sort.Strings(who)
			before = "none"
			if len(who) > 0 {
				before = strings.Join(who, ",")
			}
		}
		ev.Meta["reviews_before_wait"] = before
		ev.Content = fmt.Sprintf("%s: the review gate timed out waiting for reviewers on PR #%d (reviews submitted before the wait began: %s); paused for a human",
			issueRef(st.Repo, st.Number), ev.PR, before)
		return []channelevents.Event{ev}
	})
}

// emitChildrenSpawned reports that the item's scope grew: spawnChildren created
// and wired every child, then marked the parent. spawned lists "owner/repo#N".
func (e *Engine) emitChildrenSpawned(item gh.ProjectItem, spawned []string) {
	e.hookEvent(item, "children-spawned", func(st *itemstate.ItemState) []channelevents.Event {
		ev := e.baseEvent(st, channelevents.ChildrenSpawned)
		ev.Meta["children"] = strings.Join(spawned, ",")
		ev.Meta["count"] = strconv.Itoa(len(spawned))
		ev.Content = fmt.Sprintf("%s spawned %d child issue(s) (%s); it is blocked until they close",
			issueRef(st.Repo, st.Number), len(spawned), strings.Join(spawned, ", "))
		return []channelevents.Event{ev}
	})
}

// labelDerivedEvents are the events whose transition is exactly one label
// change: a landing-verification failure, a cleared blocker and a merge. The
// label delta is the store's own edge, so each fires once per change.
func (e *Engine) labelDerivedEvents(st *itemstate.ItemState, d itemstate.LabelDelta) []channelevents.Event {
	ref := issueRef(st.Repo, st.Number)
	switch {
	case d.Added && d.Label == "fabrik:landing-verification-failed":
		ev := e.baseEvent(st, channelevents.LandingVerificationFailed)
		ev.Content = fmt.Sprintf("%s: landing verification failed — the credited PR did not merge; the issue was reopened and moved back to Validate", ref)
		return []channelevents.Event{ev}
	case !d.Added && d.Label == "fabrik:blocked":
		ev := e.baseEvent(st, channelevents.BlockerCleared)
		ev.Content = fmt.Sprintf("%s: its blockers are resolved; work resumes", ref)
		return []channelevents.Event{ev}
	case d.Added && d.Label == "fabrik:awaiting-landing-verification":
		// Applied immediately after a Done transition attributable to a merge, by
		// every landing path. A merge-train member's own PR is closed, not merged;
		// the credited integration PR is named by fabrik:credited-pr:<N>. This is
		// the fallback for emitLanded, which publishes the same event (same dedup
		// key) earlier, from the landing path itself.
		pr := 0
		for _, l := range st.Labels {
			if strings.HasPrefix(l, "fabrik:credited-pr:") {
				if n, err := strconv.Atoi(strings.TrimPrefix(l, "fabrik:credited-pr:")); err == nil {
					pr = n
				}
			}
		}
		return []channelevents.Event{e.landedEvent(st, pr)}
	}
	return nil
}

// trainEvent builds a merge-train event for one member. reason is flattened to
// one short line; failing check names come from the diagnostic the engine
// already holds (never a GitHub read).
func (e *Engine) emitTrainEvent(owner, repo string, issue int, typ channelevents.EventType, cause, reason string, diag *trainCIDiagnostic, extra map[string]string) {
	e.hookEvent(gh.ProjectItem{Repo: owner + "/" + repo, Number: issue}, string(typ), func(st *itemstate.ItemState) []channelevents.Event {
		ev := e.baseEvent(st, typ)
		ev.Meta["cause"] = cause
		if cause == "runaway-guard" {
			// The guard can re-enter for the same member while its alert comment keeps
			// failing; one event per (member, trial count).
			ev.DedupKey = fmt.Sprintf("train-runaway:%s:%s", issueRef(st.Repo, st.Number), extra["trials"])
		}
		line := strings.TrimSpace(strings.SplitN(reason, "\n", 2)[0])
		if len(line) > 240 {
			line = line[:240] + "…"
		}
		if line != "" {
			ev.Meta["reason"] = line
		}
		if names := diagFailingChecks(diag); len(names) > 0 {
			ev.Meta["failing_checks"] = strings.Join(names, ",")
		}
		for k, v := range extra {
			ev.Meta[k] = v
		}
		verb := "was ejected from the merge train"
		if typ == channelevents.MergeTrainFailed {
			verb = "failed in the merge train"
		}
		ev.Content = fmt.Sprintf("%s %s (%s)", issueRef(st.Repo, st.Number), verb, cause)
		if line != "" {
			ev.Content += ": " + line
		}
		if f := ev.Meta["failing_checks"]; f != "" {
			ev.Content += " — failing: " + f
		}
		return []channelevents.Event{ev}
	})
}

// diagFailingChecks lists the failing check names a trial diagnostic carries.
func diagFailingChecks(diag *trainCIDiagnostic) []string {
	if diag == nil {
		return nil
	}
	var names []string
	for _, c := range diag.FailedChecks {
		if c.Name != "" {
			names = append(names, c.Name)
		}
	}
	names = append(names, diag.FailedContexts...)
	sort.Strings(names)
	return names
}

// emitRetryScheduled records that a stage retry is now waiting to be dispatched
// (#2170): item's stage did not complete and will be retried after the backoff.
// due is the first instant the retry may run, on the engine clock (e.now() +
// the backoff): the item's LastAttemptAt is wall-clock and its retry-backoff
// cooldown is consumed on admission (ADR 2096), so neither can supply it later.
// cause is one of wall-time-kill, inactivity-kill, max-turns, api-error,
// resume-failure, tools-denied, claude-usage-limit, incomplete, error.
//
// The fact is also written to the Store (#2121) — before the hub check, so
// fabrik_status can say "retry pending after a <cause>" on a daemon with no hub.
// This is the single write point for both copies.
func (e *Engine) emitRetryScheduled(item gh.ProjectItem, stage *stages.Stage, cause string, due time.Time) {
	if stage == nil {
		return
	}
	repo := itemOwnerRepoString(item, e.defaultRepo())
	e.store.Apply(itemstate.RetryScheduled{Repo: repo, Number: item.Number,
		Retry: itemstate.PendingRetry{Stage: stage.Name, Cause: cause, Due: due, At: e.now()}})
	ce := e.channelEvents()
	if ce == nil {
		return
	}
	defer e.anomalyHookRecover(item.Number, "retry-scheduled")
	ce.recordRetry(repo, item.Number, stage.Name, cause, due)
}

// emitDispatchDeferred records that dispatch of the given issue keys was refused
// for lack of a worker slot (ADR 2114): it is both the "no worker slot" reason for
// a due retry and the "queued" exclusion for a gate hold.
func (e *Engine) emitDispatchDeferred(issueKeys []string) {
	ce := e.channelEvents()
	if ce == nil || len(issueKeys) == 0 {
		return
	}
	defer e.anomalyHookRecover(0, "dispatch-deferred")
	ce.recordDeferred(issueKeys, e.now())
}

// noteGateHold records that a gate the engine applies is holding item's advance
// or landing, with the holding reason as the engine logs it and, for the
// feedback gate, the pending feedback IDs. Called on every evaluation that holds;
// the first call starts the hold and later calls re-confirm it.
//
// The hold is also written to the Store (#2121), before the hub check, so
// fabrik_status can name it on a daemon with no hub; the Store keeps the first
// call's Since and the latest call's ConfirmedAt.
func (e *Engine) noteGateHold(item gh.ProjectItem, gate, reason string, ids []string) {
	e.noteGateHoldFact(item, gate, reason, ids, false)
}

// noteGateHoldFact is noteGateHold with the merge gate's NoConflict fact (#2613).
func (e *Engine) noteGateHoldFact(item gh.ProjectItem, gate, reason string, ids []string, noConflict bool) {
	repo := itemOwnerRepoString(item, e.defaultRepo())
	now := e.now()
	// A gate decision is work only when it changes the recorded hold (#2674): a
	// poll that merely re-confirms a standing hold did nothing. No snapshot means
	// no standing hold, so the record is new.
	changed := true
	if snap, ok := e.store.Peek(repo, item.Number); ok {
		changed = gateHoldChangesState(snap.State().GateHold, gate, reason, now, e.wedgeLapseFor(gate))
		// A hold the gate has not re-confirmed within its lapse ended; this call
		// starts a new one rather than inheriting the old Since.
		if old := snap.State().GateHold; old != nil && old.Gate == gate && now.Sub(old.ConfirmedAt) > e.wedgeLapseFor(gate) {
			e.store.Apply(itemstate.GateHoldCleared{Repo: repo, Number: item.Number, Gate: gate})
		}
	}
	if changed {
		e.noteAction()
	}
	e.store.Apply(itemstate.GateHoldRecorded{Repo: repo, Number: item.Number,
		Hold: itemstate.GateHold{Gate: gate, Reason: reason, IDs: ids, Since: now, ConfirmedAt: now, NoConflict: noConflict}})
	ce := e.channelEvents()
	if ce == nil {
		return
	}
	defer e.anomalyHookRecover(item.Number, "gate-hold")
	status := item.Status
	if status == "" {
		if snap, ok := e.store.Peek(repo, item.Number); ok {
			status = snap.State().Status
		}
	}
	ce.recordGateHold(repo, item.Number, status, gate, reason, ids, e.now())
}

// noteGateClear records that gate is no longer holding item.
func (e *Engine) noteGateClear(item gh.ProjectItem, gate string) {
	repo := itemOwnerRepoString(item, e.defaultRepo())
	// Clearing is work only when it removes a standing hold of this gate (#2674);
	// the gates call noteGateClear on every evaluation that finds nothing held.
	if snap, ok := e.store.Peek(repo, item.Number); ok {
		if old := snap.State().GateHold; old != nil && old.Gate == gate {
			e.noteAction()
		}
	}
	e.store.Apply(itemstate.GateHoldCleared{Repo: repo, Number: item.Number, Gate: gate})
	ce := e.channelEvents()
	if ce == nil {
		return
	}
	defer e.anomalyHookRecover(item.Number, "gate-clear")
	ce.recordGateClear(repo, item.Number, gate)
}

func (e *Engine) anomalyHookRecover(issue int, what string) {
	if r := recover(); r != nil {
		e.logf(issue, "channel", "%s hook panic recovered: %v\n", what, r)
	}
}

// channelReevaluate asks the deriver to re-derive one item's events after the
// debounce, for a change that carries no store flag of its own (the poll-side
// recorder landing a pending decision's GitHub time, #2120). A void,
// non-blocking call; a no-op with no hub.
func (e *Engine) channelReevaluate(repo string, number int) {
	ce := e.channelEvents()
	if ce == nil {
		return
	}
	key := issueRef(repo, number)
	ce.mu.Lock()
	if ce.dirty[key] == nil {
		ce.dirty[key] = &dirtyItem{due: time.Now().Add(e.chanDebounce())}
	}
	ce.mu.Unlock()
	ce.signal()
}

// gateHoldChangesState reports whether recording a hold of gate with reason
// changes the item's recorded hold: there is none, it is another gate's, the
// reason differs, or the old one lapsed unconfirmed (and so ended). A repeat of
// a standing hold only refreshes ConfirmedAt and is not an engine action (#2674).
func gateHoldChangesState(old *itemstate.GateHold, gate, reason string, now time.Time, lapse time.Duration) bool {
	if old == nil || old.Gate != gate || old.Reason != reason {
		return true
	}
	return now.Sub(old.ConfirmedAt) > lapse
}
