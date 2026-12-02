package engine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/handarbeit/fabrik/internal/claudeerr"
)

// authFailedErrorValue is the CLI's structured "error" value for an invocation
// whose Claude login is unusable (expired, revoked or absent). It is observed on
// the stream's assistant line (a synthetic assistant message carrying
// "error":"authentication_failed", "is_api_error_message":true), captured live
// against an empty CLAUDE_CONFIG_DIR (engine/testdata/
// auth_failed_not_logged_in_stream.jsonl); the Agent SDK typings also place the
// field on the message, not on the result line. ADR 2642.
const authFailedErrorValue = "authentication_failed"

// authFailedResultTexts are the CLI's own result strings for an unusable login.
// They are consulted only by the narrow fallback of classifyAuthFailure (no
// structured field anywhere in the stream), never for assistant text a stage
// wrote.
var authFailedResultTexts = []string{
	"failed to authenticate",
	"login reached its time limit",
	"not logged in",
}

// lenientString decodes a JSON string tolerantly: parseClaudeJSON discards the
// whole result object on any unmarshal error, so a wrongly typed value must read
// as "" instead of erasing every classification (the apiErrorStatus discipline).
type lenientString string

// UnmarshalJSON implements json.Unmarshaler. It never returns an error.
func (s *lenientString) UnmarshalJSON(b []byte) error {
	var v string
	if err := json.Unmarshal(b, &v); err != nil {
		*s = ""
		return nil
	}
	*s = lenientString(v)
	return nil
}

// classifyAuthFailure decides whether a non-zero Claude exit is an
// authentication failure (ADR 2642). Structural only: the order is
//
//  1. the result object's own "error" field, then
//  2. the top-level "error" key of any assistant or result stream line (where the
//     CLI actually puts it today) — message content is never read, so stage prose
//     cannot match, and the check is a JSON key lookup, never a substring scan;
//  3. only when neither structured field appears anywhere in the stream, the
//     CLI's own result text, and only for an is_error result with num_turns <= 1
//     (an auth failure ends the invocation at once).
//
// usage is this invocation's own (invocationGuardUsage, #1949): the same
// real-work guard as the other classifiers — an invocation that consumed turns
// and cost is never an auth failure, whatever the stream says.
func classifyAuthFailure(resp claudeResponse, rawOutput []byte, usage TokenUsage) (msg string, detected bool) {
	if usage.TurnsUsed > 0 && usage.CostUSD > 0 {
		return "", false
	}
	if string(resp.Error) == authFailedErrorValue {
		return fmt.Sprintf("result error=%q", authFailedErrorValue), true
	}
	structured, found := scanStreamErrorKey(rawOutput)
	if structured {
		if found {
			return fmt.Sprintf("stream error=%q", authFailedErrorValue), true
		}
		return "", false
	}
	if resp.Error != "" {
		// The result carried a structured error that is not an auth failure.
		return "", false
	}
	if resp.IsError && resp.NumTurns <= 1 {
		text := strings.ToLower(resp.Result)
		for _, needle := range authFailedResultTexts {
			if strings.Contains(text, needle) {
				return "result text (no structured error field; is_error, num_turns<=1)", true
			}
		}
	}
	return "", false
}

// scanStreamErrorKey reports whether any assistant/result line of the raw NDJSON
// carries a top-level "error" key at all (present), and whether one of them is
// authFailedErrorValue (found). Only the key is decoded; message content is not.
func scanStreamErrorKey(rawOutput []byte) (present, found bool) {
	scanner := bufio.NewScanner(bytes.NewReader(rawOutput))
	scanner.Buffer(make([]byte, 0, 64*1024), len(rawOutput)+1)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || !bytes.Contains(line, []byte(`"error"`)) {
			continue
		}
		var env struct {
			Type  string        `json:"type"`
			Error lenientString `json:"error"`
		}
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}
		if env.Type != "assistant" && env.Type != "result" {
			continue
		}
		if env.Error == "" {
			continue
		}
		present = true
		if string(env.Error) == authFailedErrorValue {
			found = true
		}
	}
	return present, found
}

// claudeAuthFailedError aliases the leaf-package type, like its siblings.
type claudeAuthFailedError = claudeerr.AuthFailedError
