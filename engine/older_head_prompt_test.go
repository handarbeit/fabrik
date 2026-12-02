package engine

import (
	"strings"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
)

const (
	olderHeadOldSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	olderHeadNewSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func olderHeadPrompt(head string, comments []gh.Comment) string {
	stage := &stages.Stage{Name: "Review"}
	item := gh.ProjectItem{Number: 7, Title: "T", IsPR: true, LinkedPRHeadSHA: head}
	return buildCommentReviewPrompt(stage, item, comments, "")
}

var olderHeadTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestBuildCommentReviewPrompt_OlderHead_ThreadMarked(t *testing.T) {
	prompt := olderHeadPrompt(olderHeadNewSHA, []gh.Comment{{
		Author: "alice", Body: "finding", CreatedAt: olderHeadTime,
		Path: "a.go", Line: 3, ReviewThreadID: "RT_1", CommitOID: olderHeadOldSHA,
		DiffHunk: "@@ -1 +1 @@",
	}})
	want := "**Written against commit:** " + shortSHA(olderHeadOldSHA) + " (not the current head " + shortSHA(olderHeadNewSHA) + ")"
	if !strings.Contains(prompt, want) {
		t.Fatalf("expected %q in prompt:\n%s", want, prompt)
	}
	if strings.Index(prompt, want) > strings.Index(prompt, "**Diff context:**") {
		t.Error("marking should come before the diff hunk")
	}
}

func TestBuildCommentReviewPrompt_OlderHead_BotBodyAndPlainMarked(t *testing.T) {
	for name, author := range map[string]string{"bot": "pruefer[bot]", "human": "alice"} {
		prompt := olderHeadPrompt(olderHeadNewSHA, []gh.Comment{{
			ID: "review-body:1", Author: author, Body: "body finding", CreatedAt: olderHeadTime, CommitOID: olderHeadOldSHA,
		}})
		if !strings.Contains(prompt, "**Written against commit:**") {
			t.Errorf("%s: expected marking in prompt:\n%s", name, prompt)
		}
	}
}

// FR-006: nothing is added at head, with no commit, or with an unknown head, and
// the output is byte-identical to a comment carrying no commit at all.
func TestBuildCommentReviewPrompt_OlderHead_SilentWhenNotOlder(t *testing.T) {
	base := gh.Comment{Author: "alice", Body: "finding", CreatedAt: olderHeadTime, Path: "a.go", Line: 3, ReviewThreadID: "RT_1", DiffHunk: "@@"}
	bot := gh.Comment{ID: "review-body:2", Author: "pruefer[bot]", Body: "x", CreatedAt: olderHeadTime}
	for name, tc := range map[string]struct {
		head, commit string
	}{
		"at head":      {olderHeadNewSHA, olderHeadNewSHA},
		"no commit":    {olderHeadNewSHA, ""},
		"unknown head": {"", olderHeadOldSHA},
	} {
		for _, c := range []gh.Comment{base, bot} {
			c.CommitOID = tc.commit
			got := olderHeadPrompt(tc.head, []gh.Comment{c})
			if strings.Contains(got, "Written against commit") {
				t.Errorf("%s: unexpected marking:\n%s", name, got)
			}
			c.CommitOID = ""
			if want := olderHeadPrompt(tc.head, []gh.Comment{c}); got != want {
				t.Errorf("%s: output differs from a comment with no commit", name)
			}
		}
	}
}

func TestBuildReviewBodyComments_CarriesReviewCommit(t *testing.T) {
	eng := reviewTestEngine(t, &mockGitHubClient{})
	item := gh.ProjectItem{
		Number: 10, Repo: "owner/repo",
		LinkedPRReviews: []gh.PRReview{
			{Author: "alice", State: "CHANGES_REQUESTED", Body: "fix it", DatabaseID: 556, CommitID: olderHeadOldSHA},
		},
	}
	comments := eng.buildReviewBodyComments(item)
	if len(comments) != 1 || comments[0].CommitOID != olderHeadOldSHA {
		t.Fatalf("expected the review commit on the synthetic comment, got %+v", comments)
	}
}
