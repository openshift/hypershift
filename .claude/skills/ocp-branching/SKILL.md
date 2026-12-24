---
name: ocp-branching
description: "Plan, track, and verify HyperShift OCP branching tasks for any OCP major.minor by following docs/content/contribute/branch-process.md. Use when asked to do, check, or resume OCP branching, release branch bring-up, or the branching checklist. Starts with a read-only inventory and stops for explicit confirmation before any change."
argument-hint: "<major.minor> [--resume]"
---

# OCP Branching

The canonical task list is [docs/content/contribute/branch-process.md](../../../docs/content/contribute/branch-process.md)
(published at <https://hypershift.pages.dev/contribute/branch-process/>). This skill adds a safe way to run that guide:
it establishes evidence, gates every write behind confirmation, and defines when a task counts as done. It does not
restate the guide's file-level instructions. Read the guide from the latest upstream `main` at the start of every
run and again on resume. The guide links back to this skill for discovery. With this skill already active, read or
reread the guide for its tasks and treat its link to this skill as reference only. Do not follow that link to
reload or re-invoke this skill, or paste another copy of it into context. On resume with this skill still in
context, reuse it. A genuinely fresh context, without this skill, may load it once through the normal skill
mechanism. When the guide adds, removes, or changes tasks, the guide wins. The inventory must include
every task the guide lists, including tasks that this skill does not name.

## Companion skills

This skill is the entry point and keeps the workflow, the rules, and the top-level approval and stop gates. Focused
companion skills hold the detailed procedures. Consult a companion only at the step that names it, by reading its
linked `SKILL.md` or loading it by name, and load only that one. Do not load them all up front. A companion may point
to a section of another companion. Load that one only when its step applies, never eagerly. Companions add detail and
grant nothing: they never approve a write or relax a rule or gate here, and they never re-invoke this skill while it
is active. A stop condition or limit inside a companion's step binds as much as one here. If a companion seems to
conflict with this skill, stop and ask.

| Companion | Consult it when |
|---|---|
| [`ocp-branching-task-checks`](../ocp-branching-task-checks/SKILL.md) | Phase 3: before you record a row's target, and for each task's evidence and validation checks (items 1–10) |
| [`ocp-branching-pr-linkage`](../ocp-branching-pr-linkage/SKILL.md) | Phase 3: recording a candidate PR's tracker linkage; Phase 4: title repairs; the candidate gate; Phase 5: applying a selected title repair |
| [`ocp-branching-tracker`](../ocp-branching-tracker/SKILL.md) | Phase 5: reusing or creating the tracker and linking artifacts; tracker reconciliation from Phase 3 onward |
| [`ocp-branching-testgrid-handoff`](../ocp-branching-testgrid-handoff/SKILL.md) | Only for TestGrid configuration in kubernetes/test-infra: discovery, plan, preparation, handoff, and resume |
| [`ocp-branching-closeout`](../ocp-branching-closeout/SKILL.md) | Phase 6: writing the report; Phase 7: the required canonical guide closeout |

## Rules

- **Read-only until confirmed.** Phases 1–4 only read: `git fetch`/`log`/`show`/`ls-remote`, GET-only `gh` and
  `gh api` calls, Jira searches, and CI, release controller, and TestGrid status. Do not create or edit Jira
  issues, comments, or links. Do not push branches or open, update, merge, or close PRs. Do not post Prow commands,
  rerun workflows, or trigger jobs. All of these wait until the user explicitly confirms the plan. Steps 1–4 of
  Phase 7 are read-only too.
- **Approval covers only the presented plan.** A new repository or branch, an added or dropped task, a different
  target version or branch, a new tracker, or any write that is not in the plan is a material change. Present the
  delta and get reapproval before acting on it.
- **Release branch cutting is a prerequisite, not a step.** Do not create, delete, or force-push an upstream release
  branch by default. The release branching coordination process owns branch existence. Act on a branch ref only if
  an authoritative process separately authorizes it and names the exact repository, branch, and source commit.
  Even then, act only after confirmation.
- **No duplicates.** Before you plan an issue or PR, search for an existing one, including closed issues and merged
  or closed PRs. Reuse existing items instead of creating new ones. Link a pre-existing PR to the tracker only
  after the user selects it and approves its exact title edit (see Phase 4), and the tracker's key is verified (see
  Phase 5).
