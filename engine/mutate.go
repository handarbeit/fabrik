package engine

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/handarbeit/fabrik/boardcache"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

// cache returns e.readClient cast to *boardcache.CacheImpl, or nil when the
// engine is running against a plain read-only client (e.g. in tests that don't
// wire a cache). Centralizes the cast-or-nil check that was previously
// re-typed at every call site as `if cacheImpl, ok := e.readClient.(*boardcache.CacheImpl); ok`.
func (e *Engine) cache() *boardcache.CacheImpl {
	rc := e.readClient
	if m, ok := rc.(*maskedReviewReadClient); ok {
		rc = m.ReadClient // the #2160 test seam wraps the cache; it is still the cache
	}
	c, ok := rc.(*boardcache.CacheImpl)
	if !ok {
		return nil
	}
	return c
}

// observeSelfWrite advances the item's probe staleness baseline after a
// successful engine write to the issue (#1090), anchored to the time GitHub
// stamped on that write (#1945, ADR 1945). It never reads the host clock: a
// client without WriteStampSource, or a write that yielded no stamp, advances
// nothing (at worst one redundant deep fetch at the next probe — never a masked
// external write). The Store keeps the baseline raise-only.
func (e *Engine) observeSelfWrite(owner, repo string, number int) {
	var at time.Time
	if src, ok := e.client.(WriteStampSource); ok {
		at = src.IssueWriteStamp(owner+"/"+repo, number)
	}
	e.store.Apply(itemstate.SelfWriteObserved{Repo: owner + "/" + repo, Number: number, At: at})
}

// observeStatusMoveWrite is observeSelfWrite for a board Status move: the write
// bumps the project item, so the anchor is that item's GitHub stamp.
func (e *Engine) observeStatusMoveWrite(owner, repo string, number int, itemID string) {
	var at time.Time
	if src, ok := e.client.(WriteStampSource); ok {
		at = src.ProjectItemWriteStamp(itemID)
	}
	e.store.Apply(itemstate.SelfWriteObserved{Repo: owner + "/" + repo, Number: number, At: at})
}

// updateIssueBody is the single engine write of an issue body (#2346): the
// GitHub mutation, then — only on success — the Store write-through, the probe
// staleness baseline advance (#1090) and the issues/edited webhook echo. The body
// is read back from the cache into .fabrik-context/issue.md (writeContextFiles),
// so the content must reach the Store in the same step that moves the baseline
// past GitHub's edit time; otherwise a poll-only daemon (no issues.edited echo)
// serves the pre-edit text to the next invocation. A failed GitHub write changes
// nothing. The caller owns the error log text and whatever follows (persistSpec,
// push, breaker reset).
func (e *Engine) updateIssueBody(item gh.ProjectItem, owner, repo, body string) error {
	key := boardcache.ItemKey(owner+"/"+repo, item.Number)
	res := e.echo.Reserve("issues", "edited", key)
	if err := e.client.UpdateIssueBody(owner, repo, item.Number, body); err != nil {
		res.Cancel()
		return err
	}
	if c := e.cache(); c != nil && !e.issueBodyWriteThroughOff.Load() {
		c.ApplyIssueBodyUpdated(key, body)
	}
	e.observeSelfWrite(owner, repo, item.Number)
	return nil
}

// Echo reservation (#2351, ADR 2351). Every engine write that GitHub echoes back
// as a webhook reserves its echo BEFORE the write and cancels the reservation if
// the write fails (echo_registry.go). The reserve* helpers below build the
// composite keys the cache's matchers expect; each returns nil (a no-op
// reservation) when no transport is attached.

// reserveLabelAdd reserves the issues/labeled echo for adding label to item.
// requester is the overseer subscriber behind the write ("" = engine).
func (e *Engine) reserveLabelAdd(item gh.ProjectItem, label, requester string) *echoReservation {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	return e.echo.ReserveVia("issues", "labeled", boardcache.ItemKey(owner+"/"+repo, item.Number)+"+"+label, requester)
}

