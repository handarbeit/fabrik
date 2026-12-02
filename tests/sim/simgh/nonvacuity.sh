#!/usr/bin/env bash
# Non-vacuity sweep for tests/sim/simgh.
#
# A stateful fake is exactly the kind of code whose tests can pass for the
# wrong reason, so every behaviour this package claims to model is neutralised
# here in turn and the suite re-run. A mutation that leaves the suite green is
# a test that proves nothing.
#
# Usage:  bash tests/sim/simgh/nonvacuity.sh
# Requires a clean working tree under tests/sim/simgh (it edits sources in
# place and restores them with git checkout after each case).

set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 1

PKG=./tests/sim/simgh
DIR=tests/sim/simgh
FAILED_TO_CATCH=()
# A skipped mutation proves nothing: its edit never applied, so the test it
# targets was never challenged. Track skips separately and fail on them too,
# or a typo in a perl expression silently erodes coverage forever while the
# sweep still reports success.
SKIPPED=()

# The sweep restores sources with `git checkout`, which would silently discard
# uncommitted work in this directory. Refuse to run rather than eat it.
if ! git diff --quiet -- "$DIR" || ! git diff --cached --quiet -- "$DIR"; then
  echo "error: $DIR has uncommitted changes; commit or stash them first." >&2
  echo "       This script restores sources with 'git checkout' and would discard them." >&2
  exit 2
fi

restore() { git checkout -- "$DIR" 2>/dev/null; }
trap restore EXIT

# mutate <name> <test-regex> <perl-expression...>
# Applies the perl edits, runs the named tests, and expects them to FAIL.
mutate() { RACE="" _mutate "$@"; }

# mutate_race is mutate with the race detector on, for mutations whose only
# symptom is a data race rather than a wrong answer.
mutate_race() { RACE="-race" _mutate "$@"; }

_mutate() {
  local name="$1"; shift
  local tests="$1"; shift
  restore

  for expr in "$@"; do
    local file="${expr%%::*}"
    local script="${expr#*::}"
    if ! perl -0777 -pi -e "$script" "$DIR/$file"; then
      echo "SKIP  $name (perl edit failed on $file)"
      SKIPPED+=("$name (perl edit failed on $file)")
      return
    fi
  done

  local out
  if ! out=$(go build "$PKG" 2>&1); then
    echo "SKIP  $name (mutation does not compile: $(echo "$out" | head -1))"
    SKIPPED+=("$name (does not compile)")
    return
  fi

  if go test -count=1 -timeout 5m $RACE -run "$tests" "$PKG" >/dev/null 2>&1; then
    echo "GREEN $name  <-- NOT CAUGHT"
    FAILED_TO_CATCH+=("$name")
  else
    echo "CAUGHT $name"
  fi
}

echo "=== simgh non-vacuity sweep ==="

mutate "label add is a no-op" \
  'TestLabelAddRemoveIsObservable' \
  'labels.go::s{(iss\.labels = append\(iss\.labels, labelName\))}{// $1}'

mutate "label applied-at is refreshed on re-add" \
  'TestLabelAddRemoveIsObservable' \
  'labels.go::s{if contains\(iss\.labels, labelName\) \{\n\t\treturn nil\n\t\}}{if contains(iss.labels, labelName) { iss.labelAppliedAt[labelName] = s.now(); return nil }}'

mutate "label remove is a no-op" \
  'TestLabelAddRemoveIsObservable' \
  'labels.go::s{iss\.labels = updated}{_ = updated}'

mutate "comment reaction is dropped" \
  'TestCommentAddAndReactionAreObservable' \
  'comments.go::s{(c\.reactions\[content\] = 1)}{// $1}'

mutate "comment edit is dropped" \
  'TestCommentAddAndReactionAreObservable' \
  'comments.go::s{^\tc\.body = body$}{\t_ = c}m'

mutate "issue body update is dropped" \
  'TestIssueBodyUpdateIsObservable' \
  'issues.go::s{^\tiss\.body = body$}{\t// neutralised}m'

mutate "project status update is dropped" \
  'TestProjectStatusUpdateIsObservable' \
  'board.go::s{^\t\tit\.status = name$}{\t\t_ = name}m'

mutate "status option ID is not validated" \
  'TestProjectStatusUpdateIsObservable' \
  'board.go::s{return fmt\.Errorf\("simgh: no status option %q in project %q", statusOptionID, projectID\)}{return nil}'

mutate "MarkPRReady is a no-op" \
  'TestPRCreateReadyMergeIsObservable' \
  'prs.go::s{^\tpr\.draft = false$}{\t// neutralised}m'

mutate "MergePR does not record the merge" \
  'TestPRCreateReadyMergeIsObservable|TestMergePRSucceedsOnUnstable' \
  'prs.go::s{^\tpr\.merged = true$}{\t// neutralised}m'

mutate "merged PR does not auto-close its issue" \
  'TestPRCreateReadyMergeIsObservable' \
  'prs.go::s{if base == r\.defaultBranch \{}{if false \{}'

mutate "CloseIssue is a no-op" \
  'TestCloseIssueIsObservable' \
  'issues.go::s{^\tiss\.state = "CLOSED"$}{\t// neutralised}m'

mutate "blockedBy state is frozen at seed time" \
  'TestBlockedByResolvesBlockerStateLive' \
  'board.go::s{resolved\.State = iss\.state}{_ = iss; resolved.State = "OPEN"}'

mutate "ResolveReviewThread is a no-op" \
  'TestReviewThreadResolutionIsObservable' \
  'comments.go::s{^\t\t\t\t\tc\.threadResolved = true$}{\t\t\t\t\t// neutralised}m'

mutate "reviewDecision ignores missing branch protection" \
  'TestReviewDecisionEmptyWithoutBranchProtection' \
  'reviews.go::s{required, ok := r\.requiredApprovals\[pr\.base\]}{required, ok := r.requiredApprovals[pr.base]; ok = true; _ = ok}'

mutate "trial merge never detects a conflict" \
  'TestFetchPRMergeableFalseOnRealConflict|TestMergeableStateDirtyOnRealConflict|TestConcurrentTrialMergesOnOneRepo' \
  'git.go::s{^\t\t\t\tconflict = true$}{\t\t\t\tconflict = false}m'

mutate "mergeability is declared rather than computed" \
  'TestFetchPRMergeableFalseOnRealConflict|TestMergeableStateDirtyOnRealConflict' \
  'prs.go::s{mergeable := !facts\.conflict}{mergeable := true}'

mutate "MergePR does not write a merge commit" \
  'TestMergePRProducesRealMergeCommit' \
  'git.go::s{if _, err := runGit\(r\.bareDir, "update-ref", "refs/heads/"\+base, sha\); err != nil \{}{if false \{ _ = sha}'

mutate "merge is fast-forwarded instead of a merge commit" \
  'TestMergePRProducesRealMergeCommit|TestMergePRCreatesMergeCommitEvenWhenFastForwardable' \
  'git.go::s{"merge", "--no-ff", "-m", msg, headSHA}{"merge", "--ff", "-m", msg, headSHA}'

mutate "commits-behind always reports zero" \
  'TestFetchCommitsBehindCountsRealCommits|TestMergePRProducesRealMergeCommit|TestMergeableStateBehindRequiresBranchProtection' \
  'git.go::s{^\treturn n, nil$}{\t_ = n; return 0, nil}m'

