# Etcd PVC Pending Due to Zone Topology Mismatch

## Symptom

The HostedCluster's `EtcdAvailable` condition is `False` with reason `EtcdPVCPending`. The message names the PVC and its StorageClass. For example, when the PVC has no Warning events, the message is:

```
Etcd PVC data-etcd-0 has been pending for more than 10m0s (StorageClass "premiumv2-csi")
```

If the PVC has Warning events, their messages are appended after a colon.

The `EtcdPVCPending` reason means only that an etcd PVC has stayed `Pending` for longer than the grace period. On its own, it does not prove a zone topology mismatch. Confirm the cause with the diagnosis steps below before you apply the resolution on this page.

## Diagnosis

Run these checks against the management cluster.

1. Inspect the events for the pending PVC. Check whether the provisioning failures refer to availability zones or topology:

    ```sh
    kubectl describe pvc <pvc-name> -n <hosted-control-plane-namespace>
    ```

2. Inspect the zone topology labels on the management cluster nodes, as shown in [Step 1](#step-1-add-a-zonal-node-pool). Bare numeric zone values (for example, `0`) or an empty `topology.disk.csi.azure.com/zone` label match the cause described below.

If the events or node labels point to a different problem, such as a missing StorageClass, quota limits, or permissions, this page does not apply.

## Cause

Some Azure StorageClasses, such as `PremiumV2_LRS`, require zone-aware provisioning. The Azure Disk CSI driver validates that nodes have a region-qualified zone label (for example, `centralus-1`) in `topology.disk.csi.azure.com/zone` before provisioning a disk.

When the management cluster's nodes were **not** deployed into availability zones (that is, without `--availability-zones`), `cloud-provider-azure` falls back to `platformFaultDomain` when labelling `topology.kubernetes.io/zone`. This produces a bare, 0-based value (for example, `0`, `1`, `2`), which `IsValidAvailabilityZone()` in the Azure Disk CSI driver rejects. The CSI zone label ends up empty, and the PVC cannot bind.

## Resolution

Two things are needed: management cluster nodes deployed into availability zones, and control plane pods, including etcd, constrained to those nodes. Adding zonal nodes alone does not move any pod. The existing non-zonal nodes stay eligible, so the scheduler can still choose one of them for the etcd pod, and the PVC then stays `Pending`.

The steps below set the placement when a hosted cluster is created. For a hosted cluster that already exists, see [Existing hosted clusters](#existing-hosted-clusters).

!!! warning

    - Adding a node pool does not move a pod that is already running or already assigned to a node.
    - Changing placement does not move a provisioned disk. A zonal disk, such as one with the `PremiumV2_LRS` SKU, cannot be attached to a node in another zone.
    - This page does not describe an in-place placement change or migration for an existing hosted cluster.
    - Do not drain nodes in bulk, edit the etcd StatefulSet or the HostedControlPlane directly, force-delete etcd pods, delete etcd PVCs, or add or change topology labels on nodes by hand. The operators reconcile the StatefulSet and the HostedControlPlane, and the cloud provider and the CSI driver set the topology labels.

### Step 1: Add a zonal node pool

AKS cannot change the availability zones of an existing node pool. Add a new node pool with availability zones instead. Give its nodes a label that only the zonal nodes carry, so that you can select them in [Step 3](#step-3-set-the-node-selector-when-you-create-the-hosted-cluster):

```sh
az aks nodepool add \
  --resource-group <resource-group> \
  --cluster-name <cluster-name> \
  --name <nodepool-name> \
  --zones 1 2 3 \
  --labels <placement-label-key>=<placement-label-value> \
  ...
```

- Choose your own label key. Do not use a `topology.kubernetes.io/*` or `topology.disk.csi.azure.com/*` key, or a key that AKS reserves, such as `kubernetes.azure.com/*`.
- If your control plane placement relies on node labels or taints, such as `hypershift.openshift.io/control-plane` or `hypershift.openshift.io/cluster`, configure the new node pool with them too. See [Distribute Hosted Cluster workloads](../../distribute-hosted-cluster-workloads.md).
- Node pool creation fails if the VM size does not support the requested availability zones in the region.

Verify that nodes carry region-qualified zone labels:

```sh
kubectl get nodes -o custom-columns=\
NAME:.metadata.name,\
ZONE:'.metadata.labels.topology\.kubernetes\.io/zone',\
CSIZONE:'.metadata.labels.topology\.disk\.csi\.azure\.com/zone'
```

Expected output shows values like `centralus-1`, not bare numbers like `0`:

```
NAME              ZONE           CSIZONE
aks-nodepool-0    centralus-1    centralus-1
aks-nodepool-1    centralus-2    centralus-2
```

### Step 2: Check the placement before you create the hosted cluster

The setting that controls control plane placement is `HostedCluster.spec.nodeSelector`. The HyperShift operator copies it to the HostedControlPlane. The control plane operator then sets it as the `nodeSelector` of the pod template of **every** control plane Deployment and StatefulSet of that hosted cluster, not only etcd.

Before you create the hosted cluster, confirm all of the following. If any check fails, fix the node pools or the planned selector first.

1. The matching nodes can run the whole control plane of the hosted cluster, not only etcd. They need enough CPU and memory, and the control plane pods must tolerate any taints on them.
2. The matching nodes cover enough zones for the availability policy. With `spec.controllerAvailabilityPolicy: HighlyAvailable`, etcd runs three members, and each member requires its own zone (`topology.kubernetes.io/zone`) and its own node. You therefore need matching nodes in at least three zones. With `SingleReplica`, etcd runs one member.
3. The selector includes every label that your placement requires. For example, the dedicated request serving topology requires `hypershift.openshift.io/control-plane: "true"` in the selector, and the request serving nodes must also match the rest of the selector.
4. The etcd StorageClass uses `volumeBindingMode: WaitForFirstConsumer`. In this mode, the volume is provisioned after the pod is scheduled and follows the pod's scheduling constraints, including its node selector. In `Immediate` mode, the volume is provisioned when the PVC is created, regardless of where the pod will run, so a node selector does not help.

    ```sh
    kubectl get storageclass <storage-class-name> -o jsonpath='{.volumeBindingMode}{"\n"}'
    ```

### Step 3: Set the node selector when you create the hosted cluster

Set the selector in `spec.nodeSelector` of the HostedCluster manifest, or with the `--node-selector` flag when you run `hypershift create cluster azure`:

```sh
hypershift create cluster azure \
  --node-selector <placement-label-key>=<placement-label-value> \
  ...
```

### Step 4: Verify the placement

These checks are read-only.

1. Check that the etcd StatefulSet pod template contains the selector, and compare the ready replica count with the desired count:

    ```sh
    kubectl get statefulset etcd -n <hosted-control-plane-namespace> \
      -o jsonpath='{.spec.template.spec.nodeSelector}{"\n"}ready={.status.readyReplicas}/{.spec.replicas}{"\n"}'
    ```

2. Check where each etcd pod runs:

    ```sh
    kubectl get pods -n <hosted-control-plane-namespace> -l app=etcd -o custom-columns=\
    NAME:.metadata.name,\
    PHASE:.status.phase,\
    NODE:.spec.nodeName
    ```

    Then check that each node matches the selector and carries region-qualified zone labels:

    ```sh
    kubectl get node <node-name> \
      -L <placement-label-key>,topology.kubernetes.io/zone,topology.disk.csi.azure.com/zone
    ```

3. Check that each etcd member's claim is `Bound`, including the claim named in any earlier `EtcdPVCPending` message (for example, `data-etcd-0`). Then check that the zone in the node affinity of the bound volume matches the zone of the pod's node:

    ```sh
    kubectl get pvc -n <hosted-control-plane-namespace> -l app=etcd -o custom-columns=\
    NAME:.metadata.name,\
    STATUS:.status.phase,\
    VOLUME:.spec.volumeName,\
    STORAGECLASS:.spec.storageClassName

    kubectl get pv <volume-name> -o jsonpath='{.spec.nodeAffinity}{"\n"}'
    ```

4. Check the `EtcdAvailable` condition:

    ```sh
    kubectl get hostedcluster <hosted-cluster-name> -n <hosted-cluster-namespace> \
      -o jsonpath='{.status.conditions[?(@.type=="EtcdAvailable")].status} {.status.conditions[?(@.type=="EtcdAvailable")].reason}{"\n"}'
    ```

    The expected output is `True QuorumAvailable`. The condition becomes `True` as soon as a quorum of members is ready (two of three when highly available). It does not mean that every member is ready, so also confirm in the first check that the ready replica count equals the desired count.

### If etcd does not become ready

These checks are read-only. First, check whether the affected etcd pod has been assigned to a node, that is, whether `NODE` in the pod listing is set.

**The pod is `Pending` and not assigned to a node**

- Run `kubectl describe pod <etcd-pod-name> -n <hosted-control-plane-namespace>` and read the `FailedScheduling` events. They name the constraint that excluded the nodes, for example a node selector or affinity mismatch, insufficient resources, pod anti-affinity, an untolerated taint, or a volume node affinity conflict.
- If the events show that the matching zonal nodes lack capacity or the expected labels, or carry taints that the control plane pods do not tolerate, correct the zonal node pool. Do not edit the pod, the StatefulSet, or the HostedCluster placement.
- Otherwise, stop and follow the guidance in [Existing hosted clusters](#existing-hosted-clusters).

**The pod is assigned to a node but is not `Running` and ready**

- Changing the node selector does not move a pod that is already assigned to a node.
- Check the zone labels of the node and the zone in the node affinity of the pod's volume, if the claim is bound. Read the pod events for volume attach or mount errors, and the logs of the etcd containers.
- Stop and follow the guidance in [Existing hosted clusters](#existing-hosted-clusters). Do not delete the pod or the PVC, or drain nodes, to force the pod elsewhere.

**The claim stays `Pending`**

- Run `kubectl describe pvc` for the claim again and read the provisioning events. Confirm that every node that matches the selector has a region-qualified `topology.disk.csi.azure.com/zone` label, and that the StorageClass uses `WaitForFirstConsumer`.

### Existing hosted clusters

This page does not provide a generic procedure to change the placement of an existing hosted cluster or to move its etcd members, for these reasons:

- Changing `HostedCluster.spec.nodeSelector` changes the pod template of every control plane Deployment and StatefulSet of the hosted cluster, so all of them roll out new pods, not only etcd.
- A StatefulSet rolling update replaces pods from the highest ordinal to the lowest and does not target the pending member first. Depending on the management cluster's Kubernetes version and enabled features, the controller can restart a healthy member while another member is down, which can cost a highly available etcd its quorum. The etcd PodDisruptionBudget does not limit StatefulSet rolling updates.
- A pod that is already assigned to a node stays on that node. A bound disk stays in its zone, and `spec.etcd.managed.storage.persistentVolume.storageClassName` cannot be changed after it is set.

For an existing hosted cluster, use the read-only checks in [Step 4](#step-4-verify-the-placement) and [If etcd does not become ready](#if-etcd-does-not-become-ready) to record the current state. Then stop and follow the documented [Etcd Recovery](../../disaster-recovery/etcd-recovery.md) and [Disaster Recovery](../../disaster-recovery/index.md) guidance, or the migration and recovery procedure documented for your deployment, rather than improvising one.

If the hosted cluster is new and its first etcd claim is still `Pending`, see [New hosted cluster with no ready etcd member](#new-hosted-cluster-with-no-ready-etcd-member) instead.

### New hosted cluster with no ready etcd member

A new hosted cluster whose first etcd claim has never bound has never had a ready etcd member, and it has no etcd data or snapshot to restore. Restoring is not the next step, because the documented procedures do not apply to this state and do not address initial provisioning:

- [Single Node Recovery](../../disaster-recovery/etcd-recovery.md#single-node-recovery) and automatic recovery replace one failed member of an etcd cluster whose other members are healthy, so that quorum is kept.
- [Recovery from Quorum Loss](../../disaster-recovery/etcd-recovery.md#recovery-from-quorum-loss) restores a snapshot into an existing highly available hosted cluster. It requires accessible volumes for all three members.
- The restore procedures in [Disaster Recovery](../../disaster-recovery/index.md) start from a backup that was taken earlier.
- None of these procedures provisions the first volume, or changes the placement and topology constraints that determine where it is provisioned.

The warnings in [Resolution](#resolution) still apply: do not improvise an in-place placement change or migration. Instead, escalate with evidence from the read-only checks on this page:

1. Collect the following:
    - The output of `kubectl describe pvc` for the pending claim and `kubectl describe pod` for its etcd pod, including their events.
    - The etcd StorageClass, from `kubectl get storageclass <storage-class-name> -o yaml`.
    - The node zone labels from [Step 1](#step-1-add-a-zonal-node-pool), and the etcd pod placement and node labels from [Step 4](#step-4-verify-the-placement).
    - The `EtcdAvailable` condition message of the HostedCluster:

        ```sh
        kubectl get hostedcluster <hosted-cluster-name> -n <hosted-cluster-namespace> \
          -o jsonpath='{.status.conditions[?(@.type=="EtcdAvailable")].message}{"\n"}'
        ```

    - The versions involved: the management cluster Kubernetes version (`kubectl version`), the HyperShift Operator image, in the default `hypershift` namespace (`kubectl get deployment operator -n hypershift -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'`), and the hosted cluster release image (`spec.release.image`).
2. Before you share the evidence publicly, redact credentials, tokens, kubeconfigs, pull secrets, certificates, and sensitive identifiers such as Azure subscription and tenant IDs, resource IDs, resource group names, host names, and IP addresses.
3. Decide where to escalate:
    - Consider an Azure support request only if the collected evidence points to AKS or the Azure Disk CSI driver, and the issue is covered by your Azure support plan and the AKS support policies. A bare or empty zone label alone does not show an AKS or driver fault: as described in [Cause](#cause), it is expected on nodes that are not deployed into availability zones. The [AKS repository README](https://github.com/Azure/AKS#readme) describes the official Azure support channels and links the AKS support policies. Describe only the AKS or Azure Disk behavior.
    - Running upstream HyperShift on AKS does not by itself qualify for product support. As described in [Versioning Support](../../../reference/versioning-support.md#production-use-cases), production support requires a downstream product that bundles a supported build of the HyperShift Operator. If you installed HyperShift through such a product, follow that product's support terms.

## Notes

- `AzureNodePoolPlatform.availabilityZone` is optional because some Azure regions do not support availability zones. Non-zonal configurations are valid, but they are incompatible with zone-aware StorageClasses.
- The `spec.etcd.managed.storage.persistentVolume.storageClassName` field accepts any StorageClass name. HyperShift cannot validate the StorageClass against the management cluster's topology at admission time because the CPO runs in a namespace-scoped context.
