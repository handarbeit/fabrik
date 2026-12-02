package engine

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/handarbeit/fabrik/internal/workspace"
)

// WorktreeManager handles git worktrees for issue isolation.
type WorktreeManager struct {
	mu       sync.Mutex                        // serializes worktree/branch creation (git config isn't concurrent-safe)
	baseDir  string                            // directory containing the main repo
	rootDir  string                            // where worktrees are stored (e.g., .fabrik/worktrees)
	repoName string                            // repo name used to namespace worktree paths (e.g., "widgets"); empty = legacy flat layout
	logfFn   func(int, string, string, ...any) // optional; set by Engine after construction

	pureRebaseDisabled    atomic.Bool // test seam: neutralises PrepareCatchUp's pure-rebase tolerance (#2150)
	restoreRebaseDisabled atomic.Bool // test seam: neutralises RestoreUnpushedRebase (#2150)

	scratchExemptDisabled   atomic.Bool // test seam: neutralises the busy check's Fabrik-scratch exemption (#2615)
	staleRefCleanupDisabled atomic.Bool // test seam: neutralises the stale MERGE/REBASE/CHERRY_PICK ref handling (#2615)

	restoreContentCheckDisabled atomic.Bool // test seam: neutralises the restore's content-based fallback (#2517)
	replayEquivalenceDisabled   atomic.Bool // test seam: neutralises the sync/catch-up replay-equivalence fallback (#2517)

	landedCheckDisabled atomic.Bool                                          // test seam: neutralises the landed-branch checks R1/R2 (#1917)
	isAncestorFn        func(dir, ancestor, descendant string) (bool, error) // test seam: replaces gitIsAncestor (#1917)

	branchSyncDisabled atomic.Bool    // test seam: neutralises the R1 issue-branch sync (#2295)
	bareLeasePush      atomic.Bool    // test seam: restores the pre-#2295 bare --force-with-lease push (#2295)
	prePushHook        func()         // test seam: runs between PushVerified's verification and its push (#2295)
	reconciled         map[int]string // issue number -> remote head last reconciled with the local branch (#2295); guarded by mu

	workerRebaseLeaseDisabled atomic.Bool    // test seam: neutralises the worker-rebase leased push (#2643)
	startHeads                map[int]string // issue number -> remote head a worker's run started from (#2643); guarded by mu
}

// EnsureWorktreeOption carries caller-known facts into EnsureWorktree. The
// WorktreeManager makes no GitHub call of its own (#1917 R2); callers that
// already know something about the item's PRs pass it here. All options are
// lazy: they are invoked only when adoption of an origin issue branch is about
// to happen, under wm.mu, so the common path costs nothing.
type EnsureWorktreeOption func(*ensureOpts)

type ensureOpts struct {
	landedPRHeads func() []string
	prBaseProbe   func() (string, bool)
	syncReport    *SyncReport // WithSyncReport (#2295)
	noSync        bool        // WithoutIssueBranchSync (#2295)
}

// WithLandedPRHeads supplies the head SHAs of merged PRs known for the item
// (its linked PR, its fabrik:credited-pr:<N> PR). An origin issue branch whose
// tip equals one of them is already landed and is not adopted (#1917 R2).
func WithLandedPRHeads(fn func() []string) EnsureWorktreeOption {
	return func(o *ensureOpts) { o.landedPRHeads = fn }
}

// WithPRBaseProbe supplies the base branch of the item's open PR, when known.
// When an adopted branch's open PR targets a base other than the resolved one,
// EnsureWorktree logs a warning (#1917 R3); adoption is unchanged.
func WithPRBaseProbe(fn func() (string, bool)) EnsureWorktreeOption {
	return func(o *ensureOpts) { o.prBaseProbe = fn }
}

// SetLandedBranchCheckDisabledForTest neutralises the #1917 landed-branch
// checks (R1 and R2) so a test can show it fails without them.
func (wm *WorktreeManager) SetLandedBranchCheckDisabledForTest(disabled bool) {
	wm.landedCheckDisabled.Store(disabled)
}

// SetIsAncestorFnForTest replaces the ancestry check (#1917 R5 tests).
func (wm *WorktreeManager) SetIsAncestorFnForTest(fn func(dir, ancestor, descendant string) (bool, error)) {
	wm.isAncestorFn = fn
}

// gitIsAncestor reports whether ancestor is an ancestor of (or equal to)
// descendant. Exit 0 = true, exit 1 = false; any other outcome is an error and
// the caller must treat it as doubt.
func gitIsAncestor(dir, ancestor, descendant string) (bool, error) {
	cmd := exec.Command("git", "merge-base", "--is-ancestor", ancestor, descendant)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor: %s: %w", strings.TrimSpace(string(out)), err)
}

// logf calls logfFn if set, otherwise prints directly.
func (wm *WorktreeManager) logf(issueNumber int, tag, format string, args ...any) {
	if wm.logfFn != nil {
		wm.logfFn(issueNumber, tag, format, args...)
		return
	}
	fmt.Printf("[#%d %s] "+format, append([]any{issueNumber, tag}, args...)...)
}

func NewWorktreeManager(repoDir string) *WorktreeManager {
	return NewWorktreeManagerWithRoot(repoDir, workspace.Default(repoDir).Dir(workspace.Worktrees))
}

func NewWorktreeManagerWithRoot(repoDir, worktreeRoot string) *WorktreeManager {
	return &WorktreeManager{
		baseDir: repoDir,
		rootDir: worktreeRoot,
	}
}

// NewWorktreeManagerForRepo creates a WorktreeManager that namespaces all worktree
// paths under worktreeRoot/<repoName>/. Used by production code for each discovered
// repo (baseDir is the bare-clone directory; worktreeRoot is .fabrik/worktrees).
func NewWorktreeManagerForRepo(baseDir, worktreeRoot, rName string) *WorktreeManager {
	return &WorktreeManager{
		baseDir:  baseDir,
		rootDir:  worktreeRoot,
		repoName: rName,
	}
}

// buildCloneURL returns the git clone URL for a GitHub repo. Pure helper so
// the URL-construction logic can be unit-tested without shelling out to git.
// host is the configured GHES hostname; an empty host defaults to
// "github.com", preserving today's behavior byte-for-byte (FR-2, FR-4).
func buildCloneURL(owner, repo string, useSSH bool, host string) string {
	if host == "" {
		host = "github.com"
	}
	if useSSH {
		return fmt.Sprintf("git@%s:%s/%s.git", host, owner, repo)
	}
	return fmt.Sprintf("https://%s/%s/%s.git", host, owner, repo)
}

// nonInteractiveGitEnv returns os.Environ() with GIT_TERMINAL_PROMPT and
// GIT_SSH_COMMAND overrides that force git/ssh to fail fast instead of
// blocking on interactive prompts (passphrase, host-key acceptance,
// keyboard-interactive fallback). Fabrik runs as a daemon with no TTY, so an
// interactive prompt would hang the engine indefinitely; this is also what
// caused TestEnsureBareClone_SSHMode_UsesSSHURL to hang on dev machines with
// an ssh-agent that prompts for a YubiKey/Touch ID tap.
func nonInteractiveGitEnv() []string {
	return append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_SSH_COMMAND=ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=10",
	)
}

