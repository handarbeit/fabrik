package itemstate

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

// ErrNotFound is returned by Store.Get when an item does not exist in the cache
// and the FallbackFetcher also cannot locate it.
var ErrNotFound = errors.New("itemstate: item not found")

// FallbackFetcher is called by Store.Get on cache miss to populate the item from GitHub.
// The actual implementation (wrapping gh.Client) is wired in Phase 3-B.
type FallbackFetcher interface {
	FetchItem(repo string, number int) (gh.ProjectItem, error)
}

// Store is the single owner of all per-item state. All mutations flow through
// Apply; all reads flow through Get or Observer subscriptions.
//
// Concurrency model:
//   - mu guards items, shaToKey, itemIDToKey, and pendingCheckRuns.
//   - observerMu guards the observers slice independently to avoid holding mu
//     while calling observer callbacks (which may themselves call Apply or Get).
//   - Apply holds mu for the write, captures the observer slice under observerMu,
//     then calls observers after releasing both locks.
type Store struct {
	// legacyLabelBaseline restores the pre-#2123 baseline rule ("an item the store
	// already held has known labels") so a test can show the restart flood it
	// caused. Test seam only (SetLegacyLabelBaselineForTest).
	legacyLabelBaseline atomic.Bool

	// legacyDeepFetchApply restores the pre-#2344 ItemDeepFetched behaviour
	// (applyProjectItem over the whole poll-start snapshot, unconditional
	// freshness baselines). Test seam only (SetLegacyDeepFetchApplyForTest).
	legacyDeepFetchApply atomic.Bool

	// receiptTimeApply restores the pre-#2573 deep-fetch apply of UpdatedAt and
	// the layer evidence from a served (receipt-inflated) copy. Test seam only
	// (SetReceiptTimeApplyForTest).
	receiptTimeApply atomic.Bool

	// legacyLocalClockSelfWrite restores the pre-#1945 SelfWriteObserved apply
	// (baseline = the daemon's time.Now()). Test seam only
	// (SetLegacyLocalClockSelfWriteForTest) — the non-vacuity switch.
	legacyLocalClockSelfWrite atomic.Bool

	// observedOrderingOff disables the observed-at ordering rule (#2348): no
	// record is kept or consulted and Reconcile's removal guard is lifted. Test
	// seam only (SetObservedOrderingDisabledForTest).
	observedOrderingOff atomic.Bool

	// threadResolveByIdentityOff restores the pre-#2444 ReviewThreadResolved
	// match (thread ID only). Test seam only
	// (SetThreadResolveByIdentityDisabledForTest).
	threadResolveByIdentityOff atomic.Bool

	mu    sync.RWMutex
	items map[string]*ItemState // key: "owner/repo#N"

	// clock stamps EligibilityChangedAt and StatusMovedAt (SetClock); nil means
	// time.Now(). Guarded by mu.
	clock func() time.Time

	// Reverse-lookup indexes maintained on every Apply that touches the relevant fields.
	shaToKey    map[string]string // LinkedPR.HeadSHA → itemKey
	itemIDToKey map[string]string // ItemState.ItemID → itemKey
	prToKey     map[string]string // prKeyFor(repo, prNum) → itemKey

	// pendingCheckRuns buffers check runs for SHAs not yet linked to any item.
	// Populated by applyCheckRunCompleted when shaToKey has no entry for the SHA.
	// Drained into LinkedPR.CheckRuns by the PRHeadSHAUpdated handler when linkage
	// is established. Cleared by Reset to ensure a clean slate after Bootstrap.
	pendingCheckRuns map[string][]gh.CheckRun // SHA → buffered pre-linkage runs

	// repoWorkers tracks repo-scoped (as opposed to per-(Repo,Number)) worker
	// liveness — currently just merge-train workers, which operate on a batch
	// spanning multiple issue numbers and have no single natural item home.
	// Keyed by a trainKey ("owner/repo:baseBranch", engine's mergeTrainKey —
	// since #1648, one entry per independently-dispatched (repo,base) partition;
	// was bare "owner/repo" before). Presence means a worker is in flight for
	// that partition. Mutated via EnterRepoWorker/ExitRepoWorker; read via
	// RepoWorkerActive (exact key), RepoWorkerActiveForAnyBase (repo-wide prefix
	// scan, for a caller that only knows the repo, not the base), and
	// HasInFlightWorker. Guarded by mu, same as items.
	repoWorkers map[string]struct{}

	// engineWriteGrace is the reconcile-protection margin (#2159); zero means
	// DefaultEngineWriteGrace. Guarded by mu.
	engineWriteGrace time.Duration

	observerMu sync.RWMutex
	observers  []observerEntry

	fallback FallbackFetcher
	logger   Logger
}

type observerEntry struct {
	o  Observer
	id uint64
}

// storeOptions holds optional Store configuration.
type storeOptions struct {
	logger Logger
}

// StoreOption is a functional option for NewStore.
type StoreOption func(*storeOptions)

// WithLogger sets a diagnostic logger on the Store. The default is no-op.
func WithLogger(l Logger) StoreOption {
	return func(o *storeOptions) { o.logger = l }
}

var nextObserverID uint64

func newObserverID() uint64 {
	return atomic.AddUint64(&nextObserverID, 1)
}

// NewStore creates a new Store. fallback may be nil, in which case cache misses
// return ErrNotFound instead of triggering a live fetch.
func NewStore(fallback FallbackFetcher, opts ...StoreOption) *Store {
	o := &storeOptions{}
	for _, opt := range opts {
		opt(o)
	}
	return &Store{
		items:            make(map[string]*ItemState),
		shaToKey:         make(map[string]string),
		itemIDToKey:      make(map[string]string),
		prToKey:          make(map[string]string),
		pendingCheckRuns: make(map[string][]gh.CheckRun),
		repoWorkers:      make(map[string]struct{}),
		fallback:         fallback,
		logger:           o.logger,
	}
}

// Apply mutates state. Every state change flows through here.
//
// Returns the updated Snapshot for the affected item, a list of Changes (zero or
// one for single-item mutations; multiple for BoardReconciled), and any error.
//
// If the mutation results in no field change (no-op), no Changes are returned
// and no Observers are notified (invariant I6).
//
// For BoardReconciled, the returned Snapshot is zero-valued; each affected item
// produces one Change in the returned slice.
func (s *Store) Apply(m Mutation) (Snapshot, []Change, error) {
	switch v := m.(type) {
	case BoardReconciled:
		return s.applyBoardReconciled(v)
	case ProjectV2ItemEdited:
		return s.applyProjectV2ItemEdited(v)
	case CheckRunCompleted:
		return s.applyCheckRunCompleted(v)
	case RepoLabelChanged:
		return s.applyRepoLabelChanged(v)
	case RepoMilestoneChanged:
		return s.applyRepoMilestoneChanged(v)
	default:
		return s.applySingleItem(m)
	}
}

// Get returns an immutable snapshot of the current ItemState for the given item.
//
// On cache miss, Get calls FallbackFetcher.FetchItem (if set), applies the result
// as an IssueOpened mutation, and returns the new snapshot (invariant I9).
//
// Returns ErrNotFound if:
//   - the item is not in the cache AND
//   - the fallback is nil OR the fallback also returns an error.
func (s *Store) Get(repo string, number int) (Snapshot, error) {
	key := itemKeyFor(repo, number)

	// Fast path: item in cache.
	s.mu.RLock()
	item, ok := s.items[key]
	if ok {
		snap := newSnapshot(*item)
		s.mu.RUnlock()
		return snap, nil
	}
	s.mu.RUnlock()

	// Cache miss — fetch from GitHub without holding any lock (avoids reentrancy
	// deadlock if FetchItem calls Apply internally).
	if s.fallback == nil {
		return Snapshot{}, ErrNotFound
	}
	fetched, err := s.fallback.FetchItem(repo, number)
	if err != nil {
		s.logf("itemstate: FetchItem(%s#%d) failed, returning ErrNotFound: %v\n", repo, number, err)
		return Snapshot{}, ErrNotFound
	}
	fetched.Repo = repo
	fetched.Number = number

	// Populate cache via the normal Apply path.
	snap, _, applyErr := s.Apply(IssueOpened{Item: fetched})
	if applyErr != nil {
		return Snapshot{}, applyErr
	}
	return snap, nil
}

// Peek returns an immutable snapshot of the item, or ok=false when it is not in
// the cache. Unlike Get it NEVER calls the FallbackFetcher, so it can never
// reach GitHub — the read path for local introspection that must cost zero
// API calls (#1967 R7).
func (s *Store) Peek(repo string, number int) (Snapshot, bool) {
	key := itemKeyFor(repo, number)
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.items[key]
	if !ok {
		return Snapshot{}, false
	}
	return newSnapshot(*item), true
}

// Scan calls visit once per cached item while holding the Store's read lock,
// passing a pointer to the live ItemState. It avoids All()'s deep copy of
// comments, reviews and check runs for callers that need only a few fields
// from every item (the overseer board view, #1967).
//
// visit MUST NOT retain the pointer or anything reachable from it (copy out
// what it needs), MUST NOT mutate it, and MUST NOT block or call back into the
// Store — the read lock is held for the whole scan. Iteration order is
// unspecified.
func (s *Store) Scan(visit func(item *ItemState)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, item := range s.items {
		visit(item)
	}
}

// RepoWorkerKeys returns the keys of every active repo-scoped worker marker
// (see EnterRepoWorker), in unspecified order. Read-only enumeration for local
// introspection (#1967).
func (s *Store) RepoWorkerKeys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0, len(s.repoWorkers))
	for k := range s.repoWorkers {
		keys = append(keys, k)
	}
	return keys
}

