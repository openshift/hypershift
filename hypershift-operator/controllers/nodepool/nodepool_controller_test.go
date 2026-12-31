package nodepool

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	haproxy "github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/apiserver-haproxy"
	"github.com/openshift/hypershift/hypershift-operator/controllers/sharedingress"
	ignserver "github.com/openshift/hypershift/ignition-server/controllers"
	kvinfra "github.com/openshift/hypershift/kubevirtexternalinfra"
	npconstants "github.com/openshift/hypershift/pkg/nodepool"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/releaseinfo"
	fakereleaseprovider "github.com/openshift/hypershift/support/releaseinfo/fake"
	"github.com/openshift/hypershift/support/releaseinfo/fixtures"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	"github.com/openshift/hypershift/support/upsert"
	fakeimagemetadataprovider "github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	configv1 "github.com/openshift/api/config/v1"
	docker10 "github.com/openshift/api/image/docker10"
	imagev1 "github.com/openshift/api/image/v1"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	crconditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	ignitionapi "github.com/coreos/ignition/v2/config/v3_2/types"
	"github.com/coreos/stream-metadata-go/stream"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/vincent-petithory/dataurl"
)

func TestIsUpdatingConfig(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		nodePool *hyperv1.NodePool
		target   string
		expect   bool
	}{
		{
			name: "When strings match, it should not update",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						nodePoolAnnotationCurrentRolloutConfig: "same",
					},
				},
			},
			target: "same",
			expect: false,
		},
		{
			name: "When strings do not match, it should update",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						nodePoolAnnotationCurrentRolloutConfig: "config1",
					},
				},
			},
			target: "config2",
			expect: true,
		},
		{
			name: "it is not updating when annotation is absent",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			target: "config1",
			expect: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(isUpdatingConfig(tc.nodePool, tc.target)).To(Equal(tc.expect))
		})
	}
}

func TestIsUpdatingVersion(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		nodePool *hyperv1.NodePool
		target   string
		expect   bool
	}{
		{
			name: "When strings match, it should not update",
			nodePool: &hyperv1.NodePool{
				Status: hyperv1.NodePoolStatus{
					Version: "same",
				},
			},
			target: "same",
			expect: false,
		},
		{
			name: "When strings do not match, it should update",
			nodePool: &hyperv1.NodePool{
				Status: hyperv1.NodePoolStatus{
					Version: "v1",
				},
			},
			target: "v2",
			expect: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(isUpdatingVersion(tc.nodePool, tc.target)).To(Equal(tc.expect))
		})
	}
}

func TestIsAutoscalingEnabled(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		nodePool *hyperv1.NodePool
		expect   bool
	}{
		{
			name: "When the struct is not nil and has no values, it should be enabled",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 0,
					},
				},
			},
			expect: true,
		},
		{
			name: "When the struct is not nil and has values, it should be enabled",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](1),
						Max: 2,
					},
				},
			},
			expect: true,
		},
		{
			name: "When the struct is nil, it should not be enabled",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{},
			},
			expect: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(isAutoscalingEnabled(tc.nodePool)).To(Equal(tc.expect))
		})
	}
}

func TestValidateManagement(t *testing.T) {
	t.Parallel()
	intstrPointer1 := intstr.FromInt(1)
	testCases := []struct {
		name     string
		nodePool *hyperv1.NodePool
		error    bool
	}{
		{
			name: "When bad upgradeType is set, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						UpgradeType: "bad",
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy:      hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: nil,
						},
					},
				},
			},
			error: true,
		},
		{
			name: "When Replace type has no Replace settings, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
					},
				},
			},
			error: true,
		},
		{
			name: "When Replace type has bad strategy, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: "bad",
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &intstrPointer1,
								MaxSurge:       &intstrPointer1,
							},
						},
					},
				},
			},
			error: true,
		},
		{
			name: "When Replace type has RollingUpdate strategy and no rollingUpdate settings, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy:      hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: nil,
						},
					},
				},
			},
			error: true,
		},
		{
			name: "When Replace type has RollingUpdate strategy and RollingUpdate settings, it should pass",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &intstrPointer1,
								MaxSurge:       &intstrPointer1,
							},
						},
					},
				},
			},
			error: false,
		},
		{
			name: "When Replace type has OnDelete strategy, it should pass",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyOnDelete,
						},
					},
				},
			},
			error: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			err := validateManagement(tc.nodePool)
			if tc.error {
				g.Expect(err).Should(HaveOccurred())
				return
			}
			g.Expect(err).ShouldNot(HaveOccurred())
		})
	}
}

func TestValidateInfraID(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)
	err := validateInfraID("")
	g.Expect(err).To(HaveOccurred())

	err = validateInfraID("123")
	g.Expect(err).ToNot(HaveOccurred())
}

func TestGetName(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	alphaNumeric := regexp.MustCompile(`^[a-z0-9]*$`)
	base := "infraID-clusterName" // length 19
	suffix := "nodePoolName"      // length 12
	length := len(base) + len(suffix)

	// When maxLength == base+suffix
	name := getName(base, suffix, length)
	g.Expect(alphaNumeric.MatchString(string(name[0]))).To(BeTrue())

	// When maxLength < base+suffix
	name = getName(base, suffix, length-1)
	g.Expect(alphaNumeric.MatchString(string(name[0]))).To(BeTrue())

	// When maxLength > base+suffix
	name = getName(base, suffix, length+1)
	g.Expect(alphaNumeric.MatchString(string(name[0]))).To(BeTrue())
}

func TestGetNodePoolNamespacedName(t *testing.T) {
	t.Parallel()
	testControlPlaneNamespace := "control-plane-ns"
	testNodePoolNamespace := "clusters"
	testNodePoolName := "nodepool-1"
	testCases := []struct {
		name                  string
		nodePoolName          string
		controlPlaneNamespace string
		hostedControlPlane    *hyperv1.HostedControlPlane
		expect                string
		error                 bool
	}{
		{
			name:                  "When HostedControlPlane has cluster annotation, it should return correct NodePool namespaced name",
			nodePoolName:          testNodePoolName,
			controlPlaneNamespace: testControlPlaneNamespace,
			hostedControlPlane: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: testControlPlaneNamespace,
					Annotations: map[string]string{
						k8sutil.HostedClusterAnnotation: types.NamespacedName{Name: "hosted-cluster-1", Namespace: testNodePoolNamespace}.String(),
					},
				},
			},
			expect: types.NamespacedName{Name: testNodePoolName, Namespace: testNodePoolNamespace}.String(),
			error:  false,
		},
		{
			name:                  "When HostedControlPlane is missing HostedClusterAnnotation, it should fail",
			nodePoolName:          testNodePoolName,
			controlPlaneNamespace: testControlPlaneNamespace,
			hostedControlPlane: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: testControlPlaneNamespace,
				},
			},
			expect: "",
			error:  true,
		},
		{
			name:                  "When HostedControlPlane does not exist, it should fail",
			nodePoolName:          testNodePoolName,
			controlPlaneNamespace: testControlPlaneNamespace,
			hostedControlPlane:    nil,
			expect:                "",
			error:                 true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			var r NodePoolReconciler
			if tc.hostedControlPlane == nil {
				r = NodePoolReconciler{
					Client: fake.NewClientBuilder().WithObjects().Build(),
				}
			} else {
				r = NodePoolReconciler{
					Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.hostedControlPlane).Build(),
				}
			}

			got, err := r.getNodePoolNamespacedName(testNodePoolName, testControlPlaneNamespace)

			if tc.error {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			if diff := cmp.Diff(got.String(), tc.expect); diff != "" {
				t.Errorf("actual NodePool namespaced name differs from expected: %s", diff)
				t.Logf("got: %s \n, expected: \n %s", got, tc.expect)
			}
		})
	}
}

func TestNodepoolDeletionDoesntRequireHCluster(t *testing.T) {
	t.Parallel()
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "some-nodepool",
			Namespace:  "clusters",
			Finalizers: []string{finalizer},
		},
	}

	ctx := t.Context()
	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(nodePool).Build()
	if err := c.Delete(ctx, nodePool); err != nil {
		t.Fatalf("failed to delete nodepool: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(nodePool), nodePool); err != nil {
		t.Errorf("expected to be able to get nodepool after deletion because of finalizer, but got err: %v", err)
	}

	r := &NodePoolReconciler{
		Client:               c,
		KubevirtInfraClients: newKVInfraMapMock([]client.Object{nodePool}),
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(nodePool)}); err != nil {
		t.Fatalf("reconciliation failed: %v", err)
	}

	if err := c.Get(ctx, client.ObjectKeyFromObject(nodePool), nodePool); !apierrors.IsNotFound(err) {
		t.Errorf("expected to get NotFound after deleted nodePool was reconciled, got %v", err)
	}
}

func TestCreateValidGeneratedPayloadCondition(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name                    string
		tokenSecret             *corev1.Secret
		tokenSecretDoesNotExist bool
		expectedCondition       *hyperv1.NodePoolCondition
	}{
		{
			name: "When token secret is not found, it should report it in the condition",
			tokenSecret: &corev1.Secret{
				TypeMeta: metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test",
				},
			},
			tokenSecretDoesNotExist: true,
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidGeneratedPayloadConditionType,
				Status:             corev1.ConditionFalse,
				Severity:           "",
				LastTransitionTime: metav1.Time{},
				Reason:             hyperv1.NodePoolNotFoundReason,
				Message:            "secrets \"test\" not found",
				ObservedGeneration: 1,
			},
		},
		{
			name: "When token secret has data, it should report it in the condition",
			tokenSecret: &corev1.Secret{
				TypeMeta: metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test",
				},
				Data: map[string][]byte{
					ignserver.TokenSecretReasonKey:  []byte(hyperv1.AsExpectedReason),
					ignserver.TokenSecretMessageKey: []byte("Payload generated successfully"),
				},
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidGeneratedPayloadConditionType,
				Status:             corev1.ConditionTrue,
				Severity:           "",
				LastTransitionTime: metav1.Time{},
				Reason:             hyperv1.AsExpectedReason,
				Message:            "Payload generated successfully",
				ObservedGeneration: 1,
			},
		},
		{
			name: "When token secret has no data, it should report unknown in the condition",
			tokenSecret: &corev1.Secret{
				TypeMeta: metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test",
				},
				Data: map[string][]byte{},
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidGeneratedPayloadConditionType,
				Status:             corev1.ConditionUnknown,
				Severity:           "",
				Reason:             "",
				Message:            "Unable to get status data from token secret",
				LastTransitionTime: metav1.Time{},
				ObservedGeneration: 1,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			var client client.Client
			if tc.tokenSecretDoesNotExist {
				client = fake.NewClientBuilder().WithObjects().Build()
			} else {
				client = fake.NewClientBuilder().WithObjects(tc.tokenSecret).Build()
			}

			r := NodePoolReconciler{
				Client: client,
			}

			got, err := r.createValidGeneratedPayloadCondition(t.Context(), tc.tokenSecret, 1)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(got).To(BeEquivalentTo(tc.expectedCondition))
		})
	}
}

func TestDefaultNodePoolAMI(t *testing.T) {
	t.Parallel()

	basicReleaseImage := &releaseinfo.ReleaseImage{
		StreamMetadata: &stream.Stream{
			Architectures: map[string]stream.Arch{
				"x86_64": {
					Images: stream.Images{
						Aws: &stream.AwsImage{
							Regions: map[string]stream.SingleImage{
								"us-east-1": {Release: "4.12.0", Image: "us-east-1-x86_64-image"},
							},
						},
					},
				},
				"aarch64": {
					Images: stream.Images{
						Aws: &stream.AwsImage{
							Regions: map[string]stream.SingleImage{
								"us-east-1": {Release: "4.12.0", Image: "us-east-1-aarch64-image"},
								"us-west-1": {Release: "4.12.0", Image: ""},
							},
						},
					},
				},
			},
		},
	}

	defaultStream, osStreams, err := releaseinfo.DeserializeImageMetadata(fixtures.CoreOSBootImagesYAML_5_0)
	if err != nil {
		t.Fatalf("failed to parse multi-stream fixture: %v", err)
	}
	multiStreamReleaseImage := &releaseinfo.ReleaseImage{StreamMetadata: defaultStream, OSStreams: osStreams}

	testCases := []struct {
		name          string
		region        string
		specifiedArch string
		rhelStream    string
		releaseImage  *releaseinfo.ReleaseImage
		expectedImage string
		expectedErr   string
	}{
		// --- Happy paths ---
		{
			name:          "When resolving amd64 AMI it should return the correct image",
			region:        "us-east-1",
			specifiedArch: "amd64",
			releaseImage:  basicReleaseImage,
			expectedImage: "us-east-1-x86_64-image",
		},
		{
			name:          "When resolving arm64 AMI it should return the correct image",
			region:        "us-east-1",
			specifiedArch: "arm64",
			releaseImage:  basicReleaseImage,
			expectedImage: "us-east-1-aarch64-image",
		},
		{
			name:          "When resolving rhel-9 stream it should return the rhel-9 AMI",
			region:        "us-east-1",
			specifiedArch: "amd64",
			rhelStream:    "rhel-9",
			releaseImage:  multiStreamReleaseImage,
			expectedImage: "ami-06a6b025350ff1e23",
		},
		{
			name:          "When resolving rhel-10 stream it should return the rhel-10 AMI",
			region:        "us-east-1",
			specifiedArch: "amd64",
			rhelStream:    "rhel-10",
			releaseImage:  multiStreamReleaseImage,
			expectedImage: "ami-04b3d999e39d62c5b",
		},
		{
			name:          "When resolving rhel-10 arm64 stream it should return the rhel-10 arm64 AMI",
			region:        "us-east-1",
			specifiedArch: "arm64",
			rhelStream:    "rhel-10",
			releaseImage:  multiStreamReleaseImage,
			expectedImage: "ami-0d7237e6b04d9a9e1",
		},
		{
			name:          "When using default stream it should return the default AMI",
			region:        "us-east-1",
			specifiedArch: "amd64",
			releaseImage:  multiStreamReleaseImage,
			expectedImage: "ami-06a6b025350ff1e23",
		},
		// --- Sad paths ---
		{
			name:          "When region is not found it should return error",
			region:        "us-east-2",
			specifiedArch: "amd64",
			releaseImage:  basicReleaseImage,
			expectedErr:   `couldn't find AWS image for region "us-east-2"`,
		},
		{
			name:          "When architecture is not found it should return error",
			region:        "us-east-1",
			specifiedArch: "s390x",
			releaseImage:  basicReleaseImage,
			expectedErr:   `couldn't find OS metadata for architecture "s390x"`,
		},
		{
			name:          "When image data is empty for region it should return error",
			region:        "us-west-1",
			specifiedArch: "arm64",
			releaseImage:  basicReleaseImage,
			expectedErr:   `release image metadata has no image for region "us-west-1"`,
		},
		{
			name:          "When stream metadata is nil it should return error",
			region:        "us-east-1",
			specifiedArch: "amd64",
			releaseImage:  &releaseinfo.ReleaseImage{StreamMetadata: nil},
			expectedErr:   "couldn't resolve stream metadata: no default stream metadata available",
		},
		{
			name:          "When release image is nil it should return error",
			region:        "us-east-1",
			specifiedArch: "amd64",
			releaseImage:  nil,
			expectedErr:   "release image is nil",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			image, err := defaultNodePoolAMI(tc.region, tc.specifiedArch, tc.rhelStream, tc.releaseImage)
			if tc.expectedErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(Equal(tc.expectedErr))
				g.Expect(image).To(BeEmpty())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(image).To(Equal(tc.expectedImage))
			}
		})
	}
}

func TestGetHostedClusterVersion(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name                string
		versionStatus       *hyperv1.ClusterVersionStatus
		releaseImageVersion string
		expectedVersion     string
	}{
		{
			name:                "When version history status is empty, it should return release image version",
			releaseImageVersion: "4.15.0",
			expectedVersion:     "4.15.0",
		},
		{
			name: "When version history status has a completed entry, it should return the completed version",
			versionStatus: &hyperv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{
					{
						Version:        "4.14.0",
						CompletionTime: ptr.To(metav1.Now()),
					},
				},
			},
			releaseImageVersion: "4.15.0",
			expectedVersion:     "4.14.0",
		},
		{
			name: "When version history status has no completed entries, it should return release image version",
			versionStatus: &hyperv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{
					{
						Version:        "4.14.0",
						CompletionTime: nil,
					},
				},
			},
			releaseImageVersion: "4.15.0",
			expectedVersion:     "4.15.0",
		},
		{
			name: "When version history status has multiple entries, it should return the first completed version",
			versionStatus: &hyperv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{
					{
						Version:        "4.16.0",
						CompletionTime: nil,
					},
					{
						Version:        "4.15.0",
						CompletionTime: ptr.To(metav1.Now()),
					},
				},
			},
			releaseImageVersion: "4.16.0",
			expectedVersion:     "4.15.0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			releaseProvider := &fakereleaseprovider.FakeReleaseProvider{
				Version: tc.releaseImageVersion,
			}
			r := NodePoolReconciler{
				ReleaseProvider: releaseProvider,
			}
			hc := &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "image",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: tc.versionStatus,
				},
			}

			version, err := r.getHostedClusterVersion(t.Context(), hc, nil)
			g.Expect(err).ToNot(HaveOccurred())

			g.Expect(version).ToNot(BeNil())
			g.Expect(version.String()).To(Equal(tc.expectedVersion))
		})
	}
}

