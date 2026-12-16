package simgh

import (
	"fmt"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

// SeedClosedAt sets the closed_at FetchIssue reports for a closed issue (#2677).
// Fixture-only; the issue must already be closed for it to be reported.
func (s *Sim) SeedClosedAt(ownerRepo string, issueNumber int, at time.Time) *Sim {
	r, ok := s.repoForSeed(ownerRepo)
	if !ok {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	iss, ok := r.issues[issueNumber]
	if !ok {
		s.fail("simgh: issue %s#%d not found", ownerRepo, issueNumber)
		return s
	}
	iss.closedAt = at
	return s
}

// SeedEventHistoryTooLarge makes FetchLabelAppliedAt fail for the issue with the
// error GitHub's issue-events endpoint produces for more than 10,000 events: a
// 422 matching gh.ErrEventHistoryTooLarge (#2677). The sim has no event log, so
// the wire shape is covered at the github/ layer. Fixture-only.
func (s *Sim) SeedEventHistoryTooLarge(ownerRepo string, issueNumber int) *Sim {
	r, ok := s.repoForSeed(ownerRepo)
	if !ok {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	iss, ok := r.issues[issueNumber]
	if !ok {
		s.fail("simgh: issue %s#%d not found", ownerRepo, issueNumber)
		return s
	}
	iss.eventHistoryTooLarge = true
	return s
}

func labelTimeUnknownErr(kind, label string, issueNumber int) error {
	return fmt.Errorf("%s time of %q on #%d: %w", kind, label, issueNumber, gh.ErrLabelTimeUnknown)
}

// SeedLabelTimeUnknown makes FetchLabelAppliedAt and FetchLabelRemovedAt fail
// for one label of an issue with gh.ErrLabelTimeUnknown (#2679, ADR 2679): the
// outcome of production's consistency check when GitHub returns a truncated
// event history and the GraphQL timeline cannot settle the time either. The sim
// has no event log, so it models the consequence only; the wire behaviour is
// proved at the github/ layer. Fixture-only.
func (s *Sim) SeedLabelTimeUnknown(ownerRepo string, issueNumber int, label string) *Sim {
	r, ok := s.repoForSeed(ownerRepo)
	if !ok {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	iss, ok := r.issues[issueNumber]
	if !ok {
		s.fail("simgh: issue %s#%d not found", ownerRepo, issueNumber)
		return s
	}
	if iss.labelTimeUnknown == nil {
		iss.labelTimeUnknown = map[string]bool{}
	}
	iss.labelTimeUnknown[label] = true
	return s
}

// ClearLabelTimeUnknown undoes SeedLabelTimeUnknown for one label.
func (s *Sim) ClearLabelTimeUnknown(ownerRepo string, issueNumber int, label string) *Sim {
	r, ok := s.repoForSeed(ownerRepo)
	if !ok {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if iss, ok := r.issues[issueNumber]; ok {
		delete(iss.labelTimeUnknown, label)
	}
	return s
}
