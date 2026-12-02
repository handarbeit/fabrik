package engine

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/claudeprofile"
	"github.com/handarbeit/fabrik/warnings"
)

// The Claude authentication hold (#2642, ADR 2642): an expired, revoked or
// missing worker login is account-wide and only an operator can fix it, so it
// suspends worker dispatch the way the usage-limit hold does — but with no
// deadline. It lifts by a half-open probe (one real invocation admitted at the
// innermost gate once the probe time passes; its outcome decides) or by the
// operator's fabrik:clear-claude-limit / fabrik_clear_claude_limit. In memory
// only: after a restart the first failing invocation re-establishes it.

// claudeAuthWarningType / claudeAuthWarningSubject key the one warnings-panel
// entry (claude_auth:account).
const (
	claudeAuthWarningType    = "claude_auth"
	claudeAuthWarningSubject = "account"
)

// defaultClaudeAuthProbeInterval is the gap between probes when none is configured.
const defaultClaudeAuthProbeInterval = 5 * time.Minute

// claudeAuthProbeStaleAfter bounds a claimed probe that never reported (a leaked
// claim): after this long another probe may be claimed.
const claudeAuthProbeStaleAfter = 30 * time.Minute

// claudeAuthState is the hold. All fields are guarded by mu.
type claudeAuthState struct {
	mu             sync.Mutex
	held           bool
	since          time.Time
	nextProbeAt    time.Time
	probeInFlight  bool
	probeStartedAt time.Time
	profile        string // the description the panel entry named, snapshotted at activation
	episode        int
	cooled         map[string]struct{} // items given a hold cooldown; re-admitted on lift
	disabled       atomic.Bool
	interval       atomic.Int64 // nanoseconds; 0 = default
}

// claudeAuthInfo is a read-only view of the hold.
type claudeAuthInfo struct {
	Since       time.Time
	NextProbeAt time.Time
	Episode     int
}

func (e *Engine) claudeAuthProbeInterval() time.Duration {
	if d := time.Duration(e.claudeAuth.interval.Load()); d > 0 {
		return d
	}
	if e.cfg.ClaudeAuthProbeInterval > 0 {
		return e.cfg.ClaudeAuthProbeInterval
	}
	return defaultClaudeAuthProbeInterval
}

// claudeAuthProbeIntervalValue is the configured probe interval (for callers outside this file).
func (e *Engine) claudeAuthProbeIntervalValue() time.Duration { return e.claudeAuthProbeInterval() }

// claudeAuthHeldInfo reports whether the hold stands, read-only.
func (e *Engine) claudeAuthHeldInfo() (claudeAuthInfo, bool) {
	s := &e.claudeAuth
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held {
		return claudeAuthInfo{}, false
	}
	return claudeAuthInfo{Since: s.since, NextProbeAt: s.nextProbeAt, Episode: s.episode}, true
}

// claudeAuthDispatchBlocked is the read-only pre-lock gate: while the hold
// stands and no probe is due, nothing is started and the caller records an
// admission cooldown until nextProbeAt (ADR-2407's rule). It never claims the
// probe — only the innermost gate does, so a skipped dispatch cannot leak it.
func (e *Engine) claudeAuthDispatchBlocked(now time.Time) (until time.Time, blocked bool) {
	if e.claudeAuth.disabled.Load() {
		return time.Time{}, false
	}
	s := &e.claudeAuth
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held {
		return time.Time{}, false
	}
	if s.probeDueLocked(now) {
		return time.Time{}, false
	}
	next := s.nextProbeAt
	if s.probeInFlight {
		// A probe is out; wake again once its stale bound or the next interval passes.
		if alt := s.probeStartedAt.Add(claudeAuthProbeStaleAfter); alt.After(next) {
			next = alt
		}
	}
	return next, true
}

// probeDueLocked reports whether a probe may be claimed at now. Caller holds mu.
func (s *claudeAuthState) probeDueLocked(now time.Time) bool {
	if now.Before(s.nextProbeAt) {
		return false
	}
	if s.probeInFlight && now.Sub(s.probeStartedAt) < claudeAuthProbeStaleAfter {
		return false
	}
	return true
}

// claudeAuthGate is the innermost gate, called immediately before a Claude
// invocation starts. admit is false while the hold stands and no probe is due;
// probe is true when this invocation is the claimed probe, in which case the
// caller MUST report its outcome through observeAuthOutcome (or release the claim
// with releaseClaudeAuthProbe).
func (e *Engine) claudeAuthGate(now time.Time) (admit, probe bool) {
	if e.claudeAuth.disabled.Load() {
		return true, false
	}
	s := &e.claudeAuth
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held {
		return true, false
	}
	if !s.probeDueLocked(now) {
		return false, false
	}
	s.probeInFlight = true
	s.probeStartedAt = now
	return true, true
}

// releaseClaudeAuthProbe gives back a claimed probe that never reached Claude.
// The next attempt is not delayed.
func (e *Engine) releaseClaudeAuthProbe() {
	s := &e.claudeAuth
	s.mu.Lock()
	s.probeInFlight = false
	s.mu.Unlock()
}

