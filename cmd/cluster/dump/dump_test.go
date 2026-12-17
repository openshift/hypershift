package dump

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/cmd/util"
	hyperapi "github.com/openshift/hypershift/support/api"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clientgotesting "k8s.io/client-go/testing"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiazure "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	"github.com/go-logr/logr"
)

func TestDumpOptionsManagementClient(t *testing.T) {
	defaultClient := crfake.NewClientBuilder().WithScheme(hyperapi.Scheme).Build()
	impersonatedClient := crfake.NewClientBuilder().WithScheme(hyperapi.Scheme).Build()

	t.Run("When an injected client is provided without impersonation, it should reuse the client", func(t *testing.T) {
		opts := &DumpOptions{Client: defaultClient}
		got, err := opts.managementClient()
		NewWithT(t).Expect(err).NotTo(HaveOccurred())
		NewWithT(t).Expect(got).To(BeIdenticalTo(defaultClient))
	})
	t.Run("When impersonation is requested, it should use the impersonated client", func(t *testing.T) {
		opts := &DumpOptions{
			Client:        defaultClient,
			ImpersonateAs: "test-user",
			Kubeconfig:    "/tmp/management-kubeconfig",
			ClientProvider: &util.ClientProvider{ImpersonatedClient: func(kubeconfig, user string) (client.Client, error) {
				if kubeconfig != "/tmp/management-kubeconfig" {
					return nil, errors.New("unexpected kubeconfig path")
				}
				if user != "test-user" {
					return nil, errors.New("unexpected user")
				}
				return impersonatedClient, nil
			}},
		}
		got, err := opts.managementClient()
		NewWithT(t).Expect(err).NotTo(HaveOccurred())
		NewWithT(t).Expect(got).To(BeIdenticalTo(impersonatedClient))
	})
	t.Run("When no client provider is configured, it should return an error", func(t *testing.T) {
		_, err := (&DumpOptions{}).managementClient()
		NewWithT(t).Expect(err).To(HaveOccurred())
	})
	t.Run("When the provider returns an error, it should propagate the error", func(t *testing.T) {
		_, err := (&DumpOptions{ClientProvider: &util.ClientProvider{
			ControllerRuntimeClient: func(string) (client.Client, error) {
				return nil, errors.New("client unavailable")
			},
		}}).managementClient()
		NewWithT(t).Expect(err).To(MatchError("client unavailable"))
	})
}

func TestDumpOptionsManagementConfig(t *testing.T) {
	expectedConfig := &rest.Config{Host: "https://management.example"}
	t.Run("When a provider is configured, it should request the configured kubeconfig", func(t *testing.T) {
		opts := &DumpOptions{
			Kubeconfig: "/tmp/management-kubeconfig",
			ClientProvider: &util.ClientProvider{Config: func(path string) (*rest.Config, error) {
				if path != "/tmp/management-kubeconfig" {
					return nil, errors.New("unexpected kubeconfig path")
				}
				return expectedConfig, nil
			}},
		}
		got, err := opts.managementConfig()
		NewWithT(t).Expect(err).NotTo(HaveOccurred())
		NewWithT(t).Expect(got).To(BeIdenticalTo(expectedConfig))
	})
	t.Run("When no client provider is configured, it should return an error", func(t *testing.T) {
		_, err := (&DumpOptions{}).managementConfig()
		NewWithT(t).Expect(err).To(HaveOccurred())
	})
}

func TestDumpClusterWithRetry(t *testing.T) {
	t.Run("When context is already canceled, it should return an error without retrying", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancel() // cancel immediately so the ctx.Done() path is taken

		// Clear PATH so DumpCluster cannot find the oc binary and returns
		// an error on every attempt, which lets us exercise the ctx.Done()
		// select branch in the retry loop.
		t.Setenv("PATH", "")

		opts := &DumpOptions{
			Namespace:   "test-ns",
			Name:        "test-cluster",
			ArtifactDir: t.TempDir(),
			Log:         logr.Discard(),
		}

		err := DumpClusterWithRetry(ctx, opts)
		if err == nil {
			t.Fatal("expected an error when context is canceled, got nil")
		}
	})
}

