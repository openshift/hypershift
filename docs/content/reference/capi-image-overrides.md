# CAPI Provider Image Overrides

## Overview

HyperShift uses Cluster API (CAPI) providers to manage infrastructure for hosted clusters. The CAPI provider images used in the hosted control plane are resolved through a layered override mechanism. This document describes how CAPI provider images are selected, which platforms have overrides, and a backward compatibility pinning mechanism active on specific release branches.

## Image Resolution Priority

For each platform, the CAPI provider image is resolved in the following order (lowest to highest priority):

1. **Payload image** -- from the hosted cluster's OCP release payload (via `platform.go` `GetPlatform()`)
2. **Environment variable override** -- from the HyperShift operator's own image references (set via `support/images/envvars.go`), meaning the image version is determined by the HyperShift operator, **not** the hosted cluster's payload
3. **Annotation override** -- explicit per-HostedCluster annotation (always wins)

When multiple sources are present, the highest-priority source takes effect. If no override is set, the image falls back to the next lower priority level.

!!! note "Agent"
    Agent does not use a payload image. It has a hardcoded default (`quay.io/edge-infrastructure/cluster-api-provider-agent:latest`), which the env var and annotation can then override.

!!! warning "KubeVirt"
    KubeVirt does not use a payload image and has **no fallback default**. If neither the env var (`IMAGE_KUBEVIRT_CAPI_PROVIDER`) nor the annotation is set, the image resolution returns an error. The env var or annotation **must** be set for KubeVirt clusters to function.

## Per-Platform Behavior

The table below includes the core CAPI manager (`cluster-capi-controllers`) and all per-platform CAPI providers. The core manager is separate from the platform-specific providers -- it runs the shared CAPI controller logic, while each platform provider handles infrastructure-specific operations.

| Component | Env Var | Annotation | Payload Image Used? | Override Behavior | First Branch |
|-----------|---------|------------|---------------------|-------------------|--------------|
| Core CAPI manager | -- | `hypershift.openshift.io/capi-manager-image` | Yes (from payload) | Annotation overrides payload image; backward compat pinning applies (see below) | release-4.14+ |
| AWS | `IMAGE_AWS_CAPI_PROVIDER` | `hypershift.openshift.io/capi-provider-aws-image` | Yes (payload >= 4.12) | Env var only overrides for `payloadVersion < 4.12` (version-gated) | release-4.14+ |
| Azure | `IMAGE_AZURE_CAPI_PROVIDER` | `hypershift.openshift.io/capi-provider-azure-image` | Yes, but always overridden | Env var always overrides (no version check) | release-4.14+ |
| GCP | `IMAGE_GCP_CAPI_PROVIDER` | `hypershift.openshift.io/capi-provider-gcp-image` | Yes, but always overridden | Env var always overrides | release-4.22+ (stub on 4.21) |
| OpenStack | `IMAGE_OPENSTACK_CAPI_PROVIDER` | `hypershift.openshift.io/capi-provider-openstack-image` | Yes, but always overridden | Env var always overrides | release-4.17+ |
| PowerVS | `IMAGE_POWERVS_CAPI_PROVIDER` | `hypershift.openshift.io/capi-provider-powervs-image` | Yes, but always overridden | Env var always overrides | release-4.14+ |
| KubeVirt | `IMAGE_KUBEVIRT_CAPI_PROVIDER` | `hypershift.openshift.io/capi-provider-kubevirt-image` | No (never from payload) | Always from env var or annotation (no fallback -- errors if absent) | release-4.14+ |
| Agent | `IMAGE_AGENT_CAPI_PROVIDER` | `hypershift.openshift.io/capi-provider-agent-image` | No (hardcoded default `quay.io/edge-infrastructure/cluster-api-provider-agent:latest`) | Always from env var or hardcoded default | release-4.14+ |

### How Environment Variable Overrides Work

The environment variables listed above (e.g. `IMAGE_AZURE_CAPI_PROVIDER`) are set on the HyperShift operator Deployment by the installation tooling. They are populated from the HyperShift operator's own image references file (`support/images/envvars.go`), which maps OCP release payload image names to environment variables.

