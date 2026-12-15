package engine

import (
	"errors"
	"fmt"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/itemstate"
)

// #2679, ADR 2679: every reader of a label time takes a safe branch when the
// time is *unknown* (a truncated event history the consistency check could not
// settle) — never zero, never an older time, and never a riskier outcome.

func unknownErr(kind, label string) error {
	return fmt.Errorf("%s time of %q on o/r#1: %w", kind, label, gh.ErrLabelTimeUnknown)
}

func unknownClient() *mockGitHubClient {
	return &mockGitHubClient{
		fetchLabelAppliedAtFn: func(_, _ string, _ int, l string) (time.Time, error) {
			return time.Time{}, unknownErr("applied", l)
		},
		fetchLabelRemovedAtFn: func(_, _ string, _ int, l string) (time.Time, error) {
			return time.Time{}, unknownErr("removed", l)
		},
	}
}

// --- row 1: the pause-resume anchor (D2) ---

func TestResumeAuthorised_UnknownPauseTime(t *testing.T) {
	pausedAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	before := gh.Comment{ID: "b", Author: "alice", Body: "old", CreatedAt: pausedAt.Add(-time.Hour)}
	after := gh.Comment{ID: "a", Author: "alice", Body: "new", CreatedAt: pausedAt.Add(time.Hour)}

	seed := func(e *Engine, record bool) {
		e.store.Apply(itemstate.IssueOpened{Item: gh.ProjectItem{ID: "I", Number: 1, Repo: "owner/repo", Status: "Research"}})
		if record {
			e.store.Apply(itemstate.LabelAppliedAtRecorded{Repo: "owner/repo", Number: 1, Label: pauseLabel, At: pausedAt})
		}
	}
	item := func(cs ...gh.Comment) gh.ProjectItem {
		return gh.ProjectItem{Number: 1, Repo: "owner/repo", Status: "Research", Comments: cs}
	}

	t.Run("recorded pause time refuses a comment that predates it", func(t *testing.T) {
		eng := testEngine(t, unknownClient(), &mockClaudeInvoker{})
		seed(eng, true)
		ok, _, refused := eng.resumeAuthorised(item(before))
		if ok || refused != 1 {
			t.Errorf("ok=%v refused=%d, want a refused resume", ok, refused)
		}
	})
	t.Run("recorded pause time resumes on a later comment", func(t *testing.T) {
		eng := testEngine(t, unknownClient(), &mockClaudeInvoker{})
		seed(eng, true)
		if ok, _, _ := eng.resumeAuthorised(item(before, after)); !ok {
			t.Error("a comment after the pause must resume")
		}
	})
	t.Run("no recorded time keeps ADR 1813: resume", func(t *testing.T) {
		eng := testEngine(t, unknownClient(), &mockClaudeInvoker{})
		seed(eng, false)
		if ok, _, _ := eng.resumeAuthorised(item(before)); !ok {
			t.Error("with no anchor an indeterminate input resumes")
		}
	})
	t.Run("neutralised: resumes on the predating comment (non-vacuity)", func(t *testing.T) {
		eng := testEngine(t, unknownClient(), &mockClaudeInvoker{})
		eng.SetUnknownPauseFallbackDisabledForTest(true)
		seed(eng, true)
		if ok, _, _ := eng.resumeAuthorised(item(before)); !ok {
			t.Error("neutralised fallback should resume")
		}
	})
}

// --- row 2: the CI backstop and sibling dwells (D3) ---

