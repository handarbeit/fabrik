package engine

import (
	"os"
	"strings"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

// wakeEngine is a test engine with a wake channel and the production wake
// policy and action-sequence observers subscribed to its store.
func wakeEngine(t *testing.T) (*Engine, chan struct{}) {
	t.Helper()
	eng := testEngine(t, &mockGitHubClient{}, &mockClaudeInvoker{})
	eng.cfg.PollSeconds = 60
	eng.wakeCh = make(chan struct{}, 64)
	eng.store.Subscribe(newWakeChObserverWithPolicy(eng.wakeCh, eng.wakePolicy()))
	eng.store.Subscribe(newActionSeqObserver(&eng.actionSeq))
	return eng, eng.wakeCh
}

func woke(ch chan struct{}) bool {
	select {
	case <-ch:
		drainWakeCh(ch)
		return true
	default:
		return false
	}
}

// seedWakeItem puts item n on the board with a worker and a lock, so a later
// WorkerExited / LocalLockReleased is a real change, and drains the wakes the
// seeding produced.
func seedWakeItem(eng *Engine, n int) {
	eng.store.Apply(itemstate.LocalStatusUpdated{Repo: "owner/repo", Number: n, NewStatus: "Plan"})
	eng.store.Apply(itemstate.WorkerEntered{Repo: "owner/repo", Number: n, StageName: "Plan", StartedAt: time.Now()})
	eng.store.Apply(itemstate.LocalLockAcquired{Repo: "owner/repo", Number: n, User: "me", AcquiredAt: time.Now()})
	eng.usage.counts = rollingCounts{}
	eng.usage.wakes.drain()
	drainWakeCh(eng.wakeCh)
}

func TestWakeAttribution_OtherIsNamedByMutationKind(t *testing.T) {
	eng, ch := wakeEngine(t)
	seedWakeItem(eng, 1)
	drainWakeCh(ch)
	eng.store.Apply(itemstate.WorkerExited{Repo: "owner/repo", Number: 1})
	eng.store.Apply(itemstate.LocalLockReleased{Repo: "owner/repo", Number: 1})
	s := eng.apiUsageSummary(20)
	for _, r := range []string{
		"store-change/other:worker-exited",
		"store-change/other:local-lock-released",
	} {
		if s.wakesReq[r] == 0 {
			t.Errorf("no wake counted under %q: %v", r, s.wakesReq)
		}
	}
	if s.wakesReq[wakeReasonStoreOther] != 0 {
		t.Errorf("bare %q still counted: %v", wakeReasonStoreOther, s.wakesReq)
	}
}

func TestWakeAttribution_EmptyKindIsTheNamedResidual(t *testing.T) {
	if got := storeOtherReason(""); got != "store-change/other:unclassified" {
		t.Fatalf("residual reason = %q", got)
	}
}

// FR-003: attribution alone changes no wake count. The sequence includes every
// reduced kind, so the comparison is only equal if each reduction suppresses
// exactly the wakes it claims and attribution loses or invents none: with the
// reductions neutralised every change requests a wake, and with them on the
// requested wakes plus the suppressed ones must add up to the same total, per
// reason for the kept kinds.
func TestWakeAttribution_TotalsMatchWithoutReductions(t *testing.T) {
	type result struct {
		requested  map[string]int64
		suppressed map[string]int64
	}
	run := func(reduce bool) result {
		eng, ch := wakeEngine(t)
		if !reduce {
			eng.SetWakeReductionDisabledForTest("", true)
		}
		seedWakeItem(eng, 1)
		drainWakeCh(ch)
		eng.store.Apply(itemstate.WorkerExited{Repo: "owner/repo", Number: 1})
		eng.store.Apply(itemstate.LocalLockReleased{Repo: "owner/repo", Number: 1})
		// The reduced kinds: a dispatch write pair and the engine's own comment.
		eng.store.Apply(itemstate.WorkerEntered{Repo: "owner/repo", Number: 1, StageName: "Plan", StartedAt: time.Now()})
		eng.store.Apply(itemstate.LocalLockAcquired{Repo: "owner/repo", Number: 1, User: "me", AcquiredAt: time.Now()})
		eng.store.Apply(itemstate.LocalCommentAdded{Repo: "owner/repo", Number: 1, Comment: gh.Comment{DatabaseID: 9, Author: "bot", Body: "x"}})
		eng.store.Apply(itemstate.IssueLabeled{Repo: "owner/repo", Number: 1, Label: "fabrik:yolo"})
		s := eng.apiUsageSummary(50)
		return result{requested: s.wakesReq, suppressed: s.wakeSuppressed}
	}
	on, off := run(true), run(false)

	if len(off.suppressed) != 0 {
		t.Fatalf("neutralised reductions still suppressed wakes: %v", off.suppressed)
	}
	var suppressed int64
	for _, v := range on.suppressed {
		suppressed += v
	}
	if suppressed == 0 {
		t.Fatalf("no reduced kind was suppressed with reductions on: the sequence proves nothing (%v)", on.requested)
	}
	var onTotal, offTotal int64
	for _, v := range on.requested {
		onTotal += v
	}
	for _, v := range off.requested {
		offTotal += v
	}
	if onTotal+suppressed != offTotal {
		t.Fatalf("requested %d + suppressed %d != %d wakes with reductions neutralised", onTotal, suppressed, offTotal)
	}
	// Per reason, the reasons the reductions do not touch are identical.
	for _, r := range []string{
		"store-change/other:worker-exited",
		"store-change/other:local-lock-released",
		wakeReasonStoreEngine,
	} {
		if on.requested[r] != off.requested[r] {
			t.Errorf("%s: %d with reductions, %d without", r, on.requested[r], off.requested[r])
		}
	}
}

func TestWakeReduction_SelfCausedDispatchWritesDoNotWake(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  string
		apply func(eng *Engine)
	}{
		{"worker-entered", itemstate.KindWorkerEntered, func(eng *Engine) {
			eng.store.Apply(itemstate.WorkerEntered{Repo: "owner/repo", Number: 1, StageName: "Plan", StartedAt: time.Now()})
		}},
		{"lock-acquired", itemstate.KindLockAcquired, func(eng *Engine) {
			eng.store.Apply(itemstate.LocalLockAcquired{Repo: "owner/repo", Number: 1, User: "me", AcquiredAt: time.Now()})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, ch := wakeEngine(t)
			seedWakeItem(eng, 1)
			drainWakeCh(ch)
			tc.apply(eng)
			if woke(ch) {
				t.Fatalf("%s requested a wake", tc.kind)
			}
			if got := eng.apiUsageSummary(20).wakeSuppressed["drop/"+tc.kind]; got != 1 {
				t.Fatalf("suppressed counter = %d", got)
			}
			// Neutralised: the wake reappears.
			eng.SetWakeReductionDisabledForTest(tc.kind, true)
			eng.store.Apply(itemstate.WorkerExited{Repo: "owner/repo", Number: 1})
			drainWakeCh(ch)
			eng.store.Apply(itemstate.LocalLockReleased{Repo: "owner/repo", Number: 1})
			drainWakeCh(ch)
			tc.apply(eng)
			if !woke(ch) {
				t.Fatalf("%s did not wake with its reduction neutralised", tc.kind)
			}
		})
	}
}

