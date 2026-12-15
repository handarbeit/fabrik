package github

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultBaseURL = "https://api.github.com"

// Logf is an optional package-level logger callback. When non-nil, internal
// retry/diagnostic warnings (e.g. project board indexer mismatches) are routed
// here. Engine wires this to its own logf during construction so messages land
// in fabrik.log; tests that don't set it get silent retries.
var Logf func(issueNumber int, tag, format string, args ...any)

// logf is the package-internal helper that fans out to Logf if set, otherwise
// silent. Always pass issueNumber=0 for non-issue-scoped messages.
func logf(issueNumber int, tag, format string, args ...any) {
	if Logf != nil {
		Logf(issueNumber, tag, format, args...)
	}
}

// Client is a GitHub GraphQL API client.
//
// A Client is a thin handle onto a shared clientCore plus an optional usage
// scope (#2664). The engine derives scoped views with ScopedView so request
// accounting can be attributed to the scan that made a call; every view shares
// the core — token, rate-limit stats, conditional cache, observer and usage
// recorder — and differs only in scope.
type Client struct {
	*clientCore
	scope string
}

// clientCore is the state every view of a Client shares.
type clientCore struct {
	token      string
	baseURL    string
	graphqlURL string
	httpClient *http.Client

	mu           sync.Mutex
	restStats    RateLimitStats
	graphqlStats RateLimitStats

	mergeStrategy string

	// boardRetryQuiet makes the board fetch/probe a single attempt (#1894).
	// See SetBoardRetryQuiet.
	boardRetryQuiet atomic.Bool

	// reviewThreadPagingDisabled is the test-only neutralisation seam for
	// review-thread paging (#2645). See SetReviewThreadPagingDisabledForTest.
	reviewThreadPagingDisabled atomic.Bool

	// statusLineField is the name of the display-only status-line text field
	// (#2048); "" means the feature is off. Read by the board and probe
	// queries so the field's own updatedAt can be discounted. See
	// SetStatusLineField.
	statusLineField string

	// lastActivityField / lastRunField are the names of the display-only
	// "Last activity" date and "Last run" text fields (#2049); "" = off.
	// Read by the board and probe queries exactly like statusLineField.
	lastActivityField string
	lastRunField      string

	// reqTotal / reqNotModified count every HTTP request this client issued
	// and how many of them came back 304 (#1952). Read via RequestStats.
	reqTotal       atomic.Int64
	reqNotModified atomic.Int64

	// shortPageStopDisabled is the test-only neutralisation seam for the
	// short-page stop of the label-event read (#2670). See
	// SetShortPageStopDisabledForTest.
	shortPageStopDisabled atomic.Bool

	// labelTimeCheckDisabled / labelUnknownMemoDisabled / labelTimeClock are the
	// test seams of the label-time consistency check (#2679), and labelTime its
	// bookkeeping (unknown memo, episode set). See label_timeline.go.
	labelTimeCheckDisabled   atomic.Bool
	labelUnknownMemoDisabled atomic.Bool
	labelTimeClock           atomic.Pointer[func() time.Time]
	labelTime                labelTimeState

	// cond is the opt-in conditional-request cache (#1952); nil (the default)
	// means no If-None-Match is ever sent. See EnableConditionalRequests.
	cond *condCache

	// eventsCond is the dedicated label-event page cache (#2670); nil = off.
	// Guarded by mu. See EnableLabelEventRevalidation.
	eventsCond *condCache

	// labelEventRevalidationDisabled is the test-only neutralisation seam for
	// it. See SetLabelEventRevalidationDisabledForTest.
	labelEventRevalidationDisabled atomic.Bool

	// observer is told every request's final outcome (#2393); see
	// SetResultObserver. Guarded by mu.
	observer ResultObserver

	// stamps holds the GitHub-reported time of this client's completed engine
	// writes (#1945). See writeStamps.
	stamps writeStamps

	// usage is the opt-in per-endpoint request recorder (#2664); nil means no
	// counting. See EnableUsageAccounting.
	usage atomic.Pointer[UsageRecorder]

	// basePath is the path prefix of baseURL (empty on github.com, "/api/v3"
	// on GHES), stripped before REST route templating for usage accounting.
	basePath string
}

// RequestStats is a cumulative count of the HTTP requests a Client has issued.
type RequestStats struct {
	// Total is every request sent (REST and GraphQL), whatever the outcome.
	Total int64
	// NotModified is the subset answered 304 Not Modified — GitHub does not
	// count these against the primary rate limit.
	NotModified int64
}

// RequestStats returns the client's cumulative request counters. Safe for
// concurrent use; callers compute per-interval cost by differencing two reads.
func (c *Client) RequestStats() RequestStats {
	return RequestStats{Total: c.reqTotal.Load(), NotModified: c.reqNotModified.Load()}
}

