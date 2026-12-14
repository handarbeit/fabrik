package sim

import (
	"testing"
	"time"

	"github.com/handarbeit/fabrik/engine"
)

// Sim twin of #2673 (ADR 2673): the Done-column archive scan must not re-read a
// Done item's label event history on every poll. A Done item whose
// completion-label applied time cannot be found backs off (and is never
// archived on); once the time is found it is read once and archives only after
// ArchiveAfter. The sim has no event log or pagination, so event-history size
// and the ETag cache are covered at the github/ layer, not here.
func archiveEnv(t *testing.T) *Env {
	t.Helper()
	return NewEnv(t, EnvOptions{
		Stages: smokeStages(),
		ConfigureCfg: func(c *engine.Config) {
			c.ArchiveAfter = 24 * time.Hour
			c.PollSeconds = 60 // githubRecheckInterval = 10m
		},
	})
}

// archiveReads counts the applied-time reads of the Done completion label, the
// archive scan's own read (other scans read other labels of the same item).
func archiveReads(env *Env) int {
	n := 0
	for _, e := range env.Sim.Log().ByMethod("FetchLabelAppliedAt") {
		if e.Args.Label == "stage:Done:complete" {
			n++
		}
	}
	return n
}

func archived(env *Env) int { return len(env.Sim.Log().ByMethod("ArchiveProjectItem")) }

func TestArchiveScan_UnknownTimeBacksOffAndNeverArchives(t *testing.T) {
	t.Parallel()
	env := archiveEnv(t)
	num := FileIssue(t, env, "done, label time unknown", "body", "Done", "stage:Done:complete")
	env.Sim.Sim().ForgetLabelAppliedAt(env.OwnerRepo, num, "stage:Done:complete")

	// Each RunPoll advances the sim clock by env.PollInterval.
	RunPolls(t, env, 1)
	first := archiveReads(env)
	if first != 1 {
		t.Fatalf("first poll read the applied time %d times, want 1", first)
	}
	missAt := env.Clock.Now()
	polls := 0
	for env.Clock.Now().Add(env.PollInterval).Before(missAt.Add(10 * time.Minute)) {
		RunPolls(t, env, 1)
		polls++
	}
	if polls == 0 {
		t.Fatalf("poll interval %s leaves no poll inside the 10m backoff", env.PollInterval)
	}
	if got := archiveReads(env); got != first {
		t.Errorf("reads inside the backoff = %d, want %d (no re-read)", got, first)
	}
	if archived(env) != 0 {
		t.Errorf("an item with an unknown applied time was archived")
	}

	// Once the backoff has elapsed the scan reads again; a found time inside the
	// grace period is cached and the item is not archived.
	env.Sim.Sim().SeedLabelAppliedAt(env.OwnerRepo, num, "stage:Done:complete", time.Now()) // the archive decision compares real time
	for i := 0; i < 10 && archiveReads(env) == first; i++ {
		RunPolls(t, env, 1)
	}
	afterFound := archiveReads(env)
	if afterFound != first+1 {
		t.Fatalf("reads after the backoff = %d, want %d", afterFound, first+1)
	}
	RunPolls(t, env, 8)
	if got := archiveReads(env); got != afterFound {
		t.Errorf("a found time was read again: %d reads, want %d", got, afterFound)
	}
	if archived(env) != 0 {
		t.Errorf("archived inside the grace period")
	}
}

func TestArchiveScan_NeutralisedBackoffRereadsEveryPoll(t *testing.T) {
	t.Parallel()
	env := archiveEnv(t)
	defer env.Engine.SetArchiveNotFoundBackoffDisabledForTest()()
	num := FileIssue(t, env, "done, label time unknown", "body", "Done", "stage:Done:complete")
	env.Sim.Sim().ForgetLabelAppliedAt(env.OwnerRepo, num, "stage:Done:complete")
	RunPolls(t, env, 4)
	if got := archiveReads(env); got < 4 {
		t.Errorf("with the backoff neutralised the item is read every poll: got %d reads, want >= 4", got)
	}
}
