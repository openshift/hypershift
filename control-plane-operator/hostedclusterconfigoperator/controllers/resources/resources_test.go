package resources

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpomanifests "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/ocm"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	ccm "github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/controllers/resources/cloudcontrollermanager/azure"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/controllers/resources/konnectivity"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/controllers/resources/manifests"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/controllers/resources/registry"
	kasconst "github.com/openshift/hypershift/pkg/kas"
	hccomanifests "github.com/openshift/hypershift/pkg/manifests/hcco"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/k8sutil"
	karpenterutil "github.com/openshift/hypershift/support/karpenter"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/releaseinfo"
	fakereleaseprovider "github.com/openshift/hypershift/support/releaseinfo/fake"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/support/util"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	configv1 "github.com/openshift/api/config/v1"
	imageapi "github.com/openshift/api/image/v1"
	openshiftcpv1 "github.com/openshift/api/openshiftcontrolplane/v1"
	operatorv1 "github.com/openshift/api/operator/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/blang/semver"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"go.uber.org/zap/zaptest"
	"golang.org/x/crypto/bcrypt"
)

type testClient struct {
	client.Client
	createCount     int
	getErrorCount   int
	randomGetErrors bool
}

var randomSource = rand.New(rand.NewSource(time.Now().UnixNano()))

func (c *testClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.createCount++
	return c.Client.Create(ctx, obj, opts...)
}

var initialObjects = []client.Object{
	globalconfig.IngressConfig(),
	globalconfig.ImageConfig(),
	globalconfig.ProjectConfig(),
	globalconfig.BuildConfig(),
	globalconfig.ProxyConfig(),
	// Use a valid bcrypt hash of "test" (matching fakeKubeadminPasswordSecret) so the
	// CompareHashAndPassword check passes and avoids re-hashing on every reconcile.
	// MinCost keeps the tests fast (~0.1s vs ~4s with DefaultCost, ~10x worse with -race).
	&corev1.Secret{
		ObjectMeta: manifests.KubeadminPasswordHashSecret().ObjectMeta,
		Data: map[string][]byte{
			"kubeadmin": func() []byte {
				h, _ := bcrypt.GenerateFromPassword([]byte("test"), bcrypt.MinCost)
				return h
			}(),
		},
	},
	manifests.NodeTuningClusterOperator(),
	manifests.NamespaceKubeSystem(),
	manifests.OpenShiftUserCABundle(),
	&configv1.ClusterVersion{ObjectMeta: metav1.ObjectMeta{Name: "version"}},
	manifests.ValidatingAdmissionPolicy(kasconst.AdmissionPolicyNameConfig),
	manifests.ValidatingAdmissionPolicy(kasconst.AdmissionPolicyNameMirror),
	manifests.ValidatingAdmissionPolicy(kasconst.AdmissionPolicyNameICSP),
	manifests.ValidatingAdmissionPolicy(kasconst.AdmissionPolicyNameInfra),
	manifests.ValidatingAdmissionPolicy(kasconst.AdmissionPolicyNameNTOMirroredConfigs),
	manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", kasconst.AdmissionPolicyNameConfig)),
	manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", kasconst.AdmissionPolicyNameMirror)),
	manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", kasconst.AdmissionPolicyNameICSP)),
	manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", kasconst.AdmissionPolicyNameInfra)),
	manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", kasconst.AdmissionPolicyNameNTOMirroredConfigs)),
	manifests.ValidatingAdmissionPolicy(kasconst.AdmissionPolicyNameRBAC),
	manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", kasconst.AdmissionPolicyNameRBAC)),

	&operatorsv1alpha1.CatalogSource{ObjectMeta: metav1.ObjectMeta{Name: "redhat-marketplace", Namespace: "openshift-marketplace"}},
	fakeOperatorHub(),
	manifests.KASConnectionCheckerDeployment(),
	manifests.KASConnectionCheckerServiceAccount(),
	manifests.MetricsForwarderDeployment(),
	manifests.MetricsForwarderConfigMap(),
	manifests.MetricsForwarderServingCA(),
	manifests.MetricsForwarderPodMonitor(),
}

func shouldNotError(key client.ObjectKey) bool {
	for _, o := range initialObjects {
		if client.ObjectKeyFromObject(o).String() == key.String() {
			return true
		}
	}
	return false
}

func (c *testClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.randomGetErrors && !shouldNotError(key) {
		if randomSource.Int()%3 == 0 {
			c.getErrorCount++
			return fmt.Errorf("random error")
		}
	}
	return c.Client.Get(ctx, key, obj)
}

var cpObjects = []client.Object{
	fakeHCP(),
	fakeIngressCert(),
	fakePullSecret(),
	fakeControlPlaneKonnectivityCAConfigMap(),
	fakeKonnectivityAgentSecret(),
	fakeRootCASecret(),
	fakeOpenShiftAPIServerService(),
	fakeOpenShiftOAuthAPIServerService(),
	fakeKubeadminPasswordSecret(),
	fakeOAuthMasterCABundle(),
	fakePackageServerService(),
}

func cpObjectsWithControlPlaneReleaseImage(image string) []client.Object {
	objects := append([]client.Object{}, cpObjects...)
	hcp := fakeHCP()
	hcp.Spec.ControlPlaneReleaseImage = &image
	objects[0] = hcp
	return objects
}

// TestReconcileErrorHandling verifies that the reconcile loop proceeds when
// errors occur.  The test uses a fake  client with a specific list of initial
// objects in order to establish a baseline number of expected client create
// calls.  Then, the test runs the reconcile loop another 100 times starting
// with the same list of initial objects each time but with the test client
// configured to inject random errors in response to client get calls; to pass
// the test, the reconcile loop must make a number of client create calls equal
// to the baseline plus the number of injected errors, the assumption being that
// each client get corresponds to a client create and that a failed get will
// prevent the corresponding client create call from being made.
//
// To prevent false positives in this test, any object for which the reconcile
// loop makes a client get call without a corresponding client create call must
// be included in the list of initial objects.  Error injection is suppressed
// for the initial objects.
func TestReconcileErrorHandling(t *testing.T) {
	// get initial number of creates with no get errors
	imageMetaDataProvider := fakeimagemetadataprovider.FakeRegistryClientImageMetadataProviderHCCO{}
	ctx := logr.NewContext(context.Background(), zapr.NewLogger(zaptest.NewLogger(t)))
	errorExceptions := []string{
		"global pull secret syncer signaled to shutdown",
	}
	cpReleaseImage := "quay.io/openshift-release-dev/ocp-release:5.1.0-x86_64"
	cpObjects := cpObjectsWithControlPlaneReleaseImage(cpReleaseImage)

	var totalCreates int
	{
		fakeClient := &testClient{
			Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(initialObjects...).WithStatusSubresource(&configv1.Infrastructure{}).Build(),
		}
		uncachedClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects().Build()

		r := &reconciler{
			client:                 fakeClient,
			uncachedClient:         uncachedClient,
			CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			platformType:           hyperv1.NonePlatform,
			clusterSignerCA:        "foobar",
			cpClient:               fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cpObjects...).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build(),
			hcpName:                "foo",
			hcpNamespace:           "bar",
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "5.1.0",
				Components: map[string]string{
					"cli": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cli-fake",
				},
			},
			cpReleaseProvider:     &fakereleaseprovider.FakeReleaseProvider{Version: "5.1.0"},
			ImageMetaDataProvider: &imageMetaDataProvider,
		}
		_, err := r.Reconcile(ctx, controllerruntime.Request{})
		if err != nil {
			for _, exception := range errorExceptions {
				if strings.Contains(err.Error(), exception) {
					continue
				}
				t.Fatalf("unexpected error: %v", err)
			}
		}
		totalCreates = fakeClient.createCount
	}

	// test with random get errors
	for i := 0; i < 100; i++ {
		fakeClient := &testClient{
			Client:          fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(initialObjects...).WithStatusSubresource(&configv1.Infrastructure{}).Build(),
			randomGetErrors: true,
		}
		r := &reconciler{
			client:                 fakeClient,
			uncachedClient:         fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects().Build(),
			CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			platformType:           hyperv1.NonePlatform,
			clusterSignerCA:        "foobar",
			cpClient:               fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cpObjects...).Build(),
			hcpName:                "foo",
			hcpNamespace:           "bar",
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "5.1.0",
				Components: map[string]string{
					"cli": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cli-fake",
				},
			},
			cpReleaseProvider:     &fakereleaseprovider.FakeReleaseProvider{Version: "5.1.0"},
			ImageMetaDataProvider: &imageMetaDataProvider,
		}
		_, err := r.Reconcile(ctx, controllerruntime.Request{})
		if err != nil {
			for _, exception := range errorExceptions {
				if strings.Contains(err.Error(), exception) {
					continue
				}
			}
			if totalCreates-fakeClient.getErrorCount != fakeClient.createCount {
				t.Fatalf("Unexpected number of creates: %d/%d with errors %d", fakeClient.createCount, totalCreates, fakeClient.getErrorCount)
			}
		}
	}
}

// releaseProviderFunc adapts a function to releaseinfo.Provider.
type releaseProviderFunc func(ctx context.Context, image string, pullSecret []byte) (*releaseinfo.ReleaseImage, error)

func (f releaseProviderFunc) Lookup(ctx context.Context, image string, pullSecret []byte) (*releaseinfo.ReleaseImage, error) {
	return f(ctx, image, pullSecret)
}

func TestReconciler_ResolveControlPlaneReleaseVersion(t *testing.T) {
	// The control plane release lookup adds the provider credential, so it must go
	// through its own provider. Sharing the data plane provider would share its
	// cache, which is keyed by pull spec only, so a release cached with the provider
	// credential would be returned to a later data plane lookup without checking the
	// cluster pull secret.
	t.Run("When a distinct control plane release is pinned, it should look it up with the control plane release provider", func(t *testing.T) {
		g := NewGomegaWithT(t)

		cpReleaseImage := "quay.io/openshift-release-dev/ocp-release-private:5.1.0-x86_64"
		hcp := fakeHCP()
		hcp.Spec.ControlPlaneReleaseImage = &cpReleaseImage

		var cpLookups []string
		r := &reconciler{
			cpClient: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).Build(),
			releaseProvider: releaseProviderFunc(func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return nil, fmt.Errorf("unexpected data plane provider lookup of %s", image)
			}),
			cpReleaseProvider: releaseProviderFunc(func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				cpLookups = append(cpLookups, image)
				return (&fakereleaseprovider.FakeReleaseProvider{Version: "5.1.0"}).Lookup(context.Background(), image, nil)
			}),
		}

		version, err := r.resolveControlPlaneReleaseVersion(t.Context(), hcp, []byte(`{"auths":{}}`), semver.MustParse("5.0.0"))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(version.String()).To(Equal("5.1.0"))
		g.Expect(cpLookups).To(Equal([]string{cpReleaseImage}))
	})
}

func TestReconcileRequeueBehavior(t *testing.T) {
	imageMetaDataProvider := fakeimagemetadataprovider.FakeRegistryClientImageMetadataProviderHCCO{}
	ctx := logr.NewContext(context.Background(), zapr.NewLogger(zaptest.NewLogger(t)))

	newReconciler := func(cpObjs []client.Object, guestObjs []client.Object) *reconciler {
		return &reconciler{
			client:                 fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(guestObjs...).WithStatusSubresource(&configv1.Infrastructure{}).Build(),
			uncachedClient:         fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
			CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			platformType:           hyperv1.NonePlatform,
			clusterSignerCA:        "foobar",
			cpClient:               fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cpObjs...).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build(),
			hcpName:                "foo",
			hcpNamespace:           "bar",
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Components: map[string]string{
					"cli": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cli-fake",
				},
			},
			ImageMetaDataProvider: &imageMetaDataProvider,
		}
	}

	tests := []struct {
		name            string
		cpObjects       []client.Object
		guestObjects    []client.Object
		wantRequeueSecs int
		wantErr         bool
	}{
		{
			name:            "When reconciliation succeeds, it should requeue after 60 seconds",
			cpObjects:       cpObjects,
			guestObjects:    initialObjects,
			wantRequeueSecs: 60,
			wantErr:         false,
		},
		{
			name:            "When reconciliation fails, it should return error without RequeueAfter",
			cpObjects:       []client.Object{fakeHCP()},
			guestObjects:    initialObjects,
			wantRequeueSecs: 0,
			wantErr:         true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newReconciler(tc.cpObjects, tc.guestObjects)
			result, err := r.Reconcile(ctx, controllerruntime.Request{})

			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error but got nil")
				}
				if result.RequeueAfter != 0 {
					t.Errorf("expected no RequeueAfter on error, got %v", result.RequeueAfter)
				}
			} else {
				// Allow known non-fatal errors (e.g. global pull secret syncer shutdown)
				if err != nil && !strings.Contains(err.Error(), "global pull secret syncer signaled to shutdown") {
					t.Fatalf("unexpected error: %v", err)
				}
				if result.RequeueAfter != time.Duration(tc.wantRequeueSecs)*time.Second {
					t.Errorf("expected RequeueAfter %ds, got %v", tc.wantRequeueSecs, result.RequeueAfter)
				}
			}
		})
	}
}

func TestReconcileRBAC(t *testing.T) {
	tests := []struct {
		name           string
		ingressEnabled bool
		isAROHCP       bool
		wantIngress    bool
		wantARO        bool
		wantError      bool
	}{
		{
			name:           "When ingress is enabled for a non-ARO HCP, it should reconcile base and ingress RBAC",
			ingressEnabled: true,
			wantIngress:    true,
		},
		{
			name:           "When ingress is disabled, it should preserve existing ingress RBAC reconciliation behavior",
			ingressEnabled: false,
			wantIngress:    true,
		},
		{
			name:           "When the HCP is ARO, it should reconcile the ARO-only RBAC resources",
			ingressEnabled: true,
			isAROHCP:       true,
			wantIngress:    true,
			wantARO:        true,
		},
		{
			name:      "When CreateOrUpdate fails, it should return the reconciliation error",
			wantError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hcp := fakeHCP()
			if !tc.ingressEnabled {
				hcp.Spec.Capabilities = &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.IngressCapability}}
			}
			if tc.isAROHCP {
				hcp.Spec.Platform.Type = hyperv1.AzurePlatform
				hcp.Spec.Platform.Azure = &hyperv1.AzurePlatformSpec{
					AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
						AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
					},
				}
			}
			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			createOrUpdateProvider := upsert.CreateOrUpdateProvider(&simpleCreateOrUpdater{})
			if tc.wantError {
				createOrUpdateProvider = &errorCreateOrUpdater{err: fmt.Errorf("injected CreateOrUpdate failure")}
			}
			r := &reconciler{
				client:                 guestClient,
				CreateOrUpdateProvider: createOrUpdateProvider,
			}
			err := r.reconcileRBAC(t.Context(), hcp)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "injected CreateOrUpdate failure") {
					t.Fatalf("expected CreateOrUpdate error, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			assertRBACObjectExists := func(obj client.Object, wantExists bool) {
				err := guestClient.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)
				if wantExists && err != nil {
					t.Fatalf("expected %T %s to exist: %v", obj, obj.GetName(), err)
				}
				if !wantExists && !apierrors.IsNotFound(err) {
					t.Fatalf("expected %T %s to be absent, got: %v", obj, obj.GetName(), err)
				}
			}
			assertRBACObjectExists(manifests.CSRApproverClusterRole(), true)
			assertRBACObjectExists(manifests.IngressToRouteControllerClusterRole(), tc.wantIngress)
			assertRBACObjectExists(manifests.IngressToRouteControllerRole(), tc.wantIngress)
			assertRBACObjectExists(manifests.IngressToRouteControllerClusterRoleBinding(), tc.wantIngress)
			assertRBACObjectExists(manifests.IngressToRouteControllerRoleBinding(), tc.wantIngress)
			assertRBACObjectExists(manifests.AzureDiskCSIDriverNodeServiceAccountRole(), tc.wantARO)
		})
	}
}

