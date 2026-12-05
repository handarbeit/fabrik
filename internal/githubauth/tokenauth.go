package githubauth

import (
	"context"
	"crypto/rsa"
	"fmt"
	"sync"
	"time"

	gh "github.com/handarbeit/fabrik/github"
)

// tokenRefreshMargin is how long before an installation token's actual
// expiry the refresh loop mints a replacement. Installation tokens are valid
// ~1h; refreshing 5 minutes early tolerates clock drift and refresh-call
// latency without ever operating on an expired token. Var (not const) so
// tests can shrink it to exercise the refresh loop without waiting an hour.
var tokenRefreshMargin = 5 * time.Minute

// tokenRefreshRetryDelay is how long RunRefreshLoop waits before retrying a
// failed refresh. Var so tests aren't forced to wait a full minute.
var tokenRefreshRetryDelay = time.Minute

// Auth holds one minted GitHub App installation token and the machinery to
// keep it fresh on the wrapped *github.Client for the lifetime of the
// daemon. A Reconciler holds one Auth per distinct installation it actually
// needs — see Reconciler.RunRefreshLoops.
type Auth struct {
	AppID          int64
	InstallationID int64
	// BotLogin is the App's own identity as it appears as a PR/review
	// author, e.g. "pruefer-bot[bot]". Always slug + "[bot]" for a GitHub
	// App — this is what makes the "review identity != PR author" guarantee
	// structural rather than operator-discipline-dependent (see ADR-1113).
	// Invariant across every installation of the same App, so every Auth a
	// Reconciler holds carries the same value.
	BotLogin string

	privateKey *rsa.PrivateKey
	baseURL    string
	client     *gh.Client

	mu        sync.Mutex
	expiresAt time.Time
	// refreshMu serialises every mint (the background loop and EnsureFresh)
	// so concurrent callers near expiry produce one mint, not several. It is
	// held across the network call and is never taken while holding mu.
	refreshMu sync.Mutex
	// cancel stops this Auth's own RunRefreshLoop goroutine, set by
	// startRefreshLoop when the loop is started. Read (under mu) by Stop,
	// which a caller (e.g. Pruefer's Daemon.drainThenStopAuth, ADR-1640)
	// invokes only once it has confirmed nothing still depends on this
	// Auth's token — see Reconciler.RemoveOwners' doc comment for why
	// stopping here is deliberately deferred rather than done eagerly.
	cancel context.CancelFunc
}

// startRefreshLoop derives a cancellable context from ctx (recording the
// resulting cancel func on a, so Stop can later halt just this Auth's loop
// independently of any other Auth or of ctx itself) and starts
// RunRefreshLoop in its own goroutine. done, if non-nil, is called when the
// goroutine returns — Reconciler.RunRefreshLoops uses this to implement its
// own wait(); a mid-flight caller adding a single owner after startup (e.g.
// Reconciler.CommitOwnerAuth) passes nil, since nothing needs to block on
// that one goroutine's exit the way shutdown does on the initial batch.
func (a *Auth) startRefreshLoop(ctx context.Context, logf func(format string, args ...any), done func()) {
	loopCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.cancel = cancel
	a.mu.Unlock()
	go func() {
		if done != nil {
			defer done()
		}
		a.RunRefreshLoop(loopCtx, logf)
	}()
}

