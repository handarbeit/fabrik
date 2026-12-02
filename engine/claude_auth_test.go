package engine

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func authFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/auth_failed_not_logged_in_stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestInterpretClaudeResult_AuthFailedFixture is the full-pipeline check on the
// live-captured stream: the field is on the assistant line, the process exits
// non-zero.
func TestInterpretClaudeResult_AuthFailedFixture(t *testing.T) {
	completed, err := interpretRaw(t, string(authFixture(t)))
	if completed {
		t.Fatal("completed = true")
	}
	var authErr *claudeAuthFailedError
	if err == nil || !errors.As(err, &authErr) {
		t.Fatalf("want *claudeAuthFailedError, got %v", err)
	}
	if authErr.Held {
		t.Error("Held must be false for a classified failure")
	}
	var apiErr *claudeAPIErrorExit
	if errors.As(err, &apiErr) {
		t.Error("an auth failure must not be a transient api_error")
	}
	var limitErr *claudeUsageLimitError
	if errors.As(err, &limitErr) {
		t.Error("an auth failure must not be a usage limit")
	}
}

func TestClassifyAuthFailure(t *testing.T) {
	tests := []struct {
		name  string
		resp  claudeResponse
		raw   string
		usage TokenUsage
		want  bool
	}{
		{"result error field", claudeResponse{Error: "authentication_failed", TerminalReason: "api_error"}, "", TokenUsage{}, true},
		{"assistant line error key", claudeResponse{TerminalReason: "api_error"},
			`{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]},"error":"authentication_failed"}`, TokenUsage{}, true},
		{"real work guard", claudeResponse{Error: "authentication_failed"}, "", TokenUsage{TurnsUsed: 5, CostUSD: 1}, false},
		{"other structured error does not fall back to text",
			claudeResponse{IsError: true, NumTurns: 1, Result: "Failed to authenticate: this login reached its time limit"},
			`{"type":"assistant","error":"rate_limit"}`, TokenUsage{}, false},
		{"text fallback with no structured field", claudeResponse{IsError: true, NumTurns: 1, Result: "Failed to authenticate: this login reached its time limit"}, "", TokenUsage{}, true},
		{"text fallback needs is_error", claudeResponse{NumTurns: 1, Result: "Failed to authenticate"}, "", TokenUsage{}, false},
		{"text fallback needs num_turns<=1", claudeResponse{IsError: true, NumTurns: 4, Result: "Failed to authenticate"}, "", TokenUsage{}, false},
		{"5xx api_error is not auth", claudeResponse{TerminalReason: "api_error", APIErrorStatus: 503}, "", TokenUsage{}, false},
		{"429 is not auth", claudeResponse{TerminalReason: "api_error", APIErrorStatus: 429}, "", TokenUsage{}, false},
		{
			// Stage-written prose that mentions the value must never trigger it.
			name: "prose in assistant message content",
			resp: claudeResponse{TerminalReason: "api_error"},
			raw:  `{"type":"assistant","message":{"content":[{"type":"text","text":"the error was \"error\":\"authentication_failed\" here"}]}}`,
		},
		{"error key on a tool line is ignored", claudeResponse{TerminalReason: "api_error"}, `{"type":"user","error":"authentication_failed"}`, TokenUsage{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, got := classifyAuthFailure(tt.resp, []byte(tt.raw), tt.usage)
			if got != tt.want {
				t.Fatalf("detected = %v, want %v (%q)", got, tt.want, msg)
			}
		})
	}
}

// A mistyped "error" must not erase the rest of the result object.
func TestClaudeResponseErrorFieldDecodesLeniently(t *testing.T) {
	resp, ok := parseClaudeJSON([]byte(`{"type":"result","is_error":true,"terminal_reason":"api_error","error":{"x":1},"result":"hi"}`))
	if !ok || resp.TerminalReason != "api_error" || resp.Error != "" {
		t.Fatalf("ok=%v resp=%+v", ok, resp)
	}
}

// A 5xx api_error still takes today's path through the full pipeline.
func TestInterpretClaudeResult_5xxStillTransient(t *testing.T) {
	raw := `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error_status":503,"num_turns":1,"total_cost_usd":0,"result":"overloaded"}`
	_, err := interpretRaw(t, raw)
	var apiErr *claudeAPIErrorExit
	if err == nil || !errors.As(err, &apiErr) {
		t.Fatalf("want *claudeAPIErrorExit, got %v", err)
	}
	if strings.Contains(err.Error(), "authentication") {
		t.Errorf("err = %v", err)
	}
}

// A resumed session failing auth must not touch the resume-failure counter.
func TestInterpretClaudeResult_AuthFailedLeavesResumeCounterAlone(t *testing.T) {
	sess := t.TempDir() + "/sess"
	_, _, _, err := interpretClaudeResult(t.Context(), 1, authFixture(t), errors.New("exit status 1"), false, sess, t.TempDir(), "11111111-1111-1111-1111-111111111111", 2, -1)
	var authErr *claudeAuthFailedError
	if err == nil || !errors.As(err, &authErr) {
		t.Fatalf("want auth error, got %v", err)
	}
	if n := readResumeFailureCount(sess); n != 0 {
		t.Errorf("resume-failure count = %d, want 0", n)
	}
}
