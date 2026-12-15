package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

func TestSettleArchiveDoneItems_PastGracePeriod_Archives(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	appliedAt := time.Now().Add(-25 * time.Hour)
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return appliedAt, nil
	}

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 1, ItemID: "PVTI_1", Repo: "owner/repo",
		Status: "Done", Labels: []string{"stage:Done:complete"},
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.archiveProjectItemCalls) != 1 {
		t.Fatalf("expected 1 archive call, got %d", len(client.archiveProjectItemCalls))
	}
	if client.archiveProjectItemCalls[0].projectID != "PVT_1" || client.archiveProjectItemCalls[0].itemID != "PVTI_1" {
		t.Errorf("unexpected archive call: %+v", client.archiveProjectItemCalls[0])
	}
}

func TestSettleArchiveDoneItems_WithinGracePeriod_NotArchivedAndCached(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	appliedAt := time.Now().Add(-1 * time.Hour) // only 1h ago; grace period is 24h
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return appliedAt, nil
	}

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 2, ItemID: "PVTI_2", Repo: "owner/repo",
		Status: "Done", Labels: []string{"stage:Done:complete"},
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.archiveProjectItemCalls) != 0 {
		t.Fatalf("expected no archive call within grace period, got %d", len(client.archiveProjectItemCalls))
	}
	if len(client.fetchLabelAppliedAtCalls) != 1 {
		t.Fatalf("expected exactly 1 FetchLabelAppliedAt call, got %d", len(client.fetchLabelAppliedAtCalls))
	}

	snap, err := eng.store.Get("owner/repo", 2)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	cached := snap.CooldownAt(archiveEligibleAtCooldownReason)
	wantEligibleAt := appliedAt.Add(24 * time.Hour)
	if cached.IsZero() || cached.Sub(wantEligibleAt).Abs() > time.Second {
		t.Errorf("expected cached eligible-at ~%v, got %v", wantEligibleAt, cached)
	}
}

func TestSettleArchiveDoneItems_MissingCompletionLabel_Skipped(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 3, ItemID: "PVTI_3", Repo: "owner/repo",
		Status: "Done", Labels: nil, // no stage:Done:complete
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.fetchLabelAppliedAtCalls) != 0 {
		t.Errorf("expected no FetchLabelAppliedAt call for item missing completion label, got %d", len(client.fetchLabelAppliedAtCalls))
	}
	if len(client.archiveProjectItemCalls) != 0 {
		t.Errorf("expected no archive call for item missing completion label, got %d", len(client.archiveProjectItemCalls))
	}
}

func TestSettleArchiveDoneItems_NonDoneColumn_Skipped(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 4, ItemID: "PVTI_4", Repo: "owner/repo",
		Status: "Implement", Labels: []string{"stage:Done:complete"}, // stray/impossible label, still must not archive
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.fetchLabelAppliedAtCalls) != 0 {
		t.Errorf("expected no FetchLabelAppliedAt call for item outside Done column, got %d", len(client.fetchLabelAppliedAtCalls))
	}
	if len(client.archiveProjectItemCalls) != 0 {
		t.Errorf("expected no archive call for item outside Done column, got %d", len(client.archiveProjectItemCalls))
	}
}

func TestSettleArchiveDoneItems_ArchiveDoneOff_DisablesScan(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.ArchiveDone = "off"
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return time.Now().Add(-48 * time.Hour), nil
	}

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 5, ItemID: "PVTI_5", Repo: "owner/repo",
		Status: "Done", Labels: []string{"stage:Done:complete"},
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.fetchLabelAppliedAtCalls) != 0 {
		t.Errorf("expected no FetchLabelAppliedAt call when ArchiveDone=off, got %d", len(client.fetchLabelAppliedAtCalls))
	}
	if len(client.archiveProjectItemCalls) != 0 {
		t.Errorf("expected no archive call when ArchiveDone=off, got %d", len(client.archiveProjectItemCalls))
	}
}

func TestSettleArchiveDoneItems_SecondPass_DoesNotRefetchLabelTimestamp(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return time.Now().Add(-1 * time.Hour), nil // within grace period both passes
	}

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 6, ItemID: "PVTI_6", Repo: "owner/repo",
		Status: "Done", Labels: []string{"stage:Done:complete"},
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)
	eng.settleArchiveDoneItems(board)

	if len(client.fetchLabelAppliedAtCalls) != 1 {
		t.Errorf("expected FetchLabelAppliedAt to be called exactly once across two poll passes, got %d", len(client.fetchLabelAppliedAtCalls))
	}
}

