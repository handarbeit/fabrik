package engine

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/internal/localapi"
	"github.com/handarbeit/fabrik/stages"
)

// usageEngine builds an engine over a real *gh.Client pointed at srv, with
// usage accounting on (as New() does). The sim cannot do this: simgh bypasses
// the HTTP layer, so it has no routes or operation names to count.
func usageEngine(t *testing.T, srv *httptest.Server) (*Engine, *gh.UsageRecorder) {
	t.Helper()
	c := gh.NewClientWithBaseURL("tok", srv.URL)
	waitCI := true
	eng := NewWithDeps(Config{
		Owner: "owner", Repo: "repo", ProjectNum: 1, User: "u", Token: "tok", MaxConcurrent: 2,
		Stages: []*stages.Stage{
			{Name: "Implement", Order: 3, Prompt: "p", Completion: stages.CompletionCriteria{Type: "claude"}, WaitForCI: &waitCI},
		},
	}, c, &mockClaudeInvoker{}, NewWorktreeManager(t.TempDir()))
	rec := c.EnableUsageAccounting(eng.now)
	eng.usage.recorder = rec
	return eng, rec
}

func scopeTotals(rec *gh.UsageRecorder) map[string]int64 {
	out := map[string]int64{}
	for _, e := range rec.Snapshot().Entries {
		out[e.Scope] += e.Requests
	}
	return out
}

// A scan's requests are attributed to the scan, with nothing unattributed for
// the scans covered (spec acceptance; SC-003).
func TestAPIUsage_ScanRequestsAttributedToTheirScan(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway) // transient: the scan defers without side effects
	}))
	defer srv.Close()
	eng, rec := usageEngine(t, srv)

	board := &gh.ProjectBoard{Items: []gh.ProjectItem{{
		Number: 1, Repo: "owner/repo", Status: "Implement", Labels: []string{"fabrik:awaiting-ci"},
	}}}
	eng.settleAwaitingCIScan(context.Background(), board, map[string]bool{})

	ctx := eng.pollStepCtx(context.Background(), "fetching the project board")
	_, _ = eng.scopedClient(ctx).FetchProjectUpdatedAt("PVT_1")

	got := scopeTotals(rec)
	if got["settleAwaitingCIScan"] < 1 {
		t.Fatalf("settleAwaitingCIScan requests not attributed to it: %v", got)
	}
	if got["poll:fetching the project board"] != 1 {
		t.Fatalf("poll phase request not attributed to its phase: %v", got)
	}
	if got[gh.UnattributedScope] != 0 {
		t.Fatalf("covered scans left %d requests unattributed: %v", got[gh.UnattributedScope], got)
	}
}

// Concurrent callers under different scopes are never cross-attributed.
func TestAPIUsage_ConcurrentScopesNeverCrossAttributed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	eng, rec := usageEngine(t, srv)
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = eng.scopedClientNamed("worker-a").FetchLabels("o", "r", 1) }()
		go func() {
			defer wg.Done()
			_, _ = eng.scopedClientNamed("worker-b").FetchCombinedStatus("o", "r", "main")
		}()
	}
	_, _ = eng.client.FetchLabels("o", "r", 2) // an unscoped call stays visible
	wg.Wait()
	by := map[string]int64{}
	for _, e := range rec.Snapshot().Entries {
		by[e.Scope+"|"+e.Operation] += e.Requests
	}
	if by["worker-a|GET /repos/{o}/{r}/issues/{n}/labels"] != 25 || by["worker-b|GET /repos/{o}/{r}/commits/{sha}/status"] != 25 || by[gh.UnattributedScope+"|GET /repos/{o}/{r}/issues/{n}/labels"] != 1 {
		t.Fatalf("cross-attribution: %v", by)
	}
}

// A client that cannot attribute (a fake) is returned unchanged, so no test
// double needs to change.
func TestAPIUsage_ScopedClientFallsBackForFakes(t *testing.T) {
	mc := &mockGitHubClient{}
	eng := testEngine(t, mc, &mockClaudeInvoker{})
	if eng.scopedClientNamed("x") != GitHubClient(mc) || eng.scopedClient(context.Background()) != GitHubClient(mc) {
		t.Fatal("a non-scopable client must be returned unchanged")
	}
}