func TestDumpCluster(t *testing.T) {
	t.Run("When Azure options are absent, it should skip Azure diagnostics setup", func(t *testing.T) {
		g := NewWithT(t)
		t.Setenv("PATH", "")
		clientCalls := 0
		opts := &DumpOptions{
			Log: logr.Discard(),
			ClientProvider: &util.ClientProvider{ControllerRuntimeClient: func(string) (client.Client, error) {
				clientCalls++
				return crfake.NewClientBuilder().WithScheme(hyperapi.Scheme).Build(), nil
			}},
		}

		g.Expect(DumpCluster(t.Context(), opts)).To(MatchError("cannot find oc command"))
		g.Expect(clientCalls).To(BeZero(), "Azure diagnostics should not run without Azure options")
	})

	t.Run("When Azure diagnostics setup fails, it should continue with the general dump", func(t *testing.T) {
		g := NewWithT(t)
		t.Setenv("PATH", "")
		clientCalls := 0
		opts := &DumpOptions{
			Namespace:   "clusters",
			Name:        "hc",
			ArtifactDir: t.TempDir(),
			Azure:       &AzureDumpOptions{},
			Log:         logr.Discard(),
			ClientProvider: &util.ClientProvider{ControllerRuntimeClient: func(string) (client.Client, error) {
				clientCalls++
				return crfake.NewClientBuilder().WithScheme(hyperapi.Scheme).Build(), nil
			}},
		}

		g.Expect(DumpCluster(t.Context(), opts)).To(MatchError("cannot find oc command"))
		g.Expect(clientCalls).To(Equal(1), "Azure diagnostics should run before the general dump")
	})

	t.Run("When dumping the management cluster, it should request ServiceAccounts in every dumped namespace and keep their annotations", func(t *testing.T) {
		g := NewWithT(t)
		recordFile := installFakeOC(t)
		// Keep shared ingress disabled so the dumped namespace set is deterministic.
		t.Setenv("MANAGED_SERVICE", "")
		server := newNotFoundDiscoveryServer(t)

		hostedCluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "example"},
			Spec:       hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.NonePlatform}},
		}
		artifactDir := t.TempDir()
		opts := &DumpOptions{
			Namespace:   "clusters",
			Name:        "example",
			ArtifactDir: artifactDir,
			Log:         logr.Discard(),
			Client:      crfake.NewClientBuilder().WithScheme(hyperapi.Scheme).WithObjects(hostedCluster).Build(),
			ClientProvider: &util.ClientProvider{Config: func(string) (*rest.Config, error) {
				return &rest.Config{Host: server.URL}, nil
			}},
		}

		g.Expect(DumpCluster(t.Context(), opts)).To(Succeed())

		var serviceAccountNamespaces []string
		for _, call := range inspectCalls(t, recordFile) {
			g.Expect(call.resources).NotTo(ContainElement("secret"), "the dump must not collect Secrets referenced by ServiceAccounts")
			if countOf(call.resources, "serviceaccount") == 0 {
				continue
			}
			g.Expect(countOf(call.resources, "serviceaccount")).To(Equal(1))
			serviceAccountNamespaces = append(serviceAccountNamespaces, call.namespace)
		}
		g.Expect(serviceAccountNamespaces).To(Equal([]string{"clusters-example", "clusters", "hypershift"}))

		for _, namespace := range serviceAccountNamespaces {
			expectSyntheticServiceAccountArtifact(t, artifactDir, namespace)
		}
	})
}

