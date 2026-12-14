package engine

import (
	"fmt"
	"strings"
	"sync"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tui"
)

// wakeChFlags is the set of ChangeFlags that imply "this item may need work" and
// should wake the poll loop immediately. Changes that don't include any of these
// flags are suppressed — they represent internal bookkeeping that doesn't affect
// dispatch eligibility (e.g. token usage, invocation outcomes, heartbeats, PID-sets).
//
// WorkerLifecycleChanged (not the broader WorkerChanged) is used here so that
// WorkerHeartbeat and WorkerPIDSet — which fire every 30s for every active worker —
// don't enqueue items into mayNeedWork or trigger wake signals. Only the transitions
// that actually change dispatch eligibility (WorkerEntered, WorkerExited) do so.
const wakeChFlags = itemstate.StatusChanged |
	itemstate.LabelsChanged |
	itemstate.CommentsChanged |
	itemstate.LockChanged |
	itemstate.LinkedPRChanged |
	itemstate.AssigneesChanged |
	itemstate.WorkerLifecycleChanged |
	itemstate.DependenciesInvalidatedChanged

// cycleSetFlags is the subset of wakeChFlags used by newMayNeedWorkObserver to
// populate the cycleSet (pre-filter bypass set). WorkerLifecycleChanged is
// intentionally excluded: a WorkerExited from an early-return goroutine (e.g. a
// dep-blocked item) carries no new information and must not bypass the cooldown
// gate for items that did no useful work. The wake channel (newWakeChObserver) still
// uses the full wakeChFlags — non-blocked items are re-evaluated promptly on any
// worker exit. See ADR-039 and §9.9 in docs/state-machine.md.
const cycleSetFlags = wakeChFlags &^ itemstate.WorkerLifecycleChanged

// newWakeChObserver returns an Observer that sends a non-blocking wake signal on
// wakeCh whenever a Change includes any of the wakeChFlags. This replaces the
// unconditional wakeCh send in webhook.go, adding Change-flag-based filtering.
//
// Changes with OriginProbe (the per-poll board probe loop's own writes, #2080)
// never wake: the probe runs at the start of the poll that dispatches, so its
// writes are already seen by that poll and a wake would only schedule a
// redundant early one. Changes with OriginLiveRead (a gate applying its own live
// read inside the poll, #2350) likewise never wake (the read is already part of the
// decision being made), but they are still added to the cycleSet by
// newMayNeedWorkObserver, so the item is evaluated once more on the next poll.
// Webhook, worker and REST writes are untagged and wake.
//
// onWake, when non-nil, is told the wake reason before each send (#2664): the
// channel carries none, so the engine's wake accounting needs it from here.
// OriginOther changes are attributed to their mutation kind (#2674). This
// constructor applies no reductions; production wiring uses
// newWakeChObserverWithPolicy.
func newWakeChObserver(wakeCh chan struct{}, onWake func(reason string)) itemstate.Observer {
	return newWakeChObserverWithPolicy(wakeCh, wakePolicy{onWake: onWake})
}

// newWakeChObserverWithPolicy is newWakeChObserver with the wake-source
// dispositions of wake_class.go. A suppressed wake sends nothing and requests no
// reason; it is counted through p.onSuppress. Nothing here edits the Change, so
// the mayNeedWork observer sees every change exactly as before.
func newWakeChObserverWithPolicy(wakeCh chan struct{}, p wakePolicy) itemstate.Observer {
	return itemstate.ObserverFunc(func(change itemstate.Change, _ itemstate.Snapshot) {
		if change.Fields&wakeChFlags == 0 || change.Origin == itemstate.OriginProbe || change.Origin == itemstate.OriginLiveRead {
			return
		}
		// Only an unattributed (OriginOther) change may be reduced: a webhook
		// delivery or an engine label/status write is always kept.
		if change.Origin == itemstate.OriginOther {
			switch d := p.decide(change); d {
			case wakeDrop, wakeCoalesce:
				if d == wakeCoalesce && p.onCoalesce != nil {
					p.onCoalesce(change.Repo, change.Number)
				}
				if p.onSuppress != nil {
					p.onSuppress(d, change.Kind)
				}
				return
			}
		}
		if p.onWake != nil {
			switch change.Origin {
			case itemstate.OriginWebhook:
				p.onWake(wakeReasonStoreWebhook)
			case itemstate.OriginEngine:
				p.onWake(wakeReasonStoreEngine)
			default:
				p.onWake(storeOtherReason(change.Kind))
			}
		}
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	})
}

