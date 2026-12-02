package sim

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/handarbeit/fabrik/engine"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/channelevents"
	"github.com/handarbeit/fabrik/internal/claudeerr"
	"github.com/handarbeit/fabrik/internal/localapi"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tests/sim/simclaude"
	"github.com/handarbeit/fabrik/warnings"
)

// Sim twin of #2642 (ADR 2642): an expired Claude login ends every worker
// invocation with authentication_failed. Before the fix that was a transient
// api_error — uncharged and retried on a cooldown with no bound — so two items
// looped for ~13 hours (#2632) while fabrik_situation said nothing needed anyone.
// Now the first failure holds Claude dispatch account-wide, tells the operator
// which profile to renew, and lifts by a probe or the operator's clear label.
//
// Not parallel: it redirects the process-wide warnings file to read the panel
// entry back (see forge_hold_test.go).

const claudeAuthPanelKey = "claude_auth:account"

func authHoldEnv(t *testing.T, neutralised bool) *Env {
	t.Helper()
	warnings.WarningsPathOverride = filepath.Join(t.TempDir(), "warnings.json")
	t.Cleanup(func() { warnings.WarningsPathOverride = "" })
	env := NewEnv(t, EnvOptions{
		Stages:    failureShapeStages(),
		StartTime: time.Now(),
		ConfigureCfg: func(cfg *engine.Config) {
			cfg.RetryBackoff = time.Millisecond // the loop must not be hidden by the dispatch cooldown
		},
	})
	env.Engine.SetClaudeAuthProbeIntervalForTest(time.Hour)
	env.Engine.SetClaudeAuthHoldDisabledForTest(neutralised)
	return env
}

// authScript fails authentication while *broken is set, then runs the default stage.
func authScript(broken *atomic.Bool) simclaude.Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		if broken.Load() {
			return simclaude.AuthFailedExit()(ctx, stage, issue, newComments, resume, workDir, opts)
		}
		return simclaude.DefaultScript(ctx, stage, issue, newComments, resume, workDir, opts)
	}
}

func authPanelHas(t *testing.T) (warnings.Entry, bool) {
	t.Helper()
	es, err := warnings.Load()
	if err != nil {
		t.Fatalf("warnings.Load: %v", err)
	}
	for _, e := range es {
		if e.Key == claudeAuthPanelKey {
			return e, true
		}
	}
	return warnings.Entry{}, false
}

func assertNoFailureState(t *testing.T, env *Env, nums ...int) {
	t.Helper()
	for _, n := range nums {
		for _, l := range IssueLabels(t, env, n) {
			switch l {
			case "stage:Specify:failed", "fabrik:paused", "fabrik:awaiting-input", "fabrik:claude-limit":
				t.Errorf("issue #%d carries %q: an authentication failure must not fail, pause or usage-label an item", n, l)
			}
		}
	}
}

// runAuthLoop lets two ready items meet a broken login and returns the number of
// worker invocations started across a long run of polls whose total clock advance
// stays inside the probe interval.
func runAuthLoop(t *testing.T, neutralised bool) (calls int, env *Env, nums [2]int) {
	t.Helper()
	env = authHoldEnv(t, neutralised)
	var broken atomic.Bool
	broken.Store(true)
	env.Claude.ForStage("Specify", authScript(&broken))
	nums[0] = FileIssue(t, env, "auth one", "body", "Specify")
	nums[1] = FileIssue(t, env, "auth two", "body", "Specify")

	for i := 0; i < 30; i++ {
		RunPoll(t, env)
	}
	return env.Claude.StageCallCount("Specify"), env, nums
}

// Acceptance: dispatch is suspended account-wide after the first failure — only
// the invocations already in flight reach Claude — and nothing is charged, paused
// or labelled failed.
func TestClaudeAuthHold_Sim_SuspendsDispatchAccountWide(t *testing.T) {
	calls, env, nums := runAuthLoop(t, false)
	if calls < 1 || calls > 2 {
		t.Fatalf("%d invocations over 30 polls, want 1-2 (the ones that discovered the failure)\n\n%s", calls, diagnostics(env))
	}
	if !env.Engine.ClaudeAuthHeldForTest() {
		t.Fatal("the hold is not active")
	}
	assertNoFailureState(t, env, nums[0], nums[1])
}

// Non-vacuity: with the classification's hold neutralised the same scenario is the
// original loop — the failure is retried on cooldown again and again.
func TestClaudeAuthHold_Sim_NeutralisedReproducesTheLoop(t *testing.T) {
	calls, env, _ := runAuthLoop(t, true)
	if calls < 5 {
		t.Fatalf("neutralised: %d invocations over 30 polls; the scenario no longer reproduces the #2632 loop\n\n%s", calls, diagnostics(env))
	}
}

