package engine

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/handarbeit/fabrik/boardcache"
	gh "github.com/handarbeit/fabrik/github"
)

// Per-endpoint API usage accounting, engine side (#2664, ADR 2664).
//
// The github package counts every request the engine's *gh.Client sends. This
// file supplies what the client cannot know: which engine scan or poll phase
// caused a request (attribution), how many polls ran and why the poll loop woke
// early (so spend per poll can be computed), and the hourly [api-usage] line.
//
// Attribution is a scope string carried in a context.Context and applied by a
// scoped view of the client (gh.Client.ScopedView). It is hybrid by design:
// scan and poll-phase roots that have a ctx stamp their scope; a request made
// where no scope was threaded lands in the visible "unattributed" bucket. The
// covered set is explicit (ADR 2664) and pinned by a test.

// scopeKind is a scope-name namespace, so a poll phase and a named scan can
// never collide in the report.
const (
	scopePollPrefix = "poll:"
)

// scopeCtx returns ctx carrying scope as the usage-accounting attribution.
func (e *Engine) scopeCtx(ctx context.Context, scope string) context.Context {
	return gh.WithScope(ctx, scope)
}

// pollStepCtx records the poll phase in the health mirror (exactly what
// setPollStep does) and returns ctx attributed to that phase.
func (e *Engine) pollStepCtx(ctx context.Context, step string) context.Context {
	e.setPollStep(step)
	return gh.WithScope(ctx, scopePollPrefix+step)
}

// scopedViewer is implemented by the production client; test doubles that do
// not implement it are returned unchanged, so no fake needs to change.
type scopedViewer interface {
	ScopedView(scope string) *gh.Client
}

// scopedClientNamed returns the engine's GitHub client attributed to scope. A
// client that cannot attribute (a fake, a sim) or an empty scope returns the
// client unchanged. Views are cached per scope, so the call allocates nothing
// after the first use.
func (e *Engine) scopedClientNamed(scope string) GitHubClient {
	if scope == "" {
		return e.client
	}
	sv, ok := e.client.(scopedViewer)
	if !ok {
		return e.client
	}
	if v, ok := e.usage.views.Load(scope); ok {
		return v.(GitHubClient)
	}
	v := GitHubClient(sv.ScopedView(scope))
	actual, _ := e.usage.views.LoadOrStore(scope, v)
	return actual.(GitHubClient)
}

// scopedClient is scopedClientNamed for the scope carried by ctx.
func (e *Engine) scopedClient(ctx context.Context) GitHubClient {
	return e.scopedClientNamed(gh.ScopeFrom(ctx))
}

// scopedReader returns the engine's read client with cache-miss traffic
// attributed to the scope carried by ctx. Cache hits reach no network and are
// unaffected.
func (e *Engine) scopedReader(ctx context.Context) boardcache.ReadClient {
	return e.scopedReaderNamed(gh.ScopeFrom(ctx))
}

// scopedReaderNamed is scopedReader for an explicit scope.
func (e *Engine) scopedReaderNamed(scope string) boardcache.ReadClient {
	if scope == "" {
		return e.readClient
	}
	fb, ok := e.scopedClientNamed(scope).(boardcache.ReadClient)
	if !ok {
		return e.readClient
	}
	switch r := e.readClient.(type) {
	case *boardcache.CacheImpl:
		return r.Scoped(fb)
	case *boardcache.GitHubAdapter:
		return r.Scoped(fb)
	}
	return e.readClient
}

// apiUsageState is the engine's usage-accounting state. The zero value is
// usable; recorder is nil when accounting is off (NewWithDeps engines).
type apiUsageState struct {
	recorder *gh.UsageRecorder
	views    sync.Map // scope -> GitHubClient
	counts   rollingCounts
	wakes    wakeLedger

	// reportInterval is the [api-usage] cadence; zero means hourly. Test seam.
	reportInterval time.Duration
}

// ---------------------------------------------------------------------------
// Polls and wakes (R5)
// ---------------------------------------------------------------------------

// Wake reasons. The wake channel carries no reason, so every sender tags its
// send through requestWake; a wake the engine did not send itself (the TUI's
// `w` key) is recorded as wakeReasonExternal.
const (
	wakeReasonStoreWebhook   = "store-change/webhook"
	wakeReasonStoreEngine    = "store-change/engine"
	wakeReasonStoreOther     = "store-change/other"
	wakeReasonHealthLost     = "webhook-reliability-lost"
	wakeReasonTrialCI        = "trial-ci-event"
	wakeReasonCatchUp        = "catch-up-deferral"
	wakeReasonGraphQLRecover = "graphql-recovery"
	wakeReasonExternal       = "external"
)

const (
	countPoll         = "poll"
	countPollWake     = "poll-from-wake"
	countWakeReq      = "wake-requested:"
	countWakeDropped  = "wake-dropped"
	countWakeReasonOf = "wake-poll:"
	// #2674: a wake-started poll that made no engine action, per reason; and a
	// wake that a reduction chose not to send, as "<disposition>/<kind>".
	countWakeIdleOf     = "wake-poll-idle:"
	countWakeSuppressed = "wake-suppressed:"
)

