package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster"
	"github.com/openshift/hypershift/hypershift-operator/diagnostics"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/pullsecret"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	resourceName           = "cluster-diagnostics-observer"
	imagePullSecretName    = "cluster-diagnostics-observer-pull-secret"
	guestKubeconfigName    = "cluster-diagnostics-kubeconfig"
	guestKubeconfigKey     = "kubeconfig"
	guestKubeconfigDir     = "/etc/diagnostics/kubeconfig"
	guestKubeconfigHash    = "hypershift.openshift.io/diagnostics-kubeconfig-hash"
	managedReportLabel     = "hypershift.openshift.io/diagnostics-managed-report"
	credentialPendingRetry = 30 * time.Second
	maxMaintenanceInterval = 10 * time.Minute
)

// SetupWithManager uses the management operator's release for the per-cluster
// observer. An empty image registers the reconciler in cleanup-only mode. The
// supplied client reads directly from the management API.
func SetupWithManager(mgr ctrl.Manager, mc client.Client, image string, imagePullSecretSource client.ObjectKey, setDefaultSecurityContext bool) error {
	r := &reconciler{
		mc: mc, scheme: mgr.GetScheme(), image: image, imagePullSecretSource: imagePullSecretSource,
		setDefaultSecurityContext: setDefaultSecurityContext,
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("cluster-diagnostics").
		For(&hyperv1.HostedControlPlane{}, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				before, after := e.ObjectOld.(*hyperv1.HostedControlPlane), e.ObjectNew.(*hyperv1.HostedControlPlane)
				return enrolled(before) != enrolled(after)
			},
		})).
		Owns(&appsv1.Deployment{}, builder.WithPredicates(
			predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == resourceName }),
			predicate.GenerationChangedPredicate{},
		)).
		Complete(r)
}

type reconciler struct {
	mc                        client.Client
	scheme                    *runtime.Scheme
	image                     string
	imagePullSecretSource     client.ObjectKey
	setDefaultSecurityContext bool
}

func enrolled(hcp *hyperv1.HostedControlPlane) bool {
	return hcp.Spec.Platform.Type == hyperv1.AWSPlatform && hcp.Annotations[diagnostics.EnrollmentAnnotation] == "true"
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	hcp := &hyperv1.HostedControlPlane{}
	if err := r.mc.Get(ctx, req.NamespacedName, hcp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !hcp.DeletionTimestamp.IsZero() {
		// Management-side objects (the observer Deployment, report, credential
		// Secret, and RBAC) are namespaced and owner-referenced, so namespace and
		// HostedControlPlane teardown remove them without the hosted Kubernetes
		// API. The guest-side credential ServiceAccount and ClusterRole/Binding
		// are not owner-referenced (they live in the guest) and are removed with
		// the guest on deprovision; guestCredentialResourceName is UID-scoped so a
		// restored guest never inherits a stale binding. Un-enrollment, by
		// contrast, still cleans the guest RBAC via removeObserver. Keep teardown
		// independent of the availability of the hosted Kubernetes API.
		return ctrl.Result{}, nil
	}
	if r.image == "" || !enrolled(hcp) {
		err := r.removeObserver(ctx, hcp)
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: credentialPendingRetry}, nil
		}
		return ctrl.Result{}, err
	}
	if err := r.enableReport(ctx, hcp); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileAccess(ctx, hcp); err != nil {
		return ctrl.Result{}, err
	}
	hash, refresh, err := reconcileGuestCredentials(ctx, r.mc, hcp)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{RequeueAfter: credentialPendingRetry}, nil
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile diagnostics guest credentials: %w", err)
	}
	if err := r.reconcileDeployment(ctx, hcp, hash); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: min(refresh, maxMaintenanceInterval)}, nil
}

func (r *reconciler) createOrUpdate(ctx context.Context, hcp *hyperv1.HostedControlPlane, obj client.Object, mutate func() error) error {
	_, err := controllerutil.CreateOrUpdate(ctx, r.mc, obj, func() error {
		if obj.GetResourceVersion() != "" && !metav1.IsControlledBy(obj, hcp) {
			return fmt.Errorf("%T %s is not owned by the current hosted control plane", obj, client.ObjectKeyFromObject(obj))
		}
		if err := controllerutil.SetControllerReference(hcp, obj, r.scheme, controllerutil.WithBlockOwnerDeletion(false)); err != nil {
			return err
		}
		return mutate()
	})
	return err
}

func reportFor(hcp *hyperv1.HostedControlPlane) *hyperv1.DataPlaneDiagnosticsReport {
	return &hyperv1.DataPlaneDiagnosticsReport{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: hyperv1.DataPlaneDiagnosticsReportName}}
}

func (r *reconciler) enableReport(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	report := reportFor(hcp)
	return r.createOrUpdate(ctx, hcp, report, func() error {
		if report.ResourceVersion != "" && report.Labels[managedReportLabel] != "true" {
			return fmt.Errorf("retire the proof of concept report before enrolling this hosted control plane")
		}
		if report.Labels == nil {
			report.Labels = map[string]string{}
		}
		report.Labels[managedReportLabel] = "true"
		report.Spec.ObservationPolicy = hyperv1.DataPlaneDiagnosticsReportObservationPolicyEnabled
		return nil
	})
}

