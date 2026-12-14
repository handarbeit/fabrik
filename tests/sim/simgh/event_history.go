package simgh

import "time"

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