// newMayNeedWorkObserver returns an Observer that adds the item's issueKey to the
// provided set whenever a Change includes any of the cycleSetFlags. The set is
// protected by mu. This replaces the seenUpdatedAt-based early-exit in
// itemMayNeedWork: items in the set are dispatched in the next poll cycle; items
// absent from the set (and without a bypass label) are skipped.
//
// cycleSetFlags excludes WorkerLifecycleChanged (see its definition) so that
// early-return goroutine exits do not bypass the cooldown gate.
func newMayNeedWorkObserver(mu *sync.Mutex, set *map[string]bool) itemstate.Observer {
	return itemstate.ObserverFunc(func(change itemstate.Change, _ itemstate.Snapshot) {
		if change.Fields&cycleSetFlags == 0 {
			return
		}
		key := fmt.Sprintf("%s#%d", change.Repo, change.Number)
		mu.Lock()
		(*set)[key] = true
		mu.Unlock()
	})
}

// InvocationObserver is registered on engine.store and fires a tui.JobCompletedEvent
// whenever InvocationChanged is observed. It replaces the ad-hoc
// emitStructural(JobCompletedEvent{...}) calls in poll.go, ci.go, merge_gate.go, and
// reviews.go. All three fields (LastInvocationCompleted, LastInvocationBlocked,
// LastTokenUsage) are set atomically by InvocationRecorded, so the observer reads a
// consistent view from the Snapshot.
type InvocationObserver struct {
	Stages []*stages.Stage
	Emit   func(tui.Event)
}

// OnChange implements itemstate.Observer.
func (o *InvocationObserver) OnChange(change itemstate.Change, snap itemstate.Snapshot) {
	if change.Fields&itemstate.InvocationChanged == 0 {
		return
	}
	if o.Emit == nil {
		return
	}
	st := snap.State()
	// The requested model recorded at the invocation (label override > stage
	// config); fall back to the stage YAML value when none was recorded.
	model := st.LastInvocationRequestedModel
	if model == "" {
		if s := stages.FindStage(o.Stages, st.Status); s != nil {
			model = s.Model
		}
	}
	o.Emit(tui.JobCompletedEvent{
		IssueNumber:    st.Number,
		Repo:           st.Repo,
		Title:          st.Title,
		StageName:      st.Status,
		StageModel:     model,
		IsComment:      st.LastInvocationIsComment,
		Success:        !st.LastInvocationErrored, // false when the Claude process exited non-zero for a genuine fault
		TurnLimited:    st.LastInvocationTurnLimited,
		Completed:      st.LastInvocationCompleted,
		BlockedOnInput: st.LastInvocationBlocked,
		Duration:       st.LastInvocationDuration,
		CompletedAt:    time.Now(),
		TurnsUsed:      st.LastTokenUsage.TurnsUsed,
		MaxTurns:       st.LastTokenUsage.MaxTurns,
		CostUSD:        st.LastTokenUsage.CostUSD,

		InputTokens:         st.LastTokenUsage.InputTokens,
		OutputTokens:        st.LastTokenUsage.OutputTokens,
		CacheCreationTokens: st.LastTokenUsage.CacheCreationTokens,
		CacheReadTokens:     st.LastTokenUsage.CacheReadTokens,
		ServedModel:         st.LastTokenUsage.ServedModel,
	})
}

// StageChangeObserver is registered on cacheImpl.store and fires a
// tui.StageChangedEvent whenever StatusChanged is observed. This allows the TUI to
// reactively update the displayed stage for an active item without waiting for the
// next poll cycle.
type StageChangeObserver struct {
	Emit func(tui.Event)
}

