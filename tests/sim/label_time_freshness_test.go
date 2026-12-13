package sim

import (
	"testing"
	"time"

	"github.com/handarbeit/fabrik/tests/sim/simclaude"
)

// Sim twin of #2670 (ADR 2670): the label-time reads were made cheaper (a short
// page stops the read, unchanged pages are revalidated with a free 304), and no
// gate may act on an older answer than before. The sim sits above the HTTP
// layer, so this is the engine-level non-regression: a label event added
// between two polls is seen by the deciding gate (the pause anchor read by
// resumeAuthorised, ADR 1813) on the next poll exactly as before. The REST-level
// proof (no billed request on a 304, a new event re-read) is in
// github/label_event_cache_test.go.
//
// Shape: a human comment predates a pause, so the pause holds across polls
// (the pause anchor is read live every poll). The pause is then removed — a new
// event — and the next poll must act on it. After the comment is processed, a
// second comment is followed by a *re-pause*, which moves the pause anchor past
// that comment: a stale (earlier) anchor would authorise it and lift the pause,
// the fresh one keeps holding it.
func TestLabelTimeFreshness_PauseAnchorEventsSeenOnNextPoll(t *testing.T) {
	t.Parallel()
	env := NewEnv(t, EnvOptions{Stages: smokeStages()})
	env.Claude.ForStageComments("Specify", simclaude.CommentReviewCompleted())

	num := FileIssue(t, env, "label-time freshness", "body", "Specify")
	pause := func() {
		t.Helper()
		for _, l := range []string{"fabrik:paused", "fabrik:awaiting-input"} {
			if err := env.Sim.Sim().AddLabelToIssue(env.Owner, env.Repo, num, l); err != nil {
				t.Fatalf("AddLabelToIssue(%s): %v", l, err)
			}
		}
	}
	unpause := func() {
		t.Helper()
		for _, l := range []string{"fabrik:paused", "fabrik:awaiting-input"} {
			if err := env.Sim.Sim().RemoveLabelFromIssue(env.Owner, env.Repo, num, l); err != nil {
				t.Fatalf("RemoveLabelFromIssue(%s): %v", l, err)
			}
		}
	}

	// A comment, then a pause that postdates it: the pause holds.
	env.Sim.Sim().SeedComment(env.OwnerRepo, num, "a-human-operator", "first")
	env.Clock.Advance(time.Minute)
	pause()
	RunPolls(t, env, 4)
	if !hasLabel(IssueLabels(t, env, num), "fabrik:paused") {
		t.Fatal("pause lifted by a comment that predates it")
	}
	if got := env.Claude.CommentCallCount("Specify"); got != 0 {
		t.Fatalf("CommentCallCount = %d, want 0 while the pause holds", got)
	}

	// A label event between polls: the pause pair is removed. The next polls act
	// on it and process the waiting comment.
	env.Clock.Advance(time.Minute)
	unpause()
	for i := 0; i < 80 && env.Claude.CommentCallCount("Specify") == 0; i++ {
		RunPolls(t, env, 1)
	}
	if env.Claude.CommentCallCount("Specify") == 0 {
		t.Fatal("the waiting comment was not processed after the pause was removed")
	}

	// A second comment, then a re-pause that postdates it. The pause anchor has
	// moved past the comment, so it must keep holding; a stale anchor (the first
	// pause) would sit before the comment and wrongly lift it.
	env.Clock.Advance(time.Minute)
	env.Sim.Sim().SeedComment(env.OwnerRepo, num, "a-human-operator", "second")
	env.Clock.Advance(time.Minute)
	pause()
	before := env.Claude.CommentCallCount("Specify")
	RunPolls(t, env, 6)
	if !hasLabel(IssueLabels(t, env, num), "fabrik:paused") {
		t.Fatal("re-pause lifted by a comment that predates it: the pause anchor read was stale")
	}
	if got := env.Claude.CommentCallCount("Specify"); got != before {
		t.Fatalf("CommentCallCount went %d -> %d while the re-pause holds", before, got)
	}
}
