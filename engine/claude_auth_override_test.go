package engine

import (
	"strings"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/localapi"
)

// The operator's clear label ends the authentication hold as well as the usage
// limit (ADR 2642), and re-admits what the hold put on cooldown.
func TestAuthHold_ClearLabelLiftsHold(t *testing.T) {
	eng, _ := authTestEngine(t)
	eng.observeAuthOutcome(1, authFail(), false)
	eng.noteAuthHoldCooldown(gh.ProjectItem{Number: 7, Repo: "owner/repo"}, eng.now().Add(5*time.Minute))
	board := &gh.ProjectBoard{Items: []gh.ProjectItem{{Number: 9, Repo: "owner/repo", Labels: []string{claudeClearLimitLabel}}}}
	eng.settleClaudeLimitClearRequests(board)
	if eng.ClaudeAuthHeldForTest() {
		t.Fatal("hold still active after the clear label")
	}
	eng.mayNeedWorkMu.Lock()
	defer eng.mayNeedWorkMu.Unlock()
	if !eng.mayNeedWork["owner/repo#7"] {
		t.Errorf("cooled item not re-admitted: %v", eng.mayNeedWork)
	}
}

func TestOverseerClearClaudeLimit_AuthHoldOnly(t *testing.T) {
	client := &mockGitHubClient{}
	eng, _, act := overseerEngine(t, client, ovItem{number: 5, status: "Implement"})
	eng.observeAuthOutcome(1, authFail(), false)
	t.Cleanup(func() { eng.clearClaudeAuthHold("test") })
	res, err := act.ClearClaudeLimit(localapi.ClearClaudeLimitParams{Subscriber: "ovr"})
	if err != nil {
		t.Fatalf("ClearClaudeLimit: %v", err)
	}
	if !res.Changed || !strings.Contains(res.Summary, "authentication hold") {
		t.Errorf("result = %+v", res)
	}
}
