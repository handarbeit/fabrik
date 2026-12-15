package github

import (
	"sort"
	"sync"
	"time"
)

// Per-endpoint request accounting (#2664, ADR 2664).
//
// UsageRecorder counts every HTTP request a Client sends, keyed by API (REST or
// GraphQL), operation (a REST route template or a GraphQL operation name),
// outcome and the attribution scope the engine stamped on the request. It is
// in memory only, covers a rolling hour in one-minute buckets, and costs one
// mutex-guarded map increment on the request path. It never changes a request,
// its retries or its error handling, and it is opt-in: a Client with no
// recorder (every Pruefer client) counts nothing.

// UsageAPI names the API a request went to.
type UsageAPI string

const (
	UsageREST    UsageAPI = "rest"
	UsageGraphQL UsageAPI = "graphql"
)

// UsageOutcome is the class of a request's result.
type UsageOutcome string

const (
	// OutcomeOK is a 2xx response.
	OutcomeOK UsageOutcome = "ok"
	// OutcomeNotModified is a 304 conditional hit; GitHub does not count it
	// against the REST limit.
	OutcomeNotModified UsageOutcome = "not_modified"
	// OutcomeRateLimited is a 429, or a 403 carrying a rate-limit signal (the
	// existing classifyRateLimit is the authority).
	OutcomeRateLimited UsageOutcome = "rate_limited"
	// OutcomeError is any other non-2xx status and any request that failed
	// without a response.
	OutcomeError UsageOutcome = "error"
)

const (
	// UnattributedScope is the bucket for a request made with no scope.
	UnattributedScope = "unattributed"
	// UsageWindow is the rolling window the recorder covers.
	UsageWindow = time.Hour

	usageBuckets    = 60
	usageMaxScopes  = 128
	usageMaxOps     = 512
	usageOverflowOp = "other"
	usageOverflowSc = "other-scope"
	// UnknownGraphQLOp is the operation key of a GraphQL request made with no
	// operation name.
	UnknownGraphQLOp = "anonymous"
)

type usageKey struct {
	api     UsageAPI
	op      string
	scope   string
	outcome UsageOutcome
}

type usageCounts struct {
	requests    int64
	costSum     int64
	costKnown   int64
	costUnknown int64
}

type usageBucket struct {
	minute int64 // unix minute this bucket holds; 0 = empty
	m      map[usageKey]*usageCounts
}

// UsageRecorder is the rolling request counter. The zero value is not usable;
// build one with NewUsageRecorder.
type UsageRecorder struct {
	now func() time.Time

	mu      sync.Mutex
	started time.Time
	buckets [usageBuckets]usageBucket
	// ltBuckets is the rolling counter of label-time consistency checks
	// (#2679). It is separate from buckets so these counts are never read as
	// requests.
	ltBuckets [usageBuckets]labelTimeBucket
	scopes    map[string]struct{}
	ops       map[string]struct{}
}

// NewUsageRecorder builds a recorder. now is the clock (nil = time.Now); tests
// and the engine inject one so the window is driven without sleeping.
func NewUsageRecorder(now func() time.Time) *UsageRecorder {
	if now == nil {
		now = time.Now
	}
	return &UsageRecorder{
		now:     now,
		started: now(),
		scopes:  make(map[string]struct{}),
		ops:     make(map[string]struct{}),
	}
}

// Record counts one request. cost is the GraphQL point cost from
// rateLimit { cost }, or a negative value when the response did not report
// one (always negative for REST). It never panics and never blocks beyond the
// recorder's own short critical section.
func (r *UsageRecorder) Record(api UsageAPI, op, scope string, outcome UsageOutcome, cost int64) {
	if r == nil {
		return
	}
	if scope == "" {
		scope = UnattributedScope
	}
	minute := r.now().Unix() / 60
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.scopes[scope]; !ok {
		if len(r.scopes) >= usageMaxScopes {
			scope = usageOverflowSc
		} else {
			r.scopes[scope] = struct{}{}
		}
	}
	opKey := string(api) + " " + op
	if _, ok := r.ops[opKey]; !ok {
		if len(r.ops) >= usageMaxOps {
			op = usageOverflowOp
		} else {
			r.ops[opKey] = struct{}{}
		}
	}
	b := &r.buckets[minute%usageBuckets]
	if b.minute != minute || b.m == nil {
		b.minute = minute
		b.m = make(map[usageKey]*usageCounts)
	}
	k := usageKey{api: api, op: op, scope: scope, outcome: outcome}
	c := b.m[k]
	if c == nil {
		c = &usageCounts{}
		b.m[k] = c
	}
	c.requests++
	if api == UsageGraphQL {
		if cost >= 0 {
			c.costSum += cost
			c.costKnown++
		} else {
			c.costUnknown++
		}
	}
}