func TestWakeReduction_CoalescedKindsRecordADeadlineInsteadOfWaking(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change itemstate.Change
	}{
		{"deep-fetch", itemstate.Change{Repo: "owner/repo", Number: 7, Kind: itemstate.KindDeepFetch, Fields: itemstate.LinkedPRChanged}},
		{"local-comment", itemstate.Change{Repo: "owner/repo", Number: 7, Kind: itemstate.KindLocalComment, Fields: itemstate.CommentsChanged}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, ch := wakeEngine(t)
			seedWakeItem(eng, 7)
			drainWakeCh(ch)
			obs := newWakeChObserverWithPolicy(ch, eng.wakePolicy())
			obs.OnChange(tc.change, itemstate.Snapshot{})
			if woke(ch) {
				t.Fatal("coalesced kind requested a wake")
			}
			due := eng.earliestTimerDeadline(eng.now())
			if due.IsZero() {
				t.Fatal("no deadline recorded for the coalesced change")
			}
			if d := due.Sub(eng.now()); d > eng.pollInterval() {
				t.Fatalf("deadline %v is later than one configured interval %v (R3)", d, eng.pollInterval())
			}
			if got := eng.apiUsageSummary(20).wakeSuppressed["coalesce/"+tc.change.Kind]; got != 1 {
				t.Fatalf("suppressed counter = %d", got)
			}

			eng.SetWakeReductionDisabledForTest(tc.change.Kind, true)
			obs.OnChange(tc.change, itemstate.Snapshot{})
			if !woke(ch) {
				t.Fatal("neutralised reduction did not wake")
			}
		})
	}
}

