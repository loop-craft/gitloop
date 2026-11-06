# GitLoop Core Loop MVP Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the `gitloop` CLI so the whole loop runs on GitHub: a lead resolves a decision into a plan, runners turn its tasks into PRs in parallel worktrees, and `gitloop/audit` verifies each PR.

**Architecture:** One Go binary. GitHub Issues and labels hold decision and task state, the plan YAML on the base branch is the only source of authority, and every GitHub call goes through one `gh.Client` interface with an in-memory fake for tests. Runners shell out to real `git` and to a user-configured agent command. Spawning and auditing run in GitHub Actions using the same binary.

**Tech Stack:** Go (latest stable), `spf13/cobra`, `google/go-github`, `gopkg.in/yaml.v3` (strict `KnownFields`), `bmatcuk/doublestar/v4`. Module: `github.com/IlanEiland1/gitloop`.

**Spec:** `GitLoop System Specification.md`

## Context

The repo holds only the spec, with no commits. The spec describes about 8 subsystems, so this plan covers the end-to-end core loop and leaves the rest to later plans.

**Decisions made with the user**

| Topic | Decision |
| --- | --- |
| Language | Go |
| Scope | Core loop MVP. Plain `gitloop start` log output, no dashboard |
| Acceptance criteria | Split into `checks` (commands that must exit 0) and `criteria` (prose for the agent and PR reviewer) |
| Merging | Per-task `merge: auto\|review` in the plan, default `review` |
| Plan landing | A plan-only PR. Tasks spawn after it merges. Audit reads plans from the base branch only |
| Authority | Repo config maps each domain to `team: org/slug` or `users: [...]` |
| Ordering | Optional `depends_on` listing sibling task or delegated decision keys |
| Signing | Deferred |

**Deferred to later plans:** section 6 dashboard, web HUD (`:4848`), Worker attach, section 7.3 release decisions, commit signing and its audit check, Projects v2 sync (labels are the source of truth).

**Spec corrections this plan makes**

- `claude --prompt-file` doesn't exist in Claude Code 2.1.309. The documented default is `claude -p --dangerously-skip-permissions < .gitloop/context.md`.
- `gitloop decision session #42` passes no argument, because the shell treats `#42` as a comment. The CLI takes `42`, also accepts a quoted `'#42'`, and mentions this in the missing-argument error.
- Worktrees isolate files, not privileges. An agent keeps the developer's credentials, so "sandboxed" holds only for disk layout. The audit gate is the real enforcement, and the README must say so.
- The spec's branch examples disagree (`t108-schema` and `t108`). The section 7.1 form with a slug is the standard.

**Prerequisite:** Go isn't installed on this machine (`gh` 2.46 and `git` 2.53 are, and `gh` is authenticated). Install Go before Task 1.

## Global Constraints

- Branches: `gitloop/d<decision_id>/t<task_id>-<slug>`; plan PRs use `gitloop/d<decision_id>/plan`.
- Plan path: `.gitloop/plans/decision-<id>.yml`, `version: "1.0"`.
- User config: `~/.gitloop/config.yml`. Repo config: `.gitloop/config.yml`. Worktrees: `.gitloop/workers/worker-N`. Injected context: `.gitloop/context.md`.
- Status check name is exactly `gitloop/audit`.
- Rebase on `origin/<base>` before pre-flight checks and push. On conflict, block the task and alert the user; never force a resolution.
- Authority comes from the plan on the base branch and from GitHub-recorded PR authors, never from comment text or files on a PR head.
- The audit fails closed: any API error, missing plan, or truncated file list is a failure.
- Tests never hit the network. They use `gh.Fake`, real `git` in `t.TempDir()` with a bare origin, and shell-script stub agents.
- Work on branch `feat/core-loop`. Don't push or touch any GitHub repo without asking the user.
- Every commit message ends with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.

## Review Focus