// Reading fabrik_health reads memory only: no GitHub request (SC-004).
func TestAPIUsage_HealthReadsMemoryOnly(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	eng, _ := usageEngine(t, srv)
	_, _ = eng.scopedClientNamed("scan").FetchLabels("o", "r", 1)
	eng.notePoll()
	before := hits.Load()
	res, err := eng.LocalAPIBackend().Health(localapi.HealthParams{})
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != before {
		t.Fatalf("Health made %d GitHub request(s)", hits.Load()-before)
	}
	u := res.APIUsage
	if u == nil || u.REST.Requests != 1 || u.Polls.Polls != 1 || u.WindowSeconds != 3600 || u.Covers == "" {
		t.Fatalf("api_usage = %+v", u)
	}
	if len(u.REST.TopOperations) != 1 || u.REST.TopOperations[0].Key != "GET /repos/{o}/{r}/issues/{n}/labels" || u.REST.TopScopes[0].Key != "scan" {
		t.Fatalf("top rows = %+v / %+v", u.REST.TopOperations, u.REST.TopScopes)
	}
	if u.GraphQL.Cost == nil || u.GraphQL.Cost.UnknownRequests != 0 {
		t.Fatalf("graphql block = %+v", u.GraphQL)
	}
}

func TestAPIUsage_HealthOmittedWhenAccountingOff(t *testing.T) {
	eng := testEngine(t, &mockGitHubClient{}, &mockClaudeInvoker{})
	res, err := eng.LocalAPIBackend().Health(localapi.HealthParams{})
	if err != nil {
		t.Fatal(err)
	}
	if res.APIUsage != nil {
		t.Fatalf("api_usage present with accounting off: %+v", res.APIUsage)
	}
}

func TestAPIUsage_UnattributedAlwaysShown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200); _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	eng, _ := usageEngine(t, srv)
	_, _ = eng.client.FetchLabels("o", "r", 1)
	u := eng.apiUsageHealth()
	if u.REST.Unattributed != 1 {
		t.Fatalf("unattributed = %d", u.REST.Unattributed)
	}
	if !strings.Contains(eng.apiUsageLogLine(), "unattributed 1;") {
		t.Fatalf("log line hides the unattributed bucket: %s", eng.apiUsageLogLine())
	}
}

// The unattributed figure is printed per API even when more than apiUsageTopN
// named scopes outrank it, so the hourly line never drops the bucket.
func TestAPIUsage_LogLineShowsUnattributedWhenOutranked(t *testing.T) {
	eng := testEngine(t, &mockGitHubClient{}, &mockClaudeInvoker{})
	rec := gh.NewUsageRecorder(eng.now)
	eng.usage.recorder = rec
	for i := 0; i < apiUsageTopN+3; i++ {
		for j := 0; j < 5; j++ {
			rec.Record(gh.UsageREST, "GET /x", "scope"+string(rune('a'+i)), gh.OutcomeOK, -1)
		}
	}
	rec.Record(gh.UsageREST, "GET /x", gh.UnattributedScope, gh.OutcomeOK, -1)
	line := eng.apiUsageLogLine()
	if !strings.Contains(line, "unattributed 1;") {
		t.Fatalf("outranked unattributed bucket missing from the line: %s", line)
	}
}

// The top-N rows are ordered and bounded.
func TestAPIUsage_TopNOrderedAndBounded(t *testing.T) {
	eng := testEngine(t, &mockGitHubClient{}, &mockClaudeInvoker{})
	rec := gh.NewUsageRecorder(eng.now)
	eng.usage.recorder = rec
	for i := 0; i < 15; i++ {
		for j := 0; j <= i; j++ {
			rec.Record(gh.UsageREST, "GET /op"+string(rune('a'+i)), "s"+string(rune('a'+i)), gh.OutcomeOK, -1)
		}
	}
	u := eng.apiUsageHealth()
	if len(u.REST.TopOperations) != apiUsageTopN || u.REST.TopOperations[0].Key != "GET /opo" || u.REST.TopOperations[0].Requests != 15 {
		t.Fatalf("top ops = %+v", u.REST.TopOperations)
	}
	if u.REST.Requests != 120 {
		t.Fatalf("total = %d", u.REST.Requests)
	}
}