// authHeldRefusal is the error a refused inner gate returns. Held=true, so it
// never re-activates or extends the hold.
func authHeldRefusal() error {
	return &claudeAuthFailedError{Message: "account-wide Claude authentication hold active", Held: true}
}

// errAuthHeldNotAttempted is returned by the merge-train conflict-resolution gate;
// trainCancelled reads it as an uncharged "not attempted".
var errAuthHeldNotAttempted = errors.New("claude authentication hold active; conflict resolution not attempted")

// observeAuthOutcome is the single place the hold is activated, re-asserted,
// lifted or released. issue is for logging; probe says this invocation was the
// claimed probe. A non-probe success never lifts the hold — a worker that began
// before the hold must not undo it.
func (e *Engine) observeAuthOutcome(issue int, err error, probe bool) {
	if e.claudeAuth.disabled.Load() {
		return
	}
	var authErr *claudeAuthFailedError
	switch {
	case errors.As(err, &authErr):
		if authErr.Held {
			if probe {
				e.releaseClaudeAuthProbe()
			}
			return
		}
		if probe {
			e.reassertClaudeAuthHold(issue, authErr)
			return
		}
		e.activateClaudeAuthHold(issue, authErr)
	case probe && authReachedClaude(err):
		e.clearClaudeAuthHold(fmt.Sprintf("probe invocation for #%d authenticated", issue))
	case probe:
		e.deferClaudeAuthProbe(issue, err)
	}
}

// authReachedClaude reports whether an invocation outcome proves the login works:
// it ran, hit its turn cap, hit the usage limit (authenticated, then refused) or
// had a tool denied. Anything else — transport trouble, a 5xx, a kill — proves
// nothing and must not lift the hold.
func authReachedClaude(err error) bool {
	if err == nil {
		return true
	}
	var turn *claudeTurnLimitError
	var limit *claudeUsageLimitError
	var denied *claudeToolsDeniedError
	return errors.As(err, &turn) || errors.As(err, &limit) || errors.As(err, &denied)
}

// activateClaudeAuthHold starts the hold (idempotent while held).
func (e *Engine) activateClaudeAuthHold(issue int, authErr *claudeAuthFailedError) {
	now := e.now()
	s := &e.claudeAuth
	s.mu.Lock()
	if s.held {
		s.mu.Unlock()
		return
	}
	s.held = true
	s.since = now
	s.nextProbeAt = now.Add(e.claudeAuthProbeInterval())
	s.probeInFlight = false
	s.episode++
	detail, fp, title := claudeAuthWarning(claudeprofile.Current())
	s.profile = detail
	next := s.nextProbeAt
	s.mu.Unlock()

	e.logf(issue, "claude-auth", "Claude authentication failed (%s); holding Claude dispatch account-wide — next probe at %s\n", authErr.Message, next.Format(time.RFC3339))
	if err := warnings.Report(e.warnWriter("claude-auth"), warnings.Condition{
		Type:        claudeAuthWarningType,
		Subject:     claudeAuthWarningSubject,
		Level:       warnings.LevelWarning,
		Title:       title,
		Detail:      detail,
		Fingerprint: fp,
		LogLine:     title + " — " + oneLine(detail),
	}); err != nil {
		e.logf(issue, "warn", "recording the %s warnings-panel entry failed: %v\n", claudeAuthWarningType, err)
	}
	e.channelNudge() // observation only (#1968): re-check account-wide state
}

// reassertClaudeAuthHold records that a probe failed authentication again: the hold
// stands and the next probe is a full interval away.
func (e *Engine) reassertClaudeAuthHold(issue int, authErr *claudeAuthFailedError) {
	now := e.now()
	s := &e.claudeAuth
	s.mu.Lock()
	if !s.held {
		// The operator cleared the hold while this probe was in flight; the probe
		// proves the login is still unusable, so the hold is re-established.
		s.mu.Unlock()
		e.activateClaudeAuthHold(issue, authErr)
		return
	}
	s.probeInFlight = false
	s.nextProbeAt = now.Add(e.claudeAuthProbeInterval())
	next := s.nextProbeAt
	s.mu.Unlock()
	e.logf(issue, "claude-auth", "auth probe failed again (%s); hold stands — next probe at %s\n", authErr.Message, next.Format(time.RFC3339))
}

// deferClaudeAuthProbe records an inconclusive probe (not an auth failure, but it
// did not reach Claude either): the hold is not lifted.
func (e *Engine) deferClaudeAuthProbe(issue int, cause error) {
	now := e.now()
	s := &e.claudeAuth
	s.mu.Lock()
	s.probeInFlight = false
	s.nextProbeAt = now.Add(e.claudeAuthProbeInterval())
	next := s.nextProbeAt
	s.mu.Unlock()
	e.logf(issue, "claude-auth", "auth probe inconclusive (%v); hold stands — next probe at %s\n", cause, next.Format(time.RFC3339))
}