1. **Two runners claim the same task at once:** exactly one wins, and the loser moves on silently. (Task 3)
2. **A runner is killed mid-task:** on restart its own orphaned claims and worktrees are cleaned up and the tasks return to Ready. Another developer can force this with `gitloop task release`. (Task 8)
3. **An agent misbehaves:** it exits 0 with no changes, makes its own commits, renames a file out of bounds, edits a plan file, or hangs. Each ends in a clear task state, never a bad PR or a stuck worker. (Tasks 1, 7)
4. **A retry after failure:** the local and remote branch and possibly a PR already exist. The retry reuses them instead of crashing. (Task 7)
5. **A malformed or re-run plan:** unknown fields, dependency cycles, `..` paths, a re-run spawn job, or a dependency that was dismissed. These give named errors, no duplicate issues, and a blocked task with an explanation rather than one waiting forever. (Tasks 1, 6, 8)

---

## File Structure

```
cmd/gitloop/main.go            cobra root and subcommand wiring
internal/plan/                 schema, validation, boundary check
internal/config/               user and repo config
internal/gh/                   Client interface, go-github impl, Fake
internal/state/                labels, issue metadata, atomic claims
internal/authority/            domain membership, plan provenance
internal/decision/             new, list, claim, release, dismiss, resolve, session
internal/gitx/                 git subprocess wrapper
internal/spawn/                turn a merged plan into issues
internal/runner/               task pipeline, worker pool, listener
internal/audit/                the gitloop/audit checks
internal/initcmd/              init, doctor, embedded templates
e2e/                           full-loop test on Fake and real git
```

---

### Task 1: Scaffold and plan schema

**Files:** Create `go.mod`, `.gitignore`, `cmd/gitloop/main.go`, `internal/plan/plan.go`, `internal/plan/boundary.go`, tests `internal/plan/*_test.go`, fixture `internal/plan/testdata/valid.yml`.

**Interfaces — Produces:**

```go
type Plan struct { Version string; DecisionID int; Domain, Title, Status, Summary, ArchitecturalContract string; DelegatedDecisions []Delegated; SpawnedTasks []Task }
type Delegated struct { Key, Domain, Title, Context, AssignedTeam string; DependsOn []string }
type Task struct { Key, Domain, Title string; AllowedPaths, Checks, Criteria, DependsOn []string; Merge string } // Merge defaults to "review"
func Parse(data []byte) (*Plan, error)                 // strict: unknown fields error
func (p *Plan) Validate(knownDomains []string) error   // joins every problem
func Path(decisionID int) string
type ChangedFile struct { Path, PreviousPath string }
func CheckBoundary(allowed []string, files []ChangedFile) []string // returns violating paths
```

YAML keys are the spec's (`decision_id`, `delegated_decisions`, `spawned_tasks`, `allowed_paths`, `assigned_team`, `architectural_contract`) plus the new `key`, `checks`, `criteria`, `merge`, `depends_on`. `acceptance_criteria` is rejected, with an error naming `checks`/`criteria`.

- [ ] **Step 1: Write failing tests.** Table test `TestValidate` expects a named error for: wrong `version`; `status` not `resolved`; `decision_id <= 0`; no tasks and no delegated decisions (message suggests dismiss); duplicate `key`, including across tasks and delegated decisions; key not matching `^[a-z0-9-]+$`; unknown `domain`; `depends_on` naming a missing key; `depends_on` cycle; task with empty `allowed_paths`; path that is absolute, contains `..`, or is invalid doublestar; `merge` other than `auto` or `review`. `TestValidate_ReportsAllProblems` asserts two problems both appear. `TestParse_RejectsUnknownField`, `TestParse_RejectsAcceptanceCriteria`, `TestMergeDefaultsToReview`. `TestCheckBoundary`: `apps/web/src/routes/onboarding/a.ts` passes for the spec's glob; `apps/api/x.go` violates; a rename whose `PreviousPath` is out of bounds violates; `.gitloop/plans/decision-1.yml` always violates, even with `allowed: ["**"]`.
- [ ] **Step 2: Run** `go test ./internal/plan/`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** `go mod init`, the root cobra command, and the signatures above. `.gitignore` includes `.gitloop/workers/`, `.gitloop/sessions/`, `.gitloop/context.md`.
- [ ] **Step 4: Run** `go test ./internal/plan/`. Expected: PASS.
- [ ] **Step 5: Commit** with the spec and this plan copied to `docs/superpowers/plans/2026-11-05-gitloop-core-loop.md`: `feat: scaffold module and GitLoop plan schema`.