func TestSettleArchiveDoneItems_RestartSafety_SingleCallArchivesImmediately(t *testing.T) {
	// Simulates a fresh engine (no CooldownAt cache) observing an item whose
	// completion label was already applied long enough ago — mirrors what
	// happens across an engine restart. Must archive off a single
	// FetchLabelAppliedAt call, not require an extra full grace-period wait.
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return time.Now().Add(-48 * time.Hour), nil
	}

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 7, ItemID: "PVTI_7", Repo: "owner/repo",
		Status: "Done", Labels: []string{"stage:Done:complete"},
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.fetchLabelAppliedAtCalls) != 1 {
		t.Fatalf("expected exactly 1 FetchLabelAppliedAt call, got %d", len(client.fetchLabelAppliedAtCalls))
	}
	if len(client.archiveProjectItemCalls) != 1 {
		t.Fatalf("expected item to archive on the very next poll after restart, got %d archive calls", len(client.archiveProjectItemCalls))
	}
}

func TestSettleArchiveDoneItems_ZeroTimeAppliedAt_SkipsWithoutCaching(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.PollSeconds = 60 // githubRecheckInterval = 10m
	clk := &fakeClock{t: time.Now()}
	eng.SetClock(clk)
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return time.Time{}, nil // fail-open "not found yet" contract
	}

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 8, ItemID: "PVTI_8", Repo: "owner/repo",
		Status: "Done", Labels: []string{"stage:Done:complete"},
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.archiveProjectItemCalls) != 0 {
		t.Errorf("expected no archive call when label-applied-at is unknown, got %d", len(client.archiveProjectItemCalls))
	}

	snap, err := eng.store.Get("owner/repo", 8)
	if err == nil {
		if cached := snap.CooldownAt(archiveEligibleAtCooldownReason); !cached.IsZero() {
			t.Errorf("expected no eligible-at cached when label-applied-at is unknown, got %v", cached)
		}
	}

	// Backs off (#2673): further polls inside the interval make no read.
	for i := 0; i < 5; i++ {
		clk.t = clk.t.Add(time.Minute)
		eng.settleArchiveDoneItems(board)
	}
	if len(client.fetchLabelAppliedAtCalls) != 1 {
		t.Errorf("expected no re-read inside the backoff, got %d calls", len(client.fetchLabelAppliedAtCalls))
	}
	if len(client.archiveProjectItemCalls) != 0 {
		t.Errorf("unknown time must never archive, got %d archive calls", len(client.archiveProjectItemCalls))
	}
}

func archiveTestBoard(numbers ...int) *gh.ProjectBoard {
	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	for _, n := range numbers {
		board.Items = append(board.Items, gh.ProjectItem{
			Number: n, ItemID: fmt.Sprintf("PVTI_%d", n), Repo: "owner/repo",
			Status: "Done", Labels: []string{"stage:Done:complete"},
		})
	}
	return board
}

func archiveLogCapture(eng *Engine) func() []string {
	var mu sync.Mutex
	var lines []string
	eng.SetLogSinkForTest(func(_ int, _, msg string) { mu.Lock(); lines = append(lines, msg); mu.Unlock() })
	return func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), lines...) }
}

