package crdcompatibility

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
)

type cvoHandoff struct {
	enableMetrics  bool
	apiReader      client.Reader
	newGuestClient func(component.ControlPlaneContext) (client.Client, error)
}

// NewCVOComponent wraps CVO so one hosted-mode decision controls both payload
// filtering and the legacy checker shutdown. CVO still filters its local payload
// in prepare-payload; the wrapper owns the ordering so neither CVO nor the HCP
// reconcile loop needs checker-specific logic.
//
// Use an uncached reader to verify that the old unfiltered CVO has stopped
// before deleting the legacy workloads it could recreate. Do not wait for the
// filtered CVO to be ready: the old webhook can block its bootstrap CRD writes.
func NewCVOComponent(enableMetrics bool, apiReader client.Reader) component.ControlPlaneComponent {
	return &cvoHandoff{enableMetrics: enableMetrics, apiReader: apiReader, newGuestClient: guestClient}
}

func (*cvoHandoff) Name() string { return cvo.ComponentName }

// Reconcile coordinates the CVO payload transition and checker startup from one
// release decision. Preparation does not depend on the new CVO or a CRD write.
func (h *cvoHandoff) Reconcile(cp component.ControlPlaneContext) error {
	if cp.SkipPredicate {
		return cvo.NewComponent(h.enableMetrics, cvo.WorkloadOptions{}).Reconcile(cp)
	}

	cvoDeployment, err := readDeployment(cp, h.apiReader, cvo.ComponentName)
	if err != nil {
		return err
	}
	checkerDeployment, err := readDeployment(cp, h.apiReader, ComponentName)
	if err != nil {
		return err
	}
	filtered := cvoDeployment != nil && hasCheckerPayloadFilter(&cvoDeployment.Spec.Template.Spec)
	image, selectionErr := SelectImage(cp)
	if image == "" && !filtered && checkerDeployment == nil {
		if selectionErr != nil {
			return selectionErr
		}
		return cvo.NewComponent(h.enableMetrics, cvo.WorkloadOptions{}).Reconcile(cp)
	}

	log := ctrl.LoggerFrom(cp).WithValues("hcp", klog.KObj(cp.HCP), "component", ComponentName)
	cp.Context = ctrl.LoggerInto(cp.Context, log)

	// Keep legacy shutdown blocked until live reads show that the old CVO
	// Pods have stopped and a filtered replacement Pod exists. An updated
	// Deployment template alone does not show that the old CVO stopped.
	fenced := false
	if filtered {
		fenced, err = hostedCheckerFencePassed(cp, h.apiReader, cvoDeployment)
		if err != nil {
			return err
		}
	}
	// Keep Recreate until the old CVO is gone. Change only the strategy at that
	// point: toggling the fence must not create yet another Pod revision.
	options := cvo.WorkloadOptions{
		PayloadFilter: checkerPayloadFilter,
		Recreate:      cvoDeployment != nil && (!filtered || cvoDeployment.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType && !fenced),
	}
	if checkerIsStaged(checkerDeployment) && (image != "" || checkGuestPayloadFilter(cp) == nil) {
		// Finish the handoff with the stored image, even if selection changes
		// after deleting a legacy Deployment. Update the image after startup.
		if stagedImage := checkerImage(checkerDeployment); stagedImage != "" {
			image = stagedImage
		}
	}
	if image == "" {
		return h.reconcileWithoutNewImage(cp, checkerDeployment, options, selectionErr)
	}
	if checkerDeployment != nil && checkerDeployment.DeletionTimestamp.IsZero() && !checkerIsStaged(checkerDeployment) {
		// Preparation must succeed before takeover, but once the checker has
		// been scaled up, guest API or checker errors must not block CVO updates.
		log.Info("Observed nonzero desired replicas for the hosted checker", "replicas", ptr.Deref(checkerDeployment.Spec.Replicas, 1))
		cvoErr := cvo.NewComponent(h.enableMetrics, options).Reconcile(cp)
		return errors.Join(cvoErr, h.reconcileActiveChecker(cp, image))
	}
	// Prepare before changing CVO. Starting CVO with the filtered payload
	// does not itself remove any resources already in the guest.
	return h.reconcileHandoff(cp, checkerDeployment, image, options, fenced)
}