### Task 2: Configuration

**Files:** Create `internal/config/user.go`, `internal/config/repo.go`, tests.

**Interfaces — Produces:**

```go
type User struct { Identity struct{ Domain, GithubHandle string }; Runner RunnerConfig }
type RunnerConfig struct { Concurrency int; WorktreeDir, Engine, ExecCommand, SessionCommand string; PreSubmitChecks []string; TaskTimeout time.Duration; PollInterval time.Duration }
type Repo struct { Version, BaseBranch string; Domains map[string]DomainAuthority }
type DomainAuthority struct { Team string; Users []string } // exactly one set
func LoadUser(path string) (*User, error)
func ParseRepo(data []byte) (*Repo, error)
func (r *Repo) DomainNames() []string
```

Defaults: `Concurrency` 2, `WorktreeDir` `.gitloop/workers`, `TaskTimeout` 60m, `PollInterval` 30s, `BaseBranch` `main`. `SessionCommand` default: `claude "$(cat .gitloop/session.md)"`.

- [ ] **Step 1: Write failing tests.** `TestLoadUser_SpecExample` parses section 5.2's YAML with the corrected `exec_command`; `TestLoadUser_Defaults`; `TestLoadUser_RejectsZeroConcurrency`; `TestLoadUser_MissingFileMessage` names the path; `TestParseRepo_TeamOrUsers`; `TestParseRepo_RejectsBothOrNeither`; `TestParseRepo_TeamMustBeOrgSlash` rejects `backend-leads`.
- [ ] **Step 2: Run** `go test ./internal/config/`. Expected: FAIL.
- [ ] **Step 3: Implement** the signatures above with strict YAML decoding.
- [ ] **Step 4: Run** `go test ./internal/config/`. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: add user and repo configuration`.

### Task 3: GitHub client, state model, atomic claims

**Files:** Create `internal/gh/client.go`, `internal/gh/github.go`, `internal/gh/fake.go`, `internal/state/state.go`, `internal/state/claim.go`, tests.

**Interfaces — Produces:**

```go
var ErrRefExists, ErrNotFound error
type Client interface {
  CreateIssue(ctx, NewIssue) (Issue, error); GetIssue(ctx, n int) (Issue, error)
  ListIssues(ctx, labels []string, state string) ([]Issue, error) // state: open|closed|all, paginated
  EditLabels(ctx, n int, add, remove []string) error; SetAssignees(ctx, n int, logins []string) error
  Comment(ctx, n int, body string) error; CloseIssue(ctx, n int, reason string) error // completed|not_planned
  EnsureLabels(ctx, names []string) error
  BranchSHA(ctx, branch string) (string, error)
  CreateRef(ctx, ref, sha string) error; DeleteRef(ctx, ref string) error // ErrRefExists on 422
  CreatePR(ctx, NewPR) (PR, error); FindPRByHead(ctx, branch string) (*PR, error); GetPR(ctx, n int) (PR, error)
  ListPRFiles(ctx, n int) ([]plan.ChangedFile, error) // errors at GitHub's 3000-file cap
  GetFile(ctx, path, ref string) ([]byte, error); LastCommitForPath(ctx, path, ref string) (string, error)
  MergedPRForCommit(ctx, sha string) (*PR, error)
  IsTeamMember(ctx, org, slug, login string) (bool, error)
  IsRequiredCheck(ctx, branch, check string) (bool, error); EnableAutoMerge(ctx, prNumber int) error
}
func New(ctx, repoSlug string) (Client, error) // token: GH_TOKEN, GITHUB_TOKEN, then `gh auth token`
```

`internal/state`:

```go
const LabelDecision = "gitloop:decision"; LabelTask = "gitloop:task"
// status:open, in-progress, resolved, dismissed (decisions)
// status:ready, claimed, running, testing, blocked, pr-open (tasks)
func DomainLabel(d string) string // "domain:backend"
type Meta struct { Kind string; Parent, Decision int; Key string; DependsOn []string; ParentKey string }
func RenderBody(human string, m Meta) string   // appends <!-- gitloop: {json} -->
func ParseMeta(body string) (Meta, bool)
func Claim(ctx, c gh.Client, kind string, n int, baseBranch, login string) (bool, error)
func Release(ctx, c gh.Client, kind string, n int) error
```

`Claim` creates `refs/gitloop/claims/<kind>-<n>` with `CreateRef`, which is atomic on GitHub. It returns `false, nil` on `ErrRefExists`, then assigns the login. `EnableAutoMerge` uses the GraphQL `enablePullRequestAutoMerge` mutation.

- [ ] **Step 1: Write failing tests.** `TestClaim_OneWinnerUnderRace` runs 20 goroutines against `Fake` and asserts exactly one `true` (run with `-race`); `TestClaim_ReleaseAllowsReclaim`; `TestClaim_PropagatesOtherErrors`; `TestMetaRoundTrip`; `TestParseMeta_Absent`; `TestRenderBody_KeepsHumanText`. `TestGithubClient_*` use `httptest` to assert 422 maps to `ErrRefExists`, 404 maps to `ErrNotFound`, and pagination follows `Link` headers.
- [ ] **Step 2: Run** `go test -race ./internal/gh/ ./internal/state/`. Expected: FAIL.
- [ ] **Step 3: Implement** the interface, the go-github client, an in-memory mutex-guarded `Fake`, and the state helpers.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: add GitHub client, state model and atomic claims`.

