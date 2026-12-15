package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/handarbeit/fabrik/boardcache"
	gh "github.com/handarbeit/fabrik/github"
	"github.com/handarbeit/fabrik/internal/appwebhook"
	"github.com/handarbeit/fabrik/internal/githubauth"
	"github.com/handarbeit/fabrik/internal/itemstate"
	"github.com/handarbeit/fabrik/internal/localapi"
	"github.com/handarbeit/fabrik/internal/selfupgrade"
	"github.com/handarbeit/fabrik/internal/workerenv"
	"github.com/handarbeit/fabrik/internal/workspace"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tui"
)

type Config struct {
	WorkspaceRoot              string // resolved workspace_root value (flag > FABRIK_WORKSPACE_ROOT > config.yaml); empty = <bed>/.fabrik. Relative values resolve against the bed (#2470)
	Owner                      string
	Repo                       string
	ProjectNum                 int
	OwnerType                  string
	User                       string
	Token                      string
	Version                    string
	StartReason                string // why this process started ("fresh start", "SIGHUP restart", …), shown in the fabrik.log banner (#2094); empty renders as unknown
	Yolo                       bool
	AutoUpgrade                bool
	GitSSH                     bool
	PollSeconds                int
	RetryBackoff               time.Duration // Delay before re-dispatching a stage after an incomplete attempt; independent of PollSeconds (#1831). Zero = unset → falls back to githubRecheckInterval (see retry_backoff.go). The CLI always sets it.
	MaxConcurrent              int
	MaxRetries                 int
	MaxSliceRetries            int                 // Max turn-cap preemption ("slice") cycles per stage before pausing (default 10; #1199) — bounds a non-converging job independently of MaxRetries, which counts only genuine failures
	MaxResumeFailures          int                 // Max consecutive failed --resume attempts for one (issue, stage) session before discarding the session pointer and cold-starting (default 2; #1414) — independent of MaxRetries, mirroring the fabrik:claude-limit StageAttempted-without-StageRetryIncremented exemption
	MaxToolsDeniedRetries      int                 // Max consecutive tool-permission-denial exits per stage before pausing (default 3; #1523) — bounds a non-converging permission misconfiguration independently of MaxRetries, mirroring the fabrik:claude-limit StageAttempted-without-StageRetryIncremented exemption
	ReviewWaitTimeout          time.Duration       // How long to wait for PR reviewers before auto-advancing anyway (default 15m)
	ReconcileInterval          time.Duration       // Reconcile ticker cadence (0 = use lightReconcileInterval default of 3m)
	MaxReviewCycles            int                 // Max review re-invocation cycles per issue before pausing (default 5)
	ChannelHeldMax             int                 // per-subscriber bound on events held for the MCP channel push while no session is attached (default 200; oldest dropped with a notice; #1968)
	RetryStarvedThreshold      time.Duration       // how long a due stage retry may go undispatched before a retry-starved channel event (default 5m; #2170, docs/state-machine.md §7.14). Never below 2 × the poll interval.
	ItemWedgedThreshold        time.Duration       // how long a gate may hold an item with no worker dispatched or queued before an item-wedged channel event (default 10m; #2170). Never below 2 × the poll interval.
	CacheDivergenceWindow      time.Duration       // how recent an engine label/column write must be for a reverting reconcile, deep fetch or probe to be reported as cache-divergence (default 5m; #2170)
	StallThreshold             time.Duration       // how long an item may show no observable progress (no worker activity, no status or label change) before the local read API classifies it stalled (default 30m; #1967, docs/state-machine.md §7.9). Zero disables stall classification.
	CIWaitTimeout              time.Duration       // CI-gate liveness-stall dwell: how long CI may show no observable progress before pausing (default 30m; ADR-1410 — no longer a total-wait bound, see CIBackstopTimeout)
	ClaudeAuthProbeInterval    time.Duration       // Gap between probe invocations while the Claude authentication hold stands (default 5m; #2642)
	MergeStateUnknownTimeout   time.Duration       // How long a PR's merge state may stay continuously unknown (mergeable=null / mergeable_state=unknown) at the merge gate before the item is paused (default 30m; #2302)
	CIBackstopTimeout          time.Duration       // Absolute cap on how long an item may sit in fabrik:awaiting-ci under any classification, bounding per-poll cost independent of CI duration (default 4h; ADR-1410, R5)
	ReviewStatus               bool                // review_status: publish the fabrik/review commit status for every stage that waits for reviews (#2471, ADR 2471); a stage's own review_status overrides it
	RequiredStatusContexts     map[string][]string // Per "owner/repo" required status/check-run context names the ci-gate must confirm success on before clearing (ADR-933); unconfigured repos = no behavior change
	PostPushDwell              time.Duration       // How long to wait after a PR push before clearing CI gate as 'no CI configured' (default 90s)
	MaxCiFixCycles             int                 // Max CI-fix re-invocation cycles per issue before pausing (default 5)
	MaxRebaseCycles            int                 // Max rebase re-invocation cycles per issue before pausing (default 3)
	MaxEnqueueCycles           int                 // Max merge-queue re-enqueue cycles per issue before pausing (default 5; ADR-058 D4)
	ConvergenceBudget          time.Duration       // Wall-clock budget for post-Validate yolo convergence (default 30m; 0 = disabled, waits indefinitely)
	AutoMergeStrategy          string              // Merge method for enablePullRequestAutoMerge: MERGE, SQUASH, or REBASE (default MERGE)
	MergeQueue                 string              // Merge queue routing for yolo path: "auto" (enqueue when repo uses merge queue) or "off" (skip enqueue)
	MergeTrain                 string              // Fabrik-internal merge train: "on" (advance yolo Validate completions to Queued) or "off" (default; existing auto-merge path unchanged)
	StatusLineField            string              // Name of the display-only ProjectV2 text field the engine writes a one-line status to (#2048); "" = feature off
	LastActivityField          string              // Name of the display-only ProjectV2 date field holding the date of the last job start/completion (#2049); "" = off
	LastRunField               string              // Name of the display-only ProjectV2 text field holding a one-line summary of the last finished job (#2049); "" = off
	SingletonCatchUp           string              // Merge-train singleton catch-up: "merge" (default; merge the pinned base into a behind singleton's own branch, #2044) or "off" (build a trial branch instead)
	MergeTrainOverlapIgnore    []string            // Path globs (internal/pathglob) excluded from the merge-train batch overlap check; nil = every path counts (#2047)
	MaxMergeTrainEjections     int                 // Max merge-train ejections before pausing a member (default 3; ADR-059)
	MaxBatchSize               int                 // Max Queued items snapshotted into one merge-train batch (0 = derive default 5; ADR-059 D4/D-f)
	MaxBisectValidations       int                 // Max combined validations per red batch before the one-at-a-time fallback (0 = derive 2·⌈log₂(MaxBatchSize)⌉+1; ADR-059 D4/D-f)
	MaxTrainRebaseCycles       int                 // Max main-moved rebase+revalidate cycles per merge-train batch before dissolving (0 = default 3; ADR-059 D5)
	FixRoundSlots              int                 // Reserved worker slots, on top of MaxConcurrent, usable only by review/CI-fix/rebase reinvokes (0 = disabled; #2490, ADR 2490)
	PeriodicReEvalInterval     time.Duration       // Safety-net (periodic-re-eval) interval while webhook ingestion is reliable for the repo; 0 = auto (30m) (#2532, ADR 2532)
	MaxStageDispatches         int                 // Max dispatches of one stage of one item per episode before pausing (0 = disabled; cmd applies the default of 25; #2395, ADR 2395)
	MaxTrainAutoRepairAttempts int                 // Red-singleton auto-repair attempts per member per base SHA (0 = disabled, pause as before; cmd applies the default of 1; #2045, ADR-2045)
	MaxTrainTrialsPerWindow    int                 // Runaway guard: max trial-branch creations with zero successful lands before pausing all Queued members (0 = default 20; ADR-059 D8)
	TrainTrialWindowDuration   time.Duration       // Runaway guard: rolling window over which MaxTrainTrialsPerWindow is measured (0 = default 60m; ADR-059 D8)
	MaxCommentCyclesPerWindow  int                 // Comment-processing circuit breaker: max non-advancing comment-processing invocations per issue before pausing (0 = default 10; #1089)
	CommentCycleWindow         time.Duration       // Comment-processing circuit breaker: rolling window over which MaxCommentCyclesPerWindow is measured (0 = default 30m; #1089)
	MaxNoOpCommentCycles       int                 // Success-agnostic comment-processing circuit breaker: max consecutive no-progress comment-processing invocations per issue+stage before pausing, regardless of whether each invocation itself exited successfully. Deliberately higher than MaxReviewCycles's default — see effectiveMaxNoOpCommentCycles (0 = default 10; #1555, sibling of #1089/#1382)
	KillGraceSigInt            time.Duration       // Grace window after SIGINT before SIGTERM (default 10s; 0 = skip SIGINT step)
	KillGraceSigTerm           time.Duration       // Grace window after SIGTERM before SIGKILL (default 10s)
	DrainDeadline              time.Duration       // Bound on a clean stop's worker drain, covering both the kill escalation and the shutdown pause-write phase (default 30s; ADR-1393). <= 0 falls back to the default in drainDeadline() — unlike kill_grace, a clean stop has no "0 = wait forever" mode.
	ClaudeWaitDelay            time.Duration       // How long to wait after Claude exits before giving up on pipe drain and recovering output (default 30s)
	WorkerStaleTimeout         time.Duration       // How long a worker heartbeat can be stale before PID-liveness is checked (default 5m; must be > HeartbeatInterval×2)
	DebugOutput                bool
	SymlinkEnv                 bool
	WorktreeBoundaryAudit      bool
	PluginDir                  string
	PluginDirs                 []string // additional workflow plugin directories, loaded after the base plugin (ADR 2136)
	Stages                     []*stages.Stage
	Webhooks                   bool
	WebhookPort                int
	WebhookEvents              []string
	// EventSource selects the ingestion transport: EventSourcePoll (default,
	// "" or "poll"), EventSourceDirect or EventSourceTailscale (both App-auth
	// only). Deliberately a separate axis from Webhooks above. "hookdeck" was
	// removed in v0.0.92 and is refused (RefuseHookdeckEventSource, ADR 2477).
	// The engine itself supports several transports at once (ingestTransport,
	// #2351). See engine/github_app_auth.go.
	EventSource string
	// LegacyScrubEnvNames are the variable names a leftover Hookdeck setting
	// (hookdeck_api_key_env / hookdeck_webhook_secret_env, FABRIK_HOOKDECK_*_ENV,
	// the removed --hookdeck-*-env flags) points at. Hookdeck itself is gone
	// (ADR 2477); the names are only fed to workerenv.Resolve so a custom-named
	// leftover secret is still scrubbed from worker environments.
	LegacyScrubEnvNames []string
	// DirectListen is the host:port the direct App webhook transport binds
	// (EventSource == EventSourceDirect; required then). The daemon speaks
	// plain HTTP: bind loopback and let the fronting tunnel or proxy terminate
	// TLS. AppWebhookPath is the URL path served ("" = DefaultAppWebhookPath).
	// AppWebhookSecretEnv names the variable holding the App's webhook secret
	// ("" = DefaultAppWebhookSecretEnv). See ADR 2142.
	DirectListen        string
	AppWebhookPath      string
	AppWebhookSecretEnv string
	// ReplayFailedDeliveries enables the delivery replay pass of a direct or tailscale
	// App webhook receiver (#2144, ADR 2144): on startup (and on a transport
	// reconnect signal) the engine asks GitHub to redeliver App webhook
	// deliveries that failed while it was not receiving. cmd resolves the
	// default (true); the zero value is off, so NewWithDeps engines never
	// replay. Ignored for event sources other than direct/tailscale.
	ReplayFailedDeliveries bool
	// ResumeAfterCleanStop enables the startup resume of issues paused by a
	// daemon clean stop (#2486, ADR 2486). cmd resolves the default (true); the
	// zero value is off, so NewWithDeps engines never resume unless a test opts in.
	ResumeAfterCleanStop bool
	// TailscaleHostname / TailscaleAuthKeyEnv / TailscaleStateDir configure
	// event_source: tailscale (#2143, ADR 2143): the embedded tsnet node's
	// hostname (required), the *name* of the variable holding its tagged
	// pre-approved auth key ("" = DefaultTailscaleAuthKeyEnv; needed only until
	// node state exists) and the node's state directory ("" =
	// DefaultTailscaleStateDir). AppWebhookPath and AppWebhookSecretEnv are
	// shared with the direct transport.
	TailscaleHostname        string
	TailscaleAuthKeyEnv      string
	TailscaleStateDir        string
	ProjectStatusPollSeconds int           // Layer 2 status-only sweep cadence in seconds; default 15 s (gate runs every poll cycle; field retained for config compatibility)
	JanitorIntervalHours     int           // Periodic worktree janitor cadence in hours; 0 disables the janitor (default 1)
	LogRetentionDays         int           // Log files older than this many days are pruned; 0 disables age-based pruning (default 14)
	LogMaxBytes              int64         // Total size cap for .fabrik/logs/; oldest files deleted first after age prune; 0 disables (default 2 GiB)
	SessionRetentionDays     int           // .session files older than this many days are pruned; 0 disables age-based pruning (default 14)
	ArchiveAfter             time.Duration // Grace period since stage:<Done>:complete was applied before a Done item is archived (default 168h = 1 week; ADR-068)
	ArchiveDone              string        // "on" (default) or "off" to fully disable Done-item auto-archival (also FABRIK_ARCHIVE_DONE; ADR-068)
	GHESHost                 string        // GitHub Enterprise Server hostname (e.g. "github.example.com"); "" (default) = github.com, byte-identical to pre-GHES behavior (also FABRIK_GHES_HOST; ADR-1391)
	// GitHubAppID, GitHubAppPrivateKeyPath, and GitHubAppInstallationID
	// together configure a GitHub App installation as a second, co-equal
	// authentication path alongside Token (#1713) — compat-mode only,
	// consuming an App ID + private key + installation ID that already
	// exist (an operator has already created and installed the App by
	// whatever means). All three must be set together or none at all
	// (enforced at startup — see validateGitHubAppConfig); the zero value
	// (all unset, the default) means PAT mode, byte-identical to pre-#1713
	// behavior. Also FABRIK_GITHUB_APP_ID / FABRIK_GITHUB_APP_PRIVATE_KEY_PATH
	// / FABRIK_GITHUB_APP_INSTALLATION_ID and their config.yaml equivalents.
	// See engine/github_app_auth.go and adrs/1713-engine-github-app-auth.md.
	GitHubAppID             int64
	GitHubAppPrivateKeyPath string
	GitHubAppInstallationID int64
	// NoBrowser suppresses githubauth's guided-install browser-open
	// (Options.NoBrowser) when App auth's non-pinned discovery path is
	// reached. Defaults to true (suppressed) for the engine — unlike
	// Pruefer's own NoBrowser, whose default is false because its
	// first-run setup flow makes an automatic browser-open the point. A
	// long-running daemon is frequently headless, containerized, or on a
	// remote box, so opening a browser must be opt-in here (#1763, R2).
	// Also --no-browser / FABRIK_NO_BROWSER / config.yaml's no_browser
	// (AC2, re-enables it). See engine/github_app_auth.go.
	NoBrowser bool
	// ReadyCh is closed once Run() has registered signal handlers. Tests use
	// this to avoid sending SIGINT before signal.Notify is installed.
	ReadyCh chan struct{}
	// PollControlFile enables the bed-only poll hold/trigger seam (#1978,
	// ADR-1978) when non-empty: the path of the control file the live e2e
	// harness writes. TEST-ONLY — set solely from FABRIK_TEST_POLL_CONTROL by
	// cmd/root.go, with no flag, no YAML key and no documentation; empty (the
	// production state) leaves the poll loop untouched.
	PollControlFile string
	// TestFaults is the raw FABRIK_TEST_FAULTS value (#2427, ADR 2427-b):
	// TEST-ONLY, env only, honoured only with PollControlFile also set.
	TestFaults string
}