func TestEffectiveAnchor_UnknownRemovalTime(t *testing.T) {
	item := gh.ProjectItem{Number: 7, Repo: "owner/repo"}
	applied := time.Now().Add(-5 * time.Hour)
	window := 30 * time.Minute
	key := ciBackstopKey("owner/repo", 7) + "|test"

	t.Run("not yet established inside the window: does not escalate", func(t *testing.T) {
		eng := testEngineForMerge(t, unknownClient())
		anchor := eng.effectiveAnchor(item, "owner", "repo", "t", "test", applied, window)
		if time.Since(anchor) >= window {
			t.Errorf("anchor %v would escalate on an unknown removal time", anchor)
		}
	})
	t.Run("still unknown after one window: the label anchor, so it escalates", func(t *testing.T) {
		eng := testEngineForMerge(t, unknownClient())
		st := time.Now().Add(-window - time.Minute)
		eng.anchorUnknownSince.Store(key, anchorUnknownEpisode{since: st, last: time.Now()})
		if got := eng.effectiveAnchor(item, "owner", "repo", "t", "test", applied, window); !got.Equal(applied) {
			t.Errorf("got %v, want the label anchor %v", got, applied)
		}
	})
	t.Run("a successful read clears the clock", func(t *testing.T) {
		resumed := time.Now().Add(-time.Minute)
		client := &mockGitHubClient{fetchLabelRemovedAtFn: removedAtFn(resumed, nil)}
		eng := testEngineForMerge(t, client)
		eng.anchorUnknownSince.Store(key, anchorUnknownEpisode{since: time.Now(), last: time.Now()})
		eng.effectiveAnchor(item, "owner", "repo", "t", "test", applied, window)
		if _, ok := eng.anchorUnknownSince.Load(key); ok {
			t.Error("unknown clock not cleared by a successful read")
		}
	})
	t.Run("clocks are per purpose: a long-window site's episode does not shorten another site's grace", func(t *testing.T) {
		eng := testEngineForMerge(t, unknownClient())
		old := time.Now().Add(-window - time.Minute)
		// The 4h-window site began its episode long ago; the 30m site has none.
		eng.anchorUnknownSince.Store(ciBackstopKey("owner/repo", 7)+"|backstop", anchorUnknownEpisode{since: old, last: time.Now()})
		anchor := eng.effectiveAnchor(item, "owner", "repo", "t", "dwell", applied, window)
		if time.Since(anchor) >= window {
			t.Errorf("anchor %v escalated a site that has no episode of its own", anchor)
		}
	})
	t.Run("a stale episode does not carry into a later pause", func(t *testing.T) {
		eng := testEngineForMerge(t, unknownClient())
		old := time.Now().Add(-3 * window)
		eng.anchorUnknownSince.Store(key, anchorUnknownEpisode{since: old, last: old})
		anchor := eng.effectiveAnchor(item, "owner", "repo", "t", "test", applied, window)
		if time.Since(anchor) >= window {
			t.Errorf("anchor %v inherited a stale episode", anchor)
		}
	})
	t.Run("a label re-applied after the episode began restarts it", func(t *testing.T) {
		eng := testEngineForMerge(t, unknownClient())
		reapplied := time.Now().Add(-10 * time.Minute)
		old := time.Now().Add(-window - time.Minute)
		eng.anchorUnknownSince.Store(key, anchorUnknownEpisode{since: old, last: time.Now()})
		anchor := eng.effectiveAnchor(item, "owner", "repo", "t", "test", reapplied, window)
		if time.Since(anchor) >= window {
			t.Errorf("anchor %v inherited an episode from before the label was re-applied", anchor)
		}
	})
	t.Run("neutralised: the label anchor at once (non-vacuity)", func(t *testing.T) {
		eng := testEngineForMerge(t, unknownClient())
		eng.SetUnknownAnchorBoundDisabledForTest(true)
		if got := eng.effectiveAnchor(item, "owner", "repo", "t", "test", applied, window); !got.Equal(applied) {
			t.Errorf("got %v, want the label anchor", got)
		}
	})
	t.Run("another error keeps the existing fail-safe", func(t *testing.T) {
		client := &mockGitHubClient{fetchLabelRemovedAtFn: removedAtFn(time.Time{}, errors.New("boom"))}
		eng := testEngineForMerge(t, client)
		if got := eng.effectiveAnchor(item, "owner", "repo", "t", "test", applied, window); !got.Equal(applied) {
			t.Errorf("got %v, want the label anchor", got)
		}
	})
}

// --- row 6: the lock-orphan reclaim (D4) ---

func TestSettleOrphanedLocks_UnknownLabelAgeHoldsThenReclaims(t *testing.T) {
	h := &orphanHarness{labels: map[int][]string{9: {"fabrik:editing"}}}
	eng, clk := newOrphanEngine(t, h)
	eng.client = unknownOrphanClient(h)
	eng.SetLockOrphanGraceForTest(3 * time.Minute)
	seedOrphanItem(t, eng, 9, "fabrik:editing")

	eng.settleOrphanedLocks()
	clk.Advance(4 * time.Minute) // past grace, inside 2x grace
	eng.settleOrphanedLocks()
	if len(h.removed) != 0 {
		t.Fatalf("reclaimed %v although the label's age is unknown", h.removed)
	}
	clk.Advance(3 * time.Minute) // past 2x grace
	eng.settleOrphanedLocks()
	if len(h.removed) != 1 {
		t.Fatalf("removed = %v, want the reclaim once past twice the grace", h.removed)
	}
}