func TestIsResourceRegistered(t *testing.T) {
	dummyGroup := "dummy.group.io"
	dummyVersion := "v2beta3"
	dummyKind := "machinedeployment"

	fakeDiscoveryClient := &fakediscovery.FakeDiscovery{
		Fake: &clientgotesting.Fake{
			Resources: []*metav1.APIResourceList{
				{
					GroupVersion: fmt.Sprintf("%s/%s", dummyGroup, dummyVersion),
					APIResources: []metav1.APIResource{
						{
							Kind: dummyKind,
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name        string
		gvk         schema.GroupVersionKind
		expected    bool
		expectError bool
	}{
		{
			name:        "When group version is not found, it should return false",
			gvk:         schema.GroupVersionKind{Group: "non.existing.group.io", Version: dummyVersion, Kind: dummyKind},
			expected:    false,
			expectError: false,
		},
		{
			name:        "When group version is found but kind is not found, it should return false",
			gvk:         schema.GroupVersionKind{Group: dummyGroup, Version: dummyVersion, Kind: "non-existing-kind"},
			expected:    false,
			expectError: false,
		},
		{
			name:        "When group version kind is found, it should return true",
			gvk:         schema.GroupVersionKind{Group: dummyGroup, Version: dummyVersion, Kind: dummyKind},
			expected:    true,
			expectError: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := isResourceRegistered(fakeDiscoveryClient, test.gvk)
			if result != test.expected {
				t.Errorf("expected %v, got %v", test.expected, result)
			}
			if (err != nil) != test.expectError {
				t.Errorf("expected error: %v, got error: %v", test.expectError, err)
			}
		})
	}
}

func TestPlatformSpecificResources(t *testing.T) {
	tests := []struct {
		name     string
		platform hyperv1.PlatformType
		want     []string
	}{
		{
			name:     "When platform is AWS, it should return AWS infrastructure resources",
			platform: hyperv1.AWSPlatform,
			want: []string{
				"awsmachine.infrastructure.cluster.x-k8s.io",
				"awsmachinetemplate.infrastructure.cluster.x-k8s.io",
				"awscluster.infrastructure.cluster.x-k8s.io",
				"awsendpointservice.hypershift.openshift.io",
			},
		},
		{
			name:     "When platform is Azure, it should return Azure infrastructure resources",
			platform: hyperv1.AzurePlatform,
			want: []string{
				"azurecluster.infrastructure.cluster.x-k8s.io",
				"azureclusteridentity.infrastructure.cluster.x-k8s.io",
				"azuremachine.infrastructure.cluster.x-k8s.io",
				"azuremachinetemplate.infrastructure.cluster.x-k8s.io",
			},
		},
		{
			name:     "When platform is GCP, it should return GCP infrastructure resources",
			platform: hyperv1.GCPPlatform,
			want: []string{
				"gcpcluster.infrastructure.cluster.x-k8s.io",
				"gcpmachine.infrastructure.cluster.x-k8s.io",
				"gcpmachinetemplate.infrastructure.cluster.x-k8s.io",
			},
		},
		{
			name:     "When platform is IBMCloud, it should return IBM VPC infrastructure resources",
			platform: hyperv1.IBMCloudPlatform,
			want: []string{
				"ibmvpccluster.infrastructure.cluster.x-k8s.io",
				"ibmvpcmachine.infrastructure.cluster.x-k8s.io",
				"ibmvpcmachinetemplate.infrastructure.cluster.x-k8s.io",
			},
		},
		{
			name:     "When platform is PowerVS, it should return PowerVS infrastructure resources",
			platform: hyperv1.PowerVSPlatform,
			want: []string{
				"ibmpowervscluster.infrastructure.cluster.x-k8s.io",
				"ibmpowervsimage.infrastructure.cluster.x-k8s.io",
				"ibmpowervsmachine.infrastructure.cluster.x-k8s.io",
				"ibmpowervsmachinetemplate.infrastructure.cluster.x-k8s.io",
			},
		},
		{
			name:     "When platform is OpenStack, it should return OpenStack infrastructure resources",
			platform: hyperv1.OpenStackPlatform,
			want: []string{
				"openstackserver.infrastructure.cluster.x-k8s.io",
				"openstackcluster.infrastructure.cluster.x-k8s.io",
				"openstackmachine.infrastructure.cluster.x-k8s.io",
				"openstackmachinetemplate.infrastructure.cluster.x-k8s.io",
				"image.openstack.k-orc.cloud",
			},
		},
		{
			name:     "When platform is Agent, it should return Agent infrastructure resources",
			platform: hyperv1.AgentPlatform,
			want: []string{
				"agentmachine.capi-provider.agent-install.openshift.io",
				"agentmachinetemplate.capi-provider.agent-install.openshift.io",
				"agentcluster.capi-provider.agent-install.openshift.io",
			},
		},
		{
			name:     "When platform is KubeVirt, it should return KubeVirt infrastructure resources",
			platform: hyperv1.KubevirtPlatform,
			want: []string{
				"kubevirtmachine.infrastructure.cluster.x-k8s.io",
				"kubevirtmachinetemplate.infrastructure.cluster.x-k8s.io",
				"kubevirtcluster.infrastructure.cluster.x-k8s.io",
			},
		},
		{
			name:     "When platform is None, it should return no infrastructure resources",
			platform: hyperv1.NonePlatform,
			want:     []string{},
		},
		{
			name:     "When platform is unknown, it should return all platform infrastructure resources",
			platform: hyperv1.PlatformType(""),
			want: []string{
				"awsmachine.infrastructure.cluster.x-k8s.io",
				"awsmachinetemplate.infrastructure.cluster.x-k8s.io",
				"awscluster.infrastructure.cluster.x-k8s.io",
				"awsendpointservice.hypershift.openshift.io",
				"azurecluster.infrastructure.cluster.x-k8s.io",
				"azureclusteridentity.infrastructure.cluster.x-k8s.io",
				"azuremachine.infrastructure.cluster.x-k8s.io",
				"azuremachinetemplate.infrastructure.cluster.x-k8s.io",
				"gcpcluster.infrastructure.cluster.x-k8s.io",
				"gcpmachine.infrastructure.cluster.x-k8s.io",
				"gcpmachinetemplate.infrastructure.cluster.x-k8s.io",
				"ibmvpccluster.infrastructure.cluster.x-k8s.io",
				"ibmvpcmachine.infrastructure.cluster.x-k8s.io",
				"ibmvpcmachinetemplate.infrastructure.cluster.x-k8s.io",
				"ibmpowervscluster.infrastructure.cluster.x-k8s.io",
				"ibmpowervsimage.infrastructure.cluster.x-k8s.io",
				"ibmpowervsmachine.infrastructure.cluster.x-k8s.io",
				"ibmpowervsmachinetemplate.infrastructure.cluster.x-k8s.io",
				"openstackserver.infrastructure.cluster.x-k8s.io",
				"openstackcluster.infrastructure.cluster.x-k8s.io",
				"openstackmachine.infrastructure.cluster.x-k8s.io",
				"openstackmachinetemplate.infrastructure.cluster.x-k8s.io",
				"image.openstack.k-orc.cloud",
				"agentmachine.capi-provider.agent-install.openshift.io",
				"agentmachinetemplate.capi-provider.agent-install.openshift.io",
				"agentcluster.capi-provider.agent-install.openshift.io",
				"kubevirtmachine.infrastructure.cluster.x-k8s.io",
				"kubevirtmachinetemplate.infrastructure.cluster.x-k8s.io",
				"kubevirtcluster.infrastructure.cluster.x-k8s.io",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := resourceTypes(platformSpecificResources(test.platform))
			if fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Fatalf("expected resource types %v, got %v", test.want, got)
			}
		})
	}
}

func TestFilterRegisteredResources(t *testing.T) {
	t.Run("When candidates mix registered and unregistered resources, it should keep only the registered ones", func(t *testing.T) {
		c := crfake.NewClientBuilder().WithScheme(hyperapi.Scheme).Build()

		// Resources the (fake) management cluster reports as registered.
		fakeDiscoveryClient := &fakediscovery.FakeDiscovery{
			Fake: &clientgotesting.Fake{
				Resources: discoveryResourcesFor(t, c, []client.Object{
					&capiaws.AWSMachine{},
					&capiaws.AWSCluster{},
				}),
			},
		}

		candidates := []client.Object{
			&capiaws.AWSMachine{},         // registered
			&capiaws.AWSMachineTemplate{}, // not registered
			&capiaws.AWSCluster{},         // registered
			&hyperv1.AWSEndpointService{}, // not registered
			&capiazure.AzureCluster{},     // registered on a different platform, absent here
		}

		got, err := filterRegisteredResources(c, fakeDiscoveryClient, candidates)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		want := []string{
			"awsmachine.infrastructure.cluster.x-k8s.io",
			"awscluster.infrastructure.cluster.x-k8s.io",
		}
		if fmt.Sprint(resourceTypes(got)) != fmt.Sprint(want) {
			t.Fatalf("expected registered resource types %v, got %v", want, resourceTypes(got))
		}
	})
}

func TestBuildDumpResourceList(t *testing.T) {
	t.Run("When the hosted cluster has a platform, it should include base and registered platform/optional resources and exclude unregistered and other-platform resources", func(t *testing.T) {
		hostedCluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "example"},
			Spec:       hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
		}
		c := crfake.NewClientBuilder().WithScheme(hyperapi.Scheme).WithObjects(hostedCluster).Build()

		// AzureCluster is registered on the (fake) management cluster but must
		// still be excluded because the hosted cluster is AWS. AWSMachine and
		// ControlPlaneComponent are registered and should be kept.
		fakeDiscoveryClient := &fakediscovery.FakeDiscovery{
			Fake: &clientgotesting.Fake{
				Resources: discoveryResourcesFor(t, c, []client.Object{
					&capiaws.AWSMachine{},
					&capiazure.AzureCluster{},
					&hyperv1.ControlPlaneComponent{},
				}),
			},
		}

		opts := &DumpOptions{Namespace: "clusters", Name: "example", Log: logr.Discard()}
		got, err := buildDumpResourceList(context.Background(), c, fakeDiscoveryClient, opts, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// coreResources and capiCoreResources are always included; the
		// control-plane resources are always included; then only the registered
		// platform/optional resources are appended.
		want := append([]string{}, resourceTypes(coreResources)...)
		want = append(want, resourceTypes(capiCoreResources)...)
		want = append(want,
			"hostedcontrolplane.hypershift.openshift.io",    // control-plane, always included
			"poddisruptionbudget.policy",                    // control-plane, always included
			"networkpolicy.networking.k8s.io",               // control-plane, always included
			"awsmachine.infrastructure.cluster.x-k8s.io",    // AWS platform, registered
			"controlplanecomponent.hypershift.openshift.io", // feature-gated, registered
		)
		if fmt.Sprint(resourceTypes(got)) != fmt.Sprint(want) {
			t.Fatalf("expected resource types %v, got %v", want, resourceTypes(got))
		}
		// want is derived from coreResources, so assert ServiceAccount explicitly.
		NewWithT(t).Expect(resourceTypes(got)).To(ContainElement("serviceaccount"))
	})

	t.Run("When no optional or platform resources are registered, it should still include ServiceAccount from the core resources", func(t *testing.T) {
		g := NewWithT(t)
		hostedCluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "example"},
			Spec:       hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.NonePlatform}},
		}
		c := crfake.NewClientBuilder().WithScheme(hyperapi.Scheme).WithObjects(hostedCluster).Build()
		fakeDiscoveryClient := &fakediscovery.FakeDiscovery{Fake: &clientgotesting.Fake{}}

		opts := &DumpOptions{Namespace: "clusters", Name: "example", Log: logr.Discard()}
		got, err := buildDumpResourceList(context.Background(), c, fakeDiscoveryClient, opts, false)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(countOf(resourceTypes(got), "serviceaccount")).To(Equal(1))
	})
}

