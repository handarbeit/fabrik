package github

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// labelDef holds the name, human-readable description, and default creation
// color for a Fabrik-managed label. Descriptions must be ≤100 characters.
type labelDef struct {
	name        string
	description string
	color       string
}

// staticLabelDefs lists every static and enumerated Fabrik label with its
// description (≤100 chars) and color. Colors are enforced on existing labels
// at startup via SeedLabels.
var staticLabelDefs = []labelDef{
	// --- behaviour override labels (grey) ---
	{"fabrik:yolo", "Auto-advance all stages and auto-merge the PR at Validate", "cfd3d7"},
	{"fabrik:cruise", "Auto-advance all stages; stop at Validate without merging", "cfd3d7"},
	{"fabrik:extend-turns", "Override: pre-grant 2× turn budget; auto-removed on stage success", "cfd3d7"},

	// --- error / intervention needed labels (red) ---
	{"fabrik:paused", "Stage failed or needs intervention; remove to resume", "d73a4a"},
	{"fabrik:blocked", "Blocked by one or more open dependency issues", "d73a4a"},
	{"fabrik:unrestricted", "Claude runs with --dangerously-skip-permissions for this issue", "d73a4a"},
	{"fabrik:landing-verification-failed", "Post-Done check found the credited PR was not merged; issue reopened and moved off Done", "d73a4a"},

	// --- pause cause labels (red, #2487): why the engine paused; written with fabrik:paused, removed with it ---
	{"fabrik:pause:question", "Paused: a question was put to a human; comment to answer", "d73a4a"},
	{"fabrik:pause:review-timeout", "Paused: the review gate timed out", "d73a4a"},
	{"fabrik:pause:ci-timeout", "Paused: the CI gate or merge-state wait timed out", "d73a4a"},
	{"fabrik:pause:cycle-limit", "Paused: a review/CI-fix/rebase/enqueue/slice/dispatch limit was reached", "d73a4a"},
	{"fabrik:pause:daemon-stop", "Paused: the daemon was stopped cleanly while this ran", "d73a4a"},
	{"fabrik:pause:breaker", "Paused: a comment circuit breaker or the merge-train runaway guard fired", "d73a4a"},
	{"fabrik:pause:failed", "Paused: a stage failed or the engine's retries were exhausted", "d73a4a"},
	{"fabrik:pause:other", "Paused: any other engine pause; see the pause comment", "d73a4a"},

	// --- waiting labels (yellow) ---
	{"fabrik:awaiting-input", "Engine pause marker (paired with fabrik:paused); the fabrik:pause:* label says why", "e4e669"},
	{"fabrik:awaiting-review", "Validate complete; waiting for requested PR reviewers", "e4e669"},
	{"fabrik:awaiting-ci", "CI gate active; waiting for CI checks to pass (checks may be running or have failed)", "e4e669"},
	{"fabrik:rebase-needed", "Base branch advanced and PR no longer merges; engine is retrying a rebase invocation", "e4e669"},
	{"fabrik:bot-reprompted", "Bot re-prompt sent; waiting for bot to respond (transient; removed at gate-cycle end)", "e4e669"},
	{"fabrik:revalidate", "Force re-entry of Validate; clears gate/pause/CI labels; auto-removes; non-Validate: removed", "e4e669"},
	{"fabrik:awaiting-landing-verification", "Just reached Done via a merge; settle scan is verifying the credited PR actually merged", "e4e669"},

	// --- neutral / transient labels (grey) ---
	{"fabrik:auto-merge-enabled", "GitHub auto-merge enabled on linked PR; engine awaiting GitHub atomic merge", "cfd3d7"},
	{"fabrik:editing", "Issue is being edited by the user; processing deferred", "cfd3d7"},
	{"fabrik:children-spawned", "Pre-Implement spawned sub-issues; idempotency guard — remove to re-trigger spawn", "cfd3d7"},
	{"fabrik:sub-issue", "Created by Fabrik's pre-Implement spawn step; no engine-gate semantics", "cfd3d7"},

	// --- model override labels (purple) ---
	{"model:opus", "Override the stage's configured Claude model", "6f42c1"},
	{"model:sonnet", "Override the stage's configured Claude model", "6f42c1"},
	{"model:haiku", "Override the stage's configured Claude model", "6f42c1"},

	// --- effort override labels (purple) ---
	{"effort:low", "Override the stage's configured thinking effort", "6f42c1"},
	{"effort:medium", "Override the stage's configured thinking effort", "6f42c1"},
	{"effort:high", "Override the stage's configured thinking effort", "6f42c1"},
	{"effort:max", "Override the stage's configured thinking effort", "6f42c1"},

	// --- review authority override labels (purple) ---
	{"review-authority:advisory", "Override the stage's configured review_authority to advisory for this issue", "6f42c1"},
	{"review-authority:authoritative", "Override the stage's configured review_authority to authoritative for this issue", "6f42c1"},

	// --- expected reviewers override labels (purple) ---
	{"expected-reviewers:none", "Override the stage's configured expected_reviewers to none for this issue", "6f42c1"},
	{"expected-reviewers:declared", "Override expected_reviewers to a fixed synthetic reviewer; testing/e2e use only", "6f42c1"},
}

