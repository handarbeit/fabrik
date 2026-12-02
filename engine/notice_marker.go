package engine

import (
	"regexp"
	"strings"
)

// prueferNoticeOpener is the literal start of Pruefer's size-notice marker
// (pruefer/notice.go diffTooLargeMarker). Both of Pruefer's notices (diff
// unavailable, diff too large after fetch) end with this one marker; there is
// no separate diff-unavailable marker. Case-sensitive: the marker is fixed.
const prueferNoticeOpener = "<!-- pruefer:diff-too-large:"

// prueferNoticeLineRE is the exact form of the marker line: a hex head
// identifier and nothing else.
var prueferNoticeLineRE = regexp.MustCompile(`^<!-- pruefer:diff-too-large:[0-9a-fA-F]{7,64} -->$`)

// isPrueferDiffNotice reports whether body is a Pruefer diff-too-large /
// diff-unavailable notice (#2647, ADR 2647). Like parseFindingsMarker the match
// is strict: the opener appears exactly once in the whole body, on the last
// non-empty line, and that line is exactly the marker with a well-formed head
// identifier. A marker mid-body, repeated, followed by text or with a malformed
// identifier is not a notice. Pure: no state, so a restart decides identically.
func isPrueferDiffNotice(body string) bool {
	if strings.Count(body, prueferNoticeOpener) != 1 {
		return false
	}
	lines := strings.Split(strings.TrimRight(body, " \t\r\n"), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	return prueferNoticeLineRE.MatchString(last)
}

// SetPrueferNoticeRuleDisabledForTest turns the Pruefer-notice rule off on this
// engine: an opted-in bot's notice is feedback again. It is independent of
// SetBotCommentRuleDisabledForTest so each non-vacuity control has its own switch.
func (e *Engine) SetPrueferNoticeRuleDisabledForTest(off bool) { e.prueferNoticeRuleOff.Store(off) }
