package simgh

import (
	"fmt"
	"sync"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

// repoState is everything the model knows about one owner/repo, plus the
// mutex serialising git subprocess calls against its backing bare repository.
type repoState struct {
	owner string
	repo  string

	// bareDir is the on-disk bare repository acting as this repo's origin.
	bareDir string

	// worktreeRoot holds the throwaway worktrees trial merges check out into.
	// It sits inside Sim.baseDir so a process killed mid-merge cannot strand a
	// checkout outside the sandbox — see withWorktree.
	worktreeRoot string

	// defaultBranch is the repo's default base branch (the branch the initial
	// commit lands on).
	defaultBranch string

	// gitMu serialises git subprocess invocations against bareDir. Git's
	// on-disk state is not concurrency-safe, so a model-level mutex is not
	// sufficient. Never acquire Sim.mu while holding this.
	gitMu sync.Mutex

	// numberMu serialises every path that allocates or reserves a number from
	// this repo's shared issue-and-PR sequence — CreateIssue, CreatePR,
	// SeedIssue, and SeedPR — end to end, for the full span from "the
	// candidate number is decided" to "the record naming it is published".
	//
	// SeedPR{Merged: true} is the one path that releases Sim.mu in the middle
	// of that span, to run the git-side merge without mu held (mu and gitMu
	// must never be held at once — see git.go's locking invariant): an
	// explicitly-numbered PR is only checked against numberTaken before that
	// release and not actually reserved until after the merge completes and
	// mu is re-acquired, and an auto-assigned number (Number: 0) is only
	// peeked off nextNumber, not reserved, until the same point. Without this
	// lock, any other numbering path — every one of which is otherwise
	// atomic under mu alone, with no release in the middle — could allocate
	// and commit the exact same number during that window: a peeked number
	// does not advance nextNumber, so it is invisible to allocNumber's own
	// bookkeeping, and a concurrent SeedPR call for the same explicit number
	// could pass its own numberTaken check and insert its record before this
	// call resumes. Either way the later unconditional r.prs[num] = pr (or
	// r.issues[num] = iss) would silently clobber, or coexist with, a record
	// the rest of this package treats the shared number space as ruling out.
	//
	// Every numbering path takes this lock, even the three whose own critical
	// section never releases mu, so the race is closed symmetrically rather
	// than only hardening the one caller found to need the long window.
	//
	// Scoped per repo, like gitMu, rather than as a single Sim-wide mutex: the
	// invariant it protects (nextNumber, numberTaken) is entirely per-repo —
	// GitHub's issue-and-PR number sequence never spans repos — so a
	// Sim-wide lock would serialise numbering operations (and, transitively,
	// the git subprocess calls CreatePR's branch check and SeedPR's merge run
	// while holding it) against completely unrelated repos, contention this
	// package's own concurrent-behavior modelling has no reason to impose.
	// Taken at the outermost level, before Sim.mu; never acquired while
	// holding Sim.mu or gitMu.
	numberMu sync.Mutex

	// probesSinceGC counts read-only mergeability probes (tryMerge with
	// commit=false) since the last housekeeping `git gc`, so the unreferenced
	// merge-commit objects each one leaves behind do not accumulate without
	// bound across a long-running scenario. Guarded by gitMu, like every
	// other piece of state tryMerge touches.
	probesSinceGC int

	issues map[int]*issueRecord
	prs    map[int]*prRecord

	// checkRuns and commitStatuses are deliberately separate SHA-keyed
	// collections. Production distinguishes them (ADR-933: a required context
	// may be posted via the classic Statuses API rather than as an Actions
	// check run), so conflating them here would make that path untestable.
	checkRuns      map[string][]gh.CheckRun
	commitStatuses map[string][]gh.CommitStatus

	// checkSuites is the per-SHA check-suite roll-up (#1822), a third
	// collection kept separate from checkRuns because the whole point of the
	// signal is that it can disagree with them: a suite can be in_progress while
	// every check run that exists is green, because a job still queued for a
	// runner has no check run yet. Nothing here feeds deriveMergeableState, which
	// stays check-run-derived so a green prefix still reads "clean" exactly as
	// GitHub reports it while a job is unscheduled.
	checkSuites map[string][]gh.CheckSuite

	// commitTimes is the per-SHA committer date FetchCommitTime reports
	// (#2467). Scenario-seeded only (SeedCommitTime): a SHA nobody seeded reads
	// as not found, the "no GitHub-sourced time" case the engine must fall back
	// from, rather than a time invented from the clock at read time.
	commitTimes map[string]time.Time

	// workflowRuns is the per-SHA Actions workflow-run list (#2052) — a fourth
	// CI collection, kept separate because a run that failed before creating
	// any job (startup_failure) exists here while checkRuns stays empty.
	// reopenScripts and rerunScripts are the scenario's scripted answers to
	// "what does reopening this PR / re-running this run produce"; see
	// workflowruns.go. nextWorkflowRunID auto-assigns run IDs.
	workflowRuns  map[string][]gh.WorkflowRun
	reopenScripts map[int][]ReopenStep
	readyScripts  map[int][]ReadyForReviewStep
	rerunScripts  map[int64]RerunStep
	// workflowJobs is the per-run job list with steps (#2614), keyed by workflow
	// run ID: the latest attempt's jobs, which is what FetchWorkflowRunJobs
	// returns (filter=latest).
	workflowJobs      map[int64][]gh.WorkflowJob
	nextWorkflowRunID int64

	// ciSchedule holds pending clock-driven mutations to checkRuns and
	// commitStatuses: "this SHA goes red at T". Applied lazily by drainCI on
	// every read of either collection, so a scenario expresses a CI transition
	// as an instant rather than as a read count. See schedule.go.
	ciSchedule schedule[*repoState]

	// requiredContexts maps a branch name to the set of check/status context
	// names branch protection requires on that branch. This is what makes the
	// blocked/unstable distinction reachable: a red *required* context yields
	// "blocked", a red non-required one yields "unstable".
	requiredContexts map[string][]string

	// requireUpToDate maps a branch name to branch protection's "require
	// branches to be up to date before merging" setting. It gates the
	// "behind" mergeable state: real GitHub reports "behind" only where this
	// is on, and reports a conflict-free but out-of-date PR as "clean"
	// otherwise.
	requireUpToDate map[string]bool

	// draftMergeableState, when set, is the mergeable_state a conflict-free draft PR
	// reports in place of "draft" (#2593). Real GitHub reports clean/unstable for a
	// draft PR with no required checks — the merge-train's trial PRs are drafts — which
	// the default precedence cannot reach. Empty = the default ("draft").
	draftMergeableState string

	// requiredApprovals maps a branch name to the approving-review count
	// branch protection requires, backing FetchPRReviewDecision.
	requiredApprovals map[string]int

	// labelVocab is the set of labels that exist in the repo, as maintained by
	// SeedLabels. The model does not enforce it on AddLabelToIssue — see
	// FIDELITY.md.
	labelVocab map[string]bool

	access        gh.RepoAccess
	latestRelease *gh.LatestRelease

	mergeQueueEnabled bool

	// nextNumber is the repo's single issue-and-PR number sequence. GitHub
	// numbers issues and pull requests from one shared per-repo counter, so
	// #7 is either an issue or a PR and never both. Modelling them as two
	// independent sequences would let issue #1 and PR #1 coexist — and
	// AddComment, whose REST endpoint is likewise shared between the two,
	// would then silently route a PR comment to the same-numbered issue.
	nextNumber int
}

// numberTaken reports whether an issue or PR already holds this number. Caller
// must hold mu.
func (r *repoState) numberTaken(num int) bool {
	_, issueExists := r.issues[num]
	_, prExists := r.prs[num]
	return issueExists || prExists
}

// allocNumber takes the next free number from the repo's shared sequence.
//
// INVARIANT: every number >= nextNumber is free. reserveNumber maintains it for
// explicitly-seeded numbers, and this function for auto-assigned ones, so no
// collision check is needed here. Guarding anyway would be dead code — it could
// not fire, so the non-vacuity sweep could not prove it does anything.
//
// Caller must hold mu.
func (r *repoState) allocNumber() int {
	num := r.nextNumber
	r.nextNumber++
	return num
}

// reserveNumber records an explicitly-seeded number so the shared sequence never
// hands it out again. This is what keeps allocNumber's invariant true across
// seeds that pick their own numbers. Caller must hold mu.
func (r *repoState) reserveNumber(num int) {
	if num >= r.nextNumber {
		r.nextNumber = num + 1
	}
}

// issueRecord is an issue's mutable state.
type issueRecord struct {
	number int
	title  string
	body   string
	// state is the GitHub enum: "OPEN" or "CLOSED".
	state     string
	author    string
	labels    []string
	assignees []string
	// milestone is the issue's milestone, nil when it has none (#1967 R10).
	milestone *gh.Milestone
	// labelAppliedAt records when each currently-applied label was applied,
	// read back by FetchLabelAppliedAt. Three separate engine mechanisms
	// anchor timeouts on this value, so it is load-bearing, not metadata.
	labelAppliedAt map[string]time.Time
	// labelEvents is the ordered log of real label state changes (see
	// LabelEvents). A no-op re-add or an absent-label remove records nothing.
	labelEvents []LabelEvent
	comments    []*commentRecord
	blockedBy   []gh.Dependency
	createdAt   time.Time
	updatedAt   time.Time
	// closedAt is the REST closed_at: set when the sim closes an issue or by
	// SeedClosedAt, zero while open (#2677).
	closedAt time.Time
	// eventHistoryTooLarge makes FetchLabelAppliedAt fail as GitHub does for an
	// issue with more than 10,000 events (#2677).
	eventHistoryTooLarge bool
	// labelTimeUnknown names labels whose applied/removed time reads fail with
	// gh.ErrLabelTimeUnknown, as production does when a truncated event history
	// contradicts the issue's labels and the GraphQL timeline cannot settle it
	// (#2679).
	labelTimeUnknown map[string]bool
}

// nodeID synthesises the issue's GraphQL node ID. Sim node IDs are readable
// strings rather than opaque base64 blobs; production never parses a node ID
// it receives, only round-trips it. See FIDELITY.md.
func (i *issueRecord) nodeID(ownerRepo string) string {
	return fmt.Sprintf("issue:%s#%d", ownerRepo, i.number)
}

// prRecord is a pull request's mutable state. Anything git can answer about a
// PR (head SHA, mergeability, commits behind) is derived from the backing
// repository rather than stored here.
type prRecord struct {
	number int
	title  string
	body   string
	// head and base are branch names, resolved against the backing repo on
	// every read so a new seeded commit is immediately reflected.
	head string
	base string
	// lastHeadSHA is the head SHA at the most recent read that could resolve
	// the head branch. A PR outlives a deleted head branch on real GitHub (the
	// PR closes and keeps its last head SHA), so reads fall back to this when
	// the branch is gone. See resolvePRHead.
	lastHeadSHA string
	// state is the GitHub REST enum: "open" or "closed".
	state  string
	draft  bool
	merged bool
	author string
	labels []string

	// issueNumber is the issue passed to CreateDraftPR, if any. It seeds
	// FetchPRClosingIssues alongside the body-keyword scan.
	issueNumber int

	comments            []*commentRecord
	reviewThreadComment []*commentRecord

	reviews        []gh.PRReview
	reviewRequests []gh.ReviewRequest
	// reviewReactions holds reactions on reviews (PullRequestReview is Reactable
	// in GraphQL but not in REST), keyed by the review's node ID and then by
	// content. Lazily allocated.
	reviewReactions map[string]map[string]int

	// reviewSchedule holds pending clock-driven mutations to reviews and
	// reviewRequests: "the reviewer responds at T". Applied lazily by
	// drainReviews on every read of either collection — and by
	// AddReviewRequest/DeleteReviewRequest before they mutate, so an engine
	// withdrawal cannot be undone by a step that was already due. See
	// schedule.go.
	reviewSchedule schedule[*prRecord]

	// resolvedThreads counts review threads marked resolved, surfaced as
	// ProjectItem.LinkedPRResolvedThreadCount for the engine's progress
	// detection.
	resolvedThreads int

	// threadsOmitted is the number of review threads the engine's reader did not
	// read (the bound was reached), surfaced as
	// ProjectItem.LinkedPRThreadsOmitted. Armed by SeedReviewThreadsOmitted.
	threadsOmitted int

	autoMergeEnabled  bool
	autoMergeStrategy string

	// autoMergeRefusedClean makes EnablePullRequestAutoMerge refuse with
	// gh.ErrAutoMergeAlreadyClean, as GitHub does for a PR that is already
	// immediately mergeable (#2342). Armed by SeedAutoMergeRefusedClean.
	autoMergeRefusedClean bool

	inMergeQueue bool
	queueEntry   *gh.MergeQueueEntry

	// readyBlockedReads is the ready_for_review window (#2297): while non-zero, each
	// read of a mergeable field reports mergeable=true with mergeable_state "blocked"
	// and decrements it, ahead of the git-derived answer. Armed by MarkPRReady from a
	// ReadyForReviewStep; see workflowruns.go.
	readyBlockedReads int

	// mergeableRecomputeReads models GitHub's recompute window, during which
	// it reports mergeable as null and mergeableState as "unknown". While
	// non-zero, each read of a mergeable field returns the unresolved values
	// and decrements this counter by one; at zero, reads return the real
	// git-derived answer. Seeded explicitly rather than raced, because the
	// window is what once made a healthy issue (#1087) look wedged and no
	// scenario could cover that path if the *bool were never nil.
	mergeableRecomputeReads int

	// mergeableUnknownUntil is the clock-driven twin of mergeableRecomputeReads
	// (#2302): until this instant every mergeable read returns the unresolved
	// values (mergeable null, state "unknown"), however many reads the engine
	// makes. A far-future instant models GitHub never computing the state; a near
	// one models it clearing. Zero = not in effect. Seeded explicitly; the
	// read-count window cannot express "null for 40 minutes" without tying a
	// scenario to the number of reads per poll.
	mergeableUnknownUntil time.Time

	createdAt time.Time
	updatedAt time.Time
}

// commentRecord is a comment on an issue or PR, including inline review-thread
// comments.
type commentRecord struct {
	databaseID int
	author     string
	body       string
	createdAt  time.Time
	reactions  map[string]int

	// fromPR is the PR number when the comment lives on a pull request, zero
	// for issue comments.
	fromPR int

	// Review-thread fields; zero-valued for ordinary comments.
	reviewThreadID string
	path           string
	line           int
	originalLine   int
	diffHunk       string
	isOutdated     bool
	threadResolved bool
	// commitOID is the commit the review-thread comment was posted against (GraphQL
	// originalCommit.oid); empty = GitHub returned null.
	commitOID string
}

func (c *commentRecord) nodeID() string { return fmt.Sprintf("comment:%d", c.databaseID) }

// toGH projects a commentRecord into the shape the engine consumes. Built
// fresh on every read so a reaction added a moment ago is always visible.
func (c *commentRecord) toGH() gh.Comment {
	out := gh.Comment{
		ID:             c.nodeID(),
		DatabaseID:     c.databaseID,
		Author:         c.author,
		Body:           c.body,
		CreatedAt:      c.createdAt,
		FromPR:         c.fromPR,
		ReviewThreadID: c.reviewThreadID,
		Path:           c.path,
		Line:           c.line,
		OriginalLine:   c.originalLine,
		DiffHunk:       c.diffHunk,
		IsOutdated:     c.isOutdated,
		CommitOID:      c.commitOID,
	}
	// Reaction groups are emitted in a stable order so tests comparing whole
	// projections are not order-flaky; GitHub's own ordering is not
	// contractual.
	for _, content := range sortedKeys(c.reactions) {
		if n := c.reactions[content]; n > 0 {
			out.Reactions = append(out.Reactions, gh.ReactionGroup{Content: content, Count: n})
		}
	}
	return out
}

// projectState is a Projects v2 board. Keyed by (owner, number) because
// Projects v2 is owner-scoped, not repo-scoped.
type projectState struct {
	id    string
	owner string
	num   int
	title string

	statusFieldID string
	// statusOptions maps a column name to its option ID.
	statusOptions map[string]string
	// orderedStatusNames preserves column order; the first is the leftmost.
	orderedStatusNames []string

	// items is keyed by item ID and holds board membership.
	items map[string]*itemState
	// itemOrder preserves insertion order so FetchProjectBoard returns a
	// deterministic sequence.
	itemOrder []string

	// textFields maps a text field's name to its node ID (#2048). Fabrik never
	// creates one; a scenario adds it with SeedTextField.
	textFields map[string]string

	// dateFields maps a date field's name to its node ID (#2049). Fabrik
	// never creates one; a scenario adds it with SeedDateField.
	dateFields map[string]string

	updatedAt time.Time
}

// itemState is one card on the board.
type itemState struct {
	itemID    string
	ownerRepo string
	number    int
	isPR      bool
	status    string
	archived  bool
	updatedAt time.Time

	// textValues / textUpdatedAt hold this card's text-field values and the
	// time each was last written, keyed by field ID (#2048). Date fields
	// (#2049) share the same maps — field IDs are unique across both kinds and
	// a date is held as its YYYY-MM-DD string.
	textValues    map[string]string
	textUpdatedAt map[string]time.Time
}

// contentNodeID is the node ID of the issue or PR the card points at.
func (it *itemState) contentNodeID() string {
	kind := "issue"
	if it.isPR {
		kind = "pr"
	}
	return fmt.Sprintf("%s:%s#%d", kind, it.ownerRepo, it.number)
}

func (p *projectState) nodeID() string { return fmt.Sprintf("project:%s:%d", p.owner, p.num) }

func itemNodeID(owner string, num int, ownerRepo string, number int) string {
	return fmt.Sprintf("item:%s:%d:%s#%d", owner, num, ownerRepo, number)
}
