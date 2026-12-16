package gate

import "os"

// ghAgentVars are the exact variable names gh 2.105+ reacts to by printing an
// agent hint on stderr after PR commands (#2681, ADR 2681). A later gh release
// that adds more is a one-line change here.
var ghAgentVars = []string{"CLAUDECODE", "AI_AGENT"}

// ghKeepAgentEnvForTest neutralises the strip so a test can show it is what
// keeps the agent variables out of gh's environment. Root-only.
var ghKeepAgentEnvForTest bool

// ghCmd is the one place the gate runner builds a `gh` Cmd. It sets Name to
// "gh", and Env to env (os.Environ() when env is nil, so a nil Env still means
// "inherit" — withoutEnv on nil would otherwise yield an empty environment)
// with CLAUDECODE and AI_AGENT removed; a non-empty token is set as GH_TOKEN,
// an empty one leaves the ambient identity alone. Every other Cmd field
// (Session, Timeout, Grace, Stdout, Stderr) is the caller's, so the Commander
// seam, fakes and stdout/stderr separation are unchanged.
func ghCmd(env []string, token string, c Cmd) Cmd {
	if env == nil {
		env = os.Environ()
	}
	if !ghKeepAgentEnvForTest {
		env = withoutEnv(env, ghAgentVars...)
	}
	if token != "" {
		env = withEnv(env, "GH_TOKEN="+token)
	}
	c.Name = "gh"
	c.Env = env
	return c
}