// ensureBareClone creates a bare clone of the target repo at
// <bed>/.fabrik/repos/<owner>-<repo>.git (the in-bed default layout) if it
// doesn't already exist. Production uses ensureBareCloneAs with the workspace's
// repos directory.
// Returns the path to the bare clone directory on success.
// This is used for all repos — Fabrik always bare-clones managed repos.
//
// When user is non-empty, ensureBareClone also sets local user.name and
// user.email on the bare repo (if not already configured), so commits made
// in worktrees of this clone are attributed to FABRIK_USER rather than
// whatever the system-global git identity happens to be. Existing values
// are preserved.
//
// host is the configured GHES hostname (see buildCloneURL); an empty host
// defaults to "github.com".
func ensureBareClone(baseDir, owner, repo, user string, useSSH bool, host string) (string, error) {
	return ensureBareCloneAs(workspace.Default(baseDir).Dir(workspace.Repos), owner, repo, user, nil, useSSH, host)
}

// ensureBareCloneAs is ensureBareClone with an optional App commit identity
// (#1893). A nil ident is exactly ensureBareClone: the cfg.User path, byte for
// byte. A non-nil ident (GitHub App auth) writes the App's bot identity
// instead, via setAppCommitterIdentity's marker protocol, with user consulted
// only to recognize a previously Fabrik-written operator identity to replace.
func ensureBareCloneAs(reposDir, owner, repo, user string, ident *commitIdentity, useSSH bool, host string) (string, error) {
	bareDir := filepath.Join(reposDir, owner+"-"+repo+".git")
	env := nonInteractiveGitEnv()

	if _, err := os.Stat(bareDir); err == nil {
		// Repair: bare clones created before v0.0.22 are missing the fetch
		// refspec. Add it idempotently so plain `git fetch origin` works.
		repairCmd := exec.Command("git", "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
		repairCmd.Dir = bareDir
		repairCmd.Env = env
		repairCmd.CombinedOutput() // best-effort

		// Fetch latest with explicit refspec (belt-and-suspenders).
		cmd := exec.Command("git", "fetch", "origin", "+refs/heads/*:refs/remotes/origin/*")
		cmd.Dir = bareDir
		cmd.Env = env
		cmd.CombinedOutput() // best-effort

		// Sync refs/remotes/origin/HEAD with the remote's current default
		// branch. Without this, a default-branch change on the remote after
		// the initial clone leaves the local symref stale, and
		// DefaultBaseBranch returns the wrong branch — causing PRs to target
		// the wrong base and Closes #N auto-close to not fire.
		refreshCmd := exec.Command("git", "remote", "set-head", "origin", "--auto")
		refreshCmd.Dir = bareDir
		refreshCmd.Env = env
		refreshCmd.CombinedOutput() // best-effort

		applyCommitterIdentity(bareDir, user, ident, env, host)
		enableRerere(bareDir, env)
		return bareDir, nil
	}

	if err := os.MkdirAll(filepath.Dir(bareDir), 0755); err != nil {
		return "", fmt.Errorf("creating repos dir %s: %w", filepath.Dir(bareDir), err)
	}

	cloneURL := buildCloneURL(owner, repo, useSSH, host)
	cmd := exec.Command("git", "clone", "--bare", cloneURL, bareDir)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("cloning %s: %s: %w", cloneURL, strings.TrimSpace(string(out)), err)
	}

	// Bare clones don't set a default fetch refspec. Add one so that
	// subsequent `git fetch origin` updates refs/remotes/origin/*.
	cfgCmd := exec.Command("git", "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	cfgCmd.Dir = bareDir
	cfgCmd.Env = env
	cfgCmd.CombinedOutput() // best-effort

	// Initial fetch so refs/remotes/origin/* is populated before we set HEAD.
	fetchCmd := exec.Command("git", "fetch", "origin", "+refs/heads/*:refs/remotes/origin/*")
	fetchCmd.Dir = bareDir
	fetchCmd.Env = env
	fetchCmd.CombinedOutput() // best-effort

	// Set refs/remotes/origin/HEAD to the remote's current default branch.
	// git clone --bare sets the bare clone's own HEAD correctly at clone
	// time, but does not create refs/remotes/origin/HEAD — which is what
	// DefaultBaseBranch's step 1 looks at. Without this, step 1 fails and
	// the ladder falls through to the bare clone's local HEAD, which
	// becomes stale if the remote's default branch changes later.
	refreshCmd := exec.Command("git", "remote", "set-head", "origin", "--auto")
	refreshCmd.Dir = bareDir
	refreshCmd.Env = env
	refreshCmd.CombinedOutput() // best-effort

	applyCommitterIdentity(bareDir, user, ident, env, host)
	enableRerere(bareDir, env)
	return bareDir, nil
}

// enableRerere sets local rerere.enabled and rerere.autoupdate on the given bare
// clone so that git's "reuse recorded resolution" mechanism is active for every
// worktree derived from it — regular per-issue worktrees and merge-train trial
// worktrees alike (ADR-1834). Existing values are preserved (mirrors
// setCommitterIdentity) so an operator who set these explicitly keeps their choice.
//
// This is deliberately repo-wide rather than scoped to merge-train trial worktrees
// alone. Git's per-worktree config extension (extensions.worktreeConfig) was
// evaluated and rejected: enabling it on a bare clone makes core.bare (true, shared
// repo-wide for a bare clone) apply to every linked worktree that doesn't
// explicitly override it in its own config.worktree — breaking ordinary git
// operations ("fatal: this operation must be run in a work tree") in EVERY
// worktree off that bare clone, existing or future, the instant the extension is
// turned on, not just the newly-created trial worktree (confirmed by direct
// reproduction). Since every worktree for a given repo — every open issue's
// worktree, not just merge-train trials — shares one bare clone
// (NewWorktreeManagerForRepo), that blast radius is unacceptable. A rerere lookup
// with no recorded resolution is a pure no-op, so extending rerere to regular
// per-issue worktrees carries no behavioral risk: at most, a Validate-stage rebase
// conflict that happens to exactly match a merge-train-recorded resolution is
// itself replayed for free, which is a strict improvement, not a regression.
func enableRerere(repoDir string, env []string) {
	setIfUnset := func(key, value string) {
		check := exec.Command("git", "config", "--local", "--get", key)
		check.Dir = repoDir
		check.Env = env
		if err := check.Run(); err == nil {
			return // already set locally; preserve operator's choice
		}
		set := exec.Command("git", "config", key, value)
		set.Dir = repoDir
		set.Env = env
		set.CombinedOutput() // best-effort
	}
	setIfUnset("rerere.enabled", "true")
	setIfUnset("rerere.autoupdate", "true")
}

// setCommitterIdentity sets local user.name and user.email on the given
// git repo (typically a bare clone) so that commits made in worktrees of
// that repo are attributed to FABRIK_USER rather than the system-global
// git identity. Existing values are preserved — this only fills in
// missing config so users who set a specific identity manually keep it.
//
// The default email uses GitHub's noreply format
// (<user>@users.noreply.<host>), which attributes commits to the GitHub
// account without exposing a real email address. host is the configured
// GHES hostname; an empty host defaults to "github.com", preserving
// today's <user>@users.noreply.github.com byte-for-byte (FR-9). The exact
// GHES noreply-domain convention is unverified against a live instance —
// see docs/USER_GUIDE.md's GHES section.
//
// A non-empty user is required; when empty, this is a no-op (legacy /
// test callers).
func setCommitterIdentity(repoDir, user string, env []string, host string) {
	if user == "" {
		return
	}
	if host == "" {
		host = "github.com"
	}
	setIfUnset := func(key, value string) {
		check := exec.Command("git", "config", "--local", "--get", key)
		check.Dir = repoDir
		check.Env = env
		if err := check.Run(); err == nil {
			return // already set locally; preserve user's choice
		}
		set := exec.Command("git", "config", key, value)
		set.Dir = repoDir
		set.Env = env
		set.CombinedOutput() // best-effort
	}
	setIfUnset("user.name", user)
	setIfUnset("user.email", user+"@users.noreply."+host)
}

// Git config keys recording what Fabrik itself last wrote as the App commit
// identity. They let setAppCommitterIdentity tell "Fabrik wrote this" (safe to
// update) from "the operator set this" (never overridden) on an existing clone.
const (
	managedNameKey  = "fabrik.managed-name"
	managedEmailKey = "fabrik.managed-email"
)

// applyCommitterIdentity dispatches on whether an App identity is in force.
func applyCommitterIdentity(repoDir, user string, ident *commitIdentity, env []string, host string) {
	if ident == nil {
		setCommitterIdentity(repoDir, user, env, host)
		return
	}
	setAppCommitterIdentity(repoDir, ident, user, env, host)
}

// setAppCommitterIdentity sets local user.name/user.email on repoDir to the
// GitHub App's bot identity (#1893, R2), without ever overriding an identity
// the operator chose. setCommitterIdentity's "only fill in what is unset" is
// not enough here: a deployment migrating from PAT/user mode already has bare
// clones carrying the operator identity Fabrik itself wrote, and leaving it
// would keep authoring commits as a person while the push comes from the App.
//
// Each of name and email is handled independently:
//   - unset locally           → write it, and record it in the marker key;
//   - equals its marker       → Fabrik wrote it: rewrite when it changed (this
//     is how an ID-less fallback email is upgraded once the lookup succeeds);
//   - no marker, equals the legacy <user> / <user>@users.noreply.<host> form
//     Fabrik wrote in PAT mode → replace it and start tracking it;
//   - anything else           → the operator's own value: preserved.
//
// The upgrade is one-way: when a Fabrik-owned email is already the ID-bearing
// form of the ID-less fallback now offered (the lookup failed transiently this
// start), it is kept rather than downgraded.
//
// A marker that differs from the current value means someone edited the value
// after Fabrik wrote it, which is also treated as the operator's choice.
func setAppCommitterIdentity(repoDir string, ident *commitIdentity, legacyUser string, env []string, host string) {
	if host == "" {
		host = "github.com"
	}
	get := func(key string) (string, bool) {
		cmd := exec.Command("git", "config", "--local", "--get", key)
		cmd.Dir = repoDir
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil {
			return "", false
		}
		return strings.TrimSuffix(string(out), "\n"), true
	}
	set := func(key, value string) {
		cmd := exec.Command("git", "config", "--local", key, value)
		cmd.Dir = repoDir
		cmd.Env = env
		cmd.CombinedOutput() // best-effort
	}
	apply := func(key, markerKey, want, legacy string) {
		cur, hasCur := get(key)
		if hasCur {
			marker, hasMarker := get(markerKey)
			owned := false
			switch {
			case hasMarker:
				owned = cur == marker
			case legacy != "":
				owned = cur == legacy
			}
			if !owned {
				return // the operator's own value; preserve it
			}
			// Never downgrade: want is the ID-less fallback form of the
			// ID-bearing email already written (a later lookup failed
			// transiently). Keep the avatar-linked value and its marker.
			if cur != want && isIDBearingForm(cur, want) {
				return
			}
		}
		if !hasCur || cur != want {
			set(key, want)
		}
		if marker, ok := get(markerKey); !ok || marker != want {
			set(markerKey, want)
		}
	}
	legacyName, legacyEmail := "", ""
	if legacyUser != "" {
		legacyName = legacyUser
		legacyEmail = legacyUser + "@users.noreply." + host
	}
	apply("user.name", managedNameKey, ident.Name, legacyName)
	apply("user.email", managedEmailKey, ident.Email, legacyEmail)
}

// isIDBearingForm reports whether cur is the "<numeric-id>+<idless>" form of
// the ID-less noreply address idless.
func isIDBearingForm(cur, idless string) bool {
	id, ok := strings.CutSuffix(cur, "+"+idless)
	if !ok || id == "" {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// BaseDir returns the main repository directory.
func (wm *WorktreeManager) BaseDir() string {
	return wm.baseDir
}

// EnsureWorktree creates or returns the path to a worktree for the given issue.
// Each issue gets its own branch (fabrik/issue-N) and worktree directory.
// When skipUpdate is true (e.g. on retry attempts), the worktree is returned as-is
// without rebasing onto main. This avoids introducing unrelated changes mid-session.
//
// An issue branch already on origin is adopted unless it is fully landed
// (#1917): see adoptRemoteIssueBranch. opts carry caller-known PR facts.
func (wm *WorktreeManager) EnsureWorktree(issueNumber int, baseBranch string, skipUpdate bool, opts ...EnsureWorktreeOption) (string, error) {
	var eo ensureOpts
	for _, o := range opts {
		o(&eo)
	}
	wm.mu.Lock()
	defer wm.mu.Unlock()

	wtDir := wm.worktreeDir(issueNumber)
	branch := wm.branchName(issueNumber)

	// If worktree directory exists, try to use it as-is
	if _, err := os.Stat(wtDir); err == nil {
		cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
		cmd.Dir = wtDir
		if out, cmdErr := cmd.CombinedOutput(); cmdErr == nil {
			if strings.TrimSpace(string(out)) == branch {
				// #2295 R1: look at origin/<branch> before anything rebases the local one.
				if !eo.noSync {
					rep, syncErr := wm.syncIssueBranch(wtDir, baseBranch, issueNumber)
					if eo.syncReport != nil {
						*eo.syncReport = rep
					}
					if syncErr != nil {
						return "", syncErr
					}
				}
				if eo.syncReport != nil {
					// R6: the head the engine rebase starts from, after the sync.
					eo.syncReport.PreRebaseHead, _ = gitHeadSHA(wtDir)
				}
				if !skipUpdate {
					wm.updateWorktreeFromMain(wtDir, baseBranch, issueNumber)
				}
				wm.writeGitExclude(wtDir, issueNumber)
				return wtDir, nil
			}
		}
		// Directory exists but git can't identify it — still usable, don't destroy it
		// The directory might have uncommitted work from a killed Claude session
		wm.logf(issueNumber, "worktree", "directory exists but branch check failed, using as-is\n")
		wm.writeGitExclude(wtDir, issueNumber)
		return wtDir, nil
	}

	// Ensure root directory exists
	if err := os.MkdirAll(wm.rootDir, 0755); err != nil {
		return "", fmt.Errorf("creating worktree root: %w", err)
	}

	// Create the branch if it doesn't exist: from the issue branch already on
	// origin when there is one, otherwise forking from origin/<base>.
	branchPreexisted := wm.branchExists(branch)
	adoptedHead := ""
	if !branchPreexisted {
		// Use the fully-qualified ref to avoid ambiguity when a local branch
		// or tag happens to share the "origin/<base>" name.
		baseRef := "refs/remotes/origin/" + baseBranch
		if !wm.branchExists("origin/" + baseBranch) {
			baseRef = baseBranch
		}
		if remoteRef, ok := wm.adoptRemoteIssueBranch(branch, issueNumber, baseRef, baseBranch, eo); ok {
			baseRef = remoteRef
			adoptedHead = wm.revParse(remoteRef)
		}
		cmd := exec.Command("git", "branch", branch, baseRef)
		cmd.Dir = wm.baseDir
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("creating branch %s from %s: %s: %w", branch, baseRef, strings.TrimSpace(string(out)), err)
		}
	}

	// Create the worktree (use -f to handle edge cases with stale registrations)
	cmd := exec.Command("git", "worktree", "add", "-f", wtDir, branch)
	cmd.Dir = wm.baseDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("creating worktree: %s: %w", strings.TrimSpace(string(out)), err)
	}

	wm.logf(issueNumber, "worktree", "created %s\n", wtDir)
	wm.writeGitExclude(wtDir, issueNumber)
	if adoptedHead != "" {
		wm.setReconciled(issueNumber, adoptedHead) // the local branch starts at the remote head
		wm.setStartHead(issueNumber, adoptedHead)
	}
	if branchPreexisted && !eo.noSync {
		// A stale local branch reused for a fresh worktree (#2295): the same sync, on a clean tree.
		rep, syncErr := wm.syncIssueBranch(wtDir, baseBranch, issueNumber)
		if eo.syncReport != nil {
			*eo.syncReport = rep
		}
		if syncErr != nil {
			return "", syncErr
		}
	}
	return wtDir, nil
}

// adoptRemoteIssueBranch reports whether the issue branch already exists on
// origin and, if so, makes sure the bare clone has it and returns the
// remote-tracking ref to start the local branch from. Called with wm.mu held,
// only when the local branch is missing.
//
// The branch can exist on origin without a local branch in several ways: a
// worktree that pushed work and was later cleaned up, a branch pushed by a
// person or another Fabrik instance, or a PR opened before this clone last
// fetched. Forking from base in those cases (the pre-fix behaviour) left the
// worktree without the branch's commits, and every later
// `push --force-with-lease` was rejected as stale, so the stage looped (0.0.83
// gate, TestLateCheckRunSuiteGate). The remote is always probed
// (remoteBranchExists) rather than trusting a possibly stale remote-tracking
// ref, and only that branch is fetched. Fails safe: any probe or fetch error
// returns false and the caller forks from base as before.
//
// Existence alone is not enough (#1917): a branch that has already landed must
// not be adopted, or a revalidate/reopen works on merged history. After the
// fetch (kept ahead of the decision so the tracking ref is current and a later
// --force-with-lease push passes its lease) two checks decline adoption:
//   - R1: the tip is an ancestor of baseRef (every commit is on base).
//   - R2: the tip equals the head SHA of a merged PR the caller supplied
//     (squash/rebase merges leave a tip that is not an ancestor).
//
// Polarity note: unlike the fetch-error path above (which forks from base),
// doubt in the R1/R2 checks means ADOPT — adoption is lossless, whereas forking
// on doubt reintroduces the stale-lease loop. Do not conflate the two.
func (wm *WorktreeManager) adoptRemoteIssueBranch(branch string, issueNumber int, baseRef, baseBranch string, eo ensureOpts) (string, bool) {
	remoteRef := "refs/remotes/origin/" + branch
	if !wm.remoteBranchExists(branch) {
		return "", false
	}
	cmd := exec.Command("git", "fetch", "origin", "--", "+refs/heads/"+branch+":"+remoteRef)
	cmd.Dir = wm.baseDir
	cmd.Env = nonInteractiveGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		wm.logf(issueNumber, "worktree", "warn: %s exists on origin but could not be fetched (%s) — forking from base\n", branch, strings.TrimSpace(string(out)))
		return "", false
	}
	if !wm.branchExists(remoteRef) {
		return "", false
	}

	if !wm.landedCheckDisabled.Load() {
		isAncestor := gitIsAncestor
		if wm.isAncestorFn != nil {
			isAncestor = wm.isAncestorFn
		}
		landed, err := isAncestor(wm.baseDir, remoteRef, baseRef)
		switch {
		case err != nil:
			// R5: doubt means adopt.
			wm.logf(issueNumber, "worktree", "warn: could not tell whether %s is already on %s (%v) — adopting it as before\n", branch, baseBranch, err)
		case landed:
			wm.logf(issueNumber, "worktree", "%s on origin is already contained in %s — not adopting it, forking from base\n", branch, baseBranch)
			return "", false
		}
		if eo.landedPRHeads != nil {
			if tip := wm.revParse(remoteRef); tip != "" {
				for _, head := range eo.landedPRHeads() {
					if head != "" && head == tip {
						wm.logf(issueNumber, "worktree", "%s on origin is the head (%s) of a merged PR — not adopting it, forking from base\n", branch, shortSHA(tip))
						return "", false
					}
				}
			}
		}
	}

	if eo.prBaseProbe != nil {
		if prBase, ok := eo.prBaseProbe(); ok && prBase != "" && prBase != baseBranch {
			wm.logf(issueNumber, "worktree", "warn: base mismatch — adopting %s whose open PR targets base %q but the item's resolved base is %q — the stage must rebase onto %q\n", branch, prBase, baseBranch, baseBranch)
		}
	}
	wm.logf(issueNumber, "worktree", "%s already exists on origin — starting the local branch from it\n", branch)
	return remoteRef, true
}