// reserveLabelRemoval reserves the issues/unlabeled echo for removing label.
func (e *Engine) reserveLabelRemoval(item gh.ProjectItem, label, requester string) *echoReservation {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	return e.echo.ReserveVia("issues", "unlabeled", boardcache.ItemKey(owner+"/"+repo, item.Number)+"+"+label, requester)
}

// reserveComment reserves the issue_comment/created echo for a comment on item.
func (e *Engine) reserveComment(item gh.ProjectItem) *echoReservation {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	return e.echo.Reserve("issue_comment", "created", boardcache.ItemKey(owner+"/"+repo, item.Number))
}

// reserveLabelAddIf and reserveLabelRemovalIf reserve only when echo is true —
// the shape of the sync* helpers' echo flag.
func (e *Engine) reserveLabelAddIf(echo bool, item gh.ProjectItem, label string) *echoReservation {
	if !echo {
		return nil
	}
	return e.reserveLabelAdd(item, label, "")
}

func (e *Engine) reserveLabelRemovalIf(echo bool, item gh.ProjectItem, label string) *echoReservation {
	if !echo {
		return nil
	}
	return e.reserveLabelRemoval(item, label, "")
}

// SetIssueBodyWriteThroughDisabledForTest skips only the Store write-through of
// updateIssueBody (the baseline advance and echo still run), reproducing the
// #2346 defect so a test can show its assertions bite (the non-vacuity seam).
func (e *Engine) SetIssueBodyWriteThroughDisabledForTest(disabled bool) {
	e.issueBodyWriteThroughOff.Store(disabled)
}

// syncLabelAdd mirrors a label addition into the cache. Split out from
// applyLabelAdd, symmetric to syncLabelRemoval, so callers that must perform the
// GitHub mutation themselves (e.g. lock/in-progress label sites that gate
// further side effects on success) can still share the write-through tail
// instead of re-typing it. echo is true when the mutation really happened; the
// webhook echo itself is NOT registered here — the caller reserves it before its
// write (reserveLabelAdd, #2351), because registering after the write loses to a
// fast echo.
func (e *Engine) syncLabelAdd(item gh.ProjectItem, label string, echo bool) {
	e.syncLabelAddBy(item, label, echo, "")
}

// syncLabelAddBy is syncLabelAdd for a write requested by an overseer session:
// requester (the sanitised subscriber name) rides the write-through mutation (and,
// via reserveLabelAdd, the echo reservation) so the resulting channel event is
// attributed to the overseer rather than the engine (#2125, ADR 2125). "" is an
// engine-autonomous write.
func (e *Engine) syncLabelAddBy(item gh.ProjectItem, label string, echo bool, requester string) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	e.noteLabelIntent(owner+"/"+repo, item.Number, label, true)
	if c := e.localWriter(); c != nil {
		c.ApplyLabelAddedBy(boardcache.ItemKey(owner+"/"+repo, item.Number), label, requester)
	}
	// Reaching this point means the caller's GitHub label-add mutation already
	// succeeded — this is the only real "did GitHub's own updatedAt just bump"
	// signal available here, so the probe staleness baseline advances
	// unconditionally (#1090).
	e.observeSelfWrite(owner, repo, item.Number)
}

// applyLabelAdd performs the three-beat label-add idiom: GitHub mutation ->
// cache write-through -> conditional webhook echo. The repo is resolved once,
// canonically, via itemOwnerRepo so a caller can never accidentally use
// item.Repo in one place and a resolved owner/repo elsewhere. echo controls
// whether a webhook echo is registered on success; it exists only so
// pauseIssue can suppress it for callers that historically didn't echo.
//
// recordLabelAppliedAtNow is called unconditionally on success (#1314): every
// caller of applyLabelAdd/addLabel is guarded on the label's absence in
// item.Labels before calling — but item.Labels can itself be stale relative to
// GitHub's actual state (a recurring theme elsewhere in this file's callers),
// so AddLabelToIssue's own idempotency (GitHub no-ops a duplicate add rather
// than erroring) means this path can still be reached when nothing genuinely
// changed on GitHub. recordLabelAppliedAtNow only writes when the cache
// doesn't already hold a value for this label (see its doc comment) so that
// case leaves the true, earlier-recorded timestamp untouched rather than
// stomping it with a spurious time.Now(). This is harmless no-op storage for
// the ~15+ other labels applyLabelAdd handles that nothing ever reads back
// via labelAppliedAt.
func (e *Engine) applyLabelAdd(item gh.ProjectItem, label string, echo bool) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	res := e.reserveLabelAddIf(echo, item, label)
	if err := e.client.AddLabelToIssue(owner, repo, item.Number, label); err != nil {
		res.Cancel()
		e.logf(item.Number, "warn", "could not add label %q: %v\n", label, err)
		return
	}
	e.syncLabelAdd(item, label, echo)
	e.recordLabelAppliedAtNow(item, label)
}