### Task 4: Authority and decision lifecycle commands

**Files:** Create `internal/authority/authority.go`, `internal/decision/lifecycle.go`, `cmd/gitloop/decision.go`, tests.

**Interfaces — Consumes:** `gh.Client`, `state`, `config.Repo`, `plan.Plan`. **Produces:**

```go
func IsMember(ctx, c gh.Client, a config.DomainAuthority, login string) (bool, error) // case-insensitive
func VerifyPlanProvenance(ctx, c gh.Client, repo *config.Repo, p *plan.Plan, baseBranch string) (approver string, err error)
func New(ctx, c, domain, title, context string) (int, error)
func List(ctx, c, domain string) ([]gh.Issue, error)
func Claim(ctx, c, repo, n int, login string) error
func ReleaseDecision(ctx, c, n int, login string) error
func Dismiss(ctx, c, n int, login, reason string) error
func ParseIssueArg(s string) (int, error) // "42" or "#42"
```

`VerifyPlanProvenance` finds the last commit touching the plan on the base branch, requires a merged PR for it, and requires that PR's author to be a member of `plan.Domain`. A direct push has no PR and fails. A team lookup failing is an error, not `false`.

- [ ] **Step 1: Write failing tests.** `TestClaim_RequiresDomainMembership`; `TestClaim_SetsInProgressAndAssignee`; `TestClaim_AlreadyClaimedNamesHolder`; `TestRelease_OnlyClaimant`; `TestRelease_ReturnsToOpenAndUnassigns`; `TestDismiss_RequiresReason`; `TestDismiss_ClosesNotPlannedWithComment` and creates no issues; `TestDismiss_RequiresClaim`; `TestProvenance_DirectPushFails`; `TestProvenance_NonMemberFails`; `TestProvenance_TeamAndUserListBothWork`; `TestParseIssueArg` covers `42`, `#42`, `abc`, and an empty-arg error mentioning shell comments.
- [ ] **Step 2: Run** `go test ./internal/authority/ ./internal/decision/`. Expected: FAIL.
- [ ] **Step 3: Implement** the signatures and cobra commands `gitloop decision new|list|claim|release|dismiss`.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: add decision lifecycle and authority checks`.

### Task 5: Deliberation session and resolve

**Files:** Create `internal/gitx/git.go`, `internal/decision/session.go`, `internal/decision/resolve.go`, `cmd/gitloop/plan.go`, tests.

**Interfaces — Produces:**

```go
type Repo struct { Dir string }
func (r Repo) Run(ctx, args ...string) (string, error)
func (r Repo) Fetch(ctx, remote string) error
func (r Repo) WorktreeAdd(ctx, path, branch, startPoint string) error // resets existing branch
func (r Repo) WorktreeAddDetached(ctx, path, startPoint string) error
func (r Repo) WorktreeRemove(ctx, path string) error
func (r Repo) StatusClean(ctx) (bool, error)
func (r Repo) CommitAll(ctx, msg string) (committed bool, err error)
func (r Repo) Rebase(ctx, onto string) (conflict bool, err error) // aborts on conflict
func (r Repo) DiffNames(ctx, base string) ([]plan.ChangedFile, error) // uses --find-renames so PreviousPath is recorded
func (r Repo) PushBranch(ctx, branch string) error // --force-with-lease
func Session(ctx, c, git gitx.Repo, cfg *config.User, repo *config.Repo, n int, login string, stdio Stdio) error
func Resolve(ctx, c, git gitx.Repo, repo *config.Repo, n int, login string) (prNumber int, err error)
```

**Read-only enforcement that works with any engine:** a session runs `SessionCommand` interactively in a throwaway detached worktree `.gitloop/sessions/d<n>` at `origin/<base>`. It writes `.gitloop/session.md` (decision text, schema, target plan path). On exit, only `.gitloop/plans/decision-<n>.yml` is copied to the primary checkout. Every other change and commit is discarded with a printed warning, and the worktree is removed even if the command fails.

`Resolve` validates the local plan, requires `decision_id` and `domain` to match the issue, then pushes `gitloop/d<n>/plan` containing only that file and opens a PR. The decision stays `in-progress` until the plan merges.

- [ ] **Step 1: Write failing tests.** Real-git fixtures with a stub session script: `TestSession_KeepsOnlyPlanFile` (stub edits `README.md`, adds a commit, and writes the plan; the primary checkout gets the plan and nothing else, and the base branch is unchanged); `TestSession_RemovesWorktreeOnCommandFailure`; `TestSession_RequiresClaimByCaller`; `TestResolve_InvalidPlanOpensNoPR`; `TestResolve_MismatchedDecisionID`; `TestResolve_PRContainsOnlyPlanFile`, even when the primary checkout is dirty; `TestResolve_RerunReusesExistingPR`; `TestRebase_ConflictAbortsCleanly`; `TestDiffNames_Rename`.
- [ ] **Step 2: Run** `go test ./internal/gitx/ ./internal/decision/`. Expected: FAIL.
- [ ] **Step 3: Implement** the signatures and commands `gitloop decision session|resolve` and `gitloop plan validate <file>`. `Resolve` builds its commit in a temporary worktree so the primary checkout is untouched.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: add deliberation sessions and plan resolve`.