// EventSource values and defaults for the App-auth-only ingestion transports.
// "hookdeck" was removed in v0.0.92 (ADR 2477) and is refused at startup.
const (
	EventSourcePoll   = "poll"
	EventSourceDirect = "direct"
	// EventSourceTailscale is the embedded Tailscale Funnel receiver (#2143).
	EventSourceTailscale = "tailscale"

	DefaultEventSource = EventSourcePoll

	// DefaultAppWebhookPath / DefaultAppWebhookSecretEnv are event_source:
	// direct's defaults (#2142). The secret variable name is the one App
	// webhook secret but is a separate constant so the two
	// transports' keys stay uncoupled.
	DefaultAppWebhookPath      = "/webhook"
	DefaultAppWebhookSecretEnv = "FABRIK_GITHUB_WEBHOOK_SECRET"

	// DefaultTailscaleAuthKeyEnv / DefaultTailscaleStateDir are event_source:
	// tailscale's defaults (#2143). The state dir is relative to the fabrik dir.
	DefaultTailscaleAuthKeyEnv = "FABRIK_TS_AUTHKEY"
	DefaultTailscaleStateDir   = ".fabrik/state/tailscale"
)

// cloneCall coordinates concurrent bare-clone attempts for the same repo.
// The first caller to store one in cloneInFlight performs the clone; subsequent
// callers wait on done and share the result.
type cloneCall struct {
	done chan struct{} // closed when clone completes (success or failure)
	dir  string        // bareDir on success; empty on failure
	err  error         // clone error on failure; nil on success
	// ownerKey identifies the item (issueKey format, "owner/repo#N") that owned
	// a *failed* clone attempt. Set only on failure, before done is closed, so
	// it's safely visible to waiters via the channel-close happens-before edge.
	// It is the identity half of the retry-boundary gate (ADR-1543): a failed
	// entry is only ever cleared by a caller whose own issueKey matches
	// ownerKey and whose own (already-fetched) Labels no longer carry
	// fabrik:paused — i.e. the specific item that owned the failure, redispatched
	// after an operator has cleared the pause. See ensureRepoReady and
	// ensureSpawnTargetReady.
	ownerKey string
}

