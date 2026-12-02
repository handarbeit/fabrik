package sim

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/handarbeit/fabrik/engine"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tests/sim/simclaude"
)

// #2647 sim twin: a Pruefer diff-too-large notice (a conversation comment ending
// in <!-- pruefer:diff-too-large:<sha> -->) from an opted-in bot (an
// expected reviewer or a feedback_bots bot) is not feedback. It starts no
// worker, charges no review cycle (a low MaxReviewCycles would pause the item
// at the first charge), holds no gate and leaves no reaction behind; a later
// review with findings, and a plain comment from the same bot, still dispatch.
// The control run neutralises the notice rule (SetPrueferNoticeRuleDisabledForTest).

const prueferNoticeBot = "handarbeit-pruefer[bot]"

func prueferNoticeText(sha string) string {
	return fmt.Sprintf("Pruefer could not review this pull request at %s: its diff is over the configured max_diff_bytes.\n\n<!-- pruefer:diff-too-large:%s -->", sha, sha)
}

// prueferNoticeSHAs are three successive heads of an oversize PR, each of which
// produced a notice (SC-001: N >= 3).
var prueferNoticeSHAs = []string{"1111111aaaaaaa", "2222222bbbbbbb", "3333333ccccccc"}

func prueferNoticeStages(asFeedbackBot bool) []*stages.Stage {
	tr := true
	var reviewers *[]string
	var bots []string
	if asFeedbackBot {
		bots = []string{"handarbeit-pruefer"}
	} else {
		r := []string{"handarbeit-pruefer"}
		reviewers = &r
	}
	return []*stages.Stage{
		{Name: "Implement", Order: 1, CreateDraftPR: true, MarkPRReadyOnComplete: true},
		{Name: "Review", Order: 2},
		{Name: "Validate", Order: 3, WaitForCI: &tr, ExpectedReviewers: reviewers, FeedbackBots: bots},
		{Name: "Done", Order: 4, CleanupWorktree: true},
	}
}

type prueferNoticeRun struct {
	env   *Env
	probe *feedbackProbe
	num   int
	prNum int
}

// startPrueferNotice files an item that has Pruefer post a notice per head SHA
// on the PR in the middle of Validate's own run, then drives it to the CI wait
// and a generous number of polls so a dispatch, if one is coming, has happened.
func startPrueferNotice(t *testing.T, stgs []*stages.Stage, neutralised bool) *prueferNoticeRun {
	t.Helper()
	env := NewEnv(t, EnvOptions{
		Stages:    stgs,
		Yolo:      boolPtr(false),
		StartTime: time.Now(),
		ConfigureCfg: func(cfg *engine.Config) {
			// A single charged cycle would already hit the limit and pause the item.
			cfg.MaxReviewCycles = 1
		},
	})
	env.Sim.Sim().SeedRepoAccess(env.OwnerRepo, gh.RepoAccess{AllowAutoMerge: false, CanPush: true})
	env.Sim.Sim().SeedRequiredContexts(env.OwnerRepo, "main", []string{feedbackGateCheck})
	if err := env.Sim.Sim().Err(); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	env.Engine.SetPrueferNoticeRuleDisabledForTest(neutralised)
	probe := &feedbackProbe{}
	for _, name := range []string{"Implement", "Review", "Validate"} {
		env.Claude.ForStageComments(name, probe.script(env))
	}
	run := &prueferNoticeRun{env: env, probe: probe}
	env.Claude.ForStage("Validate", func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, nc []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		if prs, _ := env.Sim.FetchLinkedPR(env.Owner, env.Repo, issue.Number); prs != nil {
			run.prNum = prs.Number
			for _, sha := range prueferNoticeSHAs {
				env.Sim.Sim().SeedPRComment(env.OwnerRepo, prs.Number, prueferNoticeBot, prueferNoticeText(sha))
			}
		}
		return simclaude.DefaultScript(ctx, stage, issue, nc, resume, workDir, opts)
	})
	run.num = FileIssue(t, env, "sim pruefer notice", "body", "Implement", "fabrik:yolo")
	WaitForIssueLabel(t, env, run.num, "stage:Review:complete", 80)
	WaitForIssueLabel(t, env, run.num, "fabrik:awaiting-ci", 80)
	RunPolls(t, env, 25)
	return run
}

