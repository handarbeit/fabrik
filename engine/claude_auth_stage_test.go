package engine

import (
	"context"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/warnings"
)

// An authentication failure on the stage path: no retry charged, no failed or
// paused label, no comment, and the account-wide hold stands so a second item's
// dispatch never reaches Claude.
func TestAuthFailedExit_StagePath_UnchargedAndHeld(t *testing.T) {
	skipIfNoGit(t)
	repoDir := initBareRepo(t)
	wm := NewWorktreeManager(repoDir)

	calls := 0
	client := &mockGitHubClient{}
	claude := &mockClaudeInvoker{
		invokeFn: func(stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts InvokeOptions) (string, bool, TokenUsage, error) {
			calls++
			return "", false, TokenUsage{}, &claudeAuthFailedError{Message: "result error=authentication_failed"}
		},
	}
	eng := NewWithDeps(
		Config{Owner: "owner", Repo: "repo", ProjectNum: 1, User: "testuser", Token: "token",
			MaxRetries: 2, Stages: testStages()},
		client, claude, wm,
	)
	t.Cleanup(func() { _ = warnings.Resolve(claudeAuthWarningType + ":" + claudeAuthWarningSubject) })
	eng.SetClaudeAuthProbeIntervalForTest(5 * time.Minute)

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	first := gh.ProjectItem{Number: 400, Title: "auth", Status: "Research", ItemID: "PVTI_400"}
	if err := eng.processItem(context.Background(), board, first); err != nil {
		t.Fatalf("processItem: %v", err)
	}
	if calls != 1 {
		t.Fatalf("invocations = %d, want 1", calls)
	}
	if !eng.ClaudeAuthHeldForTest() {
		t.Fatal("hold not active after an authentication failure")
	}

	snap, err := eng.store.Get("owner/repo", 400)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Attempts("Research"); got != 0 {
		t.Errorf("Attempts = %d, want 0 (auth failure must not count against max_retries)", got)
	}
	if snap.LastAttemptAt("Research").IsZero() {
		t.Error("LastAttemptAt is zero, want set")
	}
	for _, c := range client.addLabelCalls {
		switch c.labelName {
		case "fabrik:locked:testuser", "stage:Research:in_progress":
		default:
			t.Errorf("unexpected label %q", c.labelName)
		}
	}
	if len(client.addCommentCalls) != 0 {
		t.Errorf("comments posted = %d, want 0", len(client.addCommentCalls))
	}

	// A second item reaching the invocation gate is refused without spawning.
	second := gh.ProjectItem{Number: 401, Title: "auth 2", Status: "Research", ItemID: "PVTI_401"}
	if err := eng.processItem(context.Background(), board, second); err != nil {
		t.Fatalf("processItem: %v", err)
	}
	if calls != 1 {
		t.Errorf("invocations = %d after the hold, want 1 (nothing may start while held)", calls)
	}
	snap2, _ := eng.store.Get("owner/repo", 401)
	if got := snap2.Attempts("Research"); got != 0 {
		t.Errorf("held item Attempts = %d, want 0", got)
	}
}