// OnChange implements itemstate.Observer.
func (o *StageChangeObserver) OnChange(change itemstate.Change, snap itemstate.Snapshot) {
	if change.Fields&itemstate.StatusChanged == 0 {
		return
	}
	if o.Emit == nil {
		return
	}
	st := snap.State()
	o.Emit(tui.StageChangedEvent{
		Repo:     st.Repo,
		Number:   st.Number,
		Title:    st.Title,
		NewStage: st.Status,
	})
}

// PushUnblockObserver fires on two distinct events and removes fabrik:blocked when
// all blockers are resolved:
//
//  1. StateChanged (blocker closes): scans Store.All() for items that carry
//     fabrik:blocked and list the closing issue in their BlockedBy slice, then
//     checks whether every remaining blocker is closed.
//
//  2. BlockedByChanged (dependent's BlockedBy first populated via deep-fetch):
//     inspects only the changed item's own snapshot; if it carries fabrik:blocked
//     and all listed blockers are already closed in the store, removes the label.
//
// This dual-trigger ensures the dependent unblocks within seconds regardless of
// which event arrives first — the blocker's close or the dependent's first
// deep-fetch. Neither StateChanged nor BlockedByChanged is in wakeChFlags or
// cycleSetFlags, so this observer does not trigger a poll wake — label removal
// is a direct side effect only.
type PushUnblockObserver struct {
	Store  *itemstate.Store
	Remove func(owner, repo string, number int)
	// Logf is an optional diagnostic hook. When non-nil, it is called at key
	// branch points so push-unblock decisions are traceable in fabrik.log.
	Logf func(format string, args ...any)
}

func (o *PushUnblockObserver) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// allBlockersClosed checks whether every dep in blockedBy is closed, preferring
// the store's view (fresher than dep.State from the last board fetch).
func (o *PushUnblockObserver) allBlockersClosed(defaultRepo string, blockedBy []gh.Dependency) bool {
	for _, dep := range blockedBy {
		depRepo := dep.Repo
		if depRepo == "" {
			depRepo = defaultRepo
		}
		if depSnap, err := o.Store.Get(depRepo, dep.Number); err == nil {
			if !depSnap.IsClosed() {
				return false
			}
		} else if dep.State != "CLOSED" {
			return false
		}
	}
	return true
}

// CommentBreakerObserver resets the comment-processing circuit breaker
// counter (#1089) whenever the linked PR's own state changes (merged, closed,
// draft<->ready) — one of the breaker's forward-progress reset triggers
// (alongside stage:*:complete, new commits, issue-body edits, and manual
// unpause; see engine/comment_breaker.go). Keys off the narrower
// PRStateChanged flag, not the broader LinkedPRChanged: LinkedPRChanged also
// fires on PRReviewSubmitted / PRReviewCommentCreated / ReviewThreadCommentAdded
// (a new PR review or inline review comment) — the very same event that feeds
// the review-reinvoke comment `processComments` is about to process. Keying
// off LinkedPRChanged there would reset the counter for the same cycle that
// records its invocation, capping the observed count at 1 forever and
// defeating the breaker for its primary PR-review-comment-loop use case
// (#1083 review found this during PR review).
type CommentBreakerObserver struct {
	Store *itemstate.Store
}

// OnChange implements itemstate.Observer.
func (o *CommentBreakerObserver) OnChange(change itemstate.Change, _ itemstate.Snapshot) {
	if change.Fields&itemstate.PRStateChanged == 0 {
		return
	}
	if o.Store == nil {
		return
	}
	o.Store.Apply(itemstate.CommentBreakerReset{Repo: change.Repo, Number: change.Number})
}

// DependentRefreshObserver re-evaluates the items that list a blocker when that
// blocker closes (#1995, ADR 1995, FR-007). GitHub sends no issue_dependencies
// delivery when a blocking issue closes — only issues/closed for the blocker —
// and PushUnblockObserver acts solely on dependents already labelled
// fabrik:blocked whose cached BlockedBy names the blocker. This observer covers
// the rest: any open dependent whose cached BlockedBy names the closed issue
// gets DependenciesInvalidated (deep cache invalidated, woken, dep-blocked
// cooldown dropped), so its next evaluation re-reads its blockers live. It uses
// cache data only (no GitHub call) and writes no label: checkDependencies'
// live BlockedBy read (ADR 1419) still decides. Dependents that do not list the
// closed issue are untouched.
type DependentRefreshObserver struct {
	Store *itemstate.Store
}

