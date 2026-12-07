package githubauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

// writeTestPrivateKey generates a small (test-only) RSA key, writes it as a
// PEM file under dir, and returns the file path.
func writeTestPrivateKey(t *testing.T, dir string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generating test RSA key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	path := filepath.Join(dir, "app-private-key.pem")
	if err := os.WriteFile(path, pemBytes, 0600); err != nil {
		t.Fatalf("writing private key file: %v", err)
	}
	return path
}

// fakeAppServer serves the GitHub App endpoints this package's reconciler
// uses: /app, /app/installations, /app/installations/{id}/access_tokens,
// and (for repository_selection=="selected" installations)
// /installation/repositories. mintCount is incremented on every
// access_tokens call so tests can assert refresh behavior; mintCountByInst
// breaks that down per installation ID for independent-refresh assertions.
// installTokenToID lets the /installation/repositories handler figure out
// which installation a request is authenticated as, from the Bearer token
// minted for it.
type fakeAppServer struct {
	installations []gh.AppInstallation
	slug          string
	tokenExpiry   func() time.Time
	// failMint, if set, is consulted before every access_tokens mint for a
	// given installation ID; returning true fails that mint (simulating a
	// down/erroring installation) without affecting any other installation.
	failMint func(installationID int64) bool
	// selectedRepos maps an installation ID to the repos it actually grants
	// access to, for installations with RepositorySelection == "selected".
	selectedRepos map[int64][]string
	// failRepoList, if set, is consulted before every /installation/repositories
	// response for a given installation ID; returning true fails that
	// request (simulating a transient listing failure) without affecting
	// installation-token minting.
	failRepoList func(installationID int64) bool
	// neverShortPage, when true, makes both /app/installations and
	// /installation/repositories ignore the requested page and always
	// return their full item list — simulating a server that never returns
	// a short page, i.e. forcing FetchAppInstallations/
	// FetchInstallationRepositories to hit their pagination ceiling
	// (truncated=true). false (the default, and what every existing test
	// wants) instead returns the full list on page 1 and an empty page
	// thereafter, so real pagination terminates after exactly one request —
	// matching this fake server's pre-pagination behavior.
	neverShortPage bool

	mintCount atomic.Int32

	// failDelete, if set, is consulted before every DELETE
	// /app/installations/{id} call for a given installation ID; returning
	// true fails that deletion (simulating a transient GitHub API error)
	// without affecting any other installation.
	failDelete func(installationID int64) bool

	// listOverride, guarded by mu, makes /installation/repositories answer
	// with a canned response for one installation (see setListOverride);
	// listHits counts every listing request (any page) per installation.
	listOverride map[int64]listOverride
	listHits     map[int64]int

	mu                sync.Mutex
	mintCountByInst   map[int64]int
	installTokenToID  map[string]int64
	installationHits  []int64 // access_tokens calls, in order, for assertion
	deletedInstallIDs []int64 // successful DELETE /app/installations/{id} calls, in order
}

// listOverride is a canned /installation/repositories failure. fromPage is
// the first page number it applies to (0 or 1 = every page; 2 = only pages
// after the first, i.e. a failure partway through pagination).
type listOverride struct {
	status   int
	headers  map[string]string
	body     string
	fromPage int
}

// setListOverride makes listing requests for instID answer o until
// clearListOverride is called.
func (f *fakeAppServer) setListOverride(instID int64, o listOverride) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listOverride == nil {
		f.listOverride = map[int64]listOverride{}
	}
	f.listOverride[instID] = o
}

func (f *fakeAppServer) clearListOverride(instID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.listOverride, instID)
}

// listHitsFor returns how many /installation/repositories requests instID's
// token has made.
func (f *fakeAppServer) listHitsFor(instID int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listHits[instID]
}