type labelTimeKeyT struct {
	reader  string
	outcome LabelTimeOutcome
}

type labelTimeBucket struct {
	minute int64
	m      map[labelTimeKeyT]int64
}

// RecordLabelTime counts one label-time consistency check outcome for reader
// (#2679, R5). It is not a request count.
func (r *UsageRecorder) RecordLabelTime(reader string, outcome LabelTimeOutcome) {
	if r == nil {
		return
	}
	if reader == "" {
		reader = UnattributedScope
	}
	minute := r.now().Unix() / 60
	r.mu.Lock()
	defer r.mu.Unlock()
	b := &r.ltBuckets[minute%usageBuckets]
	if b.minute != minute || b.m == nil {
		b.minute = minute
		b.m = make(map[labelTimeKeyT]int64)
	}
	if _, ok := b.m[labelTimeKeyT{reader, outcome}]; !ok && len(b.m) >= usageMaxScopes {
		reader = usageOverflowSc
	}
	b.m[labelTimeKeyT{reader, outcome}]++
}

// LabelTimeEntry is one aggregated (reader, outcome) count over the window.
type LabelTimeEntry struct {
	Reader  string
	Outcome LabelTimeOutcome
	Count   int64
}

// UsageEntry is one aggregated (API, operation, scope, outcome) count over the
// window.
type UsageEntry struct {
	API         UsageAPI
	Operation   string
	Scope       string
	Outcome     UsageOutcome
	Requests    int64
	CostSum     int64
	CostKnown   int64
	CostUnknown int64
}

// UsageSnapshot is a copy of the recorder's window, safe to read without any
// lock.
type UsageSnapshot struct {
	// Observed is how long the recorder has been counting, capped at Window, so
	// a short observation after a restart is not read as a quiet hour.
	Observed time.Duration
	Window   time.Duration
	Entries  []UsageEntry
	// LabelTime counts label-time consistency checks (#2679), sorted by count
	// descending then reader and outcome.
	LabelTime []LabelTimeEntry
}

// Snapshot copies the requests of the last hour. Entries are sorted by
// descending request count, then by key, so the output is deterministic.
func (r *UsageRecorder) Snapshot() UsageSnapshot {
	if r == nil {
		return UsageSnapshot{Window: UsageWindow}
	}
	now := r.now()
	nowMin := now.Unix() / 60
	agg := make(map[usageKey]*usageCounts)
	r.mu.Lock()
	observed := now.Sub(r.started)
	for i := range r.buckets {
		b := &r.buckets[i]
		if b.m == nil || b.minute <= nowMin-usageBuckets || b.minute > nowMin {
			continue
		}
		for k, c := range b.m {
			a := agg[k]
			if a == nil {
				a = &usageCounts{}
				agg[k] = a
			}
			a.requests += c.requests
			a.costSum += c.costSum
			a.costKnown += c.costKnown
			a.costUnknown += c.costUnknown
		}
	}
	ltAgg := make(map[labelTimeKeyT]int64)
	for i := range r.ltBuckets {
		b := &r.ltBuckets[i]
		if b.m == nil || b.minute <= nowMin-usageBuckets || b.minute > nowMin {
			continue
		}
		for k, n := range b.m {
			ltAgg[k] += n
		}
	}
	r.mu.Unlock()
	if observed < 0 {
		observed = 0
	}
	if observed > UsageWindow {
		observed = UsageWindow
	}
	entries := make([]UsageEntry, 0, len(agg))
	for k, c := range agg {
		entries = append(entries, UsageEntry{
			API: k.api, Operation: k.op, Scope: k.scope, Outcome: k.outcome,
			Requests: c.requests, CostSum: c.costSum, CostKnown: c.costKnown, CostUnknown: c.costUnknown,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.Requests != b.Requests {
			return a.Requests > b.Requests
		}
		if a.API != b.API {
			return a.API < b.API
		}
		if a.Operation != b.Operation {
			return a.Operation < b.Operation
		}
		if a.Scope != b.Scope {
			return a.Scope < b.Scope
		}
		return a.Outcome < b.Outcome
	})
	lt := make([]LabelTimeEntry, 0, len(ltAgg))
	for k, n := range ltAgg {
		lt = append(lt, LabelTimeEntry{Reader: k.reader, Outcome: k.outcome, Count: n})
	}
	sort.Slice(lt, func(i, j int) bool {
		a, b := lt[i], lt[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Reader != b.Reader {
			return a.Reader < b.Reader
		}
		return a.Outcome < b.Outcome
	})
	return UsageSnapshot{Observed: observed, Window: UsageWindow, Entries: entries, LabelTime: lt}
}
