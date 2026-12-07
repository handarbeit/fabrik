package github

import (
	"strings"
	"sync"
)

// REST route templating for usage accounting (#2664).
//
// A usage key must never carry a raw owner, repo, number, SHA, branch name,
// path or login: those are unbounded, and a key per request would make the
// report useless and the recorder's memory unbounded. templateRoute therefore
// builds the key only from a fixed allowlist of literal path segments and
// placeholders, and falls back to a placeholder for anything it does not
// recognise.

// routeLiterals is the allowlist of path segments kept verbatim in a template.
// A segment that is not here (and not handled positionally) becomes {x}.
var routeLiterals = map[string]struct{}{
	"repos": {}, "orgs": {}, "users": {}, "user": {}, "installation": {}, "app": {},
	"commits": {}, "commit": {}, "check-runs": {}, "check-suites": {}, "pulls": {}, "status": {},
	"statuses": {}, "compare": {}, "issues": {}, "comments": {}, "labels": {}, "events": {},
	"reactions": {}, "reviews": {}, "files": {}, "requested_reviewers": {}, "actions": {},
	"runs": {}, "jobs": {}, "rerun-failed-jobs": {}, "rerun": {}, "annotations": {}, "git": {},
	"blobs": {}, "trees": {}, "ref": {}, "refs": {}, "heads": {}, "tags": {}, "contents": {},
	"hooks": {}, "releases": {}, "latest": {}, "meta": {}, "rate_limit": {}, "repositories": {},
	"dependencies": {}, "blocked_by": {}, "timeline": {}, "merge": {}, "branches": {},
	"deliveries": {}, "attempts": {}, "config": {}, "graphql": {}, "assignees": {},
	"pulls_comments": {}, "installations": {}, "access_tokens": {}, "tests": {}, "pings": {},
	"download": {}, "assets": {}, "zipball": {}, "tarball": {}, "diff": {}, "patch": {},
	"api": {}, "v3": {}, "lock": {}, "milestones": {}, "sub_issues": {}, "parent": {},
	"search": {}, "code": {}, "head": {}, "base": {}, "update-branch": {},
}

// afterPlaceholder names the placeholder for a non-literal segment that
// follows a given literal. Anything else follows the digit/{x} rule.
var afterPlaceholder = map[string]string{
	"commits": "{sha}", "commit": "{sha}", "statuses": "{sha}", "blobs": "{sha}", "trees": "{sha}",
	"compare": "{range}", "labels": "{name}", "users": "{login}", "orgs": "{org}",
	"hooks": "{id}", "runs": "{id}", "check-runs": "{id}", "comments": "{id}",
	"issues": "{n}", "pulls": "{n}", "deliveries": "{id}", "attempts": "{n}",
	"releases": "{id}", "assignees": "{login}", "milestones": "{n}",
}

// collapseAfter names the literals after whose arrival the whole remaining
// tail is one placeholder: branch names and content paths are free-form and of
// variable depth.
var collapseAfter = map[string]string{
	"heads": "{branch}", "tags": "{tag}", "contents": "{path}", "branches": "{branch}",
}

const maxRouteSegments = 14

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// templateRoute returns method + " " + the route template of path. path must
// already be stripped of its query string and the client's base-URL prefix.
func templateRoute(method, path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	out := make([]string, 0, len(segs))
	prev := ""
	for i := 0; i < len(segs); i++ {
		if len(out) >= maxRouteSegments {
			out = append(out, "{x}")
			break
		}
		seg := segs[i]
		if seg == "" {
			continue
		}
		// /repos/{o}/{r}: the two segments after "repos" are always variable.
		if prev == "repos" {
			out = append(out, "{o}")
			if i+1 < len(segs) {
				out = append(out, "{r}")
				i++
			}
			prev = "{r}"
			continue
		}
		if _, ok := routeLiterals[seg]; ok && !isDigits(seg) {
			out = append(out, seg)
			prev = seg
			if ph, ok := collapseAfter[seg]; ok && i+1 < len(segs) {
				// "git/ref/heads/<branch…>", "contents/<path…>", "branches/<b>".
				out = append(out, ph)
				break
			}
			continue
		}
		ph, ok := afterPlaceholder[prev]
		switch {
		case ok:
		case isDigits(seg):
			ph = "{n}"
		default:
			ph = "{x}"
		}
		out = append(out, ph)
		prev = ph
	}
	return method + " /" + strings.Join(out, "/")
}

// routeMemo memoises templateRoute for the bounded set of route shapes, so the
// request path pays one map lookup rather than a split and join.
type routeMemo struct {
	mu sync.RWMutex
	m  map[string]string
}

const routeMemoCap = 1024

func newRouteMemo() *routeMemo { return &routeMemo{m: make(map[string]string)} }

func (r *routeMemo) template(method, path string) string {
	key := method + " " + path
	r.mu.RLock()
	v, ok := r.m[key]
	r.mu.RUnlock()
	if ok {
		return v
	}
	v = templateRoute(method, path)
	r.mu.Lock()
	if len(r.m) < routeMemoCap {
		r.m[key] = v
	}
	r.mu.Unlock()
	return v
}
