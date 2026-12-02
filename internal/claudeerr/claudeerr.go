// Package claudeerr holds the error types the engine raises to classify a
// Claude Code invocation's failure mode. It is a leaf package — it imports
// nothing from this repository — so that both engine (which raises and
// classifies these errors via errors.As) and tests/sim (which must construct
// them from an external test package to script the corresponding failure
// shapes) can import it without an import cycle.
//
// This mirrors the precedent tests/sim/simgh/ghfault set for #1457, with one
// difference in kind: ghfault constructs synthetic GitHub-side faults for
// test fixtures, while this package holds the real error types engine/item.go
// classifies in production via errors.As. That is also why this package lives
// under internal/ rather than under tests/ — engine imports it unconditionally
// in production, not under a test build tag, so it cannot live in the test
// tree. See ADR-1449.
//
// engine/claude.go keeps unexported type aliases (e.g.
// "type claudeUsageLimitError = claudeerr.UsageLimitError") for every type
// here, so every existing construction site and errors.As assertion inside
// engine's own test files keeps compiling and behaving unchanged — this
// extraction moved the types' location, not their name or behavior.
package claudeerr

import (
	"fmt"
	"strings"
	"time"
)

// UsageLimitError signals that a Claude invocation exited because the
// account's usage limit (session or weekly) was exhausted, not because the
// stage genuinely failed. The stage never ran to completion, so this
// condition must be excluded from max_retries — see handleUsageLimitExit in
// engine/item.go, which is the sole consumer (via errors.As).
type UsageLimitError struct {
	// Message describes the structural field(s) that triggered detection (see
	// engine's classifyUsageLimitExit), for logging. Two shapes are detected:
	// terminal_reason "blocking_limit", and terminal_reason "api_error" with
	// api_error_status 429 (ADR-1811).
	Message string
	// ResetAt is the instant the exhausted usage window lifts, decoded from the
	// CLI's structured rate_limit_event stream line (unifiedWindows.*.resetsAt,
	// a Unix timestamp): the latest resetsAt among windows whose utilization is
	// at or above 1 (ADR-1815). The zero time means no usable structured reset
	// was found, in which case ResetFallbackReason says why. It is never derived
	// from the result text ("You've hit your session limit · resets 3:30am
	// (...)"): prose must not reach a behavioural decision (#1183, ADR-1183).
	// ResetAt feeds engine's resolveUsageLimitDeadline, which still applies the
	// past-instant and ceiling checks — it is the CLI's claim, not yet a deadline.
	ResetAt time.Time
	// ResetFallbackReason names why ResetAt is zero, for logging: one of the
	// ResetReason* constants. Empty when ResetAt is set. A zero ResetAt with an
	// empty reason is treated as ResetReasonAbsent.
	ResetFallbackReason string
}

// Reasons a UsageLimitError carries no structured reset instant. The engine
// logs the applicable one whenever it falls back to a fixed usage-limit hold.
const (
	// ResetReasonAbsent: no rate_limit_event, or none carried unifiedWindows.
	ResetReasonAbsent = "absent"
	// ResetReasonZero: an exhausted window reported a zero or missing resetsAt.
	ResetReasonZero = "zero"
	// ResetReasonMalformed: the event or its windows had an unexpected shape.
	ResetReasonMalformed = "malformed"
	// ResetReasonNoExhaustedWindow: windows decoded but none had utilization >= 1.
	ResetReasonNoExhaustedWindow = "no_exhausted_window"
)