// revParse returns the commit SHA ref resolves to in the bare clone, or "".
func (wm *WorktreeManager) revParse(ref string) string {
	cmd := exec.Command("git", "rev-parse", "--verify", ref+"^{commit}")
	cmd.Dir = wm.baseDir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// CommitsAheadOfRef returns the literal number of commits on the issue
// worktree's HEAD that are not in origin/<baseBranch> (git rev-list --count).
// Unlike commitsAheadOfBase it does not discount spec-only commits: the #2089
// push guard refuses a push, so it must be conservative. Any git or parse error
// is returned, never folded into zero — callers treat an error as "unknown".
// Takes mu so the read cannot interleave with a rebase in EnsureWorktree.
func (wm *WorktreeManager) CommitsAheadOfRef(issueNumber int, baseBranch string) (int, error) {
	wm.mu.Lock()
	defer wm.mu.Unlock()
	cmd := exec.Command("git", "rev-list", "--count", "origin/"+baseBranch+"..HEAD")
	cmd.Dir = wm.worktreeDir(issueNumber)
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("counting commits ahead of origin/%s: %w", baseBranch, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parsing commit count %q: %w", strings.TrimSpace(string(out)), err)
	}
	return n, nil
}

// PushBranch pushes the issue's worktree branch to origin.
// Uses -u to set upstream tracking on the first push.
// Serialized with mu because git push -u writes upstream tracking to .git/config,
// which is not safe to update concurrently across workers.
// Errors are non-fatal (e.g., no commits yet) — the caller decides how to handle them.
func (wm *WorktreeManager) PushBranch(issueNumber int) error {
	wm.mu.Lock()
	defer wm.mu.Unlock()
	return wm.pushBareLocked(issueNumber)
}

// pushBareLocked is the pre-#2295 bare --force-with-lease push. Engine pushes use
// PushVerified (explicit lease on a verified head); this remains for the non-vacuity seam
// and direct callers. Called with wm.mu held.
func (wm *WorktreeManager) pushBareLocked(issueNumber int) error {
	wtDir := wm.worktreeDir(issueNumber)
	branch := wm.branchName(issueNumber)
	cmd := exec.Command("git", "push", "--force-with-lease", "-u", "origin", branch)
	cmd.Dir = wtDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("pushing branch %s: %s: %w", branch, strings.TrimSpace(string(out)), err)
	}
	wm.logf(issueNumber, "worktree", "pushed %s to origin\n", branch)
	return nil
}

