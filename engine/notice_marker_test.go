package engine

import (
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/stages"
)

func TestIsPrueferDiffNotice(t *testing.T) {
	const full = "<!-- pruefer:diff-too-large:0123456789abcdef0123456789abcdef01234567 -->"
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"marker only", "<!-- pruefer:diff-too-large:deadbeef -->", true},
		{"prose then marker", "Pruefer skipped this.\n\n" + full, true},
		{"full sha", full, true},
		{"uppercase hex", "x\n<!-- pruefer:diff-too-large:DEADBEEF -->", true},
		{"trailing newline", "x\n" + full + "\n", true},
		{"trailing CRLF", "x\r\n" + full + "\r\n", true},
		{"trailing blank lines and spaces", "x\n" + full + "  \n\n\n", true},
		{"empty body", "", false},
		{"no marker", "Pruefer skipped this.", false},
		{"marker mid-body", full + "\nmore text", false},
		{"text after marker on same line", full + " trailing", false},
		{"text before marker on same line", "see " + full, false},
		{"repeated marker", full + "\n" + full, false},
		{"prose mentions marker, real one last", "quote: <!-- pruefer:diff-too-large:deadbeef -->\n" + full, false},
		{"empty id", "x\n<!-- pruefer:diff-too-large: -->", false},
		{"non-hex id", "x\n<!-- pruefer:diff-too-large:sha1xyz -->", false},
		{"too short id", "x\n<!-- pruefer:diff-too-large:abc123 -->", false},
		{"too long id", "x\n<!-- pruefer:diff-too-large:" + full + " -->", false},
		{"wrong case", "x\n<!-- Pruefer:diff-too-large:deadbeef -->", false},
		{"extra spaces in delimiters", "x\n<!--  pruefer:diff-too-large:deadbeef  -->", false},
		{"different marker", "x\n<!-- pruefer:findings inline=0 body=0 coverage=complete -->", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isPrueferDiffNotice(c.body); got != c.want {
				t.Errorf("isPrueferDiffNotice(%q) = %v, want %v", c.body, got, c.want)
			}
		})
	}
}

// The notice rule has its own seam, independent of the #2552 one.
func TestPrueferNoticeRule_Seam(t *testing.T) {
	reviewers := []string{"handarbeit-pruefer"}
	validate := &stages.Stage{Name: "Validate", Order: 4, Prompt: "validate", ExpectedReviewers: &reviewers}
	eng := testEngineWithStages(t, landingClient(), []*stages.Stage{
		{Name: "Implement", Order: 3, Prompt: "implement"},
		validate,
		{Name: "Done", Order: 6, Prompt: "done"},
	})
	cm := botComment("IC_1", 901, "handarbeit-pruefer[bot]")
	cm.Body = prueferNoticeBody
	cm.CreatedAt = time.Now()
	item := feedbackItem(func(i *gh.ProjectItem) {
		i.Status = "Validate"
		i.LinkedPRNumber = 34
		i.Comments = []gh.Comment{cm}
	})
	eng.store.Apply(itemstate.IssueOpened{Item: item})

	if got := eng.findNewComments(item); len(got) != 0 {
		t.Fatalf("notice reported as feedback with the rule on: %v", got)
	}
	eng.SetPrueferNoticeRuleDisabledForTest(true)
	if got := eng.findNewComments(item); len(got) != 1 {
		t.Fatalf("seam on must restore the notice as feedback, got %v", got)
	}
	eng.SetPrueferNoticeRuleDisabledForTest(false)
	eng.SetBotCommentRuleDisabledForTest(true)
	if got := eng.findNewComments(item); len(got) != 1 {
		t.Fatalf("the #2552 seam opts every bot in without the notice rule, got %v", got)
	}
}
