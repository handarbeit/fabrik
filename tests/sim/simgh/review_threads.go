package simgh

// Review-thread reads (#2645, ADR 2645).
//
// simgh implements engine.GitHubClient, which sits above github.Client's HTTP
// and paging layer, so it cannot literally return threads across pages: the
// wire paging is proved by the github package's cursor-aware tests and the
// wire-contract fixtures. What the sim models is the engine-visible
// consequence: the paged reader delivers every unresolved thread however many
// there are, and the pre-ADR reader delivered only those among the 50 oldest.

// reviewThreadFirstPage is the first-page size of the pre-ADR-2645 reader.
const reviewThreadFirstPage = 50

// SetReviewThreadPagingDisabledForTest makes the sim's thread reads behave as
// the unpaged reader did: only the 50 oldest threads of a PR are visible. It is
// the neutralisation seam of the review-thread paging twin
// (tests/sim/review_thread_paging_test.go): with it set that twin must fail.
// Per-instance, so sim tests stay t.Parallel()-safe.
func (s *Sim) SetReviewThreadPagingDisabledForTest(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unpagedThreadReader = on
}

// SeedReviewThreadsOmitted records that the engine's reader left n review
// threads of the PR unread (the safety bound), surfaced as
// ProjectItem.LinkedPRThreadsOmitted.
func (s *Sim) SeedReviewThreadsOmitted(ownerRepo string, prNumber, n int) *Sim {
	r, ok := s.repoForSeed(ownerRepo)
	if !ok {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pr, ok := r.prs[prNumber]
	if !ok {
		s.fail("simgh: PR %s#%d not found", ownerRepo, prNumber)
		return s
	}
	pr.threadsOmitted = n
	return s
}

// visibleThreadsLocked returns the set of thread IDs the reader sees and how
// many of them are resolved, or (nil, 0) when every thread is visible. s.mu
// must be held.
func (s *Sim) visibleThreadsLocked(pr *prRecord) (map[string]bool, int) {
	if !s.unpagedThreadReader {
		return nil, 0
	}
	visible := make(map[string]bool, reviewThreadFirstPage)
	resolved := 0
	for _, c := range pr.reviewThreadComment {
		if visible[c.reviewThreadID] {
			continue
		}
		if len(visible) >= reviewThreadFirstPage {
			continue
		}
		visible[c.reviewThreadID] = true
		if c.threadResolved {
			resolved++
		}
	}
	return visible, resolved
}

// SeedResolvedReviewThread seeds a single-comment review thread that is already
// resolved, as the oldest threads of a long PR are: it counts toward
// ProjectItem.LinkedPRResolvedThreadCount and never surfaces as feedback.
func (s *Sim) SeedResolvedReviewThread(ownerRepo string, prNumber int, author, body, path string, line int) *Sim {
	s.SeedReviewThreadComment(ownerRepo, prNumber, author, body, path, line)
	r, ok := s.repoForSeed(ownerRepo)
	if !ok {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pr, ok := r.prs[prNumber]
	if !ok || len(pr.reviewThreadComment) == 0 {
		return s
	}
	pr.reviewThreadComment[len(pr.reviewThreadComment)-1].threadResolved = true
	pr.resolvedThreads++
	return s
}