mutate "head SHA is not re-resolved after a push" \
  'TestHeadSHATracksNewCommits' \
  'git.go::s{return r\.resolveRef\("refs/heads/" \+ branch\)}{return r.resolveRef("refs/heads/" + r.defaultBranch)}'

mutate "required contexts never block (blocked no longer outranks unstable)" \
  'TestMergeableStateBlockedOnFailingRequiredContext|TestMergeableStateBlockedOnMissingRequiredContext|TestMergeableStateBlockedOnPendingRequiredContext|TestMergeableStateBlockedViaClassicCommitStatus|TestMergePRGatesOnDerivedState|TestPrecedenceBlockedOverUnstable' \
  'prs.go::s{^\t\t\treturn stateBlocked$}{\t\t\t_ = name}m'

mutate "non-required failures never surface as unstable" \
  'TestMergeableStateUnstableOnFailingNonRequiredContext|TestMergePRSucceedsOnUnstable|TestPrecedenceUnstableOverClean' \
  'prs.go::s{^\t\t\treturn stateUnstable$}{\t\t\t_ = name}m'

mutate "commit statuses are ignored by the derivation" \
  'TestMergeableStateBlockedViaClassicCommitStatus|TestMergeableStateCleanViaClassicCommitStatus|TestMergeableStateUnstableViaNonRequiredCommitStatus' \
  'ci.go::s{statuses\[st\.Context\] = statusVerdict\(st\)}{_ = st}'

# The reduction rule is the whole point of reserving check-run IDs, so each half
# is mutated separately: a check run reduced by worst-of, and a commit status
# accumulated rather than superseded.
mutate "same-named check runs reduce by worst verdict instead of latest ID" \
  'TestMergeableStateRerunSupersedesFailedRun|TestMergeableStateRerunOrderFollowsIDNotSeedOrder' \
  'ci.go::s{\t\tif prev, ok := latest\[run\.Name\]; ok && run\.ID <= prev\.ID \{\n\t\t\tcontinue\n\t\t\}}{\t\tif prev, ok := latest[run.Name]; ok \&\& checkVerdict(prev) != "success" \{\n\t\t\tcontinue\n\t\t\}}m'

mutate "an earlier commit status is not superseded by a later one" \
  'TestMergeableStateLatestCommitStatusSupersedes' \
  'ci.go::s{\tfor _, st := range r\.commitStatuses\[sha\] \{\n\t\tstatuses\[st\.Context\] = statusVerdict\(st\)\n\t\}}{\tfor _, st := range r.commitStatuses[sha] \{\n\t\tstatuses[st.Context] = worseVerdict(statuses[st.Context], statusVerdict(st))\n\t\}}m'

mutate "a name in both collections does not keep the worse verdict" \
  'TestMergeableStateCrossCollectionKeepsWorstVerdict' \
  'ci.go::s{\t\t\tout\[name\] = worseVerdict\(prev, v\)}{\t\t\tout[name] = prev}'

mutate "FetchPRDetails reports no mergeable_state" \
  'TestFetchPRDetailsReportsDerivedMergeableState' \
  'prs.go::s{\t\tMergeableState:   state,}{\t\tMergeableState:   state[:0],}'

mutate "behind is reported without branch protection" \
  'TestMergeableStateBehindRequiresBranchProtection' \
  'prs.go::s{if facts\.behind > 0 && r\.requireUpToDate\[base\] \{}{if facts.behind > 0 \{}'

mutate "draft precedence is dropped" \
  'TestMergeableStateDraftTakesPrecedence' \
  'prs.go::s{^\tif draft \{\n\t\treturn stateDraft\n\t\}$}{}m'

mutate "recompute window never opens" \
  'TestMergeableRecomputeWindow|TestMergePRRefusesDuringRecomputeWindow' \
  'prs.go::s{if pr\.mergeableRecomputeReads > 0 \{}{if false \{}'

mutate "the clock-driven unknown window never opens" \
  'TestMergeableUnknownUntilWindow' \
  'prs.go::s{if !pr\.mergeableUnknownUntil\.IsZero\(\) && s\.now\(\)\.Before\(pr\.mergeableUnknownUntil\) \{}{if false \{}'

mutate "MergePR skips its mergeable_state gate" \
  'TestMergePRGatesOnDerivedState' \
  'prs.go::s{if !gh\.MergeableStateAccepted\(state\) \{}{if false \{}'

mutate "MergePR skips its mergeable gate" \
  'TestMergePRRefusesRealConflict|TestMergePRRefusesDuringRecomputeWindow' \
  'prs.go::s{if mergeable == nil \|\| !\*mergeable \{}{_ = mergeable; if false \{}'

mutate "merged PR still reports a mergeable state" \
  'TestMergedPRReportsUnknown' \
  'prs.go::s{if pr\.merged \|\| pr\.state == "closed" \{}{if false \{}'

mutate "FetchLinkedPR leaks a computed mergeable_state" \
  'TestPRCreateReadyMergeIsObservable' \
  'prs.go::s{MergeableState:      "", // omitted by the list endpoint — see doc comment}{MergeableState:      "clean",}'

mutate "linked PR resolution picks the oldest on a reused branch" \
  'TestFetchLinkedPRPrefersNewestOnReusedBranch' \
  'board.go::s{for i := len\(nums\) - 1; i >= 0; i-- \{}{for i := 0; i < len(nums); i++ \{}'

mutate "issue and PR numbers come from independent sequences" \
  'TestIssueAndPRShareNumberSpace' \
  'model.go::s{^\tnextNumber int$}{\tnextNumber int\n\tnextPRNumber int}m' \
  'seed.go::s{^\t\tnextNumber:        1,$}{\t\tnextNumber:        1,\n\t\tnextPRNumber:      1,}m' \
  'prs.go::s{^\tnum := r\.allocNumber\(\)$}{\tnum := r.nextPRNumber\n\tr.nextPRNumber++}m'

mutate "an explicitly seeded number is not reserved against auto-assignment" \
  'TestAutoAssignedNumberSkipsSeededHoles' \
  'model.go::s{^\tif num >= r\.nextNumber \{\n\t\tr\.nextNumber = num \+ 1\n\t\}$}{\t_ = num}m'

mutate "seeding does not enforce the shared number space" \
  'TestSeedRejectsNumberHeldByOtherKind' \
  'seed.go::s{case r\.numberTaken\(num\):}{case false:}g'

mutate "a PR card is accepted and silently dropped" \
  'TestSeedProjectItemRejectsPRCard' \
  'seed.go::s{\tif isPR \{}{\tif false \{}'

mutate "the runtime board API accepts a PR card the seeding API refuses" \
  'TestAddProjectV2ItemByIdRejectsPRCard' \
  'board.go::s{return "", fmt\.Errorf\("simgh: PR cards on a project board are not modelled \(%s#%d\); see FIDELITY\.md", ownerRepo, number\)}{ }'

mutate "a nonexistent blocker is accepted at runtime" \
  'TestAddBlockedByIssueRejectsUnknownBlocker' \
  'deps.go::s{if _, ok := br\.issues\[blockerNum\]; !ok \{}{if _, ok := br.issues[blockerNum]; !ok && false \{}'

mutate "a nonexistent blocker is accepted at seed time" \
  'TestSeedBlockedByRejectsUnknownBlocker' \
  'seed.go::s{if _, ok := br\.issues\[blockerNumber\]; !ok \{}{if _, ok := br.issues[blockerNumber]; !ok && false \{}'

# --- precedence ordering ------------------------------------------------
# The single-condition tests above prove each branch is reachable; only these
# constrain the order they are tried in. Each mutation demotes one state below
# the next, which a correctly-ordered suite must notice.