func TestFindMachineStatusCondition(t *testing.T) {
	for _, tc := range []struct {
		name          string
		machine       *capiv1.Machine
		conditionType string
		expected      *machineConditionResult
	}{
		{
			name: "When condition is False, it should return the condition values",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{
							Type:    capiv1.ReadyCondition,
							Status:  metav1.ConditionFalse,
							Reason:  "InstanceTerminated",
							Message: "i-0abc123def456 instance is in terminated state",
						},
					},
				},
			},
			conditionType: string(capiv1.ReadyCondition),
			expected: &machineConditionResult{
				Status:  metav1.ConditionFalse,
				Reason:  "InstanceTerminated",
				Message: "i-0abc123def456 instance is in terminated state",
			},
		},
		{
			name: "When neither has condition, it should return the zero value",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{
							Type:   capiv1.InfrastructureReadyCondition,
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			conditionType: string(capiv1.ReadyCondition),
			expected:      nil,
		},
		{
			name: "When condition is True, it should return the condition values",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{
							Type:    capiv1.ReadyCondition,
							Status:  metav1.ConditionTrue,
							Reason:  "InstanceProvisionStarted",
							Message: "started provisioning i-0abc123def456",
						},
					},
				},
			},
			conditionType: string(capiv1.ReadyCondition),
			expected: &machineConditionResult{
				Status:  metav1.ConditionTrue,
				Reason:  "InstanceProvisionStarted",
				Message: "started provisioning i-0abc123def456",
			},
		},
		{
			name: "When machine has no conditions, it should return the zero value",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{},
				},
			},
			conditionType: string(capiv1.ReadyCondition),
			expected:      nil,
		},
		{
			name: "When looking up MachineNodeHealthyCondition, it should return matching values",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{
							Type:   capiv1.ReadyCondition,
							Status: metav1.ConditionTrue,
						},
						{
							Type:    capiv1.MachineNodeHealthyCondition,
							Status:  metav1.ConditionFalse,
							Reason:  capiv1.NodeConditionsFailedV1Beta1Reason,
							Message: "Condition Ready on node is reporting status False",
						},
					},
				},
			},
			conditionType: string(capiv1.MachineNodeHealthyCondition),
			expected: &machineConditionResult{
				Status:  metav1.ConditionFalse,
				Reason:  capiv1.NodeConditionsFailedV1Beta1Reason,
				Message: "Condition Ready on node is reporting status False",
			},
		},
	} {
		t.Run(tc.name, func(tt *testing.T) {
			g := NewWithT(tt)
			result := findMachineStatusCondition(tc.machine, tc.conditionType)
			if tc.expected == nil {
				g.Expect(result).To(BeNil())
			} else {
				g.Expect(result).ToNot(BeNil())
				g.Expect(result.Status).To(Equal(tc.expected.Status))
				g.Expect(result.Reason).To(Equal(tc.expected.Reason))
				g.Expect(result.Message).To(Equal(tc.expected.Message))
			}
		})
	}
}

type testCondition struct {
	Status        corev1.ConditionStatus
	Reason        string
	Messages      []string
	MaxMessageLen int // if > 0, assert that len(cond.Message) <= this value
	MaxReasonLen  int // if > 0, assert that len(cond.Reason) <= this value
}

func (t *testCondition) Compare(g Gomega, cond *hyperv1.NodePoolCondition) {
	if t == nil {
		return
	}

	g.Expect(cond.Status).To(Equal(t.Status))
	if t.Reason != "" {
		g.Expect(cond.Reason).To(Equal(t.Reason))
	}

	for _, msg := range t.Messages {
		g.ExpectWithOffset(1, cond.Message).To(ContainSubstring(msg))
	}

	if t.MaxMessageLen > 0 {
		g.ExpectWithOffset(1, len(cond.Message)).To(BeNumerically("<=", t.MaxMessageLen))
	}

	if t.MaxReasonLen > 0 {
		g.ExpectWithOffset(1, len(cond.Reason)).To(BeNumerically("<=", t.MaxReasonLen))
	}
}