type Engine struct {
	cfg                                Config
	client                             GitHubClient
	releaseClient                      GitHubClient                                    // always github.com, regardless of cfg.GHESHost — Fabrik's own self-upgrade release lives on github.com/handarbeit/fabrik, never on a customer's GHES instance (see checkReleaseUpgrade). Equal to client whenever no GHES host is configured (including all NewWithDeps-constructed test engines), so this is a no-op on the default path.
	hostClient                         *gh.Client                                      // same host as client, concretely typed; used by the GHES-only startup version-floor preflight (checkGHESVersionFloor), which needs FetchInstalledVersion and isn't worth adding to the GitHubClient interface for one startup-only call, and by checkAppInstallationCoverage (#1142), which needs a live installation token via Token() for the R5 App-mode coverage check. nil outside New() (e.g. NewWithDeps-constructed test engines); checkGHESVersionFloor is a standalone function tested directly against a *gh.Client, not through the Engine.
	appIdent                           *appIdentity                                    // App-mode identity (bot login, bot user ID, lock ID) resolved once in New() (#1893); nil in PAT mode. Read via appID() — never assign after Run() starts.
	replayAPIOverride                  appwebhook.HookDeliveryAPI                      // test seam: stands in for ghAppAuth as the delivery-log API (#2144); set only by SetReplayAPIForTest.
	livenessWaitOverride               func(ctx context.Context, d time.Duration) bool // test seam: stands in for the route-liveness controller's sleep (#2452); set only by SetLivenessWaitForTest.
	liveness                           *appwebhook.Liveness                            // webhook route liveness controller (#2452, ADR 2452; direct and tailscale); nil without App auth and an intake.
	replayWaitOverride                 func(ctx context.Context, d time.Duration) bool // test seam: stands in for the replayer's sleep (start grace, follow-up delay); set only by SetReplayWaitForTest.
	replayBuilt                        func(*appwebhook.Replayer)                      // test seam: called with every replayer newDeliveryReplayer builds, so a test guard can await its goroutines (#2447); nil in production.
	replayer                           *appwebhook.Replayer                            // App webhook receiver delivery replay (#2144, ADR 2144; direct and tailscale); nil unless Config.ReplayFailedDeliveries and App auth. Set in startDirectTransport / startTailscaleTransport before the transport can signal a reconnect.
	ghTokenFreshen                     func(minRemaining time.Duration) (bool, error)  // test seam for R4 (#2660): stands in for ghAppAuth.EnsureFresh in workerGHToken.
	appTokenFile                       string                                          // path of the installation-token file setUpAppGitCredential maintains (#2660); "" until it has been set up this run. workerGHToken rewrites it after a spawn-time refresh.
	shimDisabledForTest                bool                                            // test seam (SC-006, #2660): skips installing the gh shim and its PATH entry.
	ghAppAuth                          *githubauth.Reconciler                          // non-nil only when Config.GitHubApp* fields configure App-auth (#1713); nil in PAT mode (the default). Run() starts and, on shutdown, joins its refresh-loop goroutines when non-nil — see poll.go's Run().
	appGitHTTPS                        *bool                                           // the HTTPS-vs-SSH git decision made once in New() under App auth (#1860, ADR 1860); feeds both the grant requirement and Run()'s credential injection. nil = not decided (engines built outside New()), which is NOT "SSH": appGitUsesHTTPS() falls back to one live read.
	skillResolver                      *skillResolver                                  // resolves stage skill references against the loaded plugin dirs (ADR 2137); nil on NewWithDeps engines, where references pass through unchanged.
	readClient                         boardcache.ReadClient                           // read-only GitHub calls; may be CacheImpl or GitHubAdapter
	claude                             ClaudeInvoker
	statusField                        *gh.StatusField
	boardProjectID                     string // the project id of the last polled board (guarded by mu); the overseer's advance uses it when no boardcache is wired
	projectIDUnknownLogged             bool   // a project-ID-unknown episode has been logged (guarded by projectIDEpisodeMu, #2396)
	projectIDEpisodeMu                 sync.Mutex
	projectIDWriteGuardDisabledForTest atomic.Bool                 // neutralises writeProjectID/fillBoardProjectID (#2396)
	worktreeManagers                   map[string]*WorktreeManager // key: "owner/repo"; one WM per discovered repo
	fabrikDir                          string                      // directory containing .fabrik/ (always os.Getwd() at startup)
	ws                                 workspace.Layout            // where worktrees, clones, sessions, logs and debug live (#2470); zero = in-bed default, see layout()
	mu                                 sync.Mutex
	store                              *itemstate.Store         // per-item engine state (locks, invocation outcomes, deep-fetch, CI-gate); see ADR-036
	totalTokens                        TokenUsage               // accumulated token usage since process start
	lastReportedCost                   float64                  // cost at last [stats] report; skip repeat prints when unchanged
	mayNeedWork                        map[string]bool          // key: issueKey; items that have changed since the last poll cycle
	mayNeedWorkMu                      sync.Mutex               // guards mayNeedWork
	seededRepos                        map[string]bool          // key: "owner/repo"; in-memory guard to avoid re-seeding on every poll
	checkedAutoMergeRepos              map[string]bool          // key: "owner/repo"; guard to emit allow_auto_merge warning at most once per run
	repoAccess                         map[string]gh.RepoAccess // key: "owner/repo"; resolveRepoAccess's cache — single source of truth for seeding, the allow_auto_merge check, and itemMayNeedWork's dispatch gate (ADR-1347)
	// appAccessibleRepos, appAccessibleReposTrunc, and appAccessibleReposReady
	// are the App-auth counterpart of the PAT-mode permissions.push signal
	// resolveRepoAccess otherwise reads (#1750): under App auth, permissions.push
	// is always false for an installation token (it describes a user's access,
	// not an installation's), so resolveAppRepoAccess consults these instead.
	// Populated exactly once, eagerly, in New() — before any worker goroutine
	// exists — by a single GET /installation/repositories call
	// (Reconciler.AccessibleRepos), so they need no mutex: write-once during
	// single-threaded startup, read-only for the rest of the process. nil/false
	// zero values (PAT mode, or an App-mode fetch that failed at startup) make
	// resolveAppRepoAccess treat every repo as ambiguous, which resolveRepoAccess's
	// existing fail-open branch then admits (R3) — never a silent fail-closed.
	appAccessibleRepos       map[string]bool // key: lower-cased "owner/repo"; the installation's own accessible-repo list
	appAccessibleReposTrunc  bool            // true if the accessible-repo list hit FetchInstallationRepositories' pagination ceiling — a repo missing from a truncated list is ambiguous, not confirmed-excluded
	appAccessibleReposReady  bool            // true once the single startup fetch above has succeeded; false (the zero value) means "unknown" — never treated as "no repos"
	idleCount                int             // consecutive idle polls; triggers self-upgrade at threshold
	idleStart                time.Time       // when consecutive idle polls began; zero value = not idle
	pollsUntilStalenessCheck int             // countdown to next checkSourceStaleness; 0 fires on next poll (#1464)
	// backoffPrevMultiplier, backoffRateLimitLow, backoffRateLimitRatio,
	// backoffLastRemaining, and backoffRestPaused are PollWithBackoff's
	// persistent state (engine/poll.go) — promoted from doPollCycle closure
	// locals to Engine fields (ADR-1592) so a test driving successive
	// PollWithBackoff calls sees correctly-persisted backoff state, mirroring
	// idleStart's own precedent. Unlike idleStart's zero-value ("not idle"),
	// backoffPrevMultiplier and backoffRateLimitRatio have non-zero starting
	// values that both New() and NewWithDeps() set explicitly.
	backoffPrevMultiplier int
	backoffRateLimitLow   bool
	backoffRateLimitRatio float64
	backoffLastRemaining  int
	backoffRestPaused     bool
	// lastPollAttemptAt records when PollWithBackoff last actually attempted a
	// poll (i.e. reached the REST gate check) — R3's minimum-interval floor
	// (see backoff.go's minPollInterval), guarding against any wake-path bypass
	// (present or future) driving unbounded immediate polls. Zero value means
	// "no attempt yet", so the very first call is never floor-blocked.
	// Unguarded like its backoff* siblings above — single-goroutine-only in
	// production (only Run()'s own goroutine calls PollWithBackoff there).
	lastPollAttemptAt time.Time
	// health is the guarded copy of the freshness timestamps and backoff state
	// that the local read API (#1967) serves. The poll loop's own fields above
	// stay single-goroutine; their write sites also publish here. Zero-value
	// ready.
	health daemonHealth
	// forge tracks the unbroken run of GitHub transport failures behind the
	// account-wide forge-unreachable hold (#2393, forge_hold.go). Zero-value ready.
	forge forgeHealth
	// lockWriteRefusalDisabled is the test seam that restores the pre-#2393
	// "spawn the worker unlocked" behaviour (forge_hold.go).
	lockWriteRefusalDisabled atomic.Bool

	// ambiguousWriteReconcileOff neutralises the live re-read after a
	// transport-class lock/state label write failure (#2550, R1); lockOrphanReclaimOff
	// neutralises the runtime orphan reclaim (R2). Test seams.
	ambiguousWriteReconcileOff atomic.Bool
	lockOrphanReclaimOff       atomic.Bool
	// lockOrphans is the orphan-lock clock shared by the runtime reclaim and the
	// attention classifier (lock_orphan.go); zero value ready.
	lockOrphans             lockOrphanClock
	lockOrphanGraceOverride atomic.Int64
	// usageHoldReinvokeGateDisabled is the test seam that restores the pre-#2407
	// behaviour (usage_hold_admission.go).
	usageHoldReinvokeGateDisabled atomic.Bool
	// localAPI is the local read API server (#1967); nil until Run() binds it
	// (and when binding failed). Guarded by localAPIMu.
	localAPIMu sync.Mutex
	localAPI   *localapi.Server
	// channel is the MCP channel-event deriver and hub (#1968); nil until Run()
	// starts it (and when the hub failed to open). Guarded by channelMu.
	// chanTest holds the channel test seams, per engine (#2210, channel_settings.go).
	chanTest channelTestSettings
	// validateSHARebuildOff disables the post-restart rebuild of the Validate
	// completion SHA (#2343); per-Engine test seam, zero value = production.
	validateSHARebuildOff atomic.Bool
	// landingValidateSHACheckOff disables the landing decision's Validate-SHA check
	// (#2342); per-Engine test seam, zero value = production.
	landingValidateSHACheckOff atomic.Bool
	// completeLabelSkipOff restores the unconditional completion-label add of the
	// CI gate clear (#2530); test seam SetCompleteLabelSkipDisabledForTest.
	completeLabelSkipOff atomic.Bool
	// archive is the Done-item archive scan's memo and not-found backoff (#2673,
	// ADR 2673); archiveBackoffOff and archiveMemoOff are its test seams.
	archive           archiveState
	archiveBackoffOff atomic.Bool
	archiveMemoOff    atomic.Bool
	// archiveClosedAtFallbackOff disables the closedAt anchor used when an issue's
	// event history is too large to read (#2677); test seam.
	archiveClosedAtFallbackOff atomic.Bool

	// rebaseLabelPendingClearOff restores the merge gate leaving fabrik:rebase-needed
	// in place while CI is pending on a conflict-free head (#2613); test seam
	// SetRebaseLabelClearOnPendingDisabledForTest.
	rebaseLabelPendingClearOff atomic.Bool
	// periodicActivityNarrowingOff counts a periodic-re-evaluation-only admission as
	// activity again (#2530); test seam SetPeriodicActivityNarrowingDisabledForTest.
	periodicActivityNarrowingOff atomic.Bool
	// validateSHARerun records the (item, live head) pairs for which the R3 re-run of
	// Validate was already requested (#2343), so an unrecoverable SHA that persists
	// cannot re-run Validate every cycle. In memory only: a restart allows one more.
	validateSHARerun sync.Map
	channelMu        sync.Mutex
	channel          *channelEvents
	// boardPopulated is set once the first poll has completed successfully: the
	// board is then "initially populated" and an item the store learns about
	// afterwards is an arrival (item-added, #2123). Items created before it —
	// the startup population, whichever path delivers it — are never announced.
	boardPopulated atomic.Bool
	// decisionAnchors is the poll-side recorder's retry memory (#2120,
	// decision_anchor.go).
	decisionAnchors decisionAnchorState
	// logThrottle is the shared dedup state behind logfThrottled (R4,
	// logthrottle.go) — collapses repeated identical log lines (e.g. the
	// per-poll rate-limit stats lines) into one emission per throttle window
	// instead of one per poll cycle. Zero-value ready.
	logThrottle logThrottleState
	// emptyBoard is the empty-board verdict (#1894, empty_board.go): retry cost
	// and logging only, never the Store. Zero-value ready.
	emptyBoard emptyBoardState
	// stalenessCompareFn overrides selfupgrade.CompareDevBuild when non-nil.
	// Used by tests to inject a synthetic DevBuildStatus without real git
	// subprocesses. Production leaves this nil.
	stalenessCompareFn   func(selfupgrade.DevBuildConfig) (selfupgrade.DevBuildStatus, error)
	lastProjectUpdatedAt time.Time            // last seen project.updatedAt from FetchProjectUpdatedAt gate; zero = not yet checked
	faults               *testFaults          // TEST-ONLY (#2427): deliberately disabled ingestion behaviours for non-vacuity runs; nil in production
	pollSeam             *pollSeam            // TEST-ONLY (#1978): bed poll hold/trigger seam; nil unless Config.PollControlFile is set; built in Run()
	usage                apiUsageState        // per-endpoint API usage accounting, attribution and wake/poll counters (#2664, ADR 2664)
	wakeCh               chan struct{}        // TUI sends on this to wake the poll loop immediately; nil if no TUI
	stopCh               chan tui.StopRequest // TUI sends on this to stop a specific in-flight issue; nil if no TUI
	sem                  chan struct{}        // semaphore bounding concurrent workers across poll cycles
	trainSem             chan struct{}        // reserved merge-train worker slot (#2115, ADR 2115); nil when merge_train is off (and on NewWithDeps engines unless EnableTrainReservedSlotForTest); touched only by acquireTrainSlotEp
	fixSem               chan struct{}        // reserved fix-round worker slots (#2490, ADR 2490); nil when fix_round_slots is 0 (and on NewWithDeps engines unless EnableFixRoundSlotsForTest); touched only by acquireFixRoundSlot and the usage helpers
	fixReservationOff    atomic.Bool          // TEST-ONLY (#2490): acquireFixRoundSlot ignores fixSem
	wg                   sync.WaitGroup       // tracks in-flight workers for graceful shutdown; also tracks the shutdown pause-write phase (runShutdownPause, shutdown.go) so one waitGroupTimeout call bounds both (ADR-1393)
	cloneInFlight        sync.Map             // key: "owner/repo" string, value: *cloneCall; per-repo bare-clone coordination
	// trainRuns is the table of persisted merge-train runs (#2051, ADR 2051). Non-nil only
	// on engines that run the asynchronous driver (New()); nil — the synchronous driver —
	// everywhere else, so every NewWithDeps engine and its tests are unchanged.
	trainRuns                 *trainRunStore
	trainRunsLoadOnce         sync.Once              // loads persisted run records on the first settleTrainRuns
	mergeTrainInFlight        sync.Map               // key: trainKey ("owner/repo:baseBranch", mergeTrainKey — since #1648, was bare "owner/repo"), value: *mergeTrainWorkerState; per-(repo,base) train dispatch guard, so one base's train cannot block or be mistaken for another base's train in the same repo
	mergeTrainEjectionsMu     sync.Mutex             // guards mergeTrainEjectionCounts
	mergeTrainEjectionCounts  map[string]int         // key: "owner/repo#N", consecutive-ejection count per member against the PR head in mergeTrainEjectionHeads (#2349) — deliberately stays issue-scoped, not re-keyed by base (#1648): an issue belongs to exactly one partition at a time. Persisted under .fabrik/state/engine-decisions/ (decision_state.go)
	mergeTrainEjectionHeads   map[string]string      // key: "owner/repo#N", the PR head SHA the count was earned against (#2349); a different non-empty head restarts the count. Guarded by mergeTrainEjectionsMu
	invalidate                invalidateState        // post-landing invalidation state: landed-member record, comment dedupe, test seam (#2047)
	overlap                   overlapState           // fresh-batch overlap filter state: file-list cache, skip counts, test seam (#2047)
	mergeTrainCIDeferredMu    sync.Mutex             // guards mergeTrainCIDeferred
	mergeTrainCIDeferred      map[string]string      // key: "owner/repo#N", value: head SHA last deferred at by the #1821 admission gate — suppresses a repeat comment when the same SHA is re-deferred (R9 ping-pong backstop); in-memory only, cleared when the member is next admitted non-red
	mergeTrainCloneSkipMu     sync.Mutex             // guards mergeTrainCloneSkipCounts
	mergeTrainCloneSkipCounts map[string]int         // key: "owner/repo"; consecutive ensureRepoReady ErrSkipItem streak for prepareTrainWorker's batch[0] anchor call — batch[0] can differ across polls, so this is repo-keyed rather than item-keyed like mergeTrainEjectionCounts (#1543 follow-up: identity-gated retry boundary can wedge behind a since-rotated anchor). Deliberately NOT re-keyed by base (#1648): a bare-clone failure is a property of the repo's git remote, shared by every base partition — re-keying would fragment one genuine repo-level failure signal into N spurious per-base ones.
	mergeTrainTrialsMu        sync.Mutex             // guards mergeTrainTrials
	mergeTrainTrials          map[string][]time.Time // key: trainKey ("owner/repo:baseBranch", mergeTrainKey — since #1648, was bare "owner/repo"), trial timestamps for runaway guard (ADR-059 D8); one base's trials never count toward a sibling base's threshold in the same repo
	mergeTrainInfraMu         sync.Mutex             // guards mergeTrainInfraCooldown (#2052)
	mergeTrainInfraCooldown   map[string]time.Time   // key: trainKey; earliest time a train for that (repo,base) partition may be re-dispatched after a trial was abandoned for CI infrastructure (TrainCIInfra) — see ADR 2052
	trainNotPassedAsRed       atomic.Bool            // test seam: SetTrainNotPassedAsRedForTest (#2296)
	trainStaleAsRed           atomic.Bool            // test seam: SetTrainStaleAsRedForTest (#2298)
	zeroCheckEvidenceOff      atomic.Bool            // test seam: SetZeroCheckMemberEvidenceDisabledForTest (#2593)
	stageGateHadChecksOff     atomic.Bool            // test seam: SetStageGateHadChecksShortcutDisabledForTest (#2593)
	landing                   landingState           // merge-train landing settle wait, keep-green-trial seams and failure-comment dedup (#2297)
	pushGuardDisabled         atomic.Bool            // test seam: SetPushZeroAheadGuardDisabledForTest (#2089)
	commentPassPushDisabled   atomic.Bool            // test seam: SetCommentPassPushDisabledForTest (#2643)
	issueBodyWriteThroughOff  atomic.Bool            // test seam: SetIssueBodyWriteThroughDisabledForTest (#2346)
	cachelessWriteThroughOff  atomic.Bool            // test seam: SetCachelessWriteThroughDisabledForTest (#2350)
	dispatchRereadOff         atomic.Bool            // test seam: SetDispatchRereadDisabledForTest (#2350)
	reviewStandingOff         atomic.Bool            // test seam: SetReviewStandingDisabledForTest (#2465)
	cleanReviewSkipOff        atomic.Bool            // test seam: SetCleanReviewSkipDisabledForTest (#2489)
	botCommentRuleOff         atomic.Bool            // test seam: SetBotCommentRuleDisabledForTest (#2552)
	prueferNoticeRuleOff      atomic.Bool            // test seam: SetPrueferNoticeRuleDisabledForTest (#2647)
	holdingReviewCtxOff       atomic.Bool            // test seam: SetHoldingStageReviewContextDisabledForTest (#2525)
	declinedReviewPauseOff    atomic.Bool            // test seam: SetDeclinedReviewPauseDisabledForTest (#2466)
	liveOverlayOff            atomic.Bool            // test seam: SetLiveOverlayDisabledForTest (#2350)
	overseerLookupOff         atomic.Bool            // test seam: SetOverseerLiveLookupDisabledForTest (#2644)
	liveApplyOff              atomic.Bool            // test seam: SetLiveReadApplyDisabledForTest (#2350)
	depLiveReadOff            atomic.Bool            // test seam: SetDependencyLiveReadDisabledForTest (#2350)
	reviewConfirmLiveOff      atomic.Bool            // test seam: SetReviewConfirmLiveDisabledForTest (#2350)
	reviewWaitHeadAnchorOff   atomic.Bool            // test seam: SetReviewWaitHeadAnchorDisabledForTest (#2467)
	reviewAdvanceGateOff      atomic.Bool            // test seam: SetReviewGateAdvanceDisabledForTest (#2491)
	reviewThreadHoldOff       atomic.Bool            // test seam: SetReviewThreadHoldDisabledForTest (#2648)
	failFastOff               atomic.Bool            // test seam: SetFailFastPromotionDisabledForTest (#2614)
	failFast                  failFastState          // memo + once-per-head log set for fail-fast promotion (#2614)
	headTimes                 headTimeCache          // per-SHA commit dates for the review-wait head anchor (#2467)
	liveFreshOverride         atomic.Int64           // test seam: SetLiveFreshForTest, nanoseconds (#2350)
	live                      liveReadState          // engine-clock stamps of the last live read of a fact (#2350)
	pauseGuardOff             atomic.Bool            // test seam: SetPauseGuardDisabledForTest (#2341)
	feedbackReadFailShortOff  atomic.Bool            // test seam: SetFeedbackReadFailShortCooldownDisabledForTest (#2498)
	pauseGuardUnreadOK        atomic.Bool            // test seam: SetPauseGuardUnreadFailOpenForTest (#2341)
	completionMergedCheckOff  atomic.Bool            // test seam: SetCompletionMergedCheckDisabledForTest (#2299)
	mergeInFlightGuardOff     atomic.Bool            // test seam: SetMergeInFlightGuardDisabledForTest (#2299)
	mergedPushGuardOff        atomic.Bool            // test seam: SetMergedPushGuardDisabledForTest (#2299)
	// Test seams of #2528 (ADR 2528): the column-change admission at worker exit,
	// the idle-interval cap on long cooldowns, and a hook run after a Status write.
	postRunAdvanceOff  atomic.Bool
	longCooldownCapOff atomic.Bool
	// Test seams of #2532 (ADR 2532): the event-replaceable stretch, the timer
	// registry's wakes and the health-dependent safety-net stamp.
	timers            timerRegistry // deadline timer registry (#2532)
	eventStretchOff   atomic.Bool
	timerWakeOff      atomic.Bool
	wakeReduce        wakeReductions // #2674: per-kind neutralisation of wake reductions
	actionSeq         atomic.Uint64  // #2674: bumped by every engine action; see action_seq.go
	safetyNetStampOff atomic.Bool
	// Test seams of #2542 (ADR 2542): the open-trial idle cap and the trial-PR wake.
	openTrialCapOff  atomic.Bool
	trialWakeOff     atomic.Bool
	afterAdvanceHook atomic.Pointer[func(gh.ProjectItem, string)]
	// stageOutcomes holds the recorded, not-yet-published stage outcomes (#2394); nil on
	// NewWithDeps engines. stageOutcomeRecordOff is the SetStageOutcomeRecordDisabledForTest seam.
	stageOutcomes                         *stageOutcomeStore
	stageOutcomeRecordOff                 atomic.Bool
	stageOutcomeFreshStartOff             atomic.Bool
	outcomeInProgressClearOff             atomic.Bool                               // test seam: SetOutcomeInProgressClearDisabledForTest (#2663)
	stageFirstRoutingOff                  atomic.Bool                               // test seam: SetStageFirstRoutingDisabledForTest (#2220)
	sessionForcedResumeOff                atomic.Bool                               // test seam: SetSessionDecisionForcedResumeForTest (#2300) — the option-governed decision always resumes
	continuationExemptionOff              atomic.Bool                               // test seam: SetContinuationExemptionDisabledForTest (#2300) — a continuation is governed by the option like a re-entry
	stageDispatchCapOff                   atomic.Bool                               // test seam: SetStageDispatchCapDisabledForTest (#2395) — the per-episode dispatch bound never pauses
	unchangedInputExemptionOff            atomic.Bool                               // test seam: SetUnchangedInputExemptionDisabledForTest (#2395) — an unchanged re-dispatch is decided by the #2300 rule alone
	sessionRootForTest                    atomic.Pointer[string]                    // test seam: SetSessionDirForTest (#2300) — root under which the session decision looks for session files
	ungrantableDenialOff                  atomic.Bool                               // test seam: SetUngrantableDenialDisabledForTest (#2301)
	orphanAwaitingInputOff                atomic.Bool                               // test seam: SetOrphanAwaitingInputClearDisabledForTest (#1970)
	closedPausedCleanupOff                atomic.Bool                               // test seam: SetClosedPausedCleanupDisabledForTest (#2459)
	closedCleanupFillOff                  atomic.Bool                               // test seam: SetClosedCleanupFillDisabledForTest (#2628)
	pauseCauseSettleOff                   atomic.Bool                               // test seam: SetPauseCauseSettleDisabledForTest (#2487)
	commentBlockedOnInputOff              atomic.Bool                               // test seam: SetCommentBlockedOnInputDisabledForTest (#2280)
	validateRerunGuardOff                 atomic.Bool                               // test seam: SetValidateRerunGuardDisabledForTest (#2378)
	validateReworkRestoreGuardOff         atomic.Bool                               // test seam: SetValidateReworkRestoreGuardDisabledForTest (#2378)
	restoreRebaseDisabledForTest          bool                                      // test seam: SetCommentRebaseRestoreDisabledForTest (#2150); guarded by mu, applied to managers registered later too
	restoreContentCheckDisabledForTest    bool                                      // test seam: SetCommentRebaseRestoreContentCheckDisabledForTest (#2517); guarded by mu, applied to managers registered later too
	replayEquivalenceDisabledForTest      bool                                      // test seam: SetReplayEquivalenceDisabledForTest (#2517); guarded by mu, applied to managers registered later too
	branchSyncDisabledForTest             bool                                      // test seam: SetBranchSyncDisabledForTest (#2295); guarded by mu, applied to managers registered later too
	bareLeasePushForTest                  bool                                      // test seam: SetBareLeasePushForTest (#2295); guarded by mu, applied to managers registered later too
	scratchExemptDisabledForTest          bool                                      // test seam: SetCatchUpScratchExemptDisabledForTest (#2615); guarded by mu
	staleRefCleanupDisabledForTest        bool                                      // test seam: SetStaleRefCleanupDisabledForTest (#2615); guarded by mu
	pureRebaseDisabledForTest             bool                                      // test seam: SetCatchUpPureRebaseDisabledForTest (#2150); guarded by mu, applied to managers registered later too
	actionsDegradeLogged                  atomic.Bool                               // set once the notice that a workflow-run read or re-run was refused (`actions` revoked at runtime or never accepted) has been logged (#2052 R7)
	ciInfraTiming                         ciInfraTiming                             // test-shrinkable CI-infrastructure dwells (#2052); zero = defaults
	startupWatchMu                        sync.Mutex                                // guards startupWatches
	startupWatches                        map[string]*prStartupState                // key: "owner/repo#PR"; the stage wait_for_ci gate's retrigger state, reset when the PR's head SHA moves (#2052 R6) — in memory only, so a restart may grant one extra retrigger
	probeDriftConvergenceDisabledForTest  bool                                      // neutralisation seam (#2080): the drift ledger never suppresses a repeat, restoring the pre-fix per-poll invalidation
	probeTerminalDriftSkipDisabledForTest bool                                      // neutralisation seam (#2080): terminal items are no longer exempt from the linkage-drift check
	prFactsRotation                       atomic.Int64                              // polls one full settlePRFacts rotation takes (#2122): ceil(candidates that can spend check budget / check budget), >= 1; attention tolerates a verdict that old
	prFactsAttemptAt                      map[string]time.Time                      // last poll a candidate spent REST/check budget, keyed repo#number; poll goroutine only (#2122), so a failing or closed item rotates to the back instead of holding the front
	prFactsRefreshDisabledForTest         bool                                      // neutralisation seam (#2122): the overseer PR-fact writers (probe scalar apply, settlePRFacts) are off
	probeDrift                            probeDriftLedger                          // the probe loop's linkage-drift ledger (#2080) — per-item last-invalidated pair and loop counter; in memory only
	statusLine                            displayFieldState                         // the display-only status-line writer's state (#2048) — in memory only; a restart forgets what was written
	lastActivity                          displayFieldState                         // display-only "Last activity" date field writer state (#2049) — in memory only
	lastRun                               displayFieldState                         // display-only "Last run" text field writer state (#2049) — in memory only
	displayFieldWarn                      displayFieldWarnState                     // last display-field panel aggregate (#2218) — in memory only; a restart recomputes it
	flakeRerunMu                          sync.Mutex                                // guards flakeReruns and flakeRerunDisabled
	layer1AsEngineWrite                   atomic.Bool                               // test seam: SetLayer1AsEngineWriteForTest restores the pre-#2347 engine-write apply
	layer1OffBoardMu                      sync.Mutex                                // guards layer1OffBoard
	layer1OffBoard                        map[string]time.Time                      // key: "<projectID>|<repo>#<n>" → expiry; Layer 1's negative cache of "not on the board" lookups (#2093) — in memory only
	flakeReruns                           map[string]*prFlakeState                  // key: "owner/repo#PR"; the stage wait_for_ci gate's flake re-run budget (#2072), reset when the PR's head SHA moves — in memory only, so a restart may grant one extra re-run
	flakeRerunDisabled                    bool                                      // test-only neutralisation seam (SetCIFlakeRerunDisabledForTest)
	feedbackGapMu                         sync.Mutex                                // guards feedbackGaps
	feedbackGaps                          map[string]feedbackGapState               // key: "owner/repo#N"; value: the gap IDs and PR head the gate last repaired the dispatcher's input for, and how many repairs that gap has had (#2160, ADR 2160; per-item and reset on a gap/head change or a gate clear since #2349) — in memory only, so a restart may grant a fresh budget
	mergeTrainRunawayMu                   sync.Mutex                                // guards mergeTrainRunawayAlerted AND serializes fireRunawayGuard's pause+alert critical section across all three call sites (Hook 1 x2, Hook 2) — see fireRunawayGuard (#1533). Still a single engine-wide mutex, not sharded per (repo,base) — #1648 widens its blast radius to also serialize concurrent per-base workers within the same repo, not just across repos, but the trade-off (rare/exceptional event) is unchanged.
	mergeTrainRunawayAlerted              map[string]int                            // key: "trainKey#N" (trainKey a mergeTrainKey "owner/repo:baseBranch" since #1648, was bare "owner/repo#N"); value: the trial count in effect when this member was last alerted. A later call is treated as already-alerted only while its own count is <= the recorded value — trials cannot increase while the guard keeps the queue paused, so an increase can only mean an operator manually resumed the member (removing fabrik:paused) and it genuinely tripped again, which must produce a fresh alert (#1533 review, finding 2). Also cleared wholesale per-trainKey by resetTrialCounter (the guard's own "episode ends" signal — a successful land) (#1533)
	queuedReviewEjectsMu                  sync.Mutex                                // guards queuedReviewEjects
	queuedReviewEjects                    map[string]map[int]pendingReviewEject     // key: "owner/repo" -> issue number -> unresolved finding count + owning run; pending-eject signal a settle scan leaves for an in-flight merge-train worker to consume at its own checkpoints (#1208). Each signal is stamped with the run it was raised for and acted on only by that run (#1557). Deliberately NOT re-keyed by base (#1648): keyed by issue number within the repo bucket, and an issue belongs to exactly one partition's live batch at a time, so two workers sharing this repo-level map never collide.
	queuedCommentEjects                   map[string]map[int]*mergeTrainWorkerState // key: "owner/repo" -> issue number -> owning run; pending-eject signal for an unprocessed human comment on a Queued member (#1863), the comment-cause sibling of queuedReviewEjects (same run stamp, #1557). Guarded by queuedReviewEjectsMu, keyed by bare repo for the same ADR-1648 reason.
	sentinelProbeFailuresMu               sync.Mutex                                // guards sentinelProbeFailures
	sentinelProbeFailures                 map[string]int                            // key: "owner/repo#N"; consecutive scan cycles in which probeSentinelLive itself failed (R4, #1779) for a PID<=0 worker whose sentinel could not be verified either way. Bounded by sentinelProbeUnverifiableCycleLimit before falling back to the plain timeout clear, logged as unverified. Scan-goroutine-local bookkeeping, mirroring mergeTrainRunawayAlerted's per-episode map shape rather than itemstate.Store state — nothing outside the scan needs to observe it. Cleared whenever the worker leaves the unverifiable state: found live (PID adopted), found dead (cleared), or itself cleared.
	issueCtxs                             sync.Map                                  // key: issueKey string, value: issueCtxEntry; per-issue context for kill-reason propagation
	pauseIssueMuGuard                     sync.Mutex                                // guards pauseIssueMu itself (creation, refcounting, deletion) — distinct from the per-issue *sync.Mutex each entry embeds
	pauseIssueMu                          map[string]*pauseIssueMuEntry             // key: issueKey string; refcounted per-issue mutex serializing concurrent pauseInterruptedIssue calls for the same issue (ADR-1393 — a TUI stop and a daemon shutdown pause can race for the same in-flight issue). Entries are deleted once no caller holds a reference, so this does not grow unboundedly over the daemon's lifetime (review finding on #1393).
	baseBranchWarnedSet                   sync.Map                                  // key: "owner/repo#N:branch"; prevents repeated fallback comments for bad base: labels
	ciGateCoverageWarnedSet               sync.Map                                  // key: "owner/repo|stage"; dedups the R4 degenerate-CI-gate-coverage log warning (ADR-1441)
	hookCheck                             appwebhook.HookChecker                    // throttle of the R7 webhook-config "could not read" log line (#2143); in memory
	startFailures                         startFailureState                         // stage start failures (#2499): per-item consecutive-failure holds and the daemon-wide claude_start warning state; in memory by design — a restart begins again from the first failure
	labels                                labelGuard                                // engine label intent, open reworks, divergence marks and the repair worker (#2551); in memory by design
	labelRepairOff                        atomic.Bool                               // TEST-ONLY: neutralises the confirm-and-re-apply (#2551)
	labelTrustOff                         atomic.Bool                               // TEST-ONLY: neutralises the completion-label trust gate (#2551)
	unknownMergeClocks                    unknownMergeClocks                        // per item+PR-head continuous unknown-merge-state clocks (#2302); in memory by design — a restart starts them again
	ciJudgedHeads                         sync.Map                                  // key: "owner/repo#N" -> ciJudgedHead; the PR head the stage CI gate cleared this poll (#2342). Consumed by attemptMergeOnValidate. In memory by design.
	ciBackstopLiveEvaluated               sync.Map                                  // key: "owner/repo#N"; items settleAwaitingCIScan has run the live-data handler chain for since this process started (#2059 R2). Until set, the CIBackstopTimeout backstop may not escalate the item blind. In memory by design: a restart clears it, granting each awaiting-ci item one live evaluation per daemon start. Not deleted when the label clears — bounded by item count.
	ciBackstopResumeSeen                  sync.Map                                  // key: "owner/repo#N"; value: time.Time — the newest fabrik:paused removal time the CIBackstopTimeout backstop read live (#2059 R1). Shared by every effectiveAnchor caller since #2064 (each tests it against its own timeout window). Skip-only memo: a memoised resume still inside the caller's timeout lets it skip without re-paging the events log; escalation is never decided from it, always from a fresh live read.
	anchorUnknownSince                    sync.Map                                  // key: "owner/repo#N|<purpose>"; value: anchorUnknownEpisode — when effectiveAnchor first found the fabrik:paused removal time unknown for that call site and when it last consulted it (#2679, ADR 2679). Bounds the "anchor not yet established" delay to one window per site; restarts on a re-applied label or a lapse of one window; cleared by a successful read.
	unknownPauseFallbackOff               atomic.Bool                               // test-only: resumeAuthorised resumes on an unknown pause time, as before #2679.
	unknownAnchorBoundOff                 atomic.Bool                               // test-only: effectiveAnchor returns the label anchor on an unknown removal time, as before #2679.
	lockOrphanUnknownHoldOff              atomic.Bool                               // test-only: the lock-orphan reclaim proceeds on an unknown label age, as before #2679.
	mergeTrainBatchSnapshotSeen           sync.Map                                  // key: trainKey ("owner/repo:baseBranch", mergeTrainKey — since #1648, was bare "owner/repo"), value: string signature (sorted item numbers) of the last-logged Queued batch snapshot
	claudeUsageLimitMu                    sync.Mutex                                // guards claudeUsageLimitedUntil
	claudeAuth                            claudeAuthState                           // account-wide Claude authentication hold (claude_auth_hold.go, ADR 2642)
	claudeUsageLimitedUntil               time.Time                                 // zero = not usage limited; account-wide Claude dispatch usage-limit hold deadline (see usage_limit_backoff.go)
	events                                chan tui.Event                            // nil in tests / plain-text mode; TUI goroutine consumes
	logFile                               *os.File                                  // persistent log file at .fabrik/fabrik.log; nil if not opened
	logMu                                 sync.Mutex                                // serializes concurrent writes to logFile
	logSink                               atomic.Pointer[LogSink]                   // optional per-Engine plain-text sink (#2247); nil: print to stdout
	logLineEndingOff                      atomic.Bool                               // test seam (#2583): write stdout/file lines without normalising the line ending
	transports                            *transportSet                             // attached event-ingestion transports; nil/empty when none is active (#1142, #2351)
	echo                                  *echoRegistry                             // engine-level mutation-echo registry; nil when no transport is attached (#2351)
	intake                                *intake                                   // transport-neutral delivery dedupe/order/ack stage; nil when no transport is attached (#2351)
	extraTransports                       []ingestTransport                         // transports attached beyond the built-in two (tests; #2143)
	reconcileReq                          chan struct{}                             // transport-reconnect catch-up reconcile requests, coalescing (#2351)
	// heartbeatIntervalOverride overrides the package-level heartbeatInterval constant
	// when non-zero. Used by tests to reduce the heartbeat period to sub-millisecond.
	heartbeatIntervalOverride time.Duration
	// upgradeCheckFn is called instead of checkAndUpgrade() when non-nil.
	// Used by tests to observe the startup upgrade check without invoking the real upgrade path.
	upgradeCheckFn func()
	// trainValidateFn overrides the real assemble+combined-Validate path when non-nil.
	// Tests inject a membership-keyed function so the merge-train bisection / re-form /
	// fallback control flow (ADR-059 D4) can be exercised without real git or CI. The
	// diagnostic return mirrors pollTrainCI's (TrainCIResult, *trainCIDiagnostic) shape
	// (#1420 R1) so seam-based tests can exercise the ejection-comment diagnostic content,
	// not only ejection sequencing. Production leaves this nil. See assembleAndValidate.
	trainValidateFn func(ctx context.Context, members []trainMember) (TrainCIResult, *trainCIDiagnostic)
	// trainValidateHoldForTest, when it returns true, makes the per-poll evaluator
	// (settleTrainRuns) treat an open trial as "no verdict yet" under the trainValidateFn
	// seam — the seam otherwise answers at once, which would leave nothing for a restart or
	// a deadline to interrupt (#2051). Test-only; nil in production.
	trainValidateHoldForTest func() bool
	// trainLiveBaseFn replaces the live origin/<base> read used by the red-singleton R3
	// "already fixed" check (#2045) when non-nil, for tests that run no real git.
	trainLiveBaseFn func(p trialParams) (string, error)
	// autoRepair is the red-singleton auto-repair state (#2045): attempt counts, spent R3
	// requeues and pending repair contexts, shared by the train worker and the poll goroutine.
	autoRepair autoRepairState
	// decisionStore persists the merge-train caps and the usage-limit hold (#2349); nil on
	// NewWithDeps engines. decisionWrite serialises the persist step; usageLimitFileAtStart
	// records that a usable hold file was found at startup (it is then authoritative and the
	// label-based seeding never runs); usageLimitSeedChecked makes the seeding one-shot.
	decisionStore         *decisionStore
	decisionWrite         decisionPersist
	usageLimitFileAtStart bool
	usageLimitSeedChecked atomic.Bool

	// Startup resume of daemon clean-stop pauses (#2486, ADR 2486): the scan's
	// captured candidates and attempt counts, and its per-Engine neutralisation seam.
	cleanStopResume    cleanStopResumeState
	cleanStopResumeOff atomic.Bool

	// spawnMarkerFirstOff restores the pre-#2612 ordering in spawnChildren (the
	// servability guard over every block before the resume markers are read) —
	// the per-Engine non-vacuity seam.
	spawnMarkerFirstOff atomic.Bool

	// fabrik/review commit status (#2471, ADR 2471): the per-item last-written record
	// the scan and the CI-timer attribution read, the warnings-panel dedup state and
	// the per-Engine neutralisation seams.
	reviewStatus reviewStatusState
	// trainCatchUpGitFn replaces the git half of the singleton catch-up (worktree, merge,
	// push) when non-nil, so the catch-up's decision logic can be exercised under the
	// trainValidateFn seam without real git. Production leaves this nil. See
	// trySingletonCatchUp (#2044).
	trainCatchUpGitFn func(ctx context.Context, p trialParams, m trainMember) catchUpGitOutcome
	// catchUp is the singleton catch-up's attempt counter and CI-wait dwells (#2044).
	trainCatchUp catchUpState
	// Multi-member trial conflict write-back (#2572, ADR 2572): its attempted-set, the git
	// half's test injection point (so the decision logic runs under trainValidateFn) and its
	// two per-Engine neutralisation seams. New never sets the seams.
	writeBack                            writeBackState
	trainWriteBackGitFn                  func(ctx context.Context, p trialParams, m trainMember) writeBackOutcome
	writeBackDisabledForTest             atomic.Bool
	writeBackSHAExemptionDisabledForTest atomic.Bool
	// catchUpPolicyMemoSkipDisabledForTest makes the singleton catch-up ignore its per-repo
	// policy memo (#2065), i.e. exactly the pre-#2065 behavior of attempting the doomed push
	// on every poll. Exists solely so a test can show the memo skip is non-vacuous; New never
	// sets it. See SetCatchUpPolicyMemoSkipDisabledForTest and ADR-2065.
	catchUpPolicyMemoSkipDisabledForTest bool
	// trainRedBatchHook, when non-nil, is called as the first line of handleRedBatch — a
	// test-only call-observation seam (#1440 AC1/AC6) proving handleRedBatch (multi-member
	// bisection) is never reached for a red batch of exactly one member, which
	// runMergeTrainWorker's arity guard now intercepts before handleRedBatch is called.
	// A trial-count-only assertion doesn't distinguish this: bisect's own base case for a
	// single red member already makes zero extra validate calls, so without this hook a
	// test proving the guard exists would pass unmodified against pre-#1440 code too.
	// Nil in production (zero cost).
	trainRedBatchHook func()
	// cloneAttemptHook, when non-nil, is called once per genuine clone owner
	// attempt — right before ensureBareClone is invoked in both ensureRepoReady
	// and ensureSpawnTargetReady — a test-only call-observation seam (ADR-1543,
	// #1543 R5) mirroring trainRedBatchHook's pattern above. It gives tests a
	// direct count of real clone attempts independent of AddComment counting,
	// which isn't a valid duplicate-clone proxy for ensureSpawnTargetReady
	// (every distinct parent legitimately posts its own comment by design).
	// Nil in production (zero cost).
	cloneAttemptHook func(nameWithOwner string)
	// generatedFilesOverride overrides the package-level generatedFiles mapping when
	// non-nil. Tests inject a synthetic path + fake regen command, since the throwaway
	// repos built by setupTrainRepo have none of docs/llms-full.txt's real source files
	// for scripts/generate-llms-full.sh to read. Production leaves this nil and uses
	// generatedFiles. See (e *Engine) generatedFileSet.
	generatedFilesOverride []generatedFileSpec
	// sighupRequested is set by the SIGHUP handler goroutine to signal that the
	// main loop should re-exec after draining workers (Unix only).
	sighupRequested atomic.Bool

	// drain is the two-phase SIGHUP state (#2259, ADR 2259): the first SIGHUP
	// begins a drain that gates every dispatch and cancels nothing, the second
	// cancels. The zero value is usable.
	drain drainState

	// lockLost is set by Run() when per-poll verification finds a held instance
	// lock replaced or removed (#2097). drainAndExit then skips lock-label cleanup
	// (another engine may legitimately hold fabrik:locked:<user>) and Run() returns
	// errInstanceLockLost.
	lockLost atomic.Bool
	// sighupExecFn overrides syscall.Exec in tests to prevent the test process
	// from actually being replaced. Production code leaves this nil.
	sighupExecFn func(argv0 string, argv []string, envv []string) error
	// cleanupHook is called before any syscall.Exec or os.Exit(1) on force-quit
	// paths to release the terminal (e.g. p.ReleaseTerminal() in TUI mode).
	// Nil in non-TUI mode. Set via SetCleanupHook; wrapped in sync.Once so
	// concurrent force-quit goroutines can't call it simultaneously.
	cleanupHook func()
	// clock is the source e.now() reads from. Nil in production (New never
	// sets it) — now() falls back to time.Now(), byte-identical to the
	// pre-seam behavior. Tests substitute it via SetClock to control
	// itemstate.CooldownAt timing deterministically (ADR-1449).
	clock Clock
	// trainCIPollInterval overrides pollTrainCI/settleAndMerge's hardcoded
	// 30s retry interval when non-zero. Both functions poll real GitHub state
	// (check runs, mergeable fields) on a real-wall-clock ticker unrelated to
	// the Clock seam above — trial-branch CI genuinely takes real time to run
	// in production, so there is nothing to advance a virtual clock past.
	// tests/sim's merge-train scenarios (#1452) still need this real sleep to
	// be short: a single red-batch bisection matrix drives a dozen-plus
	// trials, and at 30s/retry that either blows past the sim harness's
	// worker-quiescence bound or makes the suite take minutes. Zero (the
	// production default — New never sets this) preserves the exact 30s
	// literal. See SetTrainCIPollIntervalForTest and adrs/1452-mergetrain-sim-
	// harness-seams.md.
	trainCIPollInterval time.Duration
	// mergeTrainQueueSortDisabledForTest disables groupQueuedByRepoAndBase's
	// deterministic (StatusEnteredAt, Number) ordering (#1833) when true, falling
	// back to whatever order the board-state source produced — i.e. exactly the
	// pre-#1833 behavior. Exists solely so a sim scenario can reproduce the
	// historical churn (a different arbitrary Queued subset selected every poll
	// once membership exceeds max_batch_size) and then demonstrate it gone with
	// the sort left enabled (the production default; New never sets this). See
	// SetMergeTrainQueueSortDisabledForTest and ADR-1833.
	mergeTrainQueueSortDisabledForTest bool
	// mergeTrainLandingGuardDisabledForTest makes liveLandingState (#1871) always
	// report liveHolding, i.e. exactly the pre-#1871 behavior where the two "resume
	// an interrupted landing" branches trust the batch's board snapshot. Exists
	// solely so a test can demonstrate the duplicate landing with the guard off and
	// gone with it on (the production default; New never sets this). See
	// SetMergeTrainLandingGuardDisabledForTest and ADR-1871.
	mergeTrainLandingGuardDisabledForTest bool

	// trainPhaseObserverForTest, when set, sees every noteTrainPhase call (the TUI
	// label and board text it produced) — the recorded sequence both projections
	// derive from (#2050). trainOutcomeNeutralisedForTest restores the blanket
	// Skipped completion (FR-013). Both are test seams; production leaves them zero.
	trainPhaseObserverForTest      func(trainPhaseRecord)
	trainOutcomeNeutralisedForTest bool
	// mergeTrainPrefixReuseDisabledForTest disables assembleTrialBranch's trial-prefix
	// reuse (#1835) when true, falling back to always forking fresh off the pinned base
	// SHA and re-merging every member — i.e. exactly the pre-#1835 behavior. Exists
	// solely so a test can demonstrate the reuse is non-vacuous (Acceptance 6): re-run
	// an AC1/AC2-style scenario with this set and observe the previously-suppressed
	// merges and resolveConflictWithClaude invocations return. Production leaves this
	// false (New never sets it); see newTrainPrefixCache and ADR-1835.
	mergeTrainPrefixReuseDisabledForTest bool
	// trainPrefixLookupHookFn, when non-nil, is called at the end of every
	// assembleTrialBranch prefix lookup with the matched prefix length, the total
	// member count, and the member numbers being assembled — a test-only
	// call-observation seam (mirrors trainRedBatchHook's pattern) letting a test assert
	// exactly how much of a given trial's chain was reused, not just the end-to-end
	// outcome. Nil in production (zero cost). See ADR-1835.
	trainPrefixLookupHookFn func(matchedLen, totalLen int, memberNumbers []int)
	// trainMergeAttemptHookFn, when non-nil, is called immediately before
	// assembleTrialBranch actually runs `git merge` for a member — i.e. once per member
	// NOT covered by a reused prefix. This is a merge-count observation independent of
	// resolveConflictWithClaude's own invocation count, which git rerere's autoupdate
	// replay (ADR-1834) can satisfy without ever calling Claude — so "zero Claude
	// invocations" alone cannot distinguish "the merge was skipped entirely" (#1835's
	// prefix reuse) from "the merge ran but its conflict was resolved for free by
	// rerere" (already-existing, unrelated behavior). This hook fires for every member
	// actually merged regardless of outcome (clean or conflicted), letting a test assert
	// the literal "zero merges" half of Acceptance 1 directly. Nil in production (zero
	// cost). See ADR-1835.
	trainMergeAttemptHookFn func(memberNumber int)
}