// CleanupWorktree removes the worktree and optionally the branch for an issue.
// Serialized with mu because git worktree remove writes to .git/worktrees/ metadata
// and .git/config, which are not safe to update concurrently with EnsureWorktree or PushBranch.
func (wm *WorktreeManager) CleanupWorktree(issueNumber int, deleteBranch bool) error {
	wm.mu.Lock()
	defer wm.mu.Unlock()
	wtDir := wm.worktreeDir(issueNumber)

	// Reap any process still rooted in this worktree's cwd (e.g. a setsid'd dev
	// server that escaped the worker's process group) before the directory is
	// removed. Non-fatal by construction — proceeds regardless of outcome.
	reapWorktreeProcesses(wtDir, issueNumber, wm.logf)

	// Remove the worktree
	cmd := exec.Command("git", "worktree", "remove", "--force", wtDir)
	cmd.Dir = wm.baseDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("removing worktree: %s: %w", strings.TrimSpace(string(out)), err)
	}

	if deleteBranch {
		branch := wm.branchName(issueNumber)
		cmd := exec.Command("git", "branch", "-D", branch)
		cmd.Dir = wm.baseDir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("deleting branch %s: %s: %w", branch, strings.TrimSpace(string(out)), err)
		}
	}

	wm.setReconciled(issueNumber, "")
	wm.setStartHead(issueNumber, "")
	wm.logf(issueNumber, "worktree", "cleaned up\n")
	return nil
}

