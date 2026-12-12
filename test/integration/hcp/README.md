# Local HCP integration tests

This Ginkgo suite exercises real HyperShift reconciliation against isolated local Kubernetes APIs. The optional worker profile runs upstream CAPI core as a process on the host. It substitutes the infrastructure and kubelet inputs; it does not write the Machine, NodePool, or registry-policy results asserted by the specs.

Specs and their fixtures live here. The reusable simulator lives in
[`../internal/hcpsim/`](../internal/hcpsim/) and owns API startup, controller
selection, and cleanup. The suite owns Ginkgo registration and demo checkpoints.
E2E and integration share readback checks in [`../../internal/`](../../internal/).

## Run

From the HyperShift root, run `make test-hcpsim`. The target locates `envtest` assets and the pinned OpenShift API CRDs (`jq` is required unless `HCP_SIM_OPENSHIFT_API_DIR` is set). Installation can require downloads the first time. No running cluster or cloud account is required.

These targets are local developer checks. Repository lint includes the simulator
build tag, but the CI test jobs do not run these scenarios. The worker and AWS
profiles each require their additional dependency to be configured.

```sh
make test-hcpsim
make test-hcpsim-workers
make test-hcpsim FOCUS='restores a deleted guest IDMS'
make test-hcpsim FOCUS='renders and restores the event TTL'
HCP_SIM_DEMO=1 make test-hcpsim HCP_SIM_GINKGO_ARGS='-ginkgo.label-filter=hosted-mirrors'
HCP_SIM_DEMO=1 make test-hcpsim-workers
```

`FOCUS` is a Ginkgo regular expression. When set, it replaces `-ginkgo.focus`
from `HCP_SIM_GINKGO_ARGS`. A label filter is always intersected with the
target's selection; it cannot move an opt-in spec into the base target. A filter
that selects no scenarios fails. For direct `go test`, set `HCP_SIM_LANE=workers`
or `HCP_SIM_LANE=aws` for the optional profiles. Use `HCP_SIM_GINKGO_ARGS='-ginkgo.v -test.v'` to see each
scenario's topology, fixture release input, and startup time.

Demo mode uses an interactive terminal and `kubectl`. It prints the scenario's name, API endpoints, live snapshots, and commands using generated kubeconfigs. Pause prompts hold the scenario open until Enter, with no overall suite or worker spec deadline; automated convergence checks keep their individual timeouts. Checkpoint numbering continues across the run. Each new scenario starts with fresh APIs and different kubeconfigs. If invoking `go test` directly in demo mode, pass `-timeout=0` like the Make target does.

The base target excludes workers even if CAPI assets are already cached. The worker target builds the upstream CAPI version pinned in `go.mod` with its webhook restricted to loopback. It caches the binary and matching CRDs under `hack/tools/bin/hcpsim-capi/`. `make hcpsim-capi` prepares those assets without running a test. A custom build must also bind its webhook to `127.0.0.1`; pass **both** absolute paths:

```sh
HCP_SIM_CAPI_BIN=/absolute/path/to/capi-core \
HCP_SIM_CAPI_CRD_DIR=/absolute/path/to/cluster-api/core/config/crd/bases \
make test-hcpsim-workers
```

The worker startup validates the executable and manifests before creating API servers. Overrides must use a binary and CRDs for the same version.

## AWS Emulator profile

