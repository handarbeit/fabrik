package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

// ghShimFixture is a real shim in a temp bed in front of a fake `gh` that
// prints what the real one would see: its argv one per line, its stdin, and
// the GH_TOKEN/GITHUB_TOKEN it was started with.
type ghShimFixture struct {
	t         *testing.T
	eng       *Engine
	tokenFile string
	binDir    string
	logMu     sync.Mutex
	logs      []string
}

const fakeGHScript = `#!/bin/sh
echo "TOKEN=$GH_TOKEN"
echo "GITHUB_TOKEN=$GITHUB_TOKEN"
for a in "$@"; do echo "ARG=$a"; done
if [ -n "$FAKE_GH_STDIN" ]; then echo "STDIN=$(cat)"; fi
exit ${FAKE_GH_EXIT:-0}
`

func newGHShimFixture(t *testing.T, spawnToken string) *ghShimFixture {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	// Paths with a space and a quote prove the script quoting.
	root := filepath.Join(t.TempDir(), "bed with space and 'quote'")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "gh"), []byte(fakeGHScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	f := &ghShimFixture{t: t, binDir: binDir}
	f.eng = testEngine(t, &mockGitHubClient{}, &mockClaudeInvoker{})
	f.eng.fabrikDir = root
	f.eng.hostClient = gh.NewClient(spawnToken)
	f.eng.SetLogSinkForTest(func(_ int, _, msg string) {
		f.logMu.Lock()
		f.logs = append(f.logs, msg)
		f.logMu.Unlock()
	})
	f.tokenFile = AppGitTokenPath(root)

	oldDir, oldFn, oldTok := claudeGHShimDir, claudeGHTokenOverrideFn, claudeGHToken
	t.Cleanup(func() { claudeGHShimDir, claudeGHTokenOverrideFn, claudeGHToken = oldDir, oldFn, oldTok })
	claudeGHShimDir = ""
	claudeGHToken = ""
	claudeGHTokenOverrideFn = f.eng.hostClient.Token
	return f
}

func (f *ghShimFixture) logText() string {
	f.logMu.Lock()
	defer f.logMu.Unlock()
	return strings.Join(f.logs, "\n")
}

// setUp installs the shim the way Run() does.
func (f *ghShimFixture) setUp() { f.eng.setUpGHShim(f.tokenFile) }

// run starts `gh args...` the way a worker's Bash tool would: through sh, with
// the worker environment buildClaudeEnv produces.
func (f *ghShimFixture) run(stdin string, extraEnv []string, args ...string) (stdout, stderr string, code int, err error) {
	f.t.Helper()
	base := os.Environ()
	env := mergeEnv(base, buildClaudeEnv(envTestStage(), envTestIssue(), "/work", InvokeOptions{}, base))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", append([]string{"-c", `exec gh "$@"`, "sh"}, args...)...)
	cmd.Env = append(env, extraEnv...)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
		cmd.Env = append(cmd.Env, "FAKE_GH_STDIN=1")
	}
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code, err = ee.ExitCode(), nil
	}
	if ctx.Err() != nil {
		f.t.Fatalf("gh hung past the deadline (stderr %q)", se.String())
	}
	return so.String(), se.String(), code, err
}

func tokenSeen(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(l, "TOKEN="); ok {
			return v
		}
	}
	return ""
}

// SC-001/SC-006: a gh started AFTER a rotation sees the new token, and the same
// scenario with the shim neutralised does not.
func TestGHShim_ChildStartedAfterRotationSeesNewToken(t *testing.T) {
	f := newGHShimFixture(t, "spawn-token")
	if err := writeAppGitToken(f.tokenFile, "tokenA"); err != nil {
		t.Fatal(err)
	}
	f.setUp()
	if claudeGHShimDir == "" {
		t.Fatal("shim not installed")
	}

	out, _, _, err := f.run("", nil, "pr", "view")
	if err != nil {
		t.Fatal(err)
	}
	if got := tokenSeen(out); got != "tokenA" {
		t.Fatalf("before rotation gh saw %q, want tokenA", got)
	}
	if !strings.Contains(out, "GITHUB_TOKEN=tokenA") {
		t.Errorf("GITHUB_TOKEN not exported from the file: %q", out)
	}

	if err := writeAppGitToken(f.tokenFile, "tokenB"); err != nil {
		t.Fatal(err)
	}
	out, _, _, _ = f.run("", nil, "pr", "view")
	if got := tokenSeen(out); got != "tokenB" {
		t.Fatalf("after rotation a later gh saw %q, want tokenB (the worker's spawn-time env still says tokenA/spawn-token)", got)
	}
}

