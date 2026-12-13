---
title: Resize Etcd Volumes
---

# Resize Etcd Volumes

You can increase the size of the data volumes of a managed etcd cluster after the
`HostedCluster` is created. The volumes are expanded in place by patching their
PersistentVolumeClaims (PVCs).

## Requirements

- The `EtcdVolumeExpansion` feature gate is enabled on the HyperShift Operator.
  It is part of the `TechPreviewNoUpgrade` feature set of the management cluster
  (`hypershift install --tech-preview-no-upgrade`). Without it the size cannot
  be changed, and a `persistentVolume` added after creation must use `8Gi`. See [Feature gates](feature-gates.md).
- `spec.etcd.managementType` is `Managed` and etcd uses persistent volumes.
- The StorageClass of the etcd PVCs has `allowVolumeExpansion: true`, and its
  CSI driver supports expansion. Check this on the management cluster:

    ```bash
    oc get pvc -n <control-plane-namespace>
    oc get storageclass <name> -o jsonpath='{.allowVolumeExpansion}'
    ```

- The control plane operator of the hosted cluster's release supports etcd volume
  expansion.

`storageClassName` can only be set when the cluster is created, unless the
`EtcdStorageClassMigration` feature gate is enabled. See
[Migrate etcd to another StorageClass](etcd-storageclass-migration.md).

Your storage provider can add its own limits, such as a minimum time between two
modifications of the same volume.

## Resize

!!! warning
    The size can be increased but never decreased, and `persistentVolume` cannot
    be removed once set. You cannot undo a resize.

```bash
oc patch hostedcluster <name> -n <namespace> --type=merge \
  -p '{"spec":{"etcd":{"managed":{"storage":{"persistentVolume":{"size":"16Gi"}}}}}}'
```

Follow the progress with the `EtcdVolumeSizeUpToDate` condition:

```bash
oc get hostedcluster <name> -n <namespace> \
  -o jsonpath='{.status.conditions[?(@.type=="EtcdVolumeSizeUpToDate")]}'
```

| Status | Reason | Meaning |
|--------|--------|---------|
| `True` | `AsExpected` | Every etcd volume has at least the requested size. |
| `False` | `Resizing` | The new size has not reached the control plane yet, the expansion is in progress, or a volume is missing or not yet bound. |
| `False` | `ResizeFailed` | A resize was rejected or failed, for example because the StorageClass does not allow expansion. The message names the PVC. |
| `False` | `UnsupportedControlPlaneOperator` | The new size is not applied, see [Older control plane versions](#older-control-plane-versions). |
| `False` | `FeatureGateDisabled` | The new size is not applied because the `EtcdVolumeExpansion` feature gate is not enabled. |
| `Unknown` | `StatusUnknown` | The state of the volumes could not be read. The message has the error. |

No volume is resized until the `ValidHostedControlPlaneConfiguration` condition of
the `HostedControlPlane` is `True`.

During a resize the message can briefly show `FileSystemResizePending`. This
usually clears by itself. If it persists, your storage driver may need a pod
restart: restart one etcd member at a time, and wait for etcd to be healthy before
the next. The control plane operator does not restart etcd for you.

### While reconciliation is paused

While `spec.pausedUntil` is in effect, no new resize is requested and the
condition is not updated. It keeps its last value, so it can still read `True`
after you raise the size. Compare its `observedGeneration` with
`metadata.generation`, or check the PVC capacity. An expansion that the storage
provider already accepted continues.

## Behavior to know about

- **The etcd backend quota does not change.** It stays at 8GiB. A larger volume
  gives more disk space, not a larger database limit.
- **Etcd shards.** Shards backed by persistent volumes use the size in
  `spec.etcd.managed.storage.persistentVolume.size` and are expanded too. Existing
  `EmptyDir` shards keep their current size, and the condition message says so.
- **Replaced members.** StatefulSet `volumeClaimTemplates` cannot be changed, so a
  PVC that is recreated for a replaced member starts at the original template size
  and is then expanded again. The condition is `False` until that completes.

## Older control plane versions

If the control plane operator does not support expansion, the HyperShift Operator
keeps the previous size on the `HostedControlPlane` and sets the condition to
`False` with reason `UnsupportedControlPlaneOperator`. Upgrade the hosted cluster
to a release that supports expansion to apply the requested size.

!!! warning "Control plane operator rollback"
    After a resize, avoid moving to a control plane operator that does not support
    expansion, for example by rolling back the release or overriding the image:

    - It tries to change the immutable `volumeClaimTemplates` of the etcd
      StatefulSets, which the API server rejects, so it can no longer update them.
    - It applies the larger size to `EmptyDir` shards, which restarts their pods.
      A single-replica `EmptyDir` shard **loses its data**.

    The size cannot be lowered to work around this.

!!! note "Changing the control plane operator image override"
    A larger size is held back until the control plane operator `Deployment` runs
    the intended image, has finished rolling out, and has no terminating pod.
    While waiting, `EtcdVolumeSizeUpToDate` is `False` with reason `Resizing`.