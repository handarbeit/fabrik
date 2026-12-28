# ADR 2647: An opted-in bot's Pruefer diff-too-large notice is not feedback

## Status

Accepted. Extends ADR 2552 (bot conversation comments are feedback only when the bot is opted in) and follows the strictness model of ADR 2488/2489 (findings marker, clean review not actionable). Pruefer's notice wording, marker and idempotency (ADR 1427, 1462) are unchanged. Community report #2641, part 2 (mentioned for context only).

## Context

When a PR's diff exceeds Pruefer's `max_diff_bytes`, or GitHub refuses to render it, Pruefer posts one informational conversation comment for the PR and updates it in place whenever a new head commit also needs a notice; a head that no longer needs one leaves the earlier notice unchanged, keyed to the head it describes (`pruefer/notice.go`; #2668). Both notice kinds (diff unavailable, diff too large after fetch) end with the same marker, `<!-- pruefer:diff-too-large:<head sha> -->`, as the last line; there is no separate diff-unavailable marker.

Pruefer is normally declared in `expected_reviewers`, so since ADR 2552 its conversation comments are feedback. Each notice therefore started a comment-review pass that found nothing to do and held the feedback gate until then. Before #2668, on a PR that stays over the limit every push produced another one. ADR 2489 covers a clean *review* from an expected reviewer, not this conversation comment.

## Decisions

1. **The rule lives in the shared opt-in predicate.** `Engine.botCommentOptIn` now returns `func(gh.Comment) bool` instead of `func(author string) bool`. It is true when the comment's author is opted in (effective `expected_reviewers` or `feedback_bots`, unchanged) and the body is not a Pruefer notice. `skipsBotComment` and `filterNewComments` pass the comment through. Every caller already passes this builder (`TestFilterNewCommentsCallersPassTheOptIn`), so admission, the feedback gate, the channel mirror, post-run admission and both writers agree (`TestBotCommentOptInAgreesAcrossReaders` gained notice fixtures). Rejected: a second `skip` argument on every caller (more call sites, invites drift) and a rule only inside `filterNewComments` (`markCommentsSeenByStage` would still react to and watermark the notice, breaking derived state).

2. **Strict match, in the spirit of `parseFindingsMarker`.** `isPrueferDiffNotice` (`engine/notice_marker.go`) requires the opener `<!-- pruefer:diff-too-large:` exactly once in the whole body, on the last non-empty line, and that line must be exactly `<!-- pruefer:diff-too-large:<id> -->` with `<id>` hex, 7 to 64 characters (full SHA-1/SHA-256 and abbreviations). Case-sensitive (the marker is fixed, case-insensitivity would only widen the match); trailing whitespace and CRLF are tolerated. A marker mid-body, repeated, followed by text, with an empty, non-hex or out-of-range id, or with different spacing is not a notice and stays feedback. The cost of strictness is that if Pruefer ever appends text after the marker the skip silently stops; decision 5 guards that.

3. **Derived state.** The decision is a pure function of the comment's author opt-in and body. Nothing is written for a skipped notice: no reaction, no `CommentProcessed`, no comment, no label. A restart decides identically. No review cycle is charged because no worker starts: `ReviewCycleIncremented` is applied at a single production site (the review-reinvoke path), which a skipped comment never reaches. The notice also does not count toward, or satisfy, the review-wait gate (out of scope).

4. **Own seam.** `SetPrueferNoticeRuleDisabledForTest` (per-Engine `atomic.Bool`) turns only this rule off. It is independent of `SetBotCommentRuleDisabledForTest` (which opts every bot in and, with it, also bypasses this rule), so each non-vacuity control has its own switch. The sim twin `tests/sim/pruefer_notice_feedback_test.go` runs both an as-shipped and a neutralised control for `expected_reviewers` and `feedback_bots`.

5. **The marker is the contract.** Pruefer's text and marker are unchanged. `TestNoticeMarkerContractWithEngine` (`pruefer/notice_test.go`) pins the exact form and that both notice builders end with it exactly once as the last non-empty line, so a Pruefer-side change fails loudly instead of silently reintroducing the loop. `cmd/pruefer/README.md` carries a "do not change the marker" note.

6. **Scope.** The rule applies to any opted-in bot, including `feedback_bots` ones, as the issue specifies. Not covered: other Pruefer or third-party notices, how reviews are classified, the review cycle limit.

## Consequences

- N consecutive pushes of an oversize PR (N >= 3 in the sim) start no worker, charge no cycle and do not pause the item at the cycle limit because of notices alone.
- A later review with findings, or a plain comment from the same bot, dispatches exactly as before.
- Residual risk: a future Pruefer change to the marker or trailing text disables the skip; the contract test is the guard.