func TestGHShim_NeutralisedShimDoesNotSeeRotation(t *testing.T) {
	f := newGHShimFixture(t, "spawn-token")
	f.eng.shimDisabledForTest = true
	if err := writeAppGitToken(f.tokenFile, "tokenB"); err != nil {
		t.Fatal(err)
	}
	f.setUp()
	if claudeGHShimDir != "" {
		t.Fatal("neutralised engine still installed a shim")
	}
	out, _, _, _ := f.run("", nil)
	if got := tokenSeen(out); got != "spawn-token" {
		t.Fatalf("without the shim gh saw %q, want the stale spawn-time token (non-vacuity)", got)
	}
}

// R2: every unusable token source falls back to the inherited token, never
// hangs, writes exactly one stderr line naming the problem and never prints a
// token.
func TestGHShim_FallsBackWithOneLine(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, path string)
		want  string
	}{
		{"missing", func(t *testing.T, p string) {}, "missing or unreadable"},
		{"empty", func(t *testing.T, p string) { os.WriteFile(p, nil, 0o600) }, "is empty"},
		{"directory", func(t *testing.T, p string) { os.MkdirAll(p, 0o700) }, "missing or unreadable"},
		{"fifo", func(t *testing.T, p string) {
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		}, "missing or unreadable"},
		{"unreadable", func(t *testing.T, p string) {
			if os.Getuid() == 0 {
				t.Skip("root reads everything")
			}
			os.WriteFile(p, []byte("file-secret"), 0o000)
		}, "missing or unreadable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newGHShimFixture(t, "spawn-token")
			if err := os.MkdirAll(filepath.Dir(f.tokenFile), 0o700); err != nil {
				t.Fatal(err)
			}
			f.setUp() // the shim needs no file at install time
			tc.setup(t, f.tokenFile)

			out, errOut, _, err := f.run("", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := tokenSeen(out); got != "spawn-token" {
				t.Errorf("fallback token = %q, want the inherited spawn-token", got)
			}
			lines := strings.Split(strings.TrimRight(errOut, "\n"), "\n")
			if len(lines) != 1 || !strings.Contains(lines[0], tc.want) || !strings.Contains(lines[0], f.tokenFile) {
				t.Errorf("stderr = %q, want exactly one line naming %q and the file", errOut, tc.want)
			}
			for _, secret := range []string{"spawn-token", "file-secret"} {
				if strings.Contains(errOut, secret) {
					t.Errorf("stderr leaks a token: %q", errOut)
				}
			}
		})
	}
}

func TestGHShim_PassesArgsStdinAndExitCodeThrough(t *testing.T) {
	f := newGHShimFixture(t, "spawn-token")
	if err := writeAppGitToken(f.tokenFile, "tokenA"); err != nil {
		t.Fatal(err)
	}
	f.setUp()
	out, _, code, err := f.run("piped input", []string{"FAKE_GH_EXIT=7"}, "api", "--jq", `.a b`, "it's", "$HOME", "")
	if err != nil {
		t.Fatal(err)
	}
	if code != 7 {
		t.Errorf("exit code = %d, want 7", code)
	}
	for _, want := range []string{"ARG=api", "ARG=--jq", "ARG=.a b", "ARG=it's", "ARG=$HOME", "STDIN=piped input"} {
		if !strings.Contains(out, want) {
			t.Errorf("gh output missing %q:\n%s", want, out)
		}
	}
}

// R3: with no shim installed (PAT mode) buildClaudeEnv emits no PATH entry and
// a worker's PATH is whatever it inherited.
func TestBuildClaudeEnv_PATMode_PathUntouched(t *testing.T) {
	oldDir := claudeGHShimDir
	t.Cleanup(func() { claudeGHShimDir = oldDir })
	claudeGHShimDir = ""
	base := []string{"PATH=/usr/bin:/bin", "HOME=/h"}
	overrides := buildClaudeEnv(envTestStage(), envTestIssue(), "/work", InvokeOptions{}, base)
	for _, kv := range overrides {
		if strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "PATH") && !strings.Contains(kv, "=") {
			t.Errorf("PAT-mode overrides touch PATH: %q", kv)
		}
	}
	if v, _ := envLookup(mergeEnv(base, overrides), "PATH"); v != "/usr/bin:/bin" {
		t.Errorf("worker PATH = %q, want the inherited value", v)
	}
}

