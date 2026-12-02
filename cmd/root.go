package cmd

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/handarbeit/fabrik/config"
	"github.com/handarbeit/fabrik/engine"
	"github.com/handarbeit/fabrik/internal/claudeprofile"
	"github.com/handarbeit/fabrik/internal/pollctl"
	"github.com/handarbeit/fabrik/internal/workspace"
	fabrikplugin "github.com/handarbeit/fabrik/plugin"
	"github.com/handarbeit/fabrik/stages"
	"github.com/handarbeit/fabrik/tui"
	"github.com/handarbeit/fabrik/warnings"
	"github.com/mattn/go-isatty"
)

// testReadyCh is set by tests to receive a signal once engine.Run has
// registered its signal handlers. This prevents SIGINT from arriving before
// signal.Notify is installed, which would terminate the process.
var testReadyCh chan struct{}

// testResolvedConfigHook is set by tests to observe the fully-resolved Config
// immediately before engine.New is called. When set, Execute returns nil
// right after invoking it, short-circuiting before the engine is constructed.
var testResolvedConfigHook func(Config)

type Config struct {
	Owner                      string
	Repo                       string
	ProjectNum                 int
	OwnerType                  string
	User                       string
	Token                      string
	StagesDir                  string
	Yolo                       bool
	AutoUpgrade                bool
	GitSSH                     bool
	TUI                        bool
	PollSeconds                int
	RetryBackoffSeconds        int // seconds before re-dispatching an incomplete stage; independent of PollSeconds (#1831)
	MaxConcurrent              int
	MaxRetries                 int
	MaxSliceRetries            int    // Max turn-cap preemption cycles per stage; 0 means use default (10; #1199)
	MaxResumeFailures          int    // Max consecutive failed --resume attempts per (issue, stage) session before discarding the session pointer and cold-starting; 0 means use default (2; #1414)
	MaxToolsDeniedRetries      int    // Max consecutive tool-permission-denial exits per stage before pausing; 0 means use default (3; #1523)
	ReviewWaitTimeout          int    // minutes; 0 means use default (15)
	MaxReviewCycles            int    // 0 means use default (5)
	CIWaitTimeout              int    // minutes; CI-gate liveness-stall dwell; 0 means use default (30) (ADR-1410)
	ChannelHeldMax             int    // events held per MCP channel subscriber while no session is attached; 0 means use default (200); oldest are dropped with a notice (#1968)
	RetryStarvedThreshold      int    // minutes a due stage retry may go undispatched before a retry-starved channel event; 0 means use default (5) (#2170)
	ItemWedgedThreshold        int    // minutes a gate may hold an item with no worker dispatched or queued before an item-wedged channel event; 0 means use default (10) (#2170)
	CacheDivergenceWindow      int    // minutes within which a reconcile/deep-fetch/probe reverting an engine write is reported as cache-divergence; 0 means use default (5) (#2170)
	StallThreshold             int    // minutes; how long an item may show no observable progress before the local read API (fabrik mcp) classifies it stalled; 0 means use default (30) (#1967)
	ClaudeAuthProbeInterval    int    // minutes between probes while the Claude authentication hold stands; 0 means use default (5) (#2642)
	MergeStateUnknownTimeout   int    // minutes; bound on a continuously unknown PR merge state at the merge gate; 0 means use default (30) (#2302)
	CIBackstopTimeout          int    // minutes; absolute fabrik:awaiting-ci cap independent of CI duration; 0 means use default (240 = 4h) (ADR-1410, R5)
	WorkerStaleMins            int    // minutes; 0 means use default (5)
	MaxCiFixCycles             int    // 0 means use default (5)
	MaxRebaseCycles            int    // 0 means use default (3)
	MaxEnqueueCycles           int    // 0 means use default (5)
	ConvergenceBudget          string // Go duration string; "" means use default (30m); "0" means disabled
	AutoMergeStrategy          string // MERGE, SQUASH, or REBASE; "" means use default (MERGE)
	MergeQueue                 string // auto or off; "" means use default (auto)
	MergeTrain                 string // on or off; "" means use default (off)
	SingletonCatchUp           string // merge or off; "" means use default (merge) (#2044)
	MergeTrainOverlapIgnore    string // comma-separated path globs left out of the merge-train overlap check; "" means none (#2047)
	MaxBatchSize               int    // 0 means use default (5)
	MaxBisectValidations       int    // 0 means derive default (2·⌈log₂(MaxBatchSize)⌉+1)
	MaxTrainRebaseCycles       int    // 0 means use default (3)
	MaxTrainAutoRepairAttempts int    // per member per base SHA; default 1; 0 disables red-singleton auto-repair (#2045)
	FixRoundSlots              int    // reserved worker slots for review/CI-fix/rebase rounds, on top of MaxConcurrent; 0 disables (#2490)
	PeriodicReEvalInterval     int    // minutes; safety-net interval for the periodic re-evaluation while webhook ingestion is reliable; 0 = auto (30) (#2532)
	MaxStageDispatches         int    // per item, per stage episode; default 25; 0 disables the dispatch bound (#2395)
	MaxTrainTrialsPerWindow    int    // 0 means use default (20)
	TrainTrialWindowMinutes    int    // 0 means use default (60)
	MaxCommentCyclesPerWindow  int    // Comment-processing circuit breaker: 0 means use default (10)
	CommentCycleWindowMinutes  int    // Comment-processing circuit breaker: 0 means use default (30)
	MaxNoOpCommentCycles       int    // Success-agnostic comment-processing circuit breaker: 0 means use default (10)
	ClaudeWaitDelay            int    // seconds; 0 means use default (30)
	PostPushDwell              int    // seconds; 0 means use default (90)
	KillGraceSigInt            string // Go duration string; "" means use default (10s); "0s" skips SIGINT step
	KillGraceSigTerm           string // Go duration string; "" means use default (10s)
	DrainDeadline              string // Go duration string; "" means use default (30s); bounds the clean-stop drain (ADR-1393)
	DebugOutput                bool
	SymlinkEnv                 bool
	WorktreeBoundaryAudit      bool
	PluginDir                  string
	PluginDirs                 string   // comma-separated --plugin-dirs flag / FABRIK_PLUGIN_DIRS value (ADR 2136)
	PluginDirList              []string // resolved additional workflow plugin directories, loaded after the base plugin (ADR 2136)
	Webhooks                   bool
	WebhookPort                int
	WebhookEvents              string // comma-separated; empty means default event set
	EventSource                string // "" or "poll" (default), "direct" or "tailscale" — see engine.Config.EventSource
	DirectListen               string // host:port the direct App webhook transport listens on (event_source: direct); required then
	AppWebhookPath             string // URL path the direct transport serves; "" = /webhook
	AppWebhookSecretEnv        string // env var name holding the App webhook secret for event_source: direct; "" = FABRIK_GITHUB_WEBHOOK_SECRET
	TailscaleHostname          string // tailnet hostname of the embedded node (event_source: tailscale); required then
	TailscaleAuthKeyEnv        string // env var name holding the tagged pre-approved Tailscale auth key; "" = FABRIK_TS_AUTHKEY
	TailscaleStateDir          string // tsnet node state directory; "" = .fabrik/state/tailscale
	StatusPollSeconds          int    // Layer 2 status-only sweep cadence in seconds; 0 = use default (15)
	ReconcileInterval          int    // seconds; 0 means use default (180 = 3 min); also FABRIK_RECONCILE_INTERVAL
	JanitorIntervalHours       int    // hours; 1 = default; 0 disables the janitor
	LogRetentionDays           int    // days; 14 = default; 0 disables age-based log pruning
	LogMaxBytes                int64  // bytes; 2147483648 = default; 0 disables size-cap pruning
	SessionRetentionDays       int    // days; 14 = default; 0 disables age-based session pruning
	ArchiveAfter               string // Go duration string; "" means use default (168h = 1 week); also FABRIK_ARCHIVE_AFTER
	ArchiveDone                string // on or off; "" means use default (on); also FABRIK_ARCHIVE_DONE
	WorkspaceRoot              string // workspace root flag value (also FABRIK_WORKSPACE_ROOT, workspace_root); resolved by internal/workspace
	ClaudeConfigDir            string // Claude profile dir flag value (also FABRIK_CLAUDE_CONFIG_DIR, .env, claude_config_dir); resolved by internal/claudeprofile
	GHESHost                   string // GitHub Enterprise Server hostname, e.g. "github.example.com"; "" means github.com (also FABRIK_GHES_HOST)
	// GitHubAppID, GitHubAppPrivateKeyPath, and GitHubAppInstallationID
	// together configure GitHub App authentication (#1713) as a second,
	// co-equal path alongside Token — all three must be set together or
	// none at all (enforced by engine.New()); the zero value (all unset,
	// the default) means PAT mode, byte-identical to pre-#1713 behavior.
	// Also FABRIK_GITHUB_APP_ID / FABRIK_GITHUB_APP_PRIVATE_KEY_PATH /
	// FABRIK_GITHUB_APP_INSTALLATION_ID and their config.yaml equivalents
	// (github_app_id / github_app_private_key_path / github_app_installation_id).
	GitHubAppID             int64
	GitHubAppPrivateKeyPath string
	GitHubAppInstallationID int64
	// NoBrowser suppresses App auth's guided-install browser-open. Default
	// true (suppressed) — the inverse of Pruefer's own no_browser default,
	// since the engine is a daemon rather than a first-run setup flow
	// (#1763, R2). Also --no-browser=false / FABRIK_NO_BROWSER=false /
	// config.yaml's no_browser: false (AC2, re-enables it).
	NoBrowser bool
	// ReplayFailedDeliveries enables delivery replay for a direct or tailscale App
	// webhook receiver (#2144). Default true; ignored for other event sources. Also
	// --replay-failed-deliveries=false / FABRIK_REPLAY_FAILED_DELIVERIES=false /
	// config.yaml's replay_failed_deliveries: false.
	ReplayFailedDeliveries bool
	// ResumeAfterCleanStop resumes issues paused by a daemon clean stop on the
	// next startup (#2486). Default true; also --resume-after-clean-stop=false /
	// FABRIK_RESUME_AFTER_CLEAN_STOP=false / config.yaml's
	// resume_after_clean_stop: false.
	ResumeAfterCleanStop bool
}