func TestSetMachineAndNodeConditions(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)
	s := runtime.NewScheme()
	g.Expect(hyperv1.AddToScheme(s)).To(Succeed())
	g.Expect(capiv1.AddToScheme(s)).To(Succeed())

	for _, tc := range []struct {
		name                  string
		platformType          hyperv1.PlatformType // defaults to "" (NonePlatform-like); set to test platform-specific terminal reasons
		autoRepair            bool
		machinesGenerator     func() []client.Object
		expectedAllMachine    *testCondition
		expectedAllNodes      *testCondition
		expectedCIDRCollision *testCondition
	}{
		{
			name:              "When there are no cluster-api machines, it should set WaitingForMachines condition",
			machinesGenerator: func() []client.Object { return nil },
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolNotFoundReason,
				Messages: []string{"No Machines are created"},
			},
			expectedAllNodes: &testCondition{
				Status: corev1.ConditionFalse,
				Reason: hyperv1.NodePoolNotFoundReason,
			},
		},
		{
			name: "When all machines are healthy, it should set AllMachinesReady condition",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node2",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When machines have no InfrastructureReady condition, it should report waiting",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "test message node 1",
								},
								{
									Type:    capiv1.MachineNodeHealthyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "test message node 1",
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node2",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "test message node 2",
								},
								{
									Type:    capiv1.MachineNodeHealthyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "test message node 2",
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "TestReasonNode1,TestReasonNode2",
				Messages: []string{"2 of 2 machines are not ready", "Machine node1: TestReasonNode1", "Machine node2: TestReasonNode2"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "TestReasonNode1,TestReasonNode2",
				Messages: []string{"2 of 2 machines are not healthy", "Machine node1: TestReasonNode1: test message node 1", "Machine node2: TestReasonNode2: test message node 2"},
			},
		},
		{
			name: "When machines have mixed InfrastructureReady conditions with setup counter first, it should report mixed status",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
								"testDescription":  "message is setup counter",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "test message node 1",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "12 of 34 completed",
								},
								{
									Type:    capiv1.MachineNodeHealthyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "test message node 1",
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node2",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
								"testDescription":  "message some error text",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "test message node 2",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "some real failed message",
								},
								{
									Type:    capiv1.MachineNodeHealthyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "test message node 2",
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node3",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
								"testDescription":  "this machine is ready",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "TestReasonNode1,TestReasonNode2",
				Messages: []string{"2 of 3 machines are not ready", "Machine node1: TestReasonNode1", "Machine node2: TestReasonNode2: some real failed message"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "TestReasonNode1,TestReasonNode2",
				Messages: []string{"2 of 3 machines are not healthy", "Machine node1: TestReasonNode1: test message node 1", "Machine node2: TestReasonNode2: test message node 2"},
			},
		},
		{
			name: "When machines have mixed InfrastructureReady conditions with failure text first, it should report mixed status",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
								"testDescription":  "message some error text",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "test message node 1",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "some real failed message",
								},
								{
									Type:    capiv1.MachineNodeHealthyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "test message node 1",
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node2",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
								"testDescription":  "message is setup counter",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "test message node 2",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "12 of 34 completed",
								},
								{
									Type:    capiv1.MachineNodeHealthyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "test message node 2",
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node3",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
								"testDescription":  "this machine is ready",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "TestReasonNode1,TestReasonNode2",
				Messages: []string{"2 of 3 machines are not ready", "Machine node1: TestReasonNode1: some real failed message", "Machine node2: TestReasonNode2"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "TestReasonNode1,TestReasonNode2",
				Messages: []string{"2 of 3 machines are not healthy", "Machine node1: TestReasonNode1: test message node 1", "Machine node2: TestReasonNode2: test message node 2"},
			},
		},
		{
			name: "When too many machines are not ready, it should truncate the message",
			machinesGenerator: func() []client.Object {
				longMessage := strings.Repeat("msg ", 50)

				machines := make([]client.Object, 15) // two reasons with 5 machine each (too long message), one reason with only 3 machines, and 2 ready machines

				i := 0

				for ; i < 5; i++ { // create 5 machine. should exceed max message length
					machines[i] = &capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("node%d", i),
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: "not ready",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode1",
									Message: longMessage,
								},
							},
						},
					}
				}
				for ; i < 8; i++ { // create 3 machine. should not exceed max message length
					machines[i] = &capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("node%d", i),
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: "not ready",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode2",
									Message: longMessage,
								},
							},
						},
					}
				}
				for ; i < 13; i++ { // create 5 machine. should exceed max message length
					machines[i] = &capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("node%d", i),
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode3",
									Message: "not ready",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "TestReasonNode3",
									Message: longMessage,
								},
							},
						},
					}
				}
				for ; i < 15; i++ { // 2 ready machines
					machines[i] = &capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("node%d", i),
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					}
				}

				return machines
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "TestReasonNode1,TestReasonNode2,TestReasonNode3",
				Messages: []string{"13 of 15 machines are not ready", endOfMessage},
			},
		},
		{
			name: "When machine has cidr collision, it should report the collision",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
							Addresses: capiv1.MachineAddresses{
								{
									Type:    capiv1.MachineInternalIP,
									Address: "10.10.10.5",
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node2",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
							Addresses: capiv1.MachineAddresses{
								{
									Type:    capiv1.MachineInternalIP,
									Address: "10.10.10.6",
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedCIDRCollision: &testCondition{
				Status: corev1.ConditionTrue,
				Reason: hyperv1.InvalidConfigurationReason,
				Messages: []string{
					"machine [node1] with ip [10.10.10.5] collides with cluster-network cidr [10.10.10.0/14]",
					"machine [node2] with ip [10.10.10.6] collides with cluster-network cidr [10.10.10.0/14]",
				},
			},
		},
		{
			name: "When machines have no NodeHealthy condition it should report WaitingForNodeRef",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   capiv1.WaitingForNodeRefV1Beta1Reason,
				Messages: []string{"1 of 1 machines are not healthy", "Machine node1: WaitingForNodeRef"},
			},
		},
		{
			name: "When machines have no Ready condition it should report WaitingForInfrastructure",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   capiv1.WaitingForInfrastructureFallbackV1Beta1Reason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: WaitingForInfrastructure"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When machine has NodeHealthy False with empty message it should report reason only",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionFalse,
									Reason: capiv1.NodeProvisioningV1Beta1Reason,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   capiv1.NodeProvisioningV1Beta1Reason,
				Messages: []string{"1 of 1 machines are not healthy", "Machine node1: " + capiv1.NodeProvisioningV1Beta1Reason},
			},
		},
		{
			name: "When machines mix nil and False NodeHealthy it should aggregate both",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node2",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:    capiv1.MachineNodeHealthyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  capiv1.NodeConditionsFailedV1Beta1Reason,
									Message: "Condition Ready on node is reporting status False",
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node3",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   capiv1.NodeConditionsFailedV1Beta1Reason + "," + capiv1.WaitingForNodeRefV1Beta1Reason,
				Messages: []string{"2 of 3 machines are not healthy", "Machine node1: WaitingForNodeRef", "Machine node2: " + capiv1.NodeConditionsFailedV1Beta1Reason + ": Condition Ready on node is reporting status False"},
			},
		},
		{
			name: "When machine has Ready False with non-counter message and no InfraReady it should include message",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceTerminated",
									Message: "i-0abc123def456 instance is in terminated state",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "InstanceTerminated",
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceTerminated: i-0abc123def456 instance is in terminated state"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When machine has Ready False with setup-counter message and no InfraReady it should omit message",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceProvisionStarted",
									Message: "3 of 7 completed",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "InstanceProvisionStarted",
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceProvisionStarted"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When machines mix nil and False Ready conditions it should aggregate both",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node2",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  capiv1.MachineHasFailureV1Beta1Reason,
									Message: "Machine has FailureMessage: i-0abc123def456 is in terminated state",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   capiv1.MachineHasFailureV1Beta1Reason + "," + capiv1.WaitingForInfrastructureFallbackV1Beta1Reason,
				Messages: []string{"2 of 2 machines are not ready", "Machine node1: WaitingForInfrastructure", "Machine node2: " + capiv1.MachineHasFailureV1Beta1Reason + ": Machine has FailureMessage: i-0abc123def456 is in terminated state"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When many machines fail across many reasons it should truncate global message",
			machinesGenerator: func() []client.Object {
				longMsg := strings.Repeat("x", 80)
				// Create 10 distinct reasons with 20 machines each = 200 failing machines.
				// Each per-reason block can reach ~1000 chars, and 10 blocks would produce
				// ~10000 chars total, well above maxGlobalMessageLength (3000).
				numReasons := 10
				machinesPerReason := 20
				total := numReasons * machinesPerReason
				machines := make([]client.Object, total)
				for r := range numReasons {
					for m := range machinesPerReason {
						idx := r*machinesPerReason + m
						machines[idx] = &capiv1.Machine{
							ObjectMeta: metav1.ObjectMeta{
								Name:      fmt.Sprintf("node-%d-%d", r, m),
								Namespace: "myns-cluster-name",
								Annotations: map[string]string{
									nodePoolAnnotation: "myns/np-name",
								},
							},
							Status: capiv1.MachineStatus{
								Conditions: []metav1.Condition{
									{
										Type:    capiv1.ReadyCondition,
										Status:  metav1.ConditionFalse,
										Reason:  fmt.Sprintf("Reason%02d", r),
										Message: longMsg,
									},
									{
										Type:    capiv1.MachineNodeHealthyCondition,
										Status:  metav1.ConditionFalse,
										Reason:  fmt.Sprintf("Reason%02d", r),
										Message: longMsg,
									},
								},
							},
						}
					}
				}
				return machines
			},
			expectedAllMachine: &testCondition{
				Status:        corev1.ConditionFalse,
				Messages:      []string{"200 of 200 machines are not ready", endOfGlobalMessage},
				MaxMessageLen: maxGlobalMessageLength,
			},
			expectedAllNodes: &testCondition{
				Status:        corev1.ConditionFalse,
				Messages:      []string{"200 of 200 machines are not healthy", endOfGlobalMessage},
				MaxMessageLen: maxGlobalMessageLength,
			},
		},
		{
			name: "When machines fail with many distinct reasons it should truncate the reason field to fit MaxLength=1024",
			machinesGenerator: func() []client.Object {
				// Use real CAPI v1beta1 condition reasons plus realistic cloud-provider reasons.
				// 48 distinct reasons produce a comma-joined string of ~1033 chars, exceeding
				// the NodePoolCondition.Reason MaxLength=1024 validation limit.
				failureReasons := []struct {
					reason  string
					message string
				}{
					{capiv1.WaitingForInfrastructureFallbackV1Beta1Reason, ""},
					{capiv1.MachineHasFailureV1Beta1Reason, "Machine has FailureReason: InsufficientCapacity"},
					{capiv1.DeletingV1Beta1Reason, "Waiting for machine volumes to be detached"},
					{capiv1.DeletionFailedV1Beta1Reason, "failed to delete machine"},
					{capiv1.DrainingV1Beta1Reason, "Draining node node-4"},
					{capiv1.DrainingFailedV1Beta1Reason, "failed to drain node: cannot evict pod"},
					{capiv1.WaitingForVolumeDetachV1Beta1Reason, "Waiting for 2 volumes to be detached"},
					{capiv1.WaitingExternalHookV1Beta1Reason, "Waiting for external hook to complete"},
					{capiv1.PreflightCheckFailedV1Beta1Reason, "Machine pre-flight checks failed"},
					{capiv1.MachineCreationFailedV1Beta1Reason, "failed to create machine: quota exceeded"},
					{capiv1.ScalingUpV1Beta1Reason, "Scaling up to 10 replicas"},
					{capiv1.ScalingDownV1Beta1Reason, "Scaling down to 5 replicas"},
					{capiv1.WaitingForDataSecretFallbackV1Beta1Reason, ""},
					{capiv1.WaitingForControlPlaneFallbackV1Beta1Reason, ""},
					{capiv1.WaitingForControlPlaneAvailableV1Beta1Reason, "Control plane is not available"},
					{capiv1.BootstrapTemplateCloningFailedV1Beta1Reason, "failed to clone bootstrap template"},
					{capiv1.InfrastructureTemplateCloningFailedV1Beta1Reason, "failed to clone infrastructure template"},
					{capiv1.IncorrectExternalRefV1Beta1Reason, "external ref is incorrect"},
					{capiv1.RemediationFailedV1Beta1Reason, "remediation failed"},
					{capiv1.RemediationInProgressV1Beta1Reason, "remediation in progress for node-18"},
					{capiv1.WaitingForRemediationV1Beta1Reason, "waiting for remediation to complete"},
					{capiv1.NodeStartupTimeoutV1Beta1Reason, "Node failed to report NodeReady condition within 20m0s"},
					{capiv1.WaitingForNodeRefV1Beta1Reason, ""},
					{capiv1.NodeProvisioningV1Beta1Reason, "Node is provisioning"},
					{capiv1.NodeNotFoundV1Beta1Reason, "node not found in cluster"},
					{capiv1.NodeConditionsFailedV1Beta1Reason, "Condition Ready on node is reporting status False"},
					{capiv1.NodeInspectionFailedV1Beta1Reason, "failed to inspect node"},
					{capiv1.UnhealthyNodeConditionV1Beta1Reason, "Node condition ReadonlyFilesystem is True"},
					{capiv1.HasRemediateMachineAnnotationV1Beta1Reason, "machine has remediate annotation"},
					{capiv1.TooManyUnhealthyV1Beta1Reason, "too many unhealthy machines: 10 of 20"},
					{capiv1.ExternalRemediationTemplateNotFoundV1Beta1Reason, "external remediation template not found"},
					{capiv1.ExternalRemediationRequestCreationFailedV1Beta1Reason, "failed to create external remediation request"},
					{capiv1.WaitingForControlPlaneProviderInitializedV1Beta1Reason, "control plane provider is not initialized"},
					{capiv1.MissingNodeRefV1Beta1Reason, "machine does not have a node ref"},
					// Realistic cloud-provider reasons (CAPA/CAPZ) — already used in existing tests.
					{"InstanceTerminated", "i-0abc123def456 instance is in terminated state"},
					{"InstanceProvisionFailed", "failed to create instance: InsufficientInstanceCapacity"},
					{"InstanceProvisionStarted", "3 of 7 completed"},
					{"InsufficientCapacity", "not enough capacity in az us-east-1a"},
					{"SubnetExhausted", "no available IPs in subnet-0abc123"},
					{"SecurityGroupNotFound", "security group sg-0abc123 not found"},
					{"AMINotFound", "AMI ami-0abc123 not found"},
					{"VPCNotAvailable", "VPC vpc-0abc123 is not available"},
					{"LaunchTemplateFailed", "failed to create launch template"},
					{"SpotInstanceTerminated", "spot instance i-0abc123 was terminated"},
					{"NetworkInterfaceLimitExceeded", "ENI limit reached for instance type m5.xlarge"},
					{"EBSVolumeLimitExceeded", "EBS volume limit exceeded in us-east-1a"},
					{"InsufficientInstanceCapacity", "not enough m5.xlarge capacity in us-east-1b"},
					{"UnsupportedInstanceType", "instance type m5.metal not supported in us-east-1c"},
				}

				machines := make([]client.Object, len(failureReasons))
				for i, fr := range failureReasons {
					machines[i] = &capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("machine-%d", i),
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  fr.reason,
									Message: fr.message,
								},
								{
									Type:    capiv1.MachineNodeHealthyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  fr.reason,
									Message: fr.message,
								},
							},
						},
					}
				}
				return machines
			},
			expectedAllMachine: &testCondition{
				Status:       corev1.ConditionFalse,
				MaxReasonLen: maxReasonLength,
				Messages:     []string{fmt.Sprintf("%d of %d machines are not ready", 48, 48)},
			},
			expectedAllNodes: &testCondition{
				Status:       corev1.ConditionFalse,
				MaxReasonLen: maxReasonLength,
				Messages:     []string{fmt.Sprintf("%d of %d machines are not healthy", 48, 48)},
			},
		},
		{
			// Exercises the realistic CAPI v1beta2 condition shapes.
			// Provider-specific terminal reasons (InstanceTerminated,
			// InstanceProvisionFailed) live on InfrastructureReady while
			// Ready carries a generic summary with step-counter messages.
			// CAPI-owned reasons (NodeStartupTimeout, MachineHasFailure,
			// WaitingForInfrastructure) appear only on Ready.
			name:         "When 10 of 20 machines are not ready with different reasons it should aggregate correctly",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				type machineFailure struct {
					readyReason      string
					readyMessage     string
					infraReason      string // if set, adds InfrastructureReady condition
					infraMessage     string
					infraStepCounter bool // true → infraMessage is a step-counter
				}
				failures := []machineFailure{
					// CAPI-owned reasons — no InfrastructureReady
					{readyReason: capiv1.NodeStartupTimeoutV1Beta1Reason, readyMessage: "Node failed to report NodeReady condition within 20m0s"},
					{readyReason: capiv1.NodeStartupTimeoutV1Beta1Reason, readyMessage: "Node failed to report NodeReady condition within 20m0s"},
					{readyReason: capiv1.MachineHasFailureV1Beta1Reason, readyMessage: "Machine has FailureReason: InsufficientCapacity"},
					{readyReason: capiv1.MachineHasFailureV1Beta1Reason, readyMessage: "Machine has FailureMessage: i-0abc123def456 is in terminated state"},
					// CAPA provider reasons — InfrastructureReady carries
					// the real reason; Ready has step-counter summary
					// (matches real CAPA v2.13 + CAPI v1.13 output).
					{readyReason: "NotReady", readyMessage: "3 of 5 completed", infraReason: "InstanceTerminated", infraMessage: "i-0abc123def456 instance is in terminated state"},
					{readyReason: "NotReady", readyMessage: "3 of 5 completed", infraReason: "InstanceTerminated", infraMessage: "i-0def456abc789 instance is in terminated state"},
					{readyReason: "NotReady", readyMessage: "3 of 5 completed", infraReason: "InstanceProvisionFailed", infraMessage: "3 of 5 completed", infraStepCounter: true},
					{readyReason: "NotReady", readyMessage: "3 of 5 completed", infraReason: "InstanceProvisionFailed", infraMessage: "failed to create instance: Unsupported: The requested configuration is currently not supported"},
					// Transient — no InfrastructureReady
					{readyReason: capiv1.WaitingForInfrastructureFallbackV1Beta1Reason, readyMessage: ""},
					{readyReason: capiv1.WaitingForInfrastructureFallbackV1Beta1Reason, readyMessage: ""},
				}
				machines := make([]client.Object, 20)
				for i, f := range failures {
					conditions := []metav1.Condition{
						{
							Type:    capiv1.ReadyCondition,
							Status:  metav1.ConditionFalse,
							Reason:  f.readyReason,
							Message: f.readyMessage,
						},
						{
							Type:   capiv1.MachineNodeHealthyCondition,
							Status: metav1.ConditionTrue,
						},
					}
					if f.infraReason != "" {
						conditions = append(conditions, metav1.Condition{
							Type:    capiv1.InfrastructureReadyCondition,
							Status:  metav1.ConditionFalse,
							Reason:  f.infraReason,
							Message: f.infraMessage,
						})
					}
					machines[i] = &capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("failing-node-%d", i),
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{Conditions: conditions},
					}
				}
				for i := range 10 {
					machines[10+i] = &capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("healthy-node-%d", i),
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					}
				}
				return machines
			},
			expectedAllMachine: &testCondition{
				Status: corev1.ConditionFalse,
				Reason: hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{
					"10 of 20 machines are not ready",
					"Machine failing-node-0: NodeStartupTimeout: Node failed to report NodeReady condition within 20m0s",
					"Machine failing-node-2: MachineHasFailure: Machine has FailureReason: InsufficientCapacity",
					"Machine failing-node-4: InstanceTerminated: i-0abc123def456 instance is in terminated state",
					"Machine failing-node-7: InstanceProvisionFailed: failed to create instance: Unsupported",
					"Machine failing-node-8: WaitingForInfrastructure",
				},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name:         "When AWS machine has InstanceTerminated reason it should report InfrastructureFailure",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceTerminated",
									Message: "i-0abc123def456 instance is in terminated state",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceTerminated: i-0abc123def456 instance is in terminated state"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name:         "When AWS machine has InstanceTerminated with autoRepair enabled it should include autoRepair guidance",
			platformType: hyperv1.AWSPlatform,
			autoRepair:   true,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceTerminated",
									Message: "i-0abc123def456 instance is in terminated state",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceTerminated: i-0abc123def456 instance is in terminated state", "AutoRepair is enabled; the MachineHealthCheck will attempt to replace unhealthy machines unless the number of unhealthy machines exceeds maxUnhealthy (default 2)."},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name:         "When AWS machine has InstanceProvisionFailed reason it should report InfrastructureFailure regardless of message",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceProvisionFailed",
									Message: "failed to create instance: some API error",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceProvisionFailed: failed to create instance: some API error"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			// Reproduces CAPI v1beta2 + CAPA v2.13 condition shape:
			// InfrastructureReady carries the provider reason but CAPI's
			// SetSummary/WithStepCounter produces a step-counter message
			// on both conditions; Ready has a generic reason.
			// Before the fix this fell back to Ready's reason ("NotReady")
			// and the terminal classification never fired.
			name:         "When AWS InfrastructureReady has terminal reason with step-counter message it should still detect InfrastructureFailure",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "NotReady",
									Message: "1 of 2 completed",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceProvisionFailed",
									Message: "1 of 2 completed",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceProvisionFailed"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			// Same CAPI v1beta2 shape but InfrastructureReady has a real
			// error message — verify the message is used for display.
			name:         "When AWS InfrastructureReady has terminal reason with real error message it should use InfrastructureReady message",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "NotReady",
									Message: "1 of 2 completed",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceProvisionFailed",
									Message: "failed to create instance: InsufficientInstanceCapacity",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceProvisionFailed: failed to create instance: InsufficientInstanceCapacity"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			// InfrastructureReady has step-counter message but Ready has a
			// real error message — verify the reason comes from
			// InfrastructureReady and the message from Ready.
			name:         "When AWS InfrastructureReady has step-counter message but Ready has real message it should use infra reason with Ready message",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "NotReady",
									Message: "failed to provision: quota exceeded",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceProvisionFailed",
									Message: "1 of 2 completed",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceProvisionFailed: failed to provision: quota exceeded"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name:         "When Azure machine has VMProvisionFailed reason it should report InfrastructureFailure",
			platformType: hyperv1.AzurePlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "VMProvisionFailed",
									Message: "failed to create VM: quota exceeded",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: VMProvisionFailed: failed to create VM: quota exceeded"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When platform has no terminal reasons a provider failure reason should not report InfrastructureFailure",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceProvisionFailed",
									Message: "failed to create instance",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   "InstanceProvisionFailed",
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceProvisionFailed: failed to create instance"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name:         "When only WaitingForInfrastructure machines exist on AWS it should not report InfrastructureFailure",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  capiv1.WaitingForInfrastructureFallbackV1Beta1Reason,
									Message: "",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   capiv1.WaitingForInfrastructureFallbackV1Beta1Reason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: WaitingForInfrastructure"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name:         "When AWS machines mix transient and terminal failures it should report InfrastructureFailure",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					// Transient: waiting for infrastructure, no InfrastructureReady yet.
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  capiv1.WaitingForInfrastructureFallbackV1Beta1Reason,
									Message: "",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
					// Terminal: CAPI v1beta2 shape — InfrastructureReady
					// carries provider reason, Ready has generic summary.
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node2",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "NotReady",
									Message: "1 of 2 completed",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceProvisionFailed",
									Message: "failed to create instance",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node3",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"2 of 3 machines are not ready", "Machine node1: WaitingForInfrastructure", "Machine node2: InstanceProvisionFailed: failed to create instance"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name:         "When ReadyCondition is False with generic reason but InfrastructureReadyCondition carries terminal reason it should report InfrastructureFailure",
			platformType: hyperv1.AWSPlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "SomeGenericReason",
									Message: "1 of 2 completed",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "InstanceProvisionFailed",
									Message: "failed to create instance: quota exceeded",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: InstanceProvisionFailed: failed to create instance: quota exceeded"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			// Exercises the current CAPZ behavior where InfrastructureReady
			// carries the generic "Failed" reason because the CAPI summary
			// picks DisksReady (also "Failed") over VMRunning ("VMProvisionFailed").
			// TODO(CAPZ): Once a follow-up to CAPZ#6737 reorders the summary
			// so VMRunning takes priority, this test should be updated to
			// expect "VMProvisionFailed" and "Failed" can be removed from
			// terminalInfraReasons.
			name:         "When Azure machine has generic Failed reason on InfrastructureReady it should report InfrastructureFailure",
			platformType: hyperv1.AzurePlatform,
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "NotReady",
									Message: "1 of 2 completed",
								},
								{
									Type:    capiv1.InfrastructureReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  "Failed",
									Message: "failed to create virtual machine",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   hyperv1.NodePoolInfrastructureFailureReason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: Failed: failed to create virtual machine"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When machine is in Deleting state it should not report InfrastructureFailure",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:    capiv1.ReadyCondition,
									Status:  metav1.ConditionFalse,
									Reason:  capiv1.DeletingV1Beta1Reason,
									Message: "Waiting for machine volumes to be detached",
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionFalse,
				Reason:   capiv1.DeletingV1Beta1Reason,
				Messages: []string{"1 of 1 machines are not ready", "Machine node1: " + capiv1.DeletingV1Beta1Reason + ": Waiting for machine volumes to be detached"},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When machine recovers from infrastructure failure it should return to AsExpected",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							// ReadyCondition is True — the machine recovered.
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
		},
		{
			name: "When machine has addresses both inside and outside cluster network it should not report cidr collision",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
							Addresses: capiv1.MachineAddresses{
								{
									Type:    capiv1.MachineInternalIP,
									Address: "192.168.1.10",
								},
								{
									Type:    capiv1.MachineExternalIP,
									Address: "192.168.1.10",
								},
								{
									Type:    capiv1.MachineInternalIP,
									Address: "10.10.10.2",
								},
								{
									Type:    capiv1.MachineExternalIP,
									Address: "10.10.10.2",
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedCIDRCollision: nil,
		},
		{
			name: "When machine has out-of-cluster address alongside link-local and in-cluster addresses it should not report cidr collision",
			machinesGenerator: func() []client.Object {
				return []client.Object{
					&capiv1.Machine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "node1",
							Namespace: "myns-cluster-name",
							Annotations: map[string]string{
								nodePoolAnnotation: "myns/np-name",
							},
						},
						Status: capiv1.MachineStatus{
							Conditions: []metav1.Condition{
								{
									Type:   capiv1.ReadyCondition,
									Status: metav1.ConditionTrue,
								},
								{
									Type:   capiv1.MachineNodeHealthyCondition,
									Status: metav1.ConditionTrue,
								},
							},
							Addresses: capiv1.MachineAddresses{
								{
									Type:    capiv1.MachineInternalIP,
									Address: "192.168.1.10",
								},
								{
									Type:    capiv1.MachineInternalIP,
									Address: "169.254.0.2",
								},
								{
									Type:    capiv1.MachineInternalIP,
									Address: "fe80::1",
								},
								{
									Type:    capiv1.MachineInternalIP,
									Address: "10.10.10.2",
								},
							},
						},
					},
				}
			},
			expectedAllMachine: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedAllNodes: &testCondition{
				Status:   corev1.ConditionTrue,
				Reason:   hyperv1.AsExpectedReason,
				Messages: []string{hyperv1.AllIsWellMessage},
			},
			expectedCIDRCollision: nil,
		},
	} {
		t.Run(tc.name, func(tt *testing.T) {
			gg := NewWithT(tt)
			r := NodePoolReconciler{
				Client: fake.NewClientBuilder().WithScheme(s).WithObjects(tc.machinesGenerator()...).Build(),
			}

			np := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "np-name", Namespace: "myns"},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "cluster-name",
					Platform: hyperv1.NodePoolPlatform{
						Type: tc.platformType,
					},
					Management: hyperv1.NodePoolManagement{
						AutoRepair: tc.autoRepair,
					},
				},
			}

			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster-name", Namespace: "myns"},
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{
							{
								CIDR: *ipnet.MustParseCIDR("10.10.10.0/14"),
							},
						},
					},
				},
			}

			_, err := r.setMachineAndNodeConditions(t.Context(), np, hc)
			gg.Expect(err).To(Succeed())

			cond := FindStatusCondition(np.Status.Conditions, hyperv1.NodePoolAllMachinesReadyConditionType)
			gg.Expect(cond).ToNot(BeNil())
			tc.expectedAllMachine.Compare(gg, cond)

			cond = FindStatusCondition(np.Status.Conditions, hyperv1.NodePoolAllNodesHealthyConditionType)
			gg.Expect(cond).ToNot(BeNil())
			tc.expectedAllNodes.Compare(gg, cond)

			cond = FindStatusCondition(np.Status.Conditions, hyperv1.NodePoolClusterNetworkCIDRConflictType)
			if tc.expectedCIDRCollision == nil {
				gg.Expect(cond).To(BeNil())
			} else {
				gg.Expect(cond).ToNot(BeNil())
				tc.expectedCIDRCollision.Compare(gg, cond)
			}
		})
	}
}