func TestBuildClaudeEnv_AppMode_ShimFirstOnPath(t *testing.T) {
	oldDir := claudeGHShimDir
	t.Cleanup(func() { claudeGHShimDir = oldDir })
	claudeGHShimDir = "/bed/.fabrik/state/gh-shim"

	base := []string{"PATH=/usr/bin:/bin"}
	before := append([]string(nil), base...)
	env := mergeEnv(base, buildClaudeEnv(envTestStage(), envTestIssue(), "/work", InvokeOptions{}, base))
	if v, _ := envLookup(env, "PATH"); v != "/bed/.fabrik/state/gh-shim:/usr/bin:/bin" {
		t.Errorf("PATH = %q, want the shim dir first", v)
	}
	if strings.Join(base, "\x00") != strings.Join(before, "\x00") {
		t.Errorf("the daemon's own environment was mutated: %v", base)
	}
	if v, _ := envLookup(mergeEnv(nil, buildClaudeEnv(envTestStage(), envTestIssue(), "/work", InvokeOptions{}, nil)), "PATH"); v != "/bed/.fabrik/state/gh-shim" {
		t.Errorf("with no inherited PATH, PATH = %q, want just the shim dir", v)
	}
}

func TestResolveRealGH(t *testing.T) {
	root := t.TempDir()
	shimDir := filepath.Join(root, "shim")
	realDir := filepath.Join(root, "real")
	for _, d := range []string{shimDir, realDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir string, mode os.FileMode) {
		if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(shimDir, 0o755)
	write(realDir, 0o755)

	path := strings.Join([]string{shimDir, realDir}, string(os.PathListSeparator))
	if got := resolveRealGH(path, shimDir); got != filepath.Join(realDir, "gh") {
		t.Errorf("resolved %q, want the gh outside the shim dir", got)
	}
	// A symlink into the shim dir, from a PATH entry, is the shim too.
	linkDir := filepath.Join(root, "link")
	os.MkdirAll(linkDir, 0o755)
	if err := os.Symlink(filepath.Join(shimDir, "gh"), filepath.Join(linkDir, "gh")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if got := resolveRealGH(linkDir, shimDir); got != "" {
		t.Errorf("resolved %q through a symlink to the shim; want none", got)
	}
	if got := resolveRealGH(shimDir, shimDir); got != "" {
		t.Errorf("resolved %q with only the shim on PATH; want none", got)
	}
	// Not executable: skipped.
	os.Remove(filepath.Join(realDir, "gh"))
	write(realDir, 0o644)
	if got := resolveRealGH(realDir, shimDir); got != "" {
		t.Errorf("resolved non-executable %q", got)
	}
}

// With no gh on PATH there is no shim and no PATH change (the missing tool
// must not break worker spawn); the condition is logged once.
func TestSetUpGHShim_NoGHOnPath_NoShim(t *testing.T) {
	f := newGHShimFixture(t, "spawn-token")
	t.Setenv("PATH", t.TempDir())
	f.setUp()
	if claudeGHShimDir != "" {
		t.Errorf("shim dir %q set although gh was not found", claudeGHShimDir)
	}
	if n := strings.Count(f.logText(), "gh CLI not found"); n != 1 {
		t.Errorf("logged the missing gh %d times, want 1:\n%s", n, f.logText())
	}
}

func TestSetUpGHShim_IdempotentAndWrittenAtomically0755(t *testing.T) {
	f := newGHShimFixture(t, "spawn-token")
	f.setUp()
	path := filepath.Join(claudeGHShimDir, "gh")
	first, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if first.Mode().Perm() != 0o755 {
		t.Errorf("shim mode = %o, want 755", first.Mode().Perm())
	}
	f.setUp()
	second, _ := os.Stat(path)
	if !os.SameFile(first, second) {
		t.Error("an unchanged shim was rewritten")
	}
	if entries, _ := os.ReadDir(claudeGHShimDir); len(entries) != 1 {
		t.Errorf("temp files left behind in the shim dir: %v", entries)
	}
}

// R4: a worker spawn under 10 minutes of life triggers one bounded refresh and
// carries the new token; the threshold is passed through, not hard-wired here.
func TestWorkerGHToken_RefreshesOnceAndRewritesFile(t *testing.T) {
	f := newGHShimFixture(t, "old-token")
	f.eng.appTokenFile = f.tokenFile
	calls := 0
	var gotMin time.Duration
	f.eng.ghTokenFreshen = func(min time.Duration) (bool, error) {
		calls++
		gotMin = min
		f.eng.hostClient.SetToken("new-token")
		return true, nil
	}
	if got := f.eng.workerGHToken(); got != "new-token" {
		t.Fatalf("worker token = %q, want the refreshed token", got)
	}
	if calls != 1 || gotMin != 10*time.Minute {
		t.Errorf("freshener called %d times with %v, want once with 10m", calls, gotMin)
	}
	if data, _ := os.ReadFile(f.tokenFile); string(data) != "new-token" {
		t.Errorf("token file not rewritten synchronously after the refresh")
	}
	if fi, _ := os.Stat(f.tokenFile); fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %o, want 600", fi.Mode().Perm())
	}
}

func TestWorkerGHToken_NoRefreshNeeded(t *testing.T) {
	f := newGHShimFixture(t, "live-token")
	f.eng.appTokenFile = f.tokenFile
	f.eng.ghTokenFreshen = func(time.Duration) (bool, error) { return false, nil }
	if got := f.eng.workerGHToken(); got != "live-token" {
		t.Errorf("token = %q", got)
	}
	if _, err := os.Stat(f.tokenFile); !os.IsNotExist(err) {
		t.Errorf("token file written although nothing was refreshed")
	}
}

func TestWorkerGHToken_FailedRefreshStillSpawnsAndIsLoggedOnce(t *testing.T) {
	f := newGHShimFixture(t, "current-token")
	calls := 0
	f.eng.ghTokenFreshen = func(time.Duration) (bool, error) {
		calls++
		return false, errors.New("minting installation token: 502")
	}
	if got := f.eng.workerGHToken(); got != "current-token" {
		t.Errorf("token = %q, want the current token despite the failed refresh", got)
	}
	if calls != 1 {
		t.Errorf("freshener called %d times, want 1 (no retry loop)", calls)
	}
	if n := strings.Count(f.logText(), "refreshing the installation token before a worker spawn failed"); n != 1 {
		t.Errorf("failure logged %d times, want 1:\n%s", n, f.logText())
	}
	if strings.Contains(f.logText(), "current-token") {
		t.Error("log leaks the token")
	}
}

// R5/FR-006/SC-005: the token is never in the shim text, a log line or the
// shim's argv, and lives only in the 0600 file (and the exec'd gh's env).
func TestGHShim_TokenNeverInShimLogsOrArgv(t *testing.T) {
	const secret = "ghs_SENTINEL_9f3a1c_do_not_leak"
	f := newGHShimFixture(t, secret)
	f.eng.appTokenFile = f.tokenFile
	if err := writeAppGitToken(f.tokenFile, secret); err != nil {
		t.Fatal(err)
	}
	f.setUp()
	f.eng.ghTokenFreshen = func(time.Duration) (bool, error) { return true, nil }
	f.eng.workerGHToken()
	f.eng.ghTokenFreshen = func(time.Duration) (bool, error) { return false, errors.New("boom") }
	f.eng.workerGHToken()

	script, err := os.ReadFile(filepath.Join(claudeGHShimDir, "gh"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(script), secret) || strings.Contains(string(script), "set -x") {
		t.Error("shim text carries the token or traces")
	}
	if strings.Contains(f.logText(), secret) {
		t.Errorf("engine log leaks the token:\n%s", f.logText())
	}
	// The wrapper's own command line (what ps shows) carries only paths.
	if strings.Contains(buildGHShimScript(f.tokenFile, "/real/gh"), secret) {
		t.Error("script builder embeds the token")
	}
	out, errOut, _, _ := f.run("", nil, "auth", "status")
	if strings.Contains(errOut, secret) {
		t.Error("shim stderr leaks the token")
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "ARG=") && strings.Contains(l, secret) {
			t.Errorf("token reached gh's argv: %q", l)
		}
	}
	if fi, _ := os.Stat(f.tokenFile); fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %o, want 600", fi.Mode().Perm())
	}
}
