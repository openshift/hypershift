# Internal Control Plane Certificates

This document describes how internal control plane certificates are managed in HyperShift hosted control planes.

## Overview

The control-plane-operator (CPO) manages all internal PKI for the hosted control plane. These certificates secure communication between control plane components and are separate from [break-glass credentials](break-glass-credentials.md), which are managed by the control-plane-pki-operator.

## Control-plane PKI management mode

By default, HyperShift generates and rotates all control plane certificates. The optional `spec.pki` field of the HostedCluster (mirrored onto the HostedControlPlane) governs this. It is available only with the `ConfigurablePKI` feature gate (the TechPreviewNoUpgrade feature set).

- `spec.pki.managementType` selects who reconciles the control plane PKI. `Managed` (the default) means HyperShift generates and rotates all control plane certificates; `Unmanaged` disables HyperShift's PKI reconciliation entirely, and certificate material must be supplied externally. The mode is immutable: it cannot change after creation, including by adopting `spec.pki` on an existing cluster.
- `managementType: Unmanaged` is equivalent to the legacy `hypershift.openshift.io/disable-pki-reconciliation` annotation on the HostedCluster. Either one is sufficient to disable reconciliation. While the annotation is present, the cluster is Unmanaged regardless of `spec.pki`. A cluster created with both stays Unmanaged until the annotation is removed; the recorded mode then governs.
- An existing cluster — one reconciled before `spec.pki` was set — may adopt `spec.pki` once, and only with the mode it already runs in: an annotated cluster may adopt `managementType: Unmanaged`; an unannotated cluster may adopt `Managed` (or the default). Any other adoption is rejected: the HostedCluster fails validation (`ValidHostedClusterConfiguration=False`) and reconciliation stops before the HostedControlPlane is updated. Clusters created with `spec.pki` adopt the mode they were created with.
- The operator records the adopted mode in the `hypershift.openshift.io/pki-management-type` annotation on first sight of `spec.pki` and never overwrites it, unless the adoption fails validation (an adoption that would change the mode of an existing cluster is never recorded). The record keeps an Unmanaged cluster from silently becoming Managed if the feature gate is later disabled and the API server prunes `spec.pki`. If `spec.pki.managementType` conflicts with the recorded mode, the HostedCluster fails validation (`ValidHostedClusterConfiguration=False`) and reconciliation stops. To re-adopt, remove the `pki-management-type` annotation and remove and re-add `spec.pki`; the adoption is still subject to the rule above.
- `spec.pki.managed.configuration` is accepted by the API but is not yet consumed by any controller.

To adopt the field on a cluster that uses the legacy annotation, set `spec.pki.managementType: Unmanaged`; the annotation may then be removed (the mode is preserved). There is no supported way to switch an existing cluster between `Managed` and `Unmanaged` in either direction; recreate the HostedCluster with the desired mode. Per-name and per-category overrides under `managed.configuration` will be honored once controllers consume the field.

Rolling back to an operator version before `spec.pki` was supported: add the legacy annotation to Unmanaged-by-field clusters before the rollback, otherwise the older operator reverts the cluster to Managed.

## Switching to Unmanaged

Adopting `managementType: Unmanaged` is not a graceful hand-off. When it takes effect, HyperShift stops managing the control plane PKI:

- The control plane operator skips its central PKI reconciliation: the `root-ca` and signer Secrets remain in place but are no longer reconciled or rotated.
- The `control-plane-pki-operator` Deployment and its resources are deleted.
- The control plane's certificate manifest adapters delete the Secrets they own. The following HCP-owned Secrets are deleted when present (only Secrets that carry the HostedControlPlane ownerReference):
  - `cluster-api-metrics-tls` (cluster-api)
  - `endpoint-resolver-ca`, `endpoint-resolver-serving-cert` (endpoint-resolver)
  - `external-oidc-webhook-ca`, `external-oidc-webhook-cert` (external-oidc-webhook)
  - `ignition-server-ca-cert`, `ignition-server-serving-cert` (ignition-server)
  - `ignition-payload-token-signing-key` (ignition-server generator)
  - `metrics-proxy-ca-cert`, `metrics-proxy-serving-cert` (metrics-proxy)

  Components that mount these Secrets (the ignition serving tier mounts the token-signing key) will not start if the Secret is gone and no replacement exists. Secrets without the HostedControlPlane ownerReference are left in place, so pre-provision replacement Secrets at the same names before switching. Alternatively, recreate the HostedCluster with `spec.pki.managementType: Unmanaged` from the start: a cluster created Unmanaged never creates these Secrets.