func countContaining(lines []string, sub string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

func TestArchiveScan_NotFoundBacksOffDoublesAndLogsOncePerEpisode(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.PollSeconds = 60 // base 10m
	clk := &fakeClock{t: time.Now()}
	eng.SetClock(clk)
	lines := archiveLogCapture(eng)
	client.fetchLabelAppliedAtFn = func(string, string, int, string) (time.Time, error) { return time.Time{}, nil }
	board := archiveTestBoard(30)

	for i := 0; i < 5; i++ { // every poll within 10m
		eng.settleArchiveDoneItems(board)
		clk.t = clk.t.Add(time.Minute)
	}
	if got := len(client.fetchLabelAppliedAtCalls); got != 1 {
		t.Fatalf("reads inside the first interval = %d, want 1", got)
	}

	clk.t = clk.t.Add(6 * time.Minute) // past 10m
	eng.settleArchiveDoneItems(board)
	if got := len(client.fetchLabelAppliedAtCalls); got != 2 {
		t.Fatalf("reads after the first interval = %d, want 2", got)
	}
	// Interval doubled to 20m: 15m later is still backed off, 21m later is not.
	clk.t = clk.t.Add(15 * time.Minute)
	eng.settleArchiveDoneItems(board)
	if got := len(client.fetchLabelAppliedAtCalls); got != 2 {
		t.Fatalf("read inside the doubled interval: %d calls, want 2", got)
	}
	clk.t = clk.t.Add(6 * time.Minute)
	eng.settleArchiveDoneItems(board)
	if got := len(client.fetchLabelAppliedAtCalls); got != 3 {
		t.Fatalf("reads after the doubled interval = %d, want 3", got)
	}
	if n := countContaining(lines(), "label time not found"); n != 1 {
		t.Errorf("episode log lines = %d, want exactly 1", n)
	}
	if len(client.archiveProjectItemCalls) != 0 {
		t.Errorf("unknown time archived an item")
	}

	// The cap holds: many misses never exceed archiveNotFoundBackoffCap.
	for i := 0; i < 20; i++ {
		eng.archive.recordMiss("x", clk.t, 10*time.Minute)
	}
	if _, d := eng.archive.recordMiss("x", clk.t, 10*time.Minute); d != archiveNotFoundBackoffCap {
		t.Errorf("interval = %s, want cap %s", d, archiveNotFoundBackoffCap)
	}
}

func TestArchiveScan_NeutralisedBackoffRereadsEveryPoll(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.PollSeconds = 60
	defer eng.SetArchiveNotFoundBackoffDisabledForTest()()
	client.fetchLabelAppliedAtFn = func(string, string, int, string) (time.Time, error) { return time.Time{}, nil }
	board := archiveTestBoard(31)
	for i := 0; i < 4; i++ {
		eng.settleArchiveDoneItems(board)
	}
	if got := len(client.fetchLabelAppliedAtCalls); got != 4 {
		t.Fatalf("with the backoff neutralised the item is read every poll: got %d calls, want 4", got)
	}
}

func TestArchiveScan_FoundAfterMissesCachesEndsEpisodeAndArchivesPastGrace(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.PollSeconds = 60
	clk := &fakeClock{t: time.Now()}
	eng.SetClock(clk)
	lines := archiveLogCapture(eng)
	found := false
	client.fetchLabelAppliedAtFn = func(string, string, int, string) (time.Time, error) {
		if !found {
			return time.Time{}, nil
		}
		return time.Now().Add(-1 * time.Hour), nil // within grace
	}
	board := archiveTestBoard(32)

	eng.settleArchiveDoneItems(board)
	found = true
	clk.t = clk.t.Add(11 * time.Minute)
	eng.settleArchiveDoneItems(board) // read again, found, cached
	for i := 0; i < 3; i++ {
		clk.t = clk.t.Add(time.Minute)
		eng.settleArchiveDoneItems(board)
	}
	if got := len(client.fetchLabelAppliedAtCalls); got != 2 {
		t.Fatalf("reads = %d, want 2 (one miss, one hit, then cached)", got)
	}
	if len(client.archiveProjectItemCalls) != 0 {
		t.Errorf("archived within the grace period")
	}
	if n := countContaining(lines(), "label time found"); n != 1 {
		t.Errorf("end-of-episode lines = %d, want 1", n)
	}
	snap, _ := eng.store.Get("owner/repo", 32)
	if snap.CooldownAt(archiveEligibleAtCooldownReason).IsZero() {
		t.Errorf("found time was not cached in the Store")
	}
}

func TestArchiveScan_FoundTimeSurvivesStoreEviction(t *testing.T) {
	run := func(t *testing.T, neutralise bool) int {
		client := &mockGitHubClient{}
		eng := testEngineWithStages(t, client, closedAdvanceStages())
		eng.cfg.ArchiveAfter = 24 * time.Hour
		if neutralise {
			defer eng.SetArchiveEligibleMemoDisabledForTest()()
		}
		client.fetchLabelAppliedAtFn = func(string, string, int, string) (time.Time, error) {
			return time.Now().Add(-1 * time.Hour), nil
		}
		board := archiveTestBoard(33)
		eng.settleArchiveDoneItems(board)
		eng.store.Remove("owner/repo", 33) // simulates a Store eviction between polls
		eng.settleArchiveDoneItems(board)
		return len(client.fetchLabelAppliedAtCalls)
	}
	if got := run(t, false); got != 1 {
		t.Errorf("with the memo: %d reads, want 1", got)
	}
	if got := run(t, true); got != 2 {
		t.Errorf("memo neutralised: %d reads, want 2 (non-vacuity)", got)
	}
}

func TestArchiveScan_ErrorHoldsForRecheckIntervalWithoutEpisodeLine(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.PollSeconds = 60
	clk := &fakeClock{t: time.Now()}
	eng.SetClock(clk)
	lines := archiveLogCapture(eng)
	client.fetchLabelAppliedAtFn = func(string, string, int, string) (time.Time, error) {
		return time.Time{}, errors.New("boom")
	}
	board := archiveTestBoard(34)
	for i := 0; i < 4; i++ {
		eng.settleArchiveDoneItems(board)
		clk.t = clk.t.Add(time.Minute)
	}
	if got := len(client.fetchLabelAppliedAtCalls); got != 1 {
		t.Errorf("reads during the error hold = %d, want 1", got)
	}
	if n := countContaining(lines(), "label time not found"); n != 0 {
		t.Errorf("an error logged an episode line")
	}
	clk.t = clk.t.Add(11 * time.Minute)
	eng.settleArchiveDoneItems(board)
	if got := len(client.fetchLabelAppliedAtCalls); got != 2 {
		t.Errorf("reads after the hold = %d, want 2", got)
	}
}

func TestArchiveScan_BackedOffItemsDoNotConsumeTheBudget(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.PollSeconds = 60
	clk := &fakeClock{t: time.Now()}
	eng.SetClock(clk)
	orig := maxArchiveLabelFetchesPerPoll
	maxArchiveLabelFetchesPerPoll = 2
	t.Cleanup(func() { maxArchiveLabelFetchesPerPoll = orig })
	client.fetchLabelAppliedAtFn = func(_ string, _ string, n int, _ string) (time.Time, error) {
		if n < 42 {
			return time.Time{}, nil // 40, 41 never resolve
		}
		return time.Now().Add(-1 * time.Hour), nil
	}
	board := archiveTestBoard(40, 41, 42)

	eng.settleArchiveDoneItems(board) // budget spent on 40 and 41; 42 deferred
	if got := len(client.fetchLabelAppliedAtCalls); got != 2 {
		t.Fatalf("first poll reads = %d, want 2", got)
	}
	clk.t = clk.t.Add(time.Minute)
	eng.settleArchiveDoneItems(board) // 40, 41 backed off, 42 reached
	if got := len(client.fetchLabelAppliedAtCalls); got != 3 {
		t.Fatalf("second poll reads = %d, want 3 (item 42 reached)", got)
	}
}

func TestArchiveScan_PruneEndsEpisodeWhenItemLeavesDone(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.PollSeconds = 60
	client.fetchLabelAppliedAtFn = func(string, string, int, string) (time.Time, error) { return time.Time{}, nil }
	eng.settleArchiveDoneItems(archiveTestBoard(50))
	eng.settleArchiveDoneItems(archiveTestBoard()) // 50 gone from Done
	eng.archive.mu.Lock()
	n := len(eng.archive.miss) + len(eng.archive.eligible)
	eng.archive.mu.Unlock()
	if n != 0 {
		t.Errorf("state kept for an item that left Done: %d entries", n)
	}
}

func TestArchiveScan_SummaryLineOnlyWhenSomethingWasRead(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	lines := archiveLogCapture(eng)
	client.fetchLabelAppliedAtFn = func(string, string, int, string) (time.Time, error) {
		return time.Now().Add(-1 * time.Hour), nil
	}
	board := archiveTestBoard(60)
	eng.settleArchiveDoneItems(board)
	if n := countContaining(lines(), "archive-done scan:"); n != 1 {
		t.Fatalf("first poll summary lines = %d, want 1", n)
	}
	eng.settleArchiveDoneItems(board)
	if n := countContaining(lines(), "archive-done scan:"); n != 1 {
		t.Errorf("steady-state poll logged a summary line (total %d)", n)
	}
}

// Cache write-through and webhook-echo registration for a successful archive
// are exercised at the boardcache level (TestRemoveItemRemovesCachedItem) and
// via webhookManager's own tests, matching settleClosedItemsToDone's (ADR-064)
// test-depth convention: this settle-scan test verifies the ArchiveProjectItem
// call itself, not the write-through machinery downstream of it.
func TestSettleArchiveDoneItems_SuccessfulArchive_ArchivesImmediatelyWithZeroGracePeriod(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 0 // archive immediately once eligible
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return time.Now().Add(-1 * time.Second), nil
	}

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 9, ItemID: "PVTI_9", Repo: "owner/repo",
		Status: "Done", Labels: []string{"stage:Done:complete"},
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.archiveProjectItemCalls) != 1 {
		t.Fatalf("expected 1 archive call, got %d", len(client.archiveProjectItemCalls))
	}
}

