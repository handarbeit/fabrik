package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/claudeprofile"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/warnings"
)

func authTestEngine(t *testing.T) (*Engine, *fakeClock) {
	t.Helper()
	eng := testEngine(t, &mockGitHubClient{}, &mockClaudeInvoker{})
	clk := &fakeClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	eng.SetClock(clk)
	eng.SetClaudeAuthProbeIntervalForTest(5 * time.Minute)
	t.Cleanup(func() { _ = warnings.Resolve(claudeAuthWarningType + ":" + claudeAuthWarningSubject) })
	return eng, clk
}

func authFail() error { return &claudeAuthFailedError{Message: "result error=authentication_failed"} }

func authWarningEntry(t *testing.T) (warnings.Entry, bool) {
	t.Helper()
	entries, err := warnings.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range entries {
		if en.Key == claudeAuthWarningType+":"+claudeAuthWarningSubject {
			return en, true
		}
	}
	return warnings.Entry{}, false
}

func TestAuthHold_ActivateGatesAndProbeClaim(t *testing.T) {
	eng, clk := authTestEngine(t)

	if admit, probe := eng.claudeAuthGate(clk.Now()); !admit || probe {
		t.Fatalf("no hold: admit=%v probe=%v", admit, probe)
	}
	eng.observeAuthOutcome(1, authFail(), false)
	if !eng.ClaudeAuthHeldForTest() {
		t.Fatal("hold not active")
	}
	if admit, _ := eng.claudeAuthGate(clk.Now()); admit {
		t.Error("gate admitted while held and no probe due")
	}
	until, blocked := eng.claudeAuthDispatchBlocked(clk.Now())
	if !blocked || !until.Equal(clk.Now().Add(5*time.Minute)) {
		t.Errorf("pre-lock gate: blocked=%v until=%v", blocked, until)
	}

	clk.t = clk.t.Add(5 * time.Minute)
	if _, blocked := eng.claudeAuthDispatchBlocked(clk.Now()); blocked {
		t.Error("pre-lock gate must admit once a probe is due")
	}
	admit, probe := eng.claudeAuthGate(clk.Now())
	if !admit || !probe {
		t.Fatalf("probe not claimed: admit=%v probe=%v", admit, probe)
	}
	// Exclusive: a second claimer is refused while the probe is in flight.
	if admit, _ := eng.claudeAuthGate(clk.Now()); admit {
		t.Error("second probe admitted")
	}
	if _, blocked := eng.claudeAuthDispatchBlocked(clk.Now()); !blocked {
		t.Error("pre-lock gate must block while the probe is out")
	}
}

func TestAuthHold_ProbeOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name     string
		err      error
		wantHeld bool
	}{
		{"success lifts", nil, false},
		{"turn limit lifts (reached the model)", &claudeTurnLimitError{}, false},
		{"usage limit lifts (authenticated)", &claudeUsageLimitError{Message: "x"}, false},
		{"auth again keeps", authFail(), true},
		{"transient api_error keeps (inconclusive)", &claudeAPIErrorExit{TerminalReason: "api_error"}, true},
		{"generic error keeps", errors.New("boom"), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eng, clk := authTestEngine(t)
			eng.observeAuthOutcome(1, authFail(), false)
			clk.t = clk.t.Add(6 * time.Minute)
			_, probe := eng.claudeAuthGate(clk.Now())
			if !probe {
				t.Fatal("probe not claimed")
			}
			eng.observeAuthOutcome(1, tt.err, true)
			if got := eng.ClaudeAuthHeldForTest(); got != tt.wantHeld {
				t.Fatalf("held = %v, want %v", got, tt.wantHeld)
			}
			if tt.wantHeld {
				// The probe slot is free again, one full interval away.
				until, blocked := eng.claudeAuthDispatchBlocked(clk.Now())
				if !blocked || !until.Equal(clk.Now().Add(5*time.Minute)) {
					t.Errorf("next probe: blocked=%v until=%v", blocked, until)
				}
			} else if _, ok := authWarningEntry(t); ok {
				t.Error("panel entry not resolved on lift")
			}
		})
	}
}

// A success from a worker that was not the probe must not undo the hold.
func TestAuthHold_NonProbeSuccessDoesNotLift(t *testing.T) {
	eng, _ := authTestEngine(t)
	eng.observeAuthOutcome(1, authFail(), false)
	eng.observeAuthOutcome(2, nil, false)
	if !eng.ClaudeAuthHeldForTest() {
		t.Fatal("a non-probe success lifted the hold")
	}
}

