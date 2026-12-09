package observer

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/diagnostics"
	"github.com/openshift/hypershift/support/pdbdrain"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	clusterapiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterapi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testNamespace          = "clusters-demo"
	testControlPlaneName   = "demo"
	testProviderIdentifier = "aws:///us-east-1a/i-0251f7e95eaa02175"
	testWorkloadNamespace  = "customer-workload"
	testBudgetName         = "production-database-budget"
)

func TestObserver_Observe(t *testing.T) {
	type observation struct {
		prepare            func(*hyperv1.UpgradeReadiness, *corev1.Node, *policyv1.PodDisruptionBudget)
		guestList          interceptor.Funcs
		managementObjects  []crclient.Object
		omitReport         bool
		expectedGuestCalls int
		expectedCoverage   hyperv1.UpgradeReadinessCoverage
		expectedCount      int
	}
	tests := []struct {
		name string
		observation
	}{
		{
			name:        "When no report exists, it should skip all guest reads",
			observation: observation{omitReport: true},
		},
		{
			name: "When observation is disabled, it should skip all guest reads",
			observation: observation{
				prepare: func(report *hyperv1.UpgradeReadiness, _ *corev1.Node, _ *policyv1.PodDisruptionBudget) {
					report.Spec.ObservationPolicy = hyperv1.UpgradeReadinessObservationPolicyDisabled
				},
			},
		},
		{
			name: "When the owner refers to a different hosted control plane, it should skip all guest reads",
			observation: observation{
				prepare: func(report *hyperv1.UpgradeReadiness, _ *corev1.Node, _ *policyv1.PodDisruptionBudget) {
					report.OwnerReferences[0].UID = "different-hosted-control-plane"
				},
			},
		},
		{
			name: "When a worker has a structural blocker, it should publish the budget and a name-free feedback snapshot",
			observation: observation{
				expectedGuestCalls: 3,
				expectedCoverage:   hyperv1.UpgradeReadinessCoverageComplete,
				expectedCount:      1,
			},
		},
		{
			name: "When a workload can be evicted, it should replace an earlier warning with complete empty feedback",
			observation: observation{
				prepare: func(report *hyperv1.UpgradeReadiness, _ *corev1.Node, budget *policyv1.PodDisruptionBudget) {
					report.Status.FeedbackSnapshot = "earlier accepted report"
					budget.Status.DisruptionsAllowed = 1
				},
				expectedGuestCalls: 1,
				expectedCoverage:   hyperv1.UpgradeReadinessCoverageComplete,
			},
		},
		{
			name: "When the blocking budget has not observed its generation, it should report partial coverage without listing pods",
			observation: observation{
				prepare: func(_ *hyperv1.UpgradeReadiness, _ *corev1.Node, budget *policyv1.PodDisruptionBudget) {
					budget.Generation++
				},
				expectedGuestCalls: 1,
				expectedCoverage:   hyperv1.UpgradeReadinessCoveragePartial,
			},
		},
		{
			name: "When a custom drain rule is present, it should mark coverage partial without assuming the pod will be evicted",
			observation: observation{
				managementObjects: []crclient.Object{&clusterapi.MachineDrainRule{
					ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "custom-drain"},
				}},
				expectedGuestCalls: 1,
				expectedCoverage:   hyperv1.UpgradeReadinessCoveragePartial,
			},
		},
		{
			name: "When the node does not match the machine, it should mark coverage partial without asserting a blocker",
			observation: observation{
				prepare: func(_ *hyperv1.UpgradeReadiness, node *corev1.Node, _ *policyv1.PodDisruptionBudget) {
					node.Spec.ProviderID = "aws:///us-east-1a/i-02f8950ce387928a4"
				},
				expectedGuestCalls: 3,
				expectedCoverage:   hyperv1.UpgradeReadinessCoveragePartial,
			},
		},
		{
			name: "When the bounded pod list is truncated, it should retain a confirmed blocker and mark coverage partial",
			observation: observation{
				guestList: interceptor.Funcs{List: func(ctx context.Context, client crclient.WithWatch, list crclient.ObjectList, options ...crclient.ListOption) error {
					if err := client.List(ctx, list, options...); err != nil {
						return err
					}
					if pods, ok := list.(*corev1.PodList); ok {
						pods.Continue = "more-pods"
					}
					return nil
				}},
				expectedGuestCalls: 3,
				expectedCoverage:   hyperv1.UpgradeReadinessCoveragePartial,
				expectedCount:      1,
			},
		},
		{
			name: "When the guest cannot be read, it should publish unavailable rather than complete coverage",
			observation: observation{
				guestList: interceptor.Funcs{List: func(context.Context, crclient.WithWatch, crclient.ObjectList, ...crclient.ListOption) error {
					return errors.New("guest currently unreachable")
				}},
				expectedGuestCalls: 1,
				expectedCoverage:   hyperv1.UpgradeReadinessCoverageUnavailable,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			scheme := testScheme(t)
			hostedControlPlane, report := testEnrollment()
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "compute-0"},
				Spec:       corev1.NodeSpec{ProviderID: testProviderIdentifier},
			}
			machine := testMachine(node.Name)
			budget := &policyv1.PodDisruptionBudget{
				ObjectMeta: metav1.ObjectMeta{Namespace: testWorkloadNamespace, Name: testBudgetName, Generation: 1},
				Spec: policyv1.PodDisruptionBudgetSpec{
					MaxUnavailable: ptr.To(intstr.FromInt32(0)),
					Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "database"}},
				},
				Status: policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, ExpectedPods: 1, CurrentHealthy: 1, DesiredHealthy: 1},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: testWorkloadNamespace, Name: "database-0", Labels: map[string]string{"app": "database"}},
				Spec:       corev1.PodSpec{NodeName: node.Name},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			if test.prepare != nil {
				test.prepare(report, node, budget)
			}
			managementBuilder := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(report).WithObjects(hostedControlPlane, machine).
				WithObjects(test.managementObjects...)
			if !test.omitReport {
				managementBuilder.WithObjects(report)
			}
			management := managementBuilder.Build()
			guestCalls := 0
			guest := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, budget, pod).
				WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, client crclient.WithWatch, list crclient.ObjectList, options ...crclient.ListOption) error {
					guestCalls++
					if test.guestList.List != nil {
						return test.guestList.List(ctx, client, list, options...)
					}
					return client.List(ctx, list, options...)
				}}).Build()
			observer := observer{
				managementReader: management, managementWriter: management.Status(),
				guestReader: guest, hostedControlPlane: crclient.ObjectKeyFromObject(hostedControlPlane),
				expectedControlPlaneUID: hostedControlPlane.UID,
				excludedNamespaces:      pdbdrain.PlatformNamespacePrefixes(""),
			}
			g.Expect(observer.observe(t.Context())).To(Succeed())
			g.Expect(guestCalls).To(Equal(test.expectedGuestCalls))
			if test.omitReport {
				return
			}
			current := &hyperv1.UpgradeReadiness{}
			g.Expect(management.Get(t.Context(), crclient.ObjectKeyFromObject(report), current)).To(Succeed())
			if test.expectedCoverage == "" {
				g.Expect(current.Status.FeedbackSnapshot).To(BeEmpty())
				return
			}
			g.Expect(current.Status.Checks).To(HaveLen(1))
			check := current.Status.Checks[0]
			g.Expect(check.Coverage).To(Equal(test.expectedCoverage))
			g.Expect(check.Findings).To(HaveLen(test.expectedCount))
			g.Expect(check.ExpiresAt.Sub(check.CheckedAt.Time)).To(Equal(observationLifetime))
			if test.expectedCount == 1 {
				g.Expect(check.Findings[0]).To(Equal(hyperv1.UpgradeReadinessFinding{Namespace: testWorkloadNamespace, Name: testBudgetName}))
			}
			g.Expect(current.Status.FeedbackSnapshot).NotTo(ContainSubstring(testWorkloadNamespace))
			g.Expect(current.Status.FeedbackSnapshot).NotTo(ContainSubstring(testBudgetName))
			var snapshot feedbackSnapshot
			g.Expect(json.Unmarshal([]byte(current.Status.FeedbackSnapshot), &snapshot)).To(Succeed())
			g.Expect(snapshot).To(Equal(feedbackSnapshot{
				Version:               1,
				HostedControlPlaneUID: hostedControlPlane.UID,
				ReportUID:             report.UID,
				ObservedGeneration:    report.Generation,
				CheckName:             hyperv1.UpgradeReadinessStructuralPodDisruptionBudgetDrain,
				CheckedAt:             check.CheckedAt, ExpiresAt: check.ExpiresAt, Coverage: test.expectedCoverage,
				Scope: "Cluster", BlockingPodDisruptionBudgetCount: test.expectedCount,
			}))
		})
	}
}