- **The title key is the PR linking step.** Link a PR to the tracker by putting the verified tracker key in its title
  in the repository's title format. Where it is configured to, OpenShift CI's Jira integration then associates the PR
  with the tracker automatically. Do not add a separate manual tracker link for a PR, and do not remove existing
  tracker links. Report the title and the observed association separately (see `ocp-branching-pr-linkage`).
- **Tracker before writes.** Apart from the approved creation or reopening of the tracker itself, no write of any
  kind happens until the release tracker exists and its issue key has been verified live (see the tracker gate in
  Phase 5).
- **Candidates resolved before execution.** Apart from the writes that the candidate gate allows, branching
  execution does not start or resume until every existing candidate PR is either linked, as verified live, or
  explicitly discarded as invalid by the requester, or, only in a contributor-handoff target, explicitly accepted
  by the requester as a handoff item (see Candidate gate).
- **Upstream TestGrid is a contributor handoff.** For TestGrid configuration in kubernetes/test-infra, prepare and
  validate the change and hand it to the requester, who submits it upstream. Never open, modify, or comment on a PR
  there, or trigger its CI (see `ocp-branching-testgrid-handoff`).
- **Public content only.** PR titles, PR descriptions, PR comments and review replies, commit messages, and
  repository files must not contain private information. This includes internal schedules, chat excerpts,
  non-public Jira content, credentials, and internal hostnames. Reference Jira issues by key instead of copying
  their content. Link the canonical guide instead of copying it.
- **Follow the target repository's conventions** for every change: [AGENTS.md](../../../AGENTS.md),
  [CONTRIBUTING.md](../../../CONTRIBUTING.md) (Jira-prefixed PR titles), the `git-commit-format` skill, and the
  contributing guidance and `make` targets of each other repository involved (for example, openshift/release).
- **No automatic Jira state changes.** Do not reopen, close, transition, or assign Jira issues automatically.
- **Never guess people or versions.** An owner comes from the tracker assignee, the `OWNERS` files for the target
  paths, or the user. Otherwise, record the owner as unknown and ask.

## Inputs

- Target OCP version `X.Y` (required). Ask for it if it is missing. Do not infer it from the newest branch name.
  Phase 1 determines which release role (N or N-1) it names.
- Optional: a known tracker issue, owners, scope limits, or `--resume`.

## Phase 1 — Validate the release roles and branch mapping

Do not assume that the `X.Y` input, the newest branch, and the next version are related by name or by arithmetic.
Releases can overlap. More than one minor or major version can be in flight, version numbering can change across a
major version, and one OCP release can carry more than one version name (see the comments in
`support/supportedversion/version.go`). Define two release roles, and verify each one from its own evidence, owner,
and status:

- **N, the new development release:** the version that `main` moves to (`LatestSupportedVersion` and the guide's
  related tasks).
- **N-1, the just-finished release:** the release whose line was just cut, and its release branch. Creating that
  branch is a coordination prerequisite (see Rules), not a task for this skill.

Determine each role from the verified release ordering (release streams, the version comments, and branch evidence).
Never derive N-1 by subtracting from N, or either role from the newest branch name. Record which role the `X.Y` input
names. If it names neither role, stop and ask. Do not map it to a role yourself.

Keep three kinds of proof separate. None of them stands in for another:

- **Branch existence:** the release branch for N-1 exists, as the branch cut created it.
- **GA:** the `.0` release of N-1 (for example, `5.1.0` when N-1 is 5.1) is generally available, as public release
  channels or the release controller show.
- **Runtime proof:** the relevant payloads, jobs, checks, and dashboards were actually accepted or ran, observed
  live.

Before taking inventory, build an evidence-backed table:

| Role | OCP version(s) | HyperShift branch | Branch exists? | GA? | `LatestSupportedVersion` on `main` | CI release stream | Evidence |
|---|---|---|---|---|---|---|---|

Sources include the following:

- `git ls-remote --heads https://github.com/openshift/hypershift 'release-*'`
- `support/supportedversion/version.go` on `main` and on the relevant release branches
- base image tags in the repository's Dockerfiles (the `Containerfile.*` builds use their own base images and are
  not version evidence)
- the `openshift/hypershift` ci-operator configs in openshift/release (`ci-operator/config/openshift/hypershift/`)
  and the release streams that each branch consumes and promotes to
