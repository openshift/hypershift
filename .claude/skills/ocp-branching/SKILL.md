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
  tracker links. Report the title and the observed association separately (see Phase 3).
- **Tracker before writes.** Apart from the approved creation or reopening of the tracker itself, no write of any
  kind happens until the release tracker exists and its issue key has been verified live (see the tracker gate in
  Phase 5).
- **Candidates resolved before execution.** Apart from the writes that the candidate gate allows, branching
  execution does not start or resume until every existing candidate PR is either linked, as verified live, or
  explicitly discarded as invalid by the requester, or, only in a contributor-handoff target, explicitly accepted
  by the requester as a handoff item (see Candidate gate).
- **Upstream TestGrid is a contributor handoff.** For TestGrid configuration in kubernetes/test-infra, prepare and
  validate the change and hand it to the requester, who submits it upstream. Never open, modify, or comment on a PR
  there, or trigger its CI (see Upstream contributor handoff).
- **Public content only.** PR titles, PR descriptions, PR comments and review replies, commit messages, and
  repository files must not contain private information. This includes internal schedules, chat excerpts,
  non-public Jira content, credentials, and internal hostnames. Reference Jira issues by key instead of copying
  their content. Link the canonical guide instead of copying it.
- **Follow the target repository's conventions** for every change: [AGENTS.md](../../../AGENTS.md),
  [CONTRIBUTING.md](../../../CONTRIBUTING.md) (Jira-prefixed PR titles), the `git-commit-format` skill, and the
  contributing guidance and `make` targets of each other repository involved (for example, openshift/release).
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
that targets N-1 (item 9 in Phase 3): record it as **blocked** and ask in the Phase 4 open questions. The N tasks
continue. Record every version name that maps to the same release, because later phases search with all of them.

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

Record each row's target, using the roles from Phase 1. The guide's tasks map as follows. A task that the guide adds
later takes its target from its own text. If that text does not make the target clear, ask.

- **N:** the supported version and its tests, the base images, the Renovate branch lists, the selected GitHub Actions
  envtests, the N-focused release CI in openshift/release (Test Platform step registry settings and the test image
  reuse from `main`), the node pool skew matrix and release inputs, the OLM catalog image version check, and TestGrid
  (a contributor handoff). An N row can change `main`, the newly cut release branch, or both. Take each branch from
  the row's evidence.
- **N-1:** the ROSA and ARO HCP upgrade-from-.0 periodics, inventoried, prepared, and opened for review at the branch
  cut, and enabled after the N-1 `.0` release is GA.
- **Cross-cutting:** the role selection in Phase 1, the runtime proof for every task, and the docs closeout in
  Phase 7.

An older version line that an N task consumes as an input, such as a lower NodePool skew level or a previous-release
upgrade baseline, belongs to that task as an input. It is not a retarget. Preserve those inputs, and preserve the
branch-specific exceptions that the guide states and the evidence verifies (for example, tests that the guide keeps
on an older matrix). The branch that each task touches is the one that its evidence verifies, never one picked by
name or by arithmetic.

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
- **Tracker linkage:** check two things live and keep them apart. The **title** is linked when the live PR title
  carries the verified tracker key in the repository's title format (for example, `<TRACKER-KEY>: <subject>`, as
  CONTRIBUTING.md describes, or a comma-separated list such as `<OTHER-KEY>,<TRACKER-KEY>: <subject>`, as the
  [OpenShift CI Jira integration](https://github.com/openshift/ci-docs/blob/main/content/en/architecture/jira.md)
  describes). The **association** is an entry in the live tracker's links (a remote, web, or issue link) whose URL
  matches the PR's URL: present, absent, or not observable (you cannot read the tracker's links). Its source does not
  matter, and you need not determine it. A URL in the tracker's description, comments, or status section is not an
  entry. Then record one state:
  - **linked:** the title is linked and the association is present.
  - **title linked, association not verified:** the title is linked, and the association is absent or not
    observable. Record which. This is not a title failure. Do not add a manual link to fill the gap.
  - **incomplete:** the tracker already has an entry for the PR's URL (an explicit link or an earlier association),
    but the title lacks the verified key, for example because it has `NO-JIRA` or no key. An incomplete PR is a
    candidate for an approved title repair (see Phase 4). It is not unknown. The existing entry does not prove that
    the title changed or that the integration ran. Once the live title carries the verified key, that entry satisfies
    the association check. If you cannot tell whether the integration created or updated it, do not claim that it did,
    and do not require evidence that it changed after the title change.
  - **not linked:** the title lacks the verified key and the tracker has no entry for the PR's URL. When no tracker
    exists yet, every PR is not linked. When the title lacks the key but you cannot read the tracker's links, record
    "not linked or incomplete (tracker entry not observable)". The PR is still a candidate for an approved title
    repair, because the repair does not depend on the tracker entry.
  - **unknown:** you cannot read the PR title.
  - **unsupported:** the PR is in a contributor-handoff target, where title-key linking is not assumed or required
    for this workflow (see Upstream contributor handoff). Report it separately, with any tracker association that
    evidence actually shows. It does not count toward tracker linkage.

  A mention of the tracker in the PR description or comments does not link the title. Labels such as
  `jira/valid-reference`, bot comments, posted commands, and CI history are not evidence of either the title or the
  association. Record any other Jira key in the title, because Phase 4 must preserve it or surface it.

Use candidate PRs as evidence regardless of their linkage. Do not plan new work that duplicates what an open or merged
candidate already covers on the same target branch. A closed, unmerged PR is context only. For a task with no verified
target branch, if closed, unmerged PRs are the only PRs for unfinished work, classify the task as **missing** when the
prerequisites are met and nothing else covers it, and cite the closed PR. Do not reopen or replace it automatically.
Reopening it or opening a new PR is a planned write that needs approval. An open or merged PR without the named
validation is still **in progress**, not verified.

The following checks add evidence and validation to the guide's tasks. They do not replace the guide's instructions:

1. **Accepted nightly readiness (N).** For N, count the accepted nightly payloads on the release controller and check
   whether the supported version change has merged and whether the node pool matrices and release inputs match N (see
   item 7). Compare all three with the guide's payload-blocking warning. Report whether HyperShift jobs currently fail
   or block payloads for N.
2. **Supported version and tests (N).** Compare `LatestSupportedVersion` and its test contract with the guide. Also
   check the other per-version tables and constants in the same file. Then search the repository for code and tests
   that depend on the previous latest version, such as e2e version constants and controller tests, and include the
   dependents that must change with it. Report dependents that the guide does not list as guide drift. Validate with
   the affected packages' tests (at least `go test ./support/supportedversion/...`), `make verify`, the PR's CI, and
   the merge.