// recordLabelAppliedAtNow records that the engine just applied label to item,
// at the current time (e.now() — the #1449 Clock seam; see clock.go), into
// the in-memory record-at-write cache (#1314) — but only when the cache
// doesn't already hold a value for this label.
//
// This guard exists because the write sites that call this (applyLabelAdd's
// success path, plus the handful of direct AddLabelToIssue call sites in
// engine/stages.go that bypass applyLabelAdd) are guarded by an in-memory
// "label absent" check against item.Labels, which is a snapshot that can be
// stale relative to GitHub's true state. Since GitHub's add-label endpoint is
// itself idempotent, a stale snapshot can make this fire for a label that was
// never actually removed — recording a bogus time.Now() would silently reset
// every downstream timeout (CIWaitTimeout, ReviewWaitTimeout, the auto-merge
// convergence budget, the merge-queue stall dwell) with no corresponding real
// GitHub event and no way to detect it after the fact (flagged in PR #1369
// review). Skipping the write whenever an entry already exists closes this:
// a genuine removal always clears the entry first via clearLabelAppliedAtNow
// (syncLabelRemoval's removal-side counterpart to this function, plus its own
// direct call in cleanupClosedIssueTransientLabels), so by the time a genuine
// re-application happens the cache is empty and this still records the fresh
// timestamp — "applied → removed → re-applied" still yields the latest value,
// exactly as required. Only a spurious re-add with no matching removal is
// affected, and there the correct behavior is precisely to leave the existing
// (true) timestamp alone.
func (e *Engine) recordLabelAppliedAtNow(item gh.ProjectItem, label string) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	repoStr := owner + "/" + repo
	if snap, err := e.store.Get(repoStr, item.Number); err == nil {
		if !snap.LabelAppliedAt(label).IsZero() {
			return
		}
	}
	e.store.Apply(itemstate.LabelAppliedAtRecorded{Repo: repoStr, Number: item.Number, Label: label, At: e.now()})
}

// clearLabelAppliedAtNow clears the in-memory record-at-write cache entry for
// label on item (#1314), so a later genuine re-application is recorded fresh
// rather than being skipped by recordLabelAppliedAtNow's "don't overwrite an
// existing entry" guard. Called unconditionally from syncLabelRemoval's
// success path (mirroring recordLabelAppliedAtNow's placement in
// applyLabelAdd) and explicitly from cleanupClosedIssueTransientLabels, the
// one removal path that bypasses syncLabelRemoval. Harmless no-op for labels
// that were never recorded in the first place.
func (e *Engine) clearLabelAppliedAtNow(item gh.ProjectItem, label string) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	e.store.Apply(itemstate.LabelAppliedAtRecorded{Repo: owner + "/" + repo, Number: item.Number, Label: label, At: time.Time{}})
}

