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

For AWS clusters running payload 4.12 or later, CAPA comes from the HostedCluster
control plane release: `spec.controlPlaneRelease` when it is set, and
`spec.release` otherwise. The version check uses that release, not the hosted
cluster (guest) release.

If `networkInterfaceType` is set while the control plane runs 4.14–4.18, the
NodePool reports `ValidPlatformConfig=False` with a message naming the field and
the 4.19 requirement. The controller does not apply the field to the rendered
`AWSMachineTemplate`, so existing instances are not replaced and new instances
launch with the interface type already in use (ENA by default). Once the control
plane has rolled out 4.19 or later, the field is applied, and the NodePool's
instances are replaced according to its upgrade strategy (see
[Day-2 Rollout Behavior](#day-2-rollout-behavior)).

A control plane update from 4.19 to 4.20 does not by itself hold an interface
change: both releases support it. A rollback to 4.18 does hold the change,
including when clearing `spec.controlPlaneRelease` selects the older release.
If the controller cannot establish that the running and target providers support
the field on an installed cluster, it leaves the machine template's current
interface type unchanged and reports `ValidPlatformConfig=False`. A new cluster
with no previous provider rollout can use its initial control plane release.

The `hypershift.openshift.io/capi-provider-aws-image` annotation does not change
this check: a CAPA image override on an older control plane does not enable
`networkInterfaceType`.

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

# Remove the allow-all egress rule(s) that EC2 adds to every new security group.
aws ec2 revoke-security-group-egress \
  --region "$REGION" \
  --group-id "$EFA_SG_ID" \
  --ip-permissions '[{"IpProtocol":"-1","IpRanges":[{"CidrIp":"0.0.0.0/0"}]}]'

# If your VPC is IPv6-enabled, EC2 also adds an outbound ::/0 rule; revoke it too:
# aws ec2 revoke-security-group-egress \
#   --region "$REGION" \
#   --group-id "$EFA_SG_ID" \
#   --ip-permissions '[{"IpProtocol":"-1","Ipv6Ranges":[{"CidrIpv6":"::/0"}]}]'
```

EC2 gives every new security group an outbound rule that allows all traffic to
`0.0.0.0/0` (and `::/0` in IPv6-enabled VPCs). Remove those default rules as
shown, so that the group allows only the self-referencing traffic EFA needs. AWS
combines the rules of all security groups attached to an interface, so leaving
any default rule in place would widen outbound access on workers whose other
security groups are more restrictive.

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

Look up the HostedCluster's worker IAM instance profile name (`<infraID>-worker`):

```sh
INFRA_ID=$(oc get hostedcluster my-cluster -n clusters -o jsonpath='{.spec.infraID}')
echo "${INFRA_ID}-worker"
```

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
      instanceProfile: <infraID>-worker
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

Valid values for `networkInterfaceType` are `EFA`, `ENA`, or omitted. Leaving
`networkInterfaceType` omitted on a NodePool that has never set it preserves
default AWS ENA behavior without changing its existing `AWSMachineTemplate`
hash. Removing `networkInterfaceType: EFA` from a NodePool that already uses it
changes the rendered `AWSMachineTemplate`, which replaces EFA workers with ENA
workers under `Replace/RollingUpdate`.

## Day-2 Rollout Behavior

AWS cannot convert an existing EC2 network interface between ENA and EFA in
place. Changing `networkInterfaceType`, or the field taking effect once the
control plane reaches 4.19, changes the `AWSMachineTemplate`. What happens to the
existing instances depends on the NodePool's upgrade type and strategy:

- **`Replace` upgrade type with the `RollingUpdate` strategy (the default):**
  existing instances are replaced automatically with instances that use the new
  interface type, following the NodePool's `maxUnavailable` and `maxSurge`
  settings.
- **`Replace` upgrade type with the `OnDelete` strategy:** existing instances keep
  their current interface type. Each one is replaced with the new interface type
  only when you delete its Machine.
- **`InPlace` upgrade type:** existing instances keep their current interface
  type. Only instances created afterwards (for example, on scale-up or repair)
  use the new interface type.

Disabling the `AWSEFA` feature gate after a NodePool has used
`networkInterfaceType` also changes the `AWSMachineTemplate`, with the same
effect on existing instances.

## Running EFA Workloads on OpenShift

### Kernel Drivers

RHCOS 9.x worker nodes ship Red Hat-signed in-tree `efa` and `ib_uverbs` kernel
modules. When an EC2 instance boots with an EFA primary interface, the node
automatically binds the Amazon EFA PCI device (`1d0f:efa0`–`1d0f:efa3`,
depending on Nitro generation) and exposes `/dev/infiniband/uverbs0` and a
sysfs device under `/sys/class/infiniband/` (`efa_0` or a udev persistent RDMA
name such as `rdmap0s*`) without requiring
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

The configuration that has been verified on EFA workers is a root,
non-privileged workload container: `runAsUser: 0`,
`allowPrivilegeEscalation: false`, and
`capabilities: { drop: ["ALL"], add: ["IPC_LOCK"] }`, under a custom
`SecurityContextConstraints` that allows them. `CAP_IPC_LOCK` exempts RDMA memory
registration (`ibv_reg_mr()` / `fi_mr_reg()`) from the container's
`RLIMIT_MEMLOCK` limit directly; the container does not need to raise the limit
with `ulimit` (raising a finite hard limit requires `CAP_SYS_RESOURCE`, which
this configuration drops).

A configuration for non-root EFA workloads, which would raise the CRI-O default
memory-lock limit on the EFA NodePool, has not been verified yet.
`ContainerRuntimeConfig` cannot set it, because it has no field for container
ulimits.

## Known Limitations

- **Single primary EFA interface only:** CAPA currently supports setting
  `networkInterfaceType: efa` on the primary network interface only (1 EFA+ENA
  interface per node). Multi-NIC / secondary `efa-only` interfaces used by
  multi-card GPU and Trainium instances (such as `p4d`, `p5`, `trn1.32xlarge`,
  or `trn2.48xlarge`) are not supported through `AWSNodePoolPlatform`.
- **AZ and VPC locality:** AWS EFA SRD traffic is local to a single VPC and
  availability zone (instances in different subnets of the same AZ can
  communicate over EFA when their security groups allow it). Place EFA worker
  nodes that communicate over EFA in
  the same availability zone and attach the same self-referencing EFA security
  group.
- **Cluster Placement Groups:** `AWSNodePoolPlatform.placement` does not yet
  expose EC2 placement group fields (`PlacementGroupName` /
  `PlacementGroupPartition`). EFA functions without a placement group, though
  cluster placement groups are recommended for large multi-node HPC/AI runs
  (tracked in [OCPSTRAT-4141](https://redhat.atlassian.net/browse/OCPSTRAT-4141)).
