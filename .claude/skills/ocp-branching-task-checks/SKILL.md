---
name: ocp-branching-task-checks
description: "Companion to the ocp-branching skill: maps each OCP branching task to its N or N-1 target and gives the per-task evidence and validation checks for the read-only inventory. Use only when ocp-branching points here during an OCP branching run. It grants no approval and authorizes no write."
---

# OCP Branching: Task Targets and Checks

Companion to the [`ocp-branching`](../ocp-branching/SKILL.md) skill. Consult it only when `ocp-branching` points
here, during a branching run with that skill active. It adds detail and grants nothing. Every rule, approval, and gate
in `ocp-branching` still applies, and nothing here authorizes a write on its own. Do not re-invoke `ocp-branching` from
here, and follow a reference to another companion only when its step applies. If `ocp-branching` is not active, load
it once through the normal skill mechanism and start there. The canonical guide keeps its authority: when it adds,
removes, or changes a task, the guide wins.

Phase numbers below refer to the phases of `ocp-branching`. The N and N-1 roles come from its Phase 1 table, and the
statuses (verified, in progress, missing, blocked, deferred) are the ones its Phase 3 defines.

## Task targets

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

## Task checks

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
   not an edit for the branching workflow to make.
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
   exist in the files that the guide's example PR touches, and discover existing PRs and branches as the
   [`ocp-branching-testgrid-handoff`](../ocp-branching-testgrid-handoff/SKILL.md) companion describes. After the merge
   and the public deployment, verify that the dashboards show results for the selected jobs. Only then is the task
   verified. A TestGrid gap for an older line, such as an earlier release whose dashboards were never added, is
   separate catch-up scope. Report it as a separate observation. Do not switch this task's target to it or combine the
   two changes unless the requester explicitly approves that separate scope. If the guide's wording does not name N,
   record that as guide drift for Phase 7.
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