// R3: the panel, fabrik_health and fabrik_situation all say so, and the entry names
// the worker profile and the fix.
func TestClaudeAuthHold_Sim_OperatorSurfaces(t *testing.T) {
	_, env, _ := runAuthLoop(t, false)

	entry, ok := authPanelHas(t)
	if !ok {
		t.Fatal("no claude_auth warnings-panel entry")
	}
	for _, want := range []string{"claude auth login", "claude setup-token", "CLAUDE_CODE_OAUTH_TOKEN", "default profile"} {
		if !strings.Contains(entry.Detail, want) {
			t.Errorf("panel detail lacks %q:\n%s", want, entry.Detail)
		}
	}

	h, err := env.Engine.LocalAPIBackend().Health(localapi.HealthParams{})
	if err != nil || h.ClaudeAuthHold == nil || !h.ClaudeAuthHold.Held || !h.ClaudeAuthHold.NextProbeAt.Valid {
		t.Fatalf("fabrik_health does not report the hold: %+v (err %v)", h.ClaudeAuthHold, err)
	}

	be, ok := env.Engine.LocalAPIBackend().(localapi.SituationBackend)
	if !ok {
		t.Fatal("no situation backend")
	}
	res, err := be.Situation(localapi.SituationParams{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range res.View.Anomalies.Entries {
		found = found || a.Kind == localapi.AnomalyClaudeAuthFailed
	}
	if !found || res.View.NothingNeedsYou {
		t.Fatalf("situation: anomalies=%+v nothing_needs_you=%v", res.View.Anomalies.Entries, res.View.NothingNeedsYou)
	}
}

// R4: a failed probe keeps the hold and costs exactly one invocation; once auth is
// restored the next probe lifts it, the panel entry resolves and the items run.
func TestClaudeAuthHold_Sim_ProbeLiftsTheHold(t *testing.T) {
	env := authHoldEnv(t, false)
	var broken atomic.Bool
	broken.Store(true)
	env.Claude.ForStage("Specify", authScript(&broken))
	n1 := FileIssue(t, env, "auth one", "body", "Specify")
	n2 := FileIssue(t, env, "auth two", "body", "Specify")
	AdvanceUntil(t, env, func(env *Env) bool { return env.Engine.ClaudeAuthHeldForTest() }, 40)
	base := env.Claude.StageCallCount("Specify")

	// A probe falls due: exactly one invocation, which fails again — the hold stands.
	env.Clock.Advance(61 * time.Minute)
	RunPoll(t, env)
	if got := env.Claude.StageCallCount("Specify"); got != base+1 {
		t.Fatalf("probe made %d invocations, want exactly 1\n\n%s", got-base, diagnostics(env))
	}
	if !env.Engine.ClaudeAuthHeldForTest() {
		t.Fatal("a failed probe lifted the hold")
	}
	RunPoll(t, env)
	if got := env.Claude.StageCallCount("Specify"); got != base+1 {
		t.Fatalf("an invocation started right after a failed probe (%d total)", got)
	}

	// Auth is restored; the next probe authenticates and everything resumes.
	broken.Store(false)
	env.Clock.Advance(61 * time.Minute)
	WaitForIssueLabel(t, env, n1, "stage:Specify:complete", 60)
	WaitForIssueLabel(t, env, n2, "stage:Specify:complete", 60)
	if env.Engine.ClaudeAuthHeldForTest() {
		t.Fatal("hold still active after a successful probe")
	}
	if _, ok := authPanelHas(t); ok {
		t.Error("the panel entry was not resolved")
	}
	assertNoFailureState(t, env, n1, n2)
}

// R4 override: the operator's clear label lifts the hold without waiting for a probe.
func TestClaudeAuthHold_Sim_ClearLabelLiftsTheHold(t *testing.T) {
	env := authHoldEnv(t, false)
	var broken atomic.Bool
	broken.Store(true)
	env.Claude.ForStage("Specify", authScript(&broken))
	num := FileIssue(t, env, "auth one", "body", "Specify")
	AdvanceUntil(t, env, func(env *Env) bool { return env.Engine.ClaudeAuthHeldForTest() }, 40)

	broken.Store(false)
	if err := env.Sim.AddLabelToIssue(env.Owner, env.Repo, num, "fabrik:clear-claude-limit"); err != nil {
		t.Fatal(err)
	}
	AdvanceUntil(t, env, func(env *Env) bool { return !env.Engine.ClaudeAuthHeldForTest() }, 10)
	WaitForIssueLabel(t, env, num, "stage:Specify:complete", 60)
	if _, ok := authPanelHas(t); ok {
		t.Error("the panel entry was not resolved by the clear")
	}
}

// R3: one account-wide channel event per episode, however many invocations failed,
// and one when it lifts.
func TestClaudeAuthHold_Sim_OneChannelEventPerEpisode(t *testing.T) {
	env := authHoldEnv(t, false)
	_, sink := startPipelineChannel(t, env)
	var broken atomic.Bool
	broken.Store(true)
	env.Claude.ForStage("Specify", authScript(&broken))
	FileIssue(t, env, "auth one", "body", "Specify")
	FileIssue(t, env, "auth two", "body", "Specify")
	for i := 0; i < 20; i++ {
		RunPoll(t, env)
	}
	got := waitForEvents(t, sink, channelevents.ClaudeAuthFailed, 1)
	if got[0].Issue != 0 {
		t.Errorf("the event must be account-wide, got issue %d", got[0].Issue)
	}

	broken.Store(false)
	env.Clock.Advance(61 * time.Minute)
	AdvanceUntil(t, env, func(env *Env) bool { return !env.Engine.ClaudeAuthHeldForTest() }, 60)
	waitForEvents(t, sink, channelevents.ClaudeAuthRestored, 1)
	if n := len(sink.ofType(channelevents.ClaudeAuthFailed, 0)); n != 1 {
		t.Fatalf("claude-auth-failed events = %d, want 1", n)
	}
}

// R5: a transient 5xx api_error keeps today's behaviour (retried, no hold), and a
// 429 is the usage-limit hold, not the authentication hold.
func TestClaudeAuthHold_Sim_OtherFailuresAreUnchanged(t *testing.T) {
	env := authHoldEnv(t, false)
	env.Claude.ForStage("Specify", simclaude.APIErrorExit(), simclaude.DefaultScript)
	num := FileIssue(t, env, "5xx", "body", "Specify")
	WaitForIssueLabel(t, env, num, "stage:Specify:complete", retryCooldownPolls)
	if env.Engine.ClaudeAuthHeldForTest() {
		t.Error("a transient api_error entered the authentication hold")
	}
	if got := env.Claude.StageCallCount("Specify"); got < 2 {
		t.Errorf("api_error was not retried (%d invocation(s))", got)
	}

	env2 := authHoldEnv(t, false)
	env2.Claude.ForStage("Specify", func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		return "", false, engine.TokenUsage{}, &claudeerr.UsageLimitError{Message: "x", ResetAt: env2.Clock.Now().Add(time.Hour)}
	})
	FileIssue(t, env2, "429", "body", "Specify")
	AdvanceUntil(t, env2, func(env *Env) bool { return env.Claude.StageCallCount("Specify") >= 1 }, 40)
	if env2.Engine.ClaudeAuthHeldForTest() {
		t.Error("a usage limit entered the authentication hold")
	}
}

// The comment-review and reinvoke family honours the hold as well: a review
// reinvoke that cannot authenticate starts the hold, no further pass reaches Claude
// while it stands, no review cycle stays charged, and once the probe authenticates
// the still-unaddressed review is addressed.
func TestClaudeAuthHold_Sim_ReviewReinvokeHonoursTheHold(t *testing.T) {
	warnings.WarningsPathOverride = filepath.Join(t.TempDir(), "warnings.json")
	t.Cleanup(func() { warnings.WarningsPathOverride = "" })
	env := reinvokeCycleCountersEnv(t, 5, 20)
	env.Engine.SetClaudeAuthProbeIntervalForTest(time.Hour)

	var broken atomic.Bool
	broken.Store(true)
	env.Claude.ForStageComments("Review", func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		if broken.Load() {
			return "", false, engine.TokenUsage{}, &claudeerr.AuthFailedError{Message: "result error=authentication_failed"}
		}
		return simclaude.NoOpCommentReview()(ctx, stage, issue, comments, workDir, opts)
	})

	issueNum, prNum := seedReviewGateItem(t, env, "Review", "2642")
	preCreateWorktree(t, env, issueNum)
	seedActionableReview(t, env, prNum, "handarbeit-pruefer", "COMMENTED", "**File:** engine/foo.go\nmissing nil check (#2642).")

	AdvanceUntil(t, env, func(env *Env) bool { return env.Claude.CommentCallCount("Review") == 1 }, 20)
	if !env.Engine.ClaudeAuthHeldForTest() {
		t.Fatal("the hold did not start")
	}
	for i := 0; i < 20; i++ {
		RunPoll(t, env)
	}
	if got := env.Claude.CommentCallCount("Review"); got != 1 {
		t.Fatalf("%d review passes while the hold stands, want 1\n\n%s", got, diagnostics(env))
	}
	assertNoFailureState(t, env, issueNum)

	broken.Store(false)
	env.Clock.Advance(61 * time.Minute)
	ran := false
	for i := 0; i < 20 && !ran; i++ {
		RunPoll(t, env)
		ran = env.Claude.CommentCallCount("Review") > 1
	}
	if !ran || env.Engine.ClaudeAuthHeldForTest() {
		t.Fatalf("the review was not addressed after the probe (ran=%v held=%v)\n\n%s", ran, env.Engine.ClaudeAuthHeldForTest(), diagnostics(env))
	}
}
