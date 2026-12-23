# Managing HostedClusters from the Hub with `hcp from-hub`

`hcp from-hub` creates, edits, and deletes HostedClusters on a hosting
ManagedCluster from the hub, without a hosting-cluster kubeconfig.

Requests go through the `hypershift-addon-operator` HCP proxy
(`hcp.ocm.io/v1alpha1`), which forwards them to the hosting cluster.

```
hcp CLI → hub kube-apiserver → HCP proxy → cluster-proxy → hosting cluster
```

Dev/Tech Preview supports `aws` and `kubevirt` only. Other platforms, and any
core flag that is not on the from-hub allow-list, are rejected. Use `hcp` with
a hosting-cluster kubeconfig for those workflows.

---

## Prerequisites

| Requirement | Notes |
|---|---|
| `hcp-from-hub` binary | Shipped next to `hcp` in the CLI archives; `hcp from-hub` runs it as an [hcp plugin](hcp-cli-plugins.md) |
| ACM / MCE hub cluster | The `hypershift-addon-operator` must be running |
| `cluster-proxy` addon | Enabled on the hosting ManagedCluster |
| Hub kubeconfig | `$KUBECONFIG`, `~/.kube/config`, or `--hub-kubeconfig` |
| RBAC | `managedcluster:admin` on the hosting cluster |

---

## Shared flags

These flags are available on every `hcp from-hub` subcommand. `--namespace` is
the only namespace flag: it is used both for the proxy URL and for rendered
manifests. The default is `clusters`, matching `hcp create cluster`.

| Flag | Default | Description |
|---|---|---|
| `--hub-kubeconfig` | `$KUBECONFIG` / `~/.kube/config` | Path to the hub cluster kubeconfig |
| `--hosting-cluster` | _(required)_ | Name of the hosting ManagedCluster |
| `--namespace` | `clusters` | Namespace for HostedCluster resources |
| `--context` | _(current context)_ | Kubeconfig context to use |

---

## Create

`hcp from-hub create` renders resources with `hcp create cluster` in render
mode and POSTs them to the hosting cluster through the HCP proxy.

```
hcp from-hub create <aws|kubevirt> [flags]
```

`--base-domain` is required. from-hub cannot infer it from the hub.

AWS create also requires `--sts-creds` and `--role-arn`, same as
`hcp create cluster aws`. `--sts-creds` expects the JSON output of
`aws sts get-session-token`, not an AWS credentials file:

```bash
aws sts get-session-token --output json > sts-creds.json
```

Ambient AWS credentials (`AWS_PROFILE`, environment
keys, or `~/.aws/credentials`) are not used. It also requires
`--oidc-storage-provider-s3-bucket-name` and
`--oidc-storage-provider-s3-region`. Copy `name` and `region` from
`kube-public/oidc-storage-provider-s3-config` on the **hosting** cluster.
There is no proxy API for that ConfigMap, and from-hub must not read it from
the hub kubeconfig. The CLI passes your flag values to IAM creation through an
in-memory stand-in for `kube-public/oidc-storage-provider-s3-config` (only that
ConfigMap; no other management-cluster API calls use the hub). This does not
change `hcp create cluster aws`. If the hosting HyperShift Operator was not
installed with OIDC S3, AWS create fails.

### Allow-listed flags

Core create flags on the allow-list are accepted. That includes `--name`,
`--pull-secret`, `--base-domain`, `--release-image`, `--release-stream`,
`--version-check`, and the other render inputs documented by
`hcp from-hub create --help`.

These flags are hidden and rejected:

| Flag | Why |
|---|---|
| `--wait`, `--timeout` | from-hub does not wait for cluster readiness |
| `--render`, `--render-into`, `--render-sensitive` | from-hub always renders internally |
| `--kubeconfig` | hub auth uses `--hub-kubeconfig`; core must not target a cluster kubeconfig |
| AWS `--secret-creds` | that flag reads a Secret from the kubeconfig context, which is the hub |

Any other inherited core flag is rejected with an allow-list error.

### Version metadata

`--version-check` and `--release-stream` call the hosting cluster through the
proxy. They do not read the hub HyperShift Operator.

```
GET /apis/hcp.ocm.io/v1alpha1/namespaces/{namespace}/version?hostingCluster={name}
```

The response carries `serverVersion` (hosting HyperShift Operator revision)
and `supportedVersions` (OpenShift versions that operator can reconcile).

- `--version-check` compares the CLI revision to `serverVersion`. A mismatch,
  or a proxy error, fails the command. There is no hub fallback.
- `--release-stream` resolves a pull spec from `supportedVersions`, sets
  `--release-image` from that spec, then clears the stream so core create
  does not look up versions on the hub. If `--release-image` is already set,
  `--release-stream` is ignored.

Before render, from-hub always sets core `VersionCheck` to false and clears
`ReleaseStream`.

### What gets created

Rendered objects are classified as:

- `HostedCluster`
- `NodePool`
- `Secret`
- `ExtraObjects` — everything else, including ConfigMaps such as the trust
  bundle from `--additional-trust-bundle`

