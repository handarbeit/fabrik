package engine

import (
	"fmt"
	"time"

	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/internal/localapi"
	"github.com/handarbeit/fabrik/stages"
)

// The overseer live lookup (#2644, ADR 2644; amends ADR 1966-c's "resolved from
// Store.Peek only").
//
// An item freshly added to a parking column is not in the Store until the next
// poll: parking-column items are not deep-fetched and their webhooks create no
// record. promote, set_autonomy and move_parked therefore do one live lookup on a
// Store miss, seed the Store, and continue exactly as for a cache hit. The read
// tools stay cache-only. revalidate, advance and set_blocked_by keep the strict
// resolve, since they act on items already in the pipeline.
//
// This file is deliberately an overseer_*.go file: the localapi*.go / channel_*.go
// scans keep forbidding GitHub reads in their own files.

// resolveOrLookup is resolve plus the live lookup on a Store miss.
func (a *overseerActor) resolveOrLookup(issue string) (*overseerTarget, error) {
	repo, number, err := localAPIBackend{e: a.e}.resolveIssue(issue)
	if err != nil {
		return nil, err
	}
	snap, ok := a.e.store.Peek(repo, number)
	if !ok {
		if a.e.overseerLookupOff.Load() {
			return nil, localapi.Errorf(localapi.CodeNotFound, "%s is not an item this daemon manages", issueRef(repo, number))
		}
		if err := a.lookupBoardItem(repo, number); err != nil {
			return nil, err
		}
		// A poll or webhook may have seeded the item in between; the Store's
		// observed-at ordering keeps the newer record, and Peek sees the winner.
		snap, ok = a.e.store.Peek(repo, number)
		if !ok {
			return nil, localapi.Errorf(localapi.CodeNotFound, "%s is not an item this daemon manages", issueRef(repo, number))
		}
	}
	return a.guardTarget(snap.State())
}

// recognisedColumn reports whether the board column is one the daemon manages: a
// configured stage (pipeline, holding or cleanup) or an unmanaged parking column.
func (a *overseerActor) recognisedColumn(status string) bool {
	if status == "" {
		return false
	}
	return stages.FindStage(a.e.cfg.Stages, status) != nil || stages.IsParkingColumn(a.e.cfg.Stages, status)
}

// lookupBoardItem reads the issue and its board membership live and, when it is an
// open, non-PR issue on the board in a recognised column, seeds the Store with it.
// It fails closed: any read error refuses, naming the error, and nothing is seeded.
func (a *overseerActor) lookupBoardItem(repo string, number int) error {
	e := a.e
	ref := issueRef(repo, number)

	projectID := ""
	if c := e.cache(); c != nil {
		projectID = c.ProjectID()
	}
	if projectID == "" {
		e.mu.Lock()
		projectID = e.boardProjectID
		e.mu.Unlock()
	}
	if projectID == "" {
		return localapi.Refused(localapi.RefusalState{Issue: ref}, "%s is not cached yet and the board metadata is not loaded; try again after the next poll", ref)
	}
	owner, name := parseOwnerRepo(repo)
	if owner == "" || name == "" {
		return localapi.Errorf(localapi.CodeBadRequest, "bad repo %q: want owner/repo", repo)
	}

	// The request start is captured before any read: it is the authority time of
	// the seeded facts (ADR 2348, ADR 2350).
	start := time.Now()
	// live-read-audited: overseer live lookup of a not-yet-cached item (#2644).
	item, err := e.scopedClientNamed("overseer").FetchProjectItem(owner, name, number)
	if err != nil {
		return localapi.Refused(localapi.RefusalState{Issue: ref}, "%s: reading the issue failed: %v", ref, err)
	}
	if item == nil {
		return localapi.Refused(localapi.RefusalState{Issue: ref}, "%s: reading the issue returned nothing", ref)
	}
	if item.IsPR {
		return localapi.Errorf(localapi.CodeNotFound, "%s is a pull request, not a managed issue", ref)
	}
	// live-read-audited: board membership and Status of a not-yet-cached item (#2644).
	itemID, status, err := e.scopedClientNamed("overseer").LookupIssueProjectItem(projectID, repo, number)
	if err != nil {
		return localapi.Refused(localapi.RefusalState{Issue: ref}, "%s: reading its board membership failed: %v", ref, err)
	}
	rs := localapi.RefusalState{Issue: ref, Status: status}
	if item.IsClosed {
		return localapi.Refused(rs, "%s is closed", ref)
	}
	if itemID == "" {
		return localapi.Refused(localapi.RefusalState{Issue: ref}, "%s is not on the board; add it to the board first", ref)
	}
	if !a.recognisedColumn(status) {
		if status == "" {
			return localapi.Refused(rs, "%s is on the board with no Status; set a column first", ref)
		}
		return localapi.Refused(rs, "%s is in column %q, which this daemon does not recognise", ref, status)
	}

	seed := *item
	seed.Repo = repo
	seed.Number = number
	seed.ItemID = itemID
	seed.Status = status
	seed.LabelsAbsent = false
	e.applyLive(itemstate.ShallowBoardItemUpdated{Repo: repo, Number: number, Item: seed, FetchedAt: start})
	return nil
}

// notYetPolledHint is the suffix a read tool adds to a not_found answer for an
// issue the cache has never seen: it may be a board item the daemon has not polled
// yet. due is the health mirror's next-poll time (zero when unknown). It never
// invents a time.
func notYetPolledHint(now, due time.Time) string {
	const base = "; it may be a board item the daemon has not polled yet"
	switch {
	case due.IsZero():
		return base
	case due.After(now):
		return fmt.Sprintf("%s (next poll due ~%s)", base, due.UTC().Format(time.RFC3339))
	default:
		return base + " (a poll is due or running)"
	}
}