// labelAppliedAt returns the time label was last applied to item, preferring
// the in-memory record-at-write cache (ItemState.LabelAppliedAt, #1314) over a
// live REST fetch. On a cache miss — cold start (engine restart), or the
// label was most recently (re-)applied by a different engine instance — it
// falls through to e.client.FetchLabelAppliedAt unchanged and self-heals the
// cache with the result, so subsequent calls in this process become free.
// reader names the decision that spends a live read (labelTimeScope, #2670).
// Same (time.Time, error) signature and fail-open contract as
// FetchLabelAppliedAt itself: a zero time or non-nil error must leave every
// caller inert, exactly as before this cache existed.
func (e *Engine) labelAppliedAt(item gh.ProjectItem, owner, repo, label, reader string) (time.Time, error) {
	repoStr := owner + "/" + repo
	if snap, err := e.store.Get(repoStr, item.Number); err == nil {
		if at := snap.LabelAppliedAt(label); !at.IsZero() {
			return at, nil
		}
	}
	at, err := e.labelTimeClient(reader).FetchLabelAppliedAt(owner, repo, item.Number, label)
	if err != nil {
		return time.Time{}, err
	}
	if !at.IsZero() {
		e.store.Apply(itemstate.LabelAppliedAtRecorded{Repo: repoStr, Number: item.Number, Label: label, At: at})
	}
	return at, nil
}

// addLabel is the always-echoing public entry point for applyLabelAdd, used by
// every call site except pauseIssue's non-echoing pauseFor* pattern.
func (e *Engine) addLabel(item gh.ProjectItem, label string) {
	e.applyLabelAdd(item, label, true)
}

// addLabelChecked is addLabel's error-surfacing variant, for a caller whose
// *next* action depends on whether the label actually landed on GitHub rather
// than on the best-effort "log a warning and carry on" every other call site
// wants. Same three-beat idiom as applyLabelAdd (always echoing, like
// addLabel), but AddLabelToIssue's error is returned instead of swallowed.
//
// Callers today: markCreditedLanding (landing_verification_settle.go), where a
// silently-dropped fabrik:credited-pr:<N> write would let the settle scan
// misread a merge-train member's own closed-not-merged PR as the credited one
// — see that function's doc comment; spawnChildren (spawn.go), for the same
// reason applied to fabrik:spawned-child:<index>:<number>; and
// beginStageRework/endStageRework (comments.go, #1802), where a silently-lost
// fabrik:reworking/stage:<Stage>:complete mutation would break the
// mark-first-then-clear crash-safety invariant those functions depend on.
func (e *Engine) addLabelChecked(item gh.ProjectItem, label string) error {
	return e.addLabelCheckedBy(item, label, "")
}

// addLabelCheckedBy is addLabelChecked for an overseer-requested write (#2125):
// requester is attached to the write-through mutation and the echo entry. A
// failed GitHub call returns before either, so nothing is left pending.
func (e *Engine) addLabelCheckedBy(item gh.ProjectItem, label, requester string) error {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	res := e.reserveLabelAdd(item, label, requester)
	if err := e.client.AddLabelToIssue(owner, repo, item.Number, label); err != nil {
		res.Cancel()
		return err
	}
	e.syncLabelAddBy(item, label, true, requester)
	e.recordLabelAppliedAtNow(item, label)
	return nil
}

// syncLabelRemoval mirrors a label removal into the cache. It is split out from
// applyLabelRemove so callers that must perform the GitHub mutation themselves
// (e.g. removeEditingLabel's retry-with-backoff loop) can still share the
// write-through tail instead of re-typing it. echo is true when the mutation
// really removed something; the webhook echo is reserved by the caller before its
// write (reserveLabelRemoval, #2351).
func (e *Engine) syncLabelRemoval(item gh.ProjectItem, label string, echo bool) {
	e.syncLabelRemovalBy(item, label, echo, "")
}

// syncLabelRemovalBy is syncLabelRemoval for an overseer-requested write; see
// syncLabelAddBy (#2125).
func (e *Engine) syncLabelRemovalBy(item gh.ProjectItem, label string, echo bool, requester string) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	e.noteLabelIntent(owner+"/"+repo, item.Number, label, false)
	if c := e.localWriter(); c != nil {
		c.ApplyLabelRemovedBy(boardcache.ItemKey(owner+"/"+repo, item.Number), label, requester)
	}
	e.clearLabelAppliedAtNow(item, label)
	// echo is only true when the underlying RemoveLabelFromIssue call actually
	// removed something on GitHub (not gh.ErrNotFound) — the same "real mutation
	// happened" signal the caller's echo reservation relies on, so the staleness
	// baseline advances under the identical condition (#1090).
	if echo {
		e.observeSelfWrite(owner, repo, item.Number)
	}
}