func newFakeAppServer(slug string, installations []gh.AppInstallation, tokenExpiry func() time.Time) (*httptest.Server, *fakeAppServer) {
	f := &fakeAppServer{
		slug: slug, installations: installations, tokenExpiry: tokenExpiry,
		mintCountByInst:  map[int64]int{},
		installTokenToID: map[string]int64{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"slug": f.slug, "id": 1})
	})
	mux.HandleFunc("/app/installations", func(w http.ResponseWriter, r *http.Request) {
		if !f.neverShortPage && r.URL.Query().Get("page") != "" && r.URL.Query().Get("page") != "1" {
			json.NewEncoder(w).Encode([]map[string]interface{}{})
			return
		}
		raw := make([]map[string]interface{}, len(f.installations))
		for i, inst := range f.installations {
			raw[i] = map[string]interface{}{
				"id": inst.ID, "account": map[string]string{"login": inst.Account},
				"repository_selection": inst.RepositorySelection,
				"permissions":          inst.Permissions,
			}
		}
		json.NewEncoder(w).Encode(raw)
	})
	// /app/installations/{id} (GET, no suffix) and
	// /app/installations/{id}/access_tokens (POST) share this prefix — routed
	// by method and whether the path has an "/access_tokens" suffix, rather
	// than two separate mux patterns (net/http's ServeMux can't distinguish
	// "/app/installations/{id}" from "/app/installations/{id}/access_tokens"
	// without either overlapping registrations or manual path inspection).
	mux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && !strings.HasSuffix(r.URL.Path, "/access_tokens") {
			var instID int64
			fmt.Sscanf(r.URL.Path, "/app/installations/%d", &instID)
			for _, inst := range f.installations {
				if inst.ID == instID {
					json.NewEncoder(w).Encode(map[string]interface{}{
						"id": inst.ID, "account": map[string]string{"login": inst.Account},
						"repository_selection": inst.RepositorySelection,
						"permissions":          inst.Permissions,
					})
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"message":"installation not found"}`))
			return
		}

		if r.Method == http.MethodDelete {
			var instID int64
			fmt.Sscanf(r.URL.Path, "/app/installations/%d", &instID)
			if f.failDelete != nil && f.failDelete(instID) {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"message":"simulated delete failure"}`))
				return
			}
			found := false
			for _, inst := range f.installations {
				if inst.ID == instID {
					found = true
					break
				}
			}
			if !found {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"message":"installation not found"}`))
				return
			}
			f.mu.Lock()
			f.deletedInstallIDs = append(f.deletedInstallIDs, instID)
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}

		var instID int64
		fmt.Sscanf(r.URL.Path, "/app/installations/%d/access_tokens", &instID)

		f.mu.Lock()
		f.installationHits = append(f.installationHits, instID)
		f.mu.Unlock()

		if f.failMint != nil && f.failMint(instID) {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"message":"simulated mint failure"}`))
			return
		}

		f.mintCount.Add(1)
		f.mu.Lock()
		f.mintCountByInst[instID]++
		token := fmt.Sprintf("ghs_token_inst%d_%d", instID, f.mintCountByInst[instID])
		f.installTokenToID[token] = instID
		f.mu.Unlock()

		json.NewEncoder(w).Encode(map[string]interface{}{
			"token":      token,
			"expires_at": f.tokenExpiry().UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/installation/repositories", func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		instID, ok := f.installTokenToID[auth]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		if f.listHits == nil {
			f.listHits = map[int64]int{}
		}
		f.listHits[instID]++
		ov, hasOv := f.listOverride[instID]
		f.mu.Unlock()
		if hasOv {
			page := 1
			fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
			if ov.fromPage <= 1 || page >= ov.fromPage {
				for k, v := range ov.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(ov.status)
				w.Write([]byte(ov.body))
				return
			}
		}
		if f.failRepoList != nil && f.failRepoList(instID) {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"message":"simulated repo-list failure"}`))
			return
		}
		if !f.neverShortPage && r.URL.Query().Get("page") != "" && r.URL.Query().Get("page") != "1" {
			json.NewEncoder(w).Encode(map[string]interface{}{"repositories": []map[string]interface{}{}})
			return
		}
		repos := f.selectedRepos[instID]
		out := make([]map[string]interface{}, len(repos))
		for i, r := range repos {
			out[i] = map[string]interface{}{"full_name": r}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"repositories": out})
	})
	return httptest.NewServer(mux), f
}

func (f *fakeAppServer) mintCountFor(instID int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mintCountByInst[instID]
}

// wasDeleted reports whether DELETE /app/installations/{instID} was ever
// called successfully against this fake server.
func (f *fakeAppServer) wasDeleted(instID int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.deletedInstallIDs {
		if id == instID {
			return true
		}
	}
	return false
}

func (f *fakeAppServer) hitInstallations() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int64, len(f.installationHits))
	copy(out, f.installationHits)
	return out
}

func TestAuth_ExpiresAt_ZeroBeforeAnyRefresh(t *testing.T) {
	a := &Auth{}
	if !a.ExpiresAt().IsZero() {
		t.Error("expected ExpiresAt to be zero before any refresh")
	}
}

func TestMintAuth_MintsAndSetsToken(t *testing.T) {
	dir := t.TempDir()
	keyPath := writeTestPrivateKey(t, dir)
	privateKey, err := loadPrivateKey(keyPath)
	if err != nil {
		t.Fatalf("loadPrivateKey: %v", err)
	}
	srv, _ := newFakeAppServer("pruefer-bot", []gh.AppInstallation{{ID: 111, Account: "handarbeit"}}, func() time.Time {
		return time.Now().Add(time.Hour)
	})
	defer srv.Close()

	a, err := mintAuth(42, 111, "pruefer-bot[bot]", privateKey, srv.URL)
	if err != nil {
		t.Fatalf("mintAuth: %v", err)
	}
	if a.client.Token() == "" {
		t.Error("expected client token to be set after mintAuth")
	}
	if a.ExpiresAt().IsZero() {
		t.Error("expected ExpiresAt to be set after mintAuth")
	}
}

func TestAuth_RunRefreshLoop_IndependentPerInstallation(t *testing.T) {
	oldMargin, oldRetry := tokenRefreshMargin, tokenRefreshRetryDelay
	tokenRefreshMargin = 50 * time.Millisecond
	tokenRefreshRetryDelay = 20 * time.Millisecond

	dir := t.TempDir()
	keyPath := writeTestPrivateKey(t, dir)
	privateKey, err := loadPrivateKey(keyPath)
	if err != nil {
		t.Fatalf("loadPrivateKey: %v", err)
	}
	// Token expires 100ms after each mint — with a 50ms margin, a healthy
	// refresh loop must mint again ~50ms after the previous mint.
	srv, fake := newFakeAppServer("pruefer-bot", []gh.AppInstallation{
		{ID: 111, Account: "handarbeit"},
		{ID: 222, Account: "verveguy"},
	}, func() time.Time { return time.Now().Add(100 * time.Millisecond) })
	// Installation 222 mints fine once (its initial token) but fails every
	// subsequent refresh — must not stop 111's loop.
	fake.failMint = func(instID int64) bool { return instID == 222 && fake.mintCountFor(222) >= 1 }
	defer srv.Close()

	a111, err := mintAuth(42, 111, "pruefer-bot[bot]", privateKey, srv.URL)
	if err != nil {
		t.Fatalf("mintAuth(111): %v", err)
	}
	a222, err := mintAuth(42, 222, "pruefer-bot[bot]", privateKey, srv.URL)
	if err != nil {
		t.Fatalf("mintAuth(222): %v", err)
	}

	var mu sync.Mutex
	var logLines []string
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	var wg sync.WaitGroup
	for _, a := range []*Auth{a111, a222} {
		a := a
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.RunRefreshLoop(ctx, func(format string, args ...any) {
				mu.Lock()
				logLines = append(logLines, fmt.Sprintf(format, args...))
				mu.Unlock()
			})
		}()
	}
	wg.Wait()
	tokenRefreshMargin, tokenRefreshRetryDelay = oldMargin, oldRetry

	if got := fake.mintCountFor(111); got < 2 {
		t.Errorf("mintCountFor(111) = %d, want >= 2 (healthy installation's loop must keep refreshing)", got)
	}
	mu.Lock()
	sawFailure := false
	for _, line := range logLines {
		if strings.Contains(line, "refresh failed") {
			sawFailure = true
		}
	}
	mu.Unlock()
	if !sawFailure {
		t.Error("expected at least one logged refresh failure for the always-failing installation")
	}
}

// TestReconciler_RunRefreshLoops_WaitBlocksUntilGoroutinesExit is the
// regression test for a review finding: RunRefreshLoops used to fire its
// per-installation goroutines and return immediately, giving the caller no
// way to know they'd actually stopped. execute.go tears down the
// package-level pruefer.Logf hook (and closes its backing log file)
// shortly after ctx is cancelled, racing any refresh-loop goroutine still
// mid-refresh or mid-log-call at that moment — an unsynchronized access to
// shared logging state, and a potential nil-function-call panic if the
// hook is cleared between logf's own nil-check and invocation. wait() must
// block until every spawned goroutine has actually returned, not merely
// until ctx is cancelled.
func TestReconciler_RunRefreshLoops_WaitBlocksUntilGoroutinesExit(t *testing.T) {
	dir := t.TempDir()
	keyPath := writeTestPrivateKey(t, dir)
	privateKey, err := loadPrivateKey(keyPath)
	if err != nil {
		t.Fatalf("loadPrivateKey: %v", err)
	}
	srv, _ := newFakeAppServer("pruefer-bot", []gh.AppInstallation{
		{ID: 111, Account: "handarbeit"},
		{ID: 222, Account: "verveguy"},
	}, func() time.Time { return time.Now().Add(time.Hour) })
	defer srv.Close()

	a111, err := mintAuth(42, 111, "pruefer-bot[bot]", privateKey, srv.URL)
	if err != nil {
		t.Fatalf("mintAuth(111): %v", err)
	}
	a222, err := mintAuth(42, 222, "pruefer-bot[bot]", privateKey, srv.URL)
	if err != nil {
		t.Fatalf("mintAuth(222): %v", err)
	}

	r := &Reconciler{auths: []*Auth{a111, a222}}
	ctx, cancel := context.WithCancel(context.Background())

	var exited int32
	logf := func(installationID int64) func(format string, args ...any) {
		return func(format string, args ...any) {}
	}
	wait := r.RunRefreshLoops(ctx, logf)

	// Wrap wait() to observe when it actually returns, from a separate
	// goroutine, so the test can assert it hasn't returned prematurely.
	waitDone := make(chan struct{})
	go func() {
		wait()
		atomic.StoreInt32(&exited, 1)
		close(waitDone)
	}()

	select {
	case <-waitDone:
		t.Fatal("wait() returned before ctx was even cancelled — refresh-loop goroutines can't have exited yet")
	case <-time.After(50 * time.Millisecond):
		// Expected: both loops are still parked on their (long, since the
		// token just minted with an hour's validity) refresh-wait timer.
	}
	if atomic.LoadInt32(&exited) != 0 {
		t.Fatal("wait() reported done before cancel()")
	}

	cancel()

	select {
	case <-waitDone:
		// Both goroutines observed ctx.Done() and returned; wait() unblocked.
	case <-time.After(2 * time.Second):
		t.Fatal("wait() did not return within 2s of ctx cancellation")
	}
}

// TestMintAuth_EnablesConditionalRequests pins #1952: a minted per-installation
// client sends If-None-Match on a repeat read and serves the 304 from cache,
// while a plain client (the Fabrik engine's shape) never sends one.
func TestMintAuth_EnablesConditionalRequests(t *testing.T) {
	dir := t.TempDir()
	privateKey, err := loadPrivateKey(writeTestPrivateKey(t, dir))
	if err != nil {
		t.Fatalf("loadPrivateKey: %v", err)
	}
	app, _ := newFakeAppServer("pruefer-bot", []gh.AppInstallation{{ID: 111, Account: "handarbeit"}}, func() time.Time {
		return time.Now().Add(time.Hour)
	})
	defer app.Close()

	var mu sync.Mutex
	var inms []string
	outer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/repos/") {
			app.Config.Handler.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		inms = append(inms, r.Header.Get("If-None-Match"))
		mu.Unlock()
		w.Header().Set("ETag", `"v1"`)
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"type": "file", "encoding": "base64", "content": "aGk="})
	}))
	defer outer.Close()

	a, err := mintAuth(42, 111, "pruefer-bot[bot]", privateKey, outer.URL)
	if err != nil {
		t.Fatalf("mintAuth: %v", err)
	}
	for i := 0; i < 2; i++ {
		if got, err := a.client.FetchFileAtRef("o", "r", "f", "main"); err != nil || string(got) != "hi" {
			t.Fatalf("call %d: %q %v", i, got, err)
		}
	}
	if len(inms) != 2 || inms[0] != "" || inms[1] != `"v1"` {
		t.Errorf("If-None-Match sequence = %q, want [\"\" \"\\\"v1\\\"\"]", inms)
	}

	inms = nil
	plain := gh.NewClientWithBaseURL("tok", outer.URL)
	for i := 0; i < 2; i++ {
		if _, err := plain.FetchFileAtRef("o", "r", "f", "main"); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range inms {
		if v != "" {
			t.Errorf("plain client sent If-None-Match %q", v)
		}
	}
}

// newEnsureFreshAuth mints one Auth against a fake server whose tokens live
// for the given lifetime, returning it with the server's mint counter.
func newEnsureFreshAuth(t *testing.T, life time.Duration, failMint *atomic.Bool) (*Auth, *fakeAppServer) {
	t.Helper()
	keyPath := writeTestPrivateKey(t, t.TempDir())
	privateKey, err := loadPrivateKey(keyPath)
	if err != nil {
		t.Fatalf("loadPrivateKey: %v", err)
	}
	srv, fake := newFakeAppServer("fabrik-bot", []gh.AppInstallation{{ID: 111, Account: "handarbeit"}}, func() time.Time {
		return time.Now().Add(life)
	})
	t.Cleanup(srv.Close)
	if failMint != nil {
		fake.failMint = func(int64) bool { return failMint.Load() }
	}
	a, err := mintAuth(42, 111, "fabrik-bot[bot]", privateKey, srv.URL)
	if err != nil {
		t.Fatalf("mintAuth: %v", err)
	}
	return a, fake
}

func TestAuth_EnsureFresh_BelowThresholdMintsOnce(t *testing.T) {
	a, fake := newEnsureFreshAuth(t, 5*time.Minute, nil)
	before := fake.mintCount.Load()
	refreshed, err := a.ensureFresh(10 * time.Minute)
	if err != nil || !refreshed {
		t.Fatalf("ensureFresh = %v, %v; want true, nil", refreshed, err)
	}
	if got := fake.mintCount.Load() - before; got != 1 {
		t.Errorf("mints = %d, want 1", got)
	}
}

func TestAuth_EnsureFresh_AtOrAboveThresholdDoesNothing(t *testing.T) {
	a, fake := newEnsureFreshAuth(t, time.Hour, nil)
	before := fake.mintCount.Load()
	refreshed, err := a.ensureFresh(10 * time.Minute)
	if err != nil || refreshed {
		t.Fatalf("ensureFresh = %v, %v; want false, nil", refreshed, err)
	}
	if got := fake.mintCount.Load() - before; got != 0 {
		t.Errorf("mints = %d, want 0", got)
	}
}

func TestAuth_EnsureFresh_ErrorPropagates(t *testing.T) {
	var fail atomic.Bool
	a, _ := newEnsureFreshAuth(t, 5*time.Minute, &fail)
	fail.Store(true)
	refreshed, err := a.ensureFresh(10 * time.Minute)
	if err == nil || refreshed {
		t.Fatalf("ensureFresh = %v, %v; want false, error", refreshed, err)
	}
}

// Concurrent callers that all see a stale token mint exactly once: the server
// hands out a fresh hour-long token, so the re-check under refreshMu sees it.
func TestAuth_EnsureFresh_ConcurrentCallsMintOnce(t *testing.T) {
	keyPath := writeTestPrivateKey(t, t.TempDir())
	privateKey, err := loadPrivateKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	var minted atomic.Bool
	srv, fake := newFakeAppServer("fabrik-bot", []gh.AppInstallation{{ID: 111, Account: "handarbeit"}}, func() time.Time {
		if minted.Swap(true) {
			return time.Now().Add(time.Hour) // every mint after the first
		}
		return time.Now().Add(2 * time.Minute) // the initial, nearly-expired mint
	})
	defer srv.Close()
	a, err := mintAuth(42, 111, "fabrik-bot[bot]", privateKey, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	before := fake.mintCount.Load()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := a.ensureFresh(10 * time.Minute); err != nil {
				t.Errorf("ensureFresh: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := fake.mintCount.Load() - before; got != 1 {
		t.Errorf("mints = %d, want 1", got)
	}
}

func TestReconciler_EnsureFresh_DelegatesToAuths(t *testing.T) {
	a, fake := newEnsureFreshAuth(t, 5*time.Minute, nil)
	r := &Reconciler{auths: []*Auth{a}}
	before := fake.mintCount.Load()
	refreshed, err := r.EnsureFresh(10 * time.Minute)
	if err != nil || !refreshed {
		t.Fatalf("EnsureFresh = %v, %v; want true, nil", refreshed, err)
	}
	if got := fake.mintCount.Load() - before; got != 1 {
		t.Errorf("mints = %d, want 1", got)
	}
}