- release controller streams for both roles, and public release channels for GA

A source that lags because a guide task is still pending (for example, a version or image bump that has not merged
yet) is an inventory item, not ambiguity, and it does not decide either role. Stop the run and ask the user only when
the evidence conflicts on which branch or release stream corresponds to N, or when both roles resolve to the same
line. Do not pick one yourself. When the evidence for N-1 or its branch is missing or conflicts, stop only the task
that targets N-1 (item 9 in `ocp-branching-task-checks`): record it as **blocked** and ask in the Phase 4 open
questions. The N tasks continue. Record every version name that maps to the same release, because later phases search
with all of them.

## Phase 2 — Find the release tracker

Search Jira for a branching tracker that is specific to this branching (N and N-1). Include closed and resolved
issues, and use varied wording: every version name from Phase 1, the branch name, "branching", and "branch cut". Also
check the issues that prior branching PRs reference. A tracker filed under another name of the same release is for the
same version.

- **Exactly one match:** use it. If it is closed, ask whether to reopen it or to create a new tracker. Any link
  between the two follows the tracker gate in Phase 5.
- **Several candidates:** list them with their status and ask which one to use. Do not write anything.
- **No match:** plan to create one. Do not create it before confirmation.
- Never reuse a tracker that belongs to a different version.

## Phase 3 — Read-only inventory

For every task in the canonical guide, record one row:

| Task | Target | Repository / branch(es) | Prerequisites | Evidence (links) | Status | Owner | Next action | Validation |
|---|---|---|---|---|---|---|---|---|

Take each row's target (N, N-1, or cross-cutting) and its evidence and validation checks from
`ocp-branching-task-checks`. Those checks add to the guide's instructions and do not replace them. A task that the
guide adds later takes its target from its own text. If that text does not make the target clear, ask. The branch that
each task touches is the one that its evidence verifies, never one picked by name or by arithmetic.

Assign each status from evidence only:

- **verified**: merged in every target branch, and the named validation was observed passing. Cite the PR or commit
  and the check, run, or dashboard as evidence. Citing evidence does not link it to the tracker.
- **in progress**: an open PR exists, the change is merged but has no validation evidence yet, or the task is
  partially covered and no remaining branch makes it blocked or deferred (see below).
- **missing**: all prerequisites are met, and no implemented change and no open or merged PR covers the task. A
  closed, unmerged PR does not change this status.
- **blocked**: a prerequisite, an external dependency, or access is missing. Name the blocker and who can clear it.
  If you could not check something, mark it blocked and say what access is needed. Do not report it as done.
- **deferred**: intentionally postponed by a gate (for example, GA) or by a user decision. Record the trigger
  condition.

A task with several target branches gets exactly one status. When it is verified on some target branches but not on
others, it is partially covered: it is neither verified nor missing. Classify it from its remaining branches: blocked
if any remaining branch is blocked, otherwise deferred if a gate or a user decision postpones every remaining branch,
otherwise in progress, even when no PR exists yet for a remaining branch. Name the verified branches and each
remaining branch with its next action. Never report a partially covered task as covering every branch.

Search each target repository for pre-existing PRs that are relevant to a task, whether or not a Jira issue or the
tracker references them. Search open, merged, and closed PRs by target branch, version names, changed paths, and task
keywords. Every candidate found here, or later, enters the candidate gate (see Candidate gate). For each candidate,
record the following:

| PR URL | Current title | Task(s) | Actual coverage | Target branch | State | Validation evidence | Tracker linkage |
|---|---|---|---|---|---|---|---|

- **Actual coverage:** what the diff changes, compared with what the task requires. A title or label alone is not
  coverage.
- **Tracker linkage:** record one state from `ocp-branching-pr-linkage` (linked; title linked, association not
  verified; incomplete; not linked; unknown; or unsupported), checking the live title and the live tracker association
  separately. Mentions of the tracker in the PR body or comments, labels, bot comments, posted commands, and CI
  history are not evidence of either.

Use candidate PRs as evidence regardless of their linkage. Do not plan new work that duplicates what an open or merged
candidate already covers on the same target branch. A closed, unmerged PR is context only. For a task with no verified
target branch, if closed, unmerged PRs are the only PRs for unfinished work, classify the task as **missing** when the
prerequisites are met and nothing else covers it, and cite the closed PR. Do not reopen or replace it automatically.
Reopening it or opening a new PR is a planned write that needs approval. An open or merged PR without the named
validation is still **in progress**, not verified.