// clearClaudeAuthHold lifts the hold and resolves the panel entry. It reports
// whether a hold was active.
func (e *Engine) clearClaudeAuthHold(reason string) bool {
	s := &e.claudeAuth
	s.mu.Lock()
	was := s.held
	s.held = false
	s.probeInFlight = false
	s.since, s.nextProbeAt = time.Time{}, time.Time{}
	keys := make([]string, 0, len(s.cooled))
	for k := range s.cooled {
		keys = append(keys, k)
	}
	s.cooled = nil
	s.mu.Unlock()
	if !was {
		return false
	}
	// Admit everything the hold put on cooldown on the next poll (through cycleSet,
	// which bypasses cooldowns), so the lift costs no further wait (ADR 2642).
	e.requeueDeferredDispatch(keys)
	e.logf(0, "claude-auth", "lifting the Claude authentication hold: %s\n", reason)
	if err := warnings.Resolve(claudeAuthWarningType + ":" + claudeAuthWarningSubject); err != nil {
		e.logf(0, "warn", "resolving the %s warnings-panel entry failed: %v\n", claudeAuthWarningType, err)
	}
	e.channelNudge()
	return true
}

// claudeAuthWarning builds the panel entry for the resolved worker profile. The
// text comes from claudeprofile.Current(), never os.Getenv: the .env value is
// deliberately never exported (ADR-2293's provenance invariant). The
// fingerprint is the profile identity only, so it is stable across probes.
func claudeAuthWarning(res claudeprofile.Resolution) (detail, fingerprint, title string) {
	title = "Claude authentication failed"
	var profile, login, token string
	if res.Dir == "" {
		profile = "the default profile (no CLAUDE_CONFIG_DIR configured)"
		login = "claude auth login"
		token = "claude setup-token"
		fingerprint = "claude-auth:default"
	} else {
		src := string(res.Winner)
		if len(res.Sources) > 0 && res.Sources[0].Name != "" {
			src = res.Sources[0].Name
		}
		profile = fmt.Sprintf("%q (from %s)", res.Dir, src)
		login = fmt.Sprintf("CLAUDE_CONFIG_DIR=%s claude auth login", res.Dir)
		token = "claude setup-token"
		fingerprint = "claude-auth:" + res.Dir
	}
	detail = fmt.Sprintf("Worker invocations are failing with authentication_failed, so Fabrik has suspended all Claude dispatch until a login works. "+
		"Workers run under the Claude profile %s — renew THAT login, not the interactive default. Fix: run `%s`. "+
		"For an unattended daemon, run `%s` and give the daemon `CLAUDE_CODE_OAUTH_TOKEN`; Fabrik scrubs that variable from workers, "+
		"so it must also be listed in `FABRIK_ANTHROPIC_ENV_PASSTHROUGH`. Fabrik probes again on its own and resumes without a restart; "+
		"apply `fabrik:clear-claude-limit` to any open board item (or use `fabrik_clear_claude_limit`) to retry immediately.",
		profile, login, token)
	return detail, fingerprint, title
}

// oneLine collapses a message to one line for the log.
func oneLine(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == '\n' {
			r = ' '
		}
		out = append(out, r)
	}
	return string(out)
}

// SetClaudeAuthHoldDisabledForTest neutralises the auth hold for this engine:
// observeAuthOutcome does nothing and the gates admit everything, so an
// authentication failure is just another did-not-run exit that is retried on
// cooldown — the original #2632 loop. This is what makes the sim twin non-vacuous.
func (e *Engine) SetClaudeAuthHoldDisabledForTest(disabled bool) {
	e.claudeAuth.disabled.Store(disabled)
}

// SetClaudeAuthProbeIntervalForTest overrides the probe interval for this engine.
func (e *Engine) SetClaudeAuthProbeIntervalForTest(d time.Duration) {
	e.claudeAuth.interval.Store(int64(d))
}

// ClaudeAuthHeldForTest reports whether the hold stands.
func (e *Engine) ClaudeAuthHeldForTest() bool {
	_, held := e.claudeAuthHeldInfo()
	return held
}

// isAuthHeldRefusal reports whether err is the hold's own gate refusing a start:
// nothing was spawned.
func isAuthHeldRefusal(err error) bool {
	var a *claudeAuthFailedError
	return errors.As(err, &a) && a.Held
}

// authObservedErr is the outcome observeAuthOutcome judges: an invocation that
// completed the stage reached Claude whatever its exit status.
func authObservedErr(err error, completed bool) error {
	if completed {
		return nil
	}
	return err
}

// noteAuthHoldCooldown records an admission cooldown until `until` for an item the
// hold refused, and remembers it so the lift re-admits it at once.
func (e *Engine) noteAuthHoldCooldown(item gh.ProjectItem, until time.Time) {
	e.recordStageRetryCooldownUntil(item, until)
	s := &e.claudeAuth
	s.mu.Lock()
	if s.held {
		if s.cooled == nil {
			s.cooled = map[string]struct{}{}
		}
		if len(s.cooled) < 5000 {
			s.cooled[issueKey(item, e.defaultRepo())] = struct{}{}
		}
	}
	s.mu.Unlock()
}
