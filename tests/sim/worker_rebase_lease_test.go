package sim

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/handarbeit/fabrik/engine"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tests/sim/simclaude"
)

// Sim twin of #2643 (ADR 2643): a worker that resolves a base conflict by rebasing the issue
// branch onto base used to have its push refused as diverged (neither patch-id nor replay
// equivalence matches a conflict-resolved commit) and the next sync paused the item.
//
// Flow: a cruise item reaches Validate-complete with an Implement commit editing line 3 of
// shared.txt, main edits the same line (so the engine's own rebase conflicts and stays on the
// old base), a human comment starts a Validate comment pass whose worker rebases onto
// origin/main itself, resolves the conflict and leaves a clean tree.
//
// Neutralisation: SetWorkerRebaseLeaseDisabledForTest(true) restores the refusal.

func gitIn(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	return string(out), err
}

// rebasingValidate is a Validate stage script that performs the worker's conflict
// resolution: rebase onto origin/main, resolve shared.txt, continue. It leaves the push to
// the engine (the post-stage push), as a worker that does not push itself does. The first
// dispatch (the pipeline run) is a no-op.
func rebasingValidate(mid func(workDir string)) simclaude.Script {
	runs := 0
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, nc []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		usage := engine.TokenUsage{InputTokens: 100, OutputTokens: 20, TurnsUsed: 2, MaxTurns: 50}
		runs++
		if runs == 1 {
			return "FABRIK_STAGE_COMPLETE\n", true, usage, nil
		}
		if out, err := gitIn(workDir, "fetch", "origin"); err != nil {
			return "", false, usage, &scriptGitError{out: out, err: err}
		}
		if out, err := gitIn(workDir, "-c", "user.name=simclaude", "-c", "user.email=simclaude@fabrik.test", "rebase", "origin/main"); err == nil {
			return "", false, usage, &scriptGitError{out: "expected a rebase conflict: " + out, err: os.ErrInvalid}
		}
		if err := os.WriteFile(filepath.Join(workDir, "shared.txt"), []byte(shiftedFile("l3-resolved", "l5")), 0o644); err != nil {
			return "", false, usage, err
		}
		if out, err := gitIn(workDir, "add", "shared.txt"); err != nil {
			return "", false, usage, &scriptGitError{out: out, err: err}
		}
		cmd := exec.Command("git", "-C", workDir, "-c", "user.name=simclaude", "-c", "user.email=simclaude@fabrik.test", "rebase", "--continue")
		cmd.Env = append(os.Environ(), "GIT_EDITOR=true")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", false, usage, &scriptGitError{out: string(out), err: err}
		}
		if mid != nil {
			mid(workDir)
		}
		return "Rebased onto origin/main and resolved the conflict in shared.txt.\nFABRIK_STAGE_COMPLETE\n", true, usage, nil
	}
}

type workerRebaseOutcome struct {
	num        int
	orig       string
	remote     string
	local      string
	paused     bool
	divergence int
}