Compare the live tracker, its status section, and its links with this inventory, read-only, as the Compare step of
tracker reconciliation in `ocp-branching-tracker` describes.

## Phase 4 — Present the plan and stop

Present the following:

- the role table (N and N-1, with branch existence and GA), and the tracker decision. Runtime proof is reported for
  each inventory row.
- the tracker reconciliation: the stale, missing, and conflicting tracker entries, and the proposed tracker updates
  (see `ocp-branching-tracker`)
- the inventory table, with each row's target
- the exact list of proposed writes: each Jira create, link, or comment; each branch and PR with its repository, base
  branch, title, and target; and each CI trigger. Include "link each new PR, run, and dashboard to the tracker" as one
  class of write (for a PR, through the tracker key in its title), because those artifacts do not exist yet. That
  class covers only artifacts created under the approved plan. For each PR, include its review follow-through on its
  own branch as one class of write: replies to reviewers and validated in-scope fix pushes. Also include the
  monitoring approach, and list any monitoring setup that needs an external write as a write.
- the unlinked candidate PRs (not linked or incomplete), each with its exact title-only repair, mechanism, and
  expected association; the title conflict list; the PRs whose title is linked but whose association is not verified;
  and the PRs with unknown linkage, each presented as `ocp-branching-pr-linkage` describes. Ask explicitly which
  unlinked candidate PRs to link with their listed repairs.
- the order and dependencies of the writes. Discovery and proposing candidate links are read-only and come first.
  Every write, including each title edit, depends on the tracker gate in Phase 5. When the tracker is "to be
  created", show that every other write waits for the tracker to be created and its key to be verified.
- the candidate gate: its state and every unresolved candidate with its resolution path, and the candidates already
  discarded as invalid, with any reasons given, or accepted as handoff items
- the PR plan: which proposed PRs are independent, which depend on others or overlap with them (for example, the
  same files or branch), and the expected repository reviewers and approvers for each PR (from `OWNERS` files or
  the user, otherwise unknown)
- the contributor handoff items, as `ocp-branching-testgrid-handoff` describes
- the blocked items with their unblockers, and the deferred items with their triggers
- any open questions