func TestTruncateReasons(t *testing.T) {
	g := NewWithT(t)

	for _, tc := range []struct {
		name           string
		reasons        []string
		expectSuffix   string
		expectMaxLen   int
		expectExactLen int // if > 0, expect exact length
	}{
		{
			name:         "When reasons fit within limit it should return them unchanged",
			reasons:      []string{capiv1.MachineHasFailureV1Beta1Reason, capiv1.NodeConditionsFailedV1Beta1Reason, capiv1.WaitingForNodeRefV1Beta1Reason},
			expectSuffix: capiv1.WaitingForNodeRefV1Beta1Reason,
			expectMaxLen: maxReasonLength,
		},
		{
			name:         "When a single reason fits within limit it should return it unchanged",
			reasons:      []string{capiv1.ExternalRemediationRequestCreationFailedV1Beta1Reason},
			expectSuffix: capiv1.ExternalRemediationRequestCreationFailedV1Beta1Reason,
			expectMaxLen: maxReasonLength,
		},
		{
			name:           "When empty reasons it should return empty string",
			reasons:        []string{},
			expectExactLen: 0,
		},
		{
			name: "When many CAPI reasons exceed limit it should truncate with ReasonsTruncated suffix",
			reasons: []string{
				capiv1.WaitingForInfrastructureFallbackV1Beta1Reason,
				capiv1.MachineHasFailureV1Beta1Reason,
				capiv1.DeletingV1Beta1Reason,
				capiv1.DeletionFailedV1Beta1Reason,
				capiv1.DrainingV1Beta1Reason,
				capiv1.DrainingFailedV1Beta1Reason,
				capiv1.WaitingForVolumeDetachV1Beta1Reason,
				capiv1.WaitingExternalHookV1Beta1Reason,
				capiv1.PreflightCheckFailedV1Beta1Reason,
				capiv1.MachineCreationFailedV1Beta1Reason,
				capiv1.ScalingUpV1Beta1Reason,
				capiv1.ScalingDownV1Beta1Reason,
				capiv1.WaitingForDataSecretFallbackV1Beta1Reason,
				capiv1.WaitingForControlPlaneFallbackV1Beta1Reason,
				capiv1.WaitingForControlPlaneAvailableV1Beta1Reason,
				capiv1.BootstrapTemplateCloningFailedV1Beta1Reason,
				capiv1.InfrastructureTemplateCloningFailedV1Beta1Reason,
				capiv1.IncorrectExternalRefV1Beta1Reason,
				capiv1.RemediationFailedV1Beta1Reason,
				capiv1.RemediationInProgressV1Beta1Reason,
				capiv1.WaitingForRemediationV1Beta1Reason,
				capiv1.NodeStartupTimeoutV1Beta1Reason,
				capiv1.WaitingForNodeRefV1Beta1Reason,
				capiv1.NodeProvisioningV1Beta1Reason,
				capiv1.NodeNotFoundV1Beta1Reason,
				capiv1.NodeConditionsFailedV1Beta1Reason,
				capiv1.NodeInspectionFailedV1Beta1Reason,
				capiv1.UnhealthyNodeConditionV1Beta1Reason,
				capiv1.HasRemediateMachineAnnotationV1Beta1Reason,
				capiv1.TooManyUnhealthyV1Beta1Reason,
				capiv1.ExternalRemediationTemplateNotFoundV1Beta1Reason,
				capiv1.ExternalRemediationRequestCreationFailedV1Beta1Reason,
				capiv1.WaitingForControlPlaneProviderInitializedV1Beta1Reason,
				capiv1.MissingNodeRefV1Beta1Reason,
				// Realistic cloud-provider reasons (CAPA/CAPZ).
				"InstanceTerminated",
				"InstanceProvisionFailed",
				"InstanceProvisionStarted",
				"InsufficientCapacity",
				"SubnetExhausted",
				"SecurityGroupNotFound",
				"AMINotFound",
				"VPCNotAvailable",
				"LaunchTemplateFailed",
				"SpotInstanceTerminated",
				"NetworkInterfaceLimitExceeded",
				"EBSVolumeLimitExceeded",
				"InsufficientInstanceCapacity",
				"UnsupportedInstanceType",
			},
			expectSuffix: endOfReasons,
			expectMaxLen: maxReasonLength,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := truncateReasons(tc.reasons)

			if tc.expectMaxLen > 0 {
				g.Expect(len(result)).To(BeNumerically("<=", tc.expectMaxLen),
					"reason length %d exceeds max %d: %s", len(result), tc.expectMaxLen, result)
			}
			if tc.expectExactLen > 0 {
				g.Expect(len(result)).To(Equal(tc.expectExactLen))
			}
			if tc.expectSuffix != "" {
				g.Expect(result).To(HaveSuffix(tc.expectSuffix))
			}
		})
	}
}

func TestAggregateMachineMessages(t *testing.T) {
	shortMsg := "machine is unhealthy\n"
	// Build a message that is exactly (1000 - len(shortMsg)) chars so the total is exactly 1000.
	padLen := maxMessageLength - len(shortMsg)
	paddedMsg := strings.Repeat("x", padLen-1) + "\n"

	for _, tc := range []struct {
		name   string
		msgs   []string
		expect string
	}{
		{
			name:   "When input is nil it should return empty string",
			msgs:   nil,
			expect: "",
		},
		{
			name:   "When input is empty it should return empty string",
			msgs:   []string{},
			expect: "",
		},
		{
			name:   "When a single short message is given it should return it verbatim",
			msgs:   []string{shortMsg},
			expect: shortMsg,
		},
		{
			name:   "When multiple messages fit within limit it should return them all concatenated",
			msgs:   []string{"error one\n", "error two\n", "error three\n"},
			expect: "error one\nerror two\nerror three\n",
		},
		{
			name:   "When messages exactly hit the 1000-char boundary it should include all without truncation",
			msgs:   []string{paddedMsg, shortMsg},
			expect: paddedMsg + shortMsg,
		},
		{
			name:   "When messages exceed the 1000-char limit it should truncate and append suffix",
			msgs:   []string{paddedMsg, shortMsg, "this overflows\n"},
			expect: paddedMsg + shortMsg + endOfMessage,
		},
		{
			name:   "When a single message is exactly maxMessageLength it should be included",
			msgs:   []string{strings.Repeat("z", maxMessageLength)},
			expect: strings.Repeat("z", maxMessageLength),
		},
		{
			name:   "When a single message exceeds the limit it should truncate the message preserving the prefix",
			msgs:   []string{strings.Repeat("a", maxMessageLength+1)},
			expect: strings.Repeat("a", maxMessageLength-len(endOfGlobalMessage)) + endOfGlobalMessage,
		},
		{
			// Regression test for OCPBUGS-115468: a single Azure Policy denial message
			// (RequestDisallowedByPolicy) exceeds 1000 chars. The old code dropped it
			// entirely, returning only the "... message truncated" placeholder.
			// The fix should truncate the message, preserving the actionable prefix
			// (error code, policy name, denied location).
			name: "When a single long Azure RequestDisallowedByPolicy error exceeds the limit it should truncate preserving the actionable prefix",
			msgs: []string{
				"Machine oshr-cluster-oshr-new-den-mr7p4-5vslw: Failed: " +
					"virtualmachine failed to create or update. err: failed to create or update resource " +
					"oshr-mrg/oshr-cluster-oshr-new-den-mr7p4-5vslw (service: virtualmachine): " +
					"PUT https://management.azure.com/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/oshr-mrg/providers/Microsoft.Compute/virtualMachines/oshr-cluster-oshr-new-den-mr7p4-5vslw\n" +
					"--------------------------------------------------------------------------------\n" +
					"RESPONSE 403: 403 Forbidden\n" +
					"ERROR CODE: RequestDisallowedByPolicy\n" +
					"--------------------------------------------------------------------------------\n" +
					`{"error":{"code":"RequestDisallowedByPolicy","target":"oshr-cluster-oshr-new-den-mr7p4-5vslw",` +
					`"message":"Resource 'oshr-cluster-oshr-new-den-mr7p4-5vslw' was disallowed by policy. ` +
					`Policy identifiers: '[{\"policyAssignment\":{\"name\":\"deny-vm-regions-test-assign-mrg\",` +
					`\"id\":\"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/oshr-mrg/providers/Microsoft.Authorization/policyAssignments/deny-vm-regions-test-assign-mrg\"},` +
					`\"policyDefinition\":{\"name\":\"Deny VMs outside allowed regions (test)\",` +
					`\"id\":\"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/providers/Microsoft.Authorization/policyDefinitions/deny-vm-regions-test\",\"version\":\"1.0.0\"}}]'.","additionalInfo":` +
					`[{"type":"PolicyViolation","info":{"evaluationDetails":{"evaluatedExpressions":[{"result":"True","expressionKind":"Field","expression":"type","path":"type",` +
					`"expressionValue":"Microsoft.Compute/virtualMachines","targetValue":"Microsoft.Compute/virtualMachines","operator":"Equals"},` +
					`{"result":"True","expressionKind":"Field","expression":"location","path":"location","expressionValue":"westus3","targetValue":["eastus"],"operator":"NotIn"}]},` +
					`"policyDefinitionId":"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/providers/Microsoft.Authorization/policyDefinitions/deny-vm-regions-test",` +
					`"policyDefinitionName":"deny-vm-regions-test","policyDefinitionDisplayName":"Deny VMs outside allowed regions (test)","policyDefinitionVersion":"1.0.0",` +
					`"policyDefinitionEffect":"deny","policyAssignmentId":"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/oshr-mrg/providers/Microsoft.Authorization/policyAssignments/deny-vm-regions-test-assign-mrg",` +
					`"policyAssignmentName":"deny-vm-regions-test-assign-mrg","policyAssignmentScope":"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/oshr-mrg",` +
					`"policyAssignmentParameters":{},"policyExemptionIds":[],"policyEnrollmentIds":[]}}}]}}` + "\n",
			},
			expect: func() string {
				msg := "Machine oshr-cluster-oshr-new-den-mr7p4-5vslw: Failed: " +
					"virtualmachine failed to create or update. err: failed to create or update resource " +
					"oshr-mrg/oshr-cluster-oshr-new-den-mr7p4-5vslw (service: virtualmachine): " +
					"PUT https://management.azure.com/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/oshr-mrg/providers/Microsoft.Compute/virtualMachines/oshr-cluster-oshr-new-den-mr7p4-5vslw\n" +
					"--------------------------------------------------------------------------------\n" +
					"RESPONSE 403: 403 Forbidden\n" +
					"ERROR CODE: RequestDisallowedByPolicy\n" +
					"--------------------------------------------------------------------------------\n" +
					`{"error":{"code":"RequestDisallowedByPolicy","target":"oshr-cluster-oshr-new-den-mr7p4-5vslw",` +
					`"message":"Resource 'oshr-cluster-oshr-new-den-mr7p4-5vslw' was disallowed by policy. ` +
					`Policy identifiers: '[{\"policyAssignment\":{\"name\":\"deny-vm-regions-test-assign-mrg\",` +
					`\"id\":\"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/oshr-mrg/providers/Microsoft.Authorization/policyAssignments/deny-vm-regions-test-assign-mrg\"},` +
					`\"policyDefinition\":{\"name\":\"Deny VMs outside allowed regions (test)\",` +
					`\"id\":\"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/providers/Microsoft.Authorization/policyDefinitions/deny-vm-regions-test\",\"version\":\"1.0.0\"}}]'.","additionalInfo":` +
					`[{"type":"PolicyViolation","info":{"evaluationDetails":{"evaluatedExpressions":[{"result":"True","expressionKind":"Field","expression":"type","path":"type",` +
					`"expressionValue":"Microsoft.Compute/virtualMachines","targetValue":"Microsoft.Compute/virtualMachines","operator":"Equals"},` +
					`{"result":"True","expressionKind":"Field","expression":"location","path":"location","expressionValue":"westus3","targetValue":["eastus"],"operator":"NotIn"}]},` +
					`"policyDefinitionId":"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/providers/Microsoft.Authorization/policyDefinitions/deny-vm-regions-test",` +
					`"policyDefinitionName":"deny-vm-regions-test","policyDefinitionDisplayName":"Deny VMs outside allowed regions (test)","policyDefinitionVersion":"1.0.0",` +
					`"policyDefinitionEffect":"deny","policyAssignmentId":"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/oshr-mrg/providers/Microsoft.Authorization/policyAssignments/deny-vm-regions-test-assign-mrg",` +
					`"policyAssignmentName":"deny-vm-regions-test-assign-mrg","policyAssignmentScope":"/subscriptions/1d3378d3-5a3f-4712-85a1-2485495dfc4b/resourceGroups/oshr-mrg",` +
					`"policyAssignmentParameters":{},"policyExemptionIds":[],"policyEnrollmentIds":[]}}}]}}` + "\n"
				return msg[:maxMessageLength-len(endOfGlobalMessage)] + endOfGlobalMessage
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			result := aggregateMachineMessages(tc.msgs)
			g.Expect(result).To(Equal(tc.expect))
		})
	}
}

func TestAggregateMachineReasonsAndMessages(t *testing.T) {
	g := NewWithT(t)

	for _, tc := range []struct {
		name              string
		messageMap        map[string][]string
		numMachines       int
		numNotReady       int
		state             string
		expectReason      string
		expectMessages    []string
		expectNotContains []string
		expectMaxMsgLen   int
	}{
		{
			name: "When a single machine fails it should return its reason and message",
			messageMap: map[string][]string{
				capiv1.NodeConditionsFailedV1Beta1Reason: {
					"Machine machine-0: NodeConditionsFailed: Condition Ready on node is reporting status False\n",
				},
			},
			numMachines:    3,
			numNotReady:    1,
			state:          aggregatorMachineStateHealthy,
			expectReason:   capiv1.NodeConditionsFailedV1Beta1Reason,
			expectMessages: []string{"1 of 3 machines are not healthy", "Machine machine-0: NodeConditionsFailed: Condition Ready on node is reporting status False"},
		},
		{
			name: "When machines fail with two reasons it should join reasons with comma",
			messageMap: map[string][]string{
				capiv1.MachineHasFailureV1Beta1Reason: {
					"Machine machine-0: MachineHasFailure: Machine has FailureReason: InsufficientCapacity\n",
				},
				capiv1.WaitingForInfrastructureFallbackV1Beta1Reason: {
					"Machine machine-1: WaitingForInfrastructure\n",
				},
			},
			numMachines:    5,
			numNotReady:    2,
			state:          aggregatorMachineStateReady,
			expectReason:   capiv1.MachineHasFailureV1Beta1Reason + "," + capiv1.WaitingForInfrastructureFallbackV1Beta1Reason,
			expectMessages: []string{"2 of 5 machines are not ready", "Machine machine-0: MachineHasFailure", "Machine machine-1: WaitingForInfrastructure"},
		},
		{
			name: "When many machines share one reason it should truncate per-reason messages",
			messageMap: func() map[string][]string {
				msgs := make([]string, 30)
				for i := range 30 {
					msgs[i] = fmt.Sprintf("Machine machine-%d: MachineHasFailure: Machine has FailureMessage: i-%012d is in terminated state\n", i, i)
				}
				return map[string][]string{
					capiv1.MachineHasFailureV1Beta1Reason: msgs,
				}
			}(),
			numMachines:    30,
			numNotReady:    30,
			state:          aggregatorMachineStateReady,
			expectReason:   capiv1.MachineHasFailureV1Beta1Reason,
			expectMessages: []string{"30 of 30 machines are not ready", "Machine machine-0: MachineHasFailure", endOfMessage},
		},
		{
			name: "When many reasons produce large message blocks it should truncate global message",
			messageMap: func() map[string][]string {
				m := make(map[string][]string)
				// 10 distinct reasons, each with 20 machines producing ~1000 char blocks.
				reasons := []string{
					capiv1.MachineHasFailureV1Beta1Reason,
					capiv1.NodeConditionsFailedV1Beta1Reason,
					capiv1.WaitingForInfrastructureFallbackV1Beta1Reason,
					capiv1.DeletingV1Beta1Reason,
					capiv1.DrainingV1Beta1Reason,
					capiv1.NodeStartupTimeoutV1Beta1Reason,
					capiv1.WaitingForNodeRefV1Beta1Reason,
					capiv1.RemediationInProgressV1Beta1Reason,
					capiv1.PreflightCheckFailedV1Beta1Reason,
					capiv1.MachineCreationFailedV1Beta1Reason,
				}
				longMsg := strings.Repeat("x", 80)
				machineIdx := 0
				for _, reason := range reasons {
					msgs := make([]string, 20)
					for j := range 20 {
						msgs[j] = fmt.Sprintf("Machine machine-%d: %s: %s\n", machineIdx, reason, longMsg)
						machineIdx++
					}
					m[reason] = msgs
				}
				return m
			}(),
			numMachines:     200,
			numNotReady:     200,
			state:           aggregatorMachineStateReady,
			expectMessages:  []string{"200 of 200 machines are not ready", endOfGlobalMessage},
			expectMaxMsgLen: maxGlobalMessageLength,
		},
		{
			name: "When messages within a reason are unsorted it should sort them deterministically",
			messageMap: map[string][]string{
				capiv1.NodeConditionsFailedV1Beta1Reason: {
					"Machine machine-2: NodeConditionsFailed: Condition MemoryPressure is True\n",
					"Machine machine-0: NodeConditionsFailed: Condition Ready is False\n",
					"Machine machine-1: NodeConditionsFailed: Condition DiskPressure is True\n",
				},
			},
			numMachines:  5,
			numNotReady:  3,
			state:        aggregatorMachineStateHealthy,
			expectReason: capiv1.NodeConditionsFailedV1Beta1Reason,
			// After sorting, machine-0 should come first, then machine-1, then machine-2.
			expectMessages: []string{
				"3 of 5 machines are not healthy",
				"Machine machine-0: NodeConditionsFailed: Condition Ready is False",
				"Machine machine-1: NodeConditionsFailed: Condition DiskPressure is True",
				"Machine machine-2: NodeConditionsFailed: Condition MemoryPressure is True",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, message := aggregateMachineReasonsAndMessages(tc.messageMap, tc.numMachines, tc.numNotReady, tc.state)

			if tc.expectReason != "" {
				g.Expect(reason).To(Equal(tc.expectReason))
			}
			for _, msg := range tc.expectMessages {
				g.Expect(message).To(ContainSubstring(msg))
			}
			for _, msg := range tc.expectNotContains {
				g.Expect(message).ToNot(ContainSubstring(msg))
			}
			if tc.expectMaxMsgLen > 0 {
				g.Expect(len(message)).To(BeNumerically("<=", tc.expectMaxMsgLen),
					"message length %d exceeds max %d", len(message), tc.expectMaxMsgLen)
			}
		})
	}
}

