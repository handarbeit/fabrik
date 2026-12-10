package engine

import (
	"fmt"
	"strings"
	"time"

	"github.com/handarbeit/fabrik/boardcache"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tui"
)

// runProbeAndDeepFetch performs the per-poll probe-driven cache refresh for a
// bootstrapped CacheImpl. It calls ProbeProjectBoard to get a minimal per-item
// snapshot (no labels; single linked-PR node) and uses effectiveUpdatedAt to
// detect which items need a full FetchItemDetails call. Items that haven't
// changed since the last deep-fetch skip all GitHub traffic. This replaces the
// previous Reconcile(shallowBoard) path and reduces GraphQL cost ~5-10x on
// idle boards.
//
// Probe mutations must NOT touch the Labels field; use ProbeBoardItemUpdated,
// not ShallowBoardItemUpdated, to preserve webhook-driven label state.
func (e *Engine) runProbeAndDeepFetch(cacheImpl *boardcache.CacheImpl) {
	// Stamp the listing before the query is issued (#2178), so a slow response is
	// never mistaken for a fresh one. Wall clock, not e.now(): the store stamps
	// engine writes with time.Now() and SetClock only moves e.now().
	fetchedAt := time.Now()
	// factsAt stamps the overseer PR facts on the engine clock (#2122), so the
	// read side compares like with like and a test clock stays coherent.
	factsAt := e.now()
	probeItems, probeProjectID, err := e.scopedClientNamed("runProbeAndDeepFetch").ProbeProjectBoard(e.cfg.Owner, e.cfg.Repo, e.cfg.ProjectNum, e.cfg.OwnerType)
	if err != nil {
		_, graphqlStats := e.scopedClientNamed("runProbeAndDeepFetch").RateLimitStats()
		if graphqlStats.Limit > 0 && (graphqlStats.Remaining == 0 || float64(graphqlStats.Remaining)/float64(graphqlStats.Limit) < rateLimitBackoffThreshold) {
			// R2 (#1716): this probe attempt was rejected for rate limit, but
			// this function has no stand-down mechanism of its own and cannot
			// see whether the poll loop's actual backoff (PollWithBackoff's
			// GraphQL hysteresis, computed AFTER this call returns for this
			// cycle, and R1's wake-path gate one layer up in Run()) is active.
			// The old banner wording claimed a stand-down this
			// call site does not control — worse than silence, since it
			// directs an operator away from the actual running fault. State
			// only what happened here: this one probe attempt was rejected;
			// the poll loop's own backoff (not this function) governs when
			// the next attempt happens.
			retryStr := "retrying soon"
			if !graphqlStats.Reset.IsZero() && graphqlStats.Reset.After(e.now()) {
				retryStr = fmt.Sprintf("retrying after %s (local)", graphqlStats.Reset.Local().Format("15:04"))
			}
			e.logfThrottled("probe-rate-limited", 0, "warn",
				"probe rejected — rate limited, %s: %v\n", retryStr, err)
			e.emitStructural(tui.RateLimitAlertEvent{Bucket: tui.RateLimitBucketGraphQL, Exhausted: true, Reset: graphqlStats.Reset})
		} else {
			e.logf(0, "cache", "probe refresh failed (using prior cache state): %v\n", err)
		}
		return
	}
	// Remember the project ID the probe returned (#2396); an empty ID is a no-op.
	cacheImpl.NoteProjectID(probeProjectID)

	// Guard: 0 probe items with a populated cache indicates a transient indexer
	// hiccup rather than a genuine board wipe. Skip this cycle; retry on the next
	// poll. (probeProjectBoardOnce already retries 3x, but a degraded response can
	// still slip through.)
	if len(probeItems) == 0 && cacheImpl.IsBootstrapped() {
		e.logf(0, "cache", "probe returned 0 items while cache has data — skipping (transient indexer hiccup)\n")
		return
	}

	newKeys := make(map[string]bool, len(probeItems))
	var deepFetched int

	for _, pi := range probeItems {
		repo := pi.Repo
		if repo == "" {
			repo = e.defaultRepo()
		}
		newKeys[fmt.Sprintf("%s#%d", repo, pi.Number)] = true

		// Stage-membership guard: whether the item's column has a matching Fabrik stage
		// that Fabrik actually dispatches work for. Unmanaged stages (e.g. Backlog) are
		// not deep-fetched here even though a Stage exists for them — dispatch
		// never touches them, so deep-fetching them would be wasted work (issue #778).
		// The guard must come after newKeys[key]=true so unconfigured items are not
		// falsely evicted from the store by the post-loop tombstoning pass (lines below).
		matchedStage := stages.FindStage(e.cfg.Stages, pi.Status)
		configuredStage := matchedStage != nil && !matchedStage.Unmanaged

		snap, snapErr := e.store.Get(repo, pi.Number)
		if snapErr != nil {
			// New item on board — skip entirely if not in a configured stage.
			if !configuredStage {
				// A parking column is still on the board: seed the card's identity
				// and column so a later hand move out of it is a real column
				// change (#2123) rather than a first sight. The predicate is the
				// shared stages.IsParkingColumn — an unmanaged stage of any name,
				// plus the legacy Backlog with no stage — so a card there is also
				// announced as an arrival (#2187). No deep fetch (#778) and no
				// labels (LabelsAbsent): the first label-bearing population is
				// the baseline.
				if stages.IsParkingColumn(e.cfg.Stages, pi.Status) {
					e.store.Apply(itemstate.FromProbe{Inner: itemstate.IssueOpened{Item: gh.ProjectItem{
						ID:             pi.ContentID,
						ItemID:         pi.ItemID,
						Number:         pi.Number,
						IsPR:           pi.IsPR,
						IsClosed:       pi.IsClosed,
						Status:         pi.Status,
						Repo:           repo,
						UpdatedAt:      pi.EffectiveUpdatedAt,
						LinkedPRNumber: pi.LinkedPRNumber,
						LabelsAbsent:   true,
					}}})
				}
				continue
			}
			// Seed minimal state into the store.
			minimal := gh.ProjectItem{
				ID:             pi.ContentID,
				ItemID:         pi.ItemID,
				Number:         pi.Number,
				IsPR:           pi.IsPR,
				IsClosed:       pi.IsClosed,
				Status:         pi.Status,
				Repo:           repo,
				UpdatedAt:      pi.EffectiveUpdatedAt,
				LinkedPRNumber: pi.LinkedPRNumber,
				// No labels observed yet; the deep fetch below (or a later
				// reconcile) is the baseline, not a flood of label deltas (#2123).
				LabelsAbsent: true,
			}
			e.store.Apply(itemstate.IssueOpened{Item: minimal})
			// Probe-only terminal short-circuit: closed items in a cleanup stage whose
			// worktree is absent have no remaining Fabrik work; skip the deep-fetch.
			// isProbeOnlyTerminal logs the worktree-presence decision internally (FR-6).
			if e.isProbeOnlyTerminal(minimal) {
				e.store.Apply(itemstate.TerminalFlagSet{Repo: repo, Number: pi.Number, Terminal: true})
				e.logf(pi.Number, "cache", "probe: new item seeded terminal — skipping deep-fetch\n")
				continue
			}
			e.logf(pi.Number, "cache", "probe: new item discovered — deep-fetching\n")
			// live-read-audited: board-cache-backed deep fetch of a newly discovered item: the cache writes it to the Store
			if fetchErr := e.scopedReaderNamed("runProbeAndDeepFetch").FetchItemDetails(&minimal); fetchErr != nil {
				e.logf(pi.Number, "warn", "probe: deep-fetch for new item failed: %v\n", fetchErr)
				e.store.Apply(itemstate.DeepFetchFailed{Repo: repo, Number: pi.Number, At: time.Now()})
			} else {
				deepFetched++
			}
			continue
		}

		// Detect linkage drift: probe found a different linked PR than the cache holds.
		s := snap.State()
		// The Status and closed state the probe apply below will leave the cache
		// with (#2178): a listing that predates the engine's own write keeps the
		// engine's value. Every pre-apply read of the listing uses it, so a stale
		// listing cannot clear the terminal flag or reclassify the column while the
		// apply keeps the cached value. epi equals pi when no engine write is active.
		epi := pi
		if effStatus, effClosed, ok := e.store.EffectiveProbe(repo, pi.Number, pi, fetchedAt); ok {
			epi.Status, epi.IsClosed = effStatus, effClosed
			matchedStage = stages.FindStage(e.cfg.Stages, epi.Status)
			configuredStage = matchedStage != nil && !matchedStage.Unmanaged
		}
		cachedPRNum := 0
		if s.LinkedPR != nil {
			cachedPRNum = s.LinkedPR.Number
		}
		driftKey := probeDriftKey(repo, pi.Number)
		// R2 (#2080): a terminal item — flagged terminal in the same cleanup stage,
		// or closed in a cleanup stage with no worktree — has no remaining Fabrik
		// work, so nothing about its linkage matters. It skips the drift check
		// entirely instead of invalidating and then being skipped.
		driftExempt := false
		if e.probeTerminalDriftSkipDisabledForTest {
			// neutralised (#2080 test seam): fall through to the drift check
		} else if s.Terminal {
			if pst := stages.FindStage(e.cfg.Stages, epi.Status); pst != nil && pst.CleanupWorktree && epi.Status == s.Status {
				driftExempt = true
			}
		} else if e.probeOnlyTerminal(gh.ProjectItem{Number: pi.Number, IsClosed: epi.IsClosed, Status: epi.Status, Repo: repo}) {
			driftExempt = true
		}
		if driftExempt {
			e.probeDrift.forget(driftKey)
		} else if pi.LinkedPRNumber == cachedPRNum {
			e.probeDrift.converged(driftKey)
		} else {
			if s.LastDeepFetchAt.IsZero() {
				// Never deep-fetched: no prior deep cache to invalidate.
				// Treat the probe's value as authoritative — write it into LinkedPR.Number
				// and update the prToKey reverse index without firing DeepFetchInvalidated.
				// This suppresses spurious invalidations that occur when the bootstrapped
				// LinkedPR.Number differs from the probe's value (e.g., cold-start with
				// the old FetchProjectBoard path that did not populate LinkedPR.Number).
				// Apply even when pi.LinkedPRNumber==0 to clear a stale prToKey entry
				// if the PR was delinked between bootstrap and the first probe cycle.
				e.store.Apply(itemstate.FromProbe{Inner: itemstate.PRDetailsUpdated{
					Repo:     repo,
					Number:   pi.Number,
					PRNumber: pi.LinkedPRNumber,
				}})
			} else if pi.LinkedPRNumber == 0 && itemHasBaseLabel(gh.ProjectItem{Labels: s.Labels}) {
				// base:<branch> item: closedByPullRequestsReferences is only populated
				// for PRs targeting the repo's default branch, so the shallow probe
				// structurally always reports 0 here even though a real linked PR
				// exists in the warm deep cache. This is not real drift — leave the
				// deep cache untouched (no-op: applying PRDetailsUpdated with 0 would
				// wipe the correct cached LinkedPR.Number). Read labels from the
				// cached state (s), never the probe item pi — probe items never
				// carry labels (see doc comment above).
			} else {
				// Warm cache (has been deep-fetched): linkage drift. The ledger (#2080)
				// invalidates once per (cached, probe) pair: if the deep fetch that
				// follows keeps the cached value (e.g. a closed PR that
				// closedByPullRequestsReferences omits), the same probe reading must not
				// invalidate again on every poll.
				v := e.probeDrift.observe(driftKey, cachedPRNum, pi.LinkedPRNumber, e.now())
				switch {
				case v.Invalidate:
					e.logf(pi.Number, "cache", "probe: linkage drift (was PR #%d, now PR #%d) — invalidating deep cache\n",
						cachedPRNum, pi.LinkedPRNumber)
					e.store.Apply(itemstate.FromProbe{Inner: itemstate.DeepFetchInvalidated{Repo: repo, Number: pi.Number}})
					if v.Warn {
						e.logProbeDriftLoop(pi.Number, cachedPRNum, pi.LinkedPRNumber, v.Count)
					}
				case v.LogSkip:
					e.logf(pi.Number, "cache", "probe: linkage disagreement persists after deep fetch (cached PR #%d, probe PR #%d) — not invalidating again\n",
						cachedPRNum, pi.LinkedPRNumber)
				}
			}
		}

		// Terminal skip: if this item was previously identified as terminal and the
		// probe still shows it in the same cleanup stage, skip deep-fetch entirely —
		// external activity on a closed Done item has no bearing on Fabrik's work.
		// Must run BEFORE ProbeBoardItemUpdated so we read the cached Terminal flag;
		// applyProbeItem would clear it on status change before we could react to pi.Status.
		// pi.Status == s.Status guards against items that moved between two cleanup stages:
		// in that case we must apply the probe update so the store reflects the new status.
		if s.Terminal {
			if pst := stages.FindStage(e.cfg.Stages, epi.Status); pst != nil && pst.CleanupWorktree && epi.Status == s.Status {
				continue // still terminal in the same cleanup stage — no deep-fetch needed
			}
			// Status changed (left the cleanup stage or moved to a different one) — clear
			// the flag and fall through to normal probe processing.
			e.store.Apply(itemstate.FromProbe{Inner: itemstate.TerminalFlagSet{Repo: repo, Number: pi.Number, Terminal: false}})
			e.logf(pi.Number, "poll", "terminal flag cleared (status drifted to %q)\n", epi.Status)
		}

		// Apply probe state (updates IsClosed, State, IsPR, Status, UpdatedAt;
		// intentionally skips Labels to preserve webhook-driven label state).
		e.store.Apply(itemstate.FromProbe{Inner: itemstate.ProbeBoardItemUpdated{Repo: repo, Number: pi.Number, Item: pi, FetchedAt: fetchedAt}})

		// Unconditionally write the probe's head SHA whenever present — the probe
		// response is always authoritative, including for cache-fresh items that
		// skip the deep-fetch below. This is the primary poll-mode path for keeping
		// HeadSHA populated without relying solely on the REST FetchLinkedPR fallback.
		if pi.LinkedPRHeadSHA != "" && pi.LinkedPRNumber != 0 {
			e.store.Apply(itemstate.FromProbe{Inner: itemstate.PRHeadSHAUpdated{
				Repo:        repo,
				Number:      pi.Number,
				LinkedPRNum: pi.LinkedPRNumber,
				SHA:         pi.LinkedPRHeadSHA,
				// The probe query's start orders the head against newer
				// observations (#2348).
				At:             fetchedAt,
				AtIsFetchStart: true,
			}})
		}

		// The probe's linked-PR scalars become the overseer PR facts (#2122, ADR
		// 2122): quiet (FromProbe + the non-wake PRFactsChanged flag), stamped
		// with the time the probe query ran, and kept apart from the fields the
		// gates read. A probe that carried no scalars (or no linked PR) writes
		// nothing, so a fact is never defaulted.
		if pf := pi.LinkedPRFacts; pf.Known && pi.LinkedPRNumber != 0 && !e.prFactsRefreshDisabledForTest {
			e.store.Apply(itemstate.FromProbe{Inner: itemstate.PRFactsObserved{
				Repo:     repo,
				Number:   pi.Number,
				PRNumber: pi.LinkedPRNumber,
				Facts: itemstate.PRFacts{
					State:          pf.State,
					Draft:          pf.Draft,
					Merged:         pf.Merged,
					Mergeable:      pf.Mergeable,
					MergeableState: pf.MergeableState,
					HeadSHA:        pi.LinkedPRHeadSHA,
					ObservedAt:     factsAt,
				},
			}})
		}

		// Existing item in unconfigured column: probe state updated above (keeps
		// Status current for TUI and itemMayNeedWork), but deep-fetch is wasted work.
		if !configuredStage {
			continue
		}

		// Deep-fetch when cache is stale relative to effectiveUpdatedAt.
		if cacheImpl.IsItemCacheFresh(repo, pi.Number, boardcache.EvidenceFromProbe(pi)) {
			continue
		}
		e.logf(pi.Number, "cache", "probe: stale — deep-fetching\n")
		// Seed Status/IsClosed from what the apply above left in the store, not from
		// pi (#2178): ItemDeepFetched writes them back unprotected, so a stale pi would
		// revert the engine's own write right after the apply kept it. With no engine
		// write active the store equals pi, so nothing changes. The seed is effective
		// for Status (FetchItemDetails never sets it) and for PR cards; for an issue
		// card FetchItemDetails overwrites IsClosed from the live issue node, so the
		// deep-fetch write-back of the closed state stays unprotected (ADR 2159's
		// deep-fetch residual).
		minimal := gh.ProjectItem{
			ID:        pi.ContentID,
			ItemID:    pi.ItemID,
			Number:    pi.Number,
			IsPR:      pi.IsPR,
			IsClosed:  pi.IsClosed,
			Status:    pi.Status,
			Repo:      repo,
			UpdatedAt: pi.EffectiveUpdatedAt,

			// The layer evidence rides along so ItemDeepFetched anchors each
			// baseline to GitHub's own values (#2180).
			IssueLayerUpdatedAt:    pi.IssueLayerUpdatedAt,
			LinkedPRUpdatedAt:      pi.LinkedPRUpdatedAt,
			IssueCommentTotal:      pi.IssueCommentTotal,
			IssueCommentTotalKnown: pi.IssueCommentTotalKnown,
		}
		if cur, curErr := e.store.Get(repo, pi.Number); curErr == nil {
			minimal.Status = cur.State().Status
			minimal.IsClosed = cur.State().IsClosed
		}
		if fetchErr := cacheImpl.FetchItemDetailsFromProbe(&minimal); fetchErr != nil {
			e.logf(pi.Number, "warn", "probe: deep-fetch for stale item failed: %v\n", fetchErr)
			e.store.Apply(itemstate.DeepFetchFailed{Repo: repo, Number: pi.Number, At: time.Now()})
			continue
		}
		deepFetched++
		// After a successful deep-fetch, check if this item is now terminal.
		if isTerminalPredicate(minimal.Labels, minimal.Status, e.cfg.Stages) {
			if !s.Terminal {
				e.logf(pi.Number, "poll", "terminal flag set\n")
			}
			e.store.Apply(itemstate.FromProbe{Inner: itemstate.TerminalFlagSet{Repo: repo, Number: pi.Number, Terminal: true}})
		}
	}

	// Remove items no longer on the board.
	for _, snap := range e.store.All() {
		key := fmt.Sprintf("%s#%d", snap.Repo(), snap.Number())
		if !newKeys[key] {
			e.logf(snap.Number(), "cache", "probe: item gone from board — removing from store\n")
			e.store.Remove(snap.Repo(), snap.Number())
			e.probeDrift.forget(probeDriftKey(snap.Repo(), snap.Number()))
		}
	}

	if deepFetched > 0 {
		e.logf(0, "cache", "probe: deep-fetched %d item(s)\n", deepFetched)
	}
}