// Subscribe registers an observer that will be called after every successful
// non-no-op Apply. Returns an unsubscribe function; calling it removes the
// observer. The unsubscribe function is safe to call concurrently.
func (s *Store) Subscribe(o Observer) func() {
	id := newObserverID()
	s.observerMu.Lock()
	s.observers = append(s.observers, observerEntry{o: o, id: id})
	s.observerMu.Unlock()
	return func() {
		s.observerMu.Lock()
		defer s.observerMu.Unlock()
		for i, e := range s.observers {
			if e.id == id {
				s.observers = append(s.observers[:i], s.observers[i+1:]...)
				return
			}
		}
	}
}

// logf emits a diagnostic message if a logger is configured.
func (s *Store) logf(format string, args ...any) {
	if s.logger != nil {
		s.logger(format, args...)
	}
}

// notify calls each observer with the given Change and Snapshot, outside any lock.
func (s *Store) notify(observers []observerEntry, change Change, snap Snapshot) {
	for _, e := range observers {
		e.o.OnChange(change, snap)
	}
}

// captureObservers returns a snapshot of the current observer list under read lock.
func (s *Store) captureObservers() []observerEntry {
	s.observerMu.RLock()
	defer s.observerMu.RUnlock()
	if len(s.observers) == 0 {
		return nil
	}
	obs := make([]observerEntry, len(s.observers))
	copy(obs, s.observers)
	return obs
}

// ---- single-item mutation dispatch ----

func (s *Store) applySingleItem(m Mutation) (Snapshot, []Change, error) {
	key := m.itemKey()
	if key == "" {
		return Snapshot{}, nil, errors.New("itemstate: mutation returned empty key")
	}

	s.mu.Lock()

	_, existed := s.items[key]
	item := s.getOrCreate(key)
	// Deep-copy before state so no-op detection is not fooled by shared maps/pointers.
	before := newSnapshot(*item).state

	fromProbe := false
	fromLiveRead := false
	if fp, ok := m.(FromProbe); ok {
		fromProbe = true
		m = fp.Inner
	}
	if fl, ok := m.(FromLiveRead); ok {
		fromLiveRead = true
		m = fl.Inner
	}
	flags := s.applyToItem(item, m)
	if existed {
		s.stampEligibility(item, before)
		flags |= clearStatusFacts(item, before)
	}

	// No-op detection: if nothing changed, skip observers. EngineWriteAt is
	// bookkeeping for the reconcile protection (#2159): a redundant engine write
	// or a confirmed record must not surface as a change, so it is compared as
	// equal here (the map itself is kept either way).
	unchanged := before
	unchanged.EngineWriteAt = item.EngineWriteAt
	unchanged.ObservedAt = item.ObservedAt
	if reflect.DeepEqual(unchanged, *item) {
		snap := newSnapshot(*item) // capture while lock held
		s.mu.Unlock()
		return snap, nil, nil
	}

	s.updateIndexes(before, *item, key)

	snap := newSnapshot(*item)
	repo, number := item.Repo, item.Number
	s.mu.Unlock()

	change := Change{Repo: repo, Number: number, Fields: flags, Kind: mutationKind(m)}
	annotateLabelChange(&change, m, before.Labels, snap.state.Labels, before.LabelsKnown || (existed && s.legacyLabelBaseline.Load()))
	annotateLifecycleChange(&change, m, before, snap.state, existed)
	annotateStatusChange(&change, m, before.Status, snap.state.Status, existed)
	switch m.(type) {
	case ShallowBoardItemUpdated:
		change.Path = PathReconcile
	case ItemDeepFetched:
		change.Path = PathDeepFetch
	case ProbeBoardItemUpdated:
		change.Path = PathProbe
	case StatusRefreshed:
		change.Path = PathRefresh
	}
	if fromProbe {
		change.Origin = OriginProbe
		change.Path = PathProbe
	}
	if fromLiveRead {
		change.Origin = OriginLiveRead
	}
	obs := s.captureObservers()
	s.notify(obs, change, snap)

	return snap, []Change{change}, nil
}

// annotateStatusChange records the column before and after for an item that
// already existed, and marks an engine-made move (#2170).
func annotateStatusChange(change *Change, m Mutation, before, after string, existed bool) {
	if _, ok := m.(LocalStatusUpdated); ok {
		change.EngineStatusWrite = true
	}
	if existed && before != after {
		change.StatusFrom, change.StatusTo = before, after
	}
}

// annotateLabelChange fills the label-delta fields of change from a before/after
// label diff. A mutation contributes deltas when it is itself a label write (a
// webhook label event, even for an item not yet cached) or when the item's
// labels were already known before it (labelsKnown). The first label-bearing
// population of an item — whichever fetch carries it — is a baseline and emits
// none (#1968 R3, amended by #2123: "first creation" became "first population
// that carries labels", so a label-less record followed by a deep fetch or
// reconcile is silent).
func annotateLabelChange(change *Change, m Mutation, before, after []string, labelsKnown bool) {
	switch v := m.(type) {
	case LocalLabelAdded:
		change.Origin, change.Requester = OriginEngine, v.Requester
	case LocalLabelRemoved:
		change.Origin, change.Requester = OriginEngine, v.Requester
	case IssueLabeled:
		change.Origin, change.Sender, change.EchoOfEngine = OriginWebhook, v.Sender, v.EchoOfEngine
		if v.EchoOfEngine {
			change.Requester = v.Requester
		}
	case IssueUnlabeled:
		change.Origin, change.Sender, change.EchoOfEngine = OriginWebhook, v.Sender, v.EchoOfEngine
		if v.EchoOfEngine {
			change.Requester = v.Requester
		}
	default:
		if !labelsKnown {
			return
		}
	}
	change.LabelDeltas = diffLabels(before, after)
}

// annotateLifecycleChange fills the arrival, column-move and close fields of
// change (#2123). Created marks a mutation that created the record; PrevStatus
// is set only for a Status change on an item whose previous Status was known
// (anything else is a baseline); Closed marks an open→closed transition on an
// item the store already held.
func annotateLifecycleChange(change *Change, m Mutation, before, after ItemState, existed bool) {
	change.Created = !existed
	if existed && change.Fields&StatusChanged != 0 && before.Status != "" && before.Status != after.Status {
		change.PrevStatus = before.Status
	}
	if existed && !before.IsClosed && after.IsClosed {
		change.Closed = true
	}
	switch v := m.(type) {
	case LocalStatusUpdated:
		change.Origin, change.Requester = OriginEngine, v.Requester
	case IssueClosed:
		change.Origin, change.Sender = OriginWebhook, v.Sender
	case LocalIssueClosed:
		change.Origin = OriginEngine
	case LocalIssueBodyUpdated:
		change.Origin = OriginEngine
	}
}

// getOrCreate returns the existing *ItemState for key, or creates a new zero-value one.
// Must be called with s.mu held for writing.
func (s *Store) getOrCreate(key string) *ItemState {
	if item, ok := s.items[key]; ok {
		return item
	}
	// Parse repo and number from the key "owner/repo#N".
	repo, number := parseKey(key)
	item := &ItemState{Repo: repo, Number: number, AddedAt: time.Now()}
	s.items[key] = item
	return item
}