### Task 6: Spawn

**Files:** Create `internal/spawn/spawn.go`, `cmd/gitloop/spawn.go`, test.

**Interfaces — Produces:** `func Run(ctx, c gh.Client, repo *config.Repo, p *plan.Plan, baseBranch string) (Result, error)`, with `Result{Created, Existing []int}`, and CLI `gitloop spawn --changed-since <sha>` used by CI.

Each delegated decision becomes `gitloop:decision` + `domain:<d>` + `status:open`, with `Meta{Parent, Key}` and a body that names the parent. Each task becomes `gitloop:task` + `domain:<d>` + `status:ready`, with `Meta{Decision, Key, DependsOn}`. The parent is then labelled `status:resolved` and closed as completed, last, so an interrupted run can resume.

- [ ] **Step 1: Write failing tests.** `TestRun_SpecExampleCreatesTwoDecisionsTwoTasks`; `TestRun_SetsParentLineage`; `TestRun_IsIdempotent` (a second run creates nothing); `TestRun_ResumesPartial` (a Fake fails on create 3; the next run creates only the rest, and the parent stays open until it finishes); `TestRun_RefusesWithoutProvenance` creates nothing and comments on the decision; `TestRun_InvalidPlanCommentsAndCreatesNothing`.
- [ ] **Step 2: Run** `go test ./internal/spawn/`. Expected: FAIL.
- [ ] **Step 3: Implement** the above. Existing issues are found by listing all `gitloop:*` issues and matching `(Parent or Decision, Key)` from `Meta`.
- [ ] **Step 4: Run** `go test ./internal/spawn/`. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: spawn tasks and delegated decisions from merged plans`.

### Task 7: Runner task pipeline

**Files:** Create `internal/runner/pipeline.go`, `internal/runner/context.go`, tests.

**Interfaces — Consumes:** `gitx.Repo`, `gh.Client`, `plan.CheckBoundary`, `config.RunnerConfig`. **Produces:**

```go
type Outcome string // "pr-open", "blocked", "failed"
type Result struct { Outcome Outcome; Reason string; PR int; Branch string }
type Job struct { Issue gh.Issue; Plan *plan.Plan; Task plan.Task; WorkerDir string }
func Execute(ctx, c gh.Client, git gitx.Repo, cfg config.RunnerConfig, repo *config.Repo, job Job, report func(phase string)) Result
func BranchName(decision, taskIssue int, title string) string // slug ≤ 40 chars, safe for git refs
func RenderContext(job Job, decisionBody string) string
```

Order: fetch → worktree on the task branch from `origin/<base>` → write `.gitloop/context.md` (rationale, allowed paths, checks, criteria, contract path) → run `ExecCommand` via `sh -c` in its own process group with `TaskTimeout` → commit any uncommitted changes → fail if nothing differs from base → rebase → boundary check → `PreSubmitChecks` then `task.Checks` → push → find or create PR → apply merge policy → remove worktree.

The agent's environment drops `GH_TOKEN` and `GITHUB_TOKEN`. The PR body has `Closes #<task>`, `Decision: #<d>`, and the criteria as a checklist. For `merge: auto`, `EnableAutoMerge` is called only if `IsRequiredCheck(base, "gitloop/audit")`; otherwise the PR is left for a human with an explanatory comment. On failure or blocked, the task issue gets the reason and last 50 output lines, the worktree is removed, and the local branch is kept for inspection.

