package itemstate

import (
	"reflect"
	"strings"
	"unicode"
)

// KindUnclassified is the residual Change.Kind: a change whose mutation type is
// not known (a Reset notification, a nil mutation). It is counted, never hidden.
const KindUnclassified = "unclassified"

// Kinds the engine's wake policy keys on (#2674). Every other mutation reports
// its type name in kebab-case (see mutationKind), so the vocabulary is exactly
// the set of Mutation types plus the few multi-item names below: bounded by
// the code, never by item, repo or label.
const (
	KindWorkerEntered  = "worker-entered"
	KindWorkerExited   = "worker-exited"
	KindLockAcquired   = "local-lock-acquired"
	KindLockReleased   = "local-lock-released"
	KindLocalComment   = "local-comment-added"
	KindDeepFetch      = "item-deep-fetched"
	KindBoardReconcile = "board-reconciled"
	KindShallowBoard   = "shallow-board-item-updated"
	KindStatusRefresh  = "status-refreshed"
	KindProjectEdited  = "project-v2-item-edited"
	KindReset          = "reset"
)

// mutationKind names the mutation behind a Change: the kebab-case form of its
// concrete type name, after FromProbe/FromLiveRead wrappers are unwrapped.
func mutationKind(m Mutation) string {
	for {
		switch w := m.(type) {
		case FromProbe:
			m = w.Inner
			continue
		case FromLiveRead:
			m = w.Inner
			continue
		}
		break
	}
	if m == nil {
		return KindUnclassified
	}
	t := reflect.TypeOf(m)
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return kebab(t.Name())
}

// MutationKindForTest exposes mutationKind to tests in other packages.
func MutationKindForTest(m Mutation) string { return mutationKind(m) }

// kebab converts MixedCaps to kebab-case ("LocalLockAcquired" → "local-lock-acquired").
func kebab(s string) string {
	if s == "" {
		return KindUnclassified
	}
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if unicode.IsUpper(r) {
			prevLower := i > 0 && !unicode.IsUpper(rs[i-1])
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if i > 0 && (prevLower || (unicode.IsUpper(rs[i-1]) && nextLower)) {
				b.WriteByte('-')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
