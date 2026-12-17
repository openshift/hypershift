# GCP Troubleshooting

## HostedCluster deletion is stuck after the customer project or WIF pool was deleted

When a GCP customer deletes their project or Workload Identity Federation (WIF)
pool before or during HostedCluster deletion, every management-side cleanup step
that authenticates as the customer fails permanently: the token exchange through
`sts.googleapis.com` returns HTTP 400 (`invalid_grant`, e.g. "pool does not
exist") and no customer-project resource can be reached. Deletion used to wedge
permanently on these steps; on control planes that include
the terminal-skip handling (HyperShift control plane 5.1 or newer), cleanup completes automatically
and records what may remain.

### Symptoms

The HostedCluster stays `Deleting` forever at one of:

- `Waiting for cluster deletion` — CAPG cannot delete instances, `GCPMachine` CRs
  keep their finalizers
- `Waiting for gcpprivateserviceconnect deletion` — PSC endpoint cleanup cannot
  reach the customer project
- `Waiting for hostedcontrolplane deletion` — worker firewall rule cleanup
  cannot reach the customer project

Conditions and logs that identify the customer-WIF-gone state:

- `ValidGCPWorkloadIdentity=False/InvalidIdentityProvider` on the
  HostedCluster/HostedControlPlane (the WIF token exchange fails)
- control-plane-operator logs contain `oauth2/google: status code 400` /
  `invalid_grant` / "pool does not exist"

On a fixed control plane, no action is needed: deletion completes through
control-plane-namespace teardown. Cleanup steps that can never succeed against
the gone identity are skipped with a WARNING log naming the resources that may
remain in the customer project (DNS zones, the PSC forwarding rule, the
reserved IP, the `<infra-id>-internal-cluster` firewall rule). Each WARNING
carries a stable reason — `the customer GCP project is deleted or suspended`
or `the customer workload identity is permanently unavailable` — instead of
raw provider error text. If the customer project still exists, search the
control-plane-operator logs for those WARNINGs and verify or delete the named
resources manually.

### Break-glass: unblock a cluster stuck on a pre-fix payload

A cluster whose deletion is already wedged cannot upgrade its control plane
mid-deletion, so the fix cannot reach it. The same procedure applies on a
fixed payload when a failure is deliberately left unclassified (for example a
generic 404 whose body does not name what is missing): cleanup keeps retrying
rather than risk skipping a live customer's resources. An unclassified failure
does not establish what is missing, so confirm the project or identity is
actually gone — or verify and delete the affected cloud resources separately —
before removing any finalizer. The safe procedure is to unblock the
*sub-resources* so the normal HostedCluster deletion chain keeps running.
**Never force-remove the HostedCluster finalizer**: the hypershift-operator's
delete chain is the only component that deletes the control-plane namespace,
so bypassing it orphans the namespace with a fully running control plane.

```bash
CLUSTERNS="clusters"
CLUSTERNAME="<hostedcluster-name>"
NS="${CLUSTERNS}-${CLUSTERNAME}"
```

1. Strip the `GCPMachine` finalizers so the CAPI cluster can finish deleting
   (remove only the `gcpmachine.infrastructure.cluster.x-k8s.io` finalizer if
   the resource has others):

    ```bash
    oc -n "$NS" get gcpmachine
    oc -n "$NS" patch gcpmachine <name> --type=json \
        -p='[{"op":"test","path":"/metadata/finalizers/0","value":"gcpmachine.infrastructure.cluster.x-k8s.io"},{"op":"remove","path":"/metadata/finalizers/0"}]'
    ```

    If other finalizers precede the target one, change the `0` in both the
    `test` and `remove` paths to the target's index. The `test` operation fails
    safely when the index points at the wrong finalizer, so nothing is removed
    until the index matches. The same applies to the patch commands in steps 2
    and 3.

    Alternatively, a control plane at HyperShift 5.1 or newer that is still
    running strips the machine finalizers automatically once the
    `ValidGCPWorkloadIdentity=False/InvalidIdentityProvider` condition is set
    (recovery happens through orphan-machine cleanup during deletion).

2. Release the PSC endpoint finalizers on the stuck
   `GCPPrivateServiceConnect` CRs (those with a deletion timestamp) in the
   control plane namespace:

    ```bash
    oc -n "$NS" get gcppsc
    oc -n "$NS" patch gcppsc <name> --type=json \
        -p='[{"op":"test","path":"/metadata/finalizers/0","value":"hypershift.openshift.io/gcp-psc-customer"},{"op":"remove","path":"/metadata/finalizers/0"}]'
    ```

3. If the HostedControlPlane itself is stuck deleting, remove the
   control-plane-operator's `hypershift.openshift.io/finalizer` finalizer from
   it. On a pre-fix payload this is the only way past a firewall-cleanup step
   whose WIF token exchange fails while the token file is present (the
   `hypershift.openshift.io/skip-gcp-firewall-rule-cleanup: "true"` annotation
   only helps when the WIF token was never provisioned); accept that the
   `<infra-id>-internal-cluster` firewall rule may remain in the customer
   project:

    ```bash
    oc -n "$NS" get hostedcontrolplane "$CLUSTERNAME" -o jsonpath='{.metadata.finalizers}'
    oc -n "$NS" patch hostedcontrolplane "$CLUSTERNAME" --type=json \
        -p='[{"op":"test","path":"/metadata/finalizers/0","value":"hypershift.openshift.io/finalizer"},{"op":"remove","path":"/metadata/finalizers/0"}]'
    ```

After the sub-resources are unblocked, the HostedCluster deletion proceeds on
its own: do not touch the HostedCluster finalizer. If the customer project was
deleted, their cloud resources are gone with it; nothing remains to clean up.
