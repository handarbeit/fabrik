package engine

import (
	"errors"
	"strings"
	"testing"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
)

func threadComment(id, thread, author string, outdated bool) gh.Comment {
	return gh.Comment{ID: id, ReviewThreadID: thread, Author: author, IsOutdated: outdated, Body: "finding " + id}
}

func TestHeldExpectedReviewerThreads(t *testing.T) {
	declared := []string{"handarbeit-pruefer"}
	cases := []struct {
		name      string
		comments  []gh.Comment
		declared  []string
		threads   int
		reviewers []string
		heldIDs   []string
	}{
		{"bot suffix matches", []gh.Comment{threadComment("1", "T1", "handarbeit-pruefer[bot]", false)}, declared, 1, []string{"handarbeit-pruefer[bot]"}, []string{"1"}},
		{"bare handle matches", []gh.Comment{threadComment("1", "T1", "handarbeit-pruefer", false)}, declared, 1, []string{"handarbeit-pruefer"}, []string{"1"}},
		{"reply-only does not count", []gh.Comment{
			threadComment("1", "T1", "alice", false),
			threadComment("2", "T1", "handarbeit-pruefer[bot]", false),
		}, declared, 0, nil, nil},
		{"human opener does not count", []gh.Comment{threadComment("1", "T1", "alice", false)}, declared, 0, nil, nil},
		{"outdated does not count", []gh.Comment{threadComment("1", "T1", "handarbeit-pruefer[bot]", true)}, declared, 0, nil, nil},
		{"no declared reviewers", []gh.Comment{threadComment("1", "T1", "handarbeit-pruefer[bot]", false)}, nil, 0, nil, nil},
		{"comment without thread id ignored", []gh.Comment{threadComment("1", "", "handarbeit-pruefer[bot]", false)}, declared, 0, nil, nil},
		{"two threads one reviewer, replies kept", []gh.Comment{
			threadComment("1", "T1", "handarbeit-pruefer[bot]", false),
			threadComment("2", "T2", "handarbeit-pruefer[bot]", false),
			threadComment("3", "T1", "alice", false),
		}, declared, 2, []string{"handarbeit-pruefer[bot]"}, []string{"1", "2", "3"}},
		{"two reviewers", []gh.Comment{
			threadComment("1", "T1", "a[bot]", false),
			threadComment("2", "T2", "b", false),
			threadComment("3", "T3", "a", false),
		}, []string{"a", "b"}, 3, []string{"a[bot]", "b"}, []string{"1", "2", "3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			held, threads, reviewers := heldExpectedReviewerThreads(tc.comments, tc.declared)
			if threads != tc.threads {
				t.Fatalf("threads = %d, want %d", threads, tc.threads)
			}
			if strings.Join(reviewers, ",") != strings.Join(tc.reviewers, ",") {
				t.Fatalf("reviewers = %v, want %v", reviewers, tc.reviewers)
			}
			var ids []string
			for _, c := range held {
				ids = append(ids, c.ID)
			}
			if strings.Join(ids, ",") != strings.Join(tc.heldIDs, ",") {
				t.Fatalf("held = %v, want %v", ids, tc.heldIDs)
			}
		})
	}
}

func TestDescribeThreadHold(t *testing.T) {
	got := describeThreadHold(3, []string{"handarbeit-pruefer[bot]"})
	if !strings.Contains(got, "3 unresolved review thread(s)") || !strings.Contains(got, "handarbeit-pruefer[bot]") {
		t.Fatalf("reason = %q", got)
	}
}