// isTerminalPredicate reports whether an item with the given labels and board
// status qualifies as terminal: it must be in a cleanup (Done) stage, carry the
// stage:Name:complete label, and have no transient lifecycle or lock labels.
// Terminal items have no remaining Fabrik work and may safely skip deep-fetch.
func isTerminalPredicate(labels []string, status string, stagesCfg []*stages.Stage) bool {
	st := stages.FindStage(stagesCfg, status)
	if st == nil || !st.CleanupWorktree {
		return false
	}
	completeLabel := "stage:" + st.Name + ":complete"
	hasComplete := false
	for _, l := range labels {
		if l == completeLabel {
			hasComplete = true
			break
		}
	}
	if !hasComplete {
		return false
	}
	for _, l := range labels {
		for _, tl := range transientLifecycleLabels {
			if l == tl {
				return false
			}
		}
		if strings.HasPrefix(l, "fabrik:locked:") {
			return false
		}
	}
	return true
}

// isProbeOnlyTerminal reports whether an item is terminal based on probe data
// (IsClosed + CleanupWorktree stage) and confirms the on-disk worktree is absent.
// Use this predicate in the new-item branch of runProbeAndDeepFetch and in
// seedTerminalFromProbeItems, where labels have not yet been fetched.
//
// The worktree check prevents stranding cleanup work: if the worktree still
// exists on disk (cleanup_worktree stage not yet run), the item must proceed
// through processItem so the Done stage cleanup can execute.
func (e *Engine) isProbeOnlyTerminal(item gh.ProjectItem) bool {
	if !item.IsClosed {
		return false
	}
	st := stages.FindStage(e.cfg.Stages, item.Status)
	if st == nil || !st.CleanupWorktree {
		return false
	}
	if !e.probeOnlyTerminal(item) {
		e.logf(item.Number, "cache", "probe: worktree present — not treating as terminal yet\n")
		return false
	}
	e.logf(item.Number, "cache", "probe: no worktree on disk — treating as terminal\n")
	return true
}