func TestReconcileOLM(t *testing.T) {
	t.Parallel()
	var errs []error
	hcp := fakeHCP()
	hcp.Namespace = "openshift-operator-lifecycle-manager"
	fakeCPService := manifests.OLMPackageServerControlPlaneService(hcp.Namespace)
	fakeCPService.Spec.ClusterIP = "172.30.108.248"
	rootCA := cpomanifests.RootCASecret(hcp.Namespace)
	ctx := t.Context()
	pullSecret := fakePullSecret()

	imageMetaDataProvider := fakeimagemetadataprovider.FakeRegistryClientImageMetadataProviderHCCO{}

	testCases := []struct {
		name                string
		hcpClusterConfig    *hyperv1.ClusterConfiguration
		olmCatalogPlacement hyperv1.OLMCatalogPlacement
		want                *configv1.OperatorHubSpec
	}{
		{
			name:                "When placement is management with no configuration, it should return empty OperatorHub spec",
			hcpClusterConfig:    nil,
			olmCatalogPlacement: hyperv1.ManagementOLMCatalogPlacement,
			want:                &configv1.OperatorHubSpec{},
		},
		{
			name: "When placement is management with allDefaultSources disabled, it should disable all default sources",
			hcpClusterConfig: &hyperv1.ClusterConfiguration{
				OperatorHub: &configv1.OperatorHubSpec{
					DisableAllDefaultSources: true,
				},
			},
			olmCatalogPlacement: hyperv1.ManagementOLMCatalogPlacement,
			want: &configv1.OperatorHubSpec{
				DisableAllDefaultSources: true,
			},
		},
		{
			name: "When placement is management with allDefaultSources enabled, it should enable all default sources",
			hcpClusterConfig: &hyperv1.ClusterConfiguration{
				OperatorHub: &configv1.OperatorHubSpec{
					DisableAllDefaultSources: false,
				},
			},
			olmCatalogPlacement: hyperv1.ManagementOLMCatalogPlacement,
			want: &configv1.OperatorHubSpec{
				DisableAllDefaultSources: false,
			},
		},
		{
			name:                "When placement is guest with no configuration, it should return empty OperatorHub spec",
			hcpClusterConfig:    nil,
			olmCatalogPlacement: hyperv1.GuestOLMCatalogPlacement,
			want:                &configv1.OperatorHubSpec{},
		},
		{
			// We expect here the OperatorHub in guest to keep the already set value and
			// don't overwrite the value with the new one.
			name: "When placement is guest with allDefaultSources disabled after first reconcile, it should preserve existing value",
			hcpClusterConfig: &hyperv1.ClusterConfiguration{
				OperatorHub: &configv1.OperatorHubSpec{
					DisableAllDefaultSources: true,
				},
			},
			olmCatalogPlacement: hyperv1.GuestOLMCatalogPlacement,
			want: &configv1.OperatorHubSpec{
				DisableAllDefaultSources: false,
			},
		},
		{
			name: "When placement is guest with allDefaultSources enabled, it should enable all default sources",
			hcpClusterConfig: &hyperv1.ClusterConfiguration{
				OperatorHub: &configv1.OperatorHubSpec{
					DisableAllDefaultSources: false,
				},
			},
			olmCatalogPlacement: hyperv1.GuestOLMCatalogPlacement,
			want: &configv1.OperatorHubSpec{
				DisableAllDefaultSources: false,
			},
		},
	}

	cpClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(rootCA, fakeCPService, hcp).
		Build()
	hcCLient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(rootCA, pullSecret).
		Build()

	r := &reconciler{
		client:                 hcCLient,
		uncachedClient:         fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
		cpClient:               cpClient,
		CreateOrUpdateProvider: &simpleCreateOrUpdater{},
		rootCA:                 "fake",
		ImageMetaDataProvider:  &imageMetaDataProvider,
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			errs = append(errs, r.reconcileOLM(ctx, hcp, pullSecret)...)
			hcp.Spec.Configuration = tc.hcpClusterConfig
			hcp.Spec.OLMCatalogPlacement = tc.olmCatalogPlacement
			errs = append(errs, r.reconcileOLM(ctx, hcp, pullSecret)...)
			g.Expect(errs).To(BeEmpty(), "unexpected errors")
			hcOpHub := manifests.OperatorHub()
			err := r.client.Get(ctx, client.ObjectKeyFromObject(hcOpHub), hcOpHub)
			g.Expect(err).To(BeNil(), "error checking HC OperatorHub")
			g.Expect(hcOpHub.Spec).To(Equal(*tc.want))
		})
	}

	// Older releases had the CVO create a package-server-manager-metrics ServiceMonitor in the hosted
	// cluster. Its manifest has no hypershift.openshift.io/managed label, so the label-filtered cache
	// behind r.client never contains it. Each case therefore seeds ServiceMonitors only in the uncached
	// client, while the cached client gets the remaining objects the HCCO cache can see.
	const olmNamespace = "openshift-operator-lifecycle-manager"
	legacyServiceMonitorKey := client.ObjectKey{Namespace: olmNamespace, Name: "package-server-manager-metrics"}
	newLegacyServiceMonitor := func() *prometheusoperatorv1.ServiceMonitor {
		return &prometheusoperatorv1.ServiceMonitor{
			ObjectMeta: metav1.ObjectMeta{
				Name:      legacyServiceMonitorKey.Name,
				Namespace: legacyServiceMonitorKey.Namespace,
				Annotations: map[string]string{
					"include.release.openshift.io/hypershift": "true",
					"capability.openshift.io/name":            "OperatorLifecycleManager",
				},
			},
			Spec: prometheusoperatorv1.ServiceMonitorSpec{
				Endpoints:         []prometheusoperatorv1.Endpoint{{Port: "metrics"}},
				NamespaceSelector: prometheusoperatorv1.NamespaceSelector{MatchNames: []string{olmNamespace}},
			},
		}
	}
	newTerminatingLegacyServiceMonitor := func() client.Object {
		terminating := newLegacyServiceMonitor()
		terminating.DeletionTimestamp = ptr.To(metav1.Now())
		terminating.Finalizers = []string{metav1.FinalizerDeleteDependents}
		return terminating
	}
	newOLMNamespace := func() client.Object {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: olmNamespace}}
	}
	newOLMMetricsServices := func() []client.Object {
		var services []client.Object
		for _, name := range []string{"package-server-manager-metrics", "olm-operator-metrics", "catalog-operator-metrics"} {
			services = append(services, &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: olmNamespace},
				Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "metrics", Port: 8443}}},
			})
		}
		return services
	}
	newSiblingServiceMonitor := func() client.Object {
		return &prometheusoperatorv1.ServiceMonitor{ObjectMeta: metav1.ObjectMeta{Name: "catalog-operator", Namespace: olmNamespace}}
	}
	newSameNameServiceMonitorInOtherNamespace := func() client.Object {
		return &prometheusoperatorv1.ServiceMonitor{ObjectMeta: metav1.ObjectMeta{Name: legacyServiceMonitorKey.Name, Namespace: "openshift-monitoring"}}
	}
	// resourceVersions returns the resource version of every object except the legacy ServiceMonitor,
	// failing if any of them is missing. Comparing it before and after reconciling proves that nothing
	// else was deleted or modified.
	resourceVersions := func(g Gomega, c client.Client, objects []client.Object) map[string]string {
		versions := map[string]string{}
		for _, obj := range objects {
			key := client.ObjectKeyFromObject(obj)
			if _, isServiceMonitor := obj.(*prometheusoperatorv1.ServiceMonitor); isServiceMonitor && key == legacyServiceMonitorKey {
				continue
			}
			current := obj.DeepCopyObject().(client.Object)
			g.Expect(c.Get(ctx, key, current)).To(Succeed(), "expected %T %s to exist", obj, key)
			versions[fmt.Sprintf("%T %s", obj, key)] = current.GetResourceVersion()
		}
		return versions
	}
	errDeleteFailed := errors.New("delete failed")
	noServiceMonitorKindMatch := &meta.NoKindMatchError{
		GroupKind:        prometheusoperatorv1.SchemeGroupVersion.WithKind(prometheusoperatorv1.ServiceMonitorsKind).GroupKind(),
		SearchedVersions: []string{prometheusoperatorv1.Version},
	}

	legacyServiceMonitorTestCases := []struct {
		name                            string
		existingObjects                 []client.Object
		uncachedInterceptor             interceptor.Funcs
		wantErr                         error
		wantLegacyServiceMonitorPresent bool
		// wantServiceMonitorDeletes is the number of ServiceMonitor deletes expected across two reconciles.
		wantServiceMonitorDeletes int
	}{
		{
			name: "When the legacy package-server-manager-metrics ServiceMonitor exists, it should delete only that ServiceMonitor once",
			existingObjects: slices.Concat(
				[]client.Object{newOLMNamespace(), newLegacyServiceMonitor(), newSiblingServiceMonitor(), newSameNameServiceMonitorInOtherNamespace()},
				newOLMMetricsServices(),
			),
			wantServiceMonitorDeletes: 1,
		},
		{
			name: "When the legacy package-server-manager-metrics ServiceMonitor does not exist, it should not return an error",
			existingObjects: slices.Concat(
				[]client.Object{newOLMNamespace(), newSiblingServiceMonitor(), newSameNameServiceMonitorInOtherNamespace()},
				newOLMMetricsServices(),
			),
		},
		{
			name:            "When the openshift-operator-lifecycle-manager namespace does not exist, it should not return an error",
			existingObjects: []client.Object{newSameNameServiceMonitorInOtherNamespace()},
		},
		{
			name: "When the legacy package-server-manager-metrics ServiceMonitor is already being deleted, it should not delete it again",
			existingObjects: slices.Concat(
				[]client.Object{newOLMNamespace(), newTerminatingLegacyServiceMonitor()},
				newOLMMetricsServices(),
			),
			wantLegacyServiceMonitorPresent: true,
		},
		{
			name:            "When the ServiceMonitor CRD is not installed, it should not return an error",
			existingObjects: append([]client.Object{newOLMNamespace()}, newOLMMetricsServices()...),
			uncachedInterceptor: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*prometheusoperatorv1.ServiceMonitor); ok {
						return noServiceMonitorKindMatch
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*prometheusoperatorv1.ServiceMonitor); ok {
						return noServiceMonitorKindMatch
					}
					return c.Delete(ctx, obj, opts...)
				},
			},
		},
		{
			name: "When deleting the legacy package-server-manager-metrics ServiceMonitor fails, it should return a wrapped error",
			existingObjects: slices.Concat(
				[]client.Object{newOLMNamespace(), newLegacyServiceMonitor()},
				newOLMMetricsServices(),
			),
			uncachedInterceptor: interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*prometheusoperatorv1.ServiceMonitor); ok {
						return errDeleteFailed
					}
					return c.Delete(ctx, obj, opts...)
				},
			},
			wantErr:                         errDeleteFailed,
			wantLegacyServiceMonitorPresent: true,
			wantServiceMonitorDeletes:       2,
		},
	}

	for _, tc := range legacyServiceMonitorTestCases {
		t.Run(tc.name, func(t *testing.T) {
			for _, placement := range []hyperv1.OLMCatalogPlacement{hyperv1.ManagementOLMCatalogPlacement, hyperv1.GuestOLMCatalogPlacement} {
				t.Run(fmt.Sprintf("When OLM catalog placement is %s, it should produce the expected outcome", placement), func(t *testing.T) {
					g := NewWithT(t)

					var cachedObjects, uncachedObjects []client.Object
					for _, obj := range tc.existingObjects {
						uncachedObjects = append(uncachedObjects, obj.DeepCopyObject().(client.Object))
						if _, isServiceMonitor := obj.(*prometheusoperatorv1.ServiceMonitor); !isServiceMonitor {
							cachedObjects = append(cachedObjects, obj.DeepCopyObject().(client.Object))
						}
					}
					cachedClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cachedObjects...).Build()
					uncachedClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(uncachedObjects...).Build()
					cachedResourceVersions := resourceVersions(g, cachedClient, cachedObjects)
					uncachedResourceVersions := resourceVersions(g, uncachedClient, uncachedObjects)

					// Count ServiceMonitor deletes on the uncached client, then delegate to the case's interceptor.
					serviceMonitorDeletes := 0
					interceptorFuncs := tc.uncachedInterceptor
					caseDelete := interceptorFuncs.Delete
					interceptorFuncs.Delete = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if _, isServiceMonitor := obj.(*prometheusoperatorv1.ServiceMonitor); isServiceMonitor {
							serviceMonitorDeletes++
						}
						if caseDelete != nil {
							return caseDelete(ctx, c, obj, opts...)
						}
						return c.Delete(ctx, obj, opts...)
					}

					hcp := fakeHCP()
					hcp.Spec.OLMCatalogPlacement = placement
					r := &reconciler{
						client:                 cachedClient,
						uncachedClient:         interceptor.NewClient(uncachedClient, interceptorFuncs),
						cpClient:               fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(fakeRootCASecret(), fakePackageServerService()).Build(),
						CreateOrUpdateProvider: &simpleCreateOrUpdater{},
						ImageMetaDataProvider:  &imageMetaDataProvider,
					}

					// Reconcile twice to prove the cleanup is idempotent.
					for attempt := 1; attempt <= 2; attempt++ {
						errs := r.reconcileOLM(ctx, hcp, pullSecret)
						if tc.wantErr != nil {
							g.Expect(errs).To(HaveLen(1), "reconcile attempt %d", attempt)
							g.Expect(errs[0]).To(MatchError(tc.wantErr), "reconcile attempt %d", attempt)
							g.Expect(errs[0]).To(MatchError(ContainSubstring(legacyServiceMonitorKey.String())), "reconcile attempt %d", attempt)
						} else {
							g.Expect(errs).To(BeEmpty(), "reconcile attempt %d", attempt)
						}
					}
					g.Expect(serviceMonitorDeletes).To(Equal(tc.wantServiceMonitorDeletes))

					err := uncachedClient.Get(ctx, legacyServiceMonitorKey, &prometheusoperatorv1.ServiceMonitor{})
					if tc.wantLegacyServiceMonitorPresent {
						g.Expect(err).ToNot(HaveOccurred())
					} else {
						g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected legacy ServiceMonitor to be absent, got: %v", err)
					}

					g.Expect(resourceVersions(g, cachedClient, cachedObjects)).To(Equal(cachedResourceVersions))
					g.Expect(resourceVersions(g, uncachedClient, uncachedObjects)).To(Equal(uncachedResourceVersions))

					// The cleanup must not short-circuit the rest of the OLM reconciliation.
					g.Expect(cachedClient.Get(ctx, client.ObjectKeyFromObject(manifests.OLMPackageServerService()), &corev1.Service{})).To(Succeed())
				})
			}
		})
	}
}

type simpleCreateOrUpdater struct{}

func (*simpleCreateOrUpdater) CreateOrUpdate(ctx context.Context, c client.Client, obj client.Object, f controllerutil.MutateFn) (controllerutil.OperationResult, error) {
	return controllerutil.CreateOrUpdate(ctx, c, obj, f)
}

type errorCreateOrUpdater struct {
	err error
}

func (p *errorCreateOrUpdater) CreateOrUpdate(context.Context, client.Client, client.Object, controllerutil.MutateFn) (controllerutil.OperationResult, error) {
	return controllerutil.OperationResultNone, p.err
}

func TestReconcileIngressControllerCertSource(t *testing.T) {
	ctx := t.Context()

	customData := map[string][]byte{
		corev1.TLSCertKey:       []byte("custom-cert"),
		corev1.TLSPrivateKeyKey: []byte("custom-key"),
	}
	wildcardData := map[string][]byte{
		corev1.TLSCertKey:       []byte("wildcard-cert"),
		corev1.TLSPrivateKeyKey: []byte("wildcard-key"),
	}

	newHCP := func(withCustom bool) *hyperv1.HostedControlPlane {
		hcp := fakeHCP()
		hcp.Spec.Platform.Type = hyperv1.NonePlatform
		hcp.Spec.DNS.BaseDomain = "example.com"
		if withCustom {
			hcp.Spec.OperatorConfiguration = &hyperv1.OperatorConfiguration{
				IngressOperator: &hyperv1.IngressOperatorSpec{
					DefaultCertificate: hyperv1.IngressDefaultCertificateReference{Name: "my-cert"},
				},
			}
		}
		return hcp
	}

	wildcardSource := func() *corev1.Secret {
		s := cpomanifests.IngressCert("bar")
		s.Type = corev1.SecretTypeTLS
		s.Data = wildcardData
		return s
	}
	customSource := func() *corev1.Secret {
		s := cpomanifests.ServiceProviderDefaultIngressServingCert("bar")
		s.Type = corev1.SecretTypeTLS
		s.Data = customData
		return s
	}
	existingGuestCert := func() *corev1.Secret {
		s := manifests.IngressDefaultIngressControllerCert()
		s.Type = corev1.SecretTypeTLS
		s.Data = wildcardData
		return s
	}

	testCases := []struct {
		name         string
		hcp          *hyperv1.HostedControlPlane
		cpObjects    []client.Object
		guestObjects []client.Object
		// expectCert is the tls.crt expected in the guest default-ingress-cert secret.
		expectCert []byte
	}{
		{
			name:       "When no custom certificate is configured, it should sync the generated wildcard certificate",
			hcp:        newHCP(false),
			cpObjects:  []client.Object{wildcardSource()},
			expectCert: wildcardData[corev1.TLSCertKey],
		},
		{
			name:       "When a custom certificate is configured and synced, it should use the custom certificate",
			hcp:        newHCP(true),
			cpObjects:  []client.Object{customSource()},
			expectCert: customData[corev1.TLSCertKey],
		},
		{
			name:         "When a custom certificate is configured but not yet synced, it should not error and preserve the existing certificate",
			hcp:          newHCP(true),
			cpObjects:    []client.Object{},
			guestObjects: []client.Object{existingGuestCert()},
			expectCert:   wildcardData[corev1.TLSCertKey],
		},
		{
			name: "When a custom certificate is configured on IBM Cloud, it should ignore it and use the generated wildcard certificate",
			hcp: func() *hyperv1.HostedControlPlane {
				hcp := newHCP(true)
				hcp.Spec.Platform.Type = hyperv1.IBMCloudPlatform
				return hcp
			}(),
			cpObjects:  []client.Object{wildcardSource(), customSource()},
			expectCert: wildcardData[corev1.TLSCertKey],
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cpClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(append(tc.cpObjects, tc.hcp)...).Build()
			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.guestObjects...).Build()
			r := &reconciler{
				client:                 guestClient,
				cpClient:               cpClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}

			// A missing custom certificate must not fail reconciliation, so the
			// HostedCluster does not become degraded.
			g.Expect(r.reconcileIngressController(ctx, tc.hcp)).To(Succeed())

			guestCert := manifests.IngressDefaultIngressControllerCert()
			g.Expect(guestClient.Get(ctx, client.ObjectKeyFromObject(guestCert), guestCert)).To(Succeed())
			g.Expect(guestCert.Data[corev1.TLSCertKey]).To(Equal(tc.expectCert))
		})
	}
}

func fakeHCP() *hyperv1.HostedControlPlane {
	hcp := manifests.HostedControlPlane("bar", "foo")
	hcp.Status.ControlPlaneEndpoint.Host = "server"
	hcp.Status.ControlPlaneEndpoint.Port = 1234
	hcp.Spec.PullSecret = corev1.LocalObjectReference{Name: "pull-secret"}
	hcp.Spec.ReleaseImage = "quay.io/openshift-release-dev/ocp-release:4.16.10-x86_64"
	return hcp
}

func fakeIngressCert() *corev1.Secret {
	s := cpomanifests.IngressCert("bar")
	s.Data = map[string][]byte{
		"tls.crt": []byte("12345"),
		"tls.key": []byte("12345"),
	}
	return s
}

func fakePullSecret() *corev1.Secret {
	s := manifests.PullSecret("bar")
	s.Data = map[string][]byte{
		corev1.DockerConfigJsonKey: []byte(`{
		"auths": {
			"registry.redhat.io/redhat/": {
				"auth": "dXNlcm5hbWU6cGFzc3dvcmQ=",
				"email": "user@example.com"
			}
		}
	}`),
	}
	return s
}

func fakeControlPlaneKonnectivityCAConfigMap() *corev1.ConfigMap {
	cm := manifests.KonnectivityControlPlaneCAConfigMap("bar")
	cm.Data = map[string]string{
		"ca.crt": "tehca",
	}
	return cm
}

func fakeKonnectivityAgentSecret() *corev1.Secret {
	s := manifests.KonnectivityControlPlaneAgentSecret("bar")
	s.Data = map[string][]byte{
		"tls.crt": []byte("12345"),
		"tls.key": []byte("12345"),
	}
	return s
}

func fakeRootCASecret() *corev1.Secret {
	s := cpomanifests.RootCASecret("bar")
	s.Data = map[string][]byte{
		"ca.crt": []byte("12345"),
		"ca.key": []byte("12345"),
	}
	return s
}

func fakeOpenShiftAPIServerService() *corev1.Service {
	s := manifests.OpenShiftAPIServerService("bar")
	s.Spec.ClusterIP = "1.1.1.1"
	return s
}

func fakeOpenShiftOAuthAPIServerService() *corev1.Service {
	s := manifests.OpenShiftOAuthAPIServerService("bar")
	s.Spec.ClusterIP = "1.1.1.1"
	return s
}

func fakeKubeadminPasswordSecret() *corev1.Secret {
	s := hccomanifests.KubeadminPasswordSecret("bar")
	s.Data = map[string][]byte{"password": []byte("test")}
	return s
}

func fakeOAuthMasterCABundle() *corev1.ConfigMap {
	s := cpomanifests.OpenShiftOAuthMasterCABundle("bar")
	s.Data = map[string]string{"ca.crt": "test"}
	return s
}

func fakePackageServerService() *corev1.Service {
	s := manifests.OLMPackageServerControlPlaneService("bar")
	s.Spec.ClusterIP = "1.1.1.1"
	return s
}

func fakeOperatorHub() *configv1.OperatorHub {
	return &configv1.OperatorHub{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
	}
}

func TestReconcileKubeadminPasswordHashSecret(t *testing.T) {
	t.Parallel()
	testNamespace := "master-cluster1"
	testHCPName := "cluster1"

	tests := map[string]struct {
		inputHCP                                 *hyperv1.HostedControlPlane
		inputObjects                             []client.Object
		existingHashSecret                       *corev1.Secret
		expectKubeadminPasswordHashSecretToExist bool
		expectHashPreserved                      bool
	}{
		"When kubeadminPasswordSecret exists, it should create the hash secret": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
			},
			inputObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: hccomanifests.KubeadminPasswordSecret(testNamespace).ObjectMeta,
					Data: map[string][]byte{
						"password": []byte(`adminpass`),
					},
				},
				&appsv1.Deployment{
					ObjectMeta: hccomanifests.OAuthDeployment(testNamespace).ObjectMeta,
				},
			},
			expectKubeadminPasswordHashSecretToExist: true,
		},
		"When existing hash does not match the password it should regenerate the hash": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
			},
			inputObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: hccomanifests.KubeadminPasswordSecret(testNamespace).ObjectMeta,
					Data: map[string][]byte{
						"password": []byte(`adminpass`),
					},
				},
				&appsv1.Deployment{
					ObjectMeta: hccomanifests.OAuthDeployment(testNamespace).ObjectMeta,
				},
			},
			existingHashSecret: &corev1.Secret{
				ObjectMeta: manifests.KubeadminPasswordHashSecret().ObjectMeta,
				Data: map[string][]byte{
					"kubeadmin": []byte("stale-non-matching-hash"),
				},
			},
			expectKubeadminPasswordHashSecretToExist: true,
		},
		"When hash already matches password it should not regenerate": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
			},
			inputObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: hccomanifests.KubeadminPasswordSecret(testNamespace).ObjectMeta,
					Data: map[string][]byte{
						"password": []byte(`adminpass`),
					},
				},
				&appsv1.Deployment{
					ObjectMeta: hccomanifests.OAuthDeployment(testNamespace).ObjectMeta,
				},
			},
			existingHashSecret: &corev1.Secret{
				ObjectMeta: manifests.KubeadminPasswordHashSecret().ObjectMeta,
				Data: map[string][]byte{
					"kubeadmin": func() []byte {
						h, _ := bcrypt.GenerateFromPassword([]byte("adminpass"), bcrypt.MinCost)
						return h
					}(),
				},
			},
			expectKubeadminPasswordHashSecretToExist: true,
			expectHashPreserved:                      true,
		},
		"When kubeadminPasswordSecret does not exist, it should not create the hash secret": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
			},
			inputObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: hccomanifests.OAuthDeployment(testNamespace).ObjectMeta,
				},
			},
			expectKubeadminPasswordHashSecretToExist: false,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			guestClientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if test.existingHashSecret != nil {
				guestClientBuilder = guestClientBuilder.WithObjects(test.existingHashSecret)
			}
			r := &reconciler{
				client:                 guestClientBuilder.Build(),
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
				cpClient:               fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(append(test.inputObjects, test.inputHCP)...).Build(),
				hcpName:                testHCPName,
				hcpNamespace:           testNamespace,
			}
			err := r.reconcileKubeadminPasswordHashSecret(t.Context(), test.inputHCP)
			g.Expect(err).To(BeNil())
			if test.expectKubeadminPasswordHashSecretToExist {
				actualKubeAdminSecret := manifests.KubeadminPasswordHashSecret()
				err := r.client.Get(t.Context(), client.ObjectKeyFromObject(actualKubeAdminSecret), actualKubeAdminSecret)
				g.Expect(err).To(BeNil())
				g.Expect(actualKubeAdminSecret.Data["kubeadmin"]).ToNot(BeEmpty())
				if test.expectHashPreserved {
					g.Expect(actualKubeAdminSecret.Data["kubeadmin"]).To(Equal(test.existingHashSecret.Data["kubeadmin"]))
				}
				passwordSecret := hccomanifests.KubeadminPasswordSecret(testNamespace)
				err = r.cpClient.Get(t.Context(), client.ObjectKeyFromObject(passwordSecret), passwordSecret)
				g.Expect(err).To(BeNil())
				g.Expect(bcrypt.CompareHashAndPassword(
					actualKubeAdminSecret.Data["kubeadmin"],
					passwordSecret.Data["password"],
				)).To(BeNil())
			} else {
				actualKubeAdminSecret := manifests.KubeadminPasswordHashSecret()
				err := r.client.Get(t.Context(), client.ObjectKeyFromObject(actualKubeAdminSecret), actualKubeAdminSecret)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
			actualOauthDeployment := hccomanifests.OAuthDeployment(testNamespace)
			err = r.cpClient.Get(t.Context(), client.ObjectKeyFromObject(actualOauthDeployment), actualOauthDeployment)
			g.Expect(err).To(BeNil())
		})
	}
}