// TestSettleArchiveDoneItems_SuccessfulArchive_NoWebhookEchoRegistered is the
// regression test for the adversarial-review [HIGH] finding: delta.go's
// applyProjectsV2ItemDelta "deleted"/"archived" case never calls matchEchoFn
// (only "edited" does), so an echo registered for the archive path would
// expire unmatched and could trip doEchoSweep's WebhookStreamUnhealthy
// threshold on burst-archival. maybeArchiveDoneItem must not register one.
func TestSettleArchiveDoneItems_SuccessfulArchive_NoWebhookEchoRegistered(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 0
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return time.Now().Add(-1 * time.Second), nil
	}
	eng.echo = newEchoRegistry()

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	item := gh.ProjectItem{
		Number: 10, ItemID: "PVTI_10", Repo: "owner/repo",
		Status: "Done", Labels: []string{"stage:Done:complete"},
	}
	board.Items = []gh.ProjectItem{item}

	eng.settleArchiveDoneItems(board)

	if len(client.archiveProjectItemCalls) != 1 {
		t.Fatalf("expected 1 archive call, got %d", len(client.archiveProjectItemCalls))
	}
	pending := eng.echo.len()
	if pending != 0 {
		t.Errorf("expected no pending webhook echo after archive (would expire unmatched), got %d", pending)
	}
}

