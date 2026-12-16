# Troubleshoot Cluster Deletion on GCP

This page explains how to recover when a GCP hosted cluster is stuck in `Terminating` on the Private Service Connect (PSC) cleanup finalizers.

## PSC cleanup finalizers

Deleting a GCP hosted cluster requires the control plane to delete three resources from the hosted cluster's GCP project:

- the Cloud DNS zones recorded in the `GCPPrivateServiceConnect` status,
- the PSC forwarding rule (`<serviceAttachmentName>-endpoint`),
- the reserved IP address (`<serviceAttachmentName>-ip`).

Two finalizers hold deletion until that cleanup finishes:

| Finalizer | Object | Set by |
|-----------|--------|--------|
| `hypershift.openshift.io/gcp-psc-cleanup` | `HostedControlPlane` | Control plane operator (CPO) |
| `hypershift.openshift.io/gcp-psc-customer` | `GCPPrivateServiceConnect` | CPO |

The HyperShift operator (HO) also sets `hypershift.openshift.io/gcp-private-service-connect` on the same `GCPPrivateServiceConnect` resource to delete the management-project service attachment.

Cleanup is attempted first even when the hosted cluster's credential conditions report `False`, because those conditions are cached health signals. **If cleanup is still failing or in progress 10 minutes after the deletion timestamp**, the CPO releases both finalizers and logs an error that names the resources that may have leaked:

```
Skipping GCP PSC cleanup, GCP resources may be leaked; continuing deletion
  dnsZones=... project=... region=... forwardingRule=... address=...
```

The 10-minute deadline is refreshed only when a cleanup step actually advances (for example, the forwarding rule or reserved IP is deleted). Retries that find those resources already gone while DNS cleanup keeps failing do not extend it. A controller that starts deleting late (for example, after a restart) gets a fresh window. If the forwarding rule deletion is still `PENDING`, the reserved IP may not have been attempted when the deadline fires.

## Symptoms

- The `HostedControlPlane` has a deletion timestamp but does not disappear.
- The hosted control plane namespace stays in `Terminating`.
- The `GCPPrivateServiceConnect` resource has `gcp-psc-customer` or `gcp-private-service-connect` finalizers but is not being cleaned up.

## Diagnose

Set the namespace to the hosted control plane namespace:

```bash
export HCP_NAMESPACE=<hosted-control-plane-namespace>
```

Check the finalizers that remain:

```bash
oc get hostedcontrolplane -n "$HCP_NAMESPACE" \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.finalizers}{"\n"}{end}'
oc get gcpprivateserviceconnect -n "$HCP_NAMESPACE" \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.finalizers}{"\n"}{end}'
```

Check the CPO logs for the cleanup result and for the leaked resource names:

```bash
oc logs -n "$HCP_NAMESPACE" -l app=control-plane-operator -c control-plane-operator \
  | grep -E 'PSC|cleanup|Skipping GCP'
```

## Recover a stuck deletion

Only remove finalizers after confirming that the GCP resources are gone. Removing them while the resources still exist leaks the forwarding rule, reserved IP, or DNS zones.

1. Confirm the forwarding rule and reserved IP are absent from the hosted cluster's project and region:

   ```bash
   gcloud compute forwarding-rules describe \
     --project=<hosted-cluster-project> --region=<region> \
     <serviceAttachmentName>-endpoint
   gcloud compute addresses describe \
     --project=<hosted-cluster-project> --region=<region> \
     <serviceAttachmentName>-ip
   ```

   Both commands should report that the resource was not found.

2. Confirm that the DNS zones listed in `GCPPrivateServiceConnect.status.dnsZones` are gone:

   ```bash
   oc get gcpprivateserviceconnect -n "$HCP_NAMESPACE" <psc-name> \
     -o jsonpath='{range .status.dnsZones[*]}{.name}{"\n"}{end}'
   gcloud dns managed-zones list --project=<hosted-cluster-project> \
     --filter='name=<zone-name>'
   ```

3. Remove the CPO finalizer (`hypershift.openshift.io/gcp-psc-customer`), preserving any other finalizers. Leave the HO finalizer in place for now:

   ```bash
   FINALIZERS=$(oc get gcpprivateserviceconnect -n "$HCP_NAMESPACE" <psc-name> -o json \
     | jq -c '.metadata.finalizers - ["hypershift.openshift.io/gcp-psc-customer"]')
   oc patch gcpprivateserviceconnect -n "$HCP_NAMESPACE" <psc-name> --type=merge \
     -p "{\"metadata\":{\"finalizers\":${FINALIZERS}}}"
   ```

4. Before touching the HO finalizer (`hypershift.openshift.io/gcp-private-service-connect`), confirm that the service attachment is gone from the **management** project. The attachment's project, region, and name are in `status.serviceAttachmentURI`, in the format `projects/{project}/regions/{region}/serviceAttachments/{name}`:

   ```bash
   oc get gcpprivateserviceconnect -n "$HCP_NAMESPACE" <psc-name> \
     -o jsonpath='{.status.serviceAttachmentURI}{"\n"}'
   gcloud compute service-attachments describe \
     --project=<management-project> --region=<region> <serviceAttachmentName>
   ```

   The command should report that the resource was not found. If the service attachment still exists, do not clear the HO finalizer. Otherwise the attachment is orphaned and the HO can no longer clean it up. Let the HO finish its own cleanup, or delete the attachment, and then continue.

5. Remove the HO finalizer, preserving any other finalizers:

   ```bash
   FINALIZERS=$(oc get gcpprivateserviceconnect -n "$HCP_NAMESPACE" <psc-name> -o json \
     | jq -c '.metadata.finalizers - ["hypershift.openshift.io/gcp-private-service-connect"]')
   oc patch gcpprivateserviceconnect -n "$HCP_NAMESPACE" <psc-name> --type=merge \
     -p "{\"metadata\":{\"finalizers\":${FINALIZERS}}}"
   ```

6. If the `HostedControlPlane` still has `hypershift.openshift.io/gcp-psc-cleanup`, remove it, preserving the other finalizers:

   ```bash
   FINALIZERS=$(oc get hostedcontrolplane -n "$HCP_NAMESPACE" <hcp-name> -o json \
     | jq -c '.metadata.finalizers - ["hypershift.openshift.io/gcp-psc-cleanup"]')
   oc patch hostedcontrolplane -n "$HCP_NAMESPACE" <hcp-name> --type=merge \
     -p "{\"metadata\":{\"finalizers\":${FINALIZERS}}}"
   ```

The remaining `hypershift.openshift.io/finalizer` on the `HostedControlPlane` is removed by the HyperShift operator during its normal deletion path.

## Clusters stuck on an older CPO

Upgrading a hosted cluster does not replace the CPO while it is being deleted, so clusters that are already stuck on a CPO without this cleanup do not recover by upgrading. Use the procedure above to clear the finalizers manually.
