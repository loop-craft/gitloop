# GitLoop

GitHub-native decisions and tasks for teams running coding agents. A lead resolves a decision into a plan, the merged plan becomes issues, runners turn tasks into PRs in parallel worktrees, and the `gitloop/audit` check verifies each PR against the plan.

GitHub Issues and labels hold the state. The plan on the base branch is the only source of authority.

```mermaid
flowchart LR
    D["Decision issue"] -->|lead claims,<br/>deliberates| P["Plan PR"]
    P -->|gitloop/audit passes,<br/>merge| S["CI: gitloop spawn"]
    S --> T["Task issues"]
    S --> DD["Delegated<br/>decision issues"]
    DD -.->|same loop| D
    T -->|gitloop start:<br/>agent in worktree| TP["Task PR"]
    TP -->|gitloop/audit passes,<br/>merge| Done["Task closed,<br/>dependents released"]
```

## Status

The core loop MVP is complete and covered by offline tests (`gh.Fake`, real git, stub agents).

A first **live run against real GitHub has started** and is not finished. So far it found one problem, now fixed: since 2 December 2026 public repositories need an Actions policy before `pull_request_target` runs, without which the audit never starts ([setup step 4](#set-up-a-repository)). The rest of [Known limitations](#known-limitations) is still unverified. No release is tagged yet, so pin a commit hash for now.

## Install

You need Go 1.27.3 or later, git, a `github.com` remote named `origin`, and a Unix system.

```sh
go install github.com/loop-craft/gitloop/cmd/gitloop@<version>
```

GitHub auth comes from `GH_TOKEN`, then `GITHUB_TOKEN`, then `gh auth token`.

## Set up a repository

From the repository root:

```sh
gitloop init --version v1.2.3
```

`init` writes `.gitloop/config.yml`, `.gitignore` entries and `.github/workflows/gitloop.yml`, and creates the labels. Existing config and workflow files are left alone, and nothing is committed.

`--version` is what CI installs with `go install`, so **it needs a published tag** (or a commit hash on the remote). `latest` and branch names are refused, since they could change what CI runs without a review.

The workflow's `go install` fetches gitloop through the public Go module proxy, so the gitloop module must be public. If it's private, the workflow needs `GOPRIVATE` and a token that can read it.

Then:

1. In `.gitloop/config.yml`, give each domain `users: [...]` or `team: org/slug`. Team domains need a `GITLOOP_ORG_TOKEN` repository secret, because the default token can't read team membership. Run `gitloop init` again with the same `--version` after adding domains, so that their labels exist.
2. Commit and merge the generated files.
3. Make `gitloop/audit` a required status check on the base branch.
4. **On a public repository**, allow the workflow's events. Since 2 December 2026, GitHub blocks `pull_request_target` on public repositories unless an Actions policy allows it, and without it the audit never starts, so no PR can merge. Under **Settings > Actions > Policies**, add a policy that applies to `.github/workflows/gitloop.yml` and allows the `pull_request_target` and `push` events. Scope it to that one file, so that it allows nothing extra for your other workflows. With the API:

   ```sh
   gh api -X POST repos/OWNER/REPO/actions/policies --input - <<< '{"name": "gitloop", "enforcement": "active",
     "conditions": {"workflow_path": {"include": [".github/workflows/gitloop.yml"], "exclude": []}},
     "rules": [{"type": "restrict_action_events", "parameters": {"allowed_events": ["pull_request_target", "push"]}}]}'
   ```

   The workflow is safe to allow because it never checks out or runs the PR's code. Private repositories don't need this.
5. Run `gitloop doctor`. It checks, among other things, that `gitloop/audit` is required and, where it can read them, that an Actions policy allows the workflow's events. It exits non-zero only on errors.

The generated workflow has two jobs, both running the base branch's copy of the workflow:

```mermaid
flowchart LR
    PR["PR opened / updated"] -->|pull_request_target| A["job gitloop/audit<br/>reads via API, never checks out the PR"]
    M["push to base branch<br/>touching .gitloop/plans/**"] -->|push| SP["job spawn<br/>creates issues from merged plans"]
```

Each developer also writes `~/.gitloop/config.yml`:

```yaml
identity:
  domain: backend              # your decision inbox and task pool
  github_handle: your-handle
runner:
  exec_command: claude -p --dangerously-skip-permissions < .gitloop/context.md   # required for `start`
  pre_submit_checks: ["make lint"]   # optional, run before every push
  # Defaults:
  # concurrency: 2
  # worktree_dir: .gitloop/workers
  # session_command: claude "$(cat .gitloop/session.md)"
  # task_timeout: 60m
  # poll_interval: 30s
```

## The loop

Run commands from the repository root. An issue argument is `42` or a quoted `'#42'`: an unquoted `#42` is a shell comment.

| Step | Command | What happens |
| --- | --- | --- |
| Open | `gitloop decision new --domain product --title "..." [--context "..."]` | Opens a decision issue |
| Claim | `gitloop decision claim 42` | A domain member takes it, atomically |
| Deliberate | `gitloop decision session 42` | Runs `session_command` in a throwaway worktree. Only `.gitloop/plans/decision-42.yml` is kept |
| Resolve | `gitloop decision resolve 42` | Pushes the plan alone on `gitloop/d42/plan`, opens a PR, and removes your local copy |
| Merge | GitHub, once `gitloop/audit` passes | CI runs `gitloop spawn`, which creates the issues and closes the decision |
| Run | `gitloop start` (`--once` to poll once) | Runs ready tasks in your domain: agent, rebase, boundary check, checks, push, PR |
| Merge | GitHub, once `gitloop/audit` passes | `Closes #N` completes the task, which releases whatever depends on it |

Other commands: `decision list [--domain d]`, `decision release 42`, `decision dismiss 42 --reason "..."`, `plan validate <file>`, `task list`, `task release 108`.

`resolve` removes the plan from your checkout once the branch is confirmed to hold it and the PR is open, and prints that it did, so that `git pull` works after the merge. Running it again with no local copy reports the open PR. To change the plan, run `decision session` again and resolve: the same PR updates. If another lead's PR is still open from the plan branch, as after a release and a new claim, `resolve` pushes nothing and asks you to close that PR first: it can't pass the audit once its author isn't an assignee.

A blocked or failed task stays blocked, with a comment saying why, until someone runs `gitloop task release`. In `gitloop start`, the first interrupt stops claiming and waits for running tasks; the second cancels them and returns them to the pool.

### Lifecycles

Each issue carries exactly one `status:*` label. A decision:

```mermaid
stateDiagram-v2
    direction LR
    [*] --> open: decision new / spawn
    open --> in_progress: claim
    in_progress --> open: release
    in_progress --> resolved: plan PR merged, spawn
    open --> dismissed: dismiss
    in_progress --> dismissed: dismiss
```

A task:

```mermaid
stateDiagram-v2
    direction LR
    [*] --> ready: spawn
    ready --> claimed: start claims it
    claimed --> running: agent runs
    running --> testing: rebase, boundary ok, run checks
    testing --> pr_open: push, open PR
    pr_open --> [*]: PR merged, issue closed
    running --> blocked: failure or conflict
    testing --> blocked: failure or conflict
    blocked --> ready: task release
    claimed --> ready: interrupted
    running --> ready: interrupted
    testing --> ready: interrupted
```

A task waits in `ready` until every `depends_on` entry is complete.

## Plan schema: changes from the spec

The plan lives at `.gitloop/plans/decision-<id>.yml`, and unknown fields are errors. Compared with section 4.2 of the spec:

- **`key` is new and required** on every task and delegated decision, unique across both, matching `^[a-z0-9-]+$`.
- **`acceptance_criteria` is gone**, and using it is an error. It splits into `checks` (commands that must exit 0) and `criteria` (prose for the agent and the reviewer).
- **`merge` is new**: `auto` or `review`, default `review`. `auto` enables auto-merge only if `gitloop/audit` is confirmed as a required check and the runner's own run of the audit passes for the base and commit it pushed (see below).
- **`depends_on` is new**: keys from either section. Cycles and unknown keys are errors.
- **A plan needs at least one task or delegated decision.** With neither, dismiss the decision.

```yaml
version: "1.0"
decision_id: 42
domain: product
title: "Multi-Tenant User Onboarding Flow"
status: resolved
summary: |
  Implement a 3-step progressive onboarding sequence.
architectural_contract: "specs/onboarding-contract.json"

delegated_decisions:
  - key: onboarding-state-storage
    domain: backend
    title: "Onboarding State Storage Engine"
    context: "Session flags or a dedicated onboarding entity?"
    assigned_team: backend-leads       # informational; the domain decides who may claim

spawned_tasks:
  - key: onboarding-route-shell
    domain: frontend
    title: "Scaffold onboarding route shell and state machine"
    allowed_paths:
      - "apps/web/src/routes/onboarding/**"
    checks:
      - "pnpm --filter web test"
    criteria:
      - "Route /onboarding renders without console errors"
    depends_on:
      - onboarding-state-storage
    merge: review
```

A task waits for its dependencies, and one whose dependency was dismissed is blocked, with a comment naming it. A delegated decision can't be claimed until its dependencies are complete, and if one was dismissed the claim is refused until a human decides what to do.

Other corrections to the spec: `claude --prompt-file` doesn't exist, so use the `exec_command` above; and task branches carry a slug of the title where there is one, as in `gitloop/d42/t108-create-schema`, but a title with no `[a-z0-9]` gives just `gitloop/d42/t108`.

## Security model

**Worktrees isolate files, not privileges.** Agents run as you. The runner removes `GH_TOKEN` and `GITHUB_TOKEN` from an agent's environment, but it can still reach your `gh` login, ssh agent and git credential helpers.

**The audit gate is the real enforcement, for `gitloop/` branches.** `gitloop/audit` runs on the base branch's copy of the workflow and fails closed. It takes authority from the plan and config on the base branch and from the PR author GitHub recorded, never from files on the PR's head (except a plan PR's own plan). It checks:

- **Lineage:** the PR traces to a real decision or a task in a merged plan.
- **Authority:** a plan PR's author is an assignee of the decision and a member of its domain. A task's plan must have merged through its plan branch, from such a member.
- **Boundary:** a task PR stays inside `allowed_paths` and never touches `.gitloop/` or `.github/workflows/`, and a plan PR changes only its plan file.

The audit only protects you if it is a required check.

```mermaid
flowchart LR
    subgraph trusted["Trusted: base branch + GitHub records"]
        Plan["merged plans"]
        Cfg[".gitloop/config.yml"]
        Author["PR author, assignees,<br/>team membership"]
    end
    subgraph untrusted["Untrusted: PR head"]
        Diff["changed paths"]
        OwnPlan["a plan PR's own plan file"]
    end
    trusted --> Audit{"gitloop/audit"}
    untrusted --> Audit
    Audit -->|lineage + authority + boundary| Pass["pass"]
    Audit -->|anything else, or an error| Fail["fail"]
```

**Any other branch skips the audit and gets a green check.** A PR whose head isn't under `gitloop/` is skipped and passes, whatever it changes. An agent with your credentials can push out-of-bounds work to `feature-x` and get a green `gitloop/audit`, including changes to `.gitloop/config.yml`, which decides who holds authority, or to `.github/workflows/`. Require human review or code owners on non-gitloop PRs and on `.gitloop/` and `.github/`.

Task PRs can't make those changes: `.gitloop/**` and `.github/workflows/**` are refused by the runner and the audit, whatever `allowed_paths` says, even with `merge: auto`. So a legitimate change to them needs an ordinary PR with human review, which is the path that skips the audit.

**A later run on the same commit replaces the audit's status.** GitHub keeps one `gitloop/audit` status per commit, whichever PR ran it. In the live run, a failing task PR went from blocked to mergeable when an ordinary PR was opened at the same commit and its skipped audit reported a pass. A passing audit from a second PR into an unprotected branch would do the same. So a green check on a task PR doesn't prove that PR passed. For `merge: auto`, the runner therefore audits the PR itself before enabling auto-merge. It enables auto-merge only on a passing task audit against the base it targets, at the commit it pushed, and GitHub refuses to enable it if the head has moved since. If the audit fails or doesn't match, the PR is left for a human with a comment holding the report. This is a check at one moment, and these remain open:

- a push to the branch after auto-merge is on;
- a PR the runner reuses from an earlier run that already had auto-merge on: a failing audit now doesn't turn it off;
- a human, or an agent with your credentials, merging a task PR that only looks audited;
- auto-merge enabled by hand.

Before merging a task PR by hand, read its audit log for the head commit, or run `gitloop audit --pr N`.

One thing still holds: spawn's provenance check refuses a plan merged from any branch but its plan branch, and creates nothing. If such a merge changes a plan whose tasks already exist, those tasks' PRs fail the audit's Authority check.

**A session's limits.** A session discards file changes and commits, but it can't stop an agent pushing with your credentials. Branches or tags it creates survive, and are named in a warning.

## Deferred features

Not in this MVP:

- The section 6 dashboard. `gitloop start` prints a plain log
- The web HUD (`:4848`)
- Worker attach
- Section 7.3 release decisions
- Commit signing and its audit check
- Projects v2 sync. Labels are the source of truth

## Known limitations

**Unverified against GitHub**

- Not yet confirmed by the live run: `refs/gitloop/claims/*` acceptance, the workflow, and the Trees-based symlink walk.
- Three plan merges seconds apart cancel the middle spawn run: GitHub's concurrency group keeps one pending run and cancels any it replaces (seen in the live run). Each spawn run therefore also re-checks every plan whose decision is still open, so a dropped plan spawns on the next push to `main` that changes a plan. A rejected plan stays rejected: it is logged on each run but commented on only once and doesn't fail the job. To recover without waiting, run `gitloop spawn` with no `--changed-since`.
- For the same reason, a decision reopened after its plan spawned is closed again by the next plan push, and any task missing from its plan is created. Open a new decision instead of reopening one.
- **`base_branch` must be the repository's default branch.** Nothing enforces this. By GitHub's documentation, `Closes #N` only closes issues on merges into the default branch, so merged tasks would stay open and their dependents would wait. Also by its documentation, `GET /repos/{o}/{r}/commits/{sha}/pulls`, which provenance uses to find a plan's merged PR, returns only open PRs for a commit not on the default branch, so provenance would find nothing. Both behaviours come from documentation and are on the list to check in the first live run.

**Verified in the live run**

- A PR adding its own workflow with a job named `gitloop/audit`, which passed after the real audit failed on the same commit, did not unblock the PR. Code owners and required reviews on `.github/` are still advised.

**Runner**

- Two `gitloop start` runs for one login aren't supported: the second can release the first's live tasks and remove its worktrees.
- Git runs detached from the terminal, so passphrase ssh keys need an agent, and unknown host keys fail. Use ssh-agent or a credential helper.
- An agent survives `kill -9` of the runner in its own process group.
- Required-check detection reads classic branch protection, not rulesets. `merge: auto` is skipped if it can't confirm the check is required, and may fail on squash-only repos.
- Unix only.

**Boundaries and exposure**

- A PR whose head isn't under `gitloop/` skips the audit and gets a green `gitloop/audit`, whatever it changes, including `.gitloop/config.yml` and `.github/workflows/`. Require human review or code owners on non-gitloop PRs and on `.gitloop/` and `.github/`. Spawn's provenance check still refuses a plan merged from another branch.
- The audit and the runner always refuse `.gitloop/**` and `.github/workflows/**` in a task, for both sides of a rename, even under `allowed_paths: **`. Changes there need an ordinary PR with human review. The rest of `.github/`, such as `CODEOWNERS`, is still governed by `allowed_paths` alone, so `**` reaches it.
- A net-diff boundary check means intermediate commits can carry out-of-bounds content into pushed history.
- Failure comments post the agent's output unfiltered to the issue; don't run on public repos with secrets in the agent's environment.
- Claim refs aren't deleted after a task closes. Branches or tags an agent creates during a session survive, and are named in a warning.

**Plans and dependencies**

- `start`, `claim` and `resolve` read the repo config from your checkout, so pull after a domain is added, or they can refuse it as unknown.

**Assumptions at review**

- A lead's plan may spawn tasks in any domain.
- Each developer belongs to one domain.
- Failed tasks aren't retried automatically; `gitloop task release` re-queues.
- Task issue metadata is trusted to name the task. Anyone with repo write access, which every agent has, can create a new issue with `gitloop:task` and a metadata block naming any task key in any merged plan, and open `gitloop/d<n>/t<new>`. The audit then enforces that task's `allowed_paths`. So the gate's boundary is the widest `allowed_paths` in any merged plan, not the task's own and not just the same plan's.

## Development

```sh
go vet ./... && go test ./...
```

`-race` also needs a C compiler. Tests never touch the network: they use `gh.Fake`, real git against a bare origin in a temp directory, and shell-script stub agents. `e2e/` runs the whole loop across packages, though not the CLI wiring, which needs a real GitHub client.
