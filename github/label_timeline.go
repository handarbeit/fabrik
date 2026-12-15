package github

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// Label-time consistency (#2679, ADR 2679).
//
// Under GitHub App authentication the issue events endpoint can return a
// silently truncated history for issues with long event histories (a 200 with
// nothing marking it incomplete). A reader that takes the newest matching event
// of what it receives then answers zero or an older time. This file holds the
// check that detects such an answer by comparing it with the labels the issue
// carries, the GraphQL second source consulted when it is inconsistent, and the
// bookkeeping (unknown memo, per-episode log line, counters) around it.

// LabelTimeOutcome classifies one label-time consistency check for the usage
// accounting (R5).
type LabelTimeOutcome string

const (
	// LabelTimeInconsistent counts every read whose answer contradicted the
	// issue's current labels, whatever happened next.
	LabelTimeInconsistent LabelTimeOutcome = "inconsistent"
	// LabelTimeGraphQL counts inconsistent reads the GraphQL source settled.
	LabelTimeGraphQL LabelTimeOutcome = "graphql"
	// LabelTimeUnknown counts inconsistent reads neither source could settle.
	LabelTimeUnknown LabelTimeOutcome = "unknown"
)

const (
	labelTimelineWindow = 100
	// labelUnknownMemoTTL bounds how long a settled "unknown" answer is reused,
	// so a persistently truncated issue does not re-pay a presence read and a
	// GraphQL point on every poll. Only the safe answer is memoised.
	labelUnknownMemoTTL = 5 * time.Minute
	// labelUnknownErrMemoTTL is the shorter memo for an unknown reached because
	// the second source itself failed (a transient error, or an issue number the
	// issue query does not resolve, such as a pull request): the answer is still
	// the safe one, but a recovered source should be tried again soon.
	labelUnknownErrMemoTTL = time.Minute
	labelUnknownMemoMax    = 4096
	labelEpisodeMax        = 4096
)

// labelHistory is the newest labeled and unlabeled event time seen for one
// label in the history a source returned (zero = none seen).
type labelHistory struct {
	labeled   time.Time
	unlabeled time.Time
}

func (h labelHistory) pick(kind string) time.Time {
	if kind == "labeled" {
		return h.labeled
	}
	return h.unlabeled
}

// claimsPresent reports whether the newest event says the label is on the issue.
func (h labelHistory) claimsPresent() bool {
	return !h.labeled.IsZero() && h.labeled.After(h.unlabeled)
}

// mayContradict reports whether the history's own claim could be contradicted
// by the issue's current labels, i.e. whether a presence read is worth making.
// A history claiming the label is present cannot be refuted for an applied-at
// read (the removal that would refute it is the part that may be missing), and
// a removed-at read of a history whose newest event is an unlabeled, or that
// holds no event at all for the label, is not checkable either (ADR 2679 D7).
func (h labelHistory) mayContradict(kind string) bool {
	if kind == "labeled" {
		return !h.claimsPresent()
	}
	return h.claimsPresent()
}

// consistent applies the R1 rule. present is whether the issue carries the label
// now. An applied-at read of a present label needs a newest labeled event later
// than every unlabeled one; a removed-at read of an absent label needs a newest
// unlabeled event later than every labeled one. The other two combinations
// (applied-at of an absent label, removed-at of a present one) are not
// contradictions: the answer may legitimately be zero or older.
func (h labelHistory) consistent(kind string, present bool) bool {
	if kind == "labeled" {
		if !present {
			return true
		}
		return h.claimsPresent()
	}
	if present {
		return true
	}
	return !h.unlabeled.IsZero() && h.unlabeled.After(h.labeled)
}

const fetchLabelTimelineQuery = `
query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      timelineItems(last: 100, itemTypes: [LABELED_EVENT, UNLABELED_EVENT]) {
        nodes {
          __typename
          ... on LabeledEvent {
            createdAt
            label {
              name
            }
          }
          ... on UnlabeledEvent {
            createdAt
            label {
              name
            }
          }
        }
      }
    }
  }
  rateLimit {
    cost
  }
}`