// applyToItem applies a single-item mutation to item in-place and returns ChangeFlags.
// Must be called with s.mu held for writing.
func (s *Store) applyToItem(item *ItemState, m Mutation) ChangeFlags {
	if flags, ok := s.applyWebhookFact(item, m); ok {
		return flags
	}
	switch v := m.(type) {

	case IssueOpened:
		if v.Partial {
			return s.applyPartialOpened(item, v)
		}
		// Merge labels: opened may arrive out-of-order, after labeled/unlabeled
		// events have already been applied. Unioning preserves any labels added
		// by subsequent delta events rather than overwriting them with the
		// (stale) creation-time label list from the webhook payload.
		merged := v.Item
		merged.Labels = unionStrings(item.Labels, v.Item.Labels)
		if v.PreserveBlockedBy {
			// v.Item.BlockedBy is always empty here (webhook payloads never
			// carry dependency data) — keep whatever the Store already knows
			// rather than letting applyProjectItem wipe it (#1783 follow-up).
			merged.BlockedBy = item.BlockedBy
		}
		return applyProjectItem(item, merged)

	case IssueMilestoneUpdated:
		if observedStaleWebhook(item, observedMilestoneKey, v.At) {
			return 0
		}
		s.observe(item, observedMilestoneKey, v.At)
		return applyMilestone(item, v.Milestone, true)

	case IssueLabeled:
		if s.dropLabelEvent(item, v.Label, v.At, v.EchoOfEngine) {
			return 0
		}
		s.observe(item, engineWriteLabelKey(v.Label), v.At)
		if !containsString(item.Labels, v.Label) {
			item.Labels = append(item.Labels, v.Label)
		}
		return LabelsChanged

	case IssueUnlabeled:
		if s.dropLabelEvent(item, v.Label, v.At, v.EchoOfEngine) {
			return 0
		}
		s.observe(item, engineWriteLabelKey(v.Label), v.At)
		item.Labels = removeString(item.Labels, v.Label)
		return LabelsChanged

	case IssueClosed:
		if observedStaleWebhook(item, observedClosedKey, v.At) {
			return 0
		}
		s.observe(item, observedClosedKey, v.At)
		item.State = "closed"
		item.IsClosed = true
		return StateChanged

	case LocalIssueClosed:
		item.State = "closed"
		item.IsClosed = true
		s.recordEngine(item, engineWriteClosedKey, time.Now())
		return StateChanged | EngineWriteRecordedChanged

	case IssueReopened:
		if observedStaleWebhook(item, observedClosedKey, v.At) {
			return 0
		}
		s.observe(item, observedClosedKey, v.At)
		item.State = "open"
		item.IsClosed = false
		return StateChanged

	case IssueEdited:
		item.Title = v.Title
		item.Body = v.Body
		return TitleBodyChanged

	case LocalIssueBodyUpdated:
		item.Body = v.Body
		return TitleBodyChanged

	case IssueAssigneesUpdated:
		item.Assignees = copyStrings(v.Assignees)
		return AssigneesChanged

	case PRReviewRequested:
		ensureLinkedPR(item, 0)
		item.LinkedPR.ReviewRequests = copyReviewRequests(v.Reviewers)
		return LinkedPRChanged

	case PRReviewRequestRemoved:
		ensureLinkedPR(item, 0)
		item.LinkedPR.ReviewRequests = removeReviewRequest(item.LinkedPR.ReviewRequests, v.Login)
		return LinkedPRChanged

	case IssueCommentCreated:
		// Idempotent: skip if comment with this DatabaseID already exists.
		for _, existing := range item.Comments {
			if existing.DatabaseID == v.Comment.DatabaseID && v.Comment.DatabaseID != 0 {
				return 0
			}
		}
		item.Comments = append(item.Comments, v.Comment)
		return CommentsChanged

	case LocalStatusUpdated:
		s.recordEngine(item, engineWriteStatusKey, time.Now())
		if item.Status != v.NewStatus {
			item.Status = v.NewStatus
			item.Terminal = false
			item.StatusEnteredAt = time.Now()
			item.StatusAtGitHub = time.Time{} // the engine is the writer: daemon time is the move time
			return StatusChanged | EngineWriteRecordedChanged
		}
		return EngineWriteRecordedChanged

	case TerminalFlagSet:
		item.Terminal = v.Terminal
		return TerminalChanged

	case LocalLabelAdded:
		s.recordEngine(item, engineWriteLabelKey(v.Label), time.Now())
		if !containsString(item.Labels, v.Label) {
			item.Labels = append(item.Labels, v.Label)
			return LabelsChanged | EngineWriteRecordedChanged
		}
		return EngineWriteRecordedChanged

	case LocalLabelRemoved:
		s.recordEngine(item, engineWriteLabelKey(v.Label), time.Now())
		if containsString(item.Labels, v.Label) {
			item.Labels = removeString(item.Labels, v.Label)
			return LabelsChanged | EngineWriteRecordedChanged
		}
		return EngineWriteRecordedChanged

	case LocalCommentAdded:
		// Idempotent: skip if comment with this DatabaseID already exists.
		for _, existing := range item.Comments {
			if existing.DatabaseID == v.Comment.DatabaseID && v.Comment.DatabaseID != 0 {
				return 0
			}
		}
		item.Comments = append(item.Comments, v.Comment)
		return CommentsChanged

	case ItemIDRegistered:
		if item.ItemID != v.ItemID {
			item.ItemID = v.ItemID
		}
		// Return 0: updateIndexes fires via reflect.DeepEqual detection when ItemID changed.
		// Dispatch is triggered only by the subsequent UpdateItemStatus call.
		return 0

	case LocalLockAcquired:
		item.Lock = &LockState{
			HolderUser: v.User,
			HeldByThis: true,
			AcquiredAt: v.AcquiredAt,
		}
		var flags ChangeFlags = LockChanged
		if v.Worker != nil {
			w := *v.Worker
			if item.Worker != nil {
				// The placeholder may already carry kind/trigger/turns (#2121).
				if w.Kind == "" {
					w.Kind = item.Worker.Kind
				}
				if w.Trigger == "" {
					w.Trigger = item.Worker.Trigger
				}
			}
			item.Worker = &w
			flags |= WorkerChanged
		}
		return flags

	case LocalLockReleased:
		item.Lock = nil
		return LockChanged

	case ItemDeepFetched:
		// A deep fetch always carries labels. The in-place FetchItemDetails fill
		// of a probe-seeded minimal item leaves its LabelsAbsent marker set, so
		// it is cleared here rather than relying on every caller to (#2123).
		fresh := v.FreshState
		fresh.LabelsAbsent = false
		var flags ChangeFlags
		legacy := s.legacyDeepFetchApply.Load()
		if legacy {
			flags = applyProjectItem(item, fresh)
		} else {
			flags = s.applyDeepFetchedOrdered(item, fresh)
		}
		item.LastDeepFetchAt = time.Now()
		// The freshness baselines only ever move forward: a deep-fetch apply
		// must not lower one that SelfWriteObserved raised while the fetch was in
		// flight, and a cache hit carries the poll-start listing's values (#2344,
		// R4; amends ADR 2180, whose unconditional re-anchor after a live refetch
		// is gone).
		if legacy {
			item.LastSeenSourceUpdatedAt = v.FreshState.UpdatedAt
			item.LastSeenPRUpdatedAt = v.FreshState.LinkedPRUpdatedAt
		} else {
			if v.FreshState.UpdatedAt.After(item.LastSeenSourceUpdatedAt) {
				item.LastSeenSourceUpdatedAt = v.FreshState.UpdatedAt
			}
			if v.FreshState.LinkedPRUpdatedAt.After(item.LastSeenPRUpdatedAt) {
				item.LastSeenPRUpdatedAt = v.FreshState.LinkedPRUpdatedAt
			}
		}
		item.LastDeepFetchFailureAt = time.Time{} // clear failure on success
		return flags | DeepFetchChanged

	case BlockedByEdgeAdded:
		for _, d := range item.BlockedBy {
			if sameDependency(v.Repo, d, v.Dep) {
				s.observe(item, observedBlockedByKey, time.Now())
				return 0
			}
		}
		item.BlockedBy = append(item.BlockedBy, v.Dep)
		s.observe(item, observedBlockedByKey, time.Now())
		return BlockedByChanged

	case BlockedByEdgeRemoved:
		for i, d := range item.BlockedBy {
			if sameDependency(v.Repo, d, v.Dep) {
				// Copy rather than splice in place: snapshots handed out earlier
				// may share the backing array.
				next := make([]gh.Dependency, 0, len(item.BlockedBy)-1)
				next = append(next, item.BlockedBy[:i]...)
				next = append(next, item.BlockedBy[i+1:]...)
				item.BlockedBy = next
				s.observe(item, observedBlockedByKey, time.Now())
				return BlockedByChanged
			}
		}
		return 0

	case StageAttempted:
		ensureStageStateMaps(item)
		item.StageState.LastAttemptAt[v.StageName] = v.At
		if v.Slice {
			item.StageState.BackoffExempt[v.StageName] = true
		} else {
			delete(item.StageState.BackoffExempt, v.StageName)
		}
		return StageStateChanged

	case StageRetryIncremented:
		ensureStageStateMaps(item)
		item.StageState.Attempts[v.StageName]++
		return StageStateChanged

	case StageRetryCleared:
		ensureStageStateMaps(item)
		item.StageState.Attempts[v.StageName] = 0
		item.StageState.SliceRetries[v.StageName] = 0
		item.StageState.ToolsDeniedRetries[v.StageName] = 0
		delete(item.StageState.PRCreationFailed, v.StageName)
		delete(item.StageState.LastTurnsUsed, v.StageName)
		delete(item.StageState.LastTurnsCapped, v.StageName)
		delete(item.StageState.LastTurnsClean, v.StageName)
		delete(item.StageState.StallHintPending, v.StageName)
		delete(item.StageState.StallEpisodeArmed, v.StageName)
		return StageStateChanged

	case SliceRetryIncremented:
		ensureStageStateMaps(item)
		item.StageState.SliceRetries[v.StageName]++
		return StageStateChanged

	case ToolsDeniedRetryIncremented:
		ensureStageStateMaps(item)
		item.StageState.ToolsDeniedRetries[v.StageName]++
		return StageStateChanged

	case NoOpCommentCycleIncremented:
		ensureStageStateMaps(item)
		item.StageState.NoOpCommentCycles[v.StageName]++
		return StageStateChanged

	case NoOpCommentCycleReset:
		// Check before ensureStageStateMaps, not after — same reasoning as
		// ReviewCycleDecremented above: a nil map already reads as zero, and
		// mutating unconditionally would make a truly-fresh item emit a
		// spurious Change even though the counter never left zero.
		if item.StageState.NoOpCommentCycles[v.StageName] == 0 {
			return 0 // no-op: already at zero
		}
		ensureStageStateMaps(item)
		item.StageState.NoOpCommentCycles[v.StageName] = 0
		return StageStateChanged

	case ReviewCycleIncremented:
		ensureStageStateMaps(item)
		item.StageState.ReviewCycles[v.StageName]++
		return StageStateChanged

	case ReviewBlockedCycleIncremented:
		ensureStageStateMaps(item)
		item.StageState.ReviewBlockedCycles[v.StageName]++
		return StageStateChanged

	case ReviewCycleDecremented:
		// Check before ensureStageStateMaps, not after: a nil map reads as
		// the zero value safely, but ensureStageStateMaps's nil->empty-map
		// initialization is itself a state change under applySingleItem's
		// reflect.DeepEqual no-op gate. Mutating unconditionally here would
		// make a truly-fresh item (StageState.ReviewCycles == nil) emit a
		// spurious Change even when the counter itself never left zero.
		if item.StageState.ReviewCycles[v.StageName] == 0 {
			return 0 // no-op: already floored at zero
		}
		ensureStageStateMaps(item)
		item.StageState.ReviewCycles[v.StageName]--
		return StageStateChanged

	case ReviewBlockedCycleDecremented:
		// Zero check before ensureStageStateMaps — see ReviewCycleDecremented.
		if item.StageState.ReviewBlockedCycles[v.StageName] == 0 {
			return 0 // no-op: already floored at zero
		}
		ensureStageStateMaps(item)
		item.StageState.ReviewBlockedCycles[v.StageName]--
		return StageStateChanged

	case DidNotRunReinvokeRecorded:
		ensureStageStateMaps(item)
		item.StageState.DidNotRunReinvokes[v.StageName]++
		return StageStateChanged

	case DidNotRunReinvokesReset:
		if item.StageState.DidNotRunReinvokes[v.StageName] == 0 {
			return 0 // no-op: nothing to reset
		}
		delete(item.StageState.DidNotRunReinvokes, v.StageName)
		return StageStateChanged

	case CIFixCycleIncremented:
		ensureStageStateMaps(item)
		item.StageState.CIFixCycles[v.StageName]++
		return StageStateChanged

	case CIFixCycleDecremented:
		// Zero check before ensureStageStateMaps — see ReviewCycleDecremented.
		if item.StageState.CIFixCycles[v.StageName] == 0 {
			return 0 // no-op: already floored at zero
		}
		ensureStageStateMaps(item)
		item.StageState.CIFixCycles[v.StageName]--
		return StageStateChanged

	case RebaseCycleIncremented:
		ensureStageStateMaps(item)
		item.StageState.RebaseCycles[v.StageName]++
		return StageStateChanged

	case RebaseCycleDecremented:
		// Zero check before ensureStageStateMaps — see ReviewCycleDecremented.
		if item.StageState.RebaseCycles[v.StageName] == 0 {
			return 0 // no-op: already floored at zero
		}
		ensureStageStateMaps(item)
		item.StageState.RebaseCycles[v.StageName]--
		return StageStateChanged

	case EnqueueCycleIncremented:
		ensureStageStateMaps(item)
		item.StageState.EnqueueCycles[v.StageName]++
		return StageStateChanged

	case PRCreationFailedRecorded:
		ensureStageStateMaps(item)
		item.StageState.PRCreationFailed[v.StageName] = true
		return StageStateChanged

	case EnginePaused:
		ensureStageStateMaps(item)
		item.StageState.PausedByEngine[v.StageName] = true
		return StageStateChanged

	case EngineUnpaused:
		ensureStageStateMaps(item)
		delete(item.StageState.PausedByEngine, v.StageName)
		return StageStateChanged

	case EngineCyclesCleared:
		ensureStageStateMaps(item)
		delete(item.StageState.ReviewCycles, v.StageName)
		delete(item.StageState.ReviewBlockedCycles, v.StageName)
		delete(item.StageState.CIFixCycles, v.StageName)
		delete(item.StageState.RebaseCycles, v.StageName)
		delete(item.StageState.EnqueueCycles, v.StageName)
		delete(item.StageState.NoOpCommentCycles, v.StageName)
		delete(item.StageState.DidNotRunReinvokes, v.StageName)
		return StageStateChanged

	case LinkageHealAttempted:
		ensureStageStateMaps(item)
		item.StageState.LinkageHealAttempted[v.StageName] = v.PRSHA
		return StageStateChanged

	case StageTurnUsageRecorded:
		ensureStageStateMaps(item)
		item.StageState.LastTurnsUsed[v.StageName] = v.TurnsUsed
		item.StageState.LastTurnsCapped[v.StageName] = v.Capped
		item.StageState.LastTurnsClean[v.StageName] = v.Clean
		return StageStateChanged

	case StallHintArmed:
		ensureStageStateMaps(item)
		item.StageState.StallHintPending[v.StageName] = true
		item.StageState.StallEpisodeArmed[v.StageName] = true
		return StageStateChanged

	case StallHintConsumed:
		ensureStageStateMaps(item)
		delete(item.StageState.StallHintPending, v.StageName)
		return StageStateChanged

	case StageLastAttemptCleared:
		ensureStageStateMaps(item)
		delete(item.StageState.LastAttemptAt, v.StageName)
		return StageStateChanged

	case CommentProcessed:
		ensureStageStateMaps(item)
		item.StageState.ProcessedComments[v.CommentID] = v.At
		return StageStateChanged

	case CooldownRecorded:
		if item.CooldownAt == nil {
			item.CooldownAt = make(map[string]time.Time)
		}
		item.CooldownAt[v.Reason] = v.Until
		return CooldownChanged

	case ExpiredCooldownsConsumed:
		var deleted bool
		for reason, t := range item.CooldownAt {
			if reason == ArchiveEligibleCooldown || t.IsZero() || v.Now.Before(t) {
				continue
			}
			delete(item.CooldownAt, reason)
			deleted = true
		}
		if deleted {
			return CooldownChanged
		}
		return 0

	case LabelAppliedAtRecorded:
		if item.LabelAppliedAt == nil {
			item.LabelAppliedAt = make(map[string]time.Time)
		}
		item.LabelAppliedAt[v.Label] = v.At
		return LabelAppliedAtChanged

	case WorkerEntered:
		w := &WorkerHandle{StageName: v.StageName, StartedAt: v.StartedAt, LastSignAt: v.StartedAt,
			Kind: v.Kind, Trigger: v.Trigger}
		if v.Queued {
			w.Queued = true
			w.QueuedSince = v.QueuedSince
			if w.QueuedSince.IsZero() {
				w.QueuedSince = v.StartedAt
			}
		}
		item.Worker = w
		var flags ChangeFlags = WorkerChanged | WorkerLifecycleChanged
		// A stage-run dispatch supersedes any retry it was waiting on.
		if (v.Kind == "" || v.Kind == WorkerKindStageRun) && item.PendingRetry != nil {
			item.PendingRetry = nil
			flags |= StatusFactsChanged
		}
		return flags

	case WorkerSlotAcquired:
		if item.Worker == nil {
			return 0 // no-op: the worker already exited
		}
		item.Worker.Queued = false
		item.Worker.QueuedSince = time.Time{}
		item.Worker.ReservedSlot = v.Reserved
		item.Worker.StartedAt = v.At
		item.Worker.LastSignAt = v.At
		return WorkerChanged

	case WorkerKindSet:
		if item.Worker == nil {
			return 0
		}
		switch item.Worker.Kind {
		case "", WorkerKindStageRun, WorkerKindCommentReview:
		default:
			return 0 // a reinvoke kind is never overridden
		}
		if item.Worker.Kind == v.Kind && item.Worker.Trigger == v.Trigger {
			return 0
		}
		item.Worker.Kind = v.Kind
		item.Worker.Trigger = v.Trigger
		return WorkerChanged

	case WorkerTriggerSet:
		if item.Worker == nil || item.Worker.Trigger == v.Trigger {
			return 0
		}
		item.Worker.Trigger = v.Trigger
		return WorkerChanged

	case WorkerTurnsRecorded:
		if item.Worker == nil {
			return 0
		}
		known := v.Turns > 0
		if item.Worker.TurnsKnown == known && item.Worker.TurnsUsed == v.Turns && item.Worker.TurnsMax == v.Max {
			return 0
		}
		switch {
		case !known:
			item.Worker.LastTurnAt = time.Time{}
		case v.Turns > item.Worker.TurnsUsed:
			item.Worker.LastTurnAt = s.nowLocked()
		}
		item.Worker.TurnsUsed = v.Turns
		item.Worker.TurnsKnown = known
		item.Worker.TurnsMax = v.Max
		return WorkerChanged

	case RetryScheduled:
		r := v.Retry
		item.PendingRetry = &r
		return StatusFactsChanged

	case GateHoldRecorded:
		h := v.Hold
		h.IDs = copyStrings(v.Hold.IDs)
		if item.GateHold != nil && item.GateHold.Gate == h.Gate && !item.GateHold.Since.IsZero() {
			h.Since = item.GateHold.Since
		}
		item.GateHold = &h
		return StatusFactsChanged

	case GateHoldCleared:
		if item.GateHold == nil || (v.Gate != "" && item.GateHold.Gate != v.Gate) {
			return 0
		}
		item.GateHold = nil
		return StatusFactsChanged

	case ConflictResolutionSet:
		if !v.Active {
			if item.ConflictResolution == nil {
				return 0
			}
			item.ConflictResolution = nil
			return StatusFactsChanged
		}
		item.ConflictResolution = &ConflictResolution{Queued: v.Queued, Since: v.Since, GeneralSlot: v.GeneralSlot}
		return StatusFactsChanged

	case RebaseCauseSet:
		if item.RebaseCause == v.Cause {
			return 0
		}
		item.RebaseCause = v.Cause
		return StatusFactsChanged

	case WorkerHeartbeat:
		if item.Worker == nil {
			return 0 // no-op: heartbeat for a worker that has already exited
		}
		item.Worker.LastSignAt = v.At
		return WorkerChanged

	case WorkerPIDSet:
		if item.Worker == nil {
			return 0 // no-op: worker already exited
		}
		item.Worker.PID = v.PID
		return WorkerChanged

	case WorkerExited:
		if item.Worker == nil {
			return 0 // no-op when Worker is already nil (e.g. duplicate WorkerExited from nested defers — the inner processItem defer fires first per Go's LIFO order, then the goroutine-level defer in poll.go finds Worker already cleared)
		}
		item.Worker = nil
		return WorkerChanged | WorkerLifecycleChanged

	case InvocationRecorded:
		item.LastInvocationCompleted = v.Completed
		item.LastInvocationBlocked = v.Blocked
		item.LastInvocationErrored = v.Errored
		item.LastInvocationTurnLimited = v.TurnLimited
		item.LastInvocationIsComment = v.IsComment
		item.LastInvocationDuration = v.Duration
		item.LastTokenUsage = v.Usage
		item.LastInvocationRequestedModel = v.RequestedModel
		return InvocationChanged

	case DeepFetchFailed:
		item.LastDeepFetchFailureAt = v.At
		return DeepFetchChanged

	case CIMergePendingStarted:
		ensureLinkedPR(item, 0)
		item.LinkedPR.CIMergePendingSince = v.At
		return LinkedPRChanged

	case CIMergePendingCleared:
		if item.LinkedPR != nil {
			item.LinkedPR.CIMergePendingSince = time.Time{}
		}
		return LinkedPRChanged

	case ValidateCompletedAtSHA:
		ensureLinkedPR(item, 0)
		item.LinkedPR.ValidateCompletedSHA = v.SHA
		return LinkedPRChanged

	case ValidateCompletedAtSHACleared:
		if item.LinkedPR != nil {
			item.LinkedPR.ValidateCompletedSHA = ""
		}
		return LinkedPRChanged

	case PRChecksObserved:
		ensureLinkedPR(item, 0)
		if item.LinkedPR.HasHadChecks {
			return 0 // already set; no-op
		}
		item.LinkedPR.HasHadChecks = true
		return LinkedPRChanged

	case PREnqueueRecorded:
		ensureLinkedPR(item, 0)
		item.LinkedPR.LastEnqueuedSHA = v.SHA
		return LinkedPRChanged

	case CIFixNoOpRecorded:
		ensureLinkedPR(item, 0)
		item.LinkedPR.LastCIFixNoOpSHA = v.SHA
		return LinkedPRChanged

	case BaseBranchWarnRecorded:
		if item.BaseBranchWarned == nil {
			item.BaseBranchWarned = make(map[string]bool)
		}
		item.BaseBranchWarned[v.Branch] = true
		return BaseBranchChanged

	case PRReviewSubmitted:
		// Reviews are ordered per author: one reviewer's newer review says nothing
		// about another's older one, and webhook deliveries arrive out of order. The
		// PR-wide record is only ever written by a whole-list read (a deep fetch)
		// and still orders a webhook against it.
		authorKey := observedReviewAuthorKey(v.Review.Author)
		submitKey := observedReviewSubmitKey(v.Review.Author)
		// An edit or dismissal is stamped with its receipt time, so it is judged
		// against the PR-wide record only; a submission is judged against the
		// author's last submission, never against a revision's receipt time (a late
		// dismissal must not make a newer re-review look old).
		if observedStaleWebhook(item, observedReviewsKey, v.At) || (!v.Revision && observedStaleWebhook(item, submitKey, v.At)) {
			return 0
		}
		ensureLinkedPR(item, v.Number)
		s.observe(item, authorKey, v.At)
		if !v.Revision {
			s.observe(item, submitKey, v.At)
		}
		// One shape whichever producer filled the list: the latest review per
		// author, a re-review or an edit replacing the earlier entry (#2348, R5).
		if s.ordering() {
			item.LinkedPR.Reviews = mergeReviews(item.LinkedPR.Reviews, v.Review)
			return LinkedPRChanged
		}
		// Upsert by DatabaseID so a re-review replaces the prior entry.
		for i, r := range item.LinkedPR.Reviews {
			if r.DatabaseID == v.Review.DatabaseID && v.Review.DatabaseID != 0 {
				item.LinkedPR.Reviews[i] = v.Review
				return LinkedPRChanged
			}
		}
		item.LinkedPR.Reviews = append(item.LinkedPR.Reviews, v.Review)
		return LinkedPRChanged

	case PRReviewCommentCreated:
		ensureLinkedPR(item, v.PRNumber)
		// Idempotent: skip if comment with this NodeID already exists.
		for _, existing := range item.LinkedPR.ThreadComments {
			if existing.ID == v.Comment.ID {
				return 0
			}
		}
		item.LinkedPR.ThreadComments = append(item.LinkedPR.ThreadComments, v.Comment)
		return LinkedPRChanged | CommentsChanged

	case DeepFetchInvalidated:
		item.LastDeepFetchAt = time.Time{}
		item.LastSeenSourceUpdatedAt = time.Time{}
		item.LastSeenPRUpdatedAt = time.Time{}
		return DeepFetchChanged

	case DependenciesInvalidated:
		var flags ChangeFlags
		if !item.LastDeepFetchAt.IsZero() || !item.LastSeenSourceUpdatedAt.IsZero() || !item.LastSeenPRUpdatedAt.IsZero() {
			item.LastDeepFetchAt = time.Time{}
			item.LastSeenSourceUpdatedAt = time.Time{}
			item.LastSeenPRUpdatedAt = time.Time{}
			flags |= DeepFetchChanged | DependenciesInvalidatedChanged
		}
		if _, ok := item.CooldownAt[DepBlockedCooldown]; ok && slices.Contains(item.Labels, "fabrik:blocked") {
			delete(item.CooldownAt, DepBlockedCooldown)
			flags |= CooldownChanged | DependenciesInvalidatedChanged
		}
		return flags

	case SelfWriteObserved:
		at := v.At
		if s.legacyLocalClockSelfWrite.Load() {
			at = time.Now()
		}
		if !at.IsZero() && at.After(item.LastSeenSourceUpdatedAt) {
			item.LastSeenSourceUpdatedAt = at
			return SelfWriteBaselineChanged
		}
		return 0

	case PRHeadSHAUpdated:
		auth := authorityOf(v.At, v.AtIsFetchStart, s.graceLocked())
		if (v.SHA == "" || (v.FillOnly && item.LinkedPR != nil && item.LinkedPR.HeadSHA != "")) && s.ordering() {
			// A link-only write (a payload that carries the PR but not its head)
			// establishes the linkage and writes nothing else (#2348, R3).
			ensureLinkedPR(item, v.LinkedPRNum)
			if v.LinkedPRNum != 0 {
				item.LinkedPR.Number = v.LinkedPRNum
			}
			return LinkedPRChanged
		}
		stale := observedStale
		if !v.AtIsFetchStart {
			stale = observedStaleWebhook
		}
		if stale(item, observedHeadKey, auth) {
			return 0
		}
		ensureLinkedPR(item, v.LinkedPRNum)
		s.observe(item, observedHeadKey, auth)
		if v.LinkedPRNum != 0 {
			item.LinkedPR.Number = v.LinkedPRNum
		}
		flags := ChangeFlags(LinkedPRChanged)
		if v.SHA != item.LinkedPR.HeadSHA && item.LinkedPR.HeadSHA != "" {
			item.LinkedPR.LastHeadSHAUpdate = time.Now()
			// A fresh push resets CI entirely — that's progress in its own
			// right, not merely a prerequisite for future progress (ADR-1410).
			item.LinkedPR.LastCIProgressAt = time.Now()
			// The outgoing SHA's check runs never apply to the new head.
			// Prune them so CheckRunsBySHA(newSHA) — and boardcache reads
			// that trust it — can't be shadowed by a stale run left behind
			// from a prior push (#958 leg 3).
			if len(item.LinkedPR.CheckRuns) > 0 {
				item.LinkedPR.CheckRuns = nil
				flags |= CheckRunChanged
			}
		}
		// The overseer CI verdict is valid for one head only (#2122, FR-007):
		// drop it when the head moves, including the first head the engine
		// records after a verdict was computed for the facts' head.
		if item.LinkedPR.CIVerdict.HeadSHA != "" && item.LinkedPR.CIVerdict.HeadSHA != v.SHA {
			item.LinkedPR.CIVerdict = CIVerdictRecord{}
			flags |= PRFactsChanged
		}
		item.LinkedPR.HeadSHA = v.SHA
		// A head that disagrees with the one the facts were read for has no
		// agreed head: no verdict applies to either (#2122).
		if item.LinkedPR.CIVerdict.HeadSHA != "" && item.LinkedPR.AgreedHead() != item.LinkedPR.CIVerdict.HeadSHA {
			item.LinkedPR.CIVerdict = CIVerdictRecord{}
			flags |= PRFactsChanged
		}
		// Drain any pre-linkage check runs buffered for this SHA.
		if pending, ok := s.pendingCheckRuns[v.SHA]; ok && len(pending) > 0 {
			drainedChanged := false
			for _, run := range pending {
				var changed bool
				item.LinkedPR.CheckRuns, changed = upsertCheckRunByID(item.LinkedPR.CheckRuns, run)
				drainedChanged = drainedChanged || changed
			}
			item.LinkedPR.HasHadChecks = true
			if drainedChanged {
				item.LinkedPR.LastCIProgressAt = time.Now()
			}
			delete(s.pendingCheckRuns, v.SHA)
			flags |= CheckRunChanged
		}
		return flags

	case LabelsRead:
		return s.applyLabelsRead(item, v)

	case PRReviewsRead:
		return s.applyPRReviewsRead(item, v)

	case PRStandingReviewsRead:
		if item.LinkedPR == nil && v.PRNumber == 0 {
			return 0
		}
		ensureLinkedPR(item, v.PRNumber)
		if reflect.DeepEqual(item.LinkedPR.StandingReviews, v.Reviews) {
			return 0
		}
		item.LinkedPR.StandingReviews = copyPRReviews(v.Reviews)
		return 0

	case LinkedPRStateObserved:
		// A single-PR read is a direct, consistent GET, not a lagging listing: it is
		// judged by its own start, so a webhook or PR update recorded in the previous
		// grace window cannot drop a merge just confirmed. The baseline it records is
		// still the listing-lag lower bound, like every other fetch (#2350).
		auth := authorityOf(v.At, true, s.graceLocked())
		if s.ordering() && observedStale(item, observedLinkedPRKey, v.At) {
			return 0
		}
		ensureLinkedPR(item, v.PRNumber)
		s.observe(item, observedLinkedPRKey, auth)
		var flags ChangeFlags
		if item.LinkedPR.Number != v.PRNumber && v.PRNumber != 0 {
			item.LinkedPR.Number = v.PRNumber
			flags |= LinkedPRChanged
		}
		if item.LinkedPR.State != v.State || item.LinkedPR.Merged != v.Merged {
			item.LinkedPR.State = v.State
			item.LinkedPR.Merged = v.Merged
			flags |= LinkedPRChanged | PRStateChanged
		}
		return flags

	case PRDetailsUpdated:
		auth := authorityOf(v.At, v.AtIsFetchStart, s.graceLocked())
		if observedStale(item, observedLinkedPRKey, auth) {
			return 0
		}
		// A merge is irreversible: once the Store holds PR N as merged, a later
		// write for the same PR that says open/unmerged is a lagging read (the list
		// endpoint trails a merge by up to ~45 s, longer than the grace window the
		// ordering rule shifts by), never a revert. Ordering alone cannot tell them
		// apart, so the recorded merge is monotonic for that PR number (#2350).
		keepMerged := s.ordering() && item.LinkedPR != nil && item.LinkedPR.Merged &&
			item.LinkedPR.Number == v.PRNumber && !v.Merged
		ensureLinkedPR(item, v.PRNumber)
		s.observe(item, observedLinkedPRKey, auth)
		item.LinkedPR.Number = v.PRNumber
		item.LinkedPR.Title = v.Title
		item.LinkedPR.Draft = v.Draft
		if !keepMerged {
			item.LinkedPR.State = v.State
			item.LinkedPR.Merged = v.Merged
		}
		return LinkedPRChanged | PRStateChanged

	case PRFactsObserved:
		if item.LinkedPR == nil || (v.PRNumber != 0 && item.LinkedPR.Number != v.PRNumber) {
			return 0
		}
		lpr := item.LinkedPR
		facts := v.Facts
		if facts.State != "open" || facts.Merged {
			// No open-PR verdict applies to a merged or closed PR.
			lpr.CIVerdict = CIVerdictRecord{}
		}
		changed := !prFactsEqual(lpr.Facts, facts)
		lpr.Facts = facts
		// Facts read for a head the engine has not recorded (or the reverse) leave
		// no agreed head: drop any verdict that is not for the agreed one.
		if lpr.CIVerdict.HeadSHA != "" && lpr.AgreedHead() != lpr.CIVerdict.HeadSHA {
			lpr.CIVerdict = CIVerdictRecord{}
			changed = true
		}
		if !changed {
			return 0
		}
		return PRFactsChanged

	case CIVerdictObserved:
		if item.LinkedPR == nil || v.Verdict.HeadSHA == "" || item.LinkedPR.AgreedHead() != v.Verdict.HeadSHA {
			return 0
		}
		cur := item.LinkedPR.CIVerdict
		if cur.Verdict == v.Verdict.Verdict && cur.HeadSHA == v.Verdict.HeadSHA &&
			cur.RunsFingerprint == v.Verdict.RunsFingerprint && cur.ObservedAt.Equal(v.Verdict.ObservedAt) &&
			stringsEqual(cur.Failing, v.Verdict.Failing) {
			return 0
		}
		nv := v.Verdict
		nv.Failing = copyStrings(v.Verdict.Failing)
		item.LinkedPR.CIVerdict = nv
		return PRFactsChanged

	case ReviewThreadCommentAdded:
		ensureLinkedPR(item, 0)
		// Idempotent by NodeID.
		for _, existing := range item.LinkedPR.ThreadComments {
			if existing.ID == v.Comment.ID {
				return 0
			}
		}
		item.LinkedPR.ThreadComments = append(item.LinkedPR.ThreadComments, v.Comment)
		return LinkedPRChanged | CommentsChanged

	case CommentBreakerInvocationRecorded:
		if !v.Cutoff.IsZero() {
			pruned := item.CommentBreaker.InvocationsAt[:0]
			for _, at := range item.CommentBreaker.InvocationsAt {
				if !at.Before(v.Cutoff) {
					pruned = append(pruned, at)
				}
			}
			item.CommentBreaker.InvocationsAt = pruned
		}
		item.CommentBreaker.InvocationsAt = append(item.CommentBreaker.InvocationsAt, v.At)
		item.CommentBreaker.LastAuthor = v.Author
		return CommentBreakerChanged

	case CommentBreakerReset:
		if len(item.CommentBreaker.InvocationsAt) == 0 && item.CommentBreaker.LastAuthor == "" {
			return 0 // no-op: already reset
		}
		item.CommentBreaker.InvocationsAt = nil
		item.CommentBreaker.LastAuthor = ""
		return CommentBreakerChanged

	case ShallowBoardItemUpdated:
		flags := applyShallowItem(item, v.Item, v.FetchedAt, s.graceLocked(), time.Now())
		auth := authorityOf(v.FetchedAt, true, s.graceLocked())
		s.observe(item, observedStatusKey, auth)
		s.observe(item, observedClosedKey, auth)
		if !v.Item.LabelsAbsent {
			s.observe(item, observedLabelsKey, auth)
		}
		if v.Item.MilestoneKnown {
			s.observe(item, observedMilestoneKey, auth)
		}
		return flags

	case ProbeBoardItemUpdated:
		flags := applyProbeItem(item, v.Item, v.FetchedAt, s.graceLocked(), time.Now())
		auth := authorityOf(v.FetchedAt, true, s.graceLocked())
		s.observe(item, observedStatusKey, auth)
		s.observe(item, observedClosedKey, auth)
		return flags

	case StatusRefreshed:
		flags := applyStatusRefresh(item, v.Status, v.FetchedAt, s.graceLocked(), time.Now())
		if v.Status != "" {
			s.observe(item, observedStatusKey, authorityOf(v.FetchedAt, true, s.graceLocked()))
		}
		return flags
	}

	return 0
}

