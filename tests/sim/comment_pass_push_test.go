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

// Sim twins of #2643 (ADR 2643): the engine publishes the head a comment or reinvoke pass
// produced. The #2636 shape: a Validate item with a pending comment hits an engine rebase
// conflict (the engine's own rebase fails and leaves the branch on its old base); the worker
// rebases onto origin/main itself, resolves the conflict, leaves a clean tree and does not
// push. Before the fix the local branch then diverged from the remote's pre-rebase series
// and the next sync paused the item; with the fix the engine pushes it with the lease on the
// remote head it handed the worker.
//
// Neutralisation: SetCommentPassPushDisabledForTest(true) restores the pre-fix behaviour.

func gitIn(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	return string(out), err
}

// rebasingCommentPass is the Validate comment-review script: rebase onto origin/main, resolve
// shared.txt and continue, leaving the push to the engine. after runs last and may dirty the
// tree or move the remote. rebase=false leaves HEAD where it started.
func rebasingCommentPass(rebase, fail bool, after func(workDir string)) simclaude.CommentScript {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		usage := engine.TokenUsage{InputTokens: 100, OutputTokens: 20, TurnsUsed: 2, MaxTurns: 15}
		if rebase {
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
		}
		if after != nil {
			after(workDir)
		}
		if fail {
			return "", false, usage, &scriptGitError{out: "worker failed after rebasing", err: os.ErrInvalid}
		}
		return "Rebased onto origin/main and resolved the conflict in shared.txt.\n", false, usage, nil
	}
}

type commentPassOutcome struct {
	num        int
	orig       string
	remote     string
	local      string
	paused     bool
	divergence int

	// The state right after the comment pass, before the re-validation's sync.
	passRemote     string
	passPaused     bool
	passDivergence int
}

func divergenceComments(t *testing.T, env *Env, num int) int {
	t.Helper()
	n := 0
	for _, c := range projectItem(t, env, num).Comments {
		if strings.Contains(c.Body, "issue branch diverged from origin") {
			n++
		}
	}
	return n
}

// runCommentPassScenario drives one Validate item through the #2636 shape: complete under
// cruise, main edits the line the branch edited (the engine's own rebase conflicts and stays
// on the old base), a human comment starts a comment pass whose worker rebases. pushOff
// neutralises the fix; rebase says whether the worker rebases (false: HEAD stays); after runs
// inside the worker after its git work.
func runCommentPassScenario(t *testing.T, pushOff, rebase bool, after func(env *Env, num int, workDir string)) commentPassOutcome {
	return runCommentPassScenarioFail(t, pushOff, rebase, false, after)
}

// runCommentPassScenarioFail is runCommentPassScenario with a worker that errors after its git
// work when fail is set.
func runCommentPassScenarioFail(t *testing.T, pushOff, rebase, fail bool, after func(env *Env, num int, workDir string)) commentPassOutcome {
	t.Helper()
	env := rebaseScenarioEnv(t)
	env.Engine.SetCommentPassPushDisabledForTest(pushOff)
	advanceMain(t, env, map[string]string{"shared.txt": shiftedFileBefore})
	env.Claude.ForStage("Implement", editSharedImplement())
	env.Claude.ForStage("Validate", noCommitValidate())

	var num int
	env.Claude.ForStageComments("Validate", rebasingCommentPass(rebase, fail, func(workDir string) {
		if after != nil {
			after(env, num, workDir)
		}
	}))

	num = reachValidateCompleteUnderCruise(t, env, "comment pass push (#2643)")
	orig, _ := env.Sim.Sim().HeadSHA(env.OwnerRepo, memberBranch(num))

	advanceMain(t, env, map[string]string{"shared.txt": shiftedFile("l3-main", "l5")})
	env.Sim.Sim().SeedComment(env.OwnerRepo, num, "maintainer", gateHumanComment)
	if err := env.Sim.Sim().Err(); err != nil {
		t.Fatalf("SeedComment: %v", err)
	}
	AdvanceUntil(t, env, func(env *Env) bool { return env.Claude.CommentCallCount("Validate") >= 1 }, 40)
	AdvanceUntil(t, env, func(env *Env) bool { return !hasLabel(IssueLabels(t, env, num), "fabrik:editing") }, 20)

	passRemote, _ := env.Sim.Sim().HeadSHA(env.OwnerRepo, memberBranch(num))
	passPaused := hasLabel(IssueLabels(t, env, num), "fabrik:paused")
	passDivergence := divergenceComments(t, env, num)

	// A re-validation hands the worktree out again: its branch sync is where an unpublished
	// rebase used to show up as a diverged pause.
	validate0 := env.Claude.StageCallCount("Validate")
	if err := env.Sim.AddLabelToIssue(env.Owner, env.Repo, num, "fabrik:revalidate"); err != nil {
		t.Fatalf("add revalidate: %v", err)
	}
	AdvanceUntil(t, env, func(env *Env) bool {
		return env.Claude.StageCallCount("Validate") > validate0 || hasLabel(IssueLabels(t, env, num), "fabrik:paused")
	}, 40)

	out := commentPassOutcome{num: num, orig: orig, local: worktreeHead(t, env, num),
		passRemote: passRemote, passPaused: passPaused, passDivergence: passDivergence}
	out.remote, _ = env.Sim.Sim().HeadSHA(env.OwnerRepo, memberBranch(num))
	out.paused = hasLabel(IssueLabels(t, env, num), "fabrik:paused")
	out.divergence = divergenceComments(t, env, num)
	return out
}

