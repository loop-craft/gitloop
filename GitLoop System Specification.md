# GitLoop: System Specification & Architecture Blueprint

**GitLoop** is an open, GitHub-native orchestration system built to elevate software engineering teams from **Human-in-the-Loop** (prompt-per-task micro-management) to **Human-on-the-Loop** (architectural triage, role-based decision delegation, and autonomous execution fleets).

In GitLoop:

* **Decisions are for Humans:** Engineering, product, and design leads pull decisions, run collaborative deliberation sessions with planning agents, and compile structured plans.
* **Tasks are for Agents:** Autonomous runners claim scoped coding tasks, execute them in parallel across local Git worktrees, and submit cryptographically verified pull requests.
* **Decision Delegation is the Backbone:** High-level decisions spawn child decisions across functional domains, preventing unauthorized architectural assumptions ("decision bleed").

---

## 1. High-Level System Architecture

```
┌────────────────────────────────────────────────────────────────────────┐
│                         DECISION LAYER (Humans)                        │
│                                                                        │
│   Domain Pools (Product, Design, Backend, Frontend, DevOps)            │
│   - Claim / Pull open decisions                                        │
│   - Deliberate with planning agent (read-only codebase research)       │
│   - Resolve via GitLoop Plan | Release back to Pool | Dismiss          │
└───────────────────────────────────┬────────────────────────────────────┘
                                    │
                         Compiles GitLoop Plan
                                    │
           ┌────────────────────────┴────────────────────────┐
           ▼                                                 ▼
┌──────────────────────────────┐          ┌──────────────────────────────┐
│     DECISION DELEGATION      │          │       EXECUTION TASKS        │
│  (Cascading Human Authority) │          │  (Machine-Scoped Work Units) │
│  - Child Decision -> Design  │          │  - Task #108 -> Backend Pool │
│  - Child Decision -> Backend │          │  - Task #109 -> Frontend Pool│
└──────────────────────────────┘          └──────────────┬───────────────┘
                                                         │
                                               Auto-claimed by Runners
                                                         │
                                                         ▼
┌────────────────────────────────────────────────────────────────────────┐
│                        EXECUTION LAYER (Runners)                       │
│                                                                        │
│   Parallel Local Worker Pool (`gitloop start`)                         │
│   - Isolated Git Worktrees per task (`.gitloop/workers/worker-N`)      │
│   - User-defined agent engine (Claude Code, Cursor CLI, Aider, custom) │
│   - Pre-flight test suites & bounded path validation                   │
│   - Signed Git commits using developer's local credentials             │
└───────────────────────────────────┬────────────────────────────────────┘
                                    │
                              Pushes PR Branch
                                    │
                                    ▼
┌────────────────────────────────────────────────────────────────────────┐
│                    CI / CD & GOVERNANCE AUDIT GATE                     │
│                                                                        │
│   - Standard CI: Unit tests, linters, security scans                   │
│   - GitLoop Audit (`gitloop/audit` status check):                      │
│       * Verifies linked Decision ID and approved GitLoop Plan          │
│       * Audits approver identity against GitHub Org Team permissions   │
│       * Guarantees diff stayed strictly within allowed paths           │
└────────────────────────────────────────────────────────────────────────┘

```

---

## 2. Core Concepts & Taxonomy

### 2.1. The Three Operational Planes

1. **The Decision Layer:** Where human leads evaluate trade-offs, manage architectural contracts, and establish project intent.
2. **The Execution Layer:** Where autonomous runners execute code modifications, run tests, and open PRs within sandboxed worktrees.
3. **The GitLoop Plan (The Artifact):** The structured contract generated at the conclusion of a decision deliberation that defines downstream execution tasks and delegated decisions.

### 2.2. Decision Delegation

Decisions are rarely resolved in isolation. Resolving an initiative in one domain frequently unlocks architectural questions that only another domain has the authority to answer.

* **Domain Authority Boundaries:** A product manager cannot choose a database engine; a backend engineer cannot dictate design system component tokens.
* **Asynchronous Cascades:** A parent decision in the Product domain resolves by creating child decisions assigned to Design and Backend team pools. Both domains deliberate independently in parallel.
* **Traceable Lineage:** Every delegated decision and execution task retains a strict reference to its parent decision (`parent_decision: #42`), creating a permanent audit trail from high-level product intent down to specific git commits.

---

## 3. The Decision Lifecycle

Decisions live in shared **Domain Pools** on GitHub (represented by labeled Issues and tracked on GitHub Projects v2).