Start [AWS Emulator](https://docs.aws.amazon.com/emulator/latest/userguide/getting-started.html) with authentication enabled and its HTTPS port published only on `127.0.0.1`. On macOS, follow the [Docker setup](https://docs.aws.amazon.com/emulator/latest/userguide/getting-started-docker.html). This example uses the emulator's default port and generated files:

```sh
export AWS_ENDPOINT_URL=https://127.0.0.1:9297
export AWS_SHARED_CREDENTIALS_FILE="$HOME/.aws/emulator/9297/emulator_credentials"
export AWS_CA_BUNDLE="$HOME/.aws/emulator/9297/ca.pem"
make test-hcpsim-aws
HCP_SIM_DEMO=1 make test-hcpsim-aws
```

The test trusts the supplied emulator certificate, reads only its explicit credentials file, and verifies the emulator account before creating EC2 resources. The default and worker targets do not select this profile. [`aws_security_group_test.go`](aws_security_group_test.go) gives the production HO and CPO steps an AWS `HostedCluster`, an emulated VPC, and a simulated identity-readiness condition. CPO creates the default worker security group, then updates its tags in place after a day-2 `HostedCluster` edit. The spec compares actual `DescribeSecurityGroups` results and removes the group and VPC during cleanup. It checks the EC2 API contract; IAM, network enforcement, and real service parity remain AWS E2E concerns.

## Add a scenario

1. Add one `_test.go` file here with the `hcpsim` build tag and a Ginkgo `Describe` containing a feature label and `It` specs. Choose a recipe from [`fixtures_test.go`](fixtures_test.go) (`managementMirrors`, `hostedControlPlane`, `hostedMirrors`, or `workerRollout`), or supply the required `hcpsim.Topology` directly. An existing capability needs no simulator changes, suite registration edits, or Makefile edits.
2. In each `It`, call `startScenario(ctx, scenario)` once with the recipe and initial fixtures. The harness starts the local APIs, creates inputs before starting watches, waits for the startup prerequisites, and registers teardown. Mutate inputs through the API and assert asynchronous outputs with `Eventually`. A single spec owns its baseline and the behavior it claims.
3. Add a demo checkpoint when it helps someone inspect a transition. Share E2E object checks where the observable matches. Extend the simulator only when a missing reusable capability requires a new API, controller, or external dependency; put scenario-specific inputs, mutations, and assertions in the spec.

Store static Kubernetes input manifests in `assets/<feature>/`. Embed the file
with `//go:embed`, then use `k8sutil.DeserializeResource` with `api.Scheme` to
decode a fresh typed object inside the spec. Set `Scenario.ManagementObjects`
or `Scenario.GuestObjects` explicitly so the fixture is created in the intended
API before reconciliation starts. Keep day-2 mutations and expectations in
Ginkgo, and generate runtime inputs such as credentials and endpoints in Go.
See the [legacy ICSP fixture](assets/mirroring/legacy-icsp.yaml) and its use in
[`mirroring_test.go`](mirroring_test.go).

[`hostedcluster_test.go`](hostedcluster_test.go) is a small example: it proves that the production HO step copies and removes management labels without running a guest or CAPI. [`mirroring_test.go`](mirroring_test.go) shows how to seed a legacy guest policy before HCCO starts, and tests the ignition fragment without a guest. [`workers_test.go`](workers_test.go) illustrates a deliberately missing infrastructure input: the replacement Node is withheld until the spec has observed that CAPI cannot complete the rollout. Only the test chooses when that input changes; CAPI and NodePool compute the outcome.

[`eventttl_test.go`](eventttl_test.go) uses the generated TechPreview CRDs and
production CPO config renderer to check the default, changed, and restored
`--event-ttl` configuration. It shares the ConfigMap reader with E2E. It does
not test a running guest KAS, full HO validation status, or event expiration.
[`workloads_test.go`](workloads_test.go) runs a selected production CPO
component with deterministic release images. It observes that the migrator
waits for KAS, supplies only the prerequisite's readiness, and verifies the
Deployment and pod template produced by CPO. Kubernetes workload controllers
and admission of resulting Pods require a separate profile.

The harness owns CRDs, local APIs, temporary credentials, subprocesses and teardown. Tests can use `env.Management` and `env.Guest` directly; there is no separate workflow DSL. Start both APIs only where needed. If a new scenario needs a new piece, add it where the dependency arises and document what is simulated. The scoped HO, CPO, and HCCO watches do not validate full operator startup, and an API-visible worker does not prove an actual image pull.

### Worked example: mirror priority

[`mirror_priority_test.go`](mirror_priority_test.go) reuses the guest IDMS and
ignition ConfigMap checks from the [v2 mirroring E2E](../../e2e/v2/tests/hosted_cluster_image_mirroring_test.go#L49).
The integration spec owns its [initial HostedCluster](assets/mirror-priority/hostedcluster.yaml).
It observes the initial outputs, changes only the HostedCluster through the
management API, and waits for HO, CPO, and HCCO to preserve the new mirror order.
It requires neither a registry nor workers. The E2E still checks the actual
workload image pull through the mirror.

```sh
make test-hcpsim FOCUS='preserves mirror priority'
HCP_SIM_DEMO=1 make test-hcpsim FOCUS='preserves mirror priority'
```

### Intentional failure: stale expectation after HCCO reconciliation

[`hcco_negative_test.go`](hcco_negative_test.go) waits for HCCO to publish the
original guest IDMS, edits the HostedCluster, then observes HCCO publish the new
mirror. An intentionally stale assertion checks the reconciled IDMS for the
old mirror and fails immediately with the expected and actual mappings. The
extra build tag keeps the spec out of all regular profiles. Add
`HCP_SIM_DEMO=1` to inspect each IDMS snapshot before the failure.

```sh
make test-hcpsim FOCUS='expects the old guest mirror' \
  HCP_SIM_GINKGO_ARGS='-tags=hcpsim,hcpsim_negative'
```

The simulator package returns errors and can be tested separately. To verify startup rollback with the same envtest binaries installed by the base target:

```sh
KUBEBUILDER_ASSETS="$(hack/tools/bin/setup-envtest use -i --bin-dir "$PWD/hack/tools/bin/envtest" -p path 1.34.0)" \
  go test -race -tags hcpsim -count=1 ./test/integration/internal/hcpsim
```
