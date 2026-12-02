package simclaude

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/handarbeit/fabrik/engine"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/claudeerr"
	"github.com/handarbeit/fabrik/stages"
)

// The constructors below each return a Script mirroring one of
// RealClaudeInvoker's documented failure-exit contracts (engine/claude.go),
// reachable from an external test package only because internal/claudeerr
// (#1449 Scope item 2) exports the four types the engine classifies via
// errors.As. Getting the (output, completed, usage, err) combination wrong
// for any of these would silently test the wrong engine branch — see
// invoker_test.go, which pins each shape against production's documented
// contract before any scenario test builds on top of it.

// TurnLimitExhausted returns a Script mirroring a turn-cap exit
// (engine/claude.go:1414): partial output with no completion marker,
// completed=false, non-zero usage (the run consumed real turns and cost),
// and a *claudeerr.TurnLimitError. finalizeStageOutcome's turnLimited branch
// requires exactly this shape to route the invocation through the
// "incomplete but resumable" path — StageAttempted, commitWIP, push,
// StageRetryIncremented, MaxRetries all still apply, unlike the
// did-not-run family below.
func TurnLimitExhausted(numTurns int) Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		output := fmt.Sprintf("working on %s...\n(turn limit reached before completion)\n", stage.Name)
		usage := engine.TokenUsage{TurnsUsed: numTurns, MaxTurns: numTurns, CostUSD: 1.23}
		return output, false, usage, &claudeerr.TurnLimitError{TerminalReason: "error_max_turns", NumTurns: numTurns}
	}
}

// UsageLimitExit returns a Script mirroring the CLI's structural
// account-usage-limit exit (engine/claude.go:1424): empty output,
// completed=false, zero usage (classifyUsageLimitExit's own structural
// signal is that the invocation is terminated immediately — 0 turns, $0
// cost), and a *claudeerr.UsageLimitError. handleUsageLimitExit requires
// exactly this shape to record StageAttempted without
// StageRetryIncremented and apply fabrik:claude-limit — never
// stage:<name>:failed, never fabrik:paused.
func UsageLimitExit() Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		usage := engine.TokenUsage{TurnsUsed: 0, CostUSD: 0}
		return "", false, usage, &claudeerr.UsageLimitError{Message: `terminal_reason="blocking_limit"`}
	}
}

// APIErrorExit returns a Script mirroring a transient Anthropic-side
// api_error exit (engine/claude.go:1427, #1458): empty output,
// completed=false, minimal usage, and a *claudeerr.APIErrorExit.
// handleAPIErrorExit requires exactly this shape to record StageAttempted
// without StageRetryIncremented — a deliberately more minimal response than
// UsageLimitExit's (log only, no label, no comment; see #1458 R4).
func APIErrorExit() Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		usage := engine.TokenUsage{TurnsUsed: 1, CostUSD: 0}
		return "", false, usage, &claudeerr.APIErrorExit{TerminalReason: "api_error", NumTurns: 1, CostUSD: 0}
	}
}

// AuthFailedExit returns a Script mirroring an invocation whose Claude login is
// unusable (#2642, ADR 2642): empty output, completed=false, zero usage and a
// *claudeerr.AuthFailedError. The engine treats it as an account-wide did-not-run:
// no retry charge, no label, no comment, and the authentication hold starts.
func AuthFailedExit() Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		return "", false, engine.TokenUsage{}, &claudeerr.AuthFailedError{Message: "result error=authentication_failed"}
	}
}

// StartFailure returns a Script mirroring a Claude process that cannot be
// launched (#2499): the *exec.Error the OS-level start returns when the binary
// is not on PATH, with no output and zero usage. finalizeStageOutcome
// classifies it as "Claude did not run" (isClaudeStartFailure): no
// StageAttempted, no max_retries charge, no stage:<name>:failed.
func StartFailure() Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		return "", false, engine.TokenUsage{}, fmt.Errorf("starting claude: %w", &exec.Error{Name: "claude", Err: exec.ErrNotFound})
	}
}

