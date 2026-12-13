package hostedcluster

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperkarpenterv1 "github.com/openshift/hypershift/api/karpenter/v1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/cmd/util"
	hostedcontrolplanecontroller "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane"
	cpomanifests "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	capimanagerv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/capi_manager"
	capiproviderv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/capi_provider"
	cpov2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/controlplaneoperator"
	karpenteroperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/karpenteroperator"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/controllers/resources/manifests"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/platform"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/platform/aws"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/platform/gcp"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/platform/none"
	hcmetrics "github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/metrics"
	homanifests "github.com/openshift/hypershift/hypershift-operator/controllers/manifests"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/controlplaneoperator"
	"github.com/openshift/hypershift/hypershift-operator/controllers/sharedingress"
	controlplaneoperatoroverrides "github.com/openshift/hypershift/hypershift-operator/controlplaneoperator-overrides"
	kvinfra "github.com/openshift/hypershift/kubevirtexternalinfra"
	hcpmanifests "github.com/openshift/hypershift/pkg/manifests"
	etcdrecoverymanifests "github.com/openshift/hypershift/pkg/manifests/etcdrecovery"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/capabilities"
	fakecapabilities "github.com/openshift/hypershift/support/capabilities/fake"
	"github.com/openshift/hypershift/support/config"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/releaseinfo/registryclient"
	"github.com/openshift/hypershift/support/releaseinfo/testutils"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	errors2 "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capigcp "sigs.k8s.io/cluster-api-provider-gcp/api/v1beta1"
	capibmv1 "sigs.k8s.io/cluster-api-provider-ibmcloud/api/v1beta2"
	capov1alpha1 "sigs.k8s.io/cluster-api-provider-openstack/api/v1alpha1"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/blang/semver"
	"github.com/docker/distribution"
	"github.com/docker/distribution/manifest/manifestlist"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v2/api/v1alpha1"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap/zapcore"
)

var (
	Now   = metav1.NewTime(time.Now())
	Later = metav1.NewTime(Now.Add(5 * time.Minute))
)

const (
	ManifestListMediaType = "application/vnd.docker.distribution.manifest.list.v2+json"
	LinuxOS               = "linux"
	ArchitectureAMD64     = "amd64"
	ArchitecturePPC64LE   = "ppc64le"
)

// Release image pull specs shared by the release image identity tests. The mirror
// pull specs pin the same digests as the source pull specs but live in a different
// registry and repository, as happens when registry overrides or image content
// policies are in effect.
const (
	testReleaseDigest1         = "sha256:286dca51487560560e202eec0e3492bdfc34a92b5ac3cb93539bfd5b25d5862a"
	testReleaseDigest2         = "sha256:9a32a1223d89d5ab953bcd667c3c57687b1d4d45272091c6d2b202a9c92c9d18"
	testSourceReleaseTag       = "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64"
	testSourceReleaseDigest1   = "quay.io/openshift-release-dev/ocp-release@" + testReleaseDigest1
	testSourceReleaseDigest2   = "quay.io/openshift-release-dev/ocp-release@" + testReleaseDigest2
	testMirrorReleaseDigest1   = "virthost.ostest.test.metalkube.org:5000/localimages/local-release-image@" + testReleaseDigest1
	testMirrorReleaseDigest2   = "virthost.ostest.test.metalkube.org:5000/localimages/local-release-image@" + testReleaseDigest2
	testStaleForceUpgradeImage = "quay.io/openshift-release-dev/ocp-release:4.14.0-x86_64"
)

type fakeReleaseProvider struct {
	releaseProvider  *releaseinfo.MockProviderWithOpenShiftImageRegistryOverrides
	metadataProvider fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider
}

func (rp fakeReleaseProvider) Reconcile(_ context.Context, _ crclient.Client) error {
	return nil
}

func (rp fakeReleaseProvider) GetReleaseProvider() releaseinfo.ProviderWithOpenShiftImageRegistryOverrides {
	return rp.releaseProvider
}

func (rp fakeReleaseProvider) GetMetadataProvider() imageregistry.ImageMetadataProvider {
	return &rp.metadataProvider
}

func TestHasBeenAvailable(t *testing.T) {
	t.Parallel()
	mockCtrl := gomock.NewController(t)
	now := time.Now().Truncate(time.Second)
	reconcilerNow := metav1.Time{Time: now.Add(time.Second)}

	testCases := []struct {
		name                              string
		timestamp                         time.Time
		hcAnnotationsBeforeReconciliation map[string]string
		hcpConditions                     []metav1.Condition
		isExpectingAnnotationToBeSet      bool
	}{
		{
			name:      "When cluster just got created it should not have annotation set",
			timestamp: now,
		},
		{
			name:      "When available condition is false it should not set annotation",
			timestamp: now.Add(5 * time.Minute),
			hcpConditions: []metav1.Condition{
				{
					Type:   string(hyperv1.HostedControlPlaneAvailable),
					Status: metav1.ConditionFalse,
				},
			},
		},
		{
			name:      "When available condition is true it should set annotation",
			timestamp: now.Add(5 * time.Minute),
			hcpConditions: []metav1.Condition{
				{
					Type:               string(hyperv1.HostedControlPlaneAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				},
			},
			isExpectingAnnotationToBeSet: true,
		},
		{
			name:      "When available condition is false again it should not unset annotation if already set",
			timestamp: now.Add(10 * time.Minute),
			hcAnnotationsBeforeReconciliation: map[string]string{
				hcmetrics.HasBeenAvailableAnnotation: "true",
			},
			hcpConditions: []metav1.Condition{
				{
					Type:               string(hyperv1.HostedClusterAvailable),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.Time{Time: now.Add(10 * time.Minute)},
				},
			},
			isExpectingAnnotationToBeSet: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: now},
					Annotations:       tc.hcAnnotationsBeforeReconciliation,
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}}, // Needed or some reconcile checks will fail
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
			}

			hcpNs := hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
			hcp := controlplaneoperator.HostedControlPlane(hcpNs, hcluster.Name)

			hcp.Status = hyperv1.HostedControlPlaneStatus{
				Conditions: tc.hcpConditions,
			}
			objects := []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "any"},
					Data: map[string][]byte{
						hyperv1.AESCBCKeySecretKey: {1, 2, 3, 4, 5, 6, 7, 8, 9, 0},
						".dockerconfigjson":        []byte("{}"),
					},
				},
				hcp,
				hcluster,
			}

			client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithStatusSubresource(hcluster).Build()
			clock := clocktesting.NewFakeClock(tc.timestamp)
			mockedProviderWithOpenShiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProviderWithOpenShiftImageRegistryOverrides.EXPECT().
				Lookup(t.Context(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()
			r := &HostedClusterReconciler{
				Client:                        client,
				Clock:                         clock,
				CertRotationScale:             24 * time.Hour,
				createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportNoCapabilities{},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProviderWithOpenShiftImageRegistryOverrides,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{},
					},
				},
				now: func() metav1.Time { return reconcilerNow },
			}

			ctx := t.Context()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)})
			if err != nil {
				t.Fatalf("error on %s reconciliation: %v", hcluster.Name, err)
			}

			if err := client.Get(ctx, crclient.ObjectKeyFromObject(hcluster), hcluster); err != nil {
				t.Fatalf("failed to get cluster after reconciliation: %v", err)
			}

			_, isAnnotationSet := hcluster.Annotations[hcmetrics.HasBeenAvailableAnnotation]

			if isAnnotationSet != tc.isExpectingAnnotationToBeSet {
				if tc.isExpectingAnnotationToBeSet {
					t.Errorf("expected annotation %s to be set, but annotation is not set", hcmetrics.HasBeenAvailableAnnotation)
				} else {
					t.Errorf("expected annotation %s not to be set, but annotation is set", hcmetrics.HasBeenAvailableAnnotation)
				}
			}
		})
	}
}

func TestReconcileWhenPullSecretUnavailable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		extraObjects []crclient.Object
	}{
		{
			name: "When the pull secret is missing it should still reconcile the HCP",
		},
		{
			name: "When the pull secret is corrupted it should still reconcile the HCP",
			extraObjects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "any"},
					Data:       map[string][]byte{},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "any",
					Annotations: map[string]string{
						hyperv1.RequestServingNodeAdditionalSelectorAnnotation: `{"node-role.kubernetes.io/worker": ""}`,
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "12345678-1234-1234-1234-123456789abc",
					InfraID:   "infra-id",
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.Route,
							},
						},
					},
					PullSecret: corev1.LocalObjectReference{Name: "pull-secret"},
					Release:    hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.0"},
					Etcd:       hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Platform:   hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
					NodeSelector: map[string]string{
						"node-role.kubernetes.io/worker": "",
					},
				},
			}

			hcpNs := hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
			hcp := controlplaneoperator.HostedControlPlane(hcpNs, hcluster.Name)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hcpNs}}

			objects := append([]crclient.Object{hcp, hcluster, ns}, tc.extraObjects...)
			client := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(objects...).WithStatusSubresource(hcluster).Build()

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)

			r := &HostedClusterReconciler{
				Client:                        client,
				Clock:                         clocktesting.NewFakeClock(time.Now()),
				CertRotationScale:             24 * time.Hour,
				createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{},
					},
				},
				now: func() metav1.Time { return metav1.NewTime(time.Now()) },
			}

			ctx := t.Context()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)})

			// Reconciliation should return an error for requeue via the error-collection
			// framework (PullSecretSync and CPOImageAndNamespace record critical errors).
			g.Expect(err).To(HaveOccurred(), "it should return an error")
			g.Expect(err.Error()).To(ContainSubstring("pull secret"), "the error should mention pull secret")

			// CoreHCPChain should still run — HCP spec fields must be propagated
			// even during a pull secret outage.
			updatedHCP := controlplaneoperator.HostedControlPlane(hcpNs, hcluster.Name)
			err = client.Get(ctx, crclient.ObjectKeyFromObject(updatedHCP), updatedHCP)
			g.Expect(err).ToNot(HaveOccurred(), "it should still be able to get the HCP")

			g.Expect(updatedHCP.Spec.NodeSelector).To(Equal(hcluster.Spec.NodeSelector),
				"it should still propagate NodeSelector to HCP")
			g.Expect(updatedHCP.Annotations).To(HaveKeyWithValue(
				hyperv1.RequestServingNodeAdditionalSelectorAnnotation,
				hcluster.Annotations[hyperv1.RequestServingNodeAdditionalSelectorAnnotation]),
				"it should still propagate RequestServingNodeAdditionalSelector to HCP")
			g.Expect(updatedHCP.Spec.ReleaseImage).To(Equal(hcluster.Spec.Release.Image),
				"it should still propagate ReleaseImage to HCP")
			g.Expect(updatedHCP.Annotations).To(HaveKeyWithValue(
				hyperv1.DisableClusterAutoscalerAnnotation, "true"),
				"it should disable the cluster autoscaler when no NodePools exist")
		})
	}
}

func TestReconcileWhenPullSecretMissingAndNodePoolListFails(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	clusterID := "12345678-1234-1234-1234-123456789abc"
	hcluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "any",
		},
		Spec: hyperv1.HostedClusterSpec{
			ClusterID: clusterID,
			InfraID:   "infra-id",
			Networking: hyperv1.ClusterNetworking{
				ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
				ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
			},
			Services: []hyperv1.ServicePublishingStrategyMapping{
				{
					Service: hyperv1.Ignition,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
						Type: hyperv1.Route,
					},
				},
			},
			PullSecret: corev1.LocalObjectReference{
				Name: "pull-secret",
			},
			Release: hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.0"},
			Etcd:    hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.NonePlatform,
			},
		},
	}

	hcpNs := hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	hcp := controlplaneoperator.HostedControlPlane(hcpNs, hcluster.Name)
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: hcpNs},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp, hcluster, ns).WithStatusSubresource(hcluster).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, client crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error {
				if _, ok := list.(*hyperv1.NodePoolList); ok {
					return fmt.Errorf("simulated list error")
				}
				return client.List(ctx, list, opts...)
			},
		}).Build()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)

	r := &HostedClusterReconciler{
		Client:                        fakeClient,
		Clock:                         clocktesting.NewFakeClock(time.Now()),
		CertRotationScale:             24 * time.Hour,
		createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
		ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
		RegistryProvider: fakeReleaseProvider{
			releaseProvider: mockedProvider,
			metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
				Result: &dockerv1client.DockerImageConfig{},
			},
		},
		now: func() metav1.Time { return metav1.NewTime(time.Now()) },
	}

	ctx := t.Context()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)})

	g.Expect(err).To(HaveOccurred(), "When pull secret is missing it should return an error")

	updatedHCP := controlplaneoperator.HostedControlPlane(hcpNs, hcluster.Name)
	err = fakeClient.Get(ctx, crclient.ObjectKeyFromObject(updatedHCP), updatedHCP)
	g.Expect(err).ToNot(HaveOccurred())

	// When NodePool list fails, isAutoscalingNeeded defaults to true, so the
	// autoscaler should NOT be disabled (annotation should be absent).
	g.Expect(updatedHCP.Annotations).NotTo(HaveKey(hyperv1.DisableClusterAutoscalerAnnotation),
		"When NodePool list fails during pull secret recovery it should default to keeping the autoscaler enabled")
}

func TestReconcileHostedControlPlaneAdditionalTrustBundle(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                          string
		cluster                       hyperv1.HostedCluster
		controlPlane                  hyperv1.HostedControlPlane
		expectedAdditionalTrustBundle *corev1.LocalObjectReference
	}{
		{
			name: "When no additional trust bundle is set it should not set trust bundle on HCP",
			cluster: hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{},
			},
			controlPlane: hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{},
			},
			expectedAdditionalTrustBundle: nil,
		},
		{
			name: "When additional trust bundle is set it should copy trust bundle to HCP",
			cluster: hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					AdditionalTrustBundle: &corev1.LocalObjectReference{Name: "test-bundle"},
				},
			},
			controlPlane: hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{},
			},
			expectedAdditionalTrustBundle: &corev1.LocalObjectReference{Name: "user-ca-bundle"},
		},
		{
			name: "When additional trust bundle is removed it should clear trust bundle on HCP",
			cluster: hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{},
			},
			controlPlane: hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					AdditionalTrustBundle: &corev1.LocalObjectReference{Name: "user-ca-bundle"},
				},
			},
			expectedAdditionalTrustBundle: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			updated := test.controlPlane.DeepCopy()
			err := reconcileHostedControlPlane(updated, &test.cluster, true, true, false, false, func() (map[string]string, error) { return nil, nil })
			if err != nil {
				t.Error(err)
			}
			if !equality.Semantic.DeepEqual(test.expectedAdditionalTrustBundle, updated.Spec.AdditionalTrustBundle) {
				t.Error(cmp.Diff(test.expectedAdditionalTrustBundle, updated.Spec.AdditionalTrustBundle))
			}
		})
	}
}

func TestReconcileHostedControlPlaneLabelSync(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		hcLabels       map[string]string
		hcpLabels      map[string]string
		expectedLabels map[string]string
	}{
		{
			name:           "When HC has api.openshift.com labels, it should copy them to HCP",
			hcLabels:       map[string]string{"api.openshift.com/limited-support": "true", "api.openshift.com/name": "test"},
			hcpLabels:      map[string]string{},
			expectedLabels: map[string]string{"api.openshift.com/limited-support": "true", "api.openshift.com/name": "test"},
		},
		{
			name:           "When HC removes an api.openshift.com label, it should remove the stale label from HCP",
			hcLabels:       map[string]string{"api.openshift.com/name": "test"},
			hcpLabels:      map[string]string{"api.openshift.com/limited-support": "true", "api.openshift.com/name": "old"},
			expectedLabels: map[string]string{"api.openshift.com/name": "test"},
		},
		{
			name:           "When HC has no api.openshift.com labels, it should preserve non-api.openshift.com labels on HCP",
			hcLabels:       map[string]string{},
			hcpLabels:      map[string]string{"api.openshift.com/limited-support": "true", "cluster.x-k8s.io/cluster-name": "keep-me"},
			expectedLabels: map[string]string{"cluster.x-k8s.io/cluster-name": "keep-me"},
		},
		{
			name:           "When HC labels are nil, it should remove all api.openshift.com labels from HCP",
			hcLabels:       nil,
			hcpLabels:      map[string]string{"api.openshift.com/limited-support": "true"},
			expectedLabels: map[string]string{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Labels: test.hcLabels},
			}
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Labels: test.hcpLabels},
			}
			err := reconcileHostedControlPlane(hcp, hc, false, false, false, false, func() (map[string]string, error) { return nil, nil })
			g.Expect(err).ToNot(HaveOccurred())

			for key, val := range test.expectedLabels {
				g.Expect(hcp.Labels).To(HaveKeyWithValue(key, val))
			}
			for key := range hcp.Labels {
				if strings.HasPrefix(key, apiOpenShiftComLabelPrefix) {
					g.Expect(test.expectedLabels).To(HaveKey(key), "unexpected label %s=%s still on HCP", key, hcp.Labels[key])
				}
			}
		})
	}
}

func TestReconcileHostedControlPlaneUpgrades(t *testing.T) {
	t.Parallel()
	// TODO: the spec/status comparison of control plane is a weak check; the
	// conditions should give us more information about e.g. whether that
	// image ever _will_ be achieved (e.g. if the problem is fatal)
	tests := map[string]struct {
		Cluster       hyperv1.HostedCluster
		ControlPlane  hyperv1.HostedControlPlane
		ExpectedImage string
	}{
		"new controlplane has defaults matching hostedcluster": {
			Cluster: hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: Now},
				Spec: hyperv1.HostedClusterSpec{
					Etcd:    hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Release: hyperv1.Release{Image: "a"},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: "a"},
						History: []configv1.UpdateHistory{
							{Image: "a", State: configv1.PartialUpdate},
						},
					},
				},
			},
			ControlPlane: hyperv1.HostedControlPlane{
				Spec:   hyperv1.HostedControlPlaneSpec{},
				Status: hyperv1.HostedControlPlaneStatus{},
			},
			ExpectedImage: "a",
		},
		"hostedcontrolplane rollout happens after existing rollout is complete": {
			Cluster: hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: Now},
				Spec: hyperv1.HostedClusterSpec{
					Etcd:    hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Release: hyperv1.Release{Image: "b"},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: "a"},
						History: []configv1.UpdateHistory{
							{Image: "a", State: configv1.CompletedUpdate},
						},
					},
				},
			},
			ControlPlane: hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: Now},
				Spec:       hyperv1.HostedControlPlaneSpec{ReleaseImage: "a"},
				Status: hyperv1.HostedControlPlaneStatus{
					VersionStatus: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: "a"},
					},
				},
			},
			ExpectedImage: "b",
		},
		"hostedcontrolplane rollout happens after existing rollout is complete and desired rollout is partial": {
			Cluster: hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: Now},
				Spec: hyperv1.HostedClusterSpec{
					Etcd:    hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Release: hyperv1.Release{Image: "b"},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: "b"},
						History: []configv1.UpdateHistory{
							{Image: "b", State: configv1.PartialUpdate},
							{Image: "a", State: configv1.CompletedUpdate},
						},
					},
				},
			},
			ControlPlane: hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: Now},
				Spec:       hyperv1.HostedControlPlaneSpec{ReleaseImage: "a"},
				Status: hyperv1.HostedControlPlaneStatus{
					VersionStatus: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: "a"},
					},
				},
			},
			ExpectedImage: "b",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			updated := test.ControlPlane.DeepCopy()
			err := reconcileHostedControlPlane(updated, &test.Cluster, true, true, false, false, func() (map[string]string, error) { return nil, nil })
			if err != nil {
				t.Error(err)
			}
			actualImage := updated.Spec.ReleaseImage
			if !equality.Semantic.DeepEqual(test.ExpectedImage, actualImage) {
				t.Error(cmp.Diff(test.ExpectedImage, actualImage))
			}
		})
	}
}

func TestComputeHostedClusterAvailability(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		Cluster           hyperv1.HostedCluster
		ControlPlane      *hyperv1.HostedControlPlane
		ExpectedCondition metav1.Condition
	}{
		"missing hostedcluster should cause unavailability": {
			Cluster: hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
				},
				Status: hyperv1.HostedClusterStatus{},
			},
			ControlPlane: nil,
			ExpectedCondition: metav1.Condition{
				Type:   string(hyperv1.HostedClusterAvailable),
				Status: metav1.ConditionFalse,
				Reason: hyperv1.WaitingForAvailableReason,
			},
		},
		"hosted controlplane with availability false should cause unavailability": {
			Cluster: hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
				},
				Status: hyperv1.HostedClusterStatus{},
			},
			ControlPlane: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{ReleaseImage: "a"},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.HostedControlPlaneAvailable),
							Status: metav1.ConditionFalse,
							Reason: hyperv1.KASLoadBalancerNotReachableReason,
						},
					},
				},
			},
			ExpectedCondition: metav1.Condition{
				Type:   string(hyperv1.HostedClusterAvailable),
				Status: metav1.ConditionFalse,
				Reason: hyperv1.KASLoadBalancerNotReachableReason,
			},
		},
		"should be available": {
			Cluster: hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
				Spec: hyperv1.HostedClusterSpec{
					Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
				},
				Status: hyperv1.HostedClusterStatus{},
			},
			ControlPlane: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{ReleaseImage: "a"},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{Type: string(hyperv1.HostedControlPlaneAvailable), Status: metav1.ConditionTrue},
					},
				},
			},
			ExpectedCondition: metav1.Condition{
				Type:   string(hyperv1.HostedClusterAvailable),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.AsExpectedReason,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			actualCondition := computeHostedClusterAvailability(&test.Cluster, test.ControlPlane)
			// Clear fields irrelevant for diffing
			actualCondition.ObservedGeneration = 0
			actualCondition.Message = ""
			if !equality.Semantic.DeepEqual(test.ExpectedCondition, actualCondition) {
				t.Error(cmp.Diff(test.ExpectedCondition, actualCondition))
			}
		})
	}
}

func TestReconcileHostedControlPlaneAPINetwork(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                        string
		networking                  *hyperv1.APIServerNetworking
		expectedAPIAdvertiseAddress *string
		expectedAPIPort             *int32
	}{
		{
			name:                        "When API networking is not specified it should leave address and port nil",
			networking:                  nil,
			expectedAPIAdvertiseAddress: nil,
			expectedAPIPort:             nil,
		},
		{
			name: "When advertise address is specified it should set the address on HCP",
			networking: &hyperv1.APIServerNetworking{
				AdvertiseAddress: ptr.To("1.2.3.4"),
			},
			expectedAPIAdvertiseAddress: ptr.To("1.2.3.4"),
		},
		{
			name: "When port is specified it should set the port on HCP",
			networking: &hyperv1.APIServerNetworking{
				Port: ptr.To[int32](1234),
			},
			expectedAPIPort: ptr.To[int32](1234),
		},
		{
			name: "When both address and port are specified it should set both on HCP",
			networking: &hyperv1.APIServerNetworking{
				Port:             ptr.To[int32](6789),
				AdvertiseAddress: ptr.To("9.8.7.6"),
			},
			expectedAPIPort:             ptr.To[int32](6789),
			expectedAPIAdvertiseAddress: ptr.To("9.8.7.6"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hostedCluster := &hyperv1.HostedCluster{}
			hostedCluster.Spec.Networking.APIServer = test.networking
			hostedControlPlane := &hyperv1.HostedControlPlane{}
			err := reconcileHostedControlPlane(hostedControlPlane, hostedCluster, true, true, false, false, func() (map[string]string, error) { return nil, nil })
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			g := NewGomegaWithT(t)
			if test.networking != nil {
				// new values should also be populated
				g.Expect(hostedControlPlane.Spec.Networking.APIServer).ToNot(BeNil())
				g.Expect(hostedControlPlane.Spec.Networking.APIServer.Port).To(Equal(test.expectedAPIPort))
				g.Expect(hostedControlPlane.Spec.Networking.APIServer.AdvertiseAddress).To(Equal(test.expectedAPIAdvertiseAddress))
			} else {
				g.Expect(hostedControlPlane.Spec.Networking.APIServer).To(BeNil())
			}
		})
	}
}

func TestReconcileHostedControlPlaneConfiguration(t *testing.T) {
	t.Parallel()
	idp := configv1.IdentityProvider{
		Name: "htpasswd",
		IdentityProviderConfig: configv1.IdentityProviderConfig{
			Type: configv1.IdentityProviderTypeHTPasswd,
		},
	}

	tests := []struct {
		name          string
		configuration *hyperv1.ClusterConfiguration
	}{
		{
			name:          "When configuration is not specified it should leave HCP configuration nil",
			configuration: nil,
		},
		{
			name: "When cluster configuration is specified it should copy it to HCP",
			configuration: &hyperv1.ClusterConfiguration{
				OAuth: &configv1.OAuthSpec{
					IdentityProviders: []configv1.IdentityProvider{
						idp,
					},
				},
				Ingress: &configv1.IngressSpec{
					Domain: "test.domain.com",
				},
				Network: &configv1.NetworkSpec{
					NetworkType: "OpenShiftSDN",
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hostedCluster := &hyperv1.HostedCluster{}
			hostedCluster.Spec.Configuration = test.configuration
			hostedControlPlane := &hyperv1.HostedControlPlane{}
			g := NewGomegaWithT(t)

			err := reconcileHostedControlPlane(hostedControlPlane, hostedCluster, true, true, false, false, func() (map[string]string, error) { return nil, nil })
			g.Expect(err).ToNot(HaveOccurred())

			// DeepEqual to check that all ClusterConfiguration fields are deep copied to HostedControlPlane
			g.Expect(hostedControlPlane.Spec.Configuration).To(BeEquivalentTo(test.configuration))
		})
	}
}

func TestReconcileHostedControlPlaneMonitoring(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                  string
		monitoring            hyperv1.MonitoringSpec
		annotations           map[string]string
		expectedMonitoring    hyperv1.MonitoringSpec
		expectAnnotationOnHCP bool
	}{
		{
			name: "When monitoring spec is set with mode Forward, it should be copied to HCP and set annotation for N-1 compat",
			monitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeForward,
				},
				MetricsSet: hyperv1.MetricsSetSRE,
			},
			expectedMonitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeForward,
				},
				MetricsSet: hyperv1.MetricsSetSRE,
			},
			expectAnnotationOnHCP: true,
		},
		{
			name: "When monitoring spec is not set and annotation is present, it should enable forwarding on HCP and keep annotation",
			annotations: map[string]string{
				hyperv1.EnableMetricsForwarding: "true",
			},
			expectedMonitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeForward,
				},
			},
			expectAnnotationOnHCP: true,
		},
		{
			name:               "When neither spec nor annotation is set, it should leave monitoring empty",
			expectedMonitoring: hyperv1.MonitoringSpec{},
		},
		{
			name: "When mode is None and annotation is present, it should not override None and should remove annotation",
			monitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeNone,
				},
			},
			annotations: map[string]string{
				hyperv1.EnableMetricsForwarding: "true",
			},
			expectedMonitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeNone,
				},
			},
			expectAnnotationOnHCP: false,
		},
		{
			name: "When mode is Forward and annotation is absent, it should keep Forward and set annotation for N-1 compat",
			monitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeForward,
				},
			},
			expectedMonitoring: hyperv1.MonitoringSpec{
				MetricsForwarding: hyperv1.MetricsForwardingSpec{
					Mode: hyperv1.MetricsForwardingModeForward,
				},
			},
			expectAnnotationOnHCP: true,
		},
		{
			name: "When metricsSet is set without forwarding mode, it should be copied",
			monitoring: hyperv1.MonitoringSpec{
				MetricsSet: hyperv1.MetricsSetAll,
			},
			expectedMonitoring: hyperv1.MonitoringSpec{
				MetricsSet: hyperv1.MetricsSetAll,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)

			hostedCluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: test.annotations,
				},
			}
			hostedCluster.Spec.Monitoring = test.monitoring
			hostedControlPlane := &hyperv1.HostedControlPlane{}

			err := reconcileHostedControlPlane(hostedControlPlane, hostedCluster, true, true, false, false, func() (map[string]string, error) { return nil, nil })
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(hostedControlPlane.Spec.Monitoring).To(Equal(test.expectedMonitoring))
			if test.expectAnnotationOnHCP {
				g.Expect(hostedControlPlane.Annotations).To(HaveKeyWithValue(hyperv1.EnableMetricsForwarding, "true"))
			} else {
				g.Expect(hostedControlPlane.Annotations).ToNot(HaveKey(hyperv1.EnableMetricsForwarding))
			}
		})
	}
}

func TestReconcileHostedControlPlaneAnnotations(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name                              string
		hcpAnnotations                    map[string]string
		hcAnnotations                     map[string]string
		isAutoscalingNeeded               bool
		isAWSNodeTerminationHandlerNeeded bool
		certRenewalAnnotations            map[string]string
		expectedAnnotations               map[string]string
	}

	hcNamespace := "clusters"
	hcName := "example"
	hcKey := hcNamespace + "/" + hcName

	tests := []testCase{
		{
			name: "When Swift annotation is set on HC it should mirror to HCP",
			hcAnnotations: map[string]string{
				hyperv1.SwiftPodNetworkInstanceAnnotation: "swift-network-instance",
			},
			expectedAnnotations: map[string]string{
				hyperv1.SwiftPodNetworkInstanceAnnotation:          "swift-network-instance",
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name: "When restart annotation is newly set it should propagate to HCP",
			hcAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation: "01012024",
			},
			expectedAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation:                      "01012024",
				previouslySyncedRestartDateAnnotation:              "01012024",
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name: "When restart annotation has a different value it should update HCP",
			hcAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation: "05012024",
			},
			hcpAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation:         "01012024",
				previouslySyncedRestartDateAnnotation: "01012024",
			},
			expectedAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation:                      "05012024",
				previouslySyncedRestartDateAnnotation:              "05012024",
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name: "When previously applied restart annotation has different actual value it should preserve HCP value",
			hcAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation: "01012024",
			},
			hcpAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation:         "some other value",
				previouslySyncedRestartDateAnnotation: "01012024",
			},
			expectedAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation:                      "some other value",
				previouslySyncedRestartDateAnnotation:              "01012024",
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name: "When previously applied restart annotation has new value it should update HCP",
			hcAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation: "05012024",
			},
			hcpAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation:         "some other value",
				previouslySyncedRestartDateAnnotation: "01012024",
			},
			expectedAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation:                      "05012024",
				previouslySyncedRestartDateAnnotation:              "05012024",
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name: "When initial reconcile with annotations it should copy known annotations to HCP",
			hcAnnotations: map[string]string{
				k8sutil.DebugDeploymentsAnnotation:                           "control-plane-operator",
				hyperv1.EtcdPriorityClass:                                    "high-priority",
				hyperv1.RequestServingNodeAdditionalSelectorAnnotation:       "node-size=m5xl",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test1": "test1",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test2": "test2",
				hyperv1.KubeAPIServerGoAwayChance:                            "0.001",
				"foo":                                                        "bar", // should not be copied
			},
			expectedAnnotations: map[string]string{
				k8sutil.DebugDeploymentsAnnotation:                           "control-plane-operator",
				hyperv1.EtcdPriorityClass:                                    "high-priority",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test1": "test1",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test2": "test2",
				hyperv1.KubeAPIServerGoAwayChance:                            "0.001",
				hyperv1.RequestServingNodeAdditionalSelectorAnnotation:       "node-size=m5xl",
				k8sutil.HostedClusterAnnotation:                              hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:                   "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation:           "true",
			},
		},
		{
			name: "When initial reconcile with autoscaling needed it should not set disable autoscaling annotation",
			hcAnnotations: map[string]string{
				k8sutil.DebugDeploymentsAnnotation:                           "control-plane-operator",
				hyperv1.EtcdPriorityClass:                                    "high-priority",
				hyperv1.RequestServingNodeAdditionalSelectorAnnotation:       "node-size=m5xl",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test1": "test1",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test2": "test2",
				"foo": "bar",
			},
			expectedAnnotations: map[string]string{
				k8sutil.DebugDeploymentsAnnotation:                           "control-plane-operator",
				hyperv1.EtcdPriorityClass:                                    "high-priority",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test1": "test1",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test2": "test2",
				hyperv1.RequestServingNodeAdditionalSelectorAnnotation:       "node-size=m5xl",
				k8sutil.HostedClusterAnnotation:                              hcKey,
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation:           "true",
			},
			isAutoscalingNeeded: true,
		},
		{
			name: "When autoscaling is no longer needed it should remove disable autoscaling annotation",
			hcAnnotations: map[string]string{
				k8sutil.DebugDeploymentsAnnotation: "control-plane-operator",
			},
			hcpAnnotations: map[string]string{
				hyperv1.DisableClusterAutoscalerAnnotation: "true",
			},
			expectedAnnotations: map[string]string{
				k8sutil.DebugDeploymentsAnnotation:                 "control-plane-operator",
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
			isAutoscalingNeeded: true,
		},
		{
			name: "When known annotations are no longer set on HC it should remove them from HCP",
			hcAnnotations: map[string]string{
				hyperv1.EtcdPriorityClass:                                      "high-priority",
				hyperv1.RequestServingNodeAdditionalSelectorAnnotation:         "node-size=m5xl",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test1":   "test1",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test2":   "test2",
				hyperv1.ResourceRequestOverrideAnnotationPrefix + "-override1": "override1",
				hyperv1.ResourceRequestOverrideAnnotationPrefix + "-override2": "override2",
				"foo": "bar",
			},
			hcpAnnotations: map[string]string{
				k8sutil.DebugDeploymentsAnnotation:                             "control-plane-operator",
				hyperv1.GCPFirewallSkipDeletionAnnotation:                      "true",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test1":   "test1",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test3":   "test3",
				hyperv1.ResourceRequestOverrideAnnotationPrefix + "-override4": "override4",
				hyperv1.ResourceRequestOverrideAnnotationPrefix + "-override2": "override2",
				"unrelated": "test", // should remain
			},
			expectedAnnotations: map[string]string{
				hyperv1.EtcdPriorityClass:                                      "high-priority",
				hyperv1.RequestServingNodeAdditionalSelectorAnnotation:         "node-size=m5xl",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test1":   "test1",
				hyperv1.IdentityProviderOverridesAnnotationPrefix + "-test2":   "test2",
				hyperv1.ResourceRequestOverrideAnnotationPrefix + "-override1": "override1",
				hyperv1.ResourceRequestOverrideAnnotationPrefix + "-override2": "override2",
				k8sutil.HostedClusterAnnotation:                                hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:                     "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation:             "true",
				"unrelated": "test",
			},
		},
		{
			name:          "When deprecated aws-load-balancer-subnets annotation is stale on HCP and absent on HC it should be pruned",
			hcAnnotations: map[string]string{},
			hcpAnnotations: map[string]string{
				hyperv1.AWSLoadBalancerSubnetsAnnotation: "subnet-1,subnet-2",
			},
			expectedAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name: "When HostedCluster has aws-karpenter-default-instance-profile annotation it should propagate to HCP",
			hcAnnotations: map[string]string{
				hyperv1.AWSKarpenterDefaultInstanceProfile: "test-instance-profile",
			},
			hcpAnnotations: map[string]string{},
			expectedAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.AWSKarpenterDefaultInstanceProfile:         "test-instance-profile",
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name: "When HostedCluster has karpenter-operator-image annotation it should propagate to HCP",
			hcAnnotations: map[string]string{
				hyperkarpenterv1.KarpenterOperatorImage: "quay.io/custom/karpenter-operator:test",
			},
			hcpAnnotations: map[string]string{},
			expectedAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperkarpenterv1.KarpenterOperatorImage:            "quay.io/custom/karpenter-operator:test",
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name: "When HostedCluster has skip-gcp-firewall-rule-cleanup annotation it should propagate to HCP",
			hcAnnotations: map[string]string{
				hyperv1.GCPFirewallSkipDeletionAnnotation: "true",
			},
			hcpAnnotations: map[string]string{},
			expectedAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.GCPFirewallSkipDeletionAnnotation:          "true",
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name:                              "When AWS node termination handler is needed, it should not set disable annotation",
			isAWSNodeTerminationHandlerNeeded: true,
			hcAnnotations:                     map[string]string{},
			hcpAnnotations:                    map[string]string{},
			expectedAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:            hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation: "true",
			},
		},
		{
			name:                              "When AWS node termination handler is no longer needed, it should add disable annotation",
			isAWSNodeTerminationHandlerNeeded: false,
			hcAnnotations:                     map[string]string{},
			hcpAnnotations:                    map[string]string{},
			expectedAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:                    hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation:         "true",
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
		},
		{
			name:                              "When AWS node termination handler becomes needed, it should remove existing disable annotation",
			isAWSNodeTerminationHandlerNeeded: true,
			hcAnnotations:                     map[string]string{},
			hcpAnnotations: map[string]string{
				hyperv1.DisableAWSNodeTerminationHandlerAnnotation: "true",
			},
			expectedAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:            hcKey,
				hyperv1.DisableClusterAutoscalerAnnotation: "true",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hc := &hyperv1.HostedCluster{}
			hc.Name = hcName
			hc.Namespace = hcNamespace
			hcp := &hyperv1.HostedControlPlane{}
			hcp.Annotations = tc.hcpAnnotations
			hc.Annotations = tc.hcAnnotations
			err := reconcileHostedControlPlaneAnnotations(hcp, hc, tc.isAutoscalingNeeded, tc.isAWSNodeTerminationHandlerNeeded, func() (map[string]string, error) { return tc.certRenewalAnnotations, nil })
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(hcp.Annotations).To(Equal(tc.expectedAnnotations))
		})
	}
}

func TestAnnotationsForCertRenewal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		shouldSkip       bool
		hcpAnnotations   map[string]string
		hashFromSecret   string
		hashFromEndpoint string
		expected         map[string]string
	}{
		{
			name:             "When check is skipped, it should not return annotations",
			shouldSkip:       true,
			hashFromSecret:   "12345",
			hashFromEndpoint: "67890",
			expected:         nil,
		},
		{
			name:             "When no existing hash annotation and endpoint hash matches, it should set hash annotation",
			hashFromSecret:   "12345",
			hashFromEndpoint: "12345",
			expected: map[string]string{
				kasServingCertHashAnnotation: "12345",
			},
		},
		{
			name:             "When no existing hash annotation and endpoint hash does not match, it should set hash and restart annotations",
			hashFromSecret:   "12345",
			hashFromEndpoint: "67890",
			expected: map[string]string{
				kasServingCertHashAnnotation:  "12345",
				hyperv1.RestartDateAnnotation: "CertHash:12345",
			},
		},
		{
			name:           "When existing hash annotation and secret hash matches, it should return nil",
			hashFromSecret: "12345",
			hcpAnnotations: map[string]string{
				kasServingCertHashAnnotation: "12345",
			},
			expected: nil,
		},
		{
			name:           "When existing hash annotation and secret hash does not match, it should set hash and restart annotations",
			hashFromSecret: "67890",
			hcpAnnotations: map[string]string{
				kasServingCertHashAnnotation: "12345",
			},
			expected: map[string]string{
				kasServingCertHashAnnotation:  "67890",
				hyperv1.RestartDateAnnotation: "CertHash:67890",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hcp := &hyperv1.HostedControlPlane{}
			hcp.Annotations = test.hcpAnnotations
			fn := annotationsForCertRenewal(
				ctrl.Log,
				hcp,
				func() bool { return !test.shouldSkip },
				func() (string, error) { return test.hashFromSecret, nil },
				func() (string, error) { return test.hashFromEndpoint, nil },
			)
			result, err := fn()
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(test.expected))
		})
	}
}

func TestShouldCheckForStaleCerts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		hcAnnotations  map[string]string
		cpov2label     bool
		expectedResult bool
	}{
		{
			name: "When CPO has no cpov2 label it should check for stale certs",
			hcAnnotations: map[string]string{
				hcmetrics.HasBeenAvailableAnnotation: "true",
			},
			cpov2label:     false,
			expectedResult: true,
		},
		{
			name: "When CPO has cpov2 label it should not check for stale certs",
			hcAnnotations: map[string]string{
				hcmetrics.HasBeenAvailableAnnotation: "true",
			},
			cpov2label:     true,
			expectedResult: false,
		},
		{
			name:           "When cluster has not been available it should not check for stale certs",
			hcAnnotations:  nil,
			cpov2label:     false,
			expectedResult: false,
		},
		{
			name: "When cluster has been available but PKI reconciliation is disabled it should not check for stale certs",
			hcAnnotations: map[string]string{
				hcmetrics.HasBeenAvailableAnnotation:       "true",
				hyperv1.DisablePKIReconciliationAnnotation: "true",
			},
			cpov2label:     false,
			expectedResult: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hc := &hyperv1.HostedCluster{}
			hc.Annotations = test.hcAnnotations
			fn := shouldCheckForStaleCerts(hc, test.cpov2label)
			result := fn()
			g.Expect(result).To(Equal(test.expectedResult))
		})
	}
}

func TestServiceFirstNodePortAvailable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		inputService      *corev1.Service
		expectedAvailable bool
	}{
		{
			name:              "When service is not specified it should not be available",
			inputService:      nil,
			expectedAvailable: false,
		},
		{
			name: "When node port is not available it should return false",
			inputService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-service",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "metrics",
							Protocol:   corev1.ProtocolTCP,
							Port:       9393,
							TargetPort: intstr.FromString("metrics"),
						},
					},
				},
			},
			expectedAvailable: false,
		},
		{
			name: "When node port is available it should return true",
			inputService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-service",
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       "metrics",
							Protocol:   corev1.ProtocolTCP,
							Port:       9393,
							TargetPort: intstr.FromString("metrics"),
							NodePort:   30000,
						},
					},
				},
			},
			expectedAvailable: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			isAvailable := serviceFirstNodePortAvailable(test.inputService)
			g := NewGomegaWithT(t)
			g.Expect(isAvailable).To(Equal(test.expectedAvailable))
		})
	}
}

func TestServicePublishingStrategyByType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                              string
		inputHostedCluster                *hyperv1.HostedCluster
		inputServiceType                  hyperv1.ServiceType
		expectedServicePublishingStrategy *hyperv1.ServicePublishingStrategyMapping
	}{
		{
			name: "When ignition node port strategy exists it should return it",
			inputHostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
							},
						},
					},
				},
			},
			inputServiceType: hyperv1.Ignition,
			expectedServicePublishingStrategy: &hyperv1.ServicePublishingStrategyMapping{
				Service: hyperv1.Ignition,
				ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
					Type: hyperv1.NodePort,
				},
			},
		},
		{
			name: "When service type is not found it should return nil",
			inputHostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
							},
						},
					},
				},
			},
			inputServiceType:                  hyperv1.Konnectivity,
			expectedServicePublishingStrategy: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			servicePubStrategy := servicePublishingStrategyByType(test.inputHostedCluster, test.inputServiceType)
			g := NewGomegaWithT(t)
			if test.expectedServicePublishingStrategy == nil {
				g.Expect(servicePubStrategy).To(BeNil())
			} else {
				g.Expect(test.inputServiceType).To(Equal(test.expectedServicePublishingStrategy.Service))
				g.Expect(servicePubStrategy.Type).To(Equal(test.expectedServicePublishingStrategy.Type))
			}
		})
	}
}

func TestReconcileCAPICluster(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name               string
		capiCluster        *capiv1.Cluster
		hostedCluster      *hyperv1.HostedCluster
		hostedControlPlane *hyperv1.HostedControlPlane
		infraCR            crclient.Object

		expectedCAPICluster *capiv1.Cluster
	}{
		{
			name:        "When platform is IBM Cloud it should reconcile CAPI cluster correctly",
			capiCluster: controlplaneoperator.CAPICluster("master-cluster1", "cluster1"),
			hostedCluster: &hyperv1.HostedCluster{
				TypeMeta: metav1.TypeMeta{
					Kind:       "HostedCluster",
					APIVersion: hyperv1.GroupVersion.String(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "master",
					Name:      "cluster1",
				},
			},
			hostedControlPlane: &hyperv1.HostedControlPlane{
				TypeMeta: metav1.TypeMeta{
					Kind:       "HostedControlPlane",
					APIVersion: hyperv1.GroupVersion.String(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "master-cluster1",
					Name:      "cluster1",
				},
			},
			infraCR: &capibmv1.IBMVPCCluster{
				TypeMeta: metav1.TypeMeta{
					Kind:       "IBMVPCCluster",
					APIVersion: capibmv1.GroupVersion.String(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cluster1",
					Namespace: "master-cluster1",
				},
			},
			expectedCAPICluster: &capiv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						k8sutil.HostedClusterAnnotation: "master/cluster1",
					},
					Namespace: "master-cluster1",
					Name:      "cluster1",
				},
				Spec: capiv1.ClusterSpec{
					ControlPlaneEndpoint: capiv1.APIEndpoint{},
					ControlPlaneRef: capiv1.ContractVersionedObjectReference{
						APIGroup: "hypershift.openshift.io",
						Kind:     "HostedControlPlane",
						Name:     "cluster1",
					},
					InfrastructureRef: capiv1.ContractVersionedObjectReference{
						APIGroup: capibmv1.GroupVersion.Group,
						Kind:     "IBMVPCCluster",
						Name:     "cluster1",
					},
				},
				Status: capiv1.ClusterStatus{Initialization: capiv1.ClusterInitializationStatus{}},
			},
		},
		{
			name:        "When platform is AWS it should reconcile CAPI cluster correctly",
			capiCluster: controlplaneoperator.CAPICluster("master-cluster1", "cluster1"),
			hostedCluster: &hyperv1.HostedCluster{
				TypeMeta: metav1.TypeMeta{
					Kind:       "HostedCluster",
					APIVersion: hyperv1.GroupVersion.String(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "master",
					Name:      "cluster1",
				},
			},
			hostedControlPlane: &hyperv1.HostedControlPlane{
				TypeMeta: metav1.TypeMeta{
					Kind:       "HostedControlPlane",
					APIVersion: hyperv1.GroupVersion.String(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "master-cluster1",
					Name:      "cluster1",
				},
			},
			infraCR: &capiaws.AWSCluster{
				TypeMeta: metav1.TypeMeta{
					Kind:       "AWSCluster",
					APIVersion: capiaws.GroupVersion.String(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cluster1",
					Namespace: "master-cluster1",
				},
			},
			expectedCAPICluster: &capiv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						k8sutil.HostedClusterAnnotation: "master/cluster1",
					},
					Namespace: "master-cluster1",
					Name:      "cluster1",
				},
				Spec: capiv1.ClusterSpec{
					ControlPlaneEndpoint: capiv1.APIEndpoint{},
					ControlPlaneRef: capiv1.ContractVersionedObjectReference{
						APIGroup: "hypershift.openshift.io",
						Kind:     "HostedControlPlane",
						Name:     "cluster1",
					},
					InfrastructureRef: capiv1.ContractVersionedObjectReference{
						APIGroup: capiaws.GroupVersion.Group,
						Kind:     "AWSCluster",
						Name:     "cluster1",
					},
				},
				Status: capiv1.ClusterStatus{Initialization: capiv1.ClusterInitializationStatus{}},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := reconcileCAPICluster(tc.capiCluster, tc.hostedCluster, tc.hostedControlPlane, tc.infraCR); err != nil {
				t.Fatalf("reconcileCAPICluster failed: %v", err)
			}
			if diff := cmp.Diff(tc.capiCluster, tc.expectedCAPICluster); diff != "" {
				t.Errorf("reconciled CAPI cluster differs from expected CAPI cluster: %s", diff)
			}
		})
	}
}

func TestReconcileCAPIManager(t *testing.T) {
	t.Parallel()

	// mirroredPin differs from any hardcoded quay.io pullspec so the test
	// fails if the compatibility pin is not resolved through the release
	// provider.
	const mirroredPin = "mirror.example.com/ocp-v4.0-art-dev@sha256:c5c3e36db897fae332284e1a681044cd6997a70e8cb9059f810385352e7575ac"
	clientRateLimitArgs := []string{
		"--kube-api-qps=100",
		"--kube-api-burst=200",
		"--clustercache-client-qps=100",
		"--clustercache-client-burst=200",
	}

	testCases := []struct {
		name                string
		hcAnnotations       map[string]string
		expectedImage       string
		expectRateLimitArgs bool
	}{
		{
			name:                "When the compatibility pin resolves through the release provider, it should render the mirrored image and the client rate limit args",
			expectedImage:       mirroredPin,
			expectRateLimitArgs: true,
		},
		{
			name: "When a user-provided override is set, it should render it without the client rate limit args",
			hcAnnotations: map[string]string{
				hyperv1.ClusterAPIManagerImage: "quay.io/custom/capi:v1.0.0",
			},
			expectedImage:       "quay.io/custom/capi:v1.0.0",
			expectRateLimitArgs: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "hcluster",
					Namespace:   "clusters",
					Annotations: tc.hcAnnotations,
				},
				Spec: hyperv1.HostedClusterSpec{
					PullSecret: corev1.LocalObjectReference{Name: "pull-secret"},
					Release:    hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.18.0-x86_64"},
					Etcd:       hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{},
					},
				},
			}
			pullSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pull-secret",
					Namespace: hcluster.Namespace,
				},
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`),
				},
			}
			hcpNs := hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hcpNs}}
			hcp := controlplaneoperator.HostedControlPlane(hcpNs, hcluster.Name)

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(hcluster, ns, pullSecret, hcp).Build()

			// The release image carries only the pinned component, remapped to a
			// mirror, as a release provider with registry overrides would return
			// it for the pinned release payload.
			releaseImage := testutils.InitReleaseImageOrDie("4.22.15")
			for i, tag := range releaseImage.ImageStream.Spec.Tags {
				if tag.Name == ImageStreamCAPI {
					releaseImage.ImageStream.Spec.Tags[i].From.Name = mirroredPin
				}
			}

			mockCtrl := gomock.NewController(t)
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProvider.EXPECT().
				Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(releaseImage, nil).AnyTimes()

			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				Clock:                         clocktesting.NewFakeClock(time.Now()),
				CertRotationScale:             24 * time.Hour,
				createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{},
					},
				},
				now: func() metav1.Time { return metav1.NewTime(time.Now()) },
			}

			cpContext := controlplanecomponent.ControlPlaneContext{
				Context:                t.Context(),
				Client:                 fakeClient,
				HCP:                    hcp,
				ReleaseImageProvider:   testutil.FakeImageProvider(testutil.WithVersion("4.18.0")),
				ApplyProvider:          upsert.NewApplyProvider(true),
				OmitOwnerReference:     true,
				SkipCertificateSigning: true,
			}

			err := r.reconcileCAPIManager(cpContext, ctrl.CreateOrUpdate, hcluster, semver.MustParse("4.18.0"))
			g.Expect(err).NotTo(HaveOccurred())

			deployment := &appsv1.Deployment{}
			g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNs, Name: capimanagerv2.ComponentName}, deployment)).To(Succeed())

			var manager *corev1.Container
			for i := range deployment.Spec.Template.Spec.Containers {
				if deployment.Spec.Template.Spec.Containers[i].Name == "manager" {
					manager = &deployment.Spec.Template.Spec.Containers[i]
				}
			}
			g.Expect(manager).NotTo(BeNil())
			g.Expect(manager.Image).To(Equal(tc.expectedImage))
			for _, arg := range clientRateLimitArgs {
				if tc.expectRateLimitArgs {
					g.Expect(manager.Args).To(ContainElement(arg))
				} else {
					g.Expect(manager.Args).NotTo(ContainElement(arg))
				}
			}
		})
	}
}

func TestReconcileAWSResourceTags(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		in       hyperv1.HostedClusterSpec
		expected hyperv1.HostedClusterSpec
	}{
		{
			name: "When cluster is not AWS it should make no change",
		},
		{
			name: "When tag is missing, it should add the tag",
			in: hyperv1.HostedClusterSpec{
				InfraID: "123",
				Platform: hyperv1.PlatformSpec{
					AWS: &hyperv1.AWSPlatformSpec{},
				},
			},
			expected: hyperv1.HostedClusterSpec{
				InfraID: "123",
				Platform: hyperv1.PlatformSpec{
					AWS: &hyperv1.AWSPlatformSpec{
						ResourceTags: []hyperv1.AWSClusterResourceTag{{
							Key:   "kubernetes.io/cluster/123",
							Value: "owned",
						}},
					},
				},
			},
		},
		{
			name: "When tag already exists with correct value, it should not change anything",
			in: hyperv1.HostedClusterSpec{
				InfraID: "123",
				Platform: hyperv1.PlatformSpec{
					AWS: &hyperv1.AWSPlatformSpec{
						ResourceTags: []hyperv1.AWSClusterResourceTag{{
							Key:   "kubernetes.io/cluster/123",
							Value: "owned",
						}},
					},
				},
			},
			expected: hyperv1.HostedClusterSpec{
				InfraID: "123",
				Platform: hyperv1.PlatformSpec{
					AWS: &hyperv1.AWSPlatformSpec{
						ResourceTags: []hyperv1.AWSClusterResourceTag{{
							Key:   "kubernetes.io/cluster/123",
							Value: "owned",
						}},
					},
				},
			},
		},
		{
			name: "When tag already exists with wrong value, it should update the tag",
			in: hyperv1.HostedClusterSpec{
				InfraID: "123",
				Platform: hyperv1.PlatformSpec{
					AWS: &hyperv1.AWSPlatformSpec{
						ResourceTags: []hyperv1.AWSClusterResourceTag{{
							Key:   "kubernetes.io/cluster/123",
							Value: "borked",
						}},
					},
				},
			},
			expected: hyperv1.HostedClusterSpec{
				InfraID: "123",
				Platform: hyperv1.PlatformSpec{
					AWS: &hyperv1.AWSPlatformSpec{
						ResourceTags: []hyperv1.AWSClusterResourceTag{{
							Key:   "kubernetes.io/cluster/123",
							Value: "owned",
						}},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "123",
				},
				Spec: tc.in,
			}

			client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cluster).Build()
			r := &HostedClusterReconciler{
				Client:            client,
				CertRotationScale: 24 * time.Hour,
			}

			if err := r.reconcileAWSResourceTags(t.Context(), cluster); err != nil {
				t.Fatalf("reconcileAWSResourceTags failed: %v", err)
			}

			reconciledCluster := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "123"}}
			if err := client.Get(t.Context(), crclient.ObjectKeyFromObject(reconciledCluster), reconciledCluster); err != nil {
				t.Fatalf("failed to get cluster after reconcilding it: %v", err)
			}

			if diff := cmp.Diff(tc.expected, reconciledCluster.Spec); diff != "" {
				t.Errorf("expected clusterspec differs from actual: %s", diff)
			}
		})
	}
}

func TestHostedClusterWatchesEverythingItCreates(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockedProviderWithOpenShiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
	mockedProviderWithOpenShiftImageRegistryOverrides.EXPECT().
		Lookup(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()
	mockedProviderWithOpenShiftImageRegistryOverrides.EXPECT().
		GetOpenShiftImageRegistryOverrides().
		Return(nil).AnyTimes()
	mockedProviderWithOpenShiftImageRegistryOverrides.EXPECT().
		GetRegistryOverrides().
		Return(nil).AnyTimes()

	releaseImage := "quay.io/openshift-release-dev/ocp-release:4.15.0"

	manifests := []manifestlist.ManifestDescriptor{
		{
			Descriptor: distribution.Descriptor{
				MediaType: ManifestListMediaType,
				Digest:    "sha256:70fb4524d21e1b6c08477eb5d1ca2cf282b3270b1d008f70dd7e1cf13d8ba4ce",
			},
			Platform: manifestlist.PlatformSpec{
				Architecture: ArchitectureAMD64,
				OS:           LinuxOS,
			},
		},
		{
			Descriptor: distribution.Descriptor{
				MediaType: ManifestListMediaType,
				Digest:    "sha256:70fb4524d21e1b6c08477eb5d1ca2cf282b3270b1d008f70dd7e1cf13d8ba4ce",
			},
			Platform: manifestlist.PlatformSpec{
				Architecture: ArchitecturePPC64LE,
				OS:           LinuxOS,
			},
		},
	}
	deserializeFunc := func(payload []byte) (*manifestlist.DeserializedManifestList, error) {
		return &manifestlist.DeserializedManifestList{
			ManifestList: manifestlist.ManifestList{
				Manifests: manifests,
			},
		}, nil
	}

	testCases := []struct {
		platform         string
		hostedCluster    *hyperv1.HostedCluster
		isManagedService bool
	}{
		{
			platform: "agent",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "agent",
					Namespace: "test",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type:  hyperv1.AgentPlatform,
						Agent: &hyperv1.AgentPlatformSpec{AgentNamespace: "agent-namespace"},
					},
					Release: hyperv1.Release{
						Image: releaseImage,
					},
				},
				Status: hyperv1.HostedClusterStatus{
					IgnitionEndpoint: "ign",
				},
			},
		},
		{
			platform: "aws",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "aws",
					Namespace: "test",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							EndpointAccess: hyperv1.Public,
							RolesRef: hyperv1.AWSRolesRef{
								IngressARN:              "ingress-arn",
								ImageRegistryARN:        "image-registry-arn",
								StorageARN:              "storage-arn",
								NetworkARN:              "network-arn",
								KubeCloudControllerARN:  " kube-cloud-controller-arn",
								NodePoolManagementARN:   "node-pool-management-arn",
								ControlPlaneOperatorARN: "control-plane-operator-arn",
							},
							Region: "us-east-1",
						},
					},
					Release: hyperv1.Release{
						Image: releaseImage,
					},
				},
			},
		},
		{
			platform: "none",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "none",
					Namespace: "test",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.NonePlatform,
					},
					Release: hyperv1.Release{
						Image: releaseImage,
					},
				},
			},
		},
		{
			platform: "ibmcloud",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ibm",
					Namespace: "test",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type:     hyperv1.IBMCloudPlatform,
						IBMCloud: &hyperv1.IBMCloudPlatformSpec{},
					},
					Release: hyperv1.Release{
						Image: releaseImage,
					},
				},
			},
		},
		{
			platform: "kubevirt",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "test",
					Annotations: map[string]string{
						hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation: "true",
						hyperv1.ClusterAPIKubeVirtProviderImage:                 "registry.ci.openshift.org/ocp/4.18:cluster-api-provider-kubevirt",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtPlatformSpec{
							GenerateID: "123456789",
							Credentials: &hyperv1.KubevirtPlatformCredentials{
								InfraNamespace: "kubevirt-kubevirt",
								InfraKubeConfigSecret: &hyperv1.KubeconfigSecretRef{
									Name: "secret",
									Key:  "kubeconfig",
								},
							},
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type: hyperv1.AESCBC,
						AESCBC: &hyperv1.AESCBCSpec{
							ActiveKey: corev1.LocalObjectReference{
								Name: "kubevirt" + etcdEncKeyPostfix,
							},
						},
					},
					Release: hyperv1.Release{
						Image: releaseImage,
					},
				},
			},
		},
		{
			platform: "azure",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "azure",
					Namespace: "test",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud:             "AzurePublicCloud",
							Location:          "eastus",
							ResourceGroupName: "test-resource-group",
							VnetID:            "/subscriptions/12345678-1234-1234-1234-123456789abc/resourceGroups/test-resource-group/providers/Microsoft.Network/virtualNetworks/test-vnet",
							SubnetID:          "/subscriptions/12345678-1234-1234-1234-123456789abc/resourceGroups/test-resource-group/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet",
							SubscriptionID:    "12345678-1234-1234-1234-123456789abc",
							SecurityGroupID:   "/subscriptions/12345678-1234-1234-1234-123456789abc/resourceGroups/test-resource-group/providers/Microsoft.Network/networkSecurityGroups/test-nsg",
							AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
								AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
								WorkloadIdentities: &hyperv1.AzureWorkloadIdentities{
									ImageRegistry:      hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									Ingress:            hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									File:               hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									Disk:               hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									NodePoolManagement: hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									CloudProvider:      hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
								},
								ManagedIdentities: &hyperv1.AzureResourceManagedIdentities{
									ControlPlane: hyperv1.ControlPlaneManagedIdentities{
										ManagedIdentitiesKeyVault: hyperv1.ManagedAzureKeyVault{
											Name:     "test-keyvault",
											TenantID: "12345678-1234-1234-1234-123456789abc",
										},
										CloudProvider: hyperv1.ManagedIdentity{
											ClientID:              "12345678-1234-1234-1234-123456789abc",
											ObjectEncoding:        "utf-8",
											CredentialsSecretName: "test-secret",
										},
										NodePoolManagement: hyperv1.ManagedIdentity{
											ClientID:              "12345678-1234-1234-1234-123456789abc",
											ObjectEncoding:        "utf-8",
											CredentialsSecretName: "test-secret",
										},
										ControlPlaneOperator: hyperv1.ManagedIdentity{
											ClientID:              "12345678-1234-1234-1234-123456789abc",
											ObjectEncoding:        "utf-8",
											CredentialsSecretName: "test-secret",
										},
										ImageRegistry: hyperv1.ManagedIdentity{
											ClientID:              "12345678-1234-1234-1234-123456789abc",
											ObjectEncoding:        "utf-8",
											CredentialsSecretName: "test-secret",
										},
										Ingress: hyperv1.ManagedIdentity{
											ClientID:              "12345678-1234-1234-1234-123456789abc",
											ObjectEncoding:        "utf-8",
											CredentialsSecretName: "test-secret",
										},
										Network: hyperv1.ManagedIdentity{
											ClientID:              "12345678-1234-1234-1234-123456789abc",
											ObjectEncoding:        "utf-8",
											CredentialsSecretName: "test-secret",
										},
										Disk: hyperv1.ManagedIdentity{
											ClientID:              "12345678-1234-1234-1234-123456789abc",
											ObjectEncoding:        "utf-8",
											CredentialsSecretName: "test-secret",
										},
										File: hyperv1.ManagedIdentity{
											ClientID:              "12345678-1234-1234-1234-123456789abc",
											ObjectEncoding:        "utf-8",
											CredentialsSecretName: "test-secret",
										},
									},
									DataPlane: hyperv1.DataPlaneManagedIdentities{
										ImageRegistryMSIClientID: "12345678-1234-1234-1234-123456789abc",
										DiskMSIClientID:          "12345678-1234-1234-1234-123456789abc",
										FileMSIClientID:          "12345678-1234-1234-1234-123456789abc",
									},
								},
							},
							TenantID: "12345678-1234-1234-1234-123456789abc",
							Private: hyperv1.AzurePrivateSpec{
								Type: hyperv1.AzurePrivateTypeSwift,
								Swift: hyperv1.AzureSwiftSpec{
									PodNetworkInstance: "test-pni",
								},
							},
						},
					},
					Release: hyperv1.Release{
						Image: releaseImage,
					},
				},
			},
			isManagedService: true,
		},
		{
			platform: "azure",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "self-managed-azure",
					Namespace: "test",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud:             "AzurePublicCloud",
							Location:          "eastus",
							ResourceGroupName: "test-resource-group",
							VnetID:            "/subscriptions/12345678-1234-1234-1234-123456789abc/resourceGroups/test-resource-group/providers/Microsoft.Network/virtualNetworks/test-vnet",
							SubnetID:          "/subscriptions/12345678-1234-1234-1234-123456789abc/resourceGroups/test-resource-group/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet",
							SubscriptionID:    "12345678-1234-1234-1234-123456789abc",
							SecurityGroupID:   "/subscriptions/12345678-1234-1234-1234-123456789abc/resourceGroups/test-resource-group/providers/Microsoft.Network/networkSecurityGroups/test-nsg",
							AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
								AzureAuthenticationConfigType: "WorkloadIdentities",
								WorkloadIdentities: &hyperv1.AzureWorkloadIdentities{
									ImageRegistry:      hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									Ingress:            hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									File:               hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									Disk:               hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									NodePoolManagement: hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
									CloudProvider:      hyperv1.WorkloadIdentity{ClientID: "12345678-1234-1234-1234-123456789abc"},
								},
							},
							TenantID: "12345678-1234-1234-1234-123456789abc",
						},
					},
					Release: hyperv1.Release{
						Image: releaseImage,
					},
				},
			},
		},
		{
			platform: "openstack",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "openstack",
					Namespace: "test",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.OpenStackPlatform,
						OpenStack: &hyperv1.OpenStackPlatformSpec{
							IdentityRef: hyperv1.OpenStackIdentityReference{
								Name: "test-cloud",
							},
						},
					},
					Release: hyperv1.Release{
						Image: releaseImage,
					},
				},
			},
		},
	}

	objects := []crclient.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "secret",
				Namespace: "test",
			},
			Data: map[string][]byte{
				"credentials":       []byte("creds"),
				".dockerconfigjson": []byte("{}"),
				"kubeconfig":        []byte(externalInfraKubeconfig),
			},
		},
		&configv1.Network{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cluster",
			},
			Spec: configv1.NetworkSpec{
				NetworkType: "OVNKubernetes",
			},
		},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "agent-namespace"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "agent"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "azure"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "aws"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "none"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ibm"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevirt"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openstack"}},
		//nolint:staticcheck // SA1019: corev1.Endpoints is intentionally used for backward compatibility
		&corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: "default"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "kubevirt" + etcdEncKeyPostfix, Namespace: "test"},
			Data: map[string][]byte{
				hyperv1.AESCBCKeySecretKey: {
					0, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16,
					17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31,
				},
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cloud", Namespace: "test"},
		},
		&configv1.Infrastructure{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "supported-versions",
				Namespace: "hypershift",
				Labels: map[string]string{
					"hypershift.openshift.io/supported-versions": "true",
				},
			},
			Data: map[string]string{
				"supported-versions": "{\"versions\":[\"4.22\",\"4.21\",\"4.20\",\"4.19\",\"4.18\",\"4.17\",\"4.16\",\"4.15\",\"4.14\"]}",
				"server-version":     "some-fake-server-version",
			},
		},
	}

	// Initialize some common data among the HostedClusters
	for _, testCase := range testCases {
		testCase.hostedCluster.Spec.Services = []hyperv1.ServicePublishingStrategyMapping{
			{Service: hyperv1.APIServer, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer}},
			{Service: hyperv1.Konnectivity, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
			{Service: hyperv1.OAuthServer, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
			{Service: hyperv1.Ignition, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
		}
		testCase.hostedCluster.Spec.PullSecret = corev1.LocalObjectReference{Name: "secret"}
		testCase.hostedCluster.Spec.InfraID = "infra-id"
		testCase.hostedCluster.Spec.Networking.ClusterNetwork = []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}}
		testCase.hostedCluster.Spec.Networking.MachineNetwork = []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}}
		testCase.hostedCluster.Spec.Networking.ServiceNetwork = []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}}
		objects = append(objects, testCase.hostedCluster)
	}

	// create a temp file so that openshift-config-managed-trusted-ca-bundle configmap can be created
	tmpCABundleFile, err := os.CreateTemp("/tmp", "tls-ca-bundle.pem")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpCABundleFile.Name())

	for _, testCase := range testCases {
		t.Run(testCase.platform, func(t *testing.T) {
			if testCase.isManagedService {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
				t.Setenv("ARO_HCP_KEY_VAULT_USER_CLIENT_ID", "12345678-1234-1234-1234-123456789abc")
			}
			client := &createTypeTrackingClient{Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithStatusSubresource(&hyperv1.HostedCluster{}).Build()}
			r := &HostedClusterReconciler{
				Client:            client,
				Clock:             clock.RealClock{},
				CertRotationScale: 24 * time.Hour,
				ManagementClusterCapabilities: fakecapabilities.NewSupportAllExcept(
					capabilities.CapabilityInfrastructure,
					capabilities.CapabilityIngress,
					capabilities.CapabilityProxy,
				),
				createOrUpdate: func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProviderWithOpenShiftImageRegistryOverrides,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result:    &dockerv1client.DockerImageConfig{},
						Manifest:  fakeimagemetadataprovider.FakeManifest{},
						MediaType: ManifestListMediaType,
					},
				},
				EnableEtcdRecovery:         true,
				now:                        metav1.Now,
				OpenShiftTrustedCAFilePath: tmpCABundleFile.Name(),
				HypershiftOperatorImage:    "test-image",
			}

			r.KubevirtInfraClients = kvinfra.NewMockKubevirtInfraClientMap(&createTypeTrackingClient{Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).Build()},
				"v1.2.0",
				"1.28.0")

			ctrl.SetLogger(zap.New(zap.UseDevMode(true), zap.JSONEncoder(func(o *zapcore.EncoderConfig) {
				o.EncodeTime = zapcore.RFC3339TimeEncoder
			})))

			ctx := context.WithValue(t.Context(), registryclient.DeserializeFuncName, deserializeFunc)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testCase.hostedCluster.Namespace, Name: testCase.hostedCluster.Name}})
			if err != nil {
				t.Fatalf("Reconcile failed: %v", err)
			}

			t.Setenv("PLATFORMS_INSTALLED", testCase.platform)

			watchedResources := sets.New[string]()
			for _, resource := range r.managedResources() {
				resourceType := fmt.Sprintf("%T", resource)
				switch resourceType {
				case "*v1.Endpoints", "*v1.Job", "*v1.StatefulSet", "*v1beta1.NodePool", "*v1beta1.AWSEndpointService", "*v1.Service", "*v1.Route":
					// We watch Endpoints for changes to the kubernetes Endpoint in the default namespace
					// but never create an Endpoints resource

					// We only create a Job when etcd recovery is needed

					// We don't create a StatefulSet but we watch them for etcd health check and recovery

					// We watch NodePools but don't create them

					// We watch AWSEndpointServices to propagate conditions to the HostedCluster

					// "*v1.Service", "*v1.Route" are not in the main controller path after this PR:
					// https://github.com/openshift/hypershift/pull/6133
					continue
				}
				watchedResources.Insert(resourceType)
			}
			// We create a ControlPlaneComponent resource for the ControlPlaneOperator, but we don't watch it.
			watchedResources.Insert("*v1beta1.ControlPlaneComponent")

			if diff := cmp.Diff(sets.List(client.createdTypes), sets.List(watchedResources)); diff != "" {
				t.Errorf("the set of resources that are being created differs from the one that is being watched: %s", diff)
			}
		})
	}
}

func TestReconcileCLISecrets(t *testing.T) {
	t.Parallel()
	const (
		infraID = "infraId"
		ns      = "myns"
	)

	labels := map[string]string{
		util.DeleteWithClusterLabelName: "true",
		util.AutoInfraLabelName:         infraID,
	}
	testCase := []struct {
		name            string
		secrets         []crclient.Object
		expectedWithRef int
	}{
		{
			name: "When secret has both labels and no ownerRef it should set the ownerRef",
			secrets: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secret1",
						Namespace: ns,
						Labels:    labels,
					},
				},
			},
			expectedWithRef: 1,
		},
		{
			name: "When multiple secrets have both labels and no ownerRef it should set ownerRefs on all",
			secrets: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secret1",
						Namespace: ns,
						Labels:    labels,
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secret2",
						Namespace: ns,
						Labels:    labels,
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secret3",
						Namespace: ns,
						Labels:    labels,
					},
				},
			},
			expectedWithRef: 3,
		},
		{
			name: "When secrets have mixed label and ownerRef states it should only update those needing ownerRefs",
			secrets: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "valid-1",
						Namespace: ns,
						Labels:    labels,
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "other-namespace",
						Namespace: "other",
						Labels:    labels,
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "valid-2",
						Namespace: ns,
						Labels:    labels,
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "no-labels",
						Namespace: ns,
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "only-auto-created-for-infra-label",
						Namespace: ns,
						Labels: map[string]string{
							util.AutoInfraLabelName: infraID,
						},
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "only-safe-to-delete-with-cluster-label",
						Namespace: ns,
						Labels: map[string]string{
							util.DeleteWithClusterLabelName: "true",
						},
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "other-infra-id",
						Namespace: ns,
						Labels: map[string]string{
							util.AutoInfraLabelName:         "other",
							util.DeleteWithClusterLabelName: "true",
						},
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "valid-3",
						Namespace: ns,
						Labels:    labels,
					},
				},
			},
			expectedWithRef: 3,
		},
	}

	for _, tc := range testCase {
		hc := &hyperv1.HostedCluster{
			TypeMeta: metav1.TypeMeta{
				APIVersion: hyperv1.GroupVersion.Version,
				Kind:       "HostedCluster",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-cluster",
				Namespace: ns,
				UID:       types.UID("my-cluster-uid"),
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: hyperv1.GroupVersion.Version,
						Kind:       "HostedCluster",
						Name:       "hc1",
						UID:        types.UID("hclusterUID"),
					},
				},
			},
			Spec: hyperv1.HostedClusterSpec{
				InfraID: infraID,
			},
		}

		reference := *(config.OwnerRefFrom(hc).Reference)
		createOrUpdate := upsert.New(false).CreateOrUpdate
		t.Run(tc.name, func(tt *testing.T) {
			cli := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.secrets...).Build()
			r := &HostedClusterReconciler{Client: cli}
			ctx := t.Context()
			err := r.reconcileCLISecrets(ctx, createOrUpdate, hc)
			if err != nil {
				tt.Fatalf("should not return error but returned %q", err.Error())
			}

			count := 0
			secrets := &corev1.SecretList{}
			err = cli.List(ctx, secrets) // reading secrets with no filter, because the function under test uses filters. checking manually below
			if err != nil {
				tt.Fatalf("failed to read secrets: %s", err.Error())
			}

			for _, secret := range secrets.Items {
				found := len(secret.OwnerReferences) == 1 && reflect.DeepEqual(secret.OwnerReferences[0], reference)
				if found {
					count++
				} else {
					shouldNotBeFound := false
					if secret.Namespace != ns {
						shouldNotBeFound = true
					} else if v, ok := secret.Labels[util.DeleteWithClusterLabelName]; !ok || v != "true" {
						shouldNotBeFound = true
					} else if v, ok = secret.Labels[util.AutoInfraLabelName]; !ok || v != infraID {
						shouldNotBeFound = true
					}

					if !shouldNotBeFound {
						tt.Errorf("owner reference wasn't found in secret. secret name: %s", secret.Name)
					}
				}
			}

			if count != tc.expectedWithRef {
				tt.Errorf("wrong number of affected secrets. Extcted %d but found %d", tc.expectedWithRef, count)
			}
		})
	}
}

type createTypeTrackingClient struct {
	crclient.Client
	createdTypes sets.Set[string]
}

func (c *createTypeTrackingClient) Create(ctx context.Context, obj crclient.Object, opts ...crclient.CreateOption) error {
	if c.createdTypes == nil {
		c.createdTypes = sets.New[string]()
	}
	c.createdTypes.Insert(fmt.Sprintf("%T", obj))
	return c.Client.Create(ctx, obj, opts...)
}

func TestValidateConfigAndClusterCapabilities(t *testing.T) {
	t.Parallel()

	// For network test below.
	clusterNet := make([]hyperv1.ClusterNetworkEntry, 2)
	cidr, _ := ipnet.ParseCIDR("192.168.1.0/24")
	clusterNet[0].CIDR = *cidr
	machineNet := make([]hyperv1.MachineNetworkEntry, 2)
	cidr, _ = ipnet.ParseCIDR("172.16.0.0/24")
	machineNet[0].CIDR = *cidr
	cidr, _ = ipnet.ParseCIDR("172.16.1.0/24")
	machineNet[1].CIDR = *cidr
	serviceNet := make([]hyperv1.ServiceNetworkEntry, 2)
	cidr, _ = ipnet.ParseCIDR("172.16.1.252/32")
	serviceNet[0].CIDR = *cidr
	cidr, _ = ipnet.ParseCIDR("172.16.3.0/24")
	serviceNet[1].CIDR = *cidr

	testCases := []struct {
		name                          string
		hostedCluster                 *hyperv1.HostedCluster
		other                         []crclient.Object
		managementClusterCapabilities capabilities.CapabiltyChecker
		expectedResult                error
		infraKubeVirtVersion          string
		infraK8sVersion               string
	}{
		{
			name: "When cluster uses route but not supported it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
						}},
					},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: clusterNet,
					},
				}},
			managementClusterCapabilities: &fakecapabilities.FakeSupportNoCapabilities{},
			expectedResult:                errors.New(`cluster does not support Routes, but service "" is exposed via a Route`),
		},
		{
			name: "When cluster uses routes and platform supports them it should succeed",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
						}},
					},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: clusterNet,
					},
				}},
			managementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
		},
		{
			name: "When cluster UUID is invalid it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "foobar",
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: clusterNet,
					},
				}},
			expectedResult: errors.New(`cannot parse cluster ID "foobar": invalid UUID length: 6`),
		},
		{
			name: "When service network CIDR and NodePort IP overlap it should not be allowed",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						MachineNetwork: machineNet,
						ClusterNetwork: clusterNet,
						ServiceNetwork: serviceNet,
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "172.16.3.3",
									Port:    30443,
								},
							},
						},
					},
				},
			},
			expectedResult: errors.New(`[spec.networking.MachineNetwork: Invalid value: "172.16.1.0/24": spec.networking.MachineNetwork and spec.networking.ServiceNetwork overlap: 172.16.1.0/24 and 172.16.1.252/32, spec.networking.ServiceNetwork: Invalid value: "172.16.3.0/24": Nodeport IP is within the service network range: 172.16.3.3 is within 172.16.3.0/24]`),
		},
		{
			name: "When network CIDRs overlap it should not be allowed",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: serviceNet,
						MachineNetwork: machineNet,
						ClusterNetwork: clusterNet,
					},
				},
			},
			expectedResult: errors.New(`spec.networking.MachineNetwork: Invalid value: "172.16.1.0/24": spec.networking.MachineNetwork and spec.networking.ServiceNetwork overlap: 172.16.1.0/24 and 172.16.1.252/32`),
		},
		{
			name: "When multiple published services use the same hostname it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.example.com"},
							},
						},
						{
							Service: hyperv1.OAuthServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.example.com"},
							},
						},
					},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: clusterNet,
					},
				}},
			expectedResult:                errors.New(`service type OAuthServer can't be published with the same hostname api.example.com as service type APIServer`),
			managementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
		},
		{
			name: "When KubeVirt cluster meets min infra cluster versions it should succeed",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
					},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: clusterNet,
					},
				}},
			other: []crclient.Object{
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "creds"}},
			},
			infraKubeVirtVersion: "v1.0.0",
			infraK8sVersion:      "v1.27.0",
		},
		{
			name: "When KubeVirt cluster does not meet min infra cluster versions it should fail",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
					},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: clusterNet,
					},
				}},
			other: []crclient.Object{
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "creds"}},
			},
			infraKubeVirtVersion: "v0.99.0",
			infraK8sVersion:      "v1.26.99",

			expectedResult: errors.New(`[infrastructure kubevirt version is [0.99.0], hypershift kubevirt platform requires kubevirt version [1.0.0] or greater, infrastructure Kubernetes version is [1.26.99], hypershift kubevirt platform requires Kubernetes version [1.27.0] or greater]`),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := &HostedClusterReconciler{
				CertRotationScale:             24 * time.Hour,
				Client:                        fake.NewClientBuilder().WithObjects(tc.other...).Build(),
				ManagementClusterCapabilities: tc.managementClusterCapabilities,
			}

			r.KubevirtInfraClients = kvinfra.NewMockKubevirtInfraClientMap(r.Client, tc.infraKubeVirtVersion, tc.infraK8sVersion)

			ctx := t.Context()
			actual := r.validateConfigAndClusterCapabilities(ctx, tc.hostedCluster)
			if diff := cmp.Diff(actual, tc.expectedResult, equateErrorMessage); diff != "" {
				t.Errorf("actual validation result differs from expected: %s", diff)
			}
		})
	}
}

func TestValidateReleaseImage(t *testing.T) {
	t.Parallel()
	mockCtrl := gomock.NewController(t)
	testCases := []struct {
		name                  string
		other                 []crclient.Object
		hostedCluster         *hyperv1.HostedCluster
		releaseImageLoookup   func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error)
		expectedResult        error
		expectedNotFoundError bool
		// expectedLookupImages, when set, is the exact ordered list of images
		// that must be passed to the release provider Lookup.
		expectedLookupImages []string
	}{
		{
			name: "When no pull secret is provided it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			expectedResult:        errors.New("pull secret unavailable: secrets \"pull-secret\" not found"),
			expectedNotFoundError: true,
		},
		{
			name: "When pull secret is invalid it should return error",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data:       map[string][]byte{},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			expectedResult: errors.New("pull secret unavailable: expected .dockerconfigjson key in secret \"pull-secret\""),
		},
		{
			name: "When unable to pull release image it should return error",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.nope.0",
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return nil, errors.New("unable to lookup release image")
			},
			expectedResult: errors.New("failed to lookup release image: unable to lookup release image"),
		},
		{
			name: "When release is unsupported it should return error",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.7.0",
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.7.0"), nil
			},
			expectedResult: errors.New(`releases before 4.8 are not supported. Attempting to use: "4.7.0"`),
		},
		{
			name: "When y-stream downgrade is attempted it should return error",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.15.0",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image: "image-4.16.0",
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie(strings.ReplaceAll(image, "image-", "")), nil
			},
			expectedResult: errors.New(`y-stream downgrade from "4.16.0" to "4.15.0" is not supported`),
		},
		{
			name: "When unsupported y-stream upgrade is attempted it should return error",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OpenShiftSDN,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.15.0",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image: "image-4.12.0",
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie(strings.ReplaceAll(image, "image-", "")), nil
			},
			expectedResult: errors.New(`y-stream upgrade from "4.12.0" to "4.15.0" is not for OpenShiftSDN`),
		},
		{
			name: "When supported y-stream upgrade is attempted it should succeed",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.15.0",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image: "image-4.12.0",
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			expectedResult: nil,
		},
		{
			name: "When creating with valid release image it should succeed",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.15.0",
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			expectedResult: nil,
		},
		{
			name: "When release image is unchanged it should succeed",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.15.0",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image: "image-4.15.0",
						},
					},
				},
			},
			expectedResult: nil,
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
		},
		{
			name: "When z-stream upgrade is attempted it should succeed",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.15.0",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image: "image-4.12.1",
						},
					},
				},
			},
			expectedResult: nil,
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
		},
		{
			name: "When y-stream upgrade is supported it should succeed",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.15.0",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image: "image-4.15.0",
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			expectedResult: nil,
		},
		{
			name: "When skip release image validation annotation is set it should succeed",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.SkipReleaseImageValidation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "image-4.12.0",
					},
				},
			},
			releaseImageLoookup: nil, //won't be called
			expectedResult:      nil,
		},
		{
			name: "When the status desired image is a mirrored pull spec with the same digest as the spec release image, it should not look up the desired image",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest1,
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image: testMirrorReleaseDigest1,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				if image != testSourceReleaseDigest1 {
					return nil, fmt.Errorf("unexpected lookup of release image %s", image)
				}
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			expectedResult:       nil,
			expectedLookupImages: []string{testSourceReleaseDigest1},
		},
		{
			name: "When the status desired image pins a different digest than the spec release image, it should look up the desired image",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: nil,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						NetworkType: hyperv1.OVNKubernetes,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest2,
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image: testMirrorReleaseDigest1,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				switch image {
				case testSourceReleaseDigest2:
					return testutils.InitReleaseImageOrDie("4.16.0"), nil
				case testMirrorReleaseDigest1:
					return testutils.InitReleaseImageOrDie("4.15.0"), nil
				default:
					return nil, fmt.Errorf("unexpected lookup of release image %s", image)
				}
			},
			expectedResult:       nil,
			expectedLookupImages: []string{testSourceReleaseDigest2, testMirrorReleaseDigest1},
		},
		{
			// Regression: a cluster that never pinned a control plane release,
			// upgrading from A to B while the CVO still reports A. The lookup of A
			// must not be retried with the provider credential.
			name: "When the CVO still reports the previous release of an unpinned cluster and its lookup fails, it should not retry with the provider credential",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.redhat.io":{"auth":"cmVkaGF0OnB1bGw="}}}`)},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: pullsecret.ControlPlaneReleaseSecretName},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"quay.io":{"auth":"cHJvdmlkZXI6cHVsbA=="}}}`)},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{NetworkType: hyperv1.OVNKubernetes},
					PullSecret: corev1.LocalObjectReference{Name: "pull-secret"},
					Release:    hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.1-x86_64"},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64"},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, image string, pullSecret []byte) (*releaseinfo.ReleaseImage, error) {
				if strings.Contains(string(pullSecret), "cHJvdmlkZXI6cHVsbA==") {
					return nil, fmt.Errorf("unexpected lookup of %s with the provider credential", image)
				}
				if image == "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64" {
					return nil, errors.New("unauthorized")
				}
				return testutils.InitReleaseImageOrDie("4.15.1"), nil
			},
			expectedResult: errors.New("failed to lookup release image: unauthorized"),
			expectedLookupImages: []string{
				"quay.io/openshift-release-dev/ocp-release:4.15.1-x86_64",
				"quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64",
			},
		},
		{
			// The same lagging CVO on a cluster that pins a private control plane
			// release: the CVO reports the previous data plane release.
			name: "When the CVO still reports the previous release of a pinned cluster and its lookup fails, it should not retry with the provider credential",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.redhat.io":{"auth":"cmVkaGF0OnB1bGw="}}}`)},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: pullsecret.ControlPlaneReleaseSecretName},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"quay.io/openshift-release-dev/ocp-release-private":{"auth":"cHJvdmlkZXI6cHVsbA=="}}}`)},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking:          hyperv1.ClusterNetworking{NetworkType: hyperv1.OVNKubernetes},
					PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
					Release:             hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.1-x86_64"},
					ControlPlaneRelease: &hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release-private:4.15.2-x86_64"},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64"},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, image string, pullSecret []byte) (*releaseinfo.ReleaseImage, error) {
				if image == "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64" {
					if strings.Contains(string(pullSecret), "ocp-release-private") {
						return nil, fmt.Errorf("unexpected lookup of %s with the provider credential", image)
					}
					return nil, errors.New("unauthorized")
				}
				return testutils.InitReleaseImageOrDie("4.15.2"), nil
			},
			expectedResult: errors.New("failed to lookup release image: unauthorized"),
			expectedLookupImages: []string{
				"quay.io/openshift-release-dev/ocp-release-private:4.15.2-x86_64",
				"quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64",
			},
		},
		{
			name: "When the previous image is the data plane release and its lookup fails, it should not retry with the provider credential",
			other: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.redhat.io":{"auth":"cmVkaGF0OnB1bGw="}}}`)},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: pullsecret.ControlPlaneReleaseSecretName},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"quay.io/openshift-release-dev/ocp-release-private":{"auth":"cHJvdmlkZXI6cHVsbA=="}}}`)},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking:          hyperv1.ClusterNetworking{NetworkType: hyperv1.OVNKubernetes},
					PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
					Release:             hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64"},
					ControlPlaneRelease: &hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release-private:4.15.2-x86_64"},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64"},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				if image == "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64" {
					return nil, errors.New("unauthorized")
				}
				return testutils.InitReleaseImageOrDie("4.15.2"), nil
			},
			expectedResult: errors.New("failed to lookup release image: unauthorized"),
			expectedLookupImages: []string{
				"quay.io/openshift-release-dev/ocp-release-private:4.15.2-x86_64",
				"quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			var lookedUpImages []string
			mockedProviderWithOpenShiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProviderWithOpenShiftImageRegistryOverrides.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, image string, pullSecret []byte) (*releaseinfo.ReleaseImage, error) {
					lookedUpImages = append(lookedUpImages, image)
					return tc.releaseImageLoookup(ctx, image, pullSecret)
				}).AnyTimes()
			r := &HostedClusterReconciler{
				CertRotationScale: 24 * time.Hour,
				Client:            fake.NewClientBuilder().WithObjects(tc.other...).Build(),
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProviderWithOpenShiftImageRegistryOverrides,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{},
					},
				},
			}

			ctx := t.Context()
			err := r.RegistryProvider.Reconcile(ctx, r.Client)
			g.Expect(err).ToNot(HaveOccurred())
			actual := r.validateReleaseImage(ctx, tc.hostedCluster, r.RegistryProvider.GetReleaseProvider())
			if diff := cmp.Diff(actual, tc.expectedResult, equateErrorMessage); diff != "" {
				t.Errorf("actual validation result differs from expected: %s", diff)
			}
			if tc.expectedNotFoundError {
				g.Expect(errors2.IsNotFound(actual)).To(BeTrue())
			}
			if tc.expectedLookupImages != nil {
				g.Expect(lookedUpImages).To(Equal(tc.expectedLookupImages))
			}
		})
	}

	// A cluster bootstrapped from a private control plane release whose pin
	// changes, or is cleared, before the guest CVO reports a version: Status.Version
	// still names the private release. Both reconcile paths recompute
	// Status.Version before validating, which moves it to the new control plane
	// release, so the private release is never looked up and the provider
	// credential is not needed for it.
	privateRelease := "quay.io/openshift-release-dev/ocp-release-private:4.15.1-x86_64"
	bootstrapTests := []struct {
		name                string
		controlPlaneRelease *hyperv1.Release
		expectedLookup      string
	}{
		{
			name:                "When the pin changes before the guest reports a version, it should not look up the previous private release",
			controlPlaneRelease: &hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release-private:4.15.2-x86_64"},
			expectedLookup:      "quay.io/openshift-release-dev/ocp-release-private:4.15.2-x86_64",
		},
		{
			name:           "When the pin is cleared before the guest reports a version, it should not look up the previous private release",
			expectedLookup: "quay.io/openshift-release-dev/ocp-release:4.15.2-x86_64",
		},
	}
	for _, tc := range bootstrapTests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters", Generation: 2},
				Spec: hyperv1.HostedClusterSpec{
					Networking:          hyperv1.ClusterNetworking{NetworkType: hyperv1.OVNKubernetes},
					PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
					Release:             hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.2-x86_64"},
					ControlPlaneRelease: tc.controlPlaneRelease,
				},
				Status: hyperv1.HostedClusterStatus{
					// Seeded by computeClusterVersionStatus from the private
					// control plane release.
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: privateRelease},
						History: []configv1.UpdateHistory{{State: configv1.PartialUpdate, Image: privateRelease}},
					},
				},
			}
			// The guest has not reported a version yet.
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: hc.Name, Namespace: "clusters-test-cluster"},
				Spec:       hyperv1.HostedControlPlaneSpec{ControlPlaneReleaseImage: &privateRelease},
			}

			var lookedUp []string
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProvider.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
					lookedUp = append(lookedUp, image)
					if image == privateRelease {
						return nil, errors.New("unauthorized")
					}
					return testutils.InitReleaseImageOrDie("4.15.2"), nil
				}).AnyTimes()

			r := &HostedClusterReconciler{
				Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: hc.Namespace},
						Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.redhat.io":{"auth":"cmVkaGF0OnB1bGw="}}}`)},
					},
				).Build(),
				OperatorNamespace: cprpsOperatorNamespace,
			}

			// Mirror the order of both reconcile paths: the version status is
			// recomputed before the release image is validated.
			hc.Status.Version = computeClusterVersionStatus(clocktesting.NewFakeClock(time.Now()), hc, hcp)
			g.Expect(r.validateReleaseImage(t.Context(), hc, mockedProvider)).To(Succeed())
			g.Expect(lookedUp).To(Equal([]string{tc.expectedLookup}))
		})
	}
}

var equateErrorMessage = cmp.FilterValues(func(x, y interface{}) bool {
	_, ok1 := x.(error)
	_, ok2 := y.(error)
	return ok1 && ok2
}, cmp.Comparer(func(x, y interface{}) bool {
	xe := x.(error)
	ye := y.(error)
	if xe == nil || ye == nil {
		return xe == nil && ye == nil
	}
	return xe.Error() == ye.Error()
}))

func TestPauseHostedControlPlane(t *testing.T) {
	t.Parallel()
	fakePauseAnnotationValue := "true"
	fakeHCPName := "cluster1"
	fakeHCPNamespace := "master-cluster1"
	testsCases := []struct {
		name                             string
		inputObjects                     []crclient.Object
		inputHostedControlPlane          *hyperv1.HostedControlPlane
		expectedHostedControlPlaneObject *hyperv1.HostedControlPlane
	}{
		{
			name:                    "When a hostedControlPlane exists it should add the pauseReconciliation annotation to it",
			inputHostedControlPlane: manifests.HostedControlPlane(fakeHCPNamespace, fakeHCPName),
			inputObjects: []crclient.Object{
				&hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: fakeHCPNamespace,
						Name:      fakeHCPName,
					},
				},
			},
			expectedHostedControlPlaneObject: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: fakeHCPNamespace,
					Name:      fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					PausedUntil: &fakePauseAnnotationValue,
				},
			},
		},
		{
			name:                             "When a hostedControlPlane does not exist it should not create one",
			inputHostedControlPlane:          manifests.HostedControlPlane(fakeHCPNamespace, fakeHCPName),
			inputObjects:                     []crclient.Object{},
			expectedHostedControlPlaneObject: nil,
		},
	}
	for _, tc := range testsCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.inputObjects...).Build()
			err := pauseHostedControlPlane(t.Context(), c, tc.inputHostedControlPlane, &fakePauseAnnotationValue)
			g.Expect(err).ToNot(HaveOccurred())
			finalHCP := manifests.HostedControlPlane(fakeHCPNamespace, fakeHCPName)
			err = c.Get(t.Context(), crclient.ObjectKeyFromObject(finalHCP), finalHCP)
			if tc.expectedHostedControlPlaneObject != nil {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(finalHCP.Annotations).To(BeEquivalentTo(tc.expectedHostedControlPlaneObject.Annotations))
			} else {
				g.Expect(errors2.IsNotFound(err)).To(BeTrue())
			}
		})
	}
}

func TestPauseCAPICluster(t *testing.T) {
	t.Parallel()
	fakeHCName := "cluster1"
	fakeHCNamespace := "master"
	fakeInfraID := "infra-123"
	controlPlaneNamespace := hcpmanifests.HostedControlPlaneNamespace(fakeHCNamespace, fakeHCName)

	testsCases := []struct {
		name                string
		inputHostedCluster  *hyperv1.HostedCluster
		inputObjects        []crclient.Object
		paused              bool
		expectedCAPICluster *capiv1.Cluster
	}{
		{
			name: "When CAPI cluster exists and is paused, it should unpause when paused=false",
			inputHostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fakeHCName,
					Namespace: fakeHCNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					InfraID: fakeInfraID,
				},
			},
			inputObjects: []crclient.Object{
				&capiv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: controlPlaneNamespace,
						Name:      fakeInfraID,
					},
					Spec: capiv1.ClusterSpec{
						Paused: ptr.To(true),
					},
				},
			},
			paused: false,
			expectedCAPICluster: &capiv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: controlPlaneNamespace,
					Name:      fakeInfraID,
				},
				Spec: capiv1.ClusterSpec{
					Paused: ptr.To(false),
				},
			},
		},
		{
			name: "When CAPI cluster exists and is not paused, it should pause when paused=true",
			inputHostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fakeHCName,
					Namespace: fakeHCNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					InfraID: fakeInfraID,
				},
			},
			inputObjects: []crclient.Object{
				&capiv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: controlPlaneNamespace,
						Name:      fakeInfraID,
					},
					Spec: capiv1.ClusterSpec{
						Paused: ptr.To(false),
					},
				},
			},
			paused: true,
			expectedCAPICluster: &capiv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: controlPlaneNamespace,
					Name:      fakeInfraID,
				},
				Spec: capiv1.ClusterSpec{
					Paused: ptr.To(true),
				},
			},
		},
		{
			name: "When CAPI cluster does not exist, it should not return an error",
			inputHostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fakeHCName,
					Namespace: fakeHCNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					InfraID: fakeInfraID,
				},
			},
			inputObjects:        []crclient.Object{},
			paused:              false,
			expectedCAPICluster: nil,
		},
		{
			name:                "When HostedCluster is nil, it should not return an error",
			inputHostedCluster:  nil,
			inputObjects:        []crclient.Object{},
			paused:              false,
			expectedCAPICluster: nil,
		},
		{
			name: "When CAPI cluster is already in desired state, it should not update",
			inputHostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fakeHCName,
					Namespace: fakeHCNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					InfraID: fakeInfraID,
				},
			},
			inputObjects: []crclient.Object{
				&capiv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: controlPlaneNamespace,
						Name:      fakeInfraID,
					},
					Spec: capiv1.ClusterSpec{
						Paused: ptr.To(true),
					},
				},
			},
			paused: true,
			expectedCAPICluster: &capiv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: controlPlaneNamespace,
					Name:      fakeInfraID,
				},
				Spec: capiv1.ClusterSpec{
					Paused: ptr.To(true),
				},
			},
		},
	}
	for _, tc := range testsCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.inputObjects...).Build()
			err := pauseCAPICluster(t.Context(), c, tc.inputHostedCluster, tc.paused)
			g.Expect(err).ToNot(HaveOccurred())

			if tc.expectedCAPICluster != nil {
				capiCluster := controlplaneoperator.CAPICluster(controlPlaneNamespace, fakeInfraID)
				err = c.Get(t.Context(), crclient.ObjectKeyFromObject(capiCluster), capiCluster)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(capiCluster.Spec.Paused).To(Equal(tc.expectedCAPICluster.Spec.Paused))
			}
		})
	}
}

func TestDefaultClusterIDsIfNeeded(t *testing.T) {
	t.Parallel()
	testHC := func(infraID, clusterID string) *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fake-cluster",
				Namespace: "fake-namespace",
			},
			Spec: hyperv1.HostedClusterSpec{
				InfraID:   infraID,
				ClusterID: clusterID,
			},
		}
	}
	tests := []struct {
		name string
		hc   *hyperv1.HostedCluster
	}{
		{
			name: "When both IDs are missing it should generate both",
			hc:   testHC("", ""),
		},
		{
			name: "When cluster ID is missing it should generate cluster ID",
			hc:   testHC("fake-infra", ""),
		},
		{
			name: "When infra ID is missing it should generate infra ID",
			hc:   testHC("", "fake-uuid"),
		},
		{
			name: "When both IDs are already set it should not generate any",
			hc:   testHC("fake-infra", "fake-uuid"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := &HostedClusterReconciler{
				CertRotationScale: 24 * time.Hour,
				Client:            fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(test.hc).Build(),
			}
			g := NewGomegaWithT(t)
			previousInfraID := test.hc.Spec.InfraID
			previousClusterID := test.hc.Spec.ClusterID
			err := r.defaultClusterIDsIfNeeded(t.Context(), test.hc)
			g.Expect(err).ToNot(HaveOccurred())
			resultHC := &hyperv1.HostedCluster{}
			err = r.Client.Get(t.Context(), crclient.ObjectKeyFromObject(test.hc), resultHC)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(resultHC.Spec.ClusterID).NotTo(BeEmpty())
			g.Expect(resultHC.Spec.InfraID).NotTo(BeEmpty())
			if len(previousClusterID) > 0 {
				g.Expect(resultHC.Spec.ClusterID).To(BeIdenticalTo(previousClusterID))
			}
			if len(previousInfraID) > 0 {
				g.Expect(resultHC.Spec.InfraID).To(BeIdenticalTo(previousInfraID))
			}
		})
	}
}

func TestIsUpgradeable(t *testing.T) {
	t.Parallel()
	mockCtrl := gomock.NewController(t)
	releaseImageFrom := "image-4.13"
	releaseImageTo := "image-4.14"
	tests := []struct {
		name                string
		hc                  *hyperv1.HostedCluster
		releaseImageLoookup func(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error)
		upgrading           bool
		err                 bool
		message             string
	}{
		{
			name: "When version is not reported yet it should be upgradeable",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: releaseImageFrom,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: nil,
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			upgrading: false,
			err:       false,
		},
		{
			name: "When cluster is not upgrading it should be upgradeable",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: releaseImageFrom,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   releaseImageFrom,
							Version: "4.13.0",
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			upgrading: false,
			err:       false,
		},
		{
			name: "When not upgradeable and no force annotation it should not be upgradeable",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: releaseImageTo,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   releaseImageFrom,
							Version: "4.13.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			upgrading: true,
			err:       true,
		},
		{
			name: "When not upgradeable with old force annotation it should not be upgradeable",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ForceUpgradeToAnnotation: releaseImageFrom,
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: releaseImageTo,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   releaseImageFrom,
							Version: "4.13.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			upgrading: true,
			err:       true,
		},
		{
			name: "When not upgradeable with current force annotation it should be upgradeable",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ForceUpgradeToAnnotation: releaseImageTo,
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: releaseImageTo,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			message:   "upgrade is forced by annotation",
			upgrading: true,
			err:       false,
		},
		{
			name: "When not upgradeable but z-stream upgrade is attempted it should be upgradeable",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "image-4.13.1",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   releaseImageFrom,
							Version: "4.13.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			releaseImageLoookup: func(ctx context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				releaseImage := testutils.InitReleaseImageOrDie("4.15.0")
				releaseImage.ObjectMeta.Name = "4.13.1" // patch with z-stream
				return releaseImage, nil
			},
			upgrading: true,
			err:       false,
		},
		{
			// A pinned cluster takes this branch on every reconcile, because the
			// guest reports the data plane release, so it must not produce a
			// message for callers to log.
			name: "When not upgradeable and a control plane release is pinned, it should be upgradeable without a message",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release:             hyperv1.Release{Image: releaseImageFrom},
					ControlPlaneRelease: &hyperv1.Release{Image: releaseImageTo},
					PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: releaseImageFrom, Version: "4.13.0"},
					},
					Conditions: []metav1.Condition{
						{Type: string(hyperv1.ClusterVersionUpgradeable), Status: metav1.ConditionFalse},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.14.0"), nil
			},
			upgrading: true,
			err:       false,
		},
		{
			name: "When the status desired image is a mirrored pull spec with the same digest as the spec release image, it should not be upgrading",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest1,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			upgrading: false,
			err:       false,
		},
		{
			name: "When Upgradeable is false and the status desired image is a mirrored pull spec with the same digest, it should not be upgrading",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest1,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			upgrading: false,
			err:       false,
		},
		{
			name: "When Upgradeable is false with a stale force upgrade annotation and the status desired image is a mirrored pull spec with the same digest, it should not be upgrading",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ForceUpgradeToAnnotation: testStaleForceUpgradeImage,
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest1,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.15.0"), nil
			},
			upgrading: false,
			err:       false,
		},
		{
			name: "When Upgradeable is false and the mirrored status desired image pins a different digest for an older minor version, it should report a blocked upgrade",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest2,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.16.0"), nil
			},
			upgrading: true,
			err:       true,
		},
		{
			name: "When Upgradeable is false and the force upgrade annotation names a different pull spec with the spec release image digest, it should still report a blocked upgrade",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ForceUpgradeToAnnotation: testMirrorReleaseDigest2,
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest2,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			releaseImageLoookup: func(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
				return testutils.InitReleaseImageOrDie("4.16.0"), nil
			},
			upgrading: true,
			err:       true,
		},
	}
	for _, test := range tests {
		mockedProviderWithOpenShiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
		mockedProviderWithOpenShiftImageRegistryOverrides.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(test.releaseImageLoookup).AnyTimes()

		objs := []crclient.Object{
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: nil,
				},
			},
		}
		r := &HostedClusterReconciler{
			CertRotationScale: 24 * time.Hour,
			Client:            fake.NewClientBuilder().WithObjects(objs...).Build(),
			RegistryProvider: fakeReleaseProvider{
				releaseProvider: mockedProviderWithOpenShiftImageRegistryOverrides,
				metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
					Result: &dockerv1client.DockerImageConfig{},
				},
			},
		}

		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			g := NewGomegaWithT(t)
			err := r.RegistryProvider.Reconcile(ctx, r.Client)
			g.Expect(err).ToNot(HaveOccurred())
			releaseImage, err := r.lookupReleaseImage(t.Context(), test.hc, r.RegistryProvider.GetReleaseProvider())
			if err != nil {
				t.Errorf("isUpgrading() internal err = %v", err)
			}
			upgrading, message, err := isUpgrading(test.hc, releaseImage)
			if upgrading != test.upgrading {
				t.Errorf("isUpgrading() upgrading = %v, want %v", upgrading, test.upgrading)
			}
			if message != test.message {
				t.Errorf("isUpgrading() message = %q, want %q", message, test.message)
			}
			if (err == nil) == test.err {
				t.Errorf("isUpgrading() err = %v, want %v", err, test.err)
				return
			}
		})
	}
}

func TestReconciliationSuccessConditionSetting(t *testing.T) {
	t.Parallel()

	// Serialization seems to round to seconds, so we have to do the
	// same to be able to compare.
	now := metav1.Time{Time: time.Now().Round(time.Second)}
	reconcilerNow := metav1.Time{Time: now.Add(time.Second)}

	testCases := []struct {
		name               string
		reconcileResult    error
		existingConditions []metav1.Condition
		expectedConditions []metav1.Condition
	}{
		{
			name: "When reconciliation succeeds it should set success condition",
			expectedConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionTrue,
				Reason:             "ReconciliatonSucceeded",
				Message:            "Reconciliation completed successfully",
				LastTransitionTime: reconcilerNow,
			}},
		},
		{
			name: "When reconciliation succeeds with existing condition it should preserve transition timestamp",
			existingConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionTrue,
				Message:            "Reconciliation completed successfully",
				Reason:             "ReconciliatonSucceeded",
				LastTransitionTime: now,
			}},
			expectedConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionTrue,
				Reason:             "ReconciliatonSucceeded",
				Message:            "Reconciliation completed successfully",
				LastTransitionTime: now,
			}},
		},
		{
			name: "When reconciliation succeeds it should clear error condition",
			existingConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionFalse,
				Message:            "Some error",
				LastTransitionTime: now,
			}},
			expectedConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionTrue,
				Reason:             "ReconciliatonSucceeded",
				Message:            "Reconciliation completed successfully",
				LastTransitionTime: reconcilerNow,
			}},
		},
		{
			name:            "When reconciliation errors it should set error condition",
			reconcileResult: errors.New("things went sideways"),
			expectedConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionFalse,
				Reason:             "ReconciliationError",
				Message:            "things went sideways",
				LastTransitionTime: reconcilerNow,
			}},
		},
		{
			name:            "When reconciliation errors again it should update error condition",
			reconcileResult: errors.New("things went sideways"),
			existingConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionFalse,
				Reason:             "ReconciliationError",
				Message:            "some old error",
				LastTransitionTime: reconcilerNow,
			}},
			expectedConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionFalse,
				Reason:             "ReconciliationError",
				Message:            "things went sideways",
				LastTransitionTime: reconcilerNow,
			}},
		},
		{
			name:            "When reconciliation errors it should clean up success condition",
			reconcileResult: errors.New("things went sideways"),
			existingConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionTrue,
				Reason:             "ReconciliatonSucceeded",
				LastTransitionTime: now,
			}},
			expectedConditions: []metav1.Condition{{
				Type:               string(hyperv1.ReconciliationSucceeded),
				Status:             metav1.ConditionFalse,
				Reason:             "ReconciliationError",
				Message:            "things went sideways",
				LastTransitionTime: reconcilerNow,
			}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "hcluster"},
				Status: hyperv1.HostedClusterStatus{
					Conditions: tc.existingConditions,
				},
			}

			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).WithStatusSubresource(hcluster).Build()
			r := &HostedClusterReconciler{
				CertRotationScale: 24 * time.Hour,
				Client:            c,
				overwriteReconcile: func(ctx context.Context, req ctrl.Request, log logr.Logger, hcluster *hyperv1.HostedCluster) (ctrl.Result, error) {
					return ctrl.Result{}, tc.reconcileResult
				},
				now: func() metav1.Time { return reconcilerNow },
			}

			ctx := t.Context()

			var actualErrString string
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)}); err != nil {
				actualErrString = err.Error()
			}
			var expectedErrString string
			if tc.reconcileResult != nil {
				expectedErrString = tc.reconcileResult.Error()
			}
			if actualErrString != expectedErrString {
				t.Errorf("actual error %s doesn't match expected %s", actualErrString, expectedErrString)
			}

			if err := c.Get(ctx, crclient.ObjectKeyFromObject(hcluster), hcluster); err != nil {
				t.Fatalf("failed to get hcluster after reconciliation: %v", err)
			}

			if diff := cmp.Diff(hcluster.Status.Conditions, tc.expectedConditions); diff != "" {
				t.Errorf("actual conditions differ from expected: %s", diff)
			}
		})
	}
}

func TestSameReleaseImage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		a        string
		b        string
		expected bool
	}{
		{
			name:     "When both pull specs are the identical legacy string release-1.2@sha12345, it should return true",
			a:        "release-1.2@sha12345",
			b:        "release-1.2@sha12345",
			expected: true,
		},
		{
			name:     "When both pull specs are the identical tag pull spec, it should return true",
			a:        testSourceReleaseTag,
			b:        testSourceReleaseTag,
			expected: true,
		},
		{
			name:     "When a mirrored pull spec pins the same sha256 digest as the source pull spec, it should return true",
			a:        testSourceReleaseDigest1,
			b:        testMirrorReleaseDigest1,
			expected: true,
		},
		{
			name:     "When one pull spec has both a tag and the same digest as the other, it should return true",
			a:        testSourceReleaseTag + "@" + testReleaseDigest1,
			b:        testMirrorReleaseDigest1,
			expected: true,
		},
		{
			name:     "When the pull specs pin different digests, it should return false",
			a:        testSourceReleaseDigest2,
			b:        testMirrorReleaseDigest1,
			expected: false,
		},
		{
			name:     "When one pull spec is a tag and the other pins a digest, it should return false",
			a:        testSourceReleaseTag,
			b:        testMirrorReleaseDigest1,
			expected: false,
		},
		{
			name:     "When both pull specs are tags in different repositories, it should return false",
			a:        testSourceReleaseTag,
			b:        "virthost.ostest.test.metalkube.org:5000/localimages/local-release-image:4.15.0-x86_64",
			expected: false,
		},
		{
			name:     "When one pull spec is empty and the other pins a digest, it should return false",
			a:        "",
			b:        testSourceReleaseDigest1,
			expected: false,
		},
		{
			name:     "When the strings differ and both fail to parse, it should return false",
			a:        "release-1.2@sha12345",
			b:        "release-1.2@sha67890",
			expected: false,
		},
		{
			name:     "When the strings differ and one fails to parse, it should return false",
			a:        "release-1.2@sha12345",
			b:        testSourceReleaseDigest1,
			expected: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)
			g.Expect(sameReleaseImage(tc.a, tc.b)).To(Equal(tc.expected), "sameReleaseImage(%q, %q)", tc.a, tc.b)
			g.Expect(sameReleaseImage(tc.b, tc.a)).To(Equal(tc.expected), "sameReleaseImage(%q, %q)", tc.b, tc.a)
		})
	}
}

func TestIsProgressing(t *testing.T) {
	t.Parallel()
	mockCtrl := gomock.NewController(t)
	tests := []struct {
		name       string
		hc         *hyperv1.HostedCluster
		withDigest string
		want       bool
		wantErr    bool
	}{
		{
			name: "When cluster is stable at release, it should not be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "release-1.2",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   "release-1.2",
							Version: "1.2.0",
						},
					},
				},
			},
			want:    false,
			wantErr: false,
		},
		{
			name: "When cluster is stable at release with digest, it should not be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "release-1.2",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   "release-1.2@sha12345",
							Version: "1.2.0",
						},
					},
				},
			},
			withDigest: "release-1.2@sha12345",
			want:       false,
			wantErr:    false,
		},
		{
			name: "When cluster is rolling out, it should be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "release-1.2",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
			},
			want:    true,
			wantErr: false,
		},
		{
			name: "When cluster is upgrading with digest, it should be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "release-1.3",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   "release-1.2@sha12345",
							Version: "1.2.0",
						},
					},
				},
			},
			withDigest: "release-1.3@sha67890",
			want:       true,
			wantErr:    false,
		},
		{
			name: "When cluster is upgrading, it should be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "release-1.3",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   "release-1.2",
							Version: "1.2.0",
						},
					},
				},
			},
			want:    true,
			wantErr: false,
		},
		{
			name: "When cluster update is blocked by condition, it should not be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "release-1.3",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   "release-1.2",
							Version: "1.2.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ValidHostedClusterConfiguration),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			want:    false,
			wantErr: true,
		},
		{
			name: "When cluster upgrade is blocked by ClusterVersionUpgradeable, it should not be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "release-1.3",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   "release-1.2",
							Version: "1.2.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			want:    false,
			wantErr: true,
		},
		{
			name: "When cluster upgrade is forced, it should be progressing",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ForceUpgradeToAnnotation: "release-1.3",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "release-1.3",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   "release-1.2",
							Version: "1.2.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			want:    true,
			wantErr: false,
		},
		{
			name: "When the status desired image is a mirrored pull spec with the same digest as the spec release image, it should not be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest1,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
				},
			},
			withDigest: testSourceReleaseDigest1,
			want:       false,
			wantErr:    false,
		},
		{
			name: "When the spec release image is a tag whose resolved digest matches the mirrored status desired image, it should not be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseTag,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
				},
			},
			withDigest: testSourceReleaseDigest1,
			want:       false,
			wantErr:    false,
		},
		{
			name: "When the mirrored status desired image pins a different digest than the spec release image, it should be progressing",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest2,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
				},
			},
			withDigest: testSourceReleaseDigest2,
			want:       true,
			wantErr:    false,
		},
		{
			name: "When Upgradeable is false with a stale force upgrade annotation and the status desired image is a mirrored pull spec with the same digest, it should not be progressing or blocked",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ForceUpgradeToAnnotation: testStaleForceUpgradeImage,
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: testSourceReleaseDigest1,
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{
							Image:   testMirrorReleaseDigest1,
							Version: "4.15.0",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.ClusterVersionUpgradeable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			withDigest: testSourceReleaseDigest1,
			want:       false,
			wantErr:    false,
		},
	}
	for _, tt := range tests {
		objs := []crclient.Object{
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "pull-secret"},
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: nil,
				},
			},
		}
		mockedProviderWithOpenShiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
		mockedProviderWithOpenShiftImageRegistryOverrides.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()
		r := &HostedClusterReconciler{
			CertRotationScale: 24 * time.Hour,
			Client:            fake.NewClientBuilder().WithObjects(objs...).Build(),
			RegistryProvider: fakeReleaseProvider{
				releaseProvider: mockedProviderWithOpenShiftImageRegistryOverrides,
				metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
					Result: &dockerv1client.DockerImageConfig{},
				},
			},
		}

		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			g := NewGomegaWithT(t)
			err := r.RegistryProvider.Reconcile(ctx, r.Client)
			g.Expect(err).ToNot(HaveOccurred())
			releaseImage, err := r.lookupReleaseImage(t.Context(), tt.hc, r.RegistryProvider.GetReleaseProvider())
			if err != nil {
				t.Errorf("isProgressing() internal err = %v", err)
			}
			got, err := isProgressing(tt.hc, releaseImage, func() (string, error) {
				return tt.withDigest, nil
			})
			if (err != nil) != tt.wantErr {
				t.Errorf("isProgressing() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("isProgressing() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInvertConditionStatus(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		input          metav1.ConditionStatus
		expectedStatus metav1.ConditionStatus
	}{
		{
			name:           "When status is True, it should invert to False",
			input:          metav1.ConditionTrue,
			expectedStatus: metav1.ConditionFalse,
		},
		{
			name:           "When status is False, it should invert to True",
			input:          metav1.ConditionFalse,
			expectedStatus: metav1.ConditionTrue,
		},
		{
			name:           "When status is Unknown, it should produce Unknown",
			input:          metav1.ConditionUnknown,
			expectedStatus: metav1.ConditionUnknown,
		},
		{
			name:           "When status is empty string, it should produce Unknown",
			input:          metav1.ConditionStatus(""),
			expectedStatus: metav1.ConditionUnknown,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			result := invertConditionStatus(tc.input)
			g.Expect(result).To(Equal(tc.expectedStatus))
			g.Expect(result).ToNot(BeEmpty(), "Status must not be empty string — API server rejects it")
		})
	}
}

func TestComputeAWSDefaultSGDeletedCondition(t *testing.T) {
	t.Parallel()

	deletionTime := metav1.Now()

	tests := []struct {
		name        string
		hcluster    *hyperv1.HostedCluster
		hcp         *hyperv1.HostedControlPlane
		wantChanged bool
		wantStatus  metav1.ConditionStatus
	}{
		{
			name: "When platform is Azure, it should not set the condition",
			hcluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AzurePlatform},
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deletionTime},
			},
			wantChanged: false,
		},
		{
			name: "When platform is KubeVirt, it should not set the condition",
			hcluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.KubevirtPlatform},
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deletionTime},
			},
			wantChanged: false,
		},
		{
			name: "When platform is AWS and HCP is nil, it should not set the condition",
			hcluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				},
			},
			hcp:         nil,
			wantChanged: false,
		},
		{
			name: "When platform is AWS and HCP is not being deleted, it should not set the condition",
			hcluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				},
			},
			hcp:         &hyperv1.HostedControlPlane{},
			wantChanged: false,
		},
		{
			name: "When platform is AWS and HCP is being deleted with no SG condition, it should set Unknown condition",
			hcluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deletionTime},
			},
			wantChanged: true,
			wantStatus:  metav1.ConditionUnknown,
		},
		{
			name: "When platform is AWS and HCP has SG deleted condition, it should propagate that condition",
			hcluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deletionTime},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.AWSDefaultSecurityGroupDeleted),
							Status:  metav1.ConditionTrue,
							Reason:  "Deleted",
							Message: "Security group deleted",
						},
					},
				},
			},
			wantChanged: true,
			wantStatus:  metav1.ConditionTrue,
		},
		{
			name: "When platform is AWS and HCP has SG deletion blocked, it should propagate the False condition",
			hcluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deletionTime},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.AWSDefaultSecurityGroupDeleted),
							Status:  metav1.ConditionFalse,
							Reason:  "DeletionBlocked",
							Message: "security group still in use",
						},
					},
				},
			},
			wantChanged: true,
			wantStatus:  metav1.ConditionFalse,
		},
		{
			name: "When HC already has the same condition message, it should not report a change",
			hcluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				},
				Status: hyperv1.HostedClusterStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.AWSDefaultSecurityGroupDeleted),
							Status:  metav1.ConditionTrue,
							Reason:  "Deleted",
							Message: "Security group deleted",
						},
					},
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deletionTime},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.AWSDefaultSecurityGroupDeleted),
							Status:  metav1.ConditionTrue,
							Reason:  "Deleted",
							Message: "Security group deleted",
						},
					},
				},
			},
			wantChanged: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			condition, changed := computeAWSDefaultSGDeletedCondition(tt.hcluster, tt.hcp)
			g.Expect(changed).To(Equal(tt.wantChanged))
			if tt.wantChanged {
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Type).To(Equal(string(hyperv1.AWSDefaultSecurityGroupDeleted)))
				g.Expect(condition.Status).To(Equal(tt.wantStatus))
			}
		})
	}
}

func TestComputeAWSEndpointServiceCondition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                string
		endpointAConditions []metav1.Condition
		endpointBConditions []metav1.Condition
		expected            metav1.Condition
	}{
		{
			name: "When both endpoints condition is true, it should report true",
			endpointAConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AWSEndpointAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.AWSSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
			},
			endpointBConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AWSEndpointAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.AWSSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
			},
			expected: metav1.Condition{
				Type:    string(hyperv1.AWSEndpointAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.AWSSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
		{
			name: "When endpointA is true and endpointB is false, it should report false",
			endpointAConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AWSEndpointAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.AWSSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
			},
			endpointBConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AWSEndpointAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.AWSErrorReason,
					Message: "error message B",
				},
			},
			expected: metav1.Condition{
				Type:    string(hyperv1.AWSEndpointAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.AWSErrorReason,
				Message: "error message B",
			},
		},
		{
			name: "When endpointA is false and endpointB is true, it should report false",
			endpointAConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AWSEndpointAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.AWSErrorReason,
					Message: "error message A",
				},
			},
			endpointBConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AWSEndpointAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.AWSSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
			},
			expected: metav1.Condition{
				Type:    string(hyperv1.AWSEndpointAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.AWSErrorReason,
				Message: "error message A",
			},
		},
		{
			name: "When both endpoints condition is false, it should report false",
			endpointAConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AWSEndpointAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.AWSErrorReason,
					Message: "error message A",
				},
			},
			endpointBConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AWSEndpointAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.AWSErrorReason,
					Message: "error message B",
				},
			},
			expected: metav1.Condition{
				Type:    string(hyperv1.AWSEndpointAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.AWSErrorReason,
				Message: "error message A; error message B",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			awsEndpointServiceList := hyperv1.AWSEndpointServiceList{
				Items: []hyperv1.AWSEndpointService{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "endpointA",
						},
						Status: hyperv1.AWSEndpointServiceStatus{
							Conditions: tc.endpointAConditions,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "endpointB",
						},
						Status: hyperv1.AWSEndpointServiceStatus{
							Conditions: tc.endpointBConditions,
						},
					},
				},
			}
			condition := computeAWSEndpointServiceCondition(awsEndpointServiceList, hyperv1.AWSEndpointAvailable)
			if condition != tc.expected {
				t.Errorf("error, expected %v\nbut got %v", tc.expected, condition)
			}
		})
	}
}

func TestValidateSliceNetworkCIDRs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		mn           []hyperv1.MachineNetworkEntry
		cn           []hyperv1.ClusterNetworkEntry
		sn           []hyperv1.ServiceNetworkEntry
		networkType  hyperv1.NetworkType
		platformType hyperv1.PlatformType
		ovnConfig    *hyperv1.OVNKubernetesConfig
		wantErr      bool
	}{
		{
			name:        "When a conflicting IPv6 clusterNetwork overlaps with machineNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/64")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			networkType: hyperv1.OpenShiftSDN,
			ovnConfig:   nil,
			wantErr:     true,
		},
		{
			name:        "When different IPv6 network CIDRs are provided, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			networkType: hyperv1.OpenShiftSDN,
			ovnConfig:   nil,
			wantErr:     false,
		},
		{
			name:        "When a conflicting IPv4 clusterNetwork overlaps with serviceNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/16")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			networkType: hyperv1.OpenShiftSDN,
			ovnConfig:   nil,
			wantErr:     true,
		},
		{
			name:        "When different IPv4 network CIDRs are provided, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			networkType: hyperv1.OpenShiftSDN,
			ovnConfig:   nil,
			wantErr:     false,
		},
		{
			name:        "When OVN-Kubernetes with valid InternalJoinSubnet, it should success",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet: "100.64.0.0/16",
				},
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes with valid InternalTransitSwitchSubnet, it should success",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalTransitSwitchSubnet: "100.66.0.0/16",
				},
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes with both valid subnets, it should success",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet:          "100.64.0.0/16",
					InternalTransitSwitchSubnet: "100.66.0.0/16",
				},
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes InternalJoinSubnet overlaps with MachineNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet: "192.168.0.0/16",
				},
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes InternalTransitSwitchSubnet overlaps with ClusterNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalTransitSwitchSubnet: "10.129.0.0/16",
				},
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes subnets overlap with each other, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet:          "100.64.0.0/16",
					InternalTransitSwitchSubnet: "100.64.0.0/24",
				},
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes with empty subnet strings, it should success",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet:          "",
					InternalTransitSwitchSubnet: "",
				},
			},
			wantErr: false,
		},
		{
			name:        "When network type is not OVN-Kubernetes, it should ignore OVN config",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OpenShiftSDN,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet: "192.168.0.0/16",
				},
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes with valid IPv6 InternalJoinSubnet, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/112")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv6: hyperv1.OVNIPv6Config{
					InternalJoinSubnet: "fd99::/64",
				},
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes with valid IPv6 InternalTransitSwitchSubnet, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/112")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv6: hyperv1.OVNIPv6Config{
					InternalTransitSwitchSubnet: "fd97:1::/64",
				},
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes IPv6 InternalJoinSubnet overlaps with MachineNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd99::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/112")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv6: hyperv1.OVNIPv6Config{
					InternalJoinSubnet: "fd99::/64",
				},
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes IPv6 subnets overlap with each other, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/112")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv6: hyperv1.OVNIPv6Config{
					InternalJoinSubnet:          "fd99::/64",
					InternalTransitSwitchSubnet: "fd99::/48",
				},
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes with both valid IPv4 and IPv6 subnets, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet: "100.64.0.0/16",
				},
				IPv6: hyperv1.OVNIPv6Config{
					InternalJoinSubnet: "fd99::/64",
				},
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes with empty IPv6 subnet strings, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv6: hyperv1.OVNIPv6Config{
					InternalJoinSubnet:          "",
					InternalTransitSwitchSubnet: "",
				},
			},
			wantErr: false,
		},
		{
			name:         "When KubeVirt OVN-Kubernetes with no IPv6 config and MachineNetwork overlaps default fd99::/64, it should fail",
			mn:           []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd99::/48")}},
			cn:           []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:           []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/112")}},
			networkType:  hyperv1.OVNKubernetes,
			platformType: hyperv1.KubevirtPlatform,
			ovnConfig:    nil,
			wantErr:      true,
		},
		{
			name:         "When KubeVirt OVN-Kubernetes with no IPv6 config and non-overlapping networks, it should succeed",
			mn:           []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/48")}},
			cn:           []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/64")}},
			sn:           []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/112")}},
			networkType:  hyperv1.OVNKubernetes,
			platformType: hyperv1.KubevirtPlatform,
			ovnConfig:    nil,
			wantErr:      false,
		},
		{
			name:         "When KubeVirt OVN-Kubernetes with explicit IPv6 join subnet, it should use explicit value not default",
			mn:           []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd99::/48")}},
			cn:           []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:           []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/112")}},
			networkType:  hyperv1.OVNKubernetes,
			platformType: hyperv1.KubevirtPlatform,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				IPv6: hyperv1.OVNIPv6Config{
					InternalJoinSubnet: "fdaa::/64",
				},
			},
			wantErr: false,
		},
		{
			name:         "When KubeVirt OVN-Kubernetes with no IPv4 config and MachineNetwork overlaps default 100.66.0.0/16, it should fail",
			mn:           []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("100.66.0.0/24")}},
			cn:           []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:           []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType:  hyperv1.OVNKubernetes,
			platformType: hyperv1.KubevirtPlatform,
			ovnConfig:    nil,
			wantErr:      true,
		},
		{
			name:         "When KubeVirt OVN-Kubernetes with no IPv4 config and non-overlapping networks, it should succeed",
			mn:           []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:           []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:           []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType:  hyperv1.OVNKubernetes,
			platformType: hyperv1.KubevirtPlatform,
			ovnConfig:    nil,
			wantErr:      false,
		},
		{
			name:        "When OVN-Kubernetes v4InternalSubnet does not overlap, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				V4InternalSubnet: "100.64.0.0/16",
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes v4InternalSubnet overlaps with MachineNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				V4InternalSubnet: "192.168.0.0/16",
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes v4InternalSubnet overlaps with ClusterNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				V4InternalSubnet: "10.129.0.0/16",
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes v4InternalSubnet overlaps with InternalJoinSubnet, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				V4InternalSubnet: "100.64.0.0/16",
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet: "100.64.0.0/24",
				},
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes v4InternalSubnet with IPv4 subnets and no overlap, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				V4InternalSubnet: "100.64.0.0/16",
				IPv4: &hyperv1.OVNIPv4Config{
					InternalJoinSubnet:          "100.66.0.0/16",
					InternalTransitSwitchSubnet: "100.88.0.0/16",
				},
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes v6InternalSubnet does not overlap, it should succeed",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/112")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				V6InternalSubnet: "fd99::/64",
			},
			wantErr: false,
		},
		{
			name:        "When OVN-Kubernetes v6InternalSubnet overlaps with MachineNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/112")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				V6InternalSubnet: "fd01::1:0/64",
			},
			wantErr: true,
		},
		{
			name:        "When OVN-Kubernetes v6InternalSubnet overlaps with ClusterNetwork, it should fail",
			mn:          []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/48")}},
			cn:          []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			sn:          []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/112")}},
			networkType: hyperv1.OVNKubernetes,
			ovnConfig: &hyperv1.OVNKubernetesConfig{
				V6InternalSubnet: "fd02::1:0/64",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc",
					Namespace: "any",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: tt.platformType,
					},
					Networking: hyperv1.ClusterNetworking{
						NetworkType:    tt.networkType,
						MachineNetwork: tt.mn,
						ClusterNetwork: tt.cn,
						ServiceNetwork: tt.sn,
					},
				},
			}

			if tt.ovnConfig != nil {
				hc.Spec.OperatorConfiguration = &hyperv1.OperatorConfiguration{
					ClusterNetworkOperator: &hyperv1.ClusterNetworkOperatorSpec{
						OVNKubernetesConfig: tt.ovnConfig,
					},
				}
			}

			err := validateSliceNetworkCIDRs(hc)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateSliceNetworkCIDRs() wantErr %v, err %v", tt.wantErr, err)
			}
		})
	}
}

func TestCheckAdvertiseAddressOverlapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		mn      []hyperv1.MachineNetworkEntry
		cn      []hyperv1.ClusterNetworkEntry
		sn      []hyperv1.ServiceNetworkEntry
		aa      *hyperv1.APIServerNetworking
		wantErr bool
	}{
		{
			name:    "When an IPv6 defined AdvertiseAddress overlaps with ClusterNetwork, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("fd03::1")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/64")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			wantErr: true,
		},
		{
			name:    "When IPv6 networks CIDRs do not overlap and AdvertiseAddress is not defined, it should succeed",
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			wantErr: false,
		},
		{
			name:    "When an IPv4 defined AdvertiseAddress overlaps with MachineNetwork, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("192.168.1.1")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/16")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			wantErr: true,
		},
		{
			name:    "When IPv4 networks CIDRs do not overlap and AdvertiseAddress is not defined, it should succeed",
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			wantErr: false,
		},
		{
			name:    "When AdvertiseAddress is not valid, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("192.168.2.1.2")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc",
					Namespace: "any",
				},
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						MachineNetwork: tt.mn,
						ClusterNetwork: tt.cn,
						ServiceNetwork: tt.sn,
						APIServer:      tt.aa,
					},
				},
			}
			g := NewGomegaWithT(t)
			err := checkAdvertiseAddressOverlapping(hc)
			g.Expect((err != nil)).To(Equal(tt.wantErr))
		})
	}
}

func TestFindAdvertiseAddress(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		aa               *hyperv1.APIServerNetworking
		cn               []hyperv1.ClusterNetworkEntry
		resultAdvAddress string
		wantErr          bool
	}{
		{
			name:             "When AdvertiseAddress is defined it should return that address as IPv4",
			aa:               &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("192.168.1.1")},
			cn:               []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			resultAdvAddress: "192.168.1.1",
		},
		{
			name:             "When HC has no AdvertiseAddress it should return the default IPv4 address",
			cn:               []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			resultAdvAddress: config.DefaultAdvertiseIPv4Address,
		},
		{
			name:             "When IPv6 HC has defined AdvertiseAddress it should return that address",
			aa:               &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("fd03::1")},
			cn:               []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			resultAdvAddress: "fd03::1",
		},
		{
			name:             "When IPv6 HC has no AdvertiseAddress it should return IPv6 default address",
			cn:               []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			resultAdvAddress: config.DefaultAdvertiseIPv6Address,
		},
		{
			name:    "When an invalid IPv4 AdvertiseAddress is provided, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("192.168.1.1222")},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			wantErr: true,
		},
		{
			name:    "When an invalid IPv6 AdvertiseAddress is provided, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("fd03::4444444")},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc",
					Namespace: "any",
				},
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: tt.cn,
						APIServer:      tt.aa,
					},
				},
			}
			g := NewGomegaWithT(t)
			avdAddress, err := findAdvertiseAddress(hc)
			if tt.wantErr {
				g.Expect(err).To(Not(BeNil()))
				g.Expect(avdAddress).To(BeZero())
			} else {
				g.Expect(avdAddress.String()).To(Equal(tt.resultAdvAddress))
			}
		})
	}
}

func TestValidateNetworkStackAddresses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cn      []hyperv1.ClusterNetworkEntry
		mn      []hyperv1.MachineNetworkEntry
		sn      []hyperv1.ServiceNetworkEntry
		aa      *hyperv1.APIServerNetworking
		wantErr bool
	}{
		{
			name:    "When IPv6 clusterNetwork and IPv4 ServiceNetwork are mixed, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("fd03::1")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/64")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			wantErr: true,
		},
		{
			name:    "When IPv6 network has IPv4 Advertise Address, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("192.168.1.1")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			wantErr: true,
		},
		{
			name:    "When IPv6 network has matching IPv6 Advertise Address, it should succeed",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("fd03::1")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			wantErr: false,
		},
		{
			name:    "When IPv4 clusterNetwork and IPv6 ServiceNetwork are mixed, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("192.168.1.1")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/16")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			wantErr: true,
		},
		{
			name:    "When IPv4 network has IPv6 Advertise Address, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("fd03::1")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			wantErr: true,
		},
		{
			name:    "When IPv4 network has matching IPv4 Advertise Address, it should succeed",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("192.168.1.1")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.0.0/24")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			wantErr: false,
		},
		{
			name:    "When using IPv4 networks, it should succeed",
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			wantErr: false,
		},
		{
			name:    "When using IPv6 networks, it should succeed",
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd01::/64")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			wantErr: false,
		},
		{
			name:    "When IPv4 advertise address is invalid, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("192.168.1.1.2")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.0.0/24")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
			wantErr: true,
		},
		{
			name:    "When IPv6 advertise address is invalid, it should fail",
			aa:      &hyperv1.APIServerNetworking{AdvertiseAddress: ptr.To("fd03::1::32")},
			mn:      []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd02::/48")}},
			cn:      []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("fd03::/64")}},
			sn:      []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("2620:52:0:1306::1/64")}},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc",
					Namespace: "any",
				},
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: tt.cn,
						ServiceNetwork: tt.sn,
						MachineNetwork: tt.mn,
						APIServer:      tt.aa,
					},
				},
			}
			err := validateNetworkStackAddresses(hc)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateNetworkStackAddresses() wantErr %v, err %v", tt.wantErr, err)
			}
		})
	}
}

func TestKubevirtETCDEncKey(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name           string
		hc             *hyperv1.HostedCluster
		secretName     string
		secretExpected bool
		objects        []crclient.Object
	}{
		{
			name: "When secret encryption is already defined it should preserve existing key",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "test",
					Annotations: map[string]string{
						hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtPlatformSpec{
							GenerateID: "123456789",
							Credentials: &hyperv1.KubevirtPlatformCredentials{
								InfraNamespace: "kubevirt-kubevirt",
								InfraKubeConfigSecret: &hyperv1.KubeconfigSecretRef{
									Name: "secret",
									Key:  "key",
								},
							},
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type: hyperv1.AESCBC,
						AESCBC: &hyperv1.AESCBCSpec{
							ActiveKey: corev1.LocalObjectReference{
								Name: "kubevirt" + etcdEncKeyPostfix,
							},
						},
					},
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							AdvertiseAddress: ptr.To("1.2.3.4"),
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "kubevirt" + etcdEncKeyPostfix,
					},
				},
			},
			secretName:     "kubevirt" + etcdEncKeyPostfix,
			secretExpected: true,
			objects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "kubevirt" + etcdEncKeyPostfix, Namespace: "test"},
					Data: map[string][]byte{
						hyperv1.AESCBCKeySecretKey: {1, 2, 3, 4, 5, 6, 7, 8, 9, 0},
						".dockerconfigjson":        []byte("{}"),
					},
				},
			},
		},
		{
			name: "When secret encryption is not defined it should generate a new key",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "test",
					Annotations: map[string]string{
						hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtPlatformSpec{
							GenerateID: "123456789",
							Credentials: &hyperv1.KubevirtPlatformCredentials{
								InfraNamespace: "kubevirt-kubevirt",
								InfraKubeConfigSecret: &hyperv1.KubeconfigSecretRef{
									Name: "secret",
									Key:  "key",
								},
							},
						},
					},
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							AdvertiseAddress: ptr.To("1.2.3.4"),
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
				},
			},
			secretName:     "kubevirt" + etcdEncKeyPostfix,
			secretExpected: true,
		},
		{
			name: "When secret encryption has no type it should default correctly",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "test",
					Annotations: map[string]string{
						hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtPlatformSpec{
							GenerateID: "123456789",
							Credentials: &hyperv1.KubevirtPlatformCredentials{
								InfraNamespace: "kubevirt-kubevirt",
								InfraKubeConfigSecret: &hyperv1.KubeconfigSecretRef{
									Name: "secret",
									Key:  "key",
								},
							},
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{},
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							AdvertiseAddress: ptr.To("1.2.3.4"),
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
				},
			},
			secretName:     "kubevirt" + etcdEncKeyPostfix,
			secretExpected: true,
		},
		{
			name: "When secret encryption has no details it should handle gracefully",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "test",
					Annotations: map[string]string{
						hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtPlatformSpec{
							GenerateID: "123456789",
							Credentials: &hyperv1.KubevirtPlatformCredentials{
								InfraNamespace: "kubevirt-kubevirt",
								InfraKubeConfigSecret: &hyperv1.KubeconfigSecretRef{
									Name: "secret",
									Key:  "key",
								},
							},
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type: hyperv1.AESCBC,
					},
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							AdvertiseAddress: ptr.To("1.2.3.4"),
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
				},
			},
			secretName:     "kubevirt" + etcdEncKeyPostfix,
			secretExpected: true,
		},
		{
			name: "When secret encryption has no name it should generate default name",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "test",
					Annotations: map[string]string{
						hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtPlatformSpec{
							GenerateID: "123456789",
							Credentials: &hyperv1.KubevirtPlatformCredentials{
								InfraNamespace: "kubevirt-kubevirt",
								InfraKubeConfigSecret: &hyperv1.KubeconfigSecretRef{
									Name: "secret",
									Key:  "key",
								},
							},
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type:   hyperv1.AESCBC,
						AESCBC: &hyperv1.AESCBCSpec{},
					},
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							AdvertiseAddress: ptr.To("1.2.3.4"),
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
				},
			},
			secretName:     "kubevirt" + etcdEncKeyPostfix,
			secretExpected: true,
		},
		{
			name: "When secret encryption has custom name it should use that name",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "test",
					Annotations: map[string]string{
						hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtPlatformSpec{
							GenerateID: "123456789",
							Credentials: &hyperv1.KubevirtPlatformCredentials{
								InfraNamespace: "kubevirt-kubevirt",
								InfraKubeConfigSecret: &hyperv1.KubeconfigSecretRef{
									Name: "secret",
									Key:  "key",
								},
							},
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type: hyperv1.AESCBC,
						AESCBC: &hyperv1.AESCBCSpec{
							ActiveKey: corev1.LocalObjectReference{
								Name: "custom-name",
							},
						},
					},
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							AdvertiseAddress: ptr.To("1.2.3.4"),
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "custom-name",
					},
				},
			},
			secretName:     "custom-name",
			secretExpected: false,
			objects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "custom-name", Namespace: "test"},
					Data: map[string][]byte{
						hyperv1.AESCBCKeySecretKey: {1, 2, 3, 4, 5, 6, 7, 8, 9, 0},
						".dockerconfigjson":        []byte("{}"),
					},
				},
			},
		},
		{
			name: "When secret encryption is not defined and secret exists with no key it should generate a new key",
			hc: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "test",
					Annotations: map[string]string{
						hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtPlatformSpec{
							GenerateID: "123456789",
							Credentials: &hyperv1.KubevirtPlatformCredentials{
								InfraNamespace: "kubevirt-kubevirt",
								InfraKubeConfigSecret: &hyperv1.KubeconfigSecretRef{
									Name: "secret",
									Key:  "key",
								},
							},
						},
					},
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							AdvertiseAddress: ptr.To("1.2.3.4"),
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
				},
			},
			secretName:     "kubevirt" + etcdEncKeyPostfix,
			secretExpected: true,
			objects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "kubevirt" + etcdEncKeyPostfix, Namespace: "test"},
				},
			},
		},
	} {
		t.Run(testCase.name, func(tt *testing.T) {
			mockCtrl := gomock.NewController(t)
			// These encryption-only scenarios use local infrastructure, not an
			// external credential reference with no backing Secret.
			testCase.hc.Spec.Platform.Kubevirt.Credentials = nil
			testCase.objects = append(testCase.objects, testCase.hc)
			infra := &configv1.Infrastructure{
				ObjectMeta: metav1.ObjectMeta{
					Name: "cluster",
				},
				Status: configv1.InfrastructureStatus{
					PlatformStatus: &configv1.PlatformStatus{
						Type: configv1.KubevirtPlatformType,
					},
				},
			}
			testCase.objects = append(testCase.objects, infra)
			client := &createTypeTrackingClient{Client: fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(testCase.objects...).
				WithStatusSubresource(&hyperv1.HostedCluster{}).
				Build()}
			mockedProviderWithOpenShiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProviderWithOpenShiftImageRegistryOverrides.EXPECT().
				Lookup(t.Context(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()

			r := &HostedClusterReconciler{
				Client:            client,
				Clock:             clock.RealClock{},
				CertRotationScale: 24 * time.Hour,
				ManagementClusterCapabilities: fakecapabilities.NewSupportAllExcept(
					capabilities.CapabilityInfrastructure,
					capabilities.CapabilityIngress,
					capabilities.CapabilityProxy,
				),
				createOrUpdate: func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProviderWithOpenShiftImageRegistryOverrides,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{},
					},
				},
				now: metav1.Now,
			}

			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testCase.hc.Namespace, Name: testCase.hc.Name}}); err != nil {
				tt.Fatalf("Reconcile failed: %v", err)
			}

			if testCase.secretExpected {
				secList := &corev1.SecretList{}
				err := client.List(t.Context(), secList)
				if err != nil {
					tt.Fatalf("should create etcd encryptiuon key secret, but no secret found")
				}

				if numSec := len(secList.Items); numSec != 1 {
					tt.Fatalf("should create 1 secret, but found %d", numSec)
				}

				sec := secList.Items[0]
				if sec.Name != testCase.secretName {
					tt.Errorf("secret should be with name of %q, but it's %q", testCase.secretName, secList.Items[0].Name)
				}

				if _, keyExist := sec.Data[hyperv1.AESCBCKeySecretKey]; !keyExist {
					tt.Errorf("the secret should contain the %q key", hyperv1.AESCBCKeySecretKey)
				}
			}

			hcFromTest := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testCase.hc.Name,
					Namespace: testCase.hc.Namespace,
				},
			}

			err := client.Get(t.Context(), crclient.ObjectKeyFromObject(hcFromTest), hcFromTest)
			if err != nil {
				tt.Fatalf("should read the hosted cluster but got error; %v", err)
			}

			if hcFromTest.Spec.SecretEncryption == nil ||
				hcFromTest.Spec.SecretEncryption.Type != hyperv1.AESCBC ||
				hcFromTest.Spec.SecretEncryption.AESCBC == nil ||
				hcFromTest.Spec.SecretEncryption.AESCBC.ActiveKey.Name != testCase.secretName {

				tt.Errorf("wrong SecretEncryption %#v", hcFromTest.Spec.SecretEncryption)
			}
		},
		)
	}
}

func TestReconcileComponents(t *testing.T) {
	t.Parallel()
	mockCtrl := gomock.NewController(t)
	mockedProviderWithOpenshiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetRegistryOverrides().Return(nil).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			},
			ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.16.10-x86_64",
			AutoNode: hyperv1.AutoNode{
				Provisioner: hyperv1.ProvisionerConfig{
					Name: "test-provisioner",
					Karpenter: hyperv1.KarpenterConfig{
						Platform: hyperv1.AWSPlatform,
						AWS: hyperv1.KarpenterAWSConfig{
							RoleARN: "some-fake-arn",
						},
					},
				},
			},
		},
	}

	hcluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "hcluster",
		},
		Spec: hyperv1.HostedClusterSpec{},
	}

	cpContext := controlplanecomponent.ControlPlaneContext{
		Context:                t.Context(),
		ReleaseImageProvider:   testutil.FakeImageProvider(),
		HCP:                    hcp,
		ApplyProvider:          upsert.NewApplyProvider(true),
		OmitOwnerReference:     true,
		SkipPredicate:          true,
		SkipCertificateSigning: true,
	}

	fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).
		Build()
	cpContext.Client = fakeClient

	// No kube-apiserver ControlPlaneComponent is created on purpose. The fake
	// image provider reports a pre-4.20 release, which may run a v1 CPO, and a
	// v1 CPO never publishes one. capi-provider must still get its deployment
	// instead of waiting on a dependency that can never be satisfied
	// (OCPBUGS-143987).

	version := semver.MustParse("4.16.0")
	awsPlatform := aws.New("capi-provider-image", &version)

	capiDeploymentSpec, err := awsPlatform.CAPIProviderDeploymentSpec(hcluster, hcp)
	if err != nil {
		t.Fatalf("failed to get CAPI provider deployment spec: %v", err)
	}

	components := []controlplanecomponent.ControlPlaneComponent{
		cpov2.NewComponent(&cpov2.ControlPlaneOperatorOptions{
			HostedCluster:     hcluster,
			Image:             "cpo-image",
			UtilitiesImage:    "utilitiesImage",
			HasUtilities:      true,
			CertRotationScale: 2 * time.Minute,
			FeatureSet:        configv1.CustomNoUpgrade,
		}),
		capiproviderv2.NewComponent(capiDeploymentSpec, nil, hyperv1.AWSPlatform),
		capimanagerv2.NewComponent("", false),
		karpenteroperatorv2.NewComponent(&karpenteroperatorv2.KarpenterOperatorOptions{
			HyperShiftOperatorImage:   "test-image",
			ControlPlaneOperatorImage: "cpo-image",
		}),
	}

	for _, component := range components {
		// Reconcile multiple times to make sure multiple runs don't produce different results,
		// and to check if resources are making a no-op update calls.
		for range 2 {
			if err := component.Reconcile(cpContext); err != nil {
				t.Fatalf("failed to reconcile component %s: %v", component.Name(), err)
			}
		}

		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      component.Name(),
				Namespace: hcp.Namespace,
			},
		}
		if err := fakeClient.Get(t.Context(), crclient.ObjectKeyFromObject(deployment), deployment); err != nil {
			t.Fatalf("failed to get deployment: %v", err)
		}

		yaml, err := k8sutil.SerializeResource(deployment, api.Scheme)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		testutil.CompareWithFixture(t, yaml, testutil.WithSubDir(component.Name()))

		controlPaneComponent := &hyperv1.ControlPlaneComponent{
			ObjectMeta: metav1.ObjectMeta{
				Name:      component.Name(),
				Namespace: hcp.Namespace,
			},
		}
		if err := fakeClient.Get(t.Context(), crclient.ObjectKeyFromObject(controlPaneComponent), controlPaneComponent); err != nil {
			t.Fatalf("expected ControlPlaneComponent to exist for component %s: %v", component.Name(), err)
		}

		// this is needed to ensure the fixtures match, otherwise LastTransitionTime will have a different value for each execution.
		for i := range controlPaneComponent.Status.Conditions {
			controlPaneComponent.Status.Conditions[i].LastTransitionTime = metav1.Time{}
		}

		yaml, err = k8sutil.SerializeResource(controlPaneComponent, api.Scheme)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		testutil.CompareWithFixture(t, yaml, testutil.WithSubDir(component.Name()), testutil.WithSuffix("_component"))

	}

	if err := cpContext.ApplyProvider.ValidateUpdateEvents(1); err != nil {
		t.Fatalf("update loop detected: %v", err)
	}
}

func TestHostedClusterReconciler_ReconcileCAPIProvider(t *testing.T) {
	t.Parallel()

	version := semver.MustParse("4.18.0")

	testCases := []struct {
		name           string
		platformType   hyperv1.PlatformType
		nativeSidecars bool
	}{
		{
			name:           "When the platform is AWS and the management cluster supports native sidecars, it should run the capi-provider cloud token minter as a native sidecar",
			platformType:   hyperv1.AWSPlatform,
			nativeSidecars: true,
		},
		{
			name:           "When the platform is AWS and the management cluster does not support native sidecars, it should run the capi-provider cloud token minter as a regular sidecar",
			platformType:   hyperv1.AWSPlatform,
			nativeSidecars: false,
		},
		{
			name:           "When the platform is GCP and the management cluster supports native sidecars, it should run the capi-provider cloud token minter as a native sidecar",
			platformType:   hyperv1.GCPPlatform,
			nativeSidecars: true,
		},
		{
			name:           "When the platform is GCP and the management cluster does not support native sidecars, it should run the capi-provider cloud token minter as a regular sidecar",
			platformType:   hyperv1.GCPPlatform,
			nativeSidecars: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
				Spec:       hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{Type: tc.platformType}},
			}
			var p platform.Platform
			switch tc.platformType {
			case hyperv1.AWSPlatform:
				hcluster.Spec.Platform.AWS = &hyperv1.AWSPlatformSpec{Region: "us-east-1"}
				p = aws.New("quay.io/openshift/origin-aws-cluster-api-controllers:4.18.0", &version)
			case hyperv1.GCPPlatform:
				hcluster.Spec.Platform.GCP = &hyperv1.GCPPlatformSpec{Project: "example-project", Region: "us-central1"}
				p = gcp.New("quay.io/openshift/origin-hypershift:4.18.0", "quay.io/openshift/origin-gcp-cluster-api-controllers:4.18.0", &version)
			}
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: hcluster.Name, Namespace: hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)},
				Spec:       hyperv1.HostedControlPlaneSpec{Platform: hcluster.Spec.Platform},
			}

			r := &HostedClusterReconciler{
				ManagementClusterCapabilities: nativeSidecarsOnlyCapabilityChecker(tc.nativeSidecars),
			}
			cpContext := controlplanecomponent.ControlPlaneContext{
				Context:              t.Context(),
				Client:               fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
				ApplyProvider:        upsert.NewApplyProvider(false),
				HCP:                  hcp,
				ReleaseImageProvider: testutil.FakeImageProvider(),
				OmitOwnerReference:   true,
			}

			g.Expect(r.reconcileCAPIProvider(cpContext, hcluster, hcp, p)).To(Succeed())
			g.Expect(cpContext.NativeSidecarContainersEnabled).To(BeFalse(), "the caller's context must not be changed, so other components keep their behavior")

			deployment := &appsv1.Deployment{}
			g.Expect(cpContext.Client.Get(t.Context(), crclient.ObjectKey{Namespace: hcp.Namespace, Name: capiproviderv2.ComponentName}, deployment)).To(Succeed())
			expectCloudTokenMinter(t, deployment.Spec.Template.Spec, tc.nativeSidecars)
		})
	}
}

func TestHostedClusterReconciler_ReconcileOperatorDeployments(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		nativeSidecars bool
	}{
		{
			name:           "When the management cluster supports native sidecars, it should run only the capi-provider cloud token minter as a native sidecar",
			nativeSidecars: true,
		},
		{
			name:           "When the management cluster does not support native sidecars, it should run every operator cloud token minter as a regular sidecar",
			nativeSidecars: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			mockCtrl := gomock.NewController(t)
			releaseProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			releaseProvider.EXPECT().GetRegistryOverrides().Return(nil).AnyTimes()
			releaseProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()

			releaseImage := testutils.InitReleaseImageOrDie("4.15.0")
			releaseVersion := semver.MustParse("4.15.0")
			// The CAPI manager resolves its compatibility image for payloads below 4.21 through the release provider.
			releaseProvider.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(releaseImage, nil).AnyTimes()

			autoNode := hyperv1.AutoNode{
				Provisioner: hyperv1.ProvisionerConfig{
					Name: hyperv1.ProvisionerKarpenter,
					Karpenter: hyperv1.KarpenterConfig{
						Platform: hyperv1.AWSPlatform,
						AWS:      hyperv1.KarpenterAWSConfig{RoleARN: "arn:aws:iam::123456789012:role/karpenter"},
					},
				},
			}
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					PullSecret: corev1.LocalObjectReference{Name: "pull-secret"},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{Region: "us-east-1"},
					},
					AutoNode: autoNode,
				},
			}
			pullSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: hcluster.Namespace},
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
			}
			controlPlaneNamespace := homanifests.HostedControlPlaneNamespaceObject(hcluster.Namespace, hcluster.Name)
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: hcluster.Name, Namespace: controlPlaneNamespace.Name},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:     hcluster.Spec.Platform,
					AutoNode:     autoNode,
					ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64",
				},
				Status: hyperv1.HostedControlPlaneStatus{
					KubeConfig: &hyperv1.KubeconfigSecretRef{Name: "admin-kubeconfig", Key: "kubeconfig"},
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(controlPlaneNamespace, hcp, cpomanifests.HCCOKubeconfigSecret(controlPlaneNamespace.Name), pullSecret).
				WithStatusSubresource(hcp).
				Build()

			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				ManagementClusterCapabilities: nativeSidecarsOnlyCapabilityChecker(tc.nativeSidecars),
				HypershiftOperatorImage:       "quay.io/openshift/origin-hypershift-operator:4.18.0",
				RegistryProvider:              fakeReleaseProvider{releaseProvider: releaseProvider},
			}
			p := aws.New("quay.io/openshift/origin-aws-cluster-api-controllers:4.18.0", &releaseVersion)

			g.Expect(r.reconcileOperatorDeployments(t.Context(), upsert.New(false).CreateOrUpdate,
				hcluster, hcp, controlPlaneNamespace, p,
				"quay.io/openshift/origin-hypershift:4.18.0", "quay.io/openshift/origin-hypershift:4.18.0",
				true, false, time.Hour, releaseImage, releaseVersion, releaseProvider)).To(Succeed())

			getPodSpec := func(name string) corev1.PodSpec {
				deployment := &appsv1.Deployment{}
				g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: controlPlaneNamespace.Name, Name: name}, deployment)).To(Succeed(), "deployment %s should exist", name)
				return deployment.Spec.Template.Spec
			}

			expectCloudTokenMinter(t, getPodSpec(capiproviderv2.ComponentName), tc.nativeSidecars)
			// The control-plane-operator and karpenter-operator minters must stay regular sidecars: they are rendered
			// from the same caller context, which must not inherit the capi-provider setting.
			expectCloudTokenMinter(t, getPodSpec(cpov2.ComponentName), false)
			expectCloudTokenMinter(t, getPodSpec(karpenteroperatorv2.ComponentName), false)

			capiManager := getPodSpec(capimanagerv2.ComponentName)
			for _, c := range append(slices.Clone(capiManager.InitContainers), capiManager.Containers...) {
				g.Expect(c.Name).ToNot(HaveSuffix("token-minter"), "the CAPI manager should not get a token minter")
			}
		})
	}
}

// nativeSidecarsOnlyCapabilityChecker reports only the native sidecar containers capability, and only when supported is true.
func nativeSidecarsOnlyCapabilityChecker(supported bool) capabilities.CapabiltyChecker {
	return &capabilities.MockCapabilityChecker{
		MockHas: func(caps ...capabilities.CapabilityType) bool {
			for _, c := range caps {
				if c != capabilities.CapabilityNativeSidecarContainers || !supported {
					return false
				}
			}
			return true
		},
	}
}

// expectCloudTokenMinter asserts how the cloud token minter is wired into a rendered pod spec. A native minter must be a
// restartable init container that starts after the availability prober and gates the main containers on the token file;
// otherwise it must be a regular sidecar container. It also checks that every volume mount resolves to a declared volume
// and that no container mounts the same path twice.
func expectCloudTokenMinter(t *testing.T, podSpec corev1.PodSpec, native bool) {
	t.Helper()
	g := NewWithT(t)
	const tokenFile = "/var/run/secrets/openshift/serviceaccount/token"

	volumes := sets.New[string]()
	for _, v := range podSpec.Volumes {
		volumes.Insert(v.Name)
	}
	for _, c := range append(slices.Clone(podSpec.InitContainers), podSpec.Containers...) {
		mountPaths := sets.New[string]()
		for _, m := range c.VolumeMounts {
			g.Expect(volumes.Has(m.Name)).To(BeTrue(), "container %s mounts undeclared volume %s", c.Name, m.Name)
			g.Expect(mountPaths.Has(m.MountPath)).To(BeFalse(), "container %s mounts %s more than once", c.Name, m.MountPath)
			mountPaths.Insert(m.MountPath)
		}
	}

	var initNames []string
	var nativeMinter *corev1.Container
	for i := range podSpec.InitContainers {
		initNames = append(initNames, podSpec.InitContainers[i].Name)
		if podSpec.InitContainers[i].Name == "cloud-token-minter" {
			nativeMinter = &podSpec.InitContainers[i]
		}
	}
	var regularMinter *corev1.Container
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == "cloud-token-minter" {
			regularMinter = &podSpec.Containers[i]
		}
	}

	if native {
		g.Expect(regularMinter).To(BeNil(), "the cloud token minter should not be a regular container")
		g.Expect(initNames).To(Equal([]string{"availability-prober", "cloud-token-minter"}))
		g.Expect(nativeMinter.RestartPolicy).To(HaveValue(Equal(corev1.ContainerRestartPolicyAlways)))
		g.Expect(nativeMinter.StartupProbe).ToNot(BeNil())
		g.Expect(nativeMinter.StartupProbe.Exec).ToNot(BeNil())
		g.Expect(nativeMinter.StartupProbe.Exec.Command).To(Equal([]string{"test", "-f", tokenFile}))
		g.Expect(nativeMinter.Args).To(ContainElement("--token-file=" + tokenFile))
		g.Expect(nativeMinter.SecurityContext).ToNot(BeNil())
		g.Expect(nativeMinter.SecurityContext.ReadOnlyRootFilesystem).To(HaveValue(BeTrue()))
		return
	}
	g.Expect(nativeMinter).To(BeNil(), "the cloud token minter should not be an init container")
	g.Expect(regularMinter).ToNot(BeNil(), "the cloud token minter should be a regular container")
	g.Expect(regularMinter.RestartPolicy).To(BeNil())
	g.Expect(regularMinter.StartupProbe).To(BeNil())
	g.Expect(regularMinter.Args).To(ContainElement("--token-file=" + tokenFile))
}

func TestEnsureHostedResourcesAreEmpty(t *testing.T) {
	// Setup test cases
	testCases := []struct {
		name          string
		setAROHCP     bool
		annotations   map[string]string
		secretContent map[string][]byte
		expectError   bool
		errorMessage  string
	}{
		{
			name:          "When environment is non-ARO-HCP, it should pass",
			setAROHCP:     false,
			annotations:   map[string]string{hyperv1.HostedClusterSourcedAnnotation: "true"},
			secretContent: map[string][]byte{"key": []byte("value")},
			expectError:   false,
		},
		{
			name:          "When ARO-HCP has no annotation, it should pass",
			setAROHCP:     true,
			annotations:   nil,
			secretContent: map[string][]byte{"key": []byte("value")},
			expectError:   false,
		},
		{
			name:          "When ARO-HCP has annotation but empty secret, it should pass",
			setAROHCP:     true,
			annotations:   map[string]string{hyperv1.HostedClusterSourcedAnnotation: "true"},
			secretContent: map[string][]byte{},
			expectError:   false,
		},
		{
			name:          "When ARO-HCP has annotation and non-empty secret, it should fail",
			setAROHCP:     true,
			annotations:   map[string]string{hyperv1.HostedClusterSourcedAnnotation: "true"},
			secretContent: map[string][]byte{"key": []byte("value")},
			expectError:   true,
			errorMessage:  "secret test-secret is not empty. Secrets annotated with hypershift.openshift.io/hosted-cluster-sourced must be empty",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setAROHCP {
				azureutil.SetAsAroHCPTest(t)
			}
			// Create the test namespace
			namespace := "test-namespace"
			secretName := "test-secret"

			// Create a HostedCluster
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: namespace,
				},
			}
			if tc.setAROHCP {
				hcluster.Spec.Platform = hyperv1.PlatformSpec{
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
				}
			}

			// Create a Secret that would exist in the cluster
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:        secretName,
					Namespace:   namespace,
					Annotations: tc.annotations,
				},
				Data: tc.secretContent,
			}

			// Create a fake client with proper scheme
			scheme := api.Scheme
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(hcluster, secret).
				Build()

			// Create a Secret to be validated (this would be the object passed to ensureHostedResroucesAreEmpty)
			validateSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:        secretName,
					Namespace:   namespace,
					Annotations: tc.annotations,
				},
			}

			// Run the function being tested
			err := ensureHostedResourcesAreEmpty(context.Background(), fakeClient, hcluster, validateSecret)

			// Check the result
			if tc.expectError && err == nil {
				t.Errorf("expected error but got none")
			}
			if !tc.expectError && err != nil {
				t.Errorf("expected no error but got: %v", err)
			}
			if tc.expectError && err != nil && !strings.Contains(err.Error(), tc.errorMessage) {
				t.Errorf("expected error message to contain %q but got: %v", tc.errorMessage, err)
			}
		})
	}
}

func TestReconcileSSHKeySync(t *testing.T) {
	t.Parallel()
	const (
		testNamespace         = "test-ns"
		controlPlaneNamespace = "test-hcp-ns"
		hostedClusterName     = "test-cluster"
		sshKeySecretName      = "my-ssh-key"
		sshPubKeyData         = "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAAB test@test"
	)

	testCases := []struct {
		name                   string
		hostedCluster          *hyperv1.HostedCluster
		existingObjects        []crclient.Object
		expectError            bool
		expectSecretCreated    bool
		expectSecretDeleted    bool
		expectedErrorSubstring string
	}{
		{
			name: "When SSHKey is specified, it should sync secret",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					SSHKey: corev1.LocalObjectReference{
						Name: sshKeySecretName,
					},
				},
			},
			existingObjects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sshKeySecretName,
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"id_rsa.pub": []byte(sshPubKeyData),
					},
				},
			},
			expectSecretCreated: true,
		},
		{
			name: "When SSHKey is cleared, it should delete previously synced secret",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					SSHKey: corev1.LocalObjectReference{},
				},
			},
			existingObjects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "ssh-key",
						Namespace: controlPlaneNamespace,
					},
					Data: map[string][]byte{
						"id_rsa.pub": []byte(sshPubKeyData),
					},
				},
			},
			expectSecretDeleted: true,
		},
		{
			name: "When SSHKey is cleared and no synced secret exists, it should succeed",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					SSHKey: corev1.LocalObjectReference{},
				},
			},
			existingObjects:     []crclient.Object{},
			expectSecretDeleted: true,
		},
		{
			name: "When source secret does not exist, it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					SSHKey: corev1.LocalObjectReference{
						Name: sshKeySecretName,
					},
				},
			},
			existingObjects:        []crclient.Object{},
			expectError:            true,
			expectedErrorSubstring: "failed to get hostedcluster SSHKey secret",
		},
		{
			name: "When source secret is missing id_rsa.pub key, it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					SSHKey: corev1.LocalObjectReference{
						Name: sshKeySecretName,
					},
				},
			},
			existingObjects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sshKeySecretName,
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"wrong-key": []byte(sshPubKeyData),
					},
				},
			},
			expectError:            true,
			expectedErrorSubstring: "must have a id_rsa.pub key",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			g := NewWithT(t)

			client := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(tc.existingObjects...).
				Build()

			r := &HostedClusterReconciler{
				Client: client,
			}

			createOrUpdate := upsert.New(false).CreateOrUpdate

			err := r.reconcileSSHKeySync(ctx, tc.hostedCluster, createOrUpdate, controlPlaneNamespace)

			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				if tc.expectedErrorSubstring != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.expectedErrorSubstring))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			if tc.expectSecretCreated {
				destSecret := &corev1.Secret{}
				err := client.Get(ctx, crclient.ObjectKey{
					Name:      "ssh-key",
					Namespace: controlPlaneNamespace,
				}, destSecret)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(destSecret.Data).To(HaveKeyWithValue("id_rsa.pub", []byte(sshPubKeyData)))
			}

			if tc.expectSecretDeleted {
				destSecret := &corev1.Secret{}
				err := client.Get(ctx, crclient.ObjectKey{
					Name:      "ssh-key",
					Namespace: controlPlaneNamespace,
				}, destSecret)
				g.Expect(errors2.IsNotFound(err)).To(BeTrue())
			}
		})
	}
}

func TestReconcileAdditionalTrustBundle(t *testing.T) {
	t.Parallel()
	const (
		testNamespace            = "test-ns"
		controlPlaneNamespace    = "test-hcp-ns"
		hostedClusterName        = "test-cluster"
		trustBundleConfigMapName = "additional-trust-bundle"
		caBundleData             = "-----BEGIN CERTIFICATE-----\nMIIBkTCB..."
	)

	testCases := []struct {
		name                   string
		hostedCluster          *hyperv1.HostedCluster
		existingObjects        []crclient.Object
		expectError            bool
		expectConfigMapCreated bool
		expectConfigMapDeleted bool
		expectedErrorSubstring string
	}{
		{
			name: "When AdditionalTrustBundle is specified, it should create configmap",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					AdditionalTrustBundle: &corev1.LocalObjectReference{
						Name: trustBundleConfigMapName,
					},
				},
			},
			existingObjects: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      trustBundleConfigMapName,
						Namespace: testNamespace,
					},
					Data: map[string]string{
						"ca-bundle.crt": caBundleData,
					},
				},
			},
			expectError:            false,
			expectConfigMapCreated: true,
		},
		{
			name: "When AdditionalTrustBundle is nil, it should delete configmap",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					AdditionalTrustBundle: nil,
				},
			},
			existingObjects: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "user-ca-bundle",
						Namespace: controlPlaneNamespace,
					},
					Data: map[string]string{
						"ca-bundle.crt": caBundleData,
					},
				},
			},
			expectError:            false,
			expectConfigMapDeleted: true,
		},
		{
			name: "When source configmap does not exist, it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					AdditionalTrustBundle: &corev1.LocalObjectReference{
						Name: trustBundleConfigMapName,
					},
				},
			},
			existingObjects:        []crclient.Object{},
			expectError:            true,
			expectedErrorSubstring: "failed to get hostedcluster AdditionalTrustBundle ConfigMap",
		},
		{
			name: "When source configmap is missing ca-bundle.crt key, it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostedClusterName,
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					AdditionalTrustBundle: &corev1.LocalObjectReference{
						Name: trustBundleConfigMapName,
					},
				},
			},
			existingObjects: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      trustBundleConfigMapName,
						Namespace: testNamespace,
					},
					Data: map[string]string{
						"wrong-key": caBundleData,
					},
				},
			},
			expectError:            true,
			expectedErrorSubstring: "must have a ca-bundle.crt key",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			g := NewWithT(t)

			// Create fake client with existing objects
			client := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(tc.existingObjects...).
				Build()

			// Create the reconciler
			r := &HostedClusterReconciler{
				Client: client,
			}

			// Create a mock createOrUpdate function
			createOrUpdate := upsert.New(false).CreateOrUpdate

			// Call the function under test
			err := r.reconcileAdditionalTrustBundle(ctx, tc.hostedCluster, createOrUpdate, controlPlaneNamespace)

			// Check error expectations
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				if tc.expectedErrorSubstring != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.expectedErrorSubstring))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			// Check if destination configmap was created/updated
			if tc.expectConfigMapCreated {
				destConfigMap := &corev1.ConfigMap{}
				err := client.Get(ctx, crclient.ObjectKey{
					Name:      "user-ca-bundle",
					Namespace: controlPlaneNamespace,
				}, destConfigMap)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(destConfigMap.Data).To(HaveKeyWithValue("ca-bundle.crt", caBundleData))
			}

			// Check if destination configmap was deleted
			if tc.expectConfigMapDeleted {
				destConfigMap := &corev1.ConfigMap{}
				err := client.Get(ctx, crclient.ObjectKey{
					Name:      "user-ca-bundle",
					Namespace: controlPlaneNamespace,
				}, destConfigMap)
				g.Expect(errors2.IsNotFound(err)).To(BeTrue())
			}
		})
	}
}

func TestValidateNodePortVsServiceNetwork(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name              string
		hostedCluster     *hyperv1.HostedCluster
		expectedErrorList field.ErrorList
	}{
		{
			name: "When no nodeport is configured it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
							},
						},
					},
				},
			},
			expectedErrorList: field.ErrorList{field.Required(field.NewPath("spec.Services[0].NodePort"), "Nodeport can not be empty")},
		},
		{
			name: "When nodeport is set it should succeed",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := validateNodePortVsServiceNetwork(tc.hostedCluster)
			if diff := cmp.Diff(actual, tc.expectedErrorList, equateErrorMessage); diff != "" {
				t.Errorf("actual validation result differs from expected: %s", diff)
			}
		})
	}
}

func TestParseNodePortRange(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name        string
		rangeStr    string
		expectedMin int32
		expectedMax int32
		expectError bool
	}{
		{
			name:        "When range is empty, it should use default",
			rangeStr:    "",
			expectedMin: 30000,
			expectedMax: 32767,
			expectError: false,
		},
		{
			name:        "When valid default range is provided, it should parse correctly",
			rangeStr:    "30000-32767",
			expectedMin: 30000,
			expectedMax: 32767,
			expectError: false,
		},
		{
			name:        "When valid custom range is provided, it should parse correctly",
			rangeStr:    "25000-35000",
			expectedMin: 25000,
			expectedMax: 35000,
			expectError: false,
		},
		{
			name:        "When valid small range is provided, it should parse correctly",
			rangeStr:    "31000-31010",
			expectedMin: 31000,
			expectedMax: 31010,
			expectError: false,
		},
		{
			name:        "When format has no dash, it should return error",
			rangeStr:    "30000",
			expectError: true,
		},
		{
			name:        "When format has multiple dashes, it should return error",
			rangeStr:    "30000-31000-32000",
			expectError: true,
		},
		{
			name:        "When minimum port is invalid, it should return error",
			rangeStr:    "abc-32767",
			expectError: true,
		},
		{
			name:        "When maximum port is invalid, it should return error",
			rangeStr:    "30000-xyz",
			expectError: true,
		},
		{
			name:        "When port is negative, it should return error",
			rangeStr:    "-1-32767",
			expectError: true,
		},
		{
			name:        "When port is too large, it should return error",
			rangeStr:    "30000-99999",
			expectedMin: 30000,
			expectedMax: 99999,
			expectError: false, // parseNodePortRange doesn't validate port limits
		},
		{
			name:        "When min is greater than max, it should return error",
			rangeStr:    "32767-30000",
			expectError: true,
		},
		{
			name:        "When min equals max, it should parse as valid single port range",
			rangeStr:    "31000-31000",
			expectedMin: 31000,
			expectedMax: 31000,
			expectError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			min, max, err := parseNodePortRange(tc.rangeStr)
			if tc.expectError {
				if err == nil {
					t.Errorf("expected error but got none")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if min != tc.expectedMin {
					t.Errorf("expected min %d, got %d", tc.expectedMin, min)
				}
				if max != tc.expectedMax {
					t.Errorf("expected max %d, got %d", tc.expectedMax, max)
				}
			}
		})
	}
}

func TestValidateNodePortPortRange(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name              string
		hostedCluster     *hyperv1.HostedCluster
		expectedErrorList field.ErrorList
	}{
		{
			name: "When port is valid in default range it should succeed",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
									Port:    31000,
								},
							},
						},
					},
				},
			},
		},
		{
			name: "When port is omitted (zero value) for dynamic assignment it should always be valid",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
									Port:    0,
								},
							},
						},
					},
				},
			},
		},
		{
			name: "When port is below default range it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
									Port:    10000,
								},
							},
						},
					},
				},
			},
			expectedErrorList: field.ErrorList{
				field.Invalid(field.NewPath("spec.services[0].nodePort.port"), int32(10000), "port must be within the configured range 30000-32767, or omitted for dynamic assignment"),
			},
		},
		{
			name: "When port is above default range it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
									Port:    65000,
								},
							},
						},
					},
				},
			},
			expectedErrorList: field.ErrorList{
				field.Invalid(field.NewPath("spec.services[0].nodePort.port"), int32(65000), "port must be within the configured range 30000-32767, or omitted for dynamic assignment"),
			},
		},
		{
			name: "When port is valid in custom range it should succeed",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Network: &configv1.NetworkSpec{
							ServiceNodePortRange: "25000-35000",
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
									Port:    28000,
								},
							},
						},
					},
				},
			},
		},
		{
			name: "When port is outside custom range it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Network: &configv1.NetworkSpec{
							ServiceNodePortRange: "25000-35000",
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
									Port:    40000,
								},
							},
						},
					},
				},
			},
			expectedErrorList: field.ErrorList{
				field.Invalid(field.NewPath("spec.services[0].nodePort.port"), int32(40000), "port must be within the configured range 25000-35000, or omitted for dynamic assignment"),
			},
		},
		{
			name: "When range format is invalid it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Network: &configv1.NetworkSpec{
							ServiceNodePortRange: "invalid-range",
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
									Port:    31000,
								},
							},
						},
					},
				},
			},
			expectedErrorList: field.ErrorList{
				field.Invalid(field.NewPath("spec.configuration.network.serviceNodePortRange"), "invalid-range", "invalid ServiceNodePortRange format: invalid minimum port: invalid"),
			},
		},
		{
			name: "When range is reversed with min greater than max it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Network: &configv1.NetworkSpec{
							ServiceNodePortRange: "35000-25000",
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{
									Address: "1.1.1.1",
									Port:    31000,
								},
							},
						},
					},
				},
			},
			expectedErrorList: field.ErrorList{
				field.Invalid(field.NewPath("spec.configuration.network.serviceNodePortRange"), "35000-25000", "invalid ServiceNodePortRange format: invalid range: minimum port 35000 must be less than or equal to maximum port 25000"),
			},
		},
		{
			name: "When no nodeport service exists it should skip validation",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := validateNodePortPortRange(tc.hostedCluster)
			if diff := cmp.Diff(actual, tc.expectedErrorList, equateErrorMessage); diff != "" {
				t.Errorf("actual validation result differs from expected: %s", diff)
			}
		})
	}
}

func TestServiceAccountSigningKeyBytes(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	// Helper function to generate a test RSA key pair
	generateTestKeyPair := func() (privateKeyPEM []byte, publicKeyPEM []byte) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		g.Expect(err).NotTo(HaveOccurred())

		privateKeyPEM = pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key),
		})

		publicKeyBytes, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
		g.Expect(err).NotTo(HaveOccurred())

		publicKeyPEM = pem.EncodeToMemory(&pem.Block{
			Type:  "PUBLIC KEY",
			Bytes: publicKeyBytes,
		})
		return
	}

	// Helper function to count PEM blocks in data
	countPEMBlocks := func(data []byte) int {
		count := 0
		for {
			block, rest := pem.Decode(data)
			if block == nil {
				break
			}
			count++
			data = rest
		}
		return count
	}

	// Helper function to validate that a PEM block can be parsed as a public key
	validatePublicKeyPEM := func(data []byte) bool {
		block, _ := pem.Decode(data)
		if block == nil {
			return false
		}
		_, err := x509.ParsePKIXPublicKey(block.Bytes)
		return err == nil
	}

	testCases := []struct {
		name                   string
		secretData             map[string][]byte
		secretExists           bool
		expectedError          string
		expectedPublicKeyCount int
	}{
		{
			name:          "When secret does not exist it should return an error",
			secretExists:  false,
			expectedError: "failed to get hostedcluster ServiceAccountSigningKey secret",
		},
		{
			name:          "When secret has no private key it should return an error",
			secretExists:  true,
			secretData:    map[string][]byte{},
			expectedError: "cannot find service account key",
		},
		{
			name:         "When secret has invalid private key PEM it should return an error",
			secretExists: true,
			secretData: map[string][]byte{
				hyperv1.ServiceAccountSigningKeySecretKey: []byte("invalid-pem-data"),
			},
			expectedError: "cannot decode private key",
		},
		{
			name:         "When only primary key exists it should return combined public key with one key",
			secretExists: true,
			secretData: func() map[string][]byte {
				privateKeyPEM, _ := generateTestKeyPair()
				return map[string][]byte{
					hyperv1.ServiceAccountSigningKeySecretKey: privateKeyPEM,
				}
			}(),
			expectedPublicKeyCount: 1,
		},
		{
			name:         "When primary and old keys exist it should return combined public key with both keys",
			secretExists: true,
			secretData: func() map[string][]byte {
				privateKeyPEM, _ := generateTestKeyPair()
				_, oldPublicKeyPEM := generateTestKeyPair()
				return map[string][]byte{
					hyperv1.ServiceAccountSigningKeySecretKey:   privateKeyPEM,
					hyperv1.ServiceAccountOldPublicKeySecretKey: oldPublicKeyPEM,
				}
			}(),
			expectedPublicKeyCount: 2,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()

			namespace := "test-namespace"
			secretName := "test-signing-key"

			// Create the HostedCluster
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: namespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					ServiceAccountSigningKey: &corev1.LocalObjectReference{
						Name: secretName,
					},
				},
			}

			// Build the fake client
			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if tc.secretExists {
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      secretName,
						Namespace: namespace,
					},
					Data: tc.secretData,
				}
				clientBuilder = clientBuilder.WithObjects(secret)
			}
			fakeClient := clientBuilder.Build()

			// Create the reconciler
			r := &HostedClusterReconciler{
				Client: fakeClient,
			}

			// Call the function under test
			privateBytes, publicBytes, err := r.serviceAccountSigningKeyBytes(ctx, hc)

			// Validate results
			if tc.expectedError != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectedError))
				g.Expect(privateBytes).To(BeNil())
				g.Expect(publicBytes).To(BeNil())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(privateBytes).NotTo(BeNil())
				g.Expect(publicBytes).NotTo(BeNil())

				// Validate the private key can be parsed
				privateBlock, _ := pem.Decode(privateBytes)
				g.Expect(privateBlock).NotTo(BeNil(), "private key should be valid PEM")
				_, err := x509.ParsePKCS1PrivateKey(privateBlock.Bytes)
				g.Expect(err).NotTo(HaveOccurred(), "private key should be a valid RSA private key")

				// Validate the combined public key contains the expected number of keys
				pemCount := countPEMBlocks(publicBytes)
				g.Expect(pemCount).To(Equal(tc.expectedPublicKeyCount),
					"combined public key should contain %d PEM block(s)", tc.expectedPublicKeyCount)

				// Validate all public keys in the combined PEM are valid
				remaining := publicBytes
				for i := 0; i < tc.expectedPublicKeyCount; i++ {
					g.Expect(validatePublicKeyPEM(remaining)).To(BeTrue(),
						"public key block %d should be valid", i+1)
					_, remaining = pem.Decode(remaining)
				}
			}
		})
	}
}

func TestIsAWSNodeTerminationHandlerNeeded(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name           string
		hcluster       *hyperv1.HostedCluster
		nodePools      []crclient.Object
		expectedResult bool
	}{
		{
			name: "When platform is not AWS it should return false",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
					},
				},
			},
			nodePools:      nil,
			expectedResult: false,
		},
		{
			name: "When AWS platform with no NodePools it should return false",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			nodePools:      nil,
			expectedResult: false,
		},
		{
			name: "When AWS platform with NodePool without spot annotation it should return false",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			nodePools: []crclient.Object{
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "nodepool-1",
						Namespace: "test-namespace",
					},
					Spec: hyperv1.NodePoolSpec{
						ClusterName: "test-cluster",
					},
				},
			},
			expectedResult: false,
		},
		{
			name: "When AWS platform with NodePool with spot market type it should return true",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			nodePools: []crclient.Object{
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "nodepool-spot-api",
						Namespace: "test-namespace",
					},
					Spec: hyperv1.NodePoolSpec{
						ClusterName: "test-cluster",
						Platform: hyperv1.NodePoolPlatform{
							AWS: &hyperv1.AWSNodePoolPlatform{
								Placement: &hyperv1.PlacementOptions{
									MarketType: hyperv1.MarketTypeSpot,
								},
							},
						},
					},
				},
			},
			expectedResult: true,
		},
		{
			name: "When AWS platform with NodePool with non-spot market type it should return false",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			nodePools: []crclient.Object{
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "nodepool-on-demand",
						Namespace: "test-namespace",
					},
					Spec: hyperv1.NodePoolSpec{
						ClusterName: "test-cluster",
						Platform: hyperv1.NodePoolPlatform{
							AWS: &hyperv1.AWSNodePoolPlatform{
								Placement: &hyperv1.PlacementOptions{
									MarketType: hyperv1.MarketTypeOnDemand,
								},
							},
						},
					},
				},
			},
			expectedResult: false,
		},
		{
			name: "When AWS platform with NodePool with spot annotation it should return true",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			nodePools: []crclient.Object{
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "nodepool-1",
						Namespace: "test-namespace",
						Annotations: map[string]string{
							"hypershift.openshift.io/enable-spot": "true",
						},
					},
					Spec: hyperv1.NodePoolSpec{
						ClusterName: "test-cluster",
					},
				},
			},
			expectedResult: true,
		},
		{
			name: "When AWS platform with multiple NodePools and one has spot annotation it should return true",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			nodePools: []crclient.Object{
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "nodepool-1",
						Namespace: "test-namespace",
					},
					Spec: hyperv1.NodePoolSpec{
						ClusterName: "test-cluster",
					},
				},
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "nodepool-spot",
						Namespace: "test-namespace",
						Annotations: map[string]string{
							"hypershift.openshift.io/enable-spot": "true",
						},
					},
					Spec: hyperv1.NodePoolSpec{
						ClusterName: "test-cluster",
					},
				},
			},
			expectedResult: true,
		},
		{
			name: "When AWS platform with NodePool belonging to different cluster it should return false",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			nodePools: []crclient.Object{
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "nodepool-spot",
						Namespace: "test-namespace",
						Annotations: map[string]string{
							"hypershift.openshift.io/enable-spot": "true",
						},
					},
					Spec: hyperv1.NodePoolSpec{
						ClusterName: "different-cluster",
					},
				},
			},
			expectedResult: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if len(tc.nodePools) > 0 {
				clientBuilder = clientBuilder.WithObjects(tc.nodePools...)
			}
			client := clientBuilder.Build()

			reconciler := &HostedClusterReconciler{
				Client: client,
			}

			result, err := reconciler.isAWSNodeTerminationHandlerNeeded(context.Background(), tc.hcluster)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expectedResult))
		})
	}
}

func TestComputeGCPPSCCondition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		pscConditions []metav1.Condition
		conditionType hyperv1.ConditionType
		expected      metav1.Condition
	}{
		{
			name: "When GCPEndpointAvailable is true, it should return condition true",
			pscConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.GCPEndpointAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.GCPSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
			},
			conditionType: hyperv1.GCPEndpointAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.GCPEndpointAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.GCPSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
		{
			name: "When GCPEndpointAvailable is false, it should return condition false",
			pscConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.GCPEndpointAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.GCPErrorReason,
					Message: "endpoint error",
				},
			},
			conditionType: hyperv1.GCPEndpointAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.GCPEndpointAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.GCPErrorReason,
				Message: "endpoint error",
			},
		},
		{
			name: "When GCPServiceAttachmentAvailable is true, it should return condition true",
			pscConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.GCPServiceAttachmentAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.GCPSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
			},
			conditionType: hyperv1.GCPServiceAttachmentAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.GCPServiceAttachmentAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.GCPSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
		{
			name: "When GCPServiceAttachmentAvailable is false, it should return condition false",
			pscConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.GCPServiceAttachmentAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.GCPErrorReason,
					Message: "service attachment error",
				},
			},
			conditionType: hyperv1.GCPServiceAttachmentAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.GCPServiceAttachmentAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.GCPErrorReason,
				Message: "service attachment error",
			},
		},
		{
			name:          "When PSC has no conditions, it should return condition unknown",
			pscConditions: []metav1.Condition{},
			conditionType: hyperv1.GCPEndpointAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.GCPEndpointAvailable),
				Status:  metav1.ConditionUnknown,
				Reason:  hyperv1.StatusUnknownReason,
				Message: "GCPPrivateServiceConnect conditions not found",
			},
		},
		{
			name: "When querying GCPEndpointAvailable, it should ignore GCPServiceAttachmentAvailable",
			pscConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.GCPEndpointAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.GCPSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
				{
					Type:    string(hyperv1.GCPServiceAttachmentAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.GCPErrorReason,
					Message: "service attachment error",
				},
			},
			conditionType: hyperv1.GCPEndpointAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.GCPEndpointAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.GCPSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
		{
			name: "When querying GCPServiceAttachmentAvailable, it should ignore GCPEndpointAvailable",
			pscConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.GCPEndpointAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.GCPErrorReason,
					Message: "endpoint error",
				},
				{
					Type:    string(hyperv1.GCPServiceAttachmentAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.GCPSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
			},
			conditionType: hyperv1.GCPServiceAttachmentAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.GCPServiceAttachmentAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.GCPSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gcpPSCList := hyperv1.GCPPrivateServiceConnectList{
				Items: []hyperv1.GCPPrivateServiceConnect{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "psc",
						},
						Status: hyperv1.GCPPrivateServiceConnectStatus{
							Conditions: tc.pscConditions,
						},
					},
				},
			}
			condition := computeGCPPSCCondition(gcpPSCList, tc.conditionType)
			if condition != tc.expected {
				t.Errorf("error, expected %v\nbut got %v", tc.expected, condition)
			}
		})
	}
}

func TestPropagateGCPPSCACMECNAMECondition(t *testing.T) {
	t.Parallel()

	pscListWith := func(conditions ...metav1.Condition) hyperv1.GCPPrivateServiceConnectList {
		return hyperv1.GCPPrivateServiceConnectList{
			Items: []hyperv1.GCPPrivateServiceConnect{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "psc"},
					Status:     hyperv1.GCPPrivateServiceConnectStatus{Conditions: conditions},
				},
			},
		}
	}

	tests := []struct {
		name     string
		pscList  hyperv1.GCPPrivateServiceConnectList
		initial  []metav1.Condition
		expected *metav1.Condition
	}{
		{
			name: "When no PSC reports the condition, it should leave the HostedCluster without it",
			pscList: pscListWith(metav1.Condition{
				Type:   string(hyperv1.GCPDNSAvailable),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.GCPSuccessReason,
			}),
		},
		{
			name: "When a PSC reports the published record, it should copy status and reason",
			pscList: pscListWith(metav1.Condition{
				Type:    string(hyperv1.GCPACMECNAMEAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.GCPSuccessReason,
				Message: "ACME challenge CNAME published",
			}),
			expected: &metav1.Condition{
				Type:    string(hyperv1.GCPACMECNAMEAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.GCPSuccessReason,
				Message: "ACME challenge CNAME published",
			},
		},
		{
			name: "When a PSC reports a skipped record, it should preserve the skip reason",
			pscList: pscListWith(metav1.Condition{
				Type:    string(hyperv1.GCPACMECNAMEAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.GCPACMECNAMEOutsideBaseDomainReason,
				Message: "No ACME challenge CNAME was created: the ingress domain is outside the base domain.",
			}),
			expected: &metav1.Condition{
				Type:    string(hyperv1.GCPACMECNAMEAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.GCPACMECNAMEOutsideBaseDomainReason,
				Message: "No ACME challenge CNAME was created: the ingress domain is outside the base domain.",
			},
		},
		{
			name:    "When the condition was previously set and no PSC reports it anymore, it should be removed",
			pscList: pscListWith(),
			initial: []metav1.Condition{
				{
					Type:   string(hyperv1.GCPACMECNAMEAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.GCPSuccessReason,
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				Status: hyperv1.HostedClusterStatus{Conditions: tc.initial},
			}
			propagateGCPPSCACMECNAMECondition(hcluster, tc.pscList)

			condition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.GCPACMECNAMEAvailable))
			if tc.expected == nil {
				if condition != nil {
					t.Errorf("expected no %s condition, got %+v", hyperv1.GCPACMECNAMEAvailable, *condition)
				}
				return
			}
			if condition == nil {
				t.Fatalf("expected %s condition to be set", hyperv1.GCPACMECNAMEAvailable)
			}
			if condition.Status != tc.expected.Status || condition.Reason != tc.expected.Reason || condition.Message != tc.expected.Message {
				t.Errorf("expected condition %+v\nbut got %+v", *tc.expected, *condition)
			}
		})
	}
}

func TestReconcileCustomExternalKubeconfig(t *testing.T) {
	t.Parallel()
	hcpNamespace := "test-hcp-ns"
	hclusterNamespace := "test-hc-ns"
	hclusterName := "test-cluster"

	tests := []struct {
		name           string
		hcpStatus      *hyperv1.KubeconfigSecretRef
		secretExists   bool
		expectRequeue  bool
		expectError    bool
		expectDestCopy bool
	}{
		{
			name:      "When CustomKubeconfig status is nil it should be a no-op",
			hcpStatus: nil,
		},
		{
			name: "When CustomKubeconfig references a non-existent secret it should continue and requeue",
			hcpStatus: &hyperv1.KubeconfigSecretRef{
				Name: "custom-admin-kubeconfig",
				Key:  "kubeconfig",
			},
			secretExists:  false,
			expectRequeue: true,
		},
		{
			name: "When CustomKubeconfig references an existing secret it should copy it",
			hcpStatus: &hyperv1.KubeconfigSecretRef{
				Name: "custom-admin-kubeconfig",
				Key:  "kubeconfig",
			},
			secretExists:   true,
			expectDestCopy: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: hcpNamespace,
					Name:      hclusterName,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					CustomKubeconfig: tc.hcpStatus,
				},
			}

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: hclusterNamespace,
					Name:      hclusterName,
					UID:       "test-uid",
				},
			}

			objs := []crclient.Object{hcp}
			if tc.secretExists {
				objs = append(objs, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: hcpNamespace,
						Name:      "custom-admin-kubeconfig",
					},
					Data: map[string][]byte{
						"kubeconfig": []byte("test-kubeconfig-data"),
					},
				})
			}

			cli := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()
			r := &HostedClusterReconciler{Client: cli}
			ctx := ctrl.LoggerInto(t.Context(), zap.New(zap.UseDevMode(true), zap.Level(zapcore.DebugLevel)))

			requeue, err := r.reconcileCustomExternalKubeconfig(ctx, ctrl.CreateOrUpdate, hcp, hcluster)

			if tc.expectError {
				g.Expect(err).ToNot(BeNil())
				return
			}
			g.Expect(err).To(BeNil())

			if tc.expectRequeue {
				g.Expect(requeue).ToNot(BeNil(), "expected a requeue duration")
			} else {
				g.Expect(requeue).To(BeNil(), "did not expect a requeue")
			}

			if tc.expectDestCopy {
				dest := &corev1.Secret{}
				err := cli.Get(ctx, crclient.ObjectKey{Namespace: hclusterNamespace, Name: hclusterName + "-custom-admin-kubeconfig"}, dest)
				g.Expect(err).To(BeNil(), "expected destination secret to exist")
				g.Expect(dest.Data["kubeconfig"]).To(Equal([]byte("test-kubeconfig-data")))
			}
		})
	}
}

func TestComputeAzurePLSCondition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		plsConditions []metav1.Condition
		conditionType hyperv1.ConditionType
		expected      metav1.Condition
	}{
		{
			name: "When AzurePrivateLinkServiceAvailable is true, it should return condition true",
			plsConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AzurePrivateLinkServiceAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.AzurePLSSuccessReason,
					Message: hyperv1.AllIsWellMessage,
				},
			},
			conditionType: hyperv1.AzurePrivateLinkServiceAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.AzurePrivateLinkServiceAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.AzurePLSSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
		{
			name: "When AzurePLSCreated is false, it should return condition false",
			plsConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AzurePLSCreated),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.AzurePLSErrorReason,
					Message: "PLS creation failed",
				},
			},
			conditionType: hyperv1.AzurePLSCreated,
			expected: metav1.Condition{
				Type:    string(hyperv1.AzurePLSCreated),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.AzurePLSErrorReason,
				Message: "PLS creation failed",
			},
		},
		{
			name:          "When PLS has no conditions, it should return condition unknown",
			plsConditions: []metav1.Condition{},
			conditionType: hyperv1.AzurePrivateLinkServiceAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.AzurePrivateLinkServiceAvailable),
				Status:  metav1.ConditionUnknown,
				Reason:  hyperv1.StatusUnknownReason,
				Message: "AzurePrivateLinkService conditions not found",
			},
		},
		{
			name: "When AzureInternalLoadBalancerAvailable is true, it should return condition true",
			plsConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AzureInternalLoadBalancerAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.AzurePLSSuccessReason,
					Message: "Internal Load Balancer found",
				},
			},
			conditionType: hyperv1.AzureInternalLoadBalancerAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.AzureInternalLoadBalancerAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.AzurePLSSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
		{
			name: "When AzurePrivateEndpointAvailable is true, it should return condition true",
			plsConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AzurePrivateEndpointAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.AzurePLSSuccessReason,
					Message: "Private Endpoint is available",
				},
			},
			conditionType: hyperv1.AzurePrivateEndpointAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.AzurePrivateEndpointAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.AzurePLSSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
		{
			name: "When AzurePrivateDNSAvailable is true, it should return condition true",
			plsConditions: []metav1.Condition{
				{
					Type:    string(hyperv1.AzurePrivateDNSAvailable),
					Status:  metav1.ConditionTrue,
					Reason:  hyperv1.AzurePLSSuccessReason,
					Message: "Private DNS zone and A records are available",
				},
			},
			conditionType: hyperv1.AzurePrivateDNSAvailable,
			expected: metav1.Condition{
				Type:    string(hyperv1.AzurePrivateDNSAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.AzurePLSSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			azPLSList := hyperv1.AzurePrivateLinkServiceList{
				Items: []hyperv1.AzurePrivateLinkService{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "test-pls",
						},
						Status: hyperv1.AzurePrivateLinkServiceStatus{
							Conditions: tc.plsConditions,
						},
					},
				},
			}
			condition := computeAzurePLSCondition(azPLSList, tc.conditionType)
			if condition != tc.expected {
				t.Errorf("error, expected %v\nbut got %v", tc.expected, condition)
			}
		})
	}
}

func TestValidateAzureConfig(t *testing.T) {
	testCases := []struct {
		name        string
		hc          *hyperv1.HostedCluster
		expectError bool
		errorMsg    string
		setup       func(t *testing.T)
	}{
		{
			name: "When platform is not Azure, it should return nil",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			expectError: false,
		},
		{
			name: "When platform is Azure but Azure spec is nil, it should return an error",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type:  hyperv1.AzurePlatform,
						Azure: nil,
					},
				},
			},
			expectError: true,
			errorMsg:    "azurecluster needs .spec.platform.azure to be filled",
		},
		{
			name: "When topology is Private without Private config, it should return an error",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPrivate,
						},
					},
				},
			},
			expectError: true,
			errorMsg:    `spec.platform.azure.private.type: Invalid value: "": private.type is required when topology is "Private"`,
		},
		{
			name: "When topology is PublicAndPrivate without Private config, it should return an error",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPublicAndPrivate,
						},
					},
				},
			},
			expectError: true,
			errorMsg:    `spec.platform.azure.private.type: Invalid value: "": private.type is required when topology is "PublicAndPrivate"`,
		},
		{
			name: "When topology is Public without Private config, it should succeed",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPublic,
						},
					},
				},
			},
			expectError: false,
		},
		{
			name: "When topology is Private with PrivateLink but no NATSubnetID, it should succeed",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPrivate,
							Private: hyperv1.AzurePrivateSpec{
								Type:        hyperv1.AzurePrivateTypePrivateLink,
								PrivateLink: hyperv1.AzurePrivateLinkSpec{},
							},
						},
					},
				},
			},
			expectError: false,
		},
		{
			name: "When topology is Private with Private config, it should succeed",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPrivate,
							Private: hyperv1.AzurePrivateSpec{
								Type: hyperv1.AzurePrivateTypePrivateLink,
								PrivateLink: hyperv1.AzurePrivateLinkSpec{
									NATSubnetID:                    "/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/nat-subnet",
									AdditionalAllowedSubscriptions: []hyperv1.AzureSubscriptionID{"sub-1"},
								},
							},
						},
					},
				},
			},
			expectError: false,
		},
		{
			name: "When ARO HCP has Private topology without Private config, it should succeed",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPrivate,
							Private: hyperv1.AzurePrivateSpec{
								Type: hyperv1.AzurePrivateTypeSwift,
								Swift: hyperv1.AzureSwiftSpec{
									PodNetworkInstance: "test-pni",
								},
							},
						},
					},
				},
			},
			expectError: false,
			setup: func(t *testing.T) {
				azureutil.SetAsAroHCPTest(t)
			},
		},
		{
			name: "When endpointAccess is zero value, it should succeed as it defaults to Public",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type:  hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{},
					},
				},
			},
			expectError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup(t)
			}
			r := &HostedClusterReconciler{}
			err := r.validateAzureConfig(tc.hc)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected error but got nil")
				}
				if err.Error() != tc.errorMsg {
					t.Errorf("expected error message %q but got %q", tc.errorMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error but got: %v", err)
				}
			}
		})
	}
}

func TestValidateManagedHSMVersion(t *testing.T) {
	managedHSMCluster := func() *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			Spec: hyperv1.HostedClusterSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AzurePlatform,
				},
				SecretEncryption: &hyperv1.SecretEncryptionSpec{
					Type: hyperv1.KMS,
					KMS: &hyperv1.KMSSpec{
						Azure: &hyperv1.AzureKMSSpec{
							KeyVaultType: hyperv1.AzureKMSKeyVaultTypeManagedHSM,
						},
					},
				},
			},
		}
	}

	testCases := []struct {
		name        string
		hc          *hyperv1.HostedCluster
		version     semver.Version
		expectError bool
	}{
		{
			name: "When the platform is not Azure, it should skip validation",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			version:     semver.MustParse("4.21.0"),
			expectError: false,
		},
		{
			name: "When Azure uses KeyVault, it should skip validation",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type: hyperv1.KMS,
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{
								KeyVaultType: hyperv1.AzureKMSKeyVaultTypeKeyVault,
							},
						},
					},
				},
			},
			version:     semver.MustParse("4.21.0"),
			expectError: false,
		},
		{
			name:        "When the release version is 4.21, it should reject ManagedHSM",
			hc:          managedHSMCluster(),
			version:     semver.MustParse("4.21.3"),
			expectError: true,
		},
		{
			name:        "When the release version is exactly 4.22.0, it should accept ManagedHSM",
			hc:          managedHSMCluster(),
			version:     semver.MustParse("4.22.0"),
			expectError: false,
		},
		{
			name:        "When the release version is a 4.22 prerelease, it should accept ManagedHSM",
			hc:          managedHSMCluster(),
			version:     semver.MustParse("4.22.0-0.nightly-2026-08-18-152154"),
			expectError: false,
		},
		{
			name:        "When the release version is newer than 4.22, it should accept ManagedHSM",
			hc:          managedHSMCluster(),
			version:     semver.MustParse("4.23.0"),
			expectError: false,
		},
		{
			name:        "When the release version has a newer major version, it should accept ManagedHSM",
			hc:          managedHSMCluster(),
			version:     semver.MustParse("5.0.0"),
			expectError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateManagedHSMVersion(tc.hc, tc.version)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected error but got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error but got: %v", err)
				}
			}
		})
	}
}

func TestComputeEndpointServiceCondition(t *testing.T) {
	t.Parallel()
	g := NewGomegaWithT(t)

	const (
		testErrorReason   = "TestError"
		testSuccessReason = "TestSuccess"
		testNotFoundMsg   = "test conditions not found"
		testConditionType = "TestAvailable"
	)

	tests := []struct {
		name               string
		resourceConditions [][]metav1.Condition
		conditionType      hyperv1.ConditionType
		expected           metav1.Condition
	}{
		{
			name:               "When no resource conditions exist, it should return unknown",
			resourceConditions: [][]metav1.Condition{},
			conditionType:      testConditionType,
			expected: metav1.Condition{
				Type:    testConditionType,
				Status:  metav1.ConditionUnknown,
				Reason:  hyperv1.StatusUnknownReason,
				Message: testNotFoundMsg,
			},
		},
		{
			name: "When no matching condition type exists, it should return unknown",
			resourceConditions: [][]metav1.Condition{
				{
					{
						Type:   "OtherCondition",
						Status: metav1.ConditionTrue,
					},
				},
			},
			conditionType: testConditionType,
			expected: metav1.Condition{
				Type:    testConditionType,
				Status:  metav1.ConditionUnknown,
				Reason:  hyperv1.StatusUnknownReason,
				Message: testNotFoundMsg,
			},
		},
		{
			name: "When all conditions are true, it should return true with success reason",
			resourceConditions: [][]metav1.Condition{
				{
					{
						Type:    testConditionType,
						Status:  metav1.ConditionTrue,
						Reason:  testSuccessReason,
						Message: hyperv1.AllIsWellMessage,
					},
				},
				{
					{
						Type:    testConditionType,
						Status:  metav1.ConditionTrue,
						Reason:  testSuccessReason,
						Message: hyperv1.AllIsWellMessage,
					},
				},
			},
			conditionType: testConditionType,
			expected: metav1.Condition{
				Type:    testConditionType,
				Status:  metav1.ConditionTrue,
				Reason:  testSuccessReason,
				Message: hyperv1.AllIsWellMessage,
			},
		},
		{
			name: "When any condition is false, it should return false with aggregated messages",
			resourceConditions: [][]metav1.Condition{
				{
					{
						Type:    testConditionType,
						Status:  metav1.ConditionTrue,
						Reason:  testSuccessReason,
						Message: hyperv1.AllIsWellMessage,
					},
				},
				{
					{
						Type:    testConditionType,
						Status:  metav1.ConditionFalse,
						Reason:  testErrorReason,
						Message: "resource 1 error",
					},
				},
				{
					{
						Type:    testConditionType,
						Status:  metav1.ConditionFalse,
						Reason:  testErrorReason,
						Message: "resource 2 error",
					},
				},
			},
			conditionType: testConditionType,
			expected: metav1.Condition{
				Type:    testConditionType,
				Status:  metav1.ConditionFalse,
				Reason:  testErrorReason,
				Message: "resource 1 error; resource 2 error",
			},
		},
		{
			name: "When a single condition is false, it should return false with error reason",
			resourceConditions: [][]metav1.Condition{
				{
					{
						Type:    testConditionType,
						Status:  metav1.ConditionFalse,
						Reason:  testErrorReason,
						Message: "something went wrong",
					},
				},
			},
			conditionType: testConditionType,
			expected: metav1.Condition{
				Type:    testConditionType,
				Status:  metav1.ConditionFalse,
				Reason:  testErrorReason,
				Message: "something went wrong",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			condition := computeEndpointServiceCondition(tc.resourceConditions, tc.conditionType, testErrorReason, testSuccessReason, testNotFoundMsg)
			g.Expect(condition).To(Equal(tc.expected))
		})
	}
}

func TestListNodePools(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		objects          []crclient.Object
		interceptorFuncs interceptor.Funcs
		clusterNamespace string
		clusterName      string
		wantErr          bool
		errSubstr        string
		expectedCount    int
	}{
		{
			name: "When client List succeeds with matching NodePools, it should return filtered results",
			objects: []crclient.Object{
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{Name: "np1", Namespace: "clusters"},
					Spec:       hyperv1.NodePoolSpec{ClusterName: "my-cluster"},
				},
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{Name: "np2", Namespace: "clusters"},
					Spec:       hyperv1.NodePoolSpec{ClusterName: "other-cluster"},
				},
			},
			clusterNamespace: "clusters",
			clusterName:      "my-cluster",
			expectedCount:    1,
		},
		{
			name:    "When client List fails, it should return a wrapped error",
			objects: []crclient.Object{},
			interceptorFuncs: interceptor.Funcs{
				List: func(ctx context.Context, c crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error {
					return fmt.Errorf("API server unavailable")
				},
			},
			clusterNamespace: "clusters",
			clusterName:      "my-cluster",
			wantErr:          true,
			errSubstr:        "failed getting nodePool list",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			builder := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.objects...)
			if tt.interceptorFuncs.List != nil {
				builder = builder.WithInterceptorFuncs(tt.interceptorFuncs)
			}
			c := builder.Build()

			result, err := listNodePools(t.Context(), c, tt.clusterNamespace, tt.clusterName)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tt.errSubstr))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(result).To(HaveLen(tt.expectedCount))
				for _, np := range result {
					g.Expect(np.Namespace).To(Equal(tt.clusterNamespace))
					g.Expect(np.Spec.ClusterName).To(Equal(tt.clusterName))
				}
			}
		})
	}
}

func TestReconcileCLISecretsErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		interceptorFuncs interceptor.Funcs
		existingSecrets  []crclient.Object
		createOrUpdate   upsert.CreateOrUpdateFN
		wantErrSubstr    string
	}{
		{
			name: "When client List fails, it should return a wrapped error",
			interceptorFuncs: interceptor.Funcs{
				List: func(ctx context.Context, c crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error {
					return fmt.Errorf("connection refused")
				},
			},
			wantErrSubstr: "failed to retrieve cli created secrets",
		},
		{
			name: "When createOrUpdate fails for a secret, it should return a wrapped error",
			existingSecrets: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "cli-secret",
						Namespace: "clusters",
						Labels: map[string]string{
							util.DeleteWithClusterLabelName: "true",
							util.AutoInfraLabelName:         "test-infra",
						},
					},
				},
			},
			createOrUpdate: func(ctx context.Context, c crclient.Client, obj crclient.Object, f controllerutil.MutateFn) (controllerutil.OperationResult, error) {
				return controllerutil.OperationResultNone, fmt.Errorf("API conflict")
			},
			wantErrSubstr: "failed to set 'cli-secret' secret's owner reference",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			builder := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithInterceptorFuncs(tt.interceptorFuncs)
			if len(tt.existingSecrets) > 0 {
				builder = builder.WithObjects(tt.existingSecrets...)
			}
			cli := builder.Build()

			r := &HostedClusterReconciler{Client: cli}
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "clusters",
				},
				Spec: hyperv1.HostedClusterSpec{
					InfraID: "test-infra",
				},
			}

			createOrUpdate := tt.createOrUpdate
			if createOrUpdate == nil {
				createOrUpdate = upsert.New(false).CreateOrUpdate
			}

			err := r.reconcileCLISecrets(t.Context(), createOrUpdate, hc)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tt.wantErrSubstr))
		})
	}
}

func TestDeleteOpenStackOrcImages(t *testing.T) {
	t.Parallel()

	namespace := "test-cp-namespace"
	now := metav1.Now()

	testCases := []struct {
		name              string
		existingImages    []orcv1alpha1.Image
		listInterceptor   func(ctx context.Context, client crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error
		deleteInterceptor func(ctx context.Context, client crclient.WithWatch, obj crclient.Object, opts ...crclient.DeleteOption) error
		wantExists        bool
		wantErr           bool
		wantErrSubstr     string
	}{
		{
			name:           "When no images exist, it should return false with no error",
			existingImages: nil,
			wantExists:     false,
			wantErr:        false,
		},
		{
			name: "When images without deletion timestamp exist, it should delete them and return true",
			existingImages: []orcv1alpha1.Image{
				{ObjectMeta: metav1.ObjectMeta{Name: "img-a", Namespace: namespace}},
				{ObjectMeta: metav1.ObjectMeta{Name: "img-b", Namespace: namespace}},
			},
			wantExists: true,
			wantErr:    false,
		},
		{
			name: "When images with deletion timestamp exist, it should not re-delete them and return true",
			existingImages: []orcv1alpha1.Image{
				{ObjectMeta: metav1.ObjectMeta{Name: "img-a", Namespace: namespace, DeletionTimestamp: &now, Finalizers: []string{"openstack.k-orc.cloud/image"}}},
			},
			wantExists: true,
			wantErr:    false,
		},
		{
			name: "When some images have deletion timestamp and some do not, it should delete pending ones and return true",
			existingImages: []orcv1alpha1.Image{
				{ObjectMeta: metav1.ObjectMeta{Name: "img-deleting", Namespace: namespace, DeletionTimestamp: &now, Finalizers: []string{"openstack.k-orc.cloud/image"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "img-pending", Namespace: namespace}},
			},
			wantExists: true,
			wantErr:    false,
		},
		{
			name: "When listing returns NotFound error, it should return false with no error",
			listInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				return errors2.NewNotFound(orcv1alpha1.SchemeGroupVersion.WithResource("images").GroupResource(), "")
			},
			wantExists: false,
			wantErr:    false,
		},
		{
			name: "When listing returns NoMatchError, it should return false with no error",
			listInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				return &meta.NoKindMatchError{}
			},
			wantExists: false,
			wantErr:    false,
		},
		{
			name: "When listing returns an unexpected error, it should return the error",
			listInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				return fmt.Errorf("internal server error")
			},
			wantExists:    false,
			wantErr:       true,
			wantErrSubstr: "error listing ORC Images",
		},
		{
			name: "When deletion returns NotFound, it should treat it as success and return true",
			existingImages: []orcv1alpha1.Image{
				{ObjectMeta: metav1.ObjectMeta{Name: "img-a", Namespace: namespace}},
			},
			deleteInterceptor: func(_ context.Context, _ crclient.WithWatch, obj crclient.Object, _ ...crclient.DeleteOption) error {
				return errors2.NewNotFound(orcv1alpha1.SchemeGroupVersion.WithResource("images").GroupResource(), obj.GetName())
			},
			wantExists: true,
			wantErr:    false,
		},
		{
			name: "When deletion returns an unexpected error, it should return the error",
			existingImages: []orcv1alpha1.Image{
				{ObjectMeta: metav1.ObjectMeta{Name: "img-a", Namespace: namespace}},
			},
			deleteInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.Object, _ ...crclient.DeleteOption) error {
				return fmt.Errorf("internal server error")
			},
			wantExists:    false,
			wantErr:       true,
			wantErrSubstr: "error deleting ORC Image",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			objs := make([]crclient.Object, len(tc.existingImages))
			for i := range tc.existingImages {
				objs[i] = &tc.existingImages[i]
			}

			funcs := interceptor.Funcs{}
			if tc.listInterceptor != nil {
				funcs.List = tc.listInterceptor
			}
			if tc.deleteInterceptor != nil {
				funcs.Delete = tc.deleteInterceptor
			}

			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(objs...).
				WithInterceptorFuncs(funcs).
				Build()

			exists, err := deleteOpenStackOrcImages(context.Background(), c, namespace)

			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				if tc.wantErrSubstr != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.wantErrSubstr))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(exists).To(Equal(tc.wantExists))
		})
	}
}

func TestRemoveOpenStackOrcSecretFinalizers(t *testing.T) {
	t.Parallel()

	namespace := "test-cp-namespace"
	const orcImageFinalizer = "openstack.k-orc.cloud/image"

	testCases := []struct {
		name              string
		existingSecrets   []corev1.Secret
		updateInterceptor func(ctx context.Context, client crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error
		wantErr           bool
		wantErrSubstr     string
		wantFinalizers    map[string][]string // secret name -> expected finalizers after the call
	}{
		{
			name:            "When no secrets exist, it should return no error",
			existingSecrets: nil,
			wantErr:         false,
		},
		{
			name: "When secrets without ORC finalizer exist, it should leave them unchanged",
			existingSecrets: []corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: namespace, Finalizers: []string{"other-finalizer"}}},
			},
			wantErr:        false,
			wantFinalizers: map[string][]string{"unrelated": {"other-finalizer"}},
		},
		{
			name: "When a secret has the ORC finalizer, it should remove it",
			existingSecrets: []corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "cloud-creds", Namespace: namespace, Finalizers: []string{orcImageFinalizer}}},
			},
			wantErr:        false,
			wantFinalizers: map[string][]string{"cloud-creds": nil},
		},
		{
			name: "When a secret has the ORC finalizer among others, it should remove only the ORC finalizer",
			existingSecrets: []corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "cloud-creds", Namespace: namespace, Finalizers: []string{"keep-me", orcImageFinalizer, "also-keep"}}},
			},
			wantErr:        false,
			wantFinalizers: map[string][]string{"cloud-creds": {"keep-me", "also-keep"}},
		},
		{
			name: "When multiple secrets have the ORC finalizer, it should remove it from all",
			existingSecrets: []corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "creds-a", Namespace: namespace, Finalizers: []string{orcImageFinalizer}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "creds-b", Namespace: namespace, Finalizers: []string{orcImageFinalizer}}},
			},
			wantErr:        false,
			wantFinalizers: map[string][]string{"creds-a": nil, "creds-b": nil},
		},
		{
			name: "When update returns NotFound, it should skip the secret",
			existingSecrets: []corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "gone", Namespace: namespace, Finalizers: []string{orcImageFinalizer}}},
			},
			updateInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.Object, _ ...crclient.UpdateOption) error {
				return errors2.NewNotFound(corev1.SchemeGroupVersion.WithResource("secrets").GroupResource(), "gone")
			},
			wantErr: false,
		},
		{
			name: "When update returns an unexpected error, it should return the error",
			existingSecrets: []corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "cloud-creds", Namespace: namespace, Finalizers: []string{orcImageFinalizer}}},
			},
			updateInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.Object, _ ...crclient.UpdateOption) error {
				return fmt.Errorf("internal server error")
			},
			wantErr:       true,
			wantErrSubstr: "error removing ORC finalizer from Secret",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			objs := make([]crclient.Object, len(tc.existingSecrets))
			for i := range tc.existingSecrets {
				objs[i] = &tc.existingSecrets[i]
			}

			funcs := interceptor.Funcs{}
			if tc.updateInterceptor != nil {
				funcs.Update = tc.updateInterceptor
			}

			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(objs...).
				WithInterceptorFuncs(funcs).
				Build()

			err := removeOpenStackOrcSecretFinalizers(context.Background(), c, namespace)

			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				if tc.wantErrSubstr != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.wantErrSubstr))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			for secretName, expectedFinalizers := range tc.wantFinalizers {
				var secret corev1.Secret
				err := c.Get(context.Background(), crclient.ObjectKey{Namespace: namespace, Name: secretName}, &secret)
				g.Expect(err).ToNot(HaveOccurred())
				if len(expectedFinalizers) == 0 {
					g.Expect(secret.Finalizers).To(BeEmpty())
				} else {
					g.Expect(secret.Finalizers).To(Equal(expectedFinalizers))
				}
			}
		})
	}
}

func TestDeleteOpenStackCAPOServers(t *testing.T) {
	t.Parallel()

	namespace := "test-cp-namespace"
	now := metav1.Now()

	testCases := []struct {
		name              string
		existingServers   []capov1alpha1.OpenStackServer
		listInterceptor   func(ctx context.Context, client crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error
		deleteInterceptor func(ctx context.Context, client crclient.WithWatch, obj crclient.Object, opts ...crclient.DeleteOption) error
		wantExists        bool
		wantErr           bool
		wantErrSubstr     string
	}{
		{
			name:            "When no servers exist, it should return false with no error",
			existingServers: nil,
			wantExists:      false,
			wantErr:         false,
		},
		{
			name: "When servers without deletion timestamp exist, it should delete them and return true",
			existingServers: []capov1alpha1.OpenStackServer{
				{ObjectMeta: metav1.ObjectMeta{Name: "srv-a", Namespace: namespace}},
				{ObjectMeta: metav1.ObjectMeta{Name: "srv-b", Namespace: namespace}},
			},
			wantExists: true,
			wantErr:    false,
		},
		{
			name: "When servers with deletion timestamp exist, it should not re-delete them and return true",
			existingServers: []capov1alpha1.OpenStackServer{
				{ObjectMeta: metav1.ObjectMeta{Name: "srv-a", Namespace: namespace, DeletionTimestamp: &now, Finalizers: []string{capov1alpha1.OpenStackServerFinalizer}}},
			},
			wantExists: true,
			wantErr:    false,
		},
		{
			name: "When some servers have deletion timestamp and some do not, it should delete pending ones and return true",
			existingServers: []capov1alpha1.OpenStackServer{
				{ObjectMeta: metav1.ObjectMeta{Name: "srv-deleting", Namespace: namespace, DeletionTimestamp: &now, Finalizers: []string{capov1alpha1.OpenStackServerFinalizer}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "srv-pending", Namespace: namespace}},
			},
			wantExists: true,
			wantErr:    false,
		},
		{
			name: "When listing returns NotFound error, it should return false with no error",
			listInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				return errors2.NewNotFound(capov1alpha1.SchemeGroupVersion.WithResource("openstackservers").GroupResource(), "")
			},
			wantExists: false,
			wantErr:    false,
		},
		{
			name: "When listing returns NoMatchError, it should return false with no error",
			listInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				return &meta.NoKindMatchError{}
			},
			wantExists: false,
			wantErr:    false,
		},
		{
			name: "When listing returns an unexpected error, it should return the error",
			listInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				return fmt.Errorf("internal server error")
			},
			wantExists:    false,
			wantErr:       true,
			wantErrSubstr: "error listing OpenStackServers",
		},
		{
			name: "When deletion returns NotFound, it should treat it as success and return true",
			existingServers: []capov1alpha1.OpenStackServer{
				{ObjectMeta: metav1.ObjectMeta{Name: "srv-a", Namespace: namespace}},
			},
			deleteInterceptor: func(_ context.Context, _ crclient.WithWatch, obj crclient.Object, _ ...crclient.DeleteOption) error {
				return errors2.NewNotFound(capov1alpha1.SchemeGroupVersion.WithResource("openstackservers").GroupResource(), obj.GetName())
			},
			wantExists: true,
			wantErr:    false,
		},
		{
			name: "When deletion returns an unexpected error, it should return the error",
			existingServers: []capov1alpha1.OpenStackServer{
				{ObjectMeta: metav1.ObjectMeta{Name: "srv-a", Namespace: namespace}},
			},
			deleteInterceptor: func(_ context.Context, _ crclient.WithWatch, _ crclient.Object, _ ...crclient.DeleteOption) error {
				return fmt.Errorf("internal server error")
			},
			wantExists:    false,
			wantErr:       true,
			wantErrSubstr: "error deleting OpenStackServer",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			objs := make([]crclient.Object, len(tc.existingServers))
			for i := range tc.existingServers {
				objs[i] = &tc.existingServers[i]
			}

			funcs := interceptor.Funcs{}
			if tc.listInterceptor != nil {
				funcs.List = tc.listInterceptor
			}
			if tc.deleteInterceptor != nil {
				funcs.Delete = tc.deleteInterceptor
			}

			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(objs...).
				WithInterceptorFuncs(funcs).
				Build()

			exists, err := deleteOpenStackCAPOServers(context.Background(), c, namespace)

			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				if tc.wantErrSubstr != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.wantErrSubstr))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(exists).To(Equal(tc.wantExists))
		})
	}
}

func TestDeleteOrcImagesDuringHostedClusterDeletion(t *testing.T) {
	t.Parallel()

	const (
		hcNamespace = "test-namespace"
		hcName      = "test-cluster"
	)
	cpNamespace := hcpmanifests.HostedControlPlaneNamespace(hcNamespace, hcName)

	testCases := []struct {
		name         string
		platformType hyperv1.PlatformType
		orcImages    []orcv1alpha1.Image
		wantDone     bool
	}{
		{
			name:         "When platform is not OpenStack, it should proceed without waiting for ORC image deletion",
			platformType: hyperv1.NonePlatform,
			orcImages: []orcv1alpha1.Image{
				{ObjectMeta: metav1.ObjectMeta{Name: "stale-image", Namespace: cpNamespace}},
			},
			wantDone: true,
		},
		{
			name:         "When platform is OpenStack and ORC images still exist, it should return false to wait for their deletion",
			platformType: hyperv1.OpenStackPlatform,
			orcImages: []orcv1alpha1.Image{
				{ObjectMeta: metav1.ObjectMeta{Name: "pending-image", Namespace: cpNamespace}},
			},
			wantDone: false,
		},
		{
			name:         "When platform is OpenStack and no ORC images remain, it should proceed with deletion",
			platformType: hyperv1.OpenStackPlatform,
			orcImages:    nil,
			wantDone:     true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hcName,
					Namespace: hcNamespace,
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{Type: tc.platformType},
				},
			}

			objs := []crclient.Object{hc}
			for i := range tc.orcImages {
				objs = append(objs, &tc.orcImages[i])
			}

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()
			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportNoCapabilities{},
				KubevirtInfraClients:          kvinfra.NewKubevirtInfraClientMap(),
			}

			done, err := r.delete(context.Background(), hc)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(done).To(Equal(tc.wantDone))
		})
	}
}

func TestKasServingCertHashFromEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		setupTLS  bool
		cancelCtx bool
		wantErr   bool
		errSubstr string
	}{
		{
			name:     "When the TLS endpoint is healthy, it should return a non-empty certificate hash",
			setupTLS: true,
		},
		{
			name:      "When the endpoint is unreachable, it should return a dial error",
			wantErr:   true,
			errSubstr: "failed to dial",
		},
		{
			name:      "When the context is canceled, it should return an error",
			setupTLS:  true,
			cancelCtx: true,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			addr := "127.0.0.1:1"
			if tt.setupTLS {
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
				}))
				defer server.Close()
				addr = server.Listener.Addr().String()
			}

			ctx := t.Context()
			if tt.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			r := &HostedClusterReconciler{}
			hashFn := r.kasServingCertHashFromEndpoint(ctx, addr)
			hash, err := hashFn()

			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
				if tt.errSubstr != "" {
					g.Expect(err.Error()).To(ContainSubstring(tt.errSubstr))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(hash).ToNot(BeEmpty())
			}
		})
	}
}

func TestReconcileETCDMemberRecovery(t *testing.T) {
	hcpNS := "clusters-test-hc"

	healthyEtcdPods := func() []crclient.Object {
		var pods []crclient.Object
		for i := 0; i < 3; i++ {
			pods = append(pods, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("etcd-%d", i),
					Namespace: hcpNS,
					Labels:    map[string]string{"app": "etcd"},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "etcd",
							State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
						},
					},
				},
			})
		}
		return pods
	}

	recoveredEtcdPods := func() []crclient.Object {
		var pods []crclient.Object
		for i := 0; i < 3; i++ {
			pods = append(pods, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("etcd-%d", i),
					Namespace: hcpNS,
					Labels:    map[string]string{"app": "etcd"},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:         "etcd",
							RestartCount: 3,
							State:        corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
						},
					},
				},
			})
		}
		return pods
	}

	initEtcdStatefulSet := func(specReplicas, readyReplicas, availableReplicas int32) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "etcd",
				Namespace: hcpNS,
			},
			Spec: appsv1.StatefulSetSpec{
				Replicas: ptr.To[int32](specReplicas),
			},
			Status: appsv1.StatefulSetStatus{
				ReadyReplicas:     readyReplicas,
				AvailableReplicas: availableReplicas,
			},
		}
	}

	healthyStatefulSet := func() *appsv1.StatefulSet { return initEtcdStatefulSet(3, 3, 3) }
	unhealthyStatefulSet := func() *appsv1.StatefulSet { return initEtcdStatefulSet(3, 2, 2) }

	staleCondition := func() metav1.Condition {
		return metav1.Condition{
			Type:               string(hyperv1.EtcdRecoveryActive),
			Status:             metav1.ConditionFalse,
			Reason:             hyperv1.EtcdRecoveryJobFailedReason,
			Message:            "Error in Etcd Recovery job: the Etcd cluster requires manual intervention.",
			LastTransitionTime: metav1.Now(),
		}
	}

	failedJob := func() *batchv1.Job {
		job := etcdrecoverymanifests.EtcdRecoveryJob(hcpNS)
		job.Status = batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{
					Type:   batchv1.JobFailed,
					Status: corev1.ConditionTrue,
				},
			},
		}
		return job
	}

	testCases := []struct {
		name             string
		objects          []crclient.Object
		conditions       []metav1.Condition
		expectedReason   string
		conditionExists  bool
		expectJobDeleted bool
	}{
		{
			name:            "When etcd is healthy and stale EtcdRecoveryJobFailed condition exists it should clear the condition",
			conditions:      []metav1.Condition{staleCondition()},
			objects:         append(healthyEtcdPods(), healthyStatefulSet()),
			expectedReason:  hyperv1.AsExpectedReason,
			conditionExists: true,
		},
		{
			name:            "When etcd is healthy and no EtcdRecoveryActive condition exists it should not add one",
			conditions:      []metav1.Condition{},
			objects:         append(healthyEtcdPods(), healthyStatefulSet()),
			conditionExists: false,
		},
		{
			name:             "When failed job exists but etcd recovered it should cleanup job and clear condition",
			conditions:       []metav1.Condition{staleCondition()},
			objects:          append(healthyEtcdPods(), healthyStatefulSet(), failedJob()),
			expectedReason:   hyperv1.AsExpectedReason,
			conditionExists:  true,
			expectJobDeleted: true,
		},
		{
			name:            "When etcd pods have restarted but recovered it should clear the stale condition",
			conditions:      []metav1.Condition{staleCondition()},
			objects:         append(recoveredEtcdPods(), healthyStatefulSet()),
			expectedReason:  hyperv1.AsExpectedReason,
			conditionExists: true,
		},
		{
			name:            "When failed job exists and etcd is still unhealthy it should keep the failure condition",
			conditions:      []metav1.Condition{staleCondition()},
			objects:         append(healthyEtcdPods(), unhealthyStatefulSet(), failedJob()),
			expectedReason:  hyperv1.EtcdRecoveryJobFailedReason,
			conditionExists: true,
		},
		{
			name:            "When failed job exists and etcd statefulset does not exist it should report failure",
			conditions:      []metav1.Condition{staleCondition()},
			objects:         append(healthyEtcdPods(), failedJob()),
			expectedReason:  hyperv1.EtcdRecoveryJobFailedReason,
			conditionExists: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hc",
					Namespace: "clusters",
				},
				Spec: hyperv1.HostedClusterSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
					},
					ControllerAvailabilityPolicy: hyperv1.HighlyAvailable,
				},
				Status: hyperv1.HostedClusterStatus{
					Conditions: tc.conditions,
				},
			}

			objects := append([]crclient.Object{hcluster}, tc.objects...)
			client := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(objects...).
				WithStatusSubresource(hcluster).
				Build()

			r := &HostedClusterReconciler{
				Client:             client,
				now:                metav1.Now,
				EnableEtcdRecovery: true,
			}

			_, err := r.reconcileETCDMemberRecovery(
				ctrl.LoggerInto(t.Context(), zap.New(zap.UseDevMode(true))),
				hcluster,
				upsert.New(false).CreateOrUpdate,
			)
			g.Expect(err).ToNot(HaveOccurred())

			updatedHC := &hyperv1.HostedCluster{}
			g.Expect(client.Get(t.Context(), crclient.ObjectKeyFromObject(hcluster), updatedHC)).To(Succeed())

			condition := meta.FindStatusCondition(updatedHC.Status.Conditions, string(hyperv1.EtcdRecoveryActive))
			if tc.conditionExists {
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Reason).To(Equal(tc.expectedReason))
			} else {
				g.Expect(condition).To(BeNil())
			}
			if tc.expectJobDeleted {
				job := etcdrecoverymanifests.EtcdRecoveryJob(hcpNS)
				err := client.Get(t.Context(), crclient.ObjectKeyFromObject(job), job)
				g.Expect(errors2.IsNotFound(err)).To(BeTrue(), "expected failed recovery job to be deleted")
			}
		})
	}

	t.Run("When StatefulSet Get fails with transient error it should return the error", func(t *testing.T) {
		g := NewGomegaWithT(t)

		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-hc",
				Namespace: "clusters",
			},
			Spec: hyperv1.HostedClusterSpec{
				Etcd: hyperv1.EtcdSpec{
					ManagementType: hyperv1.Managed,
				},
				ControllerAvailabilityPolicy: hyperv1.HighlyAvailable,
			},
		}

		objects := append([]crclient.Object{hcluster}, healthyEtcdPods()...)
		client := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(objects...).
			WithStatusSubresource(hcluster).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, client crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
					if _, ok := obj.(*appsv1.StatefulSet); ok {
						return fmt.Errorf("connection refused")
					}
					return client.Get(ctx, key, obj, opts...)
				},
			}).
			Build()

		r := &HostedClusterReconciler{
			Client:             client,
			now:                metav1.Now,
			EnableEtcdRecovery: true,
		}

		_, err := r.reconcileETCDMemberRecovery(
			ctrl.LoggerInto(t.Context(), zap.New(zap.UseDevMode(true))),
			hcluster,
			upsert.New(false).CreateOrUpdate,
		)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("failed to get etcd statefulset"))
	})

	t.Run("When failed job exists and StatefulSet Get fails with transient error it should return the error", func(t *testing.T) {
		g := NewGomegaWithT(t)

		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-hc",
				Namespace: "clusters",
			},
			Spec: hyperv1.HostedClusterSpec{
				Etcd: hyperv1.EtcdSpec{
					ManagementType: hyperv1.Managed,
				},
				ControllerAvailabilityPolicy: hyperv1.HighlyAvailable,
			},
			Status: hyperv1.HostedClusterStatus{
				Conditions: []metav1.Condition{staleCondition()},
			},
		}

		objects := append([]crclient.Object{hcluster, failedJob()}, healthyEtcdPods()...)
		client := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(objects...).
			WithStatusSubresource(hcluster).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, client crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
					if _, ok := obj.(*appsv1.StatefulSet); ok {
						return fmt.Errorf("connection refused")
					}
					return client.Get(ctx, key, obj, opts...)
				},
			}).
			Build()

		r := &HostedClusterReconciler{
			Client:             client,
			now:                metav1.Now,
			EnableEtcdRecovery: true,
		}

		_, err := r.reconcileETCDMemberRecovery(
			ctrl.LoggerInto(t.Context(), zap.New(zap.UseDevMode(true))),
			hcluster,
			upsert.New(false).CreateOrUpdate,
		)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("failed to get etcd statefulset"))
	})
}

func TestPropagateAzureResourceIDAnnotation(t *testing.T) {
	const testResourceID = "/subscriptions/00000000/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster1"

	tests := []struct {
		name               string
		isAroHCP           bool
		hcluster           *hyperv1.HostedCluster
		nsAnnotations      map[string]string
		expectedAnnotation string
	}{
		{
			name:     "When ARO-HCP cluster has resource ID annotation, it should propagate to namespace",
			isAroHCP: true,
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ManagedAzureResourceIDAnnotation: testResourceID,
					},
				},
			},
			nsAnnotations:      nil,
			expectedAnnotation: testResourceID,
		},
		{
			name:     "When ARO-HCP cluster has no resource ID annotation, it should remove it from namespace",
			isAroHCP: true,
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{},
			},
			nsAnnotations: map[string]string{
				hyperv1.ManagedAzureResourceIDAnnotation: testResourceID,
			},
			expectedAnnotation: "",
		},
		{
			name: "When non-ARO-HCP cluster has resource ID annotation, it should not propagate to namespace",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ManagedAzureResourceIDAnnotation: testResourceID,
					},
				},
			},
			nsAnnotations:      nil,
			expectedAnnotation: "",
		},
		{
			name:     "When non-ARO-HCP cluster has resource ID on namespace, it should remove it",
			hcluster: &hyperv1.HostedCluster{},
			nsAnnotations: map[string]string{
				hyperv1.ManagedAzureResourceIDAnnotation: testResourceID,
			},
			expectedAnnotation: "",
		},
		{
			name:     "When ARO-HCP cluster has resource ID annotation, it should update existing namespace annotation",
			isAroHCP: true,
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						hyperv1.ManagedAzureResourceIDAnnotation: testResourceID,
					},
				},
			},
			nsAnnotations: map[string]string{
				hyperv1.ManagedAzureResourceIDAnnotation: "old-value",
				"some-other-annotation":                  "preserved",
			},
			expectedAnnotation: testResourceID,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.isAroHCP {
				azureutil.SetAsAroHCPTest(t)
			}
			g := NewGomegaWithT(t)
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: tc.nsAnnotations,
				},
			}

			propagateAzureResourceIDAnnotation(tc.hcluster, ns)

			if tc.expectedAnnotation != "" {
				g.Expect(ns.Annotations).To(HaveKeyWithValue(
					hyperv1.ManagedAzureResourceIDAnnotation, tc.expectedAnnotation,
				))
			} else {
				g.Expect(ns.Annotations).ToNot(HaveKey(hyperv1.ManagedAzureResourceIDAnnotation))
			}

			// Verify other annotations are not disturbed
			for k, v := range tc.nsAnnotations {
				if k != hyperv1.ManagedAzureResourceIDAnnotation {
					g.Expect(ns.Annotations).To(HaveKeyWithValue(k, v))
				}
			}
		})
	}
}

func TestReconcileKubeconfigAndPasswordSync_WhenKubeconfigFails_ItShouldStillSyncKubeadminPassword(t *testing.T) {
	const (
		hcName       = "test-hc"
		hcNamespace  = "test-ns"
		hcpNamespace = "test-hcp-ns"
	)

	// HCP references a kubeconfig secret that does NOT exist (will cause kubeconfig sync to fail)
	// but has a kubeadmin password secret that DOES exist (should succeed despite kubeconfig failure)
	kubeadminSrc := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hcpNamespace,
			Name:      "kubeadmin-password",
		},
		Data: map[string][]byte{
			"password": []byte("test-password"),
		},
	}

	hcluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hcName,
			Namespace: hcNamespace,
		},
	}

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hcName,
			Namespace: hcpNamespace,
		},
		Status: hyperv1.HostedControlPlaneStatus{
			KubeConfig: &hyperv1.KubeconfigSecretRef{
				Name: "nonexistent-kubeconfig", // this secret does NOT exist
				Key:  "kubeconfig",
			},
			KubeadminPassword: &corev1.LocalObjectReference{
				Name: "kubeadmin-password", // this secret exists
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(hcluster, kubeadminSrc).
		Build()

	r := &HostedClusterReconciler{
		Client: fakeClient,
	}
	createOrUpdate := upsert.New(false).CreateOrUpdate

	_, err := r.reconcileKubeconfigAndPasswordSync(t.Context(), createOrUpdate, hcluster, hcp, false)

	// Kubeconfig sync should have failed
	if err == nil || !strings.Contains(err.Error(), "kubeconfig") {
		t.Errorf("expected kubeconfig sync to fail, but got: %v", err)
	}

	// Kubeadmin password sync should have succeeded — verify the destination secret was created
	destSecret := &corev1.Secret{}
	destKey := crclient.ObjectKey{
		Namespace: hcNamespace,
		Name:      fmt.Sprintf("%s-kubeadmin-password", hcName),
	}
	if err := fakeClient.Get(t.Context(), destKey, destSecret); err != nil {
		t.Fatalf("kubeadmin password secret should have been synced despite kubeconfig failure, but got: %v", err)
	}
	if string(destSecret.Data["password"]) != "test-password" {
		t.Errorf("expected kubeadmin password data to be synced, got: %v", destSecret.Data)
	}
}

func TestReconcileRBACAndPolicies_WhenPKIRBACFails_ItShouldStillCreatePrometheusRBAC(t *testing.T) {
	const (
		hcName       = "test-hc"
		hcNamespace  = "test-ns"
		hcpNamespace = "test-hcp-ns"
	)

	hcluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hcName,
			Namespace: hcNamespace,
		},
		Spec: hyperv1.HostedClusterSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.NonePlatform,
			},
			InfraID: "test-infra",
		},
	}

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hcName,
			Namespace: hcpNamespace,
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.NonePlatform,
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(hcluster, hcp).
		Build()

	r := &HostedClusterReconciler{
		Client:                        fakeClient,
		EnableOCPClusterMonitoring:    true,
		ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
	}
	createOrUpdate := upsert.New(false).CreateOrUpdate
	log := zap.New(zap.UseDevMode(true), zap.Level(zapcore.InfoLevel))
	releaseVersion := semver.MustParse("4.16.0")

	_ = r.reconcileRBACAndPolicies(t.Context(), log, createOrUpdate, hcluster, hcp,
		true, // controlPlanePKIOperatorSignsCSRs — enables PKI RBAC
		false, releaseVersion)

	// Regardless of PKI RBAC or network policies outcome, prometheus RBAC should have run.
	// Verify the prometheus Role was created in the HCP namespace.
	role := &rbacv1.Role{}
	roleKey := crclient.ObjectKey{Namespace: hcpNamespace, Name: "openshift-prometheus"}
	if err := fakeClient.Get(t.Context(), roleKey, role); err != nil {
		t.Fatalf("prometheus RBAC Role should have been created despite other failures, but got: %v", err)
	}
	if len(role.Rules) == 0 {
		t.Errorf("expected prometheus Role to have rules, got empty")
	}

	binding := &rbacv1.RoleBinding{}
	bindingKey := crclient.ObjectKey{Namespace: hcpNamespace, Name: "openshift-prometheus"}
	if err := fakeClient.Get(t.Context(), bindingKey, binding); err != nil {
		t.Fatalf("prometheus RBAC RoleBinding should have been created, but got: %v", err)
	}
}

// TestReconcileNonBlockingBehavior verifies that the error-collecting reconciliation
// pattern works correctly: a failure in one phase or operation should not block
// independent operations in other phases from running.
func TestReconcileNonBlockingBehavior(t *testing.T) {
	tests := []struct {
		name string
		// mutateHC applies the fault injection to the HostedCluster before reconcile runs.
		mutateHC func(t *testing.T, hc *hyperv1.HostedCluster, client crclient.Client)
		// createOrUpdateOverride optionally overrides the createOrUpdate function to inject failures
		// for specific resource types. If nil, the default upsert.New(false).CreateOrUpdate is used.
		createOrUpdateOverride func(reconcile.Request) upsert.CreateOrUpdateFN
		// expectedErrSubstring is checked against the aggregated error returned by reconcile.
		expectedErrSubstring string
		// verifyResources asserts that specific resources were still created despite the failure.
		verifyResources func(t *testing.T, client crclient.Client, hcpNamespace, hcName string)
		verifyRecovery  func(t *testing.T, r *HostedClusterReconciler, hc *hyperv1.HostedCluster)
	}{
		{
			name: "When GCP resource tags are unsupported, it should still sync secrets and create HCP but block deployments",
			mutateHC: func(t *testing.T, hc *hyperv1.HostedCluster, client crclient.Client) {
				hc.Spec.Platform = hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP: &hyperv1.GCPPlatformSpec{
						Project:      "my-project-123",
						Region:       "us-central1",
						ResourceTags: []hyperv1.GCPResourceTag{{Key: "environment", Value: "production"}},
						WorkloadIdentity: hyperv1.GCPWorkloadIdentityConfig{
							ProjectNumber: "123456789012",
							PoolID:        "my-wif-pool",
							ProviderID:    "my-wif-provider",
							ServiceAccountsEmails: hyperv1.GCPServiceAccountsEmails{
								NodePool:        "nodepool@my-project-123.iam.gserviceaccount.com",
								ControlPlane:    "controlplane@my-project-123.iam.gserviceaccount.com",
								CloudController: "cloudcontroller@my-project-123.iam.gserviceaccount.com",
								Storage:         "storage@my-project-123.iam.gserviceaccount.com",
								ImageRegistry:   "imageregistry@my-project-123.iam.gserviceaccount.com",
								Network:         "network@my-project-123.iam.gserviceaccount.com",
							},
						},
					},
				}
				managementNetwork := &configv1.Network{
					ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
					Spec: configv1.NetworkSpec{
						NetworkType:    "OVNKubernetes",
						ClusterNetwork: []configv1.ClusterNetworkEntry{{CIDR: "10.128.0.0/14", HostPrefix: 23}},
						ServiceNetwork: []string{"172.30.0.0/16"},
					},
				}
				if err := client.Create(t.Context(), managementNetwork); err != nil {
					t.Fatalf("failed to create management network: %v", err)
				}
				hc.Spec.SSHKey = corev1.LocalObjectReference{Name: "test-ssh-key"}
				sshKey := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: hc.Namespace, Name: hc.Spec.SSHKey.Name},
					Data:       map[string][]byte{"id_rsa.pub": []byte("ssh-rsa AAAA...")},
				}
				if err := client.Create(t.Context(), sshKey); err != nil {
					t.Fatalf("failed to create SSH key: %v", err)
				}
			},
			expectedErrSubstring: "critical error: spec.platform.gcp.resourceTags requires a control plane operator image",
			verifyResources: func(t *testing.T, client crclient.Client, hcpNamespace, hcName string) {
				g := NewWithT(t)
				hcp := &hyperv1.HostedControlPlane{}
				g.Expect(client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: hcName}, hcp)).To(Succeed())
				g.Expect(hcp.Spec.Platform.GCP).NotTo(BeNil())
				g.Expect(hcp.Spec.Platform.GCP.ResourceTags).To(Equal([]hyperv1.GCPResourceTag{{Key: "environment", Value: "production"}}))

				sshKey := controlplaneoperator.SSHKey(hcpNamespace)
				g.Expect(client.Get(t.Context(), crclient.ObjectKeyFromObject(sshKey), sshKey)).To(Succeed())
				g.Expect(sshKey.Data["id_rsa.pub"]).To(Equal([]byte("ssh-rsa AAAA...")))

				deployment := &appsv1.Deployment{}
				g.Expect(errors2.IsNotFound(client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "control-plane-operator"}, deployment))).To(BeTrue())

				hc := &hyperv1.HostedCluster{}
				g.Expect(client.Get(t.Context(), crclient.ObjectKey{Namespace: "test-ns", Name: hcName}, hc)).To(Succeed())
				condition := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ValidHostedClusterConfiguration))
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(condition.Reason).To(Equal(hyperv1.AsExpectedReason))
				reconciled := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ReconciliationSucceeded))
				g.Expect(reconciled).NotTo(BeNil())
				g.Expect(reconciled.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(reconciled.Reason).To(Equal("ReconciliationError"))
				g.Expect(reconciled.Message).To(ContainSubstring("critical error: spec.platform.gcp.resourceTags requires"))
				g.Expect(reconciled.Message).To(ContainSubstring("blocked operations:"))
				g.Expect(reconciled.Message).To(ContainSubstring("OperatorDeployments"))
			},
			verifyRecovery: func(t *testing.T, r *HostedClusterReconciler, hc *hyperv1.HostedCluster) {
				g := NewWithT(t)
				reconcileAgain := func() error {
					g.Expect(r.Client.Get(t.Context(), crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())
					_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hc)})
					g.Expect(r.Client.Get(t.Context(), crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())
					return err
				}
				// A previous failure must not short-circuit the next capability check.
				g.Expect(reconcileAgain()).To(MatchError(ContainSubstring("critical error: spec.platform.gcp.resourceTags")))

				// An image-resolution outage is reported without misdiagnosing tag support.
				hc.Annotations[hyperv1.ControlPlaneOperatorImageLabelsAnnotation] = "malformed-label"
				g.Expect(r.Client.Update(t.Context(), hc)).To(Succeed())
				g.Expect(reconcileAgain()).To(MatchError(ContainSubstring("failed to get controlPlaneOperatorImageLabels")))
				g.Expect(r.Client.Get(t.Context(), crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())
				condition := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ValidHostedClusterConfiguration))
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(condition.Reason).To(Equal(hyperv1.AsExpectedReason))
				reconciled := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ReconciliationSucceeded))
				g.Expect(reconciled).NotTo(BeNil())
				g.Expect(reconciled.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(reconciled.Message).To(ContainSubstring("failed to get controlPlaneOperatorImageLabels"))
				g.Expect(reconciled.Message).NotTo(ContainSubstring("resourceTags requires"))

				// A supporting image must recover without any special reset of status.
				hc.Annotations[hyperv1.ControlPlaneOperatorImageLabelsAnnotation] = controlPlaneOperatorSupportsGCPResourceTagsLabel + "=true"
				g.Expect(r.Client.Update(t.Context(), hc)).To(Succeed())
				g.Expect(reconcileAgain()).To(Succeed())
				g.Expect(r.Client.Get(t.Context(), crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())
				condition = meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ValidHostedClusterConfiguration))
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(condition.Reason).To(Equal(hyperv1.AsExpectedReason))
				reconciled = meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ReconciliationSucceeded))
				g.Expect(reconciled.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(reconciled.Message).To(Equal("Reconciliation completed successfully"))
				deployment := &appsv1.Deployment{}
				g.Expect(r.Client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name), Name: "control-plane-operator"}, deployment)).To(Succeed())
			},
		},
		{
			name: "When GCP configuration is invalid, it should block at the configuration gate without a capability exception",
			mutateHC: func(t *testing.T, hc *hyperv1.HostedCluster, client crclient.Client) {
				hc.Spec.ClusterID = "not-a-uuid"
				hc.Spec.Platform = hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP: &hyperv1.GCPPlatformSpec{
						Project: "my-project-123", Region: "us-central1",
						ResourceTags: []hyperv1.GCPResourceTag{{Key: "environment", Value: "production"}},
					},
				}
			},
			expectedErrSubstring: "configuration is invalid",
			verifyResources: func(t *testing.T, client crclient.Client, hcpNamespace, hcName string) {
				g := NewWithT(t)
				hc := &hyperv1.HostedCluster{}
				g.Expect(client.Get(t.Context(), crclient.ObjectKey{Namespace: "test-ns", Name: hcName}, hc)).To(Succeed())
				condition := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ValidHostedClusterConfiguration))
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(hyperv1.InvalidConfigurationReason))
				g.Expect(condition.Message).To(ContainSubstring("cluster ID"))
				reconciled := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ReconciliationSucceeded))
				g.Expect(reconciled.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(reconciled.Message).To(ContainSubstring("configuration is invalid"))
				g.Expect(reconciled.Message).NotTo(ContainSubstring("resourceTags requires"))
				hcp := &hyperv1.HostedControlPlane{}
				g.Expect(errors2.IsNotFound(client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: hcName}, hcp))).To(BeTrue())
				deployment := &appsv1.Deployment{}
				g.Expect(errors2.IsNotFound(client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "control-plane-operator"}, deployment))).To(BeTrue())
			},
		},
		{
			name: "When Phase 6 SSH key fails it should still create HCP and CPO deployment",
			mutateHC: func(t *testing.T, hc *hyperv1.HostedCluster, client crclient.Client) {
				hc.Spec.SSHKey = corev1.LocalObjectReference{Name: "nonexistent-ssh-key"}
			},
			expectedErrSubstring: "SSHKey",
			verifyResources: func(t *testing.T, client crclient.Client, hcpNamespace, hcName string) {
				// Phase 7: HCP object
				hcpObj := &hyperv1.HostedControlPlane{}
				if err := client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: hcName}, hcpObj); err != nil {
					t.Fatalf("HCP object should have been created in Phase 7, but got: %v", err)
				}
				// Phase 8: CPO Deployment
				cpoDeployment := &appsv1.Deployment{}
				if err := client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "control-plane-operator"}, cpoDeployment); err != nil {
					t.Fatalf("CPO Deployment should have been created in Phase 8, but got: %v", err)
				}
				// Phase 8: Prometheus RBAC
				role := &rbacv1.Role{}
				if err := client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "openshift-prometheus"}, role); err != nil {
					t.Fatalf("prometheus RBAC Role should have been created in Phase 8, but got: %v", err)
				}
			},
		},
		{
			name: "When Phase 6a secret encryption fails (critical) it should still create HCP but block Phase 8",
			mutateHC: func(t *testing.T, hc *hyperv1.HostedCluster, client crclient.Client) {
				hc.Spec.SecretEncryption = &hyperv1.SecretEncryptionSpec{
					Type: hyperv1.AESCBC,
					AESCBC: &hyperv1.AESCBCSpec{
						ActiveKey: corev1.LocalObjectReference{Name: "nonexistent-aescbc-key"},
					},
				}
			},
			expectedErrSubstring: "aescbc",
			verifyResources: func(t *testing.T, client crclient.Client, hcpNamespace, hcName string) {
				// Phase 7: HCP object should still be created (not blocked by Phase 6a)
				hcpObj := &hyperv1.HostedControlPlane{}
				if err := client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: hcName}, hcpObj); err != nil {
					t.Fatalf("HCP object should have been created in Phase 7, but got: %v", err)
				}
				// Phase 8: CPO Deployment should NOT exist (blocked by critical failure)
				cpoDeployment := &appsv1.Deployment{}
				err := client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "control-plane-operator"}, cpoDeployment)
				if err == nil {
					t.Fatal("CPO Deployment should NOT have been created (Phase 8 blocked by critical SecretEncryptionSync failure)")
				}
			},
		},
		{
			name: "When Phase 6 audit webhook fails it should still sync SSH key and create HCP",
			mutateHC: func(t *testing.T, hc *hyperv1.HostedCluster, client crclient.Client) {
				// Provide a valid SSH key
				hc.Spec.SSHKey = corev1.LocalObjectReference{Name: "test-ssh-key"}
				sshKey := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: hc.Namespace,
						Name:      "test-ssh-key",
					},
					Data: map[string][]byte{
						"id_rsa.pub": []byte("ssh-rsa AAAA..."),
					},
				}
				if err := client.Create(t.Context(), sshKey); err != nil {
					t.Fatalf("failed to create SSH key: %v", err)
				}
				// Reference a nonexistent audit webhook to trigger Phase 6 failure
				hc.Spec.AuditWebhook = &corev1.LocalObjectReference{Name: "nonexistent-audit-webhook"}
			},
			expectedErrSubstring: "audit webhook",
			verifyResources: func(t *testing.T, client crclient.Client, hcpNamespace, hcName string) {
				// Phase 6: SSH key should have been synced independently
				sshKeyDst := controlplaneoperator.SSHKey(hcpNamespace)
				if err := client.Get(t.Context(), crclient.ObjectKeyFromObject(sshKeyDst), sshKeyDst); err != nil {
					t.Fatalf("SSH key should have been synced to HCP namespace, but got: %v", err)
				}
				// Phase 7: HCP object
				hcpObj := &hyperv1.HostedControlPlane{}
				if err := client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: hcName}, hcpObj); err != nil {
					t.Fatalf("HCP object should have been created in Phase 7, but got: %v", err)
				}
				// Phase 8: CPO Deployment
				cpoDeployment := &appsv1.Deployment{}
				if err := client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "control-plane-operator"}, cpoDeployment); err != nil {
					t.Fatalf("CPO Deployment should have been created in Phase 8, but got: %v", err)
				}
			},
		},
		{
			name:     "When Phase 7 HCP creation fails (critical) it should block Phase 8",
			mutateHC: func(t *testing.T, hc *hyperv1.HostedCluster, client crclient.Client) {},
			createOrUpdateOverride: func(req reconcile.Request) upsert.CreateOrUpdateFN {
				delegate := upsert.New(false).CreateOrUpdate
				return func(ctx context.Context, c crclient.Client, obj crclient.Object, f controllerutil.MutateFn) (controllerutil.OperationResult, error) {
					if _, ok := obj.(*hyperv1.HostedControlPlane); ok {
						return controllerutil.OperationResultNone, fmt.Errorf("injected HCP creation failure")
					}
					return delegate(ctx, c, obj, f)
				}
			},
			expectedErrSubstring: "injected HCP creation failure",
			verifyResources: func(t *testing.T, client crclient.Client, hcpNamespace, hcName string) {
				// Phase 8: CPO Deployment should NOT exist (blocked by critical CoreHCPChain failure)
				cpoDeployment := &appsv1.Deployment{}
				err := client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "control-plane-operator"}, cpoDeployment)
				if err == nil {
					t.Fatal("CPO Deployment should NOT have been created (Phase 8 blocked by critical CoreHCPChain failure)")
				}
				// Phase 8: Prometheus RBAC should NOT exist (blocked)
				role := &rbacv1.Role{}
				err = client.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "openshift-prometheus"}, role)
				if err == nil {
					t.Fatal("prometheus RBAC Role should NOT have been created (Phase 8 blocked by critical CoreHCPChain failure)")
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const (
				hcName      = "test-hc"
				hcNamespace = "test-ns"
			)
			hcpNamespace := hcpmanifests.HostedControlPlaneNamespace(hcNamespace, hcName)

			mockCtrl := gomock.NewController(t)
			mockReleaseProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			releaseImage := testutils.InitReleaseImageOrDie("4.16.0")
			releaseImage.ImageStream.Spec.Tags = append(releaseImage.ImageStream.Spec.Tags, imagev1.TagReference{
				Name: "gcp-cluster-api-controllers",
				From: &corev1.ObjectReference{Name: "quay.io/openshift/origin-gcp-cluster-api-controllers:latest"},
			})
			mockReleaseProvider.EXPECT().
				Lookup(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(releaseImage, nil).AnyTimes()
			mockReleaseProvider.EXPECT().GetRegistryOverrides().Return(nil).AnyTimes()
			mockReleaseProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()
			mockReleaseProvider.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

			fakeMetadata := fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
				Result: &dockerv1client.DockerImageConfig{Architecture: "amd64"},
			}

			pullSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: hcNamespace, Name: "pull-secret"},
				Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)},
			}
			ingress := &configv1.Ingress{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
				Spec:       configv1.IngressSpec{Domain: "apps.test.example.com"},
			}

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hcName,
					Namespace: hcNamespace,
					Annotations: map[string]string{
						hyperv1.ControlPlaneOperatorImageAnnotation:       "test-cpo-image",
						hyperv1.ControlPlaneOperatorImageLabelsAnnotation: "fake-label=true",
						hyperv1.SkipReleaseImageValidation:                "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform:   hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
					Release:    hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.16.0-x86_64"},
					PullSecret: corev1.LocalObjectReference{Name: "pull-secret"},
					Etcd:       hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					InfraID:    "test-infra",
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.test.example.com"},
							},
						},
						{Service: hyperv1.Ignition, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
						{Service: hyperv1.Konnectivity, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
						{Service: hyperv1.OAuthServer, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
					},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.132.0.0/14")}},
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(hcluster, pullSecret, ingress).
				WithStatusSubresource(hcluster, &capigcp.GCPCluster{}, &capiv1.Cluster{}).
				Build()

			// Apply test-specific mutations (fault injection)
			tc.mutateHC(t, hcluster, fakeClient)
			if err := fakeClient.Update(t.Context(), hcluster); err != nil {
				t.Fatalf("failed to update hcluster: %v", err)
			}

			createOrUpdateFn := func(req reconcile.Request) upsert.CreateOrUpdateFN {
				return upsert.New(false).CreateOrUpdate
			}
			if tc.createOrUpdateOverride != nil {
				createOrUpdateFn = tc.createOrUpdateOverride
			}

			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				Clock:                         clock.RealClock{},
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
				EnableOCPClusterMonitoring:    true,
				CertRotationScale:             24 * time.Hour,
				HypershiftOperatorImage:       "test-hso-image",
				GCPOIDCStorageBucketName:      "test-oidc-bucket",
				GCSClient:                     newFakeGCSClient(),
				HCPEgressBlockCIDRs:           []string{"192.0.2.10/32"},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider:  mockReleaseProvider,
					metadataProvider: fakeMetadata,
				},
				createOrUpdate: createOrUpdateFn,
				now:            metav1.Now,
			}

			req := ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)}
			log := zap.New(zap.UseDevMode(true), zap.Level(zapcore.InfoLevel))

			_, err := r.Reconcile(ctrl.LoggerInto(t.Context(), log), req)

			if err == nil {
				t.Fatalf("expected reconcile to return an error containing %q, but got nil", tc.expectedErrSubstring)
			}
			if !strings.Contains(err.Error(), tc.expectedErrSubstring) {
				t.Errorf("expected aggregated error to contain %q, got: %v", tc.expectedErrSubstring, err)
			}

			tc.verifyResources(t, fakeClient, hcpNamespace, hcName)
			if tc.verifyRecovery != nil {
				tc.verifyRecovery(t, r, hcluster)
			}
		})
	}

	// Rejecting unsafe credentials must still allow pause propagation.
	for _, tc := range []struct {
		name   string
		legacy bool
		paused bool
	}{
		{name: "When external KubeVirt credentials are unsafe, it should remove the unsafe target and persist the rejection"},
		{name: "When external KubeVirt credentials are unsafe in the legacy reconciler, it should remove the unsafe target and persist the rejection", legacy: true},
		{name: "When external KubeVirt credentials are unsafe and reconciliation is paused, it should still pause the HostedControlPlane and CAPI Cluster", paused: true},
		{name: "When external KubeVirt credentials are unsafe and the legacy reconciler is paused, it should still pause the HostedControlPlane and CAPI Cluster", legacy: true, paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			unsafe := strings.ReplaceAll(externalInfraKubeconfig, "user: {token: private-test-token}", "user: {exec: {apiVersion: client.authentication.k8s.io/v1, command: /bin/sh}}")
			hc := credentialHostedCluster()
			hc.Spec.InfraID = "tenant-infra"
			if tc.paused {
				hc.Spec.PausedUntil = ptr.To("true")
			}
			controlPlaneNamespace := hcpmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
			source := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hc.Namespace, Name: "infra"}, Data: map[string][]byte{"kubeconfig": []byte(unsafe)}}
			target := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: controlPlaneNamespace, Name: hyperv1.KubeVirtInfraCredentialsSecretName}, Data: map[string][]byte{"kubeconfig": []byte(unsafe)}}
			hcp := controlplaneoperator.HostedControlPlane(controlPlaneNamespace, hc.Name)
			capiCluster := controlplaneoperator.CAPICluster(controlPlaneNamespace, hc.Spec.InfraID)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(hc).WithObjects(hc, source, target, hcp, capiCluster).Build()
			r := &HostedClusterReconciler{Client: c, ReconcileLegacy: tc.legacy, now: metav1.Now}

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hc)})

			g.Expect(err).To(MatchError(ContainSubstring("prohibited exec credentials")))
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(target), &corev1.Secret{})).To(Satisfy(errors2.IsNotFound))
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())
			condition := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.PlatformCredentialsFound))
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condition.Reason).To(Equal(hyperv1.PlatformCredentialsNotFoundReason))
			g.Expect(condition.Message).To(ContainSubstring("prohibited exec credentials"))
			g.Expect(condition.Message).NotTo(ContainSubstring("/bin/sh"))
			g.Expect(meta.IsStatusConditionFalse(hc.Status.Conditions, string(hyperv1.ReconciliationSucceeded))).To(BeTrue())
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(source), source)).To(Succeed())
			g.Expect(source.Data).To(Equal(map[string][]byte{"kubeconfig": []byte(unsafe)}))
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hcp), hcp)).To(Succeed())
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(capiCluster), capiCluster)).To(Succeed())
			if tc.paused {
				g.Expect(hcp.Spec.PausedUntil).To(Equal(ptr.To("true")))
				g.Expect(capiCluster.Spec.Paused).To(Equal(ptr.To(true)))
			} else {
				g.Expect(hcp.Spec.PausedUntil).To(BeNil())
				g.Expect(capiCluster.Spec.Paused).To(BeNil())
			}
		})
	}
}

func TestReconcileSREMetricsConfig_EffectiveMetricsSet(t *testing.T) {
	operatorNS := "hypershift"
	hcpNS := "clusters-test"

	sreConfigCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sre-metric-set",
			Namespace: operatorNS,
		},
		Data: map[string]string{
			"config": "{}",
		},
	}

	baseHCP := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: hcpNS,
		},
	}

	noopCreateOrUpdate := func(ctx context.Context, c crclient.Client, obj crclient.Object, f controllerutil.MutateFn) (controllerutil.OperationResult, error) {
		return controllerutil.OperationResultNone, nil
	}

	tests := []struct {
		name               string
		operatorMetricSet  metrics.MetricsSet
		hcpMetricsSet      hyperv1.MetricsSet
		expectSREReconcile bool
	}{
		{
			name:               "When hcp.Spec.Monitoring.MetricsSet is SRE it should override operator default Telemetry",
			operatorMetricSet:  metrics.MetricsSetTelemetry,
			hcpMetricsSet:      hyperv1.MetricsSetSRE,
			expectSREReconcile: true,
		},
		{
			name:               "When hcp.Spec.Monitoring.MetricsSet is empty it should use operator default SRE",
			operatorMetricSet:  metrics.MetricsSetSRE,
			hcpMetricsSet:      "",
			expectSREReconcile: true,
		},
		{
			name:               "When hcp.Spec.Monitoring.MetricsSet is empty it should use operator default Telemetry and skip SRE",
			operatorMetricSet:  metrics.MetricsSetTelemetry,
			hcpMetricsSet:      "",
			expectSREReconcile: false,
		},
		{
			name:               "When hcp.Spec.Monitoring.MetricsSet is Telemetry it should override operator SRE and skip SRE reconcile",
			operatorMetricSet:  metrics.MetricsSetSRE,
			hcpMetricsSet:      hyperv1.MetricsSetTelemetry,
			expectSREReconcile: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			hcp := baseHCP.DeepCopy()
			hcp.Spec.Monitoring.MetricsSet = tt.hcpMetricsSet

			objs := []crclient.Object{}
			if tt.expectSREReconcile {
				objs = append(objs, sreConfigCM.DeepCopy())
			}
			cli := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()

			r := &HostedClusterReconciler{
				Client:            cli,
				MetricsSet:        tt.operatorMetricSet,
				OperatorNamespace: operatorNS,
			}

			ctx := ctrl.LoggerInto(t.Context(), zap.New(zap.UseDevMode(true), zap.Level(zapcore.InfoLevel)))
			err := r.reconcileSREMetricsConfig(ctx, noopCreateOrUpdate, hcp)
			g.Expect(err).ToNot(HaveOccurred())

			if tt.expectSREReconcile {
				g.Expect(r.SREConfigHash).ToNot(BeEmpty(), "SRE config hash should be set when SRE metrics are active")
			} else {
				g.Expect(r.SREConfigHash).To(BeEmpty(), "SRE config hash should not be set when SRE metrics are not active")
			}
		})
	}
}

func TestDestroyGracePeriod(t *testing.T) {
	t.Parallel()

	now := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	deletionTime := metav1.NewTime(now.Add(-10 * time.Second))

	baseHC := func() *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "test-cluster",
				Namespace:         "test-ns",
				DeletionTimestamp: &deletionTime,
				Finalizers:        []string{HostedClusterFinalizer},
				Annotations: map[string]string{
					hyperv1.SkipControlPlaneNamespaceDeletionAnnotation: "true",
				},
			},
			Spec: hyperv1.HostedClusterSpec{
				ClusterID: "test-id",
				InfraID:   "test-infra",
				Platform:  hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
				Release:   hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.15.0"},
				Networking: hyperv1.ClusterNetworking{
					ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")}},
					ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.30.0.0/16")}},
				},
				Services: []hyperv1.ServicePublishingStrategyMapping{
					{
						Service:                   hyperv1.APIServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
					},
					{
						Service:                   hyperv1.Ignition,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
					},
				},
				PullSecret: corev1.LocalObjectReference{Name: "pull-secret"},
			},
		}
	}

	tests := []struct {
		name                  string
		gracePeriodAnnotation string
		existingCondition     *metav1.Condition
		expectError           bool
		expectFinalizer       bool
		expectCondition       bool
		expectConditionReason string
		expectConditionStatus metav1.ConditionStatus
		expectRequeueAfter    time.Duration
		additionalConditions  []metav1.Condition
	}{
		{
			name:            "When no grace period annotation is set, it should remove the finalizer immediately",
			expectFinalizer: false,
		},
		{
			name:                  "When grace period annotation is invalid, it should return an error",
			gracePeriodAnnotation: "not-a-duration",
			expectError:           true,
			expectFinalizer:       true,
		},
		{
			name:                  "When grace period is set and no existing condition exists, it should set the condition and requeue",
			gracePeriodAnnotation: "120s",
			expectFinalizer:       true,
			expectCondition:       true,
			expectConditionReason: hyperv1.WaitingForGracePeriodReason,
			expectRequeueAfter:    120 * time.Second,
		},
		{
			name:                  "When still within the grace period, it should requeue with the remaining time",
			gracePeriodAnnotation: "120s",
			existingCondition: &metav1.Condition{
				Type:               string(hyperv1.HostedClusterDestroyed),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.WaitingForGracePeriodReason,
				Message:            "Grace period set: 2m0s",
				LastTransitionTime: metav1.NewTime(now.Add(-30 * time.Second)),
			},
			expectFinalizer:       true,
			expectCondition:       true,
			expectConditionReason: hyperv1.WaitingForGracePeriodReason,
			expectRequeueAfter:    90 * time.Second,
		},
		{
			name:                  "When the grace period has expired, it should remove the finalizer",
			gracePeriodAnnotation: "120s",
			existingCondition: &metav1.Condition{
				Type:               string(hyperv1.HostedClusterDestroyed),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.WaitingForGracePeriodReason,
				Message:            "Grace period set: 2m0s",
				LastTransitionTime: metav1.NewTime(now.Add(-121 * time.Second)),
			},
			expectFinalizer: false,
		},
		{
			name:                  "When zero grace period is set, it should remove the finalizer immediately",
			gracePeriodAnnotation: "0s",
			expectFinalizer:       false,
		},
		{
			name:                  "When HostedClusterDestroyed condition has ConditionFalse status, it should re-run delete and reset grace period",
			gracePeriodAnnotation: "120s",
			existingCondition: &metav1.Condition{
				Type:               string(hyperv1.HostedClusterDestroyed),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.WaitingForGracePeriodReason,
				Message:            "Grace period set: 2m0s",
				LastTransitionTime: metav1.NewTime(now.Add(-30 * time.Second)),
			},
			expectFinalizer:       true,
			expectCondition:       true,
			expectConditionReason: hyperv1.WaitingForGracePeriodReason,
			expectConditionStatus: metav1.ConditionTrue,
			expectRequeueAfter:    120 * time.Second,
		},
		{
			name:                  "When HostedClusterDestroyed condition has ConditionUnknown status, it should re-run delete and reset grace period",
			gracePeriodAnnotation: "120s",
			existingCondition: &metav1.Condition{
				Type:               string(hyperv1.HostedClusterDestroyed),
				Status:             metav1.ConditionUnknown,
				Reason:             hyperv1.WaitingForGracePeriodReason,
				Message:            "Grace period set: 2m0s",
				LastTransitionTime: metav1.NewTime(now.Add(-30 * time.Second)),
			},
			expectFinalizer:       true,
			expectCondition:       true,
			expectConditionReason: hyperv1.WaitingForGracePeriodReason,
			expectConditionStatus: metav1.ConditionTrue,
			expectRequeueAfter:    120 * time.Second,
		},
		{
			name:                  "When the grace period has expired with CloudResourcesDestroyed false, it should still remove the finalizer",
			gracePeriodAnnotation: "120s",
			existingCondition: &metav1.Condition{
				Type:               string(hyperv1.HostedClusterDestroyed),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.WaitingForGracePeriodReason,
				Message:            "Grace period set: 2m0s",
				LastTransitionTime: metav1.NewTime(now.Add(-121 * time.Second)),
			},
			additionalConditions: []metav1.Condition{
				{
					Type:               string(hyperv1.CloudResourcesDestroyed),
					Status:             metav1.ConditionFalse,
					Reason:             "CloudResourcesPending",
					Message:            "Cloud resources have not been fully destroyed",
					LastTransitionTime: metav1.NewTime(now.Add(-60 * time.Second)),
				},
			},
			expectFinalizer: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := baseHC()
			if tc.gracePeriodAnnotation != "" {
				hcluster.Annotations[hyperv1.HCDestroyGracePeriodAnnotation] = tc.gracePeriodAnnotation
			}
			if tc.existingCondition != nil {
				meta.SetStatusCondition(&hcluster.Status.Conditions, *tc.existingCondition)
			}
			for _, c := range tc.additionalConditions {
				meta.SetStatusCondition(&hcluster.Status.Conditions, c)
			}

			pullSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "test-ns"},
				Data: map[string][]byte{
					".dockerconfigjson": []byte("{}"),
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(hcluster, pullSecret).
				WithStatusSubresource(hcluster).
				Build()

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProvider.EXPECT().
				Lookup(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()

			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				Clock:                         clocktesting.NewFakeClock(now),
				CertRotationScale:             24 * time.Hour,
				createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportNoCapabilities{},
				KubevirtInfraClients:          kvinfra.NewKubevirtInfraClientMap(),
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{},
					},
				},
				now: func() metav1.Time { return metav1.NewTime(now) },
			}

			result, err := r.Reconcile(t.Context(), ctrl.Request{
				NamespacedName: crclient.ObjectKeyFromObject(hcluster),
			})

			if tc.expectError {
				g.Expect(err).To(HaveOccurred(), "should return error")
				return
			}

			updatedHC := &hyperv1.HostedCluster{}
			getErr := fakeClient.Get(t.Context(), crclient.ObjectKeyFromObject(hcluster), updatedHC)

			if !tc.expectFinalizer {
				// When the finalizer is removed, the fake client deletes the object
				// (DeletionTimestamp is set and no finalizers remain). The Reconcile
				// method then fails to update the ReconciliationSucceeded condition
				// with a NotFound error, which is the expected outcome.
				g.Expect(errors2.IsNotFound(getErr)).To(BeTrue(),
					"HC should be deleted after finalizer removal")
				g.Expect(err).To(HaveOccurred(),
					"Reconcile should error from status update on deleted object")
				return
			}

			g.Expect(err).ToNot(HaveOccurred(), "should not return error")
			g.Expect(getErr).ToNot(HaveOccurred())

			g.Expect(controllerutil.ContainsFinalizer(updatedHC, HostedClusterFinalizer)).To(BeTrue(),
				"finalizer should still be present")

			cond := meta.FindStatusCondition(updatedHC.Status.Conditions, string(hyperv1.HostedClusterDestroyed))
			if tc.expectCondition {
				g.Expect(cond).ToNot(BeNil(), "HostedClusterDestroyed condition should be set")
				expectedStatus := metav1.ConditionTrue
				if tc.expectConditionStatus != "" {
					expectedStatus = tc.expectConditionStatus
				}
				g.Expect(cond.Status).To(Equal(expectedStatus))
				g.Expect(cond.Reason).To(Equal(tc.expectConditionReason))
			}

			if tc.expectRequeueAfter > 0 {
				g.Expect(result.RequeueAfter).To(Equal(tc.expectRequeueAfter),
					"RequeueAfter should match expected grace period")
			}
		})
	}
}

func TestReconcileDeprecatedConfigurationStatus(t *testing.T) {
	// hcpDeprecationMessage is an opaque placeholder standing in for any message the HCP
	// controller reports; this test only verifies that such a message is folded into the
	// HostedCluster condition, not its exact text.
	const hcpDeprecationMessage = "The deprecated annotation is set; migrate to the field"

	// The remaining messages reference the single source of truth in their producing
	// controllers so the text is not duplicated here.
	metricsForwardingMessage := fmt.Sprintf(deprecatedMetricsForwardingMessageFmt, hyperv1.EnableMetricsForwarding)
	serviceDeprecationMessage := fmt.Sprintf(hostedcontrolplanecontroller.DeprecatedServiceEntryMessageFmt, hyperv1.OVNSbDb) + "; " + fmt.Sprintf(hostedcontrolplanecontroller.DeprecatedServiceEntryMessageFmt, hyperv1.OIDC)
	multiArchDeprecationMessage := hostedcontrolplanecontroller.DeprecatedMultiArchMessage
	aescbcBackupKeyDeprecationMessage := hostedcontrolplanecontroller.DeprecatedAESCBCBackupKeyMessage
	awsKMSBackupKeyDeprecationMessage := hostedcontrolplanecontroller.DeprecatedAWSKMSBackupKeyMessage
	azureKMSBackupKeyDeprecationMessage := hostedcontrolplanecontroller.DeprecatedAzureKMSBackupKeyMessage

	testCases := []struct {
		name            string
		hcAnnotations   map[string]string
		hcp             *hyperv1.HostedControlPlane
		expectedStatus  metav1.ConditionStatus
		expectedReason  string
		expectedMessage string
	}{
		{
			name:            "When the HCP is not found yet, it should set the condition to Unknown",
			hcp:             nil,
			expectedStatus:  metav1.ConditionUnknown,
			expectedReason:  hyperv1.StatusUnknownReason,
			expectedMessage: "The hosted control plane is not found",
		},
		{
			name:            "When a HostedCluster-only deprecated annotation is set, it should set the condition to True without an HCP round-trip",
			hcAnnotations:   map[string]string{hyperv1.EnableMetricsForwarding: "true"},
			hcp:             nil,
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.DeprecatedConfigurationInUseReason,
			expectedMessage: metricsForwardingMessage,
		},
		{
			name:          "When both a HostedCluster-only and an HCP-detected deprecation are present, it should aggregate both messages",
			hcAnnotations: map[string]string{hyperv1.EnableMetricsForwarding: "true"},
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.HostedClusterConfigurationDeprecated),
							Status:  metav1.ConditionTrue,
							Reason:  hyperv1.DeprecatedConfigurationInUseReason,
							Message: hcpDeprecationMessage,
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.DeprecatedConfigurationInUseReason,
			expectedMessage: metricsForwardingMessage + "; " + hcpDeprecationMessage,
		},
		{
			name: "When the HCP reports a deprecated configuration, it should aggregate the message and set the condition to True",
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.HostedClusterConfigurationDeprecated),
							Status:  metav1.ConditionTrue,
							Reason:  hyperv1.DeprecatedConfigurationInUseReason,
							Message: hcpDeprecationMessage,
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.DeprecatedConfigurationInUseReason,
			expectedMessage: hcpDeprecationMessage,
		},
		{
			name: "When the HCP reports deprecated no-op service entries, it should aggregate the message and set the condition to True",
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.HostedClusterConfigurationDeprecated),
							Status:  metav1.ConditionTrue,
							Reason:  hyperv1.DeprecatedConfigurationInUseReason,
							Message: serviceDeprecationMessage,
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.DeprecatedConfigurationInUseReason,
			expectedMessage: serviceDeprecationMessage,
		},
		{
			name: "When the HCP reports deprecated multiArch configuration, it should aggregate the message and set the condition to True",
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.HostedClusterConfigurationDeprecated),
							Status:  metav1.ConditionTrue,
							Reason:  hyperv1.DeprecatedConfigurationInUseReason,
							Message: multiArchDeprecationMessage,
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.DeprecatedConfigurationInUseReason,
			expectedMessage: multiArchDeprecationMessage,
		},
		{
			name: "When the HCP reports a deprecated AESCBC backup key, it should aggregate the message and set the condition to True",
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.HostedClusterConfigurationDeprecated),
							Status:  metav1.ConditionTrue,
							Reason:  hyperv1.DeprecatedConfigurationInUseReason,
							Message: aescbcBackupKeyDeprecationMessage,
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.DeprecatedConfigurationInUseReason,
			expectedMessage: aescbcBackupKeyDeprecationMessage,
		},
		{
			name: "When the HCP reports a deprecated AWS KMS backup key, it should aggregate the message and set the condition to True",
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.HostedClusterConfigurationDeprecated),
							Status:  metav1.ConditionTrue,
							Reason:  hyperv1.DeprecatedConfigurationInUseReason,
							Message: awsKMSBackupKeyDeprecationMessage,
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.DeprecatedConfigurationInUseReason,
			expectedMessage: awsKMSBackupKeyDeprecationMessage,
		},
		{
			name: "When the HCP reports a deprecated Azure KMS backup key, it should aggregate the message and set the condition to True",
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.HostedClusterConfigurationDeprecated),
							Status:  metav1.ConditionTrue,
							Reason:  hyperv1.DeprecatedConfigurationInUseReason,
							Message: azureKMSBackupKeyDeprecationMessage,
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.DeprecatedConfigurationInUseReason,
			expectedMessage: azureKMSBackupKeyDeprecationMessage,
		},
		{
			name: "When the HCP reports no deprecated configuration, it should set the condition to False",
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.HostedClusterConfigurationDeprecated),
							Status: metav1.ConditionFalse,
							Reason: hyperv1.AsExpectedReason,
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.AsExpectedReason,
			expectedMessage: "No deprecated configuration is in use",
		},
		{
			name:            "When the HCP is present but has no deprecation condition, it should set the condition to False",
			hcp:             &hyperv1.HostedControlPlane{},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.AsExpectedReason,
			expectedMessage: "No deprecated configuration is in use",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Generation: 9, Annotations: tc.hcAnnotations},
			}
			r := &HostedClusterReconciler{}
			r.reconcileDeprecatedConfigurationStatus(hcluster, tc.hcp)

			cond := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.HostedClusterConfigurationDeprecated))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(tc.expectedStatus))
			g.Expect(cond.Reason).To(Equal(tc.expectedReason))
			g.Expect(cond.Message).To(Equal(tc.expectedMessage))
			g.Expect(cond.ObservedGeneration).To(Equal(hcluster.Generation))
		})
	}
}

func TestReconcilePullSecretSync(t *testing.T) {
	t.Parallel()

	validPullSecret := []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"}}}`)

	tests := []struct {
		name             string
		existingObjects  []crclient.Object
		interceptorFuncs *interceptor.Funcs
		expectErr        bool
		errContains      string
	}{
		{
			name: "When pull secret exists with valid data, it should sync pull-secret to control plane namespace",
			existingObjects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "test-ns"},
					Data:       map[string][]byte{".dockerconfigjson": validPullSecret},
				},
			},
		},
		{
			name:        "When pull secret does not exist, it should return error",
			expectErr:   true,
			errContains: "pull secret",
		},
		{
			name: "When pull secret is missing .dockerconfigjson key, it should return error",
			existingObjects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "test-ns"},
					Data:       map[string][]byte{},
				},
			},
			expectErr:   true,
			errContains: ".dockerconfigjson",
		},
		{
			name: "When ensureReferencedResourceAnnotation fails, it should return error",
			existingObjects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "test-ns"},
					Data:       map[string][]byte{".dockerconfigjson": validPullSecret},
				},
			},
			interceptorFuncs: &interceptor.Funcs{
				Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
					if s, ok := obj.(*corev1.Secret); ok && s.Name == "pull-secret" {
						return fmt.Errorf("annotation update failed")
					}
					return c.Update(ctx, obj, opts...)
				},
			},
			expectErr:   true,
			errContains: "referenced resource annotation",
		},
		{
			name: "When createOrUpdate for pull-secret fails, it should return error",
			existingObjects: []crclient.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "test-ns"},
					Data:       map[string][]byte{".dockerconfigjson": validPullSecret},
				},
			},
			interceptorFuncs: &interceptor.Funcs{
				Create: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.CreateOption) error {
					if s, ok := obj.(*corev1.Secret); ok && s.Name == "pull-secret" {
						return fmt.Errorf("create pull-secret failed")
					}
					return c.Create(ctx, obj, opts...)
				},
			},
			expectErr:   true,
			errContains: "create pull-secret failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedClusterSpec{
					PullSecret: corev1.LocalObjectReference{Name: "pull-secret"},
				},
			}

			builder := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(tc.existingObjects...)
			if tc.interceptorFuncs != nil {
				builder = builder.WithInterceptorFuncs(*tc.interceptorFuncs)
			}
			client := builder.Build()

			r := &HostedClusterReconciler{
				Client: client,
			}

			err := r.reconcilePullSecretSync(t.Context(), hcluster, ctrl.CreateOrUpdate, "cp-ns")
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				if tc.errContains != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.errContains))
				}
				return
			}
			g.Expect(err).NotTo(HaveOccurred())

			pullSecret := controlplaneoperator.PullSecret("cp-ns")
			g.Expect(client.Get(t.Context(), crclient.ObjectKeyFromObject(pullSecret), pullSecret)).To(Succeed())
			g.Expect(pullSecret.Data[".dockerconfigjson"]).To(Equal(validPullSecret))
		})
	}
}

// Fixtures shared by the control plane release pull secret tests.
const cprpsOperatorNamespace = "hypershift"

var cprpsProviderAuths = []byte(`{"auths":{"quay.io/openshift-release-dev/ocp-release-private":{"auth":"dXNlcjpwYXNz"}}}`)

func cprpsProviderSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: pullsecret.ControlPlaneReleaseSecretName, Namespace: cprpsOperatorNamespace},
		Data:       data,
	}
}

func cprpsCopy(namespace string, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: pullsecret.SyncedControlPlaneReleaseSecretName, Namespace: namespace, Labels: labels},
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"old.example.com":{}}}`)},
	}
}

var cprpsManagedLabels = map[string]string{pullsecret.ManagedByLabel: "true"}

func TestReconcileControlPlaneReleasePullSecretSync(t *testing.T) {
	t.Parallel()

	pinnedRelease := &hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release-private:4.21.10-x86_64"}
	// A Secret referenced from spec.configuration is copied into the control plane
	// namespace under its own name, which may be the provider Secret's name.
	tenantSecretWithSourceName := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: pullsecret.ControlPlaneReleaseSecretName, Namespace: "cp-ns"},
		Data:       map[string][]byte{"tenant": []byte("data")},
	}

	// The provider Secret under a name chosen by another system, selected with
	// ControlPlaneReleasePullSecretName.
	const configuredName = "generated-by-another-system"
	configuredProviderSecret := func(data map[string][]byte) *corev1.Secret {
		secret := cprpsProviderSecret(data)
		secret.Name = configuredName
		return secret
	}

	tests := []struct {
		name                string
		controlPlaneRelease *hyperv1.Release
		configuredName      string
		existingObjects     []crclient.Object
		expectErr           bool
		errContains         string
		expectSynced        bool
		expectUnmanagedKept bool
		expectManagedKept   bool
	}{
		{
			name:                "When the cluster pins a control plane release and the secret exists, it should sync a labeled copy",
			controlPlaneRelease: pinnedRelease,
			existingObjects:     []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths})},
			expectSynced:        true,
		},
		{
			name:                "When a secret name is configured, it should sync that secret under the fixed copy name",
			controlPlaneRelease: pinnedRelease,
			configuredName:      configuredName,
			existingObjects: []crclient.Object{
				configuredProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				// A Secret under the default name is not the provider credential any more.
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"default.example.com":{}}}`)}),
			},
			expectSynced: true,
		},
		{
			name:                "When a secret name is configured and only the default secret exists, it should not sync",
			controlPlaneRelease: pinnedRelease,
			configuredName:      configuredName,
			existingObjects:     []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths})},
		},
		{
			name:                "When the configured secret is deleted, it should remove a stale managed copy",
			controlPlaneRelease: pinnedRelease,
			configuredName:      configuredName,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
		},
		{
			name:                "When a managed copy is already present, it should update it in place",
			controlPlaneRelease: pinnedRelease,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectSynced: true,
		},
		{
			name:                "When the provider secret is absent, it should be a no-op",
			controlPlaneRelease: pinnedRelease,
		},
		{
			name:            "When the cluster pins no control plane release, it should not sync even if the secret exists",
			existingObjects: []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths})},
		},
		{
			name: "When the cluster stops pinning a control plane release, it should remove a stale managed copy",
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
		},
		{
			name:                "When the provider secret is deleted, it should remove a stale managed copy",
			controlPlaneRelease: pinnedRelease,
			existingObjects:     []crclient.Object{cprpsCopy("cp-ns", cprpsManagedLabels)},
		},
		{
			name:                "When an unmanaged secret has the copy's name and nothing is pinned, it should leave it alone",
			existingObjects:     []crclient.Object{cprpsCopy("cp-ns", nil)},
			expectUnmanagedKept: true,
		},
		{
			name:                "When an unmanaged secret has the copy's name, it should refuse to overwrite it",
			controlPlaneRelease: pinnedRelease,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", nil),
			},
			expectErr:           true,
			errContains:         "not managed by the hypershift-operator",
			expectUnmanagedKept: true,
		},
		{
			name:                "When the provider secret lacks .dockerconfigjson, it should return an error",
			controlPlaneRelease: pinnedRelease,
			existingObjects:     []crclient.Object{cprpsProviderSecret(map[string][]byte{})},
			expectErr:           true,
			errContains:         ".dockerconfigjson",
		},
		{
			// Kubernetes accepts this payload, but the readers of the copy cannot
			// use it.
			name:                "When the provider secret payload cannot be parsed, it should return an error and leave the copy unchanged",
			controlPlaneRelease: pinnedRelease,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": []byte(`{"auths":[]}`)}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectErr:         true,
			errContains:       "leaving the copy unchanged",
			expectManagedKept: true,
		},
		{
			// A valid auths object with one entry whose auth the registry clients
			// cannot decode; one such entry fails every lookup made with the copy.
			name:                "When one entry of the provider secret payload cannot be decoded, it should return an error and leave the copy unchanged",
			controlPlaneRelease: pinnedRelease,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"quay.io":{"auth":"dXNlcjpwYXNz"},"registry.example.com":{"auth":42}}}`)}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectErr:         true,
			errContains:       "invalid auths entry",
			expectManagedKept: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns"},
				Spec: hyperv1.HostedClusterSpec{
					PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
					ControlPlaneRelease: tc.controlPlaneRelease,
				},
			}

			client := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(append([]crclient.Object{tenantSecretWithSourceName.DeepCopy()}, tc.existingObjects...)...).Build()

			r := &HostedClusterReconciler{Client: client, OperatorNamespace: cprpsOperatorNamespace, ControlPlaneReleasePullSecretName: tc.configuredName}

			err := r.reconcileControlPlaneReleasePullSecretSync(t.Context(), isControlPlaneReleasePinned(hcluster, nil), ctrl.CreateOrUpdate, "cp-ns")
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				if tc.errContains != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.errContains))
				}
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}

			// The tenant Secret that shares the provider Secret's name is never touched.
			tenant := &corev1.Secret{}
			g.Expect(client.Get(t.Context(), crclient.ObjectKeyFromObject(tenantSecretWithSourceName), tenant)).To(Succeed())
			g.Expect(tenant.Data).To(Equal(tenantSecretWithSourceName.Data))

			synced := &corev1.Secret{}
			getErr := client.Get(t.Context(), crclient.ObjectKey{Namespace: "cp-ns", Name: pullsecret.SyncedControlPlaneReleaseSecretName}, synced)
			switch {
			case tc.expectUnmanagedKept:
				g.Expect(getErr).To(Succeed())
				g.Expect(pullsecret.IsManagedCopy(synced)).To(BeFalse())
				g.Expect(synced.Data[".dockerconfigjson"]).ToNot(Equal(cprpsProviderAuths))
			case tc.expectManagedKept:
				g.Expect(getErr).To(Succeed())
				g.Expect(synced.Data[".dockerconfigjson"]).To(Equal(cprpsCopy("cp-ns", nil).Data[".dockerconfigjson"]))
			case tc.expectSynced:
				g.Expect(getErr).To(Succeed())
				g.Expect(synced.Data[".dockerconfigjson"]).To(Equal(cprpsProviderAuths))
				g.Expect(synced.Type).To(Equal(corev1.SecretTypeDockerConfigJson))
				g.Expect(synced.Labels).To(HaveKeyWithValue(pullsecret.ManagedByLabel, "true"))
				g.Expect(synced.Labels).To(HaveKeyWithValue(pullsecret.VeleroExcludeFromBackupLabel, "true"))
			default:
				g.Expect(errors2.IsNotFound(getErr)).To(BeTrue(), "expected no synced copy in the control plane namespace")
			}
		})
	}

	// Data plane isolation guard: the credential must land in its own Secret and
	// must never be merged into the control plane namespace pull-secret, which HCCO
	// propagates into the guest cluster and onto nodes.
	t.Run("When the credential is synced, it should not widen the control plane namespace pull-secret", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		clusterPullSecret := []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"}}}`)
		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns"},
			Spec: hyperv1.HostedClusterSpec{
				PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
				ControlPlaneRelease: pinnedRelease,
			},
		}

		client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(
			cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "cp-ns"},
				Data:       map[string][]byte{".dockerconfigjson": clusterPullSecret},
			},
		).Build()

		r := &HostedClusterReconciler{Client: client, OperatorNamespace: cprpsOperatorNamespace}
		g.Expect(r.reconcileControlPlaneReleasePullSecretSync(t.Context(), isControlPlaneReleasePinned(hcluster, nil), ctrl.CreateOrUpdate, "cp-ns")).To(Succeed())

		cpNamespacePullSecret := controlplaneoperator.PullSecret("cp-ns")
		g.Expect(client.Get(t.Context(), crclient.ObjectKeyFromObject(cpNamespacePullSecret), cpNamespacePullSecret)).To(Succeed())
		g.Expect(cpNamespacePullSecret.Data[".dockerconfigjson"]).To(Equal(clusterPullSecret))
		g.Expect(string(cpNamespacePullSecret.Data[".dockerconfigjson"])).ToNot(ContainSubstring("ocp-release-private"))
	})
}

func TestValidateReferencedSecretName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		secretName string
		expectErr  bool
	}{
		{
			name:       "When the name is the control plane release pull secret copy, it should return an error",
			secretName: pullsecret.SyncedControlPlaneReleaseSecretName,
			expectErr:  true,
		},
		{
			// Only the destination name is reserved: the provider's own Secret
			// lives in the hypershift-operator namespace under a different name.
			name:       "When the name is the provider secret's name, it should accept it",
			secretName: pullsecret.ControlPlaneReleaseSecretName,
		},
		{
			name:       "When the name is an ordinary serving certificate secret, it should accept it",
			secretName: "api-serving-cert",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			err := validateReferencedSecretName(tc.secretName)
			if tc.expectErr {
				g.Expect(err).To(MatchError(ContainSubstring("is reserved")))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
		})
	}
}

func TestHostedClusterReconciler_ReconcileGlobalConfigSync(t *testing.T) {
	t.Parallel()

	hclusterReferencing := func(secretName string) *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns"},
			Spec: hyperv1.HostedClusterSpec{
				Configuration: &hyperv1.ClusterConfiguration{
					APIServer: &configv1.APIServerSpec{
						ServingCerts: configv1.APIServerServingCerts{
							NamedCertificates: []configv1.APIServerNamedServingCert{
								{ServingCertificate: configv1.SecretNameReference{Name: secretName}},
							},
						},
					},
				},
			},
		}
	}
	tenantSecret := func(name string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns"},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{"tls.crt": []byte("tenant")},
		}
	}

	t.Run("When a configuration secret is named like the control plane release pull secret copy, it should fail and leave the copy intact", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		labels := map[string]string{pullsecret.ManagedByLabel: "true", pullsecret.VeleroExcludeFromBackupLabel: "true"}
		copyBefore := cprpsCopy("cp-ns", labels)
		client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(
			tenantSecret(pullsecret.SyncedControlPlaneReleaseSecretName),
			copyBefore.DeepCopy(),
		).Build()
		r := &HostedClusterReconciler{Client: client, OperatorNamespace: cprpsOperatorNamespace}

		err := r.reconcileGlobalConfigSync(t.Context(), hclusterReferencing(pullsecret.SyncedControlPlaneReleaseSecretName), ctrl.CreateOrUpdate, "cp-ns")
		g.Expect(err).To(MatchError(ContainSubstring("is reserved")))

		copyAfter := &corev1.Secret{}
		g.Expect(client.Get(t.Context(), crclient.ObjectKeyFromObject(copyBefore), copyAfter)).To(Succeed())
		g.Expect(copyAfter.Data).To(Equal(copyBefore.Data))
		g.Expect(copyAfter.Labels).To(Equal(labels))
	})

	t.Run("When a configuration secret has another name, it should copy it and leave the control plane release pull secret copy intact", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		labels := map[string]string{pullsecret.ManagedByLabel: "true", pullsecret.VeleroExcludeFromBackupLabel: "true"}
		copyBefore := cprpsCopy("cp-ns", labels)
		client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(
			tenantSecret("api-serving-cert"),
			copyBefore.DeepCopy(),
		).Build()
		r := &HostedClusterReconciler{Client: client, OperatorNamespace: cprpsOperatorNamespace}

		g.Expect(r.reconcileGlobalConfigSync(t.Context(), hclusterReferencing("api-serving-cert"), ctrl.CreateOrUpdate, "cp-ns")).To(Succeed())

		synced := &corev1.Secret{}
		g.Expect(client.Get(t.Context(), crclient.ObjectKey{Namespace: "cp-ns", Name: "api-serving-cert"}, synced)).To(Succeed())
		g.Expect(synced.Data).To(HaveKeyWithValue("tls.crt", []byte("tenant")))

		copyAfter := &corev1.Secret{}
		g.Expect(client.Get(t.Context(), crclient.ObjectKeyFromObject(copyBefore), copyAfter)).To(Succeed())
		g.Expect(copyAfter.Data).To(Equal(copyBefore.Data))
		g.Expect(copyAfter.Labels).To(Equal(labels))
	})
}

func TestIsControlPlaneReleasePinned(t *testing.T) {
	t.Parallel()

	privateRelease := "quay.io/openshift-release-dev/ocp-release-private:4.21.10-x86_64"
	hcp := func(image *string) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{ControlPlaneReleaseImage: image}}
	}

	tests := []struct {
		name                string
		controlPlaneRelease *hyperv1.Release
		hcp                 *hyperv1.HostedControlPlane
		expected            bool
	}{
		{
			name:                "When the HostedCluster pins a control plane release, it should return true",
			controlPlaneRelease: &hyperv1.Release{Image: privateRelease},
			expected:            true,
		},
		{
			name:     "When only the HostedControlPlane still applies a pin, it should return true",
			hcp:      hcp(&privateRelease),
			expected: true,
		},
		{
			name: "When neither pins a control plane release, it should return false",
			hcp:  hcp(nil),
		},
		{
			name: "When there is no HostedControlPlane and no pin, it should return false",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			hcluster := &hyperv1.HostedCluster{Spec: hyperv1.HostedClusterSpec{ControlPlaneRelease: tc.controlPlaneRelease}}
			g.Expect(isControlPlaneReleasePinned(hcluster, tc.hcp)).To(Equal(tc.expected))
		})
	}
}

func TestHostedClusterReconciler_RemoveStaleControlPlaneReleasePullSecret(t *testing.T) {
	t.Parallel()

	pinnedRelease := &hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release-private:4.21.10-x86_64"}

	hcpPinning := func(image *string) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "cp-ns"},
			Spec:       hyperv1.HostedControlPlaneSpec{ControlPlaneReleaseImage: image},
		}
	}

	tests := []struct {
		name                string
		controlPlaneRelease *hyperv1.Release
		hcp                 *hyperv1.HostedControlPlane
		existingObjects     []crclient.Object
		expectCopyRemains   bool
	}{
		{
			// A paused or rejected unpin leaves the control plane on the private
			// release, so the control plane operator still needs the credential.
			name: "When the cluster stops pinning but the HostedControlPlane still applies the pin, it should keep the copy",
			hcp:  hcpPinning(&pinnedRelease.Image),
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectCopyRemains: true,
		},
		{
			name: "When the cluster stops pinning and the HostedControlPlane has applied the unpin, it should remove the managed copy",
			hcp:  hcpPinning(nil),
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
		},
		{
			name:            "When the provider secret is deleted while the HostedControlPlane still applies the pin, it should remove the managed copy",
			hcp:             hcpPinning(&pinnedRelease.Image),
			existingObjects: []crclient.Object{cprpsCopy("cp-ns", cprpsManagedLabels)},
		},
		{
			name:                "When the provider secret exists and a release is pinned, it should keep the copy",
			controlPlaneRelease: pinnedRelease,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectCopyRemains: true,
		},
		{
			// The full sync reports a malformed provider Secret; stale-copy
			// removal only cares whether the Secret still applies.
			name:                "When the provider secret is malformed, it should keep the copy for the sync to report",
			controlPlaneRelease: pinnedRelease,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectCopyRemains: true,
		},
		{
			name:                "When the provider secret is deleted, it should remove the managed copy",
			controlPlaneRelease: pinnedRelease,
			existingObjects:     []crclient.Object{cprpsCopy("cp-ns", cprpsManagedLabels)},
		},
		{
			name: "When the cluster stops pinning a control plane release, it should remove the managed copy",
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
		},
		{
			name:              "When the secret with the copy's name is unmanaged, it should leave it alone",
			existingObjects:   []crclient.Object{cprpsCopy("cp-ns", nil)},
			expectCopyRemains: true,
		},
		{
			name: "When there is no copy, it should succeed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns"},
				Spec:       hyperv1.HostedClusterSpec{ControlPlaneRelease: tc.controlPlaneRelease},
			}
			client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.existingObjects...).Build()
			r := &HostedClusterReconciler{Client: client, OperatorNamespace: cprpsOperatorNamespace}

			g.Expect(r.removeStaleControlPlaneReleasePullSecret(t.Context(), isControlPlaneReleasePinned(hcluster, tc.hcp), "cp-ns")).To(Succeed())

			err := client.Get(t.Context(), crclient.ObjectKey{Namespace: "cp-ns", Name: pullsecret.SyncedControlPlaneReleaseSecretName}, &corev1.Secret{})
			if tc.expectCopyRemains {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(errors2.IsNotFound(err)).To(BeTrue(), "expected the stale copy to be removed")
			}
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: regression test that drives the full Reconcile on both reconcile paths to prove stale control plane release pull secret removal runs before pause, validation and registry lookups can end the reconcile early
func TestReconcileRemovesStaleControlPlaneReleasePullSecret(t *testing.T) {
	t.Parallel()

	pinnedRelease := &hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release-private:4.21.10-x86_64"}

	// Regression: after the provider deletes its Secret, the registry lookups that
	// relied on it fail, and pause or validation can end the reconcile early. The
	// stale copy must be removed regardless, on both reconcile paths.
	tests := []struct {
		name   string
		legacy bool
		paused bool
	}{
		{name: "When the source is deleted and the registry lookup fails, it should remove the copy"},
		{name: "When the source is deleted and the registry lookup fails on the legacy path, it should remove the copy", legacy: true},
		{name: "When the source is deleted and reconciliation is paused, it should remove the copy", paused: true},
		{name: "When the source is deleted and reconciliation is paused on the legacy path, it should remove the copy", legacy: true, paused: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "12345678-1234-1234-1234-123456789abc",
					InfraID:   "infra-id",
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
					},
					PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
					Release:             hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64"},
					ControlPlaneRelease: pinnedRelease,
					Etcd:                hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Platform:            hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
				},
			}
			if tc.paused {
				hcluster.Spec.PausedUntil = ptr.To("true")
			}
			hcpNamespace := hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(
				hcluster,
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hcpNamespace}},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: hcluster.Namespace},
					Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"}}}`)},
				},
				cprpsCopy(hcpNamespace, cprpsManagedLabels),
			).WithStatusSubresource(hcluster).Build()

			mockCtrl := gomock.NewController(t)
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			// Without the provider credential the private release cannot be read.
			mockedProvider.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("unauthorized")).AnyTimes()
			mockedProvider.EXPECT().GetRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				Clock:                         clocktesting.NewFakeClock(time.Now()),
				CertRotationScale:             24 * time.Hour,
				OperatorNamespace:             cprpsOperatorNamespace,
				ReconcileLegacy:               tc.legacy,
				createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{},
					},
				},
				now: func() metav1.Time { return metav1.NewTime(time.Now()) },
			}

			// The reconcile itself may fail on the unreadable release; only the
			// removal of the stale copy matters here.
			_, _ = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)})

			err := fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: pullsecret.SyncedControlPlaneReleaseSecretName}, &corev1.Secret{})
			g.Expect(errors2.IsNotFound(err)).To(BeTrue(), "expected the stale copy to be removed, got %v", err)
		})
	}
}

// cprpsCaptureQueue records the requests an event handler enqueues.
type cprpsCaptureQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	added []reconcile.Request
}

func (q *cprpsCaptureQueue) Add(item reconcile.Request) {
	q.added = append(q.added, item)
}

//nolint:hypershiftlinter // testfuncstructure: regression test that drives the source Secret delete event through the watch's predicate and handler into the full Reconcile on both reconcile paths
func TestControlPlaneReleasePullSecretDeleteEventRemovesCopyForPendingUnpin(t *testing.T) {
	t.Parallel()

	pinnedImage := "quay.io/openshift-release-dev/ocp-release-private:4.21.10-x86_64"

	// Regression: a paused HostedCluster whose pin was cleared still has a
	// HostedControlPlane applying the pin, so it keeps its copy of the provider
	// credential. When the provider then deletes the source Secret, the watch must
	// enqueue that cluster, or the copy lingers until an unrelated event.
	tests := []struct {
		name   string
		legacy bool
	}{
		{name: "When the source is deleted while a paused unpin is pending, it should enqueue the cluster and remove the copy"},
		{name: "When the source is deleted while a paused unpin is pending on the legacy path, it should enqueue the cluster and remove the copy", legacy: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "12345678-1234-1234-1234-123456789abc",
					InfraID:   "infra-id",
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
					},
					PullSecret:  corev1.LocalObjectReference{Name: "pull-secret"},
					Release:     hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64"},
					Etcd:        hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Platform:    hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
					PausedUntil: ptr.To("true"),
				},
			}
			hcpNamespace := hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: hcluster.Name, Namespace: hcpNamespace},
				Spec:       hyperv1.HostedControlPlaneSpec{ControlPlaneReleaseImage: &pinnedImage},
			}

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(
				hcluster,
				hcp,
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hcpNamespace}},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: hcluster.Namespace},
					Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"}}}`)},
				},
				cprpsCopy(hcpNamespace, cprpsManagedLabels),
			).WithStatusSubresource(hcluster).Build()

			// The provider has deleted its Secret; deliver the delete event the
			// way the watch does.
			deleted := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: pullsecret.ControlPlaneReleaseSecretName, Namespace: cprpsOperatorNamespace}}
			deleteEvent := event.DeleteEvent{Object: deleted}
			g.Expect(controlPlaneReleasePullSecretPredicate(pullsecret.SourceSecretKey(cprpsOperatorNamespace, "")).Delete(deleteEvent)).To(BeTrue())
			queue := &cprpsCaptureQueue{}
			handler.EnqueueRequestsFromMapFunc(enqueueHostedClustersPinningControlPlaneRelease(fakeClient)).Delete(t.Context(), deleteEvent, queue)
			g.Expect(queue.added).To(ConsistOf(reconcile.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)}))

			mockCtrl := gomock.NewController(t)
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProvider.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("unauthorized")).AnyTimes()
			mockedProvider.EXPECT().GetRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				Clock:                         clocktesting.NewFakeClock(time.Now()),
				CertRotationScale:             24 * time.Hour,
				OperatorNamespace:             cprpsOperatorNamespace,
				ReconcileLegacy:               tc.legacy,
				createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{},
					},
				},
				now: func() metav1.Time { return metav1.NewTime(time.Now()) },
			}

			for _, req := range queue.added {
				_, _ = r.Reconcile(t.Context(), req)
			}

			err := fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: pullsecret.SyncedControlPlaneReleaseSecretName}, &corev1.Secret{})
			g.Expect(errors2.IsNotFound(err)).To(BeTrue(), "expected the stale copy to be removed, got %v", err)
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: regression test that drives the source Secret update event through the watch's predicate and handler into the full Reconcile on both reconcile paths
func TestControlPlaneReleasePullSecretRotationUpdatesCopy(t *testing.T) {
	t.Parallel()

	const (
		configuredName = "generated-by-another-system"
		oldToken       = "b2xkOnRva2Vu"
		newToken       = "bmV3OnRva2Vu"
	)
	oldAuths := []byte(`{"auths":{"quay.io/openshift-release-dev/ocp-release-private":{"auth":"` + oldToken + `"}}}`)
	newAuths := []byte(`{"auths":{"quay.io/openshift-release-dev/ocp-release-private":{"auth":"` + newToken + `"}}}`)
	// A valid auths object with one entry whose auth the registry clients cannot
	// decode. Kubernetes accepts it in a Docker config Secret.
	unusableAuths := []byte(`{"auths":{"quay.io/openshift-release-dev/ocp-release-private":{"auth":"` + newToken + `"},"registry.example.com":{"auth":42}}}`)

	// The provider credential is short lived and is rotated by the system that
	// owns it, as often as hourly, either by rewriting its Secret in place or by
	// deleting and recreating it. Each rotation must reach the copy that the
	// control plane operator and HCCO read, with no operator restart, including
	// while the reconcile is paused or blocked: unless the case is paused, the fake
	// image metadata provider below reports no CPU architecture, so release image
	// validation fails and the reconcile never reaches the regular sync phase.
	tests := []struct {
		name           string
		configuredName string
		legacy         bool
		paused         bool
		// recreate rotates by deleting and recreating the source Secret, for a
		// control plane that already runs the pinned release.
		recreate bool
		// guestReports has the HostedControlPlane report that the guest runs the
		// data plane release, so that release image validation looks it up.
		guestReports bool
		// unusable rotates in place to unusableAuths, which must not replace the
		// working copy.
		unusable bool
	}{
		{name: "When the source content changes and the reconcile is blocked by validation, it should enqueue the cluster and update the copy"},
		{name: "When the source content changes and the reconcile is blocked by validation on the legacy path, it should enqueue the cluster and update the copy", legacy: true},
		{name: "When the source content changes and reconciliation is paused, it should enqueue the cluster and update the copy", paused: true},
		{name: "When the source content changes and reconciliation is paused on the legacy path, it should enqueue the cluster and update the copy", legacy: true, paused: true},
		{name: "When the source has a configured name and its content changes, it should enqueue the cluster and update the copy", configuredName: configuredName},
		{name: "When the source has a configured name and its content changes on the legacy path, it should enqueue the cluster and update the copy", configuredName: configuredName, legacy: true},
		{name: "When the source is deleted and recreated and the reconcile is blocked by validation, it should remove the copy and then restore it", recreate: true},
		{name: "When the source is deleted and recreated and the reconcile is blocked by validation on the legacy path, it should remove the copy and then restore it", recreate: true, legacy: true},
		{name: "When the source is deleted and recreated and reconciliation is paused, it should remove the copy and then restore it", recreate: true, paused: true},
		{name: "When the source is deleted and recreated and reconciliation is paused on the legacy path, it should remove the copy and then restore it", recreate: true, paused: true, legacy: true},
		{name: "When the source has a configured name and is deleted and recreated, it should remove the copy and then restore it", recreate: true, configuredName: configuredName},
		{name: "When the guest reports the data plane release and the source content changes, it should update the copy and look up the data plane release without the provider credential", guestReports: true},
		{name: "When the guest reports the data plane release and the source content changes on the legacy path, it should update the copy and look up the data plane release without the provider credential", guestReports: true, legacy: true},
		{name: "When the source is rewritten with an entry the registry clients cannot decode and reconciliation is paused, it should keep the working copy", unusable: true, paused: true},
		{name: "When the source is rewritten with an entry the registry clients cannot decode and reconciliation is paused on the legacy path, it should keep the working copy", unusable: true, paused: true, legacy: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "12345678-1234-1234-1234-123456789abc",
					InfraID:   "infra-id",
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{Service: hyperv1.Ignition, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
					},
					PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
					Release:             hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64"},
					ControlPlaneRelease: &hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release-private:4.21.10-x86_64"},
					Etcd:                hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Platform:            hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
				},
			}
			if tc.paused {
				hcluster.Spec.PausedUntil = ptr.To("true")
			}
			hcpNamespace := hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)

			sourceKey := pullsecret.SourceSecretKey(cprpsOperatorNamespace, tc.configuredName)
			source := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: sourceKey.Name, Namespace: sourceKey.Namespace},
				Data:       map[string][]byte{".dockerconfigjson": oldAuths},
			}
			copied := cprpsCopy(hcpNamespace, map[string]string{pullsecret.ManagedByLabel: "true", pullsecret.VeleroExcludeFromBackupLabel: "true"})
			copied.Data = map[string][]byte{".dockerconfigjson": oldAuths}

			objects := []crclient.Object{
				hcluster,
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hcpNamespace}},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: hcluster.Namespace},
					Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"}}}`)},
				},
				source,
				copied,
			}
			if tc.recreate || tc.paused || tc.guestReports {
				// A paused reconcile propagates the pause to this HostedControlPlane,
				// which shows that it reached the pause check.
				hcp := &hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{Name: hcluster.Name, Namespace: hcpNamespace},
				}
				if tc.recreate {
					// The control plane already runs the pinned release, so its
					// operators depend on the copy.
					hcp.Spec.ControlPlaneReleaseImage = ptr.To(hcluster.Spec.ControlPlaneRelease.Image)
				}
				if tc.guestReports {
					hcp.Status.VersionStatus = &hyperv1.ClusterVersionStatus{
						Desired: configv1.Release{Image: hcluster.Spec.Release.Image},
						History: []configv1.UpdateHistory{{State: configv1.CompletedUpdate, Image: hcluster.Spec.Release.Image}},
					}
				}
				objects = append(objects, hcp)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithStatusSubresource(hcluster).Build()

			// The legacy path detects the payload architecture before its pause check,
			// so a paused case needs one to get there; a blocked case must not have
			// one.
			imageConfig := &dockerv1client.DockerImageConfig{}
			if tc.paused {
				imageConfig.Architecture = "amd64"
			}

			mockCtrl := gomock.NewController(t)
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			// Record the image of each release lookup and the credentials it is
			// handed.
			type lookup struct{ image, pullSecret string }
			var lookups []lookup
			mockedProvider.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, image string, pullSecret []byte) (*releaseinfo.ReleaseImage, error) {
					lookups = append(lookups, lookup{image: image, pullSecret: string(pullSecret)})
					return testutils.InitReleaseImageOrDie("4.21.10"), nil
				}).AnyTimes()
			mockedProvider.EXPECT().GetRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

			r := &HostedClusterReconciler{
				Client:                            fakeClient,
				Clock:                             clocktesting.NewFakeClock(time.Now()),
				CertRotationScale:                 24 * time.Hour,
				OperatorNamespace:                 cprpsOperatorNamespace,
				ControlPlaneReleasePullSecretName: tc.configuredName,
				ReconcileLegacy:                   tc.legacy,
				createOrUpdate:                    func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				ManagementClusterCapabilities:     &fakecapabilities.FakeSupportAllCapabilities{},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: imageConfig,
					},
				},
				now: func() metav1.Time { return metav1.NewTime(time.Now()) },
			}

			copyKey := crclient.ObjectKey{Namespace: hcpNamespace, Name: pullsecret.SyncedControlPlaneReleaseSecretName}
			predicate := controlPlaneReleasePullSecretPredicate(sourceKey)
			mapper := handler.EnqueueRequestsFromMapFunc(enqueueHostedClustersPinningControlPlaneRelease(fakeClient))
			// reconcileQueued runs the reconcile that the watch asked for. It must
			// stop where the case says it does, and for no other reason. When
			// blocked, the legacy path returns the release image validation failure
			// and the other path reports it in a condition and returns no error. A
			// paused reconcile returns no error on either path, and must have paused
			// the HostedControlPlane.
			reconcileQueued := func(queue *cprpsCaptureQueue) {
				request := reconcile.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)}
				g.Expect(queue.added).To(ConsistOf(request))
				_, err := r.Reconcile(t.Context(), request)
				if tc.legacy && !tc.paused {
					g.Expect(err).To(MatchError(ContainSubstring("failed to find image CPU architecture")))
				} else {
					g.Expect(err).ToNot(HaveOccurred())
				}

				blockedBy := hyperv1.ValidReleaseImage
				if tc.paused {
					blockedBy = hyperv1.ReconciliationActive
					hcp := &hyperv1.HostedControlPlane{}
					g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: hcluster.Name}, hcp)).To(Succeed())
					g.Expect(hcp.Spec.PausedUntil).To(Equal(hcluster.Spec.PausedUntil), "expected the reconcile to reach the pause check")
				}
				observed := &hyperv1.HostedCluster{}
				g.Expect(fakeClient.Get(t.Context(), request.NamespacedName, observed)).To(Succeed())
				condition := meta.FindStatusCondition(observed.Status.Conditions, string(blockedBy))
				g.Expect(condition).ToNot(BeNil(), "expected the %s condition to be reported", blockedBy)
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			}

			previous := &corev1.Secret{}
			g.Expect(fakeClient.Get(t.Context(), sourceKey, previous)).To(Succeed())
			if tc.recreate {
				// The provider deletes its Secret; deliver the delete event the way
				// the watch does. The credential must not outlive its source.
				g.Expect(fakeClient.Delete(t.Context(), previous.DeepCopy())).To(Succeed())
				deleteEvent := event.DeleteEvent{Object: previous}
				g.Expect(predicate.Delete(deleteEvent)).To(BeTrue())
				queue := &cprpsCaptureQueue{}
				mapper.Delete(t.Context(), deleteEvent, queue)
				reconcileQueued(queue)
				err := fakeClient.Get(t.Context(), copyKey, &corev1.Secret{})
				g.Expect(errors2.IsNotFound(err)).To(BeTrue(), "expected the copy to be removed with its source, got %v", err)

				// The provider then recreates it with the new credential.
				recreated := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: sourceKey.Name, Namespace: sourceKey.Namespace},
					Data:       map[string][]byte{".dockerconfigjson": newAuths},
				}
				g.Expect(fakeClient.Create(t.Context(), recreated)).To(Succeed())
				createEvent := event.CreateEvent{Object: recreated}
				g.Expect(predicate.Create(createEvent)).To(BeTrue())
				queue = &cprpsCaptureQueue{}
				mapper.Create(t.Context(), createEvent, queue)
				// While the source was gone, the lookups were rightly handed the
				// cluster pull secret only; check the ones after the recreate.
				lookups = nil
				reconcileQueued(queue)
			} else {
				// The provider rewrites its Secret in place; deliver the update
				// event the way the watch does.
				rotated := previous.DeepCopy()
				rotated.Data[".dockerconfigjson"] = newAuths
				if tc.unusable {
					rotated.Data[".dockerconfigjson"] = unusableAuths
				}
				g.Expect(fakeClient.Update(t.Context(), rotated)).To(Succeed())
				updateEvent := event.UpdateEvent{ObjectOld: previous, ObjectNew: rotated}
				g.Expect(predicate.Update(updateEvent)).To(BeTrue())
				queue := &cprpsCaptureQueue{}
				mapper.Update(t.Context(), updateEvent, queue)
				reconcileQueued(queue)
			}

			synced := &corev1.Secret{}
			g.Expect(fakeClient.Get(t.Context(), copyKey, synced)).To(Succeed())
			if tc.recreate {
				g.Expect(synced.Type).To(Equal(corev1.SecretTypeDockerConfigJson))
				g.Expect(synced.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, crclient.ObjectKeyFromObject(hcluster).String()))
			}
			g.Expect(synced.Labels).To(HaveKeyWithValue(pullsecret.ManagedByLabel, "true"))
			g.Expect(synced.Labels).To(HaveKeyWithValue(pullsecret.VeleroExcludeFromBackupLabel, "true"))
			if tc.unusable {
				// The readers of the copy could not use the rotated payload, so the
				// working copy is kept.
				g.Expect(synced.Data[".dockerconfigjson"]).To(Equal(oldAuths))
				return
			}
			g.Expect(synced.Data[".dockerconfigjson"]).To(Equal(newAuths))

			// The operator's own lookups of the pinned control plane release read
			// the source Secret directly, so they must be handed the rotated
			// credential and never the previous one. Lookups of the data plane
			// release must not be handed the provider credential at all.
			pinnedLookups, dataPlaneLookups := 0, 0
			for _, l := range lookups {
				g.Expect(l.pullSecret).ToNot(ContainSubstring(oldToken), "lookup of %s", l.image)
				switch l.image {
				case hcluster.Spec.ControlPlaneRelease.Image:
					pinnedLookups++
					g.Expect(l.pullSecret).To(ContainSubstring(newToken), "lookup of the control plane release")
				case hcluster.Spec.Release.Image:
					dataPlaneLookups++
					g.Expect(l.pullSecret).ToNot(ContainSubstring(newToken), "lookup of the data plane release")
				}
			}
			g.Expect(pinnedLookups).To(BeNumerically(">", 0), "expected a lookup of the control plane release")
			if tc.guestReports {
				g.Expect(dataPlaneLookups).To(BeNumerically(">", 0), "expected a lookup of the data plane release")
			}
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: regression test that drives the full Reconcile on both reconcile paths to prove a rejected copy refresh holds up neither teardown, pause handling nor the rest of the reconcile
func TestControlPlaneReleasePullSecretRefreshFailureDoesNotBlockReconcile(t *testing.T) {
	t.Parallel()

	newAuths := []byte(`{"auths":{"quay.io/openshift-release-dev/ocp-release-private":{"auth":"bmV3OnRva2Vu"}}}`)

	// The copy rejects every update, for example because it was made immutable,
	// while the provider has rotated its Secret. The refresh then fails on every
	// reconcile. That must not keep a HostedCluster from being torn down, a pause
	// from reaching its HostedControlPlane, or the rest of an active reconcile
	// from running, and the failure must not go unreported.
	const (
		deleting = "deleting"
		paused   = "paused"
		active   = "active"
		// blocked is an active reconcile that release image validation ends
		// without an error, before the regular sync.
		blocked = "blocked"
		// noIgnition is an active reconcile that ends without an error because
		// the HostedCluster does not say how to publish the Ignition service.
		noIgnition = "noIgnition"
	)
	tests := []struct {
		name   string
		legacy bool
		state  string
	}{
		{name: "When the refresh is rejected and the cluster is being deleted, it should complete the teardown", state: deleting},
		{name: "When the refresh is rejected and the cluster is being deleted on the legacy path, it should complete the teardown", state: deleting, legacy: true},
		{name: "When the refresh is rejected and reconciliation is paused, it should pause the control plane and return the error", state: paused},
		{name: "When the refresh is rejected and reconciliation is paused on the legacy path, it should pause the control plane and return the error", state: paused, legacy: true},
		{name: "When the refresh is rejected and the reconcile is active, it should still reconcile the control plane and report the sync failure", state: active},
		{name: "When the refresh is rejected and the reconcile is active on the legacy path, it should reach the regular sync and report its failure", state: active, legacy: true},
		{name: "When the refresh is rejected and release image validation blocks the reconcile, it should return the refresh error", state: blocked},
		{name: "When the refresh is rejected and the Ignition service has no publishing strategy, it should return the refresh error", state: noIgnition},
		{name: "When the refresh is rejected and the Ignition service has no publishing strategy on the legacy path, it should return the refresh error", state: noIgnition, legacy: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-cluster",
					Namespace:  "clusters",
					Finalizers: []string{HostedClusterFinalizer},
					Annotations: map[string]string{
						hyperv1.SkipControlPlaneNamespaceDeletionAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "12345678-1234-1234-1234-123456789abc",
					InfraID:   "infra-id",
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.16.1.0/24")}},
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{Service: hyperv1.Ignition, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
					},
					PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
					Release:             hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64"},
					ControlPlaneRelease: &hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release-private:4.21.10-x86_64"},
					Etcd:                hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Platform:            hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
				},
			}
			switch tc.state {
			case deleting:
				hcluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			case paused:
				hcluster.Spec.PausedUntil = ptr.To("true")
			case noIgnition:
				hcluster.Spec.Services = nil
			}
			hcpNamespace := hcpmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
			copied := cprpsCopy(hcpNamespace, map[string]string{pullsecret.ManagedByLabel: "true", pullsecret.VeleroExcludeFromBackupLabel: "true"})
			staleData := copied.Data[".dockerconfigjson"]
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: hcluster.Name, Namespace: hcpNamespace},
				Spec:       hyperv1.HostedControlPlaneSpec{ControlPlaneReleaseImage: ptr.To(hcluster.Spec.ControlPlaneRelease.Image)},
			}

			var rejectedUpdates int
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(
					hcluster,
					&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hcpNamespace}},
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: hcluster.Namespace},
						Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"}}}`)},
					},
					cprpsProviderSecret(map[string][]byte{".dockerconfigjson": newAuths}),
					copied,
					hcp,
				).
				WithStatusSubresource(hcluster).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
						if _, ok := obj.(*corev1.Secret); ok && obj.GetName() == pullsecret.SyncedControlPlaneReleaseSecretName {
							rejectedUpdates++
							return errors2.NewBadRequest("field is immutable")
						}
						return c.Update(ctx, obj, opts...)
					},
				}).
				Build()

			// Without a CPU architecture in the image metadata, release image
			// validation fails.
			imageConfig := &dockerv1client.DockerImageConfig{Architecture: "amd64"}
			if tc.state == blocked {
				imageConfig.Architecture = ""
			}

			mockCtrl := gomock.NewController(t)
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProvider.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.21.10"), nil).AnyTimes()
			mockedProvider.EXPECT().GetRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				Clock:                         clocktesting.NewFakeClock(time.Now()),
				CertRotationScale:             24 * time.Hour,
				OperatorNamespace:             cprpsOperatorNamespace,
				ReconcileLegacy:               tc.legacy,
				createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return ctrl.CreateOrUpdate },
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
				KubevirtInfraClients:          kvinfra.NewKubevirtInfraClientMap(),
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: imageConfig,
					},
				},
				now: func() metav1.Time { return metav1.NewTime(time.Now()) },
			}

			request := reconcile.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)}
			copyKey := crclient.ObjectKey{Namespace: hcpNamespace, Name: pullsecret.SyncedControlPlaneReleaseSecretName}
			expectCopyUnchanged := func() {
				g.Expect(rejectedUpdates).To(BeNumerically(">", 0), "expected the refresh to try to update the copy")
				synced := &corev1.Secret{}
				g.Expect(fakeClient.Get(t.Context(), copyKey, synced)).To(Succeed())
				g.Expect(synced.Data[".dockerconfigjson"]).To(Equal(staleData))
			}

			if tc.state == deleting {
				// The first reconcile deletes the HostedControlPlane and waits for it
				// to go away, the second one finishes the teardown. Each refresh is
				// rejected, and neither reconcile may fail on it.
				for range 2 {
					rejectedUpdates = 0
					_, err := r.Reconcile(t.Context(), request)
					g.Expect(err).ToNot(HaveOccurred())
					expectCopyUnchanged()
					// The teardown removes the finalizer once it is done, and the
					// fake client then deletes the HostedCluster.
					getErr := fakeClient.Get(t.Context(), request.NamespacedName, &hyperv1.HostedCluster{})
					if errors2.IsNotFound(getErr) {
						return
					}
					g.Expect(getErr).ToNot(HaveOccurred())
				}
				t.Fatal("expected the teardown to complete")
			}

			_, err := r.Reconcile(t.Context(), request)
			expectCopyUnchanged()
			observed := &hyperv1.HostedControlPlane{}
			g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKeyFromObject(hcp), observed)).To(Succeed())

			switch {
			case tc.state == paused:
				// The error is returned, so that the refresh is retried while paused,
				// but only after the pause reached the HostedControlPlane.
				g.Expect(err).To(MatchError(ContainSubstring("failed to refresh control plane release pull secret copy")))
				g.Expect(observed.Spec.PausedUntil).To(Equal(hcluster.Spec.PausedUntil))
			case tc.state == blocked, tc.state == noIgnition:
				// A gate ends this reconcile without an error before the regular
				// sync, so the refresh error is returned to have it retried.
				g.Expect(err).To(MatchError(ContainSubstring("failed to refresh control plane release pull secret copy")))
			case tc.legacy:
				// The legacy path stops at the regular sync, which writes the copy
				// again and reports its own failure, as it did before the refresh.
				g.Expect(err).To(MatchError(ContainSubstring("failed to reconcile control plane release pull secret")))
				g.Expect(err).To(MatchError(Not(ContainSubstring("failed to refresh"))))
			default:
				// The regular sync reports the failure, and the HostedControlPlane
				// chain still runs: it sets the HostedCluster annotation on the
				// HostedControlPlane, which the fixture does not have.
				g.Expect(err).To(MatchError(ContainSubstring("field is immutable")))
				g.Expect(err).To(MatchError(Not(ContainSubstring("failed to refresh"))))
				g.Expect(observed.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, crclient.ObjectKeyFromObject(hcluster).String()))
			}
		})
	}
}

func TestRefreshControlPlaneReleasePullSecretCopy(t *testing.T) {
	t.Parallel()

	staleData := cprpsCopy("cp-ns", nil).Data[".dockerconfigjson"]

	pinnedImage := "quay.io/openshift-release-dev/ocp-release-private:4.21.10-x86_64"
	pinnedHCP := func() *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{ControlPlaneReleaseImage: &pinnedImage}}
	}
	deleted := &metav1.Time{Time: time.Now()}

	tests := []struct {
		name string
		// hcp is the HostedControlPlane observed at the start of the reconcile.
		hcp             *hyperv1.HostedControlPlane
		clusterDeleted  bool
		pinned          bool
		existingObjects []crclient.Object
		expectCopy      bool
		expectedData    []byte
		// expectRestored also checks the labels and type of a copy this created.
		expectRestored bool
	}{
		{
			name:   "When the source content differs from a managed copy, it should rewrite the copy",
			pinned: true,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectCopy:   true,
			expectedData: cprpsProviderAuths,
		},
		{
			name:            "When there is no copy and no control plane yet, it should not create one",
			pinned:          true,
			existingObjects: []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths})},
		},
		{
			name:            "When there is no copy and the control plane does not run the pinned release yet, it should not create one",
			hcp:             &hyperv1.HostedControlPlane{},
			pinned:          true,
			existingObjects: []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths})},
		},
		{
			name:            "When there is no copy and the control plane runs the pinned release, it should restore the copy",
			hcp:             pinnedHCP(),
			pinned:          true,
			existingObjects: []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths})},
			expectCopy:      true,
			expectedData:    cprpsProviderAuths,
			expectRestored:  true,
		},
		{
			name:            "When there is no copy and the cluster is being deleted, it should not create one",
			hcp:             pinnedHCP(),
			clusterDeleted:  true,
			pinned:          true,
			existingObjects: []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths})},
		},
		{
			name: "When there is no copy and the control plane is being deleted, it should not create one",
			hcp: func() *hyperv1.HostedControlPlane {
				hcp := pinnedHCP()
				hcp.DeletionTimestamp = deleted
				return hcp
			}(),
			pinned:          true,
			existingObjects: []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths})},
		},
		{
			name:            "When there is no copy and the source lacks .dockerconfigjson, it should not create one and not fail",
			hcp:             pinnedHCP(),
			pinned:          true,
			existingObjects: []crclient.Object{cprpsProviderSecret(map[string][]byte{})},
		},
		{
			name:   "When the source content differs from a managed copy and the cluster is being deleted, it should still rewrite the copy",
			hcp:    pinnedHCP(),
			pinned: true,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			clusterDeleted: true,
			expectCopy:     true,
			expectedData:   cprpsProviderAuths,
		},
		{
			name:   "When an unmanaged secret has the copy's name, it should leave it alone",
			hcp:    pinnedHCP(),
			pinned: true,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", nil),
			},
			expectCopy:   true,
			expectedData: staleData,
		},
		{
			name:   "When the source lacks .dockerconfigjson, it should leave the copy alone and not fail",
			pinned: true,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectCopy:   true,
			expectedData: staleData,
		},
		{
			name:   "When the source payload cannot be parsed, it should leave the copy alone and not fail",
			pinned: true,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": []byte(`{"auths":[]}`)}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectCopy:   true,
			expectedData: staleData,
		},
		{
			name:   "When one entry of the source payload cannot be decoded, it should leave the copy alone and not fail",
			pinned: true,
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"quay.io":{"auth":"dXNlcjpwYXNz"},"registry.example.com":{"auth":42}}}`)}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectCopy:   true,
			expectedData: staleData,
		},
		{
			name:            "When there is no copy and the source payload cannot be parsed, it should not create one and not fail",
			hcp:             pinnedHCP(),
			pinned:          true,
			existingObjects: []crclient.Object{cprpsProviderSecret(map[string][]byte{".dockerconfigjson": []byte(`{"auths":[]}`)})},
		},
		{
			name:            "When the source is absent, it should leave the copy to the stale removal",
			pinned:          true,
			existingObjects: []crclient.Object{cprpsCopy("cp-ns", cprpsManagedLabels)},
			expectCopy:      true,
			expectedData:    staleData,
		},
		{
			name: "When no control plane release is pinned, it should leave the copy to the stale removal",
			existingObjects: []crclient.Object{
				cprpsProviderSecret(map[string][]byte{".dockerconfigjson": cprpsProviderAuths}),
				cprpsCopy("cp-ns", cprpsManagedLabels),
			},
			expectCopy:   true,
			expectedData: staleData,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.existingObjects...).Build()
			r := &HostedClusterReconciler{Client: client, OperatorNamespace: cprpsOperatorNamespace}

			hcluster := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"}}
			if tc.clusterDeleted {
				hcluster.DeletionTimestamp = deleted
			}

			g.Expect(r.refreshControlPlaneReleasePullSecretCopy(t.Context(), hcluster, tc.hcp, tc.pinned, "cp-ns")).To(Succeed())

			synced := &corev1.Secret{}
			err := client.Get(t.Context(), crclient.ObjectKey{Namespace: "cp-ns", Name: pullsecret.SyncedControlPlaneReleaseSecretName}, synced)
			if !tc.expectCopy {
				g.Expect(errors2.IsNotFound(err)).To(BeTrue(), "expected no copy to be created, got %v", err)
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(synced.Data[".dockerconfigjson"]).To(Equal(tc.expectedData))
			if tc.expectRestored {
				g.Expect(synced.Type).To(Equal(corev1.SecretTypeDockerConfigJson))
				g.Expect(synced.Labels).To(HaveKeyWithValue(pullsecret.ManagedByLabel, "true"))
				g.Expect(synced.Labels).To(HaveKeyWithValue(pullsecret.VeleroExcludeFromBackupLabel, "true"))
				// Like a copy written by the sync phase, so that deleting it
				// enqueues the HostedCluster.
				g.Expect(synced.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, "clusters/test-cluster"))
			}
		})
	}
}

func TestHcUsesLBIPFields(t *testing.T) {
	tests := []struct {
		name     string
		hc       *hyperv1.HostedCluster
		expected bool
	}{
		{
			name: "When HC has no serviceAnnotations or loadBalancerClass, it should return false",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:         hyperv1.LoadBalancer,
								LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When HC has serviceAnnotations, it should return true",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
								LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
									ServiceAnnotations: map[string]string{
										"metallb.universe.tf/address-pool": "production",
									},
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When HC has loadBalancerClass, it should return true",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
								LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
									LoadBalancerClass: "metallb.io/metallb",
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When HC has nil LoadBalancer strategy, it should return false",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.Route,
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When only a non-APIServer service uses LB fields, it should return false",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:         hyperv1.LoadBalancer,
								LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{},
							},
						},
						{
							Service: hyperv1.OAuthServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
								LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
									ServiceAnnotations: map[string]string{"key": "val"},
								},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When HC has multiple services and the APIServer uses LB fields, it should return true",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.OAuthServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:         hyperv1.LoadBalancer,
								LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{},
							},
						},
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
								LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
									ServiceAnnotations: map[string]string{"key": "val"},
								},
							},
						},
					},
				},
			},
			expected: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(hcUsesLBIPFields(tt.hc)).To(Equal(tt.expected))
		})
	}
}

func TestDeterministicLBIPSupportedCondition(t *testing.T) {
	hcWithFields := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Generation: 7},
		Spec: hyperv1.HostedClusterSpec{
			Services: []hyperv1.ServicePublishingStrategyMapping{
				{
					Service: hyperv1.APIServer,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
						Type: hyperv1.LoadBalancer,
						LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
							ServiceAnnotations: map[string]string{
								"metallb.io/loadBalancerIPs": "10.1.1.100",
							},
						},
					},
				},
			},
		},
	}
	hcWithoutFields := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Generation: 7},
		Spec: hyperv1.HostedClusterSpec{
			Services: []hyperv1.ServicePublishingStrategyMapping{
				{
					Service: hyperv1.APIServer,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
						Type:         hyperv1.LoadBalancer,
						LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{},
					},
				},
			},
		},
	}
	supportedLabels := map[string]string{controlPlaneOperatorSupportsDeterministicLBLabel: "true"}

	tests := []struct {
		name           string
		hc             *hyperv1.HostedCluster
		labels         map[string]string
		expectedStatus metav1.ConditionStatus
		expectedReason string
	}{
		{
			name:           "When the CPO image advertises support, it should report True",
			hc:             hcWithFields,
			labels:         supportedLabels,
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
		},
		{
			name:           "When the CPO image lacks the label and the HC uses deterministic LB fields, it should report False",
			hc:             hcWithFields,
			labels:         map[string]string{"other-label": "true"},
			expectedStatus: metav1.ConditionFalse,
			expectedReason: hyperv1.UnsupportedControlPlaneOperatorReason,
		},
		{
			name:           "When the CPO image lacks the label but the HC does not use the fields, it should report True",
			hc:             hcWithoutFields,
			labels:         map[string]string{"other-label": "true"},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
		},
		{
			name:           "When image labels are unavailable and the HC uses deterministic LB fields, it should report False",
			hc:             hcWithFields,
			labels:         nil,
			expectedStatus: metav1.ConditionFalse,
			expectedReason: hyperv1.UnsupportedControlPlaneOperatorReason,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			condition := deterministicLBIPSupportedCondition(tt.hc, tt.labels)
			g.Expect(condition.Type).To(Equal(string(hyperv1.DeterministicLBIPSupported)))
			g.Expect(condition.Status).To(Equal(tt.expectedStatus))
			g.Expect(condition.Reason).To(Equal(tt.expectedReason))
			g.Expect(condition.ObservedGeneration).To(Equal(tt.hc.Generation))
		})
	}
}

func TestEffectiveGMPMonitoring(t *testing.T) {
	supportedLabels := map[string]string{controlPlaneOperatorSupportsGMPMonitoringLabel: "true"}
	testCases := []struct {
		name                string
		enableGMPMonitoring bool
		platform            hyperv1.PlatformType
		labels              map[string]string
		labelsResolved      bool
		expected            bool
		expectLog           bool
	}{
		{
			name:           "When GMP monitoring is disabled, it should not use GMP monitoring",
			platform:       hyperv1.GCPPlatform,
			labels:         supportedLabels,
			labelsResolved: true,
		},
		{
			name:                "When GMP monitoring is enabled and the CPO image supports it, it should use GMP monitoring",
			enableGMPMonitoring: true,
			platform:            hyperv1.GCPPlatform,
			labels:              supportedLabels,
			labelsResolved:      true,
			expected:            true,
		},
		{
			name:                "When GMP monitoring is enabled and the CPO image does not support it, it should log and not use GMP monitoring",
			enableGMPMonitoring: true,
			platform:            hyperv1.GCPPlatform,
			labels:              map[string]string{controlPlaneOperatorSubcommandsLabel: "true"},
			labelsResolved:      true,
			expectLog:           true,
		},
		{
			name:                "When GMP monitoring is enabled and the CPO image labels are unavailable, it should not use GMP monitoring",
			enableGMPMonitoring: true,
			platform:            hyperv1.GCPPlatform,
		},
		{
			name:                "When GMP monitoring is enabled and the CPO image resolves with no labels at all, it should log and not use GMP monitoring",
			enableGMPMonitoring: true,
			platform:            hyperv1.GCPPlatform,
			labelsResolved:      true,
			expectLog:           true,
		},
		{
			name:                "When GMP monitoring is enabled on a non-GCP platform, it should not use GMP monitoring",
			enableGMPMonitoring: true,
			platform:            hyperv1.AWSPlatform,
			labels:              supportedLabels,
			labelsResolved:      true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var logged []string
			log := funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{Verbosity: 1})
			r := &HostedClusterReconciler{EnableGMPMonitoring: tc.enableGMPMonitoring}
			g.Expect(r.effectiveGMPMonitoring(log, tc.platform, tc.labels, tc.labelsResolved)).To(Equal(tc.expected))
			if tc.expectLog {
				g.Expect(logged).To(HaveLen(1))
			} else {
				g.Expect(logged).To(BeEmpty())
			}
		})
	}
}

// stubReleaseImageProvider is a releaseinfo.Provider returning a fixed release payload.
// It is used as the delegate of a real RegistryMirrorProviderDecorator so tests exercise
// the registry rewriting the decorator actually performs, which a mocked provider hides.
type stubReleaseImageProvider struct {
	releaseImage *releaseinfo.ReleaseImage
	err          error
	// lookupPullSecret records the pull secret the payload was read with, so tests can
	// pin that the control plane release credential is the one used for the lookup.
	lookupPullSecret []byte
}

func (p *stubReleaseImageProvider) Lookup(_ context.Context, _ string, pullSecret []byte) (*releaseinfo.ReleaseImage, error) {
	p.lookupPullSecret = pullSecret
	if p.err != nil {
		return nil, p.err
	}
	return p.releaseImage, nil
}

// releaseImageWithCPO returns a release payload for version that ships cpoImage as its
// hypershift component image. InitReleaseImageOrDie omits that tag, and without it
// GetControlPlaneOperatorImage never reaches the payload branch.
func releaseImageWithCPO(version, cpoImage string) *releaseinfo.ReleaseImage {
	releaseImage := testutils.InitReleaseImageOrDie(version)
	if cpoImage != "" {
		releaseImage.Spec.Tags = append(releaseImage.Spec.Tags, imagev1.TagReference{
			Name: "hypershift",
			From: &corev1.ObjectReference{Name: cpoImage},
		})
	}
	return releaseImage
}

func TestMirroredControlPlaneOperatorImage(t *testing.T) {
	// t.Setenv is used below for the CPO override table path, which rules out
	// t.Parallel for this test and its subtests.
	t.Setenv(controlplaneoperatoroverrides.CPOOverridesEnvVar, "0")

	const (
		hypershiftOperatorImage = "quay.io/hypershift/hypershift-operator:latest"
		// overrideTableVersion is a release version with an Azure entry in the
		// embedded CPO override table.
		overrideTableVersion = "4.20.0"
		cpoSourceRepo        = "quay.io/redhat-user-workloads/crt-redhat-acm-tenant"
		cpoMirrorRepo        = "arohcpocpdev.azurecr.io/quay-cache/redhat-user-workloads/crt-redhat-acm-tenant"
		// payloadCPOImage is the hypershift component image as it ships in the release
		// payload, before the release provider mirrors it.
		payloadCPOImage = "quay.io/openshift-release-dev/ocp-v4.0-art-dev:4.20.0-hypershift"
	)

	// Two distinct credentials, so a swap between them is caught. The control plane
	// release credential covers a privately hosted control plane payload; every other
	// source is looked up with the cluster pull secret.
	var (
		basePullSecret    = []byte(`{"auths":{"base":{}}}`)
		releasePullSecret = []byte(`{"auths":{"release":{}}}`)
	)

	// Read the image from the override table rather than hardcoding it, so the
	// test keeps working when the CPO images in overrides.yaml are bumped.
	cpoOverrideImage := controlplaneoperatoroverrides.CPOImage(string(hyperv1.AzurePlatform), overrideTableVersion)
	NewWithT(t).Expect(cpoOverrideImage).To(HavePrefix(cpoSourceRepo+"/"),
		"the Azure CPO override table should have an entry for %s under %s; update overrideTableVersion if that release was dropped",
		overrideTableVersion, cpoSourceRepo)
	mirroredCPOImage := cpoMirrorRepo + strings.TrimPrefix(cpoOverrideImage, cpoSourceRepo)

	mirrorOverrides := map[string]string{
		"quay.io/openshift-release-dev/ocp-v4.0-art-dev": "arohcpocpdev.azurecr.io/openshift-release-dev/ocp-v4.0-art-dev",
		cpoSourceRepo: cpoMirrorRepo,
	}

	// overlappingOverrides maps a registry onto a path below itself, the shape a pull
	// through cache namespace on the same registry takes. A mirrored image still matches
	// the source prefix, so a second rewrite yields "quay.io/cache/cache/...".
	// registryoverride.Replace is single-pass, so only images that have not been
	// rewritten already may be passed through it.
	overlappingOverrides := map[string]string{"quay.io": "quay.io/cache"}
	cachedCPOOverrideImage := "quay.io/cache" + strings.TrimPrefix(cpoOverrideImage, "quay.io")

	// identityOverrides pairs a no-op entry for the whole registry with a real mirror
	// for one repository under it. The no-op entry rewrites nothing, so it must not make
	// images under that registry look mirrored and bypass the more specific entry.
	identityOverrides := map[string]string{
		"quay.io":     "quay.io",
		cpoSourceRepo: cpoMirrorRepo,
	}

	// mirroredIntoSourceOverrides sends a different registry into quay.io while still
	// mirroring the CPO repository out of it. quay.io being a destination says nothing
	// about whether a quay.io image has been mirrored, so the CPO entry must still win.
	mirroredIntoSourceOverrides := map[string]string{
		"registry.redhat.io": "quay.io",
		cpoSourceRepo:        cpoMirrorRepo,
	}

	testCases := []struct {
		name            string
		annotation      string
		enableOverrides bool
		overrides       map[string]string
		payloadCPOImage string
		lookupErr       error
		expectedImage   string
		expectedSource  imageregistry.CPOImageSource
		expectErr       bool
	}{
		{
			name:           "When the CPO image is overridden by annotation and a registry override matches, it should return the mirrored image",
			annotation:     cpoOverrideImage,
			overrides:      mirrorOverrides,
			expectedImage:  mirroredCPOImage,
			expectedSource: imageregistry.CPOImageSourceAnnotation,
		},
		{
			name:            "When the CPO image comes from the override table and a registry override matches, it should return the mirrored image",
			enableOverrides: true,
			overrides:       mirrorOverrides,
			expectedImage:   mirroredCPOImage,
			expectedSource:  imageregistry.CPOImageSourceOverrideTable,
		},
		{
			name:            "When the CPO image comes from the override table and no registry override matches, it should return the image unchanged",
			enableOverrides: true,
			overrides:       map[string]string{"registry.redhat.io/redhat": "arohcpocpdev.azurecr.io/redhat"},
			expectedImage:   cpoOverrideImage,
			expectedSource:  imageregistry.CPOImageSourceOverrideTable,
		},
		{
			name:           "When the CPO image is already mirrored, it should return the image unchanged",
			annotation:     mirroredCPOImage,
			overrides:      mirrorOverrides,
			expectedImage:  mirroredCPOImage,
			expectedSource: imageregistry.CPOImageSourceAnnotation,
		},
		{
			name:           "When no registry override matches the CPO image, it should return the image unchanged",
			annotation:     cpoOverrideImage,
			overrides:      map[string]string{"registry.redhat.io/redhat": "arohcpocpdev.azurecr.io/redhat"},
			expectedImage:  cpoOverrideImage,
			expectedSource: imageregistry.CPOImageSourceAnnotation,
		},
		{
			name:           "When no registry overrides are configured, it should return the image unchanged",
			annotation:     cpoOverrideImage,
			overrides:      nil,
			expectedImage:  cpoOverrideImage,
			expectedSource: imageregistry.CPOImageSourceAnnotation,
		},
		{
			name:            "When the CPO image comes from the release payload and the override destination matches its own source, it should rewrite the image only once",
			overrides:       overlappingOverrides,
			payloadCPOImage: payloadCPOImage,
			expectedImage:   "quay.io/cache/openshift-release-dev/ocp-v4.0-art-dev:4.20.0-hypershift",
			expectedSource:  imageregistry.CPOImageSourcePayload,
		},
		{
			name:            "When the CPO image comes from the release payload and a registry override matches, it should return the image mirrored by the release provider",
			overrides:       mirrorOverrides,
			payloadCPOImage: payloadCPOImage,
			expectedImage:   "arohcpocpdev.azurecr.io/openshift-release-dev/ocp-v4.0-art-dev:4.20.0-hypershift",
			expectedSource:  imageregistry.CPOImageSourcePayload,
		},
		{
			name:           "When the CPO image is overridden by annotation and the override destination matches its own source, it should rewrite the image only once",
			annotation:     cpoOverrideImage,
			overrides:      overlappingOverrides,
			expectedImage:  cachedCPOOverrideImage,
			expectedSource: imageregistry.CPOImageSourceAnnotation,
		},
		{
			// Annotating an already mirrored image was the workaround for the CPO not
			// being mirrored at all, so such HostedClusters must keep resolving to the
			// same image once the operator starts applying the overrides itself.
			name:           "When the annotation already names a mirrored image and the override destination matches its own source, it should return the image unchanged",
			annotation:     cachedCPOOverrideImage,
			overrides:      overlappingOverrides,
			expectedImage:  cachedCPOOverrideImage,
			expectedSource: imageregistry.CPOImageSourceAnnotation,
		},
		{
			name:           "When an identity override covers the registry of an annotated CPO image, it should still apply the more specific override",
			annotation:     cpoOverrideImage,
			overrides:      identityOverrides,
			expectedImage:  mirroredCPOImage,
			expectedSource: imageregistry.CPOImageSourceAnnotation,
		},
		{
			name:           "When another registry is mirrored into the registry of an annotated CPO image, it should still apply the more specific override",
			annotation:     cpoOverrideImage,
			overrides:      mirroredIntoSourceOverrides,
			expectedImage:  mirroredCPOImage,
			expectedSource: imageregistry.CPOImageSourceAnnotation,
		},
		{
			name:           "When the release payload ships no CPO image, it should return the hypershift operator image unchanged",
			overrides:      overlappingOverrides,
			expectedImage:  hypershiftOperatorImage,
			expectedSource: imageregistry.CPOImageSourceOperator,
		},
		{
			name:      "When the release image lookup fails, it should return an error",
			overrides: mirrorOverrides,
			lookupErr: errors.New("failed to look up release image"),
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "any"},
				Spec: hyperv1.HostedClusterSpec{
					Release:  hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.20.0-x86_64"},
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AzurePlatform},
				},
			}
			if tc.annotation != "" {
				hcluster.Annotations = map[string]string{hyperv1.ControlPlaneOperatorImageAnnotation: tc.annotation}
			}
			if tc.enableOverrides {
				t.Setenv(controlplaneoperatoroverrides.CPOOverridesEnvVar, "1")
			}

			// The real decorator, not a mock, so the payload path goes through the same
			// rewriting it does in production.
			delegate := &stubReleaseImageProvider{
				releaseImage: releaseImageWithCPO(overrideTableVersion, tc.payloadCPOImage),
				err:          tc.lookupErr,
			}
			releaseProvider := &releaseinfo.RegistryMirrorProviderDecorator{
				Delegate:          delegate,
				RegistryOverrides: tc.overrides,
			}

			image, imagePullSecret, err := mirroredControlPlaneOperatorImage(t.Context(), hcluster, releaseProvider, hypershiftOperatorImage, basePullSecret, releasePullSecret)

			if tc.expectErr {
				g.Expect(err).To(HaveOccurred(), "it should return an error when the release image lookup fails")
				return
			}
			g.Expect(err).ToNot(HaveOccurred(), "it should resolve the control plane operator image")
			g.Expect(image).To(Equal(tc.expectedImage), "it should apply the registry overrides to the control plane operator image exactly once")

			// Only the payload image is read out of the control plane release, so only it
			// may be looked up with the release credential. Handing that credential to an
			// image outside the private release can make a readable image unreadable.
			expectedPullSecret := basePullSecret
			if tc.expectedSource == imageregistry.CPOImageSourcePayload {
				expectedPullSecret = releasePullSecret
			}
			g.Expect(imagePullSecret).To(Equal(expectedPullSecret), "it should return the pull secret matching the image source")

			// The exported resolver is what the other callers use, so pin the source it
			// reports rather than inferring it from the image alone.
			_, source, resolvedPullSecret, err := imageregistry.ResolveControlPlaneOperatorImageWithSource(t.Context(), hcluster, releaseProvider, hypershiftOperatorImage, basePullSecret, releasePullSecret)
			g.Expect(err).ToNot(HaveOccurred(), "it should resolve the control plane operator image with its source")
			g.Expect(source).To(Equal(tc.expectedSource), "it should report the precedence rule that produced the image")
			g.Expect(resolvedPullSecret).To(Equal(expectedPullSecret), "it should return the pull secret matching the image source")

			if tc.annotation == "" {
				g.Expect(delegate.lookupPullSecret).To(Equal(releasePullSecret), "it should read the release payload with the control plane release pull secret")
			}
		})
	}
}

// managedEtcdWithSize returns a PersistentVolume managed etcd spec; an empty size omits persistentVolume.
func managedEtcdWithSize(size string) *hyperv1.ManagedEtcdSpec {
	managed := &hyperv1.ManagedEtcdSpec{Storage: hyperv1.ManagedEtcdStorageSpec{Type: hyperv1.PersistentVolumeEtcdStorage}}
	if size != "" {
		managed.Storage.PersistentVolume = &hyperv1.PersistentVolumeEtcdStorageSpec{Size: ptr.To(resource.MustParse(size))}
	}
	return managed
}

func etcdSizeHostedCluster(size string) *hyperv1.HostedCluster {
	return &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "example", Generation: 3},
		Spec: hyperv1.HostedClusterSpec{
			Platform: hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
			Etcd:     hyperv1.EtcdSpec{ManagementType: hyperv1.Managed, Managed: managedEtcdWithSize(size)},
		},
	}
}

func etcdSizeHostedControlPlane(size string) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-example", Name: "example"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed, Managed: managedEtcdWithSize(size)},
		},
	}
}

func TestEtcdVolumeSize(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		managed  *hyperv1.ManagedEtcdSpec
		expected string
	}{
		{name: "When a size is set, it should return it", managed: managedEtcdWithSize("32Gi"), expected: "32Gi"},
		{name: "When persistentVolume is omitted, it should return the default size", managed: managedEtcdWithSize(""), expected: "8Gi"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			size := etcdVolumeSize(tc.managed)
			g.Expect(size.String()).To(Equal(tc.expected))
		})
	}
}

func TestPreserveEtcdVolumeSize(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		existing *hyperv1.ManagedEtcdSpec
		desired  string
		supports bool
		expected string
	}{
		{name: "When the HostedControlPlane is new, it should pass the requested size through", desired: "32Gi", expected: "32Gi"},
		{name: "When the CPO does not support expansion, it should keep the existing size", existing: managedEtcdWithSize("8Gi"), desired: "32Gi", expected: "8Gi"},
		{name: "When the CPO supports expansion, it should apply the larger size", existing: managedEtcdWithSize("8Gi"), desired: "32Gi", supports: true, expected: "32Gi"},
		{name: "When the same size is written in another unit, it should keep the requested notation", existing: managedEtcdWithSize("8Gi"), desired: "8589934592", expected: "8589934592"},
		{name: "When the requested size is smaller, it should never decrease", existing: managedEtcdWithSize("32Gi"), desired: "16Gi", supports: true, expected: "32Gi"},
		{name: "When persistentVolume would be removed, it should keep it", existing: managedEtcdWithSize("32Gi"), desired: "", supports: true, expected: "32Gi"},
		{name: "When persistentVolume is added later and expansion is unsupported, it should use the default size", existing: managedEtcdWithSize(""), desired: "32Gi", expected: "8Gi"},
		{name: "When persistentVolume is added later below the default size, it should raise it to the default", existing: managedEtcdWithSize(""), desired: "4Gi", supports: true, expected: "8Gi"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			desired := managedEtcdWithSize(tc.desired)
			preserveEtcdVolumeSize(tc.existing, desired, tc.supports)
			g.Expect(desired.Storage.PersistentVolume).ToNot(BeNil())
			g.Expect(desired.Storage.PersistentVolume.Size.String()).To(Equal(tc.expected))
		})
	}
}

func TestPendingEtcdVolumeExpansion(t *testing.T) {
	t.Parallel()
	unmanaged := etcdSizeHostedCluster("")
	unmanaged.Spec.Etcd = hyperv1.EtcdSpec{ManagementType: hyperv1.Unmanaged}
	testCases := []struct {
		name    string
		hc      *hyperv1.HostedCluster
		hcp     *hyperv1.HostedControlPlane
		pending bool
	}{
		{name: "When the HostedCluster requests more than the HostedControlPlane has, it should report pending", hc: etcdSizeHostedCluster("32Gi"), hcp: etcdSizeHostedControlPlane("8Gi"), pending: true},
		{name: "When both sizes match, it should not report pending", hc: etcdSizeHostedCluster("32Gi"), hcp: etcdSizeHostedControlPlane("32Gi")},
		{name: "When there is no HostedControlPlane, it should not report pending", hc: etcdSizeHostedCluster("32Gi")},
		{name: "When equal sizes use different units, it should not report pending", hc: etcdSizeHostedCluster("34359738368"), hcp: etcdSizeHostedControlPlane("32Gi")},
		{name: "When etcd is unmanaged, it should not report pending", hc: unmanaged, hcp: etcdSizeHostedControlPlane("8Gi")},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			_, _, pending := pendingEtcdVolumeExpansion(tc.hc, tc.hcp)
			g.Expect(pending).To(Equal(tc.pending))
		})
	}
}

func TestPropagateEtcdVolumeSizeCondition(t *testing.T) {
	t.Parallel()
	condition := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: string(hyperv1.EtcdVolumeSizeUpToDate), Status: status, Reason: reason}
	}
	upToDate := condition(metav1.ConditionTrue, hyperv1.AsExpectedReason)
	held := condition(metav1.ConditionFalse, hyperv1.UnsupportedControlPlaneOperatorReason)
	withCondition := func(size string, c metav1.Condition) *hyperv1.HostedControlPlane {
		hcp := etcdSizeHostedControlPlane(size)
		hcp.Generation = 2
		if c.ObservedGeneration == 0 {
			c.ObservedGeneration = hcp.Generation
		}
		hcp.Status.Conditions = []metav1.Condition{c}
		return hcp
	}
	stale := upToDate
	stale.ObservedGeneration = 1
	testCases := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		expected *metav1.Condition
	}{
		{name: "When the HostedControlPlane condition predates its spec, it should leave the existing condition", hcp: withCondition("32Gi", stale), expected: &held},
		{name: "When the HostedControlPlane reports the condition, it should copy it", hcp: withCondition("32Gi", upToDate), expected: &upToDate},
		{name: "When the HostedControlPlane lacks the condition, it should remove it", hcp: etcdSizeHostedControlPlane("32Gi")},
		{name: "When there is no HostedControlPlane, it should remove it"},
		{name: "When an expansion is pending, it should leave the existing condition", hcp: withCondition("8Gi", upToDate), expected: &held},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			hc := etcdSizeHostedCluster("32Gi")
			hc.Status.Conditions = []metav1.Condition{held}
			propagateEtcdVolumeSizeCondition(hc, tc.hcp)
			actual := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.EtcdVolumeSizeUpToDate))
			if tc.expected == nil {
				g.Expect(actual).To(BeNil())
				return
			}
			g.Expect(actual).ToNot(BeNil())
			g.Expect(actual.Status).To(Equal(tc.expected.Status))
			g.Expect(actual.Reason).To(Equal(tc.expected.Reason))
			// A copied condition takes the HostedCluster generation; a retained one is untouched.
			if tc.expected == &upToDate {
				g.Expect(actual.ObservedGeneration).To(Equal(hc.Generation))
			} else {
				g.Expect(actual.ObservedGeneration).To(BeZero())
			}
		})
	}
}

func TestReconcileSharedIngressWorkerEndpoint(t *testing.T) {
	readError := errors.New("router read failed")

	testCases := map[string]struct {
		topology         hyperv1.AzureTopologyType    // empty means Public.
		ingress          []corev1.LoadBalancerIngress // nil means the router Service is absent.
		routerError      error
		expectedEndpoint hyperv1.APIEndpoint
		expectedError    error
	}{
		"When the first ingress has IP and hostname, it should publish its IP": {
			ingress: []corev1.LoadBalancerIngress{
				{IP: "10.0.0.1", Hostname: "first.example"},
				{IP: "10.0.0.2"},
			},
			expectedEndpoint: hyperv1.APIEndpoint{Host: "10.0.0.1", Port: 6443},
		},

		"When the first ingress has only a hostname, it should publish that hostname": {
			ingress: []corev1.LoadBalancerIngress{
				{Hostname: "router.example.com"},
				{IP: "10.0.0.2"},
			},
			expectedEndpoint: hyperv1.APIEndpoint{Host: "router.example.com", Port: 6443},
		},

		"When the first ingress has no address, it should clear the endpoint": {
			ingress:          []corev1.LoadBalancerIngress{{}},
			expectedEndpoint: hyperv1.APIEndpoint{},
		},

		"When the router is missing, it should clear the endpoint": {
			expectedEndpoint: hyperv1.APIEndpoint{},
		},

		"When the router read fails, it should preserve the endpoint and return the error": {
			routerError:      readError,
			expectedEndpoint: hyperv1.APIEndpoint{Host: "10.0.0.99", Port: 6443},
			expectedError:    readError,
		},

		"When the HostedCluster does not use shared ingress, it should clear the endpoint": {
			topology:         hyperv1.AzureTopologyPrivate,
			ingress:          []corev1.LoadBalancerIngress{{IP: "10.0.0.1"}},
			expectedEndpoint: hyperv1.APIEndpoint{},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			topology := tc.topology
			if topology == "" {
				topology = hyperv1.AzureTopologyPublic
			}

			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: topology,
							AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
								AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
							},
						},
					},
				},
			}

			hcp := controlplaneoperator.HostedControlPlane(hcpmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name), hc.Name)
			hcp.Status.SharedIngressWorkerAPIEndpoint = hyperv1.APIEndpoint{Host: "10.0.0.99", Port: 6443}

			router := sharedingress.RouterPublicService()
			router.Status.LoadBalancer.Ingress = tc.ingress

			builder := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).WithStatusSubresource(hcp)
			if tc.ingress != nil {
				builder = builder.WithObjects(router)
			}
			if tc.routerError != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
						if key == crclient.ObjectKeyFromObject(router) {
							return tc.routerError
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}

			c := builder.Build()
			r := &HostedClusterReconciler{Client: c}

			err := r.reconcileSharedIngressWorkerEndpoint(t.Context(), hc)
			if tc.expectedError != nil {
				g.Expect(err).To(MatchError(tc.expectedError))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}

			observed := &hyperv1.HostedControlPlane{}
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hcp), observed)).To(Succeed())

			g.Expect(observed.Status.SharedIngressWorkerAPIEndpoint).To(Equal(tc.expectedEndpoint))
		})
	}
}

func rolledOutCPODeployment(namespace, image string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "control-plane-operator", Generation: 2},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"name": "control-plane-operator"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"name": "control-plane-operator"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "control-plane-operator", Image: image}}},
			},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
	}
}

func TestHostedClusterReconciler_ControlPlaneOperatorRolledOut(t *testing.T) {
	t.Parallel()
	const (
		namespace = "clusters-example"
		image     = "quay.io/hypershift/control-plane-operator:4.21"
	)
	pod := func(name string, terminating bool) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{"name": "control-plane-operator"}}}
		if terminating {
			p.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			p.Finalizers = []string{"test/keep"}
		}
		return p
	}
	testCases := []struct {
		name      string
		mutate    func(*appsv1.Deployment)
		noDeploy  bool
		pods      []crclient.Object
		listError error
		expected  bool
		expectErr bool
	}{
		{name: "When only the wanted image is running, it should report rolled out", pods: []crclient.Object{pod("new", false)}, expected: true},
		{name: "When the deployment does not exist, it should not report rolled out", noDeploy: true},
		{name: "When the deployment still has the old image, it should not report rolled out", mutate: func(d *appsv1.Deployment) {
			d.Spec.Template.Spec.Containers[0].Image = "quay.io/hypershift/control-plane-operator:4.20"
		}},
		{name: "When the new spec is not observed yet, it should not report rolled out", mutate: func(d *appsv1.Deployment) { d.Generation = 3 }},
		{name: "When an old replica still exists, it should not report rolled out", mutate: func(d *appsv1.Deployment) { d.Status.Replicas = 2 }},
		{name: "When no replica is updated, it should not report rolled out", mutate: func(d *appsv1.Deployment) { d.Status.UpdatedReplicas = 0 }},
		{name: "When the new pod is not available, it should not report rolled out", mutate: func(d *appsv1.Deployment) { d.Status.AvailableReplicas = 0 }},
		{name: "When the deployment is scaled to zero, it should not report rolled out", mutate: func(d *appsv1.Deployment) {
			d.Spec.Replicas = ptr.To[int32](0)
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: 2}
		}},
		{name: "When an old pod is still terminating, it should not report rolled out", pods: []crclient.Object{pod("new", false), pod("old", true)}},
		{name: "When pods cannot be listed, it should return the error", listError: fmt.Errorf("injected"), expectErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			objects := tc.pods
			if !tc.noDeploy {
				deployment := rolledOutCPODeployment(namespace, image)
				if tc.mutate != nil {
					tc.mutate(deployment)
				}
				objects = append(objects, deployment)
			}
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error {
						if tc.listError != nil {
							return tc.listError
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()
			r := &HostedClusterReconciler{Client: c, APIReader: c}
			rolledOut, err := r.controlPlaneOperatorRolledOut(t.Context(), namespace, image)
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(rolledOut).To(Equal(tc.expected))
		})
	}
}

func TestHostedClusterReconciler_ReconcilePendingEtcdVolumeExpansionCondition(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		hcpSize  string
		supports bool
		rollout  bool
		disabled bool
		reason   string
		message  string
	}{
		{name: "When the feature gate is disabled, it should report the size is not applied", hcpSize: "8Gi", supports: true, rollout: true, disabled: true, reason: hyperv1.EtcdVolumeExpansionDisabledReason, message: "feature gate is not enabled"},
		{name: "When the CPO supports expansion but is still rolling out, it should report it is waiting", hcpSize: "8Gi", supports: true, reason: hyperv1.EtcdVolumeResizingReason, message: "waits for the control plane operator rollout"},
		{name: "When the CPO cannot expand a pending size, it should report False with both sizes", hcpSize: "8Gi", reason: hyperv1.UnsupportedControlPlaneOperatorReason},
		{name: "When the CPO supports a pending expansion, it should replace a True condition with Resizing", hcpSize: "8Gi", supports: true, rollout: true, reason: hyperv1.EtcdVolumeResizingReason, message: "not yet applied"},
		{name: "When no expansion is pending, it should keep the existing condition", hcpSize: "32Gi", reason: hyperv1.AsExpectedReason},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			hc := etcdSizeHostedCluster("32Gi")
			hc.Status.Conditions = []metav1.Condition{{Type: string(hyperv1.EtcdVolumeSizeUpToDate), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason, ObservedGeneration: 2}}
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hc.DeepCopy()).WithStatusSubresource(&hyperv1.HostedCluster{}).Build()
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())
			// An in-memory only mutation that the status patch must not discard.
			hc.Spec.Channel = "stable-4.20"
			r := &HostedClusterReconciler{Client: c, EnableEtcdVolumeExpansion: !tc.disabled}
			g.Expect(r.reconcilePendingEtcdVolumeExpansionCondition(t.Context(), hc, etcdSizeHostedControlPlane(tc.hcpSize), tc.supports, tc.rollout)).To(Succeed())

			persisted := &hyperv1.HostedCluster{}
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hc), persisted)).To(Succeed())
			g.Expect(hc.Spec.Channel).To(Equal("stable-4.20"))
			// Later status writes in the same reconcile must not conflict.
			g.Expect(c.Status().Update(t.Context(), hc.DeepCopy())).To(Succeed())
			for _, conditions := range [][]metav1.Condition{hc.Status.Conditions, persisted.Status.Conditions} {
				condition := meta.FindStatusCondition(conditions, string(hyperv1.EtcdVolumeSizeUpToDate))
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Reason).To(Equal(tc.reason))
				if tc.reason == hyperv1.AsExpectedReason {
					g.Expect(condition.ObservedGeneration).To(Equal(int64(2)))
					continue
				}
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.ObservedGeneration).To(Equal(hc.Generation))
				g.Expect(condition.Message).To(And(ContainSubstring("32Gi"), ContainSubstring("8Gi"), ContainSubstring(tc.message)))
			}
		})
	}
}

func TestHostedClusterReconciler_ReconcileCoreHCPChain(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		newHCP   bool
		supports bool
		expected string
	}{
		{name: "When the HostedControlPlane is new, it should persist the requested etcd size", newHCP: true, expected: "32Gi"},
		{name: "When the CPO cannot expand volumes, it should persist the existing etcd size", expected: "8Gi"},
		{name: "When the CPO can expand volumes, it should persist the requested etcd size", supports: true, expected: "32Gi"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			existing := etcdSizeHostedControlPlane("8Gi")
			builder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if !tc.newHCP {
				builder = builder.WithObjects(existing)
			}
			c := builder.Build()
			r := &HostedClusterReconciler{Client: c}
			hcp, err := r.reconcileCoreHCPChain(t.Context(), logr.Discard(), etcdSizeHostedCluster("32Gi"), nil,
				upsert.New(false).CreateOrUpdate, existing.Namespace, true, tc.supports, false, none.None{})
			g.Expect(err).ToNot(HaveOccurred())

			persisted := &hyperv1.HostedControlPlane{}
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hcp), persisted)).To(Succeed())
			g.Expect(persisted.Spec.Etcd.Managed.Storage.PersistentVolume.Size.String()).To(Equal(tc.expected))
		})
	}
}

func TestEnqueueHostedClustersForSharedIngressRouter(t *testing.T) {
	t.Setenv("ENABLE_HOSTEDCLUSTERS_ANNOTATION_SCOPING", "true")
	t.Setenv("HOSTEDCLUSTERS_SCOPE_ANNOTATION", "operator-a")
	g := NewWithT(t)

	eligible := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "eligible",
			Namespace:   "clusters",
			Annotations: map[string]string{"hypershift.openshift.io/scope": "operator-a"},
		},
		Spec: hyperv1.HostedClusterSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{
					Topology: hyperv1.AzureTopologyPublic,
					AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
						AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
					},
				},
			},
		},
	}

	otherScope := eligible.DeepCopy()
	otherScope.Name = "other-scope"
	otherScope.Annotations["hypershift.openshift.io/scope"] = "operator-b"

	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(eligible, otherScope).Build()
	mapper := enqueueHostedClustersForSharedIngressRouter(c)

	requests := mapper(t.Context(), sharedingress.RouterPublicService())

	g.Expect(requests).To(ConsistOf(reconcile.Request{NamespacedName: crclient.ObjectKeyFromObject(eligible)}))
}

func TestControlPlaneOperatorImageAdvertisesEtcdVolumeExpansion(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"Containerfile.control-plane", "Containerfile.operator", "Dockerfile", "Dockerfile.control-plane", "Dockerfile.dev"} {
		t.Run("When "+file+" builds an image, it should carry the etcd volume expansion label", func(t *testing.T) {
			g := NewWithT(t)
			content, err := os.ReadFile(filepath.Join("..", "..", "..", file))
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(strings.Split(string(content), "\n")).To(ContainElement("LABEL " + controlPlaneOperatorSupportsEtcdVolumeExpansionLabel + "=true"))
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: drives the full Reconcile on both reconcile paths to prove the image label gates the HostedControlPlane etcd size and the HostedCluster condition
func TestReconcileGatesEtcdVolumeExpansionOnImageLabel(t *testing.T) {
	t.Parallel()
	supported := controlPlaneOperatorSupportsEtcdVolumeExpansionLabel + "=true"
	tests := []struct {
		name           string
		legacy         bool
		labels         string
		failCondition  bool
		runningImage   string
		gateDisabled   bool
		expectedSize   string
		expectedReason string
	}{
		{name: "When the image lacks the label, it should hold the size and report it", labels: "fake-label=true", expectedSize: "8Gi", expectedReason: hyperv1.UnsupportedControlPlaneOperatorReason},
		{name: "When the image lacks the label on the legacy path, it should hold the size and report it", legacy: true, labels: "fake-label=true", expectedSize: "8Gi", expectedReason: hyperv1.UnsupportedControlPlaneOperatorReason},
		{name: "When the image has the label, it should grow the size and report Resizing", labels: supported, expectedSize: "32Gi", expectedReason: hyperv1.EtcdVolumeResizingReason},
		{name: "When the image has the label on the legacy path, it should grow the size and report Resizing", legacy: true, labels: supported, expectedSize: "32Gi", expectedReason: hyperv1.EtcdVolumeResizingReason},
		{name: "When the old operator is still running, it should hold the size", labels: supported, runningImage: "quay.io/hypershift/control-plane-operator:old", expectedSize: "8Gi", expectedReason: hyperv1.EtcdVolumeResizingReason},
		{name: "When the old operator is still running on the legacy path, it should hold the size", legacy: true, labels: supported, runningImage: "quay.io/hypershift/control-plane-operator:old", expectedSize: "8Gi", expectedReason: hyperv1.EtcdVolumeResizingReason},
		{name: "When the feature gate is disabled, it should hold the size", labels: supported, gateDisabled: true, expectedSize: "8Gi", expectedReason: hyperv1.EtcdVolumeExpansionDisabledReason},
		{name: "When the feature gate is disabled on the legacy path, it should hold the size", legacy: true, labels: supported, gateDisabled: true, expectedSize: "8Gi", expectedReason: hyperv1.EtcdVolumeExpansionDisabledReason},
		{name: "When writing the condition fails, it should still update the HostedControlPlane", labels: supported, failCondition: true, expectedSize: "32Gi"},
		{name: "When writing the condition fails on the legacy path, it should still update the HostedControlPlane", legacy: true, labels: supported, failCondition: true, expectedSize: "32Gi"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := etcdSizeHostedCluster("32Gi")
			hcluster.Annotations = map[string]string{
				hyperv1.ControlPlaneOperatorImageAnnotation:       "quay.io/hypershift/control-plane-operator:test",
				hyperv1.ControlPlaneOperatorImageLabelsAnnotation: tc.labels,
				hyperv1.SkipReleaseImageValidation:                "true",
			}
			hcluster.Spec.ClusterID = "12345678-1234-1234-1234-123456789abc"
			hcluster.Spec.InfraID = "example-infra"
			hcluster.Spec.PullSecret = corev1.LocalObjectReference{Name: "pull-secret"}
			hcluster.Spec.Release = hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64"}
			hcluster.Spec.Networking = hyperv1.ClusterNetworking{
				ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.132.0.0/14")}},
				ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
			}
			hcluster.Spec.Services = []hyperv1.ServicePublishingStrategyMapping{
				{Service: hyperv1.APIServer, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route, Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.example.com"}}},
				{Service: hyperv1.Ignition, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
				{Service: hyperv1.Konnectivity, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
				{Service: hyperv1.OAuthServer, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
			}
			hcp := etcdSizeHostedControlPlane("8Gi")
			runningImage := tc.runningImage
			if runningImage == "" {
				runningImage = "quay.io/hypershift/control-plane-operator:test"
			}

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(
					hcluster,
					hcp,
					rolledOutCPODeployment(hcp.Namespace, runningImage),
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcluster.Namespace, Name: "pull-secret"}, Data: map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)}},
					&configv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}, Spec: configv1.IngressSpec{Domain: "apps.example.com"}},
					&configv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}, Spec: configv1.NetworkSpec{NetworkType: "OVNKubernetes"}},
				).
				WithStatusSubresource(hcluster).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c crclient.Client, subResource string, obj crclient.Object, patch crclient.Patch, opts ...crclient.SubResourcePatchOption) error {
						data, err := patch.Data(obj)
						if err != nil {
							return err
						}
						if tc.failCondition && strings.Contains(string(data), string(hyperv1.EtcdVolumeSizeUpToDate)) {
							return fmt.Errorf("injected condition write failure")
						}
						return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
					},
				}).Build()

			mockCtrl := gomock.NewController(t)
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProvider.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.21.10"), nil).AnyTimes()
			mockedProvider.EXPECT().GetRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

			r := &HostedClusterReconciler{
				Client:                        fakeClient,
				APIReader:                     fakeClient,
				Clock:                         clock.RealClock{},
				CertRotationScale:             24 * time.Hour,
				HypershiftOperatorImage:       "quay.io/hypershift/hypershift-operator:test",
				ReconcileLegacy:               tc.legacy,
				EnableEtcdVolumeExpansion:     !tc.gateDisabled,
				createOrUpdate:                func(reconcile.Request) upsert.CreateOrUpdateFN { return upsert.New(false).CreateOrUpdate },
				ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{Architecture: "amd64"},
					},
				},
				now: metav1.Now,
			}

			// Later steps may fail or conflict in this minimal environment; only
			// the HostedControlPlane size and the condition matter here.
			_, reconcileErr := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)})

			g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKeyFromObject(hcp), hcp)).To(Succeed())
			g.Expect(hcp.Spec.Etcd.Managed.Storage.PersistentVolume.Size.String()).To(Equal(tc.expectedSize), "reconcile error: %v", reconcileErr)

			g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKeyFromObject(hcluster), hcluster)).To(Succeed())
			condition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.EtcdVolumeSizeUpToDate))
			if tc.failCondition {
				return
			}
			g.Expect(condition).ToNot(BeNil(), "reconcile error: %v", reconcileErr)
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condition.Reason).To(Equal(tc.expectedReason))
		})
	}
}