// WorktreeDir returns the path to the worktree for an issue (whether it exists or not).
func (wm *WorktreeManager) WorktreeDir(issueNumber int) string {
	return wm.worktreeDir(issueNumber)
}

// trainWorktreeDir returns the path to a merge-train worktree directory.
func (wm *WorktreeManager) trainWorktreeDir(name string) string {
	if wm.repoName != "" {
		return filepath.Join(wm.rootDir, wm.repoName, name)
	}
	return filepath.Join(wm.rootDir, name)
}

func (wm *WorktreeManager) trainBranchName(name string) string {
	return "fabrik/merge-train/" + name
}

// EnsureTrainWorktree creates a worktree for the trial branch, forking fresh from
// origin/<baseBranch>. Unlike EnsureWorktree it never reuses an existing worktree
// (trial branches are disposable) and never updates from main (the fork is always fresh).
func (wm *WorktreeManager) EnsureTrainWorktree(name, baseBranch string) (string, error) {
	// Fork from origin/<baseBranch>, falling back to a local ref when the remote
	// tracking branch is absent. branchExists is a read-only rev-parse, so it is
	// safe to resolve the ref before taking the worktree mutex.
	baseRef := "refs/remotes/origin/" + baseBranch
	if !wm.branchExists("origin/" + baseBranch) {
		baseRef = baseBranch
	}
	return wm.ensureTrainWorktreeFromRef(name, baseRef)
}

// EnsureTrainWorktreeAt creates a trial-branch worktree forked off a raw commit SHA
// rather than the moving origin/<baseBranch> tip. Merge-train bisection pins the base
// SHA once at batch start (ADR-059 D-b) and forks every trial off it, so a red combined
// Validate is attributable to member composition alone, not a base branch that advanced
// between trials.
func (wm *WorktreeManager) EnsureTrainWorktreeAt(name, baseSHA string) (string, error) {
	return wm.ensureTrainWorktreeFromRef(name, baseSHA)
}

// ensureTrainWorktreeFromRef is the shared body of EnsureTrainWorktree /
// EnsureTrainWorktreeAt: it removes any stale worktree/branch for name and creates a
// fresh disposable trial branch + worktree forked off baseRef (a branch ref or a raw SHA).
func (wm *WorktreeManager) ensureTrainWorktreeFromRef(name, baseRef string) (string, error) {
	wm.mu.Lock()
	defer wm.mu.Unlock()

	wtDir := wm.trainWorktreeDir(name)
	branch := wm.trainBranchName(name)

	// Remove any pre-existing worktree at this path (e.g. from a crashed previous run).
	if _, err := os.Stat(wtDir); err == nil {
		// A crashed prior trial's detached server (e.g. from a build/CI command)
		// may still be running with cwd rooted here. Reap it before reuse.
		reapWorktreeProcesses(wtDir, 0, wm.logf)
		rmCmd := exec.Command("git", "worktree", "remove", "--force", wtDir)
		rmCmd.Dir = wm.baseDir
		rmCmd.CombinedOutput() // best-effort
	}
	// Prune stale worktree metadata so a prior crash doesn't leave an
	// "already exists" tombstone that blocks the new worktree add.
	pruneCmd := exec.Command("git", "worktree", "prune")
	pruneCmd.Dir = wm.baseDir
	pruneCmd.Run() // best-effort

	// Ensure root directory exists.
	if err := os.MkdirAll(wm.rootDir, 0755); err != nil {
		return "", fmt.Errorf("creating worktree root: %w", err)
	}

	// Delete the branch if it already exists (stale from a prior crashed run).
	if wm.branchExists(branch) {
		delCmd := exec.Command("git", "branch", "-D", branch)
		delCmd.Dir = wm.baseDir
		delCmd.CombinedOutput() // best-effort
	}

	// Fork the trial branch off baseRef.
	cmd := exec.Command("git", "branch", branch, baseRef)
	cmd.Dir = wm.baseDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("creating trial branch %s from %s: %s: %w", branch, baseRef, string(out), err)
	}

	// Create the worktree.
	cmd = exec.Command("git", "worktree", "add", "-f", wtDir, branch)
	cmd.Dir = wm.baseDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("creating train worktree: %s: %w", string(out), err)
	}

	return wtDir, nil
}

// PushTrainBranch pushes the trial branch to origin.
func (wm *WorktreeManager) PushTrainBranch(name string) error {
	wm.mu.Lock()
	defer wm.mu.Unlock()
	wtDir := wm.trainWorktreeDir(name)
	branch := wm.trainBranchName(name)
	cmd := exec.Command("git", "push", "-u", "origin", branch)
	cmd.Dir = wtDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("pushing trial branch %s: %s: %w", branch, strings.TrimSpace(string(out)), err)
	}
	return nil
}

// isAlreadyGoneWorktreeError reports whether out (the combined output of a failed
// `git worktree remove` invocation) indicates the worktree path is already gone
// rather than a genuine removal failure (permissions, in use, etc).
func isAlreadyGoneWorktreeError(out []byte) bool {
	return strings.Contains(string(out), "is not a working tree")
}

// isAlreadyGoneRemoteBranchError reports whether out (the combined output of a failed
// `git push origin --delete` invocation) indicates the remote branch is already gone
// rather than a genuine deletion failure (auth, branch protection, etc).
func isAlreadyGoneRemoteBranchError(out []byte) bool {
	return strings.Contains(string(out), "remote ref does not exist")
}