func objectMeta(hcp *hyperv1.HostedControlPlane) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: hcp.Namespace, Name: resourceName}
}

func (r *reconciler) reconcileAccess(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	sa := &corev1.ServiceAccount{ObjectMeta: objectMeta(hcp)}
	if err := r.createOrUpdate(ctx, hcp, sa, func() error { return nil }); err != nil {
		return err
	}
	role := &rbacv1.Role{ObjectMeta: objectMeta(hcp)}
	if err := r.createOrUpdate(ctx, hcp, role, func() error {
		role.Rules = []rbacv1.PolicyRule{
			{APIGroups: []string{hyperv1.GroupVersion.Group}, Resources: []string{"hostedcontrolplanes"}, ResourceNames: []string{hcp.Name}, Verbs: []string{"get"}},
			{APIGroups: []string{hyperv1.GroupVersion.Group}, Resources: []string{"dataplanediagnosticsreports"}, ResourceNames: []string{hyperv1.DataPlaneDiagnosticsReportName}, Verbs: []string{"get"}},
			{APIGroups: []string{hyperv1.GroupVersion.Group}, Resources: []string{"dataplanediagnosticsreports/status"}, ResourceNames: []string{hyperv1.DataPlaneDiagnosticsReportName}, Verbs: []string{"patch"}},
			{APIGroups: []string{"cluster.x-k8s.io"}, Resources: []string{"machines", "machinedrainrules"}, Verbs: []string{"list"}},
		}
		return nil
	}); err != nil {
		return err
	}
	binding := &rbacv1.RoleBinding{ObjectMeta: objectMeta(hcp)}
	return r.createOrUpdate(ctx, hcp, binding, func() error {
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}
		binding.Subjects = []rbacv1.Subject{{Kind: "ServiceAccount", Name: sa.Name, Namespace: sa.Namespace}}
		return nil
	})
}

func (r *reconciler) reconcileDeployment(ctx context.Context, hcp *hyperv1.HostedControlPlane, hash string) error {
	podSecurity := &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if r.setDefaultSecurityContext {
		namespace := &corev1.Namespace{}
		if err := r.mc.Get(ctx, client.ObjectKey{Name: hcp.Namespace}, namespace); err != nil {
			return err
		}
		uid, err := strconv.ParseInt(namespace.Annotations[hostedcluster.DefaultSecurityContextUIDAnnnotation], 10, 64)
		if err != nil || uid < 1 {
			return fmt.Errorf("hosted control plane namespace %s has no valid security context UID", hcp.Namespace)
		}
		podSecurity.RunAsUser = &uid
	}

	pullSecret, err := r.reconcileImagePullSecret(ctx, hcp)
	if err != nil {
		return fmt.Errorf("reconcile diagnostics observer image pull Secret: %w", err)
	}
	deployment := &appsv1.Deployment{ObjectMeta: objectMeta(hcp)}
	return r.createOrUpdate(ctx, hcp, deployment, func() error {
		// One replica with Recreate is sufficient for this advisory, best-effort
		// observer: a single writer per hosted control plane avoids competing
		// status updates, and a missed interval only delays a non-critical report.
		// The process has no serving endpoint, so it relies on crash restarts
		// rather than liveness/readiness probes. Revisit before fleet rollout.
		deployment.Spec.Replicas = ptr.To[int32](1)
		deployment.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
		deployment.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": resourceName}}
		deployment.Spec.Template.ObjectMeta.Labels = map[string]string{
			"app":                               resourceName,
			config.NeedManagementKASAccessLabel: "true",
		}
		deployment.Spec.Template.ObjectMeta.Annotations = map[string]string{guestKubeconfigHash: hash}
		pod := &deployment.Spec.Template.Spec
		pod.ServiceAccountName = resourceName
		pod.AutomountServiceAccountToken = ptr.To(true)
		pod.SecurityContext = podSecurity
		pod.ImagePullSecrets = nil
		if pullSecret != "" {
			pod.ImagePullSecrets = []corev1.LocalObjectReference{{Name: pullSecret}}
		}
		pod.Containers = []corev1.Container{{
			Name:                     resourceName,
			Image:                    r.image,
			ImagePullPolicy:          corev1.PullIfNotPresent,
			Command:                  []string{"/usr/bin/hypershift-operator"},
			TerminationMessagePath:   corev1.TerminationMessagePathDefault,
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			Args: []string{
				"cluster-diagnostics-observer",
				"--namespace=" + hcp.Namespace,
				"--hosted-control-plane=" + hcp.Name,
				"--hosted-control-plane-uid=" + string(hcp.UID),
				"--target-kubeconfig=" + guestKubeconfigDir + "/" + guestKubeconfigKey,
			},
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("32Mi"),
			}},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: ptr.To(false),
				ReadOnlyRootFilesystem:   ptr.To(true),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
			VolumeMounts: []corev1.VolumeMount{{Name: "guest-kubeconfig", MountPath: guestKubeconfigDir, ReadOnly: true}},
		}}
		pod.Volumes = []corev1.Volume{{Name: "guest-kubeconfig", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: guestKubeconfigName, DefaultMode: ptr.To[int32](corev1.SecretVolumeSourceDefaultMode)},
		}}}
		return nil
	})
}

