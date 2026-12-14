package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/handarbeit/fabrik/boardcache"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/claudeprofile"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tui"
	"github.com/handarbeit/fabrik/warnings"
)

const idleUpgradeThreshold = 2 // consecutive idle polls before checking for upgrades

// isTTY reports whether stdout is connected to a terminal.
var isTTY = func() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}()

// tuiMode is set to true when the TUI owns stdout (alt-screen). When true,
// pollStatus/pollStatusClear are no-ops since all output goes through the
// event channel.
var tuiMode bool

// pollLogFile is the persistent log file handle, set in Engine.Run() and used
// by pollStatus to write timestamped lines. Nil when no log file is open (tests).
var pollLogFile *os.File

// lastStatusLen tracks the length of the last overwritten status line so we
// can clear any leftover characters when the next line is shorter.
var lastStatusLen int

// pollStatus prints a transient status line that overwrites itself on a TTY.
// On non-TTY output it prints a normal line. No-op in TUI mode.
// Always writes a timestamped line to the persistent log file when one is open.
func pollStatus(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if pollLogFile != nil {
		ts := time.Now().UTC().Format(time.RFC3339)
		fmt.Fprintf(pollLogFile, "%s [poll] %s\n", ts, msg)
	}
	if tuiMode {
		return
	}
	if isTTY {
		// Pad with spaces to clear any leftover characters from the previous line.
		pad := ""
		if len(msg) < lastStatusLen {
			pad = strings.Repeat(" ", lastStatusLen-len(msg))
		}
		fmt.Printf("\r%s%s", msg, pad)
		lastStatusLen = len(msg)
	} else {
		fmt.Println(msg)
	}
}

// pollStatusClear ends the current transient status line (if on a TTY) so that
// subsequent output starts on a fresh line. No-op in TUI mode.
func pollStatusClear() {
	if tuiMode {
		return
	}
	if isTTY && lastStatusLen > 0 {
		fmt.Println()
		lastStatusLen = 0
	}
}

// ClaudeProfileAccount returns the account email the profile at configDir is
// currently logged in as, read from that directory's .claude.json
// (oauthAccount.emailAddress). Returns "" on any failure — a missing,
// unreadable, or unrecognised file is not an error worth surfacing at startup,
// since the notice degrades to naming the directory alone.
//
// The directory name does NOT determine the account: a profile dir is whatever
// account it was last `/login`-ed as, so a dir named after one account can hold
// another's credentials. That is precisely the ambiguity this read exists to
// remove, so it must come from the file rather than being inferred from the path.
func ClaudeProfileAccount(configDir string) string {
	// Unset means "no profile override" to the engine's notice and footer,
	// which name an account only when CLAUDE_CONFIG_DIR selects one.
	if configDir == "" {
		return ""
	}
	return claudeprofile.Account(configDir)
}

// logFileConditions builds the "log_file" panel conditions (#2135) from the
// outcome of startup's log rotation and log-file open: an empty result means
// both worked, which Reconcile turns into clearing any earlier entry.
func logFileConditions(logPath string, rotateWarnings []string, openErr error) []warnings.Condition {
	var conds []warnings.Condition
	if len(rotateWarnings) > 0 {
		conds = append(conds, warnings.Condition{
			Subject: "rotation",
			Title:   "Log rotation failed",
			Detail: "Fabrik could not rotate fabrik.log at startup:\n" + strings.Join(rotateWarnings, "\n") +
				"\n\nFix: check permissions and free space in .fabrik/.",
			LogLine: "log rotation: " + strings.Join(rotateWarnings, "; "),
		})
	}
	if openErr != nil {
		conds = append(conds, warnings.Condition{
			Subject: "open",
			Title:   "Could not open the Fabrik log file",
			Detail: fmt.Sprintf("Could not open %s: %v\nThe persistent poll log will not be written this run.\n\n"+
				"Fix: check permissions and free space in .fabrik/.", logPath, openErr),
			LogLine: fmt.Sprintf("could not open log file %s: %v", logPath, openErr),
		})
	}
	return conds
}

// warnCIBackstopTimeoutOrdering is the testable core of the ADR-1410/R5
// startup check: CIBackstopTimeout (settleAwaitingCIScan's unconditional
// backstop) is only "much larger than" the liveness dwell by convention — no
// code path enforces it. If an operator sets ciBackstopTimeout at or below
// ciWaitTimeout, the backstop fires before classifyCIFromCheckRuns' liveness
// dwell ever gets a chance to distinguish "stalled" from "progressing",
// silently reintroducing #342's spurious-pause behavior through the back
// door the redesign otherwise closed (PR review, pruefer). A warning, not a
// hard startup failure — consistent with every other cross-field config
// check in this codebase (e.g. WarnStageDrift), and because a merely
// suboptimal ordering (both timeouts remain valid, positive durations) should
// not prevent the daemon from starting.
func warnCIBackstopTimeoutOrdering(ciWaitTimeout, ciBackstopTimeout time.Duration, w io.Writer) {
	const key = "timeout_ordering:ci_backstop"
	if ciBackstopTimeout > ciWaitTimeout {
		_ = warnings.Resolve(key)
		return
	}
	detail := fmt.Sprintf("CIBackstopTimeout (%s) is not greater than CIWaitTimeout (%s) — the "+
		"unconditional per-poll-cost backstop (settleAwaitingCIScan) will fire before the CI-gate liveness dwell "+
		"(classifyCIFromCheckRuns) ever gets a chance to distinguish a stalled CI run from one that is actively "+
		"progressing, reintroducing the spurious-pause behavior ADR-1410 fixed.\n\n"+
		"Fix: set --ci-backstop-timeout/FABRIK_CI_BACKSTOP_TIMEOUT well above --ci-wait-timeout/"+
		"FABRIK_CI_WAIT_TIMEOUT (see docs/USER_GUIDE.md and ADR-1410).", ciBackstopTimeout, ciWaitTimeout)
	_ = warnings.Report(w, warnings.Condition{
		Type:    "timeout_ordering",
		Subject: "ci_backstop",
		Title:   "CIBackstopTimeout is not greater than CIWaitTimeout",
		Detail:  detail,
		LogLine: strings.ReplaceAll(detail, "\n\n", " "),
	})
}

// warnDrainDeadlineOrdering is the ADR-1393/R4 startup check: the drain
// deadline must exceed the worst-case kill escalation (sigIntGrace +
// sigTermGrace elapses after cancel() fires, before SIGKILL lands) or the
// drain will preempt the escalation mid-flight — Run() would return, and any
// caller relying on process exit (e.g. a wrapping supervisor) would see the
// process still alive past what the drain deadline implied. Mirrors
// warnCIBackstopTimeoutOrdering: a warning, not a hard startup failure, since
// both values remain valid, positive durations and only their relative
// ordering is suboptimal.
func warnDrainDeadlineOrdering(drainDeadline, sigIntGrace, sigTermGrace time.Duration, w io.Writer) {
	const key = "timeout_ordering:drain_deadline"
	killEscalation := sigIntGrace + sigTermGrace
	if drainDeadline > killEscalation {
		_ = warnings.Resolve(key)
		return
	}
	detail := fmt.Sprintf("DrainDeadline (%s) is not greater than the kill escalation window "+
		"KillGraceSigInt+KillGraceSigTerm (%s) — a clean stop's bounded wait (waitGroupTimeout) will fire before "+
		"killProcGroupGraceful's SIGINT->SIGTERM->SIGKILL escalation has a chance to let a worker exit on its own, "+
		"preempting the escalation and defeating its purpose.\n\n"+
		"Fix: set --drain-deadline/FABRIK_DRAIN_DEADLINE well above --kill-grace-sigint + --kill-grace-sigterm "+
		"(see docs/USER_GUIDE.md and ADR-1393).", drainDeadline, killEscalation)
	_ = warnings.Report(w, warnings.Condition{
		Type:    "timeout_ordering",
		Subject: "drain_deadline",
		Title:   "DrainDeadline is not greater than the kill escalation window",
		Detail:  detail,
		LogLine: strings.ReplaceAll(detail, "\n\n", " "),
	})
}

// drainDeadline returns the configured bound on a clean stop's worker drain,
// defaulting to 30 seconds when unconfigured (ADR-1393). <= 0 is treated the
// same as unconfigured — see Config.DrainDeadline's doc comment for why a
// clean stop has no "0 = wait forever" sentinel, unlike kill_grace.
func (e *Engine) drainDeadline() time.Duration {
	if e.cfg.DrainDeadline > 0 {
		return e.cfg.DrainDeadline
	}
	return 30 * time.Second
}

