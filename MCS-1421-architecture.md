# MCS-1421 — Data plane diagnostics for hosted clusters

A management cluster observer collects diagnostics about the customer cluster's
data plane. HyperShift creates one internal `DataPlaneDiagnosticsReport` per
enrolled hosted cluster in its hosted control plane namespace. The report covers
all of the cluster's NodePools and can carry future checks for NodePool state
and worker upgrade progress. The first check is advisory and reports when a
customer `PodDisruptionBudget` could prevent eviction of a worker Pod. OCM and
ROSA provide the customer entry points.

## Deploy and enroll the observer

Run the observer as a separate Deployment in each enrolled hosted control plane
namespace. The Deployment runs `hypershift-operator cluster-diagnostics-observer`
from the running HyperShift Operator image by default. Set the operator's
`--cluster-diagnostics-observer-image` flag to select a different management
image. For a private image, create a `kubernetes.io/dockerconfigjson` Secret in
the operator namespace with pull-only credentials scoped to the observer image
repository. Set `--cluster-diagnostics-observer-pull-secret` on the operator to its
name. The controller copies the registry configuration into each enrolled
control plane namespace, references the copy in the observer Pod, and refreshes
it during periodic maintenance. With the flag unset, the observer uses the
management cluster's node-level registry credentials or a publicly pullable
image. Validate a pull on a node without a cached observer image.

The management cluster release can update existing and new hosted clusters
independently of their OpenShift releases. Validate the internal Kubernetes API
connection, credential rotation, and required guest and management APIs across
supported versions before expanding enrollment.

HyperShift Operator creates the control plane namespace and the
`HostedControlPlane`. After the `HostedControlPlane` exists, the management
controller creates the internal report and the observer resources, with
ownership tied to that `HostedControlPlane` UID. Use
`hypershift install --tech-preview-no-upgrade` to install the report
CustomResourceDefinition and enable the management-side `ClusterDiagnostics`
gate. Cluster provisioning proceeds while the observer waits for guest
credentials and its first result.

For the AWS pilot, management cluster administrators enroll a `HostedControlPlane`
by setting `hypershift.openshift.io/cluster-diagnostics: "true"` on it. Removing
the annotation opts it out. The controller owns the report's
`spec.observationPolicy`. When the operator starts with the Default feature set,
it also stops existing observers and removes their management and guest access.
If the guest API is temporarily unavailable, the controller retries guest RBAC
removal and token revocation. Retire any observer left from the HCCO proof of
concept before enrolling the same hosted control plane so the report has one
writer.

The management controller uses `service-network-admin-kubeconfig` to provision
a dedicated guest service account and rotate its short-lived token. The observer mounts
the `kubeconfig` key from `cluster-diagnostics-kubeconfig` and connects to the
internal guest kube-apiserver Service. Its guest permissions are limited to
listing Pods, Nodes, and PodDisruptionBudgets. Its management cluster identity
reads the `HostedControlPlane`, Cluster API Machines and drain rules, and
patches only its report status. It prefers the Cluster API `v1beta2` Machine API
and falls back to `v1beta1` when required. When enrollment ends or the `HostedControlPlane`
is replaced, require a fresh report for the current enrollment and UID.

## Exercise the observer

Enroll an existing PrivateLink test cluster and confirm the management
controller creates its report and starts the observer. Run a Deployment with
one Ready replica on a worker and a matching `PodDisruptionBudget` with
`maxUnavailable: 0`. Wait for the budget controller to observe the current
generation. On the management cluster, read the status of
`data-plane-diagnostics-report`. It should include the budget's namespace and
name for site reliability engineers.
Changing the fixture to `maxUnavailable: 1` should produce a fresh, complete
observation with no findings. Remove the enrollment annotation and confirm
that scans stop. Compare Machine templates and worker state before and after
activation and opt-out.

The observer checks explicit budgets that allow zero voluntary disruptions. It
checks for current status, no eviction headroom, and an eligible Pod on a
verified worker. It uses bounded reads on a jittered two-minute interval. Scan
limits or unavailable input can leave coverage partial or unavailable. A fresh,
complete empty observation clears old findings.

## Relay the result with Advanced Cluster Management

The typed observation and its name-free feedback string are written together.
The string is a scalar so it can be selected by standard `ManifestWork`
feedback. The transport uses the observation timestamp and expiry from the
producer.