The same applies when the legacy `disable-pki-reconciliation` annotation is added to an existing Managed cluster. Because an existing cluster cannot switch modes via `spec.pki` at all, these are the only ways to reach Unmanaged on a cluster that already ran Managed.

## Unmanaged etcd

For unmanaged etcd, the external provider manages etcd certificates and their renewal. The CPO does not generate etcd signers, client, server, peer, or metrics certificates.

The HTTPS endpoint and `spec.etcd.unmanaged.tls.clientSecret` are required, including when `hypershift.openshift.io/disable-pki-reconciliation` is set. The referenced Secret must contain all three keys:

- `etcd-client.crt`: the client certificate used to authenticate to etcd.
- `etcd-client.key`: the private key for the client certificate.
- `etcd-client-ca.crt`: the CA bundle used to verify etcd's server certificate.

The CPO copies these credentials into `etcd-client-tls`. The kube-apiserver, OpenShift API server, and OAuth API server use that Secret for both client authentication and CA trust, rather than the `etcd-ca` ConfigMap. Ensure the supplied CA bundle includes any certificates needed during a CA rotation.

## CA Hierarchy

Each hosted control plane namespace contains **multiple independent self-signed Certificate Authorities**, each governing a distinct trust domain. There is no single shared CA — the `root-ca` signs the majority of serving certificates, while specialized CAs exist for etcd, konnectivity, KAS client authentication, and CPOv2 components.

### Two PKI Management Patterns

Certificates are managed through two distinct patterns:

| Pattern | Location | Description |
|---------|----------|-------------|
| **Central PKI Reconciler** | `pki/*.go` in the HCP controller | Manages the `root-ca` and all signers/certs listed in `pki/ca.go`. Runs during the main HCP reconciliation loop. |
| **CPOv2 Manifest Adapters** | Each component's `certs.go` | Components like ignition-server create their own self-signed CA via `WithManifestAdapter`. These are independent of the central PKI reconciler. |

### CA Trust Diagram

```mermaid
graph LR
    subgraph CAS["Central PKI · Self-Signed CAs · 10-year validity · one-shot creation"]
        RCA(["root-ca"])
        ETCD_CA(["etcd-signer"])
        ETCD_M_CA(["etcd-metrics-signer"])
        KONN_CA(["konnectivity-signer"])
        AGG_CA(["aggregator-client-signer"])
        KCP_CA(["kube-control-plane-signer"])
        K2K_CA(["kube-apiserver-to-kubelet-signer"])
        ADMIN_CA(["system-admin-signer"])
        HCCO_CA(["hcco-signer"])
        CSR_CA(["csr-signer"])
    end

    subgraph CPOV2["CPOv2 Component CAs · self-signed · managed per-component"]
        IGN_CA(["ignition-server-ca"])
    end

    RCA -->|"signs ~24 serving certs"| ROOT_CERTS["kas-server-crt · kas-server-private-crt
    openshift-apiserver-cert
    openshift-oauth-apiserver-cert
    openshift-controller-manager-cert
    route-controller-manager-cert
    cluster-policy-controller-cert
    kcm-server · cvo-server
    ingress-crt · oauth-server-crt · mcs-crt
    node-tuning-operator-tls
    olm-operator · catalog-operator · packageserver
    multus · network-node-identity · ovn-metrics
    csi-metrics (AWS/Azure) · aws-pod-identity"]

    RCA -.->|"public cert via ConfigMap"| TRUST["Consumers:
    kube-controller-manager
    hosted-cluster-config-operator
    ignition-server-proxy
    cluster-network-operator
    cluster-image-registry-operator"]

    ETCD_CA -->|signs| ETCD_CERTS["etcd-client-tls
    etcd-server-tls
    etcd-peer-tls"]
    ETCD_M_CA -->|signs| ETCD_M_CERTS["etcd-metrics-client-tls"]
    KONN_CA -->|signs| KONN_CERTS["konnectivity-server
    konnectivity-cluster
    konnectivity-client
    konnectivity-agent"]
    AGG_CA -->|signs| AGG_CERT["kas-aggregator-crt"]
    KCP_CA -->|signs| KCP_CERTS["kube-scheduler-client
    kube-controller-manager-client"]
    K2K_CA -->|signs| K2K_CERT["kas-kubelet-client-crt"]
    ADMIN_CA -->|signs| ADMIN_CERT["system-admin-client"]
    HCCO_CA -->|signs| HCCO_CERT["hcco-client"]
    CSR_CA -->|signs| CSR_CERTS["kas-bootstrap-client
    openshift-authenticator
    metrics-client"]
    IGN_CA -->|signs| IGN_CERT["ignition-server-serving-cert"]
```

