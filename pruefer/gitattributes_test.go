package pruefer

import (
	"errors"
	"fmt"
	"testing"
)

func TestParseGitAttributes_GeneratedAndDiffRules(t *testing.T) {
	data := []byte(`# generated corpora
* text=auto
*.jsonl linguist-generated
*.json linguist-generated
docs/** -diff
config/*.json -linguist-generated
assets/** binary
specs/*.md diff
`)
	rules := parseGitAttributes(data)
	if len(rules) != 6 {
		t.Fatalf("parseGitAttributes returned %d rules, want 6 (unrelated attribute lines are ignored): %+v", len(rules), rules)
	}
	cases := []struct {
		path string
		want bool
	}{
		{"rulings/labels/faithfulness.jsonl", true},
		{"top.jsonl", true},
		{"docs/spec.md", true},
		{"pkg/docs/spec.md", false}, // docs/** is anchored at the repo root
		{"config/app.json", false},  // -linguist-generated unsets the *.json rule
		{"data/app.json", true},
		{"config/app.jsonl", true},
		{"assets/logo.png", true},
		{"specs/plan.md", false},
		{"pkg/code.go", false},
	}
	for _, c := range cases {
		if got := excludedByGitAttributes(rules, c.path); got != c.want {
			t.Errorf("excludedByGitAttributes(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestParseGitAttributes_NoGeneratedRules(t *testing.T) {
	rules := parseGitAttributes([]byte("* text=auto eol=lf\n*.png binary\n"))
	// binary is a -diff macro in gitattributes(5), so the png rule counts.
	if len(rules) != 1 || rules[0].pattern != "*.png" || rules[0].binary != attrTrue {
		t.Fatalf("rules = %+v, want only the *.png binary rule as excluded", rules)
	}
	if excludedByGitAttributes(rules, "image.png") {
		// *.png has no slash, so it matches the basename at any depth.
	} else {
		t.Error("excludedByGitAttributes(image.png) = false, want true for a binary rule")
	}
	if excludedByGitAttributes(rules, "pkg/code.go") {
		t.Error("unrelated file must not be excluded")
	}
}

func TestFilterGitAttributesGenerated_PartitionsPerFile(t *testing.T) {
	blocks := []diffFileBlock{
		{Path: "rulings/labels/faithfulness.jsonl", Raw: "1\n"},
		{Path: "specs/open-questions.md", Raw: "2\n"},
		{Path: "pkg/code.go", Raw: "3\n"},
	}
	rules := parseGitAttributes([]byte("*.jsonl linguist-generated\ndocs/** -diff\n"))
	kept, dropped := filterGitAttributesGenerated(blocks, rules)
	if len(dropped) != 1 || dropped[0].Path != "rulings/labels/faithfulness.jsonl" {
		t.Fatalf("dropped = %+v, want only the generated .jsonl", dropped)
	}
	if len(kept) != 2 || kept[0].Path != "specs/open-questions.md" || kept[1].Path != "pkg/code.go" {
		t.Errorf("kept = %+v, want the hand-written files in original order", kept)
	}
}

func TestExcludedByGitAttributes_TracksGeneratedAndDiffIndependently(t *testing.T) {
	rules := parseGitAttributes([]byte("gen/** linguist-generated\n*.go diff\n"))
	if !excludedByGitAttributes(rules, "gen/a.pb.go") {
		t.Error("gen/a.pb.go must stay excluded when a later *.go diff rule does not unset linguist-generated")
	}
	if excludedByGitAttributes(rules, "pkg/a.go") {
		t.Error("pkg/a.go must not be excluded")
	}
	rules = parseGitAttributes([]byte("docs/** -diff\ndocs/a.md diff\n"))
	if excludedByGitAttributes(rules, "docs/a.md") {
		t.Error("docs/a.md must not be excluded after a later diff rule clears -diff")
	}
	rules = parseGitAttributes([]byte("* -diff\n*.go diff=golang\n"))
	if excludedByGitAttributes(rules, "pkg/a.go") {
		t.Error("pkg/a.go must not be excluded when diff=golang clears -diff")
	}
	rules = parseGitAttributes([]byte("gen/** linguist-generated\n*.go !linguist-generated\n"))
	if excludedByGitAttributes(rules, "gen/a.go") {
		t.Error("gen/a.go must not be excluded after !linguist-generated resets the attribute")
	}
	rules = parseGitAttributes([]byte("* -diff\n*.md !diff\n"))
	if excludedByGitAttributes(rules, "docs/a.md") {
		t.Error("docs/a.md must not be excluded after !diff resets the attribute")
	}
}

func TestScopedGitAttributesPattern(t *testing.T) {
	cases := []struct {
		dir, pattern, path string
		want               bool
	}{
		{"gen", "*", "gen/a.go", true},
		{"gen", "*", "gen/sub/a.go", true},
		{"gen", "*", "pkg/a.go", false},
		{"gen", "sub/*.go", "gen/sub/a.go", true},
		{"gen", "sub/*.go", "gen/other/sub/a.go", false},
		{"gen", "/top.txt", "gen/top.txt", true},
		{"gen", "/top.txt", "gen/deep/top.txt", false},
		{"", "*.jsonl", "a/b.jsonl", true},
	}
	for _, c := range cases {
		rules := parseGitAttributes([]byte(c.pattern + " linguist-generated\n"))
		if len(rules) != 1 {
			t.Fatalf("parseGitAttributes(%q) returned %d rules, want 1", c.pattern, len(rules))
		}
		rules[0].pattern = scopedGitAttributesPattern(c.dir, rules[0].pattern)
		if got := excludedByGitAttributes(rules, c.path); got != c.want {
			t.Errorf("dir=%q pattern=%q path=%q: excluded = %v, want %v", c.dir, c.pattern, c.path, got, c.want)
		}
	}
}

func TestGitAttributesDirsForPaths_RootFirstAndDeeper(t *testing.T) {
	dirs := gitAttributesDirsForPaths([]string{"a/b/c.go", "x/y.go"})
	want := []string{"", "a", "x", "a/b", "x"}
	// depths: "" 0, "a" 1, "x" 1, "a/b" 2; the same dir twice is deduplicated.
	if len(dirs) != 4 {
		t.Fatalf("dirs = %v, want root plus every ancestor directory once", dirs)
	}
	if dirs[0] != "" {
		t.Errorf("dirs[0] = %q, want the repo root first", dirs[0])
	}
	last := dirs[len(dirs)-1]
	if last != "a/b" {
		t.Errorf("deepest dir = %q, want a/b last so its rules win", last)
	}
	_ = want
}

func TestScopedGitAttributesPatternEscapesDirMetacharacters(t *testing.T) {
	cases := []struct {
		dir, pattern, path string
		want               bool
	}{
		{"app/[id]", "*", "app/[id]/x.ts", true},
		{"app/[id]", "*", "app/i/x.ts", false},
		{"app/[id]", "*", "app/d/x.ts", false},
		{"app/[id]", "*", "app/[id]/sub/x.ts", true},
		{"app/[id]", "sub/*.ts", "app/[id]/sub/a.ts", true},
		{"app/[id]", "sub/*.ts", "app/[id]/other/a.ts", false},
		{"app/what?", "/top.txt", "app/what?/top.txt", true},
		{"app/what?", "/top.txt", "app/whatx/top.txt", false},
	}
	for _, c := range cases {
		rules := parseGitAttributes([]byte(c.pattern + " linguist-generated\n"))
		if len(rules) != 1 {
			t.Fatalf("parseGitAttributes(%q) returned %d rules, want 1", c.pattern, len(rules))
		}
		rules[0].pattern = scopedGitAttributesPattern(c.dir, rules[0].pattern)
		if got := excludedByGitAttributes(rules, c.path); got != c.want {
			t.Errorf("dir=%q pattern=%q path=%q: excluded = %v, want %v", c.dir, c.pattern, c.path, got, c.want)
		}
	}
}

func TestGitAttributesPathsForRulesDropsExcludedPaths(t *testing.T) {
	paths := []string{"vendor/a.go", "src/code.go", "vendor/sub/b.ts"}
	got := gitAttributesPathsForRules(paths, []string{"vendor/**"})
	if len(got) != 1 || got[0] != "src/code.go" {
		t.Fatalf("gitAttributesPathsForRules = %v, want [src/code.go]", got)
	}
	if got := gitAttributesPathsForRules(paths, nil); len(got) != 3 {
		t.Fatalf("gitAttributesPathsForRules with no exclusions returned %v, want all 3 paths", got)
	}
}

func TestFetchGitAttributesRulesStopsAtFirstNonNotFoundError(t *testing.T) {
	client := newFakeReviewer()
	client.gitattrErrByPath = map[string]error{"a/.gitattributes": fmt.Errorf("rate limited")}
	_, err := fetchGitAttributesRules(client, "owner", "repo", "basesha", []string{"a/x.go", "b/y.go"})
	if err == nil {
		t.Fatal("fetchGitAttributesRules error = nil, want the rate-limit error")
	}
	calls := client.fileAtRefCallArgs()
	if len(calls) != 2 {
		t.Fatalf("FetchFileAtRef calls = %d (%v), want 2 (root + a/.gitattributes; stop before b)", len(calls), calls)
	}
	for _, c := range calls {
		if c.path == "b/.gitattributes" {
			t.Errorf("kept fetching after the first non-404 error: %+v", c)
		}
	}
}

func TestFetchGitAttributesRulesCapsNestedDirReads(t *testing.T) {
	client := newFakeReviewer()
	paths := make([]string, maxGitAttributesNestedDirs+10)
	for i := range paths {
		paths[i] = fmt.Sprintf("dir%03d/file.go", i)
	}
	_, err := fetchGitAttributesRules(client, "owner", "repo", "basesha", paths)
	if err == nil {
		t.Fatal("fetchGitAttributesRules error = nil, want the cap error")
	}
	if !errors.Is(err, errGitAttributesDirCap) {
		t.Fatalf("fetchGitAttributesRules error = %v, want one wrapping errGitAttributesDirCap", err)
	}
	if got := len(client.fileAtRefCallArgs()); got != 1+maxGitAttributesNestedDirs {
		t.Fatalf("FetchFileAtRef calls = %d, want root + %d nested dirs", got, maxGitAttributesNestedDirs)
	}
}