// The hourly line is emitted on the interval, from a goroutine that stops.
func TestAPIUsage_ReporterEmitsAndStops(t *testing.T) {
	eng := testEngine(t, &mockGitHubClient{}, &mockClaudeInvoker{})
	eng.usage.recorder = gh.NewUsageRecorder(eng.now)
	eng.usage.recorder.Record(gh.UsageREST, "GET /x", "s", gh.OutcomeOK, -1)
	eng.usage.reportInterval = 10 * time.Millisecond
	var mu sync.Mutex
	var lines []string
	eng.SetLogSinkForTest(func(_ int, tag, msg string) { mu.Lock(); lines = append(lines, "["+tag+"] "+msg); mu.Unlock() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { eng.runAPIUsageReporter(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(lines)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reporter did not stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) == 0 || !strings.Contains(lines[0], "[api-usage]") || !strings.Contains(lines[0], "GET /x=1") {
		t.Fatalf("lines = %v", lines)
	}
}

// ---- polls and wakes (R5) ----

func TestAPIUsage_WakeReasonsAndCoalescing(t *testing.T) {
	eng := testEngine(t, &mockGitHubClient{}, &mockClaudeInvoker{})
	eng.wakeCh = make(chan struct{}, 1)
	for i := 0; i < 3; i++ {
		eng.requestWake(wakeReasonTrialCI) // coalesces in the channel; all three are counted
	}
	eng.requestWake(wakeReasonCatchUp)
	if len(eng.wakeCh) != 1 {
		t.Fatalf("channel holds %d wakes", len(eng.wakeCh))
	}
	<-eng.wakeCh
	eng.noteWakeReceived(false) // one poll started, both pending reasons credited
	eng.requestWake(wakeReasonHealthLost)
	<-eng.wakeCh
	eng.noteWakeReceived(true) // dropped by the backoff gate
	<-time.After(0)
	eng.noteWakeReceived(false) // a wake the engine did not send (the TUI key)
	eng.notePoll()
	eng.notePoll()

	s := eng.apiUsageSummary(10)
	if s.wakesReq[wakeReasonTrialCI] != 3 || s.wakesReq[wakeReasonCatchUp] != 1 || s.wakesReq[wakeReasonHealthLost] != 1 {
		t.Fatalf("requested = %v", s.wakesReq)
	}
	if s.pollsFromWake != 2 || s.wakesDropped != 1 || s.polls != 2 {
		t.Fatalf("polls=%d fromWake=%d dropped=%d", s.polls, s.pollsFromWake, s.wakesDropped)
	}
	if s.wakePolls[wakeReasonTrialCI] != 1 || s.wakePolls[wakeReasonCatchUp] != 1 || s.wakePolls[wakeReasonExternal] != 1 {
		t.Fatalf("wakePolls = %v", s.wakePolls)
	}
	if s.wakePolls[wakeReasonHealthLost] != 0 {
		t.Fatalf("a dropped wake was credited as a poll: %v", s.wakePolls)
	}
}

func TestAPIUsage_StoreObserverTagsOrigin(t *testing.T) {
	store := newTestStore()
	wake := make(chan struct{}, 8)
	var mu sync.Mutex
	var reasons []string
	store.Subscribe(newWakeChObserver(wake, func(r string) { mu.Lock(); reasons = append(reasons, r); mu.Unlock() }))
	store.Apply(itemstate.LocalStatusUpdated{Repo: "owner/repo", Number: 1, NewStatus: "Plan"})
	store.Apply(itemstate.IssueLabeled{Repo: "owner/repo", Number: 1, Label: "fabrik:yolo"})
	mu.Lock()
	defer mu.Unlock()
	if len(reasons) < 2 {
		t.Fatalf("observer reported %v", reasons)
	}
	for _, r := range reasons {
		if !strings.HasPrefix(r, "store-change/") {
			t.Fatalf("reason %q", r)
		}
	}
	if reasons[0] != wakeReasonStoreEngine {
		t.Fatalf("engine write tagged %q, want %q", reasons[0], wakeReasonStoreEngine)
	}
}

func TestAPIUsage_RollingCountsDropOldBuckets(t *testing.T) {
	var rc rollingCounts
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	rc.add(t0, "poll")
	rc.add(t0.Add(55*time.Minute), "poll")
	m, _ := rc.snapshot(t0.Add(61 * time.Minute))
	if m["poll"] != 1 {
		t.Fatalf("poll = %d, want 1 (the 61-minute-old one dropped)", m["poll"])
	}
}

// ---- coverage pin ----

var rawGitHubCall = regexp.MustCompile(`\be\.(?:client|readClient)\.[A-Z]`)

// rawClientCalls lists the lines of src that call the engine's GitHub client
// directly (unattributed), skipping comments.
func rawClientCalls(src string) []string {
	var out []string
	for _, line := range strings.Split(src, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "//") {
			continue
		}
		if rawGitHubCall.MatchString(line) {
			out = append(out, t)
		}
	}
	return out
}

func funcSource(t *testing.T, file, name string) string {
	t.Helper()
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == name && fd.Body != nil {
			return string(src[fset.Position(fd.Pos()).Offset:fset.Position(fd.End()).Offset])
		}
	}
	t.Fatalf("%s: function %s not found", file, name)
	return ""
}

// The scans and roots whose requests are attributed (ADR 2664). A raw
// e.client./e.readClient. call in any of them would silently fall into the
// unattributed bucket, so this pins the coverage; the exemptions below are the
// shared helpers that stay unattributed by design and are reported as such.
func TestAPIUsage_CoveredScansUseNoRawClient(t *testing.T) {
	wholeFiles := []string{
		"ci_settle.go", "reconcile.go", "intake_wire.go", "review_status.go", "clean_stop_resume.go",
		"train_ci_eval.go", "train_run_poll.go", "train_zero_check_evidence.go",
		"merge_train.go", "merge_train_landing_settle.go", "merge_train_catchup.go", "merge_train_admission.go",
		"merge_train_autorepair.go", "merge_train_invalidate.go", "merge_train_overlap.go",
		"overseer_actions.go", "overseer_advance.go", "overseer_blockedby.go", "overseer_lookup.go",
	}
	for _, f := range wholeFiles {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bad := rawClientCalls(string(b)); len(bad) > 0 {
			t.Errorf("%s makes unattributed GitHub calls: %v", f, bad)
		}
	}
	for _, fn := range []struct{ file, name string }{
		{"poll.go", "pollCycle"}, {"poll.go", "dispatchCandidates"}, {"poll.go", "selectDeepFetchCandidatesCounted"},
		{"poll.go", "refreshCacheForPoll"}, {"terminal.go", "runProbeAndDeepFetch"},
	} {
		if bad := rawClientCalls(funcSource(t, fn.file, fn.name)); len(bad) > 0 {
			t.Errorf("%s.%s makes unattributed GitHub calls: %v", fn.file, fn.name, bad)
		}
	}
}

// Non-vacuity: the scanner flags a raw call and accepts a scoped one.
func TestAPIUsage_RawClientScannerFlagsViolations(t *testing.T) {
	if len(rawClientCalls("x := e.client.FetchLabels(a, b, c)\n\te.readClient.FetchItemDetails(&i)")) != 2 {
		t.Fatal("scanner missed a raw call")
	}
	if len(rawClientCalls(`x := e.scopedClientNamed("s").FetchLabels(a)`+"\n// e.client.FetchLabels(a)")) != 0 {
		t.Fatal("scanner flagged a scoped call or a comment")
	}
}

// bareLabelTimeReads lists the lines of src that read a label time on the raw
// engine client (any `client.`/`readClient.` receiver), skipping comments. The
// interface declaration has no receiver and is not matched.
var bareLabelTimeRead = regexp.MustCompile(`(?:client|readClient)\.FetchLabel(?:Applied|Removed)At\(`)

func bareLabelTimeReads(src string) []string {
	var out []string
	for _, line := range strings.Split(src, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "//") {
			continue
		}
		if bareLabelTimeRead.MatchString(line) {
			out = append(out, t)
		}
	}
	return out
}