// The mask: a suppressible kind that also carries a wake bit outside its
// allowed set is something else too, and still wakes.
func TestWakeReduction_ExtraWakeBitKeepsTheWake(t *testing.T) {
	eng, ch := wakeEngine(t)
	obs := newWakeChObserverWithPolicy(ch, eng.wakePolicy())
	obs.OnChange(itemstate.Change{Repo: "owner/repo", Number: 1, Kind: itemstate.KindWorkerEntered,
		Fields: itemstate.WorkerLifecycleChanged | itemstate.StatusChanged}, itemstate.Snapshot{})
	if !woke(ch) {
		t.Fatal("worker-entered carrying StatusChanged must wake")
	}
	obs.OnChange(itemstate.Change{Repo: "owner/repo", Number: 1, Kind: itemstate.KindDeepFetch,
		Fields: itemstate.LinkedPRChanged | itemstate.StatusChanged}, itemstate.Snapshot{})
	if !woke(ch) {
		t.Fatal("deep-fetch carrying StatusChanged must wake")
	}
}

// Webhook and engine label/status origins are never reduced, whatever their kind.
func TestWakeReduction_OnlyOriginOtherIsReduced(t *testing.T) {
	eng, ch := wakeEngine(t)
	obs := newWakeChObserverWithPolicy(ch, eng.wakePolicy())
	for _, o := range []itemstate.ChangeOrigin{itemstate.OriginWebhook, itemstate.OriginEngine} {
		obs.OnChange(itemstate.Change{Repo: "owner/repo", Number: 1, Kind: itemstate.KindWorkerEntered,
			Fields: itemstate.WorkerLifecycleChanged, Origin: o}, itemstate.Snapshot{})
		if !woke(ch) {
			t.Fatalf("origin %v was reduced", o)
		}
	}
}

// Kept kinds keep waking.
func TestWakeReduction_ActionableKindsStillWake(t *testing.T) {
	eng, ch := wakeEngine(t)
	seedWakeItem(eng, 1)
	drainWakeCh(ch)
	for name, apply := range map[string]func(){
		"worker-exited": func() { eng.store.Apply(itemstate.WorkerExited{Repo: "owner/repo", Number: 1}) },
		"column move": func() {
			eng.store.Apply(itemstate.LocalStatusUpdated{Repo: "owner/repo", Number: 1, NewStatus: "Implement"})
		},
		"human comment": func() {
			eng.store.Apply(itemstate.IssueCommentCreated{Repo: "owner/repo", Number: 1, Comment: gh.Comment{DatabaseID: 9, Author: "human", Body: "hi"}})
		},
		"label": func() { eng.store.Apply(itemstate.IssueLabeled{Repo: "owner/repo", Number: 1, Label: "fabrik:yolo"}) },
	} {
		apply()
		if !woke(ch) {
			t.Errorf("%s did not wake", name)
		}
	}
}

