# simgh fidelity contract

This document is a deliverable, not a footnote. `simgh` is a fake, and the
failure mode a fake introduces is not a red test — it is a **green** one: a
scenario that passes because the model is wrong in the same direction the code
is wrong, or because the model never produces the state that would have exposed
the bug.

So every place `simgh` knowingly departs from real GitHub is recorded here,
with what the divergence costs. If you are about to rely on a sim-backed test
to cover a subtle behaviour, check this file first. If you change the model,
update this file in the same commit.

Each entry is labelled:

- **Modelled** — reproduced faithfully enough to test against.
- **Simplified** — present, but coarser than GitHub. The listed risk is real.
- **Absent** — not modelled at all. A test cannot cover it here.

---

## Git-derived answers

### Mergeability — **Modelled**

`FetchPRMergeable` / `FetchPRMergeableFields` run a real `git merge` of the head
branch into the base branch, in a throwaway detached worktree, and report the
result. There is no way for a test to declare that a PR conflicts; it must
construct commits that genuinely do.

The same `tryMerge` helper serves both the read-only probe and `MergePR`, so the
two cannot disagree — a model that could report a PR mergeable and then fail to
merge it would be worse than useless.

**Risk:** low. The main residual gap is that GitHub's merge is computed
server-side against its own snapshot of both refs, whereas the sim recomputes on
every read. In the sim a probe is always current; on GitHub it can be stale.
That is covered separately by the recompute window below.

### Merge commits — **Modelled**

`MergePR` writes a real two-parent merge commit onto the base ref, with `--no-ff`
so the merge commit exists even when the head is a strict descendant of the
base. That matches GitHub's default *Create a merge commit* strategy.