// WallTimeKilled returns a Script mirroring a stage the engine killed on its
// max_wall_time deadline before it completed (#2170): partial output with no
// marker, completed=false, and the generic kill error production returns wrapped
// in a *claudeerr.KilledError naming the wall-time cause. runClaude's timeout
// path itself never runs in the sim (the script replaces the whole invoker), so
// the typed error is how the sim reaches finalizeStageOutcome's retry branch
// with the cause attached; engine/claude_killed_test.go covers the real wrap.
func WallTimeKilled() Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		output := fmt.Sprintf("working on %s...\n(killed at max_wall_time)\n", stage.Name)
		usage := engine.TokenUsage{TurnsUsed: 12, MaxTurns: 50, CostUSD: 0.5}
		return output, false, usage, &claudeerr.KilledError{
			Cause: claudeerr.KillWallTime,
			Err:   fmt.Errorf("claude exited with error: signal: killed"),
		}
	}
}

// PartialOutputThenKilled returns a Script mirroring the case where Claude's
// process exited non-zero but had already written FABRIK_STAGE_COMPLETE to
// its output beforehand (engine/claude.go:1392-1398's
// stageCompleteRE.MatchString(text) branch): completed=true, and a plain
// wrapped error — deliberately NOT one of the claudeerr types, since
// production returns a generic `fmt.Errorf("claude exited with error: %w",
// runErr)` here, not a classified type. finalizeStageOutcome treats this as
// a genuinely completed stage despite the trailing error: the commit this
// script makes is real, exactly like DefaultScript's, so the stage's actual
// work is not fictional even though the process technically failed.
func PartialOutputThenKilled() Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		if err := commitStageMarker(workDir, stage.Name, issue.Number); err != nil {
			return "", false, engine.TokenUsage{}, err
		}
		output := "doing final cleanup...\nFABRIK_STAGE_COMPLETE\n(extra output emitted after the marker, then a non-zero exit)\n"
		usage := engine.TokenUsage{TurnsUsed: 5, MaxTurns: 50, CostUSD: 0.08}
		return output, true, usage, fmt.Errorf("claude exited with error: exit status 1")
	}
}

// CommentReviewCompleted returns a CommentScript exercising the ordinary
// successful comment-review path (InvokeForComments): commits a real change
// responding to the comment and signals completion. Named distinctly from
// DefaultCommentScript so a scenario asserting AC5's "a comment-review
// invocation" case reads as an explicit choice, not an accidental fallback.
func CommentReviewCompleted() CommentScript {
	return DefaultCommentScript
}

// NoOpCommentReview returns a CommentScript that touches nothing in workDir
// and signals no progress: no commit (so headChanged stays false), no
// FABRIK_ISSUE_UPDATE_BEGIN/END body update, and completed=false — the
// exact shape processComments's own progress check (engine/comments.go:
// `progressed := headChanged || extractUpdatedBody(output) != "" ||
// completed`) treats as a no-op cycle, which is what both
// checkNoOpCommentCycle (engine/comment_noop_breaker.go, #1592 gap 4b) and
// dispatchReviewReinvoke's own no-commit refund path (engine/reviews.go,
// #1592 gap 4a) key off. Named distinctly from DefaultCommentScript/
// CommentReviewCompleted (both of which commit), mirroring this file's
// existing naming convention.
func NoOpCommentReview() CommentScript {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		output := fmt.Sprintf("Reviewed the latest feedback on %s — nothing actionable, no changes made.\n", stage.Name)
		usage := engine.TokenUsage{TurnsUsed: 2, MaxTurns: 50, CostUSD: 0.03}
		return output, false, usage, nil
	}
}