Then **stop** and wait for explicit confirmation. Silence, a partial answer, or approval of a different plan is not
confirmation. Approval can be partial. In that case, execute only the approved items, and only those that the
candidate gate allows. Linking a pre-existing PR requires approval that names it. That means its URL or number, or an
explicit reference to the presented list of unlinked candidate PRs (for example, "link all PRs in the unlinked
candidate list with their listed repairs"). Such a reference covers only the PRs in that list as presented. It does
not cover PRs with unknown linkage, PRs in the title conflict list, or candidates found later. Naming a PR from the
presented list approves its presented repair and nothing else: the exact title edit by the presented mechanism. A
different title or mechanism needs new approval. A generic approval such as "approve all" or "go ahead" does not
authorize any pre-existing PR link or title edit. In that case, execute the other approved items that the candidate
gate allows, link or edit no pre-existing PR, and report the candidates as not approved. A PR that the user excludes
stays as it is: do not edit its title or link it, and report it as not approved. It stays unresolved for the candidate
gate unless the requester discards it as invalid (see Candidate gate).

## Candidate gate

Before starting branching execution, and again before resuming it, resolve every existing candidate PR from Phase 3.
The exact resolutions, what does not resolve a candidate, and how to present each unresolved candidate with one
resolution path are in `ocp-branching-pr-linkage`; consult it before deciding any candidate. In summary, only three
outcomes resolve a candidate: **linked**, as verified live; **discarded as invalid** by the requester, who names the
PR (an explicit rejection of the named PR as unrelated to the branching work, or to every task it was presented for,
is such a discard, and no reason is required); or, only in a contributor-handoff target, **accepted as a handoff
item** by the requester. Nothing else resolves it, including silence, plan approval alone, an exclusion without the
invalid disposition, a posted comment, or an existing manual tracker link alone. A discard or acceptance carries over
only from this conversation or from the user, never from the tracker's status section. The gate covers only
pre-existing candidate PRs, not PRs that the approved plan would open, and it passes when every required search ran
successfully and found no candidates. Record that no candidates were found and which searches were run. If any search
could not run, the gate is blocked. Name the access needed.

While any candidate is unresolved, only the following may proceed. Each write among them needs its own approval and
follows the tracker gate in Phase 5:

- read-only planning and verification, including live rechecks and association readback
- the approved creation or reopening of the tracker
- the approved title repairs that are needed to clear the gate
- for unresolved candidates only, approved association triggers (for example, a `/jira refresh` comment) and approved
  handoff requests to a PR's author or a repository maintainer, each a separate write

Every other write waits, including new PRs, links to other artifacts, tracker status updates, comments, CI
triggers, review follow-through writes, and docs closeout writes. Report reconciliation as pending until the gate
passes. Recheck the gate live at the start of execution, on resume, before each further write outside the allowed
set, before reporting completion in Phase 6 or Phase 7, and whenever a new candidate is found. If the gate no longer
holds, stop the other writes and present the unresolved candidates.

## Phase 5 — Execute the approved items

- Execute only after the candidate gate passes, apart from the writes that the gate allows (see Candidate gate).
- Immediately before each write, recheck the live state. Someone else might have done the work, a PR might now
  exist, or the mapping might have changed. If the state differs materially from the approved plan, stop and ask
  for reapproval.
- **Tracker:** reuse the tracker chosen in Phase 2, or create one only if creating it was approved, exactly as
  `ocp-branching-tracker` describes (live re-read, duplicate search immediately before creating, the `groomed` label
  in the create request, read-back). If the duplicate search does not allow you to proceed, stop and ask.
- **Tracker gate:** apart from the approved creation or reopening of the tracker itself, make no write until the
  tracker exists and its issue key has been verified live. This covers every link (to pre-existing PRs, Jira issues,
  CI artifacts, or new artifacts), every PR title edit, every comment that lists items to link, and every other
  planned write. If the tracker is missing, ambiguous, or inaccessible, or if its creation or verification fails,
  report linking and the writes that wait on the gate as **blocked**, and make none of them. Do not use a
  placeholder key. Passing the gate does not authorize any write by itself. Each write still needs the approval or
  selection described in Phase 4 and below.
- At the start of execution, once the tracker gate and the candidate gate pass, reconcile the tracker, and link the
  approved artifacts, as `ocp-branching-tracker` describes. All tracker writes go through one writer, one at a time.
- **Repairing a selected pre-existing PR's title:** apply only the approved title-only repair, following the steps in
  `ocp-branching-pr-linkage`. If the live title differs from the one presented, stop and ask. If the approved
  mechanism is no longer available, hand off. Never switch mechanisms without approval, and never work around a
  denial.
- **Contributor handoff:** handle the approved handoff items as `ocp-branching-testgrid-handoff` describes, not with
  the PR rules below.
- **PRs:** put one logical change in each PR for each repository and branch. Open each new PR with the verified
  tracker key in its title from creation, in the repository's title format (for example, `<TRACKER-KEY>: <subject>`,
  as CONTRIBUTING.md requires). Never open it with `NO-JIRA` or without a key and rename it later. Reference only the
  verified tracker key in the description and commit messages, where the repository's conventions allow keys there.
  Link the canonical guide, and include only public information. OpenShift CI's Jira integration reads the key in a PR
  title (see the `jira/valid-reference` label in CONTRIBUTING.md) and, where configured, associates the PR with that
  issue. Treat opening such a PR as a link write. If the tracker gate has not passed, do not open it. Report it as
  blocked, or ask. After opening it, report its URL and run the full checkpoint that `ocp-branching-tracker`
  describes, rechecking the association as step 5 of Repairing a selected PR's title in `ocp-branching-pr-linkage`
  describes, without adding a manual link. Push to your fork unless the repository's process says otherwise.
- **Parallel PRs:** independent approved PRs may proceed in parallel once their prerequisites, including the tracker
  gate and the candidate gate, are met. Sequence PRs that depend on or overlap with each other. Recheck for an
  existing PR before opening each one, so that no duplicate is opened. All tracker writes go through one writer, one
  at a time (see `ocp-branching-tracker`).