// quietGitSSHEnv extends nonInteractiveGitEnv with an SSH LogLevel override that
// suppresses the informational "Warning: Permanently added '<host>' ... to the list
// of known hosts." notice. Scoped to callers that would otherwise surface this
// notice as spurious warning-adjacent log noise; StrictHostKeyChecking is
// unchanged, so host-key verification is not weakened.
func quietGitSSHEnv() []string {
	env := nonInteractiveGitEnv()
	for i, kv := range env {
		if strings.HasPrefix(kv, "GIT_SSH_COMMAND=") {
			env[i] = kv + " -o LogLevel=ERROR"
		}
	}
	return env
}

// CleanupTrainWorktree removes the trial branch worktree and optionally its local
// and remote branches. All operations are best-effort: failures are logged but do not
// stop remaining cleanup steps. An artifact that is already gone (the worktree path
// no longer a working tree, or the remote branch already deleted) is treated as a
// no-op success rather than a warning — only a genuine removal/deletion failure logs.
func (wm *WorktreeManager) CleanupTrainWorktree(name string, deleteBranch bool) error {
	wm.mu.Lock()
	defer wm.mu.Unlock()
	wtDir := wm.trainWorktreeDir(name)

	// Reap any process still rooted in this trial worktree's cwd before removal —
	// a build/CI command run during the trial may have started a detached server.
	reapWorktreeProcesses(wtDir, 0, wm.logf)

	// Best-effort local worktree removal — may already be gone.
	rmCmd := exec.Command("git", "worktree", "remove", "--force", wtDir)
	rmCmd.Dir = wm.baseDir
	if out, err := rmCmd.CombinedOutput(); err != nil && !isAlreadyGoneWorktreeError(out) {
		wm.logf(0, "merge-train", "warn: could not remove train worktree %s: %s\n", wtDir, strings.TrimSpace(string(out)))
	}

	if deleteBranch {
		branch := wm.trainBranchName(name)

		// Delete local tracking branch (best-effort).
		localDel := exec.Command("git", "branch", "-D", branch)
		localDel.Dir = wm.baseDir
		if out, err := localDel.CombinedOutput(); err != nil {
			wm.logf(0, "merge-train", "warn: could not delete local trial branch %s: %s\n", branch, strings.TrimSpace(string(out)))
		}

		// Push-delete the remote trial branch (best-effort). Uses quietGitSSHEnv
		// to suppress SSH known-hosts chatter from polluting the warn line below.
		remoteDel := exec.Command("git", "push", "origin", "--delete", branch)
		remoteDel.Dir = wm.baseDir
		remoteDel.Env = quietGitSSHEnv()
		if out, err := remoteDel.CombinedOutput(); err != nil && !isAlreadyGoneRemoteBranchError(out) {
			wm.logf(0, "merge-train", "warn: could not delete remote trial branch %s: %s\n", branch, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// trainBranchPrefix is the origin-branch namespace for merge-train trial branches.
const trainBranchPrefix = "fabrik/merge-train/"

// ListTrainBranchesOnOrigin returns the merge-train trial branch names that exist
// on origin (e.g. "fabrik/merge-train/merge-train-main-123"), via
// `git ls-remote --heads`. It is a read-only network probe used to reconstruct
// durable in-flight train state after a restart (ADR-059 D5, FR-1/FR-4). Returns
// an empty slice when no such branches exist.
func (wm *WorktreeManager) ListTrainBranchesOnOrigin() ([]string, error) {
	cmd := exec.Command("git", "ls-remote", "--heads", "origin", "refs/heads/"+trainBranchPrefix+"*")
	cmd.Dir = wm.baseDir
	cmd.Env = nonInteractiveGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ls-remote merge-train branches: %w", err)
	}
	var branches []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Each line: "<sha>\trefs/heads/<branch>".
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		branches = append(branches, strings.TrimPrefix(fields[1], "refs/heads/"))
	}
	return branches, nil
}

func (wm *WorktreeManager) worktreeDir(issueNumber int) string {
	if wm.repoName != "" {
		return filepath.Join(wm.rootDir, wm.repoName, fmt.Sprintf("issue-%d", issueNumber))
	}
	return filepath.Join(wm.rootDir, fmt.Sprintf("issue-%d", issueNumber))
}

func (wm *WorktreeManager) branchName(issueNumber int) string {
	return fmt.Sprintf("fabrik/issue-%d", issueNumber)
}

func (wm *WorktreeManager) branchExists(branch string) bool {
	cmd := exec.Command("git", "rev-parse", "--verify", branch)
	cmd.Dir = wm.baseDir
	out, err := cmd.CombinedOutput()
	_ = out
	return err == nil
}

// remoteBranchExists is a read-only network probe that reports whether branch
// exists as a head ref on origin, via `git ls-remote --heads`. Unlike
// branchExists (which only consults the local bare clone), this is
// authoritative against the remote — used when a local miss must be
// disambiguated from a genuinely absent branch. Fails safe (returns false) on
// any error, including an unreachable remote or a missing origin.
func (wm *WorktreeManager) remoteBranchExists(branch string) bool {
	// The "--" separator prevents a label value beginning with "-" (e.g.
	// "base:--upload-pack=/some/script") from being parsed as a git option
	// instead of a literal ref pattern — see resolveBaseLabelBranch for why
	// this matters for the branch's own untrusted origin.
	cmd := exec.Command("git", "ls-remote", "--heads", "origin", "--", branch)
	cmd.Dir = wm.baseDir
	cmd.Env = nonInteractiveGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

// resolveBaseLabelBranch resolves a base:<branch> label candidate, falling
// back from the local bare clone to an authoritative remote check when the
// local clone is stale. It first checks branchExists("origin/"+candidate); on
// a miss, it probes the remote directly via remoteBranchExists and, if the
// branch is confirmed there, fetches it into the local clone so subsequent
// worktree operations (EnsureWorktree, updateWorktreeFromMain, rebase) can
// resolve it. Returns true only if the branch is confirmed to exist locally
// by the end of the call (i.e. the local clone can back it); false otherwise,
// including when ls-remote or fetch themselves error (fail-safe fallback).
//
// candidate is user-controlled (a base:<branch> label value) and is passed to
// git subprocesses with a "--" separator ahead of it — without one, a value
// like "--upload-pack=/path/to/script" is parsed as a git option rather than a
// literal ref name, which can execute an arbitrary local program.
func (wm *WorktreeManager) resolveBaseLabelBranch(candidate string, issueNumber int) bool {
	wm.mu.Lock()
	defer wm.mu.Unlock()

	ref := "origin/" + candidate
	if wm.branchExists(ref) {
		return true
	}

	if !wm.remoteBranchExists(candidate) {
		return false
	}

	cmd := exec.Command("git", "fetch", "origin", "--", candidate)
	cmd.Dir = wm.baseDir
	cmd.Env = nonInteractiveGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		wm.logf(issueNumber, "base", "warn: could not fetch base label branch %q: %s\n", candidate, strings.TrimSpace(string(out)))
		return false
	}

	return wm.branchExists(ref)
}

// FetchOrigin runs `git fetch origin` against the shared bare clone (wm.baseDir),
// serialized under wm.mu exactly like every other mutation of that directory
// (resolveBaseLabelBranch above, EnsureWorktree, PushBranch,
// ensureTrainWorktreeFromRef, PushTrainBranch, CleanupWorktree/CleanupTrainWorktree)
// — a bare-clone fetch writes shared refs (FETCH_HEAD, refs/remotes/origin/*) exactly
// as those other operations write shared worktree/branch/config state, and is not
// safe to run unguarded. Before #1648 this needed no lock: at most one merge-train
// worker could ever be live per repo. Since #1648, worktreesFor(repoKey) returns the
// SAME *WorktreeManager for every base partition of a repo, so two sibling-base
// workers now share this directory and can call this concurrently with each other
// and with any other wm.mu-guarded operation — found in review, #1648 (three call
// sites in merge_train.go previously ran this fetch unguarded). Best-effort: returns
// the command's combined output and error for the caller to log; callers already
// treat a fetch failure as non-fatal (a stale local ref falls back to gitRevParse's
// own local-ref path).
func (wm *WorktreeManager) FetchOrigin() (string, error) {
	wm.mu.Lock()
	defer wm.mu.Unlock()
	cmd := exec.Command("git", "fetch", "origin")
	cmd.Dir = wm.baseDir
	cmd.Env = nonInteractiveGitEnv()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// updateWorktreeFromMain fetches latest origin and rebases the worktree branch
// onto origin/main. This ensures stages start from an up-to-date base without
// creating noise merge commits that confuse Claude on retries.
// Errors are non-fatal — the worktree is still usable, just potentially behind.
func (wm *WorktreeManager) updateWorktreeFromMain(wtDir, baseBranch string, issueNumber int) {
	// Check for uncommitted changes — skip update if dirty.
	// Engine-managed files (.fabrik-context/, .fabrik/issue.md) are always
	// present but should never block a rebase. Other untracked files (e.g. new
	// source files from an interrupted Claude session) DO block the rebase
	// to avoid losing work-in-progress.
	if dirty, err := isWorkingTreeDirty(wtDir); err == nil && dirty {
		wm.logf(issueNumber, "worktree", "has uncommitted changes, skipping update from main\n")
		return
	}

	// Fetch latest from origin.
	cmd := exec.Command("git", "fetch", "origin", baseBranch)
	cmd.Dir = wtDir
	cmd.Env = nonInteractiveGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		wm.logf(issueNumber, "worktree", "warn: could not fetch origin: %s\n", strings.TrimSpace(string(out)))
		return
	}

	// Remove .fabrik-context/ from disk and the git index before rebasing.
	// Context files committed in a prior session cause conflicts when rebasing,
	// because the engine will write fresh versions after the rebase.
	// os.RemoveAll is a no-op when the directory does not exist (R4 idempotence).
	_ = os.RemoveAll(filepath.Join(wtDir, ".fabrik-context"))
	// git rm --cached exits non-zero when the directory is not tracked — this
	// is the normal case and is silently ignored. If files were tracked, the
	// staged deletion is committed immediately so the index is clean for rebase.
	rmCmd := exec.Command("git", "rm", "-rf", "--cached", ".fabrik-context/")
	rmCmd.Dir = wtDir
	if _, rmErr := rmCmd.CombinedOutput(); rmErr == nil {
		// Something was tracked and removed — commit it to keep the index clean.
		commitCmd := exec.Command("git", "commit", "-m", "chore: remove stale .fabrik-context files")
		commitCmd.Dir = wtDir
		_, _ = commitCmd.CombinedOutput()
	}

	// Rebase onto origin/main to keep a linear history and avoid merge commits
	// that introduce unrelated changes into the worktree.
	cmd = exec.Command("git", "rebase", "origin/"+baseBranch)
	cmd.Dir = wtDir
	if out, err := cmd.CombinedOutput(); err != nil {
		outStr := strings.TrimSpace(string(out))
		if strings.Contains(outStr, "CONFLICT") || strings.Contains(outStr, "could not apply") {
			// Abort the rebase and leave the branch as-is — Claude will work
			// from the current state and can be rebased in a later stage.
			abortCmd := exec.Command("git", "rebase", "--abort")
			abortCmd.Dir = wtDir
			_ = abortCmd.Run()
			wm.logf(issueNumber, "worktree", "rebase conflicts with origin/%s — staying on current base\n", baseBranch)
		} else {
			// Unknown error — abort to leave worktree in a clean state
			abortCmd := exec.Command("git", "rebase", "--abort")
			abortCmd.Dir = wtDir
			_ = abortCmd.Run()
			wm.logf(issueNumber, "worktree", "warn: could not rebase onto origin/%s: %s\n", baseBranch, outStr)
		}
		return
	}

	wm.logf(issueNumber, "worktree", "rebased onto origin/%s\n", baseBranch)
}

// writeGitExclude writes `.fabrik/` to the per-worktree git exclude file so
// context files never get accidentally staged or committed. This is idempotent —
// safe to call on every EnsureWorktree invocation.
//
// In a linked worktree, `.git` is a file pointing to the per-worktree git dir
// (e.g. <main>/.git/worktrees/issue-N/). `git rev-parse --git-dir` returns
// that absolute path, so we append `info/exclude` to it.
func (wm *WorktreeManager) writeGitExclude(wtDir string, issueNumber int) {
	cmd := exec.Command("git", "rev-parse", "--git-dir")
	cmd.Dir = wtDir
	out, err := cmd.Output()
	if err != nil {
		wm.logf(issueNumber, "warn", "could not determine git-dir for exclude setup: %v\n", err)
		return
	}
	gitDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(wtDir, gitDir)
	}
	infoDir := filepath.Join(gitDir, "info")
	if err := os.MkdirAll(infoDir, 0755); err != nil {
		wm.logf(issueNumber, "warn", "could not create git info dir: %v\n", err)
		return
	}
	excludePath := filepath.Join(infoDir, "exclude")
	existing, _ := os.ReadFile(excludePath)
	var missing strings.Builder
	for _, entry := range gitExcludeEntries {
		if !strings.Contains(string(existing), entry) {
			missing.WriteString(entry + "\n")
		}
	}
	if missing.Len() == 0 {
		return // already present
	}
	f, err := os.OpenFile(excludePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		wm.logf(issueNumber, "warn", "could not open git exclude file: %v\n", err)
		return
	}
	defer f.Close()
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		if _, err := f.WriteString("\n"); err != nil {
			wm.logf(issueNumber, "warn", "could not write git exclude entry: %v\n", err)
			return
		}
	}
	if _, err := f.WriteString(missing.String()); err != nil {
		wm.logf(issueNumber, "warn", "could not write git exclude entry: %v\n", err)
	}
}