// CommentReviewNoMarker returns a CommentScript for a comment-review run that
// does the requested work (a real commit, so headChanged is true) but, like the
// shipped comment skills, never signals FABRIK_STAGE_COMPLETE and never emits
// FABRIK_BLOCKED_ON_INPUT: completed=false. CommentReviewCompleted always emits
// the completion marker, which reaches handleStageComplete and hides the
// stale-fabrik:awaiting-input class this shape exposes (#1970).
func CommentReviewNoMarker() CommentScript {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		if err := commitStageMarker(workDir, stage.Name+"-comment", issue.Number); err != nil {
			return "", false, engine.TokenUsage{}, err
		}
		output := fmt.Sprintf("Applied the requested change on %s.\n", stage.Name)
		return output, false, defaultUsage(), nil
	}
}

// CommentReviewBlocked returns a CommentScript for a comment-review run that
// needs a human answer (#2280): no commit, completed=false, and
// FABRIK_BLOCKED_ON_INPUT with a FABRIK_SUMMARY block carrying question. The
// engine pauses the item with the label pair and posts the question.
func CommentReviewBlocked(question string) CommentScript {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		output := fmt.Sprintf("I need a decision before changing %s.\n\nFABRIK_SUMMARY_BEGIN\n%s\nFABRIK_SUMMARY_END\n\nFABRIK_BLOCKED_ON_INPUT\n", stage.Name, question)
		return output, false, engine.TokenUsage{TurnsUsed: 2, MaxTurns: 50, CostUSD: 0.03}, nil
	}
}

// SkillLoadFailed returns a Script mirroring a worker whose own configured
// skill failed to load at runtime (#2138): the engine's runClaude replaces the
// outcome with a *claudeerr.SkillLoadError whatever marker the worker printed,
// so the invoker-level shape is empty completed=false output and the typed
// error. The engine pauses the item rather than retrying (ADR-2138).
func SkillLoadFailed(skill string) Script {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, newComments []gh.Comment, resume bool, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		usage := engine.TokenUsage{TurnsUsed: 2, CostUSD: 0.01}
		return "", false, usage, &claudeerr.SkillLoadError{Skill: skill, ToolUseID: "toolu_sim", Detail: "Unknown skill: " + skill}
	}
}

// SkillLoadFailedComment is SkillLoadFailed for the comment-review invocation
// path (also used by the CI-fix and rebase reinvokes, which run through the
// stage's CommentSkill).
func SkillLoadFailedComment(skill string) CommentScript {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		usage := engine.TokenUsage{TurnsUsed: 2, CostUSD: 0.01}
		return "", false, usage, &claudeerr.SkillLoadError{Skill: skill, ToolUseID: "toolu_sim", Detail: "Unknown skill: " + skill}
	}
}

// ToolsDeniedEditComment returns a CommentScript mirroring a comment-review run
// whose Edit on relPath (inside the worktree) was denied by the CLI (#2301): no
// commit, completed=false and a *claudeerr.ToolsDeniedError. runClaude never
// runs in the sim, so the script stamps the verdict runClaude would have —
// the allow list covers Edit on the whole worktree — directly on the denial.
func ToolsDeniedEditComment(relPath string) CommentScript {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		return "", false, engine.TokenUsage{TurnsUsed: 3, CostUSD: 0.02}, &claudeerr.ToolsDeniedError{
			ToolNames: []string{"Edit"},
			Denials: []claudeerr.ToolDenial{{
				ToolName: "Edit", Path: workDir + "/" + relPath,
				Ungrantable: true, RelPath: relPath, CoveredBy: "Edit(" + workDir + "/**)",
			}},
		}
	}
}

// ToolsDeniedBashComment is ToolsDeniedEditComment for a denied Bash command,
// which is never ungrantable and so follows the bounded #1704 retries.
func ToolsDeniedBashComment(command string) CommentScript {
	return func(ctx context.Context, stage *stages.Stage, issue gh.ProjectItem, comments []gh.Comment, workDir string, opts engine.InvokeOptions) (string, bool, engine.TokenUsage, error) {
		return "", false, engine.TokenUsage{TurnsUsed: 3, CostUSD: 0.02}, &claudeerr.ToolsDeniedError{
			ToolNames: []string{"Bash"},
			Denials:   []claudeerr.ToolDenial{{ToolName: "Bash", Command: command}},
		}
	}
}