- [ ] **Step 1: Write failing tests.** Stub agents and bare origin: `TestExecute_HappyPathOpensPR` asserts branch `gitloop/d42/t108-create-userprofile-table`, the PR body contents, and the worktree removed; `TestExecute_NoChangesFails`; `TestExecute_AgentNonZeroFails`; `TestExecute_AgentOwnCommitsKept`; `TestExecute_OutOfBoundsFailsWithoutPush`; `TestExecute_RenameOutOfBoundsFails`; `TestExecute_PlanEditFails`; `TestExecute_RebaseConflictBlocks` with no push; `TestExecute_RebaseRunsBeforeChecks`; `TestExecute_CheckFailureNoPush` names the failing command; `TestExecute_TimeoutKillsProcessGroup` with a stub that spawns a child and sleeps, asserting the child dies; `TestExecute_RetryReusesBranchAndPR`; `TestExecute_AgentEnvHasNoTokens`; `TestExecute_MergeAutoRequiresRequiredCheck` covers both branches; `TestExecute_MergeReviewNeverEnables`; `TestExecute_AutoMergeErrorStillPROpen`.
- [ ] **Step 2: Run** `go test ./internal/runner/`. Expected: FAIL.
- [ ] **Step 3: Implement** `Execute`, `BranchName`, `RenderContext`.
- [ ] **Step 4: Run** `go test -race ./internal/runner/`. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: add runner task pipeline`.

### Task 8: Worker pool and `gitloop start`

**Files:** Create `internal/runner/pool.go`, `internal/runner/listener.go`, `cmd/gitloop/start.go`, `cmd/gitloop/task.go`, tests.

**Interfaces — Produces:**

```go
type Pool struct { /* Client, Git, Cfg, Repo, Login, Domain, Out io.Writer */ }
func (p *Pool) Run(ctx) error   // until ctx cancelled, then waits for workers
func (p *Pool) Recover(ctx) error
func (p *Pool) Tick(ctx) error  // one poll; used by tests and --once
func Readiness(task gh.Issue, all []gh.Issue) (ready bool, blockedReason string)
```

`Readiness`: a task dependency is met when its issue is closed as completed; a decision dependency when it's closed as completed. A dependency closed as `not_planned` makes the task `status:blocked` with a comment naming it. Plan data comes from `origin/<base>`, never from the issue.

The listener prints each newly open decision in the user's domain once. Output is timestamped lines such as `[worker-1] #108 RUNNING`. First SIGINT stops claiming and waits for workers. A second cancels the workers and releases their claims.

