---
title: Migrate Etcd to Another StorageClass
---

# Migrate Etcd to Another StorageClass

You can move the data volumes of a managed etcd cluster to another StorageClass
after the `HostedCluster` is created, for example to a faster storage tier or off a
storage backend that is being retired. The control plane operator replaces the etcd
members one at a time, each with a new volume of the new StorageClass, so the
hosted API stays available.

## Requirements

- The `EtcdStorageClassMigration` feature gate is enabled on the HyperShift
  Operator. It is part of the `TechPreviewNoUpgrade` feature set of the management
  cluster (`hypershift install --tech-preview-no-upgrade`). Without it
  `storageClassName` can only be set when the cluster is created. See
  [Feature gates](feature-gates.md).
- `spec.etcd.managementType` is `Managed` and etcd uses persistent volumes.
- etcd has more than one member: `spec.controllerAvailabilityPolicy` is
  `HighlyAvailable`, and each migrated shard has `replicas: 3`. A single member
  cannot be replaced without losing its data.
- The target StorageClass exists on the management cluster. A StorageClass with
  `volumeBindingMode: WaitForFirstConsumer` creates each volume in the zone of its
  etcd pod.
- The control plane operator of the hosted cluster's release supports etcd
  StorageClass migration.

## Migrate

!!! tip
    Take an etcd backup first. While a replaced member syncs, etcd cannot tolerate
    the failure of another member.

```bash
oc patch hostedcluster <name> -n <namespace> --type=merge \
  -p '{"spec":{"etcd":{"managed":{"storage":{"persistentVolume":{"storageClassName":"<new-class>"}}}}}}'
```

`storageClassName` can be changed, or added when it was not set. It cannot be
removed, and an empty string can only be set when the HostedCluster is created.
The control plane operator then:

1. Deletes the etcd StatefulSet with orphan propagation, right after it applied
   the control plane components, and creates it again with the new StorageClass
   in the next reconcile. The etcd pods and PVCs keep running.
2. Replaces the members one at a time, highest ordinal first, by deleting the
   member's PVC and pod. A member that is not ready goes first, because replacing
   it does not reduce availability. The StatefulSet creates both again, the PVC on
   the new StorageClass, and the member rejoins etcd and syncs from the others.
3. Moves to the next member only when the replaced one is ready and every other
   member is ready, and while no etcd recovery job runs.

Shards backed by persistent volumes follow the main StorageClass unless they set
their own `storage.persistentVolume.storageClassName`. They are migrated the
same way. In each pass the control plane operator works on the first StatefulSet
that needs it, in the order main, then the shards, so members are usually
replaced in one StatefulSet at a time. If you request another StorageClass while
a replaced shard member still syncs, a member of a StatefulSet earlier in that
order can be replaced at the same time. Each StatefulSet is a separate etcd
cluster that keeps its own fault tolerance, so the order only limits the load on
the storage. A shard can only get its own StorageClass later when it was created
with `storage.type: PersistentVolume`: `storage` cannot be added to a shard
after creation, so a shard without it always follows the main StorageClass.

Follow the progress with the `EtcdStorageClassUpToDate` condition, and see which
members are done from their PVCs:

```bash
oc get hostedcluster <name> -n <namespace> \
  -o jsonpath='{.status.conditions[?(@.type=="EtcdStorageClassUpToDate")]}'
oc get pvc -n <control-plane-namespace> \
  -o custom-columns=NAME:.metadata.name,CLASS:.spec.storageClassName
```

| Status | Reason | Meaning |
|--------|--------|---------|
| `True` | `AsExpected` | Every etcd volume uses the requested StorageClass, and the replaced members are ready. |
| `False` | `Migrating` | The new StorageClass has not reached the control plane yet, or members are being replaced. The message says how many members are done. |
| `False` | `MigrationBlocked` | The StorageClass does not exist, more than one member is not ready, or etcd recovery is running. Nothing is changed until this clears. |
| `False` | `MigrationStalled` | A replaced member did not become ready within 20 minutes of being created. |
| `False` | `SingleMemberUnsupported` | etcd has a single member, which is not migrated. |
| `False` | `UnsupportedControlPlaneOperator` | The control plane operator cannot migrate etcd storage, so the previous StorageClass is kept. |
| `False` | `FeatureGateDisabled` | The new StorageClass is not applied because the `EtcdStorageClassMigration` feature gate is not enabled. |
| `Unknown` | `StatusUnknown` | The state of the volumes could not be read. |

## Undo or recover

- To undo a migration, set the previous StorageClass. The members that were moved
  are moved back the same way. A member whose replacement was interrupted after
  its PVC was deleted is finished first, whichever StorageClass is requested.
- Note the StorageClass of the existing PVCs before you migrate. When the
  HostedCluster does not set one, the PVCs use the StorageClass that was the
  default when they were created; set that name to undo. A cluster created with
  `storageClassName: ""` uses PersistentVolumes without a StorageClass. An empty
  string cannot be set after creation, so such a cluster can only move to another
  named StorageClass, not back.
- A shard with `storage.type: PersistentVolume` but no StorageClass of its own
  keeps an explicit `storage.persistentVolume.storageClassName` once you set one,
  even if you set it back to the main StorageClass, because it cannot be removed.
  Later changes of the main StorageClass then do not reach that shard; change it
  on its own.
- If a member stalls, check its PVC events and the CSI driver logs. Fix the
  storage, or set the previous StorageClass to move the member back. If the
  member has neither a PVC nor a pod, the StatefulSet could not create the PVC,
  for example because an admission webhook or a quota rejected it: the condition
  keeps reporting `Migrating` for that member, and the StatefulSet events give the
  reason.
- Pausing reconciliation with `spec.pausedUntil` stops the migration between
  members. Avoid pausing while the condition says `recreating the StatefulSet`:
  if reconciliation pauses after the StatefulSet was deleted and before it is
  created again, the etcd pods keep running, but a pod that is lost is not
  recreated until reconciliation resumes.
- The old PersistentVolumes follow the reclaim policy of the old StorageClass.
  With `Retain`, delete them yourself after the migration.