// A refusal by the hold's own gate never re-activates or extends it.
func TestAuthHold_HeldRefusalIsInert(t *testing.T) {
	eng, clk := authTestEngine(t)
	eng.observeAuthOutcome(1, authFail(), false)
	info, _ := eng.claudeAuthHeldInfo()
	clk.t = clk.t.Add(time.Minute)
	eng.observeAuthOutcome(2, authHeldRefusal(), false)
	if got, _ := eng.claudeAuthHeldInfo(); !got.NextProbeAt.Equal(info.NextProbeAt) {
		t.Errorf("nextProbeAt moved: %v -> %v", info.NextProbeAt, got.NextProbeAt)
	}
	// A refused probe claim is released without delaying the next attempt.
	clk.t = clk.t.Add(10 * time.Minute)
	if _, probe := eng.claudeAuthGate(clk.Now()); !probe {
		t.Fatal("probe not claimed")
	}
	eng.observeAuthOutcome(3, authHeldRefusal(), true)
	if _, probe := eng.claudeAuthGate(clk.Now()); !probe {
		t.Error("released probe could not be re-claimed")
	}
}

func TestAuthHold_StaleProbeClaimIsReclaimable(t *testing.T) {
	eng, clk := authTestEngine(t)
	eng.observeAuthOutcome(1, authFail(), false)
	clk.t = clk.t.Add(6 * time.Minute)
	if _, probe := eng.claudeAuthGate(clk.Now()); !probe {
		t.Fatal("probe not claimed")
	}
	clk.t = clk.t.Add(claudeAuthProbeStaleAfter + time.Second)
	if _, probe := eng.claudeAuthGate(clk.Now()); !probe {
		t.Error("a leaked probe claim was never reclaimable")
	}
}

func TestAuthHold_ClearAndDisabledSeam(t *testing.T) {
	eng, clk := authTestEngine(t)
	eng.observeAuthOutcome(1, authFail(), false)
	if !eng.clearClaudeAuthHold("operator") {
		t.Fatal("clear reported no hold")
	}
	if eng.clearClaudeAuthHold("again") {
		t.Error("second clear reported a hold")
	}
	if admit, _ := eng.claudeAuthGate(clk.Now()); !admit {
		t.Error("gate refused after clear")
	}

	eng.SetClaudeAuthHoldDisabledForTest(true)
	eng.observeAuthOutcome(1, authFail(), false)
	if eng.ClaudeAuthHeldForTest() {
		t.Error("disabled seam still activated the hold")
	}
}

func TestAuthHold_WarningNamesProfileAndFix(t *testing.T) {
	t.Cleanup(claudeprofile.Reset)
	claudeprofile.Set(claudeprofile.Resolution{
		Dir: "/home/u/.claude-worker", Winner: claudeprofile.LayerDotenv,
		Sources: []claudeprofile.Source{{Layer: claudeprofile.LayerDotenv, Name: ".env FABRIK_CLAUDE_CONFIG_DIR", Dir: "/home/u/.claude-worker"}},
	})
	eng, _ := authTestEngine(t)
	eng.observeAuthOutcome(1, authFail(), false)
	en, ok := authWarningEntry(t)
	if !ok {
		t.Fatal("no panel entry")
	}
	for _, want := range []string{
		"/home/u/.claude-worker", ".env FABRIK_CLAUDE_CONFIG_DIR",
		"CLAUDE_CONFIG_DIR=/home/u/.claude-worker claude auth login",
		"claude setup-token", "CLAUDE_CODE_OAUTH_TOKEN", "FABRIK_ANTHROPIC_ENV_PASSTHROUGH",
	} {
		if !strings.Contains(en.Detail, want) {
			t.Errorf("detail lacks %q:\n%s", want, en.Detail)
		}
	}
}

func TestAuthHold_WarningDefaultProfile(t *testing.T) {
	detail, fp, _ := claudeAuthWarning(claudeprofile.Resolution{})
	if !strings.Contains(detail, "default profile") || !strings.Contains(detail, "`claude auth login`") {
		t.Errorf("detail = %s", detail)
	}
	if strings.Contains(detail, "CLAUDE_CONFIG_DIR=") {
		t.Errorf("default profile must not name a CLAUDE_CONFIG_DIR: %s", detail)
	}
	if fp != "claude-auth:default" {
		t.Errorf("fingerprint = %q", fp)
	}
}