func (r *prueferNoticeRun) reactions(t *testing.T) int {
	t.Helper()
	comments, err := r.env.Sim.FetchIssueComments(r.env.Owner, r.env.Repo, r.prNum)
	if err != nil {
		t.Fatalf("FetchIssueComments: %v", err)
	}
	n := 0
	for _, c := range comments {
		if c.Author != prueferNoticeBot {
			continue
		}
		for _, e := range r.env.Sim.Log().ByMethod("AddCommentReaction") {
			if e.Args.Number == c.DatabaseID && !e.Failed() {
				n++
			}
		}
	}
	return n
}

func (r *prueferNoticeRun) land(t *testing.T) {
	t.Helper()
	pr, err := r.env.Sim.FetchLinkedPR(r.env.Owner, r.env.Repo, r.num)
	if err != nil || pr == nil {
		t.Fatalf("FetchLinkedPR: %v", err)
	}
	r.env.Sim.Sim().SeedCheckRun(r.env.OwnerRepo, pr.HeadSHA, gh.CheckRun{Name: feedbackGateCheck, Status: "completed", Conclusion: "success"})
	if err := r.env.Sim.Sim().Err(); err != nil {
		t.Fatalf("SeedCheckRun: %v", err)
	}
	WaitForIssueClosed(t, r.env, r.num, 150)
	if !linkedPRMerged(r.env, r.num) {
		t.Fatal("issue closed but the PR is not merged")
	}
}

func TestPrueferNotice_StartsNoWorkerAndChargesNoCycle(t *testing.T) {
	t.Parallel()
	for _, asBot := range []bool{false, true} {
		name := "expected_reviewers"
		if asBot {
			name = "feedback_bots"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("as shipped", func(t *testing.T) {
				t.Parallel()
				r := startPrueferNotice(t, prueferNoticeStages(asBot), false)
				if n := r.probe.callCount(); n != 0 {
					t.Fatalf("%d notices dispatched %d worker(s), want 0", len(prueferNoticeSHAs), n)
				}
				if hasLabel(IssueLabels(t, r.env, r.num), "fabrik:paused") {
					t.Fatal("the item was paused (review cycle limit 1) by notices alone")
				}
				if n := r.reactions(t); n != 0 {
					t.Fatalf("the engine wrote %d reaction(s) on skipped notices, want 0 (derived state)", n)
				}
				r.land(t)
				if n := r.probe.callCount(); n != 0 {
					t.Fatalf("landing dispatched %d worker(s), want 0", n)
				}
			})
			t.Run("neutralised control dispatches", func(t *testing.T) {
				t.Parallel()
				r := startPrueferNotice(t, prueferNoticeStages(asBot), true)
				if n := r.probe.callCount(); n < 1 {
					t.Fatalf("with the notice rule neutralised the notices must dispatch a worker, got %d", n)
				}
			})
		})
	}
}

// After skipped notices, real feedback from the same bot still dispatches.
func TestPrueferNotice_LaterFeedbackStillDispatches(t *testing.T) {
	t.Parallel()
	t.Run("review with findings", func(t *testing.T) {
		t.Parallel()
		r := startPrueferNotice(t, prueferNoticeStages(false), false)
		if n := r.probe.callCount(); n != 0 {
			t.Fatalf("notices dispatched %d worker(s), want 0", n)
		}
		r.env.Sim.Sim().SeedReview(r.env.OwnerRepo, r.prNum, gh.PRReview{
			Author: "handarbeit-pruefer", State: "COMMENTED", DatabaseID: 7700101,
			Body: "Found a real problem: the loop in foo.go never terminates.\n\n<!-- pruefer:findings inline=1 body=0 coverage=complete -->",
		})
		if err := r.env.Sim.Sim().Err(); err != nil {
			t.Fatalf("SeedReview: %v", err)
		}
		RunPolls(t, r.env, 25)
		if n := r.probe.callCount(); n < 1 {
			t.Fatalf("a review with findings must still dispatch after skipped notices, got %d", n)
		}
	})
	t.Run("plain comment from the same bot", func(t *testing.T) {
		t.Parallel()
		r := startPrueferNotice(t, prueferNoticeStages(false), false)
		if n := r.probe.callCount(); n != 0 {
			t.Fatalf("notices dispatched %d worker(s), want 0", n)
		}
		r.env.Sim.Sim().SeedPRComment(r.env.OwnerRepo, r.prNum, prueferNoticeBot, "Please also double-check the error path in foo.go.")
		if err := r.env.Sim.Sim().Err(); err != nil {
			t.Fatalf("SeedPRComment: %v", err)
		}
		RunPolls(t, r.env, 25)
		if n := r.probe.callCount(); n < 1 {
			t.Fatalf("a non-marker comment from the opted-in bot must dispatch, got %d", n)
		}
	})
}