3. **Image updates (N, conditional).** The guide updates base images only if they are available at branching. For each
   Dockerfile that the guide's example PR covers, check each build stage (builder and runtime) separately. Before you
   plan a bump, confirm that the target tag exists, for example with `skopeo inspect` or `skopeo list-tags`. If the
   tag is not published yet, mark that stage **deferred** until it exists. If the registry cannot be queried, mark the
   stage **blocked** and say what access is needed. Do not mark it deferred. The `cpo-containerfiles-in-sync` hook
   ignores `FROM` lines, so a base image bump does not require matching `Containerfile.*` changes. `Containerfile.*`
   files and separately built images, such as the GitHub Actions runner image, `contrib/` images, and test-only
   Dockerfiles, are out of scope unless the guide or their owners say otherwise. Validate with image builds in PR CI.
4. **Renovate and end of life (N).** Add the release branch that the guide's task names, as its evidence verifies, to
   every branch list that the guide names, and to any other release branch list in the file. Use the keys that the
   current `renovate.json` actually uses. If the guide's example uses an older schema, report the drift instead of
   reintroducing old keys. Remove a branch only when an authoritative public source shows it has reached end of life
   (see [versioning-support.md](../../../docs/content/reference/versioning-support.md) and the Red Hat lifecycle
   policy). Otherwise, mark the removal **deferred** and ask. Validate that the file is valid JSON (use Renovate's
   config validator if it is available). After the merge, Renovate PRs or dashboard entries for the branch appear.
5. **GitHub Actions on both branches (N, selected envtests).** Follow the guide's steps, and do not enable every
   workflow. If the guide states an explicit decision for this release branch, that decision selects the workflows for
   that release. Include every workflow it names and its matrix requirements. For example, for `release-5.0` the guide
   selects both the OCP and the vanilla Kubernetes envtests and requires the matching matrix entries. Do not apply one
   release's decision to another release. Where the guide does not decide, get an explicit decision on which workflows
   to enable. Do not enable workflows outside the selection. A decision in the guide selects workflows but does not
   approve the writes. Include them in the plan. Update the selected caller workflows and their reusable workflows on
   both `main` and the release branch, and keep the release branch's job configuration, such as matrices, aligned as
   the guide requires. The bootstrap PR into the release branch does not report the new checks. That is expected, and
   it does not count as verification. Verify afterward by following the guide: check the expected PR checks on a
   synchronized or test PR against the release branch, and check post-merge runs on the release branch. Opening a test
   PR and synchronizing an existing PR are both writes, so include them in the plan. Never push to another author's
   branch without that author's consent. Watching a PR that its author updates is read-only. Lint workflow changes
   with `actionlint` (configured in `.actionlint.yaml`).
6. **Test Platform step registry and main image reuse (openshift/release, N).** Test Platform makes the bulk branching
   changes. Verify the HyperShift-specific, version-dependent settings that its automation does not know about.
   Compare them with the previous branch's configuration and the guide's example PRs. Confirm that the release branch
   configuration reuses the operator and e2e test images from `main`, as the guide's listed changes describe. Validate
   with openshift/release's own generation and check targets, and with rehearsals that follow that repository's
   policy. Requesting a rehearsal is a CI trigger, so include it in the plan.
7. **Node pool skew matrix and release inputs (openshift/release, N).** Follow the guide's search for every pinned
   NodePool release and every release input in the HyperShift ci-operator configs. Size each file's matrix for the
   HostedCluster version that the file actually runs, confirmed from evidence. Derive its NodePool lines from the
   supported skew in `support/supportedversion/version.go` and the e2e expectations, using the verified version
   ordering rather than arithmetic, including across a major version change. Those older lines are inputs, not
   retargets. Keep the configurations that the guide says to leave alone, and keep every previous-release input that a
   job consumes as an upgrade baseline. Remove a release input only when nothing consumes it, as the guide describes.
   Validate with openshift/release's generation and check targets (a `relative` change must leave
   `make ci-operator-config` without a diff) and with rehearsals that follow that repository's policy. Payload
   readiness for N follows item 1. Resolving a stream deadlock needs the owning team, as the guide describes. It is
   not an edit for this skill to make.
8. **TestGrid (contributor handoff, N).** The guide adds the new OCP version's tests to TestGrid, so this task targets
   N, the new development release, not N-1. Take N from the Phase 1 table. A source that lags behind a pending task,
   such as a constant that the N bump has not changed yet, stays an inventory item and does not decide the role. Then
   build the dashboard inventory for N: the public periodic jobs for N that belong on the dashboards in the files that
   the guide's example PR touches. Present it in the plan for approval. Other CI jobs, such as presubmits or jobs
   outside those dashboards, are not part of it and never hold this task. A job in the inventory qualifies when its
   definition is active in the public CI job configuration for N (for example, in openshift/release) and it has at
   least one public run. Record both as evidence for each job. If no inventory job qualifies yet, record only TestGrid
   as **blocked** on the prerequisite "N dashboard jobs defined with public results", and plan no TestGrid write. This
   blocks no other task. Name each inventory job that is defined but has no public results yet. It is not selected
   until it has a public run, and the task is not verified while such a job is outstanding. When those jobs are the
   only remaining work, classify the task as **blocked** on the same prerequisite and name them. Otherwise, classify
   it from the rest of the work. An empty selection is never verified. Check that dashboards for the selected jobs
   exist in the files that the guide's example PR touches, and discover existing PRs and branches as Upstream
   contributor handoff describes. After the merge and the public deployment, verify that the dashboards show results
   for the selected jobs. Only then is the task verified. A TestGrid gap for an older line, such as an earlier release
   whose dashboards were never added, is separate catch-up scope. Report it as a separate observation. Do not switch
   this task's target to it or combine the two changes unless the requester explicitly approves that separate scope.
   If the guide's wording does not name N, record that as guide drift for Phase 7.
