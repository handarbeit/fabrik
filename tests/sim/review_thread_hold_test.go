package sim

import (
	"errors"
	"strings"
	"testing"

	"github.com/handarbeit/fabrik/tests/sim/simclaude"
	"github.com/handarbeit/fabrik/tests/sim/simgh/ghfault"
)

// Sim twin of the authoritative review gate's expected-reviewer thread rule
// (#2648, ADR 2648). A declared bot leaves a review thread; a worker round
// processes it without fixing or resolving it. The feedback gate no longer holds
// (the thread is processed), so before this rule the item advanced with the thread
// still open. Now the authoritative gate keeps holding and keeps reinvoking the
// stage — bounded by MaxReviewCycles — until the thread is resolved. The engine
// resolves the threads it addresses (finalizeComments), so the sim makes that
// resolution fail (as it does on a permission or transient error) to leave a thread
// processed but open. Every scenario
// that proves the rule also runs with SetReviewThreadHoldDisabledForTest(true) as its
// non-vacuity control.

const threadHoldBot = "pruefer-bot"

func newThreadHoldEnv(t *testing.T, off bool, declared ...string) *Env {
	t.Helper()
	env := newHeadAwareEnv(t, declared...)
	t.Cleanup(env.Engine.RegisterObservers())
	env.Engine.SetReviewThreadHoldDisabledForTest(off)
	env.Claude.ForStageComments("Review", simclaude.NoOpCommentReview())
	env.Sim.Faults().FailAlways("ResolveReviewThread", ghfault.Wrap(errors.New("resolve refused"), "thread resolution refused"))
	return env
}

// seedThreadHoldItem seeds an authoritative Review item whose declared bot has a
// clean at-head verdict (so the verdict alone is satisfied) and one unresolved
// thread opened by author. It returns the issue number and the thread's ID.
func seedThreadHoldItem(t *testing.T, env *Env, marker, author string, labels ...string) (num int, threadID string) {
	t.Helper()
	num, prNum := seedReviewGateItem(t, env, "Review", marker, append([]string{"review-authority:authoritative"}, labels...)...)
	preCreateWorktree(t, env, num)
	seedBareReview(t, env, prNum, threadHoldBot+"[bot]", "COMMENTED", headOf(t, env, prNum))
	env.Sim.Sim().SeedReviewThreadComment(env.OwnerRepo, prNum, author, "This branch leaks the handle.", "README.md", 1)
	if err := env.Sim.Sim().Err(); err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	item := projectItem(t, env, num)
	if len(item.LinkedPRReviewThreadComments) != 1 {
		t.Fatalf("thread comments = %d, want 1", len(item.LinkedPRReviewThreadComments))
	}
	return num, item.LinkedPRReviewThreadComments[0].ReviewThreadID
}

func reviewRounds(env *Env) int { return env.Claude.CommentCallCount("Review") }

func TestReviewThreadHold_UnresolvedProcessedThreadKeepsReinvoking(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		off       bool
		wantMulti bool
	}{{"as shipped", false, true}, {"neutralised", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newThreadHoldEnv(t, tc.off, threadHoldBot)
			num, _ := seedThreadHoldItem(t, env, "thold-"+strings.ReplaceAll(tc.name, " ", "-"), threadHoldBot+"[bot]")

			// Round 1 is the ordinary feedback path (the thread is unprocessed).
			AdvanceUntil(t, env, func(env *Env) bool { return reviewRounds(env) >= 1 }, 20)
			if !tc.wantMulti {
				// Rule off: the processed thread no longer holds anything, so the
				// item advances with the thread still open — the reported defect.
				AdvanceUntil(t, env, func(env *Env) bool { return projectItem(t, env, num).Status != "Review" }, 20)
				if got := reviewRounds(env); got != 1 {
					t.Fatalf("rounds = %d, want 1", got)
				}
				return
			}

			// Rule on: the held thread is dispatched again although it was processed.
			AdvanceUntil(t, env, func(env *Env) bool { return reviewRounds(env) >= 2 }, 20)
			if st := projectItem(t, env, num).Status; st != "Review" {
				t.Fatalf("item advanced to %q with an unresolved expected-reviewer thread", st)
			}

			// Once the thread can be resolved (the next round resolves it) the gate
			// clears: no further rounds, no pause.
			env.Sim.Faults().Clear("ResolveReviewThread")
			RunPolls(t, env, 4)
			settled := reviewRounds(env)
			RunPolls(t, env, 8)
			if got := reviewRounds(env); got != settled {
				t.Fatalf("rounds kept growing after the thread was resolved: %d -> %d", settled, got)
			}
			if labels := IssueLabels(t, env, num); hasLabel(labels, "fabrik:paused") {
				t.Fatalf("paused after the thread was resolved: %v", labels)
			}
		})
	}
}

func TestReviewThreadHold_UnfixableThreadEndsInTheReviewCyclePause(t *testing.T) {
	t.Parallel()
	env := newThreadHoldEnv(t, false, threadHoldBot)
	num, _ := seedThreadHoldItem(t, env, "thold-cap", threadHoldBot+"[bot]")
	AdvanceUntil(t, env, func(env *Env) bool { return hasLabel(IssueLabels(t, env, num), "fabrik:paused") }, 120)
	item := projectItem(t, env, num)
	if !hasCommentWithPrefix(item.Comments, "🏭 **Fabrik — ") {
		t.Fatalf("no Fabrik pause comment: %+v", item.Comments)
	}
	if rounds := reviewRounds(env); rounds < 2 {
		t.Fatalf("rounds = %d; the hold must dispatch before the pause", rounds)
	}
}

func TestReviewThreadHold_OutOfScopeShapesAreUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		declared []string
		author   string
		labels   []string
	}{
		{"advisory authority", []string{threadHoldBot}, threadHoldBot + "[bot]", []string{"review-authority:advisory"}},
		{"thread opened by a human", []string{threadHoldBot}, "carol", nil},
		{"expected reviewers none", []string{threadHoldBot}, threadHoldBot + "[bot]", []string{"expected-reviewers:none"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newThreadHoldEnv(t, false, tc.declared...)
			marker := "thold-oos-" + strings.ReplaceAll(tc.name, " ", "-")
			// seedThreadHoldItem adds review-authority:authoritative first; an advisory
			// label added after it resolves to the stricter value, so seed it by hand.
			labels := tc.labels
			if tc.name == "advisory authority" {
				num, prNum := seedReviewGateItem(t, env, "Review", marker)
				preCreateWorktree(t, env, num)
				seedBareReview(t, env, prNum, threadHoldBot+"[bot]", "COMMENTED", headOf(t, env, prNum))
				env.Sim.Sim().SeedReviewThreadComment(env.OwnerRepo, prNum, tc.author, "finding", "README.md", 1)
				AdvanceUntil(t, env, func(env *Env) bool { return reviewRounds(env) >= 1 }, 20)
				RunPolls(t, env, 12)
				if got := reviewRounds(env); got != 1 {
					t.Fatalf("advisory: rounds = %d, want exactly 1", got)
				}
				return
			}
			num, _ := seedThreadHoldItem(t, env, marker, tc.author, labels...)
			_ = num
			AdvanceUntil(t, env, func(env *Env) bool { return reviewRounds(env) >= 1 }, 20)
			RunPolls(t, env, 12)
			if got := reviewRounds(env); got != 1 {
				t.Fatalf("%s: rounds = %d, want exactly 1", tc.name, got)
			}
		})
	}
}