// gitExcludeEntries are the paths kept out of `git status` in every issue worktree: the
// engine's context files and the workers' scratch directory (#2615, ADR 2615). Defence in
// depth beside the busy check's own exemption (fabrikScratchPaths), which still applies
// when the exclude could not be written or the worktree was made by hand.
var gitExcludeEntries = []string{".fabrik-context/", ".fabrik/scratch/"}

// migrateWorktrees scans worktreeRoot for old-style issue-N/ directories and moves
// each one to the per-repo layout <repoName>/issue-N/ using git worktree move.
// This is called once at startup before any workers dispatch.
// logfn is optional; pass nil to suppress output.
func migrateWorktrees(worktreeRoot string, logfn func(string)) {
	entries, err := os.ReadDir(worktreeRoot)
	if err != nil {
		return // no worktrees directory yet, nothing to migrate
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		// Old-style entries match issue-N pattern; new-style are just repo names.
		if len(name) < 7 || name[:6] != "issue-" {
			continue
		}
		oldPath := filepath.Join(worktreeRoot, name)

		// Read the git remote to determine which repo this worktree belongs to.
		cmd := exec.Command("git", "remote", "get-url", "origin")
		cmd.Dir = oldPath
		out, err := cmd.Output()
		if err != nil {
			if logfn != nil {
				logfn(fmt.Sprintf("warn: cannot read remote for worktree %s — leaving in place\n", oldPath))
			}
			continue
		}
		remoteURL := strings.TrimSpace(string(out))
		// Use "owner-repo" as the directory segment (matches registerWorktrees).
		dirName := ownerRepoDirFromURL(remoteURL)
		if dirName == "" {
			if logfn != nil {
				logfn(fmt.Sprintf("warn: cannot parse repo from remote URL %q for %s — leaving in place\n", remoteURL, oldPath))
			}
			continue
		}

		// Compute new path: worktreeRoot/<owner-repo>/issue-N/
		newDir := filepath.Join(worktreeRoot, dirName)
		newPath := filepath.Join(newDir, name)

		if _, err := os.Stat(newPath); err == nil {
			if logfn != nil {
				logfn(fmt.Sprintf("warn: migration target %s already exists — skipping %s\n", newPath, oldPath))
			}
			continue
		}

		if err := os.MkdirAll(newDir, 0755); err != nil {
			if logfn != nil {
				logfn(fmt.Sprintf("warn: cannot create dir %s: %v\n", newDir, err))
			}
			continue
		}

		// git worktree move requires git ≥ 2.17. If it fails, log and leave in place.
		// We run git worktree move from the worktree itself (it finds the main repo).
		moveCmd := exec.Command("git", "worktree", "move", oldPath, newPath)
		moveCmd.Dir = oldPath
		if out, err := moveCmd.CombinedOutput(); err != nil {
			if logfn != nil {
				logfn(fmt.Sprintf("warn: git worktree move %s → %s failed: %s\n",
					oldPath, newPath, strings.TrimSpace(string(out))))
			}
			continue
		}
		if logfn != nil {
			logfn(fmt.Sprintf("migrated %s → %s\n", oldPath, newPath))
		}
	}
}