// applyBoardReconciled processes a bulk board snapshot, updating or creating each item.
func (s *Store) applyBoardReconciled(v BoardReconciled) (Snapshot, []Change, error) {
	var changes []Change
	obs := s.captureObservers()

	for _, pi := range v.Items {
		key := itemKeyFor(pi.Repo, pi.Number)
		if key == "" {
			continue
		}

		s.mu.Lock()
		_, existed := s.items[key]
		item := s.getOrCreate(key)
		before := newSnapshot(*item).state
		flags := applyProjectItemAuthoritative(item, pi)
		if existed {
			s.stampEligibility(item, before)
		}

		if reflect.DeepEqual(before, *item) {
			s.mu.Unlock()
			continue
		}

		s.updateIndexes(before, *item, key)
		snap := newSnapshot(*item)
		repo, number := item.Repo, item.Number
		s.mu.Unlock()

		change := Change{Repo: repo, Number: number, Fields: flags, Path: PathReconcile, Kind: KindBoardReconcile}
		if before.LabelsKnown || (existed && s.legacyLabelBaseline.Load()) {
			change.LabelDeltas = diffLabels(before.Labels, snap.state.Labels)
		}
		annotateLifecycleChange(&change, nil, before, snap.state, existed)
		annotateStatusChange(&change, nil, before.Status, snap.state.Status, existed)
		s.notify(obs, change, snap)
		changes = append(changes, change)
	}

	return Snapshot{}, changes, nil
}

