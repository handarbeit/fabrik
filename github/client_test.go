package github

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGraphqlRequest_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/graphql" {
			t.Errorf("path = %s, want /graphql", r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer test-token" {
			t.Errorf("Authorization = %q", auth)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}

		// Verify request body contains query and variables
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		if body["query"] != "{ viewer { login } }" {
			t.Errorf("query = %v", body["query"])
		}

		w.WriteHeader(200)
		w.Write([]byte(`{"data":{"viewer":{"login":"testuser"}}}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("test-token", srv.URL)

	var result struct {
		Data struct {
			Viewer struct {
				Login string `json:"login"`
			} `json:"viewer"`
		} `json:"data"`
	}

	err := c.graphqlRequest("test", "{ viewer { login } }", nil, &result)
	if err != nil {
		t.Fatalf("graphqlRequest: %v", err)
	}
	if result.Data.Viewer.Login != "testuser" {
		t.Errorf("login = %q, want testuser", result.Data.Viewer.Login)
	}
}

// TestGraphqlRequest_EmptyTokenOmitsAuthHeader is the GraphQL-path
// counterpart to TestRestPost_EmptyTokenOmitsAuthHeader in rest_test.go —
// graphqlRequest must omit the Authorization header entirely when the token
// is empty, not send "Bearer " with nothing after it, which GitHub's API
// treats as invalid credentials rather than as unauthenticated.
func TestGraphqlRequest_EmptyTokenOmitsAuthHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, present := r.Header["Authorization"]; present {
			t.Errorf("Authorization header present with value %q, want header entirely absent", r.Header.Get("Authorization"))
		}
		w.WriteHeader(200)
		w.Write([]byte(`{"data":{"viewer":{"login":"anon"}}}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("", srv.URL)

	var result struct {
		Data struct {
			Viewer struct {
				Login string `json:"login"`
			} `json:"viewer"`
		} `json:"data"`
	}

	err := c.graphqlRequest("test", "{ viewer { login } }", nil, &result)
	if err != nil {
		t.Fatalf("graphqlRequest: %v", err)
	}
}

func TestGraphqlRequest_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`Internal Server Error`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	var result struct{}
	err := c.graphqlRequest("test", "{ test }", nil, &result)
	if err == nil {
		t.Fatal("expected error for 500 response")
	}
}

func TestGraphqlRequest_401ContainsHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"message":"Requires authentication"}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	var result struct{}
	err := c.graphqlRequest("test", "{ test }", nil, &result)
	if err == nil {
		t.Fatal("expected error for 401 response")
	}
	if !containsStr(err.Error(), "classic personal access token") {
		t.Errorf("GraphQL 401 error missing auth hint, got: %q", err.Error())
	}
}

func TestGraphqlRequest_403ContainsHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte(`{"message":"Forbidden"}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	var result struct{}
	err := c.graphqlRequest("test", "{ test }", nil, &result)
	if err == nil {
		t.Fatal("expected error for 403 response")
	}
	if !containsStr(err.Error(), "classic personal access token") {
		t.Errorf("GraphQL 403 error missing auth hint, got: %q", err.Error())
	}
}

func TestGraphqlRequest_500NoHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`Internal Server Error`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	var result struct{}
	err := c.graphqlRequest("test", "{ test }", nil, &result)
	if err == nil {
		t.Fatal("expected error for 500 response")
	}
	if containsStr(err.Error(), "classic personal access token") {
		t.Errorf("GraphQL 500 error should not contain auth hint, got: %q", err.Error())
	}
}

func TestGraphqlRequest_GraphQLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`{"errors":[{"message":"Field 'foo' not found"}]}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	var result struct{}
	err := c.graphqlRequest("test", "{ test }", nil, &result)
	if err == nil {
		t.Fatal("expected error for GraphQL error response")
	}
}

func TestGraphqlRequest_MalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`not json`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	var result struct{}
	err := c.graphqlRequest("test", "{ test }", nil, &result)
	if err == nil {
		t.Fatal("expected error for malformed JSON")
	}
}

func TestNewClient(t *testing.T) {
	c := NewClient("my-token")
	if c.token != "my-token" {
		t.Errorf("token = %q", c.token)
	}
	if c.baseURL != defaultBaseURL {
		t.Errorf("baseURL = %q, want %q", c.baseURL, defaultBaseURL)
	}
	if c.graphqlURL != defaultBaseURL+"/graphql" {
		t.Errorf("graphqlURL = %q, want %q", c.graphqlURL, defaultBaseURL+"/graphql")
	}
}

