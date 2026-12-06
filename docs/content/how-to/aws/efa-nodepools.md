---
title: AWS Elastic Fabric Adapter (EFA) NodePools
---

# AWS Elastic Fabric Adapter (EFA) NodePools

AWS Elastic Fabric Adapter (EFA) is a network interface for Amazon EC2 instances
that enables OS-bypass communication via the Scalable Reliable Datagram (SRD)
protocol. EFA provides low-latency, high-throughput inter-node networking for
distributed AI/ML training (NCCL) and HPC (MPI) workloads.

You can enable EFA on the primary network interface of AWS NodePool worker
instances by setting `spec.platform.aws.networkInterfaceType: EFA` on a
`NodePool`.

!!! important "Tech Preview"

    AWS EFA NodePool support is gated by the `AWSEFA` feature gate, which is
    part of the `TechPreviewNoUpgrade` feature set. The HyperShift Operator (HO)
    must be installed with `--tech-preview-no-upgrade` for
    `spec.platform.aws.networkInterfaceType` to be present in the `NodePool` CRD
    and reconciled by the operator. See [Feature Gates](../feature-gates.md).

    Production ROSA HCP installations do not enable `--tech-preview-no-upgrade`,
    so this field is not available on production ROSA HCP management clusters
    until the `AWSEFA` feature gate is promoted to the `Default` feature set.

## Prerequisites and Requirements

### Hosted Control Plane Version

`spec.platform.aws.networkInterfaceType` requires a HostedCluster control plane
running **OpenShift 4.19 or later**, because downstream
`cluster-api-provider-aws` (CAPA) added `AWSMachineSpec.NetworkInterfaceType`
support in OpenShift 4.19.

For AWS clusters running payload 4.12 or later, CAPA is selected from the
HostedCluster release payload (not the HyperShift Operator image). If
`networkInterfaceType` is set on a 4.14–4.18 HostedCluster, the NodePool reports
`ValidPlatformConfig=False` with a message naming the field and the 4.19
requirement. The controller leaves the field out of the rendered
`AWSMachineTemplate`, so existing instances are not replaced and new instances
launch with the default interface type (ENA). Once the HostedCluster control
plane runs 4.19 or later, the field is applied and the NodePool's instances are
replaced with EFA-enabled instances. A HostedCluster that overrides the CAPA
image with the `hypershift.openshift.io/capi-provider-aws-image` annotation is
exempt from this check. See
[CAPI Image Overrides](../../reference/capi-image-overrides.md).

### EFA-Capable EC2 Instance Types

You must select an EC2 instance type that supports EFA in your target region and
availability zone (for example, `c5n.9xlarge`, `c5n.18xlarge`, `hpc7g.4xlarge`,
`g5.8xlarge`, `p4d.24xlarge`, `p5.48xlarge`, `trn1.32xlarge`, or
`trn2.48xlarge`). Verify EFA support in your region with:

```bash
aws ec2 describe-instance-types \
  --region us-east-2 \
  --filters "Name=network-info.efa-supported,Values=true" \
  --query 'InstanceTypes[].InstanceType' \
  --output table
```

HyperShift does not check the instance type against EFA support. If the instance
type does not support EFA, EC2 rejects the launch (for example,
`UnsupportedOperation: EFA interfaces are not supported on t3.micro`), and the
error is reported only in the NodePool `AllMachinesReady` condition. See the
[AWS EFA documentation](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/efa.html)
for the supported instance types.

### Self-Referencing EFA Security Group

AWS EFA SRD traffic requires a security group attached to the EFA network
interface that allows **all inbound and outbound traffic (`IpProtocol: -1`) from
and to itself**. HyperShift's default worker security group intentionally allows
only required cluster ports and does not include this rule.

Create a dedicated security group in the HostedCluster VPC and pass its ID via
`spec.platform.aws.securityGroups`:

```bash
EFA_SG_ID=$(aws ec2 create-security-group \
  --region "$REGION" \
  --vpc-id "$VPC_ID" \
  --group-name "${CLUSTER_NAME}-efa-sg" \
  --description "Self-referencing all-traffic SG for AWS EFA SRD" \
  --query GroupId --output text)

aws ec2 authorize-security-group-ingress \
  --region "$REGION" \
  --group-id "$EFA_SG_ID" \
  --ip-permissions "[{\"IpProtocol\":\"-1\",\"UserIdGroupPairs\":[{\"GroupId\":\"$EFA_SG_ID\"}]}]"

aws ec2 authorize-security-group-egress \
  --region "$REGION" \
  --group-id "$EFA_SG_ID" \
  --ip-permissions "[{\"IpProtocol\":\"-1\",\"UserIdGroupPairs\":[{\"GroupId\":\"$EFA_SG_ID\"}]}]"
```

HyperShift automatically preserves the cluster's default worker security group
alongside any user-supplied security groups in `spec.platform.aws.securityGroups`.

## Creating an EFA NodePool

### Using the HyperShift CLI

