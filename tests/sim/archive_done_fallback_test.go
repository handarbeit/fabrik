package sim

import (
	"testing"
	"time"
)

// Sim twin of #2677 (ADR 2677): when GitHub refuses the issue-events read for an
// issue with more than 10,000 events, the Done-archive scan anchors the grace
// period on the issue's closed time instead. The sim has no event log or 422
// body; the wire shape is covered at the github/ layer.
func closedDoneIssue(t *testing.T, env *Env, closedAt time.Time) int {
	t.Helper()
	num := FileIssue(t, env, "done, event history too large", "body", "Done", "stage:Done:complete")
	sm := env.Sim.Sim()
	if err := sm.CloseIssue(env.Owner, env.Repo, num); err != nil {
		t.Fatalf("CloseIssue: %v", err)
	}
	sm.SeedClosedAt(env.OwnerRepo, num, closedAt) // the archive decision compares real time
	sm.SeedEventHistoryTooLarge(env.OwnerRepo, num)
	return num
}

func issueReads(env *Env, num int) int {
	n := 0
	for _, e := range env.Sim.Log().ByMethod("FetchIssue") {
		if e.Args.Number == num {
			n++
		}
	}
	return n
}

func TestArchiveScan_EventHistoryTooLarge_ArchivesFromClosedAtOnlyAfterGrace(t *testing.T) {
	t.Parallel()
	env := archiveEnv(t)
	closedDoneIssue(t, env, time.Now().Add(-time.Hour)) // inside the 24h grace
	RunPolls(t, env, 5)
	if archived(env) != 0 {
		t.Fatalf("archived inside the grace period")
	}

	env2 := archiveEnv(t)
	num := closedDoneIssue(t, env2, time.Now().Add(-48*time.Hour))
	RunPolls(t, env2, 3)
	if archived(env2) != 1 {
		t.Fatalf("archived = %d after the grace period, want 1", archived(env2))
	}
	if got := issueReads(env2, num); got != 1 {
		t.Errorf("FetchIssue reads = %d, want 1", got)
	}
}

func TestArchiveScan_EventHistoryTooLarge_NeutralisedNeverArchives(t *testing.T) {
	t.Parallel()
	env := archiveEnv(t)
	defer env.Engine.SetArchiveClosedAtFallbackDisabledForTest()()
	closedDoneIssue(t, env, time.Now().Add(-48*time.Hour))
	RunPolls(t, env, 5)
	if archived(env) != 0 {
		t.Errorf("archived with the fallback neutralised (non-vacuity)")
	}
}
