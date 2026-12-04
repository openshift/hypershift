---
title: Deploy KubeVirt HCP on Azure SNO
---

# Deploy KubeVirt HCP on Azure SNO

This recipe deploys a KubeVirt Hosted Control Plane (HCP) on a single Azure
virtual machine using the scripts in
[`contrib/kubevirt-azure/`](https://github.com/openshift/hypershift/tree/main/contrib/kubevirt-azure).
Use it for development and testing when bare-metal hardware is unavailable.

The scripts provision a Single-Node OpenShift (SNO) management cluster on an
Azure VM with nested virtualization (`/dev/kvm`), install OpenShift
Virtualization (CNV) and the HyperShift Operator, and create a KubeVirt
HostedCluster with `baseDomainPassthrough` and KubeVirt CSI storage mapping.
The management-cluster setup and HostedCluster scripts work against any
existing OpenShift cluster that supports virtualization.

!!! warning

    Running a Hosted Control Plane on an SNO management cluster is for
    development and testing only. It is not a supported production topology and
    has no high availability because the guest nodes and the management cluster
    share one host.

## Script layout

The scripts in
[`contrib/kubevirt-azure/`](https://github.com/openshift/hypershift/tree/main/contrib/kubevirt-azure)
are split into two layers plus full-lifecycle wrappers:

| Layer | Scripts | Scope |
|-------|---------|-------|
| **All-in-one wrappers** | [`create-all.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/create-all.sh), [`destroy-all.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/destroy-all.sh) | Runs Azure SNO provisioning, CNV and HyperShift setup, and KubeVirt HostedCluster creation (or full teardown) in one command. |
| **1. Azure SNO provisioning** *(optional)* | [`create-azure-sno.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/create-azure-sno.sh), [`destroy-azure-sno.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/destroy-azure-sno.sh) | Provisions and destroys an SNO management cluster on an Azure VM with nested KVM (`/dev/kvm`). |
| **2. KubeVirt HCP setup and lifecycle** *(cluster-agnostic)* | [`setup-mgmt-kubevirt.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/setup-mgmt-kubevirt.sh), [`create-kubevirt-hc.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/create-kubevirt-hc.sh), [`destroy-kubevirt-hc.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/destroy-kubevirt-hc.sh) | Runs against any OpenShift cluster targeted by `KUBECONFIG` or the active `oc` context (Azure SNO, HA OpenShift, AWS bare metal, or on-prem). |

## Prerequisites

### For all workflows

- `oc` and `jq` in `PATH`.
- `hypershift` CLI binary. The scripts search `PATH`, `./bin/hypershift`, and
  `<git-root>/bin/hypershift`, or use `HYPERSHIFT_BIN`. Build the binary from a
  checkout of [openshift/hypershift](https://github.com/openshift/hypershift)
  with `make` and a Go toolchain matching `go.mod`:

  ```shell
  make hypershift
  ```

- A Red Hat OpenShift pull secret with `registry.redhat.io` credentials, such
  as one downloaded from
  [console.redhat.com](https://console.redhat.com/openshift/install/pull-secret).
  The scripts check `~/.openshift/pull-secret.json` and `~/pull-secret.json`,
  or use `PULL_SECRET_FILE`.

### Additional prerequisites for Azure SNO

- `az` CLI logged in (`az login`), plus `curl`, `tar`, and `ssh-keygen`.
- Subscription permissions to create an Entra ID Service Principal and assign
  `Contributor`, `User Access Administrator`, and
  `Storage Blob Data Contributor`.
- An Azure DNS zone in a resource group you control. Set `BASE_DOMAIN` and
  `BASE_DOMAIN_RG` (default `os4-common`).
- `create-azure-sno.sh` downloads and caches `openshift-install` in
  `~/.cache/openshift-install/` matching `OCP_VERSION` (default `stable-5.0`).
  Set `OPENSHIFT_INSTALL_BIN` to use a local binary instead.

### Azure VM sizing

Azure `v5` D-series VMs expose nested virtualization so `/dev/kvm` is present
inside the SNO node. Set `VM_SIZE` based on how many HostedClusters and worker
VMs you plan to run:

| VM size | vCPU / RAM | Nested virtualization | Recommended for |
|---------|------------|-----------------------|-----------------|
| `Standard_D16s_v5` *(default)* | 16 vCPU / 64 GiB | Intel VT-x | 1 HostedCluster with 2 worker VMs (2 vCPU / 8 GiB each) |
| `Standard_D16as_v5` | 16 vCPU / 64 GiB | AMD-V | Lower-cost alternative to `Standard_D16s_v5` (set `AZURE_CPU_MODEL=""` or an AMD model if needed) |
| `Standard_D32s_v5` | 32 vCPU / 128 GiB | Intel VT-x | Multiple HostedClusters or larger worker VMs |

!!! tip

    The default HostedCluster runs two worker VMs with 2 vCPU and 8 GiB RAM
    each, which fits alongside the management cluster on `Standard_D16s_v5`.
    Undersizing the VM is the most common cause of slow or stuck guest
    clusters.

## Quick start

From the root of an `openshift/hypershift` checkout, export your Azure DNS zone
(and `PULL_SECRET_FILE` if it is not in `~/.openshift/pull-secret.json` or
`~/pull-secret.json`), optionally run `--dry-run`, and invoke
[`create-all.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/create-all.sh):

```shell
export BASE_DOMAIN=example.com
export BASE_DOMAIN_RG=my-dns-rg
export PULL_SECRET_FILE=/path/to/pull-secret.json

# Optional: run preflight checks and render install-config.yaml without creating resources
./contrib/kubevirt-azure/create-all.sh --dry-run

# Provision Azure SNO, install CNV and HyperShift Operator, and create a KubeVirt HostedCluster
./contrib/kubevirt-azure/create-all.sh
```

A full run takes 65 to 80 minutes: 40 to 45 minutes for Azure SNO, 10 to 15
minutes for CNV and the HyperShift Operator, and 15 to 20 minutes for the
KubeVirt HostedCluster.

Flags supported by `create-all.sh`:

- `--dry-run` runs preflight checks and renders `install-config.yaml` outside
  `INSTALL_DIR` without modifying `INSTALL_DIR` or creating Azure resources or
  Service Principals.
- `--clean` destroys existing or stale SNO state in `INSTALL_DIR` before
  recreating it.
- `--skip-sno` reuses an existing SNO cluster (or `KUBECONFIG`) and starts at
  CNV and HyperShift setup.
- `--skip-setup` skips CNV and HyperShift Operator installation when they are
  already installed.
- `--no-wait` submits the HostedCluster and exits without waiting for worker
  nodes (export the guest kubeconfig manually once ready using
  `hypershift create kubeconfig`).

To tear down both the HostedCluster and the Azure SNO management cluster in one
command (restore or unset any guest `KUBECONFIG` first; `destroy-all.sh`
targets `${INSTALL_DIR}/auth/kubeconfig` directly and stops unless `--force` is
passed if it cannot verify HostedCluster teardown or if other HostedClusters
still exist on the management cluster):

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"
./contrib/kubevirt-azure/destroy-all.sh
```

## Step-by-step workflow

To run each phase separately, or to target an existing OpenShift cluster by
skipping Step 1, run the scripts under `contrib/kubevirt-azure/`. Pass `-h` or
`--help` to any script to see its flags and active defaults.

### Step 1: Provision the Azure SNO management cluster

```shell
export BASE_DOMAIN=example.com
export BASE_DOMAIN_RG=my-dns-rg
export PULL_SECRET_FILE=/path/to/pull-secret.json

./contrib/kubevirt-azure/create-azure-sno.sh
```

[`create-azure-sno.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/create-azure-sno.sh)
creates or reuses an Entra ID Service Principal (`<user>-kv-sno-sp`), assigns
the required subscription roles, caches credentials in
`~/.azure/<SP_NAME>.json` (`0600`), downloads `openshift-install` for
`OCP_VERSION`, and writes the management kubeconfig to
`~/.local/share/azure-sno-clusters/<CLUSTER_NAME>/auth/kubeconfig`.

### Step 2: Install CNV and the HyperShift Operator

If you provisioned the Azure SNO cluster in Step 1, point `KUBECONFIG` at it
and run
[`setup-mgmt-kubevirt.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/setup-mgmt-kubevirt.sh):

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"
./contrib/kubevirt-azure/setup-mgmt-kubevirt.sh
```

If you skipped Step 1 and already have `KUBECONFIG` (or the current `oc`
context) pointing at an existing OpenShift cluster, run the script directly
without changing `KUBECONFIG`:

```shell
./contrib/kubevirt-azure/setup-mgmt-kubevirt.sh
```

Pass `--skip-cnv` or `--skip-hypershift` if you only need one component, such
as when preparing an external KubeVirt infrastructure cluster.

### Step 3: Create a KubeVirt HostedCluster

For the Azure SNO cluster from Step 1:

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"
./contrib/kubevirt-azure/create-kubevirt-hc.sh
```

For an existing OpenShift cluster where `KUBECONFIG` (or the current `oc`
context) is already set:

```shell
./contrib/kubevirt-azure/create-kubevirt-hc.sh
```

[`create-kubevirt-hc.sh`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/create-kubevirt-hc.sh)
detects the management cluster's release image and default `StorageClass`
(`managed-csi` on Azure), creates a `SingleReplica` KubeVirt HostedCluster with
`baseDomainPassthrough` and non-overlapping CIDRs (`10.132.0.0/14` and
`172.31.0.0/16`), waits for the HostedCluster version rollout and all requested
worker nodes to report `Ready`, and writes the guest kubeconfig to
`~/.kube/<HC_NAME>-kubeconfig`.

Pass `--render` to print the generated manifests without applying them, or
`--no-wait` to return after submitting the HostedCluster. If you use
`--no-wait`, export the guest kubeconfig manually against the management
cluster once the HostedCluster is ready (set `HYPERSHIFT_BIN=./bin/hypershift`
if `hypershift` is not in `PATH`):

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
HC_NAME="${HC_NAME:-${USER_PREFIX}-kv-hc}"
HC_KUBECONFIG_OUT="${HC_KUBECONFIG_OUT:-${HOME}/.kube/${HC_NAME}-kubeconfig}"
(
  umask 077
  KC_DIR="$(dirname "${HC_KUBECONFIG_OUT}")"
  mkdir -p "${KC_DIR}"
  TMP="$(mktemp "${KC_DIR}/.kubeconfig.XXXXXX")"
  if "${HYPERSHIFT_BIN:-hypershift}" create kubeconfig \
    --namespace "${HC_NAMESPACE:-clusters}" \
    --name "${HC_NAME}" > "${TMP}"; then
    mv -f "${TMP}" "${HC_KUBECONFIG_OUT}"
  else
    rm -f "${TMP}"
    exit 1
  fi
)
```

## Verify the guest cluster

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${HC_KUBECONFIG_OUT:-${HOME}/.kube/${HC_NAME:-${USER_PREFIX}-kv-hc}-kubeconfig}"
oc get nodes -o wide
oc get co
oc get sc
```

Confirm that the worker nodes are `Ready`, all ClusterOperators report
`Available=True`, and the mapped KubeVirt CSI `StorageClass` (for example,
`managed-csi` on Azure, or `kubevirt-csi-infra-default` when
`INFRA_STORAGE_CLASS=default`) exists.

## What the scripts configure

The scripts handle these version- and platform-specific requirements:

1. **Entra ID storage auth on OCP 4.22 and 5.0+.** The Azure installer sets
   `allowSharedKeyAccess: false` by default and uploads bootstrap ignition
   blobs with Entra ID auth. `create-azure-sno.sh` grants
   `Storage Blob Data Contributor` alongside `Contributor` and
   `User Access Administrator` on your Service Principal.
2. **Wildcard routes and SNO scheduling.** `setup-mgmt-kubevirt.sh` sets
   `wildcardPolicy: WildcardsAllowed` on the default `IngressController` for
   `baseDomainPassthrough`, sets `mastersSchedulable: true`, and adds the
   `node-role.kubernetes.io/control-plane` label on single-node clusters.
3. **CNV `HyperConverged` API versions.** CNV 5.0 promoted `HyperConverged`
   from `hco.kubevirt.io/v1beta1` to `hco.kubevirt.io/v1` and moved several
   fields. `setup-mgmt-kubevirt.sh` inspects the cluster API and configures:
   - `enableCommonBootImageImport: false` under `spec.workloadSources` on `v1`,
     under `spec` on `v1beta1` for CNV 4.19 and later, or under
     `spec.featureGates` on `v1beta1` for CNV 4.14 to 4.18. Disabling this
     stops parallel golden-image downloads from saturating SNO disk I/O and
     stalling etcd.
   - `defaultCPUModel: Broadwell` on Azure under
     `spec.virtualization.virtualMachineOptions` on `v1`, or under `spec` on
     `v1beta1`, to prevent CPU feature mismatches on nested virtualization.
   - A `MachineConfigPool` wait so any `virt-platform-autopilot` node reboot
     completes before the HyperShift Operator is installed.
4. **KubeVirt CAPI provider image (`IMAGE_KUBEVIRT_CAPI_PROVIDER`).** Unlike
   AWS or Azure, KubeVirt has no payload fallback when installing with
   `hypershift install` without `--image-refs`. `setup-mgmt-kubevirt.sh` passes
   `IMAGE_KUBEVIRT_CAPI_PROVIDER` through `--additional-operator-env-vars`,
   defaulting to
   `registry.redhat.io/multicluster-engine/cluster-api-provider-kubevirt-rhel9:v5.0`
   (override with `KUBEVIRT_CAPI_PROVIDER_IMAGE`). See
   [CAPI Provider Image Overrides](../../reference/capi-image-overrides.md).
5. **Non-overlapping guest CIDRs.** `create-kubevirt-hc.sh` defaults to
   `HC_CLUSTER_CIDR=10.132.0.0/14` and `HC_SERVICE_CIDR=172.31.0.0/16` so guest
   pod and service networks do not collide with the management cluster defaults
   (`10.128.0.0/14` and `172.30.0.0/16`). If you export `CLUSTER_CIDR` or
   `SERVICE_CIDR` for the management cluster, set `HC_CLUSTER_CIDR` and
   `HC_SERVICE_CIDR` to values that do not overlap with them.

## Common overrides

Configure the scripts through environment variables. The most common variables
are listed below; see
[`contrib/kubevirt-azure/README.md`](https://github.com/openshift/hypershift/blob/main/contrib/kubevirt-azure/README.md)
for the full reference.

| Variable | Default | Used by |
|----------|---------|---------|
| `CLUSTER_NAME` | `<user>-kv-sno` | `create-all.sh`, `create-azure-sno.sh`, `destroy-azure-sno.sh` |
| `OCP_VERSION` | `stable-5.0` | `create-azure-sno.sh` |
| `AZURE_REGION` | `eastus` | `create-azure-sno.sh` |
| `BASE_DOMAIN` / `BASE_DOMAIN_RG` | *(auto-detected)* / `os4-common` | `create-azure-sno.sh` |
| `VM_SIZE` | `Standard_D16s_v5` | `create-azure-sno.sh` |
| `AZURE_CPU_MODEL` | `Broadwell` | `setup-mgmt-kubevirt.sh` |
| `HYPERSHIFT_IMAGE` | `quay.io/hypershift/hypershift-operator:latest` | `setup-mgmt-kubevirt.sh` |
| `KUBEVIRT_CAPI_PROVIDER_IMAGE` | `registry.redhat.io/multicluster-engine/cluster-api-provider-kubevirt-rhel9:v5.0` | `setup-mgmt-kubevirt.sh` |
| `HC_NAME` / `HC_NAMESPACE` | `<user>-kv-hc` / `clusters` | `create-kubevirt-hc.sh`, `destroy-kubevirt-hc.sh` |
| `HC_BASE_DOMAIN` | *(empty, uses `baseDomainPassthrough`)* | `create-kubevirt-hc.sh` |
| `RELEASE_IMAGE` | *(management cluster release)* | `create-kubevirt-hc.sh` |
| `NODE_POOL_REPLICAS` / `VM_CORES` / `VM_MEMORY` | `2` / `2` / `8Gi` | `create-kubevirt-hc.sh` |
| `INFRA_STORAGE_CLASS` | *(management default StorageClass)* | `create-kubevirt-hc.sh` (set to `default` to use HyperShift's built-in default KubeVirt CSI mapping) |
| `HC_CLUSTER_CIDR` / `HC_SERVICE_CIDR` | `10.132.0.0/14` / `172.31.0.0/16` | `create-kubevirt-hc.sh` |

## Cleanup

### If you targeted an existing OpenShift cluster (skipped Step 1)

Restore your existing management cluster `KUBECONFIG` if you exported the guest
kubeconfig during verification, and delete only the HostedCluster. Do not run
`destroy-all.sh` or `destroy-azure-sno.sh`:

```shell
./contrib/kubevirt-azure/destroy-kubevirt-hc.sh
```

### If you provisioned Azure SNO in Step 1

Restore the management `KUBECONFIG` if you exported the guest kubeconfig during
verification, then destroy every HostedCluster before destroying the Azure SNO
management cluster. `destroy-all.sh` uses `${INSTALL_DIR}/auth/kubeconfig`
directly and aborts before deleting Azure SNO if it cannot verify HostedCluster
teardown or if any other HostedClusters remain on the cluster (pass `--force`
to override):

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"

# All-in-one teardown (HostedCluster and Azure SNO)
./contrib/kubevirt-azure/destroy-all.sh
```

Or tear down each layer separately (running `destroy-azure-sno.sh` only if
HostedCluster deletion succeeds):

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"

# 1. Destroy the KubeVirt HostedCluster, then destroy the Azure SNO management cluster
./contrib/kubevirt-azure/destroy-kubevirt-hc.sh && \
  ./contrib/kubevirt-azure/destroy-azure-sno.sh
```

`destroy-azure-sno.sh` keeps the reusable Service Principal (`<SP_NAME>`) and
`~/.azure/<SP_NAME>.json` for future runs. To delete the role assignments,
Service Principal, and Entra ID application registration completely (stopping
if any role assignment deletion fails so the credentials stay intact for
retry):

```shell
(
  set -euo pipefail
  USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
  CREDS_FILE="${AZURE_CREDS_FILE:-${HOME}/.azure/${SP_NAME:-${USER_PREFIX}-kv-sno-sp}.json}"
  SP_APP_ID=$(jq -r .clientId "$CREDS_FILE")
  SUB_ID=$(jq -r .subscriptionId "$CREDS_FILE")
  SP_OBJECT_ID=$(az ad sp show --id "$SP_APP_ID" --query id -o tsv)

  for ROLE in "Contributor" "User Access Administrator" "Storage Blob Data Contributor"; do
    az role assignment delete \
      --subscription "$SUB_ID" \
      --assignee-object-id "$SP_OBJECT_ID" \
      --role "$ROLE" \
      --scope "/subscriptions/${SUB_ID}"
  done
  az ad sp delete --id "$SP_APP_ID"
  az ad app delete --id "$SP_APP_ID"
  rm -f "$CREDS_FILE"
)
```

## Troubleshooting

Select the management cluster first. For the Azure SNO cluster from Step 1:

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"
```

If you skipped Step 1 and are using an existing management cluster, leave your
management `KUBECONFIG` (or active `oc` context) unchanged and run the
commands below directly:

```shell
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"

# Verify nested virtualization (/dev/kvm) on a management node
NODE=$(oc get nodes -o jsonpath='{.items[0].metadata.name}')
oc debug "node/${NODE}" -- chroot /host sh -c \
  'grep -E -c "vmx|svm" /proc/cpuinfo && ls -l /dev/kvm'

# Check CNV and HyperShift Operator health
oc get hco kubevirt-hyperconverged -n openshift-cnv
oc get pods -n hypershift
oc get hc,np -n "${HC_NAMESPACE:-clusters}"

# Inspect guest worker VMs, DataVolumes, and pods
oc get vm,vmi,dv,pvc,pods -n "${HC_NAMESPACE:-clusters}-${HC_NAME:-${USER_PREFIX}-kv-hc}"

# Inspect HyperShift Operator and KubeVirt CAPI provider logs
oc logs -n hypershift -l app=operator --tail=100
oc logs -n "${HC_NAMESPACE:-clusters}-${HC_NAME:-${USER_PREFIX}-kv-hc}" deploy/capi-provider --tail=100
```

## Related documentation

- [Create a KubeVirt HostedCluster](../../how-to/kubevirt/create-kubevirt-cluster.md)
- [Ingress and DNS](../../how-to/kubevirt/ingress-and-dns.md)
- [Configuring Storage](../../how-to/kubevirt/configuring-storage.md)
- [CAPI Provider Image Overrides](../../reference/capi-image-overrides.md)
