# Hosted CRD Compatibility Checker

CPO activates the hosted checker only for a supported guest payload with both
`CompatibilityRequirements` and `CRDCompatibilityRequirementOperator` enabled.
The guest release determines the payload layout and capability and gate state.
The control-plane release supplies the checker binary. The guest CVO still uses
the guest release, with its local payload copy filtered. CCAPIO's standalone
payload is unchanged.

Hosted mode starts with OCP 5.1. New hosted clusters that enable the feature
start with the hosted checker. The legacy handoff is for upgrades between
unreleased 5.1 builds: the source build ran the checker on guest workers, and
the target control-plane build must contain the hosted checker with shared Lease
support. The release version alone does not distinguish those development
builds. An upgrade from the default OCP 5.0 payload has no legacy checker to
migrate.

This package wraps the CVO component and owns the takeover. The CVO package
only applies the supplied payload filter and rollout strategy.

On activation, CPO prepares the private Service, TLS, renewable guest kubeconfig,
and guest RBAC. It applies the reference RBAC through the guest service-network
API without waiting for workers, CVO readiness, or CRD writes. Then CPO replaces
an unfiltered CVO with a filtered CVO using the `Recreate` strategy. It checks
live ReplicaSets and Pods for old writers and identifies filtered revisions by
their `prepare-payload` script. It waits for a filtered replacement Pod to exist,
not for it to be ready. Its bootstrap can be blocked while the legacy webhook is
still registered.

Before deleting anything, CPO installs a guest admission policy that denies
recreating the legacy Deployments and writer bindings. This protects against a
late Pod from the old CVO revision. The policy stays in place after takeover.
CPO also creates the hosted checker Deployment at zero replicas before deleting
either legacy Deployment. This stores the selected image without starting
a checker Pod. A retry can use that image to finish the handoff even if the
current release or configuration no longer selects it, as long as the guest
payload can still be filtered.

CPO deletes the legacy operator first and waits for its Pods to stop so it
cannot recreate the operand. CPO then deletes the legacy operand and waits for
its Pods to stop. Only then does CPO scale up the hosted Deployment. On fresh
clusters there is nothing to delete, and filtered CVO installs the guest API
while the hosted workload waits for it.

The checker acquires the shared guest `crd-compatibility-checker-leader` Lease,
updates the webhook registrations in place, and cleans up remaining legacy
resources. Requirements stay in the guest API. CRD writes can fail between
legacy shutdown and the registration switch. If the previous leader cannot
release the Lease, takeover can wait for it to expire (137 seconds by default).
CPO does not delete the Lease to force takeover.

Once activated, CPO keeps the hosted Service and does not restore legacy
writers if a checker Pod is unhealthy or a new checker image is unsupported.
If there is no supported replacement image, CPO keeps the current checker
image and continues normal CVO reconciliation with the filter for supported
guest payloads. It blocks a CVO update only if it cannot safely filter the
target guest payload. An older CPO without hosted checker support does not
reverse the webhook switch or remove the guest admission policy.

For live validation, check CRD admission on a fresh zero-worker hosted cluster.
Also upgrade an early 5.1 development cluster with the legacy checker to a build
that supports hosted mode. With zero guest workers and the old webhook
unreachable, verify that admission recovers and the legacy Deployments and
writer bindings do not return after another CVO reconcile.

With `hypershift.openshift.io/disable-pki-reconciliation`, supply these resources
in the HCP namespace before activation:

- `crd-compatibility-checker-service-account-kubeconfig` Secret with a `kubeconfig`
  for the guest `compatibility-requirements-hosted` identity.
- `crd-compatibility-checker-serving-cert` Secret with `tls.crt` and `tls.key`
  for `crd-compatibility-checker.<hcp-namespace>.svc`.
- `crd-compatibility-checker-trust` ConfigMap with `ca-bundle.crt`. Publish both
  CAs during rotation and wait for the guest registrations to propagate the new
  trust before switching the serving leaf.
