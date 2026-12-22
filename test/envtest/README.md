# HyperShift envtest API Validation

This directory contains YAML-driven integration tests that validate HyperShift CRD schemas
(including CEL validation rules) using [envtest](https://book.kubebuilder.io/reference/envtest).

Tests run against multiple Kubernetes and OCP API server versions to catch compatibility issues
across releases.

The directory also hosts a few Go Ginkgo specs that need a real API server but no cluster, such as
`webhookcerts_watch_test.go`, which runs the webhookcerts controller in a manager to verify that its
CRD watch repairs a drifted conversion webhook caBundle. These specs use the API server that
`BeforeSuite` in `suite_test.go` starts once per `go test` run, so they add no API server start of
their own and run once for every Kubernetes version the envtest targets run against (see Running).

## Directory layout

```
cmd/install/assets/crds/hypershift-operator/
├── zz_generated.crd-manifests/                    # Generated CRDs (by make api)
│   ├── 0000_10_hostedclusters-Default.crd.yaml
│   ├── 0000_10_hostedclusters-TechPreviewNoUpgrade.crd.yaml
│   └── ...
├── tests/                                         # Test suite YAMLs
│   ├── hostedclusters.hypershift.openshift.io/
│   │   ├── stable.hostedclusters.validation.testsuite.yaml
│   │   └── ...
│   └── nodepools.hypershift.openshift.io/
│       └── ...
└── payload-manifests/                             # Feature gate definitions
    └── featuregates/
```

The framework resolves CRDs relative to the test file: from `tests/<crd-group>/`, it navigates `../../zz_generated.crd-manifests/` to find the CRD to install. Feature gates are resolved the same way via `../../payload-manifests/featuregates/`. This means test YAMLs must stay in `tests/` as siblings of `zz_generated.crd-manifests/`.

This layout is generic — it works with any directory that has the right sibling structure (`zz_generated.crd-manifests/` and `tests/` as siblings). The framework resolves everything via relative paths from the test YAML, so the root can live anywhere in the repo. `LoadTestSuiteSpecs` accepts multiple root paths, so to add tests for other APIs (e.g., karpenter), create the same layout under the relevant asset directory and add the path in `suite_test.go`:

```go
suites, err = LoadTestSuiteSpecs(assetsDir, karpenterDir)
```

## How it works

1. Each test suite gets its CRD installed and uninstalled before and after running.
2. Test suites are defined in `cmd/install/assets/crds/hypershift-operator/tests/`, as `{stable/techpreview}.{CRDName}.{suiteCase}.testsuite.yaml` files following the
   [openshift/api tests](https://github.com/openshift/api/tree/master/tests) format.
3. Each test case creates a resource from inline YAML and asserts either success or a specific validation error substring.

Suites that must exercise a CRD variant without payload FeatureGate status
metadata can set `crdFeatureSet` to its exact
`release.openshift.io/feature-set` annotation. For example,
`crdFeatureSet: CustomNoUpgrade` selects only that generated schema and leaves
unknown-feature-gate validation unchanged for all other suites.

## Running

```bash
# Run against all supported OCP and vanilla Kubernetes versions
make test-envtest-api-all

# Run only OpenShift-built Kubernetes versions (1.30–1.37)
make test-envtest-ocp

# Run only vanilla Kubernetes versions (1.31–1.37)
make test-envtest-kube

# Run against a single version
make test-envtest-ocp ENVTEST_OCP_K8S_VERSIONS="1.34.1"
```

All Go files in this directory use the `envtest` build tag, so `make test` (`go test ./...` without the
tag) does not run them. In CI they run in the GitHub Actions workflows `envtest-kube.yaml` and
`envtest-ocp.yaml`, with one `make test-envtest-kube` or `make test-envtest-ocp` job per version.
The jobs run for pull requests that change files matching the path filter in
`envtest-kube-reusable.yaml` and `envtest-ocp-reusable.yaml`, which includes `test/envtest/`.

### Parallel execution

By default, versions run sequentially. Use `ENVTEST_JOBS` to run multiple versions
in parallel — each version gets its own isolated envtest environment (etcd + kube-apiserver):

| Value | Behaviour |
|-------|-----------|
| `0` (default) | Sequential — one version at a time |
| `N` | Run up to N versions in parallel |
| `MAX` | Run all versions in parallel |

```bash
# Run 3 OCP versions in parallel
make test-envtest-ocp ENVTEST_JOBS=3

# Run all OCP versions in parallel
make test-envtest-ocp ENVTEST_JOBS=MAX

# Run all Kubernetes versions in parallel
make test-envtest-kube ENVTEST_JOBS=MAX

# Works with the combined target too
make test-envtest-api-all ENVTEST_JOBS=MAX
```

## Test format reference

The YAML format is compatible with
[openshift/api tests](https://github.com/openshift/api/tree/master/tests).
See [types.go](./types.go) for the Go type definitions.
