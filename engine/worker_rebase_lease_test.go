package engine

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	gh "github.com/handarbeit/fabrik/github"
)

// Tests for the worker-rebase leased push (#2643, ADR 2643): a worker that rebased the issue
// branch onto base, resolving a conflict, publishes with a lease on the head it started from.

// conflictFixture builds the base-conflict shape: the issue branch carries a commit that
// edits shared.txt and is pushed (so the remote start head is recorded), main then edits the
// same file, and the engine's own rebase fails and leaves the branch on its old base.
func conflictFixture(t *testing.T) (g *pushGuardEnv, startHead string) {
	t.Helper()
	g = newPushGuardEnv(t, 7, openPR(55), nil)
	writeFile(t, filepath.Join(g.wtDir, "shared.txt"), "branch\n")
	g.git(g.wtDir, "add", "-A")
	g.git(g.wtDir, "commit", "-q", "-m", "local shared")
	if err := g.push(); err != nil {
		t.Fatalf("initial push: %v", err)
	}
	writeFile(t, filepath.Join(g.sourceDir, "shared.txt"), "main\n")
	g.git(g.sourceDir, "add", "-A")
	g.git(g.sourceDir, "commit", "-q", "-m", "main shared")
	g.git(g.sourceDir, "push", "-q", "origin", "main")
	g.git(g.wm.baseDir, "fetch", "origin")
	// The next hand-out: the sync is equal (records the start head); the engine's rebase conflicts.
	if _, err := g.ensure(false); err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}
	startHead = g.remoteRef(syncBranch)
	if got := g.wm.StartHead(7); got != startHead {
		t.Fatalf("start head = %q, want the remote head %q", got, startHead)
	}
	return g, startHead
}

// workerRebase is what the worker does: rebase onto origin/main and resolve the conflict.
func (g *pushGuardEnv) workerRebase() {
	g.t.Helper()
	cmd := exec.Command("git", "rebase", "origin/main")
	cmd.Dir = g.wtDir
	if out, err := cmd.CombinedOutput(); err == nil {
		g.t.Fatalf("expected a conflict, rebase said: %s", out)
	}
	writeFile(g.t, filepath.Join(g.wtDir, "shared.txt"), "resolved\n")
	g.git(g.wtDir, "add", "-A")
	cmd = exec.Command("git", "-c", "core.editor=true", "rebase", "--continue")
	cmd.Dir = g.wtDir
	cmd.Env = append(os.Environ(), "GIT_EDITOR=true")
	if out, err := cmd.CombinedOutput(); err != nil {
		g.t.Fatalf("rebase --continue: %s: %v", out, err)
	}
}

func (g *pushGuardEnv) loseReconciled() {
	g.wm.mu.Lock()
	g.wm.reconciled = nil
	g.wm.mu.Unlock()
}

