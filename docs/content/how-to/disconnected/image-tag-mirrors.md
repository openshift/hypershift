# Configuring mirrors for images referenced by tag through ImageTagMirrors

!!! warning "Tech Preview"

    `imageTagMirrors` is behind the `ImageTagMirrors` feature gate. The field only exists when the HyperShift Operator is installed with `--tech-preview-no-upgrade`. See [Feature Gates](../feature-gates.md).

## What is ImageTagMirrors and why do we need it?

[`ImageContentSources`](image-content-sources.md) becomes an `ImageDigestMirrorSet`, so it only redirects images that are referenced by digest (`repo@sha256:...`). An image referenced by tag (`repo:tag`) is always pulled from its source, which fails in a disconnected environment.

`imageTagMirrors` is the tag counterpart. Each entry redirects images of a source registry or repository, when they are referenced by tag, to one or more mirrors.

```yaml
apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
spec:
  imageContentSources:
  - source: quay.io/team
    mirrors:
    - mirror.example.com/team
  imageTagMirrors:
  - source: quay.io/team
    mirrors:
    - mirror.example.com/team
  - source: registry.example.io
    mirrors:
    - mirror-a.example.com/example-io
    - mirror-b.example.com/example-io
```

- `source` is a registry or a repository: `host[:port]`, optionally followed by a path, or a `*.host` wildcard. It cannot carry a scheme, a tag or a digest. Each `source` can appear only once.
- `mirrors` lists one or more locations, in order of preference. A mirror cannot be a wildcard.
- When the pull fails from every mirror, the image is pulled from the source.
- The same source can be listed in both `imageContentSources` and `imageTagMirrors`. Digest references then use the first and tag references the second.

!!! important

    A tag can point to a different image on a mirror than on the source. Prefer digest references and `imageContentSources` where you can, and use `imageTagMirrors` for images you can only reference by tag.

## How ImageTagMirrors are used in the nodes within a NodePool

- The HyperShift Operator copies the field to the HostedControlPlane.
- The Control Plane Operator (CPO) writes an `ImageTagMirrorSet` into a core ignition config. The NodePool controller includes it in the configuration of every node of every NodePool, and the nodes get `pull-from-mirror = "tag-only"` mirror entries in `/etc/containers/registries.conf`.
- The HostedClusterConfigOperator (HCCO) creates an `ImageTagMirrorSet` named `cluster` in the hosted cluster. It only exists while the field has entries.

`imageTagMirrors` only configures the nodes of the hosted cluster. It does not change how control plane components running on the management cluster pull images. See [Configuring Disconnected HostedControlPlane Deployments](idms-icsp-for-management-clusters.md) for those.

An `ImageTagMirrorSet` is not accepted in the ConfigMaps referenced by `NodePool.spec.config`, and it cannot be created directly in the hosted cluster. `HostedCluster.spec.imageTagMirrors` is the only place to set tag mirrors.

## Day 2 changes

`imageTagMirrors` can be added, changed and removed at any time. Like `imageContentSources`, every change is part of the node configuration, so it triggers a rollout of **all NodePools** of the HostedCluster. See [NodePool Rollouts](../../reference/nodepool-rollouts.md).

## Control plane version requirement

The Control Plane Operator comes from the release of the HostedCluster, so a HostedCluster on a release that predates this feature cannot apply the field. In that case:

- The field is ignored. Nodes get no tag mirrors, and no `ImageTagMirrorSet` is created in the hosted cluster.
- NodePools keep working and do not roll out.
- The HostedCluster reports it in the `ImageTagMirrorsSupported` condition:

    ```
    type: ImageTagMirrorsSupported
    status: "False"
    reason: UnsupportedControlPlaneOperator
    ```

When the control plane is upgraded to a release that supports the field, the mirrors are applied, all NodePools roll out, and the condition becomes `True`. The condition is absent on a HostedCluster that does not set `imageTagMirrors`.