// probeOnlyTerminal is isProbeOnlyTerminal's predicate without the logging: it
// runs per item per poll in the drift check (R2, #2080), where a log line per
// closed Done item per poll would be noise.
func (e *Engine) probeOnlyTerminal(item gh.ProjectItem) bool {
	if !item.IsClosed {
		return false
	}
	st := stages.FindStage(e.cfg.Stages, item.Status)
	if st == nil || !st.CleanupWorktree {
		return false
	}
	return !e.worktreeExistsForItem(item)
}

// seedTerminalFromProbeItems applies TerminalFlagSet for probe items that
// qualify as terminal: closed, in a cleanup stage, and worktree absent on disk.
// Must be called after BootstrapFromProbe so items are in the store.
func (e *Engine) seedTerminalFromProbeItems(items []gh.BoardProbeItem) {
	var seeded int
	for _, pi := range items {
		stub := gh.ProjectItem{
			Number:   pi.Number,
			IsClosed: pi.IsClosed,
			Status:   pi.Status,
			Repo:     pi.Repo,
		}
		if e.isProbeOnlyTerminal(stub) {
			e.store.Apply(itemstate.TerminalFlagSet{
				Repo:     pi.Repo,
				Number:   pi.Number,
				Terminal: true,
			})
			seeded++
		}
	}
	if seeded > 0 {
		e.logf(0, "cache", "probe bootstrap: seeded %d terminal items (worktree absent, closed cleanup stage)\n", seeded)
	}
}