// The #2636 shape: the worker's conflict-resolving rebase is published, not paused.
func TestCommentPassPush_ConflictResolvedRebaseIsPublished(t *testing.T) {
	t.Parallel()
	o := runCommentPassScenario(t, false, true, nil)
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

// Non-vacuity: with the push neutralised the same scenario ends paused as diverged.
func TestCommentPassPush_NonVacuous_NeutralisedPausesAsDiverged(t *testing.T) {
	t.Parallel()
	o := runCommentPassScenario(t, true, true, nil)
	if o.remote != o.orig {
		t.Fatalf("the pre-fix shape did not reproduce (remote moved %s -> %s)", o.orig, o.remote)
	}
	if !o.paused || o.divergence != 1 {
		t.Fatalf("paused=%v divergence comments=%d, want the pre-fix pause with exactly 1 comment", o.paused, o.divergence)
	}
}

// Someone else pushes to the remote branch during the worker's run: nothing is overwritten
// and the item is paused as diverged, as today.
func TestCommentPassPush_ThirdPartyPushDuringRunStaysPaused(t *testing.T) {
	t.Parallel()
	var human string
	o := runCommentPassScenario(t, false, true, func(env *Env, num int, _ string) {
		if human != "" {
			return
		}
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

// HEAD moved but the tree is dirty: no push, and the pass does not pause the item.
func TestCommentPassPush_DirtyTreeAfterMovedHeadPushesNothing(t *testing.T) {
	t.Parallel()
	o := runCommentPassScenario(t, false, true, func(_ *Env, _ int, workDir string) {
		if err := os.WriteFile(filepath.Join(workDir, "shared.txt"), []byte("dirty\n"), 0o644); err != nil {
			t.Errorf("dirtying the tree: %v", err)
		}
	})
	if o.passRemote != o.orig {
		t.Fatalf("remote moved %s -> %s with a dirty tree: nothing may be pushed", o.orig, o.passRemote)
	}
	if o.passPaused || o.passDivergence != 0 {
		t.Fatalf("paused=%v with %d divergence comment(s) right after the pass: the dirty-tree skip must not change the pause state", o.passPaused, o.passDivergence)
	}
}

// A pass that leaves HEAD where it started pushes nothing (RestoreUnpushedRebase still
// covers it) and does not pause.
func TestCommentPassPush_UnmovedHeadPushesNothing(t *testing.T) {
	t.Parallel()
	o := runCommentPassScenario(t, false, false, nil)
	if o.passRemote != o.orig {
		t.Fatalf("remote moved %s -> %s although the pass left HEAD unchanged", o.orig, o.passRemote)
	}
	if o.passPaused || o.passDivergence != 0 {
		t.Fatalf("paused=%v divergence=%d right after a pass that left HEAD unchanged", o.passPaused, o.passDivergence)
	}
}

// A pass whose worker errored after committing (here: after a conflict-resolving rebase)
// did not finish its work: its HEAD is not published. The successful pass in
// TestCommentPassPush_ConflictResolvedRebaseIsPublished is the same scenario with the push.
func TestCommentPassPush_ErroredPassPushesNothing(t *testing.T) {
	t.Parallel()
	o := runCommentPassScenarioFail(t, false, true, true, nil)
	if o.passRemote != o.orig {
		t.Fatalf("remote moved %s -> %s after a worker that errored: an unfinished pass must not be published", o.orig, o.passRemote)
	}
}
