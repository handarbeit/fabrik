# Feature Specification: Review-feedback skills treat a review of an older head as open findings

**Feature Branch**: `fabrik/issue-2646`
**Created**: 2026-12-01
**Status**: Specified
**Input**: User description: "## Problem

When an expected reviewer's review arrives for a head the worker has already moved past, the shipped review-feedback skills give no guidance, and workers set it aside (\"older than the current head\"). In the community report, one such finding was still unfixed a day later. A review of an older head still describes code that is usually unchanged at head. Its unresolved threads are open findings until checked against head.

Community report: #2641, part 1 (mention it in the PR body for context; do NOT use a closing keyword — `Closes`/`Fixes`/`Resolves` — near it).

## Requirements

1. **Skill rule:** `plugin/fabrik-workflows/skills/review-comment/SKILL.md` and `validate-comment/SKILL.md` (and `review/SKILL.md`, if it handles review feedback) say that an unresolved review thread or review-body finding is open regardless of the commit it was written against. The worker checks each against the current head. If the defect is gone, it replies saying so (naming the commit that fixed it) and resolves the thread. Otherwise it fixes it. \"Older than head\" is never on its own a reason to skip.
2. **Engine context:** the engine's comment-review context marks a thread or review that was written against a non-head commit with its commit, so the worker can tell. Only if it is not already there; check `.fabrik-context` and the prompt builder.
3. **Pinning test:** a skill text test pins the rule, as `plugin/ci_status_skill_test.go` does for its rules.

## Scope

Skills and prompt context only. Out of scope: Pruefer cancelling an in-progress review when the head moves (possible later Pruefer work).

## Acceptance

- The skill text and its pinning test are in place.
- The embedded plugin's shipped-files table is unaffected until release (see CLAUDE.md, workflow migration)."

## Background

An expected reviewer (for example a review bot) can submit a review against a commit the worker has since moved past. The shipped review-feedback skills say nothing about this case, so workers have set such a review aside as "older than the current head". In the community report, one finding was still unfixed a day later because of this.

A review of an older head usually still describes code that is unchanged at head. The age of the commit it was written against says nothing about whether the defect is still present. The only way to know is to check the code at the current head. Until that check is done, an unresolved thread or review-body finding is an open finding.

Today the engine's comment-review context records the file, line and diff hunk of a review thread comment. It does not say which commit the comment was written against, even though that information is available to the engine. The worker therefore cannot easily tell that a finding targets an older head.

Community report: #2641, part 1. It is mentioned for context only.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - A finding on an older head is checked, not skipped (Priority: P1)

A worker handling review feedback receives an unresolved thread or review-body finding written against a commit that is no longer the PR head. It checks the finding against the current head and acts on the result.

**Why this priority**: This is the failure in the community report. A real finding stayed unfixed because the worker treated its age as a reason to skip it.

**Independent Test**: Read the shipped skill text for the review-feedback skills and confirm each states the rule. A skill text test pins the wording, so a regression fails in CI.

**Acceptance Scenarios**:

1. **Given** an unresolved review thread written against an older commit and the defect is still present at head, **When** the worker processes it, **Then** the worker fixes it rather than skipping it.
2. **Given** an unresolved review thread written against an older commit and the defect no longer exists at head, **When** the worker processes it, **Then** the worker replies saying so, names the commit that fixed it, and resolves the thread.
3. **Given** a review-body finding (not an inline thread) written against an older commit, **When** the worker processes it, **Then** the same check-against-head rule applies.

---

### User Story 2 - The worker can see which commit a finding targets (Priority: P2)

When a thread or review was written against a commit other than the current head, the comment-review context shows that commit, so the worker knows the finding predates head and which commit to compare against.

**Why this priority**: It makes the rule in User Story 1 easier to apply. The rule still works without it, because the worker can always check against head.

**Independent Test**: Build the comment-review prompt for a thread whose commit differs from the PR head and confirm the commit appears. Build it for a thread already at head and confirm nothing misleading is added.

**Acceptance Scenarios**:

1. **Given** a thread comment written against a non-head commit, **When** the comment-review context is built, **Then** it names that commit.
2. **Given** a thread comment written against the current head, **When** the context is built, **Then** no "older head" marking is added.
3. **Given** a comment whose commit is unknown, **When** the context is built, **Then** nothing is marked and no error occurs.

---

### User Story 3 - The rule cannot silently regress (Priority: P2)

A test pins the skill rule, so an edit that weakens or removes it fails CI.

**Why this priority**: The skills are edited often, and the existing pinning tests for the CI-status rules show that unpinned rules drift.

**Independent Test**: Remove or reword the rule in one skill and confirm the pinning test fails.

**Acceptance Scenarios**:

1. **Given** the shipped skills as merged, **When** the pinning test runs, **Then** it passes.
2. **Given** one of the covered skills with the rule removed, **When** the pinning test runs, **Then** it fails and names the skill.

---

### Edge Cases

- A finding was written against an older commit but its file or line no longer exists at head. The worker still checks whether the defect survives elsewhere before declaring it gone.
- The thread was already resolved on GitHub. The rule covers unresolved threads only.
- A reviewer's finding on an older head is a false positive. The worker follows the skill's existing dismissal handling, based on the code at head, not on the commit's age.
- The commit that fixed the defect cannot be identified. The worker says so honestly and does not invent a commit.
- A review-body finding names no file or line. The worker checks it against head by what it describes.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: The shipped `review-comment` and `validate-comment` skills MUST state that an unresolved review thread or review-body finding is open regardless of the commit it was written against, and that the worker checks each one against the current head.
- **FR-002**: The same skills MUST state that if the defect is gone at head, the worker replies saying so, naming the commit that fixed it, and resolves the thread; otherwise the worker fixes it.
- **FR-003**: The same skills MUST state that "older than the current head" is never on its own a reason to skip a finding.
- **FR-004**: The shipped `review` skill MUST carry the same rule if, and only to the extent that, it handles review feedback.
- **FR-005**: The engine's comment-review context MUST mark a thread comment or review written against a commit other than the current PR head with that commit, so the worker can tell. If the context already shows this, no engine change is made.
- **FR-006**: When the commit a comment was written against is unknown, or equals the current head, the context MUST NOT add an older-head marking.
- **FR-007**: A skill text test MUST pin the rule from FR-001 to FR-003 in each skill that carries it, following the approach of the existing CI-status skill rule test.
- **FR-008**: The embedded plugin's shipped-files table MUST NOT be changed by this work; extending it is part of cutting a release.

### Key Entities *(if applicable)*

- **Review finding**: An unresolved review thread or review-body finding a reviewer left on a PR, tied to the commit it was written against.
- **Current head**: The latest commit on the PR branch.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: Every review-feedback skill in scope states the check-against-head rule, and the pinning test passes on the merged change.
- **SC-002**: Removing the rule from any one covered skill makes the pinning test fail.
- **SC-003**: In a comment-review context containing a finding written against a non-head commit, that commit is visible to the worker. A finding at head carries no such marking.
- **SC-004**: A finding on an older head is no longer set aside for its age. It is either fixed or answered, with the fixing commit named, and resolved.
- **SC-005**: The shipped-files table is byte-identical before and after this change.

## Assumptions

- The review-feedback skills in scope are `review-comment` and `validate-comment`. `review` is included only where it handles review feedback.
- The engine already holds the commit each review thread comment was written against, but the prompt does not currently show it. Whether the review-body path and `.fabrik-context` already show it is confirmed during Research. If a path already shows it, that path needs no change.
- The wording of the rule is a Plan or Implement decision. It must satisfy FR-001 to FR-003.
- Resolving a thread after replying is already an allowed action in these skills. This change does not widen it.

## Out of Scope *(optional)*

- Pruefer cancelling an in-progress review when the head moves. This is possible later Pruefer work.
- Changes to the review gate, the review-feedback dispatch logic or the feedback gate.
- Other parts of community report #2641.
- Extending the shipped-files table, which happens at release.

## Source References *(optional)*

- Community report #2641, part 1, mentioned for context only.
- `plugin/ci_status_skill_test.go`, the model for the pinning test.
- `engine/claude.go`, the comment-review prompt builder.
