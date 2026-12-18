---
layout: default
title: Automated Claude Code SDLC Orchestration
description: >-
  Fabrik watches your GitHub Project board and drives Claude Code through a
  configurable SDLC pipeline. File an issue, drag it across the board, let the
  factory run.
---

<!-- ============================================================ -->
<!-- HERO -->
<!-- ============================================================ -->
<section class="hero">
  <div class="container">
    <div class="hero-eyebrow">🏭 Open Source · Apache-2.0</div>
    <h1>Claude Code,<br>on your <span class="accent">GitHub board</span></h1>
    <p class="hero-tagline">
      Fabrik watches your GitHub Project board and drives Claude Code through an
      SDLC pipeline — Specify → Research → Plan → Implement → Review → Validate.
      You file an issue and move it across the board; Fabrik runs each stage and
      posts the results back as comments and PRs. Stay in the loop, or let it run.
    </p>

    <div class="hero-video">
      <video
        src="{{ '/assets/videos/fabrik-demo.mp4' | relative_url }}"
        controls
        muted
        autoplay
        playsinline
        preload="auto"
        style="width:100%; max-width:900px; border-radius:12px; display:block; margin:2rem auto; box-shadow:0 12px 40px rgba(0,0,0,0.4);">
        Your browser does not support the video tag.
      </video>
    </div>

    <div class="hero-actions">
      <a href="https://github.com/handarbeit/fabrik" class="btn btn-primary" target="_blank" rel="noopener">
        ★ View on GitHub
      </a>
      <a href="#quickstart" class="btn btn-secondary">
        Get Started →
      </a>
    </div>

    <p style="margin-top: 24px; font-size: 0.95rem; color: var(--color-text-muted, #8b949e); max-width: 640px; margin-left: auto; margin-right: auto;">
      Or — just want Claude to know about your Fabrik board? Install the
      <a href="{{ '/USER_GUIDE' | relative_url }}#install-the-fabrik-pm-plugin">companion Claude Code plugin</a>
      (it talks to your running <code>fabrik</code> daemon, so the binary must be on your <code>PATH</code>) and start asking "what's on the board?", "why is #42 stuck?" right in your interactive session.
    </p>

    <p style="margin-top: 12px; font-size: 0.95rem; color: var(--color-text-muted, #8b949e); max-width: 640px; margin-left: auto; margin-right: auto;">
      New in v0.0.95: <a href="{{ '/USER_GUIDE' | relative_url }}#where-the-github-request-budget-goes-api_usage">a smaller GitHub API bill</a> (per-endpoint request accounting, fewer self-caused wakes, cheaper label-time reads and a quieter archive scan), label times that stay correct when GitHub returns a <a href="{{ '/USER_GUIDE' | relative_url }}#truncated-event-histories-under-github-app-auth">truncated event history</a> under App auth, a <a href="{{ '/USER_GUIDE' | relative_url }}#claude-authentication-hold">Claude authentication hold</a> instead of hours of retries, and <a href="{{ '/USER_GUIDE' | relative_url }}#pending-reviewer-gate">sturdier review gating</a> (long threads, older-head findings, expected-reviewer threads). (v0.0.94 added <a href="{{ '/USER_GUIDE' | relative_url }}#merge-train--queued">a steadier merge train</a> (the singleton catch-up ignores Fabrik's own scratch files, a stuck deferral is bounded, and a fail-fast-cancelled check with a failed step counts as red), <code>fabrik:rebase-needed</code> cleared while CI is pending on a conflict-free head, <a href="{{ '/USER_GUIDE' | relative_url }}#done-stage-and-archiving">closed items at Done</a> that get their completion labels filled, live worker turns counted as progress, <a href="{{ '/USER_GUIDE' | relative_url }}#repairing-an-existing-board">a safer <code>repair-board</code> on GHES</a>, and a Pruefer review clone that never puts its token in the URL; v0.0.93 added <a href="{{ '/USER_GUIDE' | relative_url }}#the-fabrikreview-commit-status">a <code>fabrik/review</code> commit status</a> your CI can wait on, a 30-minute safety-net re-check while webhook delivery is healthy, and a <a href="{{ '/USER_GUIDE' | relative_url }}#workspace-root-workspace_root">configurable workspace root</a>. v0.0.92 removed Hookdeck in favour of relay-free webhooks (<code>event_source: tailscale</code> or <code>direct</code>, both on GitHub App auth); see
      <a href="{{ '/USER_GUIDE' | relative_url }}#migrating-from-hookdeck">Migrating from Hookdeck</a>. It also let Pruefer receive webhooks the same way and made lock and label state hold up better. v0.0.91 added
      <a href="{{ '/USER_GUIDE' | relative_url }}#pending-reviewer-gate">review gates that read the reviewer, not the clock</a>.)
    </p>

    <div class="hero-diagram">
      <div class="diagram-line">
        <span class="dl-icon">📋</span>
        <span class="dl-label">GitHub Project Board</span>
        <span class="dl-desc">source of truth</span>
      </div>
      <div class="diagram-arrow">↓ GraphQL poll</div>
      <div class="diagram-line">
        <span class="dl-icon">🏭</span>
        <span class="dl-label">Fabrik</span>
        <span class="dl-desc">Go CLI, runs locally</span>
      </div>
      <div class="diagram-arrow">↓ stage config match</div>
      <div class="diagram-line">
        <span class="dl-icon">🤖</span>
        <span class="dl-label">Claude Code</span>
        <span class="dl-desc">invoked per stage, isolated worktree</span>
      </div>
      <div class="diagram-arrow">↓ output</div>
      <div class="diagram-line">
        <span class="dl-icon">💬</span>
        <span class="dl-label">GitHub Comments + Labels + PRs</span>
        <span class="dl-desc">durable state</span>
      </div>
    </div>
  </div>
</section>

<!-- ============================================================ -->
<!-- QUICKSTART -->
<!-- ============================================================ -->
<section class="quickstart" id="quickstart">
  <div class="container">
    <p class="section-label">Quickstart</p>
    <h2 class="section-title">From zero to pipeline in minutes</h2>
    <p class="section-subtitle">
      Fabrik runs as a local CLI. You need Go 1.27.3+, Claude Code, and a GitHub token.
    </p>

    <div class="quickstart-steps">
      <div>
        <div class="step">
          <div class="step-num">1</div>
          <div class="step-content">
            <div class="step-title">Prerequisites</div>
            <div class="step-desc">Go 1.27.3+, Claude Code CLI, and a GitHub token with <code>repo</code> and <code>project</code> scopes.</div>
          </div>
        </div>
        <div class="step">
          <div class="step-num">2</div>
          <div class="step-content">
            <div class="step-title">Install &amp; initialize</div>
            <div class="step-desc">One <code>go install</code> command. Then run <code>fabrik init</code> to scaffold stage configs into your project.</div>
          </div>
        </div>
        <div class="step">
          <div class="step-num">3</div>
          <div class="step-content">
            <div class="step-title">Configure &amp; run</div>
            <div class="step-desc">Edit <code>.fabrik/config.yaml</code> with your project settings, add your token to <code>.env</code>, and run <code>./fabrik</code>.</div>
          </div>
        </div>
        <div class="step">
          <div class="step-num">4</div>
          <div class="step-content">
            <div class="step-title">File an issue, drag a card</div>
            <div class="step-desc">Add an issue to your GitHub Project board. Drag it to the first stage column. Watch the factory run.</div>
          </div>
        </div>
      </div>

      <div class="code-block">
        <div class="code-header">
          <div class="dots">
            <span class="dot red"></span>
            <span class="dot yellow"></span>
            <span class="dot green"></span>
          </div>
          <span>terminal</span>
        </div>
        <pre>
<span style="color:#56d364"># 1. Install</span>
go install github.com/handarbeit/fabrik@latest

<span style="color:#56d364"># 2. Initialize your project (pass your GitHub Project URL to skip manual config)</span>
fabrik init --user you https://github.com/orgs/your-org/projects/5
<span style="color:#8b949e"># Creates .fabrik/stages/, .fabrik/config.yaml</span>

<span style="color:#56d364"># 3. Add your GitHub token</span>
echo 'FABRIK_TOKEN=ghp_...' >> .env
echo '.env' >> .gitignore

<span style="color:#56d364"># 4. Run</span>
fabrik

<span style="color:#56d364"># Optional: yolo mode (auto-advance all stages)</span>
fabrik --yolo

<span style="color:#56d364"># Optional: self-upgrade from GitHub Releases at startup and when idle</span>
fabrik --auto-upgrade</pre>
      </div>
    </div>
  </div>
</section>

<!-- ============================================================ -->
<!-- HOW IT WORKS + DEMO VIDEOS -->
<!-- ============================================================ -->
<section class="how-it-works" id="how-it-works">
  <div class="container">
    <p class="section-label">How It Works</p>
    <h2 class="section-title">Issues in. Code out.</h2>
    <p class="section-subtitle">
      Each issue moves through board columns that map to pipeline stages.
      Fabrik polls the board, matches the issue's column to a stage config,
      spins up an isolated git worktree, and invokes Claude Code with the
      stage's prompt. Curious why it's built this way?
      Read <a href="{{ '/core-idea' | relative_url }}">the core idea →</a>
    </p>

    <div class="pipeline">
      <a class="pipeline-stage" href="#specify" aria-label="Specify stage — read more">
        <div class="stage-num">01</div>
        <div class="stage-name">Specify</div>
        <div class="stage-desc">Refines rough issues into clear specs via Q&amp;A</div>
        <span class="stage-more">Details ↓</span>
      </a>
      <a class="pipeline-stage" href="#research" aria-label="Research stage — read more">
        <div class="stage-num">02</div>
        <div class="stage-name">Research</div>
        <div class="stage-desc">Explores codebase, identifies scope</div>
        <span class="stage-more">Details ↓</span>
      </a>
      <a class="pipeline-stage" href="#plan" aria-label="Plan stage — read more">
        <div class="stage-num">03</div>
        <div class="stage-name">Plan</div>
        <div class="stage-desc">Designs approach, breaks into tasks</div>
        <span class="stage-more">Details ↓</span>
      </a>
      <a class="pipeline-stage stage-active" href="#implement" aria-label="Implement stage — read more">
        <div class="stage-num">04</div>
        <div class="stage-name">Implement</div>
        <div class="stage-desc">Writes code, tests, and commits to branch</div>
        <span class="stage-more">Details ↓</span>
      </a>
      <a class="pipeline-stage" href="#review" aria-label="Review stage — read more">
        <div class="stage-num">05</div>
        <div class="stage-name">Review</div>
        <div class="stage-desc">Rebases, reviews, and fixes the PR</div>
        <span class="stage-more">Details ↓</span>
      </a>
      <a class="pipeline-stage" href="#validate" aria-label="Validate stage — read more">
        <div class="stage-num">06</div>
        <div class="stage-name">Validate</div>
        <div class="stage-desc">Runs tests, verifies requirements</div>
        <span class="stage-more">Details ↓</span>
      </a>
    </div>

    <div class="demo-videos">
      <div class="video-container">
        <img src="{{ '/assets/images/fabrik-tui.png' | relative_url }}" alt="Fabrik TUI showing active pipeline jobs" style="width:100%; border-radius:8px;">
        <div class="video-caption">
          <div class="caption-title">The Fabrik TUI Control Panel</div>
          <div class="caption-desc">Active jobs, history, cost tracking — live in your terminal</div>
        </div>
      </div>
      <div class="video-container">
        <img src="{{ '/assets/images/fabrik-board.png' | relative_url }}" alt="GitHub Project Board with Fabrik pipeline stages" style="width:100%; border-radius:8px;">
        <div class="video-caption">
          <div class="caption-title">GitHub Project Board in Action</div>
          <div class="caption-desc">Drag issues across columns to control the pipeline; comment to steer Claude</div>
        </div>
      </div>
    </div>
  </div>
</section>

<!-- ============================================================ -->
<!-- PIPELINE STAGE DETAILS -->
<!-- ============================================================ -->
<section class="stage-details" id="pipeline-detail">
  <div class="container">
    <p class="section-label">The Pipeline, Stage by Stage</p>
    <h2 class="section-title">What happens in each column</h2>
    <p class="section-subtitle">
      Every stage is a Claude Code invocation with its own prompt, tools, and
      rules — driven by the issue's position on the board. Here's what each one
      does, what it produces, and how the engine moves work forward.
    </p>

    <div class="stage-detail" id="specify">
      <div class="stage-detail-head">
        <span class="stage-detail-num">01</span>
        <h3 class="stage-detail-title">Specify</h3>
        <span class="stage-detail-badge">read-only</span>
      </div>
      <p class="stage-detail-lead">Turns a rough idea into a crisp, buildable spec.</p>
      <p>
        Specify reads the raw issue and works it into a clear specification, asking
        clarifying questions when the request is ambiguous. It runs read-only — the
        worktree is stashed clean and no code is written — and the engine commits the
        finished spec to <code>specs/&lt;issue&gt;-&lt;slug&gt;/spec.md</code> so it
        shows up in the PR beside the code.
      </p>
      <ul class="stage-detail-facts">
        <li>The only stage that rewrites the issue body itself, via <code>FABRIK_ISSUE_UPDATE</code> markers.</li>
        <li>Can pause with <code>FABRIK_BLOCKED_ON_INPUT</code> to ask you a question, then resumes automatically the moment you comment.</li>
        <li>Output is posted as a stage comment on the issue — no PR exists yet.</li>
      </ul>
      <a class="stage-detail-link" href="{{ '/state-machine' | relative_url }}#pipeline-overview">Pipeline overview in the State Machine spec →</a>
    </div>

    <div class="stage-detail" id="research">
      <div class="stage-detail-head">
        <span class="stage-detail-num">02</span>
        <h3 class="stage-detail-title">Research</h3>
        <span class="stage-detail-badge">read-only</span>
      </div>
      <p class="stage-detail-lead">Maps the codebase before a line is changed.</p>
      <p>
        Research explores the repository, locates the files the change will touch,
        and pins down the scope and constraints. Like Specify it reads and greps but
        writes nothing.
      </p>
      <ul class="stage-detail-facts">
        <li>Its findings are saved to <code>.fabrik-context/stage-Research.md</code> and handed to every later stage as context.</li>
        <li>Surfaces unknowns early, so Plan and Implement aren't guessing.</li>
        <li>Output is posted on the issue.</li>
      </ul>
      <a class="stage-detail-link" href="{{ '/stage-lifecycle' | relative_url }}#context-files">How context files flow between stages →</a>
    </div>

    <div class="stage-detail" id="plan">
      <div class="stage-detail-head">
        <span class="stage-detail-num">03</span>
        <h3 class="stage-detail-title">Plan</h3>
        <span class="stage-detail-badge">read-only</span>
      </div>
      <p class="stage-detail-lead">Designs the approach and breaks it into tasks.</p>
      <p>
        Plan decides <em>how</em> the work will be done — the approach, the sequence,
        the tasks — and produces the contract that Implement builds against. Still
        read-only.
      </p>
      <ul class="stage-detail-facts">
        <li>Can declare child issues with <code>FABRIK_SPAWN_CHILD</code> blocks; the engine creates them, links <code>blockedBy</code> edges, and runs them as a parallel formation.</li>
        <li>Decomposition is recursive — a child's own Plan can spawn grandchildren, with no depth limit.</li>
        <li>Output is posted on the issue.</li>
      </ul>
      <a class="stage-detail-link" href="{{ '/USER_GUIDE' | relative_url }}#sub-issue-decomposition">Sub-issue decomposition →</a>
    </div>

    <div class="stage-detail" id="implement">
      <div class="stage-detail-head">
        <span class="stage-detail-num">04</span>
        <h3 class="stage-detail-title">Implement</h3>
        <span class="stage-detail-badge badge-write">writes code</span>
      </div>
      <p class="stage-detail-lead">Writes the code, the tests, and opens the PR.</p>
      <p>
        Implement is the first stage to write files. It implements the plan, adds
        tests, and commits to the issue's branch — with edits path-scoped to that
        issue's isolated worktree so nothing leaks across issues.
      </p>
      <ul class="stage-detail-facts">
        <li>Opens a draft PR with <code>Closes #N</code>, linking the PR back to the issue.</li>
        <li>Marks the PR ready on completion, which triggers external review bots.</li>
        <li>Commits frequently so progress survives an interrupted session; detailed output goes to the PR, a short summary to the issue.</li>
      </ul>
      <a class="stage-detail-link" href="{{ '/state-machine' | relative_url }}#5-pr-lifecycle-integration">PR lifecycle integration →</a>
    </div>

    <div class="stage-detail" id="review">
      <div class="stage-detail-head">
        <span class="stage-detail-num">05</span>
        <h3 class="stage-detail-title">Review</h3>
        <span class="stage-detail-badge badge-write">writes code</span>
      </div>
      <p class="stage-detail-lead">Rebases, self-reviews, and resolves the PR.</p>
      <p>
        Review rebases the branch onto its base, reviews its own diff, and fixes
        what it finds — resolving PR review threads as it goes.
      </p>
      <ul class="stage-detail-facts">
        <li>The engine tracks the PR's resolved-thread count to detect real progress and grant extra turns when needed.</li>
        <li>The pending-reviewer gate waits for every requested reviewer, then re-invokes the stage to address their comments.</li>
        <li>Output is posted on the PR.</li>
      </ul>
      <a class="stage-detail-link" href="{{ '/USER_GUIDE' | relative_url }}#pending-reviewer-gate">Pending reviewer gate →</a>
    </div>

    <div class="stage-detail" id="validate">
      <div class="stage-detail-head">
        <span class="stage-detail-num">06</span>
        <h3 class="stage-detail-title">Validate</h3>
        <span class="stage-detail-badge badge-write">writes code</span>
      </div>
      <p class="stage-detail-lead">Proves it works, then clears the PR to merge.</p>
      <p>
        Validate runs the test suite and verifies the issue's requirements are
        actually met — the last gate before merge.
      </p>
      <ul class="stage-detail-facts">
        <li>The CI gate blocks merge until checks pass, auto-fixing failing checks each cycle.</li>
        <li>With <code>fabrik:yolo</code>, completion enables auto-merge; the PR merges once branch protection is satisfied.</li>
        <li>Records the validated SHA, so a later force-push or external commit automatically re-enters Validate.</li>
      </ul>
      <a class="stage-detail-link" href="{{ '/state-machine' | relative_url }}#65-ci-gate-and-ci-fix-reinvoke">CI gate and CI-fix reinvoke →</a>
    </div>
  </div>
</section>

<!-- ============================================================ -->
<!-- FEATURES -->
<!-- ============================================================ -->
<section id="features">
  <div class="container">
    <p class="section-label">Features</p>
    <h2 class="section-title">What Fabrik gives Claude Code</h2>
    <p class="section-subtitle">
      The structure, context, and tooling for Claude Code to work through a
      software lifecycle in stages — with you able to step in at any point.
    </p>

    <div class="features-grid">
      <a class="feature-card" href="{{ '/state-machine' | relative_url }}#pipeline-overview" aria-label="GitHub-Native Pipeline — open documentation">
        <span class="feature-icon">📋</span>
        <div class="feature-title">GitHub-Native Pipeline</div>
        <div class="feature-desc">
          Board columns define stages and labels define state.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#install-the-fabrik-pm-plugin" aria-label="Interactive PM Plugin — open documentation">
        <span class="feature-icon">🔌</span>
        <div class="feature-title">Interactive PM Plugin</div>
        <div class="feature-desc">
          A Claude Code plugin for your own session — ask "what's on the board?" or "why is #42 stuck?" and steer Fabrik from inside interactive Claude Code. Backed by the running daemon through <code>fabrik mcp</code>: read tools, audited actions and pushed events. Needs the <code>fabrik</code> binary on your <code>PATH</code>.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#git-repositories-and-worktrees" aria-label="Isolated Git Worktrees — open documentation">
        <span class="feature-icon">🌿</span>
        <div class="feature-title">Isolated Git Worktrees</div>
        <div class="feature-desc">
          Every issue gets a dedicated branch and worktree with zero cross-contamination. Edit and Write tool calls are path-scoped to the issue's worktree; cross-repo ref changes are detectable via the opt-in Layer 2 audit (worktree_boundary_audit: true).
        </div>
      </a>
      <a class="feature-card" href="{{ '/state-machine' | relative_url }}#4-comment-processing-lifecycle" aria-label="Comment-Driven Steering — open documentation">
        <span class="feature-icon">💬</span>
        <div class="feature-title">Comment-Driven Steering</div>
        <div class="feature-desc">
          Comment on any issue mid-stage to redirect the work in progress.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#yolo-mode-and-auto-merge" aria-label="Yolo Mode &amp; Auto-Merge — open documentation">
        <span class="feature-icon">⚡</span>
        <div class="feature-title">Yolo Mode &amp; Auto-Merge</div>
        <div class="feature-desc">
          Auto-advances through every stage and merges the PR on Validate completion.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#stage-yaml-reference" aria-label="Configurable Stages — open documentation">
        <span class="feature-icon">🔧</span>
        <div class="feature-title">Configurable Stages</div>
        <div class="feature-desc">
          Customize each stage's prompt, model, tools, and turn budget in YAML.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#multi-user-and-multi-instance-operation" aria-label="Multi-User Safe — open documentation">
        <span class="feature-icon">👥</span>
        <div class="feature-title">Multi-User Safe</div>
        <div class="feature-desc">
          Multiple Fabrik instances share one project board without conflicts.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#startup-board-validation" aria-label="Startup Board Validation — open documentation">
        <span class="feature-icon">✅</span>
        <div class="feature-title">Startup Board Validation</div>
        <div class="feature-desc">
          Stage configs are validated against board columns on every startup.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#auto-upgrade" aria-label="Self-Upgrade — open documentation">
        <span class="feature-icon">🔄</span>
        <div class="feature-title">Self-Upgrade</div>
        <div class="feature-desc">
          Detects and installs the latest release automatically at startup and when idle.
        </div>
      </a>
      <a class="feature-card" href="{{ '/state-machine' | relative_url }}#5-pr-lifecycle-integration" aria-label="PR Lifecycle Management — open documentation">
        <span class="feature-icon">🔀</span>
        <div class="feature-title">PR Lifecycle Management</div>
        <div class="feature-desc">
          Draft PR created at Implement and marked ready to merge at Validate.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#8-tui-dashboard" aria-label="Terminal UI — open documentation">
        <span class="feature-icon">🖥️</span>
        <div class="feature-title">Terminal UI</div>
        <div class="feature-desc">
          Live dashboard shows active jobs, stage progress, token costs, and history.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#multi-repo-support" aria-label="Multi-Repo Support — open documentation">
        <span class="feature-icon">🗂️</span>
        <div class="feature-title">Multi-Repo Support</div>
        <div class="feature-desc">
          One Fabrik instance manages issues across every repo on the board.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#5-plugin--skills" aria-label="Plugin &amp; Skills — open documentation">
        <span class="feature-icon">🧩</span>
        <div class="feature-title">Plugin &amp; Skills</div>
        <div class="feature-desc">
          Inject custom methodology per stage with plain markdown skill files.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#dependency-based-sequencing-formations" aria-label="Formations — open documentation">
        <span class="feature-icon">🔗</span>
        <div class="feature-title">Formations</div>
        <div class="feature-desc">
          Chain issues with GitHub's blocked-by relationships for automatic parallel execution.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#sub-issue-decomposition" aria-label="Sub-Issue Decomposition — open documentation">
        <span class="feature-icon">🌱</span>
        <div class="feature-title">Sub-Issue Decomposition</div>
        <div class="feature-desc">
          Plan declares sub-issues to spawn; the engine creates them, links blockedBy edges, and the children run as a formation.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#pending-reviewer-gate" aria-label="Pending Reviewer Gate — open documentation">
        <span class="feature-icon">👁️</span>
        <div class="feature-title">Pending Reviewer Gate</div>
        <div class="feature-desc">
          Waits for requested reviewers—including self-submitting bots—then re-invokes the stage, optionally enforcing an authoritative verdict before advancing.
        </div>
      </a>
      <a class="feature-card" href="{{ '/state-machine' | relative_url }}#65-ci-gate-and-ci-fix-reinvoke" aria-label="CI Gate — open documentation">
        <span class="feature-icon">✅</span>
        <div class="feature-title">CI Gate</div>
        <div class="feature-desc">
          Blocks merge until CI passes and auto-fixes failing checks each cycle.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#stages-waiting-for-input" aria-label="Awaiting Input Notifications — open documentation">
        <span class="feature-icon">🔔</span>
        <div class="feature-title">Awaiting Input Notifications</div>
        <div class="feature-desc">
          Mentions the configured operator via @mention comment for mobile push when a stage needs user input.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#recovering-from-wedged-state" aria-label="In-Place Restart — open documentation">
        <span class="feature-icon">🔃</span>
        <div class="feature-title">In-Place Restart</div>
        <div class="feature-desc">
          SIGHUP lets in-flight runs finish (a second SIGHUP restarts now) and re-execs the binary in place — pick up a new build without terminal disruption.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#command-line-flags" aria-label="Big-Board Efficiency — open documentation">
        <span class="feature-icon">🚀</span>
        <div class="feature-title">Big-Board Efficiency</div>
        <div class="feature-desc">
          Probe-driven polling cuts per-poll GraphQL cost ~5–10× on large boards; cold-start bootstrap seeds Done items from probe data, cutting startup cost ~80–90% — making two Fabrik instances on a single token budget viable.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#10-webhook-mode" aria-label="Webhook Mode — open documentation">
        <span class="feature-icon">⚡</span>
        <div class="feature-title">Webhook Mode</div>
        <div class="feature-desc">
          Optional GitHub event stream collapses event latency from ~30 s to near-zero and slashes GraphQL traffic — no public endpoint, no ngrok, no infra. Under GitHub App auth, receive events directly or through an embedded Tailscale Funnel node. Polling stays on as a safety net.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#merge-train--queued" aria-label="Merge Train &amp; Merge Queue — open documentation">
        <span class="feature-icon">🚂</span>
        <div class="feature-title">Merge Train &amp; Merge Queue</div>
        <div class="feature-desc">
          Batches ready PRs and validates the combined result once, killing the O(N²) rebase-and-retest cascade — GitHub's native queue where available, an internal plan-agnostic merge train everywhere else, with in-place catch-up for lone PRs and auto-repair of red ones.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#anthropic-auth-namespace-scrub--apikeyhelper-refusal" aria-label="Anthropic Auth Namespace Scrub — open documentation">
        <span class="feature-icon">🔒</span>
        <div class="feature-title">Anthropic Auth Namespace Scrub</div>
        <div class="feature-desc">
          Every worker invocation's environment is scrubbed of the Anthropic/Claude-Code auth namespace by default, so an ambient API key can never silently flip a stage from subscription to metered billing — with an explicit opt-in and an outright refusal of <code>apiKeyHelper</code>.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#github-enterprise-server-support" aria-label="GitHub Enterprise Server Support — open documentation">
        <span class="feature-icon">🏢</span>
        <div class="feature-title">GitHub Enterprise Server Support</div>
        <div class="feature-desc">
          Runs against a GHES instance instead of github.com via pure endpoint/host configuration — dual REST/GraphQL endpoints, host-aware git layer, and <code>GH_HOST</code> propagated to every stage worker's <code>gh</code> CLI calls.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#graceful-shutdown" aria-label="Graceful Shutdown — open documentation">
        <span class="feature-icon">🛑</span>
        <div class="feature-title">Graceful Shutdown</div>
        <div class="feature-desc">
          SIGINT/SIGTERM triggers a clean stop, not a kill — in-flight issues are paused durably and worktree progress is committed and pushed, all within a bounded drain deadline. Force-quit stays available if it gets stuck.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#github-app-authentication" aria-label="GitHub App Auth &amp; One-Command Board Setup — open documentation">
        <span class="feature-icon">🔑</span>
        <div class="feature-title">GitHub App Auth &amp; One-Command Board Setup</div>
        <div class="feature-desc">
          Authenticate as a GitHub App installation instead of a personal token — a co-equal alternative to a PAT, set up with <code>fabrik init --github-app</code>. <code>fabrik init --create-board</code> builds a fully-configured Projects board from your stages, and <code>fabrik repair-board</code> adds any missing columns.
        </div>
      </a>
      <a class="feature-card" href="{{ '/USER_GUIDE' | relative_url }}#pending-reviewer-gate" aria-label="Won't Advance Past Unprocessed Feedback — open documentation">
        <span class="feature-icon">✋</span>
        <div class="feature-title">Won't Advance Past Unprocessed Feedback</div>
        <div class="feature-desc">
          Fabrik holds every stage advance and merge while any comment, unresolved review thread or unaddressed review body is outstanding — feedback is processed first, and a comment on a queued issue sends it back for rework instead of being ignored.
        </div>
      </a>
    </div>

    <div class="factory-callout">
      <div class="callout-icon">🔁</div>
      <div>
        <div class="callout-label">The Self-Evolving Factory</div>
        <div class="callout-title">Fabrik is built with Fabrik</div>
        <div class="callout-body">
          Issues filed against this repository go through the same Specify → Research →
          Plan → Implement → Review → Validate pipeline that Fabrik orchestrates. When we
          filed an issue to add <code>fabrik watch</code>, Fabrik researched its own log
          format, designed the per-issue monitoring command, and implemented the live log
          streaming and CI check UI — building the observatory it now uses to watch itself
          build features. This page was written by Fabrik too.
          <br><br>
          The human's role is closer to product manager and reviewer: file issues,
          answer clarifying questions, move cards, and comment to redirect when
          needed. Fabrik handles the mechanics in between.
        </div>
      </div>
    </div>
  </div>
</section>

<!-- ============================================================ -->
<!-- LINKS -->
<!-- ============================================================ -->
<section id="links">
  <div class="container">
    <p class="section-label">Resources</p>
    <h2 class="section-title">Learn more</h2>

    <div class="links-grid">
      <a href="{{ '/core-idea' | relative_url }}" class="link-card">
        <span class="link-icon">💡</span>
        <div>
          <div class="link-title">The Core Idea</div>
          <div class="link-desc">Why Fabrik wraps Claude Code in an external SDLC harness — and why the context window is not a database</div>
        </div>
      </a>
      <a href="https://github.com/handarbeit/fabrik" class="link-card" target="_blank" rel="noopener">
        <span class="link-icon">⭐</span>
        <div>
          <div class="link-title">GitHub Repository</div>
          <div class="link-desc">Releases (with announcements in GitHub Discussions), issue tracker, and community skills</div>
        </div>
      </a>
      <a href="{{ '/faq' | relative_url }}" class="link-card">
        <span class="link-icon">❓</span>
        <div>
          <div class="link-title">FAQ</div>
          <div class="link-desc">Short, honest answers to the questions people ask most</div>
        </div>
      </a>
      <a href="{{ '/companion-tools' | relative_url }}" class="link-card">
        <span class="link-icon">🧰</span>
        <div>
          <div class="link-title">Companion Tools</div>
          <div class="link-desc">Pruefer, a self-hosted Claude Code PR review bot, and Werkbank, tooling for self-hosted Actions runners</div>
        </div>
      </a>
      <a href="{{ '/USER_GUIDE' | relative_url }}" class="link-card">
        <span class="link-icon">📖</span>
        <div>
          <div class="link-title">User Guide</div>
          <div class="link-desc">Full configuration reference and workflow patterns</div>
        </div>
      </a>
      <a href="{{ '/USER_GUIDE' | relative_url }}#install-the-fabrik-pm-plugin" class="link-card">
        <span class="link-icon">🔌</span>
        <div>
          <div class="link-title">Interactive PM Plugin</div>
          <div class="link-desc">Ask Claude "what's on the board?" from your own session, backed by the running daemon</div>
        </div>
      </a>
      <a href="{{ '/stage-lifecycle' | relative_url }}" class="link-card">
        <span class="link-icon">📄</span>
        <div>
          <div class="link-title">Stage Lifecycle</div>
          <div class="link-desc">Engine internals, markers, context files, and comment processing</div>
        </div>
      </a>
      <a href="{{ '/state-machine' | relative_url }}" class="link-card">
        <span class="link-icon">🔄</span>
        <div>
          <div class="link-title">State Machine</div>
          <div class="link-desc">Visual lifecycle overview plus authoritative spec for engine state transitions, label semantics, and review gate behavior</div>
        </div>
      </a>
      <a href="{{ '/USER_GUIDE#11-troubleshooting' | relative_url }}" class="link-card">
        <span class="link-icon">🔧</span>
        <div>
          <div class="link-title">Troubleshooting</div>
          <div class="link-desc">Common issues and how to resolve them</div>
        </div>
      </a>
      <a href="https://github.com/handarbeit/fabrik/issues/new/choose" class="link-card" target="_blank" rel="noopener">
        <span class="link-icon">🐛</span>
        <div>
          <div class="link-title">File an Issue</div>
          <div class="link-desc">Bug reports and feature requests</div>
        </div>
      </a>
      <a href="https://github.com/handarbeit/fabrik/discussions" class="link-card" target="_blank" rel="noopener">
        <span class="link-icon">💬</span>
        <div>
          <div class="link-title">Discussions</div>
          <div class="link-desc">Questions, ideas, release announcements</div>
        </div>
      </a>
      <a href="https://github.com/handarbeit/fabrik/blob/main/CONTRIBUTING.md" class="link-card" target="_blank" rel="noopener">
        <span class="link-icon">🤝</span>
        <div>
          <div class="link-title">Contributing</div>
          <div class="link-desc">How to build, test, and submit a PR</div>
        </div>
      </a>
      <a href="https://github.com/handarbeit/fabrik/blob/main/LICENSE" class="link-card" target="_blank" rel="noopener">
        <span class="link-icon">⚖️</span>
        <div>
          <div class="link-title">License</div>
          <div class="link-desc">Apache 2.0 — free for commercial and personal use</div>
        </div>
      </a>
    </div>
  </div>
</section>
