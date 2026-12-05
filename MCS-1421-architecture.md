# MCS-1421 — Upgrade readiness for hosted control planes

The Hosted Cluster Config Operator records a warning when a customer
`PodDisruptionBudget` currently prevents eviction of a worker Pod. One opt-in
`UpgradeReadiness` object covers the hosted control plane and all its machine
pools. The proof of concept reports at cluster scope. The observer writes only
the report status. Worker reconciliation and upgrade policy do not use the
report.

## Install and exercise the observer

Install the generated `UpgradeReadiness` CustomResourceDefinition and matching
Hosted Cluster Config Operator permissions on the management cluster. The
operator checks for an opted-in report at runtime. Create this object in the
hosted control plane namespace with the current `HostedControlPlane` name and
`metadata.uid`. Use the management cluster context for this object.

```yaml
apiVersion: hypershift.openshift.io/v1beta1
kind: UpgradeReadiness
metadata:
  name: upgrade-readiness
  namespace: <hosted-control-plane-namespace>
  ownerReferences:
  - apiVersion: hypershift.openshift.io/v1beta1
    kind: HostedControlPlane
    name: <hosted-control-plane-name>
    uid: <hosted-control-plane-unique-identifier>
    controller: true
spec:
  observationPolicy: Enabled
```

On a PrivateLink test cluster, run a Deployment with one Ready replica on a
worker and a matching `PodDisruptionBudget` with `maxUnavailable: 0`. Wait for
the budget controller to observe the current generation. Read the
`UpgradeReadiness` status on the management cluster. It should include the
budget's namespace and name for site reliability engineers. Changing the fixture
to `maxUnavailable: 1` should produce a fresh, complete observation with no
findings. Set `spec.observationPolicy` to `Disabled` to stop scans. Compare
Machine templates and worker state before and after activation and opt-out.

The observer considers explicit budgets requiring zero voluntary disruptions.
It checks for current status, no eviction headroom, and an eligible Pod on a
verified worker. It uses bounded reads. Scan limits or unavailable input can
leave coverage partial or unavailable. A fresh, complete empty observation
clears old findings.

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

This example is for an environment whose installed Advanced Cluster Management
work agent supports `ReadOnly` feedback. The agent needs read access to the
named report and its `HostedControlPlane`. Apply the `ManifestWork` on the
service cluster hub in the registered management cluster's namespace. Use a
unique name and dedicated labels. The generic cluster lifecycle labels and
annotations are reserved for `ManifestWork` resources that manage the cluster.

```yaml
apiVersion: work.open-cluster-management.io/v1
kind: ManifestWork
metadata:
  name: <unique-upgrade-readiness-feedback-name>
  namespace: <registered-management-cluster-namespace>
  labels:
    hypershift.openshift.io/upgrade-readiness-feedback: "true"
spec:
  deleteOption:
    propagationPolicy: Orphan
  workload:
    manifests:
    - apiVersion: hypershift.openshift.io/v1beta1
      kind: UpgradeReadiness
      metadata:
        name: upgrade-readiness
        namespace: <hosted-control-plane-namespace>
    - apiVersion: hypershift.openshift.io/v1beta1
      kind: HostedControlPlane
      metadata:
        name: <hosted-control-plane-name>
        namespace: <hosted-control-plane-namespace>
  manifestConfigs:
  - resourceIdentifier:
      group: hypershift.openshift.io
      resource: upgradereadinesses
      name: upgrade-readiness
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
that it carries the same timestamps for the blocker and the fresh empty
observation. Verify that the report survives `ManifestWork` deletion. Match the
snapshot to the current report identifier, generation and observation policy,
the hosted control plane identifier, and the expiry before serving a warning.
Clean up the trial `ManifestWork` separately from cluster deletion.

The OpenShift Cluster Manager endpoint and the `rosa` preview are follow-up
changes in their respective repositories.