The proxy is expected to apply them in this order: Secrets, ExtraObjects,
HostedCluster, NodePools. The proxy also validates that the HostedCluster name
is not already present on the hosting cluster. Render mode skips that check
in core so it is not run against the hub.

If the proxy creates the HostedCluster but a requested NodePool fails to
create, it reports the created pools and warnings; `hcp from-hub create`
prints the warnings, names the missing pools, and exits non-zero. When the
POST outcome is unknown (for example a timeout), the CLI checks whether the
HostedCluster was created and reports what it finds — it never tells you to
destroy infrastructure while the outcome is unclear.

### Examples

**AWS**

```bash
hcp from-hub create aws \
  --hosting-cluster local-cluster \
  --name my-cluster \
  --pull-secret ./pull-secret.json \
  --base-domain example.com \
  --sts-creds ./sts-creds.json \
  --role-arn arn:aws:iam::123456789012:role/my-role \
  --region us-east-1 \
  --oidc-storage-provider-s3-bucket-name my-oidc-bucket \
  --oidc-storage-provider-s3-region us-east-1 \
  --node-pool-replicas 3 \
  --generate-ssh
```

**KubeVirt**

```bash
hcp from-hub create kubevirt \
  --hosting-cluster local-cluster \
  --name my-cluster \
  --pull-secret ./pull-secret.json \
  --base-domain example.com \
  --node-pool-replicas 3 \
  --memory 8Gi \
  --cores 4 \
  --root-volume-size 64
```

**Version check**

```bash
hcp from-hub create aws \
  --hosting-cluster local-cluster \
  --name my-cluster \
  --pull-secret ./pull-secret.json \
  --base-domain example.com \
  --version-check \
  --release-stream 4-stable-multi \
  --sts-creds ./sts-creds.json \
  --role-arn arn:aws:iam::123456789012:role/my-role \
  --region us-east-1 \
  --oidc-storage-provider-s3-bucket-name my-oidc-bucket \
  --oidc-storage-provider-s3-region us-east-1
```

---

## Edit

`hcp from-hub edit` fetches the live **ResourceBundle** (HostedCluster and
NodePools) through the HCP proxy, opens it in your editor as multi-document YAML,
and PUTs changed objects back. The PUT keeps each object's
`metadata.resourceVersion` from the GET and merges your edits into the raw GET
JSON so API fields that are not shown in the editor survive the round trip.
ExtraObjects from GET (for example a trust-bundle ConfigMap) are sent again on
PUT even though they are not shown in the editor, so a replace-all proxy does
not drop them. If the proxy returns
HTTP 409, the command exits and tells you to re-run `hcp from-hub edit` and
merge against the latest object.

Documents are separated by `---`. The editor includes **HostedCluster** first,
then one **NodePool** document per pool on the hosting cluster. Namespace
objects are not shown. HostedCluster name and the namespace of the HostedCluster
and NodePools cannot change from the GET value or from `--namespace`. You cannot
add new NodePools via edit (use create flows); omitting a NodePool document
excludes that pool from the PUT so the server leaves it unchanged. YAML comments
in the editor header
are ignored by the parser; `#` characters inside quoted strings or literal
blocks are kept.

```bash
hcp from-hub edit <name> --hosting-cluster <cluster>
```

By default, `--version-check` is off (same as `hcp from-hub create`). Pass
`--version-check` to compare the embedded `hcp` build to `serverVersion` from
the hosting version-metadata proxy and abort on mismatch before opening the
editor. Use that when you want typed YAML decoding to stay aligned with the
operator API revision on the hosting cluster.

### PUT payload and proxy behavior

The CLI does **not** send a blind full replace of every object from typed
decode:

- **HostedCluster:** the PUT body merges your edited fields into the **raw GET
  JSON** so unknown API fields that were not shown in the editor are preserved.
- **NodePools:** only pools you changed appear in the PUT payload; pools you
  omitted from the editor are left out so unchanged pools are not re-applied from
  stale typed decode.
- **ExtraObjects:** secrets and allow-listed extras from GET are re-sent on PUT
  unchanged.