mutate "draft no longer outranks dirty" \
  'TestPrecedenceDraftOverDirty' \
  'prs.go::s{if draft \{\n\t\treturn stateDraft\n\t\}\n\tif facts\.conflict \{\n\t\treturn stateDirty\n\t\}}{if facts.conflict \{\n\t\treturn stateDirty\n\t\}\n\tif draft \{\n\t\treturn stateDraft\n\t\}}'

mutate "dirty no longer outranks behind" \
  'TestPrecedenceDirtyOverBehind' \
  'prs.go::s{if facts\.conflict \{\n\t\treturn stateDirty\n\t\}}{if false \{\n\t\treturn stateDirty\n\t\}}'

mutate "behind no longer outranks blocked" \
  'TestPrecedenceBehindOverBlocked' \
  'prs.go::s{if facts\.behind > 0 && r\.requireUpToDate\[base\] \{}{if false \{}'

mutate "an explicitly seeded check run ID is not reserved against auto-assignment" \
  'TestSeedCheckRunReservesExplicitIDs' \
  'seed.go::s|\t\} else if run\.ID >= s\.nextCheckRunID \{|\t\} else if false \{|'

mutate "a duplicate check run ID is accepted" \
  'TestSeedCheckRunRejectsDuplicateID' \
  'seed.go::s|\t\} else if s\.seededCheckRunIDs\[run\.ID\] \{|\t\} else if false \&\& s.seededCheckRunIDs[run.ID] \{|'

# Neutralised by short-circuiting the whole validator rather than editing its
# two conditions in place: the guard's own source contains backticks and
# backslashes that are awkward to match reliably, and a perl expression that
# silently fails to apply proves nothing (which is why SKIP now fails the sweep).
mutate "owner/repo path traversal is accepted" \
  'TestSeedRepoRejectsPathTraversal' \
  'util.go::s|func validatePathSegment\(kind, seg, ownerRepo string\) error \{|func validatePathSegment(kind, seg, ownerRepo string) error \{\n\treturn nil|'

# Short-circuited for the same reason as validatePathSegment above: the guard's
# own source contains backticks and backslashes that are awkward to match.
mutate "a seeded file path may escape the worktree" \
  'TestSeedCommitRejectsEscapingFilePath' \
  'util.go::s|func validateRepoRelPath\(name string\) error \{|func validateRepoRelPath(name string) error \{\n\treturn nil|'

# Both of SeedRepo's duplicate guards are neutralised together: single-threaded,
# either one alone still refuses the reseed, so a mutation of just one could not
# fail this test and would prove nothing.
mutate "a duplicate SeedRepo is accepted" \
  'TestSeedRepoRefusesDuplicateSeed' \
  'seed.go::s|if _, exists := s\.repos\[ownerRepo\]; exists \{|if false \{|g'

mutate_race "SeedRepo's creation lock is removed (concurrent callers race in git and clobber)" \
  'TestConcurrentSeedRepoDoesNotClobber' \
  'sim.go::s|\tseedRepoMu sync\.Mutex|\tseedRepoMu noopSeedMutex|' \
  'sim.go::s|^type realClock struct\{\}$|type noopSeedMutex struct{}\n\nfunc (noopSeedMutex) Lock()   {}\nfunc (noopSeedMutex) Unlock() {}\n\ntype realClock struct{}|m'

mutate_race "the numbering lock is removed entirely (concurrent callers for one explicit PR number race and clobber)" \
  'TestConcurrentSeedPRDoesNotClobber' \
  'model.go::s|\tnumberMu sync\.Mutex|\tnumberMu noopSeedMutex|' \
  'sim.go::s|^type realClock struct\{\}$|type noopSeedMutex struct{}\n\nfunc (noopSeedMutex) Lock()   {}\nfunc (noopSeedMutex) Unlock() {}\n\ntype realClock struct{}|m'

mutate_race "SeedIssue does not take the numbering lock (races a concurrent auto-assigning SeedPR merge and clobbers)" \
  'TestConcurrentSeedIssueAndSeedPRDoNotClobberNumbers' \
  'seed.go::s|\tr\.numberMu\.Lock\(\)\n\tdefer r\.numberMu\.Unlock\(\)\n\n\ts\.mu\.Lock\(\)\n\tdefer s\.mu\.Unlock\(\)\n\n\tnum := seed\.Number\n\tswitch \{\n\tcase num == 0:\n\t\tnum = r\.allocNumber\(\)\n|\ts.mu.Lock()\n\tdefer s.mu.Unlock()\n\n\tnum := seed.Number\n\tswitch {\n\tcase num == 0:\n\t\tnum = r.allocNumber()\n|'

mutate_race "CreateIssue does not take the numbering lock (races a concurrent auto-assigning SeedPR merge and clobbers)" \
  'TestConcurrentCreateIssueAndCreatePRDoNotClobberNumbers' \
  'issues.go::s|\tr\.numberMu\.Lock\(\)\n\tdefer r\.numberMu\.Unlock\(\)\n\n\ts\.mu\.Lock\(\)\n\tdefer s\.mu\.Unlock\(\)\n\tnum := r\.allocNumber\(\)\n|\ts.mu.Lock()\n\tdefer s.mu.Unlock()\n\tnum := r.allocNumber()\n|'

# The two halves of the re-add drift are neutralised separately, because each
# path had been missing a different one and a single mutation could not show
# that both are now covered.
mutate "re-adding a card leaves it archived" \
  'TestReAddingArchivedCardRevivesItOnBothPaths' \
  'board.go::s|\texisting\.archived = false|\t_ = existing.archived|'

mutate "re-adding a card does not advance the project updated-at" \
  'TestReAddingArchivedCardRevivesItOnBothPaths' \
  'board.go::s|\texisting\.updatedAt = now\n\tp\.updatedAt = now|\t_ = now|'

mutate "timestamps come from wall time, not the injected clock" \
  'TestLabelAddRemoveIsObservable' \
  'sim.go::s{func \(s \*Sim\) now\(\) time\.Time \{ return s\.clock\.Now\(\) \}}{func (s *Sim) now() time.Time { return time.Now() }}'

mutate_race "model mutex is removed (expects a data race)" \
  'TestConcurrentModelAccess|TestConcurrentReviewMutations' \
  'sim.go::s{^\tmu sync\.Mutex$}{\tmu noopMutex}m' \
  'sim.go::s{^type realClock struct\{\}$}{type noopMutex struct{}\n\nfunc (noopMutex) Lock()   {}\nfunc (noopMutex) Unlock() {}\n\nvar _ sync.Mutex\n\ntype realClock struct{}}m'

mutate "per-repo git serialisation is removed" \
  'TestConcurrentMergesOntoOneBase' \
  'model.go::s|^\tgitMu sync\.Mutex$|\tgitMu noopGitMutex|m' \
  'model.go::s|\z|\ntype noopGitMutex struct{}\n\nfunc (noopGitMutex) Lock() {}\nfunc (noopGitMutex) Unlock() {}\n\nvar _ sync.Mutex\n|'

mutate "CreateIssue drops its assignees" \
  'TestAssigneesAreObservableFromBothPaths' \
  'issues.go::s{\t\tassignees:      cloneStrings\(assignees\),\n}{}'

mutate "SeedIssue drops its assignees" \
  'TestAssigneesAreObservableFromBothPaths' \
  'seed.go::s{\t\tassignees:      cloneStrings\(seed\.Assignees\),\n}{}'

