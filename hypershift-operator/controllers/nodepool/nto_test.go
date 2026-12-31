package nodepool

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	npconstants "github.com/openshift/hypershift/pkg/nodepool"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/upsert"

	performanceprofilev2 "github.com/openshift/cluster-node-tuning-operator/pkg/apis/performanceprofile/v2"
	crconditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func withCondition(condition crconditionsv1.Condition) func(*performanceprofilev2.PerformanceProfileStatus) {
	return func(status *performanceprofilev2.PerformanceProfileStatus) {
		for i := range status.Conditions {
			if status.Conditions[i].Type == condition.Type {
				status.Conditions[i] = condition
			}
		}
	}
}

func TestGetTuningConfig(t *testing.T) {
	tuned1 := `
apiVersion: tuned.openshift.io/v1
kind: Tuned
metadata:
  name: tuned-1
  namespace: openshift-cluster-node-tuning-operator
spec:
  profile:
  - data: |
      [main]
      summary=Custom OpenShift profile
      include=openshift-node

      [sysctl]
      vm.dirty_ratio="55"
    name: tuned-1-profile
  recommend:
  - match:
    - label: tuned-1-node-label
    priority: 20
    profile: tuned-1-profile
`
	tuned1Defaulted := `apiVersion: tuned.openshift.io/v1
kind: Tuned
metadata:
  creationTimestamp: null
  name: tuned-1
  namespace: openshift-cluster-node-tuning-operator
spec:
  profile:
  - data: |
      [main]
      summary=Custom OpenShift profile
      include=openshift-node

      [sysctl]
      vm.dirty_ratio="55"
    name: tuned-1-profile
  recommend:
  - match:
    - label: tuned-1-node-label
    operand:
      tunedConfig:
        reapply_sysctl: null
    priority: 20
    profile: tuned-1-profile
status: {}
`
	tuned2 := `
apiVersion: tuned.openshift.io/v1
kind: Tuned
metadata:
  name: tuned-2
  namespace: openshift-cluster-node-tuning-operator
spec:
  profile:
  - data: |
      [main]
      summary=Custom OpenShift profile
      include=openshift-node

      [sysctl]
      vm.dirty_background_ratio="25"
    name: tuned-2-profile
  recommend:
  - match:
    - label: tuned-2-node-label
    priority: 10
    profile: tuned-2-profile
`
	tuned2Defaulted := `apiVersion: tuned.openshift.io/v1
kind: Tuned
metadata:
  creationTimestamp: null
  name: tuned-2
  namespace: openshift-cluster-node-tuning-operator
spec:
  profile:
  - data: |
      [main]
      summary=Custom OpenShift profile
      include=openshift-node

      [sysctl]
      vm.dirty_background_ratio="25"
    name: tuned-2-profile
  recommend:
  - match:
    - label: tuned-2-node-label
    operand:
      tunedConfig:
        reapply_sysctl: null
    priority: 10
    profile: tuned-2-profile
status: {}
`
	perfprofOne := `apiVersion: performance.openshift.io/v2
kind: PerformanceProfile
metadata:
    name: perfprofOne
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
	perfprofTwo := `apiVersion: performance.openshift.io/v2
kind: PerformanceProfile
metadata:
    name: perfprofTwo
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
        enabled: false
    workloadHints:
        highPowerConsumption: false
        realTime: true
`
	perfprofOneDefaulted := `apiVersion: performance.openshift.io/v2
kind: PerformanceProfile
metadata:
  creationTimestamp: null
  name: perfprofOne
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
status: {}
`
	perfprofWithOvsDpdk := `apiVersion: performance.openshift.io/v2
kind: PerformanceProfile
metadata:
    name: perfprofWithOvsDpdk
spec:
    cpu:
        isolated: 1,3-39,41,43-79
        reserved: 0,2,40,42
        ovsDpdk: 80-81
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

	namespace := "test"
	testCases := []struct {
		name               string
		nodePool           *hyperv1.NodePool
		tuningConfig       []client.Object
		tunedExpect        string
		perfprofExpect     string
		perfProfNameExpect string
		error              bool
		errorContains      string
	}{
		{
			name: "When a single valid TunedConfig is provided, it should return the defaulted config",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					TuningConfig: []corev1.LocalObjectReference{
						{
							Name: "tuned-1",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			tuningConfig: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "tuned-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: tuned1,
					},
					BinaryData: nil,
				},
			},
			tunedExpect:    tuned1Defaulted,
			perfprofExpect: "",
			error:          false,
		},
		{
			name: "When two valid TunedConfigs are provided, it should return both defaulted configs",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					TuningConfig: []corev1.LocalObjectReference{
						{
							Name: "tuned-1",
						},
						{
							Name: "tuned-2",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			tuningConfig: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "tuned-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: tuned1,
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "tuned-2",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: tuned2,
					},
				},
			},
			tunedExpect:    tuned1Defaulted + "\n---\n" + tuned2Defaulted,
			perfprofExpect: "",
			error:          false,
		},
		{
			name: "When a non-existent TunedConfig is referenced, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					TuningConfig: []corev1.LocalObjectReference{
						{
							Name: "does-not-exist",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			tuningConfig:   []client.Object{},
			tunedExpect:    "",
			perfprofExpect: "",
			error:          true,
		},
		//-------------------------------------------------------------------------
		{
			name: "When a single valid PerformanceProfileConfig is provided, it should return the defaulted config",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					TuningConfig: []corev1.LocalObjectReference{
						{
							Name: "perfprofOne",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			tuningConfig: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "perfprofOne",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: perfprofOne,
					},
					BinaryData: nil,
				},
			},
			tunedExpect:        "",
			perfprofExpect:     perfprofOneDefaulted,
			perfProfNameExpect: "perfprofOne",
			error:              false,
		},
		{
			name: "When a PerformanceProfileConfig specifies ovsDpdk CPUs, it should reject the unsupported field before forwarding",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					TuningConfig: []corev1.LocalObjectReference{
						{
							Name: "perfprofWithOvsDpdk",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			tuningConfig: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "perfprofWithOvsDpdk",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: perfprofWithOvsDpdk,
					},
				},
			},
			error:         true,
			errorContains: "PerformanceProfile spec.cpu.ovsDpdk is not supported in NodePool tuningConfig",
		},
		{
			name: "When more than one PerformanceProfileConfig is provided, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					TuningConfig: []corev1.LocalObjectReference{
						{
							Name: "perfprofOne",
						},
						{
							Name: "perfprofTwo",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			tuningConfig: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "perfprofOne",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: perfprofOne,
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "perfprofTwo",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: perfprofTwo,
					},
				},
			},
			tunedExpect:    "",
			perfprofExpect: "",
			error:          true,
		},
		{
			name: "When a non-existent PerformanceProfile is referenced, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					TuningConfig: []corev1.LocalObjectReference{
						{
							Name: "does-not-exist",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			tuningConfig:   []client.Object{},
			tunedExpect:    "",
			perfprofExpect: "",
			error:          true,
		},
		{
			name: "When PerformanceProfiles and Tuned Configs coexist, it should return both",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					TuningConfig: []corev1.LocalObjectReference{
						{
							Name: "tuned-1",
						},
						{
							Name: "tuned-2",
						},
						{
							Name: "perfprofOne",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			tuningConfig: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "tuned-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: tuned1,
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "tuned-2",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: tuned2,
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "perfprofOne",
						Namespace: namespace,
					},
					Data: map[string]string{
						tuningConfigKey: perfprofOne,
					},
				},
			},
			tunedExpect:        tuned1Defaulted + "\n---\n" + tuned2Defaulted,
			perfprofExpect:     perfprofOneDefaulted,
			perfProfNameExpect: "perfprofOne",
			error:              false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			r := NodePoolReconciler{
				Client: fake.NewClientBuilder().WithObjects(tc.tuningConfig...).Build(),
			}

			td, pp, ppName, err := r.getTuningConfig(t.Context(), tc.nodePool)

			if tc.error {
				g.Expect(err).To(HaveOccurred())
				if tc.errorContains != "" {
					g.Expect(err).To(MatchError(ContainSubstring(tc.errorContains)))
					g.Expect(td).To(BeEmpty())
					g.Expect(pp).To(BeEmpty())
					g.Expect(ppName).To(BeEmpty())
				}
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			if diff := cmp.Diff(td, tc.tunedExpect); diff != "" {
				t.Errorf("actual tuned config differs from expected: %s", diff)
				t.Logf("got: %s \n, expected: \n %s", td, tc.tunedExpect)
			}
			if diff := cmp.Diff(pp, tc.perfprofExpect); diff != "" {
				t.Errorf("actual Performance Profile config differs from expected: %s", diff)
				t.Logf("got:\n%s\n, expected:\n%s\n", pp, tc.perfprofExpect)
			}
			if diff := cmp.Diff(ppName, tc.perfProfNameExpect); diff != "" {
				t.Errorf("Performance Profile config name differ from expected: %s", diff)
				t.Logf("got:\n%s\n, expected:\n%s\n", ppName, tc.perfProfNameExpect)
			}
		})
	}
}