// TestSetCIDRConflictConditionDualStack tests setCIDRConflictCondition directly
// (unit-level isolation) while TestSetMachineAndNodeConditions above exercises it
// indirectly through the parent setMachineAndNodeConditions flow (integration-level).
// Both exist because the dual-stack and condition-clearing scenarios are easier to
// express with direct calls, while the integration cases verify end-to-end wiring.
func TestSetCIDRConflictConditionDualStack(t *testing.T) {
	t.Parallel()
	r := NodePoolReconciler{}

	for _, tc := range []struct {
		name                  string
		clusterNetwork        []hyperv1.ClusterNetworkEntry
		machines              []*capiv1.Machine
		preExistingCondition  bool
		expectConflict        bool
		expectMessageContains []string
	}{
		{
			name: "When all addresses are inside cluster networks it should report dual-stack collision",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{
				{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
				{CIDR: *ipnet.MustParseCIDR("fd01::/48")},
			},
			machines: []*capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "node1"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineInternalIP, Address: "10.128.0.5"},
							{Type: capiv1.MachineInternalIP, Address: "fd01::5"},
						},
					},
				},
			},
			expectConflict:        true,
			expectMessageContains: []string{"10.128.0.5", "10.128.0.0/14", "fd01::5", "fd01::/48"},
		},
		{
			name: "When machine has address outside all cluster networks it should not report dual-stack collision",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{
				{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
				{CIDR: *ipnet.MustParseCIDR("fd01::/48")},
			},
			machines: []*capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "node1"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineExternalIP, Address: "192.168.1.10"},
							{Type: capiv1.MachineInternalIP, Address: "10.128.0.5"},
							{Type: capiv1.MachineInternalIP, Address: "fd01::5"},
						},
					},
				},
			},
			expectConflict: false,
		},
		{
			name: "When IPv4-only machine has address outside cluster network on dual-stack cluster it should not report collision",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{
				{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
				{CIDR: *ipnet.MustParseCIDR("fd01::/48")},
			},
			machines: []*capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "node1"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineExternalIP, Address: "192.168.1.10"},
							{Type: capiv1.MachineInternalIP, Address: "10.128.0.5"},
						},
					},
				},
			},
			expectConflict: false,
		},
		{
			name: "When IPv6-only address is in second CIDR it should detect dual-stack collision",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{
				{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
				{CIDR: *ipnet.MustParseCIDR("fd01::/48")},
			},
			machines: []*capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "node1"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineInternalIP, Address: "fd01::a"},
						},
					},
				},
			},
			expectConflict:        true,
			expectMessageContains: []string{"fd01::a", "fd01::/48"},
		},
		{
			name: "When machine has only link-local and in-cluster addresses it should report cidr collision",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{
				{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
			},
			machines: []*capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "node1"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineInternalIP, Address: "169.254.0.2"},
							{Type: capiv1.MachineInternalIP, Address: "fe80::1"},
							{Type: capiv1.MachineInternalIP, Address: "10.128.0.5"},
						},
					},
				},
			},
			expectConflict:        true,
			expectMessageContains: []string{"10.128.0.5", "10.128.0.0/14"},
		},
		{
			name: "When machine has only link-local addresses it should not report cidr collision",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{
				{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
			},
			machines: []*capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "node1"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineInternalIP, Address: "169.254.0.2"},
							{Type: capiv1.MachineInternalIP, Address: "fe80::1"},
						},
					},
				},
			},
			expectConflict: false,
		},
		{
			name: "When previously-conflicting machine gains out-of-cluster address it should clear the cidr conflict condition",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{
				{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
			},
			machines: []*capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "node1"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineExternalIP, Address: "192.168.1.10"},
							{Type: capiv1.MachineInternalIP, Address: "10.128.0.5"},
						},
					},
				},
			},
			preExistingCondition: true,
			expectConflict:       false,
		},
		{
			name: "When multiple machines have mixed conflict states it should only report the conflicting one",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{
				{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
			},
			machines: []*capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "conflicting-node"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineInternalIP, Address: "10.128.0.5"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "healthy-node"},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{
							{Type: capiv1.MachineExternalIP, Address: "192.168.1.10"},
							{Type: capiv1.MachineInternalIP, Address: "10.128.0.6"},
						},
					},
				},
			},
			expectConflict:        true,
			expectMessageContains: []string{"conflicting-node", "10.128.0.5"},
		},
	} {
		t.Run(tc.name, func(tt *testing.T) {
			tt.Parallel()
			gg := NewWithT(tt)
			np := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "np-ds", Namespace: "myns"},
			}
			if tc.preExistingCondition {
				np.Status.Conditions = []hyperv1.NodePoolCondition{
					{
						Type:   hyperv1.NodePoolClusterNetworkCIDRConflictType,
						Status: corev1.ConditionTrue,
						Reason: hyperv1.InvalidConfigurationReason,
					},
				}
			}
			hc := &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: tc.clusterNetwork,
					},
				},
			}

			err := r.setCIDRConflictCondition(tt.Context(), np, tc.machines, hc)
			gg.Expect(err).ToNot(HaveOccurred())

			cond := FindStatusCondition(np.Status.Conditions, hyperv1.NodePoolClusterNetworkCIDRConflictType)
			if tc.expectConflict {
				gg.Expect(cond).ToNot(BeNil(), "expected CIDR conflict condition to be set")
				gg.Expect(cond.Status).To(Equal(corev1.ConditionTrue))
				for _, want := range tc.expectMessageContains {
					gg.Expect(cond.Message).To(ContainSubstring(want))
				}
			} else {
				gg.Expect(cond).To(BeNil(), "expected no CIDR conflict condition")
			}
		})
	}
}

func newKVInfraMapMock(objects []client.Object) kvinfra.KubevirtInfraClientMap {
	return kvinfra.NewMockKubevirtInfraClientMap(
		fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).Build(),
		"",
		"")
}

func TestIsArchAndPlatformSupported(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		nodePool *hyperv1.NodePool
		expect   bool
	}{
		{
			name: "When supported arch and platform are used, it should validate successfully",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
					Arch: hyperv1.ArchitectureAMD64,
				},
			},
			expect: true,
		},
		{
			name: "When s390x arch and supported platform are used, it should validate successfully",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.KubevirtPlatform,
					},
					Arch: hyperv1.ArchitectureS390X,
				},
			},
			expect: true,
		},
		{
			name: "When arm64 arch is used on baremetal platform, it should validate successfully",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AgentPlatform,
					},
					Arch: hyperv1.ArchitectureARM64,
				},
			},
			expect: true,
		},
		{
			name: "When amd64 arch is used on AWS platform, it should validate successfully",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AgentPlatform,
					},
					Arch: hyperv1.ArchitectureAMD64,
				},
			},
			expect: true,
		},
		{
			name: "When ppc64le arch is used on None platform, it should validate successfully",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AgentPlatform,
					},
					Arch: hyperv1.ArchitecturePPC64LE,
				},
			},
			expect: true,
		},
		{
			name: "When arm64 arch is used on agent platform, it should validate successfully",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.NonePlatform,
					},
					Arch: hyperv1.ArchitectureARM64,
				},
			},
			expect: true,
		},
		{
			name: "When amd64 arch is used on agent platform, it should validate successfully",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.NonePlatform,
					},
					Arch: hyperv1.ArchitectureAMD64,
				},
			},
			expect: true,
		},
		{
			name: "When unsupported arch and platform are used, it should fail validation",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
					Arch: hyperv1.ArchitecturePPC64LE,
				},
			},
			expect: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(isArchAndPlatformSupported(tc.nodePool)).To(Equal(tc.expect))
		})
	}
}

func TestValidateHCPayloadSupportsNodePoolCPUArch(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name        string
		hc          *hyperv1.HostedCluster
		np          *hyperv1.NodePool
		expectedErr bool
	}{
		{
			name: "When payload is multi-arch, it should validate successfully",
			hc: &hyperv1.HostedCluster{
				Status: hyperv1.HostedClusterStatus{
					PayloadArch: hyperv1.Multi,
				},
			},
			expectedErr: false,
		},
		{
			name: "When payload is amd64 and nodepool is amd64, it should validate successfully",
			hc: &hyperv1.HostedCluster{
				Status: hyperv1.HostedClusterStatus{
					PayloadArch: hyperv1.AMD64,
				},
			},
			np: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch: hyperv1.ArchitectureAMD64,
				},
			},
			expectedErr: false,
		},
		{
			name: "When payload is amd64 and nodepool is arm64, it should fail validation",
			hc: &hyperv1.HostedCluster{
				Status: hyperv1.HostedClusterStatus{
					PayloadArch: hyperv1.AMD64,
				},
			},
			np: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch: hyperv1.ArchitectureARM64,
				},
			},
			expectedErr: true,
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			err := validateHCPayloadSupportsNodePoolCPUArch(tt.hc, tt.np)
			if tt.expectedErr {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err).To(Not(BeNil()))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

func TestResolveNodePoolCPOImage(t *testing.T) {
	const (
		overriddenImage = "mirror.example.com/openshift-release-dev/ocp-v4.0-art-dev@sha256:2222222222222222222222222222222222222222222222222222222222222222"
		canonicalImage  = "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	releaseImage := func(tags map[string]string, canonical map[string]string) *releaseinfo.ReleaseImage {
		imageStream := &imagev1.ImageStream{}
		for name, image := range tags {
			imageStream.Spec.Tags = append(imageStream.Spec.Tags, imagev1.TagReference{
				Name: name,
				From: &corev1.ObjectReference{Name: image},
			})
		}
		ri := &releaseinfo.ReleaseImage{ImageStream: imageStream}
		if canonical != nil {
			ri.SetCanonicalComponentImages(canonical)
		}
		return ri
	}

	testCases := []struct {
		name               string
		releaseImage       *releaseinfo.ReleaseImage
		useCanonicalImages bool
		expectedImage      string
	}{
		{
			name:          "When the release has a hypershift image, it should return it",
			releaseImage:  releaseImage(map[string]string{"hypershift": overriddenImage}, nil),
			expectedImage: overriddenImage,
		},
		{
			name:               "When canonical images are requested, it should return the non-overridden image",
			releaseImage:       releaseImage(map[string]string{"hypershift": overriddenImage}, map[string]string{"hypershift": canonicalImage}),
			useCanonicalImages: true,
			expectedImage:      canonicalImage,
		},
		{
			name:          "When canonical images are not requested, it should return the overridden image",
			releaseImage:  releaseImage(map[string]string{"hypershift": overriddenImage}, map[string]string{"hypershift": canonicalImage}),
			expectedImage: overriddenImage,
		},
		{
			name:          "When the release has no hypershift image, it should return an empty string",
			releaseImage:  releaseImage(map[string]string{"haproxy-router": "registry.test.io/openshift/haproxy-router:v4.16"}, nil),
			expectedImage: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(ResolveNodePoolCPOImage(tc.releaseImage, tc.useCanonicalImages)).To(Equal(tc.expectedImage))
		})
	}
}