func TestDestroyCloudResources(t *testing.T) {
	t.Parallel()
	originalConditionTime := time.Now().Add(-1 * time.Hour)
	fakeHostedControlPlane := func() *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-hcp",
				Namespace: "test-namespace",
			},
			Status: hyperv1.HostedControlPlaneStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(hyperv1.CloudResourcesDestroyed),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.Time{Time: originalConditionTime},
						Message:            "Not Done",
						Reason:             "NotDone",
					},
				},
			},
		}
	}

	verifyCleanupWebhook := func(g *WithT, c client.Client, hcp *hyperv1.HostedControlPlane) {
		wh := manifests.ResourceCreationBlockerWebhook()
		err := c.Get(t.Context(), client.ObjectKeyFromObject(wh), wh)
		g.Expect(err).ToNot(HaveOccurred())
		expected := manifests.ResourceCreationBlockerWebhook()
		reconcileCreationBlockerWebhook(expected, hcp)
		g.Expect(wh.Webhooks).To(BeEquivalentTo(expected.Webhooks))
	}

	managedImageRegistry := func() client.Object {
		config := manifests.Registry()
		config.Spec.ManagementState = "Managed"
		config.Status.Storage.ManagementState = "Managed"
		return config
	}

	verifyImageRegistryConfig := func(g *WithT, c, _ client.Client) {
		config := manifests.Registry()
		err := c.Get(t.Context(), client.ObjectKeyFromObject(config), config)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(config.Spec.ManagementState).To(Equal(operatorv1.Removed))
	}

	ingressController := func(name string) client.Object {
		return &operatorv1.IngressController{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "openshift-ingress-operator",
			},
		}
	}

	verifyIngressControllersRemoved := func(g *WithT, c, _ client.Client) {
		ingressControllers := &operatorv1.IngressControllerList{}
		err := c.List(t.Context(), ingressControllers)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(len(ingressControllers.Items)).To(Equal(0))
	}

	serviceLoadBalancer := func(name string) client.Object {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeLoadBalancer,
			},
		}
	}

	serviceLoadBalancerOwnedByIngressController := func(name string) client.Object {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   "default",
				Annotations: map[string]string{"ingresscontroller.operator.openshift.io/owning-ingresscontroller": "default"},
			},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeLoadBalancer,
			},
		}
	}

	clusterIPService := func(name string) client.Object {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeClusterIP,
			},
		}
	}

	verifyServiceLoadBalancersRemoved := func(g *WithT, c client.Client) {
		services := &corev1.ServiceList{}
		err := c.List(t.Context(), services)
		g.Expect(err).ToNot(HaveOccurred())
		for _, svc := range services.Items {
			g.Expect(svc.Spec.Type).ToNot(Equal(corev1.ServiceTypeLoadBalancer))
		}
	}

	verifyServiceLoadBalancersOwnedByIngressControllerExists := func(name string, g *WithT, c client.Client) {
		service := serviceLoadBalancerOwnedByIngressController(name)
		err := c.Get(t.Context(), client.ObjectKeyFromObject(service), service)
		g.Expect(err).ToNot(HaveOccurred())
	}

	verifyServiceExists := func(name string, g *WithT, c client.Client) {
		service := clusterIPService(name)
		err := c.Get(t.Context(), client.ObjectKeyFromObject(service), service)
		g.Expect(err).ToNot(HaveOccurred())
	}

	pv := func(name string) client.Object {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
		}
	}

	pvc := func(name string) client.Object {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
		}
	}

	pod := func(name string) client.Object {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{
					{
						Name: "pv",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
								ClaimName: "test",
							},
						},
					},
				},
			},
		}
	}

	verifyPVCsRemoved := func(g *WithT, c client.Client) {
		pvcs := &corev1.PersistentVolumeClaimList{}
		err := c.List(t.Context(), pvcs)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(len(pvcs.Items)).To(Equal(0))
	}

	verifyPodsRemoved := func(g *WithT, c client.Client) {
		pods := &corev1.PodList{}
		err := c.List(t.Context(), pods)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(len(pods.Items)).To(Equal(0))
	}

	verifyDoneCond := func(g *WithT, c client.Client) {
		hcp := fakeHostedControlPlane()
		err := c.Get(t.Context(), client.ObjectKeyFromObject(hcp), hcp)
		g.Expect(err).ToNot(HaveOccurred())
		cond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.CloudResourcesDestroyed))
		g.Expect(cond).ToNot(BeNil())
	}

	verifyNotDoneCond := func(g *WithT, c client.Client) {
		hcp := fakeHostedControlPlane()
		err := c.Get(t.Context(), client.ObjectKeyFromObject(hcp), hcp)
		g.Expect(err).ToNot(HaveOccurred())
		cond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.CloudResourcesDestroyed))
		g.Expect(cond).ToNot(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	}

	tests := []struct {
		name             string
		existing         []client.Object
		existingUncached []client.Object
		verify           func(*WithT, client.Client, client.Client)
		verifyDoneCond   bool
	}{
		{
			name:           "When no resources exist, it should mark done condition",
			verifyDoneCond: true,
		},
		{
			name: "When image registry has managed storage, it should set management state to removed",
			existing: []client.Object{
				managedImageRegistry(),
			},
			verify: verifyImageRegistryConfig,
		},
		{
			name: "When ingress controllers exist, it should remove all ingress controllers",
			existing: []client.Object{
				ingressController("default"),
				ingressController("foobar"),
			},
			verify: verifyIngressControllersRemoved,
		},
		{
			name: "When service load balancers exist, it should remove load balancers but preserve ClusterIP services",
			existing: []client.Object{
				serviceLoadBalancer("foo"),
				serviceLoadBalancer("bar"),
				clusterIPService("baz"),
			},
			verify: func(g *WithT, c, _ client.Client) {
				verifyServiceLoadBalancersRemoved(g, c)
				verifyServiceExists("baz", g, c)
			},
			verifyDoneCond: true,
		},
		{
			name: "When load balancers are owned by ingress controller, it should preserve them",
			existing: []client.Object{
				serviceLoadBalancerOwnedByIngressController("bar"),
				clusterIPService("baz"),
			},
			verify: func(g *WithT, c, _ client.Client) {
				verifyServiceLoadBalancersOwnedByIngressControllerExists("bar", g, c)
				verifyServiceExists("baz", g, c)
			},
		},
		{
			name: "When PVs and PVCs exist, it should remove PVCs and pods",
			existing: []client.Object{
				pv("foo"), pvc("foo"),
				pv("bar"), pvc("bar"),
			},
			existingUncached: []client.Object{
				pod("pod1"), pod("pod2"),
			},
			verify: func(g *WithT, c, uc client.Client) {
				verifyPVCsRemoved(g, c)
				verifyPodsRemoved(g, uc)
			},
		},
		{
			name: "When all resource types exist, it should clean up everything",
			existing: []client.Object{
				managedImageRegistry(),
				ingressController("default"),
				ingressController("foobar"),
				serviceLoadBalancer("foo"),
				serviceLoadBalancer("bar"),
				clusterIPService("baz"),
				pv("foo"), pvc("foo"),
				pv("bar"), pvc("bar"),
			},
			existingUncached: []client.Object{
				pod("pod1"), pod("pod2"),
			},
			verify: func(g *WithT, c, uc client.Client) {
				verifyImageRegistryConfig(g, c, nil)
				verifyIngressControllersRemoved(g, c, nil)
				verifyServiceLoadBalancersRemoved(g, c)
				verifyServiceExists("baz", g, c)
				verifyPVCsRemoved(g, c)
				verifyPodsRemoved(g, uc)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			fakeHCP := fakeHostedControlPlane()
			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(test.existing...).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
			uncachedClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(test.existingUncached...).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
			// Add KubeAPIServer deployment to cpClient so cleanup proceeds normally
			kasDeployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver",
					Namespace: fakeHCP.Namespace,
				},
			}
			cpClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(fakeHCP, kasDeployment).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
			r := &reconciler{
				client:                 guestClient,
				uncachedClient:         uncachedClient,
				cpClient:               cpClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
				cleanupTracker:         reconcilerpolicy.NewCleanupTracker(),
			}
			_, err := r.destroyCloudResources(t.Context(), fakeHCP)
			g.Expect(err).ToNot(HaveOccurred())
			verifyCleanupWebhook(g, guestClient, fakeHCP)
			if test.verify != nil {
				test.verify(g, guestClient, uncachedClient)
			}
			if test.verifyDoneCond {
				verifyDoneCond(g, cpClient)
			} else {
				verifyNotDoneCond(g, cpClient)
			}
		})
	}
}

func TestDestroyCloudResourcesWithKASUnavailable(t *testing.T) {
	t.Parallel()
	fakeHCP := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-hcp",
			Namespace: "test-namespace",
		},
		Status: hyperv1.HostedControlPlaneStatus{
			Conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.CloudResourcesDestroyed),
					Status: metav1.ConditionFalse,
				},
			},
		},
	}

	tests := []struct {
		name                  string
		kasDeploymentExists   bool
		expectCleanupSkipped  bool
		expectFailureTracking bool
	}{
		{
			name:                 "When KAS deployment is not found, it should skip cleanup",
			kasDeploymentExists:  false,
			expectCleanupSkipped: true,
		},
		{
			name:                 "When KAS deployment exists, it should proceed with cleanup",
			kasDeploymentExists:  true,
			expectCleanupSkipped: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			uncachedClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()

			cpClientObjects := []client.Object{fakeHCP}
			if test.kasDeploymentExists {
				kasDeployment := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: fakeHCP.Namespace,
					},
				}
				cpClientObjects = append(cpClientObjects, kasDeployment)
			}

			cpClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cpClientObjects...).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()

			r := &reconciler{
				client:                 guestClient,
				uncachedClient:         uncachedClient,
				cpClient:               cpClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
				cleanupTracker:         reconcilerpolicy.NewCleanupTracker(),
			}

			remaining, skipReason, err := r.ensureCloudResourcesDestroyed(t.Context(), fakeHCP)
			g.Expect(err).ToNot(HaveOccurred())

			if test.expectCleanupSkipped {
				// When KAS is unavailable, cleanup should be skipped with empty remaining
				g.Expect(remaining.Len()).To(Equal(0))
				g.Expect(skipReason).To(Equal("KubeAPIServerUnavailable"))
			} else {
				// When KAS is available, cleanup should proceed normally
				g.Expect(remaining.Len()).To(Equal(0))
				g.Expect(skipReason).To(BeEmpty())
			}
		})
	}
}

// mockNetError is a test helper that implements net.Error
type mockNetError struct {
	error
	timeout   bool
	temporary bool
}

func (e *mockNetError) Timeout() bool   { return e.timeout }
func (e *mockNetError) Temporary() bool { return e.temporary }

func TestConnectionErrorTracking(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		err                error
		expectedConnection bool
	}{
		{
			name:               "When K8s timeout error occurs, it should return true",
			err:                apierrors.NewTimeoutError("request timeout", 5),
			expectedConnection: true,
		},
		{
			name:               "When K8s server timeout error occurs, it should return true",
			err:                apierrors.NewServerTimeout(schema.GroupResource{Group: "", Resource: "pods"}, "get", 5),
			expectedConnection: true,
		},
		{
			name:               "When K8s service unavailable error occurs, it should return true",
			err:                apierrors.NewServiceUnavailable("service unavailable"),
			expectedConnection: true,
		},
		{
			name: "When net.Error has timeout, it should return true",
			err: &mockNetError{
				error:   fmt.Errorf("connection timeout"),
				timeout: true,
			},
			expectedConnection: true,
		},
		{
			name: "When net.Error is temporary, it should return true",
			err: &mockNetError{
				error:     fmt.Errorf("temporary network error"),
				temporary: true,
			},
			expectedConnection: true,
		},
		{
			name:               "When net.Error is wrapped, it should return true",
			err:                fmt.Errorf("failed to connect: %w", &mockNetError{error: fmt.Errorf("connection refused"), timeout: false}),
			expectedConnection: true,
		},
		{
			name:               "When K8s error is not found, it should return false",
			err:                apierrors.NewNotFound(schema.GroupResource{Group: "", Resource: "pods"}, "test-pod"),
			expectedConnection: false,
		},
		{
			name:               "When error is generic, it should return false",
			err:                fmt.Errorf("permission denied"),
			expectedConnection: false,
		},
		{
			name:               "When error is nil, it should return false",
			err:                nil,
			expectedConnection: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := isConnectionError(test.err)
			g.Expect(result).To(Equal(test.expectedConnection))
		})
	}
}

func TestListAccessor(t *testing.T) {
	t.Parallel()
	pod := func(name string) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "test-ns",
			},
		}
	}
	list := &corev1.PodList{
		Items: []corev1.Pod{
			pod("test1"),
			pod("test2"),
		},
	}

	a := listAccessor(list)
	g := NewGomegaWithT(t)
	g.Expect(a.len()).To(Equal(2))
	g.Expect(a.item(0).GetName()).To(Equal("test1"))
	g.Expect(a.item(1).GetName()).To(Equal("test2"))
}

func TestReconcileKASEndpoints(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		hcp          *hyperv1.HostedControlPlane
		expectedPort int32
	}{
		{
			name: "When HC has hcp.spec.networking.apiServer.port set to 443, it should set endpoint and slice port to 443",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							Port: ptr.To[int32](443),
						},
					},
				},
			},
			expectedPort: int32(443),
		},
		{
			name: "When HC has no hcp.spec.networking.apiServer.port set, it should set endpoint and slice port to 6443",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{},
			},
			expectedPort: int32(6443),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			r := &reconciler{
				client:                 fakeClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}

			err := r.reconcileKASEndpoints(t.Context(), tc.hcp)
			g.Expect(err).ToNot(HaveOccurred())

			//nolint:staticcheck // SA1019: corev1.Endpoints is intentionally used for backward compatibility
			endpoints := &corev1.Endpoints{}
			err = fakeClient.Get(t.Context(), client.ObjectKey{Name: "kubernetes", Namespace: corev1.NamespaceDefault}, endpoints)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(endpoints.Subsets[0].Ports[0].Name).To(Equal("https"))
			g.Expect(endpoints.Subsets[0].Ports[0].Port).To(Equal(int32(tc.expectedPort)))

			endpointSlice := &discoveryv1.EndpointSlice{}
			err = fakeClient.Get(t.Context(), client.ObjectKey{Name: "kubernetes", Namespace: corev1.NamespaceDefault}, endpointSlice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(endpoints.Subsets[0].Ports[0].Name).To(Equal("https"))
			g.Expect(endpoints.Subsets[0].Ports[0].Port).To(Equal(int32(tc.expectedPort)))
		})
	}
}

func TestReconcileKubeletConfig(t *testing.T) {
	t.Parallel()
	hcpNamespace := "hostedcontrolplane-namespace"
	hcNamespace := "openshift-config-managed"
	npName1 := "nodepool-test1"
	npName2 := "nodepool-test2"
	kubeletConfig1 := `
    apiVersion: machineconfiguration.openshift.io/v1
    kind: KubeletConfig
    metadata:
      name: set-max-pods
    spec:
      kubeletConfig:
        maxPods: 100
`
	testCases := []struct {
		name                           string
		hostedControlPlaneObjects      []client.Object
		existHostedControlPlaneObjects []client.Object
		expectedHostedClusterObjects   []client.Object
		preservedObjects               []client.Object
	}{
		{
			name: "When kubelet config exists in control plane namespace, it should copy to hosted cluster",
			hostedControlPlaneObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcpNamespace, kubeletConfig1),
			},
			expectedHostedClusterObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
		},
		{
			name: "When some ConfigMaps already exist, it should reconcile missing ones",
			hostedControlPlaneObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcpNamespace, kubeletConfig1),
				makeKubeletConfigConfigMap(netutil.ShortenName("foo", npName2, validation.LabelValueMaxLength), hcpNamespace, kubeletConfig1),
			},
			existHostedControlPlaneObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
			expectedHostedClusterObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
				makeKubeletConfigConfigMap(netutil.ShortenName("foo", npName2, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
		},
		{
			name: "When ConfigMaps are removed from source, it should delete from hosted cluster",
			hostedControlPlaneObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcpNamespace, kubeletConfig1),
			},
			existHostedControlPlaneObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
				makeKubeletConfigConfigMap(netutil.ShortenName("foo", npName2, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
			expectedHostedClusterObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
		},
		{
			// NodePool still active (another CM exists in HCP namespace with the same NodePoolLabel),
			// but this particular source CM is transiently absent — preserve the guest copy.
			name: "When source CM is transiently absent, it should not delete the mirrored guest-side CM",
			hostedControlPlaneObjects: []client.Object{
				// Another CM for the same NodePool proves it is still active.
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("baz", npName1, validation.LabelValueMaxLength), hcpNamespace, npName1, kubeletConfig1),
			},
			existHostedControlPlaneObjects: []client.Object{
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, npName1, kubeletConfig1),
				// The "baz" CM is expected on the guest side too (reconciled from the HCP-namespace source above).
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("baz", npName1, validation.LabelValueMaxLength), hcNamespace, npName1, kubeletConfig1),
			},
			expectedHostedClusterObjects: []client.Object{
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, npName1, kubeletConfig1),
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("baz", npName1, validation.LabelValueMaxLength), hcNamespace, npName1, kubeletConfig1),
			},
		},
		{
			// Defensive: this path is only reachable for CMs created before NTOMirroredConfigLabel was introduced.
			name:                      "When source CM is absent and guest CM is not mirrored, it should be deleted",
			hostedControlPlaneObjects: []client.Object{},
			existHostedControlPlaneObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
			expectedHostedClusterObjects: []client.Object{},
		},
		{
			// NodePool deleted: its finalizer has removed all CMs from the HCP namespace,
			// so the orphaned guest-side mirrored CM should be cleaned up.
			name:                      "When NodePool is deleted, it should delete orphaned mirrored guest-side CM",
			hostedControlPlaneObjects: []client.Object{},
			existHostedControlPlaneObjects: []client.Object{
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, npName1, kubeletConfig1),
			},
			expectedHostedClusterObjects: []client.Object{},
		},
		{
			// Two NodePools: npName1 deleted (zero CMs in HCP namespace), npName2 still active.
			// Only npName1's orphaned guest CM should be deleted; npName2's should be preserved.
			name: "When one NodePool is deleted and another is active, only the deleted NodePool's orphaned CM is removed",
			hostedControlPlaneObjects: []client.Object{
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("foo", npName2, validation.LabelValueMaxLength), hcpNamespace, npName2, kubeletConfig1),
			},
			existHostedControlPlaneObjects: []client.Object{
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, npName1, kubeletConfig1),
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("foo", npName2, validation.LabelValueMaxLength), hcNamespace, npName2, kubeletConfig1),
			},
			expectedHostedClusterObjects: []client.Object{
				makeMirroredKubeletConfigConfigMap(netutil.ShortenName("foo", npName2, validation.LabelValueMaxLength), hcNamespace, npName2, kubeletConfig1),
			},
		},
		{
			// Defensive: mirrored CM without NodePoolLabel cannot be attributed to any NodePool,
			// so preserve it to avoid spurious MCO rollouts.
			name:                      "When mirrored CM has no NodePoolLabel, it should be preserved",
			hostedControlPlaneObjects: []client.Object{},
			existHostedControlPlaneObjects: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "orphan-no-np-label",
						Namespace: hcNamespace,
						Labels: map[string]string{
							hyperv1.KubeletConfigConfigMapLabel: "true",
							hyperv1.NTOMirroredConfigLabel:      "true",
						},
					},
					Data: map[string]string{"config": kubeletConfig1},
				},
			},
			expectedHostedClusterObjects: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "orphan-no-np-label",
						Namespace: hcNamespace,
						Labels: map[string]string{
							hyperv1.KubeletConfigConfigMapLabel: "true",
							hyperv1.NTOMirroredConfigLabel:      "true",
						},
					},
					Data: map[string]string{"config": kubeletConfig1},
				},
			},
		},
		{
			name: "When guest CM is immutable but not a KubeletConfig, it should not be deleted",
			hostedControlPlaneObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcpNamespace, kubeletConfig1),
			},
			existHostedControlPlaneObjects: []client.Object{
				// Immutable CM without KubeletConfigConfigMapLabel — should be left alone.
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "unrelated-immutable-cm",
						Namespace: hcNamespace,
						Labels:    map[string]string{"some-other-label": "true"},
					},
					Immutable: ptr.To(true),
					Data:      map[string]string{"key": "value"},
				},
			},
			expectedHostedClusterObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
			preservedObjects: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "unrelated-immutable-cm",
						Namespace: hcNamespace,
					},
				},
			},
		},
		{
			name: "When guest CM is immutable, it should be deleted and recreated as mutable",
			hostedControlPlaneObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcpNamespace, kubeletConfig1),
			},
			existHostedControlPlaneObjects: []client.Object{
				makeImmutableKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
			expectedHostedClusterObjects: []client.Object{
				makeKubeletConfigConfigMap(netutil.ShortenName("bar", npName1, validation.LabelValueMaxLength), hcNamespace, kubeletConfig1),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cpFakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.hostedControlPlaneObjects...).Build()
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.existHostedControlPlaneObjects...).Build()
			r := &reconciler{
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
				client:                 fakeClient,
				cpClient:               cpFakeClient,
			}
			g.Expect(r.reconcileKubeletConfig(t.Context())).To(Succeed())
			for _, obj := range tc.expectedHostedClusterObjects {
				actual := &corev1.ConfigMap{}
				g.Expect(r.client.Get(t.Context(), client.ObjectKeyFromObject(obj), actual)).To(Succeed(), "failed to get %s", client.ObjectKeyFromObject(obj))
				g.Expect(actual.Immutable).To(BeNil(), "recreated ConfigMap %s should be mutable", client.ObjectKeyFromObject(obj))
			}
			for _, obj := range tc.preservedObjects {
				actual := &corev1.ConfigMap{}
				g.Expect(r.client.Get(t.Context(), client.ObjectKeyFromObject(obj), actual)).To(Succeed(),
					"preserved object %s should still exist after reconcile", client.ObjectKeyFromObject(obj))
			}
			listOpts := []client.ListOption{
				client.InNamespace(hcNamespace),
				client.MatchingLabels{
					hyperv1.KubeletConfigConfigMapLabel: "true",
				},
			}
			cmList := &corev1.ConfigMapList{}
			g.Expect(r.client.List(t.Context(), cmList, listOpts...)).To(Succeed(), "failed to list KubeletConfig ConfigMap")
			expectedLen := len(tc.expectedHostedClusterObjects)
			g.Expect(cmList.Items).To(HaveLen(expectedLen), "more ConfigMaps found then expected; got=%d want=%", len(cmList.Items), expectedLen)
		})
	}
}