func (e *UsageLimitError) Error() string {
	if !e.ResetAt.IsZero() {
		return fmt.Sprintf("claude usage limit hit: %s (resets %s)", e.Message, e.ResetAt.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("claude usage limit hit: %s", e.Message)
}

// TurnLimitError signals that a Claude invocation exited because it
// exhausted its configured turn budget (CLI-reported subtype
// "error_max_turns"), not because the stage genuinely failed. Unlike
// UsageLimitError, this does NOT short-circuit finalizeStageOutcome /
// processComments with an early return: the existing retry/escalation
// machinery (StageAttempted, commitWIP, StageRetryIncremented, MaxRetries)
// must still run exactly as it does today for a turn-cap exit — that
// behavior is pre-existing and deliberate (see #1081/#448), and out of scope
// for #1178. This sentinel only changes what feeds the InvocationRecorded
// write, so history/TUI can render the run as incomplete-but-resumable
// rather than as a genuine fault.
type TurnLimitError struct {
	// TerminalReason is the CLI's own terminal_reason field, if present, for logging.
	TerminalReason string
	// NumTurns is the CLI-reported turn count at exit, for logging.
	NumTurns int
}

func (e *TurnLimitError) Error() string {
	return fmt.Sprintf("claude exited: turn limit reached (num_turns=%d)", e.NumTurns)
}

// APIErrorExit signals that a Claude invocation exited because of a
// transient Anthropic-side API error, not because the stage genuinely
// failed. An api_error carrying api_error_status 429 is not this type: it is a
// session/usage limit and is classified as UsageLimitError instead (ADR-1811),
// so only non-429 statuses (5xx, absent, ...) reach APIErrorExit. The stage
// never ran, so this condition must be excluded from max_retries — see
// handleAPIErrorExit in engine/item.go, which is the sole consumer (via
// errors.As).
//
// Deliberately a distinct type from UsageLimitError, not a second value
// recognized by classifyUsageLimitExit itself: UsageLimitError is also the
// trigger, by Go type, for two behaviors that must NOT apply here —
// activateClaudeUsageLimit (engine/item.go, engine/comments.go, forbidden by
// R3 of #1458, since an api_error is per-invocation, not account-wide) and
// the comment-processing circuit breaker bypass (engine/comments.go,
// forbidden by R6's spirit, since exempting api_error from the breaker would
// leave the comment-triggered dispatch path with no bound at all). Being a
// distinct type means neither errors.As(&UsageLimitError{}) check ever
// matches a *APIErrorExit, so both call sites need no changes. See ADR-1458.
type APIErrorExit struct {
	// TerminalReason is the CLI's own terminal_reason field, for logging.
	TerminalReason string
	// NumTurns is the CLI-reported turn count at exit, for logging.
	NumTurns int
	// CostUSD is the CLI-reported cost at exit, for logging.
	CostUSD float64
}

func (e *APIErrorExit) Error() string {
	return fmt.Sprintf("claude exited: transient api_error (terminal_reason=%q, num_turns=%d, cost=$%.4f)", e.TerminalReason, e.NumTurns, e.CostUSD)
}

// AuthFailedError signals that a Claude invocation exited because the worker's
// Claude login is not usable (expired, revoked or missing): the CLI's structured
// "error" field reads "authentication_failed" (ADR 2642). The stage never ran, so
// the exit is excluded from max_retries like the rest of the did-not-run family.
//
// Deliberately distinct from both UsageLimitError and APIErrorExit. APIErrorExit
// is per-invocation and self-resolving (ADR-1458), which is exactly the model
// that made an expired login loop for hours (#2632); UsageLimitError carries a
// deadline and persistence. An auth failure is account-wide and lifts only when a
// probe invocation authenticates or an operator clears it, so it has its own type
// and its own hold (engine/claude_auth_hold.go).
type AuthFailedError struct {
	// Message names the structural field that triggered detection, for logging.
	Message string
	// Held is true for a refusal by the hold's own gate: the invocation was never
	// started (or was refused before it could run), so the error must not
	// re-activate or extend the hold.
	Held bool
}

func (e *AuthFailedError) Error() string {
	if e.Held {
		return "claude dispatch held: Claude authentication failed (account-wide hold)"
	}
	return fmt.Sprintf("claude authentication failed: %s", e.Message)
}

// ResumeFailureError signals that a Claude invocation which resumed an
// existing session (--resume) failed for a reason none of the more specific
// classifiers above caught. Unlike UsageLimitError/APIErrorExit, this does
// NOT imply the stage never ran — a resumed session can fail after real work
// happened — so it must NOT short-circuit finalizeStageOutcome the way the
// did-not-run family does; it follows TurnLimitError's non-short-circuiting
// shape instead (commitWIP, push, InvocationRecorded all still run). It is
// exempted from StageRetryIncremented (mirroring the did-not-run family's
// max_retries exemption) precisely so the mechanism this type exists to
// enable — a guaranteed cold-start attempt once ConsecutiveFailures reaches
// Threshold — cannot itself be starved by the failures it is counting. See
// #1414, ADR-1414.
type ResumeFailureError struct {
	// Cause is the underlying error the CLI exited with.
	Cause error
	// SessionID is the --resume session ID this invocation attempted to
	// resume, for logging.
	SessionID string
	// ConsecutiveFailures is the count of consecutive resume failures for
	// this (issue, stage) session, including this one.
	ConsecutiveFailures int
	// Threshold is the configured MaxResumeFailures value in effect for this
	// invocation, for logging.
	Threshold int
	// Abandoned reports whether this invocation's failure pushed the
	// consecutive count to (or past) Threshold, causing the session pointer
	// to be discarded so the next invocation cold-starts.
	Abandoned bool
}

func (e *ResumeFailureError) Error() string {
	return fmt.Sprintf("claude exited with error while resuming session %s (consecutive failures=%d/%d, abandoned=%t): %v", e.SessionID, e.ConsecutiveFailures, e.Threshold, e.Abandoned, e.Cause)
}

func (e *ResumeFailureError) Unwrap() error {
	return e.Cause
}

// ToolsDeniedError signals that a Claude invocation was blocked from making
// progress because one or more mutating tool calls (Edit, Write, a
// write-capable Bash, etc.) were denied by the CLI's own permission layer —
// a local environment/configuration problem (a stray PreToolUse hook, an
// org/user-level "ask" permission rule with no interactive prompt available,
// etc.), not a genuine defect in the stage's work. See #1523.
//
// Each denial is scoped to the specific command that was denied, not to the
// tool for the rest of the session (confirmed by direct observation in
// #1741: a later, differently-shaped Bash command ran successfully in the
// same session after an earlier one was denied) — so a bound retry that
// reshapes the offending command, or re-runs the step as separate simpler
// commands, is often exactly what resolves it. See adrs/1775-*.md, which
// supersedes ADR-1523's "by strong inference" allowlist reasoning without
// rewriting that ADR.
//
// Structurally unlike UsageLimitError/APIErrorExit: the CLI exits cleanly
// (is_error=false, terminal_reason="completed") and real, committable work
// may have happened before the denial — so this does NOT short-circuit
// finalizeStageOutcome the way the did-not-run family does. It follows
// TurnLimitError/ResumeFailureError's non-short-circuiting shape instead:
// commitWIP, push, and markCommentsSeenByStage all still run, so a
// late-invocation denial never discards earlier valid edits. It IS exempted
// from StageRetryIncremented (mirroring the did-not-run family's max_retries
// exemption), bounded instead by its own independent counter — see
// handleToolsDeniedExit in engine/item.go, the sole consumer (via
// errors.As), and ADR-1523.
type ToolsDeniedError struct {
	// ToolNames lists the distinct tool names the CLI reported as denied
	// (resp.permission_denials[].tool_name), deduplicated, for the R4
	// explanatory comment and for logging. Never empty when this error is
	// constructed.
	ToolNames []string
	// Denials carries one entry per raw denial (not deduplicated), including
	// the command detail decoded from the CLI's tool_input where available
	// (Bash only — see engine's decodeToolCommand). May be nil for a caller
	// that only ever populated ToolNames (e.g. older test fixtures); consumers
	// must degrade to tool-name-only wording when empty rather than assume a
	// command is always present.
	Denials []ToolDenial
}

// ToolDenial is a single denied tool call: the tool name the CLI reported,
// and — when decodable — the specific command that was denied. Command is
// "" when the tool wasn't Bash, or the CLI's tool_input for this denial
// couldn't be decoded; callers must treat that as "no command available,"
// never as an empty command string worth displaying.
type ToolDenial struct {
	ToolName string
	Command  string

	// Path is the raw target path of a denied file-tool call (file_path for
	// Edit/Write/MultiEdit, notebook_path for NotebookEdit; #2301). "" when
	// the tool is not a file tool or the tool_input could not be decoded —
	// never a value worth displaying as empty.
	Path string

	// Ungrantable marks a file-tool denial no allowed_tools rule can change
	// (#2301): the path is inside the invocation's worktree and the allow
	// list Fabrik passed already covers the tool and path, so the CLI's own
	// safety check (e.g. a protected path) must have denied it. It is set by
	// the engine from the structured denial plus Fabrik's own arguments,
	// never from prose. RelPath is the worktree-relative path and CoveredBy
	// the covering allow rule; both are only meaningful when Ungrantable.
	Ungrantable bool
	RelPath     string
	CoveredBy   string
}

func (e *ToolsDeniedError) Error() string {
	return fmt.Sprintf("claude tool call(s) denied by permission configuration: %s", strings.Join(e.ToolNames, ", "))
}

// SkillLoadError signals that the Claude invocation's own configured skill
// demonstrably failed to load at runtime: the stream holds a failed Skill
// tool call for it (tool_result.is_error) and no successful one. For a
// skill-configured stage the skill is the stage's instructions, so a worker
// that never loaded it did none of the stage's work whatever markers it
// printed (#2138, ADR-2138).
//
// Detected structurally from the worker's own tool-call record, never from
// output prose. Unlike the pre-flight skillUnresolvedError (ADR 2137) the
// condition cannot self-heal — resolution already passed — so the engine
// pauses the item for a human instead of retrying. It short-circuits like the
// did-not-run family (the run did none of the stage's work) and is exempt from
// StageRetryIncremented.
type SkillLoadError struct {
	// Skill is the invocation's configured (resolved) skill name.
	Skill string
	// Called is the name the worker passed to the Skill tool, when it differs
	// from Skill (for example the bare name of a qualified configuration).
	Called string
	// ToolUseID is the failed call's tool_use id, for logging.
	ToolUseID string
	// Detail is the failed tool_result's content, collapsed to one line and
	// truncated. It is untrusted model-side text.
	Detail string
}

func (e *SkillLoadError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("skill %q failed to load: %s", e.Skill, e.Detail)
	}
	return fmt.Sprintf("skill %q failed to load", e.Skill)
}

// Kill causes carried by KilledError.
const (
	// KillWallTime is a stage killed because its max_wall_time deadline passed.
	KillWallTime = "wall-time-kill"
	// KillInactivity is a stage killed by the inactivity watchdog (no output).
	KillInactivity = "inactivity-kill"
)

// KilledError wraps the error of an invocation the engine itself killed on a
// timeout (#2170): the wall-time deadline or the inactivity watchdog. Both
// otherwise surface as a generic "claude exited with error", so nothing
// downstream could say why the stage did not complete. It is a pure wrapper —
// Unwrap exposes Err, so every errors.As/errors.Is classification of the wrapped
// error, and the retry accounting built on it, is unchanged.
type KilledError struct {
	// Cause is KillWallTime or KillInactivity.
	Cause string
	// Err is the error the invocation would have returned unwrapped.
	Err error
}

func (e *KilledError) Error() string { return e.Err.Error() }

func (e *KilledError) Unwrap() error { return e.Err }