// SetMergeStrategy configures the merge method MergePR attempts first
// ("MERGE", "SQUASH", or "REBASE", case-insensitive). An empty string leaves
// MergePR defaulting to "merge". Safe to call concurrently with MergePR.
func (c *Client) SetMergeStrategy(strategy string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mergeStrategy = strategy
}

// MergeStrategy returns the currently configured merge strategy, safe for
// concurrent use alongside SetMergeStrategy.
func (c *Client) MergeStrategy() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mergeStrategy
}

// SetToken replaces the client's bearer token. Safe to call concurrently
// with in-flight requests. Needed by Pruefer's GitHub App installation-token
// refresh loop, where the token expires roughly hourly and must be swapped
// in place without reconstructing the client (see ADR-1113).
func (c *Client) SetToken(token string) {
	c.mu.Lock()
	changed := c.token != token
	c.token = token
	cond := c.cond
	eventsCond := c.eventsCond
	c.mu.Unlock()
	// A cached ETag/body belongs to the identity that fetched it. Drop the
	// caches on a real credential change rather than rely on GitHub's
	// Vary: Authorization (#1952, #2670).
	if changed && cond != nil {
		cond.clear()
	}
	if changed && eventsCond != nil {
		eventsCond.clear()
	}
}

// Token returns the client's current bearer token, safe for concurrent use
// alongside SetToken.
func (c *Client) Token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

func NewClient(token string) *Client {
	return newClient(token, defaultBaseURL, defaultBaseURL+"/graphql")
}

// NewClientWithBaseURL creates a client with a custom base URL. An empty
// baseURL falls back to defaultBaseURL (the production API host), matching
// NewClient and the appRequest convention — a caller passing "" means "the
// real GitHub API", not a hostless client. Without this, production callers
// (e.g. pruefer's mintAuth, which passes "" for the non-test case) built
// clients whose requests hit "/repos/..." with no scheme/host ("unsupported
// protocol scheme"). Tests always pass an httptest URL, so they never caught it.
//
// The GraphQL endpoint is always derived as baseURL+"/graphql" — this matches
// github.com, where REST and GraphQL share a host. It does NOT match GitHub
// Enterprise Server, where REST lives at <host>/api/v3 and GraphQL at
// <host>/api/graphql (not a path suffix of the REST base). GHES callers must
// use NewClientForHost instead.
func NewClientWithBaseURL(token, baseURL string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return newClient(token, baseURL, baseURL+"/graphql")
}

// NewClientForHost creates a client targeting a GitHub Enterprise Server
// instance identified by a bare hostname (e.g. "github.example.com"). Unlike
// NewClientWithBaseURL, REST and GraphQL endpoints are derived independently
// per GHES's actual layout: REST at https://<host>/api/v3, GraphQL at
// https://<host>/api/graphql. host is defensively normalized — any
// "http://"/"https://" scheme prefix and any trailing "/" are stripped before
// the URLs are built, so callers may pass either a bare host or a full URL.
func NewClientForHost(token, host string) *Client {
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimSuffix(host, "/")
	return newClient(token, "https://"+host+"/api/v3", "https://"+host+"/api/graphql")
}