// labelDefFor returns the description and default color for labelName.
// Static and enumerated labels are looked up from staticLabelDefs.
// Dynamic patterns (stage:<name>:*, fabrik:locked:<user>) are derived.
// Falls back to empty description and purple ("6f42c1") for unknown labels.
func labelDefFor(name string) (description, color string) {
	// Static / enumerated lookup first.
	for _, d := range staticLabelDefs {
		if d.name == name {
			return d.description, d.color
		}
	}

	// stage:<name>:in_progress | stage:<name>:complete | stage:<name>:failed
	if strings.HasPrefix(name, "stage:") {
		parts := strings.SplitN(name, ":", 3)
		if len(parts) == 3 {
			stageName := parts[1]
			switch parts[2] {
			case "in_progress":
				return fmt.Sprintf("Fabrik is currently running the %s stage", stageName), "6f42c1"
			case "complete":
				return fmt.Sprintf("%s stage completed successfully", stageName), "0e8a16"
			case "failed":
				return fmt.Sprintf("%s stage failed after max_retries attempts", stageName), "d73a4a"
			}
		}
	}

	// fabrik:reworking:<Stage> (#1802)
	if strings.HasPrefix(name, "fabrik:reworking:") {
		stageName := strings.TrimPrefix(name, "fabrik:reworking:")
		return fmt.Sprintf("%s stage's :complete is cleared for an active comment re-entry rework; restored on exit", stageName), "cfd3d7"
	}

	// fabrik:locked:<user>
	if strings.HasPrefix(name, "fabrik:locked:") {
		return "Another Fabrik instance is processing this issue", "cfd3d7"
	}

	// fabrik:credited-pr:<N> — the merge-train integration/singleton PR number
	// credited for this item's Done transition; read by settleLandingVerification.
	if strings.HasPrefix(name, "fabrik:credited-pr:") {
		return "Records the PR credited for this item's merge-train landing", "e4e669"
	}

	return "", "6f42c1"
}

// FetchLabels returns the current labels on an issue.
func (c *Client) FetchLabels(owner, repo string, issueNumber int) ([]string, error) {
	apiURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels", c.baseURL, owner, repo, issueNumber)
	var labels []struct {
		Name string `json:"name"`
	}
	if err := c.restGetJSON(apiURL, &labels); err != nil {
		return nil, fmt.Errorf("fetching labels for %s/%s#%d: %w", owner, repo, issueNumber, err)
	}
	names := make([]string, len(labels))
	for i, l := range labels {
		names[i] = l.Name
	}
	return names, nil
}

