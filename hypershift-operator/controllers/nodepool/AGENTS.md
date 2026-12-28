# NodePool Controller

The NodePool controller (`hypershift-operator/controllers/nodepool/`) runs in the
hypershift-operator. It turns each NodePool into Cluster API resources:
MachineDeployment or MachineSet, a platform machine template, and the ignition
and token secrets that workers boot from.

Read the repository-wide [Fleet-Wide Rollout Impact](../../../AGENTS.md#fleet-wide-rollout-impact)
guidance first.

## No Unintended Rollouts

A rollout replaces or reboots customer nodes. A user who changes a field that
requires new machines expects one; see [NodePool Rollouts](../../../docs/content/reference/nodepool-rollouts.md)
for what triggers a rollout today. Nothing else may cause one. In particular, a
hypershift-operator upgrade or a z-stream release upgrade must not change the
effective machine template reference or bootstrap rollout hash (`RolloutHash`
and deployed bootstrap ref in `token.go`) of a NodePool whose spec did not
change. Unexpected rollouts during z-stream upgrades are a long-standing source
of customer escalations.

### List every rollout as an accepted consequence

Every change that can replace or reboot machines must list each rollout it
causes, and what triggers it, under a "Rollout impact" heading in the PR
description:

- the user changes the field (the expected case)
- the hypershift-operator is upgraded to a version with this change
- the control plane or NodePool release is upgraded (z-stream or minor)
- a feature gate is enabled or disabled
- an annotation, default, or other input that feeds the template or hash
  changes

State "none" for each trigger that causes no rollout, and say how you know: a
unit test, or the code path that leaves the template unchanged. Repeat the
user-facing consequences in the API GoDoc and the user documentation. A rollout
that the PR does not list is a bug, even if it is safe.

### Prove that unchanged NodePools keep their template

Two effective references can trigger a rollout: the bootstrap config rollout
hash (`RolloutHash` and the retained deployed bootstrap hash in `token.go` — note
that management-side drift such as an HAProxy image change can alter full payload
`Hash()` without changing `RolloutHash()` or rolling nodes) and the machine
template name, which is a hash of the hash-affecting fields in the rendered
template spec (`machineTemplateBuilders` in `capi.go`; platform code may exclude
non-rollout fields such as AWS `AdditionalTags` at `aws.go`). A rollout rule
applies to both effective references.

When a change touches template rendering, hashing, or the inputs to either, add
unit tests covering every effective reference the change can affect — the
rendered machine template / template name, the bootstrap rollout hash /
effective bootstrap reference, or both when both can change — for a NodePool
spec that does not use the new behavior, asserting each output is identical to
before the change. Changes that affect the config hash must also pass
`e2e-aws-upgrade-hypershift-operator`, as the root `AGENTS.md` requires.

## Adding CAPI-backed NodePool Platform Fields

A hash-affecting field such as `spec.platform.aws.<field>` that the controller
copies into an `AWSMachineTemplate` (or another platform's template) changes
three things: which CAPI provider build must understand it, the template hash,
and therefore whether the controller renders a new template. (Non-hash fields
such as AWS `AdditionalTags` are explicitly excluded from the template hash.)
A user who sets or changes a hash-affecting field gets a new template—which
replaces existing machines under `Replace/RollingUpdate`, replaces them on
deletion under `Replace/OnDelete`, or applies only to future machines under
`InPlace`—and that behavior is expected. The rules below prevent rollouts nobody
asked for: from an operator upgrade, a defaulted value, a provider that ignores
the field, or a control plane upgrade that the PR does not list.

### Version floors use the control plane release

The CAPI provider is not part of the hypershift-operator. On platforms that
resolve the provider image from the release payload (AWS, Azure, PowerVS,
OpenStack and GCP, through `imageregistry.GetPayloadImage`), it comes from the
HostedCluster control plane release: `imageregistry.HCControlPlaneReleaseImage(hc)`,
which is `spec.controlPlaneRelease` when it is set and `spec.release` otherwise.
The Agent and KubeVirt providers come from an image override or environment
variable instead, so a release version floor says nothing about them.

- When a field needs a minimum provider version, compare against the control
  plane release version, not the hosted cluster (guest) version.
  `getHostedClusterVersion` reports the guest release, so with a separate
  `spec.controlPlaneRelease` it enables the field against an old provider in
  one direction and withholds it from a new provider in the other.
- Count a version only once the CAPI provider has finished rolling it out.
  Confirm it from the `capi-provider` `ControlPlaneComponent` in the control
  plane namespace (`status.version` together with `RolloutComplete=True`).
  Because `hypershift-operator` reconciles `capi-provider` itself and sets
  `status.version` only when `RolloutComplete=True`, this works on every control
  plane operator version, including when a separate `spec.controlPlaneRelease`
  is set or cleared. Watch `ControlPlaneComponent` (`name == "capi-provider"`)
  on `status.version` / `RolloutComplete` changes so NodePools re-reconcile as
  soon as the provider rollout finishes.
- If `capi-provider` has no `status.version` yet, you may also accept the newest
  entry in `status.controlPlaneVersion.history` whose `State` is `Completed`
  (an entry completes only after every control plane component, including
  `capi-provider`, runs that version). Filter by `State`, not by
  `CompletionTime`, because abandoned `Partial` entries also get a
  `CompletionTime` (`getHostedClusterVersion` filters by `CompletionTime`; do
  not copy it).
- Do not fall back to guest `status.version.history` to confirm a CAPI provider
  version: when a separate `spec.controlPlaneRelease` is cleared, guest history
  can already hold a newer `Completed` version while the older provider is still
  rolling out.
- Without observed provider rollout confirmation on an installed cluster (any
  prior rollout completed or superseded, including multiple open `Partial`
  entries), the release image is only the desired version and the old provider
  may still be running. Treat the version as unconfirmed: keep the field at its
  current value in the template and report why in the condition. While the
  cluster is still being created (no prior rollout has completed or been
  superseded), no older provider exists, so the control plane release image
  version can be used.
- When looking up a distinct control plane release image, resolve the control
  plane pull secret with `pullsecret.ForHostedClusterInNamespace`, not the guest
  pull secret: private control plane payloads can require credentials that exist
  only in the synced control plane copy.
- Add unit tests for `capi-provider` `RolloutComplete=True` vs `False`, split
  control-plane/guest combinations (including clearing `spec.controlPlaneRelease`
  while CAPA is still rolling), retargeted initial installs, and unconfirmed
  rollouts.
- The existing `capacityReservation` floor predates these rules: its validation
  checks the guest version (`getHostedClusterVersion`) and the controller always
  renders the field without withholding. Do not newly withhold or rewrite
  `capacityReservation` on existing NodePools (which would roll them), and do
  not copy its pattern for new fields.

### Below the floor, withhold the field and report it

`validPlatformConfigCondition` records `ValidPlatformConfig=False` and returns
without an error, so reconciliation continues and still renders the template. A
validation error alone does not keep the field out of the template.

- Do not change the field in the rendered template while the floor is unmet or
  unconfirmed: keep the existing template's value, or leave it out of a new
  template, and report the reason in `ValidPlatformConfig`. Writing it anyway
  changes the template hash and replaces machines, while the older provider
  ignores the field. Removing a value the template already has replaces them
  too.
- Resolve the version check once per reconcile and share that single result
  between `ValidPlatformConfig` and template rendering so condition and template
  always agree, and report every unmet field in one message.
- Do not exempt a field because the HostedCluster carries a provider image
  override annotation (for example
  `hypershift.openshift.io/capi-provider-aws-image`). The annotation switches
  the template before the new provider has rolled out, so a machine created in
  that window gets the old behavior and is never replaced, and removing the
  annotation later switches the template back and replaces machines again. Note
  also that `ControlPlaneComponent.status.version` records the control plane
  release image version, not an overridden provider binary version, so override
  annotations cannot prove a provider meets or remains above a version floor.

### Do not change templates for existing NodePools by accident

- Omit a new optional field from the template when it is unset. Writing an
  explicit default changes the template of every existing NodePool and
  replaces its machines when the operator is upgraded.
- Do not withhold, rewrite, or re-default a field that existing NodePools
  already use as a side effect of an operator or release change. If support is
  lost, keep the current template and report it in a condition.
- Disabling a feature gate after a NodePool has used a gated field removes the
  field from the template, which produces a new template and replaces machines
  according to the NodePool's upgrade type and strategy. List it as an accepted
  consequence and document it.
- A field that starts to apply when the control plane crosses its version floor
  produces a new template (replacing existing machines under `Replace/RollingUpdate`,
  and following the NodePool's upgrade type and strategy otherwise). List it as
  an accepted consequence. A floor on a minor version must not change at a
  z-stream upgrade.

### Document the rollout effect for every upgrade path

AWS and most platforms cannot change these properties on a running machine.
State the effect of changing the field, or of the field taking effect after an
upgrade, in the API GoDoc and the user documentation for each path:

- `Replace` with the `RollingUpdate` strategy: existing machines are replaced
  automatically.
- `Replace` with the `OnDelete` strategy: existing machines keep the old value
  until each Machine is deleted.
- `InPlace`: only machines created afterwards use the new value.

### Feature-gated fields in the CLI

When a CLI flag sets a field that exists only in the `TechPreviewNoUpgrade`
NodePool CRD, create the NodePool with
`client.FieldValidation(metav1.FieldValidationStrict)`. With the `Default` CRD
the API server otherwise drops the unknown field, and the CLI reports success
for a NodePool without it. You can check this with
`oc create --dry-run=server --validate=strict -f nodepool.yaml`.

### Verify claims about the platform

Docs and GoDoc for these fields often describe cloud behavior, such as security
group rules, instance type support, or OS tuning. Check each claim against the
platform API or a live account before review. For example, a new AWS security
group includes an allow-all egress rule that must be revoked if the group is
meant to allow only specific traffic. A `ContainerRuntimeConfig` cannot set
container ulimits.