**Simplified:** squash and rebase merge strategies are **absent**. `MergePR`
takes no strategy argument (production's does not either), so every merge is a
merge commit. A scenario that depends on squash-merge history shape cannot be
written here.

**A merge that would write no commit is refused, not recorded.** `git merge
--no-ff` prints *"Already up to date."* and exits **zero** when the head is
already contained in the base, leaving the tip untouched — the state a second
merge of the same branch reaches. `tryMerge` compares the result against the
pre-merge base tip and refuses on the commit path (surfaced through `MergePR`
as `gh.ErrNotMergeable`), because publishing an unchanged ref would flip
`merged = true` having written no merge commit at all, silently contradicting
the guarantee stated above.

The read-only probe is deliberately **not** affected: nothing-to-merge is
genuinely not a conflict, so `FetchPRMergeable` still reports true. GitHub
behaves the same way — it reports no conflict, and its merge endpoint declines
to manufacture an empty merge commit rather than calling the PR unmergeable.

**Risk:** low, and it is the conservative direction — a scenario gets a loud
refusal rather than a false success. What is *not* verified against a recorded
response is GitHub's exact status code and message in this corner; only the
shape (refuse, do not fabricate) is modelled.

**A PR retargeted after the gate cleared it is refused, not merged.** `MergePR`
self-gates on the derived `mergeable_state` before touching git (see
[`mergeable_state`](#mergeable_state) below), and that gate necessarily drops
both locks: it takes `mu`, then `gitMu`, in turn, because the package's
lock-ordering rule forbids holding one across the other. A concurrent
`UpdatePRBase` can therefore land between the state the gate cleared and the
merge that follows, retargeting the PR at a base whose required contexts and
mergeability were never evaluated — the gate's whole purpose defeated silently.
`MergePR` snapshots head and base before the gate, re-reads them after, and
refuses with `gh.ErrNotMergeable` if they moved.

**Divergence:** GitHub has no such window — its merge endpoint re-checks
server-side, atomically, so a retarget is either fully before or fully after the
merge and never produces a refusal of this kind. The sim's compare-and-swap is
an approximation chosen because it needs neither lock held across the gate, and
so keeps the lock-ordering invariant that makes the two-tier design deadlock
free everywhere else. **Risk:** low. It is conservative (a refusal a scenario
retries, never a merge onto an unvetted base), and the window it guards can only
be opened by a scenario's *own* concurrent writer. An ABA retarget — away and
back again within the window — is not detected, since the snapshot compares
values rather than a version counter.

**What the compare-and-swap does *not* cover: the branches' contents.** It
compares which head and base the PR points at, not what they contain. A
`SeedCommit` onto either branch, or a check run seeded against the new head SHA,
lands inside the same window and is not caught — so the `mergeable_state` the
gate cleared can be stale by the time the merge runs, even though the refs
themselves never moved.

Two consequences, and they differ in direction:

- **The merge itself is safe.** The trial merge and the real merge run the same
  `tryMerge` helper against the tree as it is at merge time, so a conflicting
  commit landing in the window produces a reported conflict, never a merge that
  silently did the wrong thing.
- **The CI half of the gate is not re-validated, and here the sim is *laxer*
  than reality.** A required check going red in the window leaves the sim
  merging on the `clean`/`unstable` verdict the gate computed a moment earlier.
  Real GitHub re-enforces branch protection server-side at merge time and would
  refuse.

**Decision: document, do not model — for `MergePR`.** Closing this gap would
mean modelling GitHub's server-side re-check — the sim recomputing
`mergeable_state` atomically at merge time the way GitHub's merge endpoint
does. That is a deliberate non-goal for the unpinned path, not an oversight:
**this mirrors production's own exposure.** `github.Client.MergePR`
(`github/prs.go`) reads `mergeable`, then `FetchPRMergeableFields`, then `PUT
.../merge` with only a `merge_method` — GitHub's merge endpoint accepts an
optional `sha` for exactly this compare-and-swap and `MergePR` does not send
one. So the engine's gate verdict is equally stale against real GitHub for this
call; what saves it there is GitHub's own server-side re-check, which the sim
has no equivalent of. Making the sim stricter here would model a guarantee
production does not actually have for `MergePR`, which would make it *less*
faithful, not more — the same reasoning applied to the recompute-window
double-drain below. If a future scenario genuinely needs "a required check went
red mid-merge" modelled (#1452's own authorship is the most likely source), that
is new work to scope separately, not a silent reopening of this decision. See
#1498.

**Except for `MergePRAtHeadSHA` (#1644).** This sibling method *does* send the
expected head SHA, and both production and the sim reject the merge
(`gh.ErrConflict`, from GitHub's real 409) if the live head no longer matches
by the time the merge runs — closing exactly the "contents changed underneath
the gate" half of this gap for callers that opt into it. It does not close the
CI-half gap in general: a required check going red *without* the head moving
is still not caught by either implementation (that is the residual gap the
paragraph above describes), but a check seeded against a *new* head SHA is
caught, because the SHA compare itself fails first. `MergePRAtHeadSHA` exists
specifically because merge-train's singleton fast path (`trySingletonFastPath`,
`engine/merge_train.go`) is the first caller to merge an externally-writable PR
branch — every other `MergePR` caller merges a Fabrik-owned trial/integration/
landing branch nobody else pushes to, where this residual exposure was never
reachable in practice.

**Since #2342 (ADR 2342) every engine merge is `MergePRAtHeadSHA`.** `MergePR`
is no longer on `engine.GitHubClient` (the sim keeps `Sim.MergePR`, which
scenarios use to play GitHub or a human completing a merge), so the "unpinned"
discussion above now describes only that scenario-side method. The model's
head-mismatch refusal is `gh.ErrHeadMoved` wrapping `gh.ErrConflict`, the same
shape the production client returns after classifying a 409 from the live head.
`BeforeNthCall` (see the merge-queue and auto-merge entries) is how a scenario puts a
push between two engine calls.

**Risk:** low, and bounded by construction — the window only exists for a
scenario that mutates a repo concurrently with its own `MergePR` call. A
scenario that wants to exercise "a required check went red mid-merge" cannot do
it here; that needs the server-side re-check the sim does not model.

### Trial merges leave unreachable objects, bounded by a periodic gc — **Modelled, bounded**

A read-only mergeability probe runs a real `git merge --no-ff` and then discards
the result by not moving any ref, so the merge commit it wrote stays in the
object store with nothing pointing at it. Mergeability is recomputed on every
read, so a long multi-poll scenario would otherwise accumulate orphaned
objects for the life of the test process — worst exactly where merge-train
bisection lives (#1452), which re-probes mergeability across a bisection
sequence on top of a per-trial-SHA `FetchCheckRuns` poll.

**Decision:** bound it with a periodic housekeeping `git gc`, not by
restructuring the probe to avoid writing a commit object in the first place
(e.g. `git merge-tree`). The latter would be more faithful in the sense of
"no garbage at all," but requires git ≥ 2.38 (no version floor exists in this
codebase today) and has no precedent here — and, more importantly, it would
touch `tryMerge`'s single shared implementation, which is deliberately used by
both the probe and `MergePR` so the two can never disagree about whether a PR
merges cleanly. Periodic `git gc` is pure post-hoc housekeeping on
already-unreferenced objects instead: it runs on every 25th probe
(`probeGCThreshold`), under the same `gitMu` already held, and is invisible to
every read — it cannot change an answer, only reclaim disk and inodes. The
threshold has no real-GitHub correlate to model against; it is a bookkeeping
judgement call, tuned low enough that `TestMergeableProbeBoundsUnreferencedObjects`
runs in seconds.

It runs `git gc --quiet --prune=now` rather than plain `git gc`, which by
default only expires unreachable objects older than a 2-week grace period —
protection against pruning something a concurrent writer elsewhere in the repo
might still need. That race cannot happen here: `gitMu` serialises every git
subprocess call against one bare repo, so nothing else can be mid-write when
the gc runs, and every object it reclaims was orphaned the instant its own
probe returned, never "possibly still wanted."

**Risk:** low. Bounded rather than unbounded, and it is disk and inode cost
rather than a wrong answer either way — the objects are unreachable, so no
read can observe them regardless of when (or whether) the gc runs. Fixed in
#1498; `TestMergeableProbeBoundsUnreferencedObjects` pins that the loose-object
count is reclaimed after crossing the threshold and that the counter resets.

### A PR whose head branch is gone errors — **Simplified**

`gitFacts` fails outright when a PR's head branch no longer exists in the
backing repo, so `FetchPRMergeableFields`, `FetchPRMergeableState`,
`FetchPRDetails`, and `MergePR` all return an error rather than resolving to a
determinate `mergeable_state`.

**Unverified:** what real GitHub reports for a PR whose head ref was deleted is
not captured here — plausibly `unknown`, plausibly the PR is closed first. The
model errors rather than guessing a state, which is loud rather than silently
wrong, but it means a scenario cannot exercise the deleted-head-branch path at
all. Note the deliberate asymmetry: `headSHA` itself treats a missing branch as
a legitimate state (empty string, no error) — it is `gitFacts` that decides
mergeability cannot be computed without one.

### A PR whose head branch is deleted keeps listing, closed, at its last SHA — **Modelled** (#2044)

`FetchLinkedPR`, `ListPRs` and `FetchPRDetails` remember the head SHA of the last
read that could resolve it. Once the head branch is deleted they return that SHA
and report an open PR as `closed`, as GitHub does when a head branch is deleted;
a deleted trial branch therefore cannot make every later PR read in the repo
fail. `headSHA` also treats a ref that vanishes between its existence check and
the resolve (the engine's `git push --delete` does not take `gitMu`) as deleted,
not as a git error. The mergeability derivation still errors for such a PR (see
above).

### Commits behind — **Modelled**

`FetchCommitsBehind(base, head)` is `git rev-list --count <head>..<base>` —
commits on the base that the head lacks. This matches production, which reads
`behind_by` from the REST compare endpoint (`compare/base...head`,
`github/prs.go`). `base`/`head` each accept either a branch name or a raw
commit SHA (`resolveCompareRef`, `git.go`) — mirroring the real endpoint's ref
grammar, which accepts a branch, tag, or SHA on either side. Before #1644 this
resolved branch names only; #1644's singleton fast path compares the pinned
base commit SHA against a member's head SHA (R3 — never a live branch read),
which is the first production caller to pass a raw SHA rather than a branch
name, and surfaced the gap.

### PR changed files — **Modelled**

`FetchPRFiles(pr)` is `git diff --name-only <base>...<head>` (three-dot, from
the merge-base) against the backing repository, sorted — nothing is declared per
PR, so a test that writes the same path on two branches gets a real overlap
*and* a real merge conflict. It matches `/pulls/{n}/files` semantics. A deleted
head branch yields `nil, nil`, as the production client does on a 404. **Not
modelled:** GitHub's silent 3000-file cap, and `previous_filename` of renames
(production returns only the new name, and so does this); the engine treats a
list of 3000 or more as unreadable (#2047).

### Head SHAs — **Modelled**

A PR's head SHA is resolved from the backing repo on every read, never frozen at
PR creation. Seeding a new commit on the head branch changes it immediately, the
way a push does. This matters because check runs are keyed by SHA: a stale head
SHA would silently read the wrong CI results.

---

## `mergeable_state`

### The six derived values — **Modelled, with a stated precedence**

`FetchPRMergeableState` derives `clean`, `unstable`, `blocked`, `behind`,
`dirty`, and `draft` from the whole model, in this order:

1. `unknown` — the PR is merged or closed, or a recompute window is pending
2. `dirty` — the trial merge genuinely conflicts
3. `draft` — the PR is a draft
4. `behind` — the base requires up-to-date heads *and* has advanced
5. `blocked` — a required context is missing, pending, or failing
6. `unstable` — a non-required context is pending or failing
7. `clean` — none of the above

All six matter because the engine branches hard on them:
`github.MergeableStateAccepted` admits only `{clean, unstable}`, and
`github.ErrNotMergeableCI` fires specifically on `blocked`/`unknown` and must
**not** be routed into the `fabrik:rebase-needed` path. A model that could only
say dirty-or-clean would make four values unreachable and ADR-072's merge-safety
incident unreproducible here.

**Simplified:** this precedence is the sim's own deliberate choice, **not** a
reverse-engineering of GitHub's internal algorithm for every combination of
conditions. A draft PR that also conflicts resolves to `dirty`, not `draft`
(changed in #2298: the merge-train's trial CI PRs are drafts, and the reported
incident was real GitHub returning `dirty` for a draft trial PR whose base moved
conflictingly mid-CI; with the earlier `draft > dirty` order the sim could never
reach the engine's stale-trial branch). If a scenario depends on a specific
combination, verify the real behaviour against a recorded GitHub response
rather than trusting the sim's ordering.

**Escape hatch (#2593):** `SetDraftMergeableState(ownerRepo, state)` makes a conflict-free
draft PR report `state` (normally `clean`) instead of `draft`. The merge-train's trial PRs
are drafts, and real GitHub reported `clean` for the draft trial PR in the 0.0.93 incident
(a repository with no required checks), which the default precedence cannot reach: a
zero-check trial never got to the engine's zero-check green path in the sim, so a test
that only asserted "does not land" would have passed without the fix. The default is
unchanged and `dirty` still wins.

**Risk:** medium, and concentrated in *which* state an untested combination
resolves to rather than in the ordering itself. Each single-condition case has
its own test, and `mergeable_precedence_test.go` additionally pins every
adjacent link in the chain — dirty > draft, dirty > behind > blocked > unstable >
clean — with two conditions arranged at once, so the order is constrained
transitively rather than assumed. What those tests cannot tell you is whether
this order is the order *GitHub* would use for the same combination; that
remains a design choice, so verify against a recorded real response before
relying on a combination in a load-bearing scenario.

### `has_hooks` and `unknown`-from-slowness — **Absent**

`has_hooks` is never produced. Production treats it as not-accepted
(conservatively falling through to per-check classification), and no scenario
needs to distinguish it from `blocked`. `unknown` is produced only for
merged/closed PRs and during a seeded recompute window — never spontaneously,
the way GitHub emits it while it is simply slow.

### `behind` requires branch protection — **Modelled, deliberately**

This is the model's most consequential judgement call, so it is called out
explicitly.

Real GitHub reports `behind` **only** where branch protection's *"Require
branches to be up to date before merging"* is enabled. Without that setting, a
conflict-free but out-of-date PR is `clean`. `simgh` mirrors this: `behind`
requires `SeedRequireUpToDate(repo, branch, true)`.

A model that reported `behind` whenever `commitsBehind > 0` would be simpler,
but would make `clean` nearly unreachable for any scenario where the base
branch moves, and would push the engine into the rebase path constantly — a
confidently-wrong test bed for exactly the logic most likely to have bugs.

### `mergeable: null` — the recompute window — **Modelled, seeded**

Production's `FetchPRMergeable` returns `*bool`, and GitHub returns `null` while
it is still recomputing mergeability — typically shortly after a push or PR
creation. `MergePR` returns `ErrNotMergeable` on a null read, and that window is
what once made a healthy issue (#1087) appear wedged.

`simgh` makes the window reachable rather than merely documented:
`PRSeed.MergeableRecomputeReads` (or `SeedMergeableRecomputePending`) opens it
for a given number of reads. While open, `mergeable` reports nil and
`mergeableState` reports `unknown` — together, as GitHub reports them. Each read
drains one; afterwards the real git-derived answer surfaces.

**Simplified:** the window is a **read counter, not a timer**, and it opens only
when seeded. The sim never opens one spontaneously after a commit is pushed to a
head branch, which is when GitHub actually does. A scenario that pushes and then
immediately reads will see a resolved answer here and might not on GitHub.

**Clock-driven twin (#2302):** `SeedMergeableUnknownUntil(repo, pr, until)` keeps
the same unresolved pair (`nil`, `unknown`) for *every* read until an instant on
the sim clock, however many reads the engine makes. It exists because the read
counter cannot express "GitHub has not computed mergeability for 40 minutes"
without tying a scenario to the number of reads per poll (the single-reader
caveat below). A far-future instant models GitHub never computing the state; a
near one models it clearing. **Simplified:** like the counter it opens only when
seeded, and it overrides the read counter and the git-derived answer alike while
open. Real GitHub's persistent-null cause (a stuck merge-ref computation) is not
modelled — only its observable effect on the read.

---

## Check runs and commit statuses

### The recompute window double-drains across `FetchPRMergeable` and `FetchPRMergeableState` — **Simplified, deliberately not shared**

**Each read drains one unit, including the two single-field accessors.**
`FetchPRMergeable` and `FetchPRMergeableState` are independent calls into
`FetchPRMergeableFields`, so a caller that wants both — which is the natural
thing to want, and what `FetchPRDetails` sanctions for itself — burns two units
rather than one, and can see the flag and the state resolve at different points.
Real GitHub reports both from a single response, so they resolve together.

**Decision: document, do not model.** Sharing a drain between the two
accessors would require them to know they are part of one logical read — a
concept the `engine.GitHubClient` interface does not express, and inventing
one here would be sim-only semantics with no real-GitHub analogue. It would
also not buy back much fidelity: production's own `FetchPRMergeable` and
`FetchPRMergeableState` (`github/prs.go:466-514`) *each independently hit*
`/pulls/{number}` too — calling both is two separate REST round-trips in real
GitHub as well, not one shared read. Only `FetchPRMergeableFields` is the
genuinely single-call path, and no current engine or `boardcache` call site
calls the two single-field accessors back-to-back for one PR — only
`FetchPRMergeableFields` is used when a caller wants both. The same reasoning
applies here as to `MergePR`'s retarget compare-and-swap under
[Merge commits](#merge-commits) above: modelling a guarantee neither the sim's
interface nor production's own call pattern actually provides would make the
sim *less* faithful, not more.

**Risk:** low but real for a scenario that seeds a *short* window (1–2 reads) and
then reads both fields; the window drains faster than the scenario intends. Prefer
`FetchPRMergeableFields` when a scenario needs both, exactly as production's
single-PR endpoint does — this is a stated recommendation, not merely a
suggestion: no current engine code path is exposed to this gap because it
already follows it. See #1498.

### Two separate collections — **Modelled**

Check runs (`FetchCheckRuns`) and classic commit statuses (`FetchCombinedStatus`)
are genuinely distinct SHA-keyed collections. Production distinguishes them: a
required context can be posted through the classic Statuses API rather than as
an Actions check run, and `FetchCombinedStatus` is Fabrik's only visibility into
that case (ADR-933). Both feed the `mergeable_state` derivation.

### Commit time — **Modelled, minimally** (#2467)

`FetchCommitTime` answers the committer date the review-wait gate reads as the
PR head's arrival. It is **scenario-seeded only** (`SeedCommitTime`, keyed by
SHA, `repoState.commitTimes`): the sim does not derive a date from the git
objects it creates, because a real commit's date is author-controlled and a
rebase rewrites it, so any derivation would be a fiction. A SHA nobody seeded is
a wrapped `gh.ErrNotFound`, the answer production gives for an unknown commit, so
the gate's fall-back to the label time is exercised rather than a time being
invented from the clock at read time. The date is **not** a push time (GitHub has
no reliable per-commit one); scenarios that model "a push just happened" seed a
recent date on the new head.

### Check suites — **Modelled, minimally** (#1822)

`FetchCheckSuites` reads a third SHA-keyed collection, `repoState.checkSuites`,
seeded with `SeedCheckSuite` and scheduled with `SeedCheckSuitesAt`/`After` on
the same `ciSchedule` (so `drainCI` covers it and a scenario expresses "the
suite is `in_progress` with a green prefix, then a failing run lands at T" on
one clock). A suite carries only what the engine's gate reads: app slug,
`status`, `conclusion`, `latest_check_runs_count` and `created_at`.

- **Suites are independent of check runs on purpose.** Nothing derives one
  from the other — the whole defect is that a suite can be `in_progress` while
  every check run that exists is green, because a job queued for a runner has
  no check run yet. Deriving the suite from the runs would make that state
  unrepresentable.
- **`deriveMergeableState` ignores suites.** GitHub reports `clean` for a green
  prefix while a non-required job is unscheduled, and the engine's
  suite-awareness is what closes that gap; the sim must not paper over it.
- **No roll-up is computed.** GitHub rolls a suite's `status` up from its runs;
  here the scenario states the suite's status directly. A scenario that seeds a
  suite `completed` alongside a pending check run describes a state GitHub
  would not produce, and nothing prevents it.
- **Inert App suites** (`queued`, 0 runs, hours old) are modelled by seeding a
  suite with an explicit old `CreatedAt`; the sim does not generate them.
- **Multiple suites per SHA** are supported (GitHub Actions creates one per
  workflow run).

### Workflow runs, reopen-fires-a-run and rerun-failed-jobs — **Simplified** (#2052)

`FetchWorkflowRuns` reads a fourth SHA-keyed collection, `repoState.workflowRuns`
(`SeedWorkflowRun`, same `ciSchedule` clock). It exists for the one state check
runs cannot show: a run that failed before creating any job (`startup_failure`,
or a completed run with `JobCount` 0) sits here while `checkRuns` stays empty.

- **Reopen is scripted, not derived.** `ReopenIssue` accepts a PR number (the
  issues endpoint does) and consumes the next `ReopenStep` queued with
  `SeedReopenSteps` for that PR: new workflow runs and check runs land `Delay`
  later. A reopen with no step queued starts nothing — which is also how a
  workflow whose `on.pull_request.types` omits `reopened` is modelled. The sim
  does **not** read workflow files, filter `types:`, or emit the `closed` /
  `reopened` webhooks or any `closed`-reacting workflow.
- **`RerunFailedJobs` refuses what GitHub refuses** — a run that is not
  `completed`, or a startup-failed / zero-job run, returns `gh.ErrForbidden`;
  an unknown run returns `gh.ErrNotFound`. An accepted run goes `in_progress`
  and, if a `RerunStep` is scripted, finishes `Delay` later, adding the scripted
  check runs under fresh (higher) IDs so production's latest-per-name reduction
  supersedes the failure. With no step scripted it stays `in_progress` forever.
  The sim does not re-run only the *failed* jobs of a run; the scenario scripts
  which check runs the re-run produces.
- **Cancelled runs (#2296).** A `completed`/`cancelled` workflow run with
  `JobCount > 0` is re-runnable by `RerunFailedJobs` (the sim re-runs any
  completed run with jobs), and `checkVerdict` already maps a cancelled check
  run to a failing mergeable-state contribution. Whether the real
  `rerun-failed-jobs` endpoint re-runs *cancelled* jobs is not documented by
  GitHub and has not been verified live, so the sim assumes it does; the
  scenarios in `ci_cancelled_gate_test.go` and `mergetrain_ci_cancelled_test.go`
  script the re-run's outcome either way. A real no-op re-run (201, nothing
  runs) is not modelled.
- **Ready-for-review is scripted, not derived (#2297).** `MarkPRReady` on a *draft*
  PR consumes the next `ReadyForReviewStep` queued with `SeedReadyForReviewSteps` for
  that PR (an already-ready PR consumes none; a draft→ready transition with no step
  queued starts nothing, which is also how a workflow whose `on.pull_request.types`
  omits `ready_for_review` is modelled). A step does two independent things:
  `BlockedReads` makes the next N reads of the PR's mergeable fields report
  `mergeable=true`, `mergeable_state="blocked"` before the git-derived answer shows —
  the "check not yet visible / not yet counted" window, count-driven so it needs no
  clock advance (the PR's own `MergePR` check is such a read, so a landing that merges
  into the window is refused with `ErrNotMergeableCI` exactly as GitHub refuses); and a
  non-empty `CheckName` adds a pending check run of that name on `SHA` at once that
  completes with `Conclusion` (`success` by default, `skipped` for a workflow that does
  nothing) `Delay` later on the sim clock. A conflicting PR still reads `dirty`: the
  window never masks a conflict. The sim does **not** read workflow files or filter
  `types:`, and does not cancel the new run when the PR is closed (a cancel-on-close
  workflow); the engine-visible effect of that cancellation is #2296's `cancelled`
  conclusion, which is seeded explicitly. A scenario that scripts only `BlockedReads`
  exercises the engine's `mergeable_state` gate with every check already green — the
  shape that bypassed the pre-#2297 landing poll.
- **Runs and check runs are not linked.** Nothing derives a check run's
  `DetailsURL` from a workflow run, so a scenario that expects the engine to
  find the run to re-run must seed `DetailsURL` of the form
  `…/actions/runs/<id>/job/<n>` on the failing check run itself.
- **Permissions are not modelled.** A runtime revocation of the `actions` permission
  (required at startup since #2105) is emulated by faulting `FetchWorkflowRuns` / `RerunFailedJobs` with an error
  wrapping `gh.ErrForbidden`.
- **Live coverage gap.** A `startup_failure` cannot be induced on demand against
  the e2e bed, so there is no live twin; the sim and unit tests carry the proof
  (ADR 2052).
- **Jobs and steps (#2614).** `FetchWorkflowRunJobs` returns the latest attempt's jobs
  with their steps from `repoState.workflowJobs`, seeded per run with
  `SeedWorkflowRunJobs` (an unseeded run has no jobs; an unknown run is `gh.ErrNotFound`).
  A `RerunStep` may carry `Jobs` that replace the run's jobs when the re-run finishes (the new
  attempt). The method is reached by the engine through an optional capability interface,
  not `engine.GitHubClient`, so `Instrumented` forwards it and the fault table accepts it
  (`optionalCapabilityMethods`). **Not modelled:** per-job `filter=latest` versus `all`
  history, job IDs matching check-run IDs (scenarios give jobs any ID; the engine falls back
  to names and then the run's first failed job), step `started_at`/`completed_at`, and how
  GitHub reports a `continue-on-error` step.


### Required contexts — **Simplified**

Branch protection's required-check configuration is modelled as a per-branch
list of context names (`SeedRequiredContexts`). Real branch protection is richer:
required checks can be scoped to an app ID, wildcards and rulesets exist, and
the configuration is readable only with elevated permissions (which is why
Fabrik has its own `RequiredStatusContexts` config in the first place).

**Risk:** low for the engine's purposes — it only ever asks "is this context
required", which the list answers.

### Verdict mapping — **Simplified**

A check run's `neutral` and `skipped` conclusions are treated as success,
matching GitHub's treatment of them as non-blocking. A non-required context that
is merely *pending* yields `unstable`, not `clean`.

### Repeated contexts reduce latest-wins, not worst-of — **Modelled**

A context reported more than once for a SHA is reduced to **one** verdict before
the derivation looks at it, and the rule is *latest wins within each collection*:

- **Check runs** reduce by **highest ID**, matching production's
  `latestCheckRunsByName` (`github/checkruns.go`) and real branch protection,
  which clears a required check once its newest run passes. IDs are the
  ordering, not seed order — a scenario may seed a rerun before the run it
  supersedes.
- **Commit statuses** reduce to the **last one posted** for a context, because
  the classic Statuses API supersedes rather than accumulates.

This was originally worst-of, and that was wrong rather than merely
conservative: it classified a `check failed → rerun passed` flow off the failed
run, reporting a PR permanently `blocked` that GitHub calls `clean`. It also
defeated the check-run ID reservation machinery in `seed.go`, which exists
precisely so that flow is representable, and contradicted production's own
classifier — the two doc comments disagreed about how GitHub behaves.

**Risk: low.** The rule now matches production's classifier and the endpoint
semantics it was derived from.

### A context in *both* collections keeps the worse verdict — **Simplified**

Worst-of survives in exactly one place: a name reported both as a check run and
as a classic commit status. Real GitHub matches required contexts by name across
both spaces, and what it does when the two disagree has **not** been verified
against a recorded response here — the model takes the worse verdict as a
conservative choice of its own.

**Risk: low, but unverified.** Confirm against a recorded real response before
building a scenario that depends on it;
`TestMergeableStateCrossCollectionKeepsWorstVerdict` is the test to change if it
turns out otherwise. Simplest avoidance: do not seed one context name into both
collections at one SHA.

---

## Reviews

### `ResolveReviewThread` marks every comment on a thread — **Modelled**

A thread is modelled as comments sharing a `reviewThreadID`. Resolving it now
flips `threadResolved` on every comment sharing that ID, not just the first
match — board projections surface unresolved thread comments individually
(`buildProjectItem` appends every review-thread comment with
`!c.threadResolved`), so leaving a sibling comment unmarked left a
multi-comment thread reading as partially unresolved after being resolved.

`resolvedThreads` — the count the engine's progress detection reads — still
bumps by exactly **one per call**, not once per comment: it counts *threads*,
not comments. Idempotency is preserved at the thread level too: resolving an
already-fully-resolved thread again is a no-op rather than a second increment.

### Review-thread reads return every thread — **Modelled, above the paging layer** (#2645, ADR 2645)

The engine's item-details reader pages `reviewThreads` (first page of 50, then
pages of 100 by `pageInfo`, bounded) and so delivers every unresolved thread
however many the PR has. The sim implements `engine.GitHubClient`, which sits
**above** `github.Client`'s HTTP and paging layer, so it cannot return threads
"across pages": it returns the paged reader's result, every unresolved thread
comment, with no cap. Wire paging correctness (cursor handling, a failed later
page being an error, the bound, the per-thread comment pages) is the
`github` package's cursor-aware tests and wire-contract documents, not the
sim's.

`Sim.SetReviewThreadPagingDisabledForTest` is the neutralisation seam: it
reproduces the pre-ADR reader, which saw only the 50 oldest threads, so a long
PR whose early threads are resolved loses every later finding. The twin
`tests/sim/review_thread_paging_test.go` runs with and without it and must
fail without; `nonvacuity.sh` proves the seam itself bites.
`SeedResolvedReviewThread` seeds an already-resolved thread (the oldest
threads of a long PR) and `SeedReviewThreadsOmitted` arms
`ProjectItem.LinkedPRThreadsOmitted`. `FetchPRReviewThreads` (Pruefer-only) is
not implemented by the sim.

Seeding a second comment onto an existing thread needs `SeedReviewThreadReply`
(`seed.go`) — added alongside this fix, since `SeedReviewThreadComment` alone
cannot construct a multi-comment thread: a thread ID is derived from its first
comment's own database ID, so there is no way to declare "these comments share
a thread" before that first comment exists. It requires the target thread ID
already exist, refusing loudly on a typo'd or not-yet-seeded one — matching
this file's "loud failure over silent no-op" seeding convention.

**Risk:** low. Fixed in #1498;
`TestReviewThreadResolutionMarksEveryCommentOnTheThread` pins the multi-comment
resolution, the exactly-once count, and the idempotent repeat-resolve;
`TestSeedReviewThreadReplyRefusesUnknownThread` pins the new seed method's
refusal.


### `reviewDecision` under branch protection — **Simplified**

`FetchPRReviewDecision` returns `""` unless the base branch has a seeded
approval requirement (`SeedRequiredApprovals`). This is the important part:
GraphQL's `reviewDecision` is **null** unless branch protection actually
requires reviews, which is exactly why the engine's authoritative review gate
(ADR-1250) prefers `reviewDecision` where it exists and falls back to its own
no-`CHANGES_REQUESTED` computation otherwise. A model that always returned a
decision would hide that fallback entirely.

With a requirement configured, the decision is computed from each reviewer's
**latest** `APPROVED`/`CHANGES_REQUESTED` review; `COMMENTED` and dismissed
reviews do not participate.

**Simplified:** code-owner requirements, review dismissal on push, and stale-review
invalidation are **absent**. `DISMISSED` is only ever a *seeded* submission (a scenario appends it with `SeedReview`; the model never produces one itself). Real REST rewrites the dismissed review in place rather than appending a dismissal entry; the collapse is order-based and gives the same answer for both orderings, but the sim does not reproduce REST's in-place rewrite.

**Same-author `COMMENTED` supersession (#1953).** `latestReviewsByAuthor` used
to skip *every* later `COMMENTED` for an author already seen. Production
(`github.Client.FetchPRReviews`) skips a later `COMMENTED` only when the stored
entry is a **standing verdict** (`APPROVED`/`CHANGES_REQUESTED`); a
stored `COMMENTED` is superseded by a newer one. Since #2588 (ADR 2582) a stored
`DISMISSED` is superseded too — a dismissal ends a verdict, so a later `COMMENTED`
is the author's current state. The first revision of this note, and the sim, kept
`DISMISSED` sticky like production did; both are fixed together
(`isStandingVerdict` mirrors `github.isStandingReviewVerdict`).
`Sim.SetStickyDismissedForTest` restores the old rule for one Sim, as the
non-vacuity control of the `review_dismissed_then_commented_test.go` twin. The old sim therefore hid a
bot's second body-only review (the #616 shape) from every read — a fidelity bug
found while porting the scenario, fixed here and in the board projection
(`buildProjectItem` shares the reduction). Reviews also now carry a GraphQL node
ID (`PRR_sim_<pr>_<n>` unless seeded) and `AddReviewReaction` stores reactions
per review node ID, read back by `Sim.ReviewReactions` (#1953 R8).

**The decision shares one reduction with `FetchPRReviews`.** Both roll up
through `latestReviewsByAuthor`, so a `DISMISSED` submission supersedes that
author's earlier verdict in the decision exactly as it does in the review list.
Filtering the raw history down to `APPROVED`/`CHANGES_REQUESTED` *before*
collapsing would skip a dismissal instead, leaving a dismissed approval counted
— and `reviewGateAuthorityVerdict` trusts an `APPROVED` decision outright, so a
scenario that dismisses an approval and expects the landing gate to hold would
watch it clear.

**A zero approval requirement is refused, not modelled.** `SeedRequiredApprovals`
rejects a non-positive count. With zero, the approvals-satisfied branch is
reached vacuously and a PR with no reviews at all reports `APPROVED` — not a
reading real GitHub produces. The state that call would seem to express, "no
review requirement", is already representable and is the *absence* of the call:
an unseeded branch returns `""`, which is the case the engine's fallback above
depends on. Refusing keeps the two from collapsing into one silently.

GitHub's `required_approving_review_count` does accept `0` alongside "require a
pull request before merging", and what `reviewDecision` reports in that
configuration is **not verified here** — which is the second reason to refuse
rather than guess a semantic for it.

### Review and thread-comment commit attribution — **Modelled, seeded** (#2044)

A review carries the head it was made against (`PRReview.CommitID`, GraphQL `commit.oid`) and an
inline thread comment the head it was originally posted against (`Comment.CommitOID`, GraphQL
`originalCommit.oid`). `SeedReview` takes `CommitID` as given; `SeedReviewThreadCommentAt` seeds the
thread comment's commit (plain `SeedReviewThreadComment` leaves it empty = GitHub's `null`). The sim
does not derive either from the PR's history — a scenario states the commit explicitly, as a real
reviewer's review always names a head. Also note the sim attributes its own comment writes to
`simgh-bot`, which is not `Config.User`; a scenario that depends on the engine recognising its own
comments (the catch-up marker, `selfLogin()`) sets `cfg.User` to `simgh-bot`.

### `FetchPRReviews` returns the latest review per author — **Modelled**

Not the raw submission history. `github.Client.FetchPRReviews` reads a REST
endpoint that returns every submission and reduces it to one entry per author,
so its result matches GraphQL's `latestReviews`; the engine's review-gate call
sites consume it assuming that reduction already happened. The model reproduces
the rule exactly, including its one exception: a `COMMENTED` follow-up never
supersedes an author's existing standing verdict (`APPROVED`,
`CHANGES_REQUESTED`), because GitHub treats a comment as informational rather
than a state transition; a `DISMISSED` entry does not resist it (#2588). Only an author's *first*
submission being `COMMENTED` makes it their entry.

The board projection's `LinkedPRReviews` applies the same reduction, since
production sources that field from `latestReviews`, which is one-per-author by
definition. Two reads of one model must not report two verdicts — and
`FetchPRReviewDecision` has always reduced correctly, so a raw list here would
have put the package in contradiction with itself.

### `FetchPRReviewHistory` returns the raw eligible history — **Modelled**

`github.Client.FetchPRReviewHistory` (#2465) is the uncollapsed REST list: every
submission except `PENDING`, `DISMISSED` kept, in submission order. The model returns
the same filter over the same `pr.reviews` that `FetchPRReviews` collapses, so the two
cannot describe different PRs. The authoritative gate's no-branch-protection fallback
decides on this read (a declared bot's `COMMENTED` after a `CHANGES_REQUESTED` is only
visible here). `FetchPRReviews` and `FetchPRReviewDecision` deliberately stay on the
collapse (`APPROVED`/`CHANGES_REQUESTED` sticky) — the latter models GitHub's own `reviewDecision`, which a non-empty
value must keep deciding (R4). A seeded review's `CommitID` is whatever the scenario
sets; the PR head is the real git head of the seeded branch (`FetchPRDetails`), so
`SeedCommit` onto the branch is how a scenario "pushes".

### Review requests and self-submitting bots — **Modelled**

`FetchPRReviewRequests` returns only reviewers actually requested. The model
never synthesises an entry for a self-submitting bot (Pruefer, Gemini,
CodeRabbit, Copilot), because real GitHub never lists them either — they are
never formally requested. That absence is load-bearing: it is the whole reason
stages must declare `expected_reviewers` (ADR-1283).

Bot classification reuses production's own `github.IsBotLogin`, rather than
reimplementing the heuristic.

### A submitted review used to leave its author's review request outstanding — **Fixed (#1450)**

Real GitHub removes a reviewer from a PR's outstanding review-request list
the instant that reviewer's review lands — a server-side side effect
`reviewGateOutstanding` (`engine/reviews.go`) trusts implicitly: it reads
`reviewRequests` as-is and assumes a login present there genuinely hasn't
responded yet. Before this fix, `SeedReview`/`SeedReviewsAt` appended the
review but left `pr.reviewRequests` untouched, so a scenario that both
formally requested a reviewer (`SeedReviewRequest`) and then seeded that
same login's review would see the login incorrectly remain "outstanding"
forever — `reviewGateOutstanding`'s `len(outstanding) == 0` clearing
condition could never be satisfied for that PR.

No existing scenario had exercised this combination before #1450's
review-authority/expected-reviewers port: `timeout_test.go`'s
`SeedReviewRequest` caller leaves the request permanently unanswered by
design, and no other caller seeded a request and a matching review for the
exact same login. `TestReviewAuthorityDeclaredBotDoesNotDeferHumanEscalation`
(`tests/sim/expected_reviewers_test.go`) needed exactly this shape —
"outstanding empty because a human reviewed, no formal request ever
made" — and was written to route around the bug rather than trigger it
(it never calls `SeedReviewRequest` at all), which is what surfaced the gap
under audit rather than as a test failure.

**Fixed**, not just recorded: `SeedReview` and `SeedReviewsAt` now remove any
`reviewRequests` entry matching the review's author, mirroring GitHub's own
behavior. Verified against the full existing `tests/sim/simgh` suite with no
regressions (no prior scenario relied on the stale-list behavior).

---

## Auto-merge and merge queue

### Native auto-merge — **Simplified (flag only)**

`EnablePullRequestAutoMerge` / `DisablePullRequestAutoMerge` set and clear a
flag, surfaced as `PRDetails.AutoMergeEnabled`. Enabling it is refused when the
repo's `AllowAutoMerge` is false, as GitHub refuses it.

**Pinned to a head (#2342).** `EnablePullRequestAutoMerge` takes the
`expectedHeadOID` the engine judged and refuses with `gh.ErrHeadMoved` when the
PR branch is no longer there (an empty value is refused outright). The check
reads the head under `gitMu` before `mu` is taken, so it is not atomic with the
flag write — the same recorded gap as the enqueue below; GitHub does it
server-side. GitHub's real error text for this refusal is undocumented, so the
production client classifies from the live head, not the message
(`tests/e2e/landing_head_pin_test.go` captures the real text).
`SeedAutoMergeRefusedClean` makes the next enable refuse with
`gh.ErrAutoMergeAlreadyClean`, GitHub's refusal of a PR that is already
immediately mergeable (a repo with no required checks); the sim does not derive
that state itself, because doing so would change every existing auto-merge
scenario.

**The sim never acts on the flag.** It does not watch checks and merge the PR
when they go green. A scenario that enables auto-merge and then turns CI green
will find the PR still open; it must call `MergePR` to make the merge happen.

**Risk:** medium. Any engine behaviour that depends on GitHub completing an
auto-merge asynchronously cannot be tested here.

**Concrete finding from #1450's port** (`tests/sim/auto_merge_test.go`'s
`TestYoloAutoMergeLabel`): this gap is exactly as advertised, no worse. The
port proves FR-004 (the engine enables native auto-merge and applies
`fabrik:auto-merge-enabled` at Validate-complete) genuinely, then simulates
GitHub's async completion via a direct `MergePR` call before proving FR-005
(`checkAutoMergeConvergence` detects the merge and clears the label). What it
cannot prove — and does not claim to — is that GitHub would have completed
the merge on its own once enabled; only the live `tests/e2e/auto_merge_test.go`
covers that. No fix is proposed: teaching the sim to autonomously "watch
checks and merge when green" would mean modelling GitHub's own scheduling
policy, a much larger undertaking than this gap's medium risk currently
justifies.

### Merge queue — **Simplified (bookkeeping only)**

`EnqueuePullRequest` / `DequeuePullRequest` record queue membership and assign a
position, and `EnqueuePullRequest` rejects a stale `expectedHeadOID` with
`gh.ErrHeadMoved` (as GitHub does, which is how a race with a concurrent push is
caught). `Sim.FetchLinkedPR` reports the repo's merge-queue flag as
`IsMergeQueueEnabled` (production reports it on a boardcache hit), which is what
the engine's landing decision reads (#2342).

**The queue never advances.** It does not run checks, never reorders itself,
never merges anything, and dequeuing does not renumber the PRs behind it.
`MergeQueueEntry.State` is always `QUEUED`; `AWAITING_CHECKS`, `MERGEABLE`, and
`UNMERGEABLE` are never produced.

**The `expectedHeadOID` check is not atomic with the enqueue.**
`EnqueuePullRequest` resolves the head SHA under `gitMu`, releases it, then takes
`mu` to record membership — so a concurrent push landing between the two would
let the enqueue proceed against a head that no longer matches. GitHub performs
that compare-and-swap server-side, atomically; the sim cannot.

This is deliberate rather than overlooked. Closing it would mean holding `gitMu`
and `mu` simultaneously, which the package's locking invariant forbids outright
(see `sim.go`); that invariant is what makes the two-tier design deadlock-free
everywhere else, and it is not worth trading for a window only a scenario's own
concurrent seeding can open. `MergePR` does **not** have this gap for the merge
itself: its trial merge and its real merge run the same `tryMerge` helper, so if
the tree changed underneath it the merge fails and the model reports the
conflict rather than recording a merge that did not happen. It *does* share the
gap for its gate's CI verdict, which is a separate matter — see "A PR retargeted
after the gate cleared it" under [Merge commits](#merge-commits) for what that
covers and what it leaves open.

Two risk ratings apply here, at different scopes — the narrower one sits inside
the broader one, so they do not compete:

**Risk — merge-queue coverage generally: high.** The queue is bookkeeping only,
so treat merge-queue coverage here as **absent**. Any scenario whose outcome
depends on the queue advancing, reordering itself, or merging anything cannot be
written against this model, and a green sim-backed test says nothing about it.

**Risk — the `expectedHeadOID` race specifically: low.** This is a strictly
narrower window *within* that already-absent surface, so it adds little on top:
to hit it, a scenario would have to push to a PR's head branch from one goroutine
while enqueuing it from another.

---

## Rate limits and transport

### Rate limiting — **Injectable per call, static as a budget**

Two halves, and they behave differently.

**Per-call rate-limit failures are injectable.** Wrap a `Sim` with
`Instrument` and any interface method can be made to return a rate-limit,
secondary-rate-limit or abuse-detection error — once, N times, always, on the
Kth call, or only for calls matching a predicate. Use the `ghfault`
constructors (re-exported as `ErrRateLimit`, `ErrSecondaryRateLimit`,
`ErrAbuseDetection`, `ErrTooManyRequests`, …) rather than an ad-hoc
`errors.New`: the engine classifies these by substring match against
`err.Error()` (`engine/item.go`'s `rateLimitErrorPatterns`), so an unrecognised
message exercises the *escalation* branch while the scenario believes it is
exercising the *defer* branch. `engine/simgh_fault_classification_test.go` pins
each constructor against the real, unexported classifier, so a rewording on
either side fails loudly.

**The budgets themselves remain static.** `RateLimitStats` reports whatever
`WithRateLimits` or `SeedRateLimits` set, and the numbers never deplete as
calls are made. Nothing counts requests. A scenario that wants the engine's
budget-ratio thresholds (`engine/backoff.go` consumes remaining/limit as a
ratio) must *script* the budget with `SeedRateLimits`, not expect it to fall on
its own.

**`RateLimitStats` is the one method fault injection cannot fail.** It has no
`error` return (`engine/interfaces.go`), so there is no channel through which
an injected failure could surface. Registering a fault against it **panics**
rather than sitting inert — a silently-inert fault is a false-pass generator,
and the whole point of this layer is to remove those. Scripting the budget is
the controllability that surface actually has.

Timestamps (`Reset`, `UpdatedAt`) still come from the injected clock, so a test
controlling time sees coherent values.

**Risk — retry-after: absent.** No method returns a `Retry-After` header or its
equivalent, because the model has no transport. Any engine behaviour keyed on a
server-supplied backoff duration is unreachable here.

### Scripted verdicts are unconstrained by the repository's real state — **Divergence, deliberate**

Every scripted surface — check runs, commit statuses, reviews, review requests,
required contexts, required approvals — is set directly, with no cross-checking
against anything else in the model. That is the point, and it is also a way to
write a test that passes against a world GitHub could never produce.

Concretely, a scenario can construct all of these, and the model will report
them without complaint:

- A **required context that no check run or status ever posts**, or conversely a
  passing check named for a context branch protection does not require.
- A **review from an author who is not a collaborator**, or an `APPROVED`
  review on a PR whose author is that same person — GitHub forbids self-approval.
- `SeedRequiredApprovals(repo, branch, 5)` on a repo with **one** reviewer, so
  `reviewDecision` reports `REVIEW_REQUIRED` forever.
- A **`DISMISSED` review with no dismissing actor** and no corresponding
  dismissal event.
- Check runs on a **SHA that is not the head of any branch or PR**, which real
  CI would have had no commit to run against.

None of these are bugs in the model: refusing them would make large parts of
the engine's own defensive handling untestable, which is the opposite of why
this layer exists. But a green sim-backed test proves the engine behaves *given
that input*, not that the input is one GitHub would ever hand it. When a
scenario's setup starts to look exotic, check it against a real board before
concluding the engine is correct.

### Clock-driven schedules have no real-GitHub correlate — **Divergence, deliberate**

The `Seed*At` / `Seed*After` methods enqueue a mutation for a future instant on
the injected clock: "this SHA goes red at T", "the reviewer responds forty
minutes in". Nothing on GitHub works this way — CI finishes when it finishes,
and a reviewer responds when they respond. A schedule is a test instrument, not
a model of anything.

Two properties are worth stating because scenarios will rely on them:

- **A step is a pending mutation applied on read, not a read filter.** When its
  time arrives it *writes into the model*, permanently. So repeated reads at a
  single clock instant are stable, and — the reason for the choice — engine
  mutations to the same surface remain observable afterwards. A filter
  overriding `reviewRequests` would mask `AddReviewRequest`, which is the bot
  re-prompt ladder's own mutation (ADR-1283): the engine would make the call,
  the model would accept it, and the next read would deny it had happened.
- **Steps fire at `at <= now`, in time order, and in seeding order within one
  instant.** Nothing else about their relative ordering is contractual.

Because a step is a write, draining it is a side effect of *reading*. Every
read path that touches a scheduled collection therefore calls `drainCI` or
`drainReviews` first (`schedule.go`). A scenario that reads through a path
which forgot to drain would see stale state — which is why
`TestScheduleVisibleThroughEveryReadPath` builds a **fresh `Sim` per read
path**, so one path's drain cannot cover for another's.

### Sequencing is clock-driven; read-count sequencing survives in one place — **Modelled, with a caveat**

The general mechanism is the injected clock, not a read counter, because **one
poll is not one read**. `settleAwaitingCIScan` primes the store with a live
check-run read (`RefreshCheckRunsLive`) and the handler chain it then runs
reaches `checkCIGate`, which reads check-run state again: two reads of one SHA
in a single poll, before `MaxConcurrent` workers are considered. Worse, the
first of those reads is guarded on the engine having a `boardcache` wired,
which is a harness configuration decision rather than an engine invariant. A
read-count sequence would therefore not correspond to poll boundaries at all,
and would shift under an edit to the handler chain — the thing under test.

**The exception is `prRecord.mergeableRecomputeReads`** (see *`mergeable: null`
— the recompute window* above), which is kept as a read counter because it
models a genuine GitHub behaviour — a recompute that resolves after some reads
— rather than a test's notion of elapsed time.

**Risk — the single-reader caveat is live for that field.** A read-count
sequence is only reproducible when exactly *one* call site reads the surface,
and `FetchPRMergeableFields` has three: `FetchPRMergeable`,
`FetchPRMergeableState`, and `MergePR`'s own gate (`prs.go`). A scenario that
seeds `MergeableRecomputeReads: 2` and then calls `MergePR` will find the
window drained by the gate's own read. Count the reads the code actually makes,
not the polls you intend.

### `reviewDecision` is derived, not scriptable — **Modelled, deliberately**

There is no `SeedReviewDecision`. `FetchPRReviewDecision` computes its answer
from `latestReviewsByAuthor` plus `requiredApprovals`, sharing the reduction
with `FetchPRReviews` so the two reads cannot disagree (see *`reviewDecision`
under branch protection* above). Exposing a direct setter would reintroduce
exactly the bug that sharing exists to prevent: two reads of one model
reporting two different verdicts. Script `SeedReview` (or `SeedReviewsAt`) and
`SeedRequiredApprovals`; the decision follows.

### The mutation log records attempts, and its ordering is exact only within a goroutine — **Modelled, with a stated contract**

`MutationLog` (`mutationlog.go`) records **every intercepted call with its
outcome** — reads as well as mutations, failures as well as successes,
injected failures distinguished from model failures. Its name is narrower than
its contract, deliberately: a log of mutations that happened could not show
"N failed attempts followed by the success", which is the whole point of
asserting against an injected fault. `Mutations()` is the narrower view.

Entries are appended in two phases — a slot reserved *before* the underlying
call, completed after it. That gives:

- **Exact ordering within a goroutine.** Every real ordering assertion is of
  this kind: ADR-060's "`fabrik:awaiting-done` is the very first mutation" is a
  claim about one worker's sequential code.
- **Reserve-order, best effort, across goroutines.** Two workers whose calls
  interleave inside the model are ordered by which reserved its slot first.
  That is as close to a happens-before as an out-of-band log can get.

**Risk — do not write a cross-goroutine ordering assertion.** Two calls made
concurrently from different workers have no contractual order in the log, and
an assertion that happens to hold today is a flaky test. `Precedes` errors
rather than answering `false` when either predicate matches nothing, so a query
that has gone stale fails loudly instead of passing for the wrong reason — but
nothing can rescue an assertion that was never well-defined.

### Snapshot and restore — **Modelled, with quiescence assumed**

`Sim.Snapshot(stagingDir)` / `Restore(snap, baseDir, opts...)` round-trip the
whole model plus a directory copy of every backing bare repository;
`Instrumented.Snapshot` / `RestoreInstrumented` additionally carry the fault
schedule and the mutation log, so a restart scenario's GitHub does not quietly
heal and an ordering assertion may span the restart. The `Clock` is *not*
carried — it is never model-owned — and is re-supplied as an `Option`, matching
`New`.

**Simplified — snapshot assumes quiescence.** Git state and model state are
copied in two phases, and no lock is held across both; the package's
mu-before-gitMu invariant forbids it. Each half is internally consistent, but a
snapshot taken while engine goroutines are running may catch a mutation in one
half and not the other. Take one the way a restart scenario naturally would:
between polls, with nothing in flight.

**Risk — stale git worktree admin entries.** `git worktree add` runs with
`cmd.Dir = bareDir`, so git's admin entries live inside the copied directory
and hold *absolute* paths into throwaway checkouts under the **old** `baseDir`
— which `t.TempDir()` guarantees differs on every run. `Snapshot` runs
`git worktree prune` under `gitMu` before copying, which clears them.
`snapshot_test.go` asserts a git-derived answer (commits-behind, mergeable
state, and a real merge) recomputes correctly against the restored repository,
because that is what would actually fail if a stale entry survived.

### HTTP / GraphQL / REST wire behaviour — **Absent**

`simgh` sits at the `engine.GitHubClient` Go interface, not on the wire. Query
documents, mutation names, JSON field mappings, pagination, and status-code
handling are all invisible to it. This is a permanent, structural blind spot,
not a gap to be filled later — see [`../README.md`](../README.md).

### Webhooks — **Absent**

There is no webhook subsystem. `DeleteForwardingHooks` always succeeds for a
seeded repo because there is never anything to delete; a test cannot use it to
prove hooks were cleaned up. `boardcache`'s webhook delta functions are not
driven by this layer.

---

## Issues, PRs, and the board

### Shallow board reads return deep-phase fields — **Simplified**

`FetchProjectBoard` returns fully-populated `ProjectItem`s. Production's board
query is deliberately *shallow*: it fetches only what the engine needs to
pre-filter, and leaves `Body`, `URL`, `Author`, `Assignees`, `BlockedBy`, and
`Comments` empty until `FetchItemDetails` fills them in a second, deep phase
(`github/project.go`, the `itemNode` doc comment; pinned by
`github/fetch_board_test.go`). Labels *are* retained shallowly, for
`cleanupClosedIssueLocks`. The sim populates everything in one pass, and
`FetchItemDetails` is consequently closer to a refresh than a fill.

**Risk: medium — the highest-rated entry in this document, and the one most
likely to produce a confidently-green test.** The engine's admission logic
(`itemMayNeedWork`, `selectDeepFetchCandidates`) runs against the *shallow*
snapshot, so a scenario asserting that an item was admitted or skipped on the
strength of its body or comments would be reading a signal the engine does not
actually have at that point. The divergence is safe in the lax direction only:
the sim never withholds a field production would have supplied, so nothing
fails that would have passed.

A test that needs a deep-phase field should call `FetchItemDetails` before
asserting on it, even though the sim does not require it — that keeps the test
correct if this path is later narrowed to match production, rather than
silently vacuous. `TestAssigneesAreObservableFromBothPaths` does this.

Closing the gap means splitting `buildProjectItem` into shallow and deep
projections; it is left open here because it is a behavioural change to the
model rather than a documentation one, and belongs with the harness work that
first depends on the distinction (#1457).

### Comment edits bump the parent's updatedAt — **Modelled**

`UpdateComment` bumps the parent's `updatedAt`, as GitHub does when a comment is
edited — the issue's for an issue comment, the PR's for a PR or review-thread
comment. This is not incidental: the engine rewrites an existing stage comment
rather than posting a new one (`engine/comments.go`, `engine/dependencies.go`),
so an unbumped timestamp would hide a real edit from any read that watches
`updatedAt` to decide something changed. The PR side is observable too —
`buildProjectItem` folds a linked PR's `updatedAt` into the board item's, and
`ProbeProjectBoard` surfaces it as `LinkedPRUpdatedAt`.

Adding a *reaction* deliberately bumps nothing, matching GitHub, which does not
treat a reaction as an update to the parent.

### Assignees — **Modelled**

Stored per issue and surfaced on `ProjectItem.Assignees`. Settable from both
paths: `IssueSeed.Assignees` and `CreateIssue`'s `assignees` argument, the
latter matching production, which posts the field only when non-empty. This is
load-bearing rather than decorative — `engine/spawn.go` assigns every spawned
child issue to the configured user, so a child-spawn scenario asserts on a real
value. Assignee *permissions* (GitHub silently drops an assignee who lacks
repository access) are **absent**: the sim stores whatever it is given.

### Milestones — **Modelled (board reads only)** (#1967)

Stored per issue (`IssueSeed.Milestone`, `SeedIssueMilestone` to set/clear) and
surfaced on `ProjectItem.Milestone` with `MilestoneKnown` true for issue cards
(a null milestone is still "known"; PR cards stay unknown, matching the board
query, which selects `milestone` on `Issue` only). Fabrik never writes a
milestone, so there is no mutation path. **Absent:** the `milestoned` /
`demilestoned` webhooks (there is no webhook subsystem) and the cache refresh
that turns a changed board value into a changed store value
(`boardcache.CacheImpl.Reconcile`, which the sim bed never wires in) — both are
covered by `boardcache`'s own tests. The milestone *wire shape* (the GraphQL
field, absent vs null) is covered by `github`'s wire-contract tests, not here.

### PR-to-issue linkage — **Modelled**

`FindPRForIssue` and `FetchLinkedPR` match on the head branch `fabrik/issue-<N>`,
which is exactly how production discovers the link (a `pulls?head=owner:branch`
query). The `issueNumber` argument to `CreateDraftPR` is accepted and ignored for
linkage, as production ignores it.

Matching on a stored back-reference instead would be laxer than production, and
would let a test pass on linkage GitHub would never find.

When more than one PR shares the head branch, the **most recently created** one
wins. Production's query is `pulls?head=owner:branch&state=all&per_page=1`, and
that endpoint defaults to created-descending, so GitHub returns the newest. This
is not a hypothetical: Fabrik reuses `fabrik/issue-<N>`, so a PR closed without
merging leaves a stale record on the branch its successor reuses, and
`engine/prcreate.go` decides whether to open a PR on exactly this answer. The
board projection (`findPRByHeadLocked`) applies the same rule, so the two reads
can never report different linked PRs for one issue.

### Linkage and review data are base-branch-independent; production's aren't — **Simplified, surfaced by #1450's base:\<branch\> port**

`FindPRForIssue`/`FetchLinkedPR` (above) match on the head branch, and
`FetchPRReviews`/`FetchPRReviewRequests` key directly off the PR number —
neither path treats a PR's *base* branch specially. Production's real
GraphQL query populates `closingIssuesReferences`/
`closedByPullRequestsReferences` (and the review data nested inside them)
**only for PRs targeting the repo's default branch**; a PR opened against
any other base gets those fields back empty. This asymmetry is exactly the
defect class handarbeit/fabrik#1046 was filed against, and #1047/#1050
shipped the fixes (issue<->PR linkage verification via
`verifyAndHealLinkageByBody`, and a base-independent review-gate data feed).

Because the model resolves both linkage and review data the same way
regardless of base branch, that GraphQL asymmetry cannot be reproduced here:
every base branch behaves identically to every other. `tests/sim`'s port of
`TestBaseBranchPipeline` (`tests/sim/basebranch_test.go`) can therefore prove
the *mechanism* — a `base:<branch>` PR is correctly targeted, the pipeline
does not falsely pause at Implement, and the review gate clears off a real
review — but it is not regression coverage for the #1046/#1047/#1050 defect
itself. `tests/e2e/basebranch_test.go` remains the only coverage of that,
and per ADR-1449/R3 stays live for exactly this reason.

### A closed, unmerged PR is not a closing reference — **Modelled, opt-in** (#2080)

GitHub's `closedByPullRequestsReferences` omits a closed PR unless the query
passes `includeClosedPrs`, and neither the board probe nor the deep fetch does.
So an issue whose only PR was closed unmerged reads as "no linked PR" on the
board, while the REST lookup by head branch (`FetchLinkedPR`/`FindPRForIssue`)
still finds it. That disagreement is what drove the probe linkage-drift loop
(ADR 2080). `simgh.WithClosedPRsOmittedFromBoard()` reproduces it: board reads
(`ProbeProjectBoard`, `FetchItemDetails`, `FetchProjectBoard`) leave a closed
unmerged PR out of the linked-PR fields; merged PRs stay. **Off by default** so
the existing scenarios keep their board reads; `sim.EnvOptions.BoardCache` turns
it on together with a real `boardcache.CacheImpl`. Sibling gaps not modelled:
the same omission for merged PRs on a non-default base (see the
base-independent entry above).

### Issue and PR numbers share one sequence — **Modelled**

GitHub allocates issue and pull-request numbers from a single per-repo counter,
so `#7` is either an issue or a PR and never both. The model uses one shared
sequence, and seeding an explicit number that the other kind already holds is a
seeding error.

This is load-bearing rather than cosmetic. GitHub's issue-comment endpoint is
itself shared between issues and PRs — which is why `AddComment` resolves a
number against both collections — so two independent sequences would let issue
`#1` and PR `#1` coexist and silently route a PR comment onto the same-numbered
issue. The engine posts stage output that way (`engine/pr.go`,
`engine/comments.go`), so the output would vanish from the PR while a test still
observed "a comment was posted" and passed.

### `FetchLinkedPR` omits `mergeable_state` — **Modelled, deliberately**

`FetchLinkedPR` returns `MergeableState: ""` and no mergeable flag, because
production reaches it through the pulls *list* endpoint, which omits the field.
Returning a computed value would let a test pass on a signal production never
receives.

**Simplified:** the list endpoint's `merged` field is also unreliable on real
GitHub — it reports `merged: false` for several seconds after a merge, which is
why `FetchPRMerged` exists as a separate single-PR call. The sim reports `merged`
truthfully from `FetchLinkedPR`. A regression that depends on that lag would not
be caught here.

### `FetchPRDetails` reports `mergeable_state`; `FetchLinkedPR` does not — **Modelled**

`FetchPRDetails` reads the *single-PR* endpoint, which does return
`mergeable_state`, so it reports the same derivation `FetchPRMergeableState`
does — recompute window included: a read here drains one, because on real GitHub
this is exactly the read that would.

It leaves `HeadRefName`, `BaseRef`, `Author`, and `Labels` zero, because
production's implementation does not parse them from that endpoint. `FetchLinkedPR`
is *not* consistent with that stance — it populates those fields even though the
list endpoint omits them. That inconsistency is known and deliberately left for
the harness follow-on (#1457), which may need them; nothing in the engine reads
them off a `FetchLinkedPR` result today.

### Closing keywords — **Simplified**

`FetchPRClosingIssues` scans the PR body with a regex covering
`close/closes/closed`, `fix/fixes/fixed`, `resolve/resolves/resolved` followed by
`#N`, plus the issue number passed to `CreateDraftPR`. Cross-repo references
(`owner/repo#N`) and full issue URLs are **not** matched, and GitHub's full
closing-keyword grammar is not reproduced.

### Merge auto-close — **Modelled**

Merging a PR closes the issues it references with a closing keyword, but **only**
when the merge lands on the repo's default branch — mirroring GitHub, and
mirroring why Fabrik must close issues itself on a non-default base (ADR-1096).

### Issue state casing — **Modelled**

The model stores GraphQL's uppercase enum (`OPEN`/`CLOSED`) and `FetchIssue`
converts to REST's lowercase (`open`/`closed`), matching the shapes production
reads from each API.

### Project identity — **Modelled**

Projects are keyed by `(owner, number)`, because Projects v2 is owner-scoped, not
repo-scoped. The `repo` argument on a board fetch is a query input, not part of
the project's identity.

### Archiving and re-adding a card — **Modelled**

`ArchiveProjectItem` sets a flag; archived cards are filtered out of every board
read (`liveItemRefs`, `ProbeProjectBoard`, the status batch) while the
underlying issue is untouched.

Re-adding a card that is already on the board **revives** it: un-archived, with
both the card's and the project's updated-at bumped. Both entry points route
through one helper (`reviveCardLocked`), because they had drifted into doing
complementary halves of it — seeding reset status and the timestamps but left
the card archived, so moving an archived card to a new column left it invisible
to every board read with no error; the runtime API cleared the flag but bumped
neither timestamp, so a card reappearing did not advance
`FetchProjectUpdatedAt`, which the engine's poll reads to notice the board
changed. The two differ in exactly one respect, deliberately:
`SeedProjectItem` moves the card to the named column, while
`AddProjectV2ItemById` leaves status alone, since re-adding a card already on a
board does not move it between columns.

**Re-adding a card that is already live is a true no-op** — neither timestamp
moves. `FetchProjectUpdatedAt` gates whether the engine's idle poll looks at the
board at all, so bumping here would be a wake signal real GitHub does not
produce, and one a scenario cannot tell from a real change. The seeding path
treats a *column move* as a change (it moves the card; the runtime API does
not), so it bumps for that and not for a re-seed into the same column. Same
convention as `AddLabelToIssue` and `AddReviewRequest`.

**Risk:** low, but note this is the sim's own choice rather than a behaviour
derived from a recorded real response — GitHub's `addProjectV2ItemById` against
an already-archived item has not been captured here. A scenario that turns on
whether re-adding un-archives should verify the real response first.

### Board projections read card state live — **Modelled**

A board read snapshots its cards under one lock acquisition and builds each
projection under later ones, so the snapshot is a set of *identities*, not a set
of *values*. `buildProjectItem` re-reads the card's own Status, kind, and
updated-at from the model at projection time, and drops a card that has been
archived or removed since the snapshot. Projecting from the snapshot instead
would report a stale column, or return an archived card on a board fetch, in
precisely the situation this package exists to make trustworthy — and would
contradict both the "never cached" guarantee at the top of `board.go` and R1.

`ProbeProjectBoard` does the same, and it matters more there: the probe is what
the engine's idle poll consults to decide whether anything changed, so a stale
column is a poll that does not notice work it should, and an archived card left
in the probe output is work the poll invents.

### Archived cards: board reads hide them, a direct ID read does not — **Simplified, unverified**

The two are deliberately asymmetric, and the asymmetry follows production's two
query shapes rather than an internal style rule:

- `FetchProjectBoard`, `ProbeProjectBoard`, `FetchProjectItem`,
  `LookupIssueProjectItem`, and `FetchProjectItemStatusBatch` all skip archived
  cards.
- `FetchProjectItemStatus` returns an archived card's last-known Status rather
  than reporting it absent. Production issues this as a direct
  `node(id:) { fieldValueByName }` query (`github/project.go:1299`), and an
  archived `ProjectV2Item` is still a node with a field value, so answering is
  the closer match.

**Unverified, in both directions.** Neither behaviour is derived from a recorded
real response. The batch side is the weaker claim of the two: production reads
it as `items(first:100)` on the project (`github/project.go:1339`) with no
archived filter, so real GitHub may well include archived items there — in which
case the sim's skip is the divergence, not the single-item read. **Risk:** low
for the single read (a scenario that has archived a card is not usually asking
for its column), higher for the batch if a scenario ever depends on an archived
card being *absent* from it. Capture a real response before relying on either.

### PR cards on a board — **Absent**

A project board can hold pull-request cards as well as issue cards, but the
model's board projections (`buildProjectItem`, `ProbeProjectBoard`) resolve a
card's content as an issue. A PR card would therefore read back as nothing —
silently omitted from every board fetch, with no error.

**Both** entry points refuse a PR card rather than accepting one and dropping it
later: `SeedProjectItem` rejects `isPR: true`, and `AddProjectV2ItemById` rejects
a `pr:` content node ID. The seeding and runtime APIs deliberately agree here —
a loud failure on one path and a silent no-op on the other would be worse than
either alone, because a scenario would conclude the card exists.

A scenario that needs the engine's PR-card handling (which `itemMayNeedWork`
skips) cannot be written on this layer.

**A card must point at an issue that exists.** The same reasoning applies to the
card's target, not just its kind: `buildProjectItem` resolves content through the
repo's issues and returns nil when it finds nothing, so a card seeded for a
mistyped or not-yet-seeded number was recorded and then omitted from every board
read, with no error. `SeedProjectItem` now requires the repo to be seeded and the
issue to exist, matching what `AddProjectV2ItemById` already enforced on the
runtime path and what `SeedBlockedBy`/`AddBlockedByIssue` enforce for dependency
targets. Seed the issue before the card.

### Dependency links — **Modelled, with existence enforced**

`AddBlockedByIssue` and `SeedBlockedBy` both require the blocker to resolve to a
seeded issue in a seeded repo, and refuse otherwise. This is stricter than a
fake strictly needs to be, and deliberately so: `resolveDependenciesLocked`
reports any blocker it cannot resolve as `State: "OPEN"`, so a dangling blocker
would leave the dependent issue reading as permanently blocked with no
diagnostic anywhere — a wrong ID accepted silently, which is the bug class this
layer exists to catch. Cross-repo blockers are supported; the blocker's live
state is resolved on every read, so closing it unblocks the dependent issue.

**Absent:** being blocked *by a PR*, and GitHub's permission rules for creating
a dependency across repos.

### Dependency cycles — **Self-block refused, longer cycles absent**

`AddBlockedByIssue` and `SeedBlockedBy` both refuse an issue blocked by itself,
as GitHub does: a self-block is unsatisfiable by construction, so the engine's
dependency gate would hold the issue forever with nothing to diagnose.

**Absent:** longer cycles (A blocks B blocks A) are *not* detected — that needs a
graph traversal the model does not perform, and GitHub does reject them.
**Risk:** low. A scenario that builds a cycle gets a permanently blocked pair
rather than a refusal, which is visible as a stuck scenario rather than a green
one; but do not use this layer to test cycle *rejection*.

### `RemoveBlockedByIssue` — **Modelled (#2385), no `updatedAt` bump**

`RemoveBlockedByIssue` is the interface counterpart of `AddBlockedByIssue` used by
`fabrik_set_blocked_by`. It requires both node IDs to resolve to seeded issues,
removes the edge, and does **not** bump the dependent's `updatedAt` — the same
#977 rule as `SeedRemoveBlockedBy` below, so the cache stays right only through
the engine's own write-through. Removing an absent edge is a silent no-op: real
GitHub's behaviour there is unconfirmed, the engine never relies on it
(it detects an absent edge from its cached edges and writes nothing), and the
model takes the lenient reading. `FetchProjectItem`'s non-board fallback now
returns a PR number as `IsPR: true` with a `pr:owner/repo#N` node ID, mirroring
the REST `pull_request` key.

### `SeedRemoveBlockedBy` — **Fixture-only, simulates an out-of-band removal**

Unlike every other Seed\* method that mirrors a real `GitHubClient` mutation
(`SeedBlockedBy` mirrors `AddBlockedByIssue`), `SeedRemoveBlockedBy` has no
counterpart on the interface at all: production only ever *adds* a blockedBy
edge (`AddBlockedByIssue`, called from `spawnChildren` at spawn time); nothing
in `engine/` ever removes one. `SeedRemoveBlockedBy` exists to model a human
deleting the dependency link directly (GitHub UI, or the REST dependencies
API) — the only way that edge disappears in practice.

It deliberately does **not** bump the dependent issue's `updatedAt`, matching
`#977`: real GitHub's REST dependencies API doesn't bump it either, so a
scenario driving gap 1's companion case (the empty-`blockedBy`-list observer
guard, ADR-1419, `engine/observers.go:299`) needs that exact staleness — the
removal must be invisible to the probe-driven cache refresh until
`checkDependencies`'s own cooldown-gated live re-read picks it up. See
`tests/sim/dependency_unblock_test.go`.

### Check run IDs — **Modelled, unique across the sim**

GitHub's check run IDs are unique and monotonically increasing, and production
depends on the ordering: `latestCheckRunsByName` (`github/checkruns.go`) reduces
same-named runs to the one with the highest ID, treating it as the most recent
rerun, and keeps whichever it saw first on a tie. The sim therefore reserves an
explicitly seeded ID against later auto-assignment — the same rule
`reserveNumber` applies to the shared issue-and-PR sequence — and refuses a
duplicate outright. Without the reservation, seeding one run as `ID: 5000` (the
auto-assign counter's starting value) and the next with `ID: 0` produced two
runs sharing an ID, and a "check failed, then the rerun passed" scenario would
be classified off the *failed* run with nothing to indicate why.

**Simplified:** IDs are assigned from a single counter per `Sim` rather than
globally across a GitHub instance, and nothing ties them to creation time.

### `SeedPR{Merged: true}` performs the real merge — **Modelled**

**Decision:** model it, not merely flag it. A directly-seeded merged PR now
writes the same real merge commit onto the base branch `MergePR` would (via
the same `tryMerge` helper), and runs the same closing-keyword auto-close loop
— including its default-branch restriction (ADR-1096) — so a seeded "already
landed" PR is not a different world from one merged at runtime.

Seeding stays authoritative about *state*, not about git history it cannot
represent: `Merged: true` against branches that genuinely conflict, or where
the head is already fully contained in the base (nothing left to merge), is
refused via the sticky error rather than silently recorded — GitHub could
never have produced that PR as merged either. This mirrors the existing
"Seeded PRs and issues must be shapes GitHub can produce" precedent below.

A refused merge leaves no trace at all, including in the shared issue/PR
number sequence: `reserveNumber` runs only once the merge has actually
succeeded, not before the attempt. Reserving an explicit number earlier and
then refusing the merge would have burned that number from `nextNumber`'s
free-above invariant for a PR that was never created — unlike every other
validation failure in `SeedPR`, which fails before the sequence moves at all,
and unlike real GitHub, where a failed create never consumes a number either.
The same holds for an auto-assigned number (`Number` left at `0`): `SeedPR`
peeks the candidate off `nextNumber` rather than allocating it, so a
subsequent validation failure (an invalid state, or `Merged` combined with
`Draft` or an open state) or a refused merge never advances the sequence
either — a review finding on #1498 caught this asymmetry between the two
paths after the explicit-number fix above had already landed.

Peeking rather than allocating opened a second, narrower gap a follow-up
review finding caught: the peeked candidate is not actually reserved
(`nextNumber` advanced) until the merge succeeds and `mu` is re-acquired, and
during that window every other numbering path — `CreateIssue`, `CreatePR`,
and `SeedIssue`, each otherwise atomic under `mu` alone with no release in
the middle — could commit the exact same number, silently violating the
shared issue-and-PR number space (`numberTaken`, node IDs, `AddComment`'s
shared REST endpoint). `numberMu` (renamed and widened from the
explicit-number fix's original `seedPRMu`) now serialises all four paths
against each other for the full span from "the candidate is decided" to "the
record naming it is published," not just `SeedPR` against itself.

A subsequent review finding caught that `numberMu` had been placed on `Sim`
rather than `repoState`: the invariant it protects (`nextNumber`,
`numberTaken`) is entirely per-repo, so a `Sim`-wide lock serialised
numbering operations — and, transitively, the real git subprocesses
`CreatePR`'s branch check and `SeedPR`'s merge run while holding it — against
every unrelated repo in the same `Sim`, not just the one whose number
sequence was actually at risk. It now lives on `repoState`, alongside
`gitMu`, scoped the same way for the same reason.

The same review round also caught that only `SeedIssue`'s specific lock
acquisition was independently pinned; `CreateIssue`'s and `CreatePR`'s (the
two paths the engine itself calls, not just test scenarios) were claimed but
unverified — a regression dropping either would have passed the full suite
and the mutation sweep silently.
`TestConcurrentCreateIssueAndCreatePRDoNotClobberNumbers` closes that gap for
`CreateIssue`, whose in-memory-only critical section races a `SeedPR` merge's
release window the same way `SeedIssue`'s does. `CreatePR` is exercised
concurrently in the same test (proving it does not corrupt state under load)
but is not independently pinned by its own mutation: its own critical section
is gated behind the same per-repo `gitMu` a `SeedPR` merge holds for the
entire exploitable window, and structurally always loses the race to
`SeedPR`'s reserve-and-publish step, which requests `mu` the instant it
releases `gitMu` with no intervening work — manual testing against a
deliberately reverted lock, scaled up to 40 hammer goroutines and 30
concurrent merges, produced zero catches. Registering a mutation that cannot
reliably turn red would add flakiness to the sweep rather than real coverage;
`CreatePR`'s correctness instead rests on code symmetry with `CreateIssue`
and `SeedIssue`, which share the identical "look up the repo, then
`r.numberMu.Lock()` before touching `nextNumber`" shape.

**Risk:** low. `TestSeedPRMergedTruePerformsRealMerge` pins the merge commit
and the auto-close together; `TestSeedPRMergedTrueRefusesConflict` pins the
refusal; `TestSeedPRRefusedMergeDoesNotBurnTheNumber` and
`TestSeedPRAutoAssignRefusedShapeDoesNotBurnTheNumber` pin that a refused
explicit-number merge and a validation-refused auto-assigned seed both leave
`nextNumber` untouched; `TestConcurrentSeedIssueAndSeedPRDoNotClobberNumbers`
pins that a concurrent auto-assigning `SeedIssue` and `SeedPR{Merged: true}`
never land on the same number;
`TestConcurrentCreateIssueAndCreatePRDoNotClobberNumbers` pins the same
invariant for `CreateIssue` and `CreatePR`. Fixed in #1498 — this was
previously the one seeding shape whose *consequences* went unmodelled (medium
risk), which made a merge-train scenario's "this member already landed" seed
assert against unmerged git history and open issues that `assembleTrialBranch`
(pure real git) would then faithfully build on top of, passing for the wrong
reason.

### Seeded PRs and issues must be shapes GitHub can produce — **Modelled**

`SeedPR` refuses a merged draft, a PR that is merged *and* open (a merged PR is
always closed; `Merged` with the state unspecified resolves to closed), and a PR
whose head is its base — GitHub answers the last with "No commits between …",
and the shape is degenerate here too, collapsing the trial merge to the
nothing-to-merge path. `createPR` refuses head-equals-base on the runtime path
for the same reason.

Both also check the state string against GitHub's own enum (`OPEN`/`CLOSED` for
issues, `open`/`closed` for PRs) rather than merely for emptiness: every
downstream read compares it exactly, so `"closed"` on an issue would be stored
verbatim and then never match, silently leaving it classified open.

`SeedIssue` and `SeedPR` both refuse a negative explicit number — `reserveNumber`
is a no-op below `nextNumber`, so one would otherwise be accepted silently and
embedded in node IDs and every projection.

The point is not tidiness: a scenario built on a state production can never
deliver exercises engine logic against an input it will never see, and passes.
That is the "confidently green for the wrong reason" failure this whole document
exists to prevent, arriving through the seed API rather than through the model.

### Seeding is single-threaded, except `SeedRepo` — **Modelled**

The `Seed*` builder chain is designed to be driven by one goroutine during
setup, and most of it is safe only because `Sim.mu` guards each individual call.
`SeedRepo` is the exception that needed real work: it is the one seeding call
that runs git *before* publishing its state, so a check-then-publish under `mu`
alone let concurrent callers for one key both clear the check, race inside
`initBare` against a single directory with no `gitMu` yet in existence, and then
clobber each other's `repoState` — replacing a live `gitMu` while earlier
callers still held the old one, which silently voids the per-repo git
serialisation everything else depends on. It now takes its own creation lock for
the whole sequence, so concurrent callers for one key get a clean "already
seeded" refusal and never reach git.

**Not a licence to seed concurrently.** This makes `SeedRepo` safe; it does not
make the rest of the builder chain a concurrent API. Seed on one goroutine.

### `SeedBranch` creates, it does not repoint — **Modelled**

`SeedBranch` refuses a branch that already exists, matching GitHub's create-ref
endpoint (422 *"Reference already exists"*). The refusal matters more here than
the API parity: the `update-ref` underneath would happily move the branch, so
`SeedBranch` after a `SeedCommit` on the same branch discarded the seeded
commits and still reported success — a scenario author would only notice by
wondering where their commits went. Growing an existing branch is `SeedCommit`'s
job, and `commitFiles` already forks-or-appends deliberately.

**Absent:** there is no seeding equivalent of a force-push — no way to move an
existing branch to a different tip. Nothing in the engine's surface needs one;
add it as an explicit, differently-named call rather than by relaxing this
refusal.

### Repo directory sandboxing — **Modelled**

`owner` and `repo` are validated as single path-safe names, because `repoDir`
joins them straight into a directory under `baseDir`. Without that check,
`SeedRepo("../evil/pwned")` split into owner `../evil` and created the bare repo
as a *sibling* of the `t.TempDir()` this package promises to keep everything
inside — outside the sandbox and outside the test framework's cleanup. Real
GitHub owner and repo names cannot contain a separator either, so nothing valid
is rejected.

Owner and repo are also kept as **separate path segments** rather than joined
with a separator. Joining is not collision-free — `acme-widgets/foo` and
`acme/widgets-foo` flatten to the same name — and since the already-seeded check
is keyed on the full `owner/repo` string, both would be accepted and would
produce two `repoState` values, each with its own `gitMu`, over one physical
repository. That silently voids the per-repo git serialisation the whole locking
design rests on, and lets commits from one logical repo land in the other.

The same rule is enforced on the other door into the sandbox: the keys of a
`SeedCommit` files map, which `commitFiles` joins onto the throwaway worktree
path. A key like `../../outside.txt` wrote *above* the worktree, and did so
without a trace — git only tracks what is inside the worktree, so the write
never appeared in the commit and the seed reported success. Repository paths
legitimately contain separators (`docs/USER_GUIDE.md`), so this is a different
check from the owner/repo one: the *cleaned* path must stay at or below the repo
root, and absolute paths are refused rather than silently relocated by
`filepath.Join`'s cleaning. Validation runs before any git work, so a bad key
refuses the whole commit and leaves the branch tip untouched rather than writing
the map's other files first.

Throwaway worktrees are the third door, and are handled by placement rather
than validation: `withWorktree` creates them under `baseDir`, not the OS temp
dir. Its deferred cleanup removes them on every ordinary path, but a process
killed mid-merge (OOM, SIGKILL, a CI timeout) never runs deferred code, and an
orphan under the OS temp dir would outlive both this sandbox and
`t.TempDir()`'s cleanup. Keeping it inside `baseDir` makes the test framework
the backstop.

**Risk (all three): low.** Seed data is authored by test writers, not
attacker-controlled input, so this is a sandbox-hygiene guarantee — everything
this package creates stays inside the `baseDir` you gave it — rather than a
security boundary. Do not treat `simgh` as safe against hostile input.

### `withWorktree` prunes on every exit path, including a failed `add` — **Modelled**

`git worktree add --detach` can register its administrative entry under
`<bare>/worktrees/<name>` and *then* fail — disk pressure, a stale lock from a
killed prior run. Every ordinary exit path already ran an unconditional
`worktree prune` in the deferred cleanup for exactly this reason (the worktree
*removal* can legitimately fail if `fn` left the tree conflicted, and a stale
administrative entry left behind would trip a later operation on the same bare
repo); the failed-`add` path was the one exception, removing only the physical
temp dir and returning early before that defer was even registered. A stale
entry surviving there is plausible cross-test contamination, and hardest to
diagnose in exactly the fault-injection scenarios #1451 exists to run.

**Decision:** close it, not merely document it — this is now the same
unconditional prune every other exit path already gets, plus a genuine
`os.RemoveAll` error is now wrapped into the returned error instead of
discarded. `TestWithWorktreePrunesAfterFailedAdd` pins it, reproducing
"registered, then failed" deterministically with a `post-checkout` hook that
exits non-zero after the checkout itself has already succeeded (rather than
relying on genuine disk pressure, which non-vacuity mutation testing cannot
provoke on demand).

**Risk:** low. Fixed in #1498.

### `ownerType` — **Simplified**

`FetchProjectBoard` accepts `ownerType` and echoes it back but does not use it.
Production uses it to choose between the `organization` and `user` GraphQL
roots, and falls back from one to the other when it is empty. The sim resolves
the project by owner regardless, so that fallback path is not exercised.

### Node IDs — **Simplified**

Node IDs are readable synthesised strings (`issue:owner/repo#42`,
`project:acme:2`) rather than opaque base64 blobs. Production never parses a node
ID it receives — it only round-trips them — so this is an implementation
convenience with no behavioural consequence. Do not write a test that depends on
the format.

### Label vocabulary — **Simplified**

`SeedLabels` records which labels exist in the repo, but `AddLabelToIssue` does
**not** enforce the vocabulary: applying a label that was never created
succeeds. Real GitHub creates the label implicitly in some paths and errors in
others. The engine's own `ensureLabel` behaviour is therefore not exercised.

### Removing an absent label errors — **Modelled**

`RemoveLabelFromIssue` returns a wrapped `gh.ErrNotFound` when the label was not
applied, because GitHub answers the DELETE with a 404 and production propagates
it. Roughly a dozen engine call sites branch on `errors.Is(err, gh.ErrNotFound)`
from this exact call; returning nil would make every one of them unreachable in
a sim-backed test. That the engine *tolerates* the error is not a reason to hide
it — tolerating it is the behaviour under test.

### Label applied-at — **Modelled**

`FetchLabelAppliedAt` returns the instant the label was applied, from the
injected clock. Re-applying an already-present label does **not** refresh it,
matching GitHub (which emits no new `labeled` event for a label already there).
This is load-bearing: the review-gate timeout and bot re-prompt ladder
(`engine/reviews.go`), the CI settle scan (`engine/ci_settle.go`), and the
Done-archive scan (`engine/archive_done_settle.go`) all anchor deadlines on it.

An absent label returns the zero time rather than an error, mirroring
production's "no such event found".

### Label events — **Modelled**

`LabelEvents`/`LastLabelEventSeq` expose an ordered per-issue log of label
*state changes*: `AddLabelToIssue` records a `labeled` event only when the label
was absent, `RemoveLabelFromIssue` an `unlabeled` event only when it was
present. A no-op re-add records nothing, as GitHub's issue-events log emits no
event for it — which is what the mutation log cannot say, since it records the
no-op add as a successful call. A scenario can therefore prove a label really
left and came back. `Seq` is 1-based and per issue; order is exact because the
writes happen under the model's lock. Each event carries `At`, the injected
clock's reading at the mutation (the same single read that stamps applied-at and
updated-at); there is **no actor**, and labels passed to `SeedIssue` produce no
events (they model pre-existing state).

`FetchLabelRemovedAt` (#2059) answers "when was this label last removed" from
that log — the newest `unlabeled` event's `At`, zero when none — mirroring
production's live `unlabeled` events read. It is what the CI settle scan's
`CIBackstopTimeout` backstop uses to find an item's most recent resume (the
removal of `fabrik:paused`). Because `RemoveLabelFromIssue` deletes the
applied-at entry, the log is the only place the removal time survives.

### Re-adding a present label bumps `updatedAt` — **Modelled** (#2530)

`AddLabelToIssue` on a label the issue already carries records no label event
and leaves applied-at alone, but it **does** advance the issue's `updatedAt` and
its write stamp (the `Date` header analogue). Real GitHub behaves this way
(verified live: a 6 s `updated_at` move with no timeline event). Without it the
sim could not reproduce the redundant completion-label re-add of the CI gate
and the light-reconcile drift it caused.

### `FetchItemDetails` leaves the caller's `UpdatedAt` and freshness evidence alone — **Modelled** (#2573)

The real deep fetch (`github.Client.FetchItemDetails`) fills title, body, labels,
comments, blocked-by and linked-PR fields on the caller's item but never reads or
rewrites its `UpdatedAt`, `IssueLayerUpdatedAt`, `LinkedPRUpdatedAt` or comment
total: those come from the board and probe queries. The sim used to replace the
whole item (`*item = *full`), so a board copy the cache had served with `UpdatedAt`
raised to a webhook receipt time came back with GitHub's value, and the receipt
time never reached the Store through the deep-fetch apply. `FetchItemDetails` now
keeps the caller's non-zero values (a bare item, as built from a
`projects_v2_item.created` webhook, is still filled from the card). Without it the
sim could not reproduce the awaiting-CI light-reconcile drift loop.

### A label write that returns success but does not stick — **Modelled** (#2551)

`Sim.DropLabelWrite(kind, label, times)` makes the next `times` calls of
`AddLabelToIssue` (`LabelEventLabeled`) or `RemoveLabelFromIssue`
(`LabelEventUnlabeled`) for `label` return success while changing nothing: the
issue's labels, applied-at, event log and `updatedAt` are untouched. The
Instrumented layer still records the call, so a scenario sees that the engine
wrote and that GitHub did not keep it. Every other fault in this package is an
error return; this is the only way to express a *lost write*, as opposed to a
failed one. It models the mechanism at the sim's own label state, not at the
engine's cache, so the engine's write-through still reports success and the
cache and the sim disagree until a read corrects it. The stale-*read* shape (the
write stuck, a listing lags) is not modelled here: the sim has no stale-listing
fault, and that case is covered by an engine-package test that feeds the Store a
lagging listing directly. Whether GitHub produces lost label writes at all is the
subject of ADR 2551 and is not something this sim can show. `nonvacuity.sh` is
not extended: the fault is exercised by the engine twins, which have their own
neutralised run.

### Probe linked-PR scalars (#2122)

`ProbeProjectBoard` carries `BoardProbeItem.LinkedPRFacts` (state, draft,
merged) for the linked PR, as the real probe query's `state isDraft merged`
selection does. **Mergeability is always reported as UNKNOWN** (`Mergeable` nil,
`MergeableState` empty): GitHub computes `mergeable`/`mergeStateStatus` lazily and
answers UNKNOWN on a cold read, and the sim does not run a merge simulation per
probed PR per poll. A scenario that needs a mergeable fact reads it through
`FetchPRMergeableFields`/`FetchPRDetails`, which the engine's REST fallback also
uses. The probe is therefore not a source of mergeability in the sim.

### `FetchItemDetails` keeps the caller's Status; `BeforeCall` lands a change mid-poll — **Modelled** (#2344)

The real deep fetch never reads the Status field, so the caller's (listing)
value survives it. The sim's `FetchItemDetails` projects the whole card, but now
restores the Status the caller passed in (when it passed one) and sets
`ProjectItem.DeepFetchLive`, as the real client does for a live read. Without
that the sim would silently refresh Status through the deep fetch and no scenario
could show the poll-start snapshot going stale.

`FaultTable.BeforeCall(method, fn)` runs `fn` on every call to `method` before
the call reaches the model and before any fault rule is consulted, with no simgh
lock held. It is how a scenario makes a change land at an exact point in the
engine's sequence (for example between a poll's snapshot and the deep-fetch
apply); a fail-only injector cannot express that. Hooks are scenario closures and
are not part of a snapshot/restore. `nonvacuity.sh` neutralises it.

---

## Time

### Clock — **Modelled**

Every time-bearing value the model produces reads from the `Clock` injected at
construction: label applied-at, comment `CreatedAt`, `FetchProjectUpdatedAt`, and
`RateLimitStats`. `time.Now` is never called outside the default clock. A test
can therefore drive the engine's time-anchored gates without wall-clock waiting.

### One mutation, one clock read — **Modelled**

A mutation that stamps several fields reads the clock **once** and writes that
one value everywhere: a status move stamps the card and its project alike, a
label application stamps applied-at and the issue's updated-at alike, a comment
stamps its created-at and its parent alike, and a merge stamps the PR and every
issue it auto-closes alike. GitHub reports each of these as one event, and the
engine reads exactly these pairs against each other — `FetchProjectUpdatedAt`
gates whether a poll looks at the board at all, and `FetchLabelAppliedAt` is the
timing anchor for the review gate, the CI settle scan, and the Done-archive
scan.

This is easy to regress and hard to see: under a fixed clock every ordering
produces equal timestamps, so a per-field clock read looks correct in every test
that uses `fakeClock`. It is *not* correct under the default `realClock`, which
advances between reads. `TestOneMutationStampsOneTimestamp` therefore runs on a
deliberately advancing clock.

### Ordering and timestamps of concurrent writes — **Simplified**

Two writes made in the same clock instant are indistinguishable by timestamp.
The model preserves insertion order for comments and board items, but a scenario
that depends on distinguishable timestamps must advance the clock between
writes.

---

## Concurrency

### Model state — **Modelled**

All in-memory state is guarded by a single mutex; the package is `-race` clean
under concurrent access from multiple goroutines, which is what the engine's
worker dispatch produces.

### Git — **Modelled**

Git subprocess calls are serialised per repository. This is genuinely necessary,
not defensive: `MergePR` performs a read-modify-write on the base ref (check it
out, merge onto it, move the ref), so two interleaved merges onto one base both
fork from the same tip and the first is silently lost — with every call still
returning nil. `TestConcurrentMergesOntoOneBase` pins this.

Read-only trial merges are independently safe, since each runs in its own
throwaway worktree and moves no ref.

**Simplified:** serialisation is per repository, so cross-repo operations run
concurrently. That matches the isolation real repositories have.

---

## Verifying this document

Two mechanisms keep it from drifting into fiction:

1. **The interface assertion.** `var _ engine.GitHubClient = (*Sim)(nil)` breaks
   the build the moment `engine.GitHubClient` grows a method. A new method must
   get a real implementation and, if it diverges, an entry here.

2. **The non-vacuity sweep.** `bash tests/sim/simgh/nonvacuity.sh` neutralises
   each modelled behaviour in turn and asserts the suite goes red. A behaviour
   claimed as **Modelled** above that survives its mutation is a claim this
   package cannot back up. The sweep currently catches all 146 mutations, and
   fails on any mutation that never applied — an unrun mutation proves nothing.

   The instrumentation layer's own mutations are in there too, and one of them
   is the case this kind of code fails at most characteristically: **an
   injector that silently succeeds**. A fault-injection test that passes
   because nothing failed asserts something about a call that was never made.

Neither mechanism can tell you whether a **Modelled** entry matches *real
GitHub* — only that the model does what this document says. For anything subtle
and load-bearing, prefer deriving the behaviour from a recorded real response
over reasoning about it.

### `FaultTable.BeforeNthCall` — a push between two engine calls (#2342)

`BeforeNthCall(method, n, fn)` runs `fn` on the calling goroutine immediately before
the n-th call to `method` (counted from the table's creation, like `FailOnCall`)
reaches the model, with the table's mutex released so `fn` may call the Sim. It
is how a scenario commits to a PR branch between the gates clearing and the
engine's merge request; a scenario that could only push between polls would pass
against unpinned code, because the next poll's gates would read the new head.
Hooks are not carried through Sim snapshots (they close over live test state).

### Blanket faults and the result observer — forge-unreachable scenarios (#2393)

`FaultTable.FailAllWrites(err)` fails every call the instrumented layer flags as a
mutation, and `FailAll(err)` fails every intercepted call; both sit ahead of the
per-method rules and last until `ClearBlanket()`. They model "GitHub is
unreachable" at the `engine.GitHubClient` boundary, which is where the sim bypasses
`github.Client`'s HTTP layer entirely. `SetResultObserver(fn)` is told the outcome of
every intercepted call (the injected error, or nil for one let through) — the sim's
stand-in for the production client's HTTP result observer. Both feed the engine's
forge-unreachable hold tracker through the one shared classifier
(`github.IsTransportError`), so the sim exercises the tracker, the gates and the
classifier; the HTTP observer itself is covered by an `httptest` test in `github`.

**Modelled since #2550:** a call that fails *after* reaching the forge (the write landed
but the client saw an error) is `FaultTable.ApplyThenFailWhen(method, match, times, err)`:
the instrumented helpers run the underlying call, discard its result and return `err`
(the result observer and the caller both see the plain error; the mutation log records the
write as applied, `Injected` false). Every other rule still fails *before* the call and never
reaches the model. Blanket faults and the observer are not carried through Sim snapshots. `ghfault.DeadlineExceeded()`
builds the #2388 error as a real `*url.Error` wrapping `context.DeadlineExceeded`
(not a string), because the transient classifiers match by substring and that error
matches none of them.

### Commit-status writes (#2471)

`CreateCommitStatus` stores the status per SHA and keeps only the latest per context, like
the combined-status endpoint. It models no permission: the `statuses: write` grant (and a PAT's
`repo` scope) is not represented, so the refusal a missing grant produces is injected with
`FaultTable.FailAlways("CreateCommitStatus", err)` (`ghfault.Forbidden`-shaped). Real GitHub
also delivers a `status` webhook for each write; the sim has no transport layer. Whether a
pending `fabrik/review` context blocks a PR's `mergeable_state` is decided by the sim only
through required contexts (`SeedRequiredContexts`), as for any other status.

## API usage accounting is not modelled (#2664)

The daemon's per-endpoint request accounting (`github.UsageRecorder`, the `api_usage` block of
`fabrik_health`, ADR 2664) lives in `github.Client`'s HTTP funnels. `simgh` implements
`engine.GitHubClient` directly and never goes through them, so a sim scenario sees no route
templates, operation names or GraphQL cost, and `fabrik_health` carries no `api_usage`. Poll and
wake counters are engine-side and do work in the sim. Attribution is tested in
`engine/api_usage_test.go` with a real `*gh.Client` over `httptest`.

## Event-history-too-large refusal and `closed_at` (#2677)

The sim keeps no event log, so GitHub's 422 for an issue with more than 10,000 events is a
fixture: `SeedEventHistoryTooLarge` makes `FetchLabelAppliedAt` fail with an error matching
`gh.ErrEventHistoryTooLarge` (and `ErrUnprocessableEntity`), without any wire body. The
classification from the real 422 status and message is covered at the `github/` layer
(`github/event_history_test.go`). `closedAt` is set when the sim closes an issue (`CloseIssue`,
seeded closed state, a merged PR's auto-close) and by `SeedClosedAt`; `FetchIssue` reports it
only while the issue is closed.

## Truncated label-time history (#2679)

GitHub can return a silently truncated issue event history under App auth, which the
`github/` reader detects by comparing it with the issue's labels and a GraphQL timeline.
The sim keeps no event log and sits above that layer, so it models only the consequence:
`SeedLabelTimeUnknown` makes `FetchLabelAppliedAt` and `FetchLabelRemovedAt` fail for one
label with an error matching `gh.ErrLabelTimeUnknown`. The detection, the GraphQL second
source and the memo are proved in `github/label_time_consistency_test.go` over `httptest`.
