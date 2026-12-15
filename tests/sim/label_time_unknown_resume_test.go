package sim

import (
	"testing"
	"time"

	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/tests/sim/simclaude"
)

// Sim twin of #2679 (ADR 2679) for the pause-resume anchor: when a truncated
// event history leaves the fabrik:paused time unknown, the engine falls back to
// its own record of when it applied the pause, so a comment that predates that
// time cannot lift the pause. The sim models only the consequence (the read
// fails with gh.ErrLabelTimeUnknown). The recorded pause time is set far in the
// future so the human comment that wakes admission provably predates it.
func pausedWithUnknownPauseTime(t *testing.T, env *Env) int {
	t.Helper()
	env.Claude.ForStageComments("Specify", simclaude.CommentReviewCompleted())
	num := FileIssue(t, env, "pause anchor, label time unknown", "body", "Specify")
	for _, l := range []string{"fabrik:paused", "fabrik:awaiting-input"} {
		if err := env.Sim.Sim().AddLabelToIssue(env.Owner, env.Repo, num, l); err != nil {
			t.Fatalf("AddLabelToIssue(%s): %v", l, err)
		}
	}
	env.Sim.Sim().SeedLabelTimeUnknown(env.OwnerRepo, num, "fabrik:paused")
	if err := env.Sim.Sim().Err(); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	RunPolls(t, env, 2) // the paused item is cached; a later comment is what wakes admission
	env.Engine.ApplyStoreMutationForTest(itemstate.LabelAppliedAtRecorded{
		Repo: env.OwnerRepo, Number: num, Label: "fabrik:paused", At: time.Now().AddDate(10, 0, 0),
	})
	env.Clock.Advance(time.Minute)
	env.Sim.Sim().SeedComment(env.OwnerRepo, num, "a-human-operator", "a comment that predates the recorded pause")
	if err := env.Sim.Sim().Err(); err != nil {
		t.Fatalf("SeedComment: %v", err)
	}
	return num
}

func TestPauseHolds_WhenPauseTimeUnknownAndRecorded(t *testing.T) {
	t.Parallel()
	env := NewEnv(t, EnvOptions{Stages: smokeStages()})
	num := pausedWithUnknownPauseTime(t, env)
	RunPolls(t, env, 8)
	if labels := IssueLabels(t, env, num); !hasLabel(labels, "fabrik:paused") || !hasLabel(labels, "fabrik:awaiting-input") {
		t.Fatalf("pause lifted by a comment that predates the recorded pause time; labels=%v", labels)
	}
	if got := env.Claude.CommentCallCount("Specify"); got != 0 {
		t.Errorf("CommentCallCount(Specify) = %d, want 0 while the pause holds", got)
	}
}

func TestPauseHolds_UnknownPauseTimeNeutralisedResumes(t *testing.T) {
	t.Parallel()
	env := NewEnv(t, EnvOptions{Stages: smokeStages()})
	env.Engine.SetUnknownPauseFallbackDisabledForTest(true)
	num := pausedWithUnknownPauseTime(t, env)
	WaitForLabelAbsent(t, env, num, "fabrik:awaiting-input", 80) // the pre-#2679 outcome (non-vacuity)
}