The HCP proxy in
[hypershift-addon-operator](https://github.com/stolostron/hypershift-addon-operator/blob/main/pkg/manager/hcp_proxy.go)
applies the ResourceBundle on PUT. Reviewers validating rollout risk should
confirm there how NodePools absent from the PUT body are handled (merge vs
replace). The CLI assumes omitted NodePools are not deleted on the hosting
cluster.

### Editor selection

The editor is resolved in this order:

1. `$VISUAL`
2. `$EDITOR`
3. `vi` (Linux / macOS) or `notepad` (Windows)

Only standard editors on `PATH` are supported (`vi`, `vim`, `nano`, `emacs`,
`code`, and similar). The CLI resolves the program by basename, so a value like
`/Applications/.../code --wait` uses `code` from `PATH`, not the absolute path.
Editor flags must look like `-w` or `--wait` (no file paths in `$EDITOR`).

### Edit loop behavior

| Situation | What happens |
|---|---|
| File saved unchanged | Exits: `Edit canceled, no changes made.` |
| Invalid YAML saved | Error is shown; editor re-opens with your edits |
| Proxy returns HTTP 409 | Command exits, writes an unsaved draft, and asks you to merge against the latest object |
| Proxy returns HTTP 5xx or 403 | Command exits, writes an unsaved draft (same as 409), and asks you to re-run `hcp from-hub edit` |
| Other server rejection | Error is prepended in a comment; editor re-opens |
| Valid change saved | PUT of changed HostedCluster and/or NodePools; prints `hostedcluster edited` and `nodepool/<name> edited` per object |

---

## Delete

Dev/Tech Preview supports **`hcp from-hub delete aws`** and
**`hcp from-hub delete kubevirt`**. A plain `hcp from-hub delete <name>`
(without a platform) is rejected so operators cannot remove the HostedCluster
from the hosting cluster without following the platform teardown sequence.
After GET, the CLI rejects a platform mismatch (`delete aws` on a KubeVirt
cluster, or the reverse) before adding a finalizer or tearing anything down.

### Delete AWS

`hcp from-hub delete aws` follows the same order as `hcp destroy cluster aws`. Every
hosting-cluster mutation goes through the proxy. The CLI finalizer is
`openshift.io/destroy-cluster`.

Explicit AWS credentials are required: `--sts-creds` (the JSON output of
`aws sts get-session-token`) and `--role-arn`, same as create. Ambient AWS
credentials are not used, so teardown cannot run against an unrelated ambient
profile.

0. **Preflight** (read-only, before anything is modified): GET the
   HostedCluster, resolve the infra id, region, and base domain from it
   (unless flags override), resolve the AWS credentials and the account they
   act as, and verify that account against the HostedCluster's platform role
   ARNs. If the HostedCluster has no `spec.infraID` and `--infra-id` is not
   set, delete aborts here with nothing deleted — once deletion starts, the
   operator takes the deletion path before it defaults the infra ID, and the
   HostedCluster would be left terminating with nobody left to clean up its
   infrastructure.
1. GET the HostedCluster.
2. PATCH the HostedCluster finalizers subresource with `{"operation":"add"}`.
3. DELETE the HostedCluster.
4. Poll GET until only the CLI finalizer remains (the HyperShift operator must
   drop `hypershift.openshift.io/finalizer` first). `--cluster-grace-period`
   defaults to 10 minutes. During this step the CLI prints progress to stdout
   and lists current finalizers; AWS teardown has not started yet.
5. Destroy AWS infrastructure directly, using infra id, region, and base
   domain from the HostedCluster unless flags override them.
6. PATCH the finalizers subresource with `{"operation":"remove"}` when the
   HostedCluster still exists. If the object is already gone (HTTP 404 on GET
   or PATCH), the CLI treats delete as complete and exits zero.

Every step after the preflight pins the HostedCluster UID from the preflight
GET: if the object is replaced (recreated under the same name) during the
sequence, the CLI aborts instead of tearing down the replacement.

```
PATCH /apis/hcp.ocm.io/v1alpha1/namespaces/{namespace}/hostedclusters/{name}/finalizers?hostingCluster={host}
```

```json
{"operation": "remove"}
```

```bash
hcp from-hub delete aws my-cluster --hosting-cluster local-cluster
```

### Delete KubeVirt

`hcp from-hub delete kubevirt` follows the same hosting-cluster sequence as
`hcp destroy cluster kubevirt` through the proxy: CLI finalizer, DELETE, wait
for controllers, remove finalizer. There is no separate CLI infra-destroy step.

1. GET the HostedCluster.
2. PATCH the HostedCluster finalizers subresource with `{"operation":"add"}`.
3. DELETE the HostedCluster.
4. Poll GET until only the CLI finalizer remains (`--cluster-grace-period`,
   default 10 minutes). The CLI prints wait progress during this step.
5. PATCH the finalizers subresource with `{"operation":"remove"}` when the
   HostedCluster still exists (same 404-as-success behavior as delete aws).

```bash
hcp from-hub delete kubevirt my-cluster --hosting-cluster local-cluster
```

---

## Resource labels

Every resource created through `hcp from-hub create` carries these labels:

| Label | Value | Set by |
|---|---|---|
| `hcp.ocm.io/created-by` | `from-hub-cli` | `hcp` CLI |
| `hcp.ocm.io/hostedcluster` | `<name>` | `hcp` CLI |

The proxy may add further `hcp.ocm.io/*` labels when it applies the objects.

---

## Authentication and authorization

Hub kubeconfig credentials authenticate to the hub kube-apiserver. The
kube-apiserver injects `X-Remote-User` / `X-Remote-Group` before forwarding
to the HCP proxy.

The proxy checks `managedcluster:admin` on the hosting cluster, then
impersonates the caller toward cluster-proxy.