// TestSettleArchiveDoneItems_FetchBudgetCappedPerPoll is the regression test for
// the adversarial-review [MED] cold-cache-restart-burst finding: on a fresh
// engine (empty CooldownAt cache — e.g. right after a restart), a poll must not
// fire an unbounded number of synchronous FetchLabelAppliedAt calls. Only
// maxArchiveLabelFetchesPerPoll cache-misses are evaluated per poll; the rest
// are left uncached and retried on the next poll.
func TestSettleArchiveDoneItems_FetchBudgetCappedPerPoll(t *testing.T) {
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	client.fetchLabelAppliedAtFn = func(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
		return time.Now().Add(-1 * time.Hour), nil
	}

	origBudget := maxArchiveLabelFetchesPerPoll
	maxArchiveLabelFetchesPerPoll = 2
	t.Cleanup(func() { maxArchiveLabelFetchesPerPoll = origBudget })

	board := &gh.ProjectBoard{ProjectID: "PVT_1"}
	for i := 20; i < 25; i++ { // 5 items, budget of 2
		board.Items = append(board.Items, gh.ProjectItem{
			Number: i, ItemID: "PVTI_" + string(rune('A'+i)), Repo: "owner/repo",
			Status: "Done", Labels: []string{"stage:Done:complete"},
		})
	}

	eng.settleArchiveDoneItems(board)

	if len(client.fetchLabelAppliedAtCalls) != 2 {
		t.Fatalf("expected FetchLabelAppliedAt capped at budget of 2, got %d calls", len(client.fetchLabelAppliedAtCalls))
	}

	// The remaining 3 items must retry (uncached) on the next poll, not be
	// stuck forever: with the budget restored to a large value, a second pass
	// should fetch the other 3.
	maxArchiveLabelFetchesPerPoll = origBudget
	eng.settleArchiveDoneItems(board)
	if len(client.fetchLabelAppliedAtCalls) != 5 {
		t.Errorf("expected all 5 items fetched after budget lifted on next poll, got %d calls", len(client.fetchLabelAppliedAtCalls))
	}
}

// --- closedAt fallback for an unreadable event history (#2677, ADR 2677) ---

func tooLargeErr() error {
	return fmt.Errorf("fetching issue events for #1: %w: %w", gh.ErrEventHistoryTooLarge, gh.ErrUnprocessableEntity)
}

func closedArchiveBoard(n int, closed bool) *gh.ProjectBoard {
	b := archiveTestBoard(n)
	b.Items[0].IsClosed = closed
	return b
}