// A suppressed wake changes nothing for admission: the item still reaches
// cycleSet (the mayNeedWork observer reads the unedited Change).
func TestWakeReduction_DoesNotChangeCycleSetAdmission(t *testing.T) {
	eng, ch := wakeEngine(t)
	eng.store.Subscribe(newMayNeedWorkObserver(&eng.mayNeedWorkMu, &eng.mayNeedWork))
	seedWakeItem(eng, 3)
	drainWakeCh(ch)
	eng.mayNeedWorkMu.Lock()
	eng.mayNeedWork = map[string]bool{}
	eng.mayNeedWorkMu.Unlock()
	eng.store.Apply(itemstate.LocalLockAcquired{Repo: "owner/repo", Number: 3, User: "me", AcquiredAt: time.Now()})
	if woke(ch) {
		t.Fatal("lock-acquired woke")
	}
	eng.mayNeedWorkMu.Lock()
	defer eng.mayNeedWorkMu.Unlock()
	if !eng.mayNeedWork["owner/repo#3"] {
		t.Fatal("suppressing the wake dropped the item from cycleSet")
	}
}

// Every reduction has a documented, non-empty rationale and a kind that the
// store can really produce.
func TestWakeRulesAreDocumentedAndReachable(t *testing.T) {
	adr, err := os.ReadFile("../adrs/2674-store-change-wake-attribution-and-reduction.md")
	if err != nil {
		t.Fatalf("ADR 2674 is missing: %v", err)
	}
	producible := map[string]bool{}
	for _, m := range []itemstate.Mutation{
		itemstate.WorkerEntered{}, itemstate.LocalLockAcquired{}, itemstate.ItemDeepFetched{}, itemstate.LocalCommentAdded{},
	} {
		producible[itemstate.MutationKindForTest(m)] = true
	}
	for _, kind := range wakeKindsWithRules() {
		if !producible[kind] {
			t.Errorf("rule %q names a kind no mutation type produces", kind)
		}
		r := wakeRules[kind]
		if strings.TrimSpace(r.why) == "" || r.disposition == wakeKeep {
			t.Errorf("rule %q has no rationale or is a no-op", kind)
		}
		if r.allowed&^wakeChFlags != 0 {
			t.Errorf("rule %q allows bits that never wake", kind)
		}
		if !strings.Contains(string(adr), "`"+kind+"`") {
			t.Errorf("ADR 2674 does not list kind %q", kind)
		}
	}
}

// ---- idle wake polls ----

func TestWakePollOutcome_IdlePollIsCountedProductiveIsNot(t *testing.T) {
	eng, ch := wakeEngine(t)
	seedWakeItem(eng, 1)
	drainWakeCh(ch)

	eng.store.Apply(itemstate.WorkerExited{Repo: "owner/repo", Number: 1})
	reasons := eng.noteWakeReceived(false)
	before := eng.actionSeq.Load()
	// the poll does nothing
	eng.noteWakePollOutcome(reasons, eng.actionSeq.Load() != before)
	if got := eng.apiUsageSummary(20).wakeIdle["store-change/other:worker-exited"]; got != 1 {
		t.Fatalf("idle wake polls = %d, want 1", got)
	}

	eng.store.Apply(itemstate.LocalLockReleased{Repo: "owner/repo", Number: 1})
	reasons = eng.noteWakeReceived(false)
	before = eng.actionSeq.Load()
	eng.store.Apply(itemstate.WorkerEntered{Repo: "owner/repo", Number: 1, StageName: "Plan", StartedAt: time.Now()}) // a dispatch
	eng.noteWakePollOutcome(reasons, eng.actionSeq.Load() != before)
	if got := eng.apiUsageSummary(20).wakeIdle["store-change/other:local-lock-released"]; got != 0 {
		t.Fatalf("a dispatching poll was counted idle: %d", got)
	}
}