// runStartupTerminalScan marks terminal items in the Store after the first
// successful poll using the full label-aware predicate (isTerminalPredicate).
// Must run after runStartupTransientLabelScan so stale transient labels have
// been removed before the predicate is evaluated.
//
// Label availability note: when the cache was bootstrapped via BootstrapFromProbe
// (the default cold-start path), labels are absent from the Store. In that case
// this scan is a no-op — isTerminalPredicate returns false for every item.
// Cold-start terminal seeding is instead handled by seedTerminalFromProbeItems
// (called after BootstrapFromProbe) using IsClosed+CleanupWorktree+worktree-absent.
// When bootstrapped via the full FetchProjectBoard path, labels are present
// and this scan applies the full predicate correctly.
func (e *Engine) runStartupTerminalScan() {
	snaps := e.store.All()
	var marked int
	for _, snap := range snaps {
		if snap.IsTerminal() {
			continue // already set — no-op path
		}
		if isTerminalPredicate(snap.Labels(), snap.Status(), e.cfg.Stages) {
			e.store.Apply(itemstate.TerminalFlagSet{
				Repo:     snap.Repo(),
				Number:   snap.Number(),
				Terminal: true,
			})
			marked++
		}
	}
	if marked > 0 {
		e.logf(0, "startup", "terminal scan: marked %d item(s) as terminal\n", marked)
	}
}
