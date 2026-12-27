package pruefer

import (
	"fmt"
	"strings"
	"testing"

	gh "github.com/handarbeit/fabrik/github"
)

func TestDiffTooLargeMarker_KeyedToHeadSHA(t *testing.T) {
	m1 := diffTooLargeMarker("1111111")
	m2 := diffTooLargeMarker("2222222")
	if m1 == m2 {
		t.Fatalf("markers for different SHAs must differ: %q == %q", m1, m2)
	}
	if !strings.Contains(m1, "1111111") {
		t.Errorf("marker %q does not contain the head SHA", m1)
	}
}

func TestAlreadyNoticedTooLarge_NoComments(t *testing.T) {
	if alreadyNoticedTooLarge(nil, "1111111", "pruefer-bot[bot]") {
		t.Error("expected false for no comments")
	}
}

func TestAlreadyNoticedTooLarge_MarkerPresent(t *testing.T) {
	comments := []gh.Comment{
		{Body: "unrelated"},
		{Author: "pruefer-bot[bot]", Body: buildDiffUnavailableNoticeBody("1111111")},
	}
	if !alreadyNoticedTooLarge(comments, "1111111", "pruefer-bot[bot]") {
		t.Error("expected true when the marker for this SHA is present")
	}
}

func TestAlreadyNoticedTooLarge_MarkerForDifferentSHA(t *testing.T) {
	comments := []gh.Comment{
		{Author: "pruefer-bot[bot]", Body: buildDiffUnavailableNoticeBody("1111111")},
	}
	if alreadyNoticedTooLarge(comments, "2222222", "pruefer-bot[bot]") {
		t.Error("a notice for a different (stale) head SHA must not suppress a fresh notice")
	}
}

func TestBuildDiffUnavailableNoticeBody_ContainsMarkerAndSHA(t *testing.T) {
	body := buildDiffUnavailableNoticeBody("deadbeef")
	if !strings.Contains(body, "deadbeef") {
		t.Errorf("body = %q, want it to mention the head SHA", body)
	}
	if !strings.Contains(body, diffTooLargeMarker("deadbeef")) {
		t.Errorf("body = %q, want it to embed the idempotency marker", body)
	}
}

func TestPostDiffUnavailableNoticeOnce_PostsWhenAbsent(t *testing.T) {
	f := &fakeCommenter{}
	if err := postDiffUnavailableNoticeOnce(f, "owner", "repo", 1, "1111111", "pruefer-bot[bot]"); err != nil {
		t.Fatalf("postDiffUnavailableNoticeOnce: %v", err)
	}
	if f.addCommentCount() != 1 {
		t.Fatalf("addCommentCount = %d, want 1", f.addCommentCount())
	}
	if !strings.Contains(f.addedBodies[0], "1111111") {
		t.Errorf("posted body = %q, want it to reference sha1", f.addedBodies[0])
	}
}

func TestPostDiffUnavailableNoticeOnce_SkipsWhenAlreadyNoticed(t *testing.T) {
	f := &fakeCommenter{comments: []gh.Comment{
		{Author: "pruefer-bot[bot]", Body: buildDiffUnavailableNoticeBody("1111111")},
	}}
	if err := postDiffUnavailableNoticeOnce(f, "owner", "repo", 1, "1111111", "pruefer-bot[bot]"); err != nil {
		t.Fatalf("postDiffUnavailableNoticeOnce: %v", err)
	}
	if f.addCommentCount() != 0 {
		t.Errorf("addCommentCount = %d, want 0 (notice already posted for this SHA)", f.addCommentCount())
	}
}

func TestPostDiffUnavailableNoticeOnce_RepeatedCallsPostExactlyOnce(t *testing.T) {
	f := &fakeCommenter{}
	for i := 0; i < 3; i++ {
		if err := postDiffUnavailableNoticeOnce(f, "owner", "repo", 1, "1111111", "pruefer-bot[bot]"); err != nil {
			t.Fatalf("call %d: postDiffUnavailableNoticeOnce: %v", i, err)
		}
	}
	if f.addCommentCount() != 1 {
		t.Fatalf("addCommentCount = %d, want exactly 1 across 3 calls", f.addCommentCount())
	}
}