// OnChange implements itemstate.Observer.
func (o *DependentRefreshObserver) OnChange(change itemstate.Change, snap itemstate.Snapshot) {
	if o.Store == nil || change.Fields&itemstate.StateChanged == 0 || !snap.IsClosed() {
		return
	}
	for _, x := range o.Store.All() {
		xState := x.State()
		if xState.IsClosed || (xState.Repo == change.Repo && xState.Number == change.Number) {
			continue
		}
		for _, dep := range xState.BlockedBy {
			depRepo := dep.Repo
			if depRepo == "" {
				depRepo = xState.Repo
			}
			if dep.Number == change.Number && strings.EqualFold(depRepo, change.Repo) {
				o.Store.Apply(itemstate.DependenciesInvalidated{Repo: xState.Repo, Number: xState.Number})
				break
			}
		}
	}
}

// OnChange implements itemstate.Observer.
func (o *PushUnblockObserver) OnChange(change itemstate.Change, snap itemstate.Snapshot) {
	if o.Store == nil || o.Remove == nil {
		return
	}

	// Path 1: blocker closes → scan all items for dependents.
	if change.Fields&itemstate.StateChanged != 0 && snap.IsClosed() {
		closedRepo := change.Repo
		closedNum := change.Number

		for _, x := range o.Store.All() {
			xState := x.State()

			// Only consider items carrying fabrik:blocked.
			hasBlocked := false
			for _, l := range xState.Labels {
				if l == "fabrik:blocked" {
					hasBlocked = true
					break
				}
			}
			if !hasBlocked {
				continue
			}

			// Skip if the closing issue is not in this item's BlockedBy list.
			hasDep := false
			for _, dep := range xState.BlockedBy {
				depRepo := dep.Repo
				if depRepo == "" {
					depRepo = xState.Repo
				}
				if depRepo == closedRepo && dep.Number == closedNum {
					hasDep = true
					break
				}
			}
			if !hasDep {
				continue
			}

			if !o.allBlockersClosed(xState.Repo, xState.BlockedBy) {
				o.logf("dependent %s#%d listed blocker %s#%d but other blockers still open — skip\n",
					xState.Repo, xState.Number, closedRepo, closedNum)
				continue
			}

			xOwner, xRepo := parseOwnerRepo(xState.Repo)
			if xOwner == "" {
				continue
			}
			xNum := xState.Number
			o.logf("blocker %s#%d closed → removing fabrik:blocked from dependent %s#%d\n",
				closedRepo, closedNum, xState.Repo, xNum)
			go o.Remove(xOwner, xRepo, xNum)
		}
		// Silent when no dependents match — common case for closes of unrelated issues.
	}

	// Path 2: dependent's BlockedBy just populated via deep-fetch → check only this item.
	// Uses return (not continue) because there is nothing after this block; the two paths
	// are independent and both idempotent if a single Change somehow carries both flags.
	if change.Fields&itemstate.BlockedByChanged != 0 {
		xState := snap.State()

		// Only act if the item carries fabrik:blocked.
		hasBlocked := false
		for _, l := range xState.Labels {
			if l == "fabrik:blocked" {
				hasBlocked = true
				break
			}
		}
		if !hasBlocked {
			return
		}

		// No-op if BlockedBy is empty after the mutation (e.g., blockers cleared on re-fetch).
		if len(xState.BlockedBy) == 0 {
			return
		}

		if !o.allBlockersClosed(xState.Repo, xState.BlockedBy) {
			return
		}

		xOwner, xRepo := parseOwnerRepo(xState.Repo)
		if xOwner == "" {
			return
		}
		go o.Remove(xOwner, xRepo, xState.Number)
	}
}