func TestBuildAWSWebIdentityCredentials(t *testing.T) {
	t.Parallel()
	type args struct {
		roleArn string
		region  string
	}
	type test struct {
		name    string
		args    args
		wantErr bool
		want    string
	}
	tests := []test{
		{
			name: "When role ARN is empty, it should return error",
			args: args{
				roleArn: "",
				region:  "us-east-1",
			},
			wantErr: true,
		},
		{
			name:    "When region is empty, it should return error",
			wantErr: true,
			args: args{
				roleArn: "arn:aws:iam::123456789012:role/some-role",
				region:  "",
			},
		},
		{
			name:    "When role ARN and region are valid, it should return populated credentials template",
			wantErr: false,
			args: args{
				roleArn: "arn:aws:iam::123456789012:role/some-role",
				region:  "us-east-1",
			},
			want: `[default]
role_arn = arn:aws:iam::123456789012:role/some-role
web_identity_token_file = /var/run/secrets/openshift/serviceaccount/token
sts_regional_endpoints = regional
region = us-east-1
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			creds, err := buildAWSWebIdentityCredentials(tt.args.roleArn, tt.args.region)
			if (err != nil) != tt.wantErr {
				t.Errorf("buildAWSWebIdentityCredentials err = %v, wantErr = %v", err, tt.wantErr)
				return
			}
			if creds != tt.want {
				t.Errorf("expected creds:\n%s, but got:\n%s", tt.want, creds)
			}
		})
	}
}

func TestReconcileOpenStackCredentialsSecret(t *testing.T) {
	const namespace = "openshift-manila-csi-driver"
	const name = "manila-cloud-credentials"
	tests := []struct {
		name             string
		missingNamespace bool
		existingSecret   bool
		getError         error
		writeError       error
		expectedError    string
	}{
		{
			name: "When the namespace exists, it should create the credentials secret",
		},
		{
			name:           "When the secret exists, it should update the cloud configuration",
			existingSecret: true,
		},
		{
			name:             "When the namespace is missing, it should defer credentials until the namespace exists",
			missingNamespace: true,
		},
		{
			name:          "When reading the namespace fails, it should return the error",
			getError:      apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, namespace, fmt.Errorf("access denied")),
			expectedError: "failed to get secret namespace openshift-manila-csi-driver",
		},
		{
			name:          "When writing the secret fails, it should return the error",
			writeError:    fmt.Errorf("API server unavailable"),
			expectedError: "failed to reconcile secret openshift-manila-csi-driver/manila-cloud-credentials",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			key := client.ObjectKey{Namespace: namespace, Name: name}
			var objects []client.Object
			if !tt.missingNamespace {
				objects = append(objects, ns)
			}
			if tt.existingSecret {
				objects = append(objects, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
					Data: map[string][]byte{
						"clouds.yaml": []byte("clouds:\n  openstack:\n    auth:\n      auth_url: https://new-identity.openstack.org/v3\n"),
						"cloud.conf":  []byte("old configuration"),
						"cacert":      []byte("old CA certificate"),
					},
				})
			}
			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Namespace); ok && tt.getError != nil {
						return tt.getError
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			r := &reconciler{
				client:                 guestClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}
			if tt.writeError != nil {
				r.CreateOrUpdateProvider = &errorCreateOrUpdater{err: tt.writeError}
			}
			platform := &hyperv1.OpenStackPlatformSpec{
				IdentityRef: hyperv1.OpenStackIdentityReference{CloudName: "openstack"},
			}
			credentials := &corev1.Secret{Data: map[string][]byte{
				"clouds.yaml": []byte("clouds:\n  openstack:\n    auth:\n      auth_url: https://identity.openstack.org/v3\n"),
			}}

			originalCredentials := credentials.DeepCopy()
			err := r.reconcileOpenStackCredentialsSecret(ctx, platform, namespace, name, credentials, nil, nil)
			g.Expect(credentials).To(Equal(originalCredentials), "reconciliation should not mutate the source credentials")
			if tt.expectedError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.expectedError)))
				if tt.getError != nil {
					g.Expect(err).To(MatchError(ContainSubstring(tt.getError.Error())))
				}
				if tt.writeError != nil {
					g.Expect(err).To(MatchError(ContainSubstring(tt.writeError.Error())))
				}
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			secret := &corev1.Secret{}
			if tt.missingNamespace {
				// The fake client allows secrets in absent namespaces, so this also
				// verifies that the deferred reconciliation did not write a secret.
				g.Expect(apierrors.IsNotFound(guestClient.Get(ctx, key, secret))).To(BeTrue())
				g.Expect(apierrors.IsNotFound(guestClient.Get(ctx, client.ObjectKey{Name: namespace}, &corev1.Namespace{}))).To(BeTrue())
				g.Expect(guestClient.Create(ctx, ns)).To(Succeed())
				g.Expect(r.reconcileOpenStackCredentialsSecret(ctx, platform, namespace, name, credentials, nil, nil)).To(Succeed())
				g.Expect(credentials).To(Equal(originalCredentials), "reconciliation should not mutate the source credentials")
			}
			g.Expect(guestClient.Get(ctx, key, secret)).To(Succeed())
			g.Expect(secret.Data["clouds.yaml"]).To(Equal(credentials.Data["clouds.yaml"]))
			g.Expect(string(secret.Data["cloud.conf"])).To(ContainSubstring("cloud = openstack\n"))
			g.Expect(secret.Data).To(HaveLen(2), "reconciliation should remove target-only keys, including stale CA data")
		})
	}
}

func makeKubeletConfigConfigMap(name, namespace, data string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				hyperv1.KubeletConfigConfigMapLabel: "true",
			},
		},
		Data: map[string]string{
			"config": data,
		},
	}
}

func makeMirroredKubeletConfigConfigMap(name, namespace, nodePoolName, data string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				hyperv1.KubeletConfigConfigMapLabel: "true",
				hyperv1.NTOMirroredConfigLabel:      "true",
				hyperv1.NodePoolLabel:               nodePoolName,
			},
		},
		Data: map[string]string{
			"config": data,
		},
	}
}

func makeImmutableKubeletConfigConfigMap(name, namespace, data string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				hyperv1.KubeletConfigConfigMapLabel: "true",
			},
		},
		Immutable: ptr.To(true),
		Data: map[string]string{
			"config": data,
		},
	}
}

func TestReconcileAuthOIDC(t *testing.T) {
	testNamespace := "master-cluster1"
	testHCPName := "cluster1"

	tests := map[string]struct {
		inputHCP                *hyperv1.HostedControlPlane
		inputCPObjects          []client.Object
		expectIssuerCAConfigMap bool
		expectOIDCClientSecrets []string
		expectErrors            bool
		expectedErrorMessages   []string
		setAROHCP               bool
	}{
		"When OAuth is enabled, it should not copy OIDC resources": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						OAuth: &configv1.OAuthSpec{
							IdentityProviders: []configv1.IdentityProvider{
								{
									Name: "test-provider",
									IdentityProviderConfig: configv1.IdentityProviderConfig{
										Type: configv1.IdentityProviderTypeHTPasswd,
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects:          []client.Object{},
			expectIssuerCAConfigMap: false,
			expectOIDCClientSecrets: []string{},
			expectErrors:            false,
		},
		"When OAuth is disabled with no OIDC providers, it should not copy anything": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
						},
					},
				},
			},
			inputCPObjects:          []client.Object{},
			expectIssuerCAConfigMap: false,
			expectOIDCClientSecrets: []string{},
			expectErrors:            false,
		},
		"When OAuth is disabled with OIDC CA configmap, it should copy CA": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "test-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://example.com",
										CertificateAuthority: configv1.ConfigMapNameReference{
											Name: "oidc-ca-bundle",
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "oidc-ca-bundle",
						Namespace: testNamespace,
					},
					Data: map[string]string{
						"ca-bundle.crt": "test-ca-certificate",
					},
				},
			},
			expectIssuerCAConfigMap: true,
			expectOIDCClientSecrets: []string{},
			expectErrors:            false,
		},
		"When OAuth is disabled with OIDC clients, it should copy client secrets": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "test-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://example.com",
									},
									OIDCClients: []configv1.OIDCClientConfig{
										{
											ComponentName:      "console",
											ComponentNamespace: "openshift-console",
											ClientID:           "console-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "console-client-secret",
											},
										},
										{
											ComponentName:      "cli",
											ComponentNamespace: "openshift-authentication",
											ClientID:           "cli-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "cli-client-secret",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "console-client-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"clientSecret": []byte("console-secret-value"),
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cli-client-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"clientSecret": []byte("cli-secret-value"),
					},
				},
			},
			expectIssuerCAConfigMap: false,
			expectOIDCClientSecrets: []string{"console-client-secret", "cli-client-secret"},
			expectErrors:            false,
		},
		"When OAuth is disabled with OIDC CA and client secrets, it should copy both": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "test-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://example.com",
										CertificateAuthority: configv1.ConfigMapNameReference{
											Name: "oidc-ca-bundle",
										},
									},
									OIDCClients: []configv1.OIDCClientConfig{
										{
											ComponentName:      "console",
											ComponentNamespace: "openshift-console",
											ClientID:           "console-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "console-client-secret",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "oidc-ca-bundle",
						Namespace: testNamespace,
					},
					Data: map[string]string{
						"ca-bundle.crt": "test-ca-certificate",
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "console-client-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"clientSecret": []byte("console-secret-value"),
					},
				},
			},
			expectIssuerCAConfigMap: true,
			expectOIDCClientSecrets: []string{"console-client-secret"},
			expectErrors:            false,
		},
		"When OAuth is disabled with mixed OIDC clients, it should copy only confidential client secret": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "test-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://example.com",
									},
									OIDCClients: []configv1.OIDCClientConfig{
										{
											ComponentName:      "console",
											ComponentNamespace: "openshift-console",
											ClientID:           "console-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "console-client-secret",
											},
										},
										{
											ComponentName:      "cli",
											ComponentNamespace: "openshift-authentication",
											ClientID:           "cli-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "console-client-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"clientSecret": []byte("console-secret-value"),
					},
				},
			},
			expectIssuerCAConfigMap: false,
			expectOIDCClientSecrets: []string{"console-client-secret"},
			expectErrors:            false,
		},
		"When ARO-HCP has hosted-cluster-sourced client secret, it should not copy the secret": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Private: hyperv1.AzurePrivateSpec{
								Type: hyperv1.AzurePrivateTypeSwift,
								Swift: hyperv1.AzureSwiftSpec{
									PodNetworkInstance: "test-pni",
								},
							},
							AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
								AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
							},
						},
					},
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "test-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://example.com",
									},
									OIDCClients: []configv1.OIDCClientConfig{
										{
											ComponentName:      "console",
											ComponentNamespace: "openshift-console",
											ClientID:           "console-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "console-client-secret",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "console-client-secret",
						Namespace: testNamespace,
						Annotations: map[string]string{
							hyperv1.HostedClusterSourcedAnnotation: "true",
						},
					},
				},
			},
			expectIssuerCAConfigMap: false,
			expectOIDCClientSecrets: []string{},
			expectErrors:            false,
			setAROHCP:               true,
		},
		"When non-ARO-HCP has hosted-cluster-sourced annotation, it should still copy the secret": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "test-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://example.com",
									},
									OIDCClients: []configv1.OIDCClientConfig{
										{
											ComponentName:      "console",
											ComponentNamespace: "openshift-console",
											ClientID:           "console-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "console-client-secret",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "console-client-secret",
						Namespace: testNamespace,
						Annotations: map[string]string{
							hyperv1.HostedClusterSourcedAnnotation: "true",
						},
					},
					Data: map[string][]byte{
						"clientSecret": []byte("console-secret-value"),
					},
				},
			},
			expectIssuerCAConfigMap: false,
			expectOIDCClientSecrets: []string{"console-client-secret"},
			expectErrors:            false,
			setAROHCP:               false,
		},
		"When OAuth is disabled but CA configmap is missing, it should return error": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "test-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://example.com",
										CertificateAuthority: configv1.ConfigMapNameReference{
											Name: "missing-ca-bundle",
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects:          []client.Object{},
			expectIssuerCAConfigMap: false,
			expectOIDCClientSecrets: []string{},
			expectErrors:            true,
			expectedErrorMessages:   []string{"failed to get issuer CA configmap missing-ca-bundle"},
		},
		"When OAuth is disabled but client secret is missing, it should return error": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "test-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://example.com",
									},
									OIDCClients: []configv1.OIDCClientConfig{
										{
											ComponentName:      "console",
											ComponentNamespace: "openshift-console",
											ClientID:           "console-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "missing-client-secret",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects:          []client.Object{},
			expectIssuerCAConfigMap: false,
			expectOIDCClientSecrets: []string{},
			expectErrors:            true,
			expectedErrorMessages:   []string{"failed to get OIDCClient secret missing-client-secret"},
		},
		"When OAuth is disabled with multiple OIDC providers, it should handle first provider only": {
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testHCPName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Authentication: &configv1.AuthenticationSpec{
							Type: configv1.AuthenticationTypeOIDC,
							OIDCProviders: []configv1.OIDCProvider{
								{
									Name: "first-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://first.example.com",
										CertificateAuthority: configv1.ConfigMapNameReference{
											Name: "first-ca-bundle",
										},
									},
									OIDCClients: []configv1.OIDCClientConfig{
										{
											ComponentName:      "console",
											ComponentNamespace: "openshift-console",
											ClientID:           "first-console-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "first-console-secret",
											},
										},
									},
								},
								{
									Name: "second-oidc-provider",
									Issuer: configv1.TokenIssuer{
										URL: "https://second.example.com",
										CertificateAuthority: configv1.ConfigMapNameReference{
											Name: "second-ca-bundle",
										},
									},
									OIDCClients: []configv1.OIDCClientConfig{
										{
											ComponentName:      "console",
											ComponentNamespace: "openshift-console",
											ClientID:           "second-console-client",
											ClientSecret: configv1.SecretNameReference{
												Name: "second-console-secret",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			inputCPObjects: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "first-ca-bundle",
						Namespace: testNamespace,
					},
					Data: map[string]string{
						"ca-bundle.crt": "first-ca-certificate",
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "second-ca-bundle",
						Namespace: testNamespace,
					},
					Data: map[string]string{
						"ca-bundle.crt": "second-ca-certificate",
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "first-console-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"clientSecret": []byte("first-console-secret-value"),
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "second-console-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"clientSecret": []byte("second-console-secret-value"),
					},
				},
			},
			expectIssuerCAConfigMap: true,
			expectOIDCClientSecrets: []string{"first-console-secret"}, // Only first provider should be processed
			expectErrors:            false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			cpClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(test.inputCPObjects...).
				Build()

			hcClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				Build()

			r := &reconciler{
				client:                 hcClient,
				cpClient:               cpClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}

			if test.setAROHCP {
				azureutil.SetAsAroHCPTest(t)
			}

			// Verify that CA configmaps and OIDC client secrets don't exist in hosted cluster before reconciliation
			if test.expectIssuerCAConfigMap {
				provider := test.inputHCP.Spec.Configuration.Authentication.OIDCProviders[0]
				caConfigMap := &corev1.ConfigMap{}
				err := hcClient.Get(ctx, client.ObjectKey{
					Namespace: ConfigNamespace,
					Name:      provider.Issuer.CertificateAuthority.Name,
				}, caConfigMap)
				g.Expect(err).To(HaveOccurred())
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "CA configmap should not exist before reconciliation")
			}

			for _, secretName := range test.expectOIDCClientSecrets {
				clientSecret := &corev1.Secret{}
				err := hcClient.Get(ctx, client.ObjectKey{
					Namespace: ConfigNamespace,
					Name:      secretName,
				}, clientSecret)
				g.Expect(err).To(HaveOccurred())
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "OIDC client secret should not exist before reconciliation")
			}

			err := r.reconcileAuthOIDC(ctx, test.inputHCP)

			if test.expectErrors {
				g.Expect(err).To(HaveOccurred())
				errorStr := err.Error()
				for _, expectedMsg := range test.expectedErrorMessages {
					g.Expect(errorStr).To(ContainSubstring(expectedMsg))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			// Check if issuer CA configmap was copied to openshift-config namespace
			if test.expectIssuerCAConfigMap {
				if test.inputHCP.Spec.Configuration != nil &&
					test.inputHCP.Spec.Configuration.Authentication != nil &&
					len(test.inputHCP.Spec.Configuration.Authentication.OIDCProviders) > 0 {
					provider := test.inputHCP.Spec.Configuration.Authentication.OIDCProviders[0]
					caConfigMap := &corev1.ConfigMap{}
					err := hcClient.Get(ctx, client.ObjectKey{
						Namespace: ConfigNamespace,
						Name:      provider.Issuer.CertificateAuthority.Name,
					}, caConfigMap)
					g.Expect(err).ToNot(HaveOccurred())
					// Get expected CA certificate from the test case input objects
					expectedCA := ""
					for _, obj := range test.inputCPObjects {
						if cm, ok := obj.(*corev1.ConfigMap); ok && cm.Name == provider.Issuer.CertificateAuthority.Name {
							expectedCA = cm.Data["ca-bundle.crt"]
							break
						}
					}
					g.Expect(caConfigMap.Data["ca-bundle.crt"]).To(Equal(expectedCA))
				}
			}

			// Check if OIDC client secrets were copied to openshift-config namespace
			for _, secretName := range test.expectOIDCClientSecrets {
				clientSecret := &corev1.Secret{}
				err := hcClient.Get(ctx, client.ObjectKey{
					Namespace: ConfigNamespace,
					Name:      secretName,
				}, clientSecret)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(clientSecret.Data["clientSecret"]).ToNot(BeEmpty())
			}

			// Verify that unexpected resources were not created
			if !test.expectIssuerCAConfigMap &&
				test.inputHCP.Spec.Configuration != nil &&
				test.inputHCP.Spec.Configuration.Authentication != nil &&
				len(test.inputHCP.Spec.Configuration.Authentication.OIDCProviders) > 0 {
				provider := test.inputHCP.Spec.Configuration.Authentication.OIDCProviders[0]
				if provider.Issuer.CertificateAuthority.Name != "" {
					caConfigMap := &corev1.ConfigMap{}
					err := hcClient.Get(ctx, client.ObjectKey{
						Namespace: ConfigNamespace,
						Name:      provider.Issuer.CertificateAuthority.Name,
					}, caConfigMap)
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				}
			}
			// Verify that no unexpected client secrets were copied
			secretList := &corev1.SecretList{}
			err = hcClient.List(ctx, secretList, client.InNamespace(ConfigNamespace))
			g.Expect(err).ToNot(HaveOccurred())

			expectedSecrets := sets.New(test.expectOIDCClientSecrets...)

			for _, secret := range secretList.Items {
				if !expectedSecrets.Has(secret.Name) {
					t.Errorf("unexpected OIDC client secret copied: %s", secret.Name)
				}
			}
		})
	}
}

func newCondition(conditionType string, status metav1.ConditionStatus, reason, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:    conditionType,
		Reason:  reason,
		Status:  status,
		Message: message,
	}
}

func TestReconciler_ReconcileKonnectivityAgent(t *testing.T) {
	t.Parallel()
	const (
		releaseImage         = "quay.io/openshift-release-dev/ocp-release:5.1.0-x86_64"
		restartDate          = "2026-11-10T13:00:00Z"
		agentImage           = "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:7f0d2c8a3b1e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a"
		sourceReadErrPrefix  = "failed to get control plane konnectivity agent secret: "
		hostedWriteErrPrefix = "failed to reconcile konnectivity agent secret: "
		daemonSetErrPrefix   = "failed to reconcile konnectivity agent daemonset: "
	)
	errSourceUnavailable := errors.New("control plane API server unavailable")
	errHostedUnavailable := errors.New("hosted cluster API server unavailable")
	errDaemonSetUpdate := errors.New("hosted cluster rejected the DaemonSet update")
	hashAnnotation := konnectivity.AgentSecretHashAnnotation
	hostedAgentSecretKey := client.ObjectKeyFromObject(manifests.KonnectivityAgentSecret())
	hostedAgentDaemonSetKey := client.ObjectKeyFromObject(hccomanifests.KonnectivityAgentDaemonSet())
	sourceAgentSecretKey := client.ObjectKeyFromObject(manifests.KonnectivityControlPlaneAgentSecret(fakeHCP().Namespace))

	agentData := func(cert, key string) map[string][]byte {
		return map[string][]byte{
			corev1.TLSCertKey:       []byte("fake-agent-cert-" + cert),
			corev1.TLSPrivateKeyKey: []byte("fake-agent-key-" + key),
			"ca.crt":                []byte("fake-konnectivity-signer-ca"),
		}
	}
	releaseImageInfo := &releaseinfo.ReleaseImage{
		ImageStream: &imageapi.ImageStream{
			Spec: imageapi.ImageStreamSpec{
				Tags: []imageapi.TagReference{
					{Name: "apiserver-network-proxy", From: &corev1.ObjectReference{Name: agentImage}},
				},
			},
		},
	}

	type testEnv struct {
		r                   *reconciler
		hcp                 *hyperv1.HostedControlPlane
		cpClient            client.Client
		hostedClient        client.Client
		failSourceRead      bool
		failHostedWrite     bool
		failDaemonSetUpdate bool
	}
	newEnv := func(sourceData map[string][]byte) *testEnv {
		env := &testEnv{hcp: fakeHCP()}
		env.hcp.Spec.ReleaseImage = releaseImage

		cpObjects := []client.Object{fakeControlPlaneKonnectivityCAConfigMap()}
		if sourceData != nil {
			source := manifests.KonnectivityControlPlaneAgentSecret(env.hcp.Namespace)
			source.Data = sourceData
			cpObjects = append(cpObjects, source)
		}
		env.cpClient = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cpObjects...).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret && env.failSourceRead && key == sourceAgentSecretKey {
					return errSourceUnavailable
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

		shouldFailWrite := func(obj client.Object) bool {
			_, isSecret := obj.(*corev1.Secret)
			return isSecret && env.failHostedWrite && client.ObjectKeyFromObject(obj) == hostedAgentSecretKey
		}
		env.hostedClient = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(manifests.NamespaceKubeSystem(), globalconfig.ProxyConfig()).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if shouldFailWrite(obj) {
					return errHostedUnavailable
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if shouldFailWrite(obj) {
					return errHostedUnavailable
				}
				if _, isDaemonSet := obj.(*appsv1.DaemonSet); isDaemonSet && env.failDaemonSetUpdate && client.ObjectKeyFromObject(obj) == hostedAgentDaemonSetKey {
					return errDaemonSetUpdate
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()

		env.r = &reconciler{
			client:                    env.hostedClient,
			cpClient:                  env.cpClient,
			CreateOrUpdateProvider:    upsert.New(false),
			konnectivityServerAddress: "konnectivity-clusters-example.apps.mgmt.example.com",
			konnectivityServerPort:    443,
		}
		return env
	}
	reconcile := func(t *testing.T, env *testEnv) error {
		t.Helper()
		return env.r.reconcileKonnectivityAgent(t.Context(), env.hcp, releaseImageInfo)
	}
	getDaemonSet := func(t *testing.T, env *testEnv) *appsv1.DaemonSet {
		t.Helper()
		daemonset := hccomanifests.KonnectivityAgentDaemonSet()
		NewWithT(t).Expect(env.hostedClient.Get(t.Context(), client.ObjectKeyFromObject(daemonset), daemonset)).To(Succeed())
		return daemonset
	}
	getHostedAgentSecret := func(t *testing.T, env *testEnv) *corev1.Secret {
		t.Helper()
		secret := manifests.KonnectivityAgentSecret()
		NewWithT(t).Expect(env.hostedClient.Get(t.Context(), client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		return secret
	}
	setSourceData := func(t *testing.T, env *testEnv, data map[string][]byte) {
		t.Helper()
		g := NewWithT(t)
		source := manifests.KonnectivityControlPlaneAgentSecret(env.hcp.Namespace)
		g.Expect(env.cpClient.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
		source.Data = data
		g.Expect(env.cpClient.Update(t.Context(), source)).To(Succeed())
	}

	t.Run("When the agent secret is copied to the hosted cluster, it should set the hash annotation to the hash of the copied data", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		data := agentData("agent-cert-1", "agent-key-1")
		env := newEnv(data)

		g.Expect(reconcile(t, env)).To(Succeed())

		hostedSecret := getHostedAgentSecret(t, env)
		g.Expect(hostedSecret.Data).To(Equal(data))
		annotations := getDaemonSet(t, env).Spec.Template.Annotations
		g.Expect(annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(hostedSecret.Data)))
		g.Expect(annotations).To(HaveKeyWithValue(hyperv1.ReleaseImageAnnotation, releaseImage))
		g.Expect(annotations).ToNot(HaveKey(hyperv1.RestartDateAnnotation))
	})

	t.Run("When the HostedControlPlane has a restart-date annotation, it should keep the release-image and restart-date annotations alongside the hash", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		data := agentData("agent-cert-1", "agent-key-1")
		env := newEnv(data)
		env.hcp.Annotations = map[string]string{hyperv1.RestartDateAnnotation: restartDate}

		g.Expect(reconcile(t, env)).To(Succeed())

		g.Expect(getDaemonSet(t, env).Spec.Template.Annotations).To(Equal(map[string]string{
			hyperv1.ReleaseImageAnnotation: releaseImage,
			hyperv1.RestartDateAnnotation:  restartDate,
			hashAnnotation:                 util.HashSimple(data),
		}))
	})

	t.Run("When the agent certificate or key changes, it should copy the new data and change the pod template", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		env := newEnv(agentData("agent-cert-1", "agent-key-1"))
		g.Expect(reconcile(t, env)).To(Succeed())
		initial := getDaemonSet(t, env)

		rotatedCert := agentData("agent-cert-2", "agent-key-1")
		setSourceData(t, env, rotatedCert)
		g.Expect(reconcile(t, env)).To(Succeed())
		g.Expect(getHostedAgentSecret(t, env).Data).To(Equal(rotatedCert))
		afterCertRotation := getDaemonSet(t, env)
		g.Expect(afterCertRotation.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(rotatedCert)))
		g.Expect(afterCertRotation.Spec.Template.Annotations[hashAnnotation]).ToNot(Equal(initial.Spec.Template.Annotations[hashAnnotation]))
		g.Expect(afterCertRotation.ResourceVersion).ToNot(Equal(initial.ResourceVersion))

		rotatedKey := agentData("agent-cert-2", "agent-key-2")
		setSourceData(t, env, rotatedKey)
		g.Expect(reconcile(t, env)).To(Succeed())
		g.Expect(getHostedAgentSecret(t, env).Data).To(Equal(rotatedKey))
		afterKeyRotation := getDaemonSet(t, env)
		g.Expect(afterKeyRotation.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(rotatedKey)))
		g.Expect(afterKeyRotation.Spec.Template.Annotations[hashAnnotation]).ToNot(Equal(afterCertRotation.Spec.Template.Annotations[hashAnnotation]))
	})

	t.Run("When the agent secret data is unchanged, it should not update the DaemonSet on later reconciles", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		data := agentData("agent-cert-1", "agent-key-1")
		env := newEnv(data)
		g.Expect(reconcile(t, env)).To(Succeed())
		initial := getDaemonSet(t, env)

		// Go randomizes map iteration order, so each reconcile may copy and hash the Secret data
		// in a different order. Repeating the reconcile proves that the hash, and therefore the
		// pod template, does not depend on that order and that no DaemonSet update is issued.
		for range 20 {
			g.Expect(reconcile(t, env)).To(Succeed())
			again := getDaemonSet(t, env)
			g.Expect(again.ResourceVersion).To(Equal(initial.ResourceVersion))
			g.Expect(again.Spec.Template).To(Equal(initial.Spec.Template))
		}
		g.Expect(initial.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(data)))
	})

	t.Run("When the control plane agent secret cannot be read, it should return the existing error and keep the previous hash", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		data := agentData("agent-cert-1", "agent-key-1")
		env := newEnv(data)
		g.Expect(reconcile(t, env)).To(Succeed())
		initial := getDaemonSet(t, env)

		env.failSourceRead = true
		err := reconcile(t, env)
		g.Expect(err).To(MatchError(errSourceUnavailable))
		g.Expect(err).To(MatchError(ContainSubstring(sourceReadErrPrefix + errSourceUnavailable.Error())))

		afterFailure := getDaemonSet(t, env)
		g.Expect(afterFailure.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(data)))
		g.Expect(afterFailure.ResourceVersion).To(Equal(initial.ResourceVersion))
	})

	t.Run("When writing the agent secret to the hosted cluster fails, it should return the existing error and keep the previous hash until the write succeeds", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		original := agentData("agent-cert-1", "agent-key-1")
		env := newEnv(original)
		g.Expect(reconcile(t, env)).To(Succeed())
		initial := getDaemonSet(t, env)

		rotated := agentData("agent-cert-2", "agent-key-2")
		setSourceData(t, env, rotated)
		env.failHostedWrite = true
		err := reconcile(t, env)
		g.Expect(err).To(MatchError(errHostedUnavailable))
		g.Expect(err).To(MatchError(ContainSubstring(hostedWriteErrPrefix + errHostedUnavailable.Error())))

		g.Expect(getHostedAgentSecret(t, env).Data).To(Equal(original))
		afterFailure := getDaemonSet(t, env)
		g.Expect(afterFailure.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(original)))
		g.Expect(afterFailure.ResourceVersion).To(Equal(initial.ResourceVersion))

		env.failHostedWrite = false
		g.Expect(reconcile(t, env)).To(Succeed())
		g.Expect(getHostedAgentSecret(t, env).Data).To(Equal(rotated))
		afterRecovery := getDaemonSet(t, env)
		g.Expect(afterRecovery.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(rotated)))
		g.Expect(afterRecovery.ResourceVersion).ToNot(Equal(initial.ResourceVersion))
	})

	t.Run("When the agent secret cannot be read and the DaemonSet has no previous hash, it should create the DaemonSet without a hash annotation", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		env := newEnv(nil)

		g.Expect(reconcile(t, env)).To(MatchError(ContainSubstring(sourceReadErrPrefix)))

		annotations := getDaemonSet(t, env).Spec.Template.Annotations
		g.Expect(annotations).ToNot(HaveKey(hashAnnotation))
		g.Expect(annotations).To(HaveKeyWithValue(hyperv1.ReleaseImageAnnotation, releaseImage))
		err := env.hostedClient.Get(t.Context(), hostedAgentSecretKey, &corev1.Secret{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	t.Run("When a DaemonSet without a hash annotation is reconciled after the agent secret is copied, it should add the hash once", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		data := agentData("agent-cert-1", "agent-key-1")
		env := newEnv(data)

		// The first write fails, so the DaemonSet is created without a hash annotation, which is
		// the state an existing cluster has before this hash was introduced.
		env.failHostedWrite = true
		err := reconcile(t, env)
		g.Expect(err).To(MatchError(errHostedUnavailable))
		g.Expect(err).To(MatchError(ContainSubstring(hostedWriteErrPrefix)))
		withoutHash := getDaemonSet(t, env)
		g.Expect(withoutHash.Spec.Template.Annotations).ToNot(HaveKey(hashAnnotation))
		g.Expect(withoutHash.Spec.Template.Annotations).To(HaveKeyWithValue(hyperv1.ReleaseImageAnnotation, releaseImage))

		env.failHostedWrite = false
		g.Expect(reconcile(t, env)).To(Succeed())
		withHash := getDaemonSet(t, env)
		g.Expect(withHash.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(data)))
		g.Expect(withHash.ResourceVersion).ToNot(Equal(withoutHash.ResourceVersion))

		g.Expect(reconcile(t, env)).To(Succeed())
		g.Expect(getDaemonSet(t, env).ResourceVersion).To(Equal(withHash.ResourceVersion))
	})

	t.Run("When the agent secret is copied but the DaemonSet update fails, it should keep the previous hash until a retry applies the new hash", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		original := agentData("agent-cert-1", "agent-key-1")
		env := newEnv(original)
		g.Expect(reconcile(t, env)).To(Succeed())
		initial := getDaemonSet(t, env)
		g.Expect(initial.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(original)))

		rotated := agentData("agent-cert-2", "agent-key-2")
		setSourceData(t, env, rotated)
		env.failDaemonSetUpdate = true
		err := reconcile(t, env)
		g.Expect(err).To(MatchError(errDaemonSetUpdate))
		// The DaemonSet failure is the only error: copying the rotated Secret succeeded.
		g.Expect(err).To(MatchError(daemonSetErrPrefix + errDaemonSetUpdate.Error()))

		// The rotated credentials reached the hosted cluster, but the stored DaemonSet keeps the old hash.
		hostedAfterFailure := getHostedAgentSecret(t, env)
		g.Expect(hostedAfterFailure.Data).To(Equal(rotated))
		afterFailure := getDaemonSet(t, env)
		g.Expect(afterFailure.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(original)))
		g.Expect(afterFailure.ResourceVersion).To(Equal(initial.ResourceVersion))

		// On retry the hosted Secret is already up to date, so its reconcile is a no-op,
		// but the hash must still be computed and applied to the DaemonSet.
		env.failDaemonSetUpdate = false
		g.Expect(reconcile(t, env)).To(Succeed())
		g.Expect(getHostedAgentSecret(t, env).ResourceVersion).To(Equal(hostedAfterFailure.ResourceVersion))
		afterRetry := getDaemonSet(t, env)
		g.Expect(afterRetry.Spec.Template.Annotations).To(HaveKeyWithValue(hashAnnotation, util.HashSimple(rotated)))
		g.Expect(afterRetry.ResourceVersion).ToNot(Equal(initial.ResourceVersion))

		g.Expect(reconcile(t, env)).To(Succeed())
		g.Expect(getDaemonSet(t, env).ResourceVersion).To(Equal(afterRetry.ResourceVersion))
	})
}

func TestReconcileDataPlaneConnectionAvailable(t *testing.T) {
	t.Parallel()
	newKonnectivityAgentPod := func(name string, phase corev1.PodPhase) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "kube-system",
				Labels:    map[string]string{"app": "konnectivity-agent"},
			},
			Status: corev1.PodStatus{
				Phase: phase,
			},
		}
	}
	newRunningNode := func(name string) corev1.Node {
		return corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Spec: corev1.NodeSpec{
				Unschedulable: false,
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady,
						Status: corev1.ConditionTrue,
					},
				},
			},
		}
	}

	tests := []struct {
		name              string
		hcp               *hyperv1.HostedControlPlane
		wantErr           bool
		expectedCondition *metav1.Condition
		pods              []corev1.Pod
		nodes             []corev1.Node
		mockedGetPodLogs  func(context context.Context, clientet *clientset.Clientset, namespace, name, container string) ([]byte, error)
	}{
		{
			name:    "When no worker nodes exist, it should set condition to Unknown",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(string(hyperv1.DataPlaneConnectionAvailable),
				metav1.ConditionUnknown, hyperv1.DataPlaneConnectionNoWorkerNodesAvailableReason, "No worker nodes available"),
			nodes: []corev1.Node{}, // no Nodes
			mockedGetPodLogs: func(context context.Context,
				clientet *clientset.Clientset,
				namespace, name,
				container string) ([]byte, error) {
				return nil, nil
			},
		},
		{
			name:    "When no konnectivity-agent pods exist, it should set condition to False",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(string(hyperv1.DataPlaneConnectionAvailable),
				metav1.ConditionFalse, hyperv1.DataPlaneConnectionNoKonnectivityAgentPodsNotFoundReason, "Couldn't find any konnectivity-agent running in data plane"),
			nodes: []corev1.Node{newRunningNode("node1")},
			pods:  []corev1.Pod{}, // no Pods
			mockedGetPodLogs: func(context context.Context,
				clientet *clientset.Clientset,
				namespace, name,
				container string) ([]byte, error) {
				return nil, nil
			},
		},
		{
			name:    "When only pending konnectivity-agent pods exist, it should set condition to False",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(string(hyperv1.DataPlaneConnectionAvailable),
				metav1.ConditionFalse, hyperv1.DataPlaneConnectionNoKonnectivityAgentPodsNotFoundReason, "Couldn't find any konnectivity-agent running in data plane"),
			nodes: []corev1.Node{newRunningNode("node1")},
			pods:  []corev1.Pod{newKonnectivityAgentPod("konnectivity-agent-rdax", corev1.PodPending)},
			mockedGetPodLogs: func(context context.Context,
				clientet *clientset.Clientset,
				namespace, name,
				container string) ([]byte, error) {
				return nil, nil
			},
		},
		{
			name:    "When one konnectivity-agent pod is running, it should set condition to True",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(string(hyperv1.DataPlaneConnectionAvailable),
				metav1.ConditionTrue, hyperv1.AsExpectedReason, hyperv1.AllIsWellMessage),
			nodes: []corev1.Node{newRunningNode("node1")},
			pods:  []corev1.Pod{newKonnectivityAgentPod("konnectivity-agent-rdax", corev1.PodRunning)},
			mockedGetPodLogs: func(context context.Context,
				clientet *clientset.Clientset,
				namespace, name,
				container string) ([]byte, error) {
				return []byte("this is the log my friend"), nil
			},
		},
		{
			name:    "When many konnectivity-agent pods exist with one running, it should set condition to True",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(string(hyperv1.DataPlaneConnectionAvailable),
				metav1.ConditionTrue, hyperv1.AsExpectedReason, hyperv1.AllIsWellMessage),
			nodes: []corev1.Node{newRunningNode("node1")},
			pods: []corev1.Pod{newKonnectivityAgentPod("konnectivity-agent-rdax1", corev1.PodPending),
				newKonnectivityAgentPod("konnectivity-agent-rdax2", corev1.PodPending),
				newKonnectivityAgentPod("konnectivity-agent-rdax3", corev1.PodRunning),
				newKonnectivityAgentPod("konnectivity-agent-rdax4", corev1.PodPending),
				newKonnectivityAgentPod("konnectivity-agent-rdax5", corev1.PodPending)},
			mockedGetPodLogs: func(context context.Context,
				clientet *clientset.Clientset,
				namespace, name,
				container string) ([]byte, error) {
				return []byte("this is the log my friend"), nil
			},
		},
		{
			name:    "When konnectivity-agent pod has log retrieval error, it should set condition to False",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(string(hyperv1.DataPlaneConnectionAvailable),
				metav1.ConditionFalse, hyperv1.DataPlaneConnectionNoKonnectivityAgentPodsNotFoundReason,
				"failed to read konnectivity-agent logs from data plane"),
			nodes: []corev1.Node{newRunningNode("node1")},
			pods:  []corev1.Pod{newKonnectivityAgentPod("konnectivity-agent-rdax", corev1.PodRunning)},
			mockedGetPodLogs: func(context context.Context,
				clientet *clientset.Clientset,
				namespace, name,
				container string) ([]byte, error) {
				return nil, fmt.Errorf("this time we fail")
			},
		},
		{
			name:    "When konnectivity-agent pod has no log output, it should set condition to False", // unsure this is possible
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(string(hyperv1.DataPlaneConnectionAvailable),
				metav1.ConditionFalse, hyperv1.DataPlaneConnectionNoKonnectivityAgentPodsNotFoundReason,
				"failed to read konnectivity-agent logs from data plane"),
			nodes: []corev1.Node{newRunningNode("node1")},
			pods:  []corev1.Pod{newKonnectivityAgentPod("konnectivity-agent-rdax", corev1.PodRunning)},
			mockedGetPodLogs: func(context context.Context,
				clientet *clientset.Clientset,
				namespace, name,
				container string) ([]byte, error) {
				return nil, nil
			},
		},
	}
	log := zapr.NewLogger(zaptest.NewLogger(t))
	ctx := logr.NewContext(context.Background(), log)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r reconciler
			nodeList := &corev1.NodeList{
				Items: tt.nodes,
			}
			podList := &corev1.PodList{
				Items: tt.pods,
			}
			r.client = fake.NewClientBuilder().WithLists(nodeList).Build()
			r.uncachedClient = fake.NewClientBuilder().WithLists(podList).Build()
			r.cpClient = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.hcp).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
			r.GetPodLogs = tt.mockedGetPodLogs

			gotErr := r.reconcileDataPlaneConnectionAvailable(ctx, tt.hcp, log)
			if gotErr != nil {
				if !tt.wantErr {
					t.Errorf("reconcileDataPlaneConnectionAvailable() failed: %v", gotErr)
				}
				return
			}
			if tt.wantErr {
				t.Fatal("reconcileDataPlaneConnectionAvailable() succeeded unexpectedly")
			}
			if tt.expectedCondition != nil {
				found := false
				for _, c := range tt.hcp.Status.Conditions {
					if tt.expectedCondition.Type == c.Type &&
						tt.expectedCondition.Message == c.Message &&
						tt.expectedCondition.Status == c.Status &&
						tt.expectedCondition.Reason == c.Reason {
						found = true
					}
				}
				if !found {
					t.Fatal("couldn't find expected condition")
				}
			}
		})
	}
}

func TestReconcileControlPlaneConnectionAvailable(t *testing.T) {
	t.Parallel()
	newConnectivityConfigMap := func(data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      manifests.KASConnectionCheckerConfigMapName,
				Namespace: manifests.KASConnectionCheckerNamespace,
			},
			Data: data,
		}
	}

	newReadyNode := func(name string) corev1.Node {
		return corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Spec: corev1.NodeSpec{
				Unschedulable: false,
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				},
			},
		}
	}

	tests := []struct {
		name              string
		hcp               *hyperv1.HostedControlPlane
		wantErr           bool
		expectedCondition *metav1.Condition
		configMap         *corev1.ConfigMap
		nodes             []corev1.Node
	}{
		{
			name:    "When no worker nodes exist, it should set condition to Unknown with NoWorkerNodesAvailable reason",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(
				string(hyperv1.ControlPlaneConnectionAvailable),
				metav1.ConditionUnknown,
				hyperv1.ControlPlaneConnectionNoWorkerNodesAvailableReason,
				"No worker nodes available to verify control plane connectivity",
			),
			configMap: nil,
			nodes:     []corev1.Node{},
		},
		{
			name:    "When ConfigMap does not exist, it should set condition to Unknown with ConfigMapNotFound reason",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(
				string(hyperv1.ControlPlaneConnectionAvailable),
				metav1.ConditionUnknown,
				hyperv1.ControlPlaneConnectionConfigMapNotFoundReason,
				fmt.Sprintf("Connectivity check ConfigMap %s/%s not found; the hosted cluster config operator may not have reconciled it yet",
					manifests.KASConnectionCheckerNamespace, manifests.KASConnectionCheckerConfigMapName),
			),
			configMap: nil,
			nodes:     []corev1.Node{newReadyNode("node1")},
		},
		{
			name:    "When ConfigMap has no lastSucceeded key, it should set condition to False with KASAccessFailed reason",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(
				string(hyperv1.ControlPlaneConnectionAvailable),
				metav1.ConditionFalse,
				hyperv1.ControlPlaneConnectionKASAccessFailedReason,
				"Data plane to control plane connection is not available: no successful connectivity check recorded",
			),
			configMap: newConnectivityConfigMap(map[string]string{}),
			nodes:     []corev1.Node{newReadyNode("node1")},
		},
		{
			name:    "When ConfigMap has empty lastSucceeded, it should set condition to False with KASAccessFailed reason",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(
				string(hyperv1.ControlPlaneConnectionAvailable),
				metav1.ConditionFalse,
				hyperv1.ControlPlaneConnectionKASAccessFailedReason,
				"Data plane to control plane connection is not available: no successful connectivity check recorded",
			),
			configMap: newConnectivityConfigMap(map[string]string{"lastSucceeded": ""}),
			nodes:     []corev1.Node{newReadyNode("node1")},
		},
		{
			name:    "When lastSucceeded is recent, it should set condition to True",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(
				string(hyperv1.ControlPlaneConnectionAvailable),
				metav1.ConditionTrue,
				hyperv1.AsExpectedReason,
				hyperv1.AllIsWellMessage,
			),
			configMap: newConnectivityConfigMap(map[string]string{
				"lastSucceeded": time.Now().UTC().Format(time.RFC3339),
			}),
			nodes: []corev1.Node{newReadyNode("node1")},
		},
		{
			name:    "When lastSucceeded is stale, it should set condition to False with ConnectionCheckStale reason",
			hcp:     fakeHCP(),
			wantErr: false,
			expectedCondition: newCondition(
				string(hyperv1.ControlPlaneConnectionAvailable),
				metav1.ConditionFalse,
				hyperv1.ControlPlaneConnectionCheckStaleReason,
				"Data plane to control plane connection is not available: last successful check was at 2020-01-01T00:00:00Z, which is older than 5 minutes",
			),
			configMap: newConnectivityConfigMap(map[string]string{
				"lastSucceeded": "2020-01-01T00:00:00Z",
			}),
			nodes: []corev1.Node{newReadyNode("node1")},
		},
	}

	log := zapr.NewLogger(zaptest.NewLogger(t))
	ctx := logr.NewContext(context.Background(), log)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r reconciler

			// Build client with ConfigMap and nodes
			var objects []client.Object
			if tt.configMap != nil {
				objects = append(objects, tt.configMap)
			}
			nodeList := &corev1.NodeList{Items: tt.nodes}

			r.client = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithLists(nodeList).Build()
			r.cpClient = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.hcp).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()

			gotErr := r.reconcileControlPlaneConnectionAvailable(ctx, tt.hcp)
			if gotErr != nil {
				if !tt.wantErr {
					t.Errorf("reconcileControlPlaneConnectionAvailable() failed: %v", gotErr)
				}
				return
			}
			if tt.wantErr {
				t.Fatal("reconcileControlPlaneConnectionAvailable() succeeded unexpectedly")
			}
			if tt.expectedCondition != nil {
				found := false
				for _, c := range tt.hcp.Status.Conditions {
					if tt.expectedCondition.Type == c.Type &&
						tt.expectedCondition.Message == c.Message &&
						tt.expectedCondition.Status == c.Status &&
						tt.expectedCondition.Reason == c.Reason {
						found = true
					}
				}
				if !found {
					t.Fatalf("couldn't find expected condition. Expected: %+v, Got: %+v", tt.expectedCondition, tt.hcp.Status.Conditions)
				}
			}
		})
	}
}

func verifyKASCheckerLabelsAndSelectors(t *testing.T, dep *appsv1.Deployment) {
	t.Helper()
	if dep.Spec.Selector == nil || dep.Spec.Selector.MatchLabels["app"] != manifests.KASConnectionCheckerName {
		t.Error("Selector labels not set correctly")
	}
	if dep.Spec.Template.ObjectMeta.Labels["app"] != manifests.KASConnectionCheckerName {
		t.Error("Pod template labels not set correctly")
	}
}

func verifyKASCheckerContainerBasics(t *testing.T, dep *appsv1.Deployment, expectedImage string) corev1.Container {
	t.Helper()
	if len(dep.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("Expected 1 container, got %d", len(dep.Spec.Template.Spec.Containers))
	}
	container := dep.Spec.Template.Spec.Containers[0]
	if container.Name != "connection-checker" {
		t.Errorf("Expected container name 'connection-checker', got %s", container.Name)
	}
	if container.Image != expectedImage {
		t.Errorf("Expected cli image %s, got %s", expectedImage, container.Image)
	}
	return container
}

func verifyKASCheckerScript(t *testing.T, container corev1.Container) {
	t.Helper()
	if len(container.Command) != 3 || container.Command[0] != "/bin/sh" || container.Command[1] != "-c" {
		t.Fatalf("Expected command [/bin/sh -c <script>], got %v", container.Command)
	}
	script := container.Command[2]
	if !strings.Contains(script, "curl") {
		t.Error("Check script should use curl")
	}
	if !strings.Contains(script, "kubernetes.default.svc") {
		t.Error("Check script should use kubernetes.default.svc for full data path testing")
	}
	if !strings.Contains(script, "/version") {
		t.Error("Check script should check /version endpoint")
	}
	if !strings.Contains(script, "sleep 60") {
		t.Error("Check script should sleep 60 seconds between checks")
	}
	if !strings.Contains(script, "PATCH") {
		t.Error("Check script should PATCH the ConfigMap on success")
	}
	if !strings.Contains(script, manifests.KASConnectionCheckerConfigMapName) {
		t.Errorf("Check script should reference ConfigMap name %s", manifests.KASConnectionCheckerConfigMapName)
	}
}

func verifyKASCheckerResources(t *testing.T, container corev1.Container) {
	t.Helper()
	expectedCPU := resource.MustParse("5m")
	expectedMemory := resource.MustParse("10Mi")
	if !container.Resources.Requests.Cpu().Equal(expectedCPU) {
		t.Errorf("Expected CPU request 5m, got %s", container.Resources.Requests.Cpu())
	}
	if !container.Resources.Requests.Memory().Equal(expectedMemory) {
		t.Errorf("Expected memory request 10Mi, got %s", container.Resources.Requests.Memory())
	}
}

func verifyKASCheckerPodSpec(t *testing.T, dep *appsv1.Deployment) {
	t.Helper()
	if dep.Spec.Template.Spec.PriorityClassName != "system-node-critical" {
		t.Errorf("Expected PriorityClassName system-node-critical, got %s", dep.Spec.Template.Spec.PriorityClassName)
	}
	if dep.Spec.Template.Spec.AutomountServiceAccountToken == nil || !*dep.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Error("AutomountServiceAccountToken should be set to true")
	}
	if dep.Spec.Template.Spec.HostNetwork {
		t.Error("HostNetwork should be false (not set)")
	}
	if dep.Spec.Template.Spec.ServiceAccountName != manifests.KASConnectionCheckerName {
		t.Errorf("Expected ServiceAccountName %s, got %s", manifests.KASConnectionCheckerName, dep.Spec.Template.Spec.ServiceAccountName)
	}
}

func verifyKASCheckerNoTolerations(t *testing.T, dep *appsv1.Deployment) {
	t.Helper()
	// No custom tolerations — the previous blanket NoSchedule toleration
	// matched the cordon taint, causing pods to be scheduled back onto
	// cordoned nodes during drain.
	if len(dep.Spec.Template.Spec.Tolerations) != 0 {
		t.Errorf("Expected no tolerations, got %d", len(dep.Spec.Template.Spec.Tolerations))
	}
}

func verifyKASCheckerTopologySpread(t *testing.T, dep *appsv1.Deployment) {
	t.Helper()
	if len(dep.Spec.Template.Spec.TopologySpreadConstraints) != 1 {
		t.Fatalf("Expected 1 topology spread constraint, got %d", len(dep.Spec.Template.Spec.TopologySpreadConstraints))
	}
	tsc := dep.Spec.Template.Spec.TopologySpreadConstraints[0]
	if tsc.MaxSkew != 1 {
		t.Errorf("Expected MaxSkew 1, got %d", tsc.MaxSkew)
	}
	if tsc.TopologyKey != "kubernetes.io/hostname" {
		t.Errorf("Expected TopologyKey kubernetes.io/hostname, got %s", tsc.TopologyKey)
	}
	if tsc.WhenUnsatisfiable != corev1.ScheduleAnyway {
		t.Errorf("Expected WhenUnsatisfiable ScheduleAnyway, got %s", tsc.WhenUnsatisfiable)
	}
	if tsc.LabelSelector == nil || tsc.LabelSelector.MatchLabels["app"] != manifests.KASConnectionCheckerName {
		t.Error("Expected LabelSelector to match app=kas-connection-checker")
	}
}

func verifyKASCheckerAnnotations(t *testing.T, dep *appsv1.Deployment) {
	t.Helper()
	// kube-system is exempt from SCC admission, so the annotation is inert there and
	// would reject the explicit non-root UID if that exemption ever changed.
	if got, ok := dep.Spec.Template.ObjectMeta.Annotations["openshift.io/required-scc"]; ok {
		t.Errorf("openshift.io/required-scc annotation should not be set, got %s", got)
	}
}

func verifyKASCheckerSecurityContext(t *testing.T, dep *appsv1.Deployment, container corev1.Container) {
	t.Helper()
	// A numeric UID is required: nothing assigns one in kube-system, and RunAsNonRoot
	// alone would fail at the kubelet because the cli image declares no user.
	podSecurityContext := dep.Spec.Template.Spec.SecurityContext
	if podSecurityContext == nil || podSecurityContext.RunAsUser == nil {
		t.Fatal("Pod SecurityContext should set RunAsUser")
	}
	if *podSecurityContext.RunAsUser != 1000 {
		t.Errorf("Expected RunAsUser 1000, got %d", *podSecurityContext.RunAsUser)
	}

	if container.SecurityContext == nil {
		t.Fatal("Container SecurityContext should be set")
	}
	if !ptr.Deref(container.SecurityContext.RunAsNonRoot, false) {
		t.Error("RunAsNonRoot should be true")
	}
	if ptr.Deref(container.SecurityContext.AllowPrivilegeEscalation, true) {
		t.Error("AllowPrivilegeEscalation should be false")
	}
	if !ptr.Deref(container.SecurityContext.ReadOnlyRootFilesystem, false) {
		t.Error("ReadOnlyRootFilesystem should be true")
	}
	if container.SecurityContext.Capabilities == nil ||
		len(container.SecurityContext.Capabilities.Drop) != 1 ||
		container.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Errorf("Expected all capabilities dropped, got %v", container.SecurityContext.Capabilities)
	}
	if dep.Spec.Template.ObjectMeta.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"] != "true" {
		t.Error("Expected safe-to-evict annotation to be set to 'true'")
	}
}

func verifyKASCheckerReplicas(t *testing.T, dep *appsv1.Deployment) {
	t.Helper()
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 3 {
		t.Error("Replicas should be set to 3")
	}
}

func getKASCheckerDeployment(t *testing.T, c client.Client) *appsv1.Deployment {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: manifests.KASConnectionCheckerName, Namespace: manifests.KASConnectionCheckerNamespace}, dep); err != nil {
		t.Fatalf("Deployment should exist: %v", err)
	}
	return dep
}

func TestReconcileKASConnectionChecker(t *testing.T) {
	t.Parallel()
	const testCLIImage = "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cli-test"

	tests := []struct {
		name               string
		hcp                *hyperv1.HostedControlPlane
		existingDeployment *appsv1.Deployment
		wantErr            bool
		validate           func(t *testing.T, c client.Client)
	}{
		{
			name:               "When Deployment does not exist, it should create it with correct spec",
			hcp:                fakeHCP(),
			existingDeployment: nil,
			wantErr:            false,
			validate: func(t *testing.T, c client.Client) {
				dep := getKASCheckerDeployment(t, c)
				verifyKASCheckerReplicas(t, dep)
				verifyKASCheckerLabelsAndSelectors(t, dep)
				container := verifyKASCheckerContainerBasics(t, dep, testCLIImage)
				verifyKASCheckerScript(t, container)
				if container.ReadinessProbe != nil {
					t.Error("ReadinessProbe should not be set")
				}
				verifyKASCheckerPodSpec(t, dep)
				verifyKASCheckerResources(t, container)
				verifyKASCheckerNoTolerations(t, dep)
				verifyKASCheckerAnnotations(t, dep)
				verifyKASCheckerSecurityContext(t, dep, container)
				verifyKASCheckerTopologySpread(t, dep)

				cm := &corev1.ConfigMap{}
				if err := c.Get(context.Background(), client.ObjectKey{Name: manifests.KASConnectionCheckerConfigMapName, Namespace: manifests.KASConnectionCheckerNamespace}, cm); err != nil {
					t.Errorf("ConfigMap should be created: %v", err)
				}
			},
		},
		{
			name: "When platform is IBM Cloud, it should use IBM Cloud specific endpoint in curl script",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.IBMCloudPlatform,
					},
				},
			},
			existingDeployment: nil,
			wantErr:            false,
			validate: func(t *testing.T, c client.Client) {
				dep := getKASCheckerDeployment(t, c)
				container := dep.Spec.Template.Spec.Containers[0]
				script := container.Command[2]
				if !strings.Contains(script, "/livez?exclude=etcd&exclude=log") {
					t.Errorf("Expected IBM Cloud endpoint in curl script, got script: %s", script)
				}
			},
		},
		{
			name: "When Deployment already exists, it should update it",
			hcp:  fakeHCP(),
			existingDeployment: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      manifests.KASConnectionCheckerName,
					Namespace: manifests.KASConnectionCheckerNamespace,
				},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "old-label",
						},
					},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{
								"app": "old-label",
							},
							// Written by an older HCCO; must be cleared on upgrade.
							Annotations: map[string]string{
								"openshift.io/required-scc": "restricted-v2",
							},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "old-container",
									Image: "old-image",
								},
							},
						},
					},
				},
			},
			wantErr: false,
			validate: func(t *testing.T, c client.Client) {
				dep := getKASCheckerDeployment(t, c)
				if dep.Spec.Selector.MatchLabels["app"] != manifests.KASConnectionCheckerName {
					t.Error("Deployment should be updated with correct selector")
				}
				container := verifyKASCheckerContainerBasics(t, dep, testCLIImage)
				if container.ReadinessProbe != nil {
					t.Error("ReadinessProbe should not be set")
				}
				verifyKASCheckerReplicas(t, dep)
				if dep.Spec.Template.Spec.ServiceAccountName != manifests.KASConnectionCheckerName {
					t.Errorf("Expected ServiceAccountName %s, got %s", manifests.KASConnectionCheckerName, dep.Spec.Template.Spec.ServiceAccountName)
				}
				verifyKASCheckerNoTolerations(t, dep)
				verifyKASCheckerAnnotations(t, dep)
				verifyKASCheckerSecurityContext(t, dep, container)
				verifyKASCheckerTopologySpread(t, dep)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r reconciler

			// Setup fake client with existing objects if provided
			var objects []client.Object
			if tt.existingDeployment != nil {
				objects = append(objects, tt.existingDeployment)
			}
			r.client = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).Build()
			r.CreateOrUpdateProvider = &simpleCreateOrUpdater{}

			ctx := context.Background()
			err := r.reconcileKASConnectionChecker(ctx, tt.hcp, testCLIImage)

			if (err != nil) != tt.wantErr {
				t.Errorf("reconcileKASConnectionChecker() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			// Verify ServiceAccount was created
			sa := &corev1.ServiceAccount{}
			saKey := client.ObjectKey{
				Name:      manifests.KASConnectionCheckerName,
				Namespace: manifests.KASConnectionCheckerNamespace,
			}
			if err := r.client.Get(ctx, saKey, sa); err != nil {
				t.Errorf("Failed to get ServiceAccount: %v", err)
			}

			if tt.validate != nil {
				tt.validate(t, r.client)
			}
		})
	}
}

func TestReconcileMetricsForwarder(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		annotations     map[string]string
		monitoring      hyperv1.MonitoringSpec
		existingObjects []client.Object
		expectCleanup   bool
	}{
		{
			name:        "When metrics forwarding mode is not set, it should delete existing resources",
			annotations: map[string]string{},
			existingObjects: []client.Object{
				manifests.MetricsForwarderDeployment(),
				manifests.MetricsForwarderConfigMap(),
				manifests.MetricsForwarderServingCA(),
				manifests.MetricsForwarderPodMonitor(),
			},
			expectCleanup: true,
		},
		{
			name:        "When DisableMonitoringServices is set, it should delete existing resources",
			annotations: map[string]string{hyperv1.DisableMonitoringServices: "true"},
			monitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeForward,
				},
			},
			existingObjects: []client.Object{
				manifests.MetricsForwarderDeployment(),
				manifests.MetricsForwarderConfigMap(),
				manifests.MetricsForwarderServingCA(),
				manifests.MetricsForwarderPodMonitor(),
			},
			expectCleanup: true,
		},
		{
			name:            "When metrics forwarding mode is not set and no resources exist, it should succeed",
			annotations:     map[string]string{},
			existingObjects: nil,
			expectCleanup:   true,
		},
		{
			name: "When metrics forwarding mode is None, it should delete existing resources",
			monitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeNone,
				},
			},
			existingObjects: []client.Object{
				manifests.MetricsForwarderDeployment(),
				manifests.MetricsForwarderConfigMap(),
				manifests.MetricsForwarderServingCA(),
				manifests.MetricsForwarderPodMonitor(),
			},
			expectCleanup: true,
		},
		{
			name: "When metrics forwarding mode is Forward, it should not delete resources",
			monitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeForward,
				},
			},
			existingObjects: []client.Object{
				manifests.MetricsForwarderDeployment(),
				manifests.MetricsForwarderConfigMap(),
				manifests.MetricsForwarderServingCA(),
				manifests.MetricsForwarderPodMonitor(),
			},
			expectCleanup: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.existingObjects...).Build()
			cpClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			r := &reconciler{
				client:                 guestClient,
				cpClient:               cpClient,
				hcpNamespace:           "test-ns",
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test",
					Namespace:   "test-ns",
					Annotations: tt.annotations,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Monitoring: tt.monitoring,
				},
			}

			err := r.reconcileMetricsForwarder(t.Context(), hcp, nil)
			g.Expect(err).ToNot(HaveOccurred())

			if tt.expectCleanup {
				deployment := manifests.MetricsForwarderDeployment()
				g.Expect(apierrors.IsNotFound(guestClient.Get(t.Context(), client.ObjectKeyFromObject(deployment), deployment))).To(BeTrue(), "deployment should be deleted")

				cm := manifests.MetricsForwarderConfigMap()
				g.Expect(apierrors.IsNotFound(guestClient.Get(t.Context(), client.ObjectKeyFromObject(cm), cm))).To(BeTrue(), "configmap should be deleted")

				servingCA := manifests.MetricsForwarderServingCA()
				g.Expect(apierrors.IsNotFound(guestClient.Get(t.Context(), client.ObjectKeyFromObject(servingCA), servingCA))).To(BeTrue(), "serving CA should be deleted")

				podMonitor := manifests.MetricsForwarderPodMonitor()
				g.Expect(apierrors.IsNotFound(guestClient.Get(t.Context(), client.ObjectKeyFromObject(podMonitor), podMonitor))).To(BeTrue(), "pod monitor should be deleted")
			} else {
				deployment := manifests.MetricsForwarderDeployment()
				g.Expect(guestClient.Get(t.Context(), client.ObjectKeyFromObject(deployment), deployment)).To(Succeed(), "deployment should be preserved")

				cm := manifests.MetricsForwarderConfigMap()
				g.Expect(guestClient.Get(t.Context(), client.ObjectKeyFromObject(cm), cm)).To(Succeed(), "configmap should be preserved")

				servingCA := manifests.MetricsForwarderServingCA()
				g.Expect(guestClient.Get(t.Context(), client.ObjectKeyFromObject(servingCA), servingCA)).To(Succeed(), "serving CA should be preserved")

				podMonitor := manifests.MetricsForwarderPodMonitor()
				g.Expect(guestClient.Get(t.Context(), client.ObjectKeyFromObject(podMonitor), podMonitor)).To(Succeed(), "pod monitor should be preserved")
			}
		})
	}
}

func TestNamespacedNamePredicateFunc(t *testing.T) {
	predicate := namespacedNamePredicateFunc("my-hcp-namespace", "pull-secret")

	tests := []struct {
		name   string
		object client.Object
		want   bool
	}{
		{
			name: "When namespace and name match, it should return true",
			object: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: "my-hcp-namespace", Name: "pull-secret"},
			},
			want: true,
		},
		{
			name: "When namespace differs, it should return false",
			object: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: "other-namespace", Name: "pull-secret"},
			},
			want: false,
		},
		{
			name: "When name differs, it should return false",
			object: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: "my-hcp-namespace", Name: "other-secret"},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(predicate(tt.object)).To(Equal(tt.want))
		})
	}
}

func TestNotUserCABundlePredicate(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)
	p := notUserCABundlePredicate()

	g.Expect(p.Create(event.TypedCreateEvent[client.Object]{Object: manifests.UserCABundle()})).To(BeFalse())
	g.Expect(p.Create(event.TypedCreateEvent[client.Object]{Object: &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-config", Name: "another-config"},
	}})).To(BeTrue())
}

func TestReconcileDeletion(t *testing.T) {
	log := zapr.NewLogger(zaptest.NewLogger(t))

	tests := []struct {
		name               string
		hcp                *hyperv1.HostedControlPlane
		existingObjects    []client.Object
		interceptorFuncs   *interceptor.Funcs
		expectVAPDeleted   bool
		expectVAPBDeleted  bool
		expectCloudCleanup bool
		expectError        bool
		errSubstr          string
	}{
		{
			name: "When platform is Azure, it should delete the registry management state VAP and binding",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
					},
				},
			},
			existingObjects: []client.Object{
				manifests.ValidatingAdmissionPolicy(registry.AdmissionPolicyNameManagementState),
				manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", registry.AdmissionPolicyNameManagementState)),
			},
			expectVAPDeleted:  true,
			expectVAPBDeleted: true,
		},
		{
			name: "When platform is AWS, it should not delete registry admission resources",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			existingObjects: []client.Object{
				manifests.ValidatingAdmissionPolicy(registry.AdmissionPolicyNameManagementState),
				manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", registry.AdmissionPolicyNameManagementState)),
			},
			expectVAPDeleted:  false,
			expectVAPBDeleted: false,
		},
		{
			name: "When platform is Azure and no VAP exists, it should not error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
					},
				},
			},
			existingObjects:   nil,
			expectVAPDeleted:  true,
			expectVAPBDeleted: true,
		},
		{
			name: "When cleanup cloud resources annotation is set and CVO is scaled down, it should trigger cloud cleanup",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
					Annotations: map[string]string{
						hyperv1.CleanupCloudResourcesAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.NonePlatform,
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.CVOScaledDown),
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			expectCloudCleanup: true,
		},
		{
			name: "When cleanup annotation is not set, it should not trigger cloud cleanup",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.NonePlatform,
					},
				},
			},
			expectCloudCleanup: false,
		},
		{
			name: "When cleanup annotation is true but CVO is not scaled down, it should not trigger cloud cleanup",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
					Annotations: map[string]string{
						hyperv1.CleanupCloudResourcesAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.NonePlatform,
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.CVOScaledDown),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			expectCloudCleanup: false,
		},
		{
			name: "When Delete fails for the VAP binding on Azure, it should return a wrapped error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
					},
				},
			},
			existingObjects: []client.Object{
				manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", registry.AdmissionPolicyNameManagementState)),
			},
			interceptorFuncs: &interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if obj.GetName() == fmt.Sprintf("%s-binding", registry.AdmissionPolicyNameManagementState) {
						return fmt.Errorf("API server unavailable")
					}
					return c.Delete(ctx, obj, opts...)
				},
			},
			expectError: true,
			errSubstr:   "failed to delete ValidatingAdmissionPolicyBinding",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			guestClientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.existingObjects...)
			if tt.interceptorFuncs != nil {
				guestClientBuilder = guestClientBuilder.WithInterceptorFuncs(*tt.interceptorFuncs)
			}
			guestClient := guestClientBuilder.Build()
			cpClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.hcp).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()

			r := &reconciler{
				client:                 guestClient,
				uncachedClient:         fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
				cpClient:               cpClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
				cleanupTracker:         reconcilerpolicy.NewCleanupTracker(),
			}

			if tt.expectCloudCleanup {
				// Add KAS deployment for cloud cleanup to proceed
				kasDeployment := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: tt.hcp.Namespace,
					},
				}
				g.Expect(cpClient.Create(t.Context(), kasDeployment)).To(Succeed())
			}

			result, err := r.reconcileDeletion(t.Context(), log, tt.hcp)

			if tt.expectError {
				g.Expect(err).To(HaveOccurred())
				if tt.errSubstr != "" {
					g.Expect(err.Error()).To(ContainSubstring(tt.errSubstr))
				}
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			if tt.expectVAPDeleted {
				vap := manifests.ValidatingAdmissionPolicy(registry.AdmissionPolicyNameManagementState)
				getErr := guestClient.Get(t.Context(), client.ObjectKeyFromObject(vap), vap)
				g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(), "VAP should be deleted or not found")
			}

			if tt.expectVAPBDeleted {
				vapb := manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", registry.AdmissionPolicyNameManagementState))
				getErr := guestClient.Get(t.Context(), client.ObjectKeyFromObject(vapb), vapb)
				g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(), "VAPB should be deleted or not found")
			}

			if !tt.expectVAPDeleted && len(tt.existingObjects) > 0 {
				vap := manifests.ValidatingAdmissionPolicy(registry.AdmissionPolicyNameManagementState)
				getErr := guestClient.Get(t.Context(), client.ObjectKeyFromObject(vap), vap)
				g.Expect(getErr).ToNot(HaveOccurred(), "VAP should still exist for non-Azure platforms")
			}

			if !tt.expectVAPBDeleted && len(tt.existingObjects) > 0 {
				vapb := manifests.ValidatingAdmissionPolicyBinding(fmt.Sprintf("%s-binding", registry.AdmissionPolicyNameManagementState))
				getErr := guestClient.Get(t.Context(), client.ObjectKeyFromObject(vapb), vapb)
				g.Expect(getErr).ToNot(HaveOccurred(), "VAPB should still exist for non-Azure platforms")
			}

			if tt.expectCloudCleanup {
				// When cloud cleanup is triggered, verify it ran by checking the CloudResourcesDestroyed condition was set
				// The condition is set by destroyCloudResources regardless of whether resources remain
				condition := meta.FindStatusCondition(tt.hcp.Status.Conditions, string(hyperv1.CloudResourcesDestroyed))
				g.Expect(condition).ToNot(BeNil(), "CloudResourcesDestroyed condition should be set when cleanup is triggered")
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "CloudResourcesDestroyed should be true when all resources are cleaned up")
				g.Expect(condition.Reason).ToNot(BeEmpty(), "CloudResourcesDestroyed condition should have a reason")
			}

			if !tt.expectCloudCleanup {
				g.Expect(result.RequeueAfter).To(Equal(time.Duration(0)), "should not requeue when cloud cleanup is not triggered")
			}
		})
	}
}

func TestReconcilePlatformSpecificResources(t *testing.T) {
	log := zapr.NewLogger(zaptest.NewLogger(t))
	ctx := logr.NewContext(t.Context(), log)

	tests := []struct {
		name          string
		platformType  hyperv1.PlatformType
		expectErrors  bool
		verifyObjects func(*WithT, client.Client)
	}{
		{
			name:         "When platform is AWS, it should reconcile AWS identity webhook resources",
			platformType: hyperv1.AWSPlatform,
			verifyObjects: func(g *WithT, c client.Client) {
				// AWS identity webhook creates a mutating webhook config, service account, etc.
				// Verify at least one of the expected resources exists
				saList := &corev1.ServiceAccountList{}
				err := c.List(ctx, saList)
				g.Expect(err).ToNot(HaveOccurred())
			},
		},
		{
			name:         "When platform is GCP, it should reconcile GCP identity webhook resources",
			platformType: hyperv1.GCPPlatform,
			verifyObjects: func(g *WithT, c client.Client) {
				webhook := manifests.GCPWorkloadIdentityFederationWebhook()
				err := c.Get(ctx, client.ObjectKeyFromObject(webhook), webhook)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(webhook.Webhooks).To(HaveLen(1))

				clusterRole := manifests.GCPWorkloadIdentityFederationWebhookClusterRole()
				err = c.Get(ctx, client.ObjectKeyFromObject(clusterRole), clusterRole)
				g.Expect(err).ToNot(HaveOccurred())

				clusterRoleBinding := manifests.GCPWorkloadIdentityFederationWebhookClusterRoleBinding()
				err = c.Get(ctx, client.ObjectKeyFromObject(clusterRoleBinding), clusterRoleBinding)
				g.Expect(err).ToNot(HaveOccurred())
			},
		},
		{
			name:         "When platform is None, it should not create any platform-specific resources",
			platformType: hyperv1.NonePlatform,
			verifyObjects: func(g *WithT, c client.Client) {
				// No platform-specific resources expected
			},
		},
		{
			name:         "When platform is KubeVirt, it should not create AWS or Azure resources",
			platformType: hyperv1.KubevirtPlatform,
			verifyObjects: func(g *WithT, c client.Client) {
				// KubeVirt is not in the switch; no platform resources should be created
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: tt.platformType,
					},
				},
			}

			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			r := &reconciler{
				client:                 guestClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
				platformType:           tt.platformType,
			}

			// Use a nil releaseImage for platforms that don't need one (None, KubeVirt)
			// For AWS, the reconcileAWSIdentityWebhook doesn't use releaseImage
			errs := r.reconcilePlatformSpecificResources(t.Context(), log, hcp, nil)

			if tt.expectErrors {
				g.Expect(errs).ToNot(BeEmpty())
			} else {
				g.Expect(errs).To(BeEmpty())
			}

			if tt.verifyObjects != nil {
				tt.verifyObjects(g, guestClient)
			}
		})
	}
}

func TestReconcileClusterRecovery(t *testing.T) {
	log := zapr.NewLogger(zaptest.NewLogger(t))

	tests := []struct {
		name             string
		hcp              *hyperv1.HostedControlPlane
		existingErrs     []error
		uncachedObjects  []client.Object
		expectError      bool
		expectRequeue    bool
		expectCondition  bool
		conditionStatus  metav1.ConditionStatus
		conditionMessage string
	}{
		{
			name: "When no restore annotation exists, it should return immediately without error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
			},
			expectError:     false,
			expectRequeue:   false,
			expectCondition: false,
		},
		{
			name: "When restore annotation exists and monitoring stack is ready, it should set condition to true",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
					Annotations: map[string]string{
						hyperv1.HostedClusterRestoredFromBackupAnnotation: "true",
					},
				},
			},
			uncachedObjects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "prometheus-k8s",
						Namespace: "openshift-monitoring",
					},
					Status: appsv1.StatefulSetStatus{
						Replicas:          1,
						AvailableReplicas: 1,
					},
				},
			},
			expectError:      false,
			expectRequeue:    false,
			expectCondition:  true,
			conditionStatus:  metav1.ConditionTrue,
			conditionMessage: "Hosted cluster recovery finished",
		},
		{
			name: "When restore annotation exists and monitoring stack is not ready, it should requeue after 120 seconds",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
					Annotations: map[string]string{
						hyperv1.HostedClusterRestoredFromBackupAnnotation: "true",
					},
				},
			},
			uncachedObjects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "prometheus-k8s",
						Namespace: "openshift-monitoring",
					},
					Spec: appsv1.StatefulSetSpec{
						Selector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app.kubernetes.io/name": "prometheus",
							},
						},
					},
					Status: appsv1.StatefulSetStatus{
						Replicas:          2,
						AvailableReplicas: 0,
					},
				},
			},
			expectError:      false,
			expectRequeue:    true,
			expectCondition:  true,
			conditionStatus:  metav1.ConditionFalse,
			conditionMessage: "Hosted cluster recovery not finished yet",
		},
		{
			name: "When restore annotation exists and monitoring stack does not exist, it should return aggregate error with existing errors",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
					Annotations: map[string]string{
						hyperv1.HostedClusterRestoredFromBackupAnnotation: "true",
					},
				},
			},
			existingErrs:    []error{fmt.Errorf("previous error")},
			uncachedObjects: nil,
			expectError:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			cpClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.hcp).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
			uncachedClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.uncachedObjects...).Build()

			r := &reconciler{
				client:                 fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
				uncachedClient:         uncachedClient,
				cpClient:               cpClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}

			result, err := r.reconcileClusterRecovery(t.Context(), log, tt.hcp, tt.existingErrs)

			if tt.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			if tt.expectRequeue {
				g.Expect(result.RequeueAfter).To(Equal(120*time.Second), "should requeue after 120 seconds when recovery is not finished")
			} else {
				g.Expect(result.RequeueAfter).To(Equal(time.Duration(0)), "should not requeue when recovery is finished or not applicable")
			}

			if tt.expectCondition {
				updatedHCP := &hyperv1.HostedControlPlane{}
				g.Expect(cpClient.Get(t.Context(), client.ObjectKeyFromObject(tt.hcp), updatedHCP)).To(Succeed())

				cond := meta.FindStatusCondition(updatedHCP.Status.Conditions, string(hyperv1.HostedClusterRestoredFromBackup))
				g.Expect(cond).ToNot(BeNil(), "recovery condition should be set")
				g.Expect(cond.Status).To(Equal(tt.conditionStatus))
				g.Expect(cond.Message).To(Equal(tt.conditionMessage))
				g.Expect(cond.Reason).To(Equal(hyperv1.RecoveryFinishedReason))
			}
		})
	}
}

func TestCleanupLegacyResources(t *testing.T) {
	log := zapr.NewLogger(zaptest.NewLogger(t))

	tests := []struct {
		name                    string
		clusterVersion          *configv1.ClusterVersion
		releaseVersion          string
		existingUncachedObjects []client.Object
		expectDNSDeploymentGone bool
		expectErrorCount        int
	}{
		{
			name: "When cluster version is not updated, it should skip cleanup",
			clusterVersion: &configv1.ClusterVersion{
				ObjectMeta: metav1.ObjectMeta{Name: "version"},
				Status: configv1.ClusterVersionStatus{
					Desired: configv1.Release{Version: "4.15.0"},
				},
			},
			releaseVersion: "4.16.0",
			existingUncachedObjects: []client.Object{
				manifests.DNSOperatorDeployment(),
			},
			expectDNSDeploymentGone: false,
		},
		{
			name: "When cluster version matches release, it should delete DNS operator deployment",
			clusterVersion: &configv1.ClusterVersion{
				ObjectMeta: metav1.ObjectMeta{Name: "version"},
				Status: configv1.ClusterVersionStatus{
					Desired: configv1.Release{Version: "4.16.0"},
				},
			},
			releaseVersion: "4.16.0",
			existingUncachedObjects: []client.Object{
				manifests.DNSOperatorDeployment(),
			},
			expectDNSDeploymentGone: true,
		},
		{
			name: "When cluster version matches but DNS deployment does not exist, it should not error",
			clusterVersion: &configv1.ClusterVersion{
				ObjectMeta: metav1.ObjectMeta{Name: "version"},
				Status: configv1.ClusterVersionStatus{
					Desired: configv1.Release{Version: "4.16.0"},
				},
			},
			releaseVersion:          "4.16.0",
			existingUncachedObjects: nil,
			expectDNSDeploymentGone: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			// Reset the sync.Once variables so each test case runs independently
			deleteDNSOperatorDeploymentOnce = sync.Once{}
			deleteCVORemovedResourcesOnce = sync.Once{}

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.NonePlatform,
					},
				},
			}

			var guestObjects []client.Object
			if tt.clusterVersion != nil {
				guestObjects = append(guestObjects, tt.clusterVersion)
			}
			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(guestObjects...).Build()
			uncachedClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.existingUncachedObjects...).Build()

			r := &reconciler{
				client:                 guestClient,
				uncachedClient:         uncachedClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}

			fakeReleaseImage := &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{Name: tt.releaseVersion},
				},
			}

			var errs []error
			r.cleanupLegacyResources(t.Context(), log, hcp, fakeReleaseImage, &errs)

			g.Expect(errs).To(HaveLen(tt.expectErrorCount), "unexpected error count")

			dnsDeployment := manifests.DNSOperatorDeployment()
			getErr := uncachedClient.Get(t.Context(), client.ObjectKeyFromObject(dnsDeployment), dnsDeployment)
			if tt.expectDNSDeploymentGone {
				g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(), "DNS operator deployment should be deleted")
			} else {
				g.Expect(getErr).ToNot(HaveOccurred(), "DNS operator deployment should still exist")
			}
		})
	}

	const (
		staleClusterOperatorName = "kube-storage-version-migrator"
		previousVersion          = "4.22.20"
		currentVersion           = "4.23.0"
	)
	staleClusterOperator := func() *configv1.ClusterOperator {
		return &configv1.ClusterOperator{
			ObjectMeta: metav1.ObjectMeta{Name: staleClusterOperatorName},
			Status: configv1.ClusterOperatorStatus{
				Versions: []configv1.OperandVersion{{Name: "operator", Version: previousVersion}},
				Conditions: []configv1.ClusterOperatorStatusCondition{
					{Type: configv1.OperatorAvailable, Status: configv1.ConditionTrue},
				},
			},
		}
	}
	unrelatedClusterOperator := func() *configv1.ClusterOperator {
		return &configv1.ClusterOperator{
			ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver"},
			Status: configv1.ClusterOperatorStatus{
				Versions: []configv1.OperandVersion{{Name: "operator", Version: currentVersion}},
			},
		}
	}
	inGuestOperatorDeployment := func() *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name:      "kube-storage-version-migrator-operator",
			Namespace: "openshift-kube-storage-version-migrator-operator",
		}}
	}
	isStaleClusterOperator := func(obj client.Object) bool {
		_, ok := obj.(*configv1.ClusterOperator)
		return ok && obj.GetName() == staleClusterOperatorName
	}

	staleClusterOperatorTests := []struct {
		name                     string
		platformType             hyperv1.PlatformType
		desiredVersion           string
		clusterOperatorExists    bool
		clusterOperatorDeleting  bool
		operatorDeploymentExists bool
		guestGetErr              error
		guestDeleteErr           error
		concurrentDelete         bool
		uncachedGetErr           error
		recreateBetweenRuns      bool
		expectClusterOperator    bool
		expectDeleteAttempts     int
		expectErrorSubstring     string
	}{
		{
			name:                  "When platform is AWS and the cluster version is updated, it should delete only the stale kube-storage-version-migrator ClusterOperator",
			platformType:          hyperv1.AWSPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			expectClusterOperator: false,
			expectDeleteAttempts:  1,
		},
		{
			name:                  "When platform is Azure and the cluster version is updated, it should delete the stale kube-storage-version-migrator ClusterOperator",
			platformType:          hyperv1.AzurePlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			expectClusterOperator: false,
			expectDeleteAttempts:  1,
		},
		{
			name:                  "When platform is IBMCloud, it should keep the kube-storage-version-migrator ClusterOperator",
			platformType:          hyperv1.IBMCloudPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			expectClusterOperator: true,
		},
		{
			name:                  "When platform is PowerVS, it should keep the kube-storage-version-migrator ClusterOperator",
			platformType:          hyperv1.PowerVSPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			expectClusterOperator: true,
		},
		{
			name:                  "When the cluster version is not yet updated, it should keep the kube-storage-version-migrator ClusterOperator",
			platformType:          hyperv1.AWSPlatform,
			desiredVersion:        previousVersion,
			clusterOperatorExists: true,
			expectClusterOperator: true,
		},
		{
			name:                  "When the kube-storage-version-migrator ClusterOperator does not exist, it should not error or create it",
			platformType:          hyperv1.AWSPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: false,
			expectClusterOperator: false,
		},
		{
			name:                  "When the ClusterOperator is recreated after deletion, it should delete it again on the next reconcile",
			platformType:          hyperv1.AWSPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			recreateBetweenRuns:   true,
			expectClusterOperator: false,
			expectDeleteAttempts:  2,
		},
		{
			name:                     "When the in-guest operator Deployment still exists, it should keep the ClusterOperator that operator maintains",
			platformType:             hyperv1.AWSPlatform,
			desiredVersion:           currentVersion,
			clusterOperatorExists:    true,
			operatorDeploymentExists: true,
			expectClusterOperator:    true,
		},
		{
			name:                    "When the ClusterOperator is already being deleted, it should not issue another delete",
			platformType:            hyperv1.AWSPlatform,
			desiredVersion:          currentVersion,
			clusterOperatorExists:   true,
			clusterOperatorDeleting: true,
			expectClusterOperator:   true,
		},
		{
			name:                  "When the ClusterOperator is deleted concurrently, it should treat the not found delete as success",
			platformType:          hyperv1.AWSPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			concurrentDelete:      true,
			expectClusterOperator: false,
			expectDeleteAttempts:  1,
		},
		{
			name:                  "When deleting the ClusterOperator fails, it should return an error naming the ClusterOperator",
			platformType:          hyperv1.AWSPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			guestDeleteErr:        apierrors.NewInternalError(errors.New("etcd unavailable")),
			expectClusterOperator: true,
			expectDeleteAttempts:  2,
			expectErrorSubstring:  "failed to delete stale ClusterOperator kube-storage-version-migrator",
		},
		{
			name:                  "When getting the ClusterOperator fails, it should return an error naming the ClusterOperator",
			platformType:          hyperv1.AWSPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			guestGetErr:           apierrors.NewInternalError(errors.New("etcd unavailable")),
			expectClusterOperator: true,
			expectErrorSubstring:  "failed to get ClusterOperator kube-storage-version-migrator",
		},
		{
			name:                  "When checking the in-guest operator Deployment fails, it should return an error and keep the ClusterOperator",
			platformType:          hyperv1.AWSPlatform,
			desiredVersion:        currentVersion,
			clusterOperatorExists: true,
			uncachedGetErr:        apierrors.NewInternalError(errors.New("etcd unavailable")),
			expectClusterOperator: true,
			expectErrorSubstring:  "failed to get Deployment openshift-kube-storage-version-migrator-operator/kube-storage-version-migrator-operator before deleting stale ClusterOperator kube-storage-version-migrator",
		},
	}

	for _, tt := range staleClusterOperatorTests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			// Reset the sync.Once variables so each test case runs independently
			deleteDNSOperatorDeploymentOnce = sync.Once{}
			deleteCVORemovedResourcesOnce = sync.Once{}

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: tt.platformType},
				},
			}

			guestObjects := []client.Object{
				&configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status:     configv1.ClusterVersionStatus{Desired: configv1.Release{Version: tt.desiredVersion}},
				},
				unrelatedClusterOperator(),
			}
			if tt.clusterOperatorExists {
				co := staleClusterOperator()
				if tt.clusterOperatorDeleting {
					co.Finalizers = []string{"test.hypershift.openshift.io/finalizer"}
					co.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				}
				guestObjects = append(guestObjects, co)
			}
			deleteAttempts := 0
			// guestClient observes the real state; the reconciler uses an intercepted view of it.
			guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(guestObjects...).Build()
			interceptedGuestClient := interceptor.NewClient(guestClient, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tt.guestGetErr != nil && key.Name == staleClusterOperatorName {
						if _, ok := obj.(*configv1.ClusterOperator); ok {
							return tt.guestGetErr
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if !isStaleClusterOperator(obj) {
						return fmt.Errorf("unexpected delete of %T %s", obj, obj.GetName())
					}
					deleteAttempts++
					if tt.guestDeleteErr != nil {
						return tt.guestDeleteErr
					}
					if tt.concurrentDelete {
						// Another client deletes the object between the Get and the Delete.
						if err := c.Delete(ctx, obj, opts...); err != nil {
							return err
						}
						return apierrors.NewNotFound(configv1.Resource("clusteroperators"), obj.GetName())
					}
					return c.Delete(ctx, obj, opts...)
				},
			})

			var uncachedObjects []client.Object
			if tt.operatorDeploymentExists {
				uncachedObjects = append(uncachedObjects, inGuestOperatorDeployment())
			}
			uncachedClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(uncachedObjects...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tt.uncachedGetErr != nil {
						if _, ok := obj.(*appsv1.Deployment); ok && key == client.ObjectKeyFromObject(inGuestOperatorDeployment()) {
							return tt.uncachedGetErr
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()

			r := &reconciler{
				client:                 interceptedGuestClient,
				uncachedClient:         uncachedClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}
			fakeReleaseImage := &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: currentVersion}},
			}

			var errs []error
			r.cleanupLegacyResources(t.Context(), log, hcp, fakeReleaseImage, &errs)
			if tt.recreateBetweenRuns {
				g.Expect(errs).To(BeEmpty())
				g.Expect(apierrors.IsNotFound(guestClient.Get(t.Context(), client.ObjectKey{Name: staleClusterOperatorName}, &configv1.ClusterOperator{}))).To(BeTrue(),
					"first reconcile should delete the stale ClusterOperator")
				g.Expect(guestClient.Create(t.Context(), staleClusterOperator())).To(Succeed())
				r.cleanupLegacyResources(t.Context(), log, hcp, fakeReleaseImage, &errs)
			}
			// A further reconcile must stay idempotent.
			r.cleanupLegacyResources(t.Context(), log, hcp, fakeReleaseImage, &errs)

			if tt.expectErrorSubstring == "" {
				g.Expect(errs).To(BeEmpty())
			} else {
				g.Expect(errs).ToNot(BeEmpty())
				for _, err := range errs {
					g.Expect(err).To(MatchError(ContainSubstring(tt.expectErrorSubstring)))
					g.Expect(apierrors.IsInternalError(err)).To(BeTrue(), "the API error should be wrapped, not replaced")
				}
			}

			// Every case reconciles at least twice, so a failing delete is attempted on each reconcile.
			g.Expect(deleteAttempts).To(Equal(tt.expectDeleteAttempts))

			getErr := guestClient.Get(t.Context(), client.ObjectKey{Name: staleClusterOperatorName}, &configv1.ClusterOperator{})
			if tt.expectClusterOperator {
				g.Expect(getErr).ToNot(HaveOccurred(), "kube-storage-version-migrator ClusterOperator should be kept")
			} else {
				g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(), "kube-storage-version-migrator ClusterOperator should not exist")
			}
			g.Expect(guestClient.Get(t.Context(), client.ObjectKeyFromObject(unrelatedClusterOperator()), &configv1.ClusterOperator{})).To(Succeed(),
				"unrelated ClusterOperators should not be touched")
		})
	}
}

func TestIsServiceAccountPullSecretsControllerDisabled(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		controllers []string
		expected    bool
	}{
		{
			name:        "When controllers is nil, it should return false",
			controllers: nil,
			expected:    false,
		},
		{
			name:        "When controllers is empty, it should return false",
			controllers: []string{},
			expected:    false,
		},
		{
			name:        "When controller is disabled, it should return true",
			controllers: []string{"*", "-openshift.io/serviceaccount-pull-secrets"},
			expected:    true,
		},
		{
			name:        "When controllers has other entries but not the disabled one, it should return false",
			controllers: []string{"*", "-some-other-controller"},
			expected:    false,
		},
		{
			name:        "When only the wildcard is present, it should return false",
			controllers: []string{"*"},
			expected:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(isServiceAccountPullSecretsControllerDisabled(tt.controllers)).To(Equal(tt.expected))
		})
	}
}

func TestReconcileRegistryAndIngress_ServiceAccountPullSecretsController(t *testing.T) {
	t.Parallel()

	hcpNamespace := "test-hcp-ns"

	serializeOCMConfig := func(t *testing.T, controllers []string) string {
		t.Helper()
		config := &openshiftcpv1.OpenShiftControllerManagerConfig{
			Controllers: controllers,
		}
		data, err := k8sutil.SerializeResource(config, api.Scheme)
		if err != nil {
			t.Fatalf("failed to serialize OCM config: %v", err)
		}
		return data
	}

	tests := []struct {
		name                   string
		platformType           hyperv1.PlatformType
		managementState        operatorv1.ManagementState
		existingOCMControllers []string
		hasExistingOCMConfig   bool
		expectedControllers    []string
	}{
		{
			name:                   "When managementState is Removed, it should disable serviceaccount-pull-secrets controller",
			platformType:           hyperv1.AWSPlatform,
			managementState:        operatorv1.Removed,
			existingOCMControllers: nil,
			hasExistingOCMConfig:   true,
			expectedControllers:    []string{"*", disabledServiceAccountPullSecretsController},
		},
		{
			name:                   "When managementState changes from Removed to Managed, it should re-enable serviceaccount-pull-secrets controller",
			platformType:           hyperv1.AWSPlatform,
			managementState:        operatorv1.Managed,
			existingOCMControllers: []string{"*", disabledServiceAccountPullSecretsController},
			hasExistingOCMConfig:   true,
			expectedControllers:    []string{"*"},
		},
		{
			name:                   "When managementState is Managed and controller is already enabled, it should not change controllers",
			platformType:           hyperv1.AWSPlatform,
			managementState:        operatorv1.Managed,
			existingOCMControllers: []string{"*"},
			hasExistingOCMConfig:   true,
			expectedControllers:    []string{"*"},
		},
		{
			name:                   "When platform is IBMCloud, it should not modify OCM config regardless of managementState",
			platformType:           hyperv1.IBMCloudPlatform,
			managementState:        operatorv1.Removed,
			existingOCMControllers: nil,
			hasExistingOCMConfig:   true,
			expectedControllers:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			registryConfig := manifests.Registry()
			registryConfig.Spec.ManagementState = tt.managementState

			guestClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(registryConfig).
				Build()

			ocmConfigMap := cpomanifests.OpenShiftControllerManagerConfig(hcpNamespace)
			if tt.hasExistingOCMConfig {
				ocmConfigMap.Data = map[string]string{}
				if tt.existingOCMControllers != nil {
					ocmConfigMap.Data[ocm.ConfigKey] = serializeOCMConfig(t, tt.existingOCMControllers)
				} else {
					ocmConfigMap.Data[ocm.ConfigKey] = serializeOCMConfig(t, nil)
				}
			}

			cpClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(ocmConfigMap).
				Build()

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: hcpNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: tt.platformType,
					},
				},
			}

			r := &reconciler{
				client:                 guestClient,
				cpClient:               cpClient,
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
				platformType:           tt.platformType,
				hcpNamespace:           hcpNamespace,
			}

			log := zapr.NewLogger(zaptest.NewLogger(t))
			errs := r.reconcileRegistryAndIngress(t.Context(), hcp, log)
			for _, e := range errs {
				g.Expect(e.Error()).ToNot(ContainSubstring("openshift-controller-manager config"), "unexpected OCM config error: %v", e)
			}

			resultConfigMap := cpomanifests.OpenShiftControllerManagerConfig(hcpNamespace)
			err := cpClient.Get(t.Context(), client.ObjectKeyFromObject(resultConfigMap), resultConfigMap)
			g.Expect(err).ToNot(HaveOccurred(), "failed to get OCM ConfigMap")

			if tt.expectedControllers == nil {
				config := &openshiftcpv1.OpenShiftControllerManagerConfig{}
				if configStr, exists := resultConfigMap.Data[ocm.ConfigKey]; exists && len(configStr) > 0 {
					err := k8sutil.DeserializeResource(configStr, config, api.Scheme)
					g.Expect(err).ToNot(HaveOccurred(), "failed to deserialize OCM config")
				}
				g.Expect(config.Controllers).To(BeNil(), "controllers should remain nil for excluded platform")
			} else {
				config := &openshiftcpv1.OpenShiftControllerManagerConfig{}
				configStr, exists := resultConfigMap.Data[ocm.ConfigKey]
				g.Expect(exists).To(BeTrue(), "OCM config should exist")
				err := k8sutil.DeserializeResource(configStr, config, api.Scheme)
				g.Expect(err).ToNot(HaveOccurred(), "failed to deserialize OCM config")
				g.Expect(config.Controllers).To(Equal(tt.expectedControllers))
			}
		})
	}
}

func TestReconcileConfigOperatorReconciliationCondition(t *testing.T) {
	testCases := []struct {
		name                   string
		reconcileErr           error
		existingCondition      *metav1.Condition
		expectedConditionState metav1.ConditionStatus
		expectedReason         string
		expectedMessage        string
	}{
		{
			name:                   "When reconciliation succeeds it should set condition to True",
			reconcileErr:           nil,
			expectedConditionState: metav1.ConditionTrue,
			expectedReason:         hyperv1.AsExpectedReason,
			expectedMessage:        hyperv1.AllIsWellMessage,
		},
		{
			name:                   "When reconciliation fails it should set condition to False with error message",
			reconcileErr:           fmt.Errorf("failed to reconcile crds: connection refused"),
			expectedConditionState: metav1.ConditionFalse,
			expectedReason:         hyperv1.ReconcileErrorReason,
			expectedMessage:        "failed to reconcile crds: connection refused",
		},
		{
			name:         "When reconciliation recovers from error it should transition condition to True",
			reconcileErr: nil,
			existingCondition: &metav1.Condition{
				Type:    string(hyperv1.ConfigOperatorReconciliationSucceeded),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.ReconcileErrorReason,
				Message: "previous error",
			},
			expectedConditionState: metav1.ConditionTrue,
			expectedReason:         hyperv1.AsExpectedReason,
			expectedMessage:        hyperv1.AllIsWellMessage,
		},
		{
			name:         "When reconciliation fails after success it should transition condition to False",
			reconcileErr: fmt.Errorf("failed to reconcile namespaces: context deadline exceeded"),
			existingCondition: &metav1.Condition{
				Type:    string(hyperv1.ConfigOperatorReconciliationSucceeded),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.AsExpectedReason,
				Message: hyperv1.AllIsWellMessage,
			},
			expectedConditionState: metav1.ConditionFalse,
			expectedReason:         hyperv1.ReconcileErrorReason,
			expectedMessage:        "failed to reconcile namespaces: context deadline exceeded",
		},
		{
			name:                   "When error message exceeds max length it should be truncated",
			reconcileErr:           fmt.Errorf("%s", strings.Repeat("a", 2000)),
			expectedConditionState: metav1.ConditionFalse,
			expectedReason:         hyperv1.ReconcileErrorReason,
			expectedMessage:        strings.Repeat("a", maxConditionMessageLength-3) + "...",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			hcp := fakeHCP()
			hcp.Generation = 7
			if tc.existingCondition != nil {
				meta.SetStatusCondition(&hcp.Status.Conditions, *tc.existingCondition)
			}

			cpClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(hcp).
				WithStatusSubresource(&hyperv1.HostedControlPlane{}).
				Build()

			r := &reconciler{
				cpClient:     cpClient,
				hcpName:      hcp.Name,
				hcpNamespace: hcp.Namespace,
			}

			ctx := logr.NewContext(t.Context(), zapr.NewLogger(zaptest.NewLogger(t)))
			err := r.reconcileConfigOperatorReconciliationCondition(ctx, hcp, tc.reconcileErr)
			g.Expect(err).ToNot(HaveOccurred())

			updatedHCP := &hyperv1.HostedControlPlane{}
			err = cpClient.Get(ctx, client.ObjectKeyFromObject(hcp), updatedHCP)
			g.Expect(err).ToNot(HaveOccurred())

			condition := meta.FindStatusCondition(updatedHCP.Status.Conditions, string(hyperv1.ConfigOperatorReconciliationSucceeded))
			g.Expect(condition).ToNot(BeNil(), "ConfigOperatorReconciliationSucceeded condition should be present")
			g.Expect(condition.Status).To(Equal(tc.expectedConditionState))
			g.Expect(condition.Reason).To(Equal(tc.expectedReason))
			g.Expect(condition.Message).To(Equal(tc.expectedMessage))
			g.Expect(condition.ObservedGeneration).To(Equal(hcp.Generation))
		})
	}
}

func TestReconcileAzureCloudNodeManager(t *testing.T) {
	g := NewWithT(t)

	guestClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
	r := &reconciler{
		client:                 guestClient,
		CreateOrUpdateProvider: &simpleCreateOrUpdater{},
	}

	errs := r.reconcileAzureCloudNodeManager(t.Context(), "cloud-node-manager-image")
	g.Expect(errs).To(BeEmpty())

	daemonSet := ccm.CloudNodeManagerDaemonSet()
	g.Expect(guestClient.Get(t.Context(), client.ObjectKeyFromObject(daemonSet), daemonSet)).To(Succeed())

	g.Expect(karpenterutil.KarpenterBaseTaints).ToNot(BeEmpty())
	for _, taint := range karpenterutil.KarpenterBaseTaints {
		g.Expect(daemonSet.Spec.Template.Spec.Tolerations).To(ContainElement(Satisfy(func(toleration corev1.Toleration) bool {
			return toleration.ToleratesTaint(logr.Discard(), &taint, false)
		})), "cloud node manager must tolerate Karpenter taint %s", taint.Key)
	}
}
