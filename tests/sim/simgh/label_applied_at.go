package simgh

import "time"

// ForgetLabelAppliedAt models a label that is on an issue but whose `labeled`
// event the applied-time lookup cannot find (#2673): FetchLabelAppliedAt then
// answers production's "no such event found" zero time while the label stays
// present. Fixture-only.
func (s *Sim) ForgetLabelAppliedAt(ownerRepo string, issueNumber int, label string) *Sim {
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
	delete(iss.labelAppliedAt, label)
	return s
}

// SeedLabelAppliedAt sets the time FetchLabelAppliedAt reports for a label that
// is already on the issue (#2673). Fixture-only.
func (s *Sim) SeedLabelAppliedAt(ownerRepo string, issueNumber int, label string, at time.Time) *Sim {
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
	iss.labelAppliedAt[label] = at
	return s
}
