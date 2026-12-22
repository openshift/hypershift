# Hosted CRD Compatibility Checker

The hosted checker serves the guest CRD admission webhooks from the hosted
control plane namespace on the management cluster. This keeps CRD admission
available even when the guest cluster has no workers. The
`CompatibilityRequirement` API and its objects stay in the guest cluster.

The [CVO and checker coordinator](../cvowithchecker/README.md) selects the
checker image, prepares the backend, and coordinates startup and migration.
This package manages the checker itself and does not reconcile CVO.

## Components

| Component | Responsibility |
| --- | --- |
| [Workload manifests](../assets/crd-compatibility-checker/) | Run the checker as a CPOv2 Deployment behind a private Service, with a PodDisruptionBudget. The coordinator can stage the Deployment at zero replicas. |
| [Guest RBAC](guest-rbac/hosted.yaml) | Grants the hosted checker identity access to the guest resources it needs. CPO applies it through the guest service-network API before the checker starts. |
| [PKI and guest kubeconfig](pki.go) | Manage serving TLS, overlapping CA trust, and a renewable kubeconfig for the guest service account. Serving PKI checks guest webhook registrations only when a new CA needs to be trusted before the serving certificate changes. |

The availability prober waits for the guest `CompatibilityRequirement` and
`APIServer` APIs. Preparing the backend does not wait for these APIs, for CVO
readiness, or for guest workers.

The checker acquires the shared guest `crd-compatibility-checker-leader` Lease,
updates the webhook registrations in place, and cleans up remaining legacy
resources. Requirements stay in the guest API. CRD writes can fail between
legacy shutdown and the registration switch. If the previous leader cannot
release the Lease, takeover can wait for it to expire (137 seconds by default).
CPO does not delete the Lease to force takeover.

## External PKI

With `hypershift.openshift.io/disable-pki-reconciliation`, supply these resources
in the HCP namespace before activation:

- `crd-compatibility-checker-service-account-kubeconfig` Secret with a `kubeconfig`
  for the guest `compatibility-requirements-hosted` identity.
- `crd-compatibility-checker-serving-cert` Secret with `tls.crt` and `tls.key`
  for `crd-compatibility-checker.<hcp-namespace>.svc`.
- `crd-compatibility-checker-trust` ConfigMap with `ca-bundle.crt`. Publish both
  CAs during rotation and wait for the guest registrations to propagate the new
  trust before switching the serving leaf.
