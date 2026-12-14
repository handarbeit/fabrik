package itemstate

import (
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

func TestMutationKind(t *testing.T) {
	cases := []struct {
		m    Mutation
		want string
	}{
		{WorkerEntered{}, KindWorkerEntered},
		{WorkerExited{}, KindWorkerExited},
		{LocalLockAcquired{}, KindLockAcquired},
		{LocalLockReleased{}, KindLockReleased},
		{LocalCommentAdded{}, KindLocalComment},
		{ItemDeepFetched{}, KindDeepFetch},
		{ShallowBoardItemUpdated{}, KindShallowBoard},
		{StatusRefreshed{}, KindStatusRefresh},
		{IssueCommentCreated{}, "issue-comment-created"},
		{PRHeadSHAUpdated{}, "pr-head-sha-updated"},
		{FromProbe{Inner: ItemDeepFetched{}}, KindDeepFetch},
		{FromLiveRead{Inner: WorkerEntered{}}, KindWorkerEntered},
		{nil, KindUnclassified},
	}
	for _, c := range cases {
		if got := mutationKind(c.m); got != c.want {
			t.Errorf("mutationKind(%T) = %q, want %q", c.m, got, c.want)
		}
	}
}

func TestChangeKindIsSetOnApply(t *testing.T) {
	s := NewStore(nil)
	item := testProjectItem(testRepo, 1)
	item.Status = "Plan"
	s.Apply(IssueOpened{Item: item})
	seen := collectChanges(s)

	s.Apply(WorkerEntered{Repo: testRepo, Number: 1, StageName: "Plan", StartedAt: time.Now()})
	s.Apply(FromProbe{Inner: ProbeBoardItemUpdated{Repo: testRepo, Number: 1, Item: gh.BoardProbeItem{Repo: testRepo, Number: 1, Status: "Validate"}}})
	moved := item
	moved.Status = "Implement"
	s.Apply(BoardReconciled{Items: []gh.ProjectItem{moved}})

	got := seen()
	want := []string{KindWorkerEntered, "probe-board-item-updated", KindBoardReconcile}
	if len(got) != len(want) {
		t.Fatalf("saw %d changes, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Kind != w {
			t.Errorf("change %d Kind = %q, want %q", i, got[i].Kind, w)
		}
	}
}