func TestReconcileMirroredConfigs(t *testing.T) {
	containerRuntimeConfig1 := `apiVersion: machineconfiguration.openshift.io/v1
	kind: ContainerRuntimeConfig
	metadata:
	 name: set-pids-limit
	spec:
	 containerRuntimeConfig:
	   pidsLimit: 2048
	`
	containerRuntimeConfig2 := `apiVersion: machineconfiguration.openshift.io/v1
	kind: ContainerRuntimeConfig
	metadata:
	 name: change-to-runc
	spec:
	 containerRuntimeConfig:
	   defaultRuntime: crun
	`

	kubeletConfig1 := `
    apiVersion: machineconfiguration.openshift.io/v1
    kind: KubeletConfig
    metadata:
      name: set-max-pods
    spec:
      kubeletConfig:
        maxPods: 100
`

	hcpNamespace := "hostedcontrolplane-namespace"
	npNamespace := "nodepool-namespace"
	npName := "nodepool-test"
	np := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      npName,
			Namespace: npNamespace,
		},
	}
	testCases := []struct {
		name                    string
		nodePool                *hyperv1.NodePool
		controlPlaneNamespace   string
		configsToBeMirrored     []*MirrorConfig
		existingConfigsInHcpNs  []client.Object
		expectedMirroredConfigs []corev1.ConfigMap
		configsForDeletion      []corev1.ConfigMap
		expectedError           bool
	}{
		{
			name:                  "When containerruntime config is mirrored, it should create the mirrored configmap",
			nodePool:              np,
			controlPlaneNamespace: hcpNamespace,
			configsToBeMirrored: []*MirrorConfig{
				{
					ConfigMap: &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: npNamespace,
						},
						Data: map[string]string{
							TokenSecretConfigKey: containerRuntimeConfig1,
						},
					},
					Labels: map[string]string{
						ContainerRuntimeConfigConfigMapLabel: "",
					},
				},
			},
			existingConfigsInHcpNs: nil,
			expectedMirroredConfigs: []corev1.ConfigMap{
				{
					Immutable: ptr.To(false),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("foo", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:       "true",
							nodePoolAnnotation:                   npName,
							ContainerRuntimeConfigConfigMapLabel: "",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: containerRuntimeConfig1,
					},
				},
			},
		},
		{
			name:                  "When configs change, it should delete outdated and create new mirrored configs",
			nodePool:              np,
			controlPlaneNamespace: hcpNamespace,
			configsToBeMirrored: []*MirrorConfig{
				{
					ConfigMap: &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "foo",
							Namespace: npNamespace,
						},
						Data: map[string]string{
							TokenSecretConfigKey: containerRuntimeConfig2,
						},
					},
					Labels: map[string]string{
						ContainerRuntimeConfigConfigMapLabel: "",
					},
				},
			},
			existingConfigsInHcpNs: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "bar",
						Namespace: npNamespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: containerRuntimeConfig1,
					},
				},
			},
			expectedMirroredConfigs: []corev1.ConfigMap{
				{
					Immutable: ptr.To(false),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("foo", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:       "true",
							nodePoolAnnotation:                   npName,
							ContainerRuntimeConfigConfigMapLabel: "",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: containerRuntimeConfig2,
					},
				},
			},
			configsForDeletion: []corev1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: containerRuntimeConfig1,
					},
				},
			},
		},
		{
			name:                  "When kubeletconfig is mirrored, it should create the mirrored configmap",
			nodePool:              np,
			controlPlaneNamespace: hcpNamespace,
			configsToBeMirrored: []*MirrorConfig{
				{
					ConfigMap: &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "bar",
							Namespace: npNamespace,
						},
						Data: map[string]string{
							TokenSecretConfigKey: kubeletConfig1,
						},
					},
					Labels: map[string]string{
						hyperv1.KubeletConfigConfigMapLabel: "true",
					},
				},
			},
			existingConfigsInHcpNs: nil,
			expectedMirroredConfigs: []corev1.ConfigMap{
				{
					Immutable: ptr.To(false),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:      "true",
							nodePoolAnnotation:                  npName,
							hyperv1.KubeletConfigConfigMapLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: kubeletConfig1,
					},
				},
			},
		},
		{
			name:                  "When an immutable mirrored ConfigMap exists and data changes, it should delete and recreate as mutable",
			nodePool:              np,
			controlPlaneNamespace: hcpNamespace,
			configsToBeMirrored: []*MirrorConfig{
				{
					ConfigMap: &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "bar",
							Namespace: npNamespace,
						},
						Data: map[string]string{
							TokenSecretConfigKey: kubeletConfig1,
						},
					},
					Labels: map[string]string{
						hyperv1.KubeletConfigConfigMapLabel: "true",
					},
				},
			},
			existingConfigsInHcpNs: []client.Object{
				&corev1.ConfigMap{
					Immutable: ptr.To(true),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:      "true",
							nodePoolAnnotation:                  npName,
							hyperv1.KubeletConfigConfigMapLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: "old-data",
					},
				},
			},
			expectedMirroredConfigs: []corev1.ConfigMap{
				{
					Immutable: ptr.To(false),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:      "true",
							nodePoolAnnotation:                  npName,
							hyperv1.KubeletConfigConfigMapLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: kubeletConfig1,
					},
				},
			},
		},
		{
			name:                  "When an immutable mirrored ConfigMap belongs to a different NodePool, it should not be deleted",
			nodePool:              np,
			controlPlaneNamespace: hcpNamespace,
			configsToBeMirrored: []*MirrorConfig{
				{
					ConfigMap: &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "bar",
							Namespace: npNamespace,
						},
						Data: map[string]string{
							TokenSecretConfigKey: kubeletConfig1,
						},
					},
					Labels: map[string]string{
						hyperv1.KubeletConfigConfigMapLabel: "true",
					},
				},
			},
			existingConfigsInHcpNs: []client.Object{
				&corev1.ConfigMap{
					Immutable: ptr.To(true),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:      "true",
							nodePoolAnnotation:                  "other-nodepool",
							hyperv1.KubeletConfigConfigMapLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: "old-data",
					},
				},
			},
			expectedMirroredConfigs: []corev1.ConfigMap{
				{
					Immutable: ptr.To(false),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:      "true",
							nodePoolAnnotation:                  npName,
							hyperv1.KubeletConfigConfigMapLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: kubeletConfig1,
					},
				},
			},
		},
		{
			name:                  "When an existing mirrored ConfigMap is already mutable, it should not be deleted",
			nodePool:              np,
			controlPlaneNamespace: hcpNamespace,
			configsToBeMirrored: []*MirrorConfig{
				{
					ConfigMap: &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "bar",
							Namespace: npNamespace,
						},
						Data: map[string]string{
							TokenSecretConfigKey: kubeletConfig1,
						},
					},
					Labels: map[string]string{
						hyperv1.KubeletConfigConfigMapLabel: "true",
					},
				},
			},
			existingConfigsInHcpNs: []client.Object{
				&corev1.ConfigMap{
					Immutable: ptr.To(false),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:      "true",
							nodePoolAnnotation:                  npName,
							hyperv1.KubeletConfigConfigMapLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: "old-data",
					},
				},
			},
			expectedMirroredConfigs: []corev1.ConfigMap{
				{
					Immutable: ptr.To(false),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							hyperv1.NTOMirroredConfigLabel:      "true",
							nodePoolAnnotation:                  npName,
							hyperv1.KubeletConfigConfigMapLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: kubeletConfig1,
					},
				},
			},
		},
		{
			name:                  "When multiple kubeletconfig objects exist, it should return validation error",
			nodePool:              np,
			controlPlaneNamespace: hcpNamespace,
			configsToBeMirrored: []*MirrorConfig{
				{
					ConfigMap: &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "bar",
							Namespace: npNamespace,
						},
						Data: map[string]string{
							TokenSecretConfigKey: kubeletConfig1,
						},
					},
					Labels: map[string]string{
						hyperv1.KubeletConfigConfigMapLabel: "true",
					},
				},
			},
			existingConfigsInHcpNs: []client.Object{
				&corev1.ConfigMap{
					Immutable: ptr.To(true),
					ObjectMeta: metav1.ObjectMeta{
						Name:      netutil.ShortenName("bar-2", npName, validation.LabelValueMaxLength),
						Namespace: hcpNamespace,
						Labels: map[string]string{
							nodeTuningGeneratedConfigLabel:      "true",
							nodePoolAnnotation:                  npName,
							hyperv1.KubeletConfigConfigMapLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: kubeletConfig1,
					},
				},
			},
			expectedError: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			r := NodePoolReconciler{
				Client:                 fake.NewClientBuilder().WithObjects(tc.existingConfigsInHcpNs...).Build(),
				CreateOrUpdateProvider: upsert.New(true),
			}
			err := r.reconcileMirroredConfigs(t.Context(), logr.Discard(), tc.configsToBeMirrored, tc.controlPlaneNamespace, tc.nodePool)
			if tc.expectedError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			for _, config := range tc.expectedMirroredConfigs {
				cm := &corev1.ConfigMap{}
				err := r.Get(t.Context(), client.ObjectKeyFromObject(&config), cm)
				g.Expect(err).ToNot(HaveOccurred())
				if diff := cmp.Diff(cm, &config, cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
					t.Errorf("actual mirrored config differs from expected: %s", diff)
					t.Logf("got:\n%+v\n, expected:\n%+v\n", cm, config)
				}
			}
			for _, config := range tc.configsForDeletion {
				cm := &corev1.ConfigMap{}
				err := r.Get(t.Context(), client.ObjectKeyFromObject(&config), cm)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
		})
	}
}

