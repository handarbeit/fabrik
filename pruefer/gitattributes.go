package pruefer

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/pathglob"
)

// gitAttributesPath is the repo-resident attributes file whose
// linguist-generated / -diff markers tell Pruefer to leave a file out of the
// review and out of the max_diff_bytes size count (#2668).
const gitAttributesPath = ".gitattributes"

const (
	attrUnset int8 = iota
	attrTrue
	attrFalse
	attrReset // explicitly unspecified (!attr)
)

// gitAttributesRule is one line of .gitattributes that mentions either
// linguist-generated or diff. The two attributes are independent, so each
// rule records only the attributes it sets; the last match for each attribute
// wins, and a file is excluded when either attribute marks it generated.
type gitAttributesRule struct {
	pattern   string
	generated int8 // linguist-generated: attrTrue/attrFalse/attrUnset
	binary    int8 // -diff / binary: attrTrue/attrFalse/attrUnset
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
		generated, binary := attrUnset, attrUnset
		for _, attr := range fields[1:] {
			switch attr {
			case "linguist-generated", "linguist-generated=true":
				generated = attrTrue
			case "-linguist-generated", "linguist-generated=false":
				generated = attrFalse
			case "!linguist-generated":
				generated = attrReset
			case "-diff", "diff=false", "binary":
				binary = attrTrue
			case "diff", "diff=true":
				binary = attrFalse
			case "!diff":
				binary = attrReset
			default:
				// diff=<driver> (anything except false) enables diff and clears -diff.
				if strings.HasPrefix(attr, "diff=") {
					binary = attrFalse
				}
			}
		}
		if generated == attrUnset && binary == attrUnset {
			continue
		}
		rules = append(rules, gitAttributesRule{pattern: pattern, generated: generated, binary: binary})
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

// excludedByGitAttributes reports whether the last matching rule for either
// linguist-generated or diff marks filePath generated or binary. The two
// attributes are tracked independently: a later `diff` does not clear an
// earlier `linguist-generated`.
func excludedByGitAttributes(rules []gitAttributesRule, filePath string) bool {
	generated, binary := false, false
	for _, r := range rules {
		if !gitAttributesMatch(r.pattern, filePath) {
			continue
		}
		if r.generated == attrTrue {
			generated = true
		} else if r.generated == attrFalse || r.generated == attrReset {
			generated = false
		}
		if r.binary == attrTrue {
			binary = true
		} else if r.binary == attrFalse || r.binary == attrReset {
			binary = false
		}
	}
	return generated || binary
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

// gitAttributesPathForDir returns the attributes file git consults for files
// in dir: the repo-root ".gitattributes" when dir is "", otherwise
// "<dir>/.gitattributes". Git applies every attributes file from the repo root
// down to the changed file's own directory, with deeper files taking
// precedence.
func gitAttributesPathForDir(dir string) string {
	if dir == "" {
		return gitAttributesPath
	}
	return dir + "/" + gitAttributesPath
}

// scopedGitAttributesPattern rewrites a pattern from dir's .gitattributes into
// a repo-root-anchored pattern, as gitattributes(5) defines it: a pattern with
// a slash (or a leading "/") is anchored at dir, and a pattern with no slash
// matches the basename at any depth under dir.
func scopedGitAttributesPattern(dir, pattern string) string {
	if dir == "" {
		return pattern
	}
	escaped := escapeGitAttributesDir(dir)
	anchored := strings.HasPrefix(pattern, "/")
	p := strings.TrimPrefix(pattern, "/")
	if anchored || strings.Contains(p, "/") {
		return escaped + "/" + p
	}
	return escaped + "/**/" + p
}

// escapeGitAttributesDir escapes glob metacharacters in each segment of dir so
// a directory name such as app/[id] is matched literally when its
// .gitattributes patterns are scoped to the repo root. pathglob.Match passes
// each segment to filepath.Match, where [ starts a character class.
func escapeGitAttributesDir(dir string) string {
	parts := strings.Split(dir, "/")
	for i, part := range parts {
		var b strings.Builder
		for _, r := range part {
			switch r {
			case '\\', '*', '?', '[':
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
		parts[i] = b.String()
	}
	return strings.Join(parts, "/")
}

// gitAttributesPathsForRules drops paths that excluded_patterns already remove
// so fetchGitAttributesRules does not pay for directories whose files are
// never reviewed.
func gitAttributesPathsForRules(paths, excludedPatterns []string) []string {
	if len(excludedPatterns) == 0 {
		return paths
	}
	kept := make([]string, 0, len(paths))
	for _, p := range paths {
		if !pathglob.MatchAny(p, excludedPatterns) {
			kept = append(kept, p)
		}
	}
	return kept
}

// gitAttributesDirsForPaths returns the directories whose .gitattributes files
// can apply to paths: the repo root plus every ancestor directory of each
// path, ordered root-first so deeper files' rules come later and win.
func gitAttributesDirsForPaths(paths []string) []string {
	seen := map[string]bool{"": true}
	for _, p := range paths {
		dir := pathDir(p)
		for dir != "" {
			seen[dir] = true
			dir = pathDir(dir)
		}
	}
	dirs := make([]string, 0, len(seen))
	for d := range seen {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool {
		di, dj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/")
		if dirs[i] != "" {
			di++
		}
		if dirs[j] != "" {
			dj++
		}
		if di != dj {
			return di < dj
		}
		return dirs[i] < dirs[j]
	})
	return dirs
}

func pathDir(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ""
	}
	return p[:i]
}

// maxGitAttributesNestedDirs caps the nested <dir>/.gitattributes reads a
// single review makes. Most directories have no attributes file, and a PR
// touching hundreds of nested directories must not spend hundreds of
// sequential API calls before the review starts. The cap is a deterministic
// limit: the same base commit reaches it on every evaluation, so callers log it
// without marking the outcome degraded, and the outcome is memoised instead of
// repeating the same reads on every poll.
const maxGitAttributesNestedDirs = 64

// errGitAttributesDirCap marks the deterministic cap on nested
// <dir>/.gitattributes reads. It is not a transient read failure: hitting it
// yields the same rules for the same base commit every time.
var errGitAttributesDirCap = errors.New("nested .gitattributes reads capped")

// fetchGitAttributesRules reads owner/repo's .gitattributes files at ref — the
// root file plus the nested <dir>/.gitattributes of directories that contain
// a changed path — and parses their generated-file rules, deeper files
// overriding shallower ones. An absent file is not an error and yields no
// rules. It stops at the first non-not-found read error and returns the rules
// read so far with that error. When more than maxGitAttributesNestedDirs
// directories would need a read it returns the rules read so far with an error
// wrapping errGitAttributesDirCap, so the caller still honours what it could
// read without treating this deterministic limit as a degraded read.
func fetchGitAttributesRules(client GitHubReviewer, owner, repo, ref string, paths []string) ([]gitAttributesRule, error) {
	var rules []gitAttributesRule
	nested := 0
	for _, dir := range gitAttributesDirsForPaths(paths) {
		if dir != "" {
			if nested >= maxGitAttributesNestedDirs {
				return rules, fmt.Errorf("%w at %d directories", errGitAttributesDirCap, maxGitAttributesNestedDirs)
			}
			nested++
		}
		data, err := client.FetchFileAtRef(owner, repo, gitAttributesPathForDir(dir), ref)
		if err != nil {
			if errors.Is(err, gh.ErrNotFound) {
				continue
			}
			return rules, err
		}
		for _, r := range parseGitAttributes(data) {
			r.pattern = scopedGitAttributesPattern(dir, r.pattern)
			rules = append(rules, r)
		}
	}
	return rules, nil
}

// filterGitAttributesGeneratedPaths splits a changed-path list into the paths
// to review and the paths the repo's .gitattributes marks generated.
func filterGitAttributesGeneratedPaths(paths []string, rules []gitAttributesRule) (kept, dropped []string) {
	if len(rules) == 0 {
		return paths, nil
	}
	for _, p := range paths {
		if excludedByGitAttributes(rules, p) {
			dropped = append(dropped, p)
		} else {
			kept = append(kept, p)
		}
	}
	return kept, dropped
}
