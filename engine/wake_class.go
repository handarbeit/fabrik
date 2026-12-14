package engine

import (
	"sort"
	"strings"
	"sync"

	"github.com/handarbeit/fabrik/internal/itemstate"
)

// Wake attribution and the wake-source dispositions (#2674, ADR 2674; amends
// ADR 2664 decision 7).
//
// A Store change that is neither a webhook delivery nor an engine label/status
// write is OriginOther. Those used to share one `store-change/other` reason;
// they are now counted as `store-change/other:<kind>`, the kind being the
// mutation type (itemstate.Change.Kind, kebab-case), so an operator can see
// which changes wake the poll loop. The vocabulary is exactly the set of Store
// mutation types, a bound that lives in the code and never depends on item,
// repo or label names.
//
// Dispositions apply only inside the wake observer: a change keeps its Fields,
// so newMayNeedWorkObserver (and with it cycleSet admission) is untouched. A
// kind with no entry in wakeRules is kept, so a new mutation type wakes the
// poll loop until someone proves it is a no-op.

// wakeDisposition says what the wake observer does with a change of one kind.
type wakeDisposition uint8

const (
	// wakeKeep sends the wake (the default).
	wakeKeep wakeDisposition = iota
	// wakeDrop sends nothing: the change is caused by the poll or worker that
	// applies it and carries no information the poll loop lacks.
	wakeDrop
	// wakeCoalesce sends nothing now and records a one-configured-interval
	// deadline for the item (noteTimerDeadline), so the next cadence poll
	// re-admits it by then even when the idle interval is stretched.
	wakeCoalesce
)

func (d wakeDisposition) String() string {
	switch d {
	case wakeDrop:
		return "drop"
	case wakeCoalesce:
		return "coalesce"
	}
	return "keep"
}

// wakeRule is one reduction. allowed is the set of wakeChFlags the change may
// carry for the reduction to apply: a change that also carries any other wake
// bit still wakes, because it is then also something else.
type wakeRule struct {
	disposition wakeDisposition
	allowed     itemstate.ChangeFlags
	why         string
}

// wakeRules is the table of reductions, keyed by itemstate.Change.Kind. Every
// kind not listed is kept. ADR 2674 lists every wake source, with the reason
// for each disposition; TestWakeRulesAreDocumented keeps the two together.
var wakeRules = map[string]wakeRule{
	itemstate.KindWorkerEntered: {
		disposition: wakeDrop,
		allowed:     itemstate.WorkerLifecycleChanged,
		why:         "applied by the dispatch that starts the worker; the worker's exit wakes separately",
	},
	itemstate.KindLockAcquired: {
		disposition: wakeDrop,
		allowed:     itemstate.LockChanged | itemstate.WorkerLifecycleChanged,
		why:         "the lock is taken by the worker the item is already dispatched to",
	},
	itemstate.KindDeepFetch: {
		disposition: wakeCoalesce,
		allowed:     itemstate.LinkedPRChanged | itemstate.CommentsChanged | itemstate.LabelsChanged | itemstate.AssigneesChanged,
		why:         "applied inside a poll or gate that is already deciding on the item; the item stays in cycleSet",
	},
	itemstate.KindLocalComment: {
		disposition: wakeCoalesce,
		allowed:     itemstate.CommentsChanged,
		why:         "the engine's own comment write-through; its effects wake through the webhook or the next cadence poll",
	},
}

// wakeKindsWithRules returns the kinds that have a reduction, sorted.
func wakeKindsWithRules() []string {
	out := make([]string, 0, len(wakeRules))
	for k := range wakeRules {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// storeOtherReason is the wake reason of an OriginOther store change.
func storeOtherReason(kind string) string {
	if kind == "" {
		kind = itemstate.KindUnclassified
	}
	return wakeReasonStoreOther + ":" + kind
}

// isStoreOtherReason reports whether reason is an attributed store-change/other.
func isStoreOtherReason(reason string) bool {
	return strings.HasPrefix(reason, wakeReasonStoreOther)
}

// wakePolicy is what newWakeChObserver consults. The zero value attributes
// nothing and reduces nothing.
type wakePolicy struct {
	// onWake is told the reason before each send.
	onWake func(reason string)
	// reduce, when non-nil, enables the dispositions in wakeRules. It returns
	// true when the reduction for kind is neutralised (test seam).
	reduce func(kind string) (disabled bool)
	// onSuppress is told about a wake that was not sent: its disposition and kind.
	onSuppress func(d wakeDisposition, kind string)
	// onCoalesce records the deadline of a coalesced change.
	onCoalesce func(repo string, number int)
}

// decide returns the disposition for change.
func (p wakePolicy) decide(change itemstate.Change) wakeDisposition {
	if p.reduce == nil {
		return wakeKeep
	}
	rule, ok := wakeRules[change.Kind]
	if !ok || p.reduce(change.Kind) {
		return wakeKeep
	}
	if change.Fields&wakeChFlags&^rule.allowed != 0 {
		return wakeKeep
	}
	return rule.disposition
}

// wakeReductions is the per-Engine set of neutralised reductions.
type wakeReductions struct {
	mu  sync.Mutex
	off map[string]bool
	all bool
}

func (w *wakeReductions) disabled(kind string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.all || w.off[kind]
}

func (w *wakeReductions) set(kind string, off bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if kind == "" {
		w.all = off
		return
	}
	if w.off == nil {
		w.off = map[string]bool{}
	}
	if off {
		w.off[kind] = true
	} else {
		delete(w.off, kind)
	}
}

// SetWakeReductionDisabledForTest neutralises the wake reduction for one kind
// (empty kind: every reduction), so the change wakes the poll loop again.
// Per-Engine; test seam only.
func (e *Engine) SetWakeReductionDisabledForTest(kind string, off bool) {
	e.wakeReduce.set(kind, off)
}

// wakePolicy builds the production policy for this engine.
func (e *Engine) wakePolicy() wakePolicy {
	return wakePolicy{
		onWake:     e.noteWakeRequested,
		reduce:     e.wakeReduce.disabled,
		onSuppress: e.noteWakeSuppressed,
		onCoalesce: func(repo string, number int) {
			e.noteTimerDeadline(repo, number, timerCoalescedWake, e.pollInterval())
		},
	}
}