func TestSetPerformanceProfileConditions(t *testing.T) {
	controlPlaneNamespace := "clusters-hostedcluster01"
	userClustersNamespace := "clusters"
	nodePoolName := "hostedcluster01"

	testCases := []struct {
		name                         string
		PerformanceProfileStatusCM   *corev1.ConfigMap
		initialConditions            []hyperv1.NodePoolCondition
		wantConditions               map[string]hyperv1.NodePoolCondition
		hasPerformanceProfileApplied bool
	}{

		{
			name:                       "When no performance profile status ConfigMap exists, it should leave existing performance profile conditions unchanged",
			PerformanceProfileStatusCM: &corev1.ConfigMap{},
			initialConditions: []hyperv1.NodePoolCondition{{
				Type:               hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType,
				Status:             corev1.ConditionFalse,
				Reason:             "ExistingReason",
				Message:            "Existing message",
				ObservedGeneration: 1,
			}},
			wantConditions:               map[string]hyperv1.NodePoolCondition{},
			hasPerformanceProfileApplied: false,
		},

		{
			name: "When performance profile is available, it should set conditions to reflect availability",
			PerformanceProfileStatusCM: &corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{
					Kind:       "ConfigMap",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "perfprofile-" + nodePoolName + "-status",
					Namespace: controlPlaneNamespace,
					Labels: map[string]string{
						"hypershift.openshift.io/nto-generated-performance-profile-status": "true",
						"hypershift.openshift.io/nodePool":                                 nodePoolName,
						"hypershift.openshift.io/performanceProfileName":                   nodePoolName,
					},
					Annotations: map[string]string{
						"hypershift.openshift.io/nodePool": nodePoolName,
					},
				},
				Data: map[string]string{
					"status": makePerformanceProfileStatusAsString(
						withCondition(crconditionsv1.Condition{
							Type:   crconditionsv1.ConditionAvailable,
							Status: corev1.ConditionTrue,
						}),
						withCondition(crconditionsv1.Condition{
							Type:   crconditionsv1.ConditionUpgradeable,
							Status: corev1.ConditionTrue,
						})),
				},
			},
			wantConditions: map[string]hyperv1.NodePoolCondition{
				hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType,
					Status:  corev1.ConditionTrue,
					Message: "",
					Reason:  "",
				},
				hyperv1.NodePoolPerformanceProfileTuningProgressingConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningProgressingConditionType,
					Status:  corev1.ConditionFalse,
					Message: "",
					Reason:  "",
				},
				hyperv1.NodePoolPerformanceProfileTuningUpgradeableConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningUpgradeableConditionType,
					Status:  corev1.ConditionTrue,
					Message: "",
					Reason:  "",
				},
				hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType,
					Status:  corev1.ConditionFalse,
					Message: "",
					Reason:  "",
				},
			},
			hasPerformanceProfileApplied: true,
		},
		{
			name: "When performance profile is progressing, it should set conditions to reflect progress",
			PerformanceProfileStatusCM: &corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{
					Kind:       "ConfigMap",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "perfprofile-" + nodePoolName + "-status",
					Namespace: controlPlaneNamespace,
					Labels: map[string]string{
						"hypershift.openshift.io/nto-generated-performance-profile-status": "true",
						"hypershift.openshift.io/nodePool":                                 nodePoolName,
						"hypershift.openshift.io/performanceProfileName":                   nodePoolName,
					},
					Annotations: map[string]string{
						"hypershift.openshift.io/nodePool": nodePoolName,
					},
				},
				Data: map[string]string{
					"status": makePerformanceProfileStatusAsString(
						withCondition(crconditionsv1.Condition{
							Type:    crconditionsv1.ConditionProgressing,
							Status:  corev1.ConditionTrue,
							Reason:  "DeploymentStarting",
							Message: "Deployment is starting",
						})),
				},
			},
			wantConditions: map[string]hyperv1.NodePoolCondition{
				hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType,
					Status:  corev1.ConditionFalse,
					Message: "",
					Reason:  "",
				},
				hyperv1.NodePoolPerformanceProfileTuningProgressingConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningProgressingConditionType,
					Status:  corev1.ConditionTrue,
					Reason:  "DeploymentStarting",
					Message: "Deployment is starting",
				},
				hyperv1.NodePoolPerformanceProfileTuningUpgradeableConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningUpgradeableConditionType,
					Status:  corev1.ConditionFalse,
					Message: "",
					Reason:  "",
				},
				hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType,
					Status:  corev1.ConditionFalse,
					Message: "",
					Reason:  "",
				},
			},
			hasPerformanceProfileApplied: true,
		},
		{
			name: "When performance profile is degraded, it should set conditions to reflect degradation",
			PerformanceProfileStatusCM: &corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{
					Kind:       "ConfigMap",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "perfprofile-" + nodePoolName + "-status",
					Namespace: controlPlaneNamespace,
					Labels: map[string]string{
						"hypershift.openshift.io/nto-generated-performance-profile-status": "true",
						"hypershift.openshift.io/nodePool":                                 nodePoolName,
						"hypershift.openshift.io/performanceProfileName":                   nodePoolName,
					},
					Annotations: map[string]string{
						"hypershift.openshift.io/nodePool": nodePoolName,
					},
				},
				Data: map[string]string{
					"status": makePerformanceProfileStatusAsString(
						withCondition(crconditionsv1.Condition{
							Type:    crconditionsv1.ConditionDegraded,
							Status:  corev1.ConditionTrue,
							Message: "Cannot list Tuned Profiles to match with profile perfprofile-hostedcluster01",
							Reason:  "GettingTunedStatusFailed",
						})),
				},
			},
			wantConditions: map[string]hyperv1.NodePoolCondition{
				hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType,
					Status:  corev1.ConditionFalse,
					Message: "",
					Reason:  "",
				},
				hyperv1.NodePoolPerformanceProfileTuningProgressingConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningProgressingConditionType,
					Status:  corev1.ConditionFalse,
					Message: "",
					Reason:  "",
				},
				hyperv1.NodePoolPerformanceProfileTuningUpgradeableConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningUpgradeableConditionType,
					Status:  corev1.ConditionFalse,
					Message: "",
					Reason:  "",
				},
				hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType: {
					Type:    hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType,
					Status:  corev1.ConditionTrue,
					Message: "Cannot list Tuned Profiles to match with profile perfprofile-hostedcluster01",
					Reason:  "GettingTunedStatusFailed",
				},
			},
			hasPerformanceProfileApplied: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			r := NodePoolReconciler{
				Client: fake.NewClientBuilder().Build(),
			}
			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: nodePoolName, Namespace: userClustersNamespace},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: nodePoolName,
				},
				Status: hyperv1.NodePoolStatus{
					Conditions: append([]hyperv1.NodePoolCondition(nil), tc.initialConditions...),
				},
			}
			performanceProfileConditions := []string{
				hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType,
				hyperv1.NodePoolPerformanceProfileTuningProgressingConditionType,
				hyperv1.NodePoolPerformanceProfileTuningUpgradeableConditionType,
				hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType,
			}

			ctx := t.Context()

			// In case performance profile is applied, a config map holding the performance profile status is generated
			// by NTO should exist on the hosted control plane namespace.
			if tc.hasPerformanceProfileApplied {
				err := r.Create(ctx, tc.PerformanceProfileStatusCM)
				g.Expect(err).ToNot(HaveOccurred())
			}
			err := r.SetPerformanceProfileConditions(ctx, logr.Discard(), nodePool, controlPlaneNamespace, false)
			g.Expect(err).ToNot(HaveOccurred())

			// In case there is no performance profile applied, no configmap with status is expected.
			// Therefore, we expect existing performance profile conditions to remain unchanged.
			if !tc.hasPerformanceProfileApplied {
				g.Expect(nodePool.Status.Conditions).To(Equal(tc.initialConditions))
				return
			}

			for _, NodePoolCondition := range performanceProfileConditions {
				gotCondition := FindStatusCondition(nodePool.Status.Conditions, NodePoolCondition)
				wantCondition := tc.wantConditions[NodePoolCondition]
				g.Expect(gotCondition).ToNot(BeNil(), "expected condition %s to be found under the NodePool status", NodePoolCondition)
				g.Expect(gotCondition.Status).To(Equal(wantCondition.Status), "got condition %s status equals to %s, want %s", gotCondition.Type, gotCondition.Status, wantCondition.Status)
				g.Expect(gotCondition.Message).To(Equal(wantCondition.Message), "got condition %s message equals to %s, want %s", gotCondition.Type, gotCondition.Message, wantCondition.Message)
				g.Expect(gotCondition.Reason).To(Equal(wantCondition.Reason), "got condition %s reason equals to %s, want %s", gotCondition.Type, gotCondition.Reason, wantCondition.Reason)
			}
		})
	}

	fixedTransitionTime := metav1.NewTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
	newStatusConfigMap := func(name, status string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: controlPlaneNamespace,
				Labels: map[string]string{
					npconstants.NodeTuningGeneratedPerformanceProfileStatusLabel: "true",
					hyperv1.NodePoolLabel: nodePoolName,
				},
			},
			Data: map[string]string{"status": status},
		}
	}
	newNodePool := func(generation int64, conditions ...hyperv1.NodePoolCondition) *hyperv1.NodePool {
		return &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:       nodePoolName,
				Namespace:  userClustersNamespace,
				Generation: generation,
			},
			Spec: hyperv1.NodePoolSpec{ClusterName: nodePoolName},
			Status: hyperv1.NodePoolStatus{
				Conditions: append([]hyperv1.NodePoolCondition(nil), conditions...),
			},
		}
	}
	newReconciler := func(configMaps ...*corev1.ConfigMap) NodePoolReconciler {
		objects := make([]client.Object, 0, len(configMaps))
		for _, configMap := range configMaps {
			objects = append(objects, configMap)
		}
		return NodePoolReconciler{Client: fake.NewClientBuilder().WithObjects(objects...).Build()}
	}

	availableType := hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType
	progressingType := hyperv1.NodePoolPerformanceProfileTuningProgressingConditionType
	upgradeableType := hyperv1.NodePoolPerformanceProfileTuningUpgradeableConditionType
	degradedType := hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType
	healthyStatus := makePerformanceProfileStatusAsString(
		withCondition(crconditionsv1.Condition{
			Type:    crconditionsv1.ConditionAvailable,
			Status:  corev1.ConditionTrue,
			Reason:  "AsExpected",
			Message: "Performance profile is available",
		}),
		withCondition(crconditionsv1.Condition{
			Type:    crconditionsv1.ConditionProgressing,
			Status:  corev1.ConditionFalse,
			Reason:  "AsExpected",
			Message: "Performance profile is not progressing",
		}),
		withCondition(crconditionsv1.Condition{
			Type:    crconditionsv1.ConditionUpgradeable,
			Status:  corev1.ConditionTrue,
			Reason:  "AsExpected",
			Message: "Performance profile is upgradeable",
		}),
		withCondition(crconditionsv1.Condition{
			Type:    crconditionsv1.ConditionDegraded,
			Status:  corev1.ConditionFalse,
			Reason:  "AsExpected",
			Message: "Performance profile is not degraded",
		}),
	)

	t.Run("When healthy status follows stale unhealthy status at the same generation, it should refresh all four conditions", func(t *testing.T) {
		g := NewWithT(t)
		staleMessage := "runtimeclasses.node.k8s.io performance-test-profile already exists"
		nodePool := newNodePool(2,
			hyperv1.NodePoolCondition{Type: availableType, Status: corev1.ConditionFalse, Reason: "ComponentCreationFailed", Message: staleMessage, ObservedGeneration: 2, LastTransitionTime: fixedTransitionTime},
			hyperv1.NodePoolCondition{Type: progressingType, Status: corev1.ConditionFalse, Reason: "ComponentCreationFailed", Message: staleMessage, ObservedGeneration: 2, LastTransitionTime: fixedTransitionTime},
			hyperv1.NodePoolCondition{Type: upgradeableType, Status: corev1.ConditionFalse, Reason: "ComponentCreationFailed", Message: staleMessage, ObservedGeneration: 2, LastTransitionTime: fixedTransitionTime},
			hyperv1.NodePoolCondition{Type: degradedType, Status: corev1.ConditionTrue, Reason: "ComponentCreationFailed", Message: staleMessage, ObservedGeneration: 2, LastTransitionTime: fixedTransitionTime},
		)
		r := newReconciler(newStatusConfigMap("performance-test-profile-status", healthyStatus))

		g.Expect(r.SetPerformanceProfileConditions(t.Context(), logr.Discard(), nodePool, controlPlaneNamespace, false)).To(Succeed())

		expected := map[string]hyperv1.NodePoolCondition{
			availableType:   {Status: corev1.ConditionTrue, Reason: "AsExpected", Message: "Performance profile is available", ObservedGeneration: 2},
			progressingType: {Status: corev1.ConditionFalse, Reason: "AsExpected", Message: "Performance profile is not progressing", ObservedGeneration: 2},
			upgradeableType: {Status: corev1.ConditionTrue, Reason: "AsExpected", Message: "Performance profile is upgradeable", ObservedGeneration: 2},
			degradedType:    {Status: corev1.ConditionFalse, Reason: "AsExpected", Message: "Performance profile is not degraded", ObservedGeneration: 2},
		}
		for conditionType, want := range expected {
			got := FindStatusCondition(nodePool.Status.Conditions, conditionType)
			g.Expect(got).NotTo(BeNil())
			g.Expect(got.Status).To(Equal(want.Status), "condition %s status", conditionType)
			g.Expect(got.Reason).To(Equal(want.Reason), "condition %s reason", conditionType)
			g.Expect(got.Message).To(Equal(want.Message), "condition %s message", conditionType)
			g.Expect(got.ObservedGeneration).To(Equal(want.ObservedGeneration), "condition %s observed generation", conditionType)
		}
		for _, conditionType := range []string{availableType, upgradeableType, degradedType} {
			got := FindStatusCondition(nodePool.Status.Conditions, conditionType)
			g.Expect(got.LastTransitionTime.IsZero()).To(BeFalse(), "condition %s transition time should be set", conditionType)
			g.Expect(got.LastTransitionTime).NotTo(Equal(fixedTransitionTime), "condition %s transition time should advance", conditionType)
		}
		g.Expect(FindStatusCondition(nodePool.Status.Conditions, progressingType).LastTransitionTime).To(Equal(fixedTransitionTime))
	})

	t.Run("When reason and message change without status changing, it should preserve LastTransitionTime", func(t *testing.T) {
		g := NewWithT(t)
		nodePool := newNodePool(2, hyperv1.NodePoolCondition{
			Type:               availableType,
			Status:             corev1.ConditionTrue,
			Reason:             "PreviousReason",
			Message:            "Previous message",
			ObservedGeneration: 2,
			LastTransitionTime: fixedTransitionTime,
		})
		r := newReconciler(newStatusConfigMap("performance-test-profile-status", healthyStatus))

		g.Expect(r.SetPerformanceProfileConditions(t.Context(), logr.Discard(), nodePool, controlPlaneNamespace, false)).To(Succeed())

		got := FindStatusCondition(nodePool.Status.Conditions, availableType)
		g.Expect(got).NotTo(BeNil())
		g.Expect(got.Reason).To(Equal("AsExpected"))
		g.Expect(got.Message).To(Equal("Performance profile is available"))
		g.Expect(got.LastTransitionTime).To(Equal(fixedTransitionTime))
	})

	t.Run("When identical status is applied repeatedly, it should remain idempotent", func(t *testing.T) {
		g := NewWithT(t)
		nodePool := newNodePool(2)
		r := newReconciler(newStatusConfigMap("performance-test-profile-status", healthyStatus))

		g.Expect(r.SetPerformanceProfileConditions(t.Context(), logr.Discard(), nodePool, controlPlaneNamespace, false)).To(Succeed())
		afterFirstCall := append([]hyperv1.NodePoolCondition(nil), nodePool.Status.Conditions...)
		g.Expect(r.SetPerformanceProfileConditions(t.Context(), logr.Discard(), nodePool, controlPlaneNamespace, false)).To(Succeed())

		g.Expect(nodePool.Status.Conditions).To(Equal(afterFirstCall))
		g.Expect(nodePool.Status.Conditions).To(HaveLen(4))
	})

	t.Run("When NodePool generation advances, it should update observed generation and current fields", func(t *testing.T) {
		g := NewWithT(t)
		nodePool := newNodePool(2, hyperv1.NodePoolCondition{
			Type:               availableType,
			Status:             corev1.ConditionTrue,
			Reason:             "PreviousReason",
			Message:            "Previous message",
			ObservedGeneration: 1,
			LastTransitionTime: fixedTransitionTime,
		})
		r := newReconciler(newStatusConfigMap("performance-test-profile-status", healthyStatus))

		g.Expect(r.SetPerformanceProfileConditions(t.Context(), logr.Discard(), nodePool, controlPlaneNamespace, false)).To(Succeed())

		got := FindStatusCondition(nodePool.Status.Conditions, availableType)
		g.Expect(got).NotTo(BeNil())
		g.Expect(got.ObservedGeneration).To(Equal(int64(2)))
		g.Expect(got.Reason).To(Equal("AsExpected"))
		g.Expect(got.Message).To(Equal("Performance profile is available"))
		g.Expect(got.LastTransitionTime).To(Equal(fixedTransitionTime))
	})

	errorCases := []struct {
		name       string
		configMaps []*corev1.ConfigMap
		wantError  string
	}{
		{
			name:       "When status data is absent, it should return the existing error without partial mutation",
			configMaps: []*corev1.ConfigMap{newStatusConfigMap("performance-test-profile-status", healthyStatus)},
			wantError:  "status not found",
		},
		{
			name:       "When status data is malformed, it should return the existing error without partial mutation",
			configMaps: []*corev1.ConfigMap{newStatusConfigMap("performance-test-profile-status", "conditions: [")},
			wantError:  "failed to decode",
		},
		{
			name: "When multiple matching status ConfigMaps exist, it should return the existing ambiguity error without mutation",
			configMaps: []*corev1.ConfigMap{
				newStatusConfigMap("performance-test-profile-status-1", healthyStatus),
				newStatusConfigMap("performance-test-profile-status-2", healthyStatus),
			},
			wantError: "more than one PerformanceProfile ConfigMap",
		},
	}
	delete(errorCases[0].configMaps[0].Data, "status")
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			initialConditions := []hyperv1.NodePoolCondition{{
				Type:               availableType,
				Status:             corev1.ConditionFalse,
				Reason:             "ExistingReason",
				Message:            "Existing message",
				ObservedGeneration: 2,
				LastTransitionTime: fixedTransitionTime,
			}}
			nodePool := newNodePool(2, initialConditions...)
			r := newReconciler(tc.configMaps...)

			err := r.SetPerformanceProfileConditions(t.Context(), logr.Discard(), nodePool, controlPlaneNamespace, false)

			g.Expect(err).To(MatchError(ContainSubstring(tc.wantError)))
			g.Expect(nodePool.Status.Conditions).To(Equal(initialConditions))
		})
	}
}

