package sim

import (
	"testing"
	"time"
)

// Sim twin of #2679 (ADR 2679): when a truncated event history leaves the
// Done-complete label time unknown, the archive scan anchors the grace period on
// the issue's closed time. The sim has no event log, so it models the
// consequence (the read fails with gh.ErrLabelTimeUnknown); the detection and
// GraphQL second source are proved at the github/ layer.
func closedDoneIssueLabelUnknown(t *testing.T, env *Env, closedAt time.Time) int {
	t.Helper()
	num := FileIssue(t, env, "done, label time unknown", "body", "Done", "stage:Done:complete")
	sm := env.Sim.Sim()
	if err := sm.CloseIssue(env.Owner, env.Repo, num); err != nil {
		t.Fatalf("CloseIssue: %v", err)
	}
	sm.SeedClosedAt(env.OwnerRepo, num, closedAt)
	sm.SeedLabelTimeUnknown(env.OwnerRepo, num, "stage:Done:complete")
	return num
}

func TestArchiveScan_LabelTimeUnknown_ArchivesFromClosedAtOnlyAfterGrace(t *testing.T) {
	t.Parallel()
	env := archiveEnv(t)
	closedDoneIssueLabelUnknown(t, env, time.Now().Add(-time.Hour)) // inside the 24h grace
	RunPolls(t, env, 5)
	if archived(env) != 0 {
		t.Fatalf("archived inside the grace period")
	}

	env2 := archiveEnv(t)
	num := closedDoneIssueLabelUnknown(t, env2, time.Now().Add(-48*time.Hour))
	RunPolls(t, env2, 3)
	if archived(env2) != 1 {
		t.Fatalf("archived = %d after the grace period, want 1", archived(env2))
	}
	if got := issueReads(env2, num); got != 1 {
		t.Errorf("FetchIssue reads = %d, want 1", got)
	}
}

func TestArchiveScan_LabelTimeUnknown_NeutralisedNeverArchives(t *testing.T) {
	t.Parallel()
	env := archiveEnv(t)
	defer env.Engine.SetArchiveClosedAtFallbackDisabledForTest()()
	closedDoneIssueLabelUnknown(t, env, time.Now().Add(-48*time.Hour))
	RunPolls(t, env, 5)
	if archived(env) != 0 {
		t.Errorf("archived with the fallback neutralised (non-vacuity)")
	}
}