mutate "UpdateComment does not bump the parent issue's updatedAt" \
  'TestUpdateCommentBumpsParentIssueUpdatedAt' \
  'comments.go::s|case iss != nil:\n\t\tiss\.updatedAt = s\.now\(\)|case iss != nil:\n\t\t_ = iss|'

mutate "FetchItemDetails matches either ID, so the board is picked by map order" \
  'TestFetchItemDetailsPrefersItemIDAcrossProjects' \
  'board.go::s|return it\.itemID == item\.ItemID \}\)|return it.contentNodeID() == item.ID \|\| it.itemID == item.ItemID })|'

mutate "MergePR records a merge that wrote no commit" \
  'TestMergePRRefusesWhenNothingToMerge' \
  'git.go::s|if sha == baseSHA \{|if false \&\& sha == baseSHA {|'

mutate "trial worktrees are created outside baseDir" \
  'TestTrialWorktreeStaysInsideBaseDir' \
  'git.go::s|os\.MkdirTemp\(r\.worktreeRoot, "wt-"\)|os.MkdirTemp("", "simgh-wt-")|'

mutate "UpdateComment does not bump the parent PR's updatedAt" \
  'TestUpdateCommentBumpsParentPRUpdatedAt' \
  'comments.go::s|case pr != nil:\n\t\tpr\.updatedAt = s\.now\(\)|case pr != nil:\n\t\t_ = pr|'

mutate "SeedBranch repoints an existing branch, discarding its commits" \
  'TestSeedBranchRefusesExistingBranch' \
  'git.go::s|if r\.branchExists\(branch\) \{\n\t\treturn fmt\.Errorf|if false \&\& r.branchExists(branch) {\n\t\treturn fmt.Errorf|'

mutate "MergePR merges a PR retargeted after the gate cleared it" \
  'TestMergePRRefusesRetargetBetweenGateAndMerge' \
  'prs.go::s{if head != gatedHead \|\| base != gatedBase \{}{if false \{\n\t\t_, _ = gatedHead, gatedBase}'

mutate "a status move stamps its card and project from two clock reads" \
  'TestOneMutationStampsOneTimestamp' \
  'board.go::s|\t\tnow := s\.now\(\)\n\t\tit\.status = name\n\t\tit\.updatedAt = now\n\t\tp\.updatedAt = now|\t\tit.status = name\n\t\tit.updatedAt = s.now()\n\t\tp.updatedAt = s.now()|'

mutate "a label application stamps applied-at and the issue from two clock reads" \
  'TestOneMutationStampsOneTimestamp' \
  'labels.go::s|\tnow := s\.now\(\)\n\tiss\.labels = append\(iss\.labels, labelName\)\n\tiss\.labelAppliedAt\[labelName\] = now\n\tiss\.updatedAt = now|\tiss.labels = append(iss.labels, labelName)\n\tiss.labelAppliedAt[labelName] = s.now()\n\tiss.updatedAt = s.now()|'

mutate "a comment stamps created-at and its issue from two clock reads" \
  'TestOneMutationStampsOneTimestamp' \
  'comments.go::s|\t\tiss\.updatedAt = now\n\t\treturn id, nil|\t\tiss.updatedAt = s.now()\n\t\treturn id, nil|'

mutate "board projections use the stale snapshot's status" \
  'TestBoardProjectionReadsCardStateLive' \
  'board.go::s|status, isPR, cardUpdatedAt := live\.status, live\.isPR, live\.updatedAt|status, isPR, cardUpdatedAt := ref.status, ref.isPR, ref.updatedAt\n\t_ = live|'

mutate "board projections do not re-check archived after the snapshot" \
  'TestBoardProjectionReadsCardStateLive' \
  'board.go::s{if !ok \|\| live\.archived \{\n\t\ts\.mu\.Unlock\(\)\n\t\treturn nil, nil\n\t\}\n\tstatus, isPR}{if !ok \{\n\t\ts.mu.Unlock()\n\t\treturn nil, nil\n\t\}\n\tstatus, isPR}'

mutate "a board card may point at an issue that does not exist" \
  'TestSeedProjectItemRefusesUnresolvableTarget' \
  'seed.go::s{if _, ok := r\.issues\[number\]; !ok \{}{if _, ok := r.issues[number]; !ok \&\& false \{}'

mutate "a board card may point at an unseeded repo" \
  'TestSeedProjectItemRefusesUnresolvableTarget' \
  'seed.go::s{\tr, ok := s\.repos\[ownerRepo\]\n\tif !ok \{}{\tr, ok := s.repos[ownerRepo]\n\tif ok \&\& false \{}'

mutate "a zero approval requirement is accepted (APPROVED with no reviews)" \
  'TestSeedRequiredApprovalsRefusesNonPositive' \
  'seed.go::s{if n < 1 \{}{if false \{\n\t\t_ = n}'

mutate "the probe reports the snapshot's status, not the card's" \
  'TestProbeReadsCardStateLive' \
  'board.go::s{Status:    live\.status,}{Status:    ref.status,}'

mutate "the probe does not re-check archived after the snapshot" \
  'TestProbeReadsCardStateLive' \
  'board.go::s{if !ok \|\| live\.archived \{\n\t\ts\.mu\.Unlock\(\)\n\t\treturn nil, nil\n\t\}\n\tr, ok := s\.repos}{if !ok \{\n\t\ts.mu.Unlock()\n\t\treturn nil, nil\n\t\}\n\tr, ok := s.repos}'

mutate "FetchPRReviews returns the raw submission history" \
  'TestFetchPRReviewsCollapsesToLatestPerAuthor' \
  'reviews.go::s{return latestReviewsByAuthor\(pr\.reviews, s\.stickyDismissed\), nil}{out := make([]gh.PRReview, len(pr.reviews)); copy(out, pr.reviews); return out, nil}'

mutate "a COMMENTED follow-up overwrites the author's standing verdict" \
  'TestFetchPRReviewsCollapsesToLatestPerAuthor|TestLatestReviewsByAuthor_MatchesProductionCollapse' \
  'reviews.go::s{\} else if rev\.State == "COMMENTED" \&\& \(isStandingVerdict}{\} else if rev.State == "COMMENTED" \&\& false \&\& \(isStandingVerdict}'

mutate "a dismissal is a standing verdict again (#2588: DISMISSED hides a later COMMENTED)" \
  'TestLatestReviewsByAuthor_MatchesProductionCollapse' \
  'reviews.go::s{return state == "APPROVED" \|\| state == "CHANGES_REQUESTED"\n}{return state == "APPROVED" \|\| state == "CHANGES_REQUESTED" \|\| state == "DISMISSED"\n}'

mutate "the board projection reports raw reviews, disagreeing with FetchPRReviews" \
  'TestFetchPRReviewsCollapsesToLatestPerAuthor' \
  'board.go::s{item\.LinkedPRReviews = latestReviewsByAuthor\(linked\.reviews, s\.stickyDismissed\)}{item.LinkedPRReviews = append([]gh.PRReview(nil), linked.reviews...)}'

mutate "repo directories flatten owner and repo, colliding" \
  'TestRepoDirsDoNotCollide' \
  'sim.go::s{filepath\.Join\(s\.baseDir, owner, repo\+"\.git"\)}{filepath.Join(s.baseDir, owner+"-"+repo+".git")}'