Version 1 of the feedback string carries `reportUID`,
`hostedControlPlaneUID`, `observedGeneration`, `checkName`, `checkedAt`,
`expiresAt`, `coverage`, `scope`, and `blockingPodDisruptionBudgetCount`.
Site reliability engineers can read exact resource names from the typed status
on the management cluster.

The proposed relay uses one diagnostics `ManifestWork` per enrolled hosted
cluster. It requires an Advanced Cluster Management work agent with `ReadOnly`
feedback. Clusters Service would own the `ManifestWork` in the registered
management cluster's namespace on the service cluster hub. The name
`<cluster-id>-00-diagnostics` uses the Clusters Service infix reserved for
internal ManifestWorks. Future checks can share the diagnostics ManifestWork
after the snapshot contract is extended.

The agent needs read access to the named report and its `HostedControlPlane`.
Both entries reference existing objects. HyperShift Operator creates the
control plane namespace, and the management controller creates the report
locally. Until those resources exist and a current observation is available,
the customer result is unknown. `Orphan` preserves the source objects when
Clusters Service deletes the ManifestWork.

Set `api.openshift.com/ignore: "true"` when creating the ManifestWork to filter
its events before they enter Clusters Service's lifecycle reconciliation queue.
An observation can refresh `checkedAt` and `expiresAt` while the findings stay
the same. The shared informer can still receive those updates. Omit the
lifecycle creation annotation and lifecycle label selectors. Clusters Service
can read the ManifestWork by name when serving a preview and remove it through
the diagnostics lifecycle on opt-out or cluster deletion.

```yaml
apiVersion: work.open-cluster-management.io/v1
kind: ManifestWork
metadata:
  name: <cluster-id>-00-diagnostics
  namespace: <registered-management-cluster-namespace>
  annotations:
    api.openshift.com/ignore: "true"
  labels:
    hypershift.openshift.io/cluster-diagnostics-feedback: "true"
spec:
  deleteOption:
    propagationPolicy: Orphan
  workload:
    manifests:
    - apiVersion: hypershift.openshift.io/v1beta1
      kind: DataPlaneDiagnosticsReport
      metadata:
        name: data-plane-diagnostics-report
        namespace: <hosted-control-plane-namespace>
    - apiVersion: hypershift.openshift.io/v1beta1
      kind: HostedControlPlane
      metadata:
        name: <hosted-control-plane-name>
        namespace: <hosted-control-plane-namespace>
  manifestConfigs:
  - resourceIdentifier:
      group: hypershift.openshift.io
      resource: dataplanediagnosticsreports
      name: data-plane-diagnostics-report
      namespace: <hosted-control-plane-namespace>
    updateStrategy:
      type: ReadOnly
    feedbackRules:
    - type: JSONPaths
      jsonPaths:
      - name: snapshot
        path: .status.feedbackSnapshot
      - name: observationPolicy
        path: .spec.observationPolicy
      - name: reportGeneration
        path: .metadata.generation
      - name: reportUID
        path: .metadata.uid
  - resourceIdentifier:
      group: hypershift.openshift.io
      resource: hostedcontrolplanes
      name: <hosted-control-plane-name>
      namespace: <hosted-control-plane-namespace>
    updateStrategy:
      type: ReadOnly
    feedbackRules:
    - type: JSONPaths
      jsonPaths:
      - name: hostedControlPlaneUID
        path: .metadata.uid
```

Check `status.resourceStatus.manifests[].statusFeedback` on the hub. Verify
that it carries the same timestamps as the report for both the blocker and the
fresh empty observation. Verify that feedback refreshes without queueing cluster
lifecycle reconciliation and that the report survives ManifestWork deletion.
Clean up the trial ManifestWork separately from cluster deletion.

For the preview, Clusters Service checks caller access, cluster assignment, and
enrollment before reading the known ManifestWork. It validates the snapshot
against the relayed report UID, generation and observation policy, the
HostedControlPlane UID, and the source timestamp and expiry. Clusters Service
invalidates results on known opt-out or cluster replacement. Source expiry
bounds the use of cached feedback if the relay has yet to observe a change. The
OpenShift Cluster Manager endpoint and the `rosa` preview are follow-up changes
in their respective repositories.
