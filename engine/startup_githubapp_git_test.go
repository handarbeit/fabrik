package engine

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/githubauth"
	"github.com/handarbeit/fabrik/internal/testenv"
)

const sshRewriteGitConfig = "[url \"git@github.com:\"]\n\tinsteadOf = https://github.com/\n"

// runEngineUntilShutdown starts eng.Run() in the background, waits for
// ReadyCh (proving Run() got past every preflight, including the App-auth
// git setup under test), sends SIGINT, and asserts a clean, prompt shutdown.
// Mirrors TestRun_ShutdownOnSignal_WithGitHubAppAuth_WaitsForRefreshLoop's
// shape.
func runEngineUntilShutdown(t *testing.T, eng *Engine) {
	t.Helper()
	runEngineUntilShutdownWith(t, eng, nil)
}

// runEngineUntilShutdownWith is runEngineUntilShutdown with a hook that runs
// once Run() is ready, before the shutdown signal.
func runEngineUntilShutdownWith(t *testing.T, eng *Engine, onReady func()) {
	t.Helper()
	readyCh := make(chan struct{})
	eng.cfg.ReadyCh = readyCh

	done := make(chan error, 1)
	go func() { done <- eng.Run() }()

	select {
	case <-readyCh:
	case err := <-done:
		t.Fatalf("Run() exited before signaling ready (preflight refused startup unexpectedly): %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not become ready in time")
	}
	if onReady != nil {
		onReady()
	}

	p, _ := os.FindProcess(os.Getpid())
	p.Signal(syscall.SIGINT)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not shut down in time")
	}
}

// newAppAuthTestEngine builds an Engine wired with a real, working
// githubauth.Reconciler (against a fake GitHub App server) as e.ghAppAuth,
// exactly as App-auth mode leaves it after New() — so Run()'s
// e.ghAppAuth != nil gate for the App-auth git setup is exercised the same way
// production code sets it, not via a bare struct-literal assignment.
func newAppAuthTestEngine(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	keyPath := writeEngineTestAppKey(t, dir)
	srv := newFakeGitHubAppServer(t, 999, "handarbeit", "organization", RequiredGitHubAppPermissions(false))

	reconciler, err := githubauth.Reconcile(context.Background(), githubauth.Options{
		AppID: 42, AppInstallationID: 999, AppPrivateKeyPath: keyPath,
		AppStatePath: filepath.Join(dir, "app-state.json"),
		WatchedRepos: []string{"handarbeit/*"},
		BaseURL:      srv.URL,
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	client := &mockGitHubClient{
		fetchProjectBoardFn: func(owner, repo string, projectNum int, ownerType string) (*gh.ProjectBoard, error) {
			return &gh.ProjectBoard{}, nil
		},
	}
	eng := testEngine(t, client, &mockClaudeInvoker{})
	eng.cfg.PollSeconds = 300
	eng.ghAppAuth = reconciler
	// Run() installs the worker gh shim into a package-level var (#2660).
	t.Cleanup(func() { claudeGHShimDir = "" })
	if err := os.MkdirAll(filepath.Join(dir, ".fabrik"), 0755); err != nil {
		t.Fatal(err)
	}
	eng.fabrikDir = dir
	return eng
}

// TestRun_GitHubAppAuth_GitSSH_StartsCleanly confirms setting git_ssh: true
// starts without injecting a helper and Run() proceeds to a normal, signal-driven
// shutdown.
func TestRun_GitHubAppAuth_GitSSH_StartsCleanly(t *testing.T) {
	testenv.IsolateGit(t, "")
	eng := newAppAuthTestEngine(t)
	eng.cfg.GitSSH = true
	runEngineUntilShutdown(t, eng)
}

// TestRun_GitHubAppAuth_SSHRewrite_StartsCleanly confirms an active
// url.git@github.com:.insteadOf rewrite is treated like git_ssh, since it
// redirects HTTPS git to SSH before any credential helper is consulted.
func TestRun_GitHubAppAuth_SSHRewrite_StartsCleanly(t *testing.T) {
	testenv.IsolateGit(t, sshRewriteGitConfig)
	eng := newAppAuthTestEngine(t)
	// eng.cfg.GitSSH stays false — the rewrite alone must be sufficient.
	runEngineUntilShutdown(t, eng)
}

// TestRun_PATMode_HTTPSNoRewrite_Unaffected pins AC5: PAT mode (no App auth
// configured, e.ghAppAuth == nil) starts normally under HTTPS with no
// rewrite, and gets no injected helper.
func TestRun_PATMode_HTTPSNoRewrite_Unaffected(t *testing.T) {
	testenv.IsolateGit(t, "")
	client := &mockGitHubClient{
		fetchProjectBoardFn: func(owner, repo string, projectNum int, ownerType string) (*gh.ProjectBoard, error) {
			return &gh.ProjectBoard{}, nil
		},
	}
	eng := testEngine(t, client, &mockClaudeInvoker{})
	eng.cfg.PollSeconds = 300
	// IsolateGit moved the working directory outside any repository, so give
	// the engine an explicit fabrikDir instead of relying on the cwd for its
	// lock file.
	eng.fabrikDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(eng.fabrikDir, ".fabrik"), 0755); err != nil {
		t.Fatal(err)
	}
	// eng.ghAppAuth stays nil (PAT mode); eng.cfg.GitSSH stays false.
	runEngineUntilShutdown(t, eng)
}
