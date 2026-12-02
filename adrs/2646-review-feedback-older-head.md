# ADR 2646: A review finding on an older head is open until checked against head

## Status

Accepted

## Context

An expected reviewer's review can arrive for a head the worker has already moved past. The shipped review-feedback skills said nothing about it, and workers set such findings aside as "older than the current head". In a community report one finding stayed unfixed for a day. A review of an older head usually still describes code that is unchanged at head, so the age of the commit says nothing about whether the defect is still there.

The engine already held the commit each thread comment was written against (`Comment.CommitOID`, GraphQL `originalCommit.oid`) but the comment-review prompt never showed it, and a synthetic review-body comment carried no commit at all.

## Decisions

1. **The rule lives in the skills.** `review-comment`, `validate-comment` and `review` carry one canonical paragraph: an unresolved thread or review-body finding is open regardless of the commit it was written against; the worker checks it against the current head; "older than the current head" is never on its own a reason to skip; if the defect is gone the worker says so naming the commit that fixed it (never inventing one) and resolves the thread, otherwise it fixes it. `validate` routes feedback to `validate-comment` and `implement-comment` is out of scope.
2. **The reply goes through stage output.** The skills forbid posting comments directly; only `resolveReviewThread` is excepted. The rule therefore says "say so in your response", never "reply on the thread".
3. **The security bar is not loosened.** A security-tagged finding still needs a code change or an explicit risk rationale; "gone at head" counts only when the worker states what it checked.
4. **The engine mark is advisory.** `buildCommentReviewPrompt` adds `**Written against commit:** <sha> (not the current head <sha>)` only when the comment's `CommitOID` and `item.LinkedPRHeadSHA` are both non-empty and differ. `LinkedPRHeadSHA` is poll-observed and may lag, so the skill, which checks the worker's own head, is the load-bearing part. An unknown head is never read as "non-head".
5. **`CommitOID` is reused for review bodies.** The synthetic review-body comment copies `PRReview.CommitID` into `CommitOID` (the same meaning: the commit the comment was posted against). The other `CommitOID` readers (`catchup_feedback.go`, `review_verdict.go`) read thread comments only.
6. **`isOutdated` is not used.** GitHub's `isOutdated` means the commented lines changed; the reported case is a non-head commit with unchanged code. ADR 1207's use of `isOutdated` for the gates is untouched. No gate reads the new mark.
7. **A pinning test** (`plugin/older_head_skill_test.go`) holds the wording in each covered skill, as `ci_status_skill_test.go` does for its rules.

## Consequences

A worker that answers "already fixed" makes no commit, so the no-op cycle exemption (ADR 1045) applies. The shipped-files table is not touched; it is extended when a release is cut.
