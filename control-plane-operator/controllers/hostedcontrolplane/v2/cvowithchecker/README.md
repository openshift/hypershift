# CVO and hosted CRD checker coordinator

CPO registers this coordinator in the CVO slot. It delegates workload
reconciliation to [CVO](../cvo/) and the
[hosted CRD compatibility checker](../crdcompatibility/README.md). It does not
run a separate workload or store migration state in memory.

## Normal operation

The guest release determines payload support. OCP 5.1 and later enable the
checker by default. The control-plane release supplies the checker image.
Before 5.1, CPO uses plain CVO. Migration from pre-5.1 Tech Preview and custom
feature gate overrides are out of scope.

On a fresh cluster, the coordinator checks that there are no legacy writers,
prepares the hosted backend, reconciles filtered CVO, and starts the hosted
checker directly. It does not install the migration guard, stage the checker,
or wait for a CVO Pod. The checker availability prober waits for the guest
APIs. [The payload filter](payload_filter.sh) prevents CVO from installing a
second checker while preserving the guest API and shared resources.

On supported releases, a missing hosted image does not fall back to unfiltered
CVO. After activation, CPO keeps the current checker image if no replacement is
available. Safe filtered CVO updates and checker maintenance do not depend on
each other. If the target payload cannot be filtered safely, CPO leaves CVO
unchanged and continues to maintain the hosted checker.

## Development-build migration

Some early 5.1 builds installed the checker on guest workers. A supported
target control-plane build must contain the hosted checker with shared Lease
support; the version string cannot distinguish these development builds.

Only initial activation checks for migration. Existing legacy Deployments,
remaining ReplicaSets or Pods, and unfiltered CVO revisions are evidence that
takeover may be needed. An unfiltered revision is treated conservatively even
if no legacy Deployment is present. A staged checker always resumes migration.

1. Prepare the hosted Service, credentials, and guest RBAC.
2. Reconcile filtered CVO, using `Recreate` to replace an unfiltered revision.
   Use uncached reads to verify that old writers have stopped and a filtered
   CVO Pod exists. Do not wait for readiness: the legacy webhook may block
   bootstrap CRD writes.
3. Apply the guest admission guard against recreation of legacy workloads and
   writer bindings. Wait for a later pass that finds the policy and binding
   unchanged.
4. Stage the hosted Deployment at zero replicas. Observe the stored image on a
   later pass so a restart can resume even if image selection changes.
5. Stop the legacy operator first, then the operand. Wait for each one's Pods
   to stop before moving on. Start the hosted checker only after both stop.

Keep the guest guard after takeover. CPO does not delete the shared Lease or
switch back to the guest checker.