func makePerformanceProfileStatusAsString(opts ...func(*performanceprofilev2.PerformanceProfileStatus)) string {
	status := &performanceprofilev2.PerformanceProfileStatus{
		Conditions: []crconditionsv1.Condition{
			{
				Type:   "Available",
				Status: "False",
			},
			{
				Type:   "Upgradeable",
				Status: "False",
			},
			{
				Type:   "Progressing",
				Status: "False",
			},
			{
				Type:   "Degraded",
				Status: "False",
			},
		},
		Tuned:        ptr.To("openshift-cluster-node-tuning-operator/openshift-node-performance-performance"),
		RuntimeClass: ptr.To("performance-performance"),
	}

	for _, f := range opts {
		f(status)
	}
	// A test code we fully control of,
	// hence no error should be return
	b, _ := yaml.Marshal(status)
	return string(b)
}

func TestGetMirrorConfigForManifest(t *testing.T) {
	machineConfig := `
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: worker
  name: valid-machineconfig
spec:
  config:
    ignition:
      version: 2.2.0
    storage:
      files:
        - contents:
            source: data:text/plain;base64,dGhyb3dhd2F5Cg==
          filesystem: root
          mode: 493
          path: /some/path
`

	containerRuntimeConfig := `
apiVersion: machineconfiguration.openshift.io/v1
kind: ContainerRuntimeConfig
metadata:
  name: valid-containerruntimeconfig
spec:
  containerRuntimeConfig:
    defaultRuntime: crun
`

	kubeletConfig := `
apiVersion: machineconfiguration.openshift.io/v1
kind: KubeletConfig
metadata:
  name: valid-kubeletconfig
spec:
  kubeletConfig:
    maxPods: 100
`

	imageDigestMirrorSet := `
apiVersion: config.openshift.io/v1
kind: ImageDigestMirrorSet
metadata:
  name: valid-idms
spec:
  imageDigestMirrors:
    - mirrorSourcePolicy: AllowContactingSource
      mirrors:
        - some.registry.io/registry-redhat-io
      source: registry.redhat.io
`

	testCases := []struct {
		name  string
		input []byte
	}{
		{
			name:  "When a valid MachineConfig is provided, it should return mirror config",
			input: []byte(machineConfig),
		},
		{
			name:  "When a valid ContainerRuntimeConfig is provided, it should return mirror config",
			input: []byte(containerRuntimeConfig),
		},
		{
			name:  "When a valid KubeletConfig is provided, it should return mirror config",
			input: []byte(kubeletConfig),
		},
		{
			name:  "When a valid ImageDigestMirrorSet is provided, it should return mirror config",
			input: []byte(imageDigestMirrorSet),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			_, err := getMirrorConfigForManifest(tc.input)
			g.Expect(err).To(BeNil())
		})
	}
}

