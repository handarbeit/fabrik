# Feature Specification: Update docs for v0.0.95

**Feature Branch**: `fabrik/issue-2686`
**Created**: 2026-12-18
**Status**: Specified
**Input**: User description: "Update USER_GUIDE.md, README.md, and the marketing site to reflect changes in v0.0.95.

See release notes: https://github.com/handarbeit/fabrik/releases/tag/v0.0.95

## Scope

- USER_GUIDE.md — update sections affected by new features or changed behavior
- README.md — update feature list if new user-facing capabilities were added
- docs/index.md — update marketing page if warranted
- Ensure code examples and configuration references are current
- Regenerate `docs/llms-full.txt` after any canonical-doc edits (per CLAUDE.md)"

## Background

v0.0.95 was published on 2026-12-18. Its release notes describe three themes:

- **A much smaller GitHub API bill.** Per-endpoint REST and GraphQL usage accounting (`fabrik_health.api_usage` and an hourly `[api-usage]` log line) (#2664). Wakes counted by mutation kind, with self-caused ones dropped or delayed (#2674). Label-time reads that stop on a short page and revalidate unchanged pages with `If-None-Match` (#2670). A Done-column archive scan that remembers eligibility times, backs off up to 6 h, logs a summary line (#2673), and falls back to `closedAt` (#2677).
- **Correct under GitHub App auth.** Label-time reads cross-check a possibly truncated event history and return "unknown" instead of an older time (#2679). Worker `gh` calls use the current installation token via a `gh` shim (#2660).
- **Fewer stuck items.** An account-wide Claude authentication hold with a probe (#2642). A worker's conflict-resolving rebase is pushed (#2643). Overseer `promote`, `set_autonomy` and `move_parked` look up uncached board items (#2644). Review threads past the 50th are read (#2645). Review findings written against an older head stay open until checked (#2646). A Pruefer diff-too-large notice from an expected reviewer is not feedback (#2647). The authoritative review gate holds while an expected reviewer's threads are unresolved (#2648). A re-published stage outcome removes its `in_progress` label (#2663).

Each feature PR already updated some documentation. A quick survey of the current docs on `main` found:

- `docs/USER_GUIDE.md` already has a "Where the GitHub Request Budget Goes (`api_usage`)" section, a Claude authentication hold section, the `gh` wrapper paragraph, and the `--claude-auth-probe-interval` flag and `FABRIK_CLAUDE_AUTH_PROBE_INTERVAL` variable.
- The README's "highlights" blockquotes stop at v0.0.94. `docs/index.md` mentions "New in v0.0.94".
- The USER_GUIDE has no mention of the Done-column archive scan's backoff, summary line or `closedAt` fallback (the `--archive-after` row only describes the grace period).
- The USER_GUIDE has no mention of the "unknown" label-time answer, review-thread paging past 50, the overseer live lookup, the diff-too-large notice being non-feedback, or the removal of `in_progress` on republish.

So this is an audit-and-fill job, not a rewrite. It must confirm what is covered, fill the gaps, and add the v0.0.95 announcement.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Operator learns what v0.0.95 changed (Priority: P1)

An operator reading the README or marketing page sees a v0.0.95 summary in the same style as earlier releases, and can follow links to the relevant USER_GUIDE sections.

**Why this priority**: The README highlights and the marketing page are where users first learn about a release. They currently stop at v0.0.94.

**Independent Test**: Open `README.md` and `docs/index.md`. Each has a v0.0.95 entry, every anchor it links resolves, and the claims match the release notes.

**Acceptance Scenarios**:

1. **Given** the README highlights stop at v0.0.94, **When** the update lands, **Then** a `v0.0.95 highlights` blockquote follows the v0.0.94 one, covering the three themes and linking to the USER_GUIDE sections for API usage, the authentication hold, and review gating.
2. **Given** `docs/index.md` says "New in v0.0.94", **When** the update lands, **Then** it describes v0.0.95 and keeps any still-relevant v0.0.94 pointer only if the page already carries a prior-release pointer.

---

### User Story 2 - Operator can find every user-visible v0.0.95 behavior in the USER_GUIDE (Priority: P1)

Behavior an operator can observe or must act on is documented in the USER_GUIDE: the settings, log lines, health fields, warnings, and effects on items.

**Why this priority**: The USER_GUIDE is the reference for operators, and a behavior change they cannot look up leads to support questions.

**Independent Test**: For each v0.0.95 release-note item, locate its operator-facing description in the USER_GUIDE (or a recorded decision that none is needed). Check each description against the as-built text in `docs/state-machine.md` and the code.

**Acceptance Scenarios**:

1. **Given** the item "Done-column archive scan", **When** an operator reads the archive section, **Then** it explains that eligibility times are remembered, that items whose label time is not found back off (doubling, capped at 6 h), what the `archive-done scan:` summary line means, and the `closedAt` fallback for issues with more than 10,000 events or an unknown label time.
2. **Given** the item "label-time reads under App auth", **When** an operator reads the API-usage section, **Then** it states that a truncated event history is detected, that the answer becomes "unknown" rather than an older time, and that each gate takes its existing fail-safe. It also names the `label_time_checks` counter and the `label-time` log line.
3. **Given** the review items (#2645, #2646, #2647, #2648), **When** an operator reads the review/feedback sections, **Then** these are covered:
   - threads past the 50th reach the worker (with the prompt note when a read is truncated);
   - an older-head finding stays open until checked;
   - a diff-too-large notice from an opted-in bot is not feedback;
   - the authoritative gate holds while an expected reviewer's thread is unresolved.
4. **Given** the items #2643, #2644 and #2663, **When** an operator reads the relevant sections, **Then** the guide says:
   - the issue branch is pushed after a conflict-resolving rebase;
   - the overseer actions look up uncached items;
   - a re-published stage outcome clears that stage's `in_progress` label.
5. **Given** the wake-attribution item (#2674), **When** an operator reads the API-usage section, **Then** it lists wakes by reason, dropped and delayed wakes, and the idle-wake count, consistent with `docs/state-machine.md`.

---

### User Story 3 - Docs are internally consistent and the bundle is regenerated (Priority: P2)

Configuration references, flag tables and examples in the touched docs match the shipped behavior, and `docs/llms-full.txt` matches its generator output.

**Why this priority**: CI's `docs-drift` workflow fails the PR otherwise, and stale references mislead operators.

**Independent Test**: Run `bash scripts/generate-llms-full.sh` and confirm `git diff --exit-code docs/llms-full.txt` is clean after committing. Spot-check each flag and variable named in the new text against the table rows.

**Acceptance Scenarios**:

1. **Given** any canonical doc (`USER_GUIDE.md`, `state-machine.md`, `stage-lifecycle.md`, `positioning.md`) is edited, **When** the change is committed, **Then** `docs/llms-full.txt` is regenerated in the same commit.
2. **Given** new text names a flag, environment variable, health field, log line or label, **When** it is checked against the code or `docs/state-machine.md`, **Then** the name and semantics match.

---

### Edge Cases

- A v0.0.95 behavior may already be fully documented (API usage, authentication hold, `gh` shim). Do not duplicate it. Link to it, and fix only what is stale or inconsistent.
- Some release-note items are internal (ADR numbers, e2e coverage, dependency updates, plugin pinning). They get no USER_GUIDE text.
- A doc claim that cannot be verified against the code or `docs/state-machine.md` is omitted or softened, not asserted.
- The release is described as "A much smaller GitHub API bill ... fell from running out every hour to under a fifth of the budget". That figure is the project's own measurement on one production board, so doc text attributes it to the release notes rather than promising it as a general result.
- Community-report numbers (#2632, #2636, #2639, #2640, #2641, #2659) appear in release notes. Per project convention they are mentioned by bare number only, never next to a closing keyword. The PR for this issue must not use a closing keyword for any of them.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: `README.md` MUST gain a `v0.0.95 highlights` blockquote after the v0.0.94 one, in the same style, covering the three release themes and linking to the matching USER_GUIDE sections.
- **FR-002**: `docs/index.md` MUST be updated to describe v0.0.95 where it currently describes v0.0.94, matching the page's existing format.
- **FR-003**: `docs/USER_GUIDE.md` MUST document the Done-column archive scan behavior: remembered eligibility times, not-found backoff capped at 6 h, the `archive-done scan:` summary line, and the `closedAt` fallback with its trigger conditions.
- **FR-004**: `docs/USER_GUIDE.md` MUST explain, in the API-usage section or one linked from it, the truncated-event-history check, the "unknown" outcome, the `label_time_checks` health counter and the `label-time` log line.
- **FR-005**: `docs/USER_GUIDE.md` MUST document the review behaviors of #2645, #2646, #2647 and #2648 in the review/feedback sections, without duplicating text already present.
- **FR-006**: `docs/USER_GUIDE.md` MUST document these three behaviors: the push after a conflict-resolving rebase (#2643), the overseer live lookup for uncached items (#2644), and the `in_progress` label removal on a re-published stage outcome (#2663).
- **FR-007**: The USER_GUIDE's existing API-usage, authentication-hold and `gh`-shim text MUST be checked against the release notes and `docs/state-machine.md`, and corrected only where it is stale or inconsistent. It MUST include the wake-attribution reductions of #2674 (self-caused wakes dropped, deep-fetch and engine-comment wakes delayed by at most one poll interval, idle wake polls counted).
- **FR-008**: Every flag, environment variable, setting, health field, label and log line that the new or edited text names MUST exist as described. Code examples and configuration snippets in the touched sections MUST be current.
- **FR-009**: `docs/llms-full.txt` MUST be regenerated with `bash scripts/generate-llms-full.sh` and committed in the same commit as any edit to `USER_GUIDE.md`, `state-machine.md`, `stage-lifecycle.md` or `positioning.md`.
- **FR-010**: The PR body MUST mention any community-report number by bare number only (or not at all), carry `Closes #2686`, and use no closing keyword next to a report number.

### Key Entities

- **Release notes (v0.0.95)**: the source of truth for what changed. Each item maps to a doc location or an explicit "no operator-facing text needed".
- **Canonical docs**: `USER_GUIDE.md`, `state-machine.md`, `stage-lifecycle.md`, `positioning.md`. Edits require a regenerated `llms-full.txt`.
- **Marketing surfaces**: `README.md` highlights and `docs/index.md`.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: 100% of the user-visible v0.0.95 release-note items (features and fixes, excluding "Internal") map to a USER_GUIDE location, or to a recorded reason why none is needed.
- **SC-002**: `README.md` and `docs/index.md` each reference v0.0.95, and every anchor link added resolves to an existing heading.
- **SC-003**: Regenerating `docs/llms-full.txt` produces no diff against the committed file, so the `docs-drift` check passes on the first push.
- **SC-004**: Every flag, variable, health field, label and log-line name in the added text is found in the code or `docs/state-machine.md` (zero unverifiable names).

## Assumptions

- "Marketing site" means `docs/index.md` (as the Scope section lists), plus the README highlights. Other site pages (`docs/faq.md`, `docs/troubleshooting.md`, `docs/positioning.md`) change only if they contain a statement the release makes false.
- Release-note items already documented by their own feature PRs (API usage accounting, authentication hold, `gh` shim) need verification and cross-linking only.
- `docs/state-machine.md` is the as-built reference. The USER_GUIDE summarizes operator-facing effects from it and does not copy implementation detail (file names, test seams).
- Writing style follows existing sections: second person, short paragraphs, tables for settings.
- No behavior or code changes are part of this issue.

## Out of Scope

- Any engine, CLI or configuration change.
- ADR text or `docs/state-machine.md` rewrites, except a correction needed to keep the USER_GUIDE accurate.
- Documentation for pre-v0.0.95 releases, apart from correcting statements v0.0.95 made false.
- Blog posts, release-note edits and the community-report threads.

## Source References

- Release notes: https://github.com/handarbeit/fabrik/releases/tag/v0.0.95
- `docs/state-machine.md` §7.27 (API usage accounting) and the Done-column archive section
- `CLAUDE.md` "Documentation bundle (docs/llms-full.txt)"
