package engine

import (
	"sort"
	"strings"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/localapi"
)

// apiUsageTopN is how many operations and scopes each report lists.
const apiUsageTopN = 10

// apiUsageCovers is stated in the report itself so the figures are never read
// as the installation's whole spend.
const apiUsageCovers = "requests sent by the daemon's own GitHub client only; not worker gh calls, GitHub App JWT calls, self-upgrade downloads or Pruefer. 304 responses are counted separately and do not count against the REST limit. A GraphQL 200 with errors counts as ok. Counts are what the client sent, not what GitHub billed."

type usageRow struct {
	key      string
	requests int64
	byOut    map[string]int64
}

type usageAPISummary struct {
	name         string
	total        int64
	byOutcome    map[string]int64
	unattributed int64
	costSum      int64
	costKnown    int64
	costUnknown  int64
	ops, scopes  []usageRow
}

type usageSummary struct {
	observed      time.Duration
	apis          []usageAPISummary // rest, graphql
	polls         int64
	pollsFromWake int64
	wakesDropped  int64
	wakesReq      map[string]int64
	wakePolls     map[string]int64
	// #2674
	wakeIdle       map[string]int64
	wakeSuppressed map[string]int64
	// labelTime counts label-time consistency checks keyed "<reader>/<outcome>"
	// (#2679).
	labelTime map[string]int64
}

// apiUsageSummary reads the recorder and the poll/wake counters, from memory
// only. It takes no engine lock and makes no GitHub call.
func (e *Engine) apiUsageSummary(n int) usageSummary {
	var snap gh.UsageSnapshot
	if e.usage.recorder != nil {
		snap = e.usage.recorder.Snapshot()
	}
	out := usageSummary{observed: snap.Observed, labelTime: map[string]int64{}}
	for _, lt := range snap.LabelTime {
		out.labelTime[lt.Reader+"/"+string(lt.Outcome)] += lt.Count
	}
	for _, api := range []gh.UsageAPI{gh.UsageREST, gh.UsageGraphQL} {
		out.apis = append(out.apis, summariseAPI(snap, api, n))
	}
	counts, obs := e.usage.counts.snapshot(e.now())
	if out.observed == 0 || (obs > 0 && obs < out.observed) {
		out.observed = obs
	}
	out.polls = counts[countPoll]
	out.pollsFromWake = counts[countPollWake]
	out.wakesDropped = counts[countWakeDropped]
	out.wakesReq = map[string]int64{}
	out.wakePolls = map[string]int64{}
	out.wakeIdle = map[string]int64{}
	out.wakeSuppressed = map[string]int64{}
	for k, v := range counts {
		switch {
		case strings.HasPrefix(k, countWakeReq):
			out.wakesReq[strings.TrimPrefix(k, countWakeReq)] = v
		case strings.HasPrefix(k, countWakeReasonOf):
			out.wakePolls[strings.TrimPrefix(k, countWakeReasonOf)] = v
		case strings.HasPrefix(k, countWakeIdleOf):
			out.wakeIdle[strings.TrimPrefix(k, countWakeIdleOf)] = v
		case strings.HasPrefix(k, countWakeSuppressed):
			out.wakeSuppressed[strings.TrimPrefix(k, countWakeSuppressed)] = v
		}
	}
	return out
}

func summariseAPI(snap gh.UsageSnapshot, api gh.UsageAPI, n int) usageAPISummary {
	s := usageAPISummary{name: string(api), byOutcome: map[string]int64{}}
	ops := map[string]*usageRow{}
	scopes := map[string]*usageRow{}
	add := func(m map[string]*usageRow, key string, e gh.UsageEntry) {
		r := m[key]
		if r == nil {
			r = &usageRow{key: key, byOut: map[string]int64{}}
			m[key] = r
		}
		r.requests += e.Requests
		r.byOut[string(e.Outcome)] += e.Requests
	}
	for _, e := range snap.Entries {
		if e.API != api {
			continue
		}
		s.total += e.Requests
		s.byOutcome[string(e.Outcome)] += e.Requests
		s.costSum += e.CostSum
		s.costKnown += e.CostKnown
		s.costUnknown += e.CostUnknown
		if e.Scope == gh.UnattributedScope {
			s.unattributed += e.Requests
		}
		add(ops, e.Operation, e)
		add(scopes, e.Scope, e)
	}
	s.ops, s.scopes = topRows(ops, n), topRows(scopes, n)
	return s
}

func topRows(m map[string]*usageRow, n int) []usageRow {
	rows := make([]usageRow, 0, len(m))
	for _, r := range m {
		rows = append(rows, *r)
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

// apiUsageHealth builds the api_usage block of fabrik_health. It returns nil
// when accounting is off. Memory only: no GitHub call.
func (e *Engine) apiUsageHealth() *localapi.APIUsageHealth {
	if e.usage.recorder == nil {
		return nil
	}
	sum := e.apiUsageSummary(apiUsageTopN)
	h := &localapi.APIUsageHealth{
		WindowSeconds:   int64(gh.UsageWindow / time.Second),
		ObservedSeconds: int64(sum.observed / time.Second),
		Covers:          apiUsageCovers,
		Polls: localapi.APIUsagePolls{
			Polls:           sum.polls,
			FromWake:        sum.pollsFromWake,
			WakesDropped:    sum.wakesDropped,
			WakesRequested:  sum.wakesReq,
			WakePolls:       sum.wakePolls,
			IdleWakePolls:   nilIfEmpty(sum.wakeIdle),
			WakesSuppressed: nilIfEmpty(sum.wakeSuppressed),
		},
		LabelTimeChecks: nilIfEmpty(sum.labelTime),
	}
	for _, a := range sum.apis {
		w := localapi.APIUsageAPI{
			Requests:      a.total,
			ByOutcome:     a.byOutcome,
			Unattributed:  a.unattributed,
			TopOperations: wireRows(a.ops),
			TopScopes:     wireRows(a.scopes),
		}
		if a.name == string(gh.UsageGraphQL) {
			w.Cost = &localapi.APIUsageCost{Points: a.costSum, KnownRequests: a.costKnown, UnknownRequests: a.costUnknown}
			h.GraphQL = w
		} else {
			h.REST = w
		}
	}
	return h
}

func wireRows(rows []usageRow) []localapi.APIUsageRow {
	out := make([]localapi.APIUsageRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, localapi.APIUsageRow{Key: r.key, Requests: r.requests, ByOutcome: r.byOut})
	}
	return out
}

// nilIfEmpty keeps the new #2674 health maps out of the JSON when empty.
func nilIfEmpty(m map[string]int64) map[string]int64 {
	if len(m) == 0 {
		return nil
	}
	return m
}
