package sim

import (
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

// Store-change early wakes (#2674, ADR 2674): a Store change the poll or worker
// itself caused requests no poll, while a change the engine must act on still
// does. Runs the production wake observer (UseBoardCacheForTest) over the real
// Store and board cache.

func wakeEnv(t *testing.T) (*Env, int) {
	t.Helper()
	env := NewEnv(t, EnvOptions{Stages: dependencyUnblockStages(), BoardCache: true})
	t.Cleanup(env.Engine.RegisterObservers())
	n := FileIssue(t, env, "wake subject", "A plain item.", "Specify")
	RunPolls(t, env, 2)
	drainWake(env)
	return env, n
}

func TestWakeReduction_NoOpStoreChangeRequestsNoPollButActionableOneDoes(t *testing.T) {
	t.Parallel()
	env, n := wakeEnv(t)
	repo := env.OwnerRepo
	_, _, _, base := env.Engine.WakeCountsForTest()
	// Counters include the earlier polls' own dispatches; compare deltas.
	baseEntered, baseLock := base["drop/worker-entered"], base["drop/local-lock-acquired"]

	// What a dispatch does to the Store: enter a worker and take the lock. The
	// dispatching poll is already running, so no early poll is wanted.
	env.Engine.ApplyStoreMutationForTest(itemstate.WorkerEntered{Repo: repo, Number: n, StageName: "Specify", StartedAt: time.Now()})
	env.Engine.ApplyStoreMutationForTest(itemstate.LocalLockAcquired{Repo: repo, Number: n, User: "me", AcquiredAt: time.Now()})
	if woken(env) {
		t.Fatal("a self-caused dispatch write requested an early poll")
	}
	_, _, _, suppressed := env.Engine.WakeCountsForTest()
	if suppressed["drop/worker-entered"]-baseEntered != 1 || suppressed["drop/local-lock-acquired"]-baseLock != 1 {
		t.Fatalf("suppressed = %v", suppressed)
	}

	// The worker finishing is something the engine acts on: it still wakes,
	// attributed to its kind rather than a generic "other".
	env.Engine.ApplyStoreMutationForTest(itemstate.WorkerExited{Repo: repo, Number: n})
	if !woken(env) {
		t.Fatal("a worker exit must still request an early poll")
	}
	requested, _, _, _ := env.Engine.WakeCountsForTest()
	if requested["store-change/other:worker-exited"] == 0 {
		t.Fatalf("worker exit not attributed to its kind: %v", requested)
	}
	if requested["store-change/other"] != 0 {
		t.Fatalf("bare store-change/other still counted: %v", requested)
	}

	// A human comment arrives (the webhook shape): it wakes.
	env.Engine.ApplyStoreMutationForTest(itemstate.IssueCommentCreated{Repo: repo, Number: n,
		Comment: gh.Comment{DatabaseID: 4242, Author: "a-human", Body: "please change this"}})
	if !woken(env) {
		t.Fatal("a human comment must request an early poll")
	}
}

// Non-vacuity: with a reduction neutralised, the same change wakes again.
func TestWakeReduction_NeutralisedReductionWakesAgain(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"worker-entered", "local-lock-acquired"} {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			env, n := wakeEnv(t)
			env.Engine.SetWakeReductionDisabledForTest(kind, true)
			repo := env.OwnerRepo
			switch kind {
			case "worker-entered":
				env.Engine.ApplyStoreMutationForTest(itemstate.WorkerEntered{Repo: repo, Number: n, StageName: "Specify", StartedAt: time.Now()})
			default:
				env.Engine.ApplyStoreMutationForTest(itemstate.LocalLockAcquired{Repo: repo, Number: n, User: "me", AcquiredAt: time.Now()})
			}
			if !woken(env) {
				t.Fatalf("%s did not wake with its reduction neutralised", kind)
			}
		})
	}
}
