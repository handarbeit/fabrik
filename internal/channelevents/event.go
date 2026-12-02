package channelevents

import "time"

// EventType names one kind of pushed event. The values are the wire names the
// session sees in the channel tag's `event` attribute.
type EventType string

const (
	ValidateSettled EventType = "validate-settled"
	// DecisionPending: an item became Suspended — a completed stage that does
	// not auto-advance, or a dependency parked in an unmanaged column — and only
	// a human moves it (#2120).
	DecisionPending EventType = "decision-pending"
	// SettlementWithdrawn: an item that announced validate-settled or
	// decision-pending stopped meeting that predicate before a human acted
	// (#2120 R-unsettle).
	SettlementWithdrawn       EventType = "settlement-withdrawn"
	LabelApplied              EventType = "label-applied"
	LabelRemoved              EventType = "label-removed"
	Paused                    EventType = "paused"
	AwaitingInput             EventType = "awaiting-input"
	AwaitingInputStale        EventType = "awaiting-input-stale"
	Escalated                 EventType = "escalated"
	Stalled                   EventType = "stalled"
	CycleLimitNear            EventType = "cycle-limit-near"
	MergeTrainEjected         EventType = "merge-train-ejected"
	MergeTrainFailed          EventType = "merge-train-failed"
	CITimeout                 EventType = "ci-timeout"
	ReviewTimeout             EventType = "review-timeout"
	Merged                    EventType = "merged"
	BlockerCleared            EventType = "blocker-cleared"
	ChildrenSpawned           EventType = "children-spawned"
	LandingVerificationFailed EventType = "landing-verification-failed"
	ClaudeUsageLimited        EventType = "claude-usage-limited"
	ClaudeUsageLimitLifted    EventType = "claude-usage-limit-lifted"
	// ClaudeAuthFailed / ClaudeAuthRestored bracket the account-wide Claude
	// authentication hold (#2642, ADR 2642): one of each per episode.
	ClaudeAuthFailed   EventType = "claude-auth-failed"
	ClaudeAuthRestored EventType = "claude-auth-restored"
	DaemonUnreachable  EventType = "daemon-unreachable"
	DaemonReachable    EventType = "daemon-reachable"
	PipelineStalled    EventType = "pipeline-stalled"
	PipelineResumed    EventType = "pipeline-resumed"
	// ItemAdded, ColumnChanged and Closed are the lifecycle events (#2123): a new
	// managed open item arrived on the board after startup; an item's board
	// Status changed; an issue was closed.
	ItemAdded       EventType = "item-added"
	ColumnChanged   EventType = "column-changed"
	Closed          EventType = "closed"
	RetryStarved    EventType = "retry-starved"
	RetryResumed    EventType = "retry-resumed"
	ItemWedged      EventType = "item-wedged"
	ItemUnwedged    EventType = "item-unwedged"
	CacheDivergence EventType = "cache-divergence"
	// Situation is the rolled-up "what needs you" digest (#2171): one
	// account-scoped event carrying every section of the situation view. It is
	// published on a subscription's cadence, on request and as the catch-up on
	// attach, and is deduplicated per subscriber by the hub (PublishSituation).
	Situation EventType = "situation"

	// EventsDropped is synthetic: the hub inserts it at the head of a
	// subscriber's queue when overflow discarded the oldest events.
	EventsDropped EventType = "events-dropped"
	// Digest is synthetic: one batched delivery of several ordinary events.
	Digest EventType = "digest"
	// StreamSuperseded is synthetic and shim-generated: another session attached
	// under the same subscriber name, so this session's push has stopped.
	StreamSuperseded EventType = "stream-superseded"
)

// MetaUnverified is the meta key marking an event derived from a cache change
// that reverted a recent engine write (#2170): the label change it reports may
// be a phantom and is expected to be reverted. The value is "true"; absent means
// nothing is known against it. Defined here once so every producer shares it.
const MetaUnverified = "unverified"

// MetaSource is the meta key naming where an event came from (#2169 R3a), with
// one of the Source* values. There is deliberately no replay value: a restart
// delivers a catch-up snapshot and real downtime deltas, never a replay.
const MetaSource = "source"

// Event sources.
const (
	// SourceLive: published as the daemon observed the transition (a held event
	// delivered late is still live).
	SourceLive = "live"
	// SourceCatchUp: part of a current-state snapshot, not a transition.
	SourceCatchUp = "catch_up"
	// SourceDowntimeDelta: a difference between the persisted last-observed
	// state and the first observation after a daemon start.
	SourceDowntimeDelta = "downtime-delta"
)

// MetaCause is the meta key on a validate-settled that is not the first of its
// episode chain (#2169 R3a): why the item settled again. The first settle
// carries no cause.
const MetaCause = "cause"

// Re-settle causes, in the precedence the engine applies when several hold.
const (
	CauseRevalidated     = "revalidated"
	CauseNewHead         = "new-head"
	CauseAutonomyChanged = "autonomy-changed"
	CauseOther           = "other"
)

