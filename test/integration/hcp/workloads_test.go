//go:build hcpsim

package hcp

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	migrator "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kube_storage_version_migrator"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/imageprovider"
	fakerelease "github.com/openshift/hypershift/support/releaseinfo/fake"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/test/integration/internal/hcpsim"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:ControlPlaneWorkloads] CPO workload rendering", Label("cpo-workloads"), func() {
	It("reconciles the storage migrator Deployment for an encrypted control plane", func(ctx SpecContext) {
		hc := hostedClusterFixture()
		hc.Spec.SecretEncryption = &hyperv1.SecretEncryptionSpec{
			Type: hyperv1.AESCBC, AESCBC: &hyperv1.AESCBCSpec{ActiveKey: corev1.LocalObjectReference{Name: "fixture-key"}},
		}
		const (
			image   = "release.example.invalid/components/storage-migrator:fixture"
			version = "4.22.0"
		)
		release, err := (&fakerelease.FakeReleaseProvider{
			Version: version, Components: map[string]string{migrator.ComponentName: image},
		}).Lookup(ctx, hc.Spec.Release.Image, nil)
		Expect(err).NotTo(HaveOccurred())
		scenario := hostedControlPlane(hc)
		scenario.CPOWorkloads = []component.ControlPlaneComponent{migrator.NewComponent()}
		scenario.ReleaseImages = imageprovider.New(release)
		env, demo := startScenario(ctx, scenario)
		workloadKey := client.ObjectKey{Namespace: env.ControlPlaneNamespace, Name: migrator.ComponentName}

		By("observing that the component reconciled without deploying before KAS was available")
		Eventually(func(g Gomega, ctx context.Context) {
			status := &hyperv1.ControlPlaneComponent{}
			g.Expect(env.Management.Get(ctx, workloadKey, status)).To(Succeed())
			condition := meta.FindStatusCondition(status.Status.Conditions, string(hyperv1.ControlPlaneComponentRolloutComplete))
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Reason).To(Equal(hyperv1.WaitingForDependenciesReason))
			g.Expect(condition.Message).To(ContainSubstring("kube-apiserver"))
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		Expect(apierrors.IsNotFound(env.Management.Get(ctx, workloadKey, &appsv1.Deployment{}))).To(BeTrue())

		By("supplying readiness from the KAS dependency, not from the migrator under test")
		kas := &hyperv1.ControlPlaneComponent{ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver", Namespace: env.ControlPlaneNamespace}}
		Expect(env.Management.Create(ctx, kas)).To(Succeed())
		kas.Status.Version = version
		kas.Status.Conditions = []metav1.Condition{
			{Type: string(hyperv1.ControlPlaneComponentAvailable), Status: metav1.ConditionTrue, Reason: "Fixture", LastTransitionTime: metav1.Now()},
			{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: metav1.ConditionTrue, Reason: "Fixture", LastTransitionTime: metav1.Now()},
		}
		Expect(env.Management.Status().Update(ctx, kas)).To(Succeed())

		Eventually(func(g Gomega, ctx context.Context) {
			deployment := &appsv1.Deployment{}
			g.Expect(env.Management.Get(ctx, workloadKey, deployment)).To(Succeed())
			g.Expect(deployment.Labels).To(HaveKeyWithValue(component.ManagedByLabel, "control-plane-operator"))
			g.Expect(deployment.Annotations[upsert.DesiredStateHashAnnotation]).To(MatchRegexp(`^[a-f0-9]{64}$`))
			g.Expect(deployment.Spec.Template.Spec.Containers).To(ContainElement(And(
				HaveField("Name", "migrator"),
				HaveField("Image", image),
				HaveField("ImagePullPolicy", corev1.PullIfNotPresent),
				HaveField("TerminationMessagePolicy", corev1.TerminationMessageFallbackToLogsOnError),
				HaveField("Resources.Requests", HaveKey(corev1.ResourceCPU)),
				HaveField("Resources.Requests", HaveKey(corev1.ResourceMemory)),
			)))
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		demo.checkpoint(ctx, "CPO workload: storage migrator rendered", "The real CPO component framework reconciled the Deployment. This API-only scenario does not create workload Pods.",
			managementView("-n", env.ControlPlaneNamespace, "get", "deployment", migrator.ComponentName, "-o", "yaml"))
	})
})