// reconcileHandoff keeps preparation, fencing, and shutdown in order. CVO
// readiness is intentionally not part of the fence: its bootstrap can be
// blocked by the legacy webhook.
func (h *cvoHandoff) reconcileHandoff(cp component.ControlPlaneContext, checkerDeployment *appsv1.Deployment, image string, options cvo.WorkloadOptions, fenced bool) error {
	ctx, cancel := context.WithTimeout(cp.Context, 20*time.Second)
	defer cancel()
	guestContext := cp
	guestContext.Context = ctx
	log := ctrl.LoggerFrom(cp)
	guest, err := h.newGuestClient(guestContext)
	if err != nil {
		return fmt.Errorf("connect to guest API for checker handoff: %w", err)
	}
	if err := prepareChecker(guestContext, guest); err != nil {
		return err
	}
	if !fenced {
		log.Info("Reconciling CVO with the filtered payload before checking legacy writers", "recreate", options.Recreate)
	}
	if err := cvo.NewComponent(h.enableMetrics, options).Reconcile(cp); err != nil || !fenced {
		return err
	}
	// Fence ordinary CVO reconciliation first, then prevent a late old Pod
	// from recreating the legacy Deployments and writer bindings.
	unchanged, err := reconcileLegacyPolicy(guestContext, guest)
	if err != nil {
		return err
	}
	if !unchanged {
		log.Info("Legacy checker recreation guard changed; deferring shutdown", "policy", legacyPolicyName)
		return nil
	}
	if checkerDeployment == nil || (checkerIsStaged(checkerDeployment) && checkerImage(checkerDeployment) == "") {
		// Do not delete legacy workloads until a later uncached read confirms
		// that the hosted Deployment and its image have been stored.
		log.Info("Reconciling the staged hosted checker Deployment at zero replicas")
		return newComponent(image, true).Reconcile(cp)
	}
	if !checkerDeployment.DeletionTimestamp.IsZero() {
		log.Info("Waiting for the hosted checker Deployment to finish deleting")
		return nil
	}
	stopped, err := stopLegacyCheckers(ctx, guest, fenced)
	if err != nil || !stopped {
		return err
	}
	log.Info("Verified legacy writers stopped; reconciling the hosted checker with nonzero desired replicas")
	return newComponent(image, false).Reconcile(cp)
}

// checkGuestPayloadFilter checks only the layout, not eligibility for activation.
func checkGuestPayloadFilter(cp component.ControlPlaneContext) error {
	if cp.UserReleaseImageProvider == nil {
		return fmt.Errorf("cannot update guest CVO: guest release is not available to check the CRD checker payload filter")
	}
	guestVersion := cp.UserReleaseImageProvider.Version()
	version, err := semver.Parse(guestVersion)
	if err != nil {
		return fmt.Errorf("cannot update guest CVO: parse guest release version: %w", err)
	}
	if !supportsPayloadFilter(version) {
		return fmt.Errorf("cannot update guest CVO: CRD checker payload filter does not support guest release %s", guestVersion)
	}
	return nil
}

func checkerIsStaged(deployment *appsv1.Deployment) bool {
	return deployment != nil && ptr.Deref(deployment.Spec.Replicas, 1) == 0
}

func checkerImage(deployment *appsv1.Deployment) string {
	if deployment != nil {
		if container := podspec.FindContainer(ComponentName, deployment.Spec.Template.Spec.Containers); container != nil {
			return container.Image
		}
	}
	return ""
}

// reconcileWithoutNewImage keeps filtered CVO updates independent of checker
// image selection. It must not bypass the shutdown gates for a staged checker.
func (h *cvoHandoff) reconcileWithoutNewImage(cp component.ControlPlaneContext, checkerDeployment *appsv1.Deployment, options cvo.WorkloadOptions, selectionErr error) error {
	cvoErr := checkGuestPayloadFilter(cp)
	if cvoErr == nil {
		cvoErr = cvo.NewComponent(h.enableMetrics, options).Reconcile(cp)
	}

	if selectionErr == nil {
		selectionErr = fmt.Errorf("the target release or configuration does not support activating the hosted CRD compatibility checker")
	}
	if image := checkerImage(checkerDeployment); image != "" && !checkerIsStaged(checkerDeployment) {
		ctrl.LoggerFrom(cp).Info("Keeping the current hosted CRD compatibility checker image because no replacement was selected")
		return errors.Join(cvoErr, h.reconcileActiveChecker(cp, image))
	}
	// If migration was interrupted before the checker started, keep CVO
	// filtered but report that takeover is still waiting for a supported image.
	return errors.Join(cvoErr, selectionErr)
}

// reconcileActiveChecker maintains an existing checker without gating CVO.
func (h *cvoHandoff) reconcileActiveChecker(cp component.ControlPlaneContext, image string) error {
	ctx, cancel := context.WithTimeout(cp.Context, 20*time.Second)
	defer cancel()
	guestContext := cp
	guestContext.Context = ctx
	guest, err := h.newGuestClient(guestContext)
	if err != nil {
		return fmt.Errorf("connect to guest API to maintain hosted checker: %w", err)
	}
	if err := prepareChecker(guestContext, guest); err != nil {
		return err
	}
	return newComponent(image, false).Reconcile(cp)
}

func readDeployment(cp component.ControlPlaneContext, reader client.Reader, name string) (*appsv1.Deployment, error) {
	deployment := &appsv1.Deployment{}
	if err := reader.Get(cp, client.ObjectKey{Namespace: cp.HCP.Namespace, Name: name}, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read deployment %s: %w", name, err)
	}
	return deployment, nil
}
