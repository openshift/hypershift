---
title: OCP Branching Tasks
---

## OCP Branching Tasks for the HyperShift Team

!!! note "Agent skill"
    AI coding agents can use the repository's
    [`ocp-branching` skill](https://github.com/openshift/hypershift/blob/main/.claude/skills/ocp-branching/SKILL.md)
    to plan, track, and verify these tasks. This page remains the source of truth for the tasks. An agent that
    already has the skill active reads or rereads this page for its tasks and treats the skill link as reference
    only. It must not follow the link to reload or re-invoke the skill, or paste another copy of it into its
    context. An agent without the skill loads it once through its normal skill mechanism.

These are a set of tasks we need to perform on every OCP branching. We need to:

1. Update the HyperShift Repository to add the latest supported OCP version - [Update Supported Version](#update-supported-version)
1. Update the base images in our Dockerfiles (if they are available at branching) - [Update Dockerfiles](#update-dockerfiles)
1. Update the Renovate configuration to include the new release branch - [Update Renovate](#update-renovate-configuration)
1. Update the GitHub Actions branch filters and verify the checks on the new release branch - [Update GitHub Actions](#update-github-actions-branch-filters)
1. Update the OpenShift Release repository to fix the step registry configuration files - [OpenShift/Release](#openshiftrelease-repository)
1. Update the node pool version matrix and release inputs in the OpenShift Release repository - [Update Node Pool Versions and Release Inputs](#update-node-pool-versions-and-release-inputs)
1. Update TestGrid to include the new OCP version tests - [TestGrid](#update-testgrid)
1. Add upgrade-from-.0 periodic jobs for ROSA and ARO HCP once the new version is GA - [Upgrade-from-.0 Periodics](#add-upgrade-from-0-periodic-jobs)
1. Verify the OLM catalog image version cap and fallback whenever the latest supported version changes - [OLM Catalog Images](#verify-olm-catalog-image-versions)

!!! danger
    If test platform are testing new OCP releases before the release is cut the hypershift test will fail and block payloads until:

    - There are at least two accepted nightly payloads for the new release.
    - The supported versions in the HyperShift repository are updated.
    - The node pool version matrices and release inputs in `openshift/release` match the new version.

---
### HyperShift Repository

#### Update Supported Version
We need to add the latest supported version in the `hypershift` repository. We need to modify two files:

- `support/supportedversion/version.go` which contains the variable called `LatestSupportedVersion`. This one contains, as you can imagine, the Latest supported version. We need to put the new version here.
- `support/supportedversion/version_test.go` contains the tests to validate the Latest version. It should comply with the established contract to support 2 versions prior to the Latest.

[Example Supported Version Bump PR](https://github.com/openshift/hypershift/pull/5146/files)

#### Update Dockerfiles
We also need to bump the base images in our Dockerfiles.

[Example Base Image Bump PR](https://github.com/openshift/hypershift/pull/5195/files)

#### Update Renovate Configuration
We need to add the new release branch to the Renovate configuration so that security updates are automatically applied to the release branch.

Update `renovate.json` to include the new release branch in two places:

1. Add the new branch to the `baseBranches` array at the top of the file
2. Add the new branch to the `matchBaseBranches` array in the security-only Go updates package rule

!!! note
    If any release branch has reached End of Life and is no longer supported, remove it from both locations in `renovate.json` to stop automated updates on that branch.

Example change for release-4.21:
```json
{
  "baseBranches": [
    "main",
    "release-4.16",
    "release-4.17",
    "release-4.18",
    "release-4.19",
    "release-4.20",
    "release-4.21"
  ],
  "packageRules": [
    {
      "description": "Enable security-only Go updates on release branches",
      "matchManagers": ["gomod"],
      "matchBaseBranches": [
        "release-4.16",
        "release-4.17",
        "release-4.18",
        "release-4.19",
        "release-4.20",
        "release-4.21"
      ],
      "matchUpdateTypes": ["patch"]
    }
  ]
}
```

#### Update GitHub Actions Branch Filters

GitHub evaluates a `pull_request` workflow from the pull request's base branch. After cutting a release branch, first identify which GitHub Actions checks are intended to run for that release, then update those workflows on both `main` and the new release branch:

1. Decide which checks should run for the new release branch. Do not automatically enable every workflow.
2. Add the new branch to `pull_request.branches` in each selected caller workflow under `.github/workflows/`.
3. Add the new branch to `push.branches` in the selected reusable workflows that run post-merge checks. Ensure the release branch contains the same intended job configuration so pull request and post-merge coverage do not diverge.
4. Merge the update into the new release branch. The GitHub Actions checks do not run on this bootstrap pull request because its base branch does not contain the new filter yet.
5. Synchronize an existing pull request against the release branch, or open a test pull request, and verify that only the expected GitHub Actions checks are reported.

For `release-5.0`, only the OCP and vanilla Kubernetes envtests are enabled. Add the branch to `envtest-ocp.yaml`, `envtest-kube.yaml`, and the matching reusable workflows. The release-branch reusable workflows must also include the Kubernetes 1.36 matrix entries from `main` before enabling their post-merge triggers.

For example:

```yaml
on:
  pull_request:
    branches:
      - main
      - release-4.22
      - release-5.0
```

Use `gh pr checks <pull-request-number> --repo openshift/hypershift` to verify the pull request checks. To verify post-merge workflows, use `gh run list --repo openshift/hypershift --event push --branch <release-branch>`. Do not use the release branch with `gh run list --event pull_request --branch`; GitHub records pull request runs under the pull request's head branch.

---

### [Openshift/Release](https://github.com/openshift/release) Repository
The Step registry config should be updated by Test Platform. However, the Test Platform is not aware of custom configurations of the different version for specific hypershift tests.
So, we need to check over the Step registry config and make sure that the hypershift tests are correctly configured. Below is an example of the necessary changes to the Step registry config after test platform bumps:

[Example Release Repo PR](https://github.com/openshift/release/pull/59120/files)

We should also ensure that the latest release branch is using the Hypershift Operator and e2e from main. Specifically, the release branch CI config should import `hypershift-tests` as a pre-built base image from the `hypershift` namespace rather than building it from `Dockerfile.e2e` in the release branch source. This ensures the e2e binary comes from main and keeps release branch configs consistent. The changes needed are:

1. Add `hypershift-tests` to the `base_images` section (namespace: `hypershift`, tag: `latest`)
2. Remove the `Dockerfile.e2e` entry from the `images` section
3. Remove `hypershift-tests` from the promotion exclusion list (since it is no longer built)

[Example Release Branch PR (4.21)](https://github.com/openshift/release/pull/69341/files)

[Example Release Branch PR (4.22)](https://github.com/openshift/release/pull/78912/files)

#### Update Node Pool Versions and Release Inputs

Test Platform updates the shared step registry, but the HyperShift-specific matrices and release inputs under `ci-operator/config/openshift/hypershift/` need a manual pass on every branching.

**Node pool skew matrix.** HyperShift supports n-3 skew (`ValidateVersionSkew` in `support/supportedversion/version.go`), and OCP 5.x normalizes onto 4.x (`5.0` == `4.23`), so a HostedCluster at 5.2 requires NodePools at 4.22 or newer. The e2e suites also hardcode the expected skew outcome per level: `test/e2e/nodepool_test.go` registers N1..N3 as supported and N4 as unsupported.

Find every place that pins a NodePool release:

```shell
grep -n "NODEPOOL_N._VERSION\|n[1-4]minor" ci-operator/config/openshift/hypershift/*.yaml
```

Update:

- `openshift-hypershift-main.yaml`: `NODEPOOL_N1_VERSION` .. `NODEPOOL_N4_VERSION` for `e2e-aws`, `e2e-aws-minimal`, `e2e-aws-techpreview`, `e2e-aks` and `e2e-aks-autonode`
- `openshift-hypershift-release-<version>.yaml`: the same tests in the new branch's own presubmit config
- `openshift-hypershift-release-<version>__periodics.yaml`: the `multi-n1minor` .. `multi-n4minor` candidates, consumed as `OCP_IMAGE_N1` .. `OCP_IMAGE_N4`, and the non-multi `n1minor` candidate consumed as `OCP_IMAGE_N1`

Leave alone on purpose:

- `e2e-aws-5-0` and `e2e-aks-5-0`, which run a 5.0 HostedCluster and keep the older matrix
- `e2e-v2-aws` and `e2e-v2-azure-self-managed`, which only set `NODEPOOL_N1_VERSION`; that value stays within n-3 across a branching

For a 5.2 HostedCluster the matrix is `5.1 / 5.0 / 4.22 / 4.21`: N-1 and N-2 stay on 5.x, N-3 is the 4.22 skew boundary, and N-4 stays outside the window as the negative case. A stale matrix shows up as:

```text
incorrect condition: wanted SupportedVersionSkew=True, got SupportedVersionSkew=False: UnsupportedSkew(NodePool minor version 4.21 is less than 4.22, which is the minimum NodePool version compatible with the 5.2 HostedCluster)
```

[Example PR for the 5.2 matrix](https://github.com/openshift/release/pull/89608)

**Release inputs.** Candidates under `releases:` accept `relative`, which asks the release controller for an older validated payload (`relative: 1` is the previous accepted release in the stream). ci-operator resolves every declared release into the job graph whether or not a job consumes it, so a declaration nothing uses can still fail jobs that are not multi-arch at all. When the stream has a single accepted payload, `e2e-aws` itself fails in 0s:

```text
could not resolve inputs: could not determine inputs for step [release:multi-initial]: failed to resolve release multi-initial: failed to request latest release: server responded with 404: no tags exist within the release that satisfy the request
```

Two cases:

- **Declared but not consumed.** Check with `grep -rn "release:multi-initial" ci-operator/step-registry`. If nothing references it, delete the declaration: that removes the dependency without changing what any test does. [Example PR for the 5.2 cleanup](https://github.com/openshift/release/pull/89638)
- **Consumed as an upgrade baseline** (the periodics pass it as `OCP_IMAGE_PREVIOUS`). Keep `relative: 1`. Dropping it would make "previous release" equal to the current one and turn the upgrade into a no-op.

If a `relative` value does have to change, `make ci-operator-config` must produce no diff, and determinize strips `relative: 0`, so omit the field rather than setting it to zero.

!!! note
    Waiting for a second accepted payload can deadlock when the release a suite needs `relative: 1` from is itself gated by a blocking verify job: the verify job cannot start until a second nightly is accepted, and no nightly is accepted until that job passes. For the multi-arch stream the blocking job is `hypershift-e2e-aks-multi-x-ax`, declared in `core-services/release-controller/_releases/release-ocp-<version>-multi.json`. Ways out, and who decides:

    - Test Platform can mark that verify job `optional` in the same file while the stream stabilises.
    - TRT/ART can force-accept a payload.
    - Test Platform can replace the same-stream `relative: 1` input with the release controller's `upgradeFrom: Previous`.

    None of these is a config edit in the HyperShift repo; each needs agreement with the owning team.

To check the current state of a stream:

```shell
VERSION=<version>   # the release being branched, e.g. 5.3
curl -s "https://multi.ocp.releases.ci.openshift.org/api/v1/releasestream/${VERSION}.0-0.nightly-multi/tags" | jq -r '.tags[] | "\(.name) \(.phase)"'
```

---

### Update TestGrid
We need to update TestGrid to include the new OCP version tests.

Here is an [Example PR](https://github.com/kubernetes/test-infra/pull/35535) to do that.

---

### Add Upgrade-from-.0 Periodic Jobs

Once a new OCP minor version goes GA, we need to add upgrade-from-.0 periodic jobs for both AWS (ROSA) and Azure (ARO HCP) platforms in the [openshift/release](https://github.com/openshift/release) repository. These jobs validate that clusters can upgrade from CPO version 4.Y.0 to 4.Y.latest without triggering NodePool rollouts.

Jobs to create for each new GA version:

- **AWS (ROSA):** `periodic-ci-openshift-hypershift-release-4.Y-periodics-hcm-upgrade-dot-zero-to-latest-aws-ovn`
- **Azure (ARO HCP):** `periodic-ci-openshift-hypershift-release-4.Y-periodics-hcm-upgrade-dot-zero-to-latest-azure`

The CI operator configs live at:

- `ci-operator/config/openshift/hypershift/openshift-hypershift-release-4.Y__periodics-hcm-upgrade.yaml` (AWS)
- `ci-operator/config/openshift/hypershift/openshift-hypershift-release-4.Y__periodics-hcm-azure.yaml` (Azure)

Use the existing job configurations from the prior OCP version as a template. Both jobs run the `TestUpgradeControlPlane` test with `PREVIOUS_RELEASE_IMAGE` set to 4.Y.0 and `LATEST_RELEASE_IMAGE` set to 4.Y.latest.

For detailed requirements and job specifications, see:

- [CNTRLPLANE-1852](https://redhat.atlassian.net/browse/CNTRLPLANE-1852) — AWS (ROSA) upgrade-from-.0 periodic job spec
- [CNTRLPLANE-1854](https://redhat.atlassian.net/browse/CNTRLPLANE-1854) — Azure (ARO HCP) upgrade-from-.0 periodic job spec

---

### Verify OLM Catalog Image Versions

Do this verification on every branching that changes the latest supported OCP version (`LatestSupportedVersion`). It is a check, not an automatic code change, and it does not block the branching on its own.

HyperShift selects the OLM catalog images (the certified, community, and Red Hat operator indexes) in `support/catalogs/images.go`. `computeCatalogImages` caps the catalog version at `maxCatalogVersion`, and when the tag for that version is missing, it falls back to earlier minor versions. Both the control plane catalogs and the hosted cluster's catalog sources use this selection. Check that:

- The cap fits the new latest supported version and does not select another major version's catalog images unintentionally.
- The fallback still works for the new version. It only lowers the minor version within the capped major version and tries a limited number of versions, so check it when the cap sits near the start of a major version. With guest catalog placement the registry check is skipped, so the tag at the capped version must exist.
- The catalog tags that the code should select for the new version exist in the registry.
- The tests in `support/catalogs/images_test.go` cover the case where the matching tag exists and the case where it is missing and the fallback applies.

If the check finds a defect, track the fix in its own bug, with backports as needed. The fix becomes a dependency of the branching work only when the release owners explicitly decide that it blocks release readiness.