func TestMergeHeldThreadComments_DedupsByID(t *testing.T) {
	base := []gh.Comment{{ID: "1"}}
	got := mergeHeldThreadComments(base, []gh.Comment{{ID: "1"}, {ID: "2"}, {ID: "2"}})
	if len(got) != 2 || got[1].ID != "2" {
		t.Fatalf("got %+v", got)
	}
	if got := mergeHeldThreadComments(nil, nil); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func threadHoldStage(authority string, expected []string) *stages.Stage {
	wait := true
	st := &stages.Stage{Name: "Review", WaitForReviews: &wait, ReviewAuthority: authority}
	if expected != nil {
		st.ExpectedReviewers = &expected
	}
	return st
}

// threadHoldEngine returns an engine whose live item read returns threads and counts
// the reads.
func threadHoldEngine(t *testing.T, threads []gh.Comment, omitted int, readErr error) (*Engine, *int) {
	t.Helper()
	client := &mockGitHubClient{}
	reads := 0
	client.fetchItemDetailsFn = func(item *gh.ProjectItem) error {
		reads++
		if readErr != nil {
			return readErr
		}
		item.LinkedPRReviewThreadComments = threads
		item.LinkedPRThreadsOmitted = omitted
		return nil
	}
	return testEngine(t, client, &mockClaudeInvoker{}), &reads
}

func TestExpectedReviewerThreadHold_GatesBeforeAnyRead(t *testing.T) {
	threads := []gh.Comment{threadComment("1", "T1", "handarbeit-pruefer[bot]", false)}
	item := gh.ProjectItem{Number: 7}
	cases := []struct {
		name  string
		stage *stages.Stage
	}{
		{"advisory", threadHoldStage("advisory", []string{"handarbeit-pruefer"})},
		{"unset authority", threadHoldStage("", []string{"handarbeit-pruefer"})},
		{"no declared reviewers", threadHoldStage("authoritative", nil)},
		{"explicitly none expected", threadHoldStage("authoritative", []string{})},
		{"no wait_for_reviews", &stages.Stage{Name: "Review", ReviewAuthority: "authoritative", ExpectedReviewers: &[]string{"handarbeit-pruefer"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, reads := threadHoldEngine(t, threads, 0, nil)
			if h := eng.expectedReviewerThreadHold(item, tc.stage); h.Blocked {
				t.Fatalf("held: %+v", h)
			}
			if *reads != 0 {
				t.Fatalf("made %d live reads, want 0", *reads)
			}
		})
	}
}

func TestExpectedReviewerThreadHold_Authoritative(t *testing.T) {
	stage := threadHoldStage("authoritative", []string{"handarbeit-pruefer"})
	item := gh.ProjectItem{Number: 7}
	held := []gh.Comment{
		threadComment("1", "T1", "handarbeit-pruefer[bot]", false),
		threadComment("2", "T2", "handarbeit-pruefer[bot]", false),
	}

	t.Run("holds and names count and reviewer", func(t *testing.T) {
		eng, reads := threadHoldEngine(t, held, 0, nil)
		h := eng.expectedReviewerThreadHold(item, stage)
		if !h.Blocked || len(h.Comments) != 2 {
			t.Fatalf("verdict %+v", h)
		}
		if !strings.Contains(h.Reason, "2 unresolved review thread(s)") || !strings.Contains(h.Reason, "handarbeit-pruefer") {
			t.Fatalf("reason %q", h.Reason)
		}
		if *reads != 1 {
			t.Fatalf("reads = %d", *reads)
		}
	})
	t.Run("clear when none held", func(t *testing.T) {
		eng, _ := threadHoldEngine(t, []gh.Comment{threadComment("1", "T1", "alice", false)}, 0, nil)
		if h := eng.expectedReviewerThreadHold(item, stage); h.Blocked {
			t.Fatalf("held: %+v", h)
		}
	})
	t.Run("read failure holds", func(t *testing.T) {
		eng, _ := threadHoldEngine(t, nil, 0, errors.New("boom"))
		h := eng.expectedReviewerThreadHold(item, stage)
		if !h.Blocked || len(h.Comments) != 0 || !strings.Contains(h.Reason, "unreadable") {
			t.Fatalf("verdict %+v", h)
		}
	})
	t.Run("omitted threads hold", func(t *testing.T) {
		eng, _ := threadHoldEngine(t, nil, 4, nil)
		h := eng.expectedReviewerThreadHold(item, stage)
		if !h.Blocked || !strings.Contains(h.Reason, "4 review thread(s) were not read") {
			t.Fatalf("verdict %+v", h)
		}
	})
	t.Run("seam off", func(t *testing.T) {
		eng, reads := threadHoldEngine(t, held, 0, nil)
		eng.SetReviewThreadHoldDisabledForTest(true)
		if h := eng.expectedReviewerThreadHold(item, stage); h.Blocked || *reads != 0 {
			t.Fatalf("verdict %+v reads %d", h, *reads)
		}
	})
	t.Run("review-authority label override to advisory", func(t *testing.T) {
		eng, reads := threadHoldEngine(t, held, 0, nil)
		it := item
		it.Labels = []string{"review-authority:advisory"}
		if h := eng.expectedReviewerThreadHold(it, stage); h.Blocked || *reads != 0 {
			t.Fatalf("verdict %+v reads %d", h, *reads)
		}
	})
	t.Run("expected-reviewers none label override", func(t *testing.T) {
		eng, reads := threadHoldEngine(t, held, 0, nil)
		it := item
		it.Labels = []string{"expected-reviewers:none"}
		if h := eng.expectedReviewerThreadHold(it, stage); h.Blocked || *reads != 0 {
			t.Fatalf("verdict %+v reads %d", h, *reads)
		}
	})
}