// applyProjectV2ItemEdited handles a board-status update keyed by project item ID.
func (s *Store) applyProjectV2ItemEdited(v ProjectV2ItemEdited) (Snapshot, []Change, error) {
	s.mu.Lock()
	key, ok := s.itemIDToKey[v.ItemID]
	if !ok {
		s.mu.Unlock()
		s.logf("ProjectV2ItemEdited: unknown itemID %s", v.ItemID)
		return Snapshot{}, nil, nil
	}
	item := s.items[key]
	obsAt := v.Observed
	if obsAt.IsZero() {
		obsAt = v.At
	}
	obsAt = authorityOf(obsAt, v.ObservedIsFetchStart, s.graceLocked())
	stale := observedStale
	if !v.ObservedIsFetchStart {
		stale = observedStaleWebhook // a webhook's own second-resolution GitHub time
	}
	if stale(item, observedStatusKey, obsAt) {
		s.mu.Unlock()
		return Snapshot{}, nil, nil // older than the recorded Status: dropped silently (#2348)
	}
	before := newSnapshot(*item).state
	s.observe(item, observedStatusKey, obsAt)
	if item.Status != v.NewStatus {
		item.Status = v.NewStatus
		item.Terminal = false
		item.StatusEnteredAt = time.Now()
		item.StatusAtGitHub = v.At // zero when the payload carried no updated_at
		s.stampEligibility(item, before)
	}
	before.ObservedAt = item.ObservedAt // bookkeeping, not a change (#2348)
	if reflect.DeepEqual(before, *item) {
		snap := newSnapshot(*item)
		s.mu.Unlock()
		return snap, nil, nil
	}
	snap := newSnapshot(*item)
	repo, number := item.Repo, item.Number
	s.mu.Unlock()

	change := Change{Repo: repo, Number: number, Fields: StatusChanged, Kind: KindProjectEdited}
	if before.Status != "" && before.Status != snap.state.Status {
		change.PrevStatus = before.Status
	}
	if v.Sender != "" || v.EchoOfEngine {
		change.Origin, change.Sender, change.EchoOfEngine = OriginWebhook, v.Sender, v.EchoOfEngine
		if v.EchoOfEngine {
			change.Requester = v.Requester
		}
	}
	change.StatusAt = v.At
	annotateStatusChange(&change, nil, before.Status, snap.state.Status, true)
	obs := s.captureObservers()
	s.notify(obs, change, snap)
	return snap, []Change{change}, nil
}

