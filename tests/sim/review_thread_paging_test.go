package sim

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/handarbeit/fabrik/engine"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tests/sim/simclaude"
)

// #2645 / ADR 2645 sim twin: a PR with more than 50 review threads, the oldest
// 50 resolved and the newest 35 unresolved. The engine's reader pages every
// thread, so the feedback gate holds the landing and the comment-review worker
// is handed all 35. Each scenario also runs with the reader unpaged
// (Sim.SetReviewThreadPagingDisabledForTest) as the non-vacuity control: the 35
// later threads then vanish, the gate sees a clean PR, and the worker never
// runs.
//
// The sim sits above github.Client's HTTP paging, so what it proves is the
// engine-visible consequence; the wire paging itself is covered by the cursor-
// aware tests in the github package (see tests/sim/simgh/FIDELITY.md).

const (
	pagedResolved   = 50
	pagedUnresolved = 35
)

type pagedThreadRun struct {
	env    *Env
	probe  *feedbackProbe
	num    int
	mu     sync.Mutex
	bodies map[string]bool
}

func (r *pagedThreadRun) sawBody(b string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bodies[b]
}

func startPagedThreads(t *testing.T, unpaged bool, omitted int) *pagedThreadRun {
	t.Helper()
	env := newCleanReviewEnv(t)
	env.Sim.Sim().SetReviewThreadPagingDisabledForTest(unpaged)
	run := &pagedThreadRun{env: env, probe: &feedbackProbe{}, bodies: map[string]bool{}}

	inner := run.probe.script(env)
	env.Claude.ForStageComments("Validate", func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		run.mu.Lock()
		for _, c := range comments {
			run.bodies[c.Body] = true
		}
		run.mu.Unlock()
		return inner(ctx, stage, issue, comments, workDir, opts)
	})
	env.Claude.ForStage("Validate", func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, nc []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		if prs, _ := env.Sim.FetchLinkedPR(env.Owner, env.Repo, issue.Number); prs != nil {
			sim := env.Sim.Sim()
			for i := 0; i < pagedResolved; i++ {
				sim.SeedResolvedReviewThread(env.OwnerRepo, prs.Number, "reviewer", fmt.Sprintf("early finding %d", i), "README.md", 1)
			}
			for i := 0; i < pagedUnresolved; i++ {
				sim.SeedReviewThreadComment(env.OwnerRepo, prs.Number, "reviewer", fmt.Sprintf("late finding %d", i), "README.md", 1)
			}
			if omitted > 0 {
				sim.SeedReviewThreadsOmitted(env.OwnerRepo, prs.Number, omitted)
			}
		}
		return simclaude.DefaultScript(ctx, stage, issue, nc, resume, workDir, opts)
	})
	run.num = FileIssue(t, env, "sim paged review threads", "body", "Implement", "fabrik:yolo")
	WaitForIssueLabel(t, env, run.num, "stage:Review:complete", 80)
	WaitForIssueLabel(t, env, run.num, "fabrik:awaiting-ci", 80)
	RunPolls(t, env, 25)
	return run
}

func TestReviewThreadPaging_WorkerSeesEveryThreadPastTheFirstPage(t *testing.T) {
	t.Parallel()
	t.Run("as shipped", func(t *testing.T) {
		t.Parallel()
		r := startPagedThreads(t, false, 0)
		if r.probe.callCount() < 1 {
			t.Fatal("no comment-review worker ran although 35 unresolved threads were open")
		}
		for i := 0; i < pagedUnresolved; i++ {
			if body := fmt.Sprintf("late finding %d", i); !r.sawBody(body) {
				t.Errorf("worker never saw %q (a thread past the 50th)", body)
			}
		}
		if r.sawBody("early finding 0") {
			t.Error("worker was handed a resolved thread")
		}
	})
	t.Run("unpaged reader control loses them", func(t *testing.T) {
		t.Parallel()
		r := startPagedThreads(t, true, 0)
		if n := r.probe.callCount(); n != 0 {
			t.Fatalf("with the unpaged reader the worker ran %d time(s); the first 50 threads are all resolved so it must see nothing", n)
		}
		if r.sawBody("late finding 0") {
			t.Error("unpaged reader still delivered a thread past the 50th")
		}
	})
}

func TestReviewThreadPaging_GateHoldsLandingUntilThreadsAddressed(t *testing.T) {
	t.Parallel()
	t.Run("as shipped", func(t *testing.T) {
		t.Parallel()
		r := startPagedThreads(t, false, 0)
		if r.probe.callCount() < 1 {
			t.Fatal("expected the worker to run before any landing")
		}
		r.probe.mu.Lock()
		firstMerges := r.probe.merges[0]
		r.probe.mu.Unlock()
		if firstMerges != 0 {
			t.Errorf("PR merged (%d) before the worker addressed the late threads", firstMerges)
		}
		pr, err := r.env.Sim.FetchLinkedPR(r.env.Owner, r.env.Repo, r.num)
		if err != nil || pr == nil {
			t.Fatalf("FetchLinkedPR: %v", err)
		}
		r.env.Sim.Sim().SeedCheckRun(r.env.OwnerRepo, pr.HeadSHA, gh.CheckRun{Name: feedbackGateCheck, Status: "completed", Conclusion: "success"})
		WaitForIssueClosed(t, r.env, r.num, 150)
	})
}

// TestReviewThreadPaging_OmittedCountReachesTheWorker covers the FR-007
// plumbing: the reader's omitted count reaches the item the comment-review
// worker is invoked with (the prompt line itself is pinned by
// engine.TestBuildCommentReviewPrompt_ListsEveryUnresolvedThread, since the
// sim's invoker sits above prompt building).
func TestReviewThreadPaging_OmittedCountReachesTheWorker(t *testing.T) {
	t.Parallel()
	env := newCleanReviewEnv(t)
	var mu sync.Mutex
	var prompts []string
	env.Claude.ForStageComments("Validate", func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		mu.Lock()
		prompts = append(prompts, fmt.Sprintf("omitted=%d", issue.LinkedPRThreadsOmitted))
		mu.Unlock()
		return "nothing actionable\n", false, engine.TokenUsage{InputTokens: 10, OutputTokens: 2, TurnsUsed: 1, MaxTurns: 15}, nil
	})
	env.Claude.ForStage("Validate", func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, nc []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		if prs, _ := env.Sim.FetchLinkedPR(env.Owner, env.Repo, issue.Number); prs != nil {
			env.Sim.Sim().SeedReviewThreadComment(env.OwnerRepo, prs.Number, "reviewer", "open finding", "README.md", 1)
			env.Sim.Sim().SeedReviewThreadsOmitted(env.OwnerRepo, prs.Number, 12)
		}
		return simclaude.DefaultScript(ctx, stage, issue, nc, resume, workDir, opts)
	})
	num := FileIssue(t, env, "sim omitted threads", "body", "Implement", "fabrik:yolo")
	WaitForIssueLabel(t, env, num, "fabrik:awaiting-ci", 80)
	RunPolls(t, env, 25)
	mu.Lock()
	defer mu.Unlock()
	if len(prompts) == 0 || !strings.Contains(strings.Join(prompts, " "), "omitted=12") {
		t.Fatalf("worker's item did not carry the omitted count: %v", prompts)
	}
}