func TestResourceTypes(t *testing.T) {
	t.Run("When given the core resources, it should include the core serviceaccount type", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(resourceTypes(coreResources)).To(Equal([]string{
			"daemonset.apps",
			"deployment.apps",
			"replicaset.apps",
			"statefulset.apps",
			"job.batch",
			"cronjob.batch",
			"configmap",
			"endpoints",
			"event",
			"persistentvolumeclaim",
			"pod",
			"replicationcontroller",
			"service",
			"serviceaccount",
		}))
	})

	t.Run("When given the KubeVirt external infra resources, it should include serviceaccount alongside KubeVirt types", func(t *testing.T) {
		g := NewWithT(t)
		got := strings.Split(kvExtResourcesList, ",")
		g.Expect(countOf(got, "serviceaccount")).To(Equal(1))
		g.Expect(got).To(ContainElements(
			"datavolume.cdi.kubevirt.io",
			"virtualmachine.kubevirt.io",
			"virtualmachineinstance.kubevirt.io",
		))
	})
}

func TestDumpGuestCluster(t *testing.T) {
	t.Run("When dumping a guest cluster, it should request ServiceAccounts cluster-wide and preserve their annotations in the artifacts", func(t *testing.T) {
		g := NewWithT(t)
		recordFile := installFakeOC(t)
		server := newNotFoundDiscoveryServer(t)
		kubeconfig := writeSyntheticKubeconfig(t, server.URL)
		destDir := t.TempDir()

		g.Expect(DumpGuestCluster(t.Context(), logr.Discard(), kubeconfig, destDir)).To(Succeed())

		calls := inspectCalls(t, recordFile)
		g.Expect(calls).To(HaveLen(1))
		call := calls[0]
		g.Expect(call.namespace).To(BeEmpty(), "the guest cluster dump must stay cluster-wide")
		g.Expect(call.destDir).To(Equal(destDir))
		g.Expect(call.kubeconfig).To(Equal(kubeconfig))
		// Karpenter types are absent because discovery reports them as not registered.
		g.Expect(call.resources).To(Equal([]string{
			"daemonset.apps",
			"deployment.apps",
			"replicaset.apps",
			"statefulset.apps",
			"job.batch",
			"cronjob.batch",
			"configmap",
			"endpoints",
			"event",
			"persistentvolumeclaim",
			"pod",
			"replicationcontroller",
			"service",
			"serviceaccount",
			"customresourcedefinition.apiextensions.k8s.io",
			"controllerrevision.apps",
			"clusteroperator.config.openshift.io",
			"namespace",
			"node",
			"persistentvolume",
			"clusterrole.rbac.authorization.k8s.io",
			"clusterrolebinding.rbac.authorization.k8s.io",
			"role.rbac.authorization.k8s.io",
			"rolebinding.rbac.authorization.k8s.io",
			"securitycontextconstraints.security.openshift.io",
			"csidriver.storage.k8s.io",
			"csinode.storage.k8s.io",
			"storageclass.storage.k8s.io",
			"volumeattachment.storage.k8s.io",
			"volumesnapshotclass.snapshot.storage.k8s.io",
			"volumesnapshotcontent.snapshot.storage.k8s.io",
			"validatingadmissionpolicy.admissionregistration.k8s.io",
			"validatingadmissionpolicybinding.admissionregistration.k8s.io",
		}))

		expectSyntheticServiceAccountArtifact(t, destDir, fakeOCDefaultNamespace)
	})
}

