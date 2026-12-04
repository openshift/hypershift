# Hosted CRD Compatibility Checker

CPO activates the hosted checker only for a supported guest payload with both
`CompatibilityRequirements` and `CRDCompatibilityRequirementOperator` enabled.
The guest release determines the payload layout and capability and gate state.
The control-plane release supplies the checker binary. The guest CVO still uses
the guest release, with its local payload copy filtered. CCAPIO's standalone
payload is unchanged.

The filter supports the OCP 5.1 guest payload layout. CPO assumes that
`cluster-capi-operator` in the OCP 5.1 or later control-plane payload supports
hosted mode. No image label is required. A 5.1 development image built before
CCAPIO added hosted mode is not a supported target.

This package wraps the CVO component and owns the takeover. The CVO package
only applies the supplied payload filter, Pod annotations, and rollout strategy.

On activation, CPO replaces an unfiltered CVO with a filtered CVO using the
`Recreate` strategy. CPO waits for a filtered replacement Pod and checks live
ReplicaSets and Pods for old writers. It does not wait for the replacement to
be ready. In particular, the replacement can be blocked inside its bootstrap
init container applying CRDs against a dead legacy webhook. CPO then applies the
reference guest RBAC through the guest service-network API and starts the hosted
workload. Neither of these actions requires CVO or HCCO to be ready. On fresh
clusters, filtered CVO installs the guest API while the hosted workload waits.

The checker owns the transfer and cleanup. CPO does not switch registrations or
delete the legacy Deployments. Once activated, CPO does not revert to the legacy
payload or remove the HCP Service based on Pod health or an unsupported new
release. An unsupported change pauses CVO updates rather than restoring the old
writer. Downgrading to a CPO without hosted checker support is not a reverse handoff.

With `hypershift.openshift.io/disable-pki-reconciliation`, supply these resources
in the HCP namespace before activation:

- `crd-compatibility-checker-service-account-kubeconfig` Secret with a `kubeconfig`
  for the guest `compatibility-requirements-hosted` identity.
- `crd-compatibility-checker-serving-cert` Secret with `tls.crt` and `tls.key`
  for `crd-compatibility-checker.<hcp-namespace>.svc`.
- `crd-compatibility-checker-trust` ConfigMap with `ca-bundle.crt`. Publish both
  CAs during rotation and wait for the guest registrations to propagate the new
  trust before switching the serving leaf.
