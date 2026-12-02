package engine

import (
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
)

// recordAuthHoldCooldown is the Claude authentication hold's counterpart of
// recordUsageHoldCooldown (ADR 2642, ADR-2407's rule that every refused dispatch
// owns an admission cooldown): while the hold stands and no probe is due it
// records a retry-backoff cooldown expiring at the next probe and reports true.
// When a probe is due it reports false, so the caller proceeds and the innermost
// gate claims the probe.
func (e *Engine) recordAuthHoldCooldown(item gh.ProjectItem) bool {
	until, blocked := e.claudeAuthDispatchBlocked(e.now())
	if !blocked {
		return false
	}
	e.noteAuthHoldCooldown(item, until)
	return true
}

// authHoldReinvokeRefused is the hold's gate for the re-invocation family, run in
// dispatchReinvoke before a worker is registered (so nothing wakes the poll): the
// cycle the caller charged is refunded and the item owns a cooldown until the
// next probe.
func (e *Engine) authHoldReinvokeRefused(item gh.ProjectItem, itemRepo string, stage *stages.Stage, opts reinvokeOpts) bool {
	if !e.recordAuthHoldCooldown(item) {
		return false
	}
	e.logfThrottled("auth-hold-reinvoke:"+issueKey(item, e.defaultRepo()), item.Number, "claude-auth",
		"Claude authentication hold active; not starting %s re-invocation for stage %q until a probe succeeds\n", opts.tag, stage.Name)
	e.refundDidNotRunCycle(item, itemRepo, stage, opts.tag, didNotRunAuthHold, opts.cycle)
	return true
}