func TestObserver_Publish(t *testing.T) {
	now := metav1.Now()
	tests := []struct {
		name             string
		change           func(*hyperv1.HostedControlPlane, *hyperv1.UpgradeReadiness)
		concurrentOptOut bool
		expectConflict   bool
	}{
		{
			name: "When the report has been disabled since the scan began, it should leave the previous status untouched",
			change: func(_ *hyperv1.HostedControlPlane, current *hyperv1.UpgradeReadiness) {
				current.Spec.ObservationPolicy = hyperv1.UpgradeReadinessObservationPolicyDisabled
			},
		},
		{
			name: "When the report has been recreated with the same generation, it should leave the previous status untouched",
			change: func(_ *hyperv1.HostedControlPlane, current *hyperv1.UpgradeReadiness) {
				current.UID = "replacement-report"
			},
		},
		{
			name: "When the report generation has changed, it should leave the previous status untouched",
			change: func(_ *hyperv1.HostedControlPlane, current *hyperv1.UpgradeReadiness) {
				current.Generation++
			},
		},
		{
			name: "When the hosted control plane has been replaced, it should leave the previous status untouched",
			change: func(current *hyperv1.HostedControlPlane, _ *hyperv1.UpgradeReadiness) {
				current.UID = "replacement-control-plane"
			},
		},
		{
			name: "When there is already a newer observation, it should leave the previous status untouched",
			change: func(_ *hyperv1.HostedControlPlane, current *hyperv1.UpgradeReadiness) {
				current.Status.ObservedGeneration = current.Generation
				current.Status.Checks = []hyperv1.UpgradeReadinessCheck{{
					Name:      hyperv1.UpgradeReadinessStructuralPodDisruptionBudgetDrain,
					CheckedAt: metav1.NewTime(now.Add(time.Minute)),
				}}
			},
		},
		{
			name:             "When the report is disabled between the final read and patch, it should fail the optimistic lock",
			concurrentOptOut: true,
			expectConflict:   true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			hostedControlPlane, report := testEnrollment()
			currentControlPlane, currentReport := hostedControlPlane.DeepCopy(), report.DeepCopy()
			currentReport.Status.FeedbackSnapshot = "existing snapshot"
			if test.change != nil {
				test.change(currentControlPlane, currentReport)
			}
			builder := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(currentReport).
				WithObjects(currentControlPlane, currentReport)
			if test.concurrentOptOut {
				builder.WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, client crclient.Client, name string, object crclient.Object, patch crclient.Patch, options ...crclient.SubResourcePatchOption) error {
					enrollment := &hyperv1.UpgradeReadiness{}
					if err := client.Get(ctx, crclient.ObjectKeyFromObject(object), enrollment); err != nil {
						return err
					}
					enrollment.Spec.ObservationPolicy = hyperv1.UpgradeReadinessObservationPolicyDisabled
					enrollment.Generation++
					if err := client.Update(ctx, enrollment); err != nil {
						return err
					}
					return client.SubResource(name).Patch(ctx, object, patch, options...)
				}})
			}
			management := builder.Build()
			observer := observer{
				managementReader: management, managementWriter: management.Status(),
				hostedControlPlane:      crclient.ObjectKeyFromObject(hostedControlPlane),
				expectedControlPlaneUID: hostedControlPlane.UID,
			}
			err := observer.publish(t.Context(), report, hostedControlPlane.UID, hyperv1.UpgradeReadinessCheck{
				Name: hyperv1.UpgradeReadinessStructuralPodDisruptionBudgetDrain, CheckedAt: now,
			})
			if test.expectConflict {
				g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			stored := &hyperv1.UpgradeReadiness{}
			g.Expect(management.Get(t.Context(), crclient.ObjectKeyFromObject(report), stored)).To(Succeed())
			g.Expect(stored.Status.FeedbackSnapshot).To(Equal("existing snapshot"))
		})
	}
}

