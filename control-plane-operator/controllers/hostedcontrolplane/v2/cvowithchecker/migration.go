package cvowithchecker

import (
	"fmt"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/crdcompatibility"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"
	component "github.com/openshift/hypershift/support/controlplane-component"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// needsMigration checks for legacy guest workloads and CVO revisions that could
// restore them. A missing Deployment alone is not proof that its writers stopped.
// This read-only check runs only before the first hosted checker is created.
func (r *coordinator) needsMigration(cp, guestCP component.ControlPlaneContext, guest client.Reader, deployment *appsv1.Deployment) (bool, error) {
	if deployment != nil && (!checkerPayloadFilter.Matches(&deployment.Spec.Template.Spec) || deployment.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType) {
		return true, nil
	}
	options := []client.ListOption{client.InNamespace(cp.HCP.Namespace), client.MatchingLabels{"k8s-app": cvo.ComponentName}}
	sets := &appsv1.ReplicaSetList{}
	if err := r.apiReader.List(cp, sets, options...); err != nil {
		return false, fmt.Errorf("list CVO ReplicaSets before checker activation: %w", err)
	}
	for _, rs := range sets.Items {
		// Even a scaled-down unfiltered revision is evidence that CVO used to
		// apply the unfiltered payload. Use the guarded takeover path.
		if !checkerPayloadFilter.Matches(&rs.Spec.Template.Spec) {
			return true, nil
		}
	}
	pods := &corev1.PodList{}
	if err := r.apiReader.List(cp, pods, options...); err != nil {
		return false, fmt.Errorf("list CVO Pods before checker activation: %w", err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed && !checkerPayloadFilter.Matches(&pod.Spec) {
			return true, nil
		}
	}
	return hasLegacyCheckers(guestCP, guest)
}

// reconcileMigration advances the handoff using the Deployments read before
// this pass. Updating a template does not prove old writers have stopped, and
// applying a staged checker does not prove its image was persisted.
func (r *coordinator) reconcileMigration(cp, guestCP component.ControlPlaneContext, guest client.Client, cvoDeployment, checker *appsv1.Deployment, image string) error {
	log := ctrl.LoggerFrom(cp)
	options, fenced, err := r.filteredCVOOptions(cp, cvoDeployment, true)
	if err != nil {
		return err
	}
	if err := r.reconcileCVO(cp, options); err != nil || !fenced {
		return err
	}
	unchanged, err := reconcileLegacyPolicy(guestCP, guest)
	if err != nil {
		return err
	}
	if !unchanged {
		log.Info("Legacy checker recreation guard changed; deferring shutdown")
		return nil
	}
	if checker == nil || checkerImage(checker) == "" {
		log.Info("Staging hosted checker at zero replicas")
		return reconcileChecker(cp, image, crdcompatibility.Staged)
	}
	stopped, err := stopLegacyCheckers(guestCP, guest)
	if err != nil || !stopped {
		return err
	}
	log.Info("Legacy writers stopped; starting hosted checker")
	return reconcileChecker(cp, image, crdcompatibility.Active)
}
