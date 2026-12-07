package github

import (
	"fmt"
	"strings"
	"testing"
)

func TestTemplateRoute(t *testing.T) {
	cases := []struct{ method, path, want string }{
		{"GET", "/repos/acme/widgets/commits/0123456789abcdef0123456789abcdef01234567/check-runs", "GET /repos/{o}/{r}/commits/{sha}/check-runs"},
		{"GET", "/repos/o/r/commits/abc1234/check-suites", "GET /repos/{o}/{r}/commits/{sha}/check-suites"},
		{"GET", "/repos/o/r/compare/main...feature-x", "GET /repos/{o}/{r}/compare/{range}"},
		{"GET", "/repos/o/r/issues/42", "GET /repos/{o}/{r}/issues/{n}"},
		{"POST", "/repos/o/r/issues/42/comments", "POST /repos/{o}/{r}/issues/{n}/comments"},
		{"POST", "/repos/o/r/issues/comments/99/reactions", "POST /repos/{o}/{r}/issues/comments/{id}/reactions"},
		{"DELETE", "/repos/o/r/issues/42/labels/fabrik:paused", "DELETE /repos/{o}/{r}/issues/{n}/labels/{name}"},
		{"GET", "/repos/o/r/pulls/7/reviews", "GET /repos/{o}/{r}/pulls/{n}/reviews"},
		{"GET", "/repos/o/r/actions/runs/123/jobs", "GET /repos/{o}/{r}/actions/runs/{id}/jobs"},
		{"GET", "/repos/o/r/git/ref/heads/fabrik/issue-7", "GET /repos/{o}/{r}/git/ref/heads/{branch}"},
		{"GET", "/repos/o/r/contents/docs/deep/path/file.md", "GET /repos/{o}/{r}/contents/{path}"},
		{"GET", "/repos/o/r/branches/feature/x", "GET /repos/{o}/{r}/branches/{branch}"},
		{"GET", "/users/some-login", "GET /users/{login}"},
		{"GET", "/repos/o/r/releases/latest", "GET /repos/{o}/{r}/releases/latest"},
		{"GET", "/meta", "GET /meta"},
		{"GET", "/repos/o/r/some-unknown-thing/12345/more", "GET /repos/{o}/{r}/{x}/{n}/{x}"},
	}
	for _, tc := range cases {
		if got := templateRoute(tc.method, tc.path); got != tc.want {
			t.Errorf("templateRoute(%s %s) = %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
}

// SC-002: varied owners, repos, numbers, SHAs, branches and paths collapse to
// the number of distinct route shapes, and no key carries a raw variable.
func TestTemplateRoute_BoundedKeys(t *testing.T) {
	keys := map[string]struct{}{}
	for i := 0; i < 200; i++ {
		sha := fmt.Sprintf("%040x", i*7919+1)
		owner, repo := fmt.Sprintf("owner%d", i), fmt.Sprintf("repo%d", i)
		for _, path := range []string{
			fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs", owner, repo, sha),
			fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, 1000+i),
			fmt.Sprintf("/repos/%s/%s/contents/dir%d/file%d.go", owner, repo, i, i),
			fmt.Sprintf("/repos/%s/%s/git/ref/heads/fabrik/issue-%d", owner, repo, i),
			fmt.Sprintf("/users/login%d", i),
		} {
			k := templateRoute("GET", path)
			keys[k] = struct{}{}
			for _, raw := range []string{owner, repo, sha, fmt.Sprintf("issue-%d", i), fmt.Sprintf("login%d", i), fmt.Sprintf("file%d", i)} {
				if strings.Contains(k, raw) {
					t.Fatalf("key %q contains raw value %q", k, raw)
				}
			}
		}
	}
	if len(keys) != 5 {
		t.Fatalf("got %d distinct keys, want 5 (one per route shape): %v", len(keys), keys)
	}
}

func TestRouteMemoIsBounded(t *testing.T) {
	m := newRouteMemo()
	for i := 0; i < routeMemoCap+500; i++ {
		m.template("GET", fmt.Sprintf("/repos/o/r/issues/%d", i))
	}
	if len(m.m) > routeMemoCap {
		t.Fatalf("memo grew to %d, cap %d", len(m.m), routeMemoCap)
	}
	if got := m.template("GET", "/repos/o/r/issues/1"); got != "GET /repos/{o}/{r}/issues/{n}" {
		t.Fatalf("got %q", got)
	}
}