// rollingCounts is a small rolling-hour counter keyed by string, in
// one-minute buckets, driven by the engine clock.
type rollingCounts struct {
	mu      sync.Mutex
	started time.Time
	buckets [60]struct {
		minute int64
		m      map[string]int64
	}
}

func (r *rollingCounts) add(now time.Time, key string) {
	minute := now.Unix() / 60
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started.IsZero() {
		r.started = now
	}
	b := &r.buckets[minute%60]
	if b.minute != minute || b.m == nil {
		b.minute = minute
		b.m = make(map[string]int64)
	}
	b.m[key]++
}

// snapshot returns the last hour's counts and how long counting has been going.
func (r *rollingCounts) snapshot(now time.Time) (map[string]int64, time.Duration) {
	nowMin := now.Unix() / 60
	out := make(map[string]int64)
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.buckets {
		b := &r.buckets[i]
		if b.m == nil || b.minute <= nowMin-60 || b.minute > nowMin {
			continue
		}
		for k, v := range b.m {
			out[k] += v
		}
	}
	var observed time.Duration
	if !r.started.IsZero() {
		observed = now.Sub(r.started)
		if observed > gh.UsageWindow {
			observed = gh.UsageWindow
		}
		if observed < 0 {
			observed = 0
		}
	}
	return out, observed
}

// wakeLedger holds the reasons of wakes sent but not yet received by the poll
// loop. The channel coalesces (capacity 1), so one received wake can stand for
// several requested ones.
type wakeLedger struct {
	mu      sync.Mutex
	pending map[string]int
}

func (w *wakeLedger) note(reason string) {
	w.mu.Lock()
	if w.pending == nil {
		w.pending = make(map[string]int)
	}
	w.pending[reason]++
	w.mu.Unlock()
}

// drain returns the reasons pending since the last receive, sorted.
func (w *wakeLedger) drain() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return nil
	}
	out := make([]string, 0, len(w.pending))
	for r := range w.pending {
		out = append(out, r)
	}
	w.pending = nil
	sort.Strings(out)
	return out
}

// requestWake sends a non-blocking, coalescing wake to the poll loop and
// records why. It is the only way engine code wakes the poll loop.
func (e *Engine) requestWake(reason string) {
	if e.wakeCh == nil {
		return
	}
	e.noteWakeRequested(reason)
	select {
	case e.wakeCh <- struct{}{}:
	default:
	}
}

// noteWakeRequested records a requested wake without sending it (for senders
// that hold their own channel reference, such as the Store observer).
func (e *Engine) noteWakeRequested(reason string) {
	e.usage.wakes.note(reason)
	e.usage.counts.add(e.now(), countWakeReq+reason)
}

// noteWakeReceived is called at the poll loop's wake receive site. dropped is
// true when the ADR 1716 backoff gate discarded the wake instead of polling.
//
// It returns the reasons credited to the poll (nil when the wake was dropped),
// so the caller can attribute the poll's outcome with noteWakePollOutcome.
func (e *Engine) noteWakeReceived(dropped bool) []string {
	reasons := e.usage.wakes.drain()
	if len(reasons) == 0 {
		reasons = []string{wakeReasonExternal}
	}
	now := e.now()
	if dropped {
		e.usage.counts.add(now, countWakeDropped)
		return nil
	}
	e.usage.counts.add(now, countPollWake)
	for _, r := range reasons {
		e.usage.counts.add(now, countWakeReasonOf+r)
	}
	return reasons
}

// noteWakePollOutcome records, for a wake-started poll, whether the engine did
// any work during it (#2674). A poll that did none is idle for every reason
// that started it; a productive poll adds nothing.
func (e *Engine) noteWakePollOutcome(reasons []string, didWork bool) {
	if didWork {
		return
	}
	now := e.now()
	for _, r := range reasons {
		e.usage.counts.add(now, countWakeIdleOf+r)
	}
}

// noteWakeSuppressed counts a wake a reduction did not send (#2674).
func (e *Engine) noteWakeSuppressed(d wakeDisposition, kind string) {
	e.usage.counts.add(e.now(), countWakeSuppressed+d.String()+"/"+kind)
}

// notePoll counts one poll (poll() entry).
func (e *Engine) notePoll() { e.usage.counts.add(e.now(), countPoll) }

// ---------------------------------------------------------------------------
// Hourly [api-usage] line (R4)
// ---------------------------------------------------------------------------

const apiUsageReportInterval = time.Hour

// runAPIUsageReporter writes one [api-usage] line per interval of uptime until
// ctx is done. The first line comes one interval after start, so it is never a
// partial-hour figure presented as a full hour; the line states how long the
// counters have observed.
func (e *Engine) runAPIUsageReporter(ctx context.Context) {
	if e.usage.recorder == nil {
		return
	}
	d := e.usage.reportInterval
	if d <= 0 {
		d = apiUsageReportInterval
	}
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.logf(0, "api-usage", "%s\n", e.apiUsageLogLine())
		}
	}
}