func TestObserver_PublishRetainsFreshFindingOnIncompleteScan(t *testing.T) {
	g := NewWithT(t)
	now := metav1.Now()
	hostedControlPlane, report := testEnrollment()
	currentReport := report.DeepCopy()
	currentReport.Status = hyperv1.UpgradeReadinessStatus{
		HostedControlPlaneUID: hostedControlPlane.UID,
		ObservedGeneration:    currentReport.Generation,
		FeedbackSnapshot:      "fresh blocking snapshot",
		Checks: []hyperv1.UpgradeReadinessCheck{{
			Name:      hyperv1.UpgradeReadinessStructuralPodDisruptionBudgetDrain,
			CheckedAt: metav1.NewTime(now.Add(-time.Minute)),
			ExpiresAt: metav1.NewTime(now.Add(time.Minute)),
			Coverage:  hyperv1.UpgradeReadinessCoverageComplete,
			Findings:  []hyperv1.UpgradeReadinessFinding{{Namespace: "team", Name: "web"}},
		}},
	}
	management := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(currentReport).
		WithObjects(hostedControlPlane.DeepCopy(), currentReport).Build()
	o := observer{
		managementReader: management, managementWriter: management.Status(),
		hostedControlPlane:      crclient.ObjectKeyFromObject(hostedControlPlane),
		expectedControlPlaneUID: hostedControlPlane.UID,
	}

	// A later, incomplete scan that finds nothing must not clear the fresh warning.
	incomplete := hyperv1.UpgradeReadinessCheck{
		Name:      hyperv1.UpgradeReadinessStructuralPodDisruptionBudgetDrain,
		CheckedAt: now,
		ExpiresAt: metav1.NewTime(now.Add(5 * time.Minute)),
		Coverage:  hyperv1.UpgradeReadinessCoveragePartial,
	}
	g.Expect(o.publish(t.Context(), report, hostedControlPlane.UID, incomplete)).To(Succeed())

	stored := &hyperv1.UpgradeReadiness{}
	g.Expect(management.Get(t.Context(), crclient.ObjectKeyFromObject(report), stored)).To(Succeed())
	g.Expect(stored.Status.FeedbackSnapshot).To(Equal("fresh blocking snapshot"))
	g.Expect(stored.Status.Checks).To(HaveLen(1))
	g.Expect(stored.Status.Checks[0].Findings).To(HaveLen(1))
}