func Execute() error {
	resetConfigFallbacks()
	// Install a custom usage function before any subcommand dispatch so it fires
	// for the main daemon path (subcommands return early and never reach flag.Parse).
	// We set both flag.Usage (package-level) and flag.CommandLine.Usage (FlagSet
	// field) so the custom function is invoked regardless of whether CommandLine
	// was replaced by a test harness (resetFlags replaces CommandLine but doesn't
	// install the commandLineUsage hook that normally delegates to flag.Usage).
	customUsage := func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "Fabrik — GitHub Project board orchestration for Claude Code\n\n")
		fmt.Fprintf(out, "Usage: fabrik [flags] | fabrik <subcommand> [args]\n\n")
		fmt.Fprintf(out, "Subcommands:\n")
		fmt.Fprintf(out, "  init [<project-url>]      Initialize .fabrik/ in the current directory\n")
		fmt.Fprintf(out, "  watch <issue-number>      Watch a single issue's Claude session live\n")
		fmt.Fprintf(out, "  resume <issue-number>     Resume an interactive Claude session for an issue\n")
		fmt.Fprintf(out, "  upgrade                   Upgrade the Fabrik binary and plugin skills\n")
		fmt.Fprintf(out, "  refresh-stages            Show (or apply) missing stage YAML keys from embedded defaults\n")
		fmt.Fprintf(out, "  repair-board [--apply]    Show (or apply) missing Status columns and display fields on the configured project board\n")
		fmt.Fprintf(out, "  mcp [--dir <fabrik-dir>]  Run a stdio MCP server with read-only overseer tools backed by the running daemon\n")
		fmt.Fprintf(out, "  stream-filter             Filter and pretty-print Claude streaming JSON (stdin → stdout)\n\n")
		fmt.Fprintf(out, "Flags:\n")
		flag.CommandLine.PrintDefaults()
	}
	flag.Usage = customUsage
	flag.CommandLine.Usage = customUsage

	// Dispatch subcommands before flag parsing so they get their own flag sets.
	if len(os.Args) > 1 && os.Args[1] == "init" {
		return runInit(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "upgrade" {
		return runUpgrade(os.Args[2:])
	}
	if len(os.Args) > 1 && (os.Args[1] == "stream-filter" || os.Args[1] == "_stream-filter") {
		RunStreamFilter()
		return nil
	}
	if len(os.Args) > 1 && os.Args[1] == "watch" {
		return runWatch(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "resume" {
		return runResume(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "_debug-server" {
		RunDebugServer()
		return nil
	}
	if len(os.Args) > 1 && os.Args[1] == "refresh-stages" {
		return runRefreshStages(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "repair-board" {
		return runRepairBoard(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		return runMCP(os.Args[2:])
	}
	cfg := &Config{}

	var versionFlag bool
	flag.BoolVar(&versionFlag, "version", false, "Print the fabrik version and exit")

	flag.StringVar(&cfg.Owner, "owner", "", "GitHub repository owner")
	flag.StringVar(&cfg.Repo, "repo", "", "GitHub repository name")
	flag.IntVar(&cfg.ProjectNum, "project", 0, "GitHub project number")
	flag.StringVar(&cfg.User, "user", "", "Your GitHub login; required in PAT mode, ignored under GitHub App authentication")
	flag.StringVar(&cfg.Token, "token", "", "GitHub token (or set GITHUB_TOKEN env var)")
	flag.StringVar(&cfg.StagesDir, "stages", "./.fabrik/stages", "Directory containing stage YAML configs")
	flag.BoolVar(&cfg.Yolo, "yolo", false, "Auto-advance issues through stages without waiting for human input; also auto-merges the linked PR when Validate completes")
	flag.BoolVar(&cfg.GitSSH, "ssh", false, "Use SSH clone URLs (git@github.com) instead of HTTPS")
	flag.BoolVar(&cfg.AutoUpgrade, "auto-upgrade", false, "When idle, check GitHub Releases for a newer version and self-upgrade; dev builds (built from source) rebuild from origin/main instead")
	var noTUI bool
	flag.BoolVar(&noTUI, "notui", false, "Disable the interactive TUI dashboard (default: enabled when a real terminal is detected)")
	flag.IntVar(&cfg.PollSeconds, "poll", 30, "Polling interval in seconds")
	flag.IntVar(&cfg.RetryBackoffSeconds, "retry-backoff", defaultRetryBackoffSeconds, "Seconds to wait before re-dispatching a stage after an incomplete attempt. Independent of --poll, which governs GitHub API cadence (#1831). Minimum 1. Also FABRIK_RETRY_BACKOFF / retry_backoff.")
	flag.IntVar(&cfg.MaxConcurrent, "max-concurrent", 5, "Maximum number of concurrent issue workers")
	flag.IntVar(&cfg.MaxRetries, "max-retries", 3, "Max failed stage attempts before pausing the issue (0 = unlimited)")
	flag.IntVar(&cfg.PeriodicReEvalInterval, "periodic-reeval-interval", 0, "Minutes between periodic re-evaluations of an in-pipeline item while webhook ingestion is reliable for its repo; the safety net behind event-driven admission (0 = auto, 30; minimum 1; also FABRIK_PERIODIC_REEVAL_INTERVAL; #2532)")
	flag.IntVar(&cfg.FixRoundSlots, "fix-round-slots", 0, "Reserved worker slots, on top of --max-concurrent, usable only by review, CI-fix and rebase rounds (0 = disabled, the default; also FABRIK_FIX_ROUND_SLOTS; #2490)")
	flag.IntVar(&cfg.MaxStageDispatches, "max-stage-dispatches", defaultMaxStageDispatches, "Maximum number of times one stage of one item is dispatched in a single episode (every dispatch counts, whatever its outcome) before the item is paused for a human (0 = disable the bound; default 25; also FABRIK_MAX_STAGE_DISPATCHES; #2395)")
	flag.IntVar(&cfg.MaxSliceRetries, "max-slice-retries", 0, "Maximum number of turn-cap preemption cycles per stage before pausing — a large job resuming across multiple slices is not a failure and is bounded separately from max-retries (0 = use default of 10; also FABRIK_MAX_SLICE_RETRIES; #1199)")
	flag.IntVar(&cfg.MaxResumeFailures, "max-resume-failures", 0, "Maximum number of consecutive failed --resume attempts for one (issue, stage) session before discarding the session pointer and cold-starting — independent of max-retries, since a failed resume attempt is not charged against it (0 = use default of 2; also FABRIK_MAX_RESUME_FAILURES; #1414)")
	flag.IntVar(&cfg.MaxToolsDeniedRetries, "max-tools-denied-retries", 0, "Maximum number of consecutive tool-permission-denial exits per stage before pausing — independent of max-retries, since a permission misconfiguration is not a stage failure (0 = use default of 3; also FABRIK_MAX_TOOLS_DENIED_RETRIES; #1523)")
	flag.IntVar(&cfg.ReviewWaitTimeout, "review-wait-timeout", 0, "Maximum time in minutes to wait for PR reviewers before advancing (0 = use default of 15; also FABRIK_REVIEW_WAIT_TIMEOUT)")
	flag.IntVar(&cfg.MaxReviewCycles, "max-review-cycles", 0, "Maximum number of review-and-fix cycles per issue (0 = use default of 5; also FABRIK_MAX_REVIEW_CYCLES)")
	flag.IntVar(&cfg.CIWaitTimeout, "ci-wait-timeout", 0, "CI-gate liveness-stall dwell in minutes: how long CI may show no observable progress before pausing (0 = use default of 30; also FABRIK_CI_WAIT_TIMEOUT). Does NOT bound total CI duration — a suite that is alive and progressing waits indefinitely; see --ci-backstop-timeout for the absolute cap (ADR-1410)")
	flag.IntVar(&cfg.ChannelHeldMax, "channel-held-max", 0, "Events held per fabrik mcp channel subscriber while no session with that name is attached; beyond it the oldest are dropped with a notice (0 = use default of 200; also FABRIK_CHANNEL_HELD_MAX)")
	flag.IntVar(&cfg.RetryStarvedThreshold, "retry-starved-threshold", 0, "Minutes a due stage retry may go undispatched before a retry-starved channel event is published (0 = use default of 5; also FABRIK_RETRY_STARVED_THRESHOLD)")
	flag.IntVar(&cfg.ItemWedgedThreshold, "item-wedged-threshold", 0, "Minutes a gate may hold an item with no worker dispatched or queued before an item-wedged channel event is published (0 = use default of 10; also FABRIK_ITEM_WEDGED_THRESHOLD)")
	flag.IntVar(&cfg.CacheDivergenceWindow, "cache-divergence-window", 0, "Minutes within which a reconcile, deep fetch or probe that reverts an engine write is reported as cache-divergence (0 = use default of 5; also FABRIK_CACHE_DIVERGENCE_WINDOW)")
	flag.IntVar(&cfg.StallThreshold, "stall-threshold", 0, "Minutes an item may show no observable progress (no worker activity, no status or label change) before the fabrik mcp overseer tools classify it stalled (0 = use default of 30; also FABRIK_STALL_THRESHOLD)")
	flag.IntVar(&cfg.ClaudeAuthProbeInterval, "claude-auth-probe-interval", 0, "Minutes between probe invocations while the Claude authentication hold stands (0 = use default of 5; also FABRIK_CLAUDE_AUTH_PROBE_INTERVAL; #2642)")
	flag.IntVar(&cfg.MergeStateUnknownTimeout, "merge-state-unknown-timeout", 0, "Minutes a PR's merge state may stay unknown (mergeable=null / mergeable_state=unknown) at the merge gate before the item is paused (0 = use default of 30; also FABRIK_MERGE_STATE_UNKNOWN_TIMEOUT; #2302)")
	flag.IntVar(&cfg.CIBackstopTimeout, "ci-backstop-timeout", 0, "Absolute cap in minutes on how long an item may sit in fabrik:awaiting-ci under any classification, bounding per-poll cost independent of CI duration (0 = use default of 240 = 4h; also FABRIK_CI_BACKSTOP_TIMEOUT; ADR-1410)")
	flag.IntVar(&cfg.WorkerStaleMins, "worker-stale-timeout", 0, "Minutes before a stale worker heartbeat triggers PID-liveness check (0 = use default of 5; also FABRIK_WORKER_STALE_TIMEOUT)")
	flag.IntVar(&cfg.MaxCiFixCycles, "max-ci-fix-cycles", 0, "Maximum number of CI-fix cycles per issue before pausing (0 = use default of 5; also FABRIK_MAX_CI_FIX_CYCLES)")
	flag.IntVar(&cfg.MaxRebaseCycles, "max-rebase-cycles", 0, "Maximum number of rebase-reinvoke cycles per issue before pausing (0 = use default of 3; also FABRIK_MAX_REBASE_CYCLES)")
	flag.IntVar(&cfg.MaxEnqueueCycles, "max-enqueue-cycles", 0, "Maximum number of merge-queue re-enqueue cycles per issue before pausing (0 = use default of 5; also FABRIK_MAX_ENQUEUE_CYCLES)")
	flag.StringVar(&cfg.ConvergenceBudget, "convergence-budget", "", "Wall-clock budget for post-Validate yolo convergence (Go duration: 30m, 1h; \"0\" disables; also FABRIK_CONVERGENCE_BUDGET)")
	flag.StringVar(&cfg.AutoMergeStrategy, "auto-merge-strategy", "", "Merge method for GitHub auto-merge: MERGE, SQUASH, or REBASE (also FABRIK_AUTO_MERGE_STRATEGY; default MERGE)")
	flag.StringVar(&cfg.MergeQueue, "merge-queue", "", "Merge queue routing for yolo path: auto (enqueue when repo uses merge queue) or off (skip enqueue; direct merge may fail on queue-required repos; also FABRIK_MERGE_QUEUE; default auto)")
	flag.StringVar(&cfg.MergeTrain, "merge-train", "", "Fabrik-internal merge train: on (advance yolo Validate completions to Queued column for batched landing) or off (also FABRIK_MERGE_TRAIN; default off)")
	flag.StringVar(&cfg.SingletonCatchUp, "singleton-catch-up", "", "Merge-train singleton catch-up: merge (merge the pinned base into a behind singleton's own branch and land it via the fast path) or off (build a trial branch instead, e.g. for repos that forbid merge commits on PR branches; also FABRIK_SINGLETON_CATCH_UP; default merge)")
	flag.StringVar(&cfg.MergeTrainOverlapIgnore, "merge-train-overlap-ignore", "", "Comma-separated path globs (lockfiles, changelogs, generated files) excluded from the merge-train batch overlap check, e.g. '**/*.lock,CHANGELOG.md'; a fresh batch never admits two members that change the same non-ignored path (also FABRIK_MERGE_TRAIN_OVERLAP_IGNORE or merge_train_overlap_ignore in config.yaml; default none — every path counts)")
	flag.IntVar(&cfg.MaxBatchSize, "max-batch-size", 0, "Maximum Queued items landed in a single merge-train batch, ordered by entry (0 = use default of 5; smaller = cheaper worst-case bisection, fewer N² savings; also FABRIK_MAX_BATCH_SIZE)")
	flag.IntVar(&cfg.MaxBisectValidations, "max-bisect-validations", 0, "Maximum combined validations per red merge-train batch before degrading to one-at-a-time landing (0 = derive 2·⌈log₂(max-batch-size)⌉+1, ≈7 at the default batch size; also FABRIK_MAX_BISECT_VALIDATIONS)")
	flag.IntVar(&cfg.MaxTrainRebaseCycles, "max-train-rebase-cycles", 0, "Maximum main-moved rebase+revalidate cycles for a merge-train batch before dissolving it back to Queued (0 = use default of 3; also FABRIK_MAX_TRAIN_REBASE_CYCLES)")
	flag.IntVar(&cfg.MaxTrainAutoRepairAttempts, "max-train-auto-repair-attempts", defaultMaxTrainAutoRepairAttempts, "Merge-train red-singleton auto-repair: maximum repair Validate runs per member per base SHA before pausing for a human (0 = disable auto-repair and pause as before; default 1; also FABRIK_MAX_TRAIN_AUTO_REPAIR_ATTEMPTS)")
	flag.IntVar(&cfg.MaxTrainTrialsPerWindow, "max-train-trials-per-window", 0, "Runaway guard: maximum trial-branch creations with zero successful lands within the window before pausing all Queued members (0 = use default of 20; also FABRIK_MAX_TRAIN_TRIALS_PER_WINDOW)")
	flag.IntVar(&cfg.TrainTrialWindowMinutes, "train-trial-window", 0, "Runaway guard: rolling window in minutes over which max-train-trials-per-window is measured (0 = use default of 60; also FABRIK_TRAIN_TRIAL_WINDOW)")
	flag.IntVar(&cfg.MaxCommentCyclesPerWindow, "max-comment-cycles-per-window", 0, "Comment-processing circuit breaker: maximum non-advancing comment-processing invocations for an issue within the window before pausing it (0 = use default of 10; also FABRIK_MAX_COMMENT_CYCLES_PER_WINDOW)")
	flag.IntVar(&cfg.CommentCycleWindowMinutes, "comment-cycle-window", 0, "Comment-processing circuit breaker: rolling window in minutes over which max-comment-cycles-per-window is measured (0 = use default of 30; also FABRIK_COMMENT_CYCLE_WINDOW)")
	flag.IntVar(&cfg.MaxNoOpCommentCycles, "max-no-op-comment-cycles", 0, "Success-agnostic comment-processing circuit breaker: maximum consecutive comment-processing invocations for the same issue and stage that produce no observable progress (no commit, no issue-body update, no FABRIK_STAGE_COMPLETE) before pausing, regardless of whether each invocation itself exited successfully. Deliberately higher than --max-review-cycles's default (5), not equal to it, since both counters observe the same dispatch funnel but only this one never refunds (0 = use default of 10; also FABRIK_MAX_NO_OP_COMMENT_CYCLES; #1555)")
	flag.IntVar(&cfg.ClaudeWaitDelay, "claude-wait-delay", 0, "Seconds to wait after Claude exits before recovering buffered output when grandchildren hold stdout pipe open (0 = use default of 30; also FABRIK_CLAUDE_WAIT_DELAY)")
	flag.IntVar(&cfg.PostPushDwell, "post-push-dwell", 0, "Seconds to wait after a PR force-push before clearing the CI gate as 'no CI configured' (0 = use default of 90; also FABRIK_POST_PUSH_DWELL)")
	flag.BoolVar(&cfg.DebugOutput, "debug-output", false, "Save Claude stage output to the workspace debug/ directory for debugging")
	flag.BoolVar(&cfg.SymlinkEnv, "symlink-env", false, "Symlink the fabrik-dir .env file into each issue worktree at creation time (also FABRIK_SYMLINK_ENV)")
	flag.BoolVar(&cfg.WorktreeBoundaryAudit, "worktree-boundary-audit", false, "Enable Layer 2 cross-repo ref-mutation audit (default off pending #808 root-cause fix; also FABRIK_WORKTREE_BOUNDARY_AUDIT)")
	flag.StringVar(&cfg.PluginDir, "plugin-dir", "", "Path to Fabrik plugin directory (for development; REPLACES the base Fabrik plugin — use --plugin-dirs to add plugins alongside it; also FABRIK_PLUGIN_DIR, no config.yaml key)")
	flag.StringVar(&cfg.PluginDirs, "plugin-dirs", "", "Comma-separated additional workflow plugin directories passed to every worker after the base Fabrik plugin; relative paths resolve against the Fabrik directory; each needs a .claude-plugin/plugin.json with a unique name (also FABRIK_PLUGIN_DIRS or plugin_dirs in config.yaml; ADR 2136)")
	flag.BoolVar(&cfg.Webhooks, "webhooks", false, "Enable webhook-driven event delivery via gh webhook forward (requires gh ≥ 2.32.0; also FABRIK_WEBHOOKS)")
	flag.IntVar(&cfg.WebhookPort, "webhook-port", 0, "Local port for the webhook HTTP listener (0 = OS-assigned; also FABRIK_WEBHOOK_PORT)")
	flag.StringVar(&cfg.WebhookEvents, "webhook-events", "", "Comma-separated list of GitHub event types to subscribe to (default: all supported events; also FABRIK_WEBHOOK_EVENTS)")
	flag.StringVar(&cfg.EventSource, "event-source", "", "Event ingestion transport: 'poll' (default), 'direct' or 'tailscale'. direct and tailscale require GitHub App auth. 'hookdeck' was removed in v0.0.92 and is refused (also FABRIK_EVENT_SOURCE; #2142, #2143, ADR 2477)")
	// Removed (ADR 2477): still accepted so a stale invocation does not fail
	// flag parsing, but ignored with a startup notice.
	var legacyHookdeckAPIKeyEnv, legacyHookdeckWebhookSecretEnv string
	flag.StringVar(&legacyHookdeckAPIKeyEnv, "hookdeck-api-key-env", "", "Removed in v0.0.92 (Hookdeck was removed); ignored")
	flag.StringVar(&legacyHookdeckWebhookSecretEnv, "hookdeck-webhook-secret-env", "", "Removed in v0.0.92 (Hookdeck was removed); ignored")
	flag.StringVar(&cfg.DirectListen, "direct-listen", "", "host:port the direct App webhook transport listens on (plain HTTP; bind loopback and let your tunnel or proxy terminate TLS). Required with --event-source=direct (also FABRIK_DIRECT_LISTEN; #2142)")
	flag.StringVar(&cfg.AppWebhookPath, "app-webhook-path", "", "URL path the direct App webhook transport serves (default /webhook; also FABRIK_APP_WEBHOOK_PATH; #2142)")
	flag.StringVar(&cfg.TailscaleHostname, "tailscale-hostname", "", "Tailnet hostname of the embedded Funnel node. Required with --event-source=tailscale (also FABRIK_TAILSCALE_HOSTNAME; #2143)")
	flag.StringVar(&cfg.TailscaleAuthKeyEnv, "tailscale-auth-key-env", "", "Name of the environment variable holding the tagged, pre-approved Tailscale auth key (required only until the node has state; a fresh key also re-authenticates an expired node; default FABRIK_TS_AUTHKEY; also FABRIK_TAILSCALE_AUTH_KEY_ENV; #2143)")
	flag.StringVar(&cfg.TailscaleStateDir, "tailscale-state-dir", "", "Directory for the embedded Tailscale node's state (default .fabrik/state/tailscale; also FABRIK_TAILSCALE_STATE_DIR; #2143)")
	flag.StringVar(&cfg.AppWebhookSecretEnv, "app-webhook-secret-env", "", "Name of the environment variable holding the GitHub App's webhook secret (only used when --event-source=direct or tailscale; default FABRIK_GITHUB_WEBHOOK_SECRET; also FABRIK_APP_WEBHOOK_SECRET_ENV; #2142)")
	flag.IntVar(&cfg.StatusPollSeconds, "status-poll", 0, "Retained for config compatibility; the Layer 2 updatedAt gate now runs every poll cycle (~15 s) regardless of this value. Also FABRIK_STATUS_POLL.")
	flag.IntVar(&cfg.ReconcileInterval, "reconcile-interval", 0, "Seconds between periodic light-reconcile drift checks (0 = use default of 180; also FABRIK_RECONCILE_INTERVAL). Always active — this is the sole correctness backstop in poll-only mode; when --webhooks is enabled it also drives webhook stream-health transitions.")
	flag.IntVar(&cfg.JanitorIntervalHours, "janitor-interval", 1, "Worktree janitor scan interval in hours; 0 disables the janitor (also FABRIK_JANITOR_INTERVAL)")
	flag.IntVar(&cfg.LogRetentionDays, "log-retention-days", 14, "Delete log files older than this many days; 0 disables age-based pruning (also FABRIK_LOG_RETENTION_DAYS)")
	flag.Int64Var(&cfg.LogMaxBytes, "log-max-bytes", 2147483648, "Total size cap for the workspace logs/ directory in bytes; oldest files deleted first after age prune; 0 disables size cap (also FABRIK_LOG_MAX_BYTES)")
	flag.IntVar(&cfg.SessionRetentionDays, "session-retention-days", 14, "Delete .session files older than this many days; 0 disables age-based pruning (also FABRIK_SESSION_RETENTION_DAYS)")
	flag.StringVar(&cfg.KillGraceSigInt, "kill-grace-sigint", "", "Grace window after SIGINT before SIGTERM in the kill escalation sequence (Go duration: 10s, 0s to skip SIGINT entirely; also FABRIK_KILL_GRACE_SIGINT; default 10s)")
	flag.StringVar(&cfg.KillGraceSigTerm, "kill-grace-sigterm", "", "Grace window after SIGTERM before SIGKILL in the kill escalation sequence (Go duration: 10s; also FABRIK_KILL_GRACE_SIGTERM; default 10s)")
	flag.StringVar(&cfg.DrainDeadline, "drain-deadline", "", "Bound on a clean stop's worker drain (SIGINT/SIGTERM): after this deadline elapses, Run() returns even if workers are still shutting down (Go duration: 30s, 1m; also FABRIK_DRAIN_DEADLINE; default 30s — must exceed kill-grace-sigint + kill-grace-sigterm, see ADR-1393)")
	flag.StringVar(&cfg.ArchiveAfter, "archive-after", "", "Grace period since an item settled into Done before it is auto-archived off the project board (Go duration: 168h, 24h; also FABRIK_ARCHIVE_AFTER; default 168h = 1 week)")
	flag.StringVar(&cfg.ArchiveDone, "archive-done", "", "Auto-archive Done items after archive-after elapses: on or off (also FABRIK_ARCHIVE_DONE; default on)")
	flag.StringVar(&cfg.GHESHost, "ghes-host", "", "GitHub Enterprise Server hostname, e.g. github.example.com (also FABRIK_GHES_HOST; default: unset, meaning github.com)")
	flag.StringVar(&cfg.WorkspaceRoot, "workspace-root", "", "Directory under which worktrees, bare clones, sessions, logs and debug output live, e.g. a separate volume excluded from snapshots (also FABRIK_WORKSPACE_ROOT, config.yaml workspace_root; a relative path is relative to this directory, ~ is expanded; default: <this directory>/.fabrik). config.yaml, .env, fabrik.lock and the local API socket stay here. Changing it while the old root holds worktrees is refused at startup")
	flag.StringVar(&cfg.ClaudeConfigDir, "claude-config-dir", "", "Claude Code profile directory every stage worker runs under (also FABRIK_CLAUDE_CONFIG_DIR; ranks above .env, config.yaml and a bare CLAUDE_CONFIG_DIR; default: unset, meaning Claude Code's own default)")
	flag.Int64Var(&cfg.GitHubAppID, "github-app-id", 0, "GitHub App ID for App-installation auth, co-equal with --token (also FABRIK_GITHUB_APP_ID; must be set together with --github-app-private-key-path and --github-app-installation-id, or not at all)")
	flag.StringVar(&cfg.GitHubAppPrivateKeyPath, "github-app-private-key-path", "", "Path to the GitHub App's private key PEM file (also FABRIK_GITHUB_APP_PRIVATE_KEY_PATH)")
	flag.Int64Var(&cfg.GitHubAppInstallationID, "github-app-installation-id", 0, "GitHub App installation ID to authenticate as (also FABRIK_GITHUB_APP_INSTALLATION_ID)")
	flag.BoolVar(&cfg.ResumeAfterCleanStop, "resume-after-clean-stop", true, "On startup, resume issues whose current pause was set by a daemon clean stop (SIGINT/SIGTERM) and not superseded by a human; also FABRIK_RESUME_AFTER_CLEAN_STOP and config.yaml resume_after_clean_stop; default true (#2486)")
	flag.BoolVar(&cfg.ReplayFailedDeliveries, "replay-failed-deliveries", true, "Ask GitHub to redeliver App webhook deliveries that failed while the daemon was not receiving, on startup and reconnect (event_source: direct or tailscale; also FABRIK_REPLAY_FAILED_DELIVERIES and config.yaml replay_failed_deliveries; default true, ignored for other event sources; #2144)")
	flag.BoolVar(&cfg.NoBrowser, "no-browser", true, "Suppress automatic browser-opening for GitHub App guided-install prompts under App auth (also FABRIK_NO_BROWSER; default true — this is a daemon, opening a browser is opt-in; use --no-browser=false to re-enable, mirroring Pruefer's own no_browser)")

	if err := flag.CommandLine.Parse(os.Args[1:]); err != nil {
		return err
	}

	// Track which flags were explicitly provided on the command line so that env
	// var fallbacks are only applied when the flag was omitted entirely.  Without
	// this, an explicit --review-wait-timeout=0 (or --max-review-cycles=0) would
	// be indistinguishable from "flag not set" and the env var would override it.
	explicitFlags := make(map[string]bool)
	flag.CommandLine.Visit(func(f *flag.Flag) { explicitFlags[f.Name] = true })

	if versionFlag {
		fmt.Println(Version)
		return nil
	}

	// Snapshot the two Claude profile variables BEFORE .env is read, then load
	// .env without exporting those names (#2293). Both re-exec paths pass
	// os.Environ() to the next process, so anything exported here would come back
	// looking like an inherited value and provenance would be lost.
	shellFabrikConfigDir := os.Getenv(claudeprofile.DeliberateEnv)
	ambientConfigDir := os.Getenv(claudeprofile.BareEnv)
	dotenv, err := config.LoadDotenvWithholding(claudeprofile.DeliberateEnv, claudeprofile.BareEnv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	// Load .fabrik/config.yaml (optional; zero value if absent)
	pc, err := config.LoadProjectConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	// Warn (non-fatal) if config.yaml is gitignored
	config.WarnIfConfigIgnored()

	// Warn (non-fatal) about any top-level config.yaml key with no matching
	// ProjectConfig field — most commonly a knob that is actually CLI/env-only.
	if unrecognized, err := config.UnrecognizedTopLevelKeys(); err != nil {
		// The check itself failed, so nothing is known about the keys: log only,
		// and do NOT reconcile (an empty set would wrongly clear real entries).
		fmt.Fprintf(os.Stderr, "[startup] warning: checking .fabrik/config.yaml for unrecognized keys: %v\n", err)
	} else {
		warnUnrecognizedConfigKeys(unrecognized, os.Stderr)
	}

	// Token: flag > FABRIK_TOKEN > GITHUB_TOKEN
	if cfg.Token == "" {
		cfg.Token = config.Token()
	}

	// Allow env vars (from .env or shell) to fill in missing flags,
	// falling back to config.yaml values when still at default.
	if cfg.Owner == "" {
		if v := os.Getenv("FABRIK_OWNER"); v != "" {
			cfg.Owner = v
		} else if pc.Owner != "" {
			cfg.Owner = pc.Owner
		}
	}
	if cfg.Repo == "" {
		if v := os.Getenv("FABRIK_REPO"); v != "" {
			cfg.Repo = v
		} else if pc.Repo != "" {
			cfg.Repo = pc.Repo
		}
	}
	if cfg.ProjectNum == 0 {
		if v := os.Getenv("FABRIK_PROJECT_NUMBER"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return fmt.Errorf("FABRIK_PROJECT_NUMBER=%q is invalid (must be a positive integer)", v)
			}
			cfg.ProjectNum = n
		} else if pc.ProjectNum != nil {
			if *pc.ProjectNum <= 0 {
				return fmt.Errorf("config.yaml project=%d is invalid (must be a positive integer)", *pc.ProjectNum)
			}
			cfg.ProjectNum = *pc.ProjectNum
		}
	}
	if cfg.User == "" {
		if v := os.Getenv("FABRIK_USER"); v != "" {
			cfg.User = v
		} else if pc.User != "" {
			cfg.User = pc.User
		}
	}
	// OwnerType is derived at init time from the project URL; no env var or flag.
	if cfg.OwnerType == "" && pc.OwnerType != "" {
		cfg.OwnerType = pc.OwnerType
	}
	if cfg.StagesDir == "./.fabrik/stages" {
		if v := os.Getenv("FABRIK_STAGES"); v != "" {
			cfg.StagesDir = v
		} else if pc.StagesDir != "" {
			cfg.StagesDir = pc.StagesDir
		}
	}
	if !cfg.Yolo {
		cfg.Yolo = resolveBool("FABRIK_YOLO", pc.Yolo)
	}
	if !cfg.GitSSH {
		cfg.GitSSH = resolveBool("FABRIK_GIT_SSH", pc.GitSSH)
	}
	cfg.GHESHost = resolveGHESHost(cfg.GHESHost, pc)
	cfg.WorkspaceRoot = workspace.Pick(cfg.WorkspaceRoot, os.Getenv(workspace.EnvVar), pc.WorkspaceRoot)
	claudeprofile.Set(resolveClaudeProfile(claudeprofile.Inputs{
		Flag:        cfg.ClaudeConfigDir,
		ShellFabrik: shellFabrikConfigDir,
		Dotenv:      dotenv,
		YAML:        pc.ClaudeConfigDir,
		Ambient:     ambientConfigDir,
	}))
	if err := resolveGitHubAppConfig(cfg, pc); err != nil {
		return err
	}
	if !explicitFlags["no-browser"] {
		if v := os.Getenv("FABRIK_NO_BROWSER"); v != "" {
			lv := strings.ToLower(v)
			cfg.NoBrowser = lv == "true" || lv == "1" || lv == "yes"
		} else if pc.NoBrowser != nil {
			cfg.NoBrowser = *pc.NoBrowser
		}
	}
	if !explicitFlags["replay-failed-deliveries"] {
		if v := os.Getenv("FABRIK_REPLAY_FAILED_DELIVERIES"); v != "" {
			lv := strings.ToLower(v)
			cfg.ReplayFailedDeliveries = lv == "true" || lv == "1" || lv == "yes"
		} else if pc.ReplayFailedDeliveries != nil {
			cfg.ReplayFailedDeliveries = *pc.ReplayFailedDeliveries
		}
	}
	if !explicitFlags["resume-after-clean-stop"] {
		if v := os.Getenv("FABRIK_RESUME_AFTER_CLEAN_STOP"); v != "" {
			lv := strings.ToLower(v)
			cfg.ResumeAfterCleanStop = lv == "true" || lv == "1" || lv == "yes"
		} else if pc.ResumeAfterCleanStop != nil {
			cfg.ResumeAfterCleanStop = *pc.ResumeAfterCleanStop
		}
	}
	if cfg.PollSeconds == 30 {
		if v := os.Getenv("FABRIK_POLL"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.PollSeconds = n
			} else {
				warnConfigFallback("FABRIK_POLL=%q is invalid (must be a positive integer); using default %d\n", v, cfg.PollSeconds)
			}
		} else if pc.Poll != nil {
			if *pc.Poll <= 0 {
				warnConfigFallback("config.yaml poll=%d is invalid (must be a positive integer); using default %d\n", *pc.Poll, cfg.PollSeconds)
			} else {
				cfg.PollSeconds = *pc.Poll
			}
		}
	}
	if !explicitFlags["retry-backoff"] {
		cfg.RetryBackoffSeconds = resolveRetryBackoff(os.Getenv("FABRIK_RETRY_BACKOFF"), pc.RetryBackoff, cfg.RetryBackoffSeconds)
	}
	if cfg.RetryBackoffSeconds < 1 {
		// An explicit --retry-backoff below 1 skips the resolution above. Zero would
		// reach the engine as "unset" and silently fall back to 10 × poll — the
		// exact coupling #1831 removes — so reject it here.
		warnConfigFallback("--retry-backoff=%d is invalid (must be >= 1 second); using default %d\n", cfg.RetryBackoffSeconds, defaultRetryBackoffSeconds)
		cfg.RetryBackoffSeconds = defaultRetryBackoffSeconds
	}
	if cfg.MaxConcurrent == 5 {
		if v := os.Getenv("FABRIK_MAX_CONCURRENT"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.MaxConcurrent = n
			} else {
				warnConfigFallback("FABRIK_MAX_CONCURRENT=%q is invalid (must be a positive integer); using default %d\n", v, cfg.MaxConcurrent)
			}
		} else if pc.MaxConcurrent != nil {
			if *pc.MaxConcurrent <= 0 {
				warnConfigFallback("config.yaml max_concurrent=%d is invalid (must be a positive integer); using default %d\n", *pc.MaxConcurrent, cfg.MaxConcurrent)
			} else {
				cfg.MaxConcurrent = *pc.MaxConcurrent
			}
		}
	}
	if cfg.MaxRetries == 3 {
		if v := os.Getenv("FABRIK_MAX_RETRIES"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				cfg.MaxRetries = n
			} else {
				warnConfigFallback("FABRIK_MAX_RETRIES=%q is invalid (must be a non-negative integer); using default %d\n", v, cfg.MaxRetries)
			}
		} else if pc.MaxRetries != nil {
			if *pc.MaxRetries < 0 {
				warnConfigFallback("config.yaml max_retries=%d is invalid (must be a non-negative integer); using default %d\n", *pc.MaxRetries, cfg.MaxRetries)
			} else {
				cfg.MaxRetries = *pc.MaxRetries
			}
		}
	}
	if !explicitFlags["max-slice-retries"] {
		cfg.MaxSliceRetries = resolveInt(cfg.MaxSliceRetries, "FABRIK_MAX_SLICE_RETRIES", "", 10)
	}
	if !explicitFlags["max-resume-failures"] {
		cfg.MaxResumeFailures = resolveInt(cfg.MaxResumeFailures, "FABRIK_MAX_RESUME_FAILURES", "", 2)
	}
	if !explicitFlags["max-tools-denied-retries"] {
		cfg.MaxToolsDeniedRetries = resolveInt(cfg.MaxToolsDeniedRetries, "FABRIK_MAX_TOOLS_DENIED_RETRIES", "", 3)
	}
	if !explicitFlags["review-wait-timeout"] {
		cfg.ReviewWaitTimeout = resolveInt(cfg.ReviewWaitTimeout, "FABRIK_REVIEW_WAIT_TIMEOUT", "of minutes", 15)
	}
	if !explicitFlags["max-review-cycles"] {
		cfg.MaxReviewCycles = resolveInt(cfg.MaxReviewCycles, "FABRIK_MAX_REVIEW_CYCLES", "", 5)
	}
	if !explicitFlags["ci-wait-timeout"] {
		cfg.CIWaitTimeout = resolveInt(cfg.CIWaitTimeout, "FABRIK_CI_WAIT_TIMEOUT", "of minutes", 30)
	}
	if !explicitFlags["channel-held-max"] {
		cfg.ChannelHeldMax = resolveInt(cfg.ChannelHeldMax, "FABRIK_CHANNEL_HELD_MAX", "", 200)
	}
	if !explicitFlags["retry-starved-threshold"] {
		cfg.RetryStarvedThreshold = resolveInt(cfg.RetryStarvedThreshold, "FABRIK_RETRY_STARVED_THRESHOLD", "of minutes", 5)
	}
	if !explicitFlags["item-wedged-threshold"] {
		cfg.ItemWedgedThreshold = resolveInt(cfg.ItemWedgedThreshold, "FABRIK_ITEM_WEDGED_THRESHOLD", "of minutes", 10)
	}
	if !explicitFlags["cache-divergence-window"] {
		cfg.CacheDivergenceWindow = resolveInt(cfg.CacheDivergenceWindow, "FABRIK_CACHE_DIVERGENCE_WINDOW", "of minutes", 5)
	}
	if !explicitFlags["stall-threshold"] {
		cfg.StallThreshold = resolveInt(cfg.StallThreshold, "FABRIK_STALL_THRESHOLD", "of minutes", 30)
	}
	if !explicitFlags["claude-auth-probe-interval"] {
		cfg.ClaudeAuthProbeInterval = resolveInt(cfg.ClaudeAuthProbeInterval, "FABRIK_CLAUDE_AUTH_PROBE_INTERVAL", "of minutes", 5)
	}
	if !explicitFlags["merge-state-unknown-timeout"] {
		cfg.MergeStateUnknownTimeout = resolveInt(cfg.MergeStateUnknownTimeout, "FABRIK_MERGE_STATE_UNKNOWN_TIMEOUT", "of minutes", 30)
	}
	if !explicitFlags["ci-backstop-timeout"] {
		cfg.CIBackstopTimeout = resolveInt(cfg.CIBackstopTimeout, "FABRIK_CI_BACKSTOP_TIMEOUT", "of minutes", 240)
	}
	if !explicitFlags["worker-stale-timeout"] {
		cfg.WorkerStaleMins = resolveInt(cfg.WorkerStaleMins, "FABRIK_WORKER_STALE_TIMEOUT", "of minutes", 5)
	}
	if !explicitFlags["max-ci-fix-cycles"] {
		cfg.MaxCiFixCycles = resolveInt(cfg.MaxCiFixCycles, "FABRIK_MAX_CI_FIX_CYCLES", "", 5)
	}
	if !explicitFlags["max-rebase-cycles"] {
		cfg.MaxRebaseCycles = resolveInt(cfg.MaxRebaseCycles, "FABRIK_MAX_REBASE_CYCLES", "", 3)
	}
	if !explicitFlags["max-enqueue-cycles"] {
		cfg.MaxEnqueueCycles = resolveInt(cfg.MaxEnqueueCycles, "FABRIK_MAX_ENQUEUE_CYCLES", "", 5)
	}
	if !explicitFlags["convergence-budget"] {
		cfg.ConvergenceBudget = resolveDuration(cfg.ConvergenceBudget, "FABRIK_CONVERGENCE_BUDGET")
	}
	if !explicitFlags["auto-merge-strategy"] {
		if v := os.Getenv("FABRIK_AUTO_MERGE_STRATEGY"); v != "" {
			cfg.AutoMergeStrategy = v // validated in autoMergeStrategy() helper
		} else if pc.AutoMergeStrategy != "" {
			cfg.AutoMergeStrategy = pc.AutoMergeStrategy // validated in autoMergeStrategy() helper
		}
	}
	if !explicitFlags["merge-queue"] {
		if v := os.Getenv("FABRIK_MERGE_QUEUE"); v != "" {
			cfg.MergeQueue = v // validated in mergeQueueMode() helper
		}
	}
	if !explicitFlags["merge-train"] {
		if v := os.Getenv("FABRIK_MERGE_TRAIN"); v != "" {
			cfg.MergeTrain = v // validated in mergeTrainMode() helper
		} else if pc.MergeTrain != "" {
			cfg.MergeTrain = pc.MergeTrain // validated in mergeTrainMode() helper
		}
	}
	if !explicitFlags["singleton-catch-up"] {
		if v := os.Getenv("FABRIK_SINGLETON_CATCH_UP"); v != "" {
			cfg.SingletonCatchUp = v // validated in singletonCatchUpMode() helper
		} else if pc.SingletonCatchUp != "" {
			cfg.SingletonCatchUp = pc.SingletonCatchUp // validated in singletonCatchUpMode() helper
		}
	}
	if !explicitFlags["merge-train-overlap-ignore"] {
		if v := os.Getenv("FABRIK_MERGE_TRAIN_OVERLAP_IGNORE"); v != "" {
			cfg.MergeTrainOverlapIgnore = v
		} else if len(pc.MergeTrainOverlapIgnore) > 0 {
			cfg.MergeTrainOverlapIgnore = strings.Join(pc.MergeTrainOverlapIgnore, ",")
		}
	}
	if !explicitFlags["max-batch-size"] {
		if v := os.Getenv("FABRIK_MAX_BATCH_SIZE"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.MaxBatchSize = n
			} else {
				warnConfigFallback("FABRIK_MAX_BATCH_SIZE=%q is invalid (must be a positive integer); using default 5\n", v)
			}
		} else if pc.MaxBatchSize != nil {
			if *pc.MaxBatchSize <= 0 {
				warnConfigFallback("config.yaml max_batch_size=%d is invalid (must be a positive integer); using default 5\n", *pc.MaxBatchSize)
			} else {
				cfg.MaxBatchSize = *pc.MaxBatchSize
			}
		}
	}
	if !explicitFlags["max-bisect-validations"] {
		if v := os.Getenv("FABRIK_MAX_BISECT_VALIDATIONS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.MaxBisectValidations = n
			} else {
				warnConfigFallback("FABRIK_MAX_BISECT_VALIDATIONS=%q is invalid (must be a positive integer); using derived default\n", v)
			}
		} else if pc.MaxBisectValidations != nil {
			if *pc.MaxBisectValidations < 0 {
				warnConfigFallback("config.yaml max_bisect_validations=%d is invalid (must be a non-negative integer); using derived default\n", *pc.MaxBisectValidations)
			} else {
				cfg.MaxBisectValidations = *pc.MaxBisectValidations
			}
		}
	}
	if !explicitFlags["max-train-rebase-cycles"] {
		if v := os.Getenv("FABRIK_MAX_TRAIN_REBASE_CYCLES"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.MaxTrainRebaseCycles = n
			} else {
				warnConfigFallback("FABRIK_MAX_TRAIN_REBASE_CYCLES=%q is invalid (must be a positive integer); using default 3\n", v)
			}
		} else if pc.MaxTrainRebaseCycles != nil {
			if *pc.MaxTrainRebaseCycles <= 0 {
				warnConfigFallback("config.yaml max_train_rebase_cycles=%d is invalid (must be a positive integer); using default 3\n", *pc.MaxTrainRebaseCycles)
			} else {
				cfg.MaxTrainRebaseCycles = *pc.MaxTrainRebaseCycles
			}
		}
	}
	if explicitFlags["max-train-auto-repair-attempts"] {
		if cfg.MaxTrainAutoRepairAttempts < 0 {
			warnConfigFallback("--max-train-auto-repair-attempts=%d is invalid (must be a non-negative integer); using default %d\n", cfg.MaxTrainAutoRepairAttempts, defaultMaxTrainAutoRepairAttempts)
			cfg.MaxTrainAutoRepairAttempts = defaultMaxTrainAutoRepairAttempts
		}
	} else {
		if v := os.Getenv("FABRIK_MAX_TRAIN_AUTO_REPAIR_ATTEMPTS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				cfg.MaxTrainAutoRepairAttempts = n
			} else {
				warnConfigFallback("FABRIK_MAX_TRAIN_AUTO_REPAIR_ATTEMPTS=%q is invalid (must be a non-negative integer; 0 disables); using default %d\n", v, defaultMaxTrainAutoRepairAttempts)
			}
		} else if pc.MaxTrainAutoRepairAttempts != nil {
			if *pc.MaxTrainAutoRepairAttempts < 0 {
				warnConfigFallback("config.yaml max_train_auto_repair_attempts=%d is invalid (must be a non-negative integer; 0 disables); using default %d\n", *pc.MaxTrainAutoRepairAttempts, defaultMaxTrainAutoRepairAttempts)
			} else {
				cfg.MaxTrainAutoRepairAttempts = *pc.MaxTrainAutoRepairAttempts
			}
		}
	}
	if explicitFlags["max-stage-dispatches"] {
		if cfg.MaxStageDispatches < 0 {
			return fmt.Errorf("--max-stage-dispatches=%d is invalid (must be a non-negative integer; 0 disables)", cfg.MaxStageDispatches)
		}
	} else {
		if v := os.Getenv("FABRIK_MAX_STAGE_DISPATCHES"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("FABRIK_MAX_STAGE_DISPATCHES=%q is invalid (must be a non-negative integer; 0 disables)", v)
			}
			cfg.MaxStageDispatches = n
		} else if pc.MaxStageDispatches != nil {
			if *pc.MaxStageDispatches < 0 {
				return fmt.Errorf("config.yaml max_stage_dispatches=%d is invalid (must be a non-negative integer; 0 disables)", *pc.MaxStageDispatches)
			}
			cfg.MaxStageDispatches = *pc.MaxStageDispatches
		}
	}
	if explicitFlags["periodic-reeval-interval"] {
		if cfg.PeriodicReEvalInterval < 0 {
			return fmt.Errorf("--periodic-reeval-interval=%d is invalid (must be a non-negative integer of minutes; 0 = auto)", cfg.PeriodicReEvalInterval)
		}
	} else {
		if v := os.Getenv("FABRIK_PERIODIC_REEVAL_INTERVAL"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("FABRIK_PERIODIC_REEVAL_INTERVAL=%q is invalid (must be a non-negative integer of minutes; 0 = auto)", v)
			}
			cfg.PeriodicReEvalInterval = n
		} else if pc.PeriodicReEvalInterval != nil {
			if *pc.PeriodicReEvalInterval < 0 {
				return fmt.Errorf("config.yaml periodic_reeval_interval=%d is invalid (must be a non-negative integer of minutes; 0 = auto)", *pc.PeriodicReEvalInterval)
			}
			cfg.PeriodicReEvalInterval = *pc.PeriodicReEvalInterval
		}
	}
	if explicitFlags["fix-round-slots"] {
		if cfg.FixRoundSlots < 0 {
			return fmt.Errorf("--fix-round-slots=%d is invalid (must be a non-negative integer; 0 disables)", cfg.FixRoundSlots)
		}
	} else {
		if v := os.Getenv("FABRIK_FIX_ROUND_SLOTS"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("FABRIK_FIX_ROUND_SLOTS=%q is invalid (must be a non-negative integer; 0 disables)", v)
			}
			cfg.FixRoundSlots = n
		} else if pc.FixRoundSlots != nil {
			if *pc.FixRoundSlots < 0 {
				return fmt.Errorf("config.yaml fix_round_slots=%d is invalid (must be a non-negative integer; 0 disables)", *pc.FixRoundSlots)
			}
			cfg.FixRoundSlots = *pc.FixRoundSlots
		}
	}
	if !explicitFlags["max-train-trials-per-window"] {
		if v := os.Getenv("FABRIK_MAX_TRAIN_TRIALS_PER_WINDOW"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.MaxTrainTrialsPerWindow = n
			} else {
				warnConfigFallback("FABRIK_MAX_TRAIN_TRIALS_PER_WINDOW=%q is invalid (must be a positive integer); using default 20\n", v)
			}
		} else if pc.MaxTrainTrialsPerWindow != nil {
			if *pc.MaxTrainTrialsPerWindow <= 0 {
				warnConfigFallback("config.yaml max_train_trials_per_window=%d is invalid (must be a positive integer); using default 20\n", *pc.MaxTrainTrialsPerWindow)
			} else {
				cfg.MaxTrainTrialsPerWindow = *pc.MaxTrainTrialsPerWindow
			}
		}
	}
	if !explicitFlags["train-trial-window"] {
		if v := os.Getenv("FABRIK_TRAIN_TRIAL_WINDOW"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.TrainTrialWindowMinutes = n
			} else {
				warnConfigFallback("FABRIK_TRAIN_TRIAL_WINDOW=%q is invalid (must be a positive integer of minutes); using default 60\n", v)
			}
		} else if pc.TrainTrialWindow != nil {
			if *pc.TrainTrialWindow <= 0 {
				warnConfigFallback("config.yaml train_trial_window=%d is invalid (must be a positive integer of minutes); using default 60\n", *pc.TrainTrialWindow)
			} else {
				cfg.TrainTrialWindowMinutes = *pc.TrainTrialWindow
			}
		}
	}
	if !explicitFlags["max-comment-cycles-per-window"] {
		if v := os.Getenv("FABRIK_MAX_COMMENT_CYCLES_PER_WINDOW"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.MaxCommentCyclesPerWindow = n
			} else {
				warnConfigFallback("FABRIK_MAX_COMMENT_CYCLES_PER_WINDOW=%q is invalid (must be a positive integer); using default 10\n", v)
			}
		} else if pc.MaxCommentCyclesPerWindow != nil {
			if *pc.MaxCommentCyclesPerWindow <= 0 {
				warnConfigFallback("config.yaml max_comment_cycles_per_window=%d is invalid (must be a positive integer); using default 10\n", *pc.MaxCommentCyclesPerWindow)
			} else {
				cfg.MaxCommentCyclesPerWindow = *pc.MaxCommentCyclesPerWindow
			}
		}
	}
	if !explicitFlags["comment-cycle-window"] {
		if v := os.Getenv("FABRIK_COMMENT_CYCLE_WINDOW"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.CommentCycleWindowMinutes = n
			} else {
				warnConfigFallback("FABRIK_COMMENT_CYCLE_WINDOW=%q is invalid (must be a positive integer of minutes); using default 30\n", v)
			}
		} else if pc.CommentCycleWindow != nil {
			if *pc.CommentCycleWindow <= 0 {
				warnConfigFallback("config.yaml comment_cycle_window=%d is invalid (must be a positive integer of minutes); using default 30\n", *pc.CommentCycleWindow)
			} else {
				cfg.CommentCycleWindowMinutes = *pc.CommentCycleWindow
			}
		}
	}
	if !explicitFlags["max-no-op-comment-cycles"] {
		if v := os.Getenv("FABRIK_MAX_NO_OP_COMMENT_CYCLES"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.MaxNoOpCommentCycles = n
			} else {
				warnConfigFallback("FABRIK_MAX_NO_OP_COMMENT_CYCLES=%q is invalid (must be a positive integer); using default 10\n", v)
			}
		} else if pc.MaxNoOpCommentCycles != nil {
			if *pc.MaxNoOpCommentCycles <= 0 {
				warnConfigFallback("config.yaml max_no_op_comment_cycles=%d is invalid (must be a positive integer); using default 10\n", *pc.MaxNoOpCommentCycles)
			} else {
				cfg.MaxNoOpCommentCycles = *pc.MaxNoOpCommentCycles
			}
		}
	}
	if !explicitFlags["claude-wait-delay"] {
		if v := os.Getenv("FABRIK_CLAUDE_WAIT_DELAY"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				if n > 0 {
					cfg.ClaudeWaitDelay = n
				} else if n < 0 {
					warnConfigFallback("FABRIK_CLAUDE_WAIT_DELAY=%q is invalid (must be 0 or a positive integer of seconds); using default 30\n", v)
				}
				// n == 0: silently use default (same semantics as --claude-wait-delay 0)
			} else {
				warnConfigFallback("FABRIK_CLAUDE_WAIT_DELAY=%q is invalid (must be 0 or a positive integer of seconds); using default 30\n", v)
			}
		}
	}
	if !explicitFlags["post-push-dwell"] {
		if v := os.Getenv("FABRIK_POST_PUSH_DWELL"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				if n > 0 {
					cfg.PostPushDwell = n
				}
				// n == 0: silently use default (same semantics as --post-push-dwell 0)
			} else {
				warnConfigFallback("FABRIK_POST_PUSH_DWELL=%q is invalid (must be 0 or a positive integer of seconds); using default 90\n", v)
			}
		}
	}
	if !explicitFlags["reconcile-interval"] {
		if v := os.Getenv("FABRIK_RECONCILE_INTERVAL"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				cfg.ReconcileInterval = n // 0 → use engine default (lightReconcileInterval = 3 min)
			} else {
				warnConfigFallback("FABRIK_RECONCILE_INTERVAL=%q is invalid (must be a non-negative integer of seconds; 0 = use default 180); using default 180\n", v)
			}
		}
	}
	if !explicitFlags["janitor-interval"] {
		if v := os.Getenv("FABRIK_JANITOR_INTERVAL"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				cfg.JanitorIntervalHours = n
			} else {
				warnConfigFallback("FABRIK_JANITOR_INTERVAL=%q is invalid (must be a non-negative integer of hours; 0 = disable); using default 1\n", v)
			}
		} else if pc.JanitorIntervalHours != nil {
			if *pc.JanitorIntervalHours < 0 {
				warnConfigFallback("config.yaml janitor_interval_hours=%d is invalid (must be a non-negative integer; 0 = disable); using default 1\n", *pc.JanitorIntervalHours)
			} else {
				cfg.JanitorIntervalHours = *pc.JanitorIntervalHours
			}
		}
	}
	if !explicitFlags["log-retention-days"] {
		if v := os.Getenv("FABRIK_LOG_RETENTION_DAYS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				cfg.LogRetentionDays = n
			} else {
				warnConfigFallback("FABRIK_LOG_RETENTION_DAYS=%q is invalid (must be a non-negative integer of days; 0 = disable); using default 14\n", v)
			}
		} else if pc.LogRetentionDays != nil {
			if *pc.LogRetentionDays < 0 {
				warnConfigFallback("config.yaml log_retention_days=%d is invalid (must be a non-negative integer; 0 = disable); using default 14\n", *pc.LogRetentionDays)
			} else {
				cfg.LogRetentionDays = *pc.LogRetentionDays
			}
		}
	}
	if !explicitFlags["log-max-bytes"] {
		if v := os.Getenv("FABRIK_LOG_MAX_BYTES"); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				cfg.LogMaxBytes = n
			} else {
				warnConfigFallback("FABRIK_LOG_MAX_BYTES=%q is invalid (must be a non-negative integer of bytes; 0 = disable); using default 2147483648\n", v)
			}
		} else if pc.LogMaxBytes != nil {
			if *pc.LogMaxBytes < 0 {
				warnConfigFallback("config.yaml log_max_bytes=%d is invalid (must be a non-negative integer; 0 = disable); using default 2147483648\n", *pc.LogMaxBytes)
			} else {
				cfg.LogMaxBytes = *pc.LogMaxBytes
			}
		}
	}
	if !explicitFlags["session-retention-days"] {
		if v := os.Getenv("FABRIK_SESSION_RETENTION_DAYS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				cfg.SessionRetentionDays = n
			} else {
				warnConfigFallback("FABRIK_SESSION_RETENTION_DAYS=%q is invalid (must be a non-negative integer of days; 0 = disable); using default 14\n", v)
			}
		} else if pc.SessionRetentionDays != nil {
			if *pc.SessionRetentionDays < 0 {
				warnConfigFallback("config.yaml session_retention_days=%d is invalid (must be a non-negative integer; 0 = disable); using default 14\n", *pc.SessionRetentionDays)
			} else {
				cfg.SessionRetentionDays = *pc.SessionRetentionDays
			}
		}
	}
	if !explicitFlags["kill-grace-sigint"] {
		cfg.KillGraceSigInt = resolveDuration(cfg.KillGraceSigInt, "FABRIK_KILL_GRACE_SIGINT") // validated in killGraceSigInt() helper
	}
	if !explicitFlags["kill-grace-sigterm"] {
		cfg.KillGraceSigTerm = resolveDuration(cfg.KillGraceSigTerm, "FABRIK_KILL_GRACE_SIGTERM") // validated in killGraceSigTerm() helper
	}
	if !explicitFlags["drain-deadline"] {
		cfg.DrainDeadline = resolveDuration(cfg.DrainDeadline, "FABRIK_DRAIN_DEADLINE") // validated in drainDeadline() helper
	}
	if !explicitFlags["archive-after"] {
		cfg.ArchiveAfter = resolveDuration(cfg.ArchiveAfter, "FABRIK_ARCHIVE_AFTER") // validated in archiveAfter() helper
	}
	if !explicitFlags["archive-done"] {
		if v := os.Getenv("FABRIK_ARCHIVE_DONE"); v != "" {
			cfg.ArchiveDone = v // validated in archiveDoneMode() helper
		}
	}
	if !cfg.AutoUpgrade {
		cfg.AutoUpgrade = resolveBool("FABRIK_AUTO_UPGRADE", pc.AutoUpgrade)
	}
	cfg.TUI = true // default on
	if noTUI {
		cfg.TUI = false
	} else if v := os.Getenv("FABRIK_TUI"); v != "" {
		lv := strings.ToLower(v)
		if lv == "false" || lv == "0" || lv == "no" {
			cfg.TUI = false
		}
	} else if pc.TUI != nil && !*pc.TUI {
		cfg.TUI = false
	}
	if !cfg.DebugOutput {
		cfg.DebugOutput = resolveBool("FABRIK_DEBUG_OUTPUT", pc.DebugOutput)
	}
	if !cfg.SymlinkEnv {
		cfg.SymlinkEnv = resolveBool("FABRIK_SYMLINK_ENV", pc.SymlinkEnv)
	}
	if !explicitFlags["worktree-boundary-audit"] {
		cfg.WorktreeBoundaryAudit = resolveBool("FABRIK_WORKTREE_BOUNDARY_AUDIT", pc.WorktreeBoundaryAudit)
	}
	if cfg.PluginDir == "" {
		if v := os.Getenv("FABRIK_PLUGIN_DIR"); v != "" {
			cfg.PluginDir = v
		}
	}
	// Flag and env are comma-separated and split here; the config.yaml list is
	// kept as a list so an entry containing a comma survives intact (ADR 2136).
	if !explicitFlags["plugin-dirs"] {
		if v := os.Getenv("FABRIK_PLUGIN_DIRS"); v != "" {
			cfg.PluginDirs = v
		}
	}
	if cfg.PluginDirs != "" {
		cfg.PluginDirList = splitGlobList(cfg.PluginDirs)
	} else {
		for _, d := range pc.PluginDirs {
			if d = strings.TrimSpace(d); d != "" {
				cfg.PluginDirList = append(cfg.PluginDirList, d)
			}
		}
	}
	if !explicitFlags["webhooks"] {
		cfg.Webhooks = resolveBool("FABRIK_WEBHOOKS", pc.Webhooks)
	}
	if !explicitFlags["webhook-port"] {
		if v := os.Getenv("FABRIK_WEBHOOK_PORT"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				cfg.WebhookPort = n
			} else {
				warnConfigFallback("FABRIK_WEBHOOK_PORT=%q is invalid (must be 0 or a positive integer); using OS-assigned port\n", v)
			}
		} else if pc.WebhookPort != nil {
			if *pc.WebhookPort >= 0 {
				cfg.WebhookPort = *pc.WebhookPort
			} else {
				warnConfigFallback("webhook_port=%d is invalid (must be 0 or a positive integer); using OS-assigned port\n", *pc.WebhookPort)
			}
		}
	}
	if cfg.WebhookEvents == "" {
		if v := os.Getenv("FABRIK_WEBHOOK_EVENTS"); v != "" {
			cfg.WebhookEvents = v
		}
	}
	if !explicitFlags["event-source"] {
		if v := os.Getenv("FABRIK_EVENT_SOURCE"); v != "" {
			cfg.EventSource = v
		} else if pc.EventSource != "" {
			cfg.EventSource = pc.EventSource
		}
	}
	// event_source: hookdeck was removed (ADR 2477). Refuse it as soon as the
	// value is resolved from flag, FABRIK_EVENT_SOURCE or config.yaml, before any
	// token or GitHub App work, so the migration message is never masked.
	if err := engine.RefuseHookdeckEventSource(cfg.EventSource); err != nil {
		return err
	}
	// Leftover Hookdeck settings: one notice per process start, and the
	// variable names they point at keep being scrubbed from worker environments.
	legacyHookdeckYAML, err := config.LoadLegacyHookdeck()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	legacyScrubEnvNames, legacyIgnored := collectLegacyHookdeck(
		legacyHookdeckAPIKeyEnv, legacyHookdeckWebhookSecretEnv, explicitFlags, os.Environ(), legacyHookdeckYAML)
	if notice := legacyHookdeckNotice(legacyIgnored); notice != "" {
		fmt.Print(notice)
	}
	if !explicitFlags["direct-listen"] {
		if v := os.Getenv("FABRIK_DIRECT_LISTEN"); v != "" {
			cfg.DirectListen = v
		} else if pc.DirectListen != "" {
			cfg.DirectListen = pc.DirectListen
		}
	}
	if !explicitFlags["app-webhook-path"] {
		if v := os.Getenv("FABRIK_APP_WEBHOOK_PATH"); v != "" {
			cfg.AppWebhookPath = v
		} else if pc.AppWebhookPath != "" {
			cfg.AppWebhookPath = pc.AppWebhookPath
		}
	}
	if !explicitFlags["app-webhook-secret-env"] {
		if v := os.Getenv("FABRIK_APP_WEBHOOK_SECRET_ENV"); v != "" {
			cfg.AppWebhookSecretEnv = v
		} else if pc.AppWebhookSecretEnv != "" {
			cfg.AppWebhookSecretEnv = pc.AppWebhookSecretEnv
		}
	}
	if !explicitFlags["tailscale-hostname"] {
		if v := os.Getenv("FABRIK_TAILSCALE_HOSTNAME"); v != "" {
			cfg.TailscaleHostname = v
		} else if pc.TailscaleHostname != "" {
			cfg.TailscaleHostname = pc.TailscaleHostname
		}
	}
	if !explicitFlags["tailscale-auth-key-env"] {
		if v := os.Getenv("FABRIK_TAILSCALE_AUTH_KEY_ENV"); v != "" {
			cfg.TailscaleAuthKeyEnv = v
		} else if pc.TailscaleAuthKeyEnv != "" {
			cfg.TailscaleAuthKeyEnv = pc.TailscaleAuthKeyEnv
		}
	}
	if !explicitFlags["tailscale-state-dir"] {
		if v := os.Getenv("FABRIK_TAILSCALE_STATE_DIR"); v != "" {
			cfg.TailscaleStateDir = v
		} else if pc.TailscaleStateDir != "" {
			cfg.TailscaleStateDir = pc.TailscaleStateDir
		}
	}
	if !explicitFlags["status-poll"] {
		if v := os.Getenv("FABRIK_STATUS_POLL"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.StatusPollSeconds = n
			} else {
				warnConfigFallback("FABRIK_STATUS_POLL=%q is invalid (must be a positive integer); using default 15\n", v)
			}
		} else if pc.StatusPoll != nil {
			if *pc.StatusPoll <= 0 {
				warnConfigFallback("config.yaml status_poll=%d is invalid (must be a positive integer); using default 15\n", *pc.StatusPoll)
			} else {
				cfg.StatusPollSeconds = *pc.StatusPoll
			}
		}
	}

	if cfg.Owner == "" || cfg.ProjectNum == 0 {
		flag.Usage()
		return fmt.Errorf("missing required config: owner and project (use flags or .env file)")
	}

	// A token is required unless GitHub App auth is configured instead
	// (#1713 R1/AC2) — any of the three GitHubApp* fields being set means
	// the operator intends App-auth mode; engine.New() enforces the
	// all-or-nothing validation (R5) and fails loudly on a partial set, so
	// this check only needs to avoid demanding a token when App auth was
	// clearly intended.
	githubAppAuthIntended := cfg.GitHubAppID != 0 || cfg.GitHubAppPrivateKeyPath != "" || cfg.GitHubAppInstallationID != 0
	if cfg.Token == "" && !githubAppAuthIntended {
		return fmt.Errorf("GitHub credentials required: use --token, FABRIK_TOKEN, or GITHUB_TOKEN, or configure GitHub App authentication (--github-app-id/--github-app-private-key-path/--github-app-installation-id)")
	}

	reportTokenWarning(cfg.Token)

	// user is the operator's identity and only PAT mode has one: under GitHub
	// App auth the App installation is the identity (commit author, lock label,
	// @mentions, spawn assignees are all derived from it — #1893), so a missing
	// user is fine and a present one is tolerated but ignored (R8).
	if cfg.User == "" && !githubAppAuthIntended {
		return fmt.Errorf("user is required: use --user flag or FABRIK_USER in .env")
	}

	// Load stage configurations
	stageCfgs, err := stages.LoadAll(cfg.StagesDir)
	if err != nil {
		return fmt.Errorf("loading stages from %s: %w", cfg.StagesDir, err)
	}

	if len(stageCfgs) == 0 {
		return fmt.Errorf("no stage configurations found in %s", cfg.StagesDir)
	}

	// Stage drift warnings are emitted from engine.Run() once the persistent
	// log file is open, so they land in fabrik.log as well as stderr.

	// TUI is enabled by default when a real terminal is detected; use --notui to disable.
	useTUI := cfg.TUI &&
		(isatty.IsTerminal(os.Stdin.Fd()) || isatty.IsCygwinTerminal(os.Stdin.Fd())) &&
		(isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd()))

	// In plain-text mode, print the startup banner to stdout. In TUI mode the
	// bubbletea alt-screen replaces stdout immediately, so skip the banner.
	if !useTUI {
		fmt.Printf("Fabrik starting %s\n", Version)
		fmt.Printf("  repo:    %s\n", engine.RepoScope(cfg.Owner, cfg.Repo))
		fmt.Printf("  project: #%d\n", cfg.ProjectNum)
		if githubAppAuthIntended {
			fmt.Printf("  identity: GitHub App installation %d\n", cfg.GitHubAppInstallationID)
		} else {
			fmt.Printf("  user:    %s\n", cfg.User)
		}
		fmt.Printf("  stages:  %d loaded\n", len(stageCfgs))
		fmt.Printf("  yolo:    %v\n", cfg.Yolo)
		fmt.Printf("  auto-upgrade: %v\n", cfg.AutoUpgrade)
		fmt.Printf("  poll:    %ds\n", cfg.PollSeconds)
		workers := fmt.Sprintf("%d", cfg.MaxConcurrent)
		if cfg.MergeTrain == "on" {
			workers += " (+1 reserved merge-train slot"
			if cfg.FixRoundSlots > 0 {
				workers += fmt.Sprintf(", +%d reserved fix-round slot(s)", cfg.FixRoundSlots)
			}
			workers += ")"
		} else if cfg.FixRoundSlots > 0 {
			workers += fmt.Sprintf(" (+%d reserved fix-round slot(s))", cfg.FixRoundSlots)
		}
		fmt.Printf("  workers: %s\n", workers)
		if cfg.MaxRetries == 0 {
			fmt.Printf("  max-retries: unlimited\n")
		} else {
			fmt.Printf("  max-retries: %d\n", cfg.MaxRetries)
		}
		fmt.Printf("  max-slice-retries: %d\n", maxSliceRetries(cfg.MaxSliceRetries))
		if cfg.MaxStageDispatches == 0 {
			fmt.Printf("  max-stage-dispatches: disabled\n")
		} else {
			fmt.Printf("  max-stage-dispatches: %d\n", cfg.MaxStageDispatches)
		}
		if cfg.PeriodicReEvalInterval == 0 {
			fmt.Printf("  periodic-reeval-interval: auto (30m while ingestion is reliable)\n")
		} else {
			fmt.Printf("  periodic-reeval-interval: %dm\n", cfg.PeriodicReEvalInterval)
		}
		fmt.Printf("  max-resume-failures: %d\n", maxResumeFailures(cfg.MaxResumeFailures))
		fmt.Printf("  max-tools-denied-retries: %d\n", maxToolsDeniedRetries(cfg.MaxToolsDeniedRetries))
	}
	fmt.Printf("  debug-output: %v\n", cfg.DebugOutput)
	fmt.Printf("  resume-after-clean-stop: %v\n", cfg.ResumeAfterCleanStop)

	// If the process was re-exec'd after an auto-upgrade or a SIGHUP restart,
	// conditionally refresh embedded plugin skills (three-way comparison: skip
	// refresh when the operator has local customizations).
	// Capture why this process started before the markers are consumed: the
	// engine reports it in the fabrik.log banner (#2094).
	startReason := reexecStartReason()
	handleReexecPluginRefresh("FABRIK_AUTO_UPGRADED", "")
	handleReexecPluginRefresh("FABRIK_SIGHUP_RESTART", " after SIGHUP restart")

	// Parse webhook events from comma-separated string.
	var webhookEvents []string
	if cfg.WebhookEvents != "" {
		for _, ev := range strings.Split(cfg.WebhookEvents, ",") {
			ev = strings.TrimSpace(ev)
			if ev != "" {
				webhookEvents = append(webhookEvents, ev)
			}
		}
	} else if len(pc.WebhookEvents) > 0 {
		webhookEvents = pc.WebhookEvents
	}

	if testResolvedConfigHook != nil {
		testResolvedConfigHook(*cfg)
		return nil
	}

	eng, err := engine.New(engine.Config{
		WorkspaceRoot:              cfg.WorkspaceRoot,
		Owner:                      cfg.Owner,
		Repo:                       cfg.Repo,
		ProjectNum:                 cfg.ProjectNum,
		OwnerType:                  cfg.OwnerType,
		User:                       cfg.User,
		Token:                      cfg.Token,
		Version:                    Version,
		StartReason:                startReason,
		Yolo:                       cfg.Yolo,
		AutoUpgrade:                cfg.AutoUpgrade,
		GitSSH:                     cfg.GitSSH,
		PollSeconds:                cfg.PollSeconds,
		RetryBackoff:               time.Duration(cfg.RetryBackoffSeconds) * time.Second,
		MaxConcurrent:              cfg.MaxConcurrent,
		MaxRetries:                 cfg.MaxRetries,
		MaxSliceRetries:            maxSliceRetries(cfg.MaxSliceRetries),
		FixRoundSlots:              cfg.FixRoundSlots,
		PeriodicReEvalInterval:     time.Duration(cfg.PeriodicReEvalInterval) * time.Minute,
		MaxStageDispatches:         cfg.MaxStageDispatches, // 0 = bound disabled; default 25 applied by the flag (#2395)
		MaxResumeFailures:          maxResumeFailures(cfg.MaxResumeFailures),
		MaxToolsDeniedRetries:      maxToolsDeniedRetries(cfg.MaxToolsDeniedRetries),
		ReviewWaitTimeout:          reviewWaitTimeout(cfg.ReviewWaitTimeout),
		MaxReviewCycles:            maxReviewCycles(cfg.MaxReviewCycles),
		CIWaitTimeout:              ciWaitTimeout(cfg.CIWaitTimeout),
		ClaudeAuthProbeInterval:    claudeAuthProbeInterval(cfg.ClaudeAuthProbeInterval),
		MergeStateUnknownTimeout:   mergeStateUnknownTimeout(cfg.MergeStateUnknownTimeout),
		CIBackstopTimeout:          ciBackstopTimeout(cfg.CIBackstopTimeout),
		StallThreshold:             stallThreshold(cfg.StallThreshold),
		RetryStarvedThreshold:      minutesOrDefault(cfg.RetryStarvedThreshold, 5),
		ItemWedgedThreshold:        minutesOrDefault(cfg.ItemWedgedThreshold, 10),
		CacheDivergenceWindow:      minutesOrDefault(cfg.CacheDivergenceWindow, 5),
		ChannelHeldMax:             cfg.ChannelHeldMax,
		ReviewStatus:               pc.ReviewStatus,
		RequiredStatusContexts:     pc.RequiredStatusContexts, // keyed by "owner/repo"; nil = no behavior change (ADR-933)
		PostPushDwell:              postPushDwell(cfg.PostPushDwell),
		WorkerStaleTimeout:         workerStaleTimeout(cfg.WorkerStaleMins),
		MaxCiFixCycles:             maxCiFixCycles(cfg.MaxCiFixCycles),
		MaxRebaseCycles:            maxRebaseCycles(cfg.MaxRebaseCycles),
		MaxEnqueueCycles:           maxEnqueueCycles(cfg.MaxEnqueueCycles),
		ConvergenceBudget:          convergenceBudget(cfg.ConvergenceBudget),
		AutoMergeStrategy:          autoMergeStrategy(cfg.AutoMergeStrategy),
		MergeQueue:                 mergeQueueMode(cfg.MergeQueue),
		MergeTrain:                 mergeTrainMode(cfg.MergeTrain),
		SingletonCatchUp:           singletonCatchUpMode(cfg.SingletonCatchUp),
		StatusLineField:            pc.ProjectFields.ResolveStatusLineField(),   // YAML-only; "" = off (#2048)
		LastActivityField:          pc.ProjectFields.ResolveLastActivityField(), // YAML-only; "" = off (#2049)
		LastRunField:               pc.ProjectFields.ResolveLastRunField(),      // YAML-only; "" = off (#2049)
		MergeTrainOverlapIgnore:    splitGlobList(cfg.MergeTrainOverlapIgnore),
		MaxMergeTrainEjections:     3,                                                     // ADR-059 default
		MaxBatchSize:               cfg.MaxBatchSize,                                      // 0 = derive default (5) in engine
		MaxBisectValidations:       cfg.MaxBisectValidations,                              // 0 = derive default in engine
		MaxTrainRebaseCycles:       cfg.MaxTrainRebaseCycles,                              // 0 = derive default (3) in engine
		MaxTrainAutoRepairAttempts: cfg.MaxTrainAutoRepairAttempts,                        // 0 = auto-repair disabled; default 1 applied above (#2045)
		MaxTrainTrialsPerWindow:    cfg.MaxTrainTrialsPerWindow,                           // 0 = derive default (20) in engine
		TrainTrialWindowDuration:   trainTrialWindowDuration(cfg.TrainTrialWindowMinutes), // 0 = derive default (60m) in engine
		MaxCommentCyclesPerWindow:  cfg.MaxCommentCyclesPerWindow,                         // 0 = derive default (10) in engine
		CommentCycleWindow:         commentCycleWindow(cfg.CommentCycleWindowMinutes),     // 0 = derive default (30m) in engine
		MaxNoOpCommentCycles:       cfg.MaxNoOpCommentCycles,                              // 0 = derive default (10) in engine
		ClaudeWaitDelay:            claudeWaitDelay(cfg.ClaudeWaitDelay),
		KillGraceSigInt:            killGraceSigInt(cfg.KillGraceSigInt),
		KillGraceSigTerm:           killGraceSigTerm(cfg.KillGraceSigTerm),
		DrainDeadline:              drainDeadline(cfg.DrainDeadline),
		DebugOutput:                cfg.DebugOutput,
		SymlinkEnv:                 cfg.SymlinkEnv,
		WorktreeBoundaryAudit:      cfg.WorktreeBoundaryAudit,
		PluginDir:                  cfg.PluginDir,
		PluginDirs:                 cfg.PluginDirList,
		Stages:                     stageCfgs,
		Webhooks:                   cfg.Webhooks,
		WebhookPort:                cfg.WebhookPort,
		WebhookEvents:              webhookEvents,
		EventSource:                cfg.EventSource,
		LegacyScrubEnvNames:        legacyScrubEnvNames,
		DirectListen:               cfg.DirectListen,
		AppWebhookPath:             cfg.AppWebhookPath,
		AppWebhookSecretEnv:        cfg.AppWebhookSecretEnv,
		TailscaleHostname:          cfg.TailscaleHostname,
		TailscaleAuthKeyEnv:        cfg.TailscaleAuthKeyEnv,
		TailscaleStateDir:          cfg.TailscaleStateDir,
		ProjectStatusPollSeconds:   statusPollSeconds(cfg.StatusPollSeconds),
		ReconcileInterval:          reconcileIntervalDuration(cfg.ReconcileInterval),
		JanitorIntervalHours:       cfg.JanitorIntervalHours,
		LogRetentionDays:           cfg.LogRetentionDays,
		LogMaxBytes:                cfg.LogMaxBytes,
		SessionRetentionDays:       cfg.SessionRetentionDays,
		ArchiveAfter:               archiveAfter(cfg.ArchiveAfter),
		ArchiveDone:                archiveDoneMode(cfg.ArchiveDone),
		GHESHost:                   cfg.GHESHost,
		GitHubAppID:                cfg.GitHubAppID,
		GitHubAppPrivateKeyPath:    cfg.GitHubAppPrivateKeyPath,
		GitHubAppInstallationID:    cfg.GitHubAppInstallationID,
		NoBrowser:                  cfg.NoBrowser,
		ReplayFailedDeliveries:     cfg.ReplayFailedDeliveries,
		ResumeAfterCleanStop:       cfg.ResumeAfterCleanStop,
		ReadyCh:                    testReadyCh,
		TestFaults:                 os.Getenv(engine.TestFaultsEnv), // TEST-ONLY (#2427): env only, honoured only on a bed
		PollControlFile:            os.Getenv(pollctl.EnvVar),       // TEST-ONLY (#1978): env only — deliberately no flag, YAML key, help or USER_GUIDE entry
	})
	if err != nil {
		return err
	}

	// Evaluate plugin skill staleness and customization state after engine.New()
	// (so env vars are unset and the inheritance window is closed).
	// Guard with os.Stat so projects that haven't run `fabrik init` (no
	// .fabrik/plugin/ dir) always report stale count 0.
	var skillsStaleCount int
	var customWorkflow bool
	var pluginEvalErr error
	if _, statErr := os.Stat(".fabrik/plugin"); statErr == nil {
		cw, _, staleCount, evalErr := evaluatePluginStartupState(".fabrik/plugin", strings.HasPrefix(Version, "dev"))
		if evalErr != nil {
			pluginEvalErr = evalErr
		} else {
			customWorkflow = cw
			skillsStaleCount = staleCount
		}
	}

	// Every configuration value has been resolved by now (the helper calls
	// above and in the engine.Config literal included), so the aggregated
	// "invalid setting, using default" entry can be recorded — or cleared.
	reportConfigFallbacks()

	// Plugin conditions reach the panel in both modes; stderr only in plain-text
	// mode, where the TUI is not drawing over it.
	pluginState := pluginStateReport{EvalErr: pluginEvalErr, Customized: customWorkflow}
	if customWorkflow {
		pluginState.CustomizedMsg = pluginCustomizationWarning(".fabrik/plugin", skillsStaleCount)
		pluginState.RefreshSkipped = true
	} else if skillsStaleCount > 0 {
		if useTUI {
			// The refresh is not attempted under the TUI; a failure recorded
			// by an earlier plain-text start must survive this one.
			pluginState.RefreshSkipped = true
		} else {
			pluginState.RefreshErr = checkPluginSkillsWithReader(".fabrik/plugin", false, nil)
		}
	} else if pluginEvalErr != nil {
		// Staleness is unknown when the state check itself failed.
		pluginState.RefreshSkipped = true
	}
	// A pending workflow migration (#2139) is only ever reported here — the
	// daemon never moves files or rewrites stage YAML; `fabrik upgrade` does.
	// A vendored development plugin set is not migratable, so it is not pending.
	if cfg.PluginDir == "" && pluginEvalErr == nil {
		if plan, planErr := planMigration(".", strings.HasPrefix(Version, "dev"), ""); planErr == nil && plan.Pending() {
			pluginState.MigrationPending = true
			pluginState.MigrationDetail = migrationPendingDetail(plan)
		}
	}
	var pluginW io.Writer
	if !useTUI {
		pluginW = os.Stderr
	}
	reportPluginState(pluginW, pluginState)

	// When TUI is enabled (and we have a real terminal), run the bubbletea
	// TUI. Otherwise fall through to plain-text mode.
	if useTUI {
		wakeCh := make(chan struct{}, 1)
		eng.SetWakeCh(wakeCh)
		stopCh := make(chan tui.StopRequest, 1)
		eng.SetStopCh(stopCh)
		return runTUI(eng, cfg.PollSeconds, buildProjectInfo(cfg, pc), cfg.PluginDir, wakeCh, stopCh, skillsStaleCount, customWorkflow)
	}
	return eng.Run()
}