// AddLabelToIssue adds a label to an issue. Creates the label if it doesn't exist.
func (c *Client) AddLabelToIssue(owner, repo string, issueNumber int, labelName string) error {
	desc, color := labelDefFor(labelName)
	// First ensure the label exists with the right description and color.
	if err := c.ensureLabel(owner, repo, labelName, desc, color); err != nil {
		return fmt.Errorf("ensuring label %q exists on %s/%s: %w", labelName, owner, repo, err)
	}

	// Use REST API for simplicity — add label to issue
	apiURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels", c.baseURL, owner, repo, issueNumber)
	body := map[string]interface{}{
		"labels": []string{labelName},
	}
	resp, _, err := c.do("POST", apiURL, body)
	if err != nil {
		return fmt.Errorf("adding label %q to %s/%s#%d: %w", labelName, owner, repo, issueNumber, err)
	}
	// The response body carries no timestamp; the Date header is GitHub's clock
	// (#1945, FR-002/003). Absent → nothing recorded → the baseline stays put.
	c.recordIssueWrite(owner, repo, issueNumber, responseDate(resp.Header))
	return nil
}

// RemoveLabelFromIssue removes a label from an issue.
func (c *Client) RemoveLabelFromIssue(owner, repo string, issueNumber int, labelName string) error {
	apiURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels/%s", c.baseURL, owner, repo, issueNumber, url.PathEscape(labelName))
	resp, _, err := c.do("DELETE", apiURL, nil)
	if err != nil {
		return fmt.Errorf("removing label %q from %s/%s#%d: %w", labelName, owner, repo, issueNumber, err)
	}
	c.recordIssueWrite(owner, repo, issueNumber, responseDate(resp.Header))
	return nil
}

// FetchLabelAppliedAt returns the time when labelName was last applied to the
// given issue, using the GitHub issue events API. Returns time.Time{} (zero)
// without error if the event is not found (fail-open: timeout will not fire).
// Pages through all events to find the most recent application, bounded by
// restMaxPages (#1539 review finding 1) — this loop was previously
// `for page := 1; ; page++` with no cap, so a server that never returns an
// empty page would spin forever. The bound is fail-open, consistent with the
// rest of this function: exhausting it returns the newest application seen so
// far rather than an error, since a missed timestamp only means the timeout
// this feeds does not fire — never a wrong action.
func (c *Client) FetchLabelAppliedAt(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
	return c.fetchLatestLabelEvent(owner, repo, issueNumber, labelName, "labeled")
}

// FetchLabelRemovedAt returns the time when labelName was last removed from the
// given issue (the newest `unlabeled` event for it), read live from the issue
// events API — never from a cache. Same contract as FetchLabelAppliedAt: a zero
// time with a nil error when no removal event exists, and the same
// restMaxPages bound. A non-nil error means the log could not be read; callers
// decide which direction to fail (#2059: the CIBackstopTimeout backstop falls
// back to its label anchor).
func (c *Client) FetchLabelRemovedAt(owner, repo string, issueNumber int, labelName string) (time.Time, error) {
	return c.fetchLatestLabelEvent(owner, repo, issueNumber, labelName, "unlabeled")
}

// labelEventPage is one page of GET .../issues/{n}/events. It is a named type
// because the conditional cache stores and asserts decoded values by type.
type labelEventPage []struct {
	Event     string `json:"event"`
	CreatedAt string `json:"created_at"`
	Label     *struct {
		Name string `json:"name"`
	} `json:"label"`
}