func TestResolveHAProxyImage(t *testing.T) {
	const (
		testAnnotationImage    = "quay.io/test/haproxy:custom"
		testSharedIngressImage = "quay.io/test/haproxy:shared-ingress"
		testReleaseImage       = "registry.test.io/openshift/haproxy-router:v4.16"
	)

	testCases := []struct {
		name                  string
		nodePoolAnnotations   map[string]string
		nodePoolStatusVersion string
		useSharedIngress      bool
		envVarImage           string
		canonicalComponents   map[string]string
		componentImage        string
		expectedImage         string
	}{
		{
			name: "When NodePool annotation is set it should use annotation image",
			nodePoolAnnotations: map[string]string{
				hyperv1.NodePoolHAProxyImageAnnotation: testAnnotationImage,
			},
			useSharedIngress: false,
			expectedImage:    testAnnotationImage,
		},
		{
			name: "When NodePool annotation is set it should override shared ingress image",
			nodePoolAnnotations: map[string]string{
				hyperv1.NodePoolHAProxyImageAnnotation: testAnnotationImage,
			},
			useSharedIngress: true,
			envVarImage:      testSharedIngressImage,
			expectedImage:    testAnnotationImage,
		},
		{
			name: "When NodePool annotation is empty it should use shared ingress image",
			nodePoolAnnotations: map[string]string{
				hyperv1.NodePoolHAProxyImageAnnotation: "",
			},
			useSharedIngress: true,
			envVarImage:      testSharedIngressImage,
			expectedImage:    testSharedIngressImage,
		},
		{
			name:             "When no annotation and shared ingress enabled it should use shared ingress image",
			useSharedIngress: true,
			envVarImage:      testSharedIngressImage,
			expectedImage:    testSharedIngressImage,
		},
		{
			name:             "When no annotation and shared ingress disabled it should use release payload image",
			useSharedIngress: false,
			expectedImage:    testReleaseImage,
		},
		{
			name: "When annotation is empty and shared ingress disabled it should use release payload image",
			nodePoolAnnotations: map[string]string{
				hyperv1.NodePoolHAProxyImageAnnotation: "",
			},
			useSharedIngress: false,
			expectedImage:    testReleaseImage,
		},
		{
			name: "When annotation is whitespace and shared ingress disabled it should use release payload image",
			nodePoolAnnotations: map[string]string{
				hyperv1.NodePoolHAProxyImageAnnotation: "  ",
			},
			useSharedIngress: false,
			expectedImage:    testReleaseImage,
		},
		{
			name:                "When registry overrides exist and NodePool is new it should use canonical image",
			useSharedIngress:    false,
			componentImage:      "mirror.example.com/openshift/haproxy-router:v4.16",
			canonicalComponents: map[string]string{haproxy.HAProxyImageNames[0]: "registry.test.io/openshift/haproxy-router:v4.16"},
			expectedImage:       "registry.test.io/openshift/haproxy-router:v4.16",
		},
		{
			name:                  "When registry overrides exist and NodePool is upgrading it should use canonical image",
			nodePoolStatusVersion: "4.17.0",
			useSharedIngress:      false,
			componentImage:        "mirror.example.com/openshift/haproxy-router:v4.16",
			canonicalComponents:   map[string]string{haproxy.HAProxyImageNames[0]: "registry.test.io/openshift/haproxy-router:v4.16"},
			expectedImage:         "registry.test.io/openshift/haproxy-router:v4.16",
		},
		{
			name: "When registry overrides exist and canonical-data-plane-images annotation is set it should use canonical image",
			nodePoolAnnotations: map[string]string{
				nodePoolAnnotationCanonicalDataPlaneImages: "true",
			},
			nodePoolStatusVersion: "4.18.0",
			useSharedIngress:      false,
			componentImage:        "mirror.example.com/openshift/haproxy-router:v4.16",
			canonicalComponents:   map[string]string{haproxy.HAProxyImageNames[0]: "registry.test.io/openshift/haproxy-router:v4.16"},
			expectedImage:         "registry.test.io/openshift/haproxy-router:v4.16",
		},
		{
			name:                  "When registry overrides exist and NodePool is stable without annotation it should preserve overridden image",
			nodePoolStatusVersion: "4.18.0",
			useSharedIngress:      false,
			componentImage:        "mirror.example.com/openshift/haproxy-router:v4.16",
			canonicalComponents:   map[string]string{haproxy.HAProxyImageNames[0]: "registry.test.io/openshift/haproxy-router:v4.16"},
			expectedImage:         "mirror.example.com/openshift/haproxy-router:v4.16",
		},
		{
			name: "When registry overrides exist it should not affect an annotation image",
			nodePoolAnnotations: map[string]string{
				hyperv1.NodePoolHAProxyImageAnnotation: "mirror.example.com/custom/haproxy:latest",
			},
			componentImage:      "mirror.example.com/openshift/haproxy-router:v4.16",
			canonicalComponents: map[string]string{haproxy.HAProxyImageNames[0]: "registry.test.io/openshift/haproxy-router:v4.16"},
			expectedImage:       "mirror.example.com/custom/haproxy:latest",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			// Set up environment variables for shared ingress
			if tc.useSharedIngress {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
				if tc.envVarImage != "" {
					t.Setenv("IMAGE_SHARED_INGRESS_HAPROXY", tc.envVarImage)
				}
			}

			// Create test NodePool
			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-nodepool",
					Namespace:   "clusters",
					Annotations: tc.nodePoolAnnotations,
				},
				Status: hyperv1.NodePoolStatus{
					Version: tc.nodePoolStatusVersion,
				},
			}

			// Create kubeconfig secret
			kubeconfigSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kk",
					Namespace: "clusters",
				},
				Data: map[string][]byte{
					"kubeconfig": []byte(`apiVersion: v1
clusters:
- cluster:
    server: https://kubeconfig-host:443
  name: cluster
contexts:
- context:
    cluster: cluster
    user: ""
    namespace: default
  name: cluster
current-context: cluster
kind: Config`),
				},
			}

			// Create fake pull secret
			pullSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pull-secret",
					Namespace: "clusters",
				},
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: []byte(`{"auths":{"test":{"auth":"dGVzdDp0ZXN0"}}}`),
				},
			}

			// Create list of objects for the fake client
			objects := []client.Object{kubeconfigSecret, pullSecret}

			// Add router service if shared ingress is enabled
			if tc.useSharedIngress {
				routerService := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "router",
						Namespace: "hypershift-sharedingress",
					},
					Spec: corev1.ServiceSpec{
						Ports: []corev1.ServicePort{
							{
								Name: "https",
								Port: 443,
							},
						},
					},
					Status: corev1.ServiceStatus{
						LoadBalancer: corev1.LoadBalancerStatus{
							Ingress: []corev1.LoadBalancerIngress{
								{
									IP: "192.0.2.1",
								},
							},
						},
					},
				}
				objects = append(objects, routerService)
			}

			// Create fake client
			c := fake.NewClientBuilder().WithObjects(objects...).Build()

			componentImage := testReleaseImage
			if tc.componentImage != "" {
				componentImage = tc.componentImage
			}

			// Create fake release provider with component images
			releaseProvider := &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.18.0",
				Components: map[string]string{
					haproxy.HAProxyImageNames[0]: componentImage,
				},
				CanonicalComponents: tc.canonicalComponents,
			}

			// Create test HostedCluster
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc",
					Namespace: "clusters",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: func() hyperv1.PlatformSpec {
						if tc.useSharedIngress {
							return hyperv1.PlatformSpec{
								Type: hyperv1.AzurePlatform,
								Azure: &hyperv1.AzurePlatformSpec{
									Topology: hyperv1.AzureTopologyPublicAndPrivate,
									Private: hyperv1.AzurePrivateSpec{
										Type:  hyperv1.AzurePrivateTypeSwift,
										Swift: hyperv1.AzureSwiftSpec{PodNetworkInstance: "test-pni"},
									},
									AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
										AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
									},
								},
							}
						}
						return hyperv1.PlatformSpec{
							Type: hyperv1.AWSPlatform,
							AWS: &hyperv1.AWSPlatformSpec{
								EndpointAccess: hyperv1.Public,
							},
						}
					}(),
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Release: hyperv1.Release{
						Image: "test-release:latest",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					KubeConfig: &corev1.LocalObjectReference{Name: "kk"},
				},
			}

			// Create NodePoolReconciler
			reconciler := &NodePoolReconciler{
				Client:                  c,
				ReleaseProvider:         releaseProvider,
				HypershiftOperatorImage: "hypershift-operator:latest",
				ImageMetadataProvider: &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
					Result: &dockerv1client.DockerImageConfig{
						Config: &docker10.DockerConfig{
							Labels: map[string]string{
								haproxy.ControlPlaneOperatorSkipsHAProxyConfigGenerationLabel: "true",
							},
						},
					},
				},
			}

			// Get release image using the fake provider
			ctx := t.Context()
			releaseImage := fakereleaseprovider.GetReleaseImage(ctx, hc, c, releaseProvider)
			g.Expect(releaseImage).ToNot(BeNil())

			// Call generateHAProxyRawConfig
			cfg, err := reconciler.generateHAProxyRawConfig(ctx, nodePool, hc, releaseImage, hyperv1.APIEndpoint{})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(cfg).ToNot(BeEmpty())

			// Unmarshal MachineConfig
			mcfg := &mcfgv1.MachineConfig{}
			err = yaml.Unmarshal([]byte(cfg), mcfg)
			g.Expect(err).ToNot(HaveOccurred())

			// Unmarshal Ignition config
			ignitionCfg := &ignitionapi.Config{}
			err = yaml.Unmarshal(mcfg.Spec.Config.Raw, ignitionCfg)
			g.Expect(err).ToNot(HaveOccurred())

			// Find the kube-apiserver-proxy.yaml file
			var kubeAPIServerProxyManifest *dataurl.DataURL
			for _, file := range ignitionCfg.Storage.Files {
				if file.Path == "/etc/kubernetes/manifests/kube-apiserver-proxy.yaml" {
					kubeAPIServerProxyManifest, err = dataurl.DecodeString(*file.Contents.Source)
					g.Expect(err).ToNot(HaveOccurred())
					break
				}
			}

			g.Expect(kubeAPIServerProxyManifest).ToNot(BeNil(), "couldn't find /etc/kubernetes/manifests/kube-apiserver-proxy.yaml in ignition config")

			// Verify the expected HAProxy image is present in the manifest
			manifestContent := string(kubeAPIServerProxyManifest.Data)
			g.Expect(manifestContent).To(ContainSubstring(tc.expectedImage),
				"expected HAProxy image %q to be present in kube-apiserver-proxy.yaml manifest", tc.expectedImage)
		})
	}
}

func TestSharedIngressWorkerAPIEndpoint(t *testing.T) {
	sharedIngressHC := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "hc", Namespace: "clusters"},
		Spec: hyperv1.HostedClusterSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{
					AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
						AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
					},
				},
			},
		},
	}
	router := func(ingress ...corev1.LoadBalancerIngress) *corev1.Service {
		svc := sharedingress.RouterPublicService()
		svc.Status.LoadBalancer.Ingress = ingress
		return svc
	}

	for name, tc := range map[string]struct {
		hcluster    *hyperv1.HostedCluster
		objects     []client.Object
		expected    hyperv1.APIEndpoint
		expectedErr string
	}{
		"When the HostedCluster does not use shared ingress, it should return the zero value": {
			hcluster: &hyperv1.HostedCluster{Spec: hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}}},
			objects:  []client.Object{router(corev1.LoadBalancerIngress{IP: "10.0.0.1"})},
		},
		"When the router reports an address, it should return it": {
			hcluster: sharedIngressHC,
			objects:  []client.Object{router(corev1.LoadBalancerIngress{IP: "10.0.0.1"})},
			expected: hyperv1.APIEndpoint{Host: "10.0.0.1", Port: sharedingress.KASSVCLBPort},
		},
		"When the router reports no address, it should wait": {
			hcluster:    sharedIngressHC,
			objects:     []client.Object{router()},
			expectedErr: "waiting on sharedIngress route service to report .Status.LoadBalancer.Ingress",
		},
		"When the router is missing, it should return the lookup error": {
			hcluster:    sharedIngressHC,
			expectedErr: "failed to get shared ingress router service",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			r := &NodePoolReconciler{Client: fake.NewClientBuilder().WithObjects(tc.objects...).Build()}

			endpoint, err := r.sharedIngressWorkerAPIEndpoint(t.Context(), tc.hcluster)
			if tc.expectedErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.expectedErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(endpoint).To(Equal(tc.expected))
		})
	}
}