// logCapture installs a log sink on the manager and returns the lines.
func (g *pushGuardEnv) logCapture() func() []string {
	var mu sync.Mutex
	var lines []string
	g.wm.logfFn = func(_ int, _, format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, strings.TrimSpace(fmt.Sprintf(format, args...)))
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func countLogLines(lines []string, sub string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

// The reported shape: a conflict-resolving rebase is published, not paused.
func TestWorkerRebaseLease_ConflictResolvedRebaseIsPushed(t *testing.T) {
	g, start := conflictFixture(t)
	lines := g.logCapture()
	g.workerRebase()
	g.loseReconciled()
	head := g.head()

	if err := g.push(); err != nil {
		t.Fatalf("push: %v", err)
	}
	if got := g.remoteRef(syncBranch); got != head {
		t.Fatalf("remote = %s, want the worker's head %s", got, head)
	}
	if len(g.comments()) != 0 || len(g.addedLabels()) != 0 {
		t.Errorf("item was paused: %v %v", g.comments(), g.addedLabels())
	}
	if n := countLogLines(lines(), "worker rebase onto base: leased on start head "+start); n != 1 {
		t.Errorf("want exactly one rule log line naming %s, got %d in %v", start, n, lines())
	}
	// The next hand-out agrees: no diverged pause.
	if rep, err := g.ensure(false); err != nil || rep.Outcome != SyncEqual {
		t.Fatalf("next sync = %s, %v; want equal", rep.Outcome, err)
	}
}

// Non-vacuity: with the rule neutralised the same scenario is refused as diverged.
func TestWorkerRebaseLease_NonVacuous_DisabledRefusesAsDiverged(t *testing.T) {
	g, start := conflictFixture(t)
	g.e.SetWorkerRebaseLeaseDisabledForTest(true)
	g.workerRebase()
	g.loseReconciled()

	if err := g.push(); !errors.Is(err, ErrPushRefusedDiverged) {
		t.Fatalf("want ErrPushRefusedDiverged, got %v", err)
	}
	if got := g.remoteRef(syncBranch); got != start {
		t.Fatalf("remote changed to %s", got)
	}
	g.loseReconciled()
	if _, err := g.ensure(false); !errors.Is(err, ErrBranchDiverged) {
		t.Fatalf("next sync: want diverged, got %v", err)
	}
}

// R2(b): someone else pushed during the worker's run — nothing is overwritten.
func TestWorkerRebaseLease_RemoteMovedIsRefused(t *testing.T) {
	g, _ := conflictFixture(t)
	g.workerRebase()
	g.loseReconciled()
	human := g.humanCommit("human.txt")

	if err := g.push(); !errors.Is(err, ErrPushRefusedDiverged) {
		t.Fatalf("want ErrPushRefusedDiverged, got %v", err)
	}
	if got := g.remoteRef(syncBranch); got != human {
		t.Fatalf("remote = %s, want the human commit %s", got, human)
	}
	if len(g.comments()) != 1 {
		t.Errorf("want the diverged pause comment, got %v", g.comments())
	}
}

// R2(a): the base moved again after the worker rebased — the local branch lacks it.
func TestWorkerRebaseLease_LocalLacksCurrentBaseIsRefused(t *testing.T) {
	g, start := conflictFixture(t)
	g.workerRebase()
	g.loseReconciled()
	g.advanceMain("later.txt")

	if err := g.push(); !errors.Is(err, ErrPushRefusedDiverged) {
		t.Fatalf("want ErrPushRefusedDiverged, got %v", err)
	}
	if got := g.remoteRef(syncBranch); got != start {
		t.Fatalf("remote changed to %s", got)
	}
}

// R2(d): a dirty tree is refused (tracked change), as is a rebase in progress.
func TestWorkerRebaseLease_BusyWorktreeIsRefused(t *testing.T) {
	g, start := conflictFixture(t)
	g.workerRebase()
	g.loseReconciled()
	writeFile(t, filepath.Join(g.wtDir, "shared.txt"), "dirty\n")

	if err := g.push(); !errors.Is(err, ErrPushRefusedDiverged) {
		t.Fatalf("dirty tree: want ErrPushRefusedDiverged, got %v", err)
	}
	if got := g.remoteRef(syncBranch); got != start {
		t.Fatalf("remote changed to %s", got)
	}
}

func TestWorkerRebaseLease_RebaseInProgressIsRefused(t *testing.T) {
	g, start := conflictFixture(t)
	g.loseReconciled()
	cmd := exec.Command("git", "rebase", "origin/main")
	cmd.Dir = g.wtDir
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("expected a conflict: %s", out)
	}
	// Drive the rule itself (the zero-ahead guard would otherwise refuse first): every other
	// condition holds, only the operation in progress is wrong.
	g.wm.mu.Lock()
	defer g.wm.mu.Unlock()
	local := g.head()
	if got, why := g.wm.workerRebaseLeaseOK(g.wtDir, syncBranch, "main", 7, start, start, local); why == "" || got != start {
		t.Fatalf("rule applied during a rebase in progress (start %q, why %q)", got, why)
	}
	if got := g.remoteRef(syncBranch); got != start {
		t.Fatalf("remote changed to %s", got)
	}
}

// No recorded start head (a restart, or a skipped sync): refused as today.
func TestWorkerRebaseLease_NoStartHeadIsRefused(t *testing.T) {
	g, start := conflictFixture(t)
	g.workerRebase()
	g.loseReconciled()
	g.wm.mu.Lock()
	g.wm.startHeads = nil
	g.wm.mu.Unlock()

	if err := g.push(); !errors.Is(err, ErrPushRefusedDiverged) {
		t.Fatalf("want ErrPushRefusedDiverged, got %v", err)
	}
	if got := g.remoteRef(syncBranch); got != start {
		t.Fatalf("remote changed to %s", got)
	}
}

// A skipped sync forgets the start head.
func TestWorkerRebaseLease_SkippedSyncForgetsStartHead(t *testing.T) {
	g, _ := conflictFixture(t)
	g.wm.SetBranchSyncDisabledForTest(true)
	if _, err := g.ensure(true); err != nil {
		t.Fatal(err)
	}
	// Disabled sync returns before skip(); simulate a busy-tree skip instead.
	g.wm.SetBranchSyncDisabledForTest(false)
	writeFile(t, filepath.Join(g.wtDir, "shared.txt"), "dirty\n")
	if rep, _ := g.ensure(true); rep.Outcome != SyncSkipped {
		t.Fatalf("outcome = %s, want skipped", rep.Outcome)
	}
	if got := g.wm.StartHead(7); got != "" {
		t.Fatalf("start head = %q after a skipped sync, want none", got)
	}
}

// R2(c) driven directly with start != remote.
func TestRemoteHoldsNothingNewSince(t *testing.T) {
	g := newPushGuardEnv(t, 7, openPR(55), nil)
	base := g.git(g.wtDir, "rev-parse", "HEAD")
	a := g.commitFile("a.txt")
	b := g.commitFile("b.txt")
	baseRef := "refs/heads/main"
	_ = base

	// local = base; remote = b; start = b: remote-only commits a,b are reachable from start.
	if ok, why := remoteHoldsNothingNewSince(g.wtDir, b, b, base, baseRef); !ok {
		t.Errorf("remote == start must hold: %s", why)
	}
	// start = a, remote = b: b is not reachable from the start head.
	if ok, _ := remoteHoldsNothingNewSince(g.wtDir, a, b, base, baseRef); ok {
		t.Errorf("a remote commit past the start head must be refused")
	}
	// A remote commit already part of base is refused: advance base to contain a.
	g.git(g.wtDir, "branch", "-f", "fakebase", a)
	if ok, _ := remoteHoldsNothingNewSince(g.wtDir, b, b, base, "refs/heads/fakebase"); ok {
		// remote-only = a,b; start^base = b only (a is in base): a is refused.
		t.Errorf("a remote commit already in base must be refused")
	}
	// Unreadable ref is doubt.
	if ok, _ := remoteHoldsNothingNewSince(g.wtDir, b, "deadbeef00000000000000000000000000000000", base, baseRef); ok {
		t.Errorf("a git error must refuse")
	}
	// Local already containing the remote: nothing remote-only.
	if ok, _ := remoteHoldsNothingNewSince(g.wtDir, a, a, b, baseRef); !ok {
		t.Errorf("no remote-only commits must hold")
	}
}

// A lease race after verification is never forced over: the racing commit survives.
func TestWorkerRebaseLease_LeaseRaceDoesNotOverwrite(t *testing.T) {
	g, _ := conflictFixture(t)
	g.workerRebase()
	g.loseReconciled()
	var human string
	g.wm.SetPrePushHookForTest(func() {
		if human == "" {
			human = g.humanCommit("race.txt")
		}
	})
	err := g.push()
	if !errors.Is(err, ErrPushRefusedDiverged) && !errors.Is(err, ErrPushLeaseRejected) {
		t.Fatalf("want a refusal after the race, got %v", err)
	}
	if human == "" || g.remoteRef(syncBranch) != human {
		t.Fatalf("remote = %s, want the racing commit %s", g.remoteRef(syncBranch), human)
	}
}

// An unreadable remote is ErrPushUnverified and nothing is pushed.
func TestWorkerRebaseLease_UnreadableRemoteIsUnverified(t *testing.T) {
	g, start := conflictFixture(t)
	g.workerRebase()
	g.loseReconciled()
	g.git(g.wm.baseDir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	if err := g.e.pushBranchUnlessQueued(gh.ProjectItem{Number: 7}, g.wm); !errors.Is(err, ErrPushUnverified) {
		t.Fatalf("want ErrPushUnverified, got %v", err)
	}
	_ = start
}