func TestAppliedPerformanceProfileGeneration(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name       string
		conditions []hyperv1.NodePoolCondition
		want       int64
	}{
		{
			name: "When the NodePool has no conditions, it should return 0",
			want: 0,
		},
		{
			name: "When the NodePool has no PerformanceProfile conditions, it should ignore other conditions and return 0",
			conditions: []hyperv1.NodePoolCondition{
				{Type: hyperv1.NodePoolValidTuningConfigConditionType, Status: corev1.ConditionTrue, ObservedGeneration: 5},
			},
			want: 0,
		},
		{
			name: "When PerformanceProfile conditions record different generations, it should return the highest of them",
			conditions: []hyperv1.NodePoolCondition{
				{Type: hyperv1.NodePoolPerformanceProfileTuningAvailableConditionType, Status: corev1.ConditionTrue, ObservedGeneration: 2},
				{Type: hyperv1.NodePoolPerformanceProfileTuningDegradedConditionType, Status: corev1.ConditionFalse, ObservedGeneration: 3},
				{Type: hyperv1.NodePoolValidTuningConfigConditionType, Status: corev1.ConditionTrue, ObservedGeneration: 7},
			},
			want: 3,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			nodePool := &hyperv1.NodePool{Status: hyperv1.NodePoolStatus{Conditions: tc.conditions}}
			NewWithT(t).Expect(appliedPerformanceProfileGeneration(nodePool)).To(Equal(tc.want))
		})
	}
}