// applyCheckRunCompleted routes a check run to the item whose LinkedPR.HeadSHA matches.
// When the SHA is not yet linked to any item, the run is buffered in pendingCheckRuns
// and a CheckRunChanged change is returned so observers can see pre-linkage arrivals.
// The buffer is drained into the item's LinkedPR.CheckRuns when PRHeadSHAUpdated fires.
func (s *Store) applyCheckRunCompleted(v CheckRunCompleted) (Snapshot, []Change, error) {
	s.mu.Lock()
	key, ok := s.shaToKey[v.SHA]
	if !ok {
		// SHA not yet linked — buffer the run in pendingCheckRuns by ID (upsert).
		runs, changed := upsertCheckRunByID(s.pendingCheckRuns[v.SHA], v.Run)
		if !changed {
			// Identical duplicate — no state change, no observer notification.
			s.mu.Unlock()
			return Snapshot{}, nil, nil
		}
		s.pendingCheckRuns[v.SHA] = runs
		s.mu.Unlock()
		s.logf("CheckRunCompleted: unknown SHA %s — buffered in pendingCheckRuns", v.SHA)
		change := Change{Fields: CheckRunChanged}
		obs := s.captureObservers()
		s.notify(obs, change, Snapshot{})
		return Snapshot{}, []Change{change}, nil
	}
	item := s.items[key]
	before := newSnapshot(*item).state
	if item.LinkedPR == nil {
		item.LinkedPR = &LinkedPRState{}
	}
	// Update or append the check run by ID.
	var changed bool
	item.LinkedPR.CheckRuns, changed = upsertCheckRunByID(item.LinkedPR.CheckRuns, v.Run)
	item.LinkedPR.HasHadChecks = true
	if changed {
		// A new check-run ID appearing, or an existing one differing at all
		// from its prior entry per upsertCheckRunByID's reflect.DeepEqual —
		// not only Status/Conclusion, but also OutputSummary/OutputText/
		// DetailsURL/HTMLURL changing on an otherwise-unchanged run — counts
		// as observable CI progress (ADR-1410, R2). Deliberately permissive:
		// GitHub reporting any change on a check run is still evidence it is
		// alive, even when the change itself is weak signal on its own.
		item.LinkedPR.LastCIProgressAt = time.Now()
	}

	if reflect.DeepEqual(before, *item) {
		snap := newSnapshot(*item)
		s.mu.Unlock()
		return snap, nil, nil
	}
	snap := newSnapshot(*item)
	repo, number := item.Repo, item.Number
	s.mu.Unlock()

	change := Change{Repo: repo, Number: number, Fields: LinkedPRChanged, Kind: "check-run-completed"}
	obs := s.captureObservers()
	s.notify(obs, change, snap)
	return snap, []Change{change}, nil
}

