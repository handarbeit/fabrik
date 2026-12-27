package pruefer

import "testing"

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