// discoveryResourcesFor builds fake API discovery entries for the given objects
// using the client's scheme, so filterRegisteredResources treats them as
// registered on the cluster.
func discoveryResourcesFor(t *testing.T, c client.Client, objs []client.Object) []*metav1.APIResourceList {
	t.Helper()
	byGroupVersion := map[string][]metav1.APIResource{}
	for _, obj := range objs {
		gvk, err := c.GroupVersionKindFor(obj)
		if err != nil {
			t.Fatalf("failed to get GVK for %T: %v", obj, err)
		}
		groupVersion := gvk.GroupVersion().String()
		byGroupVersion[groupVersion] = append(byGroupVersion[groupVersion], metav1.APIResource{Kind: gvk.Kind})
	}
	lists := make([]*metav1.APIResourceList, 0, len(byGroupVersion))
	for groupVersion, resources := range byGroupVersion {
		lists = append(lists, &metav1.APIResourceList{GroupVersion: groupVersion, APIResources: resources})
	}
	return lists
}

func TestNewDumpCommand(t *testing.T) {
	t.Run("When Azure credentials are specified, it should enable Azure machine diagnostics", func(t *testing.T) {
		g := NewWithT(t)
		var capturedOpts *DumpOptions
		cmd := NewDumpCommand(func(_ context.Context, opts *DumpOptions) error {
			capturedOpts = opts
			return nil
		})
		cmd.SetArgs([]string{"--artifact-dir", t.TempDir(), "--azure-creds=/azure/credentials.json"})

		g.Expect(cmd.Execute()).To(Succeed())
		g.Expect(capturedOpts).NotTo(BeNil())
		g.Expect(capturedOpts.Azure).To(Equal(&AzureDumpOptions{CredentialsFile: "/azure/credentials.json"}))
	})

	t.Run("When Azure credentials are explicitly empty, it should still enable journal collection", func(t *testing.T) {
		g := NewWithT(t)
		var capturedOpts *DumpOptions
		cmd := NewDumpCommand(func(_ context.Context, opts *DumpOptions) error {
			capturedOpts = opts
			return nil
		})
		cmd.SetArgs([]string{"--artifact-dir", t.TempDir(), "--azure-creds="})

		g.Expect(cmd.Execute()).To(Succeed())
		g.Expect(capturedOpts).NotTo(BeNil())
		g.Expect(capturedOpts.Azure).To(Equal(&AzureDumpOptions{}))
	})

	t.Run("When Azure credentials are omitted, it should leave Azure diagnostics disabled", func(t *testing.T) {
		g := NewWithT(t)
		var capturedOpts *DumpOptions
		cmd := NewDumpCommand(func(_ context.Context, opts *DumpOptions) error {
			capturedOpts = opts
			return nil
		})
		cmd.SetArgs([]string{"--artifact-dir", t.TempDir()})

		g.Expect(cmd.Execute()).To(Succeed())
		g.Expect(capturedOpts).NotTo(BeNil())
		g.Expect(capturedOpts.Azure).To(BeNil())
	})

	t.Run("When skip flags are passed, it should enable SkipManagementCluster and SkipPodLogs", func(t *testing.T) {
		g := NewWithT(t)
		var capturedOpts *DumpOptions
		cmd := NewDumpCommand(func(_ context.Context, opts *DumpOptions) error {
			capturedOpts = opts
			return nil
		})
		cmd.SetArgs([]string{"--artifact-dir", t.TempDir(), "--skip-management-cluster", "--skip-pod-logs"})

		g.Expect(cmd.Execute()).To(Succeed())
		g.Expect(capturedOpts).NotTo(BeNil())
		g.Expect(capturedOpts.SkipManagementCluster).To(BeTrue())
		g.Expect(capturedOpts.SkipPodLogs).To(BeTrue())
	})

	t.Run("When using the --dump-guest-cluster flag", func(t *testing.T) {
		tests := []struct {
			name               string
			args               []string
			isExpectingAnError bool
			isExpectingADump   bool
			expectedPolicies   []DumpGuestClusterPolicy
		}{
			{
				name:               "When the flag is not set, it should not dump the guest cluster",
				args:               []string{"--artifact-dir", "test"},
				isExpectingAnError: false,
				isExpectingADump:   false,
				expectedPolicies:   []DumpGuestClusterPolicy{},
			},
			{
				name:               "When the flag is set with no policy specified, it should dump the guest cluster with no policy",
				args:               []string{"--dump-guest-cluster", "--artifact-dir", "test"},
				isExpectingAnError: false,
				isExpectingADump:   true,
				expectedPolicies:   []DumpGuestClusterPolicy{},
			},
			{
				name:               "When the flag is set with true as a value, it should dump the guest cluster with no policy",
				args:               []string{"--dump-guest-cluster=true", "--artifact-dir", "test"},
				isExpectingAnError: false,
				isExpectingADump:   true,
				expectedPolicies:   []DumpGuestClusterPolicy{},
			},
			{
				name:               "When the flag is set with false as a value, it should not dump the guest cluster",
				args:               []string{"--dump-guest-cluster=false", "--artifact-dir", "test"},
				isExpectingAnError: false,
				isExpectingADump:   false,
				expectedPolicies:   []DumpGuestClusterPolicy{},
			},
			{
				name:               "When the deprecated --dump-guest-cluster-through-kube-service flag is set instead, it should dump the guest cluster with the direct-kube-api-service-access policy",
				args:               []string{"--dump-guest-cluster-through-kube-service", "--artifact-dir", "test"},
				isExpectingAnError: false,
				isExpectingADump:   true,
				expectedPolicies:   []DumpGuestClusterPolicy{DirectKubeApiServiceAccess},
			},
			{
				name:               "When the flag is set to direct-kube-api-service-access policy, it should dump the guest cluster with this policy only",
				args:               []string{"--dump-guest-cluster=direct-kube-api-service-access", "--artifact-dir", "test"},
				isExpectingAnError: false,
				isExpectingADump:   true,
				expectedPolicies:   []DumpGuestClusterPolicy{DirectKubeApiServiceAccess},
			},
			{
				name:               "When the flag is set with all policies, it should dump the guest cluster with these policies",
				args:               []string{"--dump-guest-cluster=direct-kube-api-service-access,fail-on-error", "--artifact-dir", "test"},
				isExpectingAnError: false,
				isExpectingADump:   true,
				expectedPolicies:   []DumpGuestClusterPolicy{DirectKubeApiServiceAccess, FailOnError},
			},
			{
				name:               "When the flag is set with an invalid policy, it should return an error",
				args:               []string{"--dump-guest-cluster=direct-kube-api-service-access,invalid-policy", "--artifact-dir", "test"},
				isExpectingAnError: true,
				isExpectingADump:   false,
				expectedPolicies:   []DumpGuestClusterPolicy{},
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				var capturedOpts *DumpOptions
				cmd := NewDumpCommand(func(ctx context.Context, opts *DumpOptions) error {
					capturedOpts = opts
					return nil
				})
				cmd.SetArgs(test.args)
				err := cmd.Execute()

				if test.isExpectingAnError {
					if err == nil {
						t.Fatal("expected an error but got none")
					}
					return
				}

				if err != nil {
					t.Fatalf("did not expect an error but got: %v", err)
				}

				if capturedOpts == nil {
					t.Fatal("expected dump callback to be called but it wasn't")
				}

				if capturedOpts.IsDumpingGuestCluster != test.isExpectingADump {
					t.Fatalf("expected IsDumpingGuestCluster to be %v but got %v", test.isExpectingADump, capturedOpts.IsDumpingGuestCluster)
				}

				if len(capturedOpts.DumpGuestClusterPolicies) != len(test.expectedPolicies) {
					t.Fatalf("expected DumpGuestClusterPolicies to have length %d but got %d", len(test.expectedPolicies), len(capturedOpts.DumpGuestClusterPolicies))
				}

				for _, policy := range test.expectedPolicies {
					if _, exists := capturedOpts.DumpGuestClusterPolicies[policy]; !exists {
						t.Fatalf("expected DumpGuestClusterPolicies to contain policy %s but it did not", policy)
					}
				}
			})
		}
	})
}