func TestPostDiffUnavailableNoticeOnce_FetchErrorFailsClosed(t *testing.T) {
	f := &fakeCommenter{fetchErr: fmt.Errorf("rate limited")}
	if err := postDiffUnavailableNoticeOnce(f, "owner", "repo", 1, "1111111", "pruefer-bot[bot]"); err == nil {
		t.Fatal("expected fetch error to propagate")
	}
	if f.addCommentCount() != 0 {
		t.Error("expected no comment posted when the idempotency fetch fails")
	}
}

func TestPostDiffUnavailableNoticeOnce_IgnoresHumanCommentQuotingMarker(t *testing.T) {
	sha := "0123456789abcdef"
	quoted := "I saw this notice earlier:\n\n" + buildDiffUnavailableNoticeBody(sha)
	f := &fakeCommenter{comments: []gh.Comment{{DatabaseID: 5, Author: "alice", Body: quoted}}}
	if err := postDiffUnavailableNoticeOnce(f, "owner", "repo", 1, sha, "pruefer-bot[bot]"); err != nil {
		t.Fatalf("postDiffUnavailableNoticeOnce: %v", err)
	}
	if f.addCommentCount() != 1 || len(f.updatedBodies) != 0 {
		t.Fatalf("add=%d updated=%d, want 1/0: a human comment quoting the marker must not be treated as the notice", f.addCommentCount(), len(f.updatedBodies))
	}
	if f.comments[0].Body != quoted {
		t.Errorf("human comment body changed: %q", f.comments[0].Body)
	}
}

// The marker is a cross-package contract (#2647, ADR 2647): the engine
// (engine/notice_marker.go isPrueferDiffNotice) treats a conversation comment
// from an opted-in Pruefer that ends in exactly this marker as a notice, not
// feedback, so it starts no worker and charges no review cycle. A change to the
// marker form, or text after it in either notice, would silently reintroduce
// that loop. This test pins the form and the "last line of both kinds" property.
func TestNoticeMarkerContractWithEngine(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const want = "<!-- pruefer:diff-too-large:" + sha + " -->"
	if got := diffTooLargeMarker(sha); got != want {
		t.Fatalf("diffTooLargeMarker = %q, want exactly %q", got, want)
	}
	bodies := map[string]string{
		"diff unavailable":                buildDiffUnavailableNoticeBody(sha),
		"too large after fetch, reviewed": buildDiffTooLargeAfterFetchNoticeBody(sha, 2000, 1000, []string{"a.go"}, []string{"b.go"}, true),
		"too large after fetch, nothing":  buildDiffTooLargeAfterFetchNoticeBody(sha, 2000, 1000, []string{"a.go"}, nil, false),
		"too large after fetch, no lists": buildDiffTooLargeAfterFetchNoticeBody(sha, 2000, 1000, nil, nil, true),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			if n := strings.Count(body, "<!-- pruefer:diff-too-large:"); n != 1 {
				t.Errorf("want exactly one marker opener, got %d in %q", n, body)
			}
			lines := strings.Split(strings.TrimRight(body, " \t\r\n"), "\n")
			if last := strings.TrimSpace(lines[len(lines)-1]); last != want {
				t.Errorf("last non-empty line = %q, want exactly the marker %q", last, want)
			}
		})
	}
}

