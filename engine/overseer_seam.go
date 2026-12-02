package engine

import "github.com/handarbeit/fabrik/internal/localapi"

// OverseerActorForTest returns the overseer action implementation (#1969,
// ADR-1966-c) so tests/sim, which drives the engine through PollOnce and never
// reaches startLocalAPI, can call an action and then poll. Production wires the
// same value into the local API server from startLocalAPI; nothing else calls
// this.
func (e *Engine) OverseerActorForTest() localapi.Actor { return e.overseerActor() }

// SetOverseerLiveLookupDisabledForTest neutralises the live lookup of a
// not-yet-cached board item (#2644): promote, set_autonomy and move_parked then
// answer not_found on a Store miss, as before. Test seam only (per-Engine).
func (e *Engine) SetOverseerLiveLookupDisabledForTest(off bool) { e.overseerLookupOff.Store(off) }
