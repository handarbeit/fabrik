package pruefer

import (
	"errors"
	"strings"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/pathglob"
)

// gitAttributesPath is the repo-resident attributes file whose
// linguist-generated / -diff markers tell Pruefer to leave a file out of the
// review and out of the max_diff_bytes size count (#2668).
const gitAttributesPath = ".gitattributes"

// gitAttributesRule is one line of .gitattributes that mentions either
// linguist-generated or diff, reduced to "does this pattern exclude the file
// from review". Rules are applied in file order and the last match wins, as
// in git.
type gitAttributesRule struct {
	pattern  string
	excluded bool
}

// parseGitAttributes returns the rules in a .gitattributes file that mark
// files generated (linguist-generated, linguist-generated=true, -diff,
// diff=false, or the binary macro, which expands to -diff -merge -text).
// Lines that do not mention either attribute are dropped, so a later
// unrelated line (for example "* text=auto") can never reset an earlier
// generated marker.
func parseGitAttributes(data []byte) []gitAttributesRule {
	var rules []gitAttributesRule
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		pattern := fields[0]
		if strings.HasSuffix(pattern, "/") {
			// A directory pattern in .gitattributes only matches the
			// directory itself, never a file inside it.
			continue
		}
		excluded, mentioned := false, false
		for _, attr := range fields[1:] {
			switch attr {
			case "linguist-generated", "linguist-generated=true", "-diff", "diff=false", "binary":
				excluded, mentioned = true, true
			case "-linguist-generated", "linguist-generated=false", "diff", "diff=true":
				excluded, mentioned = false, true
			}
		}
		if !mentioned {
			continue
		}
		rules = append(rules, gitAttributesRule{pattern: pattern, excluded: excluded})
	}
	return rules
}

// gitAttributesMatch reports whether pattern, a .gitattributes pattern,
// matches filePath. A pattern with no slash matches the basename at any
// depth; a pattern with a slash (or a leading "/") is anchored at the repo
// root, as in gitattributes(5).
func gitAttributesMatch(pattern, filePath string) bool {
	anchored := strings.HasPrefix(pattern, "/")
	p := strings.TrimPrefix(pattern, "/")
	if anchored || strings.Contains(p, "/") {
		return pathglob.Match(p, filePath)
	}
	return pathglob.Match("**/"+p, filePath)
}

// excludedByGitAttributes reports whether the last rule that matches
// filePath marks it generated.
func excludedByGitAttributes(rules []gitAttributesRule, filePath string) bool {
	excluded := false
	for _, r := range rules {
		if gitAttributesMatch(r.pattern, filePath) {
			excluded = r.excluded
		}
	}
	return excluded
}

// filterGitAttributesGenerated splits blocks into those to review and those
// the repo's .gitattributes marks generated. Generated files are not "omitted"
// in the too-large notice: they are left out the same way an editor skips
// vendored code, so only the kept blocks are reported as reviewed.
func filterGitAttributesGenerated(blocks []diffFileBlock, rules []gitAttributesRule) (kept, dropped []diffFileBlock) {
	if len(rules) == 0 {
		return blocks, nil
	}
	for _, b := range blocks {
		if excludedByGitAttributes(rules, b.Path) {
			dropped = append(dropped, b)
		} else {
			kept = append(kept, b)
		}
	}
	return kept, dropped
}

// fetchGitAttributesRules reads owner/repo's .gitattributes at ref and parses
// its generated-file rules. An absent file is not an error and yields no
// rules.
func fetchGitAttributesRules(client GitHubReviewer, owner, repo, ref string) ([]gitAttributesRule, error) {
	data, err := client.FetchFileAtRef(owner, repo, gitAttributesPath, ref)
	if err != nil {
		if errors.Is(err, gh.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return parseGitAttributes(data), nil
}