// #2670 R3: every label-time read goes through labelTimeClient so the usage
// accounting names the reader. The per-poll scans call shared helpers that
// TestAPIUsage_CoveredScansUseNoRawClient cannot see through, so this scans
// every non-test engine file for the call itself.
func TestLabelTimeReadsAreScoped(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob: %v (%d files)", err, len(files))
	}
	scanned := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		if bad := bareLabelTimeReads(string(b)); len(bad) > 0 {
			t.Errorf("%s reads a label time on the raw client (use labelTimeClient): %v", f, bad)
		}
	}
	if scanned < 50 {
		t.Fatalf("scanned only %d files; the scan is vacuous", scanned)
	}
}

// Non-vacuity: the scanner flags a bare read and accepts a scoped one.
func TestLabelTimeReadScannerFlagsViolations(t *testing.T) {
	if len(bareLabelTimeReads("a, err := e.client.FetchLabelAppliedAt(o, r, 1, l)\nb := e.readClient.FetchLabelRemovedAt(o, r, 1, l)")) != 2 {
		t.Fatal("scanner missed a bare read")
	}
	if len(bareLabelTimeReads("a, err := e.labelTimeClient(readerCIWait).FetchLabelAppliedAt(o, r, 1, l)\n// e.client.FetchLabelAppliedAt(x)")) != 0 {
		t.Fatal("scanner flagged a scoped read or a comment")
	}
}