```
                     ┌───────────────────────┐
                     │     OPEN / POOL       │
                     │ (Visible to all leads │
                     │   in the domain)      │
                     └───────────┬───────────┘
                                 │
                         Claim Decision
                                 │
                                 ▼
                     ┌───────────────────────┐
                     │      IN PROGRESS      │
                     │  (Locked to Claimant) │
                     └───────────┬───────────┘
                                 │
           ┌─────────────────────┼─────────────────────┐
           ▼                     ▼                     ▼
     [ RESOLVE ]           [ RELEASE ]           [ DISMISS ]
  (GitLoop Plan)      ("Put back in pool")     ("Won't do / Drop")
           │                     │                     │
  Compiles Plan:       Unassigns user,       Closes issue with
  - Spawns Tasks       resets to OPEN pool   rejection rationale.
  - Spawns Delegated   for peers to claim.   Zero tasks spawned.
    Decisions.

```

### The Three Terminal Actions

1. **Resolve (Publish GitLoop Plan):** The lead and their planning agent finalize the direction. The decision is marked as `Resolved`, and GitLoop parses the plan to spawn execution tasks and delegated child decisions.
2. **Release ("Put Back"):** The lead releases their claim due to context constraints or shifting priorities. The lock is removed, and the decision returns to the domain pool for any peer to claim.
3. **Dismiss ("Won't Do"):** The lead determines that the proposal is redundant, invalid, or out of scope. The decision is closed with a recorded explanation; no tasks or child decisions are created.

---

## 4. The Deliberation Session & The GitLoop Plan

### 4.1. The Planning Session

When a lead claims a decision, they launch an interactive deliberation session:

```bash
gitloop decision session #42

```

* **Read-Only Codebase Access:** The planning agent can inspect existing architecture, search usages, review schemas, and evaluate libraries, but it **cannot modify production code or write commits**.
* **Collaborative Exploration:** The lead debates options, models trade-offs, and drafts contracts alongside the agent.
* **Output:** The session finishes by compiling a structured specification: the **GitLoop Plan**.

### 4.2. Schema: The GitLoop Plan (`.gitloop/plans/decision-42.yml`)

```yaml
version: "1.0"
decision_id: 42
domain: "product"
title: "Multi-Tenant User Onboarding Flow"
status: "resolved"

summary: |
  Implement a 3-step progressive onboarding sequence. The initial route will collect
  workspace configurations, followed by an asynchronous team invite step.

architectural_contract: "specs/onboarding-contract.json"

# Decision Delegation (Dispatched to other human domain pools)
delegated_decisions:
  - domain: "design"
    title: "Onboarding Visual Pattern: Modal vs Dedicated View"
    context: "Product approved 3-step flow. Need layout tokens and responsive mobile specs."
    assigned_team: "design-leads"

  - domain: "backend"
    title: "Onboarding State Storage Engine"
    context: "Determine whether state is held in user session flags or a dedicated onboarding entity."
    assigned_team: "backend-leads"

# Immediate Execution Tasks (Dispatched to autonomous runner pool)
spawned_tasks:
  - domain: "frontend"
    title: "Scaffold onboarding route shell and state machine"
    allowed_paths:
      - "apps/web/src/routes/onboarding/**"
      - "packages/ui/src/components/stepper/**"
    acceptance_criteria:
      - "pnpm --filter web test"
      - "Route /onboarding renders without console errors"

  - domain: "devops"
    title: "Configure feature flag 'enable_new_onboarding' across staging environments"
    allowed_paths:
      - "infra/flags/**"
    acceptance_criteria:
      - "terraform plan passes with 1 addition"

```

---

## 5. Local Runner Engine: Worktrees & Concurrency

Execution tasks are never manually pulled by humans. Autonomous runners watch for tasks in `Ready` status and execute them concurrently.

### 5.1. Git Worktree Isolation

To allow simultaneous task execution without disk collisions or corrupted Git indexes, the runner uses **Git Worktrees**:

```
repo-root/
├── .git/
├── .gitloop/
│   ├── config.yml
│   └── workers/
│       ├── worker-1/  ──> Worktree on branch: gitloop/d42/t108-schema
│       └── worker-2/  ──> Worktree on branch: gitloop/d42/t109-routes
├── apps/
└── services/

```

* Each parallel worker runs inside its own isolated filesystem directory.
* The runner injects task constraints (`.gitloop/context.md`) containing the linked decision rationale, bounded file paths, and test commands into the worktree.
* The runner executes the developer's configured agent (Claude Code, Cursor CLI, Aider, or custom scripts).
* Once tests pass and paths are verified, the worker commits using the developer's local credentials/keys, pushes the branch, opens a PR, and prunes the worktree.

### 5.2. Local Runner Configuration (`~/.gitloop/config.yml`)

