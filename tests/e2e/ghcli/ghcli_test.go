package ghcli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeGH puts a POSIX `gh` on PATH. It prints a hint on stderr whenever
// CLAUDECODE or AI_AGENT is set (keyed on the variables, not the hint's
// wording), prints $FAKE_STDOUT on stdout, and exits with $FAKE_EXIT after
// writing $FAKE_STDERR to stderr.
func fakeGH(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake gh")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
if [ -n "${CLAUDECODE+x}" ] || [ -n "${AI_AGENT+x}" ]; then
  echo "hint: if you need to wait for this pull request, use this instead of polling: gh event listen" >&2
fi
[ -n "$FAKE_STDERR" ] && echo "$FAKE_STDERR" >&2
printf '%s' "$FAKE_STDOUT"
[ "$GH_TOKEN" = "" ] || printf ' token=%s' "$GH_TOKEN" > "$FAKE_TOKEN_FILE"
exit "${FAKE_EXIT:-0}"
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_TOKEN_FILE", filepath.Join(dir, "token"))
	t.Setenv("FAKE_STDOUT", "https://github.com/o/r/pull/12")
}

func setAgent(t *testing.T, claude, agent bool) {
	t.Helper()
	// t.Setenv registers restoration; Unsetenv after it removes the variable.
	for name, on := range map[string]bool{"CLAUDECODE": claude, "AI_AGENT": agent} {
		t.Setenv(name, "1")
		if !on {
			os.Unsetenv(name)
		}
	}
}

func TestRun_StdoutOnlyWhateverTheSession(t *testing.T) {
	fakeGH(t)
	for _, tc := range []struct{ claude, agent bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		setAgent(t, tc.claude, tc.agent)
		out, err := Run("tok", "pr", "view")
		if err != nil || out != "https://github.com/o/r/pull/12" {
			t.Fatalf("claude=%v agent=%v: out=%q err=%v", tc.claude, tc.agent, out, err)
		}
	}
}

func TestRun_SuccessDropsStderrWarnings(t *testing.T) {
	fakeGH(t)
	setAgent(t, false, false)
	t.Setenv("FAKE_STDERR", "warning: something")
	out, err := Run("tok", "pr", "view")
	if err != nil || out != "https://github.com/o/r/pull/12" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestRun_FailureCarriesStderr(t *testing.T) {
	fakeGH(t)
	setAgent(t, false, false)
	t.Setenv("FAKE_STDERR", "gh: Not Found (HTTP 404)")
	t.Setenv("FAKE_EXIT", "1")
	out, err := Run("tok", "api", "x")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(out, "HTTP 404") {
		t.Fatalf("failure output lost stderr: %q", out)
	}
}

func TestRun_TokenIsSet(t *testing.T) {
	fakeGH(t)
	setAgent(t, false, false)
	t.Setenv("GH_TOKEN", "ambient")
	if _, err := Run("explicit", "x"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(os.Getenv("FAKE_TOKEN_FILE"))
	if !strings.Contains(string(b), "token=explicit") {
		t.Fatalf("token file = %q", b)
	}
}

func TestEnv(t *testing.T) {
	base := []string{"PATH=/bin", "CLAUDECODE=1", "AI_AGENT=x", "AI_AGENT_FOO=keep", "CLAUDE_CODE_X=keep", "GH_TOKEN=old", "HOME=/h"}
	got := Env(base, "new")
	has := func(kv string) bool {
		for _, e := range got {
			if e == kv {
				return true
			}
		}
		return false
	}
	for _, k := range []string{"CLAUDECODE=1", "AI_AGENT=x", "GH_TOKEN=old"} {
		if has(k) {
			t.Errorf("%s survived: %v", k, got)
		}
	}
	for _, k := range []string{"PATH=/bin", "AI_AGENT_FOO=keep", "CLAUDE_CODE_X=keep", "HOME=/h", "GH_TOKEN=new"} {
		if !has(k) {
			t.Errorf("%s missing: %v", k, got)
		}
	}
	if len(base) != 7 || base[1] != "CLAUDECODE=1" {
		t.Error("Env mutated its input")
	}
}

func TestEnv_NilBaseInheritsProcessEnvironment(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("GHCLI_MARKER", "yes")
	got := Env(nil, "t")
	var marker, claude bool
	for _, e := range got {
		marker = marker || e == "GHCLI_MARKER=yes"
		claude = claude || strings.HasPrefix(e, "CLAUDECODE=")
	}
	if !marker || claude {
		t.Fatalf("marker=%v claude=%v", marker, claude)
	}
}

// Non-vacuity: with the fix neutralised the same assertions must fail.
func TestRun_NeutralisedMergeLeaksHint(t *testing.T) {
	fakeGH(t)
	setAgent(t, false, false)
	t.Setenv("FAKE_STDERR", "warning: something")
	defer SetNeutralisedForTest(true, false)()
	out, _ := Run("tok", "pr", "view")
	if out == "https://github.com/o/r/pull/12" {
		t.Fatal("merged streams should have leaked stderr into the value")
	}
}

func TestRun_NeutralisedKeepAgentEnvTriggersHint(t *testing.T) {
	fakeGH(t)
	setAgent(t, true, true)
	defer SetNeutralisedForTest(true, true)()
	out, _ := Run("tok", "pr", "view")
	if !strings.Contains(out, "hint:") {
		t.Fatalf("expected hint with stripping off, got %q", out)
	}
	for _, e := range func() []string { return Env(nil, "t") }() {
		if strings.HasPrefix(e, "CLAUDECODE=") {
			return
		}
	}
	t.Fatal("Env should keep CLAUDECODE when neutralised")
}