func New(cfg Config) (*Engine, error) {
	// fabrikDir is the directory containing .fabrik/ (stages, plugin, config).
	// Always use the current working directory — Fabrik bare-clones each managed
	// repo to .fabrik/repos/<owner>-<repo>.git and uses worktrees from there.
	fabrikDir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("resolving working directory: %w", err)
	}

	// The workspace root (#2470, ADR 2470): where worktrees, bare clones,
	// sessions, logs and debug output live. Checked before anything is migrated
	// or created under it: a root change that would orphan live worktrees is
	// refused, and an unusable root fails startup rather than falling back.
	ws, err := workspace.Resolve(fabrikDir, cfg.WorkspaceRoot, "", "")
	if err != nil {
		return nil, err
	}
	if err := ws.CheckMigration(); err != nil {
		return nil, err
	}
	if err := ws.Prepare(); err != nil {
		return nil, err
	}

	// Default to .fabrik/plugin in the fabrik dir (created by fabrik init).
	// --plugin-dir flag overrides this for development.
	// Path must be absolute since Claude runs in the worktree, not the repo root.
	// Configured extras (--plugin-dirs) load after the base; see ADR 2136.
	pluginDirs, err := resolvePluginDirs(fabrikDir, cfg.PluginDir, cfg.PluginDirs)
	if err != nil {
		return nil, err
	}
	claudePluginDirs = pluginDirs
	claudeWaitDelay = cfg.ClaudeWaitDelay
	// KillGraceSigInt >= 0: 0 = skip SIGINT step, positive = use that duration.
	// Execute() maps "" → 10s, so 0 only arrives when user explicitly passed 0s.
	// Negative is guarded defensively (killGraceSigInt() never returns negative).
	if cfg.KillGraceSigInt >= 0 {
		claudeKillGraceSigInt = cfg.KillGraceSigInt
	} else {
		claudeKillGraceSigInt = 10 * time.Second
	}
	if cfg.KillGraceSigTerm >= 0 {
		claudeKillGraceSigTerm = cfg.KillGraceSigTerm
	} else {
		claudeKillGraceSigTerm = 10 * time.Second
	}
	// Under App auth there is no static token to inject: claudeGHTokenOverrideFn
	// (set below) always wins, and the PAT is never used (#1893, R5).
	if gitHubAppAuthConfigured(cfg) {
		claudeGHToken = ""
	} else {
		claudeGHToken = cfg.Token
	}
	claudeGHHost = cfg.GHESHost
	claudeAnthropicAPIKey = os.Getenv("FABRIK_ANTHROPIC_API_KEY")
	claudeAnthropicEnvPassthrough = parseAnthropicEnvPassthrough(os.Getenv("FABRIK_ANTHROPIC_ENV_PASSTHROUGH"))
	claudeWorkerEnv = workerenv.Resolve(
		workerSecretEnvNames(cfg),
		os.Getenv(workerenv.OptInVar))

	// One-time, process-lifetime capability probe (see claudeNameFlagSupported):
	// older claude binaries reject unknown flags outright, which would kill
	// every worker on the fleet, so support must be confirmed once up front
	// rather than assumed or probed per invocation. New() runs once per
	// long-lived fabrik daemon process start (this is the poll-loop engine,
	// not a per-invocation interactive CLI path), so the probe's 5s worst-case
	// timeout is a bounded, one-time cost against the daemon's whole lifetime
	// — in practice `claude --help` returns in well under a second.
	claudeNameFlagSupported = probeClaudeNameFlagSupport()
	if !claudeNameFlagSupported {
		fmt.Printf("[startup] worker session naming (--name) unavailable: installed claude binary does not advertise --name; upgrade claude to enable session names in ps/session-picker output\n")
	}

	worktreeRoot := ws.Dir(workspace.Worktrees)
	sharedStore := itemstate.NewStore(nil)

	// event_source: hookdeck was removed (ADR 2477). Its refusal is
	// independent of GitHub App configuration, so it runs first: a partial-App
	// error must never mask the migration message.
	if err := RefuseHookdeckEventSource(cfg.EventSource); err != nil {
		return nil, err
	}
	if err := validateGitHubAppConfig(cfg); err != nil {
		return nil, err
	}

	// RefuseUnknownEventSource: a typo'd value must fail loud here rather
	// than silently comparing unequal in every check below and in poll.go's
	// dispatch, which would degrade to plain polling with no error and no log
	// message. These are cheap, local config checks, so they run before any
	// network call.
	if err := RefuseUnknownEventSource(cfg.EventSource); err != nil {
		return nil, err
	}
	if err := RefuseDirectMisconfigured(cfg, gitHubAppAuthConfigured(cfg), os.Getenv(appWebhookSecretEnvName(cfg))); err != nil {
		return nil, err
	}
	if err := RefuseTailscaleMisconfigured(cfg, gitHubAppAuthConfigured(cfg), os.Getenv(appWebhookSecretEnvName(cfg)),
		os.Getenv(tailscaleAuthKeyEnvName(cfg)), appwebhook.StateExists(tailscaleStateDir(cfg, fabrikDir))); err != nil {
		return nil, err
	}

	// GitHub App auth (#1713): resolved before the ordinary PAT-based client
	// construction below, since a configured App-auth client takes its
	// place entirely. Runs synchronously here, in New() rather than Run(),
	// because e.readClient (further below) captures whichever concrete
	// client is live at construction time — doing this later would leave it
	// wrapping a stale PAT-based client. Only the resulting Reconciler's
	// refresh-loop goroutines need a real, cancellable ctx; that part is
	// started later, from Run(). See engine/github_app_auth.go.
	// The HTTPS-vs-SSH git decision is made exactly once, here (#1860, ADR
	// 1860): it feeds the grant requirement below and is stored on the Engine
	// for Run()'s credential injection, so they cannot diverge.
	appGitHTTPS := decideAppGitHTTPS(cfg)
	ghAppClient, ghAppReconciler, err := resolveGitHubAppAuth(context.Background(), cfg, fabrikDir, "", appGitHTTPS != nil && *appGitHTTPS)
	if err != nil {
		return nil, err
	}

	var ghClient *gh.Client
	var appIdent *appIdentity
	if ghAppClient != nil {
		ghClient = ghAppClient
		// App auth wins over a coexisting PAT (resolveGitHubAppAuth logged
		// it) and, since #1893, over a configured user: for identity, locks,
		// mentions and spawn assignees. Drop both so "no PAT / no operator"
		// is structural rather than a convention every reader must remember.
		cfg.Token = ""
		appIdent = resolveAppIdentity(ghAppClient, ghAppReconciler.BotLogin(), fabrikDir)
		fmt.Printf("[startup] github-app: lock label is %s%s — derived from the App slug, this host's name (or %s) and the Fabrik "+
			"directory; if it changes between runs (e.g. a container hostname), a crashed run's lock label is stranded until removed "+
			"by hand, so pin it with %s\n", lockLabelPrefix, appIdent.lockID, instanceIDEnv, instanceIDEnv)
		if cfg.User != "" {
			fmt.Printf("[startup] github-app: user %q is configured but ignored under GitHub App auth — commit identity, "+
				"lock label, @mentions and spawned-child assignees are derived from the App (%s)\n", cfg.User, appIdent.botLogin)
		}
	} else if cfg.GHESHost != "" {
		ghClient = gh.NewClientForHost(cfg.Token, cfg.GHESHost)
	} else {
		ghClient = gh.NewClient(cfg.Token)
	}
	ghClient.SetMergeStrategy(cfg.AutoMergeStrategy)
	ghClient.SetStatusLineField(cfg.StatusLineField)     // lets the board/probe queries discount display-only writes (#2048)
	ghClient.SetLastActivityField(cfg.LastActivityField) // same, for the Last activity / Last run fields (#2049)
	ghClient.SetLastRunField(cfg.LastRunField)
	// Worker gh CLI auth (constraint from #1713's research): in App-auth
	// mode there is no static token to inject — read the live, already-
	// refreshed installation token off the minted client instead, riding
	// the same background refresh loop that keeps the engine's own API
	// calls fresh. nil in PAT mode, leaving buildClaudeEnv's existing
	// claudeGHToken path exactly as it was (R1/AC2).
	appModeOverride := ghAppClient != nil
	if !appModeOverride {
		claudeGHTokenOverrideFn = nil
		claudeGHShimDir = ""
	}
	// Fabrik's own release always lives on github.com/handarbeit/fabrik, never
	// on a customer's GHES instance, so self-upgrade needs a dedicated client
	// pinned to github.com regardless of cfg.GHESHost (see checkReleaseUpgrade).
	// cfg.Token is dropped (releaseUpgradeToken returns "") when a GHES host
	// is configured — it authenticates the GHES instance, not github.com, and
	// would be rejected outright rather than falling back to unauthenticated
	// (see releaseUpgradeToken's doc comment).
	releaseClient := gh.NewClient(releaseUpgradeToken(cfg))
	eng := &Engine{
		reconcileReq:              make(chan struct{}, 1),
		cfg:                       cfg,
		client:                    ghClient,
		releaseClient:             releaseClient,
		hostClient:                ghClient,
		ghAppAuth:                 ghAppReconciler,
		appGitHTTPS:               appGitHTTPS,
		appIdent:                  appIdent,
		skillResolver:             newSkillResolver(pluginDirs),
		claude:                    &RealClaudeInvoker{DebugOutput: cfg.DebugOutput, WS: ws},
		ws:                        ws,
		worktreeManagers:          make(map[string]*WorktreeManager),
		fabrikDir:                 fabrikDir,
		store:                     sharedStore,
		mayNeedWork:               make(map[string]bool),
		seededRepos:               make(map[string]bool),
		checkedAutoMergeRepos:     make(map[string]bool),
		repoAccess:                make(map[string]gh.RepoAccess),
		sem:                       make(chan struct{}, cfg.MaxConcurrent),
		trainSem:                  newTrainSlot(cfg),
		fixSem:                    newFixRoundSlot(cfg.FixRoundSlots),
		mergeTrainEjectionCounts:  make(map[string]int),
		mergeTrainEjectionHeads:   make(map[string]string),
		mergeTrainCIDeferred:      make(map[string]string),
		mergeTrainCloneSkipCounts: make(map[string]int),
		mergeTrainTrials:          make(map[string][]time.Time),
		mergeTrainRunawayAlerted:  make(map[string]int),
		queuedReviewEjects:        make(map[string]map[int]pendingReviewEject),
		queuedCommentEjects:       make(map[string]map[int]*mergeTrainWorkerState),
		pauseIssueMu:              make(map[string]*pauseIssueMuEntry),
		sentinelProbeFailures:     make(map[string]int),
		backoffPrevMultiplier:     1,
		backoffRateLimitRatio:     1.0,
	}
	eng.health.markStarted(time.Now())
	// #2051: the production engine runs the asynchronous merge-train driver — trial state
	// is persisted under .fabrik/state/merge-train/ and evaluated per poll.
	eng.trainRuns = newTrainRunStore(trainRunStateDir(fabrikDir))
	// #2349: the merge-train caps and the usage-limit hold survive a restart.
	eng.decisionStore = newDecisionStore(decisionStateDir(fabrikDir))
	eng.loadDecisionState()
	// #2394: a finished stage whose publication has not landed is recorded here and
	// published on a later poll instead of being run again.
	eng.stageOutcomes = newStageOutcomeStore(stageOutcomeDir(fabrikDir))
	eng.loadStageOutcomes()

	// App-auth's per-repo access signal (#1750 R1): fetched once, eagerly,
	// here — rather than lazily inside resolveRepoAccess — so this single API
	// call can both prime the process-lifetime cache and serve as the one
	// place resolveAppAccessibleRepos' R4 zero-repos hard refusal can run
	// without a second round trip. Skipped entirely in PAT mode
	// (ghAppReconciler == nil), in which case appAccessibleReposReady stays
	// false — resolveAppRepoAccess is never called there.
	if ghAppReconciler != nil {
		result, err := resolveAppAccessibleRepos(ghAppReconciler, cfg.GitHubAppInstallationID)
		if err != nil {
			var noRepos *noAccessibleReposError
			if errors.As(err, &noRepos) {
				// Confirmed, unambiguous misconfiguration (R4): nothing this
				// installation covers will ever dispatch. Refuse startup
				// outright rather than let it run and silently do nothing —
				// mirrors RefuseUserOwnedBoardForAppAuth's precedent for a
				// different structural App-auth misconfiguration.
				return nil, err
			}
			// Any other failure (network error, transient 5xx) is ambiguous,
			// not a definitive "no access" — fail open (R3) by leaving
			// appAccessibleReposReady false, exactly like resolveRepoAccess's
			// own probe-error branch does for PAT mode. Loud rather than a
			// single startup line (R4): this is the entire signal
			// resolveAppRepoAccess will have for every repo until the next
			// restart.
			fmt.Printf("[startup] WARNING: could not list GitHub App installation %d's accessible repositories: %v — "+
				"falling back to fail-open dispatch (assuming every repo is writable) for the rest of this process run\n",
				cfg.GitHubAppInstallationID, err)
		} else {
			eng.appAccessibleRepos = result.repos
			eng.appAccessibleReposTrunc = result.truncated
			eng.appAccessibleReposReady = true
			fmt.Printf("[startup] github-app: installation %d covers %d accessible repositories\n",
				cfg.GitHubAppInstallationID, len(result.repos))
		}
	}

	// Migrate any old-style worktrees (issue-N/) to the new per-repo layout.
	migrateWorktrees(worktreeRoot, func(msg string) { fmt.Printf("[startup] %s", msg) })

	// Migrate any old-style session files (issue-N/) to the new per-repo layout.
	// Must run after migrateWorktrees so namespaced worktree paths exist for remote lookup.
	home, _ := os.UserHomeDir()
	migrateSessions(
		workspace.Default(home).Dir(workspace.Sessions),
		worktreeRoot,
		func(msg string) { fmt.Printf("[startup] %s", msg) },
	)

	// Migrate sessions and logs from ~/.fabrik/ to <cwd>/.fabrik/ (cross-root migration).
	// Must run after migrateSessions so home-dir sessions are already in namespaced layout.
	migrateHomeToProject(ws, func(msg string) { fmt.Printf("[startup] %s", msg) })

	// Wire the github package's diagnostic logger to engine.logf so retry/
	// degradation warnings (e.g. project board indexer mismatches) reach
	// fabrik.log in both TUI and plain-text modes.
	gh.Logf = eng.logf

	// Initialize the read client. CacheImpl is the unified source of truth: the
	// shared store is passed so all mutations — poll-driven Reconcile, engine-side,
	// and (when enabled) webhook-delta-side — flow through one Store instance and
	// reach the same observers (PushUnblockObserver, etc.).
	adapter := boardcache.NewGitHubAdapter(eng.client)
	cacheLogFn := func(format string, args ...any) { eng.logf(0, "cache", format, args...) }
	eng.readClient = boardcache.NewCacheImpl(adapter, sharedStore, cacheLogFn)

	// Route claudeLog through the engine's logger in every mode, not only once
	// SetEvents wires the TUI (#1939). In plain-text (-notui) mode claudeLogf
	// used to stay nil, so every claudeLog line — "invoking", the kill/reap
	// notices, max_wall_time/idle kills, session expiry — went to raw stderr and
	// never reached .fabrik/fabrik.log. Set here in New() only: NewWithDeps
	// builds many engines concurrently in tests, where writing this package
	// global would race.
	claudeLogf = eng.logf

	// Every HTTP outcome of the engine's client feeds the forge-unreachable
	// hold tracker (#2393). NewWithDeps engines have no github.Client; the sim
	// wires its fault table to ObserveForgeResult instead.
	ghClient.SetResultObserver(eng.ObserveForgeResult)

	// Per-endpoint request accounting (#2664): opt-in on the concrete client, on
	// the engine clock so the rolling window follows SetClock.
	eng.usage.recorder = ghClient.EnableUsageAccounting(func() time.Time { return eng.now() })

	// Label-time reads revalidate each events page with If-None-Match (#2670,
	// ADR 2670): an unchanged history is a free 304, and the answer is
	// recomputed from the validated pages, so it is never older than a live read.
	// A dedicated cache: no other engine read becomes conditional.
	ghClient.EnableLabelEventRevalidation()

	eng.installTestFaults() // TEST-ONLY (#2427): inert unless FABRIK_TEST_FAULTS is set on a bed

	if appModeOverride {
		// R4 (#2660): the override refreshes a near-expiry token once before
		// reading it; the gh shim (installed by Run()) covers the rest of the
		// worker's life.
		claudeGHTokenOverrideFn = eng.workerGHToken
	}
	return eng, nil
}