func TestNewClientWithBaseURL(t *testing.T) {
	c := NewClientWithBaseURL("tok", "http://localhost:1234")
	if c.baseURL != "http://localhost:1234" {
		t.Errorf("baseURL = %q", c.baseURL)
	}
	if c.graphqlURL != "http://localhost:1234/graphql" {
		t.Errorf("graphqlURL = %q, want %q", c.graphqlURL, "http://localhost:1234/graphql")
	}
}

func TestNewClientForHost_DistinctRESTAndGraphQLEndpoints(t *testing.T) {
	c := NewClientForHost("tok", "github.example.com")
	if c.baseURL != "https://github.example.com/api/v3" {
		t.Errorf("baseURL = %q, want %q", c.baseURL, "https://github.example.com/api/v3")
	}
	if c.graphqlURL != "https://github.example.com/api/graphql" {
		t.Errorf("graphqlURL = %q, want %q", c.graphqlURL, "https://github.example.com/api/graphql")
	}
	if c.baseURL == c.graphqlURL {
		t.Fatal("REST and GraphQL endpoints must be distinct values for a GHES host")
	}
	// Not a path-suffix relationship: /api/v3/graphql (what naive concatenation
	// would produce) must NOT be the derived GraphQL URL.
	if c.graphqlURL == c.baseURL+"/graphql" {
		t.Errorf("graphqlURL must not be derived as baseURL+\"/graphql\" for GHES hosts")
	}
}

func TestNewClientForHost_StripsSchemeAndTrailingSlash(t *testing.T) {
	for _, host := range []string{
		"github.example.com",
		"https://github.example.com",
		"http://github.example.com",
		"github.example.com/",
		"https://github.example.com/",
	} {
		c := NewClientForHost("tok", host)
		if c.baseURL != "https://github.example.com/api/v3" {
			t.Errorf("host=%q: baseURL = %q", host, c.baseURL)
		}
		if c.graphqlURL != "https://github.example.com/api/graphql" {
			t.Errorf("host=%q: graphqlURL = %q", host, c.graphqlURL)
		}
	}
}

func TestNewClientForHost_Token(t *testing.T) {
	c := NewClientForHost("my-token", "github.example.com")
	if c.token != "my-token" {
		t.Errorf("token = %q", c.token)
	}
}

func TestFetchInstalledVersion_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/meta" {
			t.Errorf("path = %q, want /meta", r.URL.Path)
		}
		w.WriteHeader(200)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"installed_version":                  "3.19.8",
			"verifiable_password_authentication": false,
		})
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	version, err := c.FetchInstalledVersion()
	if err != nil {
		t.Fatalf("FetchInstalledVersion: %v", err)
	}
	if version != "3.19.8" {
		t.Errorf("version = %q, want %q", version, "3.19.8")
	}
}

func TestFetchInstalledVersion_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	if _, err := c.FetchInstalledVersion(); err == nil {
		t.Fatal("expected error for 500 response")
	}
}

