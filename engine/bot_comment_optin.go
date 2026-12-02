package engine

import (
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
)

// botCommentOptIn builds the predicate filterNewComments uses to decide whether
// a bot-authored conversation comment is feedback (#2552, ADR 2552). A comment
// whose author is a bot login (gh.IsBotLogin) is not feedback unless the bot is
// opted in; this returns the opt-in test. A bot is opted in when it matches, by
// the gate's own identity matcher (reviewerIdentityMatches), either the stage's
// effective expected_reviewers (stage declaration as overridden by the
// expected-reviewers: label) or the stage's feedback_bots. The stage is
// reviewContextStage(status), so a holding-stage (Queued) item decides as the
// stage it was validated in (#2525).
//
// The result is never nil: a nil predicate handed to filterNewComments would
// also mean "no bot is opted in", but every reader must build it from the same
// (status, number, labels) so the dispatcher, the gate, the cache-only mirrors
// and the writers agree (TestBotCommentOptInAgreesAcrossReaders). With the test
// seam on, every bot is opted in, which restores the pre-#2552 behaviour in
// every reader and writer at once. Config and labels only: no GitHub reads.
//
// The predicate takes the whole comment, not just the author (#2647, ADR 2647):
// an opted-in bot's comment that is a strict Pruefer diff-too-large notice
// (isPrueferDiffNotice) is not feedback either, so it starts no worker and
// charges no review cycle. The rule is a pure function of (author opt-in, body)
// and lives here so every reader and writer of the funnel inherits it; its own
// seam is SetPrueferNoticeRuleDisabledForTest.
func (e *Engine) botCommentOptIn(status string, number int, labels []string) func(c gh.Comment) bool {
	if e.botCommentRuleOff.Load() {
		return func(gh.Comment) bool { return true }
	}
	stage := e.reviewContextStage(status)
	if stage == nil {
		stage = &stages.Stage{}
	}
	var names []string
	if declared := e.effectiveExpectedReviewers(gh.ProjectItem{Number: number, Labels: labels}, stage); declared != nil {
		names = append(names, *declared...)
	}
	names = append(names, stage.FeedbackBots...)
	return func(c gh.Comment) bool {
		matched := false
		for _, n := range names {
			if reviewerIdentityMatches(n, c.Author) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
		if !e.prueferNoticeRuleOff.Load() && isPrueferDiffNotice(c.Body) {
			return false
		}
		return true
	}
}

// skipsBotComment reports whether c is a bot-authored comment from a bot that is
// not opted in, or an opted-in bot's Pruefer diff-too-large notice (#2647), i.e.
// one the funnel drops. The writers that would otherwise
// react to or watermark every seen comment (markCommentsSeenByStage,
// settleBotServiceNoticesForItem) use it so a skipped bot comment stays derived
// state (R5): no reaction, no processed marker.
func skipsBotComment(c gh.Comment, botOptedIn func(c gh.Comment) bool) bool {
	return gh.IsBotLogin(c.Author) && (botOptedIn == nil || !botOptedIn(c))
}

// SetBotCommentRuleDisabledForTest turns the bot-comment rule off on this engine:
// every bot is treated as opted in, in every reader and writer (the
// neutralisation seam the non-vacuity tests and the sim twin's control run use).
func (e *Engine) SetBotCommentRuleDisabledForTest(off bool) { e.botCommentRuleOff.Store(off) }
