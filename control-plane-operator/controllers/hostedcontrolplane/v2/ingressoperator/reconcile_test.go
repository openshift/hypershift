package ingressoperator

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	"github.com/openshift/library-go/pkg/manifestclient"

	discoveryv2 "k8s.io/api/apidiscovery/v2"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/stretchr/testify/require"
)

// TestNewComponent exercises the production reconciliation and HTTP serialization,
// using the same library-go mutation recorder as CAO's apply-configuration tests.
// Reads are a fixed snapshot: manifestclient deliberately does not persist writes.
// Certificate signing is skipped, as in TestControlPlaneComponents, to avoid
// random keys and wall-clock-dependent certificates in the expected mutations.
// Each case composes manifests from testdata/inputs/<logical unit> directories.
// Single-resource units use KindNamespaceName, with descriptive resource names
// such as HostedControlPlaneClustersExampleAzure (name: azure).
// Mutations live in testdata/<full test name>/KindNamespaceName_Verb_ordinal.yaml.
// Matching files retain their names; new ordinals do not encode execution
// order. Renaming a test requires renaming its fixture directory as well.
// Refresh fixtures with UPDATE=true go test . -run TestNewComponent, and review
// the resulting request metadata and bodies before accepting the changes.
// Reference: https://github.com/openshift/cluster-authentication-operator/blob/86d2a3ed/pkg/cmd/mom/apply_configuration_command.go
func TestNewComponent(t *testing.T) {
	t.Setenv("MANAGED_SERVICE", "")
	t.Setenv(config.AROHCPKeyVaultManagedIdentityClientID, "00000000-0000-0000-0000-000000000001")
	tests := []struct {
		name                   string
		inputDirs              []string
		hcpKey                 client.ObjectKey
		signCertificates       bool
		expectedReconcileError string
		metrics                metrics.MetricsSet
	}{
		{
			name:      "When configuration is minimal, it should create the ingress resources",
			inputDirs: []string{"HostedControlPlaneClustersExampleDefault", "ReadyDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "default"},
			metrics:   metrics.MetricsSetTelemetry,
		},
		{
			name:      "When an existing deployment is stale, it should update its configuration",
			inputDirs: []string{"HostedControlPlaneClustersExampleDefault", "ReadyDependencies", "DeploymentClustersExampleIngressOperator", "HostedControlPlaneClustersExampleAzure"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "default"},
			metrics:   metrics.MetricsSetTelemetry,
		},
		{
			name:      "When the component already exists, it should patch its status",
			inputDirs: []string{"HostedControlPlaneClustersExampleDefault", "ReadyDependencies", "ControlPlaneComponentClustersExampleIngressOperator"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "default"},
			metrics:   metrics.MetricsSetTelemetry,
		},
		{
			name:      "When the ingress deployment is ready, it should patch component status to available and rollout complete",
			inputDirs: []string{"HostedControlPlaneClustersExampleDefault", "ReadyDependencies", "ControlPlaneComponentClustersExampleIngressOperator", "ReadyIngressOperator"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "default"},
			metrics:   metrics.MetricsSetTelemetry,
		},
		{
			name:                   "When the signer is missing, it should report an error and avoid creating the deployment",
			inputDirs:              []string{"HostedControlPlaneClustersExampleDefault", "ReadyDependencies"},
			hcpKey:                 client.ObjectKey{Namespace: "clusters-example", Name: "default"},
			signCertificates:       true,
			expectedReconcileError: "failed to get cluster-signer-ca secret",
			metrics:                metrics.MetricsSetTelemetry,
		},
		{
			name:      "When FIPS is enabled, it should configure the ingress deployment",
			inputDirs: []string{"HostedControlPlaneClustersExampleFIPS", "ReadyDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "fips"},
			metrics:   metrics.MetricsSetTelemetry,
		},
		{
			name:      "When Azure uses workload identities, it should omit managed identity resources",
			inputDirs: []string{"HostedControlPlaneClustersExampleAzure", "ReadyDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "azure"},
			metrics:   metrics.MetricsSetTelemetry,
		},
		{
			name:      "When Azure uses managed identities, it should configure the credential mount and provider",
			inputDirs: []string{"HostedControlPlaneClustersExampleManagedAzure", "ReadyDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "managed-azure"},
			metrics:   metrics.MetricsSetTelemetry,
		},
		{
			name:      "When FIPS and managed identities are enabled, it should configure both",
			inputDirs: []string{"HostedControlPlaneClustersExampleFIPSManagedAzure", "ReadyDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "fips-managed-azure"},
			metrics:   metrics.MetricsSetTelemetry,
		},
		{
			name:      "When all metrics are requested, it should retain metrics and attach the cluster ID",
			inputDirs: []string{"HostedControlPlaneClustersExampleClusterID", "ReadyDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "cluster-id"},
			metrics:   metrics.MetricsSetAll,
		},
		{
			name:      "When SRE metrics are requested without overrides, it should omit the telemetry filter",
			inputDirs: []string{"HostedControlPlaneClustersExampleDefault", "ReadyDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "default"},
			metrics:   metrics.MetricsSetSRE,
		},
		{
			name:      "When ingress is disabled and absent, it should make no mutations",
			inputDirs: []string{"HostedControlPlaneClustersExampleIngressDisabled", "ReadyDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "ingress-disabled"},
		},
		{
			name:      "When a dependency is missing, it should only report component status",
			inputDirs: []string{"HostedControlPlaneClustersExampleDefault", "MissingDependencies"},
			hcpKey:    client.ObjectKey{Namespace: "clusters-example", Name: "default"},
		},
		{
			name:                   "When dependency input is malformed, it should return an error without mutations",
			inputDirs:              []string{"HostedControlPlaneClustersExampleDefault", "MalformedDependencies"},
			hcpKey:                 client.ObjectKey{Namespace: "clusters-example", Name: "default"},
			expectedReconcileError: "failed checking for dependencies availability",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			managementClusterStartingState := loadInputManifests(t, tt.inputDirs)
			managementClusterClient, recorder := newMutationClient(t, managementClusterStartingState)
			hcp := &hyperv1.HostedControlPlane{}
			require.NoError(t, managementClusterClient.Get(t.Context(), tt.hcpKey, hcp))
			cpContext := component.ControlPlaneContext{
				Context:                  manifestclient.WithControllerInstanceNameFromContext(t.Context(), ComponentName),
				Client:                   managementClusterClient,
				HCP:                      hcp,
				ApplyProvider:            upsert.NewApplyProvider(false),
				ReleaseImageProvider:     testutil.FakeImageProvider(testutil.WithVersion("4.21.0")),
				UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("4.21.1")),
				MetricsSet:               tt.metrics,
				SkipCertificateSigning:   !tt.signCertificates,
			}
			reconcileError := NewComponent().Reconcile(cpContext)
			actualMutations := recorder.GetMutations().AllRequests()
			compareMutations(t, managementClusterClient.RESTMapper(), actualMutations)
			if tt.expectedReconcileError != "" {
				require.ErrorContains(t, reconcileError, tt.expectedReconcileError)
			} else {
				require.NoError(t, reconcileError)
			}
		})
	}
}

// loadInputManifests combines logical input units using manifestclient's
// must-gather directory layout. Paths must be distinct across units: composing
// directories never silently replaces a previously loaded manifest.
func loadInputManifests(t *testing.T, directories []string) fstest.MapFS {
	t.Helper()
	managementClusterStartingState := fstest.MapFS{}
	for _, directory := range directories {
		input := os.DirFS(filepath.Join("testdata", "inputs", directory))
		err := fs.WalkDir(input, ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			require.NotContains(t, managementClusterStartingState, path, "duplicate manifest path in input directory %s", directory)
			data, err := fs.ReadFile(input, path)
			if err != nil {
				return err
			}
			managementClusterStartingState[path] = &fstest.MapFile{Data: data}
			return nil
		})
		require.NoError(t, err, "load input directory %s", directory)
	}
	return managementClusterStartingState
}

// newMutationClient uses a real controller-runtime REST client with library-go's
// fake HTTP transport. Explicit discovery covers the CRDs absent from library-go's
// default discovery snapshot and keeps these tests independent of a live API.
func newMutationClient(t *testing.T, managementClusterStartingState fstest.MapFS) (client.Client, manifestclient.MutationTrackingClient) {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	discovery := discoveryv2.APIGroupDiscoveryList{TypeMeta: metav1.TypeMeta{APIVersion: "apidiscovery.k8s.io/v2", Kind: "APIGroupDiscoveryList"}}
	groupIndexes := map[string]int{}
	for _, resource := range []struct{ group, version, kind, plural string }{
		{"", "v1", "Secret", "secrets"},
		{"", "v1", "ConfigMap", "configmaps"},
		{"apps", "v1", "Deployment", "deployments"},
		{"hypershift.openshift.io", "v1beta1", "ControlPlaneComponent", "controlplanecomponents"},
		{"hypershift.openshift.io", "v1beta1", "HostedControlPlane", "hostedcontrolplanes"},
		{"monitoring.coreos.com", "v1", "PodMonitor", "podmonitors"},
		{"secrets-store.csi.x-k8s.io", "v1", "SecretProviderClass", "secretproviderclasses"},
	} {
		gv := schema.GroupVersion{Group: resource.group, Version: resource.version}
		mapper.AddSpecific(gv.WithKind(resource.kind), gv.WithResource(resource.plural), gv.WithResource(resource.plural), meta.RESTScopeNamespace)
		groupIndex, exists := groupIndexes[resource.group]
		if !exists {
			groupIndex = len(discovery.Items)
			groupIndexes[resource.group] = groupIndex
			discovery.Items = append(discovery.Items, discoveryv2.APIGroupDiscovery{
				ObjectMeta: metav1.ObjectMeta{Name: resource.group},
				Versions:   []discoveryv2.APIVersionDiscovery{{Version: resource.version}},
			})
		}
		version := &discovery.Items[groupIndex].Versions[0]
		version.Resources = append(version.Resources, discoveryv2.APIResourceDiscovery{
			Resource: resource.plural, Scope: discoveryv2.ScopeNamespace,
			ResponseKind: &metav1.GroupVersionKind{Group: resource.group, Version: resource.version, Kind: resource.kind},
		})
	}
	data, err := json.Marshal(discovery)
	require.NoError(t, err)
	managementClusterStartingState["aggregated-discovery-apis.yaml"] = &fstest.MapFile{Data: data}
	managementClusterStartingState["aggregated-discovery-api.yaml"] = &fstest.MapFile{Data: data}
	recorder := manifestclient.NewTestingHTTPClient(managementClusterStartingState)
	managementClusterClient, err := client.New(manifestclient.RecommendedRESTConfig(), client.Options{Scheme: api.Scheme, Mapper: mapper, HTTPClient: recorder.GetHTTPClient()})
	require.NoError(t, err)
	return managementClusterClient, recorder
}

// compareMutations snapshots both request identity and payload, including writes
// to status. Request ordering is ignored; duplicate mutations are preserved.
// Only wall-clock condition timestamps are normalized within request bodies.
func compareMutations(t *testing.T, mapper meta.RESTMapper, requests []manifestclient.SerializedRequestish) {
	t.Helper()
	type mutation struct {
		manifestclient.ActionMetadata `json:",inline"`
		Body                          map[string]interface{} `json:"body"`
		Options                       map[string]interface{} `json:"options,omitempty"`
		sortKey                       string
		filenamePrefix                string
	}
	output := []mutation{}
	for _, item := range requests {
		request := item.GetSerializedRequest()
		entry := mutation{ActionMetadata: request.ActionMetadata}
		// Status patches have no kind in their body, so resolve it from the GVR.
		kind, err := mapper.KindFor(request.ResourceType)
		require.NoError(t, err)
		entry.filenamePrefix = kind.Kind + mutationFilenamePart(request.Namespace) + mutationFilenamePart(request.Name) + "_" + string(request.Action)
		require.NoError(t, yaml.Unmarshal(request.Body, &entry.Body))
		if len(request.Options) > 0 {
			require.NoError(t, yaml.Unmarshal(request.Options, &entry.Options))
		}
		if request.ResourceType.Resource == "controlplanecomponents" {
			if status, ok := entry.Body["status"].(map[string]interface{}); ok {
				if conditions, ok := status["conditions"].([]interface{}); ok {
					for _, condition := range conditions {
						delete(condition.(map[string]interface{}), "lastTransitionTime")
					}
				}
			}
		}
		// Canonical JSON includes the full normalized request, so multiple writes
		// to the same resource can occur in any order without hiding differences.
		key, err := json.Marshal(entry)
		require.NoError(t, err)
		entry.sortKey = string(key)
		output = append(output, entry)
	}
	sort.Slice(output, func(i, j int) bool { return output[i].sortKey < output[j].sortKey })
	actual := make([]mutationFile, 0, len(output))
	for _, entry := range output {
		data, err := yaml.Marshal(entry)
		require.NoError(t, err)
		actual = append(actual, mutationFile{prefix: entry.filenamePrefix, data: data})
	}
	require.NoError(t, compareMutationFiles(filepath.Join("testdata", t.Name()), actual, os.Getenv("UPDATE") != ""))
}

// mutationFilenamePart turns Kubernetes names into the PascalCase segments used
// by KindNamespaceName fixture filenames (ingress-operator -> IngressOperator).
func mutationFilenamePart(value string) string {
	var result strings.Builder
	for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == '-' || r == '.' }) {
		result.WriteString(strings.ToUpper(part[:1]))
		result.WriteString(part[1:])
	}
	return result.String()
}