func fallbackEngine(t *testing.T, issue *gh.IssueData, issueErr error, labelErr error) (*Engine, *mockGitHubClient, *int) {
	t.Helper()
	client := &mockGitHubClient{}
	eng := testEngineWithStages(t, client, closedAdvanceStages())
	eng.cfg.ArchiveAfter = 24 * time.Hour
	eng.cfg.PollSeconds = 60
	issueReads := 0
	client.fetchLabelAppliedAtFn = func(string, string, int, string) (time.Time, error) {
		return time.Time{}, labelErr
	}
	client.fetchIssueFn = func(string, string, int) (*gh.IssueData, error) {
		issueReads++
		return issue, issueErr
	}
	return eng, client, &issueReads
}

func TestArchiveScan_EventHistoryTooLarge_ArchivesFromClosedAtAfterGraceOnly(t *testing.T) {
	// Before the grace period: closed 1h ago.
	eng, client, reads := fallbackEngine(t, &gh.IssueData{State: "closed", ClosedAt: time.Now().Add(-time.Hour)}, nil, tooLargeErr())
	lines := archiveLogCapture(eng)
	board := closedArchiveBoard(50, true)
	eng.settleArchiveDoneItems(board)
	if len(client.archiveProjectItemCalls) != 0 {
		t.Fatalf("archived before closedAt+ArchiveAfter")
	}
	snap, _ := eng.store.Get("owner/repo", 50)
	if at := snap.CooldownAt(archiveEligibleAtCooldownReason); at.IsZero() {
		t.Errorf("fallback result was not cached")
	}

	// Past the grace period: closed 25h ago, fresh engine.
	eng, client, reads = fallbackEngine(t, &gh.IssueData{State: "closed", ClosedAt: time.Now().Add(-25 * time.Hour)}, nil, tooLargeErr())
	lines = archiveLogCapture(eng)
	for i := 0; i < 3; i++ {
		eng.settleArchiveDoneItems(closedArchiveBoard(51, true))
	}
	if len(client.archiveProjectItemCalls) == 0 {
		t.Fatalf("not archived after closedAt+ArchiveAfter")
	}
	if *reads != 1 {
		t.Errorf("FetchIssue reads = %d, want 1", *reads)
	}
	if n := countContaining(lines(), "event history unreadable for owner/repo#51 — using closedAt"); n != 1 {
		t.Errorf("fallback line logged %d times, want 1", n)
	}
}

func TestArchiveScan_EventHistoryTooLarge_NeutralisedLeavesItemUnarchived(t *testing.T) {
	eng, client, reads := fallbackEngine(t, &gh.IssueData{State: "closed", ClosedAt: time.Now().Add(-25 * time.Hour)}, nil, tooLargeErr())
	defer eng.SetArchiveClosedAtFallbackDisabledForTest()()
	eng.settleArchiveDoneItems(closedArchiveBoard(52, true))
	if len(client.archiveProjectItemCalls) != 0 {
		t.Fatalf("archived with the fallback neutralised")
	}
	if *reads != 0 {
		t.Errorf("FetchIssue read with the fallback neutralised")
	}
}

func TestArchiveScan_OtherLabelTimeFailuresDoNotUseTheFallback(t *testing.T) {
	closed := &gh.IssueData{State: "closed", ClosedAt: time.Now().Add(-25 * time.Hour)}
	cases := map[string]error{
		"not found (zero)": nil,
		"transport":        errors.New("connection reset"),
		"forbidden":        fmt.Errorf("x: %w", gh.ErrForbidden),
		"not found 404":    fmt.Errorf("x: %w", gh.ErrNotFound),
		"plain 422":        fmt.Errorf("x: %w", gh.ErrUnprocessableEntity),
	}
	for name, labelErr := range cases {
		eng, client, reads := fallbackEngine(t, closed, nil, labelErr)
		eng.settleArchiveDoneItems(closedArchiveBoard(53, true))
		if len(client.archiveProjectItemCalls) != 0 || *reads != 0 {
			t.Errorf("%s: archived=%d issueReads=%d, want none", name, len(client.archiveProjectItemCalls), *reads)
		}
	}
}