func TestSettleOrphanedLocks_UnknownLabelAgeNeutralisedReclaimsAtGrace(t *testing.T) {
	h := &orphanHarness{labels: map[int][]string{9: {"fabrik:editing"}}}
	eng, clk := newOrphanEngine(t, h)
	eng.client = unknownOrphanClient(h)
	eng.SetLockOrphanUnknownHoldDisabledForTest(true)
	eng.SetLockOrphanGraceForTest(3 * time.Minute)
	seedOrphanItem(t, eng, 9, "fabrik:editing")
	eng.settleOrphanedLocks()
	clk.Advance(4 * time.Minute)
	eng.settleOrphanedLocks()
	if len(h.removed) != 1 {
		t.Fatalf("removed = %v, want the pre-#2679 reclaim at the grace (non-vacuity)", h.removed)
	}
}

func unknownOrphanClient(h *orphanHarness) *mockGitHubClient {
	c := unknownClient()
	c.fetchLabelsFn = func(_, _ string, n int) ([]string, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return append([]string(nil), h.labels[n]...), nil
	}
	c.removeLabelFromIssueFn = func(_, _ string, n int, l string) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.removed = append(h.removed, itemKey(n, l))
		h.labels[n] = nil
		return nil
	}
	return c
}

// --- row 3: the Store-first helper never caches an unknown ---

func TestLabelAppliedAt_UnknownIsNeverCached(t *testing.T) {
	eng := testEngine(t, unknownClient(), &mockClaudeInvoker{})
	item := gh.ProjectItem{ID: "I", Number: 3, Repo: "owner/repo", Status: "Review"}
	eng.store.Apply(itemstate.IssueOpened{Item: item})
	at, err := eng.labelAppliedAt(item, "owner", "repo", "fabrik:awaiting-ci", readerCIWait)
	if !errors.Is(err, gh.ErrLabelTimeUnknown) || !at.IsZero() {
		t.Fatalf("got (%v, %v), want zero and ErrLabelTimeUnknown", at, err)
	}
	if snap, err := eng.store.Get("owner/repo", 3); err == nil && !snap.LabelAppliedAt("fabrik:awaiting-ci").IsZero() {
		t.Error("an unknown time was recorded in the Store")
	}
}

// --- row 5: clean-stop resume: unknown label events are doubt, nothing is lifted ---

func TestResumeCleanStopPauses_UnknownLabelEventTimeWritesNothing(t *testing.T) {
	for _, which := range []string{"applied", "removed"} {
		t.Run(which, func(t *testing.T) {
			h := &csHarness{}
			client := csClient(h, csEvidence())
			if which == "applied" {
				client.fetchLabelAppliedAtFn = func(_, _ string, _ int, l string) (time.Time, error) {
					return time.Time{}, unknownErr("applied", l)
				}
			} else {
				client.fetchLabelRemovedAtFn = func(_, _ string, _ int, l string) (time.Time, error) {
					return time.Time{}, unknownErr("removed", l)
				}
			}
			eng := csEngine(t, client, true)
			board := csBoard(1)
			for i := 0; i < 6; i++ {
				eng.resumeCleanStopPauses(board)
			}
			if len(h.order) != 0 {
				t.Errorf("an unknown label time lifted a pause: %v", h.order)
			}
		})
	}
}

// --- row 7: label repair: an unknown removal history never authorises a re-apply ---

func TestLabelRepair_UnknownRemovalHistoryDoesNotReapplyThePause(t *testing.T) {
	f := newLabelRepairFixture(t)
	f.e.noteLabelIntent("owner/repo", 1, "fabrik:paused", true)
	f.client.fetchLabelRemovedAtFn = func(_, _ string, _ int, l string) (time.Time, error) {
		return time.Time{}, unknownErr("removed", l)
	}
	f.e.repairLabel(f.divergence("fabrik:paused", "added"))
	if f.adds() != 0 {
		t.Fatal("re-applied a pause although whether a person lifted it is unknown")
	}
	if f.problems() != 1 {
		t.Errorf("problems=%d, want the unreadable history reported", f.problems())
	}
}
