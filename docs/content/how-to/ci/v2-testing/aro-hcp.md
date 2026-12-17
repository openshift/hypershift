# ARO HCP Presubmit Testing

The `e2e-aro-hcp-presubmit` CI job tests HyperShift PRs against real Managed Azure
(ARO HCP) clusters provisioned through the ARO HCP Resource Provider (RP) API.

Unlike self-managed AWS and Azure v2 jobs, cluster provisioning lives in
`Azure/ARO-HCP` while shared control-plane and guest assertions live in
`openshift/hypershift`. In day-to-day work, you almost always touch **one**
repository.

## Which repo do I touch?

```mermaid
flowchart TD
    Start(["I want to add or change an ARO HCP test"]) --> Q1{"Does it need a new cluster<br/>configuration or RP API flow?"}

    Q1 -- "No: checks the existing<br/>standard ARO HCP cluster" --> Q2{"Does it fit an existing<br/>v2 feature label?"}
    Q2 -- "Yes (most checks)" --> HS["<b>openshift/hypershift only</b><br/>Add an informing v2 spec under<br/>test/e2e/v2/tests/"]
    Q2 -- "No: brand-new feature label" --> HSPlus["<b>openshift/hypershift + 1 line in Azure/ARO-HCP</b><br/>Add the spec in openshift/hypershift,<br/>then add the label to DefaultHyperShiftV2LabelFilter"]

    Q1 -- "Yes: new cluster topology,<br/>NodePool config, or RP API scenario" --> Q3{"Does it also need new<br/>upstream v2 assertions?"}
    Q3 -- "No: reuses existing v2 labels<br/>or RP-only checks" --> ARO["<b>Azure/ARO-HCP only</b><br/>Add a scenario under<br/>test/e2e/hypershift/"]
    Q3 -- "Yes" --> Both["<b>openshift/hypershift + Azure/ARO-HCP</b><br/>1. Add informing v2 specs in openshift/hypershift<br/>2. Add cluster scenario in Azure/ARO-HCP/test/e2e/hypershift/"]

    Start --> Q4{"Changing CI job triggers,<br/>timeouts, or runner wiring?"}
    Q4 -- "Yes (rare)" --> Rel["<b>openshift/release</b><br/>ci-operator/step-registry/aro-hcp/test/local/<br/>or ci-operator/config/openshift/hypershift/"]
```

### Ownership at a glance

```mermaid
flowchart LR
    subgraph HS["openshift/hypershift"]
        V2["test/e2e/v2/tests/<br/>Shared Ginkgo v2 specs<br/>selected by feature labels"]
    end

    subgraph ARO["Azure/ARO-HCP"]
        Scenarios["test/e2e/hypershift/<br/>Presubmit cluster scenarios<br/>+ per-scenario default label filter"]
        Adapter["test/e2e/hypershift/v2_runner.go<br/>Discovers HC by Azure resource ID,<br/>invokes test-e2e-v2, checks JUnit"]
        Scenarios --> Adapter
    end

    subgraph REL["openshift/release"]
        Step["aro-hcp-test-local step<br/>Injects PR HO, CPO, and test-e2e-v2;<br/>validates every cluster's JUnit + target.json"]
    end

    Step --> Scenarios
    Adapter --> V2
```

| Responsibility | Repository | You change it when... |
|---|---|---|
| Shared v2 assertions (health, security, metrics, workloads, Azure workload identity) | `openshift/hypershift` | Adding a check that inspects an already-provisioned cluster |
| RP API cluster scenarios, per-cluster default v2 label filters, and the v2 adapter | `Azure/ARO-HCP` (`test/e2e/hypershift/`) | Adding a new cluster topology, RP API lifecycle flow, or new default feature-label filter |
| CI job wiring, PR image injection, and generic multi-cluster JUnit validation | `openshift/release` | Changing job triggers, timeouts, or step-registry plumbing (not needed for new tests or clusters) |

## Recipe 1: Add a check to the existing ARO HCP cluster

Use this path when your check can run against the standard ARO HCP cluster
created by `e2e-aro-hcp-presubmit`. **No `Azure/ARO-HCP` or `openshift/release`
PR is required.**

### 1. Place the spec in its canonical v2 test file

Add your spec under `test/e2e/v2/tests/` inside one of the feature-labeled
`Describe` blocks already selected by ARO HCP's default filter:

- `hosted-cluster-health` (`hosted_cluster_health_test.go`)
- `hosted-cluster-security` (`hosted_cluster_security_test.go`)
- `hosted-cluster-node-communication` (`hosted_cluster_node_communication_test.go`)
- `hosted-cluster-metrics` (`hosted_cluster_metrics_test.go`)
- `control-plane-workloads` (`control_plane_workloads_test.go`)
- `azure-workload-identity` (`hosted_cluster_azure_test.go`)

The standard ARO HCP cluster runs:

```text
(hosted-cluster-health || hosted-cluster-security || hosted-cluster-node-communication || hosted-cluster-metrics || control-plane-workloads || azure-workload-identity) && !lifecycle
```

### 2. Follow v2 authoring rules and ARO HCP specifics

Follow the invariants in [Writing V2 Tests](writing-tests.md) (read-only
non-lifecycle checks, precondition `Skip(...)`, and Gomega helper rules), plus
these ARO HCP specifics:

- Start net-new specs with `Label(internal.InformingLabel)` as required by
  [Select tests and preserve their meaning](writing-tests.md#select-tests-and-preserve-their-meaning).
  (See [Migrating from V1 to V2](migration.md) for the atomic retirement
  exception when porting an existing blocking v1 check.)
- If your spec mutates the cluster or creates resources, label it `lifecycle`
  so read-only `!lifecycle` runs exclude it.
- To branch on Managed Azure vs. self-managed Azure, inspect the `HostedCluster`
  with `azureutil.IsAroHCPByHC(hostedCluster)` rather than reading process env
  vars like `MANAGED_SERVICE`.

### 3. Verify selection locally with a dry run

Confirm your new spec is matched by ARO HCP's default filter before opening a PR
(without needing a live cluster):

```bash
go test -v -tags=e2ev2 ./test/e2e/v2/tests -run '^TestE2EV2$' -args \
  --ginkgo.dry-run \
  --ginkgo.v \
  --ginkgo.label-filter='(hosted-cluster-health || hosted-cluster-security || hosted-cluster-node-communication || hosted-cluster-metrics || control-plane-workloads || azure-workload-identity) && !lifecycle'
```

Also run `go vet -tags=e2ev2 ./test/e2e/v2/...` and verify your spec name appears
in the dry-run output. To run the compiled binary against a live cluster, see
[Verify and debug](writing-tests.md#verify-and-debug).

!!! note "Adding a brand-new feature label"
    If your spec introduces a new top-level feature label that is not in the list
    above, add `|| <your-label>` to `DefaultHyperShiftV2LabelFilter` in
    `Azure/ARO-HCP`'s `test/e2e/hypershift/v2_runner.go`.

## Recipe 2: Add a new ARO HCP test cluster variant

Use this path when you need a distinct cluster configuration (for example,
customer-managed encryption keys, custom networking, or a specific NodePool
profile) provisioned through the ARO HCP RP API. **No `openshift/release` PR is
required.**

All HyperShift presubmit-only scenarios and the v2 runner live under
`test/e2e/hypershift/` in `Azure/ARO-HCP`, which has its own `OWNERS` file
backed by `hypershift-approvers` in `OWNERS_ALIASES`.

### 1. Create a scenario file under `test/e2e/hypershift/`

Label the spec with **both** `labels.HypershiftPresubmit` and
`labels.HypershiftPresubmitOnly`:

- `labels.HypershiftPresubmit` opts the scenario into the
  `hypershift-presubmit/parallel` suite.
- `labels.HypershiftPresubmitOnly` excludes the scenario from ARO-HCP's own
  suites (`integration`, `stage`, `prod`, `dev`, `dev-cd-check`,
  `rp-api-compat-all`) so your PR never modifies ARO-HCP suite golden files.

```go
package hypershift

import (
	"context"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

const myVariantV2LabelFilter = "(hosted-cluster-health || my-feature-label) && !lifecycle"

var _ = Describe("ARO-HCP HyperShift Presubmit", func() {
	It("should validate my cluster variant",
		labels.HypershiftPresubmit,
		labels.HypershiftPresubmitOnly,
		labels.RequireNothing,
		labels.Critical,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.MIContainers(1),
		labels.StartPriority(50),
		func(ctx context.Context) {
			tc := framework.NewTestContext()

			// Configure v2 checks with this scenario's default label filter.
			// HYPERSHIFT_V2_LABEL_FILTER still overrides it when set in CI.
			v2 := NewHyperShiftV2ConfigFromEnv(
				filepath.Join(tc.LogDirPath, "hypershift-v2"),
				myVariantV2LabelFilter,
			)
			if v2.Enabled() {
				Expect(v2.Validate()).To(Succeed(), "HyperShift v2 prerequisites should be available before cluster creation")
			}

			// 1. Provision your cluster and NodePool via tc.* RP API helpers.
			//    (See cluster_create_hypershift_presubmit.go for the full template.)

			// 2. Run upstream HyperShift v2 checks against the created cluster.
			if v2.Enabled() {
				subscriptionID, err := tc.SubscriptionID(ctx)
				Expect(err).NotTo(HaveOccurred(), "failed to resolve subscription ID")
				resourceID := clusterResourceID(subscriptionID, resourceGroupName, clusterName)
				Expect(RunHyperShiftV2(ctx, v2, resourceID, GinkgoWriter)).To(Succeed(), "upstream HyperShift v2 checks should pass")
			}
		},
	)
})
```

Each scenario specifies its own default v2 label filter (or reuses
`DefaultHyperShiftV2LabelFilter`). You do not need to edit
`test/cmd/aro-hcp-tests/cli.go` because the `test/e2e/hypershift` package is
already registered.

### 2. Refresh the presubmit golden fixture and verify

From the `Azure/ARO-HCP` repository root:

```bash
# Refresh the hypershift-presubmit/parallel golden fixture
(cd test && UPDATE=true go test -run TestMainListSuitesForEachSuite ./cmd/aro-hcp-tests)

# Verify only the hypershift_presubmit golden fixture changed
git status

# Run unit tests, build checks, and repository verifiers
(cd test && go test ./e2e/hypershift/... ./cmd/aro-hcp-tests && go vet -tags=E2Etests ./e2e/hypershift/... && go test -tags=E2Etests -c -o /dev/null ./e2e/hypershift)
make verify-gomega-assertions verify-gomega-cmpdiff verify-mi-containers
```

Because `test/testdata/OWNERS` grants `hypershift-approvers` approval on
`.*hypershift_presubmit.*`, only HyperShift approval is needed when your PR
touches `test/e2e/hypershift/`, the `hypershift_presubmit` golden file, and
`docs/ci/hypershift-v2-presubmit.md`.

!!! tip "Shared RP API scenarios"
    If an existing scenario in `Azure/ARO-HCP/test/e2e/` already creates the
    cluster you want (like authorized CIDRs, admin credential lifecycle, or
    private ingress), add only `labels.HypershiftPresubmit` (not
    `HypershiftPresubmitOnly`) to that spec so it stays in ARO-HCP's own suites
    while also running in `hypershift-presubmit/parallel`.

## Reading results and debugging failures

In a Prow run of `e2e-aro-hcp-presubmit`, artifacts under `aro-hcp-test-local`
contain:

- `hypershift-v2-provenance.json`: the exact PR HO, CPO, and `test-e2e-v2` image
  digests and binary SHA-256 used in the run.
- `hypershift-v2-build-info.txt`: Go build metadata for the v2 test binary.
- `<test-case>/hypershift-v2/run-*/`: one directory per cluster invocation, with:
  - `target.json`: customer Azure resource ID, resolved `HostedCluster`
    namespace/name, and the exact `labelFilter` used.
  - `output.log`: full Ginkgo stdout/stderr from `test-e2e-v2`.
  - `junit_hypershift_v2.xml`: v2 JUnit report produced by `--e2e.junit-report`.

### How pass/fail is decided

- **Blocking failure or error**: fails both the parent ARO-HCP scenario and the
  `aro-hcp-test-local` CI step.
- **Informing failure (`lifecycle="informing"`)**: recorded in
  `junit_hypershift_v2.xml` for visibility, does not fail the PR.
- **Runtime skip (`Skip(...)`)**: allowed as long as at least one spec in the
  report passes.
- **Empty selection / missing report / stale report**: fails the step so a
  misconfigured filter or older runner image cannot pass silently.

### Running a focused subset in CI

To debug a single spec or label expression in a test run without changing code,
set `HYPERSHIFT_V2_LABEL_FILTER` on the step. When non-empty, it overrides every
scenario's default filter and the step validator verifies that each cluster's
`target.json` records that exact filter.
