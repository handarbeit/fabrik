package github

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// EnableUsageAccounting attaches a request recorder to the client (and every
// view of it) and returns it. now is the recorder's clock (nil = time.Now). It
// is opt-in: NewClient* builds a client that counts nothing, so Pruefer is
// unaffected unless it calls this (#2664, FR-013). Calling it again returns the
// recorder already attached.
func (c *Client) EnableUsageAccounting(now func() time.Time) *UsageRecorder {
	if r := c.usage.Load(); r != nil {
		return r
	}
	r := NewUsageRecorder(now)
	if c.usage.CompareAndSwap(nil, r) {
		return r
	}
	return c.usage.Load()
}

// UsageRecorder returns the attached recorder, or nil when accounting is off.
func (c *Client) UsageRecorder() *UsageRecorder { return c.usage.Load() }

// ScopedView returns a view of the client that stamps scope on every request it
// makes. The view shares the token, rate-limit state, conditional cache,
// observer and recorder with the receiver; only the attribution differs. An
// empty scope returns the receiver's own scope unchanged.
func (c *Client) ScopedView(scope string) *Client {
	if scope == "" || scope == c.scope {
		return c
	}
	return &Client{clientCore: c.clientCore, scope: scope}
}

// ScopedFromContext is ScopedView(ScopeFrom(ctx)).
func (c *Client) ScopedFromContext(ctx context.Context) *Client {
	return c.ScopedView(ScopeFrom(ctx))
}

// Scope returns the view's usage scope ("" for the unscoped client).
func (c *Client) Scope() string { return c.scope }

// countREST records one REST request. status is 0 when there was no response.
func (c *Client) countREST(method string, u *url.URL, status int, header http.Header, body []byte) {
	rec := c.usage.Load()
	if rec == nil {
		return
	}
	path := ""
	if u != nil {
		path = u.Path
	}
	if c.basePath != "" && strings.HasPrefix(path, c.basePath) {
		path = path[len(c.basePath):]
	}
	op := c.routes.template(method, path)
	rec.Record(UsageREST, op, c.scope, classifyUsageOutcome(status, header, body), -1)
}

// countGraphQL records one GraphQL request. status is 0 when there was no
// response. A cost is decoded only when the response carries rateLimit.cost.
func (c *Client) countGraphQL(op string, status int, header http.Header, body []byte) {
	rec := c.usage.Load()
	if rec == nil {
		return
	}
	if op == "" {
		op = UnknownGraphQLOp
	}
	outcome := classifyUsageOutcome(status, header, body)
	cost := int64(-1)
	if status == http.StatusOK {
		cost = graphqlCost(body)
	}
	rec.Record(UsageGraphQL, op, c.scope, outcome, cost)
}

// classifyUsageOutcome maps a response to an outcome. It reuses
// classifyRateLimit, the existing authority on what is rate-limited.
func classifyUsageOutcome(status int, header http.Header, body []byte) UsageOutcome {
	switch {
	case status == 0:
		return OutcomeError
	case status == http.StatusNotModified:
		return OutcomeNotModified
	case status >= 200 && status < 300:
		return OutcomeOK
	}
	if classifyRateLimit("GitHub API", status, header, body) != nil {
		return OutcomeRateLimited
	}
	return OutcomeError
}

// graphqlCost returns data.rateLimit.cost from a GraphQL response body, or -1
// ("unknown") when the query did not select it or it is not a number. It never
// estimates, and never fails the request.
func graphqlCost(body []byte) int64 {
	if !bytes.Contains(body, []byte(`"rateLimit"`)) {
		return -1
	}
	var r struct {
		Data struct {
			RateLimit *struct {
				Cost json.Number `json:"cost"`
			} `json:"rateLimit"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.Data.RateLimit == nil {
		return -1
	}
	n, err := r.Data.RateLimit.Cost.Int64()
	if err != nil || n < 0 {
		return -1
	}
	return n
}