// newClient is the one place a Client is built.
func newClient(token, baseURL, graphqlURL string) *Client {
	core := &clientCore{
		token:      token,
		baseURL:    baseURL,
		graphqlURL: graphqlURL,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
	if u, err := url.Parse(baseURL); err == nil {
		core.basePath = strings.TrimRight(u.Path, "/")
	}
	return &Client{clientCore: core}
}

// parseRateLimitHeaders extracts GitHub rate limit headers from an HTTP response.
// Returns a RateLimitStats with numeric fields at zero and Reset at the zero time if
// the headers are absent or malformed; UpdatedAt is always set to the current time.
func parseRateLimitHeaders(h http.Header) RateLimitStats {
	limit, _ := strconv.Atoi(h.Get("X-RateLimit-Limit"))
	remaining, _ := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	used, _ := strconv.Atoi(h.Get("X-RateLimit-Used"))
	var reset time.Time
	if unix, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && unix > 0 {
		reset = time.Unix(unix, 0)
	}
	return RateLimitStats{
		Limit:     limit,
		Remaining: remaining,
		Used:      used,
		Reset:     reset,
		UpdatedAt: time.Now(),
	}
}

// RateLimitStats returns the most recently observed REST and GraphQL rate limit stats.
func (c *Client) RateLimitStats() (rest, graphql RateLimitStats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.restStats, c.graphqlStats
}

// GraphQLError is the first entry of a GraphQL response's errors array. Its
// text is exactly what graphqlRequest has always returned ("GraphQL error:
// <message>"), so callers that classify by message keep working; Path is kept
// for the callers that need to know which field the error belongs to (#2218).
type GraphQLError struct {
	Message string
	Path    []interface{} // path segments: strings (fields) and numbers (list indexes)
}

func (e *GraphQLError) Error() string {
	return "GraphQL error: " + e.Message
}

// graphqlRequest performs a GraphQL query and unmarshals the response.
//
// op is the calling operation's name, used only as the usage-accounting key
// (#2664); it is never sent to GitHub, so the request body is unchanged.
func (c *Client) graphqlRequest(op, query string, variables map[string]interface{}, result interface{}) error {
	err := c.graphqlRequestInner(op, query, variables, result)
	c.observe(err)
	return err
}

func (c *Client) graphqlRequestInner(op, query string, variables map[string]interface{}, result interface{}) error {
	body := map[string]interface{}{
		"query":     query,
		"variables": variables,
	}
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshaling request: %w", err)
	}

	req, err := http.NewRequest("POST", c.graphqlURL, bytes.NewReader(jsonBody))
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	// See doWithAccept in rest.go for why an empty token omits the header
	// rather than sending a blank bearer credential.
	if token := c.Token(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")

	c.reqTotal.Add(1)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.countGraphQL(op, 0, nil, nil)
		return fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	c.countGraphQL(op, resp.StatusCode, resp.Header, respBody)
	if err != nil {
		return fmt.Errorf("reading response: %w", err)
	}

	// Capture rate limit headers before any error check — headers are valid even on errors.
	stats := parseRateLimitHeaders(resp.Header)
	if stats.Limit > 0 {
		c.mu.Lock()
		c.graphqlStats = stats
		c.mu.Unlock()
	}

	if resp.StatusCode != 200 {
		return apiStatusError(resp.StatusCode, resp.Header, respBody)
	}

	// Check for GraphQL errors
	var gqlResp struct {
		Errors []struct {
			Message string        `json:"message"`
			Path    []interface{} `json:"path"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(respBody, &gqlResp); err == nil && len(gqlResp.Errors) > 0 {
		return &GraphQLError{Message: gqlResp.Errors[0].Message, Path: gqlResp.Errors[0].Path}
	}

	return json.Unmarshal(respBody, result)
}

// FetchLatestRelease calls GET /repos/{owner}/{repo}/releases/latest and returns
// the tag name and asset list. Returns an error if the request fails or returns
// a non-2xx status.
func (c *Client) FetchLatestRelease(owner, repo string) (*LatestRelease, error) {
	url := c.baseURL + "/repos/" + owner + "/" + repo + "/releases/latest"
	var release LatestRelease
	if err := c.restGetJSON(url, &release); err != nil {
		return nil, fmt.Errorf("fetching latest release for %s/%s: %w", owner, repo, err)
	}
	return &release, nil
}

// FetchRepoAccess calls GET /repos/{owner}/{repo} and returns the allow_auto_merge
// setting alongside the authenticated token's push access (permissions.push) —
// both decoded from the same response, so this adds no extra API round-trip
// beyond what the allow_auto_merge check already required. Returns an error if
// the request fails.
func (c *Client) FetchRepoAccess(owner, repo string) (RepoAccess, error) {
	url := c.baseURL + "/repos/" + owner + "/" + repo
	var result struct {
		AllowAutoMerge bool `json:"allow_auto_merge"`
		Permissions    struct {
			Push bool `json:"push"`
		} `json:"permissions"`
	}
	if err := c.restGetJSON(url, &result); err != nil {
		return RepoAccess{}, fmt.Errorf("fetching repo access for %s/%s: %w", owner, repo, err)
	}
	return RepoAccess{AllowAutoMerge: result.AllowAutoMerge, CanPush: result.Permissions.Push}, nil
}

// FetchInstalledVersion calls GET /meta and returns the installed_version
// field. On github.com this endpoint has no installed_version (github.com
// isn't versioned the way GHES is); on GHES it identifies the running
// release (e.g. "3.19.8"). Used by the engine's GHES version-floor preflight
// (FR-7) — never called on the github.com path. Requires no authentication,
// but the client's existing Authorization header is harmless to send.
func (c *Client) FetchInstalledVersion() (string, error) {
	url := c.baseURL + "/meta"
	var result struct {
		InstalledVersion string `json:"installed_version"`
	}
	if err := c.restGetJSON(url, &result); err != nil {
		return "", fmt.Errorf("fetching /meta: %w", err)
	}
	return result.InstalledVersion, nil
}

// SetShortPageStopDisabledForTest restores the pre-#2670 behaviour of the
// label-event read, which paged until an empty page, so a test can show the
// short-page stop is what saves the trailing request. Test-only.
func (c *Client) SetShortPageStopDisabledForTest(disabled bool) {
	c.shortPageStopDisabled.Store(disabled)
}
