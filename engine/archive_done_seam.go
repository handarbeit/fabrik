package engine

// SetArchiveNotFoundBackoffDisabledForTest restores the archive scan's re-read of
// an item whose completion-label applied time was not found on every poll (#2673,
// ADR 2673) and returns the restore function. It is how the engine and sim twins
// show they are not vacuous.
func (e *Engine) SetArchiveNotFoundBackoffDisabledForTest() (restore func()) {
	e.archiveBackoffOff.Store(true)
	return func() { e.archiveBackoffOff.Store(false) }
}

// SetArchiveEligibleMemoDisabledForTest removes the engine-level memo of found
// eligible-at times (#2673), leaving only the Store's CooldownAt entry as the
// cache, and returns the restore function.
func (e *Engine) SetArchiveEligibleMemoDisabledForTest() (restore func()) {
	e.archiveMemoOff.Store(true)
	return func() { e.archiveMemoOff.Store(false) }
}

// SetArchiveClosedAtFallbackDisabledForTest removes the closedAt anchor the
// archive scan uses when an issue's event history is too large to read (#2677,
// ADR 2677), so that refusal is treated like any other label-time error, and
// returns the restore function.
func (e *Engine) SetArchiveClosedAtFallbackDisabledForTest() (restore func()) {
	e.archiveClosedAtFallbackOff.Store(true)
	return func() { e.archiveClosedAtFallbackOff.Store(false) }
}