// upsertCheckRunByID inserts or updates run in runs by ID.
// Returns the updated slice and true if the slice was modified; returns the
// original slice and false when the same-ID run was already present with
// identical content (no-op), so callers can skip emitting a change.
func upsertCheckRunByID(runs []gh.CheckRun, run gh.CheckRun) ([]gh.CheckRun, bool) {
	for i, existing := range runs {
		if existing.ID == run.ID {
			if reflect.DeepEqual(existing, run) {
				return runs, false
			}
			runs[i] = run
			return runs, true
		}
	}
	return append(runs, run), true
}

// updateIndexes keeps shaToKey, itemIDToKey, and prToKey consistent after a mutation.
// Must be called with s.mu held for writing.
func (s *Store) updateIndexes(before, after ItemState, key string) {
	// ItemID index.
	if before.ItemID != after.ItemID {
		if before.ItemID != "" {
			delete(s.itemIDToKey, before.ItemID)
		}
		if after.ItemID != "" {
			s.itemIDToKey[after.ItemID] = key
		}
	} else if after.ItemID != "" {
		s.itemIDToKey[after.ItemID] = key
	}

	// HeadSHA index.
	beforeSHA := ""
	afterSHA := ""
	if before.LinkedPR != nil {
		beforeSHA = before.LinkedPR.HeadSHA
	}
	if after.LinkedPR != nil {
		afterSHA = after.LinkedPR.HeadSHA
	}
	if beforeSHA != afterSHA {
		if beforeSHA != "" {
			delete(s.shaToKey, beforeSHA)
		}
		if afterSHA != "" {
			s.shaToKey[afterSHA] = key
		}
	} else if afterSHA != "" {
		s.shaToKey[afterSHA] = key
	}

	// PR-number index: maps prKeyFor(repo, prNum) → itemKey.
	beforePRNum := 0
	afterPRNum := 0
	if before.LinkedPR != nil {
		beforePRNum = before.LinkedPR.Number
	}
	if after.LinkedPR != nil {
		afterPRNum = after.LinkedPR.Number
	}
	if beforePRNum != afterPRNum {
		if beforePRNum != 0 {
			delete(s.prToKey, prKeyFor(before.Repo, beforePRNum))
		}
		if afterPRNum != 0 {
			s.prToKey[prKeyFor(after.Repo, afterPRNum)] = key
		}
	} else if afterPRNum != 0 {
		s.prToKey[prKeyFor(after.Repo, afterPRNum)] = key
	}
}

// ---- helpers ----

// HasItems reports whether the Store contains at least one item. O(1) and
// non-allocating. Safe to call concurrently with Apply.
func (s *Store) HasItems() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.items) > 0
}

// All returns an immutable snapshot of every item currently in the Store.
// The returned slice is a point-in-time snapshot; subsequent mutations do not
// affect it. Safe to call concurrently with Apply.
func (s *Store) All() []Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snaps := make([]Snapshot, 0, len(s.items))
	for _, item := range s.items {
		snaps = append(snaps, newSnapshot(*item))
	}
	return snaps
}

// EnterRepoWorker marks key as having an active repo-scoped worker (currently:
// a merge-train worker spanning a batch of items). Idempotent. Since #1648, key
// is typically a per-(repo, base) composite ("owner/repo:baseBranch", see
// engine's mergeTrainKey) rather than a bare "owner/repo" — this map doesn't
// care about key shape, it just needs the caller to be consistent between
// Enter/Exit/RepoWorkerActive for the same logical worker.
func (s *Store) EnterRepoWorker(repoKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repoWorkers[repoKey] = struct{}{}
}

// ExitRepoWorker clears the repo-scoped worker marker for key. Safe to call
// even if no marker is set (no-op).
func (s *Store) ExitRepoWorker(repoKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.repoWorkers, repoKey)
}

// RepoWorkerActive reports whether a repo-scoped worker is currently marked
// in-flight for the exact key given (typically a per-(repo,base) composite
// key since #1648 — see EnterRepoWorker).
func (s *Store) RepoWorkerActive(repoKey string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.repoWorkers[repoKey]
	return ok
}

// RepoWorkerActiveForAnyBase reports whether any repo-scoped worker is active
// for repoKey ("owner/repo"), regardless of which base branch partition it was
// dispatched for. Since #1648 a single repo can have several concurrent
// merge-train workers registered under composite keys ("owner/repo:base1",
// "owner/repo:base2", ...); callers that only know the repo (not which base a
// particular item resolves to — e.g. a stranded closed item being rescued out
// of a holding stage) need this repo-wide "is anything live" answer instead of
// an exact-key lookup. Matches any key equal to repoKey itself (the bare,
// pre-#1648 key shape, kept for defense-in-depth) or prefixed with
// repoKey+":" — mirrors the repo-prefix-scan precedent already used by
// resetTrialCounter over mergeTrainRunawayAlerted.
func (s *Store) RepoWorkerActiveForAnyBase(repoKey string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.repoWorkers[repoKey]; ok {
		return true
	}
	prefix := repoKey + ":"
	for k := range s.repoWorkers {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

// HasInFlightWorker reports whether any worker — per-item (WorkerEntered on a
// (Repo, Number)) or repo-scoped (EnterRepoWorker on a repo) — is currently
// in flight. This is the single authoritative answer to "is a worker running"
// consumed by the auto-upgrade idle guard: neither registry alone is
// sufficient, since a merge-train worker registers only the latter.
func (s *Store) HasInFlightWorker() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.repoWorkers) > 0 {
		return true
	}
	for _, item := range s.items {
		if item.Worker != nil {
			return true
		}
	}
	return false
}

// Remove deletes the item identified by (repo, number) from the Store and
// updates the shaToKey, itemIDToKey, and prToKey indexes accordingly.
// No-op when the item is not present.
func (s *Store) Remove(repo string, number int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(itemKeyFor(repo, number))
}

// removeLocked deletes the item and its index entries. The caller holds s.mu.
func (s *Store) removeLocked(key string) {
	item, ok := s.items[key]
	if !ok {
		return
	}
	if item.ItemID != "" {
		delete(s.itemIDToKey, item.ItemID)
	}
	if item.LinkedPR != nil && item.LinkedPR.HeadSHA != "" {
		delete(s.shaToKey, item.LinkedPR.HeadSHA)
	}
	if item.LinkedPR != nil && item.LinkedPR.Number != 0 {
		delete(s.prToKey, prKeyFor(item.Repo, item.LinkedPR.Number))
	}
	delete(s.items, key)
}

// RemoveIfNotAddedAfter removes the item like Remove, unless the running Store
// created its record after t, in which case the item is kept and kept=true is
// returned (#2348, R4): a listing fetched before t cannot know about it, so its
// absence says nothing. The decision and the removal happen under one write
// lock, so it cannot race the webhook or spawn that added the item. A zero t, an
// unknown AddedAt or the disabled ordering seam removes unconditionally. Absent
// items are a no-op.
func (s *Store) RemoveIfNotAddedAfter(repo string, number int, t time.Time) (kept bool) {
	key := itemKeyFor(repo, number)
	s.mu.Lock()
	defer s.mu.Unlock()
	if item, ok := s.items[key]; ok && s.ordering() && !t.IsZero() && item.AddedAt.After(t) {
		return true
	}
	s.removeLocked(key)
	return false
}

