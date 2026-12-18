package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/stages"
)

// ghEventListenRule is the literal deny rule of #2682 / ADR 2682.
const ghEventListenRule = "Bash(gh event listen:*)"

// capturedArgs runs invoke against a fake claude that records one argv element
// per line, and returns the recorded elements.
func capturedArgs(t *testing.T, invoke func(workDir string)) []string {
	t.Helper()
	t.Chdir(t.TempDir())
	binDir := t.TempDir()
	argsFile := filepath.Join(binDir, "args.txt")
	script := `#!/bin/sh
cat >/dev/null
printf '%s\n' "$@" > ` + argsFile + `
printf '%s\n' '{"result":"ok","session_id":"s1","num_turns":1,"total_cost_usd":0.001,"is_error":false}'
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	invoke(t.TempDir())
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("fake claude recorded no args: %v", err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func hasDisallowed(args []string, rule string) bool {
	for i, a := range args {
		if a == "--disallowedTools" && i+1 < len(args) && args[i+1] == rule {
			return true
		}
	}
	return false
}

func TestDisallowedTools_ContainsGHEventListen(t *testing.T) {
	found := false
	for _, d := range disallowedTools {
		if d == ghEventListenRule {
			found = true
		}
	}
	if !found {
		t.Fatalf("disallowedTools must contain %q, got %v", ghEventListenRule, disallowedTools)
	}
}

// TestGHEventListenDenied_EveryInvocationPath drives the real stage-dispatch
// path (InvokeClaude) and the real comment/reinvoke/merge-train path
// (InvokeClaudeForComments), with and without fabrik:unrestricted.
func TestGHEventListenDenied_EveryInvocationPath(t *testing.T) {
	stage := &stages.Stage{Name: "Research", Prompt: "p", CommentPrompt: "c", Completion: stages.CompletionCriteria{Type: "claude"}}
	paths := map[string]func(item gh.ProjectItem, workDir string){
		"stage dispatch": func(item gh.ProjectItem, workDir string) {
			_, _, _, _ = InvokeClaude(context.Background(), stage, item, nil, false, workDir, InvokeOptions{})
		},
		"InvokeForComments": func(item gh.ProjectItem, workDir string) {
			_, _, _, _ = InvokeClaudeForComments(context.Background(), stage, item, []gh.Comment{{Body: "x"}}, workDir, InvokeOptions{})
		},
	}
	for name, run := range paths {
		for _, unrestricted := range []bool{false, true} {
			label := name + "/dontAsk"
			item := gh.ProjectItem{Number: 2682}
			if unrestricted {
				label = name + "/unrestricted"
				item.Labels = []string{"fabrik:unrestricted"}
			}
			t.Run(label, func(t *testing.T) {
				args := capturedArgs(t, func(workDir string) { run(item, workDir) })
				if !hasDisallowed(args, ghEventListenRule) {
					t.Fatalf("expected --disallowedTools %s, got %v", ghEventListenRule, args)
				}
				if unrestricted {
					found := false
					for _, a := range args {
						if a == "--dangerously-skip-permissions" {
							found = true
						}
					}
					if !found {
						t.Fatalf("expected unrestricted path, got %v", args)
					}
				}
			})
		}
	}
}

// Non-vacuity: with the rule removed from the slice the same check must fail.
func TestGHEventListenDenied_NonVacuity(t *testing.T) {
	saved := disallowedTools
	t.Cleanup(func() { disallowedTools = saved })
	disallowedTools = nil
	stage := &stages.Stage{Name: "Research", Prompt: "p", Completion: stages.CompletionCriteria{Type: "claude"}}
	args := capturedArgs(t, func(workDir string) {
		_, _, _, _ = InvokeClaude(context.Background(), stage, gh.ProjectItem{Number: 2682}, nil, false, workDir, InvokeOptions{})
	})
	if hasDisallowed(args, ghEventListenRule) {
		t.Fatalf("rule present with disallowedTools emptied; the per-path check would be vacuous: %v", args)
	}
}

func TestIsGHEventListenDenial(t *testing.T) {
	yes := []string{
		"gh event listen --resource https://x/pull/1 --event a --timeout 8m",
		"gh event listen",
		"  gh event listen --help",
		"cd /tmp/x && gh event listen --resource y",
		"cd a && cd b && gh event listen",
		"env gh event listen --resource y",
		"FOO=1 gh event listen",
		"FOO=1 BAR=2 env gh event listen",
		"/opt/homebrew/bin/gh event listen",
		"/x/.fabrik/state/gh-shim/gh event listen",
		"gh pr view 1 && gh event listen --timeout 8m",
		"gh event listen | head -1",
		"gh pr view 1; gh event listen",
		"gh pr view 1 || gh event listen",
		"timeout 60 gh event listen --resource y",
		"timeout -s KILL 60 gh event listen",
		"nohup gh event listen",
		"gh pr view 1\ngh event listen",
	}
	no := []string{
		"",
		"gh event",
		"gh event subscription list",
		"gh pr view 1",
		"echo gh event listen",
		"bash -c 'gh event listen'",
		"cd /tmp && git status",
		"ghx event listen",
		"npm run gh event listen",
		"gh pr view 1 && gh event subscription list",
		"cd /tmp | git status",
		"timeout 60 git fetch",
		"timeout",
	}
	for _, c := range yes {
		if !isGHEventListenDenial(c) {
			t.Errorf("expected %q to match", c)
		}
	}
	for _, c := range no {
		if isGHEventListenDenial(c) {
			t.Errorf("expected %q not to match", c)
		}
	}
}

func bashDenial(cmd string) permissionDenial {
	in, _ := json.Marshal(map[string]string{"command": cmd})
	return permissionDenial{ToolName: "Bash", ToolInput: in}
}

func TestClassifyToolsDenied_IgnoresGHEventListen(t *testing.T) {
	t.Run("alone is not a tools-denied episode", func(t *testing.T) {
		_, _, detected := classifyToolsDenied(claudeResponse{PermissionDenials: []permissionDenial{bashDenial("gh event listen --resource x --timeout 8m")}})
		if detected {
			t.Fatal("a refused gh event listen must not be classified as tools-denied")
		}
	})
	t.Run("mixed keeps the real denial only", func(t *testing.T) {
		names, denials, detected := classifyToolsDenied(claudeResponse{PermissionDenials: []permissionDenial{
			bashDenial("cd /tmp && gh event listen"),
			bashDenial("curl http://x"),
		}})
		if !detected || len(names) != 1 || names[0] != "Bash" || len(denials) != 1 || denials[0].Command != "curl http://x" {
			t.Fatalf("got names=%v denials=%v detected=%v", names, denials, detected)
		}
	})
	t.Run("other gh event subcommands and non-Bash tools stay denials", func(t *testing.T) {
		_, denials, detected := classifyToolsDenied(claudeResponse{PermissionDenials: []permissionDenial{
			bashDenial("gh event subscription list"),
			{ToolName: "Edit"},
		}})
		if !detected || len(denials) != 2 {
			t.Fatalf("got denials=%v detected=%v", denials, detected)
		}
	})
}

// A result whose only permission denial is a refused gh event listen is an
// ordinary result: interpretClaudeResult yields no ToolsDeniedError.
func TestInterpretClaudeResult_GHEventListenDenialIsNotToolsDenied(t *testing.T) {
	raw := `{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"s1","num_turns":2,"total_cost_usd":0.001,"permission_denials":[{"tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"gh event listen --resource x --timeout 8m"}}]}`
	_, _, _, err := interpretClaudeResult(context.Background(), 1, []byte(raw), nil, false, t.TempDir()+"/sess", t.TempDir(), "", 2, -1)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}