func TestWakePollOutcome_GateDecisionIsWork(t *testing.T) {
	eng, _ := wakeEngine(t)
	before := eng.actionSeq.Load()
	eng.noteGateHold(gh.ProjectItem{Number: 1, Repo: "owner/repo"}, "ci", "waiting", nil)
	if eng.actionSeq.Load() == before {
		t.Fatal("a recorded gate hold is not counted as engine work")
	}
}

// A poll that only re-confirms a standing hold, or clears a hold that is not
// there, did nothing: counting it as work would bias idle_wake_polls toward busy
// on any board with one item waiting on CI or review (#2674 review).
func TestWakePollOutcome_GateReconfirmationIsNotWork(t *testing.T) {
	eng, _ := wakeEngine(t)
	item := gh.ProjectItem{Number: 1, Repo: "owner/repo"}
	// A first sighting of an item with no hold: a clear changes nothing.
	eng.store.Apply(itemstate.LocalStatusUpdated{Repo: "owner/repo", Number: 1, NewStatus: "Validate"})
	before := eng.actionSeq.Load()
	eng.noteGateClear(item, "ci")
	if eng.actionSeq.Load() != before {
		t.Fatal("clearing a hold that was not held counted as engine work")
	}

	eng.noteGateHold(item, "ci", "waiting", nil) // a new hold: work
	before = eng.actionSeq.Load()
	eng.noteGateHold(item, "ci", "waiting", nil) // re-confirmation: not work
	if eng.actionSeq.Load() != before {
		t.Fatal("re-confirming a standing hold counted as engine work")
	}
	eng.noteGateHold(item, "ci", "failing", nil) // reason changed: work
	if eng.actionSeq.Load() == before {
		t.Fatal("a hold with a changed reason was not counted as engine work")
	}
	before = eng.actionSeq.Load()
	eng.noteGateClear(item, "review") // another gate's clear: not work
	if eng.actionSeq.Load() != before {
		t.Fatal("clearing another gate's hold counted as engine work")
	}
	eng.noteGateClear(item, "ci") // removes the standing hold: work
	if eng.actionSeq.Load() == before {
		t.Fatal("clearing a standing hold was not counted as engine work")
	}
}

func TestWakePollOutcome_DroppedWakeIsNeverCredited(t *testing.T) {
	eng, _ := wakeEngine(t)
	eng.requestWake(wakeReasonTrialCI)
	if reasons := eng.noteWakeReceived(true); reasons != nil {
		t.Fatalf("a dropped wake returned reasons %v", reasons)
	}
	if got := eng.apiUsageSummary(20).wakeIdle; len(got) != 0 {
		t.Fatalf("idle = %v", got)
	}
}

// ---- reporting ----

func TestAPIUsage_LogLineAndHealthCarryWakeReasons(t *testing.T) {
	eng, ch := wakeEngine(t)
	seedWakeItem(eng, 1)
	drainWakeCh(ch)
	eng.store.Apply(itemstate.WorkerExited{Repo: "owner/repo", Number: 1})
	eng.store.Apply(itemstate.LocalLockAcquired{Repo: "owner/repo", Number: 1, User: "me", AcquiredAt: time.Now()})
	eng.noteWakePollOutcome(eng.noteWakeReceived(false), false)

	line := eng.apiUsageLogLine()
	for _, want := range []string{"requested ", "store-change/other:worker-exited=", "idle ", "suppressed ", "drop/local-lock-acquired="} {
		if !strings.Contains(line, want) {
			t.Errorf("[api-usage] line lacks %q: %s", want, line)
		}
	}
}

func TestAPIUsage_EmptyNewWakeMapsStayOutOfHealth(t *testing.T) {
	if nilIfEmpty(map[string]int64{}) != nil {
		t.Fatal("empty map must serialise as absent")
	}
	if nilIfEmpty(map[string]int64{"a": 1})["a"] != 1 {
		t.Fatal("non-empty map lost")
	}
}