func runWorkerRebaseScenario(t *testing.T, leaseOff bool, thirdParty func(env *Env, num int)) workerRebaseOutcome {
	t.Helper()
	env := rebaseScenarioEnv(t)
	env.Engine.SetWorkerRebaseLeaseDisabledForTest(leaseOff)
	advanceMain(t, env, map[string]string{"shared.txt": shiftedFileBefore})
	env.Claude.ForStage("Implement", editSharedImplement())

	var num int
	env.Claude.ForStage("Validate", rebasingValidate(func(workDir string) {
		// The in-memory reconciled record is gone by the time the engine pushes (a restart
		// or cleanup would also lose the start head, so the seam keeps it).
		env.Engine.ForgetReconciledHeadsForTest()
		if thirdParty != nil {
			thirdParty(env, num)
		}
	}))

	num = reachValidateCompleteUnderCruise(t, env, "worker rebase lease (#2643)")
	orig, _ := env.Sim.Sim().HeadSHA(env.OwnerRepo, memberBranch(num))

	// main edits the same line: the engine's own rebase conflicts and stays on the old base.
	advanceMain(t, env, map[string]string{"shared.txt": shiftedFile("l3-main", "l5")})
	validate0 := env.Claude.StageCallCount("Validate")
	if err := env.Sim.AddLabelToIssue(env.Owner, env.Repo, num, "fabrik:revalidate"); err != nil {
		t.Fatalf("add revalidate: %v", err)
	}
	AdvanceUntil(t, env, func(env *Env) bool {
		return env.Claude.StageCallCount("Validate") > validate0 || hasLabel(IssueLabels(t, env, num), "fabrik:paused")
	}, 40)
	AdvanceUntil(t, env, func(env *Env) bool { return !hasLabel(IssueLabels(t, env, num), "fabrik:editing") }, 20)
	// More polls so a pause from the next hand-out's sync would show.
	env.Sim.AddLabelToIssue(env.Owner, env.Repo, num, "fabrik:revalidate")
	AdvanceUntil(t, env, func(env *Env) bool {
		return env.Claude.StageCallCount("Validate") > validate0+1 || hasLabel(IssueLabels(t, env, num), "fabrik:paused")
	}, 40)

	out := workerRebaseOutcome{num: num, orig: orig, local: worktreeHead(t, env, num)}
	out.remote, _ = env.Sim.Sim().HeadSHA(env.OwnerRepo, memberBranch(num))
	out.paused = hasLabel(IssueLabels(t, env, num), "fabrik:paused")
	for _, c := range projectItem(t, env, num).Comments {
		if strings.Contains(c.Body, "issue branch diverged from origin") {
			out.divergence++
		}
	}
	return out
}

func TestWorkerRebaseLease_ConflictResolvedRebaseIsPublished(t *testing.T) {
	t.Parallel()
	o := runWorkerRebaseScenario(t, false, nil)
	if o.paused || o.divergence != 0 {
		t.Fatalf("item paused=%v with %d divergence comment(s); want the rebase published", o.paused, o.divergence)
	}
	if o.remote == o.orig {
		t.Fatalf("remote head did not move from %s: the worker's rebase was not published", o.orig)
	}
	if o.remote != o.local {
		t.Fatalf("remote %s != local %s after the push", o.remote, o.local)
	}
}

func TestWorkerRebaseLease_NonVacuous_NeutralisedPausesAsDiverged(t *testing.T) {
	t.Parallel()
	o := runWorkerRebaseScenario(t, true, nil)
	if o.remote != o.orig {
		t.Fatalf("the refusal did not reproduce with the rule neutralised (remote moved %s -> %s)", o.orig, o.remote)
	}
	if !o.paused || o.divergence != 1 {
		t.Fatalf("paused=%v divergence comments=%d, want the pre-fix pause with exactly 1 comment", o.paused, o.divergence)
	}
}

// Someone else pushes to the remote branch during the worker's run: still refused, paused.
func TestWorkerRebaseLease_ThirdPartyPushDuringRunStaysPaused(t *testing.T) {
	t.Parallel()
	var human string
	o := runWorkerRebaseScenario(t, false, func(env *Env, num int) {
		if human != "" {
			return
		}
		// A third party adds a commit on top of the remote head through the sim's remote.
		branch := memberBranch(num)
		env.Sim.Sim().SeedCommitFrom(env.OwnerRepo, branch, branch,
			map[string]string{"HUMAN.md": "human\n"}, "human: push during the worker run")
		sha, err := env.Sim.Sim().HeadSHA(env.OwnerRepo, branch)
		if err != nil {
			t.Errorf("third-party push: %v", err)
			return
		}
		human = sha
	})
	if human == "" {
		t.Fatal("the third-party push never happened")
	}
	if o.remote != human {
		t.Fatalf("remote = %s, want the third party's commit %s: nothing may be overwritten", o.remote, human)
	}
	if !o.paused {
		t.Fatalf("item not paused after real divergence")
	}
}