// repoNameFromURL parses a git remote URL and returns just the repository name.
// Handles both HTTPS (https://github.com/owner/repo.git) and
// SSH (git@github.com:owner/repo.git) formats.
func repoNameFromURL(remoteURL string) string {
	// Strip trailing .git
	u := strings.TrimSuffix(remoteURL, ".git")
	// Find the last '/' or ':'
	lastSlash := strings.LastIndex(u, "/")
	lastColon := strings.LastIndex(u, ":")
	idx := lastSlash
	if lastColon > idx {
		idx = lastColon
	}
	if idx < 0 || idx+1 >= len(u) {
		return ""
	}
	return u[idx+1:]
}

// ownerRepoDirFromURL parses a git remote URL and returns "owner-repo" for use
// as a worktree directory segment. This matches the format used by registerWorktrees
// to prevent cross-owner collisions when two orgs have repos with the same name.
// Returns "" if the URL cannot be parsed to an owner/repo pair.
func ownerRepoDirFromURL(remoteURL string) string {
	// Strip trailing .git
	u := strings.TrimSuffix(remoteURL, ".git")
	// Normalize SSH format git@github.com:owner/repo → owner/repo
	if colonIdx := strings.LastIndex(u, ":"); colonIdx >= 0 {
		if slashIdx := strings.Index(u, "/"); slashIdx < 0 || slashIdx > colonIdx {
			u = u[colonIdx+1:]
		}
	}
	// Now u should be something like "https://github.com/owner/repo" or "owner/repo"
	parts := strings.Split(u, "/")
	if len(parts) < 2 {
		return ""
	}
	owner := parts[len(parts)-2]
	repo := parts[len(parts)-1]
	if owner == "" || repo == "" {
		return ""
	}
	return owner + "-" + repo
}

// Prune removes stale worktree registrations from git.
// Should be called once per poll cycle, before workers spawn — never during concurrent work.
func (wm *WorktreeManager) Prune() {
	cmd := exec.Command("git", "worktree", "prune")
	cmd.Dir = wm.baseDir
	_ = cmd.Run()
}

// DefaultBaseBranch returns the default branch of the repo.
// It uses a three-step fallback ladder to determine the actual remote default
// branch without relying on hard-coded names like "main" or "master":
//  1. git symbolic-ref refs/remotes/origin/HEAD — kept fresh by ensureBareClone
//     running `git remote set-head origin --auto` on every entry, so this
//     reflects the remote's current default branch.
//  2. git ls-remote --symref origin HEAD — authoritative network round-trip,
//     used when refs/remotes/origin/HEAD is missing (e.g. set-head failed at
//     clone time due to a transient network error).
//  3. git symbolic-ref HEAD — the bare clone's own HEAD, frozen at clone time.
//     Last-resort fallback when both local origin/HEAD and the network lookup
//     are unavailable; may be STALE if the remote default branch changed
//     after the initial clone.
//
// Step 2 is ordered before step 3 intentionally: the bare clone's local HEAD
// is never refreshed after clone time, so trusting it over the authoritative
// remote lookup caused PRs to target stale defaults (e.g. targeting `main`
// after a repo's default branch was changed to `develop`).
//
// Returns an error if the default branch cannot be determined.
func (wm *WorktreeManager) DefaultBaseBranch() (string, error) {
	// Step 1: Try refs/remotes/origin/HEAD (kept fresh by ensureBareClone).
	cmd := exec.Command("git", "symbolic-ref", "refs/remotes/origin/HEAD")
	cmd.Dir = wm.baseDir
	if out, err := cmd.Output(); err == nil {
		ref := strings.TrimSpace(string(out))
		parts := strings.Split(ref, "/")
		if len(parts) > 0 && parts[len(parts)-1] != "" {
			return parts[len(parts)-1], nil
		}
	}

	// Step 2: Network round-trip via git ls-remote — authoritative.
	cmd = exec.Command("git", "ls-remote", "--symref", "origin", "HEAD")
	cmd.Dir = wm.baseDir
	if out, err := cmd.Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			// Expected format: "ref: refs/heads/<branch>\tHEAD"
			if strings.HasPrefix(line, "ref: refs/heads/") {
				rest := strings.TrimPrefix(line, "ref: refs/heads/")
				fields := strings.Fields(rest)
				if len(fields) > 0 && fields[0] != "" {
					return fields[0], nil
				}
			}
		}
	}

	// Step 3: Last-resort — the bare clone's own HEAD, frozen at clone time.
	// This may be STALE if the remote default changed after the clone, but
	// it's the only thing we have when both the local origin/HEAD and the
	// network are unavailable.
	cmd = exec.Command("git", "symbolic-ref", "HEAD")
	cmd.Dir = wm.baseDir
	if out, err := cmd.Output(); err == nil {
		ref := strings.TrimSpace(string(out))
		parts := strings.Split(ref, "/")
		if len(parts) > 0 && parts[len(parts)-1] != "" {
			return parts[len(parts)-1], nil
		}
	}

	return "", fmt.Errorf("cannot determine default branch: git symbolic-ref and git ls-remote --symref both failed for %s", wm.baseDir)
}
