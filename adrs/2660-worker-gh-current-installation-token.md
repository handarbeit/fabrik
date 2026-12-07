# ADR 2660: Worker `gh` authenticates with the current installation token

Status: accepted. Supersedes the "residual, accepted limitation" in ADR 1713 §6 and the
"`gh` keeps that gap" statement in ADR 1846. Mentioned for context: community report #2659.

## Context

Under GitHub App auth a worker's `gh` got its token once, at spawn (`GH_TOKEN`/`GITHUB_TOKEN`
from `claudeGHTokenOverrideFn`). A running child's environment cannot be updated. The refresh
loop renews about 5 minutes before expiry (`tokenRefreshMargin`), so a worker spawned just
before a refresh inherits a token with as little as that left, and the failure is not limited
to stages over an hour long. `gh` then fails with `HTTP 401: Bad credentials` and the worker
silently skips review-thread resolution, PR-description updates and merge-state reads. ADR 1713
accepted this; the report shows the consequences are not acceptable. Worker `git` was already
fine: the ADR 1846 credential helper reads `.fabrik/state/github-app-git-token`, which
`runAppGitTokenWriter` rewrites on every rotation.

## Decisions

1. **A `gh` shim first on the worker's `PATH`.** `Run()` writes `.fabrik/state/gh-shim/gh`, a
   POSIX `sh` script (0755 in a 0700 directory, atomic and idempotent). It embeds two
   single-quoted paths and no secret: the token file and the absolute path of the real `gh`.
   At every start it reads the token file, exports `GH_TOKEN`/`GITHUB_TOKEN` from it, and
   `exec`s the real `gh` with `"$@"`. `buildClaudeEnv` emits `PATH=<shimdir>:<inherited PATH>`
   only when `claudeGHShimDir` is set. The inherited `PATH` is read from `baseEnv`, so the
   daemon's own environment is never modified and re-execs cannot stack entries. Bash command
   sessions, hooks and sub-agents inherit the worker's `PATH`, so no extra plumbing is needed.
   A live probe (a real `claude -p` with a prepended `PATH` entry) confirmed that
   `command -v gh` resolves to the shim from the Bash tool; hooks run in the same inherited
   environment.
2. **The real `gh` is resolved once** by `resolveRealGH`, against the daemon's own unmodified
   `PATH` with the shim directory (and anything resolving into it) skipped, and baked into the
   script by absolute path, so the shim can never find itself and loop. If no `gh` is found,
   one log line is written, no shim is installed and `PATH` is untouched.
3. **Fail closed and loud (R2).** If the token file is missing, not a regular file (a FIFO would
   hang a read), unreadable or empty, the shim keeps the inherited environment value, writes
   exactly one stderr line naming the file and the problem, and still runs `gh`. It never prints
   a token and never traces (`set -x`).
4. **The token file is maintained under every App-auth git transport (FR-005).**
   `setUpAppGitCredential` now writes the file and starts the writer whenever there is App auth
   and a host client; only the `GIT_CONFIG_*` credential-helper injection stays HTTPS-only.
   Under SSH git an empty initial token or a failed write is a warning (no shim, workers keep the
   spawn-time token), not a startup failure; under HTTPS it stays an error. The file is a 0600
   copy of a token the daemon already holds and workers already receive in `GH_TOKEN`, so
   exposure is not widened. It is still not removed at shutdown (ADR 1846); PAT mode removes a
   leftover at startup.
5. **Spawn-time freshness (R4).** `(*githubauth.Reconciler).EnsureFresh(minRemaining)` is new
   and additive (Pruefer also imports the package). A per-`Auth` mutex serialises every mint,
   the loop's included, and the expiry is re-checked after taking it, so concurrent spawns near
   expiry produce one mint. The loop skips its own mint when a forced refresh already renewed the
   token while it slept. `Engine.workerGHToken` (installed as `claudeGHTokenOverrideFn` by
   `New()` in App mode) calls it once with a fixed 10-minute threshold (a named constant, not a
   setting), logs a failure by error text only and carries on with the current token, and
   rewrites the token file synchronously after a refresh so file and environment agree.
6. **PAT mode is unchanged (R3).** No shim, no `PATH` entry, no new variable; `claudeGHShimDir`
   is cleared whenever it is not installed.
7. **No new `FABRIK_*` variable.** The paths are baked into the script, so `internal/workerenv`
   needs no new classification.
8. **No 401 detector.** The optional worker-output detector for `gh` 401s is not included. Doing
   it safely needs structural `tool_result` matching so model text quoting the string cannot
   trigger it, which is not trivial, and the spec made it optional.

## Consequences

- A `gh` started at any time after a rotation authenticates with the rotated token.
- **Bypass, accepted and documented:** a command that runs `gh` by absolute path, resets `PATH`
  or uses `env -i` keeps the spawn-time token. Anything reading `GH_TOKEN` directly (not through
  `gh`) gets only the spawn-time value, which R4 bounds to at least ~10 minutes of life.
- In the fallback case a worker sees one stderr line per `gh` call, with stable wording naming
  the shim.
- The token file lags the live token by at most the writer interval (30 s), well inside the
  5-minute refresh margin.
- **No `tests/sim` twin.** The sim injects a `ClaudeInvoker` and never builds the real worker
  environment, as with #2470. Coverage is in `engine/app_gh_shim_test.go` (real `sh` shim, a fake
  `gh`, rotation with a non-vacuity run, every fallback, pass-through, PAT identity, R4, leak
  checks) and `internal/githubauth/tokenauth_test.go`.
- Seams: `Engine.shimDisabledForTest` (SC-006) and `Engine.ghTokenFreshen`.