mutate "a merged PR may also be a draft" \
  'TestSeedPRRefusesImpossibleShapes' \
  'seed.go::s{if seed\.Draft \{\n\t\t\ts\.fail\("simgh: PR %s#%d cannot be both merged and draft"}{if false \{\n\t\t\ts.fail("simgh: PR %s#%d cannot be both merged and draft"}'

mutate "a merged PR may also be open" \
  'TestSeedPRRefusesImpossibleShapes' \
  'seed.go::s{if state == "open" \{\n\t\t\ts\.fail\("simgh: PR %s#%d cannot be merged and open}{if false \{\n\t\t\ts.fail("simgh: PR %s#%d cannot be merged and open}'

mutate "an issue may block itself (runtime)" \
  'TestSelfBlockIsRefused' \
  'deps.go::s{if targetRepo == blockerRepo \&\& targetNum == blockerNum \{}{if false \&\& targetRepo == blockerRepo \&\& targetNum == blockerNum \{}'

mutate "an issue may block itself (seeding)" \
  'TestSelfBlockIsRefused' \
  'seed.go::s{if blockerOwnerRepo == ownerRepo \&\& blockerNumber == issueNumber \{}{if false \&\& blockerOwnerRepo == ownerRepo \&\& blockerNumber == issueNumber \{}'

mutate "a negative explicit issue number is accepted" \
  'TestSeedIssueRefusesNegativeNumber' \
  'seed.go::s{case num < 0:\n\t\t// reserveNumber is a no-op}{case num < 0 \&\& false:\n\t\t// reserveNumber is a no-op}'

mutate "a negative explicit PR number is accepted" \
  'TestSeedPRRefusesImpossibleShapes' \
  'seed.go::s{case num < 0:\n\t\ts\.fail\("simgh: PR number}{case num < 0 \&\& false:\n\t\ts.fail("simgh: PR number}'

mutate "removing an absent label is a silent no-op" \
  'TestRemoveAbsentLabelReturnsErrNotFound' \
  'labels.go::s{return fmt\.Errorf\("removing label %q from %s#%d: %w",\n\t\t\tlabelName, repoKey\(owner, repo\), issueNumber, gh\.ErrNotFound\)}{_ = gh.ErrNotFound; return nil}'

mutate "the review decision filters before collapsing, so a dismissal is skipped" \
  'TestDismissedReviewDoesNotCountTowardApproval' \
  'reviews.go::s{for _, rev := range latestReviewsByAuthor\(pr\.reviews, s\.stickyDismissed\) \{}{for _, rev := range pr.reviews \{\n\t\tif rev.State != "APPROVED" \&\& rev.State != "CHANGES_REQUESTED" \{ continue \}}'

mutate "the unpaged thread reader is never applied, so the first-page-of-50 view cannot be reproduced" \
  'TestReviewThreadReader_PagedAndUnpaged' \
  'review_threads.go::s{if !s\.unpagedThreadReader \{\n\t\treturn nil, 0}{if true \{\n\t\treturn nil, 0}'

mutate "a non-canonical issue state is stored verbatim" \
  'TestSeedRefusesNonCanonicalState' \
  'seed.go::s{s\.fail\("simgh: issue state %q is not valid; use \\"OPEN\\" or \\"CLOSED\\"", state\)\n\t\treturn s}{state = "OPEN"}'

mutate "a non-canonical PR state is stored verbatim" \
  'TestSeedRefusesNonCanonicalState' \
  'seed.go::s{s\.fail\("simgh: PR state %q is not valid; use \\"open\\" or \\"closed\\"", state\)\n\t\ts\.mu\.Unlock\(\)\n\t\treturn s}{state = "open"}'

mutate "a PR may have head equal to base (runtime)" \
  'TestPRHeadEqualBaseIsRefused' \
  'prs.go::s{if head == base \{}{if false \&\& head == base \{}'

mutate "a PR may have head equal to base (seeding)" \
  'TestPRHeadEqualBaseIsRefused' \
  'seed.go::s{if seed\.Head == base \{}{if false \&\& seed.Head == base \{}'

mutate "a no-op review request still bumps updatedAt" \
  'TestReviewRequestNoOpDoesNotBumpUpdatedAt' \
  'reviews.go::s{if changed \{\n\t\tpr\.updatedAt = s\.now\(\)\n\t\}}{_ = changed\n\tpr.updatedAt = s.now()}'

mutate "a no-op review withdrawal still bumps updatedAt" \
  'TestReviewRequestNoOpDoesNotBumpUpdatedAt' \
  'reviews.go::s{if len\(kept\) == len\(pr\.reviewRequests\) \{}{if false \&\& len(kept) == len(pr.reviewRequests) \{}'

mutate "re-adding a live card bumps timestamps (runtime)" \
  'TestReAddingLiveCardIsANoOp' \
  'board.go::s{if existing\.archived \{\n\t\t\ts\.reviveCardLocked\(p, existing\)\n\t\t\}}{s.reviveCardLocked(p, existing)}'

mutate "re-seeding a card into its current column bumps timestamps" \
  'TestReAddingLiveCardIsANoOp' \
  'seed.go::s{changed := existing\.archived \|\| existing\.status != status}{changed := true; _ = existing.archived}'

mutate "re-archiving an archived card bumps timestamps" \
  'TestNoOpBoardMutationsDoNotBump' \
  'board.go::s{if it\.archived \{\n\t\treturn nil\n\t\}\n\tnow := s\.now\(\)\n\tit\.archived = true}{if false \{\n\t\treturn nil\n\t\}\n\tnow := s.now()\n\tit.archived = true}'

mutate "a same-column move bumps timestamps" \
  'TestNoOpBoardMutationsDoNotBump' \
  'board.go::s{if it\.status == name \{\n\t\t\treturn nil\n\t\t\}}{if false \{\n\t\t\treturn nil\n\t\t\}}'

mutate "git subprocesses inherit the user's global gitconfig" \
  'TestGitIgnoresTheInvokingUsersGlobalConfig' \
  'git.go::s{"GIT_CONFIG_GLOBAL=/dev/null",}{}'

mutate "UpdatePRBase accepts the head branch as the new base" \
  'TestUpdatePRBaseRefusesHeadAsBase' \
  'prs.go::s{if newBase == pr\.head \{}{if false \&\& newBase == pr.head \{}'

mutate "retargeting to the current base still bumps" \
  'TestUpdatePRBaseRefusesHeadAsBase' \
  'prs.go::s{if pr\.base == newBase \{\n\t\t// Retargeting to the base it already has changes nothing\.\n\t\treturn nil\n\t\}}{}'

mutate "SeedBlockedBy does not dedupe duplicates" \
  'TestSeedBlockedByDedupesAndStamps' \
  'seed.go::s{if dep\.Number == blockerNumber \&\& depRepo == blockerOwnerRepo \{\n\t\t\treturn s\n\t\t\}}{if false \{\n\t\t\treturn s\n\t\t\}}'

mutate "SeedBlockedBy does not stamp the issue" \
  'TestSeedBlockedByDedupesAndStamps' \
  'seed.go::s{iss\.blockedBy = append\(iss\.blockedBy, gh\.Dependency\{Number: blockerNumber, Repo: repoField\}\)\n\tiss\.updatedAt = s\.now\(\)}{iss.blockedBy = append(iss.blockedBy, gh.Dependency\{Number: blockerNumber, Repo: repoField\})}'

mutate "SeedRemoveBlockedBy does not actually remove the edge" \
  'TestSeedRemoveBlockedByRemovesEdgeWithoutBumpingUpdatedAt' \
  'seed.go::s{iss\.blockedBy = append\(iss\.blockedBy\[:idx\], iss\.blockedBy\[idx\+1:\]\.\.\.\)}{}'