// Event is one thing that happened, ready to route and deliver.
//
// Repo/Issue/Milestone*/Label are routing attributes the hub matches
// subscriptions against; Meta is the delivered key/value set (R5). Meta keys
// must be identifiers — Claude Code silently drops any other key — and values
// are strings.
type Event struct {
	Type    EventType         `json:"type"`
	Repo    string            `json:"repo,omitempty"`
	Issue   int               `json:"issue,omitempty"`
	Stage   string            `json:"stage,omitempty"`
	PR      int               `json:"pr,omitempty"`
	Content string            `json:"content"`
	Meta    map[string]string `json:"meta,omitempty"`
	// CommentURL links the triggering 🏭 Fabrik comment when there is one.
	CommentURL string `json:"comment_url,omitempty"`

	// Label is the label a label-applied/-removed event is about; the
	// subscription label patterns match it.
	Label string `json:"label,omitempty"`
	// Labels are the labels an item-added event arrived with. Subscription label
	// include patterns match when any of them matches; the exclude list does not
	// apply, so an arrival is never hidden by its own churn labels (#2123).
	Labels []string `json:"labels,omitempty"`
	// MilestoneKnown reports whether the item's milestone has been captured.
	// An item whose milestone is unknown never matches a milestone scope.
	MilestoneKnown  bool   `json:"milestone_known,omitempty"`
	MilestoneTitle  string `json:"milestone_title,omitempty"`
	MilestoneNumber int    `json:"milestone_number,omitempty"`

	// DedupKey identifies the transition: a second event with the same non-empty
	// key is dropped by the hub, across restarts. Empty means "never dedup".
	DedupKey string    `json:"dedup_key,omitempty"`
	At       time.Time `json:"at"`
}

// Info describes the catalogue entry for an event type.
type Info struct {
	// Immediate events are delivered at once even in digest mode (R7).
	Immediate bool
	// AccountWide events have no issue; they ignore repo/issue/milestone scopes
	// and reach every subscriber whose event filter includes them.
	AccountWide bool
	// ShimGenerated events are produced by the fabrik mcp shim, never the daemon.
	ShimGenerated bool
	// Synthetic events are hub bookkeeping and cannot be subscribed to.
	Synthetic bool
}

var catalog = map[EventType]Info{
	ValidateSettled:           {Immediate: true},
	DecisionPending:           {},
	SettlementWithdrawn:       {Immediate: true},
	LabelApplied:              {},
	LabelRemoved:              {},
	Paused:                    {Immediate: true},
	AwaitingInput:             {},
	AwaitingInputStale:        {},
	Escalated:                 {Immediate: true},
	Stalled:                   {},
	CycleLimitNear:            {},
	MergeTrainEjected:         {},
	MergeTrainFailed:          {},
	CITimeout:                 {},
	ReviewTimeout:             {},
	Merged:                    {},
	BlockerCleared:            {},
	ChildrenSpawned:           {},
	LandingVerificationFailed: {},
	ClaudeUsageLimited:        {AccountWide: true},
	ClaudeUsageLimitLifted:    {AccountWide: true},
	ClaudeAuthFailed:          {Immediate: true, AccountWide: true},
	ClaudeAuthRestored:        {Immediate: true, AccountWide: true},
	DaemonUnreachable:         {Immediate: true, AccountWide: true, ShimGenerated: true},
	DaemonReachable:           {AccountWide: true, ShimGenerated: true},
	PipelineStalled:           {Immediate: true, AccountWide: true},
	PipelineResumed:           {Immediate: true, AccountWide: true},
	ItemAdded:                 {},
	ColumnChanged:             {},
	Closed:                    {},
	RetryStarved:              {Immediate: true},
	RetryResumed:              {Immediate: true},
	ItemWedged:                {Immediate: true},
	ItemUnwedged:              {Immediate: true},
	CacheDivergence:           {},
	Situation:                 {Immediate: true, AccountWide: true},
	EventsDropped:             {Immediate: true, AccountWide: true, Synthetic: true},
	Digest:                    {Immediate: true, AccountWide: true, Synthetic: true},
	StreamSuperseded:          {Immediate: true, AccountWide: true, ShimGenerated: true, Synthetic: true},
}

// Lookup returns the catalogue entry for t.
func Lookup(t EventType) (Info, bool) {
	i, ok := catalog[t]
	return i, ok
}

// IsImmediate reports whether t bypasses digest batching.
func IsImmediate(t EventType) bool { return catalog[t].Immediate }

// IsAccountWide reports whether t has no issue scope.
func IsAccountWide(t EventType) bool { return catalog[t].AccountWide }

// Subscribable lists every event type a subscription may name, in catalogue order.
func Subscribable() []EventType {
	order := []EventType{
		ValidateSettled, DecisionPending, SettlementWithdrawn, LabelApplied, LabelRemoved, Paused, AwaitingInput, AwaitingInputStale,
		Escalated, Stalled, CycleLimitNear, MergeTrainEjected, MergeTrainFailed, CITimeout,
		ReviewTimeout, Merged, BlockerCleared, ChildrenSpawned, LandingVerificationFailed,
		ClaudeUsageLimited, ClaudeUsageLimitLifted, ClaudeAuthFailed, ClaudeAuthRestored, DaemonUnreachable, DaemonReachable,
		PipelineStalled, PipelineResumed,
		ItemAdded, ColumnChanged, Closed,
		RetryStarved, RetryResumed, ItemWedged, ItemUnwedged,
		CacheDivergence,
		Situation,
	}
	return order
}

// IsLabelEvent reports whether label patterns apply to t.
func IsLabelEvent(t EventType) bool { return t == LabelApplied || t == LabelRemoved }

// Situation meta keys and values (#2171). The digest's Content is the readable
// rendering; Meta carries the counts a session can branch on.
const (
	// MetaTrigger says why a situation event was sent: one of the Trigger*
	// values.
	MetaTrigger = "trigger"
)

// Situation triggers.
const (
	// TriggerCatchUp: the snapshot a new subscription or a session's first attach
	// receives, and the restart snapshot (#2169).
	TriggerCatchUp = "catch_up"
	// TriggerCadence: the subscription's situation_seconds elapsed and the view
	// had changed since the last digest sent to the subscriber.
	TriggerCadence = "cadence"
	// TriggerRequest: the subscriber asked for one (fabrik_situation push).
	TriggerRequest = "request"
)