func TestArchiveScan_EventHistoryTooLarge_IneligibleItemsKeepTodaysBehaviour(t *testing.T) {
	old := time.Now().Add(-25 * time.Hour)
	cases := map[string]struct {
		board *gh.ProjectBoard
		issue *gh.IssueData
		err   error
	}{
		"board shows open":   {closedArchiveBoard(54, false), &gh.IssueData{State: "closed", ClosedAt: old}, nil},
		"live state open":    {closedArchiveBoard(54, true), &gh.IssueData{State: "open", ClosedAt: old}, nil},
		"zero closedAt":      {closedArchiveBoard(54, true), &gh.IssueData{State: "closed"}, nil},
		"FetchIssue failure": {closedArchiveBoard(54, true), nil, errors.New("boom")},
	}
	for name, tc := range cases {
		eng, client, _ := fallbackEngine(t, tc.issue, tc.err, tooLargeErr())
		eng.settleArchiveDoneItems(tc.board)
		if len(client.archiveProjectItemCalls) != 0 {
			t.Errorf("%s: archived", name)
		}
		snap, _ := eng.store.Get("owner/repo", 54)
		if at := snap.CooldownAt(archiveEligibleAtCooldownReason); !at.IsZero() {
			t.Errorf("%s: eligible-at cached", name)
		}
	}
}

func unknownLabelTimeErr() error {
	return fmt.Errorf("applied time of %q on o/r#1: %w", "stage:Done:complete", gh.ErrLabelTimeUnknown)
}

// #2679, R4: an unknown label time on a closed Done item anchors on closedAt,
// through the same fallback as the too-large history, and says which trigger.
func TestArchiveScan_LabelTimeUnknown_ArchivesFromClosedAtAfterGraceOnly(t *testing.T) {
	eng, client, _ := fallbackEngine(t, &gh.IssueData{State: "closed", ClosedAt: time.Now().Add(-time.Hour)}, nil, unknownLabelTimeErr())
	eng.settleArchiveDoneItems(closedArchiveBoard(60, true))
	if len(client.archiveProjectItemCalls) != 0 {
		t.Fatalf("archived inside the grace period")
	}

	eng, client, reads := fallbackEngine(t, &gh.IssueData{State: "closed", ClosedAt: time.Now().Add(-25 * time.Hour)}, nil, unknownLabelTimeErr())
	lines := archiveLogCapture(eng)
	for i := 0; i < 3; i++ {
		eng.settleArchiveDoneItems(closedArchiveBoard(61, true))
	}
	if len(client.archiveProjectItemCalls) == 0 {
		t.Fatalf("not archived after closedAt+ArchiveAfter")
	}
	if *reads != 1 {
		t.Errorf("FetchIssue reads = %d, want 1", *reads)
	}
	if n := countContaining(lines(), "using closedAt"); n != 1 {
		t.Errorf("fallback line logged %d times, want 1", n)
	}
	if n := countContaining(lines(), "label time unknown"); n != 1 {
		t.Errorf("fallback line does not name the unknown trigger")
	}
}

func TestArchiveScan_LabelTimeUnknown_NeutralisedLeavesItemUnarchived(t *testing.T) {
	eng, client, reads := fallbackEngine(t, &gh.IssueData{State: "closed", ClosedAt: time.Now().Add(-25 * time.Hour)}, nil, unknownLabelTimeErr())
	defer eng.SetArchiveClosedAtFallbackDisabledForTest()()
	eng.settleArchiveDoneItems(closedArchiveBoard(62, true))
	if len(client.archiveProjectItemCalls) != 0 || *reads != 0 {
		t.Fatalf("archived=%d issueReads=%d with the fallback neutralised", len(client.archiveProjectItemCalls), *reads)
	}
}

// An open, a not-closed or a closedAt-less item is never archived on an
// unknown label time: it keeps the hold.
func TestArchiveScan_LabelTimeUnknown_IneligibleItemsAreHeld(t *testing.T) {
	old := time.Now().Add(-25 * time.Hour)
	cases := map[string]struct {
		board *gh.ProjectBoard
		issue *gh.IssueData
	}{
		"board shows open": {closedArchiveBoard(63, false), &gh.IssueData{State: "closed", ClosedAt: old}},
		"live state open":  {closedArchiveBoard(63, true), &gh.IssueData{State: "open", ClosedAt: old}},
		"zero closedAt":    {closedArchiveBoard(63, true), &gh.IssueData{State: "closed"}},
	}
	for name, tc := range cases {
		eng, client, _ := fallbackEngine(t, tc.issue, nil, unknownLabelTimeErr())
		eng.settleArchiveDoneItems(tc.board)
		if len(client.archiveProjectItemCalls) != 0 {
			t.Errorf("%s: archived on an unknown label time", name)
		}
	}
}
