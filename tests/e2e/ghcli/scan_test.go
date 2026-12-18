package ghcli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// shellGH matches `gh` used as a command inside a shell string.
var shellGH = regexp.MustCompile(`(^|[\s;&|(])gh(\s|$)`)

// scanSource reports every place src starts gh other than through this
// package: exec.Command("gh", …), exec.CommandContext(ctx, "gh", …),
// exec.LookPath("gh"), a `Name: "gh"` field or `.Name = "gh"` assignment, and a
// shell -c string that runs gh. A gh name held in a variable or constant
// (Name: ghBin) is not caught; the rule is deliberately literal (FR-008).
func scanSource(fset *token.FileSet, file *ast.File) []token.Pos {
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
				// sh -c / bash -c "gh …"
				if sel.Sel.Name != "LookPath" {
					var strs []string
					for _, a := range x.Args {
						if l, ok := a.(*ast.BasicLit); ok && l.Kind == token.STRING {
							s, _ := strconv.Unquote(l.Value)
							strs = append(strs, s)
						}
					}
					if len(strs) >= 3 && (strs[0] == "sh" || strs[0] == "bash") && strs[1] == "-c" && shellGH.MatchString(strs[2]) {
						bad = append(bad, x.Pos())
					}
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

func scanText(t *testing.T, src string) int {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	return len(scanSource(fset, f))
}

func TestScan_DetectsEveryBypassShape(t *testing.T) {
	for name, src := range map[string]string{
		"command":    `package p; import "os/exec"; func f() { exec.Command("gh", "pr", "view") }`,
		"context":    `package p; import ("os/exec"; "context"); func f() { exec.CommandContext(context.TODO(), "gh", "x") }`,
		"lookpath":   `package p; import "os/exec"; func f() { exec.LookPath("gh") }`,
		"namefield":  `package p; type C struct{ Name string }; var c = C{Name: "gh"}`,
		"nameassign": `package p; type C struct{ Name string }; func f() { var c C; c.Name = "gh" }`,
		"shell":      `package p; import "os/exec"; func f() { exec.Command("sh", "-c", "echo; gh pr view") }`,
	} {
		if scanText(t, src) == 0 {
			t.Errorf("%s: bypass not detected", name)
		}
	}
	for name, src := range map[string]string{
		"git":      `package p; import "os/exec"; func f() { exec.Command("git", "status") }`,
		"shellgit": `package p; import "os/exec"; func f() { exec.Command("sh", "-c", "git log | ghx") }`,
		"other":    `package p; type C struct{ Name string }; var c = C{Name: "ghost"}`,
	} {
		if scanText(t, src) != 0 {
			t.Errorf("%s: false positive", name)
		}
	}
}

func TestNoGHCallBypassesTheHelper(t *testing.T) {
	root := ".." // tests/e2e
	files := 0
	var offenders []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// the helper's own package is the one place allowed to start gh
			if d.Name() == "ghcli" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		files++
		for _, p := range scanSource(fset, f) {
			offenders = append(offenders, fset.Position(p).String())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 10 {
		t.Fatalf("scan visited only %d files; it is vacuous", files)
	}
	// Non-vacuity: the harness really does call the helper.
	b, err := os.ReadFile(filepath.Join(root, "harness.go"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "ghcli.Run("); n < 2 {
		t.Fatalf("harness.go calls ghcli.Run %d times, want >= 2", n)
	}
	for _, o := range offenders {
		t.Errorf("gh started outside tests/e2e/ghcli (use ghcli.Run): %s", o)
	}
}