func TestOutputLogs(t *testing.T) {
	t.Run("When containers have no restarts, it should skip previous log requests, fetch restarted containers' previous logs, and invoke LogCheckers safely in parallel", func(t *testing.T) {
		g := NewWithT(t)

		pods := corev1.PodList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
			Items: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-clean", Namespace: "cp-ns"},
					Spec: corev1.PodSpec{
						InitContainers: []corev1.Container{{Name: "init-ok"}},
						Containers:     []corev1.Container{{Name: "main-ok"}, {Name: "sidecar-ok"}},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{{Name: "init-ok", RestartCount: 0}},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main-ok", RestartCount: 0},
							{Name: "sidecar-ok", RestartCount: 0},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-restarted", Namespace: "cp-ns"},
					Spec: corev1.PodSpec{
						InitContainers: []corev1.Container{{Name: "init-retried"}},
						Containers:     []corev1.Container{{Name: "main-crashed"}},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{Name: "init-retried", RestartCount: 1},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{
								Name:         "main-crashed",
								RestartCount: 0,
								LastTerminationState: corev1.ContainerState{
									Terminated: &corev1.ContainerStateTerminated{ExitCode: 1},
								},
							},
						},
					},
				},
			},
		}

		var (
			reqMu        sync.Mutex
			requestedLog []string
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/namespaces/cp-ns/pods" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(pods)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/log") {
				key := r.URL.Path + "?" + r.URL.RawQuery
				reqMu.Lock()
				requestedLog = append(requestedLog, key)
				reqMu.Unlock()
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("log-for-" + r.URL.Query().Get("container")))
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		kc, err := kubeclient.NewForConfig(&rest.Config{Host: server.URL})
		g.Expect(err).NotTo(HaveOccurred())

		artifactDir := t.TempDir()
		var checkedFiles []string
		opts := &DumpOptions{
			Log: logr.Discard(),
			LogCheckers: []LogChecker{
				// Deliberately unlocked append: outputLogs must serialize LogCheckers calls.
				func(filename string, _ []byte) {
					checkedFiles = append(checkedFiles, filepath.Base(filename))
				},
			},
		}

		outputLogs(t.Context(), logr.Discard(), kc, artifactDir, "cp-ns", opts)

		// 5 current logs + 2 previous logs (only init-retried and main-crashed).
		g.Expect(requestedLog).To(HaveLen(7))
		g.Expect(checkedFiles).To(ConsistOf(
			"pod-clean-init-ok.log",
			"pod-clean-main-ok.log",
			"pod-clean-sidecar-ok.log",
			"pod-restarted-init-retried.log",
			"pod-restarted-init-retried-previous.log",
			"pod-restarted-main-crashed.log",
			"pod-restarted-main-crashed-previous.log",
		))
	})
}