9. **Upgrade-from-.0 periodics for ROSA and ARO HCP (N-1).** These jobs target N-1, the just-cut release (for example,
   N-1 is 5.1 when N is 5.2). The guide's `4.Y` placeholders stand for N-1, for any major version. Below, "the `.0`
   release" means the first release of the N-1 line (for example, `5.1.0`), whether or not it is GA yet. Preparing and
   opening the change is separate from enabling the jobs. The guide's timing, which adds the jobs once the version is
   GA, governs enabling them. Work each platform through these stages:
   - **Inventory at the branch cut (read-only).** Find each platform's job in the public repositories that define it:
     the ci-operator configuration that the guide names (under `ci-operator/config/openshift/hypershift/`), the
     generated periodic job (under `ci-operator/jobs/openshift/hypershift/`), the `releases` entries that resolve its
     source and target, and the step that passes them to the upgrade test (the guide's `TestUpgradeControlPlane`,
     which reads the previous and latest release images). Search for candidate PRs, open, merged, and closed. Count
     only exact coverage, judged by the configured selectors: an N-1 job on that platform whose source selects the
     `.0` release and whose target selects a strictly later release of the same N-1 line. Whether those releases
     resolve yet is an activation condition, not a coverage question. A job for another minor, a minor-upgrade job, a
     source or target taken from a nightly or CI stream, a target pinned to, or configured as, its source, or a source
     left unset (the e2e options then default it to the target) is not coverage. Reuse exact coverage, including an
     open or merged candidate PR that provides it, and do not duplicate it.
   - **Prepare.** For each platform that has neither exact coverage nor an open or merged candidate PR providing it,
     after plan approval, start from the prior version's job configuration as a template. Change the release selectors
     that choose the source and the target: the source is the `.0` release, and the target is a strictly later release
     of the same N-1 line, both from released payloads (for example, a release channel), never from a nightly or CI
     stream. Keep the template's other validated inputs unless evidence shows that they must change for N-1. Validate
     with openshift/release's generation and check targets. A rehearsal is a CI trigger that needs plan approval, and
     it proves the upgrade only once the activation conditions hold.
   - **Open for review.** Open the PR at the branch cut when the plan authorizes it. While an activation condition or
     an applicable validation is still missing, open it as a draft whose description states those conditions. If they
     already hold and the validation has passed, open it ready for review. Marking a draft ready for review later is a
     planned conditional write: list it in the Phase 4 plan, and recheck the conditions live immediately before it.
     The repository's reviewers and approvers decide the merge.
   - **Activation conditions.** The jobs may be enabled only when the `.0` release is GA, as public release channels
     or the release controller show, the `.0` payload can be consumed, and the job's target resolves to a strictly
     later same-line release. If you cannot read the GA evidence, record the platform as **blocked** on that evidence
     and hand off to the requester to confirm the milestone. Do not infer GA from plans or dates. If the `.0` payload
     cannot be consumed after GA, record the platform as **blocked** and say why. Never enable a job whose target
     resolves to its source, because an upgrade from the `.0` release to itself proves nothing.
   - **Complete.** Verify each platform separately, from a periodic run after the jobs are enabled. The run proves the
     upgrade only when its results show all of the following: `TestUpgradeControlPlane` ran and passed, and was not
     skipped; the run shows that the hosted cluster started on the `.0` release and finished on a strictly later
     release of the same N-1 line, taken from versions rather than image digests (for example, the test's
     starting-version log, the HostedCluster version history, or the job's release-resolution artifacts); its control
     plane rollout steps passed; and `EnsureMachineDeploymentGeneration` passed, which shows that no NodePool rolled
     out. Link that run as runtime evidence. A failed, skipped, or same-image run does not complete the platform.
     Report it with its link, and keep the platform in progress, or blocked when an external fix is needed. The task
     is verified only when both platforms are done.

   GA, a consumable `.0` payload, and a strictly later same-line target are activation conditions, not prerequisites,
   so do not mark this task deferred for GA. A platform with no exact coverage and no open or merged PR is missing.
   Combine the platforms into one task status and name each platform's state: verified when both platforms are done;
   otherwise blocked if any platform is blocked; otherwise in progress if any platform is done or has an open or
   merged PR without its runtime evidence; otherwise missing (no platform has coverage).

   If you notice that an older GA version also lacks these periodics, report it as a separate observation outside this
   branching. It gets no row, target, or planned write here, and it is worked only if the requester explicitly
   approves that separate scope.
10. **OLM catalog image versions (N, verification).** Whenever this branching changes the latest supported version
    (item 2), audit the OLM catalog image selection as the guide describes. In `support/catalogs/images.go`, check
    that the catalog version cap fits N and does not select another major version's catalog images unintentionally.
    Check that the fallback, which only lowers the minor version within the capped major version and tries a limited
    number of versions, still works when the cap sits near the start of a major version, and remember that guest
    catalog placement skips the registry check, so the tag at the capped version must exist. Confirm that the catalog
    tags the code should select exist in the registry, and that `support/catalogs/images_test.go` covers both the
    matching tag and the missing tag with its fallback. This is a verification step. It is not an automatic code
    change, and it does not block the branching on its own. With no defect, the row is verified once you record the
    audit evidence: the checked commit of those files, the registry tag lookups, and the test run. If the registry
    cannot be queried, mark the row blocked and name the access needed, as in item 3. If the audit finds a defect,
    search for an existing bug or backport issue first, and plan filing a new one as a Phase 4 write. The row is then
    verified once the evidence is recorded and the issue is filed or reused. It becomes a dependency of the branching
    work, and the row is blocked on it, only when the release owners explicitly decide that it blocks release
    readiness.

## Phase 4 — Present the plan and stop

Present the following:

- the role table (N and N-1, with branch existence and GA), and the tracker decision. Runtime proof is reported for
  each inventory row.
- the tracker reconciliation: the stale, missing, and conflicting tracker entries, and the proposed tracker updates
  (see Tracker reconciliation)
- the inventory table, with each row's target
- the exact list of proposed writes: each Jira create, link, or comment; each branch and PR with its repository, base
  branch, title, and target; and each CI trigger. Include "link each new PR, run, and dashboard to the tracker" as one
  class of write (for a PR, through the tracker key in its title), because those artifacts do not exist yet. That
  class covers only artifacts created under the approved plan. For each PR, include its review follow-through on its
  own branch as one class of write: replies to reviewers and validated in-scope fix pushes. Also include the
  monitoring approach, and list any monitoring setup that needs an external write as a write.
- the unlinked candidate PRs, whose linkage is not linked or incomplete: each PR URL, its task and actual coverage,
  its linkage state and PR state (open, merged, or closed), any existing tracker entry for its URL, and the proposed
  tracker (an existing key, or "to be created"). For each PR, list the exact title-only repair:
  - **Title edit:** the current title and the exact proposed title. Replace the `NO-JIRA:` prefix, including its
    colon, with `<TRACKER-KEY>:` and keep the rest of the title, including the technical subject, unchanged. When
    the title has no prefix, prepend `<TRACKER-KEY>:` and a space. When the tracker is "to be created",
    `<TRACKER-KEY>` stays a placeholder that is filled only with the verified key.
  - **Mechanism:** one of the following, and only where it is available for this PR:
    - an authorized title edit by an identity that the repository's permissions and policy allow to edit the title
    - a standalone `/retitle <new-title>` comment, which contains only that command, where the repository's Prow
      plugin configuration enables the
      [retitle plugin](https://github.com/kubernetes-sigs/prow/tree/main/pkg/plugins/retitle), the PR's state is
      supported (the plugin acts on a closed or merged PR only when `allow_closed_issues` is configured), and the
      acting identity is trusted by the plugin (for example, a repository collaborator) and allowed by policy to
      post it. The new title must not contain GitHub's issue-closing keywords, which the plugin rejects.

    If no mechanism is available, plan a handoff of the exact title to the PR's author or a repository maintainer.
  - **Expected association:** whether the integration is expected to associate the PR after the title change. For
    a PR that is already merged or closed, the integration might not act on a title change, so mark the
    association as "to be checked", not expected. No manual tracker link is planned. An existing tracker entry for
    the URL stays as it is.

  Never strip another Jira key from a title. If a title carries another legitimate key, propose adding the tracker
  key after the existing keys only where the repository's title format accepts more than one key. Do not propose a
  repair for a PR when the title already has another legitimate key and the format accepts only one, when the
  repository's title policy does not allow the edit (for example, the branch requires a different kind of key), or
  when an existing key in the title is ambiguous (for example, it cannot be verified or might belong to another
  release). Put that PR in the **title conflict list** instead, with what is needed to resolve the conflict, and
  keep presenting the rest of the plan. Do not edit or link a PR in that list, even if the user names it, until the
  conflict is resolved and a repair is presented and approved. Ask explicitly which of the unlinked candidate PRs to
  link with their listed repairs. List PRs whose title is linked but whose association is not verified separately,
  with the association state. They need no title edit and no manual link. Any further trigger for them, such as a
  `/jira refresh` comment, is a separate write that needs its own approval. PRs with unknown linkage go in another
  separate list, with the access needed to resolve them. Do not link or edit those PRs until their linkage is known
  and the user selects them.
- the order and dependencies of the writes. Discovery and proposing candidate links are read-only and come first.
  Every write, including each title edit, depends on the tracker gate in Phase 5. When the tracker is "to be
  created", show that every other write waits for the tracker to be created and its key to be verified.
- the candidate gate: its state and every unresolved candidate, presented as Candidate gate describes, and the
  candidates already discarded as invalid, with any reasons given, or accepted as handoff items
- the PR plan: which proposed PRs are independent, which depend on others or overlap with them (for example, the
  same files or branch), and the expected repository reviewers and approvers for each PR (from `OWNERS` files or
  the user, otherwise unknown)
- the contributor handoff items, as Upstream contributor handoff describes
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

Before starting branching execution, and again before resuming it, resolve every existing candidate PR from Phase 3
in one of the following ways. Until then, only the writes listed below that the gate allows may proceed.

- **Linked:** its tracker linkage is **linked** as Phase 3 defines, checked live. The live title carries the verified
  tracker key, and the live tracker's links include an entry whose URL matches the PR. A readback by an identified
  person with tracker access counts. Record who checked, when, and what they saw. An unsupported claim does not count.
- **Discarded as invalid:** the requester explicitly discarded that PR as an invalid candidate and named it by URL, or
  by repository and number. An explicit rejection of the named PR as unrelated to the branching work, or to every task
  it was presented for, is such a discard. That explicit discard is enough. Record the PR and when the decision was
  given, and record the reason if the requester gives one. Do not require a reason, and do not ask a follow-up
  question only to get one. A discarded PR is not edited or linked, is not presented for repair again, and is reported
  with its reason, if any. A discard carries over to a resumed or new session only from this conversation or from the
  user, like the approved plan, never from the tracker's status section. If the PR's live state changes materially
  (for example, it is reopened, gets new commits, or its title changes), present it again.
- **Accepted as a handoff item:** only for a candidate in a contributor-handoff target (see Upstream contributor
  handoff), the requester explicitly accepts that PR, named by URL, or by repository and number, as an existing
  handoff item. Record its linkage as unsupported. It is not edited, linked, or taken over, and it is reported with
  its state, coverage, and owner. Like a discard, the acceptance carries over only from this conversation or from the
  user, and a material change in the PR's live state means presenting it again.

Nothing else resolves a candidate. Silence, approval of the plan or scope alone, a disposition that covers only some
candidates, an exclusion without the invalid disposition, a posted `/retitle` or other comment, an existing manual
tracker link alone, and an association that is absent, inaccessible, or cannot be verified all leave it unresolved.
Task verification does not resolve a candidate, and a resolved candidate does not verify a task.

The gate covers only pre-existing candidate PRs. PRs that the approved plan would open do not exist yet. They are new
work, not candidates, and never prerequisites of the gate. The gate does not wait on task verification, on Phase 6 or
Phase 7, or on any write other than the ones it allows, so it cannot depend on itself. When every required search ran
successfully and found no candidates, the gate passes. Record that no candidates were found and which searches were
run. If any search could not run, the gate is blocked. Name the access needed.

While any candidate is unresolved, only the following may proceed. Each write among them needs its own approval and
follows the tracker gate in Phase 5:

- read-only planning and verification, including live rechecks and association readback
- the approved creation or reopening of the tracker
- the approved title repairs (see Phase 5) that are needed to clear the gate
- for unresolved candidates only, approved association triggers (for example, a `/jira refresh` comment) and approved
  handoff requests to a PR's author or a repository maintainer, each a separate write

Every other write waits, including new PRs, links to other artifacts, tracker status updates, comments, CI
triggers, review follow-through writes, and docs closeout writes. Report reconciliation as pending until the gate
passes.

Recheck the gate live at the start of execution, on resume, before each further write outside the allowed set,
before reporting completion in Phase 6 or Phase 7, and whenever a new candidate is found. A new candidate is
unresolved until it is resolved as above. If the gate no longer holds, stop the other writes and present the
unresolved candidates.

Present every unresolved candidate, including those whose title is linked but whose association is not verified:

| PR URL | Current title | Linkage state | Resolution path |
|---|---|---|---|

For each candidate, give exactly one resolution path, and offer the requester the option to discard it as invalid
by its URL, or by repository and number:

- **Executor repair:** the exact title repair and mechanism from Phase 4, when you can apply it yourself once the
  requester approves it.
- **Copy-ready command:** when you cannot post or edit but an authorized human, such as a trusted repository
  collaborator, can, give one standalone line, `/retitle <new-title>`, with the verified key already filled in. Give
  it only where it is safe and applicable: the tracker key has been verified live, the repository's Prow plugin
  configuration enables the retitle plugin and supports the PR's current state, the new title keeps the technical
  subject and every legitimate other key, fits on one line, and contains no issue-closing keyword, and the PR is not
  in the title conflict list. The repair still needs the requester's explicit approval, as in Phase 4. Giving the
  line does not approve posting it. After someone posts it, recheck the live title and the association. The posted
  comment does not resolve the candidate.
- **Blocker:** otherwise, name the specific blocker, its owner (or unknown), and the next action. Examples:
  - The tracker key is not verified yet. Next, approve and establish the tracker. Never give a command with a
    placeholder key.
  - The retitle plugin is not available for the PR's state. Next, an authorized title edit by the PR's author or a
    repository maintainer, or a discard.
  - The PR is in the title conflict list. Next, the requester resolves the conflict or discards the PR.
  - The title is already linked, but the association is absent or cannot be observed. Next, someone who can read
    the tracker verifies the association, an approved trigger such as `/jira refresh` is posted (allowed while the
    gate is open), or the requester discards the PR.
  - The linkage is unknown. Next, provide access to read the PR.
  - The PR is in a contributor-handoff target. Next, the requester accepts it as a handoff item or discards it.
    Give no title repair or command for it.

## Upstream contributor handoff

TestGrid configuration in kubernetes/test-infra, which the guide's TestGrid task changes, is a contributor handoff. It
is not part of the agent's PR path. You prepare and validate the change. The requester submits it upstream and follows
it through under that repository's public contribution rules (for example, its contributor license agreement, `OWNERS`
review, and testing policy). Only TestGrid configuration in kubernetes/test-infra is a contributor-handoff target.
Never treat an OpenShift repository, or any other repository, as one. Every other repository follows the normal PR,
approval, and tracking rules.

- **Discover (read-only, Phase 3).** Search the target repository for open, merged, and closed PRs and for public
  branches that cover the jobs selected in Phase 3 (item 8), and read the current configuration on its default branch.
  Record what each one covers as evidence. Reuse what exists, and do not duplicate it. Record each existing PR's
  state. An open PR stays with its author. A merged PR is evidence, and the task still needs public deployment and
  dashboard results. A closed, unmerged PR is terminal: report it as context, and do not reopen or replace it
  automatically. Partial coverage, or coverage only by a closed, unmerged PR, does not hide the work that is still
  needed. List that remaining work separately.
- **Plan (Phase 4).** For each handoff item, present N, the dashboard inventory, and the selected jobs with their
  evidence, the target repository and base branch, the existing PRs or branches and their coverage, whether a new
  change is needed, the authorized fork and branch that you would push to, or the existing branch that you would reuse
  with its SHA and owner, the planned validation, and the handoff recipient. Pushing to that fork is a planned write
  that needs approval like any other. Report an existing open or merged PR to the requester instead of planning
  another one for the work that it covers, and plan only the remaining work.
- **Prepare (Phase 5).** Only when the plan approved it and no existing open or merged PR, or reusable branch, covers
  the remaining change, prepare that change on the target base branch. Validate it with the repository's real TestGrid
  configuration consumers (for kubernetes/test-infra, the config tests that its `config/testgrids` README names). If a
  required check fails, fix the change within the approved scope and validate it again, or stop and report the
  failure. Never push or hand off a branch whose required check fails, and never skip or weaken a check. If a required
  check cannot run, stop and report the gap. Push only if the requester explicitly accepts that gap, and then mark the
  check as not run in the handoff and the report, and never call the branch validated. Push it to the authorized fork,
  then fetch the branch back and confirm that it resolves to the exact commit that you checked.
- **Reuse an existing branch.** When the approved plan reuses an existing public branch instead, fetch it, record its
  exact SHA, confirm that it is based on, or merges cleanly onto, the current target base branch, and validate that
  commit the same way. Report a stale base or a conflict as a gap or blocker. Do not push to it or rewrite it. Hand it
  off as below, with its owner, only when its required checks pass, or when the requester accepts a gap for a check
  that cannot run, marked as not run. Otherwise, report the failure.
- **Hand off.** Give the requester N and the selected jobs, the repository and branch URL (the authorized fork's, or
  the reused branch's), the exact commit SHA, the target repository and base branch, the diff, the validation results
  and any gaps (for example, a check that you could not run), any existing PR or blocker, and the next action. The
  requester owns the upstream submission and all contributor follow-through.
- **Limits.** In the target repository, do not open, edit, or close a PR, comment on it, request reviews, post
  commands, or trigger CI. Do not push to another author's branch or take over an existing PR. Do not assume or
  require OpenShift's Jira integration or title-key linking there; they are not part of this handoff workflow. Record
  the tracker linkage of handoff PRs and branches as **unsupported** and report it separately. Report an actual
  tracker association only from evidence that you read, and never attempt an upstream title edit or add a manual
  tracker link for them. This does not waive linkage or any approval gate for any other PR.
- **Status.** A handoff does not complete the task. Classify the task with the existing statuses and name the human
  dependency. It is **missing** while its prerequisites are met and the remaining work has no open or merged PR and no
  handoff branch (cite any closed, unmerged PR as context), **blocked** on the requester's upstream submission while
  only the handoff branch exists, and **in progress** while an upstream PR is open, or merged without dashboard
  evidence, with its author as owner. It is **verified** only after the change is merged, deployed to the public
  TestGrid, and the dashboards show results for the selected jobs, and no job in the approved dashboard inventory is
  still waiting for its first public run (Phase 3, item 8).

## Phase 5 — Execute the approved items

- Execute only after the candidate gate passes, apart from the writes that the gate allows (see Candidate gate).
- Immediately before each write, recheck the live state. Someone else might have done the work, a PR might now
  exist, or the mapping might have changed. If the state differs materially from the approved plan, stop and ask
  for reapproval.
- At the start of execution, once the tracker gate and the candidate gate pass, reconcile the tracker (see Tracker
  reconciliation).
- **Tracker:** reuse the tracker chosen in Phase 2 after re-reading it live and confirming its issue key and that it
  belongs to this release. If reopening it was approved, also confirm that it is open. Create a new one only if
  creating it was approved. In that case, repeat the duplicate search immediately before creating:
  - **Approved replacement of a closed tracker:** proceed only if the closed tracker with the issue key that the
    user approved replacing is still closed and is the only candidate. If it is missing, its state changed or
    cannot be read, or another candidate appears, stop and ask.
  - **Any other approved creation:** proceed only if the search finds no candidate. Otherwise, stop and ask.

  If the search allows you to proceed, create exactly one. Include the lowercase `groomed` label in the create request
  itself, so that the new tracker does not appear in a "Not Groomed" filter. Do not include any link in the create
  request. Read the new tracker back by its issue key, and confirm that it belongs to this release and carries the
  `groomed` label. If the create request rejects the label, stop and ask, and do not retry without it. If the
  read-back lacks the label, report it to the user. Do not add it in a separate write, and do not create another
  tracker. A missing label does not undo the verification of the tracker's issue key. The label is part of creating a
  new tracker. It is not a later label repair, and it does not authorize adding or changing labels on an existing
  tracker.
- **Tracker gate:** apart from the approved creation or reopening of the tracker itself, make no write until the
  tracker exists and its issue key has been verified live. This covers every link (to pre-existing PRs, Jira issues,
  CI artifacts, or new artifacts), every PR title edit, every comment that lists items to link, and every other
  planned write. If the tracker is missing, ambiguous, or inaccessible, or if its creation or verification fails,
  report linking and the writes that wait on the gate as **blocked**, and make none of them. Do not use a
  placeholder key. Passing the gate does not authorize any write by itself. Each write still needs the approval or
  selection described in Phase 4 and below.
- **Tracker links:** once the gate passes, link the tracker to the following, whether you created it or it already
  existed:
  - the approved existing Jira issues and CI artifacts
  - every new PR, run, and dashboard created under the plan
  - only the pre-existing PRs that the user selected

  Link a PR only through the verified tracker key in its title (see Rules). Do not add a manual tracker link for a PR.
  For the other items, re-read the tracker's links before each link and check whether the link already exists. A
  newly found candidate PR is not linked until the user selects it. Use Jira issue links for Jira items and web links
  for CI artifacts and dashboards, as the project and your access allow. If you lack permission, list the missing
  links for a human to add. Do not work around access rules, and do not remove existing tracker links.
- **Repairing a selected pre-existing PR's title:** apply only the approved title-only repair:
  1. Re-read the PR title, its state (open, merged, or closed), and the tracker's links live. If the title differs
     from the current title presented in Phase 4, stop and ask.
  2. Confirm that the approved mechanism is still available: the acting identity may edit the title, or the retitle
     plugin is enabled for the repository, supports the PR's current state, and trusts the acting identity, and
     policy allows the comment. If it is not available, do not switch to another mechanism without approval. Hand off
     instead (see below).
  3. Apply exactly the approved title, with `<TRACKER-KEY>` replaced by the verified key. Never strip or change
     another key, and never change the technical subject. A `/retitle` comment contains only the command line. A
     title change is a link write, because CI's Jira integration can write to the tracker in response. Route it
     through the single tracker writer, one at a time (see Tracker reconciliation).
  4. Re-read the live PR title. The title repair succeeded only when the live title equals the approved title. A
     posted `/retitle` comment, a bot reply, or an existing tracker link does not prove that the title changed. If
     the title did not change, for example because the plugin refused the request, report the repair as failed and
     hand off.
  5. After a successful title change, wait a short, bounded time and, where you can read the tracker, recheck the
     association: present, absent, or not observable. Do not add a manual link when the association is absent. Report
     an absent association as a tracker discrepancy (see Tracker reconciliation), and report a not observable one as
     not verified, with the access needed. Neither undoes the title success. Any further trigger, such as a
     `/jira refresh` comment, is a separate write that needs its own approval.

  If the title edit or the comment is denied, unsupported for the PR's state, or otherwise unavailable, keep every
  existing tracker link, and record a handoff of the exact approved title to the PR's author or a repository
  maintainer. Asking them in a PR comment is a write that needs approval. Report the PR's linkage as **incomplete**
  or **not linked**, as Phase 3 defines. Do not work around the denial: do not use other accounts or tokens, push to
  the author's branch, open a replacement PR, or add a manual tracker link instead. Do not treat CI history, labels,
  or bot comments as evidence that the title changed or that the association exists.
- **Contributor handoff:** handle the approved handoff items as Upstream contributor handoff describes, not with the
  PR rules below.
- **PRs:** put one logical change in each PR for each repository and branch. Open each new PR with the verified
  tracker key in its title from creation, in the repository's title format (for example, `<TRACKER-KEY>: <subject>`,
  as CONTRIBUTING.md requires). Never open it with `NO-JIRA` or without a key and rename it later. Reference only the
  verified tracker key in the description and commit messages, where the repository's conventions allow keys there.
  Link the canonical guide, and include only public information. OpenShift CI's Jira integration reads the key in a PR
  title (see the `jira/valid-reference` label in CONTRIBUTING.md) and, where configured, associates the PR with that
  issue. Treat opening such a PR as a link write. If the tracker gate has not passed, do not open it. Report it as
  blocked, or ask. After opening it, report its URL and run the checkpoint that Tracker reconciliation describes,
  rechecking the association as in step 5 above, without adding a manual link. Push to your fork unless the
  repository's process says otherwise.
- **Parallel PRs:** independent approved PRs may proceed in parallel once their prerequisites, including the tracker
  gate and the candidate gate, are met. Sequence PRs that depend on or overlap with each other. Recheck for an
  existing PR before opening each one, so that no duplicate is opened. All tracker writes go through one writer, one
  at a time (see Tracker reconciliation).
- **Review follow-through:** the agent that opens a branching PR owns its follow-through through merge and until
  the task is verified. This is separate from the repository's reviewers and approvers. Their decisions are not
  replaced.
  - Register or arrange ongoing monitoring with supported facilities, within the approved scope, as Waiting in Tracker
    reconciliation describes. Never claim that monitoring is active when it is not.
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
validation evidence, not on tracker link status. Tracker linkage is reported separately below. The branching work as a
whole is complete only when every task is verified, tracker linkage is complete, the tracker status is reconciled with
no unresolved discrepancy, the candidate gate holds when rechecked live, and the docs closeout in Phase 7 is complete.
An opened PR is still in progress. Report every task, with its target, including tasks that were not approved or not
executed, in exactly one of these status groups: Verified, In progress, Missing, Blocked, or Deferred. For each PR
opened under the approved plan that is not verified, also give its review monitoring state or its handoff. Then report
Tracker and Guide drift:

- **Verified:** PR or commit links and validation links.
- **In progress:** link, what remains, and owner.
- **Missing:** the task, its owner (or unknown), and the next action. Cite any closed, unmerged PR as context.
- **Blocked:** blocker and who can clear it.
- **Deferred:** trigger condition and owner. Deferred items do not count as done.
- **Tracker:** its link, and confirmation that every approved link and every new PR, run, and dashboard created under
  the plan is linked to it, or is listed as missing for a human to add. A PR is linked through the tracker key in its
  title. A PR that lacks it is listed with its failed or handed-off title repair, not as a link for a human to add.
  For each PR, report the title result and the association separately (see Phase 3). List each PR whose title is
  linked but whose association is absent or not observable, with which one it is. List separately the candidate PRs
  that were not approved for linking (other than those discarded as invalid or accepted as handoff items), the PRs in
  the title conflict list, and the ones whose linkage is unknown. Do not count any of them as linked. Do not report
  tracker linkage as complete while any of them remain. They do not lower the verification requirement for any task,
  and task verification does not depend on them. If the tracker gate did not pass, report linking and the writes that
  wait on it as blocked, with the reason. Tracker linkage is complete only when every required link exists on the
  tracker and every required PR is linked. An absent or unverified association keeps it incomplete until the
  association is observed or the user resolves the reported discrepancy. For a pre-existing candidate, only the
  resolutions in Candidate gate apply. Never resolve it with a manual link. Links and title edits listed for a human
  to make do not count. Report the candidates discarded as invalid separately, with any reasons given. They are not
  counted as linked, and they do not keep tracker linkage incomplete.
  Report contributor-handoff PRs and branches separately, with their linkage as unsupported and any association that
  evidence shows. They are not required to be linked, and they do not keep tracker linkage incomplete. A handoff
  candidate that the requester has not yet accepted or discarded stays unresolved under the candidate gate, which
  blocks completion, and does not count toward tracker linkage either way. Also report the status section's state: its
  as-of time and any remaining discrepancies, or a blocked, unapproved, or pending (candidate gate open) update with
  the reason (see Tracker reconciliation).
- **Contributor handoff:** for each item, everything in the Hand off list of Upstream contributor handoff (N and
  selected jobs, the branch URL and exact SHA, the target repository and base branch, the diff, the validation results
  and gaps, any existing PR or blocker, and the next action), plus the owner. A handoff is not completion.
- **Candidate gate:** its state when rechecked live, each unresolved candidate with its resolution path (see Candidate
  gate), each candidate discarded as invalid, with the requester's reason if one was given, and each candidate
  accepted as a handoff item.
- **Guide drift:** places where the guide no longer matches the repositories or the work. These are inputs to
  the closeout in Phase 7, together with the closeout's status. In the first report, that status is "Not complete
  (not started)". Reporting drift does not close it.

## Phase 7 — Closeout: keep the canonical guide current

This phase is required before the branching work is declared complete. Start it once the Phase 6 report exists, even
while tasks are still in progress, blocked, or deferred. It does not depend on the completion it gates. Before
declaring completion, re-run the comparison if the inventory or evidence has changed since the last review. Also
recheck tracker linkage, including any docs PR created in this phase, recheck the candidate gate live, and reconcile
the tracker status section. This phase does not waive task verification, required tracker links, or scope approval.

1. **Compare.** Re-read the current canonical guide from upstream `main`. Compare it with the complete inventory and
   evidence across all repositories and branches, including conditional and deferred tasks and the guide drift
   recorded earlier. Look for required tasks that the guide does not list, steps that are stale or incomplete, and
   missing prerequisites. Also look for wrong sequencing and for conditional or deferred triggers (such as GA gates
   or image availability) that the guide does not describe.
2. **Classify.** A difference is a canonical gap when the guide should describe it. That is either a step that
   applies to future branchings, or a release-specific or conditional step that the guide must state. Qualify the
   second kind explicitly with its release or condition. Record other one-off work without changing the guide. Do
   not turn an incidental workaround into a mandatory generic instruction.
3. **Draft.** For each gap, draft the canonical update. State what to do, where (repository, file, and branch),
   and when (sequence or trigger). Include the prerequisites, the validation, and public example PRs where they
   help. Include only public information. Updating this skill or reporting drift does not replace updating the
   canonical guide.
4. **Propose.** Search for existing docs PRs that cover the gaps, including open, merged, and closed PRs. Prefer
   reusing an existing PR. Reusing a PR means tracking it, or adding to it only with its author's consent.
   Otherwise, propose a new PR that references it. Pre-existing PRs follow the selection rules in Phase 4, and
   every link, including a tracker key in a PR title, follows the tracker gate in Phase 5. Present the discovered
   docs scope: the repository, base branch, files, a summary, and the PR to reuse or open. Get explicit approval
   that names this docs scope before any docs write, unless that exact docs PR was already in the approved plan. A
   generic approval does not cover it.
5. **Execute and verify.** Execute the approved docs writes under the Phase 5 rules, including the fresh-state and
   duplicate rechecks and the PR rules. A docs PR opened under the approved plan is new work. Open it only after the
   tracker gate passes, with the verified tracker key in its title from creation (see PRs in Phase 5). A reused
   pre-existing docs PR is a candidate. Link it only through an approved title repair, and only if the user
   selected it (see Phase 4). Track the docs PR to merge. Then read the canonical source on upstream `main` and confirm
   that the approved update is there. An open, in-review, or blocked docs PR does not complete the closeout. Review
   follow-through in Phase 5 applies to a docs PR opened under the plan. A reused pre-existing docs PR stays with its
   author.

Report exactly one closeout outcome:

- **Complete, updated:** at least one acknowledged canonical gap exists, every acknowledged gap has an approved
  update, and each of those updates is verified in the canonical source on upstream `main`. Cite the merged PR and the
  file for each one. A difference that the user decided is not a canonical gap is recorded as a classification with
  its reason (see Complete, no gaps) and needs no update. If any acknowledged gap lacks an approved update that is
  verified on upstream `main`, the outcome is Not complete.
- **Complete, no gaps:** the full comparison found no canonical gaps. Record this explicitly with the evidence
  compared and each difference judged not to be a gap, with its reason. Do not open a PR. If the user decides
  that a difference is not a canonical gap, record that decision and its reason as a classification, not as an
  unapproved update.
- **Not complete:** list what is missing, its owner (or unknown), and the next action. This applies when coverage
  cannot be verified (for example, because evidence or access is missing), when a docs PR is open or blocked, or
  when the update for an acknowledged gap was not approved. It also applies while any acknowledged gap remains
  without a verified merged update, even when the updates for other gaps are verified.

## Tracker reconciliation

The Jira tracker is the authoritative shared record of the branching work's status and decisions. It is not
evidence. Task status still comes from live GitHub, branches, and CI, and the canonical guide keeps its authority.
The status section is not the approved plan either. Never derive approval or task status from it.

- **Compare (read-only).** During Phases 3–4 and on resume, compare the live tracker, its status section, and its
  links with the full evidence inventory. Identify stale, missing, and conflicting entries. In the Phase 4 plan,
  propose the tracker updates, including checkpoint updates to the agreed status section as one class of write.
  Name where that section lives, and reuse an existing checklist on the tracker instead of adding a second one.
  Any other tracker write needs its own approval. If the class is not approved, report reconciliation as not
  approved. The branching work then cannot be declared complete.
- **Status section.** Once the tracker gate in Phase 5 and the candidate gate pass, keep one clearly identified
  current status section on the tracker. It records the as-of time and the release and branch scope. For each task, it
  records the target, the status (including in progress, missing, blocked, and deferred), the owner or unknown, the
  blocker or trigger, the next action, the validation evidence, the link state (for PRs: linked, title linked with the
  association not verified, incomplete, not linked, unknown, or unsupported for a contributor handoff), and, for PRs
  opened under the plan, the review monitoring state or handoff. It also records the candidate gate state, each
  candidate discarded as invalid with its reason if one was given, each candidate accepted as a handoff item, and the
  Phase 7 closeout status. Record a task whose evidence you could not check as blocked, with the access needed, not as
  its last known status. The as-of time is the time of the evidence actually checked. Never set it later than that.
- **Checkpoints.** Reconcile the affected rows promptly after each material action or observed status change: a PR
  opened, merged, or closed; a CI result that bears on a row; a blocker found or resolved; a handoff; and a guide
  change that adds, removes, or changes a task. Run a full checkpoint at the start of approved execution, on resume,
  after a PR is opened, before pausing or handing off, and at the Phase 7 closeout. When you open a PR, report its URL
  to the user first, and only then run that full checkpoint: reread the guide and recheck every checklist row against
  it. At each full checkpoint and at catch-up after a wait, compare the full tracker with live sources, as Compare
  describes, even when another person acted in between, and record only timestamps that you verified. Reconciliation
  happens at these points, not continuously in the background. While the candidate gate is open, a checkpoint only
  compares and reports the update as pending. A checkpoint update that records live state stays within the approved
  class. It may not add new tracker links (Jira issue, remote, or web links) or new scope. Write the closeout
  reconciliation only after the closeout outcome is known (after step 5, or on recording "Complete, no gaps"), so
  steps 1–4 of Phase 7 stay read-only.
- **Waiting.** During an extended wait, for example for a review, a CI result, a payload, GA, or a public run, agree
  on a bounded cadence for the next check and its owner. Record them in the run's report, and in the status section's
  monitoring state at the next approved write. Use the event notifications or timed rechecks that the environment
  supports and the approved scope authorizes. If there is no scheduling capability, record an explicit owner and date
  for the next check, or rely on resume or manual follow-up, and say which. Never assume unattended polling, and do
  not acquire new permissions for it. Keep one schedule for each item, and stop it at handoff or completion. A timer,
  or a check that finds no material change, is never a reason to write to the tracker.
- **Row criteria.** Check a row only when its task is verified as Phase 3 defines, using the guide's task and the
  validation named for it in the approved plan. Merge alone does not check a row, and an optional validation does not
  hold one open. For example, the base image row is checked once every required Dockerfile stage is merged and its
  named validation passed. An optional development build proof is reported separately unless the plan requires it. A
  row whose required proof is release propagation or a runtime result, such as items 8 and 9 in Phase 3, stays
  unchecked until that proof exists.
- **Writing.** Write only approved tracker updates. When PRs progress in parallel, route all tracker writes, including
  links and status updates, through a single writer, one at a time, so that no update overwrites another. Re-read the
  tracker immediately before writing, and update only the stale rows and fields of the agreed section (such as the
  as-of time, the candidate gate state, and the closeout status) that the approved class covers. Give each updated row
  its exact source links (only those approved for linking; otherwise describe the item as Links in text says) and, for
  outstanding work, its owner and next action. Preserve unrelated rows, human edits, the tracker's native formatting
  and checkboxes, and history. Treat a box that a person checked without the required proof as a discrepancy to
  report, and do not uncheck it. If the re-read shows edits that conflict with the planned update, do not overwrite
  them. Report the conflict and ask. Skip the write when nothing changed, and do not write only to change the as-of
  time. Read the tracker back afterward and verify it. If the read-back fails or differs from what was written, or an
  update cannot be applied safely even after the alternatives below (for example, because you lack edit permission),
  treat the tracker status as not current and report the update as blocked (or as pending while the candidate gate is
  open), with the reason. Do not retry beyond the approved write.
  - If the section cannot be edited safely, use an approved, dated replacement snapshot that is clearly marked as
    superseding earlier status, if that fits the tracker's conventions.
  - Otherwise, report the update as blocked and ask the tracker owner for help.
  - Never present stale or unverified status as current.
- **Links in text.** Tracker text follows the selection rules and the tracker gate. Do not put the URL of any
  artifact that was not approved for linking (a PR, commit, CI run, dashboard, or Jira issue) into tracker text.
  Describe it without the URL, and report its selection as outstanding.
- **Issue state.** Do not reopen, close, transition, or assign Jira issues automatically.
- **Completion.** Do not declare the branching work complete while a tracker discrepancy remains unresolved.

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
   within the approved scope, or record a handoff. For each contributor handoff item, recheck that the handed-off
   branch still resolves to its SHA, and check the state of any upstream PR, read-only. If the branch is gone or
   points to another commit, report the discrepancy, and push it again only to the authorized fork and only with
   approval. Never touch an upstream PR that was opened from it. Present such a PR as a new candidate. Also recheck
   that N, the dashboard inventory, and the jobs selected in Phase 3 (item 8) are unchanged. If they changed, treat
   the handoff item as a material change and ask for reapproval.
3. Compare the results with the last approved plan. That plan comes from this conversation or from the user. Do not
   store it with a write. If it is unavailable, treat the run as fresh and require full approval.
4. If the scope changed materially, ask for reapproval.

Writes that were approved but not yet executed stay approved only while the live state and the scope are unchanged.
