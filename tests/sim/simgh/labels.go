package simgh

import (
	"fmt"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

// FetchLabels returns the labels currently applied to an issue.
func (s *Sim) FetchLabels(owner, repo string, issueNumber int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	iss, err := s.issueLocked(owner, repo, issueNumber)
	if err != nil {
		return nil, err
	}
	return cloneStrings(iss.labels), nil
}

// AddLabelToIssue applies a label, stamping the application time from the
// injected clock. Idempotent: re-adding an already-applied label leaves the
// original applied-at intact, matching GitHub (which emits no new "labeled"
// event for a label already present, though it does bump updated_at). Three engine mechanisms anchor timeouts
// on that timestamp, so refreshing it here would silently reset their clocks.
func (s *Sim) AddLabelToIssue(owner, repo string, issueNumber int, labelName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.lookupRepo(owner, repo)
	if err != nil {
		return err
	}
	iss, err := s.issueLocked(owner, repo, issueNumber)
	if err != nil {
		return err
	}
	if s.consumeDroppedLabelWriteLocked(LabelEventLabeled, labelName) {
		return nil
	}
	now := s.now()
	if contains(iss.labels, labelName) {
		// GitHub records no timeline event for re-adding a present label but
		// still bumps the issue's updated_at (#2530, verified live). The
		// applied-at and the label events stay untouched.
		iss.updatedAt = now
		s.stampIssueWriteLocked(owner, repo, issueNumber, now)
		return nil
	}
	iss.labels = append(iss.labels, labelName)
	iss.labelAppliedAt[labelName] = now
	iss.recordLabelEvent(LabelEventLabeled, labelName, now)
	iss.updatedAt = now
	s.stampIssueWriteLocked(owner, repo, issueNumber, now)
	r.labelVocab[labelName] = true
	return nil
}

// RemoveLabelFromIssue removes a label, returning a wrapped gh.ErrNotFound when
// the label was not applied.
//
// The error is the point. Production issues a DELETE that GitHub answers with a
// 404 for a label the issue does not carry, and restDelete propagates it — so
// roughly a dozen engine call sites branch on errors.Is(err, gh.ErrNotFound)
// from this exact call (engine/settle.go, stages.go, item.go, mutate.go,
// poll.go, dependencies.go and others; mutate.go's comment distinguishes an
// ErrNotFound removal's echo behaviour from a real one). Returning nil would
// make every one of those branches permanently unreachable in a sim-backed
// test: a bug in the ErrNotFound-specific handling would pass green here and
// fail against real GitHub.
//
// The engine tolerating this error is not a reason for the model to hide it —
// tolerating it is the behaviour under test.
func (s *Sim) RemoveLabelFromIssue(owner, repo string, issueNumber int, labelName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	iss, err := s.issueLocked(owner, repo, issueNumber)
	if err != nil {
		return err
	}
	if s.consumeDroppedLabelWriteLocked(LabelEventUnlabeled, labelName) {
		return nil
	}
	updated, removed := removeString(iss.labels, labelName)
	if !removed {
		return fmt.Errorf("removing label %q from %s#%d: %w",
			labelName, repoKey(owner, repo), issueNumber, gh.ErrNotFound)
	}
	now := s.now()
	iss.labels = updated
	delete(iss.labelAppliedAt, labelName)
	iss.recordLabelEvent(LabelEventUnlabeled, labelName, now)
	iss.updatedAt = now
	s.stampIssueWriteLocked(owner, repo, issueNumber, now)
	return nil
}

// LabelEventKind names the two issue-event kinds GitHub's events log records
// for labels.
type LabelEventKind string

const (
	LabelEventLabeled   LabelEventKind = "labeled"
	LabelEventUnlabeled LabelEventKind = "unlabeled"
)

// LabelEvent is one entry in an issue's label-event log. Seq is 1-based and
// strictly increasing per issue; At is the injected clock's reading at the
// mutation (#2059); there is no actor (see FIDELITY.md).
type LabelEvent struct {
	Seq   int64
	Kind  LabelEventKind
	Label string
	At    time.Time
}

// recordLabelEvent appends to the issue's event log, stamped at. Caller must
// hold mu.
func (i *issueRecord) recordLabelEvent(kind LabelEventKind, label string, at time.Time) {
	i.labelEvents = append(i.labelEvents, LabelEvent{
		Seq: int64(len(i.labelEvents)) + 1, Kind: kind, Label: label, At: at,
	})
}

// LabelEvents returns the issue's ordered label-event log: one "labeled" entry
// per add that actually changed state and one "unlabeled" per remove that
// actually did. Unlike the mutation log, a no-op re-add of a present label
// records nothing — exactly as GitHub's events log emits no event for it — so
// it can prove a label really left and returned.
func (s *Sim) LabelEvents(owner, repo string, issueNumber int) ([]LabelEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	iss, err := s.issueLocked(owner, repo, issueNumber)
	if err != nil {
		return nil, err
	}
	return append([]LabelEvent(nil), iss.labelEvents...), nil
}

// LastLabelEventSeq returns the Seq of the issue's most recent label event, or 0
// if none. Capture it before an action to scope a later LabelEvents scan to
// events after that point.
func (s *Sim) LastLabelEventSeq(owner, repo string, issueNumber int) (int64, error) {
	evs, err := s.LabelEvents(owner, repo, issueNumber)
	if err != nil {
		return 0, err
	}
	if len(evs) == 0 {
		return 0, nil
	}
	return evs[len(evs)-1].Seq, nil
}

// FetchLabelAppliedAt returns when a label was applied to an issue.
//
// This is not incidental metadata: the review-gate timeout and bot re-prompt
// ladder, the CI settle scan, and the Done-archive scan all anchor their
// deadlines on it. Returning a zero time for an absent label mirrors
// production's "no such event found" outcome rather than erroring.
func (s *Sim) FetchLabelAppliedAt(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	iss, err := s.issueLocked(owner, repo, issueNumber)
	if err != nil {
		return time.Time{}, err
	}
	if iss.eventHistoryTooLarge {
		return time.Time{}, fmt.Errorf("fetching issue events for #%d: %w: %w", issueNumber, gh.ErrEventHistoryTooLarge, gh.ErrUnprocessableEntity)
	}
	if iss.labelTimeUnknown[labelName] {
		return time.Time{}, labelTimeUnknownErr("applied", labelName, issueNumber)
	}
	return iss.labelAppliedAt[labelName], nil
}

// FetchLabelRemovedAt returns when a label was last removed from an issue: the
// newest `unlabeled` event for it in the label-event log, or the zero time when
// there is none — production's "no such event found" outcome (#2059). Unlike
// FetchLabelAppliedAt this reads the event log, because removal deletes the
// applied-at entry and GitHub keeps the history.
func (s *Sim) FetchLabelRemovedAt(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	iss, err := s.issueLocked(owner, repo, issueNumber)
	if err != nil {
		return time.Time{}, err
	}
	if iss.labelTimeUnknown[labelName] {
		return time.Time{}, labelTimeUnknownErr("removed", labelName, issueNumber)
	}
	var latest time.Time
	for _, ev := range iss.labelEvents {
		if ev.Kind == LabelEventUnlabeled && ev.Label == labelName && ev.At.After(latest) {
			latest = ev.At
		}
	}
	return latest, nil
}

// SeedLabels ensures the repo's label vocabulary contains the static and
// per-stage labels the engine expects. The model records the vocabulary but
// does not enforce it on AddLabelToIssue — see FIDELITY.md.
func (s *Sim) SeedLabels(owner, repo string, stageNames []string, lockedUser string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.lookupRepo(owner, repo)
	if err != nil {
		return err
	}
	for _, stage := range stageNames {
		for _, suffix := range []string{"in_progress", "complete", "failed"} {
			r.labelVocab[fmt.Sprintf("stage:%s:%s", stage, suffix)] = true
		}
	}
	if lockedUser != "" {
		r.labelVocab["fabrik:locked:"+lockedUser] = true
	}
	return nil
}

// issueLocked resolves an issue. Caller must hold mu.
func (s *Sim) issueLocked(owner, repo string, issueNumber int) (*issueRecord, error) {
	r, err := s.lookupRepo(owner, repo)
	if err != nil {
		return nil, err
	}
	iss, ok := r.issues[issueNumber]
	if !ok {
		return nil, fmt.Errorf("simgh: issue %s#%d not found", repoKey(owner, repo), issueNumber)
	}
	return iss, nil
}

// prLocked resolves a pull request. Caller must hold mu.
func (s *Sim) prLocked(owner, repo string, prNumber int) (*repoState, *prRecord, error) {
	r, err := s.lookupRepo(owner, repo)
	if err != nil {
		return nil, nil, err
	}
	pr, ok := r.prs[prNumber]
	if !ok {
		return nil, nil, fmt.Errorf("simgh: PR %s#%d not found", repoKey(owner, repo), prNumber)
	}
	return r, pr, nil
}

// droppedLabelWrite is one pending DropLabelWrite rule.
type droppedLabelWrite struct {
	kind  LabelEventKind
	label string
	times int
}

// DropLabelWrite makes the next `times` label writes of the given kind
// (LabelEventLabeled = AddLabelToIssue, LabelEventUnlabeled =
// RemoveLabelFromIssue) for labelName return success without changing the
// issue: no label change, no event, no updated_at bump. It is the "the write was
// reported successful but did not stick" shape (#2551), which no error fault can
// express. The Instrumented layer still records the call, so a test sees that the
// engine wrote. Applies to every issue in the sim; a later DropLabelWrite for the
// same kind and label adds to the count.
func (s *Sim) DropLabelWrite(kind LabelEventKind, labelName string, times int) {
	if times <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.droppedLabelWrites {
		if r.kind == kind && r.label == labelName {
			r.times += times
			return
		}
	}
	s.droppedLabelWrites = append(s.droppedLabelWrites, &droppedLabelWrite{kind: kind, label: labelName, times: times})
}

// consumeDroppedLabelWriteLocked reports whether a write is dropped, consuming
// one use of the matching rule. Caller must hold mu.
func (s *Sim) consumeDroppedLabelWriteLocked(kind LabelEventKind, labelName string) bool {
	for _, r := range s.droppedLabelWrites {
		if r.kind == kind && r.label == labelName && r.times > 0 {
			r.times--
			return true
		}
	}
	return false
}
