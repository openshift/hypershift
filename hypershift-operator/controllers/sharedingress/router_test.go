package sharedingress

import (
	"reflect"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"

	routev1 "github.com/openshift/api/route/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func TestReconcileRouterDeployment(t *testing.T) {
	type args struct {
		deployment *appsv1.Deployment
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "When a valid config map and deployment are provided, it should reconcile without error",
			args: args{
				deployment: &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-deployment",
						Namespace: "test-namespace",
					},
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ReconcileRouterDeployment(tt.args.deployment, "test-hypershift-operator-image")
			if (err != nil) != tt.wantErr {
				t.Errorf("ReconcileRouterDeployment() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if *tt.args.deployment.Spec.Replicas != 2 {
					t.Errorf("Expected replicas to be 2, got %d", *tt.args.deployment.Spec.Replicas)
				}

				expectedAffinity := &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
							{
								Weight: 100,
								Preference: corev1.NodeSelectorTerm{
									MatchExpressions: []corev1.NodeSelectorRequirement{
										{
											Key:      "aro-hcp.azure.com/role",
											Operator: corev1.NodeSelectorOpIn,
											Values:   []string{"infra"},
										},
									},
								},
							},
						},
					},
					PodAntiAffinity: &corev1.PodAntiAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
							{
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: hcpRouterLabels(),
								},
								TopologyKey: corev1.LabelTopologyZone,
							},
						},
					},
				}
				if !reflect.DeepEqual(tt.args.deployment.Spec.Template.Spec.Affinity, expectedAffinity) {
					t.Errorf("Expected affinity to be %v, got %v", expectedAffinity, tt.args.deployment.Spec.Template.Spec.Affinity)
				}

				expectedTolerations := []corev1.Toleration{
					{
						Key:      "infra",
						Value:    "true",
						Effect:   corev1.TaintEffectNoSchedule,
						Operator: corev1.TolerationOpEqual,
					},
				}
				if !reflect.DeepEqual(tt.args.deployment.Spec.Template.Spec.Tolerations, expectedTolerations) {
					t.Errorf("Expected tolerations to be %v, got %v", expectedTolerations, tt.args.deployment.Spec.Template.Spec.Tolerations)
				}
			}
		})
	}
}

func TestWorkerAPIEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		ingress  []corev1.LoadBalancerIngress
		expected hyperv1.APIEndpoint
	}{
		"When the first ingress has an IP and a hostname, it should use the IP": {
			ingress:  []corev1.LoadBalancerIngress{{IP: "10.0.0.1", Hostname: "router.example.com"}},
			expected: hyperv1.APIEndpoint{Host: "10.0.0.1", Port: KASSVCLBPort},
		},
		"When the first ingress has only a hostname, it should use the hostname": {
			ingress:  []corev1.LoadBalancerIngress{{Hostname: "router.example.com"}},
			expected: hyperv1.APIEndpoint{Host: "router.example.com", Port: KASSVCLBPort},
		},
		"When the router reports no ingress, it should return the zero value": {},
		"When the first ingress has no address, it should return the zero value": {
			ingress: []corev1.LoadBalancerIngress{{}, {IP: "10.0.0.2"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			router := RouterPublicService()
			router.Status.LoadBalancer.Ingress = tc.ingress
			g.Expect(WorkerAPIEndpoint(router)).To(Equal(tc.expected))
		})
	}
}

func TestReconcileRouterPodDisruptionBudget(t *testing.T) {
	t.Run("When reconciling a new PDB it should set unhealthyPodEvictionPolicy to AlwaysAllow", func(t *testing.T) {
		pdb := &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "router",
				Namespace: "test-namespace",
			},
		}
		ownerRef := config.OwnerRef{}

		ReconcileRouterPodDisruptionBudget(pdb, ownerRef)

		if !reflect.DeepEqual(pdb.Spec.MinAvailable, ptr.To(intstr.FromInt32(1))) {
			t.Errorf("Expected minAvailable to be 1, got %v", pdb.Spec.MinAvailable)
		}
		if pdb.Spec.UnhealthyPodEvictionPolicy == nil {
			t.Fatal("Expected unhealthyPodEvictionPolicy to be set, got nil")
		}
		if *pdb.Spec.UnhealthyPodEvictionPolicy != policyv1.AlwaysAllow {
			t.Errorf("Expected unhealthyPodEvictionPolicy to be AlwaysAllow, got %v", *pdb.Spec.UnhealthyPodEvictionPolicy)
		}
	})

	t.Run("When PDB already has unhealthyPodEvictionPolicy set to IfHealthyBudget it should overwrite to AlwaysAllow", func(t *testing.T) {
		pdb := &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "router",
				Namespace: "test-namespace",
			},
			Spec: policyv1.PodDisruptionBudgetSpec{
				UnhealthyPodEvictionPolicy: ptr.To(policyv1.IfHealthyBudget),
			},
		}
		ownerRef := config.OwnerRef{}

		ReconcileRouterPodDisruptionBudget(pdb, ownerRef)

		if pdb.Spec.UnhealthyPodEvictionPolicy == nil {
			t.Fatal("Expected unhealthyPodEvictionPolicy to be set, got nil")
		}
		if *pdb.Spec.UnhealthyPodEvictionPolicy != policyv1.AlwaysAllow {
			t.Errorf("Expected unhealthyPodEvictionPolicy to be AlwaysAllow, got %v", *pdb.Spec.UnhealthyPodEvictionPolicy)
		}
	})
}

func TestReconcileRouteStatus(t *testing.T) {
	tests := []struct {
		name              string
		route             *routev1.Route
		canonicalHostname string
		expectUpdate      bool
		expectedHostname  string
	}{
		{
			name: "When canonical hostname is set, it should update route ingress",
			route: &routev1.Route{
				Spec: routev1.RouteSpec{Host: "api.test.example.com"},
			},
			canonicalHostname: "lb.example.com",
			expectUpdate:      true,
			expectedHostname:  "lb.example.com",
		},
		{
			name: "When canonical hostname matches existing, it should not update",
			route: &routev1.Route{
				Spec: routev1.RouteSpec{Host: "api.test.example.com"},
				Status: routev1.RouteStatus{
					Ingress: []routev1.RouteIngress{
						{
							RouterCanonicalHostname: "lb.example.com",
							RouterName:              "router",
						},
					},
				},
			},
			canonicalHostname: "lb.example.com",
			expectUpdate:      false,
			expectedHostname:  "lb.example.com",
		},
		{
			name: "When canonical hostname changes, it should update route ingress",
			route: &routev1.Route{
				Spec: routev1.RouteSpec{Host: "api.test.example.com"},
				Status: routev1.RouteStatus{
					Ingress: []routev1.RouteIngress{
						{
							RouterCanonicalHostname: "old-lb.example.com",
							RouterName:              "router",
						},
					},
				},
			},
			canonicalHostname: "new-lb.example.com",
			expectUpdate:      true,
			expectedHostname:  "new-lb.example.com",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			original := tc.route.DeepCopy()
			ReconcileRouteStatus(tc.route, tc.canonicalHostname)
			if tc.expectUpdate {
				g.Expect(tc.route.Status.Ingress).To(HaveLen(1))
				g.Expect(tc.route.Status.Ingress[0].RouterCanonicalHostname).To(Equal(tc.expectedHostname))
				g.Expect(tc.route.Status.Ingress[0].RouterName).To(Equal("router"))
			} else {
				g.Expect(tc.route.Status).To(Equal(original.Status))
			}
		})
	}
}
