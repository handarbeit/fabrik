package gate

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// ghShellRE matches `gh` used as a command inside a shell string.
var ghShellRE = regexp.MustCompile(`(^|[\s;&|(])gh(\s|$)`)

// ghBypasses reports every place file starts gh without ghCmd:
// exec.Command("gh", …), exec.CommandContext(ctx, "gh", …), exec.LookPath("gh"),
// a `Name: "gh"` field, a `.Name = "gh"` assignment, or a shell -c string that
// runs gh. A name held in a variable (Name: ghBin) is not caught; the rule is
// deliberately literal (FR-008).
func ghBypasses(file *ast.File) []token.Pos {
	var bad []token.Pos
	isGH := func(e ast.Expr) bool {
		l, ok := e.(*ast.BasicLit)
		if !ok || l.Kind != token.STRING {
			return false
		}
		s, err := strconv.Unquote(l.Value)
		return err == nil && s == "gh"
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Command", "CommandContext", "LookPath":
				for _, a := range x.Args {
					if isGH(a) {
						bad = append(bad, a.Pos())
					}
				}
				var strs []string
				for _, a := range x.Args {
					if l, ok := a.(*ast.BasicLit); ok && l.Kind == token.STRING {
						s, _ := strconv.Unquote(l.Value)
						strs = append(strs, s)
					}
				}
				if len(strs) >= 3 && (strs[0] == "sh" || strs[0] == "bash") && strs[1] == "-c" && ghShellRE.MatchString(strs[2]) {
					bad = append(bad, x.Pos())
				}
			}
		case *ast.KeyValueExpr:
			if k, ok := x.Key.(*ast.Ident); ok && k.Name == "Name" && isGH(x.Value) {
				bad = append(bad, x.Pos())
			}
		case *ast.AssignStmt:
			for i, l := range x.Lhs {
				if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "Name" && i < len(x.Rhs) && isGH(x.Rhs[i]) {
					bad = append(bad, x.Pos())
				}
			}
		}
		return true
	})
	return bad
}

func ghBypassCount(t *testing.T, src string) int {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	return len(ghBypasses(f))
}

func TestGhScan_DetectsEveryBypassShape(t *testing.T) {
	for name, src := range map[string]string{
		"command":    `package p; import "os/exec"; func f() { exec.Command("gh", "pr", "view") }`,
		"context":    `package p; import ("os/exec"; "context"); func f() { exec.CommandContext(context.TODO(), "gh", "x") }`,
		"lookpath":   `package p; import "os/exec"; func f() { exec.LookPath("gh") }`,
		"namefield":  `package p; type Cmd struct{ Name string }; var c = Cmd{Name: "gh"}`,
		"nameassign": `package p; type Cmd struct{ Name string }; func f() { var c Cmd; c.Name = "gh" }`,
		"shell":      `package p; import "os/exec"; func f() { exec.Command("sh", "-c", "x; gh pr view") }`,
	} {
		if ghBypassCount(t, src) == 0 {
			t.Errorf("%s: bypass not detected", name)
		}
	}
	if ghBypassCount(t, `package p; import "os/exec"; func f() { exec.Command("git", "x"); exec.Command("sh", "-c", "ghost") }`) != 0 {
		t.Error("false positive")
	}
}

func TestNoGHCallBypassesGhCmd(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	files, helperSites := 0, 0
	var offenders []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, n, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files++
		if n == "gh.go" { // the helper's own definition is the one sanctioned site
			continue
		}
		b, _ := os.ReadFile(n)
		helperSites += strings.Count(string(b), "ghCmd(")
		for _, p := range ghBypasses(f) {
			offenders = append(offenders, fset.Position(p).String())
		}
	}
	if files < 10 || helperSites < 8 {
		t.Fatalf("scan looks vacuous: %d files, %d ghCmd call sites", files, helperSites)
	}
	for _, o := range offenders {
		t.Errorf("gh started without ghCmd: %s", o)
	}
}