// readLabelHistory pages the issue events API and returns the newest labeled
// and unlabeled event times seen for labelName (zero = none).
func (c *Client) readLabelHistory(owner, repo string, issueNumber int, labelName string) (labelHistory, error) {
	var h labelHistory
	for page := 1; page <= restMaxPages; page++ {
		apiURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/events?per_page=%d&page=%d",
			c.baseURL, owner, repo, issueNumber, restPageSize, page)
		var events labelEventPage
		if err := condGetJSONIn(c, c.labelEventCache(), apiURL, &events); err != nil {
			return labelHistory{}, fmt.Errorf("fetching issue events for #%d: %w", issueNumber, err)
		}
		if len(events) == 0 {
			break
		}
		// Stop on a short page (#2670): a page under restPageSize is the last
		// one, so the trailing empty-page request is pure cost. A full page
		// still triggers another request.
		shortPage := len(events) < restPageSize && !c.shortPageStopDisabled.Load()
		for _, ev := range events {
			if ev.Label == nil || ev.Label.Name != labelName {
				continue
			}
			if ev.Event != "labeled" && ev.Event != "unlabeled" {
				continue
			}
			t, err := time.Parse(time.RFC3339, ev.CreatedAt)
			if err != nil {
				continue
			}
			if ev.Event == "labeled" {
				if t.After(h.labeled) {
					h.labeled = t
				}
			} else if t.After(h.unlabeled) {
				h.unlabeled = t
			}
		}
		if shortPage {
			break
		}
	}
	return h, nil
}

// fetchLatestLabelEvent returns the newest created_at of an event of the given
// kind ("labeled" or "unlabeled") for labelName.
//
// Under App auth GitHub can return a silently truncated history (#2679, ADR
// 2679), so the answer is checked against the labels the issue carries now. A
// contradicting answer is rechecked against the GraphQL timeline and, if that
// cannot settle it either, becomes ErrLabelTimeUnknown — never zero and never
// an older time. A consistent answer costs no extra request. A zero time with a
// nil error still means "no such event, and nothing contradicts that".
func (c *Client) fetchLatestLabelEvent(owner, repo string, issueNumber int, labelName, kind string) (time.Time, error) {
	key := labelTimeKey(owner, repo, issueNumber, labelName, kind)
	disabled := c.labelTimeCheckDisabled.Load()
	if !disabled && c.unknownMemoHit(key) {
		return time.Time{}, fmt.Errorf("%s time of %q on %s/%s#%d: %w", kind, labelName, owner, repo, issueNumber, ErrLabelTimeUnknown)
	}
	h, err := c.readLabelHistory(owner, repo, issueNumber, labelName)
	if err != nil {
		return time.Time{}, err
	}
	if disabled {
		return h.pick(kind), nil
	}
	if !h.mayContradict(kind) {
		c.endLabelEpisode(key)
		return h.pick(kind), nil
	}
	present, err := c.labelPresent(owner, repo, issueNumber, labelName)
	if err != nil {
		return time.Time{}, fmt.Errorf("checking %q on #%d against its event history: %w", labelName, issueNumber, err)
	}
	if h.consistent(kind, present) {
		c.endLabelEpisode(key)
		return h.pick(kind), nil
	}
	return c.resolveInconsistentLabelTime(owner, repo, issueNumber, labelName, kind, present, key)
}

// ensureLabel creates a label with the given description and color if it does
// not already exist. A 422 (label already exists) is silently ignored.
// description and color are only used on creation (POST); existing labels are
// never modified by this function.
func (c *Client) ensureLabel(owner, repo, name, description, color string) error {
	apiURL := fmt.Sprintf("%s/repos/%s/%s/labels", c.baseURL, owner, repo)
	body := map[string]interface{}{
		"name":        name,
		"color":       color,
		"description": description,
	}
	// Ignore 422 (label already exists); propagate all other errors.
	if err := c.restPost(apiURL, body); err != nil && !errors.Is(err, ErrUnprocessableEntity) {
		return fmt.Errorf("creating label %q on %s/%s: %w", name, owner, repo, err)
	}
	return nil
}

// ErrNoRepoConfigured is returned by SeedLabels when repo is empty.
var ErrNoRepoConfigured = errors.New("repo must not be empty")