// The label-time helpers' requests land in "label-time:<reader>" scopes, and
// none are left unattributed.
func TestLabelTimeReadsAttributedByReader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"event":"labeled","created_at":"2026-10-05T10:00:00Z","label":{"name":"fabrik:paused"}},` +
			`{"event":"unlabeled","created_at":"2026-10-05T11:00:00Z","label":{"name":"fabrik:paused"}}]`))
	}))
	defer srv.Close()
	eng, rec := usageEngine(t, srv)
	item := gh.ProjectItem{
		Number: 1, Repo: "owner/repo", Status: "Implement", Labels: []string{"fabrik:paused"},
		Comments: []gh.Comment{{ID: "c1", Author: "alice", Body: "go", CreatedAt: time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)}},
	}
	eng.resumeAuthorised(item)
	eng.effectiveAnchor(item, "owner", "repo", "t", "p", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Hour)
	if _, err := eng.labelAppliedAt(item, "owner", "repo", "fabrik:awaiting-ci", readerCIWait); err != nil {
		t.Fatal(err)
	}

	got := scopeTotals(rec)
	for _, want := range []string{labelTimeScope(readerResumeAnchor), labelTimeScope(readerCIBackstop), labelTimeScope(readerCIWait)} {
		if got[want] < 1 {
			t.Errorf("no requests attributed to %q: %v", want, got)
		}
	}
	if got[gh.UnattributedScope] != 0 {
		t.Errorf("unattributed requests remain: %v", got)
	}
}

// Inconsistent label-time reads (#2679, R5) reach fabrik_health.api_usage and
// the hourly [api-usage] line, keyed by reader and outcome, without being
// counted as requests.
func TestAPIUsage_LabelTimeChecksReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/graphql"):
			_, _ = w.Write([]byte(`{"data":{"repository":{"issue":{"timelineItems":{"nodes":[]}}},"rateLimit":{"cost":1}}}`))
		case strings.HasSuffix(r.URL.Path, "/labels"):
			_, _ = w.Write([]byte(`[{"name":"stage:Done:complete"}]`))
		default:
			_, _ = w.Write([]byte(`[]`)) // truncated: no event for the label
		}
	}))
	defer srv.Close()
	eng, _ := usageEngine(t, srv)
	item := gh.ProjectItem{Number: 1, Repo: "owner/repo", Status: "Done", Labels: []string{"stage:Done:complete"}}
	if _, err := eng.labelAppliedAt(item, "owner", "repo", "stage:Done:complete", readerArchiveDone); err == nil {
		t.Fatal("want ErrLabelTimeUnknown from a truncated history")
	}
	res, err := eng.LocalAPIBackend().Health(localapi.HealthParams{})
	if err != nil {
		t.Fatal(err)
	}
	got := res.APIUsage.LabelTimeChecks
	if got[readerArchiveDone+"/inconsistent"] != 1 || got[readerArchiveDone+"/unknown"] != 1 || got[readerArchiveDone+"/graphql"] != 0 {
		t.Fatalf("label_time_checks = %v", got)
	}
	if line := eng.apiUsageLogLine(); !strings.Contains(line, "label-time["+readerArchiveDone+"/inconsistent=1") {
		t.Errorf("[api-usage] line lacks the label-time segment: %s", line)
	}
}