// Stop cancels a's refresh loop, if one was ever started (startRefreshLoop
// records cancel; a zero-value or never-started Auth has none, so this is a
// safe no-op). Safe to call more than once.
func (a *Auth) Stop() {
	a.mu.Lock()
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// refresh mints a new installation token, applies it to the client, and
// records its expiry.
func (a *Auth) refresh() error {
	jwt, err := gh.BuildAppJWT(a.AppID, a.privateKey)
	if err != nil {
		return fmt.Errorf("building app JWT: %w", err)
	}
	token, expiresAt, err := gh.MintInstallationToken(a.baseURL, jwt, a.InstallationID)
	if err != nil {
		return fmt.Errorf("minting installation token: %w", err)
	}
	a.client.SetToken(token)
	a.mu.Lock()
	a.expiresAt = expiresAt
	a.mu.Unlock()
	return nil
}

// timeNow is the clock ensureFresh reads. Var so tests can pin "remaining
// life" without waiting; production is time.Now.
var timeNow = time.Now

// ensureFresh mints a replacement token only if the current one has no more
// than minRemaining of life left, returning whether it minted. The expiry is
// re-checked after taking refreshMu, so of several concurrent callers that all
// saw a stale token only the first mints (R4: one refresh, no stampede).
func (a *Auth) ensureFresh(minRemaining time.Duration) (bool, error) {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	if a.ExpiresAt().Sub(timeNow()) > minRemaining {
		return false, nil
	}
	if err := a.refresh(); err != nil {
		return false, err
	}
	return true, nil
}

// ExpiresAt returns the current installation token's expiry, safe for
// concurrent use alongside RunRefreshLoop.
func (a *Auth) ExpiresAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.expiresAt
}

// RunRefreshLoop refreshes the installation token proactively before it
// expires, until ctx is cancelled. Meant to run in its own goroutine for the
// daemon's lifetime. A failed refresh is logged and retried after
// tokenRefreshRetryDelay rather than crashing the daemon — a transient
// GitHub outage shouldn't take the daemon down, since the *current* token
// stays valid until its actual (not margin-adjusted) expiry. Each Auth's
// loop is fully independent: a refresh failure on one installation has no
// effect on any other Auth's loop or on the daemon as a whole.
func (a *Auth) RunRefreshLoop(ctx context.Context, logf func(format string, args ...any)) {
	for {
		wait := time.Until(a.ExpiresAt()) - tokenRefreshMargin
		if wait < 0 {
			wait = 0
		}
		// time.NewTimer + defer Stop(), not time.After: this select's
		// ctx.Done() branch fires on every ordinary shutdown, and
		// time.After's timer isn't released until it independently fires
		// on its own — an un-Stop()'d timer here sits in the runtime's
		// timer heap for up to wait/tokenRefreshRetryDelay after
		// cancellation, one per Auth. Bounded and harmless in practice
		// (the process is exiting anyway), but inconsistent with the
		// Stop()'d-timer convention this same package already uses
		// elsewhere (see identityValidationSleep in reconciler.go).
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		refreshed, err := a.ensureFresh(tokenRefreshMargin)
		if err != nil {
			if logf != nil {
				logf("auth: installation token refresh failed, retrying in %s: %v", tokenRefreshRetryDelay, err)
			}
			retryTimer := time.NewTimer(tokenRefreshRetryDelay)
			select {
			case <-ctx.Done():
				retryTimer.Stop()
				return
			case <-retryTimer.C:
			}
			continue
		}
		if !refreshed {
			// A forced EnsureFresh renewed the token while this loop slept.
			continue
		}
		if logf != nil {
			logf("auth: installation token refreshed, expires %s", a.ExpiresAt().Format(time.RFC3339))
		}
	}
}

// mintAuth builds a fresh *github.Client and *Auth for one installation and
// mints its first token.
func mintAuth(appID, installationID int64, botLogin string, privateKey *rsa.PrivateKey, baseURL string) (*Auth, error) {
	client := gh.NewClientWithBaseURL("", baseURL)
	// Pruefer's per-installation clients opt in to ETag conditional requests
	// (#1952): a 304 is free against the installation's primary rate limit.
	// The cache is dropped on every token rotation (Client.SetToken).
	client.EnableConditionalRequests()
	a := &Auth{
		AppID:          appID,
		InstallationID: installationID,
		BotLogin:       botLogin,
		privateKey:     privateKey,
		baseURL:        baseURL,
		client:         client,
	}
	if err := a.refresh(); err != nil {
		return nil, err
	}
	return a, nil
}