```yaml
identity:
  domain: "backend"                    # Domain for both decision inbox and task pool
  github_handle: "ilan"

runner:
  concurrency: 2                       # Max simultaneous background tasks
  worktree_dir: ".gitloop/workers"

  # The developer's preferred execution agent
  engine: "claude-code"
  exec_command: >
    claude --dangerously-skip-permissions \
           --prompt-file .gitloop/context.md

  # Pre-flight verification run inside the worktree before pushing
  pre_submit_checks:
    - "pnpm lint"
    - "pnpm test"

```

---

## 6. Developer CLI Operations: `gitloop start`

Running `gitloop start` launches the unified terminal control interface. It runs the **Decision Listener** and the **Concurrent Task Worker Pool** side-by-side.

```
┌─ [GitLoop] Domain: backend ── Concurrency: 2/2 Active ────────────────┐
│                                                                       │
│  ACTIVE RUNNERS:                                                      │
│  [Worker-1] Task #108: "Create UserProfile table"   [RUNNING: 3m 42s] │
│             ↳ Branch: gitloop/d42/t108 | Path: services/user/**       │
│  [Worker-2] Task #110: "Add auth refresh endpoint"  [TESTING: 0m 52s] │
│             ↳ Branch: gitloop/d42/t110 | Path: services/auth/**       │
│                                                                       │
├───────────────────────────────────────────────────────────────────────┤
│  🔔 OPEN DECISION POOL (1 Available)                                  │
│  #44 [backend]: "Database Strategy for Onboarding State"              │
│  Delegated from: Parent Decision #42 (@product-lead)                  │
│                                                                       │
│  Commands:                                                            │
│  [C] Claim Decision #44 & Launch Deliberation Session                 │
│  [A] Attach to Worker-1 Console                                       │
│  [L] Open Local Web HUD (http://localhost:4848)                       │
│  [Q] Graceful Shutdown                                                │
│                                                                       │
│  Select action: _                                                     │
└───────────────────────────────────────────────────────────────────────┘

```

---

## 7. Git Hygiene, CI/CD, and Version Tagging

### 7.1. Deterministic Branch Topology

* **Naming Standard:** `gitloop/d<decision_id>/t<task_id>-<slug>`
* **Drift Protection:** Prior to running pre-flight tests and pushing, the worker executes `git rebase origin/main`. If an upstream conflict is detected, the runner flags the task as blocked and alerts the user rather than forcing resolution.

### 7.2. Project CI Integration: The Dual Gate

Every PR opened by a GitLoop runner passes through two evaluation gates:

```
[ Runner PR Opened ]
         │
         ├── Gate 1: Standard Engineering CI
         │     ├── Unit / Integration Test Suites
         │     ├── Linter / Static Type Analysis
         │     └── Security / Vulnerability Scanners
         │
         └── Gate 2: GitLoop Governance Audit (`gitloop/audit`)
               ├── 1. Decision Lineage: PR links to an approved Decision ID
               ├── 2. Authority Check: Decision was approved by an authorized Org Team
               └── 3. Boundary Audit: PR file diff is strictly within `allowed_paths`

```

### 7.3. Releases as Native Decisions

Version promotions and tagging events are governed directly through the decision layer:

1. A **Release Decision** (e.g., `[Release]: Promote v2.4.0 to Production`) is assigned to `@org/release-leads`.
2. The lead uses a deliberation session to inspect the aggregated changelog, verify that all linked decisions are marked `Resolved`, and review security audit summaries.
3. Resolving the decision compiles a GitLoop Plan containing execution tasks to:
* Apply the Git tag `v2.4.0` to the target commit SHA.
* Generate release notes linked to parent decisions.
* Trigger the deployment pipeline via standard tag-push webhooks (`refs/tags/v*`).



---

## 8. Summary: The GitLoop Difference

| Dimension | Legacy Human-in-the-Loop | GitLoop (Human-on-the-Loop) |
| --- | --- | --- |
| **Human Focus** | Micro-prompting, copy-pasting code, reviewing routine syntax | High-level triage, architectural contracts, and trade-off decisions |
| **Work Unit** | Unstructured chat prompts and manual PR reviews | Machine tasks bounded by formal, verified GitLoop Plans |
| **Team Authority** | Unconstrained agents edit arbitrary paths; review deadlocks | Role-based **Decision Delegation** prevents cross-domain decision bleed |
| **Execution** | Tied to a single open IDE window | Headless, parallel local workers operating in sandboxed Git worktrees |
| **Tooling Freedom** | Locked into specific AI-native editors or cloud platforms | Universal: use any agent, IDE, skill set, and Git workflow |