// #2668 acceptance: a PR pushed 20 times with the same omissions keeps ONE
// notice comment, updated in place for each new head SHA.
func TestPostDiffTooLargeAfterFetchNoticeOnce_TwentyPushesOneNoticeUpdatedInPlace(t *testing.T) {
	f := &fakeCommenter{}
	omissions := func() ([]string, []string) { return []string{"vendor/x.go"}, []string{"huge.jsonl"} }
	for i := 0; i < 20; i++ {
		sha := fmt.Sprintf("%040x", i+1)
		ex, tr := omissions()
		if err := postDiffTooLargeAfterFetchNoticeOnce(f, "owner", "repo", 1, sha, "pruefer-bot[bot]", 6000, 1000, ex, tr, true); err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	if f.addCommentCount() != 1 {
		t.Errorf("addCommentCount = %d, want 1 (only the first push posts a comment)", f.addCommentCount())
	}
	if len(f.updatedBodies) != 19 {
		t.Errorf("updatedBodies = %d, want 19 (each later push edits the same comment)", len(f.updatedBodies))
	}
	if len(f.comments) != 1 {
		t.Fatalf("comments = %d, want exactly 1 notice comment", len(f.comments))
	}
	if !strings.Contains(f.comments[0].Body, diffTooLargeMarker(fmt.Sprintf("%040x", 20))) {
		t.Errorf("final notice body does not carry the latest head SHA marker: %q", f.comments[0].Body)
	}
	if strings.Contains(f.comments[0].Body, diffTooLargeMarker(fmt.Sprintf("%040x", 1))) {
		t.Errorf("final notice body still carries the first head SHA marker: %q", f.comments[0].Body)
	}
	if !strings.Contains(f.comments[0].Body, "huge.jsonl") {
		t.Errorf("final notice body lost the omitted file list: %q", f.comments[0].Body)
	}
}

func TestPostDiffTooLargeAfterFetchNoticeOnce_SameHeadNoWrite(t *testing.T) {
	f := &fakeCommenter{}
	if err := postDiffTooLargeAfterFetchNoticeOnce(f, "owner", "repo", 1, "1111111", "pruefer-bot[bot]", 6000, 1000, nil, []string{"huge.jsonl"}, true); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := postDiffTooLargeAfterFetchNoticeOnce(f, "owner", "repo", 1, "1111111", "pruefer-bot[bot]", 6000, 1000, nil, []string{"huge.jsonl"}, true); err != nil {
		t.Fatalf("second: %v", err)
	}
	if f.addCommentCount() != 1 || len(f.updatedBodies) != 0 {
		t.Errorf("add=%d updated=%d, want 1/0 for an unchanged head", f.addCommentCount(), len(f.updatedBodies))
	}
}

func TestPostDiffUnavailableNoticeOnce_UpdatesExistingAfterFetchNotice(t *testing.T) {
	f := &fakeCommenter{comments: []gh.Comment{
		{DatabaseID: 7, Author: "pruefer-bot[bot]", Body: buildDiffTooLargeAfterFetchNoticeBody("1111111", 6000, 1000, nil, []string{"huge.jsonl"}, true)},
	}}
	if err := postDiffUnavailableNoticeOnce(f, "owner", "repo", 1, "2222222", "pruefer-bot[bot]"); err != nil {
		t.Fatalf("postDiffUnavailableNoticeOnce: %v", err)
	}
	if f.addCommentCount() != 0 {
		t.Errorf("addCommentCount = %d, want 0 — the existing notice is edited in place", f.addCommentCount())
	}
	if len(f.updatedBodies) != 1 || len(f.updatedIDs) != 1 || f.updatedIDs[0] != 7 {
		t.Errorf("updatedIDs = %v, want [7]", f.updatedIDs)
	}
	if !strings.Contains(f.comments[0].Body, diffTooLargeMarker("2222222")) {
		t.Errorf("updated body = %q, want the new head SHA marker", f.comments[0].Body)
	}
}

func TestPostOrUpdateDiffTooLargeNotice_UpdateErrorPropagates(t *testing.T) {
	f := &fakeCommenter{
		comments:  []gh.Comment{{DatabaseID: 9, Author: "pruefer-bot[bot]", Body: buildDiffUnavailableNoticeBody("1111111")}},
		updateErr: fmt.Errorf("rate limited"),
	}
	if err := postDiffTooLargeAfterFetchNoticeOnce(f, "owner", "repo", 1, "2222222", "pruefer-bot[bot]", 6000, 1000, nil, []string{"huge.jsonl"}, true); err == nil {
		t.Fatal("expected the update error to propagate")
	}
	if f.addCommentCount() != 0 {
		t.Error("a failed update must not fall back to posting a duplicate notice")
	}
}