func (e *Engine) Run() error {
	// Acquire the instance locks (#2097, ADR 2097) before anything else touches
	// disk: refuse to run inside an issue worktree, take the per-directory flock
	// (.fabrik/fabrik.lock) and then the board-scoped host flock, so two engines
	// can neither share a directory nor serve one board from different
	// directories. Taken before log rotation so a refused loser never rotates the
	// winner's log. flocks are advisory but sufficient — released on process exit
	// or crash.
	locks, err := acquireInstanceLocksIn(e.cfg, e.fabrikDir, e.layout())
	if err != nil {
		return err
	}
	defer locks.Release()
	// Record the workspace root now that this process owns the instance lock, so
	// a second instance that lost the lock never rewrites the marker the next
	// start's migration check compares against (#2470, R6).
	if err := e.layout().Record(); err != nil {
		return err
	}
	// Tolerated (inconclusive) verification failures go to the engine log.
	locks.warnf = func(format string, args ...any) { e.logf(0, "warn", format+"\n", args...) }

	// Open the persistent poll log file (#2094). The previous run's log is
	// rotated to fabrik.log.1 … fabrik.log.N first, so the file always holds
	// only the current run (the live gate depends on that) while earlier runs
	// stay available. Rotation runs here, under the instance lock and before any
	// logger holds the file. A failed rotation is reported and never blocks
	// startup; if the log itself could not be moved it is truncated, as before.
	// Non-fatal if the open fails.
	logPath := filepath.Join(e.fabrikDir, ".fabrik", "fabrik.log")
	rotateWarnings, truncateFallback := rotateEngineLog(logPath, engineLogBackups)
	openFlags := os.O_CREATE | os.O_WRONLY
	if truncateFallback {
		openFlags |= os.O_TRUNC
	}
	startupW := io.Writer(os.Stderr)
	lf, openErr := os.OpenFile(logPath, openFlags, 0600)
	if openErr == nil {
		e.logFile = lf
		pollLogFile = lf
		defer func() {
			// Under logMu (#2259): the SIGHUP goroutine outlives the run context now
			// and may still be logging when Run() returns.
			e.logMu.Lock()
			e.logFile = nil
			e.logMu.Unlock()
			pollLogFile = nil
			lf.Close()
		}()
		// The banner must be the file's first bytes, ahead of the startup warnings.
		fmt.Fprint(lf, startBanner(e.now(), e.cfg.Version, os.Getpid(), e.cfg.StartReason))
		startupW = io.MultiWriter(os.Stderr, lf)
	}
	// Both log-file checks ran to completion, so Reconcile also clears an
	// earlier run's entry once the problem is gone (#2135).
	if err := warnings.Reconcile(startupW, "log_file", logFileConditions(logPath, rotateWarnings, openErr)); err != nil {
		fmt.Fprintf(startupW, "[startup] warning: recording log_file warnings: %v\n", err)
	}

	// Emit stage-config drift warnings, and the FR-7 undeclared-expected_reviewers
	// notice, to both stderr (visible at startup) and fabrik.log (durable for
	// post-mortems). Without the log copy, recurrences of "same drift bit us
	// again" are invisible from the persistent log alone. startupW is the single
	// writer for both the log-file-open and log-file-failed cases, so one branch
	// can never skip a check (or its warnings-panel entry) the other runs.
	stages.WarnStageDrift(e.cfg.Stages, e.cfg.Version, startupW)
	stages.WarnUndeclaredReviewers(e.cfg.Stages, startupW)
	stages.SweepStaleWarnings(e.cfg.Stages, startupW)
	e.reportStageSkills(e.cfg.Stages, startupW)
	reportClaudeProfile(claudeprofile.Current(), startupW)
	logAnthropicAPIKeyOptIn(claudeAnthropicAPIKey != "", startupW)
	logAnthropicEnvPassthrough(claudeAnthropicEnvPassthrough, startupW)
	logWorkerEnvOptIn(claudeWorkerEnv, startupW)
	clearRetiredHookdeckWarnings(startupW)
	warnCIBackstopTimeoutOrdering(e.ciWaitTimeout(), e.ciBackstopTimeout(), startupW)
	warnDrainDeadlineOrdering(e.drainDeadline(), claudeKillGraceSigInt, claudeKillGraceSigTerm, startupW)

	ctx, cancel := context.WithCancel(context.Background())
	if fn := e.drain.runCtxHook; fn != nil {
		fn(ctx) // test seam (#2259)
	}

	// GitHub App auth refresh loop (#1713): only started when e.ghAppAuth was
	// wired in New() (App-auth mode). waitGitHubAppRefreshLoops is a no-op in
	// PAT mode. Registered as a defer BEFORE cancel's own defer immediately
	// below so that, on unwind, cancel() runs FIRST (LIFO — the
	// most-recently-registered defer runs first) — stopping every
	// refresh-loop goroutine — and only then does this wait() block until
	// they've actually exited, before the log-file-close defer above
	// (registered earlier in this function, so it unwinds even later) runs.
	// Mirrors pruefer/execute.go's Reconcile → RunRefreshLoops → defer
	// waitRefreshLoops-before-closeLog ordering.
	waitGitHubAppRefreshLoops := func() {}
	if e.ghAppAuth != nil {
		waitGitHubAppRefreshLoops = e.ghAppAuth.RunRefreshLoops(ctx, func(installationID int64) func(format string, args ...any) {
			prefix := fmt.Sprintf("installation %d: ", installationID)
			return func(format string, args ...any) {
				e.logf(0, "github-app", prefix+format+"\n", args...)
			}
		})
	}
	defer waitGitHubAppRefreshLoops()
	defer cancel()

	// drainComplete is closed when Run() is about to return, for any reason —
	// distinct from ctx.Done(), which closes the instant the first
	// SIGINT/SIGTERM's cancel() fires. #1393/ADR-1393 R5/AC4 fix: the
	// second-signal (force-quit) listener below used to race against
	// ctx.Done() instead of this channel, and since ctx.Done() is already
	// closed by the time that listener starts (this same goroutine just
	// called cancel()), select would immediately take the already-ready
	// ctx.Done() case and return — the listener exited before a human could
	// physically press Ctrl-C a second time, so force-quit was practically
	// unreachable. Waiting on drainComplete instead means the listener stays
	// parked on sigCh for the entire drain and only gives up once Run() is
	// actually exiting on its own.
	drainComplete := make(chan struct{})
	defer close(drainComplete)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	// restartDone is closed when Run() returns (#2259), so the SIGHUP goroutine
	// stays alive — counting signals — for the whole drain and any exec attempt.
	restartDone := make(chan struct{})
	defer close(restartDone)
	registerSighupHandler(ctx, cancel, e, restartDone)
	if e.cfg.ReadyCh != nil {
		close(e.cfg.ReadyCh)
	}

	// Handle signals in a dedicated goroutine so cancel() fires immediately
	// even while poll() is blocking on wg.Wait(). This ensures CommandContext
	// kills in-flight Claude child processes without waiting for the current
	// poll cycle to finish naturally.
	go func() {
		select {
		case sig := <-sigCh:
			fmt.Fprintf(os.Stderr, "\nReceived %v — shutting down gracefully (Ctrl-C again to force-quit)...\n", sig)
			// R1/R2 (#1393, ADR-1393): annotate in-flight contexts, register and
			// launch the durable clean-stop pause, then cancel — see
			// beginShutdownPause's doc comment for why the internal ordering is
			// load-bearing and must not be reordered inline here.
			//
			// #2259 FR-008: a SIGINT/SIGTERM during a SIGHUP drain is a stop, not a
			// restart — clear the restart intent so drainAndExit does not exec.
			e.drain.stopped.Store(true)
			e.sighupRequested.Store(false)
			e.beginShutdownPause(cancel)
		case <-ctx.Done():
			return
		}
		// Listen for a second signal during drain and force-exit.
		select {
		case <-sigCh:
			fmt.Fprintln(os.Stderr, "\nForce-quitting...")
			// Release the terminal before exiting so the shell is not left in
			// alt-screen mode.
			if fn := e.cleanupHook; fn != nil {
				fn()
			}
			os.Exit(1)
		case <-drainComplete:
		}
	}()

	// Handle TUI stop requests in a dedicated goroutine. Each stop request runs
	// handleStopRequest in its own goroutine so API calls don't block the listener.
	if e.stopCh != nil {
		go func() {
			for {
				select {
				case req, ok := <-e.stopCh:
					if !ok {
						return
					}
					go e.handleStopRequest(ctx, req)
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	// apiKeyHelper preflight (R10-R12): an unconditional security/billing
	// gate, independent of board configuration, so it runs before the
	// board-column check — a misconfigured install should see this failure
	// first rather than have it masked behind an unrelated mismatch.
	if err := e.checkAPIKeyHelper(); err != nil {
		return err
	}

	// GHES version-floor preflight (FR-7): a no-op unless a GHES host is
	// configured. Runs alongside the other unconditional startup gates,
	// before the board-column check.
	if err := e.checkGHESVersionFloor(); err != nil {
		return err
	}

	// Validate stage names against project board columns before first poll.
	if err := e.checkStageColumnAlignment(ctx); err != nil {
		return err
	}

	// Detect URL rewrites for the advisory HTTPS credential helper warning
	// below only. This read is independent of the App-auth injection decision
	// (#1860): that one is fixed at construction.
	httpsToSSH := e.checkURLRewrite()

	// HTTPS git under App auth (#1846, superseding #1756's refusal):
	// inject a credential helper so engine and worker git authenticate as
	// the installation, never via whatever helper the host has configured.
	// setUpGitHubAppAuth has already required contents:write for this
	// combination, from the same decision New() stored (#1860, ADR 1860) —
	// git config is not re-read here. Always called, so a previous exec's
	// injected helper is stripped in PAT mode or under SSH.
	if err := e.setUpAppGitCredential(ctx, e.appGitUsesHTTPS()); err != nil {
		return err
	}

	e.checkHTTPSCredentials(httpsToSSH)
	if e.cfg.Repo != "" {
		e.checkAllowAutoMerge(e.cfg.Owner, e.cfg.Repo)
	}

	// Seed all known Fabrik labels with descriptions and sensible default colors.
	// Non-fatal: a seeding failure must not prevent the engine from polling.
	// In multi-repo mode (cfg.Repo == ""), skip here; poll() seeds each discovered repo instead.
	// Unmanaged stages (e.g. Backlog) are excluded: dispatch never touches them and
	// settleNoWorkNeeded explicitly excludes them from skip-labeling, so their
	// stage:<name>:in_progress/complete/failed labels could never be applied by anything —
	// pure per-repo label-list and API-call pollution. Cleanup stages stay in;
	// stage:Done:complete is load-bearing.
	stageNames := make([]string, 0, len(e.cfg.Stages))
	for _, s := range e.cfg.Stages {
		if s.Unmanaged {
			continue
		}
		stageNames = append(stageNames, s.Name)
	}
	if e.cfg.Repo != "" {
		if e.resolveRepoAccess(e.cfg.Owner, e.cfg.Repo).CanPush {
			if err := e.client.SeedLabels(e.cfg.Owner, e.cfg.Repo, stageNames, e.lockIdentity()); err != nil {
				e.logf(0, "warn", "label seeding failed (non-fatal): %v\n", err)
			}
		}
		e.mu.Lock()
		e.seededRepos[e.cfg.Owner+"/"+e.cfg.Repo] = true
		e.mu.Unlock()
	}

	// In production wiring readClient is always *CacheImpl; the cast may return
	// (nil, false) when called from tests that use the pass-through GitHub adapter
	// directly via NewWithDeps. Code paths below that depend on cacheImpl must
	// check nil. RegisterObservers performs this identical cast internally for
	// its own cacheImpl-gated observer.
	cacheImpl, _ := e.readClient.(*boardcache.CacheImpl)

	// Register reactive observers (mayNeedWork fast-path population, TUI event
	// emission, PushUnblockObserver's dependency-unblock propagation, the
	// comment-breaker's PR-state reset, and — when cacheImpl is wired —
	// webhook-health events). See RegisterObservers's own doc comment for why
	// this is a separate exported method rather than inlined here.
	unregisterObservers := e.RegisterObservers()
	defer unregisterObservers()

	// Start the event-ingestion transports (gh webhook forward, direct, tailscale) that
	// are configured, behind one transport-neutral intake (#2351). Failures are
	// non-fatal: the engine continues in polling-only mode.
	defer e.setUpIngestion(ctx, cacheImpl)()

	// Reconcile ticker: the poll-only correctness backstop that re-syncs the cache
	// from GitHub on drift — notably fabrik-managed label state, whose divergence
	// (e.g. a store missing fabrik:awaiting-ci while GitHub has it) otherwise
	// strands an item at a gate forever. This MUST run independent of webhooks
	// (#955): webhooks are an optimization, not a requirement, so drift repair may
	// not be gated on a transport starting. e.transports is empty when no
	// transport is configured or all failed to start; reconcileLoop skips
	// health-state signaling in that case.
	//
	// TEST-ONLY (#1978): the bed's poll hold/trigger seam is built here, before
	// reconcileLoop starts, because reconcileLoop consults it. nil in production.
	if e.cfg.PollControlFile != "" {
		e.pollSeam = newPollSeam(e, e.cfg.PollControlFile)
	}
	if cacheImpl != nil {
		go e.reconcileLoop(ctx, cacheImpl, e.transports)
	}
	// #2532: restore the full re-check cadence within about one poll when webhook
	// ingestion stops being reliable. Tracked: stopped and joined on return.
	{
		hwCtx, hwCancel := context.WithCancel(ctx)
		hwDone := make(chan struct{})
		go func() {
			defer close(hwDone)
			e.runHealthWatch(hwCtx, e.healthWatchInterval())
		}()
		defer func() {
			hwCancel()
			<-hwDone
		}()
	}
	// Hourly [api-usage] line (#2664). Tracked: stopped and joined on return.
	{
		auCtx, auCancel := context.WithCancel(ctx)
		auDone := make(chan struct{})
		go func() {
			defer close(auDone)
			e.runAPIUsageReporter(auCtx)
		}()
		defer func() {
			auCancel()
			<-auDone
		}()
	}
	if e.events != nil {
		go e.runWorkerSlotsPublisher(ctx, workerSlotsSampleInterval) // #2115: display-only slot readout
		go e.runWaitingPublisher(ctx, waitingSampleInterval)         // #2238: display-only waiting rows
	}

	// Local read API (#1967): bound after the instance lock is held (so a
	// leftover socket is provably stale) and after e.transports is final, and
	// before the first poll. Closed when Run() returns, and explicitly before a
	// SIGHUP re-exec (performSighupRestart).
	// Channel events (#1968) start first so the socket's streaming methods can
	// bind to the hub, and are closed after the socket (deferred LIFO), so no
	// session is attached to a stopped hub.
	e.startChannelEvents()
	defer e.closeChannelEvents()
	e.startLocalAPI()
	// #2349: a hold restored from disk is shown like a live one.
	if until, held := e.claudeUsageLimitedUntilTime(e.now()); held {
		e.emitStructural(tui.ClaudeUsageLimitAlertEvent{UsageLimited: true, Reset: until})
	}
	defer e.closeLocalAPI()

	if e.events == nil {
		fmt.Println("\nFabrik is running. Press Ctrl+C to stop.")
		fmt.Println()
	}

	configuredInterval := time.Duration(e.cfg.PollSeconds) * time.Second
	ticker := time.NewTicker(configuredInterval)
	defer ticker.Stop()

	// doPollCycle runs PollWithBackoff (REST hard gate, poll(), idle/backoff
	// bookkeeping, PollCompletedEvent) and resets the ticker to the returned
	// effective interval. Returns the error from poll(). See
	// Engine.PollWithBackoff's own doc comment for why the backoff state
	// itself lives on Engine, not as closure locals here.
	pollCycle := func() (PollBackoffResult, error) {
		result, err := e.PollWithBackoff(ctx, configuredInterval)
		if err != nil {
			return result, err
		}
		ticker.Reset(result.NextInterval)
		return result, nil
	}
	// With the test-only poll seam (#1978) unset this is exactly pollCycle; with
	// it set, every automatic trigger (startup, ticker, wake) funnels through the
	// seam's hold gate here, so no select shape needs restructuring.
	doPollCycle := func() error {
		// Per-poll lock verification (#2097 R3). Deliberately here and not in
		// poll()/PollOnce: the sim seam skips the lock preamble (ADR-1449).
		if e.lockLost.Load() {
			return errInstanceLockLost // already reported; a racing wake must not re-report
		}
		if err := locks.Verify(); err != nil {
			msg := fmt.Sprintf("%s (%v)", lockLostMessage, err)
			fmt.Fprintf(os.Stderr, "\nFATAL: %s\n", msg)
			e.logf(0, "fatal", "%s\n", msg)
			e.lockLost.Store(true)
			cancel()
			return errInstanceLockLost
		}
		if e.pollSeam != nil {
			return e.pollSeam.ordinary(pollCycle)
		}
		_, err := pollCycle()
		return err
	}
	if e.pollSeam != nil {
		e.pollSeam.start(ctx, pollCycle)
	}

	// Startup upgrade check: no workers are in flight yet, making this the safest call site.
	// Skip if the context was already cancelled (e.g. SIGINT arrived during startup).
	if e.cfg.AutoUpgrade && ctx.Err() == nil {
		if e.upgradeCheckFn != nil {
			e.upgradeCheckFn()
		} else {
			e.checkAndUpgrade()
		}
	}

	// Run immediately on start, then on tick
	firstPollErr := doPollCycle()
	if e.lockLost.Load() {
		return e.drainAndExit(locks, restartDone)
	}
	if firstPollErr != nil && ctx.Err() == nil {
		e.logf(0, "warn", "poll error: %v\n", firstPollErr)
	}

	// One-time startup cleanup: remove stale fabrik:locked:<user> labels from items
	// that have no active Worker in the store (restart case: prior crash left labels).
	// Only runs after a successful first poll cycle so the store is populated.
	// Skipped on poll failure to avoid scanning an empty/partial store.
	if firstPollErr == nil {
		e.RunStartupCleanup()
		if e.cfg.JanitorIntervalHours > 0 {
			e.runWorktreeJanitor(ctx)
			e.runLogJanitor(ctx)
			e.runSessionJanitor(ctx)
			e.runProcessSweepJanitor(ctx)
		}
	}

	// Start background stale-worker detector. Scans for workers whose heartbeat
	// has gone stale and cleans up if the process is confirmed dead via signal 0.
	e.startWorkerDetector(ctx)

	// Start periodic janitor goroutine. On each tick: reaps orphaned worktrees for
	// closed, off-board issues, prunes .fabrik/logs/ by age and total size,
	// prunes .fabrik/sessions/ by age, and sweeps the durable descendant
	// registry for orphaned session-scoped worker descendants (#1798 R3).
	// Disabled when JanitorIntervalHours == 0.
	if e.cfg.JanitorIntervalHours > 0 {
		go func() {
			ticker := time.NewTicker(time.Duration(e.cfg.JanitorIntervalHours) * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					e.runWorktreeJanitor(ctx)
					e.runLogJanitor(ctx)
					e.runSessionJanitor(ctx)
					e.runProcessSweepJanitor(ctx)
				}
			}
		}()
	}

	// drainThenExit is the first-SIGHUP path (#2259, ADR 2259): polling has
	// stopped, so wait — with no deadline — for the in-flight workers to finish,
	// then take the ordinary drain tail (which re-execs). A second SIGHUP or a
	// SIGINT/SIGTERM cancels ctx, which ends the wait early.
	drainThenExit := func() error {
		e.awaitDrain(ctx.Done())
		return e.drainAndExit(locks, restartDone)
	}
	drainBegan := e.drain.drainBegan()

	for {
		if e.wakeCh != nil {
			select {
			case <-ctx.Done():
				return e.drainAndExit(locks, restartDone)
			case <-drainBegan:
				return drainThenExit()
			case <-ticker.C:
				if ctx.Err() != nil {
					return e.drainAndExit(locks, restartDone)
				}
				if e.drainActive() {
					return drainThenExit()
				}
				if err := doPollCycle(); err != nil {
					e.logf(0, "warn", "poll error: %v\n", err)
				}
			case <-e.wakeCh:
				if e.drainActive() {
					return drainThenExit()
				}
				// R1 (#1716): a wake arriving while GraphQL or REST rate-limit
				// backoff is active must not trigger an immediate poll — that
				// was the wake-path bypass that turned a throttle into a
				// self-sustaining outage. Drop the wake; the ticker (already
				// reset to the correct backed-off interval by the last
				// PollWithBackoff call) is what eventually re-polls. See
				// wakeBlockedByRateLimitBackoff's doc comment for why the
				// legitimate rate-limit-recovery self-wake is unaffected by
				// this gate. Deliberately does NOT drain ticker.C here (unlike
				// the non-blocked case below) — an already-pending tick must
				// still fire on the next loop iteration rather than being
				// silently discarded along with the dropped wake.
				if e.wakeBlockedByRateLimitBackoff() {
					e.noteWakeReceived(true)
					e.logfThrottled("wake-dropped-rate-limit-backoff", 0, "poll",
						"wake requested — dropped, rate-limit backoff active\n")
					continue
				}
				select {
				case <-ticker.C:
				default:
				}
				wakeReasons := e.noteWakeReceived(false)
				actionsBefore := e.actionSeq.Load()
				e.logf(0, "poll", "wake requested — polling immediately\n")
				if err := doPollCycle(); err != nil {
					e.logf(0, "warn", "poll error: %v\n", err)
				}
				e.noteWakePollOutcome(wakeReasons, e.actionSeq.Load() != actionsBefore)
			}
		} else {
			select {
			case <-ctx.Done():
				return e.drainAndExit(locks, restartDone)
			case <-drainBegan:
				return drainThenExit()
			case <-ticker.C:
				if ctx.Err() != nil {
					return e.drainAndExit(locks, restartDone)
				}
				if e.drainActive() {
					return drainThenExit()
				}
				if err := doPollCycle(); err != nil {
					e.logf(0, "warn", "poll error: %v\n", err)
				}
			}
		}
	}
}

// cleanupLockedIssues removes fabrik:locked labels for any issues that were locked
// at shutdown time but never released (e.g., because the worker was killed mid-run).
func (e *Engine) cleanupLockedIssues() {
	snaps := e.store.All()
	lockLabel := e.lockLabel()

	var locked []itemstate.Snapshot
	for _, snap := range snaps {
		if lock := snap.Lock(); lock != nil && lock.HeldByThis {
			locked = append(locked, snap)
		}
	}

	if len(locked) == 0 {
		return
	}
	e.logf(0, "shutdown", "removing lock labels from %d issue(s)\n", len(locked))
	for _, snap := range locked {
		owner, repo := parseOwnerRepo(snap.Repo())
		num := snap.Number()
		// Skip the removal only when the engine itself recorded removing the lock
		// label and the cache confirms it is gone (#2159): that call would 404.
		// A cached label set that merely lacks the label is not proof — the board
		// query truncates labels and a deep-fetch write-back can drop one — so
		// without the engine's own record the removal is still attempted, and a
		// 404 below is success.
		if _, removed := snap.State().EngineWriteAt[itemstate.EngineWriteLabelKey(lockLabel)]; removed && !hasLabel(snap.Labels(), lockLabel) {
			e.logf(num, "shutdown", "lock label already removed by the engine, nothing to remove\n")
			e.store.Apply(itemstate.LocalLockReleased{Repo: snap.Repo(), Number: num})
			continue
		}
		if err := e.client.RemoveLabelFromIssue(owner, repo, num, lockLabel); err != nil {
			if errors.Is(err, gh.ErrNotFound) {
				// Already removed on GitHub: success, like applyLabelRemove.
				e.logf(num, "shutdown", "lock label already absent on GitHub\n")
				if c := e.localWriter(); c != nil {
					c.ApplyLabelRemoved(boardcache.ItemKey(owner+"/"+repo, num), lockLabel)
				}
			} else {
				e.logf(num, "warn", "could not remove lock label during shutdown: %v\n", err)
			}
		} else {
			e.logf(num, "shutdown", "removed lock label\n")
			if c := e.localWriter(); c != nil {
				c.ApplyLabelRemoved(boardcache.ItemKey(owner+"/"+repo, num), lockLabel)
			}
		}
		e.store.Apply(itemstate.LocalLockReleased{Repo: snap.Repo(), Number: num})
	}
}

// cleanupClosedIssueLocks removes fabrik:locked:<user> labels from any closed
// issues on the board. This handles stale locks left by prior Fabrik runs where
// an issue was closed while a stage was in-flight. It runs every poll cycle so
// the board stays clean without requiring a manual intervention or restart.
func (e *Engine) cleanupClosedIssueLocks(board *gh.ProjectBoard) {
	lockLabel := e.lockLabel()
	for _, item := range board.Items {
		if !item.IsClosed {
			continue
		}
		if !hasLabel(item.Labels, lockLabel) {
			continue
		}
		owner, repo, num := parseIssueKey(issueKey(item, e.defaultRepo()), e.cfg.Owner, e.cfg.Repo)
		if err := e.client.RemoveLabelFromIssue(owner, repo, num, lockLabel); err != nil {
			if !errors.Is(err, gh.ErrNotFound) {
				e.logf(num, "warn", "could not remove lock label from closed issue: %v\n", err)
			}
		} else {
			e.logf(num, "poll", "removed stale lock label from closed issue\n")
			if c := e.localWriter(); c != nil {
				c.ApplyLabelRemoved(boardcache.ItemKey(owner+"/"+repo, item.Number), lockLabel)
			}
		}
	}
}

// transientLifecycleLabels are the labels that must be swept from closed issues.
// They are all applied transiently during pipeline execution and have no meaning
// once an issue is closed; leaving them behind causes confusion and may trigger
// unintended catch-up-loop evaluations on reopened issues.
var transientLifecycleLabels = append([]string{
	"fabrik:awaiting-review",
	"fabrik:awaiting-ci",
	"fabrik:auto-merge-enabled",
	"fabrik:awaiting-input",
	"fabrik:rebase-needed",
	"fabrik:bot-reprompted",
	"fabrik:revalidate",
	"fabrik:claude-limit",
	"fabrik:clear-claude-limit",
	"fabrik:api-key-helper-detected",
	"fabrik:skill-unresolved",
	"fabrik:tools-denied",
	"fabrik:toolchain-stale",
	"fabrik:validate-rerun",
}, pauseCauseLabels()...) // a cause label never outlives its pause (#2487)

// gateSettleOwnedTransientLabels are the subset of transientLifecycleLabels
// that settleClosedValidateAdvance / runValidatePRTerminalAdvance clear
// themselves, atomically, as part of a real merge/pause transition (ADR-1387,
// R6). For a closed item resolved to the Validate stage specifically,
// cleanupClosedIssueTransientLabels must not strip these out from under the
// settle-owner before it gets a chance to observe them: doing so was the
// second half of the mechanism behind the pre-ADR-1387 unbounded post-close
// dispatch loop — the generic sweep removed fabrik:awaiting-ci (the label
// suppressing re-dispatch) without ever supplying the stage:Validate:complete
// it was deferring, leaving the item with neither. fabrik:auto-merge-enabled
// is deliberately NOT included: attemptMergeOnValidate's auto-merge/enqueue/
// direct-merge branches only ever apply it once stage:Validate:complete
// already exists, so it never participates in the stranding mechanism and
// excluding it here would be a no-op, not a fix.
var gateSettleOwnedTransientLabels = map[string]struct{}{
	"fabrik:awaiting-ci":     {},
	"fabrik:awaiting-review": {},
	"fabrik:rebase-needed":   {},
}

// cleanupClosedIssueTransientLabels removes transient lifecycle labels from any
// closed issues on the board. It runs every poll cycle as a defensive sweep so
// issues do not carry stale operational labels into terminal state (#617).
//
// For a closed item resolved specifically to the Validate stage — not
// stageIsGateChecked generally, which also matches any other stage configured
// with wait_for_reviews: true (e.g. the default Review stage): the settle-
// owner pair (runValidatePRTerminalAdvance / settleClosedValidateAdvance)
// only ever processes stage.Name == "Validate" (a pre-existing, deliberately
// unchanged inconsistency — see ADR-1387), so excluding a label at any other
// gate-checked stage would strand it with no owner left to clear it — the
// labels in gateSettleOwnedTransientLabels are skipped (R6, ADR-1387). They
// are owned by that settle-owner pair, which clears them itself as part of a
// real transition; this sweep racing ahead of that transition previously
// stranded the item with neither the gate label nor the completion label it
// was deferring.
func (e *Engine) cleanupClosedIssueTransientLabels(board *gh.ProjectBoard) {
	for _, item := range board.Items {
		if !item.IsClosed {
			continue
		}
		stage := stages.FindStage(e.cfg.Stages, item.Status)
		atValidateStage := stage != nil && stage.Name == "Validate"
		// A closed item at a gate-checked stage other than Validate (e.g. the
		// shipped default Review stage, wait_for_reviews: true — see
		// stages/examples/review.yaml) has its gate label swept unconditionally
		// below, same as any non-Validate stage. This is safe: settleClosedItemsToDone
		// (engine/closed_item_advance_settle.go) owns every closed item except
		// Validate, unconditionally of label state, so sweeping the gate label
		// here does not strand the item — it advances to Done regardless (ADR-1387
		// follow-up, caught in review on PR #1388; a first version of this fix
		// excluded stageIsGateChecked(stage) generally instead of stage.Name ==
		// "Validate" specifically, which left exactly this case with no owner).
		labelSet := make(map[string]struct{}, len(item.Labels))
		for _, l := range item.Labels {
			labelSet[l] = struct{}{}
		}
		owner, repo, num := parseIssueKey(issueKey(item, e.defaultRepo()), e.cfg.Owner, e.cfg.Repo)
		repoKey := owner + "/" + repo // use computed repo for cache key; item.Repo may be empty in fallback paths
		for _, label := range transientLifecycleLabels {
			if _, has := labelSet[label]; !has {
				continue
			}
			if atValidateStage {
				if _, owned := gateSettleOwnedTransientLabels[label]; owned {
					continue
				}
			}
			if err := e.client.RemoveLabelFromIssue(owner, repo, num, label); err != nil {
				if errors.Is(err, gh.ErrNotFound) {
					// Label already absent on GitHub — desired state achieved; sync cache.
					if c := e.localWriter(); c != nil {
						c.ApplyLabelRemoved(boardcache.ItemKey(repoKey, num), label)
					}
					// #1314: this sweep bypasses syncLabelRemoval (it does its own
					// narrower cache write-through above), so it must also clear the
					// record-at-write cache directly — otherwise a stale entry survives
					// a reopen and could suppress recordLabelAppliedAtNow's next
					// genuine re-application.
					e.clearLabelAppliedAtNow(item, label)
				} else {
					e.logf(num, "warn", "could not remove transient label %q from closed issue: %v\n", label, err)
				}
			} else {
				e.logf(num, "poll", "removed transient label %q from closed issue\n", label)
				if c := e.localWriter(); c != nil {
					c.ApplyLabelRemoved(boardcache.ItemKey(repoKey, num), label)
				}
				e.clearLabelAppliedAtNow(item, label)
			}
		}
	}
}

type pollResult struct {
	Active     bool
	ItemCount  int
	Dispatched int
	SeenRepos  map[string]bool // all repos observed on the board in this poll
}

// RegisterObservers subscribes the engine's steady-state reactive observers
// on e.store (and, when the read client is a *boardcache.CacheImpl, on it as
// well) and returns a function that unsubscribes all of them. It is a
// verbatim extraction of the registration block Run() has always executed
// immediately before starting its poll loop — same observers, same
// construction, same order; Run() itself now calls this method instead of
// inlining the block.
//
// This is a test seam (ADR-1592, mirroring PollOnce/ADR-1449): PollOnce
// drives poll() directly and never runs any part of Run()'s preamble, so
// without a way to call this separately, every observer registered here —
// including PushUnblockObserver, the sole delivery mechanism for gap 1's
// dependency-unblock propagation (#1592) — is unreachable from tests/sim,
// exactly the same shape of gap PollWithBackoff/RunStartupCleanup close for
// backoff.go/worker_liveness.go. tests/sim's NewEnv and RestartEnv call this
// once, immediately after constructing the Engine, mirroring where Run()
// calls it in production.
//
// Registering twice on the same Engine (e.g. a test that both calls this
// directly AND later calls Run()) subscribes every observer twice, which is
// never done in production and not a scenario this method guards against —
// callers that also invoke Run() must not call this method themselves; Run()
// already calls it internally.
func (e *Engine) RegisterObservers() (unregister func()) {
	// In production wiring readClient is always *CacheImpl; the cast may return
	// (nil, false) when called from tests that use the pass-through GitHub adapter
	// directly via NewWithDeps. Code paths that depend on cacheImpl must check nil.
	cacheImpl, _ := e.readClient.(*boardcache.CacheImpl)

	var unsubs []func()

	// wakeChObserver fires on board-state changes. After store unification, the
	// shared store receives both engine-side mutations (LockChanged) and webhook/
	// reconcile-side mutations (Status/Labels/Comments/LinkedPR). Register once
	// on the shared store — no cacheImpl registration needed or allowed.
	if e.wakeCh != nil {
		wakeObs := newWakeChObserverWithPolicy(e.wakeCh, e.wakePolicy())
		unsubs = append(unsubs, e.store.Subscribe(wakeObs))
	}

	// actionSeq counts the engine's own actions so a wake-started poll that did
	// none is counted as idle (#2674). Registered whether or not a wake channel
	// exists: it reads Changes only.
	unsubs = append(unsubs, e.store.Subscribe(newActionSeqObserver(&e.actionSeq)))

	// mayNeedWorkObserver populates e.mayNeedWork when items change. Register
	// once on the shared store; all mutation types flow through it post-unification.
	mwnObs := newMayNeedWorkObserver(&e.mayNeedWorkMu, &e.mayNeedWork)
	unsubs = append(unsubs, e.store.Subscribe(mwnObs))

	// InvocationObserver fires on InvocationRecorded mutations (engine-side).
	invObs := &InvocationObserver{Stages: e.cfg.Stages, Emit: e.emitStructural}
	unsubs = append(unsubs, e.store.Subscribe(invObs))

	// StageChangeObserver fires on StatusChanged mutations. After store unification
	// it registers on the shared store (not cacheImpl) so it sees all status changes.
	stageObs := &StageChangeObserver{Emit: e.emitStructural}
	unsubs = append(unsubs, e.store.Subscribe(stageObs))

	// PushUnblockObserver fires on StateChanged (issue close) and removes
	// fabrik:blocked from dependents whose all blockers are now resolved.
	// StateChanged is not in wakeChFlags so this registration has no effect on
	// poll-wake behaviour. Registered on e.store only (post store-unification).
	pushUnblockObs := &PushUnblockObserver{
		Store:  e.store,
		Remove: func(owner, repo string, n int) { e.removeBlockedIfResolved(owner, repo, n) },
		Logf:   func(format string, args ...any) { e.logf(0, "push-unblock", format, args...) },
	}
	unsubs = append(unsubs, e.store.Subscribe(pushUnblockObs))

	// DependentRefreshObserver re-evaluates every open dependent that lists a
	// closing blocker (#1995): closing a blocker sends no issue_dependencies
	// delivery, and PushUnblockObserver only handles already-labelled items.
	unsubs = append(unsubs, e.store.Subscribe(&DependentRefreshObserver{Store: e.store}))

	// CommentBreakerObserver resets the comment-processing circuit breaker on
	// linked-PR state changes (#1089).
	cbObs := &CommentBreakerObserver{Store: e.store}
	unsubs = append(unsubs, e.store.Subscribe(cbObs))

	if cacheImpl != nil {
		// WebhookHealthObserver fires tui.WebhookStatusEvent on pause/resume transitions.
		// SubscribePause is a CacheImpl-level signal (stream health), not a Store mutation.
		unsubs = append(unsubs, cacheImpl.SubscribePause(func(paused bool) {
			state := "healthy"
			if paused {
				state = "unhealthy"
			}
			e.emitStructural(tui.WebhookStatusEvent{State: state})
		}))
	}

	return func() {
		for _, unsub := range unsubs {
			unsub()
		}
	}
}

// PollBackoffResult carries PollWithBackoff's computed next-poll interval —
// the one piece of state a caller needs to act on (resetting its own
// ticker). See PollWithBackoff's own doc comment.
type PollBackoffResult struct {
	// NextInterval is the interval the caller should use for its next poll
	// cycle — computed from idle backoff, GraphQL rate-limit hysteresis, and
	// (for the REST hard-gate short-circuit) time until the REST budget
	// resets. Zero when PollWithBackoff returns a non-nil error: mirrors
	// Run()'s original behavior of leaving the ticker on its prior schedule
	// when poll() itself fails, rather than resetting to some fallback value.
	NextInterval time.Duration
	// Ran reports that poll() actually executed to completion — false for a
	// floor-blocked or REST-gated call, which returns only a NextInterval. Used
	// by the test-only poll seam (#1978) so a triggered poll that ran nothing is
	// never reported as a completed one.
	Ran bool
}

// PollWithBackoff is a verbatim extraction of what Run()'s doPollCycle
// closure has always done around a single poll() call: the REST/core
// rate-limit hard gate (skip the whole work phase, including poll(), until
// GitHub's hourly reset), idle-timer bookkeeping, GraphQL rate-limit
// hysteresis (two-threshold: activate below 20%, clear above 50%), and the
// resulting effective next-poll interval. Run() itself now calls this
// instead of inlining the block — same statements, same order, same log
// lines and TUI events, just under a name an external caller can reach. The
// one unavoidable reordering: emitStructural(PollCompletedEvent) now happens
// inside this method, before the caller can reset its own ticker from the
// returned interval (previously the ticker reset came first) — the two have
// no ordering dependency on each other, so this is not a behavior change.
//
// This is a test seam (ADR-1592, mirroring PollOnce/ADR-1449 and
// RegisterObservers above): PollOnce drives poll() directly and reaches none
// of this — backoff.go's five pure functions (shouldPauseForRESTRateLimit,
// idleBackoffMultiplier, nextRateLimitLow, isRateLimitNearZero,
// computeEffectiveInterval) have no call site outside Run()'s own closure,
// so without this seam gap 2 (#1592) — GraphQL rate-limit backoff across
// successive polls — is 100% unreachable from tests/sim, the same shape of
// gap RegisterObservers closes for the reactive-observer registration block.
//
// The five pieces of state doPollCycle's closure locals held
// (prevMultiplier, rateLimitLow, rateLimitRatio, lastRemainingCount,
// restRateLimitPaused) are now Engine fields (backoffPrevMultiplier,
// backoffRateLimitLow, backoffRateLimitRatio, backoffLastRemaining,
// backoffRestPaused) so state persists correctly across a scenario's
// successive PollWithBackoff calls, mirroring the existing idleStart field's
// precedent. Unlike idleStart's zero-value (a genuine "not idle" sentinel),
// backoffPrevMultiplier and backoffRateLimitRatio have non-zero starting
// values (1 and 1.0 respectively) that both New() and NewWithDeps() set
// explicitly.
//
// configuredInterval is the base poll interval (cfg.PollSeconds as a
// Duration, in Run(); a scenario may pass whatever it wants to test
// against). Deliberately does NOT reset any ticker itself — Run() owns its
// own ticker and resets it from the returned NextInterval; a test driving
// this repeatedly has no ticker to reset in the first place.
func (e *Engine) PollWithBackoff(ctx context.Context, configuredInterval time.Duration) (PollBackoffResult, error) {
	// A SIGHUP drain (#2259) stops polling: nothing new may start, and this also
	// covers the test-only poll seam's triggered poll.
	if e.isDraining() {
		return PollBackoffResult{NextInterval: configuredInterval}, nil
	}
	// R3 (#1716) minimum-poll-interval floor: defense-in-depth against any
	// wake source — present or future — driving unbounded immediate polls,
	// independent of R1's wake-path gate above (which this method has no way
	// to know was even bypassed, by design — see minPollInterval's doc
	// comment). Placed before the REST gate below so a floor-blocked call
	// spends nothing: no RateLimitStats() call, no e.poll(). Uses e.now(),
	// not time.Now(), to stay controllable from tests/sim's injected Clock.
	if !e.lastPollAttemptAt.IsZero() {
		if elapsed := e.now().Sub(e.lastPollAttemptAt); elapsed < minPollInterval {
			// logfThrottledByInterval, not logfThrottled: elapsed differs on
			// nearly every floor-blocked call, which would defeat a
			// message-equality throttle entirely during a tight burst (#1716
			// review finding).
			e.logfThrottledByInterval("poll-floor-blocked", 0, "poll",
				"poll attempt within %v of the last one — floor-blocked (min interval %v)\n", elapsed, minPollInterval)
			return PollBackoffResult{NextInterval: minPollInterval - elapsed}, nil
		}
	}
	e.lastPollAttemptAt = e.now()
	e.health.notePollAttempt(e.lastPollAttemptAt)

	// REST/core rate-limit hard gate. The GraphQL-driven interval backoff below
	// conserves the GraphQL budget (spent by the poll read) but does nothing for
	// the REST/core budget, which is spent by per-item mutations (reactions,
	// labels, comments, merges) and janitor fetches. When REST is exhausted,
	// skip the ENTIRE work phase — fetch, dispatch, and mutations — until
	// GitHub's hourly reset, rather than hammering 403s in a retry storm.
	// restStats are refreshed from the headers of every REST response (including
	// 403s), so Reset is authoritative even once the budget is at zero.
	//
	// Both time references below use e.now(), not time.Now() directly (a
	// change from this block's pre-#1592 shape, when it lived inline in
	// Run()'s doPollCycle closure): byte-identical to the prior behavior in
	// production (e.now() falls back to time.Now() whenever no Clock is
	// injected — see engine/clock.go), and required for this method to be
	// meaningfully testable at all — restStats.Reset is computed relative to
	// whatever clock the read client uses (tests/sim/simgh's RateLimitStats
	// reads the injected Clock), so comparing it against real time.Now()
	// from tests/sim's default 2026-01-01 clock start would report the
	// budget as permanently already-reset. Widens e.now()'s existing
	// CooldownAt-scoped contract (engine/clock.go) to this call site; see
	// ADR-1592.
	restStats, _ := e.client.RateLimitStats()
	if shouldPauseForRESTRateLimit(restStats.Remaining, restStats.Limit, restStats.Reset, e.now()) {
		if !e.backoffRestPaused {
			e.logf(0, "warn", "REST rate limit exhausted (%d/%d remaining) — pausing all work until reset at %s\n",
				restStats.Remaining, restStats.Limit, restStats.Reset.Format(time.RFC3339))
			e.emitStructural(tui.RateLimitAlertEvent{Bucket: tui.RateLimitBucketREST, Exhausted: true, Reset: restStats.Reset})
			e.backoffRestPaused = true
		}
		// Refreshed on every attempt (not only on a transition), so the as-of
		// time means "last refreshed by a poll" (#2124).
		e.health.setRestPaused(true, e.now())
		restWait := restStats.Reset.Sub(e.now()) + rateLimitResetBuffer
		e.health.setNextPollDue(e.now().Add(restWait), backoffReasonREST)
		e.health.setPollPeriod(restWait, backoffReasonREST)
		return PollBackoffResult{NextInterval: restWait}, nil
	}
	if e.backoffRestPaused {
		e.logf(0, "info", "REST rate limit reset (%d/%d remaining) — resuming work\n",
			restStats.Remaining, restStats.Limit)
		e.emitStructural(tui.RateLimitAlertEvent{Bucket: tui.RateLimitBucketREST, Exhausted: false})
		e.backoffRestPaused = false
	}
	e.health.setRestPaused(false, e.now())

	result, err := e.poll(ctx)
	if err != nil {
		return PollBackoffResult{}, err
	}
	e.health.notePollSuccess(e.now())
	e.boardPopulated.Store(true)

	// Update idle timer.
	if result.Active {
		if !e.idleStart.IsZero() {
			e.logf(0, "poll", "activity detected — idle backoff reset\n")
		}
		e.idleStart = time.Time{}
	} else if e.idleStart.IsZero() {
		e.idleStart = time.Now()
	}

	// Update rate-limit state using two-threshold hysteresis:
	// activate when ratio drops below 20%; clear only when ratio rises above 50%.
	// Activity detection does NOT reset rate-limit backoff — it is a separate concern.
	_, graphqlStats := e.client.RateLimitStats()
	if graphqlStats.Limit > 0 {
		ratio := float64(graphqlStats.Remaining) / float64(graphqlStats.Limit)
		newRateLimitLow := nextRateLimitLow(e.backoffRateLimitLow, ratio)
		if newRateLimitLow && !e.backoffRateLimitLow {
			e.logf(0, "warn", "GraphQL rate limit low (%.0f%% remaining) — activating rate-limit backoff\n", ratio*100)
		} else if !newRateLimitLow && e.backoffRateLimitLow {
			if isRateLimitNearZero(e.backoffLastRemaining, graphqlStats.Limit) {
				e.logf(0, "info", "GraphQL rate limit recovered (%d/%d remaining) — triggering immediate probe\n", graphqlStats.Remaining, graphqlStats.Limit)
				e.requestWake(wakeReasonGraphQLRecover)
			} else {
				e.logf(0, "poll", "GraphQL rate limit recovered (%.0f%% remaining)\n", ratio*100)
			}
			e.emitStructural(tui.RateLimitAlertEvent{Bucket: tui.RateLimitBucketGraphQL, Exhausted: false})
		}
		e.backoffRateLimitLow = newRateLimitLow
		if e.backoffRateLimitLow {
			e.backoffRateLimitRatio = ratio
		} else {
			e.backoffRateLimitRatio = 1.0
		}
		e.backoffLastRemaining = graphqlStats.Remaining
		e.health.setGraphQLBackoff(e.backoffRateLimitLow, e.backoffRateLimitRatio, graphqlStats.Remaining, e.now())
	}

	// Compute and apply effective interval.
	var idleDuration time.Duration
	if !e.idleStart.IsZero() {
		idleDuration = time.Since(e.idleStart)
	}
	webhookHealthy := e.transports.Healthy()
	if e.transports.Disabled() {
		e.logf(0, "webhook", "poll-only mode active — webhook subscription disabled; restart Fabrik to retry\n")
	}
	effectiveInterval := computeEffectiveInterval(configuredInterval, idleDuration, e.backoffRateLimitRatio, webhookHealthy)
	// FR-003 (#2232): idle backoff must not hold the poll past a retry the engine
	// itself scheduled. Skipped under GraphQL rate-limit backoff so the cap can
	// never spend a depleted budget.
	if !e.backoffRateLimitLow && !intervalCapDisabled.Load() {
		now := e.now()
		if capped := capIntervalToDue(effectiveInterval, e.earliestShortCooldown(now), now, minDueWakeInterval); capped < effectiveInterval {
			e.logf(0, "poll", "next poll capped to %v: engine-scheduled retry due\n", capped)
			effectiveInterval = capped
		}
		// #2528: the periodic re-evaluation (and every other long cooldown) is the
		// backstop for missed admissions, so an idle backoff must not push it out
		// either. Capped at due + one configured interval so dues stamped by
		// different polls coalesce into one poll instead of one each.
		// #2532: a deadline timer (review wait, CI backstop, ...) wakes the poll
		// at its exact due, not at the next generic re-admission.
		if !e.timerWakeOff.Load() {
			if due := e.earliestTimerDeadline(now); !due.IsZero() {
				if capped := capIntervalToDue(effectiveInterval, due, now, minDueWakeInterval); capped < effectiveInterval {
					e.logf(0, "poll", "next poll capped to %v: deadline timer due\n", capped)
					effectiveInterval = capped
				}
			}
		}
		if !e.longCooldownCapOff.Load() {
			if due := e.earliestLongCooldown(now); !due.IsZero() {
				if capped := capIntervalToDue(effectiveInterval, due.Add(configuredInterval), now, minDueWakeInterval); capped < effectiveInterval {
					e.logf(0, "poll", "next poll capped to %v: admission cooldown due\n", capped)
					effectiveInterval = capped
				}
			}
		}
	}

	// Forge-unreachable hold (#2393): do not stretch the idle interval while held,
	// so recovery is noticed within about one poll.
	if !e.backoffRateLimitLow && effectiveInterval > configuredInterval && e.forgeHeld() {
		e.logf(0, "poll", "next poll capped to %v: GitHub unreachable, probing for recovery\n", configuredInterval)
		effectiveInterval = configuredInterval
	}

	// Open merge-train trial (#2542, ADR 2542): the verdict is read only when a poll
	// runs, so do not stretch the idle interval (nor let a cooldown cap's
	// due + one interval stretch it) past one configured interval while any run waits
	// on trial CI. Applied last; it only ever shortens. Activity accounting is untouched.
	if !e.backoffRateLimitLow && effectiveInterval > configuredInterval && !e.openTrialCapOff.Load() && e.openTrialPresent() {
		e.logf(0, "poll", "next poll capped to %v: merge-train trial open, awaiting CI\n", configuredInterval)
		effectiveInterval = configuredInterval
	}

	// Notify webhook manager of any new repos discovered during this poll.
	if result.SeenRepos != nil {
		e.transports.UpdateRepos(result.SeenRepos)
	}

	// Log backoff level transitions.
	mult := idleBackoffMultiplier(idleDuration)
	if mult != e.backoffPrevMultiplier && !e.idleStart.IsZero() {
		if mult == 0 {
			e.logf(0, "poll", "idle backoff: max (%v)\n", effectiveInterval)
		} else if mult > 1 {
			e.logf(0, "poll", "idle backoff: %dx (%v)\n", mult, effectiveInterval)
		}
		e.backoffPrevMultiplier = mult
	}
	if result.Active {
		e.backoffPrevMultiplier = 1
	}

	e.emitStructural(tui.PollCompletedEvent{
		ItemCount:         result.ItemCount,
		Dispatched:        result.Dispatched,
		GraphQLStats:      tui.RateLimitStats{Limit: graphqlStats.Limit, Remaining: graphqlStats.Remaining, Reset: graphqlStats.Reset},
		EffectiveInterval: effectiveInterval,
	})
	// Publish the engine's own next-poll-due time (#2124): the overdue verdict
	// measures "no poll started" from it, so deliberate back-off is not a stall.
	backoffReason := ""
	switch {
	case e.backoffRateLimitLow:
		backoffReason = backoffReasonGraphQL
	case effectiveInterval > configuredInterval:
		backoffReason = backoffReasonIdle
	}
	e.health.setNextPollDue(e.now().Add(effectiveInterval), backoffReason)
	e.health.setPollPeriod(effectiveInterval, backoffReason)
	return PollBackoffResult{NextInterval: effectiveInterval, Ran: true}, nil
}

// PollOnce runs exactly one poll cycle and reports only whether it errored —
// pollResult stays internal, so this seam cannot be used to reach into engine
// internals beyond triggering a cycle. It is a thin, deliberately bare
// delegation to the unexported poll, added as a test seam (ADR-1449) so an
// external package (tests/sim) can drive the engine deterministically —
// looping Engine.Run() against a tiny PollSeconds and cancelling after a
// while would reintroduce exactly the wall-clock nondeterminism a
// poll-advancement-driven test harness exists to eliminate.
//
// PollOnce deliberately does NOT replicate any part of Run()'s preamble
// (the exclusive .fabrik/fabrik.lock flock, opening .fabrik/fabrik.log and
// assigning the package-level pollLogFile global, or the startup stage-drift
// warnings). poll() itself depends on none of that setup, and reproducing it
// here would be actively wrong for a test harness: the flock is cross-process
// mutual exclusion that would make concurrently-run scenarios contend with or
// deadlock each other; pollLogFile is a package-level global that is unsafe
// to assign from parallel scenarios; the drift warnings are one-time startup
// diagnostics with no bearing on a single poll cycle. Do not "restore" any of
// this later as a fix for some unrelated symptom — it was omitted on purpose.
func (e *Engine) PollOnce(ctx context.Context) error {
	e.health.notePollAttempt(e.now())
	_, err := e.poll(ctx)
	if err == nil {
		e.health.notePollSuccess(e.now())
		e.boardPopulated.Store(true)
	}
	return err
}

// HasInFlightWorker reports whether any engine-dispatched worker — per-item
// (registered via WorkerEntered before its goroutine starts, cleared via a
// deferred WorkerExited when it returns) or merge-train repo-scoped (see
// mergeTrainInFlight/e.store.ExitRepoWorker) — is currently running. It is
// the same liveness signal the idle-upgrade check below (dispatched == 0
// branch) and the shutdown-pause path (shutdown.go's inFlightSnapshot) treat
// as authoritative for "is the engine actually quiescent right now."
//
// Test seam (ADR-1449 pattern), added for tests/sim's RunPoll (#1450 follow-
// up, PR #1538/CI run 31459112834): a poll cycle that dispatches a worker
// returns from PollOnce immediately, leaving the goroutine running in the
// background exactly as production does — RunPoll previously papered over
// that gap with a small *fixed* real sleep (workerYield, 100ms) just to give
// the goroutine some wall-clock time to progress, then relied on
// AdvanceUntil's poll-count bound to eventually observe completion across
// several such cycles. Under CPU contention a fixed sleep is not a reliable
// proxy for "the worker made progress" — a starved goroutine can need many
// more polls than expected to reach the same state, and a poll-count bound
// has no way to know that, so it can expire before the worker ever finishes.
// HasInFlightWorker lets RunPoll wait for the dispatched worker's *actual*
// completion instead of a guessed duration, restoring the poll-count bound's
// meaning regardless of runner load.
func (e *Engine) HasInFlightWorker() bool {
	return e.store.HasInFlightWorker()
}

// poll runs one poll cycle and records its lifecycle in the health mirror
// (#2124): start, the step it is in, and — in a defer, so an error or early
// return cannot leave in_progress stuck — completion. Both PollWithBackoff
// (production) and PollOnce (the sim seam) come through here.
func (e *Engine) poll(ctx context.Context) (pollResult, error) {
	start := e.now()
	e.notePoll() // polls per hour, for requests per poll (#2664)
	e.health.beginPoll(start, e.pollVerdictFor(e.health.snapshot(), start))
	defer func() {
		end := e.now()
		v := e.pollVerdictFor(e.health.snapshot(), end)
		// An errored poll leaves the Run() ticker at its previous period, so the
		// next poll is due after that period (a deliberate back-off included),
		// not after the configured interval.
		next := e.pollInterval()
		if p := e.health.pollPeriodSnapshot(); p > next {
			next = p
		}
		e.health.endPoll(end, v, end.Add(next))
	}()
	return e.pollCycle(ctx)
}

func (e *Engine) pollCycle(ctx context.Context) (pollResult, error) {
	ctx = e.pollStepCtx(ctx, "polling: refreshing the board cache")
	e.emitStructural(tui.PollStartedEvent{Owner: e.cfg.Owner, Repo: e.cfg.Repo, Project: e.cfg.ProjectNum})
	if c := e.cache(); c != nil && c.IsBootstrapped() && !c.IsPaused() {
		e.logf(0, "poll", "reading project board from cache: %s\n", projectRef(e.cfg.Owner, e.cfg.Repo, e.cfg.ProjectNum))
	} else {
		e.logf(0, "poll", "fetching project board from GitHub: %s\n", projectRef(e.cfg.Owner, e.cfg.Repo, e.cfg.ProjectNum))
	}

	ctx = e.pollStepCtx(ctx, "layer 2 status sweep")
	// Layer 2 gate: check project.updatedAt before the board read so the cache
	// holds fresh Status values when poll() processes items this cycle.
	// Only active when the in-memory cache is bootstrapped (cacheImpl != nil and
	// ProjectID is known); skipped on the very first cycle when cache is unset.
	if c := e.cache(); c != nil && c.ProjectID() != "" {
		projectID := c.ProjectID()
		updatedAt, gateErr := e.scopedClient(ctx).FetchProjectUpdatedAt(projectID)
		if gateErr != nil {
			e.logf(0, "cache", "layer2 gate: FetchProjectUpdatedAt failed: %v; running batch as fallback\n", gateErr)
		}
		if gateErr != nil || updatedAt.After(e.lastProjectUpdatedAt) {
			sweepStart := time.Now()
			updates, err := e.scopedClient(ctx).FetchProjectItemStatusBatch(projectID)
			if err != nil {
				e.logf(0, "cache", "layer2 status sweep failed: %v\n", err)
			} else {
				c.ApplyStatusBatchAt(updates, sweepStart)
				if gateErr == nil {
					e.lastProjectUpdatedAt = updatedAt
				}
			}
		}
	}

	// Per-poll cache refresh: for a bootstrapped cache use the cheap probe query
	// (no labels, closedByPullRequestsReferences(first:1)) to detect which items
	// changed since the last deep-fetch, and fire FetchItemDetails only for those
	// items. This replaces the previous FetchProjectBoard + Reconcile path and
	// reduces GraphQL cost ~5-10x on idle boards.
	//
	// Virgin caches use ProbeProjectBoard + BootstrapFromProbe (~250 nodes) instead
	// of FetchProjectBoard + Bootstrap (~2350 nodes on a 47-item board). The probe
	// result carries LinkedPRNumber so the subsequent probe cycle does not see
	// spurious linkage-drift. Closed cleanup-stage items are seeded terminal so
	// they are never deep-fetched.
	//
	// Paused caches are skipped; FetchProjectBoard below falls through to GitHub
	// directly for paused caches.
	//
	// Important caveat: project Status changes do NOT flow over webhooks for
	// repo-level projects (and only sometimes for org-level projects with the
	// right permissions). The Layer 2 status sweep above must continue running
	// regardless of webhook state — it is the only delivery path for Status.
	if c := e.cache(); c != nil {
		e.refreshCacheForPoll(c)
	}

	ctx = e.pollStepCtx(ctx, "fetching the project board")
	board, err := e.scopedReader(ctx).FetchProjectBoard(e.cfg.Owner, e.cfg.Repo, e.cfg.ProjectNum, e.cfg.OwnerType)
	if err != nil {
		pollStatusClear()
		return pollResult{}, err
	}

	// Fetch status field metadata (for mutations) on first poll
	e.mu.Lock()
	if board.ProjectID != "" {
		e.boardProjectID = board.ProjectID
	}
	e.mu.Unlock()
	if board.ProjectID != "" {
		e.noteProjectIDKnown()
	}
	// A board that arrived without a project ID gets the engine's last seen one,
	// so every board-threaded write site sees it (#2396).
	e.fillBoardProjectID(board)
	e.mu.Lock()
	if e.statusField == nil && board.ProjectID != "" {
		sf, err := e.scopedReader(ctx).FetchStatusField(board.ProjectID)
		if err != nil {
			e.logf(0, "warn", "could not fetch status field: %v\n", err)
		} else {
			e.statusField = sf
			// The cache filters projects_v2_item edits by this ID (#2345).
			if ci, ok := e.readClient.(*boardcache.CacheImpl); ok && sf != nil {
				ci.SetStatusFieldID(sf.FieldID)
			}
		}
	}
	e.mu.Unlock()

	// Resolve the display-only status-line field (#2048) once the project id is
	// known; a no-op after the first successful lookup.
	e.resolveDisplayFields(board.ProjectID)

	e.logf(0, "poll", "found %d items on board\n", len(board.Items))

	// Report rate limit stats when we have seen at least one response.
	// R4 (#1716): throttled — these three lines otherwise repeat verbatim on
	// every single poll cycle, which is exactly the alternating-line spam a
	// rate-limited daemon produced (39 lines/sec sustained, 14 MB/hour).
	// logfThrottledByInterval, not logfThrottled: the remaining-count and
	// reset-time text embedded here change on essentially every poll in
	// routine (non-rate-limited) operation, which would defeat a
	// message-equality throttle for the very case it needs to cover (#1716
	// review finding) — these are periodic status lines whose repetition,
	// not content, is what needs collapsing.
	restStats, graphqlStats := e.scopedClient(ctx).RateLimitStats()
	if restStats.Limit > 0 {
		resetStr := "unknown"
		if !restStats.Reset.IsZero() {
			resetStr = restStats.Reset.Local().Format("15:04")
		}
		e.logfThrottledByInterval("poll-rate-limit-rest", 0, "poll", "rate limit REST: %d/%d remaining, resets at %s\n",
			restStats.Remaining, restStats.Limit, resetStr)
	}
	if graphqlStats.Limit > 0 {
		resetStr := "unknown"
		if !graphqlStats.Reset.IsZero() {
			resetStr = graphqlStats.Reset.Local().Format("15:04")
		}
		e.logfThrottledByInterval("poll-rate-limit-graphql", 0, "poll", "rate limit GraphQL: %d/%d remaining, resets at %s\n",
			graphqlStats.Remaining, graphqlStats.Limit, resetStr)
		if float64(graphqlStats.Remaining)/float64(graphqlStats.Limit) < rateLimitBackoffThreshold {
			e.logfThrottledByInterval("poll-rate-limit-graphql-low", 0, "warn",
				"GraphQL rate limit is low (%d/%d remaining, %.0f%% threshold) — consider reducing poll frequency\n",
				graphqlStats.Remaining, graphqlStats.Limit, rateLimitBackoffThreshold*100)
		}
	}

	// deepFetchCandidates is populated below; the defer captures it by reference
	// so it sees the final contents.
	var deepFetchCandidates []gh.ProjectItem
	// Items advanced by the yolo catch-up loop must NOT have their CooldownAt
	// re-stamped — the advance changes the item's board column, so the new stage
	// must dispatch on the next poll without waiting for the cooldown.
	advancedItems := make(map[string]bool)
	// priorInQueue captures each item's previous-poll merge-queue membership
	// (LinkedPRState.IsInMergeQueue) BEFORE ItemDeepFetched overwrites the store
	// with the current value. checkAutoMergeConvergence reads it to detect the
	// "left the queue" edge poll-natively (ADR-058 D4 OQ-3): reading "prior" from
	// e.store inside the classifier would yield the already-overwritten current
	// value, silently losing the edge. Keyed by issueKey, mirroring advancedItems.
	priorInQueue := make(map[string]bool)
	// Items dispatchCandidates deferred because every worker slot was busy (#2114).
	// Nothing is recorded against them, so the defer below skips their
	// periodic-re-eval stamp.
	slotDeferred := make(map[string]bool)
	defer func() {
		// Refresh CooldownAt["periodic-re-eval"] for all non-advanced, non-cleanup
		// deepFetchCandidates after each full poll cycle. This preserves the #488 fix:
		// items are deep-fetched at most once per cooldown window. The stage:X:complete
		// terminal-only guard is removed here: LastAttemptAt (not CooldownAt) now carries
		// dispatch suppression, so refreshing CooldownAt for ALL non-advanced
		// deepFetchCandidates is safe regardless of completion state (#504 structural fix).
		for _, item := range deepFetchCandidates {
			iKey := issueKey(item, e.defaultRepo())
			if advancedItems[iKey] || slotDeferred[iKey] {
				continue
			}
			if stage := stages.FindStage(e.cfg.Stages, item.Status); stage != nil && !stage.CleanupWorktree {
				repo := itemOwnerRepoString(item, e.defaultRepo())
				e.store.Apply(itemstate.CooldownRecorded{
					Repo:   repo,
					Number: item.Number,
					Reason: reasonPeriodicReEval,
					Until:  e.periodicReEvalDue(repo), // #2532: the safety-net interval while ingestion is reliable
				})
			}
		}
	}()

	// Deep-fetch details (comments, linked PRs) only for items that pass the
	// shallow pre-filter. This avoids the expensive nested GraphQL cost for
	// items that can be ruled out by status, labels, or updatedAt alone.
	// Filter repo early to avoid wasting deep-fetch API points on other repos.
	// In multi-repo mode (cfg.Repo == ""), all repos on the board are processed.
	repoFilter := ""
	if e.cfg.Repo != "" {
		repoFilter = fmt.Sprintf("%s/%s", e.cfg.Owner, e.cfg.Repo)
	}

	// Log newly discovered repos for visibility.
	seenRepos := make(map[string]bool)
	for _, it := range board.Items {
		if it.Repo != "" {
			seenRepos[it.Repo] = true
		}
	}
	if len(seenRepos) > 0 {
		repos := make([]string, 0, len(seenRepos))
		for r := range seenRepos {
			repos = append(repos, r)
		}
		e.logf(0, "poll", "repos on board: %v\n", repos)
	}

	// Clear any allow_auto_merge/repo_access warning whose subject repo has
	// left the board entirely — see sweepStaleAllowAutoMergeWarnings and
	// sweepStaleRepoAccessWarnings for why neither can be reached by their
	// own function's Clear branch alone (#1348, #1750).
	e.sweepStaleAllowAutoMergeWarnings(seenRepos)
	e.sweepStaleRepoAccessWarnings(seenRepos)

	// Seed labels on repos discovered for the first time this process run.
	// seededRepos is guarded by e.mu; the poll loop is single-goroutine but
	// lock for future-safety consistent with other Engine maps.
	// Unmanaged stages excluded from seeding — see the matching comment on
	// Run()'s SeedLabels call above; cleanup stages stay in.
	{
		sn := make([]string, 0, len(e.cfg.Stages))
		for _, s := range e.cfg.Stages {
			if s.Unmanaged {
				continue
			}
			sn = append(sn, s.Name)
		}
		for ownerRepo := range seenRepos {
			e.mu.Lock()
			already := e.seededRepos[ownerRepo]
			e.mu.Unlock()
			if already {
				continue
			}
			owner, repo := parseOwnerRepo(ownerRepo)
			if owner == "" {
				e.logf(0, "warn", "label seeding skipped: malformed repo %q\n", ownerRepo)
				e.mu.Lock()
				e.seededRepos[ownerRepo] = true
				e.mu.Unlock()
				continue
			}
			e.checkAllowAutoMerge(owner, repo)
			if e.resolveRepoAccess(owner, repo).CanPush {
				if err := e.scopedClient(ctx).SeedLabels(owner, repo, sn, e.lockIdentity()); err != nil {
					e.logf(0, "warn", "label seeding for %s failed (non-fatal): %v\n", ownerRepo, err)
				}
			}
			e.mu.Lock()
			e.seededRepos[ownerRepo] = true
			e.mu.Unlock()
		}
	}

	// Drain mayNeedWork into a local cycleSet for this poll cycle. Observers fire
	// asynchronously (from any goroutine calling Apply) and write to e.mayNeedWork;
	// we snapshot it here so the dispatch loop works with a consistent view and so
	// that new changes arriving during this cycle are queued for the NEXT cycle.
	cycleSet := func() map[string]bool {
		e.mayNeedWorkMu.Lock()
		defer e.mayNeedWorkMu.Unlock()
		s := e.mayNeedWork
		e.mayNeedWork = make(map[string]bool)
		return s
	}()

	// Deadline timers that came due (#2532): re-admit their items through the
	// same mayNeedWork route the cycle set uses, so the gate is evaluated again
	// even when the item holds no bypass label.
	for _, k := range e.consumeDueTimers(e.now()) {
		cycleSet[k] = true
	}

	// Startup resume of daemon clean-stop pauses (#2486, ADR 2486): one-shot
	// capture on the first populated board, then bounded evaluation per poll.
	e.resumeCleanStopPauses(board)

	// Runtime reclaim of engine lock labels orphaned past the grace period, and the
	// clock the attention classifier shares (#2550, ADR 2550).
	e.settleOrphanedLocks()

	// fabrik/review commit status (#2471, ADR 2471): published (and its review wait
	// recorded) before the catch-up loop and the CI settle scan, so the CI wait timers
	// that attribute a review wait read this poll's state.
	ctx = e.pollStepCtx(ctx, "review status")
	e.settleReviewStatusScan(board)

	ctx = e.pollStepCtx(ctx, "selecting deep-fetch candidates")
	deepFetchCandidates, deepFetched, periodicOnly := e.selectDeepFetchCandidatesCounted(board, repoFilter, cycleSet, priorInQueue)

	// Catch-up loop: operates only on deepFetchCandidates so the full label set is available.
	//
	// Phase 1 (unconditional): for every non-paused, non-cleanup item with
	// stage:<X>:complete, run dependency check, review gate, CI gate, and review
	// reinvoke regardless of yolo/cruise/auto_advance. This ensures inline PR
	// review thread comments (Copilot, Gemini, human inline) are addressed on all
	// issues. fabrik:awaiting-ci items are handled separately by
	// settleAwaitingCIScan (#1270), not here — see its doc comment.
	//
	// Phase 2 (gated): stage advancement, gated on yolo/cruise/auto_advance. Shared
	// with settleAwaitingCIScan via runCatchUpPhase2 so the ADR-1216 same-poll
	// joint-clearing handoff (CI gate clears → landing decision reached in the same
	// pass) still applies to awaiting-ci items now that they route through the
	// dedicated scan instead of this loop.
	//
	// #2343: after a restart the Validate completion SHA is empty, and this loop's Phase 2
	// (the landing decision) runs before settleSHAInvalidationScan. Rebuild the SHA first
	// and drop any item it invalidated — its label copy below is stale.
	validateInvalidated := e.hydrateValidateCompletionSHAs(deepFetchCandidates)
	for _, item := range deepFetchCandidates {
		if validateInvalidated[issueKey(item, e.defaultRepo())] {
			continue
		}
		// Skip paused items in both phases.
		if hasLabel(item.Labels, "fabrik:paused") {
			continue
		}
		stage := stages.FindStage(e.cfg.Stages, item.Status)
		if stage == nil || stage.CleanupWorktree || stage.HoldingStage || stage.Unmanaged {
			continue
		}
		completeLabel := fmt.Sprintf("stage:%s:complete", stage.Name)
		hasComplete := hasLabel(item.Labels, completeLabel)
		// fabrik:awaiting-ci items are NOT admitted here (#1270): CI-gate
		// evaluation for a not-yet-complete awaiting-ci item is owned exclusively
		// by settleAwaitingCIScan, which is sourced directly from board.Items and
		// therefore immune to whatever silently excluded awaiting-ci items from
		// this admission-gated path in the field. Since fabrik:awaiting-ci and
		// stage:X:complete are mutually exclusive in steady state, every
		// awaiting-ci item is !hasComplete and is routed there, never here, until
		// the gate clears — so this plain hasComplete check never double-dispatches
		// against the dedicated scan.
		if !hasComplete {
			if hasLabel(item.Labels, "fabrik:awaiting-ci") {
				e.logf(item.Number, "poll", "awaiting-ci item owned by dedicated settle scan, not Phase 1\n")
			}
			continue
		}

		// Phase 1: run the ordered handler list. Each handler returns true to
		// claim the item (no further handlers run for this item, Phase 2 is
		// skipped) or false to pass through to the next handler. Ordering is
		// structurally enforced by slice position in catchUpPhase1Handlers
		// (ADR-056 D3).
		pctx := &phase1Ctx{
			ctx:           ctx,
			board:         board,
			item:          item,
			stage:         stage,
			hasComplete:   hasComplete,
			advancedItems: advancedItems,
			priorInQueue:  priorInQueue[issueKey(item, e.defaultRepo())],
		}
		claimed := false
		for _, h := range catchUpPhase1Handlers {
			if h.run(e, pctx) {
				claimed = true
				break
			}
		}
		if claimed {
			continue
		}

		e.runCatchUpPhase2(ctx, board, item, stage, advancedItems)
	}

	// Single-owner PR terminal advance: the authoritative path for all
	// "Validate-stage PR merged → advance to Done" transitions (ADR-056 D2).
	// Runs regardless of which gate label is present; no label negation required.
	// Open-item half only (ADR-1387) — sourced from deepFetchCandidates, which
	// no longer admits closed items at Validate. The closed-item half is the
	// board-sourced settleClosedValidateAdvance immediately below.
	ctx = e.pollStepCtx(ctx, "settle scans")
	e.runValidatePRTerminalAdvance(board, deepFetchCandidates, advancedItems)

	// Closed-item Validate terminal advance settle scan (ADR-1387): the
	// exclusive owner of closed items at Validate specifically — not "any
	// gate-checked stage" (advanceValidateTerminalItem hardcodes
	// stage.Name == "Validate", not stageIsGateChecked; a closed item at a
	// non-Validate gate-checked stage, e.g. the shipped default Review,
	// wait_for_reviews: true, is instead handled by settleClosedItemsToDone's
	// plain move-to-Done — see its doc comment). Runs over the raw board
	// snapshot, not deepFetchCandidates — the whole point is independence
	// from dispatch admission, which after ADR-1387 no longer admits closed
	// items at Validate. See its doc comment.
	e.settleClosedValidateAdvance(board, advancedItems)

	// Awaiting-advance settle scan (#1422): the exclusive owner of a terminal
	// advance (advanceToNextStage) that failed to move the board Status
	// forward — most commonly a missing target Status option. Runs over the
	// raw board snapshot, not deepFetchCandidates, for the same reason as the
	// settle scans around it: a stranded item's stage is already complete and
	// admission does not reliably see it. Deliberately placed after
	// settleClosedValidateAdvance immediately above so it shares this poll's
	// advancedItems map — that pair already retries a closed Validate item's
	// advance unconditionally every poll, so this scan is a no-op there and
	// only does real work for the two gaps that pair doesn't cover (see its
	// own doc comment).
	e.settleAwaitingAdvanceScan(board, advancedItems)

	// Awaiting-CI settle scan (#1270): the sole per-poll evaluator of the CI gate
	// for open, not-yet-complete fabrik:awaiting-ci items. Runs over the raw board
	// snapshot, not deepFetchCandidates — the whole point is independence from the
	// itemMayNeedWork/selectDeepFetchCandidates/Phase-1-admission-gate pipeline
	// that field evidence showed can silently exclude these items.
	e.settleAwaitingCIScan(ctx, board, advancedItems)

	// No-work-needed settle scan: retries the outstanding Done-move/close for any
	// item carrying fabrik:awaiting-done, independent of item.Status. Runs over
	// the raw board snapshot, not deepFetchCandidates — a stranded item fails
	// itemMayNeedWork (the same guard that suppresses its normal dispatch) and
	// would never appear in deepFetchCandidates (#1220).
	e.settleNoWorkNeededScan(board)

	// Recorded stage outcomes (#2394): publishes, without re-running Claude, the result of a
	// stage that finished but whose comment, push or completion signal could not be written.
	// Board-sourced for the same reason: a live record makes the item fail admission.
	e.settleStageOutcomes(ctx, board)

	// Revalidate scan: operator-facing fabrik:revalidate label re-entry.
	e.settleRevalidateScan(deepFetchCandidates)

	// Bot service-notice settle scan (#1083/#1088): watermarks non-actionable bot
	// quota/rate-limit comments excluded by findNewComments so they never re-admit.
	// Runs over the raw board snapshot, not deepFetchCandidates — a bot-notice-only
	// backlog never dispatches (itemNeedsWork sees zero new comments), so it would
	// never appear in deepFetchCandidates.
	e.settleBotServiceNotices(board)

	// SHA-invalidation scan: detect force-pushes or external commits that change
	// the linked PR's HEAD SHA after stage:Validate:complete was recorded.
	e.settleSHAInvalidationScan(deepFetchCandidates)

	// Dispatch only items from deepFetchCandidates — items that passed
	// itemMayNeedWork and (for non-cleanup stages) had FetchItemDetails called to
	// populate the full label set. Iterating board.Items here instead would
	// incorrectly pass shallow-label items (labels(first:5) only) to itemNeedsWork,
	// which could miss stage-complete labels beyond position 5 and re-dispatch
	// already-completed items on every poll after their updatedAt settles.
	ctx = e.pollStepCtx(ctx, "dispatch")
	dispatched, slotDeferredKeys := e.dispatchCandidates(ctx, board, deepFetchCandidates)
	for _, k := range slotDeferredKeys {
		slotDeferred[k] = true
	}
	e.requeueDeferredDispatch(slotDeferredKeys)

	// Merge-train batch snapshot: log all items currently in the Queued column.
	// Runs every poll cycle when merge_train: on. No dispatch, no mutation — D1 skeleton only.
	if e.cfg.MergeTrain == "on" {
		// #2051: evaluate (and, after a restart, adopt) the persisted merge-train runs
		// BEFORE Queued routing, so a restarted partition is claimed by its own record and
		// never formed fresh over it.
		ctx = e.pollStepCtx(ctx, "merge train")
		e.settleTrainRuns(ctx, board)
		e.handleMergeTrainBatch(ctx, board)
	}

	// Queued review-finding settle scan (#1208): detects unresolved review-thread
	// feedback arriving on a Queued merge-train member's linked PR — a window the
	// HoldingStage exclusion in itemMayNeedWork/Phase 1's admission gate otherwise
	// blacks out entirely — and ejects the member off Queued so the ordinary
	// review-reinvoke path can address it. Gated on merge_train: on, same as
	// handleMergeTrainBatch: the internal train (and its ejectMember mechanism) is
	// the only Queued landing engine this scan's ejection semantics apply to.
	if e.cfg.MergeTrain == "on" {
		e.settleQueuedReviewFindings(board)
	}

	// Merge-train member-issue close settle scan (ADR-061): retries the outstanding
	// landSingleton member-issue CloseIssue call for any item carrying
	// fabrik:awaiting-member-close. Runs unconditionally, independent of merge_train:
	// on/off, so a marker written while merge_train was enabled keeps draining even if
	// the setting is later turned off.
	ctx = e.pollStepCtx(ctx, "post-dispatch settle scans")
	e.settleMergeTrainMemberCloses(board)

	// Runaway guard alert settle scan (ADR-1533): retries the outstanding
	// fireRunawayGuard alert comment for any member carrying
	// fabrik:awaiting-runaway-alert (a member the guard already paused but whose
	// AddComment call failed). Runs unconditionally every poll, independent of
	// merge_train: on/off — a marker written while it was enabled keeps draining
	// even if the setting is later turned off, mirroring
	// settleMergeTrainMemberCloses immediately above.
	e.settleRunawayGuardAlertScan(board)
	e.settlePauseCauseScan(board) // stale fabrik:pause:<cause> labels (#2487)

	// Non-default-base explicit close settle scan (ADR-1097): retries the outstanding
	// closeIssueIfNonDefaultBase CloseIssue call for any item carrying
	// fabrik:awaiting-close. Runs unconditionally every poll, independent of
	// itemMayNeedWork/itemNeedsWork dispatch — the item has already reached Done.
	e.settleNonDefaultBaseCloses(board)

	// Non-default-base linkage notice settle scan (#1649): posts the one-time,
	// human-visible comment naming an item's PR when its resolved base branch
	// (base:<branch>) differs from the repository default — GitHub creates no
	// Development-panel issue↔PR link at all in that case, not merely no
	// auto-close (see ADR-1096 above, which already handles the engine's own
	// explicit-close half). Runs unconditionally every poll, independent of
	// itemMayNeedWork/itemNeedsWork dispatch, and independent of the item's
	// board column — eligibility is "has a base: label and a discoverable PR,"
	// not "reached Done."
	e.settleNonDefaultBaseLinkageNotice(board)

	// Mark-PR-Ready durable retry settle scan (ADR-1582): retries the outstanding
	// client.MarkPRReady call for any item carrying fabrik:awaiting-pr-ready — a
	// stage completed with mark_pr_ready_on_complete: true but the draft→ready
	// transition failed after markPRReady's own in-process retry was exhausted.
	// Runs unconditionally every poll, independent of itemMayNeedWork/itemNeedsWork
	// dispatch. Unlike most of this settle-scan family, the item is NOT necessarily
	// terminal here — it continues advancing through later stages normally while
	// this marker is outstanding; see prReadyAwaitingLabel's doc comment.
	e.settlePRReadyScan(board)

	// Landing verification settle scan (#1616): the post-Done backstop that verifies
	// a merge-attributable Done transition's credited PR actually merged, for any
	// item carrying fabrik:awaiting-landing-verification. Runs unconditionally every
	// poll, independent of itemMayNeedWork/itemNeedsWork dispatch — the item has
	// already reached Done by the time this marker is written, sourced directly from
	// board.Items like every other settle scan in this ADR-1270 family.
	e.settleLandingVerification(board)

	// Claude usage-limit settle scans (#1183): the operator-triggered restart-free
	// clear runs first so a clear request and the resulting account-wide label sweep
	// can both land in the same poll cycle. Both run unconditionally every poll,
	// independent of itemMayNeedWork/itemNeedsWork — the usage-limit hold they manage is
	// account-wide, not scoped to any one item's stage or column. Neither uses the
	// retry/escalate machinery: a clear request is a one-shot idempotent command, and
	// the label sweep is purely cosmetic (dispatch is gated by claudeUsageLimitedUntil,
	// not the label), so a failed removal simply self-heals on the next poll.
	e.settleClaudeLimitClearRequests(board)
	e.settleClaudeLimitLabelSweep(board)

	// Decision-state hygiene (#2349): drop persisted counters and gap budgets for items
	// that closed or left the board so they never accumulate.
	e.pruneDecisionState(board)

	// Pending-decision anchors (#2120): reads, once per item, the GitHub time of
	// the label a suspended item's age is anchored on, so the cache-only
	// attention classifier can report an honest age after a restart. Poll
	// goroutine only; bounded per poll.
	e.settleDecisionAnchors(board)

	// Overseer PR facts and CI verdict (#2122): fills, for every managed open
	// item with a linked PR, what the board probe cannot supply and the CI
	// verdict for the PR's head, so the cache-only local API never reports
	// unknown for a PR the engine has already looked at. Poll goroutine only;
	// bounded per poll; quiet (no wake flag).
	ctx = e.pollStepCtx(ctx, "pr-facts")
	e.settlePRFacts(board)

	// Remove stale fabrik:locked labels from closed issues. This handles the case
	// where an issue was closed while a stage was in-flight, leaving the lock label
	// behind. We do this every poll so it also catches locks from prior Fabrik runs.
	ctx = e.pollStepCtx(ctx, "cleanup")
	e.cleanupClosedIssueLocks(board)
	// Sweep transient lifecycle labels from closed issues every poll cycle (#617).
	e.cleanupClosedIssueTransientLabels(board)

	// Child board-placement settle scan: retries the outstanding project Status
	// placement for any spawned child carrying fabrik:awaiting-placement.
	e.settleChildPlacements(board)

	// Closed-item-at-any-stage advance to Done (ADR-064): a closed issue sitting
	// at any non-Done, non-Holding, non-cleanup, non-gate-checked column never
	// passes itemMayNeedWork/itemNeedsWork's admission guard, so it never reaches
	// deepFetchCandidates and is never dispatched again — its worktree leaks and
	// it never gets archived. Sourced from board.Items directly, same rationale
	// as the child-placement scan above. Gate-checked stages (Validate) are
	// excluded — those closed items remain the exclusive responsibility of the
	// settleClosedValidateAdvance/runValidatePRTerminalAdvance pair (ADR-1387),
	// to avoid double-advance/racing between the settle-owners.
	e.settleClosedItemsToDone(board)

	// Done-item archival (ADR-068): archives board items that have sat in the Done
	// (cleanup) column with their completion label for at least ArchiveAfter (default
	// 168h = 1 week), so board bloat — and the per-poll GraphQL cost of fetching it —
	// doesn't grow unbounded. Runs after settleClosedItemsToDone so items advanced to
	// Done this same poll are visible to it on the next cycle. Disabled entirely via
	// FABRIK_ARCHIVE_DONE=off.
	e.settleArchiveDoneItems(board)

	// Report cumulative token consumption only when new cost has accrued since
	// the last print, to avoid repeated log noise on idle polls.
	e.mu.Lock()
	tokens := e.totalTokens
	newCost := tokens.CostUSD > e.lastReportedCost
	if newCost {
		e.lastReportedCost = tokens.CostUSD
	}
	e.mu.Unlock()
	if newCost {
		e.logf(0, "stats", "cost: $%.4f | in: %d | out: %d | cache_read: %d | cache_write: %d\n",
			tokens.CostUSD, tokens.InputTokens, tokens.OutputTokens, tokens.CacheReadTokens, tokens.CacheCreationTokens)
	}

	// Source-checkout staleness check (#1464): reports (never acts on) how far
	// a dev-build daemon's running binary is behind origin/main, via the
	// warnings/ lifecycle. Runs unconditionally every poll (throttled
	// internally to once per stalenessCheckPollInterval polls) — deliberately
	// outside the dispatched==0 block below, so it stays reachable on a board
	// that dispatches work every single cycle and never reaches idleCount's
	// threshold. This is purely additive: it never touches idleCount,
	// checkAndUpgrade, or checkVersionSkew, all of which remain gated exactly
	// as before.
	e.maybeCheckSourceStaleness()

	if dispatched == 0 {
		// Check whether any workers from a previous poll cycle — or a merge-train
		// worker, which registers repo-scoped rather than per-item liveness — are
		// still running. If so, the engine is not truly idle — auto-upgrade must
		// not run because checkAndUpgrade calls syscall.Exec which would kill
		// in-flight workers.
		if e.store.HasInFlightWorker() {
			e.logf(0, "poll", "workers active\n")
			e.idleCount = 0
		} else {
			e.logf(0, "poll", "nothing to do\n")
			if e.cfg.AutoUpgrade {
				e.idleCount++
				if e.idleCount >= idleUpgradeThreshold {
					e.idleCount = 0
					e.checkVersionSkew(ctx)
					e.checkAndUpgrade()
				}
			}
		}
	} else {
		// Workers dispatched — clear status line so worker logs appear cleanly.
		pollStatusClear()
		e.idleCount = 0
	}

	return pollResult{
		Active:     dispatched > 0 || e.activeDeepFetches(deepFetched, periodicOnly) > 0,
		ItemCount:  len(board.Items),
		Dispatched: dispatched,
		SeenRepos:  seenRepos,
	}, nil
}

// stageAutoAdvances reports whether the engine advances an item by itself once
// stage completes: a yolo or cruise label, the global yolo, or the stage's own
// auto_advance:true. The cruise and yolo labels override auto_advance:false on
// an individual stage; the global yolo alone does not (it respects a per-stage
// opt-out). It is runCatchUpPhase2's autonomy gate, extracted so the attention
// classifier (#2120) asks the engine's own question rather than a copy of it.
func stageAutoAdvances(cfgYolo bool, labels []string, stage *stages.Stage) bool {
	isAutoAdvance := hasLabel(labels, "fabrik:yolo") || hasLabel(labels, "fabrik:cruise")
	if !cfgYolo && !isAutoAdvance && !(stage.AutoAdvance != nil && *stage.AutoAdvance) {
		return false
	}
	if !isAutoAdvance && stage.AutoAdvance != nil && !*stage.AutoAdvance {
		return false
	}
	return true
}

// runCatchUpPhase2 performs the gated stage-advancement step for an item that
// passed Phase 1 unclaimed: yolo/cruise/auto_advance-gated advancement to the
// next stage, or (at Validate) yolo-gated auto-merge enablement via
// attemptMergeOnValidate. Shared by the main per-item catch-up loop (for items
// with stage:X:complete already present) and settleAwaitingCIScan (#1270, for
// fabrik:awaiting-ci items whose CI gate cleared on this exact poll pass) so the
// ADR-1216 same-poll joint-clearing handoff — CI clears → the landing decision
// must be reached immediately, not deferred to the next poll — applies
// regardless of which of the two owns a given item's admission this poll.
func (e *Engine) runCatchUpPhase2(ctx context.Context, board *gh.ProjectBoard, item gh.ProjectItem, stage *stages.Stage, advancedItems map[string]bool) {
	// Observation only (#1968 R2, R10): reaching here means no Phase 1 handler
	// claimed the item, i.e. the engine's own gates are clear. Recorded before
	// the autonomy gate because a cruise item returns there. Changes nothing.
	e.noteValidateSettled(item, stage)

	// Live re-read before any autonomy-label decision (#1769, D2): item.Labels
	// here is not guaranteed fresh even immediately after a deep fetch in the
	// same poll pass — Labels is not part of the deep-fetch cache contract
	// (copyDeepFieldsFromState). Without this, an operator removing
	// fabrik:yolo/fabrik:cruise mid-run would not be observed until the next
	// full board refresh. See refreshAutonomyLabels' own doc comment.
	labelsLive := e.refreshAutonomyLabels(&item)

	// Gate: yolo (cfg or label), cruise label, or stage-level auto_advance:true.
	if !stageAutoAdvances(e.cfg.Yolo, item.Labels, stage) {
		return
	}

	// Completion-label trust gate (#2551, ADR 2551): a stage whose completion label
	// the engine withdrew for a rework, or that is marked diverged, is not advanced
	// or landed on the cached copy of that label. A no-op for every other item.
	if e.refuseIfLabelsUntrusted(item, stage, "advancing") {
		return
	}

	if stage.Name == "Validate" {
		// auto-merge is yolo-only — cruise and auto_advance:true stop here.
		yoloActive := e.cfg.Yolo || hasYoloLabel(item)
		if !yoloActive {
			return
		}
		// Items with fabrik:auto-merge-enabled are already in the GitHub
		// auto-merge convergence flow; checkAutoMergeConvergence (Phase 1)
		// monitors them and advances to Done when the PR merges.
		if hasLabel(item.Labels, "fabrik:auto-merge-enabled") {
			return
		}
		// #2299: a PR that already merged is a terminal advance, not a merge
		// attempt (a doomed MergePR would only log a warning). Checked before the
		// in-flight guard — advancing a merged item merges nothing.
		if e.completionTerminalCheck(board, item, stage) {
			advancedItems[issueKey(item, e.defaultRepo())] = true
			return
		}
		// #2299 R4: a worker for this item is running — its completion may still
		// change the item, so the merge decision waits for a later poll.
		if e.mergeDeferredForWorker(item) {
			return
		}
		// Pause guard (#2341): the landing decision is taken only on labels that are
		// live as of refreshAutonomyLabels; a failed refresh fails closed.
		if e.refuseIfPausedOrUnread(item, labelsLive, "landing") {
			return
		}
		// Forced Validate re-run guard (#2378, ADR 2378): fabrik:validate-rerun means no
		// Validate stage run has verified the current head, whatever put the completion
		// label back — defence in depth behind the comment-pass guards. Only here, not
		// in attemptMergeOnValidate: handleStageComplete's own call is the Validate
		// stage run that is about to clear the marker.
		if e.refuseIfValidateRerun(item, "landing") {
			return
		}
		_, _, mergeErr := e.attemptMergeOnValidate(ctx, board, item, stage)
		if mergeErr != nil {
			e.logf(item.Number, "warn", "auto-merge enablement failed during catch-up: %v\n", mergeErr)
		}
		// Auto-merge enabled (or failed); Done advancement is handled by
		// runValidatePRTerminalAdvance (ADR-056 D2) — do not advance here.
		return
	}
	// Pause guard (#2341): item.Labels is live as of refreshAutonomyLabels above. Ahead
	// of the feedback gate so a refusal records no feedback-pending cooldown.
	if e.refuseIfPausedOrUnread(item, labelsLive, "advancing") {
		return
	}
	// Feedback gate (#1953 R2, superseding the comments-only #1862 guard here):
	// unprocessed comments, review threads and review bodies all hold the
	// advance, read live rather than from this poll's deep-fetched snapshot.
	if e.feedbackGateBlocks(item, false, "advance") {
		return
	}
	// Review gate (#2491, ADR 2491): a wait_for_reviews stage must not be left while
	// the review verdict blocks. handleReviewGate skips checkReviewGate on a frozen
	// hasComplete == false (#617), so on the pass where CI clears and adds the
	// completion label this is the only place the verdict is consulted.
	if e.reviewGateHoldsAdvance(item, stage) {
		return
	}
	if err := e.advanceToNextStage(board, item, stage); err != nil {
		// A failed advance moved nothing, so there is no StatusChanged entry to
		// re-admit the item. Leave it out of advancedItems: the poll defer then
		// re-stamps periodic-re-eval, which is the only thing that retries the
		// advance now that admission consumes expired cooldowns (#2096).
		e.logf(item.Number, "warn", "could not advance: %v\n", err)
		return
	}
	// Mark as advanced so the defer doesn't re-cache the old updatedAt.
	// Board column moves don't bump updatedAt, so re-caching would
	// make the item look "unchanged" on the next poll.
	advancedItems[issueKey(item, e.defaultRepo())] = true
}

// dispatchCandidates checks each deep-fetch candidate against itemNeedsWork and
// the in-flight worker guard, then dispatches a goroutine per admitted item,
// gated on an available e.sem slot. The slot acquire is non-blocking (#2114): the
// poll goroutine must never wait on a worker, because everything poll() runs
// after dispatch (train evaluation, settle scans) and the next poll would wait
// with it. A candidate that finds every slot busy is deferred — nothing is
// recorded against it (no WorkerEntered, cooldown, retry count or label) — and
// its issueKey is returned so poll() can keep it eligible for the next poll. It
// aborts early if ctx is cancelled. Returns the number of items dispatched this
// cycle and the issueKeys deferred for lack of a slot.
func (e *Engine) dispatchCandidates(ctx context.Context, board *gh.ProjectBoard, deepFetchCandidates []gh.ProjectItem) (int, []string) {
	var dispatched int
	var deferredKeys []string
	var deferredNums []string
	var authBlocked int
	var authProbeAdmitted bool
	defer func() {
		if authBlocked > 0 {
			e.logfThrottled("claude-auth-dispatch", 0, "claude-auth", "Claude authentication hold active; %d candidate(s) not started this poll\n", authBlocked)
		}
	}()

	// R5's sentinel check (below) fetches the live process table at most once
	// per call to dispatchCandidates, lazily on first need, and reuses it for
	// every dispatch-eligible item in this pass — not once per item. A poll
	// with many simultaneously dispatch-eligible items (a startup burst, or a
	// wide cooldown-expiry window) would otherwise serialize one `ps`
	// subprocess spawn per item before any of them could be dispatched
	// (review finding on #1779).
	var (
		procListFetched bool
		procList        []procArgvEntry
		procListErr     error
	)

	// Forge-unreachable hold (#2393): start nothing. Every candidate is handed
	// back for re-admission like a slot-deferred one, with nothing recorded
	// against it (no WorkerEntered, cooldown, label or counter), so it is picked
	// up by the first poll after the hold lifts.
	if e.forgeHeld() && board != nil && board.ProjectID != "" {
		// Recovery probe: one cheap read per poll while held, so the hold lifts
		// the moment the forge answers even when nothing else in this poll made a
		// live call (a board served from the cache). Its outcome reaches the
		// tracker through the client's result observer.
		_, _ = e.scopedClientNamed("dispatchCandidates").FetchProjectUpdatedAt(board.ProjectID)
	}
	if e.forgeHeld() {
		held := make([]string, 0, len(deepFetchCandidates))
		for _, item := range deepFetchCandidates {
			held = append(held, issueKey(item, e.defaultRepo()))
		}
		if len(held) > 0 {
			e.logf(0, "forge-hold", "GitHub is unreachable; holding dispatch of %d candidate(s) until a GitHub call succeeds\n", len(held))
		}
		return 0, held
	}

	for _, item := range e.orderDispatchCandidates(deepFetchCandidates) {
		if ctx.Err() != nil {
			return dispatched, deferredKeys
		}
		// #2259: a SIGHUP drain starts nothing new (stage runs and comment passes).
		if e.isDraining() {
			return dispatched, deferredKeys
		}
		item := item
		iKey := issueKey(item, e.defaultRepo())
		itemRepo := itemOwnerRepoString(item, e.defaultRepo())
		// Re-read the candidate from the Store (#2350): Phase 1/2 and the settle
		// scans of this poll may have paused, relabelled or revalidated it since
		// the copy was captured. The refreshed item is what is decided on and what
		// processItem receives.
		polled := item
		item, rereadChanged := e.refreshDispatchItem(item)
		// Full check including comments (populated by deep fetch above).
		needs, retryIn := e.itemNeedsWorkRetryAt(item)
		if !needs {
			if rereadChanged {
				if staleNeeds, _ := e.itemNeedsWorkRetryAt(polled); staleNeeds {
					// An earlier phase of this poll took the item out of dispatch.
					// Nothing is recorded against it (no worker, slot, requeue or
					// cooldown); the periodic re-evaluation is re-armed so it is not
					// forgotten if that decision is later reversed (ADR 2096).
					e.logf(item.Number, "dispatch", "skipping dispatch: %s earlier in this poll\n", dispatchSkipReason(polled, item))
					e.rearmPeriodicReEval(item)
					continue
				}
			}
			e.recordRetryBackoffCooldown(item, retryIn)
			continue
		}
		// Capture stage name up front — both the Worker() != nil guard below (R5)
		// and job tracking further down need it.
		var stageName string
		if s := stages.FindStage(e.cfg.Stages, item.Status); s != nil {
			stageName = s.Name
		}
		// Skip issues already being processed by a previous poll cycle's worker.
		// Use the Store-backed Worker field (set by WorkerEntered before goroutine launch)
		// so this check is consistent with the observer pipeline.
		//
		// Do NOT cancel the in-flight context here. Every stage adds
		// stage:X:in_progress when it starts, which fires a webhook, marks the cache
		// stale, and triggers a new poll while the worker is still running. Cancelling
		// on every re-encounter creates a tight dispatch → label → webhook → poll →
		// cancel → respawn feedback loop that prevents any stage from completing a
		// turn. Genuine "supplant on new event" semantics need to distinguish
		// self-generated label changes from external ones — left as future work.
		if snap, err := e.store.Get(itemRepo, item.Number); err == nil && snap.Worker() != nil {
			e.logf(item.Number, "poll", "skipping dispatch: worker in flight\n")
			continue
		}
		// R5 (#1779): the item's own Worker() == nil at this point, but a prior
		// worker for this (issue, stage) may have just been cleared by
		// worker-liveness's timeout path (R3/R4) while a real process carrying
		// its sentinel is still alive — the exact "second worker on one
		// worktree" shape #1749 reported. This is an independent backstop:
		// R1/R2 should make it unreachable, but dispatch must never rely on
		// that alone. Skipped when claudeNameFlagSupported is false (no worker
		// could ever carry a sentinel) and fails OPEN on a probe error — a
		// broken `ps` must not wedge dispatch for every item on every poll,
		// which would be a strictly worse failure mode than the rare
		// duplicate-writer this check exists to prevent.
		if claudeNameFlagSupported && stageName != "" {
			if !procListFetched {
				procList, procListErr = listProcessArgvFn()
				procListFetched = true
			}
			sentinel := sessionNameSentinel(itemRepo, item.Number, stageName)
			var result sentinelProbeResult
			if procListErr != nil {
				result = sentinelProbeResult{Err: procListErr}
			} else {
				result = matchSentinelInArgvList(sentinel, procList)
			}
			if result.Err == nil && result.Live {
				e.logf(item.Number, "worker-liveness", "refusing dispatch: sentinel %q still live for a cleared worker\n", sentinel)
				e.recordSentinelLiveCooldown(item)
				continue
			}
		}
		// Claude authentication hold (ADR 2642): read-only pre-lock gate. While the
		// hold stands nothing starts and the item owns an admission cooldown until
		// the next probe (ADR-2407), so a long hold costs no lock or worktree churn.
		// When a probe is due only the first candidate of the poll is admitted; the
		// innermost gate claims the probe.
		if s := stages.FindStage(e.cfg.Stages, item.Status); s != nil && !s.CleanupWorktree {
			if until, blocked := e.claudeAuthDispatchBlocked(e.now()); blocked || authProbeAdmitted {
				if !blocked {
					// A probe candidate already holds a slot this poll but has not
					// claimed the probe yet, so this candidate waits only one short
					// recheck, never a full probe interval: if the head candidate ends
					// without reaching the innermost gate, the next poll re-admits it.
					until = e.now().Add(e.mergeGateRecheckInterval())
				}
				e.noteAuthHoldCooldown(item, until)
				authBlocked++
				continue
			}
		}
		// Acquire a semaphore slot without blocking (#2114). With every slot busy
		// the candidate is deferred and the loop carries on; ctx cancellation is
		// checked at the top of each iteration.
		select {
		case e.sem <- struct{}{}:
		default:
			deferredKeys = append(deferredKeys, iKey)
			deferredNums = append(deferredNums, fmt.Sprintf("#%d", item.Number))
			continue
		}
		// The probe candidate is marked admitted only once it holds a slot and is
		// about to get a worker; a slot-deferred candidate admits nothing, so it
		// cannot starve the probe or cool the rest of the poll.
		if s := stages.FindStage(e.cfg.Stages, item.Status); s != nil && !s.CleanupWorktree {
			if _, held := e.claudeAuthHeldInfo(); held {
				authProbeAdmitted = true
			}
		}
		startTime := time.Now()
		// Apply WorkerEntered synchronously before the goroutine starts so that
		// snap.Worker() != nil is immediately true for any concurrent dispatch check.
		e.store.Apply(itemstate.WorkerEntered{
			Repo:      itemRepo,
			Number:    item.Number,
			StageName: stageName,
			StartedAt: startTime,
			Kind:      itemstate.WorkerKindStageRun,
		})
		// Create a per-issue context so kill-reason annotation can propagate from
		// the cancellation path (daemon shutdown, supplant) to the kill log.
		// The holder is read in cmd.Cancel to derive the reason string.
		issueHolder := &killReasonHolder{}
		issueCtx, issueCancel := context.WithCancel(context.WithValue(ctx, killReasonCtxKey{}, issueHolder))
		e.issueCtxs.Store(iKey, issueCtxEntry{cancel: issueCancel, holder: issueHolder})
		e.wg.Add(1)
		dispatched++
		go func(issueCtx context.Context, issueCancel context.CancelFunc, iKey string, holder *killReasonHolder) {
			defer e.wg.Done()
			// Remove per-issue context entry on any exit path (success, panic, cancel).
			// Guard with holder pointer equality: if a supplant-cancel raced a new dispatch
			// between WorkerExited (which clears snap.Worker) and this delete, the new entry
			// would have a different holder and must not be removed.
			// issueCancel must also be called to release context resources even if the
			// parent ctx already cancelled (Go context semantics require explicit cancel call).
			defer func() {
				if current, ok := e.issueCtxs.Load(iKey); ok && current.(issueCtxEntry).holder == holder {
					e.issueCtxs.Delete(iKey)
				}
				issueCancel()
			}()
			// WorkerExited must be deferred at the goroutine top level so it fires on
			// every exit path, including processItem early-returns (paused, blocked,
			// awaiting-input, locked-by-other, stage-complete, etc.). The defer inside
			// processItem (item.go, after lock acquired) is reached only after ~14
			// early-return guards; any of them would leak the Worker entry and
			// permanently block re-dispatch via the snap.Worker() != nil guard. Same
			// pattern as the reinvoke dispatchers in reviews.go, ci.go, and
			// merge_gate.go.
			//
			// Ordering: WorkerExited must fire AFTER the semaphore release so the wake
			// it triggers does not race a fresh dispatch into a still-occupied slot.
			// Defers run LIFO; declaring WorkerExited BEFORE the sem-release defer
			// means sem-release runs first on exit, then WorkerExited fires its wake
			// against a freed slot.
			defer e.store.Apply(itemstate.WorkerExited{Repo: itemRepo, Number: item.Number})
			defer func() { <-e.sem }()
			// Declared last so it runs first: feedback that is already cached when
			// the worker ends raises no change signal afterwards, so admit it here,
			// before the WorkerExited wake (FR-001b, #2232).
			defer e.postRunFeedbackAdmission(issueCtx, item, e.now())
			// Also runs before the WorkerExited wake: a column move the worker made
			// can be drained by a poll while it is still registered (#2528).
			defer e.postRunAdvanceAdmission(issueCtx, item, e.statusAtWorkerStart(item))
			err := e.processItem(issueCtx, board, item)
			if err != nil {
				e.logf(item.Number, "error", "%v\n", err)
			}
		}(issueCtx, issueCancel, iKey, issueHolder)
	}

	if len(deferredKeys) > 0 {
		e.emitDispatchDeferred(deferredKeys)
		e.logf(0, "poll", "deferred dispatch of %d candidate(s) %s: all worker slots busy (%d/%d in use)\n",
			len(deferredKeys), strings.Join(deferredNums, ", "), len(e.sem), cap(e.sem))
	}
	return dispatched, deferredKeys
}

// requeueDeferredDispatch re-adds issueKeys to e.mayNeedWork so the next poll
// admits them through cycleSet, bypassing any cooldown. It writes the set
// directly rather than through store.Apply so it triggers no wake (a self-induced
// wake loop). Used for candidates deferred because every worker slot was busy
// (#2114): the WorkerExited wake that follows a slot release carries only
// WorkerLifecycleChanged, which cycleSetFlags excludes (ADR-039), so without this
// the deferred item would sit behind its cooldown until an unrelated change.
func (e *Engine) requeueDeferredDispatch(keys []string) {
	if len(keys) == 0 {
		return
	}
	e.mayNeedWorkMu.Lock()
	defer e.mayNeedWorkMu.Unlock()
	for _, k := range keys {
		e.mayNeedWork[k] = true
	}
}

// consumeExpiredCooldowns deletes the item's expired cooldown entries once poll
// admission has acted on them (ExpiredCooldownsConsumed, #2096), so an expiry
// admits the item once rather than on every later poll. Cleanup-stage items and
// items not yet in the store are left alone. Reports whether anything expired
// (and was therefore consumed).
func (e *Engine) consumeExpiredCooldowns(repo string, item gh.ProjectItem, snap itemstate.Snapshot, snapErr error) bool {
	if snapErr != nil {
		return false
	}
	if st := stages.FindStage(e.cfg.Stages, item.Status); st != nil && st.CleanupWorktree {
		return false
	}
	now := e.now()
	if !snap.HasExpiredCooldown(now) {
		return false
	}
	e.store.Apply(itemstate.ExpiredCooldownsConsumed{Repo: repo, Number: item.Number, Now: now})
	return true
}

// recordRetryBackoffCooldown makes the expiry of a stage retry backoff (ADR 1831)
// re-admit the item (#2096, ADR 2096). retryIn is the remaining wait reported by
// itemNeedsWorkRetryAt; zero means the item was refused for some other reason and
// nothing is recorded. The backoff itself records no cooldown, and consumed
// expiries no longer re-admit an item by accident, so without this a stage that
// exits incomplete inside the backoff window waits out the periodic re-evaluation
// (10 x PollSeconds) instead of retrying at the next poll after the backoff.
//
// LastAttemptAt is wall-clock (time.Now), the cooldown map is on e.now(); the
// remaining duration, not an absolute instant, is carried across the two domains.
func (e *Engine) recordRetryBackoffCooldown(item gh.ProjectItem, retryIn time.Duration) {
	e.recordStageRetryCooldown(item, retryIn)
}

// recordSentinelLiveCooldown re-checks, on the next poll, an item whose dispatch
// was refused because a cleared worker's process is still alive (R5, #1779). The
// refusal has no deadline to anchor on, so the cooldown is one poll interval
// (mergeGateRecheckInterval); the entry is consumed on that admission, so it
// repeats once per poll only while the process is alive.
func (e *Engine) recordSentinelLiveCooldown(item gh.ProjectItem) {
	e.store.Apply(itemstate.CooldownRecorded{
		Repo:   itemOwnerRepoString(item, e.defaultRepo()),
		Number: item.Number,
		Reason: reasonSentinelLive,
		Until:  e.now().Add(e.mergeGateRecheckInterval()),
	})
}

// lockWriteRetryReason is the admission-cooldown reason recorded when a worker
// was refused because its lock (or fabrik:editing) label could not be written
// (#2393, ADR 2393).
const lockWriteRetryReason = "lock-write-failed"

// lockWriteRetryInterval is the short cooldown after a refused dispatch: one
// poll, floored at a second. The entry is consumed on admission (ADR 2096), so a
// persistent failure costs one failed label write per poll, never a model run.
func (e *Engine) lockWriteRetryInterval() time.Duration {
	d := time.Duration(e.cfg.PollSeconds) * time.Second
	if d < time.Second {
		d = time.Second
	}
	return d
}

// recordLockWriteCooldown re-admits an item whose dispatch was refused because
// the lock write failed (#2393). It records nothing else: no StageAttempted, no
// retry or breaker charge.
func (e *Engine) recordLockWriteCooldown(item gh.ProjectItem) {
	e.store.Apply(itemstate.CooldownRecorded{
		Repo:   itemOwnerRepoString(item, e.defaultRepo()),
		Number: item.Number,
		Reason: lockWriteRetryReason,
		Until:  e.now().Add(e.lockWriteRetryInterval()),
	})
}

// rearmPeriodicReEval re-stamps the periodic re-evaluation cooldown for an item
// that was admitted (and had its expired cooldowns consumed) but dropped before
// joining deepFetchCandidates, which is the only place the poll defer re-stamps
// it. Without this the item would have no cooldown entry and nothing would ever
// re-admit it (ADR 2096, R4).
func (e *Engine) rearmPeriodicReEval(item gh.ProjectItem) {
	repo := itemOwnerRepoString(item, e.defaultRepo())
	e.store.Apply(itemstate.CooldownRecorded{
		Repo:   repo,
		Number: item.Number,
		Reason: reasonPeriodicReEval,
		Until:  e.periodicReEvalDue(repo),
	})
}

// selectDeepFetchCandidates runs the deep-fetch pre-filter loop: for each board
// item that passes the shallow admission checks (cycleSet membership, cleanup
// stage, bypass label, expired cooldown, or not-yet-recorded-in-store), it calls
// FetchItemDetails to populate the full label/comment/linked-PR set and appends
// the item to the returned slice. Cleanup-stage items are admitted without a
// deep-fetch (they only need a worktree existence check). priorInQueue is
// populated in place with each item's previous-poll merge-queue membership,
// captured before ItemDeepFetched overwrites the store (ADR-058 D4 OQ-3).
func (e *Engine) selectDeepFetchCandidates(board *gh.ProjectBoard, repoFilter string, cycleSet map[string]bool, priorInQueue map[string]bool) ([]gh.ProjectItem, int) {
	candidates, deepFetched, _ := e.selectDeepFetchCandidatesCounted(board, repoFilter, cycleSet, priorInQueue)
	return candidates, deepFetched
}

// selectDeepFetchCandidatesCounted is selectDeepFetchCandidates that also returns how
// many of the deep-fetched items were admitted only by an expired periodic-re-eval
// cooldown (#2530); activeDeepFetches turns that into the poll's activity signal.
func (e *Engine) selectDeepFetchCandidatesCounted(board *gh.ProjectBoard, repoFilter string, cycleSet map[string]bool, priorInQueue map[string]bool) ([]gh.ProjectItem, int, int) {
	var deepFetchCandidates []gh.ProjectItem
	var deepFetched, periodicOnly int
	for i := range board.Items {
		if repoFilter != "" && board.Items[i].Repo != "" && board.Items[i].Repo != repoFilter {
			continue
		}
		// Pre-filter: skip items that haven't changed since the last poll cycle.
		// An item is eligible for deep-fetch evaluation if:
		//   (a) it is in cycleSet (an observer saw a relevant Store change), OR
		//   (b) it is a cleanup stage (checks local filesystem, not board state), OR
		//   (c) it has a bypass label (awaiting-review or rebase-needed need per-poll
		//       eval; fabrik:awaiting-ci does NOT — as of #1270 it is evaluated by the
		//       dedicated settleAwaitingCIScan, sourced from board.Items directly and
		//       independent of this pre-filter, so bypassing it here would only force a
		//       redundant deep-fetch with no functional benefit), OR
		//   (d) it has an expired CooldownAt (periodic re-evaluation gate has passed), OR
		//   (e) it is not yet recorded in the engine store (first poll / fresh startup).
		// Items with an active CooldownAt but no other signal are suppressed.
		item := board.Items[i]
		iKey := issueKey(item, e.defaultRepo())
		repo := itemOwnerRepoString(item, e.defaultRepo())
		// Single store lookup for this item, reused below by the terminal skip, the
		// cooldown check, and the paused-deep-fetch gate (#1379) — folded into one
		// call rather than three redundant e.store.Get calls per item per poll.
		// Safe to reuse after the TerminalFlagSet Apply below: that mutation only
		// touches the Terminal field, which none of the later reuses inspect.
		admitSnap, admitErr := e.store.Get(repo, item.Number)
		// An engine with no board cache has no listing path, so an item that skips the
		// deep fetch below would keep labels older than this poll's listing in the Store —
		// and the dispatch re-read (refreshDispatchItem, #2350) overlays the Store onto the
		// candidate. Apply the listing for items the Store already holds; unknown items stay
		// unrecorded so admission (e) is unchanged.
		if admitErr == nil && e.cache() == nil {
			e.store.Apply(itemstate.ShallowBoardItemUpdated{Repo: repo, Number: item.Number, Item: item})
		}
		// Terminal skip: skip items flagged terminal while still in the same cleanup
		// stage — external board activity (label-bot, PR comments, GitHub bookkeeping)
		// bumps updatedAt but Fabrik has nothing left to do for them.
		// item.Status == admitSnap.Status() guards against items that moved between two
		// cleanup stages: in that case we must process normally to update the store.
		if admitErr == nil {
			if admitSnap.IsTerminal() {
				if pst := stages.FindStage(e.cfg.Stages, item.Status); pst != nil && pst.CleanupWorktree && item.Status == admitSnap.Status() {
					continue // terminal + still in same cleanup stage: skip entirely
				}
				// Status changed (left cleanup or moved to a different cleanup stage) —
				// clear the flag and fall through.
				e.store.Apply(itemstate.TerminalFlagSet{
					Repo:     repo,
					Number:   item.Number,
					Terminal: false,
				})
				e.logf(item.Number, "poll", "terminal flag cleared (status drifted to %q)\n", item.Status)
			}
		}
		// periodicReeval is true when this poll admits the item only because its
		// periodic-re-eval cooldown expired. The paused deep-fetch skip below honours
		// it (#1944): see the comment there.
		var periodicReeval bool
		if !cycleSet[iKey] {
			stage := stages.FindStage(e.cfg.Stages, item.Status)
			isCleanup := stage != nil && stage.CleanupWorktree
			hasAwaitingLabel := hasLabel(item.Labels, "fabrik:rebase-needed") || hasLabel(item.Labels, "fabrik:awaiting-review") || hasLabel(item.Labels, "fabrik:auto-merge-enabled") || hasLabel(item.Labels, "fabrik:revalidate")
			var hasExpiredCooldown, notInStore bool
			if !isCleanup && !hasAwaitingLabel {
				if admitErr == nil {
					now := e.now()
					hasExpiredCooldown = admitSnap.HasExpiredCooldown(now)
					if admitSnap.HasActiveCooldown(now) && !hasExpiredCooldown {
						continue // within cooldown window: no change + no expired window
					}
				} else {
					// Item not yet recorded in the engine store (first poll or fresh startup):
					// let it through so the deep-fetch path can populate the store.
					notInStore = true
				}
			}
			if !isCleanup && !hasAwaitingLabel && !hasExpiredCooldown && !notInStore {
				continue // no state change, no bypass — skip this cycle
			}
			periodicReeval = hasExpiredCooldown
		}
		// An expired cooldown admits the item once: consume it now that the
		// pre-filter has acted on it (#2096, ADR 2096). Done for the cycleSet path
		// too, so an expiry coinciding with another admission reason is still used
		// up instead of re-admitting the item on the next poll.
		consumedExpired := e.consumeExpiredCooldowns(repo, item, admitSnap, admitErr)
		if !e.itemMayNeedWork(board.Items[i]) {
			if consumedExpired || cycleSet[iKey] {
				e.rearmPeriodicReEval(item)
			}
			continue
		}
		// Cleanup stages don't need comments or linked-PR data — skip FetchItemDetails
		// to avoid wasting GraphQL points on items that only need a worktree existence
		// check and a completion label.
		if st := stages.FindStage(e.cfg.Stages, board.Items[i].Status); st != nil && st.CleanupWorktree {
			e.logf(0, "poll", "skipping deep-fetch for cleanup-stage item #%d\n", board.Items[i].Number)
			deepFetchCandidates = append(deepFetchCandidates, board.Items[i])
			continue
		}
		// fabrik:paused means "a human must act before anything else happens" — that
		// should suppress the per-item FetchItemDetails cost too, not just dispatch
		// (#1379). Gated on !cycleSet[iKey], not on pause alone: item.Labels is always
		// this poll's live snapshot (refreshed by the probe/webhook path independent of
		// this gate), so removing fabrik:paused on GitHub is visible here on the very
		// next poll with no extra plumbing (R2/AC2). cycleSet[iKey] guards the case
		// where the item has genuinely changed (new comment, label mutation) — those
		// changes land in cycleSet via the mayNeedWork observer and must still fetch so
		// itemNeedsWork's human-comment-resume check (item.go) sees fresh item.Comments.
		// The item is still appended to deepFetchCandidates (unfetched) so downstream
		// consumers that only need list membership — runValidatePRTerminalAdvance's
		// merged-while-paused self-heal (ADR-056 D2) and settleRevalidateScan's FR-5
		// guarantee — are unaffected; only the FetchItemDetails call itself is skipped.
		//
		// A paused item admitted by the periodic re-evaluation reads its details
		// through the board cache (#1944, #2180): the cache's freshness rule sees a
		// human reply that a self-write baseline would otherwise have masked (the
		// issue comment total differs from the cached list), so the read costs
		// nothing while the cache is genuinely fresh and refetches once when it is
		// not. The retired #1944 backstop invalidated the cache by hand instead.
		if hasLabel(item.Labels, "fabrik:paused") && !cycleSet[iKey] {
			switch {
			case admitErr != nil:
				// Not yet in the store (first sighting): fall through and fetch once to
				// establish a baseline, mirroring the notInStore bypass in the pre-filter above.
			case periodicReeval && e.cache() != nil && !e.cache().IsPaused():
				// Fall through to the cached read below. Without a board cache every
				// read is live, so the #1379 skip is kept: there is no freshness rule
				// to make the read free.
			default:
				e.logf(0, "poll", "skipping deep-fetch for paused item #%d (no new activity)\n", board.Items[i].Number)
				deepFetchCandidates = append(deepFetchCandidates, board.Items[i])
				continue
			}
		}
		if c := e.cache(); c != nil && !c.IsPaused() && c.IsItemCacheFresh(board.Items[i].Repo, board.Items[i].Number, boardcache.EvidenceFromItem(&board.Items[i])) {
			e.logf(0, "poll", "reading details for #%d from cache\n", board.Items[i].Number)
		} else {
			e.logf(0, "poll", "deep-fetching details for #%d from GitHub\n", board.Items[i].Number)
		}
		// live-read-audited: board-cache-backed admission deep fetch: the cache writes a miss back itself and applyDeepFetched applies the rest
		if err := e.scopedReaderNamed("selectDeepFetchCandidates").FetchItemDetails(&board.Items[i]); err != nil {
			e.logf(0, "warn", "could not fetch details for #%d: %v\n", board.Items[i].Number, err)
			e.store.Apply(itemstate.DeepFetchFailed{
				Repo:   itemOwnerRepoString(board.Items[i], e.defaultRepo()),
				Number: board.Items[i].Number,
				At:     time.Now(),
			})
			// Re-arm when the item was admitted by an expiry consumed above OR by
			// cycleSet: a cycleSet entry is drained once per poll, and a slot-deferred
			// item (#2114) reaches here with its periodic-re-eval stamp skipped, so
			// without a cooldown nothing would ever re-admit it.
			if consumedExpired || cycleSet[iKey] {
				e.rearmPeriodicReEval(item)
			}
			// Skip appending to deepFetchCandidates.
			// The deep-fetch is retried at the item's next admission: the re-armed
			// periodic re-evaluation (githubRecheckInterval, which also bounds the
			// failure backoff in itemMayNeedWork), or any observer-driven change
			// (cycleSet) sooner.
			continue
		}
		admitRepo := itemOwnerRepoString(board.Items[i], e.defaultRepo())
		admitPreSnap, admitPreErr := e.store.Get(admitRepo, board.Items[i].Number)
		// Capture prior-poll merge-queue membership BEFORE ItemDeepFetched
		// overwrites it (ADR-058 D4 OQ-3 — the "left the queue" edge is otherwise lost).
		priorInQueue[iKey] = admitPreErr == nil && admitPreSnap.LinkedPR() != nil && admitPreSnap.LinkedPR().IsInMergeQueue
		e.applyDeepFetched(admitRepo, &board.Items[i])
		// After a successful deep-fetch, check if this item just became terminal.
		if isTerminalPredicate(board.Items[i].Labels, board.Items[i].Status, e.cfg.Stages) {
			if admitPreErr != nil || !admitPreSnap.IsTerminal() {
				e.logf(board.Items[i].Number, "poll", "terminal flag set\n")
			}
			e.store.Apply(itemstate.TerminalFlagSet{Repo: admitRepo, Number: board.Items[i].Number, Terminal: true})
		}
		deepFetchCandidates = append(deepFetchCandidates, board.Items[i])
		deepFetched++
		if periodicReeval {
			periodicOnly++
		}
	}
	if deepFetched > 0 {
		e.logf(0, "poll", "deep-fetched details for %d item(s)\n", deepFetched)
	}
	return deepFetchCandidates, deepFetched, periodicOnly
}

// activeDeepFetches is the deep-fetch count that counts as poll activity for the
// idle backoff (#2530, ADR 2530). An admission caused only by an expired
// periodic-re-eval cooldown (periodicOnly: not in cycleSet, no bypass label, not a
// cleanup stage, not a first sighting) is the safety net re-reading an unchanged
// item, not activity; a re-evaluation that acts shows up as a dispatch or as a
// Store change that puts the item in the next poll's cycleSet.
func (e *Engine) activeDeepFetches(deepFetched, periodicOnly int) int {
	if e.periodicActivityNarrowingOff.Load() {
		return deepFetched
	}
	return deepFetched - periodicOnly
}

// queuedRepoGroup is the Queued-column subset for a single owner/repo, preserving
// the board entry order of its members. ADR-059 D6 routes each group to its landing
// engine independently (isMergeQueueEnabled is a per-PR/per-repo signal).
//
// Since #1648, groupQueuedByRepoAndBase further splits each repo group by
// resolved base branch (R1): base and trainKey are populated by that function
// and empty on a bare groupQueuedByRepo result. One queuedRepoGroup with a
// populated base/trainKey is exactly one merge-train partition — its own
// independent trial identity, in-flight guard, and runaway-guard counter (see
// ADR-1648).
type queuedRepoGroup struct {
	repoKey  string // "owner/repo"
	base     string // resolved base branch for this partition (populated by groupQueuedByRepoAndBase only)
	trainKey string // mergeTrainKey(repoKey, base) (populated by groupQueuedByRepoAndBase only)
	items    []gh.ProjectItem
}

// groupQueuedByRepo collects board items in the holding (Queued) column and groups
// them by owner/repo. Within each repo group, members are ordered deterministically —
// ascending by (queueOrderTime, Number), so a member that moved into Queued first
// goes first, with issue number as the tie-break (#1833, ADR-1833, ADR-2246) — regardless
// of what order the underlying board-state source (in-memory cache map iteration, or
// direct GraphQL) hands items back in. This replaces the former flat cross-repo batch
// (which anchored the whole set on batch[0]'s repo and would shove repo B's items into
// repo A's trial branch — a latent multi-repo bug that per-repo grouping also hardens;
// ADR-059 D-3).
func groupQueuedByRepo(items []gh.ProjectItem, holdingStatus, defaultRepo string) []queuedRepoGroup {
	groups := groupQueuedItemsByRepoUnordered(items, holdingStatus, defaultRepo)
	sortQueuedGroupsByEntry(groups)
	return groups
}

// groupQueuedItemsByRepoUnordered is groupQueuedByRepo's filtering/grouping core,
// factored out so groupQueuedByRepoAndBase can partition by base branch before the
// deterministic sort is applied (sorting after partitioning is what keeps the
// ordering scoped within each (repo, base) partition — R4). Preserves first-seen
// repo order and whatever per-repo item order the input arrived in; callers that
// need a stable member order MUST sort afterward via sortQueuedGroupsByEntry —
// this function alone does not satisfy Requirement 1.
func groupQueuedItemsByRepoUnordered(items []gh.ProjectItem, holdingStatus, defaultRepo string) []queuedRepoGroup {
	var order []string
	byRepo := make(map[string][]gh.ProjectItem)
	for _, item := range items {
		if item.Status != holdingStatus {
			continue
		}
		// Never form a train around a closed or paused member. A poisoner that fails the
		// combined Validate even in isolation is ejected and (after MaxMergeTrainEjections)
		// paused, but ejectMember deliberately leaves it in the Queued column. Without this
		// guard it would be re-snapshotted into every subsequent batch — a "poison well" that
		// reds and bisects the train indefinitely and starves clean members from ever landing.
		// A closed issue in Queued (stale board entry) likewise has no PR to land. Paused ==
		// "manual intervention required"; both are excluded until a human resolves and unpauses.
		if item.IsClosed || hasLabel(item.Labels, "fabrik:paused") {
			continue
		}
		key := itemOwnerRepoString(item, defaultRepo)
		if _, seen := byRepo[key]; !seen {
			order = append(order, key)
		}
		byRepo[key] = append(byRepo[key], item)
	}
	groups := make([]queuedRepoGroup, 0, len(order))
	for _, key := range order {
		groups = append(groups, queuedRepoGroup{repoKey: key, items: byRepo[key]})
	}
	return groups
}

// queueOrderSkewTolerance is how far a GitHub move time may run ahead of the time
// this process observed the move before it is treated as implausible (clock skew)
// and ignored (#2246, ADR-2246, FR-007).
const queueOrderSkewTolerance = 30 * time.Second

// queueOrderTime is the time a Queued member is ordered by (#2246, ADR-2246):
// GitHub's own time for the move into the Status (atGitHub) when known and
// plausible, else the time this process observed the move (observed). A GitHub
// time orders moves seen together in one reconcile/probe pass by when they
// happened rather than by listing order. Zero atGitHub is unknown (direct-GraphQL
// path, the engine's own write, a payload without the time), never the epoch. A
// GitHub time more than queueOrderSkewTolerance after the observation is skew, not
// a move time, and falls back to the observation so a future timestamp cannot sort
// ahead of genuinely later moves. One helper serves the batch sort and the local
// API's train position so the two cannot drift.
func queueOrderTime(atGitHub, observed time.Time) time.Time {
	if atGitHub.IsZero() {
		return observed
	}
	if !observed.IsZero() && atGitHub.After(observed.Add(queueOrderSkewTolerance)) {
		return observed
	}
	return atGitHub
}

// sortQueuedGroupsByEntry sorts each group's items in place, ascending by
// (queueOrderTime, Number). Number is unique within a repo, so the comparator is
// total — the same input permutation always produces the same output order
// (#1833 AC1). GitHub times have one-second resolution, so moves inside one
// second tie and fall through to Number (ADR-2246). A zero-value order time (the
// direct-GraphQL GitHubAdapter path, which has no cheap durable "entered Queued"
// signal to populate it with — see ADR-1833) sorts before any non-zero time, so
// items sharing the zero value fall through entirely to Number ordering:
// deterministic, just not wait-time-ordered.
func sortQueuedGroupsByEntry(groups []queuedRepoGroup) {
	for i := range groups {
		items := groups[i].items
		sort.Slice(items, func(a, b int) bool {
			ta := queueOrderTime(items[a].StatusAtGitHub, items[a].StatusEnteredAt)
			tb := queueOrderTime(items[b].StatusAtGitHub, items[b].StatusEnteredAt)
			if !ta.Equal(tb) {
				return ta.Before(tb)
			}
			return items[a].Number < items[b].Number
		})
	}
}

// groupQueuedByRepoAndBase further partitions each of groupQueuedByRepo's
// per-repo groups by resolved base branch (baseBranchForItem, unchanged),
// producing one queuedRepoGroup per (repo, base) pair actually present among
// that repo's Queued members (#1648 R1). Folding this into the shared grouping
// function — rather than a second, separate partitioning step layered only
// inside routeQueuedGroup — means both consumers (handleMergeTrainBatch,
// settleQueuedReviewFindings) get correct per-partition results from one
// source of truth, mirroring ADR-1647's own precedent of avoiding a second,
// unsynchronized patch layer. This supersedes ADR-1647's exclusion: a
// non-default base: label member is now batched into its own partition
// instead of being excluded from batching entirely.
//
// Per-item cost is preserved exactly as before (R5), and strengthened: an item
// with no base: label (the overwhelming common case) is bucketed under the
// defaultPartitionBase sentinel — the empty string — without ever touching the
// repo's WorktreeManager or calling any git command. baseBranchForItem (which
// does need the WorktreeManager) is called only for items that actually carry a
// base: label. This matters beyond performance: unlike a per-item resolution
// cost, requiring wm.DefaultBaseBranch() to succeed just to form the *default*
// partition would make the entire repo's Queued batch fail closed on any
// transient git hiccup — a strictly worse failure mode than what this function
// replaces (nonDefaultBaseExclusion never touched wm for a no-label item
// either). See trialParams's doc comment in merge_train.go for the full
// partitionBase-vs-baseBranch split this sentinel is part of.
//
// One accepted, narrow consequence: an item with an explicit base: label whose
// value happens to equal the repo's actual default branch is NOT folded into
// the same partition as implicit-default members — it resolves to the real
// branch name (via baseBranchForItem) and gets its own, separately-keyed
// partition that happens to target the same branch. This is a batching
// inefficiency (two smaller trains instead of one combined one), never a
// correctness issue (AC2 cares about landing target, not partition count) —
// accepted in exchange for the default partition never depending on git at
// grouping time at all.
//
// A third fail-closed guard runs before either of the above, ahead of
// itemHasBaseLabel: an item whose board-cache entry has never been deep-fetched
// (CacheImpl.IsItemDeepFetched) carries no real Labels — a cold Store snapshot's
// Labels slice is empty, which is indistinguishable from a genuinely label-free
// item unless hydration is checked directly. Treating that absence as "no
// base: label" would silently pin the item to defaultPartitionBase regardless
// of its real base — the #1688/#1772 production defect (an integration PR
// opened against a protected default branch nine minutes before a human
// promotion gate could intervene). The check is per-item (never a global
// "cache is bootstrapped" flag, which is true the instant any item exists and
// says nothing about this one) and fails open when no CacheImpl is wired
// (e.cache() == nil): a GitHubAdapter-backed engine always reads live, full
// data, so there is no "unhydrated" state possible in that mode. An excluded
// item is simply left in Queued and picked up warm on a later poll once
// hydrated — no operator action required. See ADR-1772.
func (e *Engine) groupQueuedByRepoAndBase(items []gh.ProjectItem, holdingStatus, defaultRepo string) []queuedRepoGroup {
	var out []queuedRepoGroup
	for _, rg := range groupQueuedItemsByRepoUnordered(items, holdingStatus, defaultRepo) {
		var baseOrder []string
		byBase := make(map[string][]gh.ProjectItem)
		for _, item := range rg.items {
			if c := e.cache(); c != nil && !c.IsItemDeepFetched(rg.repoKey, item.Number) {
				e.logf(item.Number, "merge-train", "cache entry for #%d not yet hydrated (no deep-fetch recorded) — excluding from batching this poll, will retry\n", item.Number)
				continue
			}
			base := defaultPartitionBase
			if itemHasBaseLabel(item) {
				e.mu.Lock()
				wm, ok := e.worktreeManagers[rg.repoKey]
				e.mu.Unlock()
				if !ok {
					// Fail-closed (mirroring #1647's nonDefaultBaseExclusion
					// posture). handleMergeTrainBatch registers the manager first
					// (ensureQueuedBaseReposReady, #2250), so this is reached only
					// when that clone failed or has not finished — or by a caller
					// that ran before it in the same poll (settleQueuedReviewFindings).
					// Not "unreachable": after a restart nothing else registers a
					// repo whose only open items are Queued.
					e.logf(item.Number, "merge-train", "WorktreeManager not yet registered for %s — excluding #%d from batching this poll, will retry\n", rg.repoKey, item.Number)
					continue
				}
				resolved, berr := e.baseBranchForItem(item, wm)
				if berr != nil {
					e.logf(item.Number, "merge-train", "cannot resolve base branch for #%d: %v — excluding from batching this poll\n", item.Number, berr)
					continue
				}
				base = resolved
			}
			if _, seen := byBase[base]; !seen {
				baseOrder = append(baseOrder, base)
			}
			byBase[base] = append(byBase[base], item)
		}
		for _, base := range baseOrder {
			out = append(out, queuedRepoGroup{
				repoKey:  rg.repoKey,
				base:     base,
				trainKey: mergeTrainKey(rg.repoKey, base),
				items:    byBase[base],
			})
		}
	}
	// Sort within each (repo, base) partition, ascending by (queueOrderTime, Number) —
	// #1833. Applied after partitioning so ordering never crosses a partition boundary
	// (ADR-1648 R4). Skippable only via mergeTrainQueueSortDisabledForTest, a narrow
	// production-code seam that lets a sim scenario reproduce the pre-#1833 churn (an
	// unsorted batch selection differing across polls) and then demonstrate it gone —
	// AC3's "shown non-vacuous by neutralising the sort". Never disabled outside tests.
	if !e.mergeTrainQueueSortDisabledForTest {
		sortQueuedGroupsByEntry(out)
	}
	return out
}

// handleMergeTrainBatch is the ADR-059 D6 "one board column, two landing engines"
// composition point: the single convergence owner (ADR-056 — no parallel scanner) that
// picks the landing engine per repo for the current Queued batch. Each poll it groups
// the Queued snapshot by owner/repo and routes each group by the poll-native
// isMergeQueueEnabled signal (FR-1/FR-3 precedence):
//
//  1. Native merge queue present (MergeQueue != "off" && LinkedPRIsMergeQueueEnabled) →
//     ADR-058 enqueue path (GitHub batches), regardless of merge_train. checkAutoMergeConvergence
//     then drains each enqueued item Queued → Done. Queue always wins (a direct/train merge on a
//     queue-required branch returns HTTP 405).
//  2. Else (merge_train: on, which is the only way items reach Queued) → the ADR-059 internal
//     merge train: one per-repo worker builds a trial branch, runs combined Validate, and lands
//     members Queued → Done.
//
// Both engines drain the same Queued column and advance their members to Done on land; only
// who batches differs.
func (e *Engine) handleMergeTrainBatch(ctx context.Context, board *gh.ProjectBoard) {
	hs := holdingStage(e.cfg)
	if hs == nil {
		return
	}
	e.ensureQueuedBaseReposReady(ctx, board.Items, hs.Name)
	// The train's reroutes and landings move board Status, which needs a project
	// ID; with none known the batch is deferred to a later poll (#2396).
	projectID, pidErr := e.writeProjectID(board)
	if pidErr != nil {
		return
	}
	for _, g := range e.groupQueuedByRepoAndBase(board.Items, hs.Name, e.defaultRepo()) {
		e.routeQueuedGroup(ctx, g, projectID)
	}
}

// routeQueuedGroup applies the FR-1 per-(repo,base) engine selection to a single
// merge-train partition's Queued subset: queue-enabled items take the ADR-058
// enqueue path (per item), the remainder form one internal-train batch (per
// partition) dispatched to a single worker. Runs in the poll goroutine; the
// enqueue is a per-item GitHub mutation idempotent via fabrik:auto-merge-enabled.
//
// Since #1648, g is already scoped to one (repo, base) partition by
// groupQueuedByRepoAndBase — every item in g.items has already resolved to
// g.base, so there is nothing left here to exclude for a non-default base
// (ADR-1647's exclusion, which this supersedes): a base:<branch> member is
// batched into its own partition's trial rather than skipped.
func (e *Engine) routeQueuedGroup(ctx context.Context, g queuedRepoGroup, projectID string) {
	var trainCandidates []gh.ProjectItem
	for _, item := range g.items {
		// Precedence rule 1 (FR-3): native merge queue present → ADR-058 enqueue path.
		if e.cfg.MergeQueue != "off" && item.LinkedPRIsMergeQueueEnabled {
			// Idempotency: an item already carrying the label is mid-convergence — the
			// convergence monitor owns it. Don't re-enqueue.
			if hasLabel(item.Labels, "fabrik:auto-merge-enabled") {
				continue
			}
			// Signal source is poll-native (FR-1): the linked-PR number and head SHA come from
			// the GraphQL-populated item fields, never a REST re-fetch. On a cache miss, skip
			// this item this poll and retry next — enqueue needs the head SHA for the expected-OID guard.
			if item.LinkedPRNumber == 0 || item.LinkedPRHeadSHA == "" {
				e.logf(item.Number, "merge-train", "queue-enabled item missing poll-native linked-PR state (number=%d, headSHA=%q) — skipping enqueue this poll, will retry\n", item.LinkedPRNumber, item.LinkedPRHeadSHA)
				continue
			}
			owner, repo := itemOwnerRepo(item, e.defaultRepo())
			if _, err := e.enqueueForQueue(owner, repo, item, item.LinkedPRNumber, item.LinkedPRHeadSHA); err != nil {
				e.logf(item.Number, "warn", "enqueue from Queued handler failed: %v — will retry next poll\n", err)
			}
			continue
		}
		// Precedence rule 2 (FR-3): else the internal merge train.
		trainCandidates = append(trainCandidates, item)
	}

	// #2047: after a landing moved this partition's base, send still-Queued members whose
	// merge with the new base genuinely conflicts back to their own conflict path before a
	// trial is spent on them. Only while no worker owns the partition (ADR-1208 ownership
	// rule); a signal that arrives mid-flight simply waits for the worker to exit.
	if _, inFlight := e.mergeTrainInFlight.Load(g.trainKey); !inFlight && e.hasTrainLanded(g.trainKey) {
		landed := e.takeTrainLanded(g.trainKey)
		if e.trainValidateFn == nil { // no real git under the unit-test seam, like base-SHA pinning
			trainCandidates = e.invalidateConflictingQueued(g, projectID, landed, trainCandidates)
		}
	}

	if len(trainCandidates) == 0 {
		return
	}
	trainItems := trainCandidates
	// FR-4: cap the internal-train batch to the first N items by entry order (ADR-059 D2),
	// applied PER (repo, base) partition. Log the truncation explicitly so operators can
	// see it — never silent.
	if maxBatch := e.effectiveMaxBatchSize(); len(trainItems) > maxBatch {
		e.logf(0, "merge-train", "batch capped for %s: %d Queued item(s) exceed max_batch_size=%d — landing first %d by entry order\n", g.trainKey, len(trainItems), maxBatch, maxBatch)
		trainItems = capBatch(trainItems, maxBatch)
	}
	// Hook 2: pre-dispatch runaway guard check (ADR-059 D8), scoped to this
	// partition's own trainKey (R2) — one base's runaway must not pause another
	// base's healthy members (AC5). Handles beyond-cap Queued members that the
	// in-flight worker couldn't reach during Hook 1 (one-poll-cycle gap). Uses
	// the uncapped g.items (restricted to trainCandidates — queue-enabled items
	// are never this guard's concern) so all of this partition's Queued members
	// are paused, not just the batch cap.
	if count, tripped := e.isRunawayTripped(g.trainKey); tripped {
		owner, repo := parseOwnerRepo(g.repoKey)
		e.logf(0, "merge-train", "runaway guard already tripped for %s (%d trial(s)) — pausing %d Queued member(s) before dispatch\n", g.trainKey, count, len(trainCandidates))
		e.fireRunawayGuard(ctx, owner, repo, g.base, trainCandidates, count)
		return
	}
	// Log the batch snapshot only when its composition changed since the last emission
	// for this partition — routeQueuedGroup runs every poll cycle for as long as a batch
	// sits in Queued (e.g. the full CI-wait duration), and an unchanged composition would
	// otherwise repeat the same full-title line every cycle.
	sig := mergeTrainBatchSignature(trainItems)
	if prev, ok := e.mergeTrainBatchSnapshotSeen.Load(g.trainKey); !ok || prev.(string) != sig {
		var parts []string
		for _, item := range trainItems {
			parts = append(parts, fmt.Sprintf("#%d %q", item.Number, item.Title))
		}
		e.logf(0, "merge-train", "batch snapshot for %s: %d item(s) — %s\n", g.trainKey, len(trainItems), strings.Join(parts, ", "))
		e.mergeTrainBatchSnapshotSeen.Store(g.trainKey, sig)
	}
	e.dispatchMergeTrainWorker(ctx, trainItems, projectID, g.base)
}

// mergeTrainBatchSignature returns an order-independent signature for a Queued batch's
// item composition (sorted item numbers, comma-joined). Used to dedupe the batch-snapshot
// log line across poll cycles when membership and count are unchanged — a reordering of
// the same members (GraphQL item order is not guaranteed stable) must not re-trigger it.
func mergeTrainBatchSignature(items []gh.ProjectItem) string {
	nums := make([]int, len(items))
	for i, item := range items {
		nums[i] = item.Number
	}
	sort.Ints(nums)
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

func gitRevParse(dir, ref string) (string, error) {
	cmd := exec.Command("git", "rev-parse", ref)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// refreshCacheForPoll is the poll's per-cycle cache refresh: a paused cache is
// left to FetchProjectBoard's GitHub fall-through, a bootstrapped one is
// refreshed by the probe loop, and a virgin one is seeded by BootstrapFromProbe.
func (e *Engine) refreshCacheForPoll(c *boardcache.CacheImpl) {
	switch {
	case c.IsPaused():
		// Paused: FetchProjectBoard below falls through to GitHub directly.
	case c.IsBootstrapped():
		// Bootstrapped: use probe-driven refresh (avoids full shallow fetch cost).
		// A known project ID alone is not "bootstrapped" (#2411): since #2396 the
		// startup board fetch records it even from an empty board, and treating
		// that as bootstrapped skipped BootstrapFromProbe for good, so every item
		// was deep-fetched one by one as the probe discovered it. With an empty
		// Store, BootstrapFromProbe (Store.Reset) has nothing to wipe.
		e.noteBoardItems()
		e.setPollStep("probe and deep fetch")
		e.runProbeAndDeepFetch(c)
	default:
		// Virgin: probe bootstrap (~250 nodes vs ~2350 for full shallow fetch).
		probeItems, projectID, refreshErr := e.scopedClientNamed("refreshCacheForPoll").ProbeProjectBoard(e.cfg.Owner, e.cfg.Repo, e.cfg.ProjectNum, e.cfg.OwnerType)
		if refreshErr != nil {
			e.logf(0, "cache", "initial board probe failed (using empty cache): %v\n", refreshErr)
		} else if projectID != "" && len(probeItems) > 0 {
			e.noteBoardItems()
			c.BootstrapFromProbe(probeItems, projectID)
			e.seedTerminalFromProbeItems(probeItems)
		} else if projectID != "" {
			// Probe succeeded but returned 0 items. Leave the cache virgin and probe
			// again next poll rather than bootstrapping with an empty store (which
			// would cause every real item to be treated as "new" and deep-fetched on
			// the next cycle). Whether the zero is a genuinely empty board or a
			// transient indexer fault is decided by observeZeroItemPoll (#1894): a
			// never-populated board that stays empty is concluded empty with one
			// log line; a board that held items before keeps the warning.
			if e.observeZeroItemPoll() {
				e.logfThrottled("cache-bootstrap-deferred", 0, "cache", "initial board probe returned 0 items — deferring bootstrap to next poll\n")
			}
		}
	}
}