mutate "SeedRemoveBlockedBy does not fail on an unknown edge" \
  'TestSeedRemoveBlockedByFailsOnUnknownEdge' \
  'seed.go::s{if idx == -1 \{\n\t\ts\.fail\("simgh: %s#%d has no blockedBy edge to %s#%d", ownerRepo, issueNumber, blockerOwnerRepo, blockerNumber\)\n\t\treturn s\n\t\}}{}'

# --- R2: clock-driven schedules (#1457) -------------------------------------
#
# The drain accessors are the whole sequencing mechanism, and each read path
# calls one. TestScheduleVisibleThroughEveryReadPath builds a fresh Sim per
# path precisely so a single deleted drain is catchable — draining is a write,
# so a shared Sim would let one path's drain cover for another's.

mutate "scheduled CI steps never drain" \
  'TestScheduledCheckRunTransitionIsClockDriven|TestScheduleVisibleThroughEveryReadPath' \
  'schedule.go::s{func \(s \*Sim\) drainCI\(r \*repoState\) \{ r\.ciSchedule\.drain\(s\.now\(\), r\) \}}{func (s *Sim) drainCI(r *repoState) \{ _ = r \}}'

mutate "scheduled review steps never drain" \
  'TestScheduledReviewArrivesOnTheClock|TestScheduleVisibleThroughEveryReadPath' \
  'schedule.go::s{func \(s \*Sim\) drainReviews\(pr \*prRecord\) \{ pr\.reviewSchedule\.drain\(s\.now\(\), pr\) \}}{func (s *Sim) drainReviews(pr *prRecord) \{ _ = pr \}}'

mutate "a step scheduled for exactly now does not fire" \
  'TestScheduledCheckRunTransitionIsClockDriven' \
  'schedule.go::s{if step\.at\.After\(now\) \{}{if !step.at.Before(now) \{}'

mutate "steps apply in seeding order rather than time order" \
  'TestStepsApplyInTimeThenSeedingOrder' \
  'schedule.go::s{\tfor i > 0 && sc\.steps\[i-1\]\.at\.After\(at\) \{\n\t\ti--\n\t\}\n}{}'

mutate "a fired step stays queued and re-applies on every read" \
  'TestScheduledCommitStatusIsClockDriven' \
  'schedule.go::s{\tremaining := make\(\[\]scheduleStep\[T\], len\(sc\.steps\)-applied\)\n\tcopy\(remaining, sc\.steps\[applied:\]\)\n\tsc\.steps = remaining\n}{}'

mutate "FetchCheckRuns does not drain" \
  'TestScheduleVisibleThroughEveryReadPath' \
  'ci.go::s{\ts\.drainCI\(r\)\n\truns := r\.checkRuns\[sha\]}{\truns := r.checkRuns[sha]}'

mutate "FetchCombinedStatus does not drain" \
  'TestScheduleVisibleThroughEveryReadPath' \
  'ci.go::s{\t\ts\.drainCI\(r\)\n\t\tif direct, ok := r\.commitStatuses\[ref\]; ok \{}{\t\tif direct, ok := r.commitStatuses[ref]; ok \{}'

mutate "the mergeable derivation does not drain" \
  'TestScheduleVisibleThroughEveryReadPath' \
  'prs.go::s{^\ts\.drainCI\(r\)$}{}m'

mutate "the board projection does not drain" \
  'TestScheduleVisibleThroughEveryReadPath' \
  'board.go::s{\t\ts\.drainReviews\(linked\)\n\t\tlinkedHead = linked\.head\n\t\titem\.LinkedPRNumber}{\t\tlinkedHead = linked.head\n\t\titem.LinkedPRNumber}'

mutate "the probe path does not drain" \
  'TestScheduleVisibleThroughEveryReadPath' \
  'board.go::s{\t\ts\.drainReviews\(linked\)\n\t\tlinkedHead = linked\.head\n\t\tprobe\.LinkedPRNumber}{\t\tlinkedHead = linked.head\n\t\tprobe.LinkedPRNumber}'

mutate "FetchPRReviews does not drain" \
  'TestScheduleVisibleThroughEveryReadPath' \
  'reviews.go::s{\ts\.drainReviews\(pr\)\n\treturn latestReviewsByAuthor}{\treturn latestReviewsByAuthor}'

mutate "FetchPRReviewRequests does not drain" \
  'TestScheduleVisibleThroughEveryReadPath' \
  'reviews.go::s{\ts\.drainReviews\(pr\)\n\tout := make\(\[\]gh\.ReviewRequest}{\tout := make([]gh.ReviewRequest}'

mutate "FetchPRReviewDecision does not drain" \
  'TestScheduleVisibleThroughEveryReadPath' \
  'reviews.go::s{\ts\.drainReviews\(pr\)\n\trequired, ok := r\.requiredApprovals}{\trequired, ok := r.requiredApprovals}'

mutate "a due step can undo an engine review withdrawal" \
  'TestADueStepCannotUndoAnEngineWithdrawal' \
  'reviews.go::s{\ts\.drainReviews\(pr\)\n\tkept := pr\.reviewRequests}{\tkept := pr.reviewRequests}'

mutate "a scheduled check run appends instead of superseding by ID" \
  'TestScheduledCheckRunTransitionIsClockDriven' \
  'seed.go::s{\t\tif list\[i\]\.ID == run\.ID \{}{\t\tif false \&\& list[i].ID == run.ID \{}'

mutate "an empty scheduled step is accepted" \
  'TestAnEmptyScheduledStepIsASeedingError' \
  'seed.go::s{\t\ts\.fail\("simgh: SeedCheckRunsAt\(%s, %s\): no check runs given; an empty step is unobservable", ownerRepo, sha\)\n\t\treturn s\n}{}'

mutate "FetchCheckSuites does not drain the CI schedule" \
  'TestFetchCheckSuitesDrainsTheSchedule' \
  'ci.go::s{\ts\.drainCI\(r\)\n\tsuites := r\.checkSuites\[sha\]}{\tsuites := r.checkSuites[sha]}'

mutate "a scheduled check suite appends instead of superseding by ID" \
  'TestScheduledCheckSuiteTransitionIsClockDriven' \
  'seed.go::s{\t\tif list\[i\]\.ID == cs\.ID \{}{\t\tif false \&\& list[i].ID == cs.ID \{}'

mutate "a scheduled check suite is stamped with the seed instant, not the step's" \
  'TestScheduledCheckSuiteDefaultsCreatedAtToTheStepInstant' \
  'seed.go::s{reserveCheckSuite\(cs, at\)}{reserveCheckSuite(cs, s.now())}'

mutate "an empty scheduled check suite step is accepted" \
  'TestAnEmptyScheduledStepIsASeedingError' \
  'seed.go::s{\t\ts\.fail\("simgh: SeedCheckSuitesAt\(%s, %s\): no check suites given; an empty step is unobservable", ownerRepo, sha\)\n\t\treturn s\n}{}'

mutate "an auto-assigned check suite ID does not advance the counter" \
  'TestAutoAssignedCheckSuiteIDsAreDistinct' \
  'seed.go::s{\t\tcs\.ID = s\.nextCheckSuiteID\n\t\ts\.nextCheckSuiteID\+\+}{\t\tcs.ID = s.nextCheckSuiteID}'