// resolveBool resolves a boolean config value from an environment variable
// (truthy values: "true", "1", "yes", case-insensitive) when set, falling back
// to the project-config value otherwise. Callers gate the call on whichever
// precedence condition applies (an already-false flag value, or an
// unspecified flag via explicitFlags) — resolveBool only handles the
// env-or-config-file half of the flag > env > config.yaml precedence chain.
func resolveBool(envVar string, pcVal bool) bool {
	if v := os.Getenv(envVar); v != "" {
		lv := strings.ToLower(v)
		return lv == "true" || lv == "1" || lv == "yes"
	}
	return pcVal
}

// resolveClaudeProfile resolves the Claude profile directory through
// internal/claudeprofile and fills in each source's account email. The result
// is the single value every consumer (workers, the apiKeyHelper check, the
// startup line, the TUI footer) reads via claudeprofile.Current().
func resolveClaudeProfile(in claudeprofile.Inputs) claudeprofile.Resolution {
	return claudeprofile.ResolveHost(in)
}

// resolveGHESHost resolves the GHES host from flag > FABRIK_GHES_HOST env var
// > config.yaml's ghes_host, normalizing whichever value wins (stripping a
// scheme and trailing slash) so downstream consumers always see a bare
// hostname. flagVal is the already-parsed --ghes-host value; pass "" if no
// flag was set. Shared by both the daemon (cmd/root.go) and `fabrik watch`
// (cmd/watch.go) so the two entry points can't drift on precedence.
func resolveGHESHost(flagVal string, pc config.ProjectConfig) string {
	host := flagVal
	if host == "" {
		if v := os.Getenv("FABRIK_GHES_HOST"); v != "" {
			host = v
		} else {
			host = pc.GHESHost
		}
	}
	return config.NormalizeGHESHost(host)
}