- [ ] **Step 1: Write failing tests.** `TestTick_RespectsConcurrency` (5 ready, concurrency 2, 2 running); `TestTick_OnlyOwnDomain`; `TestTick_SkipsUnmetDeps`; `TestReadiness_DismissedDepBlocks`; `TestReadiness_MissingDepKeyBlocks`; `TestTick_LostClaimRaceMovesOn`; `TestRecover_ReleasesOwnOrphans` and removes stale worktrees but leaves other users' claims; `TestRun_FirstCancelWaits`; `TestRun_SecondCancelReleases`; `TestListener_AnnouncesOnce`; `TestPool_PollErrorDoesNotExit` (a transient API failure logs and retries); `TestTwoPools_NeverDoubleExecute` under `-race`.
- [ ] **Step 2: Run** `go test -race ./internal/runner/`. Expected: FAIL.
- [ ] **Step 3: Implement** the pool, `gitloop start [--once]`, `gitloop task list`, and `gitloop task release <n>`.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: add worker pool and gitloop start`.

### Task 9: `gitloop/audit`

**Files:** Create `internal/audit/audit.go`, `cmd/gitloop/audit.go`, tests.

**Interfaces — Produces:**

```go
type Check struct { Name string; Passed bool; Detail string } // Lineage, Authority, Boundary
type Report struct { Kind string; Checks []Check } // Kind: skipped|plan|task
func (r Report) Passed() bool
func Run(ctx, c gh.Client, prNumber int) (Report, error)
```

CLI `gitloop audit --pr N` prints the report and exits non-zero on failure or error. Repo config and plan are read at the **PR's base branch**, never the head.

Branch patterns: `^gitloop/d(\d+)/plan$` is a plan PR, `^gitloop/d(\d+)/t(\d+)(-[a-z0-9-]+)?$` is a task PR, and anything else is `skipped` and passes. A `gitloop/` branch matching neither pattern fails.

- **Task PR.** Lineage: plan exists at base, valid, matching `decision_id`, with the task issue's `Meta.Decision` and `Key` found in it. Authority: `VerifyPlanProvenance`. Boundary: `CheckBoundary` on `ListPRFiles`.
- **Plan PR.** Only its own plan file changed; plan valid; `plan.Domain` equals the decision's `domain:` label; PR author is a domain member and the decision's assignee.

- [ ] **Step 1: Write failing tests.** `TestRun_CleanTaskPRPasses`; `TestRun_OrdinaryBranchSkipped`; `TestRun_MalformedGitloopBranchFails`; `TestRun_NoPlanFails`; `TestRun_TaskFromOtherDecisionFails`; `TestRun_OutOfBoundsFailsListingPaths`; `TestRun_PlanOnHeadIgnored` (a widened `allowed_paths` on the head doesn't help); `TestRun_TouchingPlansFails`; `TestRun_UnauthorizedApproverFails`; `TestRun_DirectPushPlanFails`; `TestRun_APIErrorFailsClosed`; `TestRun_FileListCapFailsClosed`; `TestRun_PlanPRTwoFilesFails`; `TestRun_PlanPRWrongDomainFails`; `TestRun_PlanPRNonAssigneeFails`.
- [ ] **Step 2: Run** `go test ./internal/audit/`. Expected: FAIL.
- [ ] **Step 3: Implement** `Run` and the CLI.
- [ ] **Step 4: Run** `go test ./internal/audit/`. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: add gitloop/audit governance gate`.

### Task 10: `init`, `doctor`, and CI workflow

**Files:** Create `internal/initcmd/init.go`, `internal/initcmd/doctor.go`, `internal/initcmd/templates/gitloop.yml.tmpl`, `internal/initcmd/templates/config.yml.tmpl`, `cmd/gitloop/init.go`, tests.

**Interfaces — Produces:** `func Init(ctx, dir string, c gh.Client, version string) error` and `func Doctor(ctx, ...) []Finding`.

`gitloop init` writes `.gitloop/config.yml`, appends `.gitignore` entries, writes `.github/workflows/gitloop.yml`, and creates labels. It leaves committing to the user. The workflow has two jobs:

- `audit`, with `name: gitloop/audit`, on **`pull_request_target`** so it runs the base branch's workflow. An agent can't neutralise it by editing the workflow in its own PR. It must **never check out PR code**. Installs the binary at a pinned version; reads an optional `GITLOOP_ORG_TOKEN` secret for team lookups (the default token can't read team membership).
- `spawn`, on push to the base branch filtered to `.gitloop/plans/**`, runs `gitloop spawn --changed-since ${{ github.event.before }}`.

`doctor` reports: Git and auth working, repo config present and valid, workflow present, labels present, `gitloop/audit` required on the base branch (warning), a team-based domain without the org token (warning), and `exec_command` containing `--prompt-file` (warning).

- [ ] **Step 1: Write failing tests.** `TestInit_CreatesFiles`; `TestInit_IsIdempotent` with existing config left alone and no duplicate `.gitignore` lines; `TestWorkflow_UsesPullRequestTarget`; `TestWorkflow_NeverChecksOutPRHead` parses the rendered YAML and asserts no `actions/checkout` in the `audit` job references a PR ref; `TestWorkflow_JobNameIsExact`; `TestWorkflow_PinsVersion`; one `TestDoctor_*` per finding.
- [ ] **Step 2: Run** `go test ./internal/initcmd/`. Expected: FAIL.
- [ ] **Step 3: Implement** `Init`, `Doctor`, the templates, and the commands.
- [ ] **Step 4: Run** `go test ./internal/initcmd/`. Expected: PASS.
- [ ] **Step 5: Commit:** `feat: add init, doctor and CI workflow template`.

### Task 11: End-to-end test and README

**Files:** Create `e2e/loop_test.go`, `README.md`.

- [ ] **Step 1: Write the failing test.** `TestFullLoop` uses `gh.Fake`, a bare origin, and stub agents, with the Fake applying PR merges to the bare origin. New product decision → claim → session (stub writes the spec's example plan in new schema) → resolve → merge plan PR → spawn → assert 2 tasks and 2 delegated decisions → `Pool.Tick` runs the unblocked task → audit passes on its PR → merge → the dependent task runs next → dismiss one delegated decision → the task depending on it goes `blocked`. `TestFullLoop_RogueAgent` has a stub write out of bounds and asserts no PR. `TestFullLoop_RogueHumanPush` opens a PR out of bounds directly and asserts audit fails.
- [ ] **Step 2: Run** `go test ./e2e/`. Expected: FAIL until any integration gaps are fixed.
- [ ] **Step 3: Fix** the gaps it finds, and write the README: install, `init`, the schema changes from the spec, the security model (the worktree caveat, the audit as enforcement, the session's limits: discards file changes but can't stop an agent pushing with the developer's credentials), and the list of deferred features.
- [ ] **Step 4: Run** `go vet ./... && go test -race ./...`. Expected: PASS, no warnings.
- [ ] **Step 5: Commit:** `test: add end-to-end core loop coverage and README`.

---

## Verification

**Automated:** `go vet ./... && go test -race ./...` passes.

**Live run, only after the user approves creating a throwaway repo** (e.g. `IlanEiland1/gitloop-sandbox`), because the fake can't prove these:

1. `gitloop init`, then `gitloop doctor` reports no errors, with `gitloop/audit` set as a required check.
2. Confirm `refs/gitloop/claims/*` can be created through the REST API. If GitHub rejects the namespace, change the prefix in `state/claim.go` to `refs/heads/gitloop-claims/`.
3. Run one decision through the loop with real Claude Code: `decision new` → `claim` → `session` → `resolve` → merge the plan PR → the `spawn` job creates issues → `gitloop start --once` opens a PR → `gitloop/audit` is green.
4. Push an out-of-bounds change to a task branch and confirm `gitloop/audit` turns red. Edit the workflow in that PR to `exit 0` and confirm the check still runs the base version.
5. Run with one `merge: auto` task and confirm it merges only after checks pass.

## Assumptions to confirm at review

- A lead's plan may spawn tasks in any domain, as the spec's example does (a product decision spawns frontend and devops tasks), even though section 2.2 argues for strict domain boundaries. Only delegated decisions route to other humans.
- Each developer belongs to one domain, per `identity.domain`.
- A failed task isn't retried automatically; a human re-queues it with `gitloop task release`.
- The audit stops agent drift and honest mistakes. A person with repo write access could still edit a task issue's metadata to point at a different task in the same plan. That's accepted for the MVP.