const (
	// fakeOCDefaultNamespace is the artifact namespace the fake oc uses for
	// cluster-wide (no -n) inspect calls.
	fakeOCDefaultNamespace = "synthetic-ns"

	// syntheticServiceAccountList imitates what oc adm inspect writes for
	// ServiceAccounts. All values are synthetic placeholders. The secret
	// references are names only and must be kept as-is, never dereferenced.
	syntheticServiceAccountList = `apiVersion: v1
kind: ServiceAccountList
items:
- apiVersion: v1
  kind: ServiceAccount
  metadata:
    name: synthetic-dump-sa
    namespace: __NAMESPACE__
    annotations:
      eks.amazonaws.com/role-arn: arn:aws:iam::123456789012:role/synthetic-dump-role
      azure.workload.identity/client-id: 00000000-0000-0000-0000-000000000000
      hypershift.openshift.io/synthetic-fixture: "true"
  secrets:
  - name: synthetic-dump-sa-dockercfg
  imagePullSecrets:
  - name: synthetic-dump-sa-dockercfg
`

	// fakeOCScript records every invocation, one tab-separated line per call,
	// and for adm inspect calls that request serviceaccount writes the
	// synthetic fixture using the oc adm inspect artifact layout.
	fakeOCScript = `#!/bin/sh
printf '%s\t' "$@" >> "$FAKE_OC_RECORD"
printf '\n' >> "$FAKE_OC_RECORD"
[ "$1" = "adm" ] && [ "$2" = "inspect" ] || exit 0
shift 2
dest=""
ns="` + fakeOCDefaultNamespace + `"
resources=""
while [ $# -gt 0 ]; do
  case "$1" in
    --dest-dir) dest="$2"; shift 2 ;;
    -n) ns="$2"; shift 2 ;;
    --kubeconfig|--as) shift 2 ;;
    *) resources="$1"; shift ;;
  esac
done
case ",$resources," in
  *,serviceaccount,*) ;;
  *) exit 0 ;;
esac
mkdir -p "$dest/namespaces/$ns/core"
sed "s/__NAMESPACE__/$ns/" "$FAKE_OC_FIXTURE" > "$dest/namespaces/$ns/core/serviceaccounts.yaml"
`
)