// apiUsageLogLine renders the top operations and scans of the last hour.
func (e *Engine) apiUsageLogLine() string {
	h := e.apiUsageSummary(apiUsageTopN)
	var b strings.Builder
	b.WriteString("last ")
	b.WriteString(h.observed.Round(time.Second).String())
	b.WriteString(" (engine client only): ")
	for _, api := range h.apis {
		b.WriteString(api.name)
		b.WriteString(" ")
		b.WriteString(itoa(api.total))
		b.WriteString(" requests")
		if api.name == "graphql" {
			b.WriteString(" (cost known ")
			b.WriteString(itoa(api.costSum))
			b.WriteString(" pts over ")
			b.WriteString(itoa(api.costKnown))
			b.WriteString(" requests, unknown ")
			b.WriteString(itoa(api.costUnknown))
			b.WriteString(")")
		}
		b.WriteString(" ops[")
		b.WriteString(joinTop(api.ops))
		b.WriteString("] scopes[")
		b.WriteString(joinTop(api.scopes))
		b.WriteString("] unattributed ")
		b.WriteString(itoa(api.unattributed))
		b.WriteString("; ")
	}
	b.WriteString("polls ")
	b.WriteString(itoa(h.polls))
	b.WriteString(" (from wake ")
	b.WriteString(itoa(h.pollsFromWake))
	b.WriteString(", wakes dropped ")
	b.WriteString(itoa(h.wakesDropped))
	b.WriteString(")")
	if seg := wakeSegment(h); seg != "" {
		b.WriteString(" wakes[")
		b.WriteString(seg)
		b.WriteString("]")
	}
	if len(h.labelTime) > 0 {
		b.WriteString(" label-time[")
		b.WriteString(joinTop(countRows(h.labelTime, apiUsageTopN)))
		b.WriteString("]")
	}
	return b.String()
}

// wakeSegment renders the per-reason wake figures of the [api-usage] line
// (#2674): requested wakes and the polls they started, idle polls, and wakes a
// reduction suppressed. Each group lists its top reasons by count.
func wakeSegment(h usageSummary) string {
	groups := []struct {
		label string
		m     map[string]int64
	}{
		{"requested", h.wakesReq},
		{"polls", h.wakePolls},
		{"idle", h.wakeIdle},
		{"suppressed", h.wakeSuppressed},
	}
	var parts []string
	for _, g := range groups {
		if len(g.m) == 0 {
			continue
		}
		parts = append(parts, g.label+" "+joinTop(countRows(g.m, apiUsageTopN)))
	}
	return strings.Join(parts, "; ")
}

// countRows orders m by count (then key) and keeps the first n.
func countRows(m map[string]int64, n int) []usageRow {
	rows := make([]usageRow, 0, len(m))
	for k, v := range m {
		rows = append(rows, usageRow{key: k, requests: v})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].requests != rows[j].requests {
			return rows[i].requests > rows[j].requests
		}
		return rows[i].key < rows[j].key
	})
	if n > 0 && len(rows) > n {
		rows = rows[:n]
	}
	return rows
}

func joinTop(rows []usageRow) string {
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, r.key+"="+itoa(r.requests))
	}
	return strings.Join(parts, ", ")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Label-time reads (#2670, ADR 2670). Every FetchLabelAppliedAt /
// FetchLabelRemovedAt goes through labelTimeClient, which stamps the usage scope
// "label-time:<reader>", naming the decision that spends the read. The
// per-poll scans that make these reads take no ctx and call shared helpers
// (labelAppliedAt, effectiveAnchor, resumeAuthorised), so the scope follows the
// reader rather than the scan. TestLabelTimeReadsAreScoped forbids a bare
// e.client label-time read.
const (
	readerResumeAnchor   = "resume-anchor"   // resumeAuthorised, ADR 1813
	readerCIBackstop     = "ci-backstop"     // CI backstop and resume anchor, ADR 2059
	readerCIWait         = "ci-wait"         // CIWaitTimeout dwells
	readerMergeGate      = "merge-gate"      // merge-queue stall, convergence budget
	readerReviewWait     = "review-wait"     // review wait and bot re-prompt anchors
	readerDecisionAnchor = "decision-anchor" // ADR 2120
	readerArchiveDone    = "archive-done"    // archive eligibility
	readerClaudeLimit    = "claude-limit"    // usage-limit label seed
	readerLockOrphan     = "lock-orphan"     // ADR 2550
	readerLabelRepair    = "label-repair"    // ADR 2551
	readerCleanStop      = "clean-stop"      // ADR 2486
	readerWorkerLiveness = "worker-liveness" // legacy lock labels at startup
)

// labelTimeScope is the usage scope of a label-time read by reader.
func labelTimeScope(reader string) string { return "label-time:" + reader }

// labelTimeClient returns the engine client attributed to reader's label-time
// scope. A client that cannot attribute (a fake, the sim) is returned unchanged.
func (e *Engine) labelTimeClient(reader string) GitHubClient {
	return e.scopedClientNamed(labelTimeScope(reader))
}