func TestSupportedVersionSkewCondition(t *testing.T) {
	t.Parallel()
	basePullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pull-secret",
			Namespace: "test-ns",
		},
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{"auths":{"quay.io":{"auth":"","email":""}}}`),
		},
	}

	baseNodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-np",
			Namespace: "test-ns",
		},
		Spec: hyperv1.NodePoolSpec{
			Release: hyperv1.Release{
				Image: "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64",
			},
		},
		Status: hyperv1.NodePoolStatus{
			Conditions: []hyperv1.NodePoolCondition{},
		},
	}

	baseHostedCluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-hc",
			Namespace: "test-ns",
		},
		Spec: hyperv1.HostedClusterSpec{
			PullSecret: corev1.LocalObjectReference{
				Name: "pull-secret",
			},
		},
		Status: hyperv1.HostedClusterStatus{
			Version: &hyperv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{
					{
						State:   configv1.CompletedUpdate,
						Version: "4.18.5",
					},
				},
			},
		},
	}

	testCases := []struct {
		name              string
		nodePool          *hyperv1.NodePool
		hostedCluster     *hyperv1.HostedCluster
		releaseProvider   *fakereleaseprovider.FakeReleaseProvider
		expectedCondition *hyperv1.NodePoolCondition
		expectedError     string
	}{
		{
			name: "When nodePool version matches control plane version, it should report valid condition",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64"
				return np
			}(),
			hostedCluster: baseHostedCluster.DeepCopy(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.18.5",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            "Release image version is valid",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
		{
			name: "When nodePool version is higher than control plane version, it should report invalid condition",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.19.0-x86_64"
				return np
			}(),
			hostedCluster: baseHostedCluster.DeepCopy(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.19.0",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.NodePoolUnsupportedSkewReason,
				Message:            "NodePool version 4.19.0 cannot be higher than the HostedCluster version 4.18.5",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
		{
			name: "When nodePool version is two minor versions lower than control plane (odd version), it should report valid condition with n-3 support",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64"
				return np
			}(),
			hostedCluster: func() *hyperv1.HostedCluster {
				hc := baseHostedCluster.DeepCopy()
				hc.Status.Version.History[0].Version = "4.17.0"
				return hc
			}(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.15.0",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            "Release image version is valid",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
		{
			name: "When nodePool version is two minor versions lower than control plane (even version), it should report valid condition",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.16.0-x86_64"
				return np
			}(),
			hostedCluster: func() *hyperv1.HostedCluster {
				hc := baseHostedCluster.DeepCopy()
				hc.Status.Version.History[0].Version = "4.18.0"
				return hc
			}(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.16.0",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            "Release image version is valid",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
		{
			name: "When hosted cluster version history is empty, it should report valid condition",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64"
				return np
			}(),
			hostedCluster: func() *hyperv1.HostedCluster {
				hc := baseHostedCluster.DeepCopy()
				hc.Status.Version.History = []configv1.UpdateHistory{}
				hc.Status.Version.Desired = configv1.Release{
					Version: "4.18.5",
				}
				return hc
			}(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.18.5",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            "Release image version is valid",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
		{
			name: "When nodePool version is three minor versions lower (n-3), it should report valid condition",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64"
				return np
			}(),
			hostedCluster: func() *hyperv1.HostedCluster {
				hc := baseHostedCluster.DeepCopy()
				hc.Status.Version.History[0].Version = "4.18.0"
				return hc
			}(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.15.0",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            "Release image version is valid",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
		{
			name: "When nodePool version is four minor versions lower (n-4), it should report invalid condition",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.14.0-x86_64"
				return np
			}(),
			hostedCluster: func() *hyperv1.HostedCluster {
				hc := baseHostedCluster.DeepCopy()
				hc.Status.Version.History[0].Version = "4.18.0"
				return hc
			}(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.14.0",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.NodePoolUnsupportedSkewReason,
				Message:            "NodePool minor version 4.14 is less than 4.15, which is the minimum NodePool version compatible with the 4.18 HostedCluster",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
		{
			name: "When nodePool patch version is lower than control plane (same minor version), it should report valid condition",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64"
				return np
			}(),
			hostedCluster: func() *hyperv1.HostedCluster {
				hc := baseHostedCluster.DeepCopy()
				hc.Status.Version.History[0].Version = "4.18.10"
				return hc
			}(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.18.5",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            "Release image version is valid",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
		{
			name: "When nodePool patch version is higher than control plane (same minor version), it should report invalid condition",
			nodePool: func() *hyperv1.NodePool {
				np := baseNodePool.DeepCopy()
				np.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.18.10-x86_64"
				return np
			}(),
			hostedCluster: func() *hyperv1.HostedCluster {
				hc := baseHostedCluster.DeepCopy()
				hc.Status.Version.History[0].Version = "4.18.5"
				return hc
			}(),
			releaseProvider: &fakereleaseprovider.FakeReleaseProvider{
				Version: "4.18.10",
			},
			expectedCondition: &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.NodePoolUnsupportedSkewReason,
				Message:            "NodePool version 4.18.10 cannot be higher than the HostedCluster version 4.18.5",
				ObservedGeneration: 0,
			},
			expectedError: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			r := NodePoolReconciler{
				Client:          fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects([]client.Object{tc.nodePool, tc.hostedCluster, basePullSecret}...).Build(),
				ReleaseProvider: tc.releaseProvider,
			}

			// Run the test
			result, err := r.supportedVersionSkewCondition(context.Background(), tc.nodePool, tc.hostedCluster)

			// Check the results
			if tc.expectedError == "" {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result).To(BeNil())
			} else {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(Equal(tc.expectedError))
				g.Expect(result).NotTo(BeNil())
			}

			// Check the condition
			condition := FindStatusCondition(tc.nodePool.Status.Conditions, hyperv1.NodePoolSupportedVersionSkewConditionType)
			g.Expect(condition).NotTo(BeNil())

			g.Expect(condition.Type).To(Equal(tc.expectedCondition.Type))
			g.Expect(condition.Status).To(Equal(tc.expectedCondition.Status))
			g.Expect(condition.Reason).To(Equal(tc.expectedCondition.Reason))
			g.Expect(condition.Message).To(Equal(tc.expectedCondition.Message))
		})
	}
}

func TestNodePoolReconciler_reconcile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		hcluster *hyperv1.HostedCluster
		nodePool *hyperv1.NodePool
		want     ctrl.Result
		wantErr  bool
	}{
		{
			name: "When NodePool and HostedCluster are valid, it should reconcile successfully",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hc",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{
							{
								State:   configv1.CompletedUpdate,
								Version: "4.18.5",
							},
						},
					},
				},
			},
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-np",
					Namespace: "test-ns",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-hc",
					Replicas:    ptr.To(int32(3)),
					Release: hyperv1.Release{
						Image: "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64",
					},
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			want:    ctrl.Result{},
			wantErr: false,
		},
		{
			name: "When reconciling, it should set conditions in the expected order",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hc",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{
							{
								State:   configv1.CompletedUpdate,
								Version: "4.18.5",
							},
						},
					},
				},
			},
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-np",
					Namespace: "test-ns",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-hc",
					Replicas:    ptr.To(int32(3)),
					Release: hyperv1.Release{
						Image: "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64",
					},
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			want:    ctrl.Result{},
			wantErr: false,
		},
		{
			name: "When ignition endpoint is missing, it should exit early from condition loop",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hc",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedClusterSpec{
					Release: hyperv1.Release{
						Image: "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64",
					},
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret",
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
				Status: hyperv1.HostedClusterStatus{
					// Missing IgnitionEndpoint - this should cause early exit
					IgnitionEndpoint: "",
					Version: &hyperv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{
							{
								State:   configv1.CompletedUpdate,
								Version: "4.18.5",
							},
						},
					},
				},
			},
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-np",
					Namespace: "test-ns",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-hc",
					Replicas:    ptr.To(int32(3)),
					Release: hyperv1.Release{
						Image: "quay.io/openshift-release-dev/ocp-release:4.18.5-x86_64",
					},
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: ptr.To(intstr.FromInt(0)),
								MaxSurge:       ptr.To(intstr.FromInt(1)),
							},
						},
					},
				},
			},
			want:    ctrl.Result{},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			pullSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pull-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: []byte(`{"auths":{"quay.io":{"auth":"","email":""}}}`),
				},
			}

			r := NodePoolReconciler{
				Client: fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithObjects([]client.Object{tt.hcluster, tt.nodePool, pullSecret}...).
					Build(),
				ReleaseProvider: &fakereleaseprovider.FakeReleaseProvider{
					Version: "4.18.5",
				},
				ImageMetadataProvider:  &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{},
				CreateOrUpdateProvider: upsert.New(false),
			}

			got, gotErr := r.reconcile(context.Background(), tt.hcluster, tt.nodePool)
			if gotErr != nil {
				if !tt.wantErr {
					t.Errorf("reconcile() failed: %v", gotErr)
				}
				return
			}
			if tt.wantErr {
				t.Fatal("reconcile() succeeded unexpectedly")
			}
			g.Expect(got).To(Equal(tt.want))

			// For the condition order test, verify conditions are set in the expected order
			if tt.name == "When reconciling, it should set conditions in the expected order" {
				// Expected condition order based on reconcile() signalConditions array
				expectedConditionOrder := []string{
					hyperv1.NodePoolAutoscalingEnabledConditionType,
					hyperv1.NodePoolUpdateManagementEnabledConditionType,
					hyperv1.NodePoolValidReleaseImageConditionType,
					string(hyperv1.IgnitionEndpointAvailable),
					hyperv1.NodePoolValidArchPlatform,
					hyperv1.NodePoolReconciliationActiveConditionType,
					hyperv1.NodePoolSupportedVersionSkewConditionType,
					hyperv1.NodePoolValidMachineConfigConditionType,
					hyperv1.NodePoolUpdatingConfigConditionType,
					hyperv1.NodePoolUpdatingVersionConditionType,
					hyperv1.NodePoolValidGeneratedPayloadConditionType,
					hyperv1.NodePoolReachedIgnitionEndpoint,
					hyperv1.NodePoolReadyConditionType,
					hyperv1.NodePoolAllMachinesReadyConditionType,
					hyperv1.NodePoolAllNodesHealthyConditionType,
					hyperv1.NodePoolValidPlatformConfigConditionType,
				}

				// Build a map of condition type to index in the expected order
				expectedOrderMap := make(map[string]int)
				for i, condType := range expectedConditionOrder {
					expectedOrderMap[condType] = i
				}

				// Verify that conditions that are present appear in the correct relative order
				lastSeenIndex := -1
				for _, condition := range tt.nodePool.Status.Conditions {
					if expectedIndex, found := expectedOrderMap[condition.Type]; found {
						if expectedIndex < lastSeenIndex {
							t.Errorf("Condition %s (expected index %d) appears after condition with index %d, violating expected order",
								condition.Type, expectedIndex, lastSeenIndex)
						}
						lastSeenIndex = expectedIndex
					}
				}
			}

			// For the early exit test, verify the function exited early from the condition loop
			if tt.name == "When ignition endpoint is missing, it should exit early from condition loop" {
				// Verify IgnitionEndpointAvailable condition is set to False
				ignitionCondition := FindStatusCondition(tt.nodePool.Status.Conditions, string(hyperv1.IgnitionEndpointAvailable))
				g.Expect(ignitionCondition).NotTo(BeNil(), "IgnitionEndpointAvailable condition should be set")
				g.Expect(ignitionCondition.Status).To(Equal(corev1.ConditionFalse), "IgnitionEndpointAvailable should be False")
				g.Expect(ignitionCondition.Reason).To(Equal(hyperv1.IgnitionEndpointMissingReason), "Reason should be IgnitionEndpointMissing")

				// Verify that conditions processed after ignitionEndpointAvailableCondition are NOT set
				// These conditions come later in the signalConditions array and should not be evaluated
				// due to early exit at nodepool_controller.go:308-310
				laterConditions := []string{
					hyperv1.NodePoolSupportedVersionSkewConditionType,
					hyperv1.NodePoolValidMachineConfigConditionType,
					hyperv1.NodePoolUpdatingConfigConditionType,
					hyperv1.NodePoolUpdatingVersionConditionType,
					hyperv1.NodePoolValidGeneratedPayloadConditionType,
					hyperv1.NodePoolReachedIgnitionEndpoint,
				}
				for _, condType := range laterConditions {
					condition := FindStatusCondition(tt.nodePool.Status.Conditions, condType)
					if condition != nil {
						t.Errorf("Condition %s should not be set due to early exit, but was found", condType)
					}
				}
			}
		})
	}

	tunedConfigMapName := TunedConfigMap(ntoTestControlPlaneNamespace, ntoTestNodePoolName).Name
	performanceProfileConfigMapName := PerformanceProfileConfigMap(ntoTestControlPlaneNamespace, ntoTestPerformanceSource, ntoTestNodePoolName).Name
	mirroredName := mirroredConfigMapName(ntoTestRuntimeSource, ntoTestNodePoolName)
	expectTunedDirtyRatio := func(value string) func(g Gomega, before, after map[string]ntoConfigMapState) {
		return func(g Gomega, before, after map[string]ntoConfigMapState) {
			g.Expect(after).To(HaveKey(tunedConfigMapName))
			g.Expect(after[tunedConfigMapName].Data[tuningConfigKey]).To(ContainSubstring(fmt.Sprintf(`vm.dirty_ratio=%q`, value)))
		}
	}
	futureDate := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	pastDate := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	pauseTests := []struct {
		name         string
		capabilities *hyperv1.Capabilities
		// pausedUntil is set together with the input changes. Nil keeps the NodePool unpaused.
		pausedUntil      *string
		wantRequeueAfter time.Duration
		// resumedUntil ends the pause. Nil removes the field.
		resumedUntil  *string
		tuningConfig  []corev1.LocalObjectReference
		sourceChanges map[string]string
		// wantPausedTuningConfig is the ValidTuningConfig status while paused. Empty expects no condition.
		wantPausedTuningConfig corev1.ConditionStatus
		wantResumeErr          string
		wantMirrored           func(g Gomega, before, after map[string]ntoConfigMapState)
	}{
		{
			name:                   "When pausedUntil is true and the Tuned source changes, it should keep NTO ConfigMaps unchanged until the field is removed",
			pausedUntil:            ptr.To("true"),
			sourceChanges:          map[string]string{ntoTestTunedSource: ntoTestTunedManifest("60")},
			wantPausedTuningConfig: corev1.ConditionTrue,
			wantMirrored:           expectTunedDirtyRatio("60"),
		},
		{
			name:                   "When pausedUntil is a future date and the Tuned source changes, it should keep NTO ConfigMaps unchanged until pausedUntil is in the past",
			pausedUntil:            ptr.To(futureDate),
			wantRequeueAfter:       time.Hour,
			resumedUntil:           ptr.To(pastDate),
			sourceChanges:          map[string]string{ntoTestTunedSource: ntoTestTunedManifest("60")},
			wantPausedTuningConfig: corev1.ConditionTrue,
			wantMirrored:           expectTunedDirtyRatio("60"),
		},
		{
			name:                   "When pausedUntil is true and tuningConfig switches to a PerformanceProfile, it should not create or delete NTO ConfigMaps until pausedUntil is false",
			pausedUntil:            ptr.To("true"),
			resumedUntil:           ptr.To("false"),
			tuningConfig:           []corev1.LocalObjectReference{{Name: ntoTestPerformanceSource}},
			wantPausedTuningConfig: corev1.ConditionTrue,
			wantMirrored: func(g Gomega, before, after map[string]ntoConfigMapState) {
				g.Expect(after).ToNot(HaveKey(tunedConfigMapName))
				g.Expect(after).To(HaveKey(performanceProfileConfigMapName))
				g.Expect(after[performanceProfileConfigMapName].Data[tuningConfigKey]).To(ContainSubstring("cnf-performance"))
			},
		},
		{
			name:                   "When pausedUntil is true and a mirrored ContainerRuntimeConfig changes, it should keep the mirrored ConfigMap unchanged until the field is removed",
			pausedUntil:            ptr.To("true"),
			sourceChanges:          map[string]string{ntoTestRuntimeSource: ntoTestContainerRuntimeManifest(4096)},
			wantPausedTuningConfig: corev1.ConditionTrue,
			wantMirrored: func(g Gomega, before, after map[string]ntoConfigMapState) {
				g.Expect(after).To(HaveKey(mirroredName))
				g.Expect(after[mirroredName].Data[TokenSecretConfigKey]).To(ContainSubstring("pidsLimit: 4096"))
			},
		},
		{
			name:          "When the NodePool is not paused and the Tuned source changes, it should mirror the change on the next reconcile",
			sourceChanges: map[string]string{ntoTestTunedSource: ntoTestTunedManifest("60")},
			wantMirrored:  expectTunedDirtyRatio("60"),
		},
		{
			name:          "When the NodeTuning capability is disabled, it should not create NTO ConfigMaps or tuning conditions while paused or after the pause ends",
			capabilities:  &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.NodeTuningCapability}},
			pausedUntil:   ptr.To("true"),
			sourceChanges: map[string]string{ntoTestTunedSource: ntoTestTunedManifest("60")},
			wantMirrored: func(g Gomega, before, after map[string]ntoConfigMapState) {
				g.Expect(before).To(BeEmpty())
				g.Expect(after).To(BeEmpty())
			},
		},
		{
			name:                   "When pausedUntil is true and the Tuned source becomes invalid, it should report ValidTuningConfig False while paused without blocking the pause",
			pausedUntil:            ptr.To("true"),
			sourceChanges:          map[string]string{ntoTestTunedSource: ntoTestInvalidTunedManifest},
			wantPausedTuningConfig: corev1.ConditionFalse,
			wantResumeErr:          "failed to reconcile NTO",
			wantMirrored: func(g Gomega, before, after map[string]ntoConfigMapState) {
				g.Expect(after).To(Equal(before))
			},
		},
	}
	for _, tc := range pauseTests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newNTOReconcileFixture(t, tc.capabilities, nil)
			g := f.g

			_, err := f.reconcile()
			g.Expect(err).ToNot(HaveOccurred(), "the initial unpaused reconcile must mirror the tuning inputs")
			before := f.snapshot()
			if tc.capabilities == nil {
				g.Expect(before).To(HaveKey(tunedConfigMapName))
				g.Expect(before[tunedConfigMapName].Data[tuningConfigKey]).To(ContainSubstring(`vm.dirty_ratio="55"`))
				g.Expect(before).To(HaveKey(mirroredName))
			}

			f.updateNodePool(func(np *hyperv1.NodePool) {
				np.Spec.PausedUntil = tc.pausedUntil
				if tc.tuningConfig != nil {
					np.Spec.TuningConfig = tc.tuningConfig
				}
			})
			for name, manifest := range tc.sourceChanges {
				f.updateSource(name, manifest)
			}

			result, err := f.reconcile()
			if tc.pausedUntil != nil {
				g.Expect(err).ToNot(HaveOccurred(), "a paused reconcile must not reconcile NTO inputs")
				if tc.wantRequeueAfter == 0 {
					g.Expect(result).To(Equal(ctrl.Result{}))
				} else {
					g.Expect(result.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", tc.wantRequeueAfter)))
				}
				g.Expect(f.snapshot()).To(Equal(before), "NTO ConfigMaps in the control plane namespace must not change while paused")
				f.expectCAPIPaused()

				paused := f.nodePool()
				g.Expect(FindStatusCondition(paused.Status.Conditions, hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType)).To(BeNil(),
					"a PerformanceProfile staged while paused must not be reported as applied")
				validTuningConfig := FindStatusCondition(paused.Status.Conditions, hyperv1.NodePoolValidTuningConfigConditionType)
				if tc.wantPausedTuningConfig == "" {
					g.Expect(validTuningConfig).To(BeNil())
				} else {
					g.Expect(validTuningConfig).ToNot(BeNil())
					g.Expect(validTuningConfig.Status).To(Equal(tc.wantPausedTuningConfig), "ValidTuningConfig must track the tuningConfig input while paused")
				}
				if tc.wantPausedTuningConfig == corev1.ConditionFalse {
					g.Expect(validTuningConfig.Reason).To(Equal(hyperv1.NodePoolValidationFailedReason))
					g.Expect(validTuningConfig.ObservedGeneration).To(Equal(paused.Generation))
				}

				f.updateNodePool(func(np *hyperv1.NodePool) {
					np.Spec.PausedUntil = tc.resumedUntil
				})
				_, err = f.reconcile()
			}
			if tc.wantResumeErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantResumeErr)))
				validTuningConfig := FindStatusCondition(f.nodePool().Status.Conditions, hyperv1.NodePoolValidTuningConfigConditionType)
				g.Expect(validTuningConfig).ToNot(BeNil())
				g.Expect(validTuningConfig.Status).To(Equal(corev1.ConditionFalse))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			tc.wantMirrored(g, before, f.snapshot())
		})
	}

	t.Run("When the NodePool is paused at creation, it should report ValidTuningConfig without writing NTO ConfigMaps", func(t *testing.T) {
		t.Parallel()
		f := newNTOReconcileFixture(t, nil, func(np *hyperv1.NodePool) {
			np.Spec.PausedUntil = ptr.To("true")
		})
		g := f.g
		var logs []string
		f.ctx = ctrl.LoggerInto(f.ctx, funcr.New(func(prefix, args string) {
			logs = append(logs, args)
		}, funcr.Options{}))

		result, err := f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(f.snapshot()).To(BeEmpty(), "no NTO ConfigMaps may be created while paused")
		err = f.c.Get(f.ctx, client.ObjectKey{Namespace: ntoTestControlPlaneNamespace, Name: ntoTestNodePoolName}, &capiv1.MachineDeployment{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "CAPI resources must not be created while paused")

		paused := f.nodePool()
		validTuningConfig := FindStatusCondition(paused.Status.Conditions, hyperv1.NodePoolValidTuningConfigConditionType)
		g.Expect(validTuningConfig).ToNot(BeNil(), "a NodePool paused at creation must still report tuningConfig validation")
		g.Expect(validTuningConfig.Status).To(Equal(corev1.ConditionTrue))
		g.Expect(validTuningConfig.ObservedGeneration).To(Equal(paused.Generation))
		g.Expect(FindStatusCondition(paused.Status.Conditions, hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType)).To(BeNil())
		g.Expect(logs).To(ContainElement(ContainSubstring("Reconciliation paused")), "the reconcile logs must be captured")
		g.Expect(logs).ToNot(ContainElement(ContainSubstring("no PerformanceProfile ConfigMap status found")),
			"a paused NodePool without an applied PerformanceProfile must not log a missing status")

		f.updateNodePool(func(np *hyperv1.NodePool) {
			np.Spec.PausedUntil = nil
		})
		_, err = f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(f.snapshot()).To(HaveKey(tunedConfigMapName))
	})

	t.Run("When a paused NodePool has an applied PerformanceProfile, it should refresh its observed conditions without applying desired changes", func(t *testing.T) {
		t.Parallel()
		f := newNTOReconcileFixture(t, nil, func(np *hyperv1.NodePool) {
			np.Spec.TuningConfig = []corev1.LocalObjectReference{{Name: ntoTestPerformanceSource}}
		}, ntoTestPerformanceProfileStatusConfigMap(corev1.ConditionFalse))
		g := f.g

		_, err := f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		before := f.snapshot()
		g.Expect(before).To(HaveKey(performanceProfileConfigMapName))
		applied := f.nodePool()
		degraded := FindStatusCondition(applied.Status.Conditions, hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType)
		g.Expect(degraded).ToNot(BeNil())
		g.Expect(degraded.Status).To(Equal(corev1.ConditionFalse))
		g.Expect(degraded.ObservedGeneration).To(Equal(applied.Generation))

		// Pause, stage a Tuned-only tuningConfig, and let NTO report the applied profile as degraded.
		f.updateNodePool(func(np *hyperv1.NodePool) {
			np.Spec.PausedUntil = ptr.To("true")
			np.Spec.TuningConfig = []corev1.LocalObjectReference{{Name: ntoTestTunedSource}}
		})
		f.updatePerformanceProfileStatus(ntoTestPerformanceProfileStatusConfigMap(corev1.ConditionTrue).Data)

		result, err := f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(f.snapshot()).To(Equal(before), "the applied PerformanceProfile must not be replaced or deleted while paused")
		f.expectCAPIPaused()

		paused := f.nodePool()
		g.Expect(paused.Generation).To(BeNumerically(">", applied.Generation))
		degraded = FindStatusCondition(paused.Status.Conditions, hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType)
		g.Expect(degraded).ToNot(BeNil(), "PerformanceProfile conditions must not be cleared because desired input changed while paused")
		g.Expect(degraded.Status).To(Equal(corev1.ConditionTrue), "the observed PerformanceProfile status must be refreshed while paused")
		g.Expect(degraded.ObservedGeneration).To(Equal(applied.Generation), "observed status describes the applied generation, not the staged one")
		validTuningConfig := FindStatusCondition(paused.Status.Conditions, hyperv1.NodePoolValidTuningConfigConditionType)
		g.Expect(validTuningConfig).ToNot(BeNil())
		g.Expect(validTuningConfig.Status).To(Equal(corev1.ConditionTrue))
		g.Expect(validTuningConfig.ObservedGeneration).To(Equal(paused.Generation))

		// A PerformanceProfile status that cannot be read while paused is logged and does not stop the pause.
		f.updatePerformanceProfileStatus(map[string]string{"status": "conditions: ["})
		result, err = f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(f.snapshot()).To(Equal(before))
		f.expectCAPIPaused()
		degraded = FindStatusCondition(f.nodePool().Status.Conditions, hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType)
		g.Expect(degraded).ToNot(BeNil())
		g.Expect(degraded.Status).To(Equal(corev1.ConditionTrue), "an unreadable status keeps the last observed conditions")

		f.updateNodePool(func(np *hyperv1.NodePool) {
			np.Spec.PausedUntil = nil
		})
		_, err = f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		after := f.snapshot()
		g.Expect(after).To(HaveKey(tunedConfigMapName))
		g.Expect(after).ToNot(HaveKey(performanceProfileConfigMapName))
		g.Expect(FindStatusCondition(f.nodePool().Status.Conditions, hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType)).To(BeNil())
	})

	t.Run("When the applied PerformanceProfile is being deleted as the NodePool pauses, it should not report its conditions while paused", func(t *testing.T) {
		t.Parallel()
		f := newNTOReconcileFixture(t, nil, func(np *hyperv1.NodePool) {
			np.Spec.TuningConfig = []corev1.LocalObjectReference{{Name: ntoTestPerformanceSource}}
		}, ntoTestPerformanceProfileStatusConfigMap(corev1.ConditionFalse))
		g := f.g

		_, err := f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		// NTO keeps the PerformanceProfile ConfigMap with a finalizer until the profile is removed from the hosted cluster.
		performanceProfile := &corev1.ConfigMap{}
		key := client.ObjectKey{Namespace: ntoTestControlPlaneNamespace, Name: performanceProfileConfigMapName}
		g.Expect(f.c.Get(f.ctx, key, performanceProfile)).To(Succeed())
		performanceProfile.Finalizers = append(performanceProfile.Finalizers, "hypershift.openshift.io/foreground-deletion")
		g.Expect(f.c.Update(f.ctx, performanceProfile)).To(Succeed())

		// Removing the profile while unpaused deletes its ConfigMap and clears its conditions.
		f.updateNodePool(func(np *hyperv1.NodePool) {
			np.Spec.TuningConfig = []corev1.LocalObjectReference{{Name: ntoTestTunedSource}}
		})
		_, err = f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(f.c.Get(f.ctx, key, performanceProfile)).To(Succeed())
		g.Expect(performanceProfile.DeletionTimestamp.IsZero()).To(BeFalse(), "the PerformanceProfile ConfigMap must still be terminating")
		g.Expect(FindStatusCondition(f.nodePool().Status.Conditions, hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType)).To(BeNil())
		before := f.snapshot()

		f.updateNodePool(func(np *hyperv1.NodePool) {
			np.Spec.PausedUntil = ptr.To("true")
		})
		result, err := f.reconcile()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(f.snapshot()).To(Equal(before))
		f.expectCAPIPaused()
		g.Expect(FindStatusCondition(f.nodePool().Status.Conditions, hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType)).To(BeNil(),
			"a PerformanceProfile that is being deleted must not be reported as applied while paused")
	})
}

const (
	ntoTestReleaseImage          = "quay.io/openshift-release-dev/ocp-release:4.22.15-x86_64"
	ntoTestNodePoolName          = "workers"
	ntoTestControlPlaneNamespace = "clusters-tuning"
	ntoTestTunedSource           = "tuned-dirty-ratio"
	ntoTestPerformanceSource     = "performance-profile"
	ntoTestRuntimeSource         = "container-runtime-pids"

	ntoTestPerformanceProfileManifest = `apiVersion: performance.openshift.io/v2