// RemoveByItemID removes the item identified by its project ItemID (board-side ID).
// Updates shaToKey, itemIDToKey, and prToKey indexes accordingly.
// No-op and ok=false if the ItemID is not in the index.
func (s *Store) RemoveByItemID(itemID string) (repo string, number int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, found := s.itemIDToKey[itemID]
	if !found {
		return "", 0, false
	}
	item, exists := s.items[key]
	if !exists {
		delete(s.itemIDToKey, itemID)
		return "", 0, false
	}
	repo = item.Repo
	number = item.Number
	if item.LinkedPR != nil && item.LinkedPR.HeadSHA != "" {
		delete(s.shaToKey, item.LinkedPR.HeadSHA)
	}
	if item.LinkedPR != nil && item.LinkedPR.Number != 0 {
		delete(s.prToKey, prKeyFor(item.Repo, item.LinkedPR.Number))
	}
	delete(s.itemIDToKey, itemID)
	delete(s.items, key)
	return repo, number, true
}

// GetByPRKey returns the item key for the issue that is closed by the given PR.
// Returns ("", false) if no item in the Store has a LinkedPR.Number matching prNum
// in the given repo. The returned key can be parsed with parseKey to extract
// repo and number for a subsequent Get call.
func (s *Store) GetByPRKey(repo string, prNum int) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key, ok := s.prToKey[prKeyFor(repo, prNum)]
	return key, ok
}

// CheckRunsBySHA returns all check runs known for a commit SHA, combining:
//   - runs buffered in pendingCheckRuns (pre-linkage, SHA not yet linked to any item)
//   - runs in the linked item's LinkedPR.CheckRuns (post-linkage)
//
// Returns a deep copy; callers may mutate the result without affecting Store state.
// Returns nil if no runs are known for the SHA.
func (s *Store) CheckRunsBySHA(sha string) []gh.CheckRun {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []gh.CheckRun

	// Pre-linkage buffer.
	if pending, ok := s.pendingCheckRuns[sha]; ok {
		result = append(result, pending...)
	}

	// Per-item (post-linkage) runs.
	if key, ok := s.shaToKey[sha]; ok {
		if item, ok := s.items[key]; ok && item.LinkedPR != nil {
			result = append(result, item.LinkedPR.CheckRuns...)
		}
	}

	if len(result) == 0 {
		return nil
	}
	out := make([]gh.CheckRun, len(result))
	copy(out, result)
	return out
}

// resetNotification holds a Change and Snapshot for deferred observer dispatch.
type resetNotification struct {
	change Change
	snap   Snapshot
}

// Reset atomically replaces all Store state with the items in the given slice.
// Existing items, indexes, and deep-fetch state are cleared. This is used by
// Bootstrap to ensure a clean slate (unlike Reconcile, which preserves deep state).
// Observers are notified outside the write lock, following the same pattern as Apply.
func (s *Store) Reset(items []gh.ProjectItem) {
	s.mu.Lock()

	oldItems := s.items
	s.items = make(map[string]*ItemState, len(items))
	s.shaToKey = make(map[string]string, len(items))
	s.itemIDToKey = make(map[string]string, len(items))
	s.prToKey = make(map[string]string, len(items))
	s.pendingCheckRuns = make(map[string][]gh.CheckRun)
	s.repoWorkers = make(map[string]struct{})

	newKeys := make(map[string]bool, len(items))
	var notifications []resetNotification

	for i := range items {
		pi := items[i]
		key := itemKeyFor(pi.Repo, pi.Number)
		if key == "" {
			continue
		}
		newKeys[key] = true
		item := &ItemState{Repo: pi.Repo, Number: pi.Number}
		flags := applyProjectItem(item, pi)
		s.items[key] = item
		if item.ItemID != "" {
			s.itemIDToKey[item.ItemID] = key
		}
		if item.LinkedPR != nil && item.LinkedPR.HeadSHA != "" {
			s.shaToKey[item.LinkedPR.HeadSHA] = key
		}
		if item.LinkedPR != nil && item.LinkedPR.Number != 0 {
			s.prToKey[prKeyFor(item.Repo, item.LinkedPR.Number)] = key
		}
		notifications = append(notifications, resetNotification{
			change: Change{Repo: item.Repo, Number: item.Number, Fields: flags, Kind: KindReset},
			snap:   newSnapshot(*item),
		})
	}

	// Synthesize removal Changes for items present in the old map but absent from the new slice.
	for key, old := range oldItems {
		if newKeys[key] {
			continue
		}
		notifications = append(notifications, resetNotification{
			change: Change{Repo: old.Repo, Number: old.Number, Fields: ItemRemoved},
			snap:   newSnapshot(*old),
		})
	}

	s.mu.Unlock()

	obs := s.captureObservers()
	for _, n := range notifications {
		s.notify(obs, n.change, n.snap)
	}
}

func ensureLinkedPR(item *ItemState, prNumber int) {
	if item.LinkedPR == nil {
		item.LinkedPR = &LinkedPRState{Number: prNumber}
	}
}

func ensureStageStateMaps(item *ItemState) {
	ss := &item.StageState
	if ss.Attempts == nil {
		ss.Attempts = make(map[string]int)
	}
	if ss.LastAttemptAt == nil {
		ss.LastAttemptAt = make(map[string]time.Time)
	}
	if ss.BackoffExempt == nil {
		ss.BackoffExempt = make(map[string]bool)
	}
	if ss.PausedByEngine == nil {
		ss.PausedByEngine = make(map[string]bool)
	}
	if ss.PRCreationFailed == nil {
		ss.PRCreationFailed = make(map[string]bool)
	}
	if ss.ReviewCycles == nil {
		ss.ReviewCycles = make(map[string]int)
	}
	if ss.ReviewBlockedCycles == nil {
		ss.ReviewBlockedCycles = make(map[string]int)
	}
	if ss.CIFixCycles == nil {
		ss.CIFixCycles = make(map[string]int)
	}
	if ss.RebaseCycles == nil {
		ss.RebaseCycles = make(map[string]int)
	}
	if ss.EnqueueCycles == nil {
		ss.EnqueueCycles = make(map[string]int)
	}
	if ss.SliceRetries == nil {
		ss.SliceRetries = make(map[string]int)
	}
	if ss.ToolsDeniedRetries == nil {
		ss.ToolsDeniedRetries = make(map[string]int)
	}
	if ss.NoOpCommentCycles == nil {
		ss.NoOpCommentCycles = make(map[string]int)
	}
	if ss.DidNotRunReinvokes == nil {
		ss.DidNotRunReinvokes = make(map[string]int)
	}
	if ss.ProcessedComments == nil {
		ss.ProcessedComments = make(map[string]time.Time)
	}
	if ss.LinkageHealAttempted == nil {
		ss.LinkageHealAttempted = make(map[string]string)
	}
	if ss.LastTurnsUsed == nil {
		ss.LastTurnsUsed = make(map[string]int)
	}
	if ss.LastTurnsCapped == nil {
		ss.LastTurnsCapped = make(map[string]bool)
	}
	if ss.LastTurnsClean == nil {
		ss.LastTurnsClean = make(map[string]bool)
	}
	if ss.StallHintPending == nil {
		ss.StallHintPending = make(map[string]bool)
	}
	if ss.StallEpisodeArmed == nil {
		ss.StallEpisodeArmed = make(map[string]bool)
	}
}

// SetLegacyLabelBaselineForTest restores the pre-#2123 label baseline rule: an
// item the store already held counts as label-known, so a label-less record
// followed by a label-bearing population emits every label as a delta. Test seam
// only, used to show the restart-flood tests are not vacuous; production never
// calls this.
func (s *Store) SetLegacyLabelBaselineForTest(on bool) {
	s.legacyLabelBaseline.Store(on)
}

// SetLegacyDeepFetchApplyForTest restores the pre-#2344 ItemDeepFetched apply: the
// whole poll-start snapshot is written back and the freshness baselines are
// assigned unconditionally. Test seam only, used to show the deep-fetch tests are
// not vacuous; production never calls this.
func (s *Store) SetLegacyDeepFetchApplyForTest(on bool) {
	s.legacyDeepFetchApply.Store(on)
}

// SetReceiptTimeApplyForTest restores the pre-#2573 ItemDeepFetched write of
// UpdatedAt and the layer evidence from a served copy, whose values the cache
// raised to a webhook receipt time. Test seam only, used to show the drift tests
// are not vacuous; production never calls this.
func (s *Store) SetReceiptTimeApplyForTest(on bool) {
	s.receiptTimeApply.Store(on)
}

func prFactsEqual(a, b PRFacts) bool {
	if a.State != b.State || a.Draft != b.Draft || a.Merged != b.Merged ||
		a.MergeableState != b.MergeableState || a.HeadSHA != b.HeadSHA || !a.ObservedAt.Equal(b.ObservedAt) {
		return false
	}
	if (a.Mergeable == nil) != (b.Mergeable == nil) {
		return false
	}
	return a.Mergeable == nil || *a.Mergeable == *b.Mergeable
}

func stringsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// SetLegacyLocalClockSelfWriteForTest restores the pre-#1945 SelfWriteObserved
// apply, which ignores the mutation's At and sets the baseline to the daemon's
// wall clock, so a test can show its clock-skew assertions bite.
func (s *Store) SetLegacyLocalClockSelfWriteForTest(on bool) {
	s.legacyLocalClockSelfWrite.Store(on)
}
