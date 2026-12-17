# AGENTS.md

This file provides guidance to AI coding agents when working with code in this repository. `CLAUDE.md` is a symlink to this file so that Claude Code auto-loads it; the `AGENTS.md` name is canonical.

HyperShift is middleware for hosting OpenShift control planes at scale, decoupling control planes (running as pods on a management cluster) from worker nodes (running in separate infrastructure).

This file is intentionally minimal — detailed guidance lives in the referenced files below and should be updated there, not here.

For architecture, components, and platform support, see [ARCHITECTURE.md](ARCHITECTURE.md).

Project documentation is published via MkDocs. The site structure and navigation are defined in [docs/mkdocs.yml](docs/mkdocs.yml), with content under `docs/content/`. When adding or reorganizing documentation pages, update the `nav` section in `mkdocs.yml` to keep the site navigation in sync.

## Key References

| Topic | Where to look |
|-------|---------------|
| **Development commands and patterns** | [DEVELOPMENT.md](DEVELOPMENT.md) |
| **API types and CRD machinery** | [api/AGENTS.md](api/AGENTS.md) |
| **Control plane components (CPOv2)** | [support/controlplane-component/AGENTS.md](support/controlplane-component/AGENTS.md) and [support/controlplane-component/README.md](support/controlplane-component/README.md) |
| **Control plane operator** | [control-plane-operator/AGENTS.md](control-plane-operator/AGENTS.md) |
| **HC/HCP status patching** | [control-plane-operator/AGENTS.md](control-plane-operator/AGENTS.md#hostedcluster-and-hostedcontrolplane-status-patching) — never `Status().Update()`/unguarded `MergeFrom()` on HC/HCP; actively enforced by `hcpstatuspatch`; use `support/statuspatching` |
| **E2E v2 test authoring** | [Writing V2 Tests](docs/content/how-to/ci/v2-testing/writing-tests.md) |
| **Envtest (CEL validation tests)** | [test/envtest/README.md](test/envtest/README.md) — YAML-driven, runs across k8s 1.31–1.37, supports feature gate filtering |
| **CEL over webhooks** | [.claude/rules/webhook-validation.md](.claude/rules/webhook-validation.md) |
| **Restructuring commits** | [skills/restructure-commits/SKILL.md](skills/restructure-commits/SKILL.md) — component-based commit layout; verify with `make verify-commit-layout` |
| **Code formatting** | [DEVELOPMENT.md](DEVELOPMENT.md) — code quality commands and conventions |
| **Unit test conventions** | [TESTING.md](TESTING.md) — naming, placement, and creation requirements |
| **Design invariants** | [docs/content/reference/goals-and-design-invariants.md](docs/content/reference/goals-and-design-invariants.md) |
| **Versioning and support** | [docs/content/reference/versioning-support.md](docs/content/reference/versioning-support.md) |
| **Upgrades lifecycle** | [docs/content/how-to/upgrades.md](docs/content/how-to/upgrades.md) |
| **Contributing and PR workflow** | [CONTRIBUTING.md](CONTRIBUTING.md) |
| **Agentic SDLC framework** | [docs/content/how-to/agentic-sdlc.md](docs/content/how-to/agentic-sdlc.md) |
| **Feature gates** | [docs/content/how-to/feature-gates.md](docs/content/how-to/feature-gates.md) — two separate systems: management cluster gates vs hosted cluster gates |
| **Pre-commit hooks** | [docs/content/contribute/precommit-hook-help.md](docs/content/contribute/precommit-hook-help.md) |

## Pull Request Risk Assessment

Apply the [OpenShift PR risk rubric](https://github.com/openshift-eng/ai-helpers/blob/4baa34dfd65094ec8e4381821e4367a76eeef45e/plugins/openshift-developer/skills/pr-risk-assessment/SKILL.md)
with these HyperShift-specific checks. Name the delivery event, the affected
platform or configuration, whether existing clusters receive the change, and
the failure that determines the tier.

- **Identify what delivers the change.** The management-cluster HyperShift
  Operator (HO), the hosted control-plane and guest payloads, and the NodePool
  release can update at different times. Trace the actual reconciler and image,
  including [CPO image overrides and fallback](support/imageregistry/imageregistry.go).
  A CPO subcommand can also [run on workers](ARCHITECTURE.md#data-plane-components-in-the-cpo-binary).
  Check which update activates the change and which components may still be
  running an older version.
- **Follow readiness through its consumers.** Trace condition writers, watches,
  and readers, including concurrent writers. For example, AWS PrivateLink DNS
  readiness can gate NodePool Ignition, and CAPI Machine readiness can decide
  whether a KubeVirt passthrough endpoint serves traffic. Check the behavior
  with missing or stale status and after retries. A condition change can be
  Critical if a defect can stall a rollout, prevent nodes from joining, or
  remove serving endpoints.
- **Trace cross-cluster writes to their live consumers.** For credential
  changes, follow the source Secret, the copy into the guest, and the reload
  or rollout that makes consumers such as Konnectivity agents use it. For
  cleanup or ownership changes, check whether an old payload or controller
  still uses or recreates the resource while the new release is reconciling.
- **Check admission and feature gate scope.** Trace the installed management
  CRD variant (`Default` or `TechPreviewNoUpgrade`), the HO and CPO gate checks,
  and any guest payload gate separately.
  Check whether existing HostedCluster, HostedControlPlane, or NodePool objects
  can still be updated, and what a component on an older release does with
  the field. For an optional field, check defaults, rendered objects, and
  rollout inputs when the field is unset.
- **Check embedded and packaged artifacts.** Trace what changes in installed
  manifests under `cmd/install/assets/`, generated provider CRDs, or released
  images and archives. For example, `shared-ingress/` RPM pins and packaged
  `hcp` CLI code can change shipped behavior, while a runner-only image change
  affects CI.

## Pull Secret Cycling

When changing how workers and the hosted cluster authenticate to registries, treat **HostedCluster** `spec.pullSecret`, **management-cluster** Secret data, **HCCO** reconciliation into the data plane, and optional **Global Pull Secret** (`kube-system/additional-pull-secret`) as one system. Changing only the Secret bytes in place does not change `spec.pullSecret` and therefore does not drive a **NodePool** rollout, but controllers can still propagate credentials into the control plane namespace, guest `openshift-config`, `kube-system/original-pull-secret`, and (where the Global Pull Secret DaemonSet is scheduled) kubelet configuration.

See [docs/content/how-to/common/global-pull-secret.md](docs/content/how-to/common/global-pull-secret.md) for behavior, platform and NodePool eligibility (AWS/Azure Replace vs InPlace and other platforms), merge semantics, and operational guidance.

## Fleet-Wide Rollout Impact

For existing NodePools with unchanged specs, compare
`RolloutHashWithoutVersion()` for config-only changes, `RolloutHash()` for
versioned rollout targets, and the Cluster API machine template reference.
Start with [NodePool config](hypershift-operator/controllers/nodepool/config.go),
[IgnitionPayload hashing](hypershift-operator/controllers/ignitionpayload/hash.go),
and [CAPI reconciliation](hypershift-operator/controllers/nodepool/capi.go).
An Ignition payload refresh for new nodes can leave both rollout hashes unchanged.
A machine template change can trigger replacement even when both hashes stay stable.

Check the first reconcile after an HO or payload update, including at the same
HostedCluster and NodePool release versions after an HO update. A new default,
image source, or hash formula can change rollout inputs across every existing
pool that uses the affected path. Identify whether the result is replacement,
an in-place update, or a change limited to future nodes. If the change affects
`RolloutHashWithoutVersion()` or `RolloutHash()`, the PR **must** pass
`e2e-aws-upgrade-hypershift-operator`. Changes limited to `Hash()` or
`HashWithoutVersion()` are exempt from this requirement when both rollout
hashes stay unchanged.
