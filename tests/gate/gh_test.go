package gate

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func envHas(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

func envKey(env []string, key string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, key+"=") {
			return true
		}
	}
	return false
}

func TestGhCmd_StripsAgentVarsKeepsTheRest(t *testing.T) {
	base := []string{"PATH=/bin", "CLAUDECODE=1", "AI_AGENT=x", "AI_AGENT_FOO=keep", "CLAUDE_CODE_X=keep", "GH_TOKEN=old"}
	c := ghCmd(base, "new", Cmd{Args: []string{"api", "x"}, Session: true, Stdout: nil})
	if c.Name != "gh" || !c.Session || len(c.Args) != 2 {
		t.Fatalf("Cmd fields not preserved: %+v", c)
	}
	for _, k := range []string{"CLAUDECODE", "AI_AGENT"} {
		if envKey(c.Env, k) {
			t.Errorf("%s survived: %v", k, c.Env)
		}
	}
	for _, kv := range []string{"PATH=/bin", "AI_AGENT_FOO=keep", "CLAUDE_CODE_X=keep", "GH_TOKEN=new"} {
		if !envHas(c.Env, kv) {
			t.Errorf("%s missing: %v", kv, c.Env)
		}
	}
	if envHas(c.Env, "GH_TOKEN=old") {
		t.Error("old token survived")
	}
	if !envHas(base, "CLAUDECODE=1") {
		t.Error("ghCmd mutated its input env")
	}
}

func TestGhCmd_EmptyTokenLeavesAmbientIdentity(t *testing.T) {
	c := ghCmd([]string{"GH_TOKEN=ambient", "CLAUDECODE=1"}, "", Cmd{})
	if !envHas(c.Env, "GH_TOKEN=ambient") || envKey(c.Env, "CLAUDECODE") {
		t.Fatalf("env = %v", c.Env)
	}
}

func TestGhCmd_NilEnvInheritsProcessEnvironment(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("GHCMD_MARKER", "yes")
	c := ghCmd(nil, "", Cmd{})
	if c.Env == nil || !envHas(c.Env, "GHCMD_MARKER=yes") || !envKey(c.Env, "PATH") {
		t.Fatalf("nil env must inherit os.Environ(), got %d entries", len(c.Env))
	}
	if envKey(c.Env, "CLAUDECODE") {
		t.Fatal("CLAUDECODE survived")
	}
}

func TestGhCmd_NeutralisedKeepsAgentVars(t *testing.T) {
	ghKeepAgentEnvForTest = true
	defer func() { ghKeepAgentEnvForTest = false }()
	c := ghCmd([]string{"CLAUDECODE=1"}, "t", Cmd{})
	if !envHas(c.Env, "CLAUDECODE=1") {
		t.Fatal("neutralised seam should keep CLAUDECODE")
	}
}

// Through the real OSExec and a fake gh that prints the hint on stderr when an
// agent variable reaches it, the call sites' stdout is clean.
func fakeGHOnPath(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake gh")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
if [ -n "${CLAUDECODE+x}" ] || [ -n "${AI_AGENT+x}" ]; then
  echo "hint: if you need to wait for this pull request, use gh event listen" >&2
fi
printf '4321'
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestGhCmd_RealExecAgentSessionGetsCleanOutput(t *testing.T) {
	fakeGHOnPath(t)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("AI_AGENT", "1")
	g := &Gate{Exec: OSExec{}, Env: os.Environ()}
	so, se, res := output(context.Background(), g.Exec, ghCmd(g.Env, "tok", Cmd{Args: []string{"pr", "view"}}))
	if res.ExitCode != 0 || so != "4321" || se != "" {
		t.Fatalf("stdout=%q stderr=%q res=%+v", so, se, res)
	}

	// Non-vacuity: neutralised, the hint appears (on stderr, never in stdout).
	ghKeepAgentEnvForTest = true
	defer func() { ghKeepAgentEnvForTest = false }()
	_, se, _ = output(context.Background(), g.Exec, ghCmd(g.Env, "tok", Cmd{Args: []string{"pr", "view"}}))
	if !strings.Contains(se, "hint:") {
		t.Fatalf("neutralised run should show the hint, stderr=%q", se)
	}
}

// Each converted call site hands the Commander a sanitised environment.
func TestGhCallSites_SeeSanitisedEnv(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("AI_AGENT", "1")
	var seen []Cmd
	x := recordingExec{onRun: func(c Cmd) Result {
		seen = append(seen, c)
		if c.Stdout != nil {
			c.Stdout.Write([]byte("5000\n"))
		}
		return Result{}
	}}
	g := &Gate{Exec: x, Env: os.Environ(), Cfg: Config{}}
	if _, _, err := g.GraphQLBudgetRemaining(context.Background(), "tok"); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 {
		t.Fatal("no gh call observed")
	}
	for _, c := range seen {
		if c.Name != "gh" || envKey(c.Env, "CLAUDECODE") || envKey(c.Env, "AI_AGENT") || !envHas(c.Env, "GH_TOKEN=tok") {
			t.Errorf("bad cmd env: %+v", c)
		}
	}
}

type recordingExec struct{ onRun func(Cmd) Result }

func (r recordingExec) Run(_ context.Context, c Cmd) Result { return r.onRun(c) }
func (r recordingExec) Start(Cmd) error                     { return nil }