// applyLabelRemove performs the three-beat label-remove idiom, with
// gh.ErrNotFound treated as success: the label is already absent on GitHub, so
// the cache is synced to match (this is the canonical fix for sites that used
// to skip the cache sync on ErrNotFound). echo is never applied on ErrNotFound,
// matching removeEditingLabel's pre-existing ErrNotFound behavior.
func (e *Engine) applyLabelRemove(item gh.ProjectItem, label string, echo bool) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	res := e.reserveLabelRemovalIf(echo, item, label)
	err := e.client.RemoveLabelFromIssue(owner, repo, item.Number, label)
	if err != nil {
		// A failed removal and an already-absent label (ErrNotFound) both mean no
		// unlabeled webhook will arrive: drop the reservation.
		res.Cancel()
	}
	if err != nil && !errors.Is(err, gh.ErrNotFound) {
		// A transport-class failure may still have removed the label (#2550).
		if e.reconcileLabelWrite(item, label, false, err) == labelWriteApplied {
			e.syncLabelRemoval(item, label, false)
			return
		}
		e.logf(item.Number, "warn", "could not remove label %q: %v\n", label, err)
		return
	}
	e.syncLabelRemoval(item, label, echo && err == nil)
}

// removeLabelChecked is removeLabel's error-surfacing variant (#1969), mirroring
// addLabelChecked: for a caller that reports what actually happened (the
// overseer actions) rather than logging a warning and carrying on. A failed
// RemoveLabelFromIssue is returned and nothing is written through; gh.ErrNotFound
// is success (the label is already absent), synced to the cache without an echo,
// exactly as applyLabelRemove does.
func (e *Engine) removeLabelChecked(item gh.ProjectItem, label string) error {
	return e.removeLabelCheckedBy(item, label, "")
}

// removeLabelCheckedBy is removeLabelChecked for an overseer-requested write
// (#2125); see addLabelCheckedBy.
func (e *Engine) removeLabelCheckedBy(item gh.ProjectItem, label, requester string) error {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	res := e.reserveLabelRemoval(item, label, requester)
	err := e.client.RemoveLabelFromIssue(owner, repo, item.Number, label)
	if err != nil {
		res.Cancel()
	}
	if err != nil && !errors.Is(err, gh.ErrNotFound) {
		return err
	}
	e.syncLabelRemovalBy(item, label, err == nil, requester)
	return nil
}

// removeLabel is the always-echoing (on success) public entry point for
// applyLabelRemove, used by every call site except pauseIssue's non-echoing
// pauseFor* pattern.
func (e *Engine) removeLabel(item gh.ProjectItem, label string) {
	e.applyLabelRemove(item, label, true)
}

// postComment performs the three/four-beat comment-post idiom: AddComment ->
// cache write-through -> conditional webhook echo -> optional rocket reaction.
// Returns the posted comment's database id, or (0, err) on failure. echo
// exists only so pauseIssue can suppress it for callers that historically
// didn't echo their pause comment.
func (e *Engine) postComment(item gh.ProjectItem, body string, react, echo bool) (int, error) {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	var res *echoReservation
	if echo {
		res = e.reserveComment(item)
	}
	dbID, err := e.client.AddComment(owner, repo, item.Number, body)
	if err != nil {
		res.Cancel()
		e.logf(item.Number, "warn", "could not post comment: %v\n", err)
		return 0, err
	}
	if c := e.localWriter(); c != nil {
		c.ApplyCommentAdded(boardcache.ItemKey(owner+"/"+repo, item.Number), gh.Comment{
			DatabaseID: dbID, Body: body, Author: e.selfLogin(), CreatedAt: time.Now(),
		})
	}
	// AddComment already succeeded (the error path returned above), so the
	// staleness baseline advances unconditionally, same as the cache
	// write-through above (#1090).
	e.observeSelfWrite(owner, repo, item.Number)
	if react {
		// no write-through: excluded — AddCommentReaction does not affect dispatch-relevant cache state
		if reactErr := e.client.AddCommentReaction(owner, repo, dbID, "rocket"); reactErr != nil {
			e.logf(item.Number, "warn", "could not add 🚀 to posted comment: %v\n", reactErr)
		}
	}
	return dbID, nil
}