In all standard installation methods -- including MCE (Multicluster Engine) and the `hypershift install` CLI -- these env vars are set automatically. When an env var is present, it takes precedence over the payload image. The practical effect is that the CAPI provider version is determined by the **HyperShift operator version**, not the hosted cluster's OCP payload version.

!!! note
    AWS is the only platform where the hosted cluster's OCP payload determines the CAPI provider image (for payloads >= 4.12). For all other platforms, the image is always determined by the HyperShift operator.

## Backward Compatibility: CAPI v1beta2 Image Pinning

### Background

Starting with OCP 4.21, the upstream CAPI v1.11 bump introduced the `v1beta2` API version. Since HyperShift did not support CAPI `v1beta2` until 5.0, a backward compatibility mechanism pins specific CAPI images to their 4.20.10 equivalents (which ship CAPI v1.10 / `v1beta1` only) for releases 4.21 and 4.22.

Separately, on `main` and `release-5.0+` (where HyperShift compiles against CAPI v1.11+), hosted clusters running OCP **below 4.21** ship a CAPI controller that writes status via `v1beta1`. The `v1beta1`→`v1beta2` conversion webhook drops the `status.phase` field, leaving it permanently empty. Additionally, on large environments this causes congestion on the API server due to high conversion volumes.
To fix this, the core CAPI manager image is pinned to a known-good OCP 4.22 build that writes status through `v1beta2` natively. This removes the need for conversion.

### Implementation

The pinning is implemented in `support/backwardcompat/backwardcompat.go` via the `GetBackwardCompatibleCAPIImage()` function. The behaviour depends on the branch and the hosted cluster's payload version:

- **release-4.21 / release-4.22** -- for payload version >= 4.21.0, the function extracts the CAPI images from a pinned 4.20.10 release instead of the hosted cluster's own payload.
- **main / release-5.0+** -- for payload version < 4.21.0, the function returns a pinned OCP 4.22 `cluster-capi-controllers` image. For versions >= 4.21.0 it returns an empty string and the standard image resolution priority applies.

In both cases an explicit `hypershift.openshift.io/capi-manager-image` annotation on the HostedCluster takes priority over the pinned image.

Pinned images:

```text
# release-4.21 / release-4.22 -- 4.20.10-multi release payload
quay.io/openshift-release-dev/ocp-release@sha256:7f183e9b5610a2c9f9aabfd5906b418adfbe659f441b019933426a19bf6a5962

# main / release-5.0+ -- cluster-capi-controllers component image from OCP 4.22
quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:c5c3e36db897fae332284e1a681044cd6997a70e8cb9059f810385352e7575ac
```

The OCP 4.22 component digest is stored directly in the function to avoid needing a pull-secret lookup or release payload extraction at reconciliation time.

### Affected Components

On **release-4.21 / release-4.22**, the pinning applies to these three components:

- **`cluster-capi-controllers`** (core CAPI manager) -- overridden in `hostedcluster_controller.go`
- **`aws-cluster-api-controllers`** (CAPA) -- overridden in `platform.go`
- **`azure-cluster-api-controllers`** (CAPZ) -- overridden in `platform.go`

On **main / release-5.0+**, only the core CAPI manager (`cluster-capi-controllers`) is pinned. Per-platform CAPI providers are not affected.

The following platforms are **not affected** by pinning on any branch: PowerVS, OpenStack, GCP, KubeVirt, Agent.

### Branch Status

| Branch | Pinning Active? | Pinned Components | Notes |
|--------|-----------------|-------------------|-------|
| release-4.20 | No | -- | Not needed -- already ships CAPI v1.10 |
| release-4.21 | Yes | `cluster-capi-controllers`, CAPA (AWS), CAPZ (Azure) | Pins to 4.20.10 for payloads >= 4.21 |
| release-4.22 | Yes | `cluster-capi-controllers`, CAPA (AWS), CAPZ (Azure) | Pins to 4.20.10 for payloads >= 4.21 |
| release-5.0+ | Yes | `cluster-capi-controllers` | Pins to OCP 4.22 CAPI manager for payloads < 4.21 |
| main | Yes | `cluster-capi-controllers` | Pins to OCP 4.22 CAPI manager for payloads < 4.21 |