```bash
hypershift create nodepool aws \
  --cluster-name "$CLUSTER_NAME" \
  --namespace clusters \
  --name efa-workers \
  --replicas 2 \
  --instance-type c5n.9xlarge \
  --subnet-id "$SUBNET_ID" \
  --securitygroup-id "$EFA_SG_ID" \
  --network-interface-type EFA
```

### Using a NodePool Manifest

```yaml
apiVersion: hypershift.openshift.io/v1beta1
kind: NodePool
metadata:
  name: efa-workers
  namespace: clusters
spec:
  arch: amd64
  clusterName: my-cluster
  management:
    autoRepair: false
    upgradeType: Replace
  platform:
    type: AWS
    aws:
      instanceProfile: my-cluster-worker-profile
      instanceType: c5n.9xlarge
      networkInterfaceType: EFA
      rootVolume:
        size: 120
        type: gp3
      securityGroups:
        - id: sg-0123456789abcdef0
      subnet:
        id: subnet-0123456789abcdef0
  release:
    image: quay.io/openshift-release-dev/ocp-release:4.22.0-x86_64
  replicas: 2
```

Valid values for `networkInterfaceType` are `EFA`, `ENA`, or omitted (which
preserves default AWS ENA behavior without changing existing `AWSMachineTemplate`
hashes).

## Day-2 Rollout Behavior (Replace vs. InPlace)

AWS cannot convert an existing EC2 network interface between ENA and EFA in
place:

- **`Replace` upgrade type (recommended):** Changing `networkInterfaceType`
  updates the `AWSMachineTemplate` spec hash and triggers a rolling replacement
  of EC2 instances in the NodePool.
- **`InPlace` upgrade type:** Changing `networkInterfaceType` affects only newly
  provisioned instances (for example, during scale-up or replacement); existing
  instances retain their original network interface type.

## Running EFA Workloads on OpenShift

### Kernel Drivers

RHCOS 9.x worker nodes ship Red Hat-signed in-tree `efa` and `ib_uverbs` kernel
modules. When an EC2 instance boots with an EFA primary interface, the node
automatically binds the EFA PCI device (`1d0f:efa0`) and exposes
`/dev/infiniband/uverbs0` and `/sys/class/infiniband/efa_0` without requiring
Kernel Module Management (KMM) or custom `MachineConfig` kernel modules.

### Device Plugin

HyperShift does **not** install or manage the Kubernetes EFA device plugin
(`aws-efa-k8s-device-plugin`). To schedule pods using `vpc.amazonaws.com/efa`
extended resources, deploy the device plugin on the hosted cluster in a
privileged namespace with the `privileged` SCC. Workloads that request
`vpc.amazonaws.com/efa` through the plugin do not need to be privileged
themselves (see below).

The HyperShift `e2e-v2` EFA test mounts `/dev/infiniband` directly instead of
installing the device plugin, so its short-lived traffic pods run privileged
with host networking (needed to read the EFA hardware counters). That
configuration is a test shortcut, not a pattern for production workloads.

### Memory Locking (`RLIMIT_MEMLOCK` and `CAP_IPC_LOCK`)

EFA SRD (`FI_EP_RDM`) pins DMA memory regions via `ibv_reg_mr()` / `fi_mr_reg()`.
OpenShift's default CRI-O `RLIMIT_MEMLOCK` is `8192` KiB, which causes
`fi_mr_reg()` to fail with `ENOMEM (-12)` under a non-root UID even when
`CAP_IPC_LOCK` is granted.

Workloads using EFA SRD require one of the following:

- **Non-root pods (recommended):** Configure CRI-O
  `default_ulimits = ["memlock=-1:-1"]` on the EFA NodePool (via a
  `ContainerRuntimeConfig` or `MachineConfig` attached through
  `NodePool.spec.config`) and grant `CAP_IPC_LOCK` via a dedicated
  `SecurityContextConstraints` (without needing `privileged: true`).
- **Root, non-privileged pods:** Run the workload container with `runAsUser: 0`,
  `allowPrivilegeEscalation: false`, and `capabilities: { drop: ["ALL"], add: ["IPC_LOCK"] }`
  under a custom `SecurityContextConstraints`.

## Known Limitations

- **Single primary EFA interface only:** CAPA currently supports setting
  `networkInterfaceType: efa` on the primary network interface only (1 EFA+ENA
  interface per node). Multi-NIC / secondary `efa-only` interfaces used by
  multi-card GPU and Trainium instances (such as `p4d`, `p5`, `trn1.32xlarge`,
  or `trn2.48xlarge`) are not supported through `AWSNodePoolPlatform`.
- **AZ and VPC locality:** AWS EFA SRD traffic is local to a single VPC and
  subnet/availability zone. Place EFA worker nodes that communicate over EFA in
  the same availability zone and attach the same self-referencing EFA security
  group.
- **Cluster Placement Groups:** `AWSNodePoolPlatform.placement` does not yet
  expose EC2 placement group fields (`PlacementGroupName` /
  `PlacementGroupPartition`). EFA functions without a placement group, though
  cluster placement groups are recommended for large multi-node HPC/AI runs
  (tracked in [OCPSTRAT-4141](https://redhat.atlassian.net/browse/OCPSTRAT-4141)).