func observerImagePullSecret(hcp *hyperv1.HostedControlPlane) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: imagePullSecretName}}
}

func (r *reconciler) reconcileImagePullSecret(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	target := observerImagePullSecret(hcp)
	if r.imagePullSecretSource.Name == "" {
		return "", r.deleteOwned(ctx, hcp, target)
	}
	if r.imagePullSecretSource == client.ObjectKeyFromObject(target) {
		return "", fmt.Errorf("source and destination Secrets must be different")
	}
	source := &corev1.Secret{}
	if err := r.mc.Get(ctx, r.imagePullSecretSource, source); err != nil {
		if apierrors.IsNotFound(err) {
			return "", errors.Join(err, r.deleteOwned(ctx, hcp, target))
		}
		return "", err
	}
	data := source.Data[corev1.DockerConfigJsonKey]
	if source.Type != corev1.SecretTypeDockerConfigJson || pullsecret.Validate(data) != nil {
		return "", fmt.Errorf("source Secret %s must contain a valid dockerconfigjson", r.imagePullSecretSource)
	}
	err := r.createOrUpdate(ctx, hcp, target, func() error {
		if target.Labels == nil {
			target.Labels = map[string]string{}
		}
		target.Labels[pullsecret.VeleroExcludeFromBackupLabel] = "true"
		target.Type = corev1.SecretTypeDockerConfigJson
		target.Data = map[string][]byte{corev1.DockerConfigJsonKey: data}
		return nil
	})
	return target.Name, err
}

func (r *reconciler) removeObserver(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	report := reportFor(hcp)
	if err := r.mc.Get(ctx, client.ObjectKeyFromObject(report), report); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return err
	}
	ownedReport := metav1.IsControlledBy(report, hcp) && report.Labels[managedReportLabel] == "true"
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: guestKubeconfigName}}
	deployment := &appsv1.Deployment{ObjectMeta: objectMeta(hcp)}
	ownedSecret := false
	if !ownedReport {
		if err := r.mc.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		ownedSecret = metav1.IsControlledBy(secret, hcp)
		if !ownedSecret {
			if err := r.mc.Get(ctx, client.ObjectKeyFromObject(deployment), deployment); err != nil {
				return client.IgnoreNotFound(err)
			}
			if !metav1.IsControlledBy(deployment, hcp) {
				return nil
			}
		}
	}
	if ownedReport && report.Spec.ObservationPolicy != hyperv1.DataPlaneDiagnosticsReportObservationPolicyDisabled {
		report.Spec.ObservationPolicy = hyperv1.DataPlaneDiagnosticsReportObservationPolicyDisabled
		if err := r.mc.Update(ctx, report); err != nil {
			return err
		}
	}

	// Retain a managed report, credential, or Deployment until guest cleanup
	// succeeds so a transient guest API failure can be retried after restart.
	if ownedReport || ownedSecret {
		if err := r.deleteOwned(ctx, hcp, deployment); err != nil {
			return err
		}
	} else if ptr.Deref(deployment.Spec.Replicas, 1) != 0 {
		// The Deployment is the only cleanup marker when both the report and
		// credential Secret are absent. Stop the observer while retaining it.
		before := deployment.DeepCopy()
		deployment.Spec.Replicas = ptr.To[int32](0)
		if err := r.mc.Patch(ctx, deployment, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return client.IgnoreNotFound(err)
		}
	}
	for _, obj := range []client.Object{
		&rbacv1.RoleBinding{ObjectMeta: objectMeta(hcp)},
		&rbacv1.Role{ObjectMeta: objectMeta(hcp)},
		&corev1.ServiceAccount{ObjectMeta: objectMeta(hcp)},
		observerImagePullSecret(hcp),
	} {
		if err := r.deleteOwned(ctx, hcp, obj); err != nil {
			return err
		}
	}
	if err := removeGuestCredentials(ctx, r.mc, hcp); err != nil {
		return err
	}
	if !ownedReport && !ownedSecret {
		if err := r.deleteOwned(ctx, hcp, deployment); err != nil {
			return err
		}
	}
	if err := r.deleteOwned(ctx, hcp, secret); err != nil {
		return err
	}
	if ownedReport {
		return client.IgnoreNotFound(r.mc.Delete(ctx, report, client.Preconditions{UID: &report.UID, ResourceVersion: &report.ResourceVersion}))
	}
	return nil
}

func (r *reconciler) deleteOwned(ctx context.Context, hcp *hyperv1.HostedControlPlane, obj client.Object) error {
	if err := r.mc.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(obj, hcp) {
		return nil
	}
	uid := obj.GetUID()
	return client.IgnoreNotFound(r.mc.Delete(ctx, obj, client.Preconditions{UID: &uid}))
}