### Root CAs

All root CAs are self-signed with a **10-year validity** and are generated once (never auto-rotated). The `ReconcileSelfSignedCA` function in `support/certs/tls.go` is idempotent — if the CA secret already contains `ca.crt` and `ca.key`, reconciliation is a no-op.

| CA Secret | Trust Domain | Certs Signed |
|-----------|-------------|--------------|
| `root-ca` | Most serving certs | ~24 serving certificates (KAS, OpenShift API servers, OAuth, ingress, OLM, network, CSI, etc.) |
| `etcd-signer` | etcd cluster communication | etcd client, server, and peer TLS |
| `etcd-metrics-signer` | etcd metrics scraping | etcd metrics client TLS |
| `konnectivity-signer` | Konnectivity tunnel | server, cluster, client, and agent certs |
| `aggregator-client-signer` | KAS aggregation layer | KAS aggregator client cert |
| `kube-control-plane-signer` | Control plane clients | kube-scheduler and kube-controller-manager client certs |
| `kube-apiserver-to-kubelet-signer` | KAS-to-kubelet auth | KAS kubelet client cert |
| `system-admin-signer` | Admin access | system:admin client cert |
| `hcco-signer` | HCCO auth | hosted-cluster-config-operator client cert |
| `csr-signer` | Bootstrap and authenticator | KAS bootstrap client, openshift-authenticator, metrics client |

### CPOv2 Component CAs

Some CPOv2 components create their own independent self-signed CA via `WithManifestAdapter` in their component definition. These CAs are managed during the component's own reconciliation, not by the central PKI reconciler.

| CA Secret | Component | Serving Cert |
|-----------|-----------|-------------|
| `ignition-server-ca` | ignition-server | `ignition-server-serving-cert` |

### Trust Distribution

The `root-ca` public certificate is distributed via a **ConfigMap** (not the Secret) so pods can verify root-ca-signed serving certs without access to the private key:

| Resource | Content | Mounted By |
|----------|---------|------------|
| Secret `root-ca` | `ca.crt` (public) + `ca.key` (private) | Used by PKI reconciler for signing only |
| ConfigMap `root-ca` | `ca-bundle.crt` (public only) | kube-controller-manager, hosted-cluster-config-operator, ignition-server-proxy, cluster-network-operator, cluster-image-registry-operator |

Other CAs distribute their trust via dedicated ConfigMaps:

| ConfigMap | Contains | Purpose |
|-----------|----------|---------|
| `etcd-ca` | etcd-signer public cert | etcd client verification |
| `etcd-metrics-ca` | etcd-metrics-signer public cert | etcd metrics client verification |
| `konnectivity-ca-bundle` | konnectivity-signer public cert | Konnectivity tunnel verification |
| `aggregator-client-ca` | aggregator-client-signer public cert | KAS aggregation layer |
| `client-ca` | Aggregate of all KAS client signers | KAS client certificate verification |
| `kubelet-client-ca` | kube-apiserver-to-kubelet-signer + csr-signer | Kubelet client verification |

## Certificates Managed

The CPO manages certificates for:

- Kube API server serving certificates (internal and external)
- Client certificates for kubelet, scheduler, controller-manager
- etcd peer and client certificates
- Aggregator proxy certificates
- Service account signing keys

## CA Certificate Lifecycle

Root CA certificates managed by the CPO have a **10-year validity period** and are generated once. They are not automatically rotated unless the certificate or key data is missing from the secret.

## Leaf Certificate Rotation

Leaf certificates (server and client certificates signed by a CA) are automatically rotated by the CPO:

| Setting | Default Value | Description |
|---------|---------------|-------------|
| Validity Period | 1 year | How long the certificate is valid |
| Renewal Threshold | 30 days | Certificate is renewed when less than this time remains |

Rotation is **reconciliation-driven**: during each reconciliation loop, the CPO validates existing certificates and regenerates them if they are approaching expiration or if their configuration has changed.

## Test Configuration Options

Certificate validity and renewal can be customized using environment variables on the CPO:

| Environment Variable | Description |
|---------------------|-------------|
| `CERTIFICATE_VALIDITY` | Custom certificate validity duration (e.g., `8760h` for 1 year) |
| `CERTIFICATE_RENEWAL_PERCENTAGE` | Fraction of validity period at which to renew (e.g., `0.30` renews when 30% of validity remains) |

!!! warning

    Modifying certificate validity settings is advanced configuration. Incorrect values may cause control plane instability or security issues.