- **Review follow-through:** the agent that opens a branching PR owns its follow-through through merge and until
  the task is verified. This is separate from the repository's reviewers and approvers. Their decisions are not
  replaced.
  - Register or arrange ongoing monitoring with supported facilities, within the approved scope, as Waiting in
    `ocp-branching-tracker` describes. Never claim that monitoring is active when it is not.
  - Triage actionable feedback and respond to reviewers. Validate in-scope fixes and push them in batches. Track
    required checks and merge blockers. Escalate decisions, out-of-scope requests, and limitations to the user
    instead of silently dropping ownership.
  - If monitoring is unavailable or ownership must move, record an explicit handoff that gives the PR's state,
    its blocker, the next action, and the new owner if known.
  - Owning follow-through does not grant permission to approve, bypass required checks, reviews, or other merge controls
    (including approval or merge commands and labels), trigger CI that is not in the plan, merge, or expand scope.
  - A merged PR still needs any post-merge validation named for its task before the task is verified. Merge and
    task verification do not replace the tracker, link, or closeout requirements in Phase 6.
  - A PR closed without merge is a terminal outcome, not completion. Do not reopen or replace it automatically.
    Report it, and classify the task as Phase 3 describes.
  - Finding or linking an existing PR opened by someone else does not transfer its ownership.
  - The agent does not own the follow-through for a contributor handoff. The requester does.

## Phase 6 — Verify and report

A task is complete only when it is **verified** as defined in Phase 3, against its own target: the runtime proof must
be for the branches and lines that the row's evidence verifies. Task verification depends on implementation and
validation evidence, not on tracker link status. Tracker linkage is reported separately. The branching work as a
whole is complete only when every task is verified, tracker linkage is complete, the tracker status is reconciled with
no unresolved discrepancy, the candidate gate holds when rechecked live, and the docs closeout in Phase 7 is complete.
An opened PR is still in progress. Report every task, with its target, including tasks that were not approved or not
executed, in exactly one of these status groups: Verified, In progress, Missing, Blocked, or Deferred. Then report the
tracker, any contributor handoff, the candidate gate, and guide drift. The required contents of each part are in
`ocp-branching-closeout`.

## Phase 7 — Closeout: keep the canonical guide current

This phase is required before the branching work is declared complete. Start it once the Phase 6 report exists, even
while tasks are still in progress, blocked, or deferred. Follow `ocp-branching-closeout`: compare the inventory and
evidence with the current guide on upstream `main`, classify and draft each canonical gap, and propose the docs scope
read-only. Any docs write needs explicit approval that names that docs scope, unless that exact docs PR was already in
the approved plan, and follows the Phase 5 rules. Report exactly one outcome: **Complete, updated** (at least one
acknowledged gap exists, and every acknowledged gap has an approved update verified on upstream `main`), **Complete,
no gaps** (a full comparison found none, recorded with its evidence), or **Not complete**. Any acknowledged gap
without a verified update on upstream `main` keeps the outcome Not complete, even when updates for other gaps are
verified. Updating these skills or reporting drift does not replace updating the canonical guide.

## Resume

On resume, or in a new session, do the following:

1. Re-read the guide.
2. Redo Phases 1–3 from the live state, including the release roles and each row's target. If N or N-1, or a row's
   target, changed, treat it as a material change and ask for reapproval. Also redo the tracker search, the existing
   tracker links, each PR's live title and association, and the search for candidate PRs. Do not trust earlier
   reports. Present any newly found candidates for selection, and recheck the candidate gate live before any write
   that it does not allow. PRs created under the last approved plan stay in the new-work class and are not candidates.
   Recheck the closeout state in Phase 7 from live state, including any docs PR and the canonical source on upstream
   `main`. Run the tracker reconciliation comparison. Recheck the review state and any handoff of each PR opened under
   the approved plan. Do not assume that monitoring from an earlier session is still active. Confirm it, re-arrange it
   within the approved scope, or record a handoff. Recheck each contributor handoff item as the Resume section of
   `ocp-branching-testgrid-handoff` describes, read-only, and treat a change in N, the dashboard inventory, or the
   selected jobs as a material change that needs reapproval.
3. Compare the results with the last approved plan. That plan comes from this conversation or from the user. Do not
   store it with a write. If it is unavailable, treat the run as fresh and require full approval.
4. If the scope changed materially, ask for reapproval.

Writes that were approved but not yet executed stay approved only while the live state and the scope are unchanged.