// postItemComment is the always-echoing public entry point for postComment,
// used by every call site except pauseIssue's parameterized pattern. It
// swallows the AddComment error (already logged by postComment) and returns 0.
func (e *Engine) postItemComment(item gh.ProjectItem, body string, react bool) int {
	dbID, err := e.postComment(item, body, react, true)
	if err != nil {
		return 0
	}
	return dbID
}

// pauseOpts parameterizes pauseIssue's three independent axes of divergence
// across its 13 call sites (10 pauseFor* + escalatePRCreationFailure +
// escalateFailedStage + pauseForBrokenLinkage). A single bool cannot express
// this: the 10 "Pattern A" pauseFor* sites add fabrik:awaiting-input and never
// echo; the 2 "Pattern B" escalate* sites don't add awaiting-input but do
// echo both the label and comment writes; "Pattern C" (pauseForBrokenLinkage)
// adds neither awaiting-input nor a comment reaction/echo. See ADR for the
// full per-site table.
type pauseOpts struct {
	awaitingInput   bool // add fabrik:awaiting-input alongside fabrik:paused
	reactRocket     bool // rocket-react the posted comment
	labelEcho       bool // reserve an echo for the paused/awaiting-input/auto-merge label writes
	commentEcho     bool // reserve an echo for the comment write
	removeAutoMerge bool // also remove fabrik:auto-merge-enabled
	// labelFirst preserves call-site ordering: the 10 Pattern-A pauseFor*
	// functions historically posted their comment before adding fabrik:paused,
	// while escalatePRCreationFailure, escalateFailedStage, and
	// pauseForBrokenLinkage added fabrik:paused first. The Scope section
	// requires "no change to when labels/comments/pauses happen," so pauseIssue
	// must reproduce each call site's original ordering rather than pick one.
	labelFirst bool
	// cause is why the engine is pausing (#2487, ADR 2487): written as a
	// fabrik:pause:<cause> label right after fabrik:paused (and awaiting-input).
	// Required; TestEveryPauseSiteDeclaresACause fails a literal without one.
	cause pauseCause
}

// pauseIssue posts the given comment and applies fabrik:paused (plus,
// depending on opts, fabrik:awaiting-input and a fabrik:auto-merge-enabled
// removal), collapsing the shared tail of the 11 pauseFor* functions and the
// pause portion of the 2 escalate* functions. Callers that also need to apply
// additional labels (e.g. escalate*'s stage:<name>:failed, or
// pauseForPRClosedNotMerged's fabrik:awaiting-ci removal) do so themselves
// around this call — those steps are outside the shared pause tail.
func (e *Engine) pauseIssue(item gh.ProjectItem, comment string, opts pauseOpts) {
	// Display-only status line (#2048): the one-line reason comes from the
	// comment's stable header. Written before the label so a failed label write
	// cannot hide why the engine tried to pause.
	e.setStatusLine(item, statusLinePaused(pauseReasonFromComment(comment)))
	// Note: the two branches below are intentionally not factored into a
	// shared closure — TestAddCommentCompliance's funnel-skip exemption for
	// pauseIssue's postComment call is keyed off this function's own name and
	// does not follow calls into a nested function literal.
	if opts.labelFirst {
		e.applyLabelAdd(item, "fabrik:paused", opts.labelEcho)
		if opts.awaitingInput {
			e.applyLabelAdd(item, "fabrik:awaiting-input", opts.labelEcho)
		}
		e.applyPauseCause(item, opts.cause, opts.labelEcho)
		if opts.removeAutoMerge {
			e.applyLabelRemove(item, "fabrik:auto-merge-enabled", opts.labelEcho)
		}
		e.postComment(item, comment, opts.reactRocket, opts.commentEcho) //nolint:errcheck // failure already logged by postComment
		return
	}
	e.postComment(item, comment, opts.reactRocket, opts.commentEcho) //nolint:errcheck // failure already logged by postComment
	e.applyLabelAdd(item, "fabrik:paused", opts.labelEcho)
	if opts.awaitingInput {
		e.applyLabelAdd(item, "fabrik:awaiting-input", opts.labelEcho)
	}
	e.applyPauseCause(item, opts.cause, opts.labelEcho)
	if opts.removeAutoMerge {
		e.applyLabelRemove(item, "fabrik:auto-merge-enabled", opts.labelEcho)
	}
}