// NewWithDeps creates an Engine with explicit dependencies (for testing).
// worktrees is a convenience parameter: if non-nil, it is registered as the WM
// for cfg.Owner+"/"+cfg.Repo (or "_test/_test" when cfg is empty).
func NewWithDeps(cfg Config, client GitHubClient, claude ClaudeInvoker, worktrees *WorktreeManager) *Engine {
	maxConcurrent := cfg.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	wms := make(map[string]*WorktreeManager)
	eng := &Engine{
		reconcileReq:              make(chan struct{}, 1),
		cfg:                       cfg,
		client:                    client,
		releaseClient:             client,
		claude:                    claude,
		worktreeManagers:          wms,
		store:                     itemstate.NewStore(nil),
		mayNeedWork:               make(map[string]bool),
		seededRepos:               make(map[string]bool),
		checkedAutoMergeRepos:     make(map[string]bool),
		repoAccess:                make(map[string]gh.RepoAccess),
		sem:                       make(chan struct{}, maxConcurrent),
		mergeTrainEjectionCounts:  make(map[string]int),
		mergeTrainEjectionHeads:   make(map[string]string),
		mergeTrainCIDeferred:      make(map[string]string),
		mergeTrainCloneSkipCounts: make(map[string]int),
		mergeTrainTrials:          make(map[string][]time.Time),
		mergeTrainRunawayAlerted:  make(map[string]int),
		queuedReviewEjects:        make(map[string]map[int]pendingReviewEject),
		queuedCommentEjects:       make(map[string]map[int]*mergeTrainWorkerState),
		pauseIssueMu:              make(map[string]*pauseIssueMuEntry),
		sentinelProbeFailures:     make(map[string]int),
		backoffPrevMultiplier:     1,
		backoffRateLimitRatio:     1.0,
	}
	eng.health.markStarted(time.Now())
	if worktrees != nil {
		worktrees.logfFn = eng.logf
		key := cfg.Owner + "/" + cfg.Repo
		if key == "/" {
			key = "_test/_test"
		}
		wms[key] = worktrees
	}
	// Tests use the pass-through GitHub adapter directly so they exercise engine
	// logic without going through CacheImpl's Reconcile/observer machinery — those
	// are covered by boardcache's own tests. Production wiring (in New) always uses
	// CacheImpl as the unified source of truth.
	eng.readClient = boardcache.NewGitHubAdapter(client)
	return eng
}