mutate "a snapshot drops the check suites" \
  'TestCheckSuitesSurviveSnapshotRestore' \
  'snapshot.go::s{\tfor k, v := range r\.checkSuites \{\n\t\tout\.checkSuites\[k\] = append\(\[\]gh\.CheckSuite\(nil\), v\.\.\.\)\n\t\}\n}{}'

mutate "a scheduled review is not stamped with the step's instant" \
  'TestScheduledReviewArrivesOnTheClock' \
  'seed.go::s{\t\tif rev\.SubmittedAt\.IsZero\(\) \{\n\t\t\trev\.SubmittedAt = at\n\t\t\}\n}{}'

mutate "SeedRateLimits accepts a remaining above the limit" \
  'TestSeedRateLimits' \
  'seed.go::s{if restRemaining > restLimit \|\| graphqlRemaining > graphqlLimit \{}{if false \{}'

# --- R3: fault injection (#1457) --------------------------------------------
#
# The first of these is AC10's named case: an injector that silently succeeds
# is the canonical false pass for fault-injection code, because every
# assertion about "what happened when the call failed" is then made about a
# call that did not fail.

mutate "the fault injector silently succeeds" \
  'TestFaultFailsNTimesThenSucceeds|TestAFaultedCallDoesNotReachTheModel|TestEveryInterfaceMethodIsFaultable' \
  'instrumented.go::s{if err := in\.faults\.next\(method, args, mutation\); err != nil \{}{if err := in.faults.next(method, args, mutation); err != nil \&\& false \{}g'

mutate "injected failures are not distinguished from model failures" \
  'TestFaultFailsNTimesThenSucceeds|TestEveryInterfaceMethodIsFaultable' \
  'instrumented.go::s{in\.log\.complete\(seq, err, true\)}{in.log.complete(seq, err, false)}g'

mutate "FailNTimes never exhausts" \
  'TestFaultFailsNTimesThenSucceeds|TestFailOnce' \
  'fault.go::s{\t\tif r\.remaining > 0 \{\n\t\t\tr\.remaining--\n\t\t\}\n}{}'

mutate "FailWhen ignores its match predicate" \
  'TestFailWhenNarrowsByArguments' \
  'fault.go::s{\t\tif r\.match != nil && !r\.match\(args\) \{\n\t\t\tcontinue\n\t\t\}\n}{}'

mutate "FailOnCall fires on every call" \
  'TestFailOnCallFiresOnlyOnTheKthCall' \
  'fault.go::s{\t\t\tif n != r\.onCall \{}{\t\t\tif n != r.onCall \&\& false \{}'

mutate "a fault on an unknown method is accepted" \
  'TestRegisteringAFaultOnAnUnknownMethodPanics' \
  'fault.go::s{if !interfaceMethodSet\[method\] \{}{if false \{}'

mutate "a fault on RateLimitStats is accepted" \
  'TestRegisteringAFaultOnRateLimitStatsPanics' \
  'fault.go::s{if unfaultableMethods\[method\] \{}{if false \{}'

mutate "a fault registered with a nil error is accepted" \
  'TestRegisteringAFaultWithANilErrorPanics' \
  'fault.go::s{\tif r\.err == nil \{}{\tif false \{}'

mutate "a BeforeCall hook never runs" \
  'TestBeforeCallRunsBeforeTheCallAndTheFault' \
  'fault.go::s{\tfor _, h := range hooks \{\n\t\th\(args\)\n\t\}\n}{}'

mutate "FailAllWrites also fails reads" \
  'TestFailAllWritesFailsOnlyMutations' \
  'fault.go::s{if mutation && f\.failWrites != nil \{}{if f.failWrites != nil \{}'

mutate "FailAllWrites fails nothing" \
  'TestFailAllWritesFailsOnlyMutations' \
  'fault.go::s{if mutation && f\.failWrites != nil \{}{if false \{}'

mutate "FailAll spares reads" \
  'TestFailAllFailsEverythingUntilCleared' \
  'fault.go::s{if f\.failAll != nil \{}{if f.failAll != nil \&\& mutation \{}'

mutate "ClearBlanket leaves the blanket fault in place" \
  'TestFailAllFailsEverythingUntilCleared|TestFailAllWritesFailsOnlyMutations' \
  'fault.go::s{\tf\.failWrites, f\.failAll = nil, nil}{\t_ = f}'

mutate "the result observer is never told" \
  'TestResultObserverSeesEveryOutcome' \
  'fault.go::s{\t\tobs\(unwrapApplied\(err\)\)\n}{\t\t_ = obs\n}'

mutate "ApplyThenFailWhen fails before the call instead of after it" \
  'TestApplyThenFailWhenAppliesTheWriteAndReturnsTheError' \
  'instrumented.go::s{\t\t\t_ = fn\(\) // the write lands}{\t\t\t// skipped // the write lands}'

mutate "ApplyThenFailWhen leaks its internal wrapper to the caller" \
  'TestApplyThenFailWhenAppliesTheWriteAndReturnsTheError' \
  'instrumented.go::s{\t\t\treturn ae\.err\n}{\t\t\treturn err\n}'

# --- R4: mutation log (#1457) -----------------------------------------------

mutate "the log records a model failure as a success" \
  'TestLogRecordsModelErrors' \
  'instrumented.go::s{\tv, err := fn\(\)\n\tin\.log\.complete\(seq, err, false\)}{\tv, err := fn()\n\tin.log.complete(seq, nil, false)}'

mutate "log entries are not sequenced" \
  'TestLogSequencesAreDenseAndMonotonic' \
  'mutationlog.go::s{\t\tSeq:      seq,\n}{}'

mutate "every intercepted call is recorded as a mutation" \
  'TestLogRecordsReadsAndMutationsSeparately|TestMutationFlagMatchesTheInterfaceSemantics' \
  'mutationlog.go::s{\t\tMutation: mutation,}{\t\tMutation: true,}'

mutate "the log reads wall-clock time instead of the injected clock" \
  'TestLogTimestampsComeFromTheInjectedClock' \
  'instrumented.go::s{in\.sim\.now\(\)}{time.Now()}g'

mutate "IndexOf answers -1 instead of erroring on an unmatched predicate" \
  'TestPrecedesErrorsWhenAPredicateMatchesNothing' \
  'mutationlog.go::s{return -1, fmt\.Errorf\("simgh: mutation log has no entry matching the predicate \(%d entries recorded\)", l\.Len\(\)\)}{return -1, nil}'

mutate "FetchItemDetails logs the composite owner/repo as the bare repo name" \
  'TestFetchItemDetailsSplitsTheCompositeRepo' \
  'instrumented.go::s{\t\tif owner, repo, err := splitOwnerRepo\(item\.Repo\); err == nil \{\n\t\t\targs\.Owner, args\.Repo = owner, repo\n\t\t\}\n}{}'

# The instrumentation layer reads the clock on every intercepted call, so an
# unguarded test clock races the moment a scenario advances it with anything in
# flight — which is how a harness driving Engine.Run() necessarily uses it.
mutate_race "the injected clock is unguarded (expects a data race on advance)" \
  'TestAdvancingTheClockUnderTrafficIsRaceFree' \
  'helpers_test.go::s{^\tmu sync\.Mutex$}{\tmu noopClockMutex}m' \
  'helpers_test.go::s{^func newFakeClock\(\)}{type noopClockMutex struct{}\n\nfunc (noopClockMutex) Lock()   {}\nfunc (noopClockMutex) Unlock() {}\n\nvar _ = sync.Mutex{}\n\nfunc newFakeClock()}m'