func TestGraphqlRequest_WithVariables(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		vars := body["variables"].(map[string]interface{})
		if vars["owner"] != "test-owner" {
			t.Errorf("owner = %v", vars["owner"])
		}
		w.WriteHeader(200)
		w.Write([]byte(`{"data":{}}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	var result struct{}
	err := c.graphqlRequest("test", "query($owner: String!) { }", map[string]interface{}{"owner": "test-owner"}, &result)
	if err != nil {
		t.Fatalf("graphqlRequest: %v", err)
	}
}

func TestGraphqlRequest_ConnectionRefused(t *testing.T) {
	c := NewClientWithBaseURL("token", "http://127.0.0.1:1")
	c.httpClient.Timeout = 2 * time.Second // avoid 30s hang on connection refused
	var result struct{}
	err := c.graphqlRequest("test", "{ test }", nil, &result)
	if err == nil {
		t.Fatal("expected error for connection refused")
	}
}

func TestGraphqlRequest_InvalidURL(t *testing.T) {
	c := NewClientWithBaseURL("token", "://bad-base")
	var result struct{}
	err := c.graphqlRequest("test", "{ test }", nil, &result)
	if err == nil {
		t.Fatal("expected error for invalid base URL")
	}
}

func TestParseRateLimitHeaders_AllPresent(t *testing.T) {
	h := http.Header{}
	h.Set("X-RateLimit-Limit", "5000")
	h.Set("X-RateLimit-Remaining", "4998")
	h.Set("X-RateLimit-Used", "2")
	h.Set("X-RateLimit-Reset", "1700000000")

	stats := parseRateLimitHeaders(h)

	if stats.Limit != 5000 {
		t.Errorf("Limit = %d, want 5000", stats.Limit)
	}
	if stats.Remaining != 4998 {
		t.Errorf("Remaining = %d, want 4998", stats.Remaining)
	}
	if stats.Used != 2 {
		t.Errorf("Used = %d, want 2", stats.Used)
	}
	if stats.Reset.IsZero() {
		t.Error("Reset should be set")
	}
	if stats.Reset.Unix() != 1700000000 {
		t.Errorf("Reset.Unix() = %d, want 1700000000", stats.Reset.Unix())
	}
	if stats.UpdatedAt.IsZero() {
		t.Error("UpdatedAt should be set")
	}
}

func TestParseRateLimitHeaders_ResetAbsent(t *testing.T) {
	h := http.Header{}
	h.Set("X-RateLimit-Limit", "60")
	h.Set("X-RateLimit-Remaining", "0")
	// X-RateLimit-Reset intentionally omitted

	stats := parseRateLimitHeaders(h)

	if stats.Limit != 60 {
		t.Errorf("Limit = %d, want 60", stats.Limit)
	}
	if !stats.Reset.IsZero() {
		t.Errorf("Reset should be zero when header is absent, got %v", stats.Reset)
	}
}

func TestParseRateLimitHeaders_NoHeaders(t *testing.T) {
	stats := parseRateLimitHeaders(http.Header{})

	if stats.Limit != 0 {
		t.Errorf("Limit = %d, want 0 for empty headers", stats.Limit)
	}
}

func TestParseRateLimitHeaders_ZeroLimit(t *testing.T) {
	h := http.Header{}
	h.Set("X-RateLimit-Limit", "0")
	h.Set("X-RateLimit-Remaining", "0")

	stats := parseRateLimitHeaders(h)

	if stats.Limit != 0 {
		t.Errorf("Limit = %d, want 0", stats.Limit)
	}
}

func TestRateLimitStats_StoresOnRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4950")
		w.Header().Set("X-RateLimit-Used", "50")
		w.Header().Set("X-RateLimit-Reset", "1700000000")
		w.WriteHeader(200)
		w.Write([]byte(`{"data":{}}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)
	var result struct{}
	if err := c.graphqlRequest("test", "{ test }", nil, &result); err != nil {
		t.Fatalf("graphqlRequest: %v", err)
	}

	_, graphql := c.RateLimitStats()
	if graphql.Limit != 5000 {
		t.Errorf("graphql.Limit = %d, want 5000", graphql.Limit)
	}
	if graphql.Remaining != 4950 {
		t.Errorf("graphql.Remaining = %d, want 4950", graphql.Remaining)
	}
}

func TestRateLimitStats_Concurrent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4999")
		w.Header().Set("X-RateLimit-Reset", "1700000000")
		w.WriteHeader(200)
		w.Write([]byte(`{"data":{}}`))
	}))
	defer srv.Close()

	c := NewClientWithBaseURL("token", srv.URL)

	done := make(chan struct{})
	for i := 0; i < 5; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			var result struct{}
			c.graphqlRequest("test", "{ test }", nil, &result) //nolint:errcheck
		}()
	}
	for i := 0; i < 5; i++ {
		<-done
	}
	// Verify stats were written without data races (race detector catches any issues).
	_, graphql := c.RateLimitStats()
	if graphql.Limit != 5000 {
		t.Errorf("graphql.Limit = %d, want 5000", graphql.Limit)
	}
}

// TestNewClientWithBaseURL_EmptyDefaultsToProduction guards the production
// path that pruefer's mintAuth exercises: passing "" must fall back to the
// real API host, not leave a hostless client (which produced "unsupported
// protocol scheme" on every request). Tests elsewhere always pass an httptest
// URL, so this path was previously unexercised.
func TestNewClientWithBaseURL_EmptyDefaultsToProduction(t *testing.T) {
	if c := NewClientWithBaseURL("tok", ""); c.baseURL != defaultBaseURL {
		t.Errorf("empty baseURL should default to %q, got %q", defaultBaseURL, c.baseURL)
	}
	const explicit = "https://example.test"
	if c := NewClientWithBaseURL("tok", explicit); c.baseURL != explicit {
		t.Errorf("explicit baseURL must be preserved: got %q, want %q", c.baseURL, explicit)
	}
}