// hasPauseComment reports whether item already carries a comment matching any
// of the given stable prose fragments — the shared primitive behind each
// pause domain's own hasXPauseComment wrapper (CI gate, review cycle, rebase
// cycle, enqueue cycle). The match is unscoped by time — it scans the issue's
// entire comment history, not just "this poll" — so it identifies a single
// pause *episode* rather than a single call. That's what lets a pauseFor*
// function tell a genuine same-poll duplicate call apart from a later
// re-escalation of the same unresolved episode after a human resumed the item
// by removing fabrik:paused (issue #1408) — both hit this same check, but
// only the caller-side context decides which one it is. Mirrors
// hasSkippedComment's precedent (no_work_needed_settle.go): match on a stable
// prose fragment rather than the full message, since counters/values embedded
// in the message can differ between posts of the "same" episode.
//
// The fragment is anchored to the engine's own pause-comment shape (#1937):
// a "🏭 **Fabrik — …**" header line, a blank line, then the fragment at the
// start of the body text. Every pause message is built that way. An unanchored
// substring match also hit a fragment merely quoted elsewhere — a stage output
// recounting an earlier run's pause, or a human quoting one — and the caller
// then paused silently, reapplying labels with no explanatory comment.
func hasPauseComment(item gh.ProjectItem, fragments ...string) bool {
	for _, c := range item.Comments {
		header, text, ok := strings.Cut(c.Body, "\n\n")
		if !ok || strings.Contains(header, "\n") || !strings.HasPrefix(header, "🏭 **Fabrik — ") {
			continue
		}
		for _, frag := range fragments {
			if strings.HasPrefix(text, frag) {
				return true
			}
		}
	}
	return false
}

// reapplyPauseLabels re-applies fabrik:paused + fabrik:awaiting-input without
// posting a new comment. Used by a pauseFor* function's reapply branch (issue
// #1408) when hasPauseComment finds an existing pause comment for this
// episode: a human resuming the item removes only fabrik:paused, never the
// comment, so a still-blocked item must be re-escalated (labels reapplied)
// without spamming a duplicate comment. applyLabelAdd's underlying
// AddLabelToIssue call is idempotent, so this is safe to call even in the
// (should-be-rare) case the labels are still present.
//
// cause (#2487) is re-applied with the labels: the earlier episode's cause label
// may have been cleared on resume, or the re-pause may have a different cause.
func (e *Engine) reapplyPauseLabels(item gh.ProjectItem, cause pauseCause) {
	e.applyLabelAdd(item, "fabrik:paused", false)
	e.applyLabelAdd(item, "fabrik:awaiting-input", false)
	e.applyPauseCause(item, cause, false)
}

// pauseIssueMuEntry is one entry in Engine.pauseIssueMu: the per-issue mutex
// pauseInterruptedIssue serializes on, plus a reference count so the entry
// can be deleted the instant no caller holds it — see acquirePauseIssueMutex/
// releasePauseIssueMutex.
type pauseIssueMuEntry struct {
	mu   sync.Mutex
	refs int // guarded by Engine.pauseIssueMuGuard, not mu
}