// fetchLabelTimeline reads the newest labeled/unlabeled events of the issue
// through GraphQL (the second source, R2) and returns the newest of each kind
// for labelName. The field has no label filter, so the 100-event window is
// shared with every other label and filtering happens here.
func (c *Client) fetchLabelTimeline(owner, repo string, issueNumber int, labelName string) (labelHistory, error) {
	vars := map[string]interface{}{"owner": owner, "name": repo, "number": issueNumber}
	var result struct {
		Data struct {
			Repository *struct {
				Issue *struct {
					TimelineItems struct {
						Nodes []struct {
							Typename  string `json:"__typename"`
							CreatedAt string `json:"createdAt"`
							Label     *struct {
								Name string `json:"name"`
							} `json:"label"`
						} `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := c.graphqlRequest("FetchLabelTimeline", fetchLabelTimelineQuery, vars, &result); err != nil {
		return labelHistory{}, fmt.Errorf("fetching label timeline for %s/%s#%d: %w", owner, repo, issueNumber, err)
	}
	if result.Data.Repository == nil || result.Data.Repository.Issue == nil {
		return labelHistory{}, fmt.Errorf("fetching label timeline for %s/%s#%d: issue not found", owner, repo, issueNumber)
	}
	var h labelHistory
	for _, n := range result.Data.Repository.Issue.TimelineItems.Nodes {
		if n.Label == nil || n.Label.Name != labelName {
			continue
		}
		t, err := time.Parse(time.RFC3339, n.CreatedAt)
		if err != nil {
			continue
		}
		switch n.Typename {
		case "LabeledEvent":
			if t.After(h.labeled) {
				h.labeled = t
			}
		case "UnlabeledEvent":
			if t.After(h.unlabeled) {
				h.unlabeled = t
			}
		}
	}
	return h, nil
}

// labelTimeState is the client's bookkeeping for the consistency check.
type labelTimeState struct {
	mu       sync.Mutex
	unknown  map[string]time.Time // key -> memo expiry
	episodes map[string]struct{}  // keys with a logged, unresolved episode
}

func labelTimeKey(owner, repo string, issueNumber int, labelName, kind string) string {
	return fmt.Sprintf("%s/%s#%d|%s|%s", owner, repo, issueNumber, labelName, kind)
}

func (c *Client) labelTimeNow() time.Time {
	if fn := c.labelTimeClock.Load(); fn != nil {
		return (*fn)()
	}
	return time.Now()
}

func (c *Client) unknownMemoHit(key string) bool {
	if c.labelUnknownMemoDisabled.Load() {
		return false
	}
	s := &c.labelTime
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.unknown[key]
	if !ok {
		return false
	}
	if !c.labelTimeNow().Before(exp) {
		delete(s.unknown, key)
		return false
	}
	return true
}

func (c *Client) rememberUnknown(key string, ttl time.Duration) {
	if c.labelUnknownMemoDisabled.Load() {
		return
	}
	s := &c.labelTime
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unknown == nil || len(s.unknown) >= labelUnknownMemoMax {
		s.unknown = make(map[string]time.Time)
	}
	s.unknown[key] = c.labelTimeNow().Add(ttl)
}

// endEpisode closes the key's episode after a consistent read, and drops any
// memo for it.
func (c *Client) endLabelEpisode(key string) {
	s := &c.labelTime
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.episodes) > 0 {
		delete(s.episodes, key)
	}
	if len(s.unknown) > 0 {
		delete(s.unknown, key)
	}
}

// noteLabelEpisode logs one line per key per episode (R5) and reports whether
// this call opened it.
func (c *Client) noteLabelEpisode(key string) bool {
	s := &c.labelTime
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.episodes[key]; ok {
		return false
	}
	if s.episodes == nil || len(s.episodes) >= labelEpisodeMax {
		s.episodes = make(map[string]struct{})
	}
	s.episodes[key] = struct{}{}
	return true
}

// labelTimeReader names the decision spending the read: the usage scope's
// "label-time:<reader>" suffix.
func (c *Client) labelTimeReader() string {
	if r := strings.TrimPrefix(c.scope, "label-time:"); r != "" && r != c.scope {
		return r
	}
	return UnattributedScope
}

func (c *Client) countLabelTime(outcome LabelTimeOutcome) {
	if rec := c.usage.Load(); rec != nil {
		rec.RecordLabelTime(c.labelTimeReader(), outcome)
	}
}

// resolveInconsistentLabelTime runs the second source for a read the first
// source made inconsistent. present is the label's current state.
func (c *Client) resolveInconsistentLabelTime(owner, repo string, issueNumber int, labelName, kind string, present bool, key string) (time.Time, error) {
	c.countLabelTime(LabelTimeInconsistent)
	first := c.noteLabelEpisode(key)
	h, gerr := c.fetchLabelTimeline(owner, repo, issueNumber, labelName)
	if gerr == nil && h.consistent(kind, present) && !h.pick(kind).IsZero() {
		c.countLabelTime(LabelTimeGraphQL)
		if first {
			logf(issueNumber, "label-time", "reader %s: %s time of %q on %s/%s#%d contradicted the issue's labels; used the GraphQL timeline\n",
				c.labelTimeReader(), kind, labelName, owner, repo, issueNumber)
		}
		return h.pick(kind), nil
	}
	c.countLabelTime(LabelTimeUnknown)
	if gerr == nil {
		c.rememberUnknown(key, labelUnknownMemoTTL)
	} else {
		// A failed or unresolvable second source is memoised too, for a shorter
		// time, so a persistently failing item does not repeat the events read,
		// the presence read and the GraphQL request on every poll.
		c.rememberUnknown(key, labelUnknownErrMemoTTL)
	}
	if first {
		logf(issueNumber, "label-time", "reader %s: %s time of %q on %s/%s#%d contradicted the issue's labels and the GraphQL timeline could not settle it; time is unknown\n",
			c.labelTimeReader(), kind, labelName, owner, repo, issueNumber)
	}
	return time.Time{}, fmt.Errorf("%s time of %q on %s/%s#%d: %w", kind, labelName, owner, repo, issueNumber, ErrLabelTimeUnknown)
}

// labelPresent reports whether the issue carries labelName now, from one live
// label read.
func (c *Client) labelPresent(owner, repo string, issueNumber int, labelName string) (bool, error) {
	labels, err := c.FetchLabels(owner, repo, issueNumber)
	if err != nil {
		return false, err
	}
	for _, l := range labels {
		if l == labelName {
			return true, nil
		}
	}
	return false, nil
}

// SetLabelTimeConsistencyCheckDisabledForTest restores the pre-#2679 behaviour
// of the label-time read (the newest matching event of whatever history came
// back, zero or older included), so a test can show the check is what prevents
// the wrong answer. Test-only.
func (c *Client) SetLabelTimeConsistencyCheckDisabledForTest(disabled bool) {
	c.labelTimeCheckDisabled.Store(disabled)
}

// SetLabelTimeUnknownMemoDisabledForTest turns the unknown memo off. Test-only.
func (c *Client) SetLabelTimeUnknownMemoDisabledForTest(disabled bool) {
	c.labelUnknownMemoDisabled.Store(disabled)
}

// SetLabelTimeClockForTest sets the clock the unknown memo ages by. Test-only.
func (c *Client) SetLabelTimeClockForTest(now func() time.Time) {
	if now == nil {
		c.labelTimeClock.Store(nil)
		return
	}
	c.labelTimeClock.Store(&now)
}