// SeedLabels ensures all known Fabrik labels exist on the given repo. It
// enforces the correct color on existing labels and backfills empty
// descriptions. Non-empty descriptions are never overwritten. stageNames is the
// list of stage names from the loaded config; lockedUser is the current Fabrik
// user. Returns ErrNoRepoConfigured when repo is empty. Per-label failures are
// logged internally and do not cause an early return.
func (c *Client) SeedLabels(owner, repo string, stageNames []string, lockedUser string) error {
	if repo == "" {
		return ErrNoRepoConfigured
	}

	// Collect all labels to seed.
	defs := make([]labelDef, 0, len(staticLabelDefs)+len(stageNames)*4+1)
	defs = append(defs, staticLabelDefs...)

	// fabrik:locked:<user>
	lockedName := fmt.Sprintf("fabrik:locked:%s", lockedUser)
	defs = append(defs, labelDef{lockedName, "Another Fabrik instance is processing this issue", "cfd3d7"})

	// stage:<name>:in_progress, stage:<name>:complete, stage:<name>:failed,
	// fabrik:reworking:<name> (#1802)
	for _, s := range stageNames {
		defs = append(defs,
			labelDef{
				fmt.Sprintf("stage:%s:in_progress", s),
				fmt.Sprintf("Fabrik is currently running the %s stage", s),
				"6f42c1",
			},
			labelDef{
				fmt.Sprintf("stage:%s:complete", s),
				fmt.Sprintf("%s stage completed successfully", s),
				"0e8a16",
			},
			labelDef{
				fmt.Sprintf("stage:%s:failed", s),
				fmt.Sprintf("%s stage failed after max_retries attempts", s),
				"d73a4a",
			},
			labelDef{
				fmt.Sprintf("fabrik:reworking:%s", s),
				fmt.Sprintf("%s stage's :complete is cleared for an active comment re-entry rework; restored on exit", s),
				"cfd3d7",
			},
		)
	}

	for _, d := range defs {
		if err := c.seedOneLabel(owner, repo, d); err != nil {
			logf(0, "warn", "seeding label %q on %s/%s: %v\n", d.name, owner, repo, err)
		}
	}
	return nil
}

// seedOneLabel creates a label if it does not exist, or enforces the correct
// color on existing labels and backfills empty descriptions. Color is enforced
// on existing labels; description is only backfilled when empty.
func (c *Client) seedOneLabel(owner, repo string, d labelDef) error {
	getURL := fmt.Sprintf("%s/repos/%s/%s/labels/%s", c.baseURL, owner, repo, url.PathEscape(d.name))

	var existing struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Color       string `json:"color"`
	}
	err := c.restGetJSON(getURL, &existing)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// Label does not exist — create it.
			createURL := fmt.Sprintf("%s/repos/%s/%s/labels", c.baseURL, owner, repo)
			body := map[string]interface{}{
				"name":        d.name,
				"color":       d.color,
				"description": d.description,
			}
			if postErr := c.restPost(createURL, body); postErr != nil && !errors.Is(postErr, ErrUnprocessableEntity) {
				return fmt.Errorf("creating label %q on %s/%s: %w", d.name, owner, repo, postErr)
			}
			return nil
		}
		return fmt.Errorf("fetching label %q on %s/%s: %w", d.name, owner, repo, err)
	}

	// Label exists. Enforce color; backfill description only if currently empty.
	needDesc := existing.Description == ""
	needColor := existing.Color != d.color
	if !needDesc && !needColor {
		return nil
	}
	patch := map[string]string{}
	if needDesc {
		patch["description"] = d.description
	}
	if needColor {
		patch["color"] = d.color
	}
	patchURL := fmt.Sprintf("%s/repos/%s/%s/labels/%s", c.baseURL, owner, repo, url.PathEscape(d.name))
	if err := c.restPatch(patchURL, patch); err != nil {
		return fmt.Errorf("patching label %q on %s/%s: %w", d.name, owner, repo, err)
	}
	return nil
}
