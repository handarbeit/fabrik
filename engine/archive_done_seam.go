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