// RegisterWorktreeManagerForTest registers wm as the WorktreeManager for
// nameWithOwner ("owner/repo") — bypassing the normal ensureRepoReady/
// ensureBareClone dynamic-clone path production always uses (New's engine
// starts with an empty worktreeManagers map and bare-clones every repo it
// touches, including its own, from e.fabrikDir on first access).
//
// Test seam only (ADR-1449, tests/sim). NewWithDeps's own worktrees
// parameter can register at most one repo, keyed off cfg.Owner+"/"+cfg.Repo
// — sufficient for a single-repo test Env, where that key equals the one
// real repo being tested. A multi-repo test Env (cfg.Repo == "", mirroring
// production's own multi-repo instance topology — see
// spawnTargetServedByThisInstance) has no such single key: NewWithDeps would
// register the one supplied wm under the nonsensical "owner/" key, matching
// no real repo, and every repo the engine actually touches would fall
// through to the dynamic ensureBareClone path — which fails outside a
// network-and-real-GitHub-connected environment, exactly the cost
// tests/sim exists to avoid. This lets a multi-repo Env register one
// pre-built, locally-backed WorktreeManager per repo directly instead.
func (e *Engine) RegisterWorktreeManagerForTest(nameWithOwner string, wm *WorktreeManager) {
	wm.logfFn = e.logf
	e.mu.Lock()
	defer e.mu.Unlock()
	wm.restoreRebaseDisabled.Store(e.restoreRebaseDisabledForTest)
	wm.pureRebaseDisabled.Store(e.pureRebaseDisabledForTest)
	wm.scratchExemptDisabled.Store(e.scratchExemptDisabledForTest)
	wm.staleRefCleanupDisabled.Store(e.staleRefCleanupDisabledForTest)
	wm.branchSyncDisabled.Store(e.branchSyncDisabledForTest)
	wm.restoreContentCheckDisabled.Store(e.restoreContentCheckDisabledForTest)
	wm.replayEquivalenceDisabled.Store(e.replayEquivalenceDisabledForTest)
	wm.bareLeasePush.Store(e.bareLeasePushForTest)
	e.worktreeManagers[nameWithOwner] = wm
}

// SetTrainCIPollIntervalForTest overrides pollTrainCI/settleAndMerge's
// hardcoded 30s retry interval — see the trainCIPollInterval field's doc
// comment for why this exists and why it's a duration override rather than a
// Clock-seam concern. Test seam only (ADR-1449, #1452, tests/sim); production
// never calls this, so trainCIPollIntervalOrDefault always returns the
// original 30s literal outside a test.
func (e *Engine) SetTrainCIPollIntervalForTest(d time.Duration) {
	e.trainCIPollInterval = d
}