// resolveGitHubAppConfig fills in cfg's GitHubApp* fields from
// FABRIK_GITHUB_APP_* env vars, then config.yaml, for any field whose flag
// was left at its zero value — mirroring resolveGHESHost's flag > env >
// config.yaml precedence. Mutates cfg directly (unlike resolveGHESHost,
// which returns a single value) since three independent fields need this
// same precedence chain applied.
//
// This does NOT perform the all-or-nothing partial-configuration check
// (R5) — that runs later, in engine.New(), against the fully-resolved
// config, so it sees flag+env+config.yaml as one merged value rather than
// this function needing to reason about partial state mid-resolution. The
// only error this returns is a malformed integer env var.
func resolveGitHubAppConfig(cfg *Config, pc config.ProjectConfig) error {
	if cfg.GitHubAppID == 0 {
		if v := os.Getenv("FABRIK_GITHUB_APP_ID"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return fmt.Errorf("FABRIK_GITHUB_APP_ID=%q is invalid (must be an integer)", v)
			}
			cfg.GitHubAppID = n
		} else if pc.GitHubAppID != nil {
			cfg.GitHubAppID = *pc.GitHubAppID
		}
	}
	if cfg.GitHubAppPrivateKeyPath == "" {
		if v := os.Getenv("FABRIK_GITHUB_APP_PRIVATE_KEY_PATH"); v != "" {
			cfg.GitHubAppPrivateKeyPath = v
		} else if pc.GitHubAppPrivateKeyPath != "" {
			cfg.GitHubAppPrivateKeyPath = pc.GitHubAppPrivateKeyPath
		}
	}
	if cfg.GitHubAppInstallationID == 0 {
		if v := os.Getenv("FABRIK_GITHUB_APP_INSTALLATION_ID"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return fmt.Errorf("FABRIK_GITHUB_APP_INSTALLATION_ID=%q is invalid (must be an integer)", v)
			}
			cfg.GitHubAppInstallationID = n
		} else if pc.GitHubAppInstallationID != nil {
			cfg.GitHubAppInstallationID = *pc.GitHubAppInstallationID
		}
	}
	return nil
}

