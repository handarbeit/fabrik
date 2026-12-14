package engine

import (
	"sync/atomic"

	"github.com/handarbeit/fabrik/internal/itemstate"
)

// The engine-action sequence (#2674, ADR 2674). It answers one question for the
// wake accounting: did the poll that a wake started do anything? The counter is
// bumped by every Store change the engine itself causes that is visible work:
//
//   - an engine label, status, close or body write (OriginEngine),
//   - a worker dispatch (worker-entered), a lock taken (local-lock-acquired),
//   - an engine comment (local-comment-added),
//   - a gate decision that changes the recorded hold (noteGateHold with a new
//     hold, reason or gate; noteGateClear that removes a standing hold). A gate
//     that re-confirms a hold, or clears nothing, runs on every poll and is not
//     work.
//
// The poll loop samples it before and after a wake-started poll; if it did not
// move, the poll is counted as an idle wake poll for every reason that started
// it. It is a lower bound on work: a worker goroutine that writes while the poll
// runs makes the poll look productive, so the counter can only understate idle
// polls and never invent a candidate for a reduction.

// newActionSeqObserver bumps seq on every change that is engine work.
func newActionSeqObserver(seq *atomic.Uint64) itemstate.Observer {
	return itemstate.ObserverFunc(func(change itemstate.Change, _ itemstate.Snapshot) {
		if isEngineAction(change) {
			seq.Add(1)
		}
	})
}

// isEngineAction reports whether change is a Store write the engine made as work.
func isEngineAction(change itemstate.Change) bool {
	if change.Origin == itemstate.OriginEngine {
		return true
	}
	switch change.Kind {
	case itemstate.KindWorkerEntered, itemstate.KindLockAcquired, itemstate.KindLocalComment,
		"local-issue-closed", "local-issue-body-updated", "local-status-updated":
		return true
	}
	return false
}

// noteAction records an engine action that is not a Store change of its own.
func (e *Engine) noteAction() { e.actionSeq.Add(1) }