// installFakeOC puts a fake oc executable first on PATH and returns the file
// in which it records its invocations.
func installFakeOC(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake oc executable is a POSIX shell script")
	}
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "oc"), []byte(fakeOCScript), 0o755); err != nil {
		t.Fatalf("failed to write fake oc: %v", err)
	}
	fixtureFile := filepath.Join(t.TempDir(), "serviceaccounts.yaml")
	if err := os.WriteFile(fixtureFile, []byte(syntheticServiceAccountList), 0o644); err != nil {
		t.Fatalf("failed to write synthetic fixture: %v", err)
	}
	recordFile := filepath.Join(t.TempDir(), "oc-calls")
	t.Setenv("FAKE_OC_RECORD", recordFile)
	t.Setenv("FAKE_OC_FIXTURE", fixtureFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return recordFile
}

// newNotFoundDiscoveryServer returns an API server stub that answers 404 to
// every request, so discovery reports optional resources as not registered.
func newNotFoundDiscoveryServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	return server
}

// writeSyntheticKubeconfig writes a kubeconfig that points at the given server.
func writeSyntheticKubeconfig(t *testing.T, serverURL string) string {
	t.Helper()
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: synthetic
  cluster:
    server: %s
contexts:
- name: synthetic
  context:
    cluster: synthetic
    user: synthetic
current-context: synthetic
users:
- name: synthetic
  user: {}
`, serverURL)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(kubeconfig), 0o600); err != nil {
		t.Fatalf("failed to write kubeconfig: %v", err)
	}
	return path
}

// fakeOCInspectCall is one recorded oc adm inspect invocation.
type fakeOCInspectCall struct {
	namespace  string
	destDir    string
	kubeconfig string
	resources  []string
}

// inspectCalls parses the oc adm inspect invocations recorded by the fake oc.
func inspectCalls(t *testing.T, recordFile string) []fakeOCInspectCall {
	t.Helper()
	data, err := os.ReadFile(recordFile)
	if err != nil {
		t.Fatalf("failed to read fake oc record: %v", err)
	}
	var calls []fakeOCInspectCall
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		args := strings.Split(strings.TrimSuffix(line, "\t"), "\t")
		if len(args) < 2 || args[0] != "adm" || args[1] != "inspect" {
			continue
		}
		var call fakeOCInspectCall
		for i := 2; i < len(args); i++ {
			switch args[i] {
			case "--dest-dir":
				i++
				call.destDir = args[i]
			case "-n":
				i++
				call.namespace = args[i]
			case "--kubeconfig":
				i++
				call.kubeconfig = args[i]
			case "--as":
				i++
			default:
				call.resources = append(call.resources, strings.Split(args[i], ",")...)
			}
		}
		calls = append(calls, call)
	}
	return calls
}

// expectSyntheticServiceAccountArtifact asserts that the synthetic
// ServiceAccount artifact for a namespace exists and kept its metadata.
func expectSyntheticServiceAccountArtifact(t *testing.T, artifactDir, namespace string) {
	t.Helper()
	g := NewWithT(t)
	data, err := os.ReadFile(filepath.Join(artifactDir, "namespaces", namespace, "core", "serviceaccounts.yaml"))
	g.Expect(err).NotTo(HaveOccurred())

	list := &corev1.ServiceAccountList{}
	g.Expect(yaml.Unmarshal(data, list)).To(Succeed())
	g.Expect(list.Items).To(HaveLen(1))
	serviceAccount := list.Items[0]
	g.Expect(serviceAccount.Name).To(Equal("synthetic-dump-sa"))
	g.Expect(serviceAccount.Namespace).To(Equal(namespace))
	g.Expect(serviceAccount.Annotations).To(Equal(map[string]string{
		"eks.amazonaws.com/role-arn":                "arn:aws:iam::123456789012:role/synthetic-dump-role",
		"azure.workload.identity/client-id":         "00000000-0000-0000-0000-000000000000",
		"hypershift.openshift.io/synthetic-fixture": "true",
	}))
	g.Expect(serviceAccount.Secrets).To(Equal([]corev1.ObjectReference{{Name: "synthetic-dump-sa-dockercfg"}}))
	g.Expect(serviceAccount.ImagePullSecrets).To(Equal([]corev1.LocalObjectReference{{Name: "synthetic-dump-sa-dockercfg"}}))
}

// countOf returns how many times value occurs in values.
func countOf(values []string, value string) int {
	count := 0
	for _, v := range values {
		if v == value {
			count++
		}
	}
	return count
}