# --- R5: snapshot and restore (#1457) ---------------------------------------

mutate "labelAppliedAt is not carried across a restore" \
  'TestSnapshotRestoreRoundTripsTheModel' \
  'snapshot.go::s{\tfor k, v := range i\.labelAppliedAt \{\n\t\tout\.labelAppliedAt\[k\] = v\n\t\}\n}{}'

mutate "the CI schedule is not carried across a restore" \
  'TestRestoreResumesScheduledSequencesAtTheSamePosition' \
  'snapshot.go::s{\t\tciSchedule:        r\.ciSchedule\.clone\(\),\n}{}'

mutate "the review schedule is not carried across a restore" \
  'TestRestoreResumesScheduledSequencesAtTheSamePosition' \
  'snapshot.go::s{\t\treviewSchedule:          p\.reviewSchedule\.clone\(\),\n}{}'

mutate "the recompute counter is not carried across a restore" \
  'TestRestoreResumesTheRecomputeCounter' \
  'snapshot.go::s{\t\tmergeableRecomputeReads: p\.mergeableRecomputeReads,\n}{}'

mutate "the clock-driven unknown window is not carried across a restore" \
  'TestRestoreResumesTheUnknownUntilWindow' \
  'snapshot.go::s{\t\tmergeableUnknownUntil:   p\.mergeableUnknownUntil,\n}{}'

mutate "restore does not repoint bareDir at the new baseDir" \
  'TestRestoredModelIsIndependentOfTheOriginal' \
  'snapshot.go::s{\t\trestored\.bareDir = s\.repoDir\(restored\.owner, restored\.repo\)\n\t\trestored\.worktreeRoot = restored\.bareDir \+ "\.worktrees"\n}{}'

mutate "copyDir silently skips a non-regular file" \
  'TestCopyDirRefusesNonRegularFiles' \
  'snapshot.go::s{\t\t\treturn fmt\.Errorf\("simgh: copying %s: mode %v is neither a regular file nor a directory; "\+\n\t\t\t\t"a bare repository should contain only those", path, info\.Mode\(\)\)}{\t\t\treturn nil}'

# Neutralised by pointing the remove at a path that never exists, rather than
# by deleting the block: deleting it would leave the errors import unused, and
# a mutation that does not compile is one the sweep never ran.
mutate "copyFile cannot overwrite git's read-only objects" \
  'TestSnapshotAndRestoreAreIdempotentOverAnExistingDirectory' \
  'snapshot.go::s{\tif err := os\.Remove\(dst\); err != nil && !errors\.Is\(err, fs\.ErrNotExist\) \{}{\tif err := os.Remove(dst + ".nonexistent"); err != nil \&\& !errors.Is(err, fs.ErrNotExist) \{}'

mutate "RestoreInstrumented accepts a snapshot carrying no instruments" \
  'TestRestoreInstrumentedRefusesABareSnapshot' \
  'snapshot.go::s{if !snap\.instrumented \{}{if false \{}'

mutate "the fault schedule is not carried across a restore" \
  'TestInstrumentedSnapshotCarriesFaultsAndLog' \
  'snapshot.go::s{\tin\.faults\.restoreRules\(snap\.faultRules, snap\.faultCalls\)\n}{}'

mutate "the mutation log is not carried across a restore" \
  'TestInstrumentedSnapshotCarriesFaultsAndLog' \
  'snapshot.go::s{\tin\.log\.restoreEntries\(snap\.logEntries\)\n}{}'

mutate "SeedPR{Merged: true} does not perform a real git-side merge" \
  'TestSeedPRMergedTruePerformsRealMerge|TestSeedPRMergedTrueRefusesConflict' \
  'seed.go::s{if seed\.Merged \{\n\t\tmsg := fmt\.Sprintf}{if false \{\n\t\tmsg := fmt.Sprintf}'

mutate "SeedPR{Merged: true} does not auto-close the linked issue" \
  'TestSeedPRMergedTruePerformsRealMerge' \
  'seed.go::s{if seed\.Merged && base == r\.defaultBranch \{}{if false \{}'

mutate "the probe path does not run its housekeeping gc" \
  'TestMergeableProbeBoundsUnreferencedObjects' \
  'git.go::s{_, _, _ = runGitAllowFail\(r\.bareDir, "gc", "--quiet", "--prune=now"\)\n}{}'

mutate "the probe counter never advances toward the gc threshold" \
  'TestMergeableProbeBoundsUnreferencedObjects' \
  'git.go::s{\t\tr\.probesSinceGC\+\+\n}{}'

mutate "the probe counter is not reset after the housekeeping gc" \
  'TestMergeableProbeBoundsUnreferencedObjects' \
  'git.go::s{\t\t\tr\.probesSinceGC = 0\n}{}'

mutate "a failed worktree add does not prune the stale administrative entry" \
  'TestWithWorktreePrunesAfterFailedAdd' \
  'git.go::s{(rmErr := os\.RemoveAll\(tmp\)\n)\t\t_, _, _ = runGitAllowFail\(r\.bareDir, "worktree", "prune"\)\n}{$1}'

mutate "ResolveReviewThread marks only the first comment on a thread" \
  'TestReviewThreadResolutionMarksEveryCommentOnTheThread|TestReviewThreadResolutionIsObservable' \
  'comments.go::s{(if c\.reviewThreadID == threadID \{\n\t\t\t\t\tc\.threadResolved = true\n)}{$1\t\t\t\t\tbreak\n}'

mutate "ResolveReviewThread double-counts a repeat resolve" \
  'TestReviewThreadResolutionMarksEveryCommentOnTheThread' \
  'comments.go::s{if allResolved \{}{if allResolved \&\& false \{}'

mutate "SeedReviewThreadReply accepts an unknown thread ID" \
  'TestSeedReviewThreadReplyRefusesUnknownThread' \
  'seed.go::s{if !found \{}{if !found \&\& false \{}'

mutate "a refused SeedPR(Merged: true) still reserves the number" \
  'TestSeedPRRefusedMergeDoesNotBurnTheNumber' \
  'seed.go::s{(if state == "" \{\n\t\tstate = "open"\n\t\}\n)\ts\.mu\.Unlock\(\)\n}{$1\tr.reserveNumber(num)\n\ts.mu.Unlock()\n}'

mutate "a refused auto-assigned SeedPR still burns nextNumber" \
  'TestSeedPRAutoAssignRefusedShapeDoesNotBurnTheNumber' \
  'seed.go::s{\t\tnum = r\.nextNumber\n}{\t\tnum = r.allocNumber()\n}'

echo
mutate "an unseeded commit reads as a zero time instead of not found" \
  'TestFetchCommitTime_SeededPerSHAAndUnknownIsNotFound' \
  'ci.go::s{\tt, ok := r\.commitTimes\[sha\]\n\tif !ok \{}{\tt, ok := r.commitTimes[sha]\n\tif false \&\& !ok {}'

status=0
if [ ${#FAILED_TO_CATCH[@]} -ne 0 ]; then
  echo "Mutations NOT caught by the suite:"
  printf '  - %s\n' "${FAILED_TO_CATCH[@]}"
  status=1
fi
if [ ${#SKIPPED[@]} -ne 0 ]; then
  echo "Mutations that never ran (they prove nothing — fix the expression):"
  printf '  - %s\n' "${SKIPPED[@]}"
  status=1
fi
if [ "$status" -eq 0 ]; then
  echo "All mutations were caught. No vacuous tests found."
fi
exit "$status"
