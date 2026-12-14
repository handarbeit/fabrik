package engine

import "github.com/handarbeit/fabrik/internal/itemstate"

// ApplyStoreMutationForTest applies a Store mutation as the engine's own code
// paths would (the observers registered on the store see the change). Test seam
// only (tests/sim); production never calls this.
func (e *Engine) ApplyStoreMutationForTest(m itemstate.Mutation) {
	_, _, _ = e.store.Apply(m)
}

// WakeCountsForTest reports the rolling-hour wake counters by reason: requested
// wakes, polls started from wake, idle wake polls and suppressed wakes
// ("<disposition>/<kind>"). Test seam only (tests/sim).
func (e *Engine) WakeCountsForTest() (requested, polls, idle, suppressed map[string]int64) {
	s := e.apiUsageSummary(0)
	return s.wakesReq, s.wakePolls, s.wakeIdle, s.wakeSuppressed
}