!!! note
    The 4.20.10 pinning was removed once HyperShift gained the ability to compile with CAPI v1.11+, tracked under CNTRLPLANE-2207. The related `v1beta2` client migration is tracked separately under CNTRLPLANE-1200. On `main` and `release-5.0+` the 4.20.10 pinning is replaced by the < 4.21 phase-conversion + congestion avoidance pinning.

### Introducing PRs

- [OCPBUGS-74247: CAPI image overrides aware of registry config](https://github.com/openshift/hypershift/pull/7575) -- initial implementation (merged to main)
- [OCPBUGS-86295: CAPI image overrides aware of registry config](https://github.com/openshift/hypershift/pull/8559) -- backport to release-4.21
- [OCPBUGS-123171: CAPI manager pinning below 4.19 to fix phase conversion](https://github.com/openshift/hypershift/pull/9615) -- OCP 4.22 CAPI manager pinning for payloads < 4.19
- [OCPBUGS-140990: fix(capi): extend CAPI manager override up to 4.20](https://github.com/openshift/hypershift/pull/10306) -- OCP 4.22 CAPI manager pinning extended from < 4.19 to < 4.21

### Known Issues

In disconnected environments, pinned images are not part of the hosted cluster payload's `image-references`, so `oc-mirror` does not discover them automatically:

- On **release-4.21/4.22**: users must manually mirror the 4.20.10 release. Tracked under OCPBUGS-74263 and OCPBUGS-86056.
- On **main/5.0+**: users must manually mirror the OCP 4.22 `cluster-capi-controllers` image listed above; the HyperShift operator applies its registry overrides to it. Tracked under OCPBUGS-123171 and OCPBUGS-140990.

Before upgrading the HyperShift operator on **main/5.0+**, operators with a matching `--registry-overrides` rule must verify that the configured mirror contains the pinned CAPI manager image at the required digest. Existing clusters can switch from Quay to that mirror on the next reconciliation. Mirroring the hosted cluster release alone does not copy this pinned image. This check also applies to connected installations: if management nodes cannot pull the pinned digest from the mirror, the CAPI manager rollout can stall even when Quay remains reachable.

## Core CAPI Manager Client Rate Limits

On `main`, the HyperShift operator starts the core CAPI manager (`cluster-capi-controllers`) with explicit client-side rate limits:

```text
--kube-api-qps=100
--kube-api-burst=200
--clustercache-client-qps=100
--clustercache-client-burst=200
```

`--kube-api-*` limit the manager's client for the management cluster API server. `--clustercache-client-*` limit the client it uses to reach the hosted cluster's API server.

The flags are added when either of these is true:

- the hosted cluster's payload version is 4.19 or later, or
- the manager runs the backward compatibility pinned image described above (payloads below 4.21 without an annotation override).

When `hypershift.openshift.io/capi-manager-image` sets any other image and the payload version is below 4.19, the flags are not added. CAPI manager builds from before OCP 4.19 may not register them. For example, the OCP 4.18 build only has the older `--clustercachetracker-client-*` flags and fails to start with `--clustercache-client-*`.

!!! warning
    Like the other version-gated CAPI manager arguments, from payload version 4.19 onwards these flags are added whatever image the annotation sets. For hosted clusters at payload version 4.19 or later, an image set with `hypershift.openshift.io/capi-manager-image` must be a `cluster-capi-controllers` build that registers these flags, such as the one shipped in the hosted cluster's own payload. An image that does not register them fails to start with an `unknown flag` error.

## Related Files

- `support/backwardcompat/backwardcompat.go` -- backward compatibility image pinning
- `hypershift-operator/controllers/hostedcluster/internal/platform/platform.go` -- `GetPlatform()` payload image lookup
- `hypershift-operator/controllers/hostedcluster/internal/platform/{aws,azure,gcp,kubevirt,agent,openstack,powervs}/` -- per-platform `CAPIProviderDeploymentSpec()`
- `support/images/envvars.go` -- env var to payload image name mapping
- `hypershift-operator/controllers/hostedcluster/hostedcluster_controller.go` -- CAPI manager image override
- `control-plane-operator/controllers/hostedcontrolplane/v2/capi_manager/deployment.go` -- CAPI manager arguments, including the client rate limits