// SimulateCacheStatusWriteThroughForTest applies the store mutation production's
// boardcache.CacheImpl.UpdateItemStatus performs after an engine-initiated board
// status move (rerouteQueuedMemberOffHolding, advanceToQueued, ...): a
// LocalStatusUpdated, whose StatusChanged flag admits the item to the next poll's
// cycleSet. tests/sim deliberately never wires CacheImpl in (see NewWithDeps), so a
// scenario that depends on the moved item being picked up by the very next poll —
// #1863's comment eject — calls this right after the ejecting poll. Test seam only;
// production never calls this.
func (e *Engine) SimulateCacheStatusWriteThroughForTest(repo string, number int, status string) {
	e.store.Apply(itemstate.LocalStatusUpdated{Repo: repo, Number: number, NewStatus: status})
}

// SetProbeDriftNeutralisationForTest switches off the #2080 fixes one at a time so
// a test can show the behavior they prevent: convergence=true makes the drift
// ledger invalidate on every poll again; terminalSkip=true makes terminal items
// run the linkage-drift check again. Test seam only; production never calls this.
func (e *Engine) SetProbeDriftNeutralisationForTest(convergence, terminalSkip bool) {
	e.probeDrift.setDisabled(convergence)
	e.probeTerminalDriftSkipDisabledForTest = terminalSkip
}

// UseBoardCacheForTest swaps the engine's read client for a real
// boardcache.CacheImpl over the shared store, as New() wires in production, so
// poll() runs the probe-driven refresh (runProbeAndDeepFetch). NewWithDeps
// deliberately wires the bare GitHubAdapter instead, which is why the sim could
// never exercise the probe loop (#2080). It also subscribes the production wake
// observer to a buffered channel and returns it, so a scenario can assert how
// many early polls the store's changes would have requested. Test seam only
// (tests/sim); production never calls this.
func (e *Engine) UseBoardCacheForTest() (*boardcache.CacheImpl, <-chan struct{}) {
	adapter := boardcache.NewGitHubAdapter(e.client)
	cache := boardcache.NewCacheImpl(adapter, e.store, func(format string, args ...any) { e.logf(0, "cache", format, args...) })
	e.readClient = cache
	wake := make(chan struct{}, 4096)
	e.store.Subscribe(newWakeChObserverWithPolicy(wake, e.wakePolicy()))
	e.store.Subscribe(newActionSeqObserver(&e.actionSeq))
	return cache, wake
}

// ItemMilestoneForTest reports the milestone the engine's store holds for an
// item (#1967 R10): the milestone (nil when known-none), whether the store has
// captured it at all, and whether the item is in the store. Reads the store
// directly with no GitHub fallback. Test seam only (tests/sim); production
// never calls this.
func (e *Engine) ItemMilestoneForTest(repo string, number int) (ms *gh.Milestone, known, inStore bool) {
	snap, ok := e.store.Peek(repo, number)
	if !ok {
		return nil, false, false
	}
	st := snap.State()
	return st.Milestone, st.MilestoneKnown, true
}

// SetMergeTrainQueueSortDisabledForTest disables groupQueuedByRepoAndBase's
// deterministic Queued-ordering sort (#1833) — see the
// mergeTrainQueueSortDisabledForTest field's doc comment. Test seam only
// (ADR-1833, tests/sim); production never calls this.
func (e *Engine) SetMergeTrainQueueSortDisabledForTest(disabled bool) {
	e.mergeTrainQueueSortDisabledForTest = disabled
}

// SetMergeTrainLandingGuardDisabledForTest disables the live-status resume guard
// (#1871) — see the mergeTrainLandingGuardDisabledForTest field's doc comment.
// Test seam only (ADR-1871); production never calls this.
func (e *Engine) SetMergeTrainLandingGuardDisabledForTest(disabled bool) {
	e.mergeTrainLandingGuardDisabledForTest = disabled
}

// SetCatchUpPolicyMemoSkipDisabledForTest makes the singleton catch-up ignore its per-repo
// push-policy memo (#2065). Test-only neutralisation seam.
func (e *Engine) SetCatchUpPolicyMemoSkipDisabledForTest(disabled bool) {
	e.catchUpPolicyMemoSkipDisabledForTest = disabled
}

// SetGitHubAppModeForTest puts e into App-auth mode for the App-auth
// dispatch-admission path (resolveRepoAccess/resolveAppRepoAccess,
// engine/startup.go) without a real JWT, a fake installation-repositories
// HTTP server, or any network call. It sets e.ghAppAuth to a zero-value
// *githubauth.Reconciler (legal from any package; the dispatch-admission
// path only ever checks it for non-nil — it never calls a Reconciler
// method at request time, see resolveAppRepoAccess) and writes
// accessibleRepos/truncated directly into e.appAccessibleRepos/
// e.appAccessibleReposTrunc, marking e.appAccessibleReposReady true —
// mirroring the exact field-write pattern engine/app_repo_access_test.go
// already uses from inside this package. accessibleRepos keys are
// lower-cased "owner/repo", matching appAccessibleRepos' own convention.
//
// Test seam only (ADR-1449, tests/sim, #1751); production only ever
// populates these fields via New()'s resolveGitHubAppAuth/
// resolveAppAccessibleRepos. Not re-applied by RestartEnv — a scenario
// that rebuilds the Engine across a restart must call this again on the
// new instance.
func (e *Engine) SetGitHubAppModeForTest(accessibleRepos map[string]bool, truncated bool) {
	e.ghAppAuth = &githubauth.Reconciler{}
	e.appIdent = nil
	e.appAccessibleRepos = accessibleRepos
	e.appAccessibleReposTrunc = truncated
	e.appAccessibleReposReady = true
}

// SetGitHubAppIdentityForTest gives an Engine already in App mode (see
// SetGitHubAppModeForTest) a bot identity: slug is the App slug without
// "[bot]", botUserID the ID GET /users/<slug>[bot] would return. The
// zero-value Reconciler SetGitHubAppModeForTest installs carries no bot
// login, which would leave the lock identity and every mention filter
// keyed on an empty string; this seam supplies one so sim scenarios exercise
// the real App-mode identity paths (#1893). instanceKey stands in for the
// hostname+directory the lock ID is normally derived from, letting a
// scenario model two local instances of one App. Test seam only; like
// SetGitHubAppModeForTest it is not re-applied by RestartEnv.
func (e *Engine) SetGitHubAppIdentityForTest(slug string, botUserID int64, instanceKey string) {
	e.appIdent = newAppIdentity(slug+"[bot]", botUserID, instanceKey, e.fabrikDir)
}

// trainCIPollIntervalOrDefault returns the test-overridden CI poll interval
// when set, otherwise the production default of 30 seconds.
func (e *Engine) trainCIPollIntervalOrDefault() time.Duration {
	if e.trainCIPollInterval > 0 {
		return e.trainCIPollInterval
	}
	return 30 * time.Second
}

// SetGeneratedFilesForTest overrides the declared generated-file mapping
// (generatedFiles) with a single synthetic entry: path regenerated by
// running command. Exposes the unexported generatedFileSpec machinery
// (engine/generated_files.go) to an external test package — needed because
// R4's mixed-generated-file conflict scenario (#1452) requires a generated
// path whose regeneration command is cheap and self-contained, unlike
// production's real docs/llms-full.txt regen script, which depends on
// source files no throwaway sim repo has. Test seam only (ADR-1449, #1452,
// tests/sim); production never calls this, so generatedFileSet always
// returns the real generatedFiles mapping outside a test.
func (e *Engine) SetGeneratedFilesForTest(path string, command []string) {
	e.generatedFilesOverride = []generatedFileSpec{{Path: path, Command: command}}
}

// defaultRepo returns "owner/repo" from cfg, or "" if both are empty.
func (e *Engine) defaultRepo() string {
	if e.cfg.Owner == "" && e.cfg.Repo == "" {
		return ""
	}
	return e.cfg.Owner + "/" + e.cfg.Repo
}

// layout returns the engine's workspace layout (#2470). Engines built outside
// New() (NewWithDeps, tests that set only fabrikDir) get the in-bed default
// under fabrikDir, so every existing path is unchanged.
func (e *Engine) layout() workspace.Layout {
	if e.ws.Bed != "" {
		return e.ws
	}
	return workspace.Default(e.fabrikDir)
}

// worktreesFor returns the WorktreeManager for the given "owner/repo" key.
// Panics if no WM is registered for that repo — callers must call ensureRepoReady first.
func (e *Engine) worktreesFor(nameWithOwner string) *WorktreeManager {
	if nameWithOwner == "" {
		nameWithOwner = e.defaultRepo()
	}
	e.mu.Lock()
	wm, ok := e.worktreeManagers[nameWithOwner]
	e.mu.Unlock()
	if !ok {
		panic(fmt.Sprintf("engine: no WorktreeManager registered for repo %q — ensureRepoReady not called", nameWithOwner))
	}
	return wm
}

// registerWorktrees adds a WorktreeManager for nameWithOwner to the map.
// Idempotent: if a WM is already registered for this repo, returns the existing one.
func (e *Engine) registerWorktrees(nameWithOwner, baseDir, worktreeRoot string) *WorktreeManager {
	e.mu.Lock()
	defer e.mu.Unlock()
	if wm, ok := e.worktreeManagers[nameWithOwner]; ok {
		return wm
	}
	owner, rname := parseOwnerRepo(nameWithOwner)
	// Use "owner-repo" as directory segment to avoid cross-owner collisions.
	dirName := owner + "-" + rname
	wm := NewWorktreeManagerForRepo(baseDir, worktreeRoot, dirName)
	wm.logfFn = e.logf
	wm.restoreRebaseDisabled.Store(e.restoreRebaseDisabledForTest)
	wm.pureRebaseDisabled.Store(e.pureRebaseDisabledForTest)
	wm.scratchExemptDisabled.Store(e.scratchExemptDisabledForTest)
	wm.staleRefCleanupDisabled.Store(e.staleRefCleanupDisabledForTest)
	wm.branchSyncDisabled.Store(e.branchSyncDisabledForTest)
	wm.restoreContentCheckDisabled.Store(e.restoreContentCheckDisabledForTest)
	wm.replayEquivalenceDisabled.Store(e.replayEquivalenceDisabledForTest)
	wm.bareLeasePush.Store(e.bareLeasePushForTest)
	e.worktreeManagers[nameWithOwner] = wm
	return wm
}

// SetWakeCh configures the wake channel. The TUI sends on this channel to
// reset idle backoff and trigger an immediate poll. Must be called before Run().
func (e *Engine) SetWakeCh(ch chan struct{}) {
	e.wakeCh = ch
}

// SetStopCh configures the stop channel. The TUI sends on this channel to
// cancel a specific in-flight issue and apply fabrik:paused. Must be called before Run().
func (e *Engine) SetStopCh(ch chan tui.StopRequest) {
	e.stopCh = ch
}

// SetEvents configures the event channel. Must be called before Run().
// When set, direct stdout writes (pollStatus/pollStatusClear) are suppressed
// because the TUI owns the terminal.
func (e *Engine) SetEvents(ch chan tui.Event) {
	e.events = ch
	tuiMode = ch != nil
	claudeLogf = e.logf
	claudeTUI = ch != nil
	if ch != nil {
		f := func(format string, args ...any) { e.logf(0, "github-app", format+"\n", args...) }
		appAuthLogf.Store(&f)
	}
	if ch != nil {
		claudeTurnProgress = func(issueNumber, turnsUsed, maxTurns int) {
			e.emit(tui.TurnProgressEvent{
				IssueNumber: issueNumber,
				TurnsUsed:   turnsUsed,
				MaxTurns:    maxTurns,
			})
		}
	} else {
		claudeTurnProgress = nil
	}
	// Update logfFn for all registered WorktreeManagers.
	e.mu.Lock()
	for _, wm := range e.worktreeManagers {
		wm.logfFn = e.logf
	}
	e.mu.Unlock()
}

// SetCleanupHook registers fn to be called exactly once before any force-quit
// path (SIGHUP re-exec, second SIGTERM, second SIGHUP). Wraps fn in sync.Once
// so concurrent force-quit goroutines can't invoke it simultaneously. Must be
// called before Run(). No-op when fn is nil.
func (e *Engine) SetCleanupHook(fn func()) {
	if fn == nil {
		return
	}
	var once sync.Once
	e.cleanupHook = func() { once.Do(fn) }
}

// emit sends an event to the channel without blocking. Dropped if the channel is full.
// Use for high-frequency log events where occasional drops are acceptable.
func (e *Engine) emit(ev tui.Event) {
	if e.events == nil {
		return
	}
	select {
	case e.events <- ev:
	default:
	}
}

// emitStructural sends a structural event (JobStarted, JobCompleted, PollStarted,
// PollCompleted) synchronously. Unlike emit/logf, this blocks if the channel is
// full, but events are never dropped. Use only for low-frequency events that must
// not be lost. Callers are worker goroutines or the poll goroutine; the 256-deep
// buffer ensures blocking is extremely rare in normal operation.
func (e *Engine) emitStructural(ev tui.Event) {
	if e.events == nil {
		return
	}
	e.events <- ev
}

// logf emits a LogEvent to the channel (if configured) or prints directly.
// issueNumber == 0 means a poll-level message; it prints as "[tag]" not "[#0 tag]".
func (e *Engine) logf(issueNumber int, tag, format string, args ...any) {
	e.logEvent(issueNumber, "", tag, format, args...)
}

// logfRepo emits a repo-level LogEvent (IssueNumber 0, Repo set to repoKey) —
// used by the merge train, whose activity has no single issue number but does
// have a repo identity, so it can be routed to that repo's job row in the TUI
// (see tui.LogEvent.Repo) instead of clobbering the header status line.
// Plain-text/log-file output is unchanged from logf's issueNumber==0 case
// (repo is a TUI-routing concern only, not a formatting one).
func (e *Engine) logfRepo(repoKey string, tag, format string, args ...any) {
	e.logEvent(0, repoKey, tag, format, args...)
}

// logEvent is the shared implementation behind logf and logfRepo.
//
// Callers need not end their format with "\n": the byte-stream outputs (plain
// stdout and the log file) get exactly one line ending, added only when the
// message does not already end in one (#2583). The sink and the TUI receive
// msg exactly as formatted.
func (e *Engine) logEvent(issueNumber int, repo, tag, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := msg
	if !e.logLineEndingOff.Load() && !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	if sink := e.logSink.Load(); sink != nil && e.events == nil {
		// A per-Engine sink (the sim bed, #2247) replaces the shared stdout. It is
		// a branch ahead of the TUI and stdout paths, not nested inside the stdout
		// one, so the plain-text block below stays exactly as it was on main.
		(*sink)(issueNumber, tag, msg)
	} else if e.events != nil {
		select {
		case e.events <- tui.LogEvent{IssueNumber: issueNumber, Repo: repo, Tag: tag, Message: msg}:
		default:
		}
	} else {
		// Plain-text mode: clear any transient status line before printing.
		pollStatusClear()
		if issueNumber == 0 {
			fmt.Printf("[%s] %s", tag, line)
		} else {
			fmt.Printf("[#%d %s] %s", issueNumber, tag, line)
		}
	}
	// Write to persistent log file in both TUI and plain-text modes.
	e.logMu.Lock()
	if e.logFile != nil {
		ts := time.Now().UTC().Format(time.RFC3339)
		if issueNumber == 0 {
			fmt.Fprintf(e.logFile, "%s [%s] %s", ts, tag, line)
		} else {
			fmt.Fprintf(e.logFile, "%s [#%d %s] %s", ts, issueNumber, tag, line)
		}
	}
	e.logMu.Unlock()
}

func mapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// ErrSkipItem is returned by ensureRepoReady when a repo cannot be cloned and
// the item should be skipped for this poll cycle (but not surfaced as an error).
var ErrSkipItem = errors.New("skip item")

// ensureRepoReady guarantees that a WorktreeManager exists for the repo that
// owns item. On first access it bare-clones the repo to .fabrik/repos/<owner>-<repo>.git.
// Subsequent calls are no-ops (idempotent WM registration). If the clone fails
// it posts a comment, adds fabrik:paused and fabrik:awaiting-input labels,
// records a history entry, and returns ErrSkipItem so the caller skips without
// treating it as a hard error.
//
// Concurrent callers for the same repo are serialized via cloneInFlight: the first
// caller performs the clone while others wait. On failure, only the first caller
// posts the comment/labels; waiters silently return ErrSkipItem — unless a waiter
// is the specific item that owned the failed attempt and its own (already-fetched)
// Labels show fabrik:paused has since been removed, in which case it clears the
// failed entry and becomes the new owner (see ADR-1543's identity-gated retry
// boundary, and the cloneCall.ownerKey doc comment).
func (e *Engine) ensureRepoReady(ctx context.Context, item gh.ProjectItem) error {
	owner, repo := itemOwnerRepo(item, e.defaultRepo())
	if owner == "" || repo == "" {
		return nil // cannot determine repo — let processItem handle it
	}
	nameWithOwner := owner + "/" + repo
	worktreeRoot := e.layout().Dir(workspace.Worktrees)
	callerKey := issueKey(item, e.defaultRepo())

	for {
		// Fast path: already registered (common case after first clone).
		e.mu.Lock()
		_, registered := e.worktreeManagers[nameWithOwner]
		e.mu.Unlock()
		if registered {
			return nil
		}

		// Singleflight-style coordination: elect one goroutine to perform the clone.
		call := &cloneCall{done: make(chan struct{})}
		actual, loaded := e.cloneInFlight.LoadOrStore(nameWithOwner, call)
		if loaded {
			// Another goroutine is already cloning (or has just cloned) this repo.
			existing := actual.(*cloneCall)
			select {
			case <-existing.done:
			case <-ctx.Done():
				return ctx.Err()
			}
			if existing.err != nil {
				// Retry-boundary check: only the item that owned the failed attempt,
				// once its own pause label is confirmed gone, may retry. Any other
				// caller — including same-burst siblings of the original owner —
				// silently skips, exactly as before.
				if existing.ownerKey == callerKey && !hasLabel(item.Labels, "fabrik:paused") {
					// Clear the failed entry so this retry becomes a fresh owner.
					// CompareAndDelete may fail if another goroutine already
					// cleared/replaced it (e.g. a concurrent call for the same
					// item) — either way, re-loop and re-evaluate.
					e.cloneInFlight.CompareAndDelete(nameWithOwner, actual)
					continue
				}
				e.logf(item.Number, "warn", "bare clone of %s already failed for another worker — skipping\n", nameWithOwner)
				return ErrSkipItem
			}
			// Clone succeeded; register the WM using the winner's bareDir.
			e.registerWorktrees(nameWithOwner, existing.dir, worktreeRoot)
			return nil
		}

		// This goroutine is the owner: perform the clone.
		if e.cloneAttemptHook != nil {
			e.cloneAttemptHook(nameWithOwner)
		}
		bareDir, err := ensureBareCloneAs(e.layout().Dir(workspace.Repos), owner, repo, e.cfg.User, e.commitIdentity(), e.cfg.GitSSH, e.cfg.GHESHost)
		call.dir = bareDir
		call.err = err

		if err != nil {
			// Record who owned this failure before releasing waiters, so the
			// retry-boundary check above can identify a legitimate retry later.
			call.ownerKey = callerKey
			// Signal waiters before cleanup so they can read call.err/ownerKey.
			close(call.done)
			// Deliberately NOT deleted here (ADR-1543): deleting before the failure
			// is fully handled let a same-burst sibling become a second owner and
			// duplicate the clone + comment (#1543). The entry now persists until a
			// caller matching ownerKey retries with fabrik:paused confirmed absent.

			msg := fmt.Sprintf("🏭 **Fabrik — cannot clone repo**\n\nFailed to clone `%s/%s`:\n```\n%v\n```\nHuman intervention required. Fix the clone issue and remove `fabrik:paused` to retry.", owner, repo, err)
			e.pauseIssue(item, msg, pauseOpts{
				awaitingInput: true,
				reactRocket:   true,
				cause:         pauseCauseOther,
			})
			// Append a history entry so the TUI records the failure.
			hist := tui.LoadHistory()
			hist = append(hist, tui.HistoryEntry{
				IssueNumber: item.Number,
				Repo:        nameWithOwner,
				Title:       item.Title,
				StageName:   "clone",
				Success:     false,
				CompletedAt: time.Now(),
			})
			tui.SaveHistory(hist)
			e.logf(item.Number, "error", "cannot clone repo %s: %v — pausing issue\n", nameWithOwner, err)
			return ErrSkipItem
		}

		// Success: register the WM, then signal waiters.
		// Leave the cloneInFlight entry in place (closed channel, nil err); future callers
		// will exit at the fast-path registered check before reaching cloneInFlight.
		e.registerWorktrees(nameWithOwner, bareDir, worktreeRoot)
		close(call.done)
		return nil
	}
}

// ensureSpawnTargetReady guarantees that a WorktreeManager exists for
// targetOwner/targetRepo so the pre-Implement spawn step can create child
// issues there. On first access it bare-clones the repo to
// .fabrik/repos/<targetOwner>-<targetRepo>.git via the same singleflight
// coordination used by ensureRepoReady (cloneInFlight key:
// "targetOwner/targetRepo").
//
// Error reporting and label mutations always target parentItem (the spawning
// parent issue), not the target repo — the two repos are different in the
// cross-repo spawn path. Unlike ensureRepoReady's waiters (which silently
// return ErrSkipItem because the reporting item is the same), waiters here
// post their own error comment and labels on parentItem so no parent issue
// silently loses its failure notification when concurrent workers race on the
// same new target repo.
//
// As with ensureRepoReady, a failed cloneInFlight entry is only ever cleared
// by a caller whose own parentItem matches the entry's owner and whose own
// (already-fetched) Labels no longer carry fabrik:paused — the same
// identity-gated retry boundary (ADR-1543), closing the same-burst
// second-owner window that would otherwise run a second concurrent
// `git clone --bare` into the same destination directory.
func (e *Engine) ensureSpawnTargetReady(ctx context.Context, targetOwner, targetRepo string, parentItem gh.ProjectItem) error {
	parentOwner, parentRepo := itemOwnerRepo(parentItem, e.defaultRepo())
	if parentOwner == "" || parentRepo == "" {
		return fmt.Errorf("ensureSpawnTargetReady: cannot determine parent repo for item %d", parentItem.Number)
	}
	nameWithOwner := targetOwner + "/" + targetRepo
	worktreeRoot := e.layout().Dir(workspace.Worktrees)
	callerKey := issueKey(parentItem, e.defaultRepo())

	for {
		// Fast path: already registered.
		e.mu.Lock()
		_, registered := e.worktreeManagers[nameWithOwner]
		e.mu.Unlock()
		if registered {
			return nil
		}

		// Singleflight coordination: elect one goroutine to perform the clone.
		call := &cloneCall{done: make(chan struct{})}
		actual, loaded := e.cloneInFlight.LoadOrStore(nameWithOwner, call)
		if loaded {
			// Another goroutine is already cloning (or has just cloned) this repo.
			// Each parent item is independent here, so every waiter that observes a
			// clone failure must post its own error comment — unlike ensureRepoReady
			// waiters, which silently skip because the same item owns all call sites.
			existing := actual.(*cloneCall)
			select {
			case <-existing.done:
			case <-ctx.Done():
				return ctx.Err()
			}
			if existing.err != nil {
				// Retry-boundary check: only the parent that owned the failed
				// attempt, once its own pause label is confirmed gone, may retry.
				if existing.ownerKey == callerKey && !hasLabel(parentItem.Labels, "fabrik:paused") {
					// Clear the failed entry so this retry becomes a fresh owner.
					// CompareAndDelete may fail if another goroutine already
					// cleared/replaced it — either way, re-loop and re-evaluate.
					e.cloneInFlight.CompareAndDelete(nameWithOwner, actual)
					continue
				}
				e.postSpawnCloneError(parentOwner, parentRepo, parentItem, targetOwner, targetRepo, existing.err)
				return fmt.Errorf("ensureSpawnTargetReady: clone of %s/%s failed: %w", targetOwner, targetRepo, existing.err)
			}
			e.registerWorktrees(nameWithOwner, existing.dir, worktreeRoot)
			return nil
		}

		// This goroutine is the owner: perform the clone.
		if e.cloneAttemptHook != nil {
			e.cloneAttemptHook(nameWithOwner)
		}
		bareDir, err := ensureBareCloneAs(e.layout().Dir(workspace.Repos), targetOwner, targetRepo, e.cfg.User, e.commitIdentity(), e.cfg.GitSSH, e.cfg.GHESHost)
		call.dir = bareDir
		call.err = err

		if err != nil {
			// Record who owned this failure before releasing waiters, so the
			// retry-boundary check above can identify a legitimate retry later.
			call.ownerKey = callerKey
			// Signal waiters before cleanup so they can read call.err/ownerKey.
			close(call.done)
			// Deliberately NOT deleted here (ADR-1543): see ensureRepoReady's
			// identical comment. A second owner here would run a second concurrent
			// `git clone --bare` into the same directory — the exact corruption
			// race ADR-022 exists to prevent, so this matters more here, not less.
			e.postSpawnCloneError(parentOwner, parentRepo, parentItem, targetOwner, targetRepo, err)
			return fmt.Errorf("ensureSpawnTargetReady: clone of %s/%s: %w", targetOwner, targetRepo, err)
		}

		// Success: register WM, then signal waiters.
		e.registerWorktrees(nameWithOwner, bareDir, worktreeRoot)
		close(call.done)
		return nil
	}
}

// postSpawnCloneError posts an error comment and adds fabrik:paused +
// fabrik:awaiting-input to parentItem when an on-demand clone of a spawn
// target repo fails.
func (e *Engine) postSpawnCloneError(parentOwner, parentRepo string, parentItem gh.ProjectItem, targetOwner, targetRepo string, cloneErr error) {
	msg := fmt.Sprintf("🏭 **Fabrik — pre-Implement spawn failed**\n\nFailed to clone spawn target `%s/%s`:\n```\n%v\n```\nFix the clone issue (SSH key, PAT access) and remove `fabrik:paused` to retry.",
		targetOwner, targetRepo, cloneErr)
	e.pauseIssue(parentItem, msg, pauseOpts{
		awaitingInput: true,
		cause:         pauseCauseOther,
	})
	e.logf(parentItem.Number, "error", "cannot clone spawn target %s/%s: %v — pausing parent\n", targetOwner, targetRepo, cloneErr)
}

// trainSlotCapacity is the size of the reserved merge-train worker slot (#2115,
// ADR 2115): one when merge_train is on, none otherwise. It is a fixed count — there
// is deliberately no configuration key for it.
func trainSlotCapacity(cfg Config) int {
	if cfg.MergeTrain == "on" {
		return 1
	}
	return 0
}

// newTrainSlot builds the reserved-slot channel for cfg, or nil when merge_train is
// off so "merge_train off changes nothing" holds structurally.
func newTrainSlot(cfg Config) chan struct{} {
	n := trainSlotCapacity(cfg)
	if n == 0 {
		return nil
	}
	return make(chan struct{}, n)
}

// EnableTrainReservedSlotForTest creates the reserved merge-train slot on an engine
// built by NewWithDeps, which leaves it nil by default so the #2046 slot tests keep
// observing a single pool. A no-op unless merge_train is on.
func (e *Engine) EnableTrainReservedSlotForTest() {
	e.trainSem = newTrainSlot(e.cfg)
}

// trainSlotUsage reports the reserved merge-train slot's occupancy: slots in use and
// its capacity (0, 0 when no slot exists). Exact and safe to call concurrently.
func (e *Engine) trainSlotUsage() (inUse, capacity int) {
	return len(e.trainSem), cap(e.trainSem)
}

// HoldGeneralWorkerSlotsForTest occupies every general (max_concurrent) worker slot, as
// a saturated pool of stage workers would, and returns the function that frees them.
// Test seam only (#2115, tests/sim); never called in production.
func (e *Engine) HoldGeneralWorkerSlotsForTest() (release func()) {
	n := cap(e.sem)
	for i := 0; i < n; i++ {
		e.sem <- struct{}{}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for i := 0; i < n; i++ {
				<-e.sem
			}
		})
	}
}

// newFixRoundSlot builds the reserved fix-round slot channel (#2490, ADR 2490), or
// nil when n <= 0 so "0 changes nothing" holds structurally.
func newFixRoundSlot(n int) chan struct{} {
	if n <= 0 {
		return nil
	}
	return make(chan struct{}, n)
}

// EnableFixRoundSlotsForTest creates n reserved fix-round slots on an engine built
// by NewWithDeps, which leaves them nil so the existing slot tests keep observing a
// single pool. Test seam only (#2490).
func (e *Engine) EnableFixRoundSlotsForTest(n int) {
	e.fixSem = newFixRoundSlot(n)
}

// SetFixRoundReservationDisabledForTest makes fix rounds ignore the reserved slot, as
// if it did not exist (the SC-005 neutralisation seam, #2490). Per-Engine.
func (e *Engine) SetFixRoundReservationDisabledForTest(disabled bool) {
	e.fixReservationOff.Store(disabled)
}

// fixRoundSlotUsage reports the reserved fix-round slots' occupancy: slots in use
// and capacity (0, 0 when none exist). Exact and safe to call concurrently.
func (e *Engine) fixRoundSlotUsage() (inUse, capacity int) {
	return len(e.fixSem), cap(e.fixSem)
}

// FixRoundSlotUsageForTest reports reserved fix-round slot occupancy.
// Test seam only (#2490).
func (e *Engine) FixRoundSlotUsageForTest() (inUse, capacity int) {
	return e.fixRoundSlotUsage()
}

// WorkerSlotUsageForTest reports general-pool and reserved-train-slot occupancy.
// Test seam only (#2115, tests/sim).
func (e *Engine) WorkerSlotUsageForTest() (general, train, trainMax int) {
	train, trainMax = e.trainSlotUsage()
	return len(e.sem), train, trainMax
}
