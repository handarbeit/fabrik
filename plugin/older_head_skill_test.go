package plugin

import (
	"strings"
	"testing"
)

// olderHeadSkills are the skills that handle review feedback and so carry the
// "Findings Written Against an Older Head" rule (#2646). validate and
// implement-comment are deliberately absent: validate routes feedback to
// validate-comment, and implement-comment is out of scope.
var olderHeadSkills = []string{"review-comment", "validate-comment", "review"}

// olderHeadSkillPins are phrases every covered skill must carry. One loop over
// all of them keeps the copies from drifting apart.
var olderHeadSkillPins = []struct{ name, phrase string }{
	// FR-001: open regardless of commit; checked against the current head.
	{"open regardless of commit", "open regardless of the commit it was written against"},
	{"check against head", "Check each such finding against the current head in your worktree"},
	// FR-003: age alone never justifies skipping.
	{"never a reason to skip", `"Older than the current head" is never on its own a reason to skip a finding.`},
	// FR-002: gone at head -> say so naming the fixing commit and resolve; else fix.
	{"name the fixing commit", "naming the commit that fixed it"},
	{"never invent a commit", "never invent one"},
	{"resolve via mutation", "`resolveReviewThread` mutation"},
	{"otherwise fix", "- Otherwise fix it."},
	// The security bar is not loosened.
	{"security bar kept", "does not loosen the Security-Tagged Findings bar"},
}

func TestOlderHeadSkills_PinnedWording(t *testing.T) {
	for _, skill := range olderHeadSkills {
		body := readSkill(t, skill)
		for _, pin := range olderHeadSkillPins {
			if !strings.Contains(body, pin.phrase) {
				t.Errorf("%s: missing %s: %q", skill, pin.name, pin.phrase)
			}
		}
	}
}

// The reply is routed through stage output: the rule must never tell a worker to
// post on the thread itself, which the skills forbid.
func TestOlderHeadSkills_NoDirectReplyInstruction(t *testing.T) {
	for _, skill := range olderHeadSkills {
		body := readSkill(t, skill)
		if strings.Contains(body, "reply on the thread") {
			t.Errorf("%s: must route the reply through stage output, not tell the worker to reply on the thread", skill)
		}
	}
}

// The shipped skills serve every project, so the rule stays toolchain-neutral.
func TestOlderHeadSkills_ToolchainNeutral(t *testing.T) {
	for _, skill := range olderHeadSkills {
		body := readSkill(t, skill)
		start := strings.Index(body, "open regardless of the commit it was written against")
		if start < 0 {
			t.Errorf("%s: rule missing", skill)
			continue
		}
		end := start + 1800
		if end > len(body) {
			end = len(body)
		}
		for _, banned := range ciStatusSkillBanned {
			if strings.Contains(body[start:end], banned) {
				t.Errorf("%s: rule names a single toolchain token %q", skill, banned)
			}
		}
	}
}
