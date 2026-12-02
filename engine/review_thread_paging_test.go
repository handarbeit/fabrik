package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
)

// lateThreads returns one unresolved comment per thread for threads
// firstIdx..firstIdx+n-1, the shape the paged item-details read delivers for
// threads past the 50th (#2645).
func lateThreads(firstIdx, n int) []gh.Comment {
	var out []gh.Comment
	for i := firstIdx; i < firstIdx+n; i++ {
		out = append(out, gh.Comment{
			ID: fmt.Sprintf("PRRC_%d", i), DatabaseID: 1000 + i, ReviewThreadID: fmt.Sprintf("RT_%d", i),
			Author: "reviewer", Body: fmt.Sprintf("finding %d", i), Path: "a.go", Line: i, FromPR: 10,
			CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		})
	}
	return out
}

// TestFeedbackGate_HoldsOnEveryThreadPastTheFirstPage: 85 threads, the oldest
// 50 resolved, so the item carries the 35 unresolved ones. The gate names all
// of them (SC-001, SC-007).
func TestFeedbackGate_HoldsOnEveryThreadPastTheFirstPage(t *testing.T) {
	eng := testEngineForMerge(t, landingClient())
	item := feedbackItem(func(i *gh.ProjectItem) {
		i.LinkedPRReviewThreadComments = lateThreads(50, 35)
		i.LinkedPRResolvedThreadCount = 50
	})
	pf := eng.unprocessedFeedback(item, true)
	if len(pf.Threads) != 35 {
		t.Fatalf("gate sees %d unresolved thread comments, want 35", len(pf.Threads))
	}
	if !eng.feedbackGateBlocks(item, true, "advance") {
		t.Error("gate did not hold with 35 unresolved threads")
	}
}

// TestBuildCommentReviewPrompt_ListsEveryUnresolvedThread and the omission
// note (FR-007/FR-010).
func TestBuildCommentReviewPrompt_ListsEveryUnresolvedThread(t *testing.T) {
	stage := &stages.Stage{Name: "Review"}
	item := gh.ProjectItem{Number: 7, Title: "t", IsPR: true}
	comments := lateThreads(50, 35)

	prompt := buildCommentReviewPrompt(stage, item, comments, "")
	for i := 50; i < 85; i++ {
		if !strings.Contains(prompt, fmt.Sprintf("[Thread: RT_%d]", i)) {
			t.Errorf("prompt lacks thread RT_%d", i)
		}
	}
	if strings.Contains(prompt, "review thread(s) on this PR were not read") {
		t.Error("omission note present although nothing was omitted")
	}

	item.LinkedPRThreadsOmitted = 12
	prompt = buildCommentReviewPrompt(stage, item, comments, "")
	if !strings.Contains(prompt, "12 review thread(s) on this PR were not read") {
		t.Errorf("prompt lacks the omission note:\n%s", prompt)
	}
}