func TestObserver_Start(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "When the CustomResourceDefinition has not been installed, it should return normally at shutdown",
			err: apierrors.NewNotFound(schema.GroupResource{Group: hyperv1.GroupVersion.Group, Resource: "upgradereadinesses"}, hyperv1.UpgradeReadinessName)},
		{name: "When the discovery mapper cannot find the kind, it should return normally at shutdown",
			err: &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: hyperv1.GroupVersion.Group, Kind: "UpgradeReadiness"}}},
		{name: "When permission to read the report is denied, it should return normally at shutdown",
			err: apierrors.NewForbidden(schema.GroupResource{Group: hyperv1.GroupVersion.Group, Resource: "upgradereadinesses"}, hyperv1.UpgradeReadinessName, errors.New("read forbidden"))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			called := false
			management := fake.NewClientBuilder().WithScheme(testScheme(t)).
				WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, crclient.WithWatch, crclient.ObjectKey, crclient.Object, ...crclient.GetOption) error {
					called = true
					cancel()
					return test.err
				}}).Build()
			observer := observer{managementReader: management}
			g := NewWithT(t)
			g.Expect(observer.Start(ctx)).To(Succeed())
			g.Expect(called).To(BeTrue())
		})
	}
}

func TestObserver_HasCustomDrainRules(t *testing.T) {
	missingKind := &meta.NoKindMatchError{GroupKind: schema.GroupKind{
		Group: clusterapi.GroupVersion.Group,
		Kind:  "MachineDrainRule",
	}}
	forbidden := apierrors.NewForbidden(schema.GroupResource{
		Group:    clusterapi.GroupVersion.Group,
		Resource: "machinedrainrules",
	}, "", errors.New("list forbidden"))
	tests := []struct {
		name           string
		currentError   error
		legacyError    error
		legacyRule     bool
		wantRule       bool
		wantLegacyRead bool
		wantForbidden  bool
	}{
		{name: "When the current resource version is available with no rules, it should use that version"},
		{
			name:         "When only the legacy version is available, it should detect custom rules in that version",
			currentError: missingKind, legacyRule: true, wantRule: true, wantLegacyRead: true,
		},
		{
			name:         "When neither version is installed, it should allow checking for blockers",
			currentError: missingKind, legacyError: missingKind, wantLegacyRead: true,
		},
		{
			name:         "When the current version cannot be read, it should preserve the error instead of assuming there are no rules",
			currentError: forbidden, wantForbidden: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			legacyRead := false
			builder := fake.NewClientBuilder().WithScheme(testScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, client crclient.WithWatch, list crclient.ObjectList, options ...crclient.ListOption) error {
					listOptions := (&crclient.ListOptions{}).ApplyOptions(options)
					g.Expect(listOptions.Namespace).To(Equal(testNamespace))
					g.Expect(listOptions.Limit).To(BeEquivalentTo(1))
					switch list.(type) {
					case *clusterapi.MachineDrainRuleList:
						if test.currentError != nil {
							return test.currentError
						}
					case *clusterapiv1beta1.MachineDrainRuleList:
						legacyRead = true
						if test.legacyError != nil {
							return test.legacyError
						}
					}
					return client.List(ctx, list, options...)
				},
			})
			if test.legacyRule {
				builder.WithObjects(&clusterapiv1beta1.MachineDrainRule{
					ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "custom-drain"},
				})
			}
			observer := observer{
				managementReader:   builder.Build(),
				hostedControlPlane: crclient.ObjectKey{Namespace: testNamespace, Name: testControlPlaneName},
			}
			found, err := observer.hasCustomDrainRules(t.Context())
			if test.wantForbidden {
				g.Expect(apierrors.IsForbidden(err)).To(BeTrue())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(found).To(Equal(test.wantRule))
			g.Expect(legacyRead).To(Equal(test.wantLegacyRead))
		})
	}
}