kind: PerformanceProfile
metadata:
  name: cnf-performance
spec:
  cpu:
    isolated: 1,3-39,41,43-79
    reserved: 0,2,40,42
  machineConfigPoolSelector:
    machineconfiguration.openshift.io/role: worker-cnf
  nodeSelector:
    node-role.kubernetes.io/worker-cnf: ""
  numa:
    topologyPolicy: restricted
  realTimeKernel:
    enabled: true
  workloadHints:
    highPowerConsumption: false
    realTime: true
`
	ntoTestInvalidTunedManifest = `apiVersion: tuned.openshift.io/v1
kind: Tuned
metadata:
  name: dirty-ratio
spec:
  unsupportedField: true
`
)

// ntoTestTunedManifest returns a Tuned manifest that sets vm.dirty_ratio.
func ntoTestTunedManifest(dirtyRatio string) string {
	return fmt.Sprintf(`apiVersion: tuned.openshift.io/v1
kind: Tuned
metadata:
  name: dirty-ratio
  namespace: openshift-cluster-node-tuning-operator
spec:
  profile:
  - data: |
      [main]
      summary=Custom OpenShift profile
      include=openshift-node

      [sysctl]
      vm.dirty_ratio="%s"
    name: dirty-ratio-profile
  recommend:
  - match:
    - label: dirty-ratio-node-label
    priority: 20
    profile: dirty-ratio-profile
`, dirtyRatio)
}

// ntoTestContainerRuntimeManifest returns a ContainerRuntimeConfig manifest that sets pidsLimit.
func ntoTestContainerRuntimeManifest(pidsLimit int) string {
	return fmt.Sprintf(`apiVersion: machineconfiguration.openshift.io/v1
kind: ContainerRuntimeConfig
metadata:
  name: set-pids-limit
spec:
  containerRuntimeConfig:
    logSizeMax: "0"
    overlaySize: "0"
    pidsLimit: %d
`, pidsLimit)
}

// ntoTestSourceKey returns the data key that holds the manifest of a tuning or config source ConfigMap.
func ntoTestSourceKey(name string) string {
	if name == ntoTestRuntimeSource {
		return TokenSecretConfigKey
	}
	return tuningConfigKey
}

// ntoTestPerformanceProfileStatusConfigMap returns the PerformanceProfile status ConfigMap that NTO generates for
// the test NodePool, reporting the given Degraded status.
func ntoTestPerformanceProfileStatusConfigMap(degraded corev1.ConditionStatus) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "perfprofile-" + ntoTestNodePoolName + "-status",
			Namespace: ntoTestControlPlaneNamespace,
			Labels: map[string]string{
				npconstants.NodeTuningGeneratedPerformanceProfileStatusLabel: "true",
				hyperv1.NodePoolLabel: ntoTestNodePoolName,
			},
		},
		Data: map[string]string{
			"status": makePerformanceProfileStatusAsString(
				withCondition(crconditionsv1.Condition{Type: crconditionsv1.ConditionAvailable, Status: corev1.ConditionTrue}),
				withCondition(crconditionsv1.Condition{Type: crconditionsv1.ConditionDegraded, Status: degraded}),
			),
		},
	}
}

// ntoReconcileFixture runs NodePoolReconciler.Reconcile against a fake client for an AWS NodePool with tuning inputs.
type ntoReconcileFixture struct {
	g       Gomega
	ctx     context.Context
	c       client.Client
	r       *NodePoolReconciler
	request ctrl.Request
}

// newNTOReconcileFixture returns a fixture whose NodePool references the Tuned source in tuningConfig and the
// ContainerRuntimeConfig source in config. mutate customizes the NodePool, and extra objects are added to the client.
func newNTOReconcileFixture(t *testing.T, capabilities *hyperv1.Capabilities, mutate func(*hyperv1.NodePool), extra ...client.Object) *ntoReconcileFixture {
	t.Helper()
	hc := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "tuning", Namespace: "clusters"},
		Spec: hyperv1.HostedClusterSpec{
			InfraID: "tuning-infra", Release: hyperv1.Release{Image: ntoTestReleaseImage},
			PullSecret:   corev1.LocalObjectReference{Name: "pull-secret"},
			Platform:     hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSPlatformSpec{Region: "eu-central-1"}},
			Capabilities: capabilities,
		},
		Status: hyperv1.HostedClusterStatus{
			PayloadArch: hyperv1.AMD64, IgnitionEndpoint: "ignition.tuning.example:443",
		},
	}
	np := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: ntoTestNodePoolName, Namespace: hc.Namespace, Generation: 1},
		Spec: hyperv1.NodePoolSpec{
			ClusterName: hc.Name, Release: hyperv1.Release{Image: ntoTestReleaseImage}, Arch: "amd64",
			Replicas: ptr.To[int32](1),
			Platform: hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{
				InstanceType: "m5.large", AMI: "ami-0a1b2c3d4e5f67890", Subnet: hyperv1.AWSResourceReference{ID: ptr.To("subnet-0a1b2c3d4e5f67890")},
			}},
			Management:   hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace, Replace: &hyperv1.ReplaceUpgrade{Strategy: hyperv1.UpgradeStrategyOnDelete}},
			TuningConfig: []corev1.LocalObjectReference{{Name: ntoTestTunedSource}},
			Config:       []corev1.LocalObjectReference{{Name: ntoTestRuntimeSource}},
		},
	}
	if mutate != nil {
		mutate(np)
	}
	ca := ignitionserver.IgnitionCACertSecret(ntoTestControlPlaneNamespace)
	ca.Data = map[string][]byte{corev1.TLSCertKey: []byte("unit-test-ca")}
	pullSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: hc.Spec.PullSecret.Name, Namespace: hc.Namespace}, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)}}
	objects := []client.Object{hc, np, ca, pullSecret, withKubeconfig(hc)}
	for name, manifest := range map[string]string{
		ntoTestTunedSource:       ntoTestTunedManifest("55"),
		ntoTestPerformanceSource: ntoTestPerformanceProfileManifest,
		ntoTestRuntimeSource:     ntoTestContainerRuntimeManifest(2048),
	} {
		objects = append(objects, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: hc.Namespace},
			Data:       map[string]string{ntoTestSourceKey(name): manifest},
		})
	}
	for _, name := range []string{"fips", "ssh", "apiserver-haproxy"} {
		objects = append(objects, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ntoTestControlPlaneNamespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}},
			Data:       map[string]string{TokenSecretConfigKey: fmt.Sprintf("apiVersion: machineconfiguration.openshift.io/v1\nkind: MachineConfig\nmetadata:\n  name: %s\nspec:\n  config:\n    ignition:\n      version: 3.2.0\n", name)},
		})
	}
	objects = append(objects, extra...)
	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithStatusSubresource(np).Build()
	return &ntoReconcileFixture{
		g:   NewWithT(t),
		ctx: t.Context(),
		c:   c,
		r: &NodePoolReconciler{
			Client: c, recorder: record.NewFakeRecorder(10),
			ReleaseProvider:         &fakereleaseprovider.FakeReleaseProvider{Version: "4.22.15"},
			HypershiftOperatorImage: "quay.io/openshift/hypershift-operator:latest",
			ImageMetadataProvider:   &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{Result: &dockerv1client.DockerImageConfig{Config: &docker10.DockerConfig{}}},
			CreateOrUpdateProvider:  upsert.New(false),
		},
		request: ctrl.Request{NamespacedName: client.ObjectKeyFromObject(np)},
	}
}

func (f *ntoReconcileFixture) reconcile() (ctrl.Result, error) {
	return f.r.Reconcile(f.ctx, f.request)
}

func (f *ntoReconcileFixture) nodePool() *hyperv1.NodePool {
	np := &hyperv1.NodePool{}
	f.g.ExpectWithOffset(1, f.c.Get(f.ctx, f.request.NamespacedName, np)).To(Succeed())
	return np
}

// updateNodePool applies mutate to the stored NodePool and bumps its generation, as the API server does for
// spec changes.
func (f *ntoReconcileFixture) updateNodePool(mutate func(*hyperv1.NodePool)) {
	np := &hyperv1.NodePool{}
	f.g.ExpectWithOffset(1, f.c.Get(f.ctx, f.request.NamespacedName, np)).To(Succeed())
	mutate(np)
	np.Generation++
	f.g.ExpectWithOffset(1, f.c.Update(f.ctx, np)).To(Succeed())
}

// updateSource replaces the manifest held by a tuning or config source ConfigMap.
func (f *ntoReconcileFixture) updateSource(name, manifest string) {
	source := &corev1.ConfigMap{}
	f.g.ExpectWithOffset(1, f.c.Get(f.ctx, client.ObjectKey{Namespace: f.request.Namespace, Name: name}, source)).To(Succeed())
	source.Data = map[string]string{ntoTestSourceKey(name): manifest}
	f.g.ExpectWithOffset(1, f.c.Update(f.ctx, source)).To(Succeed())
}

// updatePerformanceProfileStatus replaces the data of the NTO-generated PerformanceProfile status ConfigMap, as
// NTO does when the status of the applied profile changes.
func (f *ntoReconcileFixture) updatePerformanceProfileStatus(data map[string]string) {
	status := &corev1.ConfigMap{}
	key := client.ObjectKeyFromObject(ntoTestPerformanceProfileStatusConfigMap(corev1.ConditionFalse))
	f.g.ExpectWithOffset(1, f.c.Get(f.ctx, key, status)).To(Succeed())
	status.Data = data
	f.g.ExpectWithOffset(1, f.c.Update(f.ctx, status)).To(Succeed())
}

// expectCAPIPaused asserts that the NodePool reports ReconciliationActive=False and its MachineDeployment is paused.
func (f *ntoReconcileFixture) expectCAPIPaused() {
	reconciliationActive := FindStatusCondition(f.nodePool().Status.Conditions, hyperv1.NodePoolReconciliationActiveConditionType)
	f.g.ExpectWithOffset(1, reconciliationActive).ToNot(BeNil())
	f.g.ExpectWithOffset(1, reconciliationActive.Status).To(Equal(corev1.ConditionFalse))
	md := &capiv1.MachineDeployment{}
	f.g.ExpectWithOffset(1, f.c.Get(f.ctx, client.ObjectKey{Namespace: ntoTestControlPlaneNamespace, Name: ntoTestNodePoolName}, md)).To(Succeed())
	f.g.ExpectWithOffset(1, md.Annotations).To(HaveKeyWithValue(capiv1.PausedAnnotation, "true"))
}

// ntoConfigMapState is the observable state of a ConfigMap written by ntoReconcile.
type ntoConfigMapState struct {
	ResourceVersion string
	Data            map[string]string
}

// snapshot returns the Tuned, PerformanceProfile and mirrored ConfigMaps in the control plane namespace, keyed by name.
func (f *ntoReconcileFixture) snapshot() map[string]ntoConfigMapState {
	configMaps := &corev1.ConfigMapList{}
	f.g.ExpectWithOffset(1, f.c.List(f.ctx, configMaps, client.InNamespace(ntoTestControlPlaneNamespace))).To(Succeed())
	snapshot := map[string]ntoConfigMapState{}
	for _, cm := range configMaps.Items {
		for _, label := range []string{tunedConfigMapLabel, npconstants.PerformanceProfileConfigMapLabel, hyperv1.NTOMirroredConfigLabel} {
			if cm.Labels[label] == "true" {
				snapshot[cm.Name] = ntoConfigMapState{ResourceVersion: cm.ResourceVersion, Data: cm.Data}
				break
			}
		}
	}
	return snapshot
}

func TestEnqueueNodePoolsForCloudConfig(t *testing.T) {
	t.Parallel()
	hcNamespace := "clusters"
	hcName := "my-cluster"
	cpNamespace := "clusters-my-cluster"

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hcName,
			Namespace: cpNamespace,
			Annotations: map[string]string{
				k8sutil.HostedClusterAnnotation: hcNamespace + "/" + hcName,
			},
		},
	}

	matchingNodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "np-1",
			Namespace: hcNamespace,
		},
		Spec: hyperv1.NodePoolSpec{
			ClusterName: hcName,
		},
	}

	unrelatedNodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "np-other",
			Namespace: hcNamespace,
		},
		Spec: hyperv1.NodePoolSpec{
			ClusterName: "other-cluster",
		},
	}

	testCases := []struct {
		name     string
		cm       *corev1.ConfigMap
		objects  []client.Object
		expected []reconcile.Request
	}{
		{
			name: "When azure-cloud-config changes, it should enqueue matching NodePools",
			cm: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "azure-cloud-config",
					Namespace: cpNamespace,
				},
			},
			objects: []client.Object{hcp, matchingNodePool, unrelatedNodePool},
			expected: []reconcile.Request{
				{NamespacedName: types.NamespacedName{Name: "np-1", Namespace: hcNamespace}},
			},
		},
		{
			name: "When openstack-cloud-config changes, it should enqueue matching NodePools",
			cm: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "openstack-cloud-config",
					Namespace: cpNamespace,
				},
			},
			objects: []client.Object{hcp, matchingNodePool},
			expected: []reconcile.Request{
				{NamespacedName: types.NamespacedName{Name: "np-1", Namespace: hcNamespace}},
			},
		},
		{
			name: "When no HostedControlPlane exists in the namespace, it should return the zero value",
			cm: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "azure-cloud-config",
					Namespace: cpNamespace,
				},
			},
			objects:  []client.Object{matchingNodePool},
			expected: nil,
		},
		{
			name: "When HostedControlPlane has no cluster annotation, it should return the zero value",
			cm: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "azure-cloud-config",
					Namespace: cpNamespace,
				},
			},
			objects: []client.Object{
				&hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{
						Name:      hcName,
						Namespace: cpNamespace,
					},
				},
				matchingNodePool,
			},
			expected: nil,
		},
		{
			name: "When no NodePools match the HostedCluster, it should return empty",
			cm: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "azure-cloud-config",
					Namespace: cpNamespace,
				},
			},
			objects:  []client.Object{hcp, unrelatedNodePool},
			expected: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			// Deep-copy shared objects so parallel subtests don't race on
			// ResourceVersion mutations inside fake.ClientBuilder.Build().
			objs := make([]client.Object, len(tc.objects))
			for i, obj := range tc.objects {
				objs[i] = obj.DeepCopyObject().(client.Object)
			}

			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()
			r := &NodePoolReconciler{Client: c}

			result := r.enqueueNodePoolsForCloudConfig(context.Background(), tc.cm)
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}