// resolveInt resolves an integer config value from an environment variable
// requiring a positive integer, returning current unchanged (and printing a
// warning naming defaultVal) when the variable is unset or invalid. unit, when
// non-empty, is inserted into the warning message (e.g. "of minutes"). Callers
// gate the call on explicitFlags so an explicit flag value is never overridden.
func resolveInt(current int, envVar, unit string, defaultVal int) int {
	v := os.Getenv(envVar)
	if v == "" {
		return current
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	unitSuffix := ""
	if unit != "" {
		unitSuffix = " " + unit
	}
	warnConfigFallback("%s=%q is invalid (must be a positive integer%s); using default %d\n", envVar, v, unitSuffix, defaultVal)
	return current
}

// resolveDuration resolves a raw duration-string config value (validated later
// by its dedicated helper, e.g. killGraceSigInt or convergenceBudget) from an
// environment variable, returning current unchanged when unset.
func resolveDuration(current string, envVar string) string {
	if v := os.Getenv(envVar); v != "" {
		return v
	}
	return current
}

// reexecStartReason names why this process started, from the re-exec markers
// the previous process set, for the fabrik.log start banner (#2094). It must run
// before handleReexecPluginRefresh unsets FABRIK_AUTO_UPGRADED and
// FABRIK_SIGHUP_RESTART. FABRIK_DEV_REEXEC has no plugin-refresh handler, so it
// is unset here, which also keeps it from ever reaching a worker. Precedence
// matches the order the markers could have been set in: an explicit SIGHUP
// restart wins, then the upgrade re-execs.
func reexecStartReason() string {
	devReexec := os.Getenv("FABRIK_DEV_REEXEC") == "1"
	os.Unsetenv("FABRIK_DEV_REEXEC")
	switch {
	case os.Getenv("FABRIK_SIGHUP_RESTART") == "1":
		return "SIGHUP restart"
	case os.Getenv("FABRIK_AUTO_UPGRADED") == "1":
		return "self-upgrade re-exec"
	case devReexec:
		return "self-upgrade re-exec (dev build)"
	}
	return "fresh start"
}

// handleReexecPluginRefresh checks and unsets envVar (a re-exec marker set
// before this process replaced itself via syscall.Exec, or before a SIGHUP
// restart), then conditionally refreshes embedded plugin skills using a
// three-way comparison: skip when the operator has local customizations (disk
// ≠ installed-version). msgSuffix is appended to warning messages to
// distinguish the auto-upgrade re-exec path from the SIGHUP-restart path
// (e.g. "" or " after SIGHUP restart").
func handleReexecPluginRefresh(envVar, msgSuffix string) {
	if os.Getenv(envVar) != "1" {
		return
	}
	os.Unsetenv(envVar)
	customWorkflow, upgradeNeeded, skillsStaleCount, evalErr := evaluatePluginStartupState(".fabrik/plugin", strings.HasPrefix(Version, "dev"))
	if evalErr != nil {
		fmt.Fprintf(os.Stderr, "[upgrade] warning: plugin state check failed%s: %v\n", msgSuffix, evalErr)
	} else if customWorkflow {
		fmt.Fprintf(os.Stderr, "%s", pluginCustomizationWarning(".fabrik/plugin", skillsStaleCount))
	} else if upgradeNeeded {
		if _, err := fabrikplugin.RefreshPlugin(); err != nil {
			fmt.Fprintf(os.Stderr, "[upgrade] warning: RefreshPlugin failed%s: %v\n", msgSuffix, err)
		} else if err := fabrikplugin.WriteInstalledVersion(".fabrik/plugin"); err != nil {
			fmt.Fprintf(os.Stderr, "[upgrade] warning: writing installed version failed%s: %v\n", msgSuffix, err)
		}
	} else {
		fmt.Fprintf(os.Stderr, "[upgrade] info: plugin baseline seeded; skill refresh deferred to next startup\n")
	}
}

// evaluatePluginStartupState is the single, shared computation of plugin
// customization/staleness state, used both by daemon startup (Execute) and by
// the auto-upgrade/SIGHUP re-exec path (handleReexecPluginRefresh). Prior to
// #1787 these were two independent CheckPluginState call sites that could
// silently drift on what they reported; consolidating them here means they
// can't.
//
// skillsStaleCount is computed via diffingPluginFiles whenever the plugin is
// stale (installedVer != embeddedVer) — independent of whether it is also
// customized. This is what makes staleness visible even when customWorkflow
// is true, which is the #1787 fix: before, skillsStaleCount was only ever
// populated inside the upgradeNeeded branch, so it stayed silently 0 whenever
// customWorkflow was true.
func evaluatePluginStartupState(pluginDir string, isDevBuild bool) (customWorkflow, upgradeNeeded bool, skillsStaleCount int, err error) {
	cw, up, stale, cwErr := fabrikplugin.CheckPluginState(pluginDir, isDevBuild)
	if cwErr != nil {
		return false, false, 0, cwErr
	}
	customWorkflow = cw
	upgradeNeeded = up
	if stale {
		// The file count is reporting-only: a failed diff must never discard
		// customWorkflow/upgradeNeeded, which gate auto-refresh (R5). Warn and
		// report a count of 0 instead of failing the whole evaluation.
		diffing, diffErr := diffingPluginFiles(pluginDir)
		if diffErr != nil {
			fmt.Fprintf(os.Stderr, "[upgrade] warning: plugin skill check failed: %v\n", diffErr)
		} else {
			skillsStaleCount = len(diffing)
		}
	}
	return customWorkflow, upgradeNeeded, skillsStaleCount, nil
}

// pluginCustomizationWarning builds the "local customizations" startup warning,
// naming the specific files that differ between pluginDir and the currently
// embedded plugin (the same comparison basis diffingPluginFiles uses for stale-
// skill detection in cmd/upgrade.go), so the warning is directly actionable
// rather than a bare assertion. Falls back to the assertion alone if the diff
// itself fails or reports no differences (e.g. a race with a concurrent
// refresh) rather than raising an error to the caller.
//
// staleCount is the number of plugin files differing from the currently
// embedded plugin (#1787) — when > 0, the installed fingerprint (not just the
// disk) is behind what's embedded in this binary, independent of whether the
// disk is also customized. Reported additively alongside the customization
// warning, never in place of it (R1) — see evaluatePluginStartupState.
func pluginCustomizationWarning(pluginDir string, staleCount int) string {
	msg := "[upgrade] warning: plugin skills have local customizations — skipping auto-refresh"
	if diffing, diffErr := diffingPluginFiles(pluginDir); diffErr == nil && len(diffing) > 0 {
		msg += fmt.Sprintf(" (differing: %s)", strings.Join(diffing, ", "))
	}
	msg += "; run 'fabrik upgrade' to move your edits into .fabrik/plugins/local-workflows and restore upgrades, 'fabrik upgrade --force' to overwrite them, or 'fabrik upgrade --reconcile' for a reconciliation prompt"
	if staleCount > 0 {
		msg += stalenessNote(pluginDir, staleCount)
	}
	msg += "\n"
	return msg
}

// reviewWaitTimeout converts a ReviewWaitTimeout config value (minutes) to a
// time.Duration. When minutes is 0 (unset), the default of 15 minutes is used.
func reviewWaitTimeout(minutes int) time.Duration {
	if minutes <= 0 {
		return 15 * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}

// maxReviewCycles returns the configured MaxReviewCycles value, defaulting to 5
// when n is 0 (unset).
func maxReviewCycles(n int) int {
	if n <= 0 {
		return 5
	}
	return n
}

// ciWaitTimeout converts a CIWaitTimeout config value (minutes) to a
// time.Duration. When minutes is 0 (unset), the default of 30 minutes is used.
// ADR-1410: this now governs the CI-gate liveness-stall dwell, not total CI
// wait time — see ciBackstopTimeout for the absolute cap.
func ciWaitTimeout(minutes int) time.Duration {
	if minutes <= 0 {
		return 30 * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}

// stallThreshold converts a StallThreshold config value (minutes) to a
// time.Duration. When minutes is 0 (unset), the default of 30 minutes is used.
func stallThreshold(minutes int) time.Duration {
	if minutes <= 0 {
		return 30 * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}

// minutesOrDefault converts a minutes config value to a time.Duration, using
// def minutes when the value is unset (zero or negative). Used by the channel
// anomaly thresholds (#2170), which are read once at startup.
func minutesOrDefault(minutes, def int) time.Duration {
	if minutes <= 0 {
		minutes = def
	}
	return time.Duration(minutes) * time.Minute
}

// ciBackstopTimeout converts a CIBackstopTimeout config value (minutes) to a
// time.Duration. When minutes is 0 (unset), the default of 240 minutes (4h)
// is used. Bounds how long an item may sit in fabrik:awaiting-ci under any
// classification, independent of any suite's expected duration (ADR-1410, R5).
func ciBackstopTimeout(minutes int) time.Duration {
	if minutes <= 0 {
		return 240 * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}

// claudeAuthProbeInterval converts a ClaudeAuthProbeInterval config value
// (minutes) to a time.Duration; 0 (unset) is the default of 5 minutes (#2642).
func claudeAuthProbeInterval(minutes int) time.Duration {
	if minutes <= 0 {
		return 5 * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}

// mergeStateUnknownTimeout converts a MergeStateUnknownTimeout config value
// (minutes) to a time.Duration. When minutes is 0 (unset), the default of 30
// minutes is used: well above GitHub's seconds-to-minutes merge computation and
// well below ciBackstopTimeout (#2302).
func mergeStateUnknownTimeout(minutes int) time.Duration {
	if minutes <= 0 {
		return 30 * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}

// workerStaleTimeout converts a WorkerStaleMins config value (minutes) to a
// time.Duration. When minutes is 0 (unset), the default of 5 minutes is used.
func workerStaleTimeout(minutes int) time.Duration {
	if minutes <= 0 {
		return 5 * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}

// trainTrialWindowDuration converts a TrainTrialWindowMinutes config value (minutes) to a
// time.Duration for the runaway guard rolling window (ADR-059 D8). When minutes is 0
// (unset), returns 0 so the engine applies its own default of 60 minutes.
func trainTrialWindowDuration(minutes int) time.Duration {
	if minutes <= 0 {
		return 0
	}
	return time.Duration(minutes) * time.Minute
}

// commentCycleWindow converts a CommentCycleWindowMinutes config value (minutes) to a
// time.Duration for the comment-processing circuit breaker's rolling window (#1089).
// When minutes is 0 (unset), returns 0 so the engine applies its own default of 30 minutes.
func commentCycleWindow(minutes int) time.Duration {
	if minutes <= 0 {
		return 0
	}
	return time.Duration(minutes) * time.Minute
}

// maxCiFixCycles returns the configured MaxCiFixCycles value, defaulting to 5
// when n is 0 (unset).
func maxCiFixCycles(n int) int {
	if n <= 0 {
		return 5
	}
	return n
}

// maxRebaseCycles returns the configured MaxRebaseCycles value, defaulting to 3
// when n is 0 (unset). The default is lower than CI/review because rebase
// either works in one shot or needs human intervention on a semantic conflict.
func maxRebaseCycles(n int) int {
	if n <= 0 {
		return 3
	}
	return n
}

// maxSliceRetries returns the configured MaxSliceRetries value, defaulting to
// 10 when n is 0 (unset). The default is higher than max-retries because a
// turn-cap preemption is a resumable time-slice, not a failure — a job
// legitimately needing several slices is routine and must not be conflated
// with a stage that keeps genuinely failing (#1199).
func maxSliceRetries(n int) int {
	if n <= 0 {
		return 10
	}
	return n
}

// maxResumeFailures returns the configured MaxResumeFailures value, defaulting
// to 2 when n is 0 (unset). The default is lower than every sibling counter
// (3–5) because a resume retry is provably identical each time — the same
// session id re-resumed, re-appending to a transcript that is already the
// cause — unlike a rebase or review cycle, where each retry does something
// different (rebase against a moved base, address new feedback). A second
// attempt tolerates a genuinely transient failure; a third is pure waste
// (#1414).
func maxResumeFailures(n int) int {
	if n <= 0 {
		return 2
	}
	return n
}

// maxToolsDeniedRetries returns the configured MaxToolsDeniedRetries value,
// defaulting to 3 when n is 0 (unset). Lower than max-slice-retries (10,
// routine/expected) since a permission misconfiguration does not resolve
// itself the way slicing does — a retry cannot fix a broken permission
// profile; higher than max-resume-failures (2) since the explanatory comment
// already reaches the operator on the very first detection (R4), so the
// extra cycles before pauseForToolsDeniedLimit only guard against a single
// spurious/flaky denial, not against expecting retries to fix anything
// (#1523).
func maxToolsDeniedRetries(n int) int {
	if n <= 0 {
		return 3
	}
	return n
}

// maxEnqueueCycles returns the configured MaxEnqueueCycles value, defaulting to 5
// when n is 0 (unset). Bounds merge-queue re-enqueue trips so a queue-thrash loop
// (enqueue → eject → re-enqueue → eject) pauses for a human (ADR-058 D4 FR-3).
func maxEnqueueCycles(n int) int {
	if n <= 0 {
		return 5
	}
	return n
}

// claudeWaitDelay converts a ClaudeWaitDelay config value (seconds) to a
// time.Duration. When seconds is 0 (unset), the default of 30 seconds is used.
func claudeWaitDelay(seconds int) time.Duration {
	if seconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(seconds) * time.Second
}

// postPushDwell converts a PostPushDwell config value (seconds) to a
// time.Duration. When seconds is 0 (unset), the default of 90 seconds is used.
func postPushDwell(seconds int) time.Duration {
	if seconds <= 0 {
		return 90 * time.Second
	}
	return time.Duration(seconds) * time.Second
}

// statusPollSeconds returns the configured ProjectStatusPollSeconds, defaulting
// to 15 s when n is 0 (unset). The gate now runs every poll cycle so the default
// matches the main poll cadence rather than the former goroutine ticker period.
func statusPollSeconds(n int) int {
	if n <= 0 {
		return 15
	}
	return n
}

// reconcileIntervalDuration converts a ReconcileInterval config value (seconds)
// to a time.Duration. When seconds is 0 (unset), returns 0 so the engine falls
// back to its lightReconcileInterval default (3 minutes).
func reconcileIntervalDuration(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// killGraceSigInt parses a kill-grace-sigint string (Go duration syntax) into a
// time.Duration. An empty string returns the default of 10 seconds. "0s" returns
// zero (meaning: skip the SIGINT step in the kill escalation sequence). Negative
// values and invalid syntax log a warning and return the default.
func killGraceSigInt(s string) time.Duration {
	if s == "" {
		return 10 * time.Second
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		warnConfigFallback("FABRIK_KILL_GRACE_SIGINT=%q is invalid (Go duration syntax required, e.g. 10s, 0s); using default 10s\n", s)
		return 10 * time.Second
	}
	if d < 0 {
		warnConfigFallback("FABRIK_KILL_GRACE_SIGINT=%q is negative; using default 10s\n", s)
		return 10 * time.Second
	}
	return d
}

// killGraceSigTerm parses a kill-grace-sigterm string (Go duration syntax) into a
// time.Duration. An empty string returns the default of 10 seconds. Negative values
// and invalid syntax log a warning and return the default.
func killGraceSigTerm(s string) time.Duration {
	if s == "" {
		return 10 * time.Second
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		warnConfigFallback("FABRIK_KILL_GRACE_SIGTERM=%q is invalid (Go duration syntax required, e.g. 10s); using default 10s\n", s)
		return 10 * time.Second
	}
	if d < 0 {
		warnConfigFallback("FABRIK_KILL_GRACE_SIGTERM=%q is negative; using default 10s\n", s)
		return 10 * time.Second
	}
	return d
}

// drainDeadline parses the drain-deadline string (Go duration syntax) into a
// time.Duration. An empty string returns the default of 30 seconds. Unlike
// kill_grace's "0s = skip this step" convention, a clean stop has no
// unbounded-wait sentinel — that is the exact defect ADR-1393/#1393 fixes —
// so a non-positive value (after parsing) falls back to the 30s default with
// a warning rather than being honored as "wait forever". Negative values and
// invalid syntax likewise log a warning and return the default.
func drainDeadline(s string) time.Duration {
	if s == "" {
		return 30 * time.Second
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		warnConfigFallback("FABRIK_DRAIN_DEADLINE=%q is invalid (Go duration syntax required, e.g. 30s, 1m); using default 30s\n", s)
		return 30 * time.Second
	}
	if d <= 0 {
		warnConfigFallback("FABRIK_DRAIN_DEADLINE=%q is not positive — a clean stop has no unbounded-wait mode; using default 30s\n", s)
		return 30 * time.Second
	}
	return d
}

// archiveAfter parses the archive-after grace-period string (Go duration syntax)
// into a time.Duration. An empty string returns the default of one week (168h —
// Go's duration parser has no day/week unit, so the literal value is 168h).
// "0"/"0s" is a legal value (archive immediately once the item is eligible) —
// disabling archival entirely is the separate archiveDoneMode() knob, not a
// sentinel here. Invalid or negative values log a warning and return the default.
func archiveAfter(s string) time.Duration {
	if s == "" {
		return 168 * time.Hour
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		warnConfigFallback("FABRIK_ARCHIVE_AFTER=%q is invalid (Go duration syntax required, e.g. 168h, 24h); using default 168h\n", s)
		return 168 * time.Hour
	}
	if d < 0 {
		warnConfigFallback("FABRIK_ARCHIVE_AFTER=%q is negative; using default 168h\n", s)
		return 168 * time.Hour
	}
	return d
}

// archiveDoneMode normalizes the --archive-done / FABRIK_ARCHIVE_DONE value.
// Valid values are "on" and "off" (case-insensitive). An empty string defaults to
// "on" — unlike MergeTrain, this issue's entire point is re-enabling Done-item
// archival, so it ships active. Unrecognized values produce a warning and fall
// back to "on".
func archiveDoneMode(s string) string {
	if s == "" {
		return "on"
	}
	lower := strings.ToLower(s)
	switch lower {
	case "on", "off":
		return lower
	default:
		warnConfigFallback("FABRIK_ARCHIVE_DONE=%q is invalid (must be on or off); using default on\n", s)
		return "on"
	}
}

// convergenceBudget parses a convergence budget string (Go duration syntax) into
// a time.Duration. An empty string returns the default of 30 minutes. "0" or "0s"
// disables the bounded budget (returns 0). Invalid values log a warning and return
// the default.
func convergenceBudget(s string) time.Duration {
	if s == "" {
		return 30 * time.Minute
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		warnConfigFallback("FABRIK_CONVERGENCE_BUDGET=%q is invalid (Go duration syntax required, e.g. 30m, 1h); using default 30m\n", s)
		return 30 * time.Minute
	}
	if d < 0 {
		warnConfigFallback("FABRIK_CONVERGENCE_BUDGET=%q is negative; using default 30m\n", s)
		return 30 * time.Minute
	}
	return d
}

// autoMergeStrategy validates and returns the merge strategy string for
// enablePullRequestAutoMerge. Accepts "MERGE", "SQUASH", or "REBASE" (case
// insensitive). Returns "MERGE" for empty input or unrecognised values (with a
// warning).
func autoMergeStrategy(s string) string {
	if s == "" {
		return "MERGE"
	}
	upper := strings.ToUpper(s)
	switch upper {
	case "MERGE", "SQUASH", "REBASE":
		return upper
	default:
		warnConfigFallback("FABRIK_AUTO_MERGE_STRATEGY=%q is invalid (must be MERGE, SQUASH, or REBASE); using default MERGE\n", s)
		return "MERGE"
	}
}

// mergeQueueMode normalizes the --merge-queue / FABRIK_MERGE_QUEUE value.
// Valid values are "auto" and "off" (case-insensitive). An empty string defaults to "auto".
// Unrecognized values produce a warning and fall back to "auto".
func mergeQueueMode(s string) string {
	if s == "" {
		return "auto"
	}
	lower := strings.ToLower(s)
	switch lower {
	case "auto", "off":
		return lower
	default:
		warnConfigFallback("FABRIK_MERGE_QUEUE=%q is invalid (must be auto or off); using default auto\n", s)
		return "auto"
	}
}

// mergeTrainMode normalizes the --merge-train / FABRIK_MERGE_TRAIN value.
// Valid values are "on" and "off" (case-insensitive). An empty string defaults to "off".
// Unrecognized values produce a warning and fall back to "off".
func mergeTrainMode(s string) string {
	if s == "" {
		return "off"
	}
	lower := strings.ToLower(s)
	switch lower {
	case "on", "off":
		return lower
	default:
		warnConfigFallback("FABRIK_MERGE_TRAIN=%q is invalid (must be on or off); using default off\n", s)
		return "off"
	}
}

// splitGlobList parses a comma-separated flag/env value (--merge-train-overlap-ignore,
// --plugin-dirs) into trimmed, non-empty entries (#2047, ADR 2136). Empty input yields nil.
func splitGlobList(s string) []string {
	var out []string
	for _, g := range strings.Split(s, ",") {
		if g = strings.TrimSpace(g); g != "" {
			out = append(out, g)
		}
	}
	return out
}

// singletonCatchUpMode normalizes the --singleton-catch-up / FABRIK_SINGLETON_CATCH_UP
// value (#2044). Valid values are "merge" and "off" (case-insensitive). An empty
// string defaults to "merge". Unrecognized values produce a warning and fall back to
// "merge", matching the sibling merge-train knobs' warn-and-use-default convention.
func singletonCatchUpMode(s string) string {
	if s == "" {
		return "merge"
	}
	lower := strings.ToLower(s)
	switch lower {
	case "merge", "off":
		return lower
	default:
		warnConfigFallback("FABRIK_SINGLETON_CATCH_UP=%q is invalid (must be merge or off); using default merge\n", s)
		return "merge"
	}
}

// buildProjectInfo assembles the TUI footer metadata from the active config.
func buildProjectInfo(cfg *Config, pc config.ProjectConfig) tui.ProjectInfo {
	// Format CWD as home-relative path when possible.
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	cwdDisplay := cwd
	if home, herr := os.UserHomeDir(); herr == nil && home != "" && (cwd == home || strings.HasPrefix(cwd, home+string(os.PathSeparator))) {
		cwdDisplay = "~" + cwd[len(home):]
	}

	// Resolve version: explicit config field wins over CWD inference.
	version := pc.Version
	if version == "" {
		version = config.InferVersion(cwd)
	}

	repo := ""
	if cfg.Owner != "" && cfg.Repo != "" {
		repo = cfg.Owner + "/" + cfg.Repo
	}
	// The daemon already refused an unusable root in engine.New; a failure here
	// only leaves the layout zero, which the TUI treats as the in-bed default.
	ws, _ := workspace.Resolve(cwd, cfg.WorkspaceRoot, "", "")
	return tui.ProjectInfo{
		Workspace:     ws,
		CWD:           cwdDisplay,
		Repo:          repo,
		Version:       version,
		FabrikVersion: Version,
		// Same resolution the startup line uses, so the footer and the log can
		// never disagree about which account this instance is billing.
		ClaudeAccount: engine.ClaudeProfileAccount(claudeprofile.Current().Dir),
	}
}

// runTUI wires the event channel, starts the bubbletea program, and runs the
// engine. The engine handles SIGINT itself; bubbletea uses WithoutSignalHandler
// so it doesn't interfere. When the engine exits, the TUI is quit.
// customWorkflow is true when operator customizations are detected in .fabrik/plugin/.
func runTUI(eng *engine.Engine, pollSeconds int, info tui.ProjectInfo, pluginDir string, wakeCh chan struct{}, stopCh chan tui.StopRequest, skillsStaleCount int, customWorkflow bool) error {
	events := make(chan tui.Event, 256)
	eng.SetEvents(events)

	tuiModel := tui.New(pollSeconds, info, pluginDir, wakeCh, stopCh, skillsStaleCount, customWorkflow)
	p := tea.NewProgram(tuiModel, tea.WithAltScreen(), tea.WithoutSignalHandler())
	// Register terminal cleanup so force-quit paths (SIGHUP re-exec, second
	// SIGTERM/SIGHUP) release alt-screen before replacing or exiting the process.
	// Must be registered before eng.Run() starts the signal handlers.
	eng.SetCleanupHook(func() { _ = p.ReleaseTerminal() })

	// Forward events from the engine's channel into bubbletea.
	go func() {
		for ev := range events {
			p.Send(ev)
		}
	}()

	// Run the engine in a goroutine; quit the TUI when it returns.
	errCh := make(chan error, 1)
	go func() {
		err := eng.Run()
		// Close the events channel so the forwarding goroutine exits.
		close(events)
		errCh <- err
		p.Quit()
	}()

	finalModel, err := p.Run()
	if err != nil {
		p.ReleaseTerminal()
		// TUI failed — signal the engine to stop so its goroutine and the
		// forwarding goroutine both exit cleanly.
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
		<-errCh
		return err
	}
	p.ReleaseTerminal()

	// Print any pending reconcile prompt the user requested before quitting.
	if fm, ok := finalModel.(tui.Model); ok {
		if prompt := fm.PendingReconcilePrompt(); prompt != "" {
			fmt.Fprintf(os.Stderr, "\nReconciliation prompt (paste into Claude Code):\n\n%s\n", prompt)
		}
	}

	// TUI exited (user pressed q or ctrl+c). If the engine is still running
	// (q doesn't send SIGINT), signal it to stop gracefully.
	select {
	case engineErr := <-errCh:
		return engineErr
	default:
		// Engine still running; send SIGTERM so its signal handler fires.
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
		return <-errCh
	}
}

// defaultRetryBackoffSeconds is the delay before re-dispatching a stage after
// an incomplete attempt when nothing overrides it (#1831). Deliberately small
// and independent of poll: its only job is to prevent a hot loop, and at
// typical poll intervals it amounts to "retry at the next poll".
const defaultRetryBackoffSeconds = 60

// resolveRetryBackoff applies FABRIK_RETRY_BACKOFF, then config.yaml's
// retry_backoff, over current (the flag default when the flag was not set
// explicitly). Values below 1 are rejected with a warning: a zero floor would
// let a webhook-triggered wake re-dispatch an incomplete stage in a hot loop.
func resolveRetryBackoff(envVal string, yamlVal *int, current int) int {
	if envVal != "" {
		if n, err := strconv.Atoi(envVal); err == nil && n >= 1 {
			return n
		}
		warnConfigFallback("FABRIK_RETRY_BACKOFF=%q is invalid (must be an integer >= 1 second); using %d\n", envVal, current)
		return current
	}
	if yamlVal != nil {
		if *yamlVal >= 1 {
			return *yamlVal
		}
		warnConfigFallback("config.yaml retry_backoff=%d is invalid (must be an integer >= 1 second); using %d\n", *yamlVal, current)
	}
	return current
}

// defaultMaxTrainAutoRepairAttempts is the default red-singleton auto-repair
// cap (#2045). It is applied here rather than in the engine because the engine
// cannot tell an explicit 0 ("disabled") from an unset field.
const defaultMaxTrainAutoRepairAttempts = 1

// defaultMaxStageDispatches is the default per-episode stage dispatch bound
// (#2395, ADR 2395). It sits above the ~14 dispatches a healthy episode can
// legitimately reach (max_slice_retries 10 + max_retries 3 + the final run) and
// well below the ~150 of the #2388 loop. Applied here because the engine cannot
// tell an explicit 0 ("disabled") from an unset field.
const defaultMaxStageDispatches = 25

// reportTokenWarning records (or clears) the fine-grained-PAT panel entry: such
// a token cannot drive GitHub Projects v2. The check always completes, so
// Reconcile also clears the entry once a classic token is configured (#2135).
func reportTokenWarning(token string) {
	var tokenConds []warnings.Condition
	if strings.HasPrefix(token, "github_pat_") {
		tokenConds = append(tokenConds, warnings.Condition{
			Subject: "fine_grained_pat",
			Title:   "Fine-grained personal access token cannot drive GitHub Projects v2",
			Detail: "Fine-grained personal access tokens (github_pat_...) do not support GitHub Projects v2 GraphQL.\n\n" +
				"Fix: switch to a classic personal access token with 'repo', 'project', and 'workflow' scopes (https://github.com/settings/tokens).",
			LogLine: "Fine-grained personal access tokens (github_pat_...) do not support GitHub Projects v2 GraphQL. Switch to a classic personal access token with 'repo', 'project', and 'workflow' scopes. See: https://github.com/settings/tokens",
		})
	}
	if err := warnings.Reconcile(os.Stderr, "config_token", tokenConds); err != nil {
		fmt.Fprintf(os.Stderr, "[startup] warning: recording config_token warning: %v\n", err)
	}
}