// acquirePauseIssueMutex returns the per-issue mutex entry for item, creating
// it on first use, and increments its reference count under
// pauseIssueMuGuard. Pair with releasePauseIssueMutex once the caller is done
// with entry.mu (locked or not) so the map entry can be reclaimed.
//
// Refcounting (rather than leaving entries in place forever, as an earlier
// sync.Map-based version did) keeps Engine.pauseIssueMu bounded by the number
// of issues *currently* being paused concurrently — never by the total
// number of issues ever paused over the daemon's lifetime (review finding on
// #1393). Map mutation (creation, refcount, deletion) is guarded by the
// separate pauseIssueMuGuard mutex, distinct from entry.mu itself: the two
// serve different critical sections — pauseIssueMuGuard protects the map,
// entry.mu protects one issue's pauseInterruptedIssue body — so a second
// caller for the same issue can register its reference (and thus prevent
// deletion) while the first caller still holds entry.mu.
func (e *Engine) acquirePauseIssueMutex(item gh.ProjectItem) *pauseIssueMuEntry {
	key := issueKey(item, e.defaultRepo())
	e.pauseIssueMuGuard.Lock()
	defer e.pauseIssueMuGuard.Unlock()
	entry, ok := e.pauseIssueMu[key]
	if !ok {
		entry = &pauseIssueMuEntry{}
		e.pauseIssueMu[key] = entry
	}
	entry.refs++
	return entry
}

// releasePauseIssueMutex drops the caller's reference to entry, deleting it
// from Engine.pauseIssueMu once no reference remains. Must be called exactly
// once per acquirePauseIssueMutex call, after the caller is done with
// entry.mu (i.e. after Unlock).
func (e *Engine) releasePauseIssueMutex(item gh.ProjectItem, entry *pauseIssueMuEntry) {
	key := issueKey(item, e.defaultRepo())
	e.pauseIssueMuGuard.Lock()
	defer e.pauseIssueMuGuard.Unlock()
	entry.refs--
	if entry.refs == 0 {
		delete(e.pauseIssueMu, key)
	}
}

// pauseInterruptedIssue is the shared R3 primitive (#1393/ADR-1393) behind
// both the TUI's single-issue stop (handleStopRequest, item.go) and the
// daemon-wide clean-stop pause (runShutdownPause/pauseIssueForDaemonShutdown,
// shutdown.go). Both callers cancel a per-issue context with their own kill
// reason first, then converge on this one call so the label pair
// (fabrik:paused + fabrik:awaiting-input), the write ordering, and the
// idempotency guard can never drift between the two "an issue got
// interrupted mid-stage" mechanisms.
//
// The AC2 idempotency guard (skip the comment if this pause episode is
// already recorded) is computed *inside* this function, under a per-issue
// mutex (acquirePauseIssueMutex) — not from a caller-supplied snapshot taken
// before the call. A caller-supplied bool was found in review to be racy: if
// a TUI stop (handleStopRequest) and a daemon-wide shutdown pause
// (pauseIssueForDaemonShutdown) land on the same in-flight issue at nearly
// the same moment, both would read "not yet paused" from their own
// pre-call snapshot and both proceed to post a comment — two audit comments
// for one pause episode. Locking here and re-reading e.store live under the
// lock closes that window: applyLabelAdd writes through to the store
// synchronously, so whichever caller's goroutine acquires the mutex second
// always observes the first caller's already-applied fabrik:paused label and
// takes the reapply-only branch instead.
//
// labelFirst is set so labels land before the comment, matching
// handleStopRequest's pre-existing ordering (Pattern C in pauseOpts' doc
// comment) — this refactor changes who writes the labels/comment, not when.
func (e *Engine) pauseInterruptedIssue(item gh.ProjectItem, cause pauseCause, comment string) {
	entry := e.acquirePauseIssueMutex(item)
	entry.mu.Lock()
	defer func() {
		entry.mu.Unlock()
		e.releasePauseIssueMutex(item, entry)
	}()

	alreadyPaused := false
	if snap, err := e.store.Get(itemOwnerRepoString(item, e.defaultRepo()), item.Number); err == nil {
		alreadyPaused = hasLabel(snap.Labels(), "fabrik:paused")
	}

	if alreadyPaused {
		// The pause is not ours to re-explain: no comment is posted, so an
		// existing cause label (a question, a timeout, a breaker) still names
		// why the item is paused and must not be replaced by this stop's cause.
		if len(e.currentPauseCauseLabels(item)) > 0 {
			return
		}
		e.reapplyPauseLabels(item, cause)
		return
	}
	e.pauseIssue(item, comment, pauseOpts{
		awaitingInput: true,
		reactRocket:   false,
		labelEcho:     true,
		commentEcho:   true,
		labelFirst:    true,
		cause:         cause,
	})
}