func TestVerifiedWorkers(t *testing.T) {
	tests := []struct {
		name     string
		machines []clusterapi.Machine
		verified bool
	}{
		{
			name:     "When the provider identifier and node reference agree, it should verify the worker",
			machines: []clusterapi.Machine{*testMachine("compute-0")}, verified: true,
		},
		{
			name:     "When the machine points to a different node, it should leave this node unverified",
			machines: []clusterapi.Machine{*testMachine("compute-1")},
		},
		{
			name:     "When multiple machines share a node reference, it should leave this node unverified",
			machines: []clusterapi.Machine{*testMachine("compute-0"), *testMachine("compute-0")},
		},
		{
			name: "When the machine is excluded from draining, it should leave this node out of the worker set",
			machines: []clusterapi.Machine{{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{clusterapi.ExcludeNodeDrainingAnnotation: ""}},
				Spec:       clusterapi.MachineSpec{ProviderID: testProviderIdentifier},
				Status:     clusterapi.MachineStatus{NodeRef: clusterapi.MachineNodeReference{Name: "compute-0"}},
			}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			nodes := &corev1.NodeList{Items: []corev1.Node{{
				ObjectMeta: metav1.ObjectMeta{Name: "compute-0"},
				Spec:       corev1.NodeSpec{ProviderID: testProviderIdentifier},
			}}}
			_, found := verifiedWorkers(nodes, &clusterapi.MachineList{Items: test.machines})["compute-0"]
			NewWithT(t).Expect(found).To(Equal(test.verified))
		})
	}
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	g := NewWithT(t)
	g.Expect(hyperv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(policyv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(clusterapiv1beta1.AddToScheme(scheme)).To(Succeed())
	g.Expect(clusterapi.AddToScheme(scheme)).To(Succeed())
	return scheme
}

func testEnrollment() (*hyperv1.HostedControlPlane, *hyperv1.UpgradeReadiness) {
	hostedControlPlane := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace, Name: testControlPlaneName, UID: types.UID("hosted-control-plane"),
			Annotations: map[string]string{diagnostics.EnrollmentAnnotation: "true"},
		},
		Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
	}
	return hostedControlPlane, &hyperv1.UpgradeReadiness{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace, Name: hyperv1.UpgradeReadinessName, UID: types.UID("upgrade-readiness-report"), Generation: 1,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: hyperv1.GroupVersion.String(), Kind: "HostedControlPlane",
				Name: hostedControlPlane.Name, UID: hostedControlPlane.UID, Controller: ptr.To(true),
			}},
		},
		Spec: hyperv1.UpgradeReadinessSpec{ObservationPolicy: hyperv1.UpgradeReadinessObservationPolicyEnabled},
	}
}

func testMachine(nodeName string) *clusterapi.Machine {
	return &clusterapi.Machine{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "demo-workers-6c5cbc"},
		Spec:       clusterapi.MachineSpec{ProviderID: testProviderIdentifier},
		Status:     clusterapi.MachineStatus{NodeRef: clusterapi.MachineNodeReference{Name: nodeName}},
	}
}
