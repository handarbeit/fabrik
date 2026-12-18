// Package ghcli is the one sanctioned way the live e2e harness starts gh
// (#2681, ADR 2681).
//
// It is an untagged package (like awaitvisible, inconclusive and registry) so
// its unit tests and the bypass scan run in plain `go test ./...`; the
// e2e-tagged harness only holds thin wrappers.
//
// Two rules, both introduced by gh 2.105, which prints an agent hint on stderr
// after PR commands whenever CLAUDECODE or AI_AGENT is in its environment:
//
//   - gh runs with exactly those two variables removed (AgentVars). Every other
//     variable is kept, including look-alikes such as AI_AGENT_FOO.
//   - a successful run returns stdout only. stderr never reaches a parsed
//     value. A failed run returns stdout+stderr in out, because failure-path
//     callers match stderr-only text (HTTP 404, HTTP 502, Bad Gateway, …).
package ghcli

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
)

// AgentVars are the exact variable names gh 2.105+ reacts to. Extending the
// list for a later gh release is a one-line change.
var AgentVars = []string{"CLAUDECODE", "AI_AGENT"}

var (
	mergeStreams bool // neutralisation: the old CombinedOutput behaviour
	keepAgentEnv bool // neutralisation: do not strip AgentVars
)

// SetNeutralisedForTest reproduces the pre-#2681 behaviour (merged output
// and/or unstripped environment) so tests can show they fail without the fix.
// It returns the function that restores production behaviour. Not for use from
// parallel tests.
func SetNeutralisedForTest(merge, keepAgent bool) (restore func()) {
	pm, pk := mergeStreams, keepAgentEnv
	mergeStreams, keepAgentEnv = merge, keepAgent
	return func() { mergeStreams, keepAgentEnv = pm, pk }
}

// Env builds the gh subprocess environment from base (os.Environ() when base is
// nil) with AgentVars removed by exact name and GH_TOKEN set to token.
func Env(base []string, token string) []string {
	if base == nil {
		base = os.Environ()
	}
	drop := map[string]bool{}
	if !keepAgentEnv {
		for _, k := range AgentVars {
			drop[k] = true
		}
	}
	drop["GH_TOKEN"] = true
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if i := strings.IndexByte(kv, '='); i >= 0 && drop[kv[:i]] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GH_TOKEN="+token)
}

// Run runs `gh args...` with the sanitised environment and token. On success
// it returns stdout only; on failure it returns stdout followed by stderr.
func Run(token string, args ...string) (string, error) {
	cmd := exec.Command("gh", args...)
	cmd.Env = Env(nil, token)
	if mergeStreams {
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	if err != nil {
		return so.String() + se.String(), err
	}
	return so.String(), nil
}