func TestAuthHold_ConcurrentActivateClear(t *testing.T) {
	eng, _ := authTestEngine(t)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				eng.observeAuthOutcome(i, authFail(), false)
			case 1:
				eng.claudeAuthGate(eng.now())
			case 2:
				eng.claudeAuthDispatchBlocked(eng.now())
			default:
				eng.clearClaudeAuthHold("race")
			}
		}(i)
	}
	wg.Wait()
}

// A probe that fails authentication after the operator cleared the hold while it
// was in flight must re-establish the hold rather than being dropped.
func TestAuthHold_ProbeAuthFailureAfterClearReestablishes(t *testing.T) {
	eng, clk := authTestEngine(t)
	eng.observeAuthOutcome(1, authFail(), false)
	clk.t = clk.t.Add(5 * time.Minute)
	if admit, probe := eng.claudeAuthGate(clk.Now()); !admit || !probe {
		t.Fatalf("probe not claimed: admit=%v probe=%v", admit, probe)
	}
	if !eng.clearClaudeAuthHold("operator") {
		t.Fatal("clear reported no hold")
	}
	eng.observeAuthOutcome(1, authFail(), true)
	if !eng.ClaudeAuthHeldForTest() {
		t.Fatal("hold not re-established by the failing probe")
	}
	if _, ok := authWarningEntry(t); !ok {
		t.Error("warnings-panel entry missing after re-establishing the hold")
	}
}

// Review follow-up (ADR 2642): a probe-due poll whose first candidate cannot get a
// worker slot admits nothing, so it must neither claim the probe nor cool the
// remaining candidates for a probe interval.
func TestAuthHold_SlotDeferredProbeCandidateDoesNotCoolTheRest(t *testing.T) {
	client := &mockGitHubClient{}
	eng, start := cooldownAdmissionEngine(t, client)
	eng.SetClaudeAuthProbeIntervalForTest(5 * time.Minute)
	t.Cleanup(func() { _ = warnings.Resolve(claudeAuthWarningType + ":" + claudeAuthWarningSubject) })

	eng.observeAuthOutcome(1, authFail(), false)
	eng.SetClock(stubClock{t: start.Add(6 * time.Minute)}) // a probe is due

	items := []gh.ProjectItem{
		{Number: 91, Title: "A", Status: "Research"},
		{Number: 92, Title: "B", Status: "Research"},
	}
	for _, it := range items {
		eng.store.Apply(itemstate.ItemDeepFetched{Repo: cooldownTestRepo, Number: it.Number, FreshState: it})
	}
	for len(eng.sem) < cap(eng.sem) { // every worker slot busy
		eng.sem <- struct{}{}
	}

	n, deferred := eng.dispatchCandidates(context.Background(), cooldownAdmissionBoard(items[0]), items)
	if n != 0 || len(deferred) != 2 {
		t.Fatalf("dispatched=%d deferred=%v, want 0 dispatched and both slot-deferred", n, deferred)
	}
	for _, it := range items {
		snap, _ := eng.store.Get(cooldownTestRepo, it.Number)
		if got := snap.CooldownAt("retry-backoff"); !got.IsZero() {
			t.Errorf("#%d cooled until %v although no probe candidate held a slot", it.Number, got)
		}
	}
	if _, probe := eng.claudeAuthGate(eng.now()); !probe {
		t.Error("the probe must still be claimable after a slot-deferred poll")
	}
}

// Review follow-up (ADR 2642): the episode counter restarts at 1 in every process
// while the hub persists dedup keys across restarts, so the key must also carry the
// hold's start time or a later process's first episode would be dropped.
func TestAuthHold_ChannelDedupKeyIsUniqueAcrossProcesses(t *testing.T) {
	first := claudeAuthInfo{Episode: 1, Since: time.Date(2026, 12, 1, 12, 0, 0, 1, time.UTC), NextProbeAt: time.Now()}
	afterRestart := claudeAuthInfo{Episode: 1, Since: first.Since.Add(36 * time.Hour), NextProbeAt: time.Now()}

	a := claudeAuthFailedEvent(first, first.Since, false).DedupKey
	b := claudeAuthFailedEvent(afterRestart, afterRestart.Since, false).DedupKey
	if a == "" || a == b {
		t.Errorf("claude-auth-failed keys must differ across processes: %q vs %q", a, b)
	}
	if ra, rb := claudeAuthDedupKey("claude-auth-restored", 1, first.Since), claudeAuthDedupKey("claude-auth-restored", 1, afterRestart.Since); ra == rb {
		t.Errorf("claude-auth-restored keys must differ across processes: %q", ra)
	}
	if claudeAuthFailedEvent(first, first.Since, false).DedupKey != a {
		t.Error("the key must be stable for one episode")
	}
}
