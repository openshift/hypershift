package cvowithchecker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/crdcompatibility"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"
	"github.com/openshift/hypershift/support/capabilities"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
)

// imageName is the control-plane release component that carries the checker binary.
const imageName = "cluster-capi-operator"

type coordinator struct {
	enableMetrics  bool
	apiReader      client.Reader
	newGuestClient func(component.ControlPlaneContext) (client.Client, error)
}

// NewComponent wraps CVO to coordinate payload filtering and checker startup.
// Takeover decisions use an uncached management API reader.
func NewComponent(enableMetrics bool, apiReader client.Reader) component.ControlPlaneComponent {
	return &coordinator{enableMetrics: enableMetrics, apiReader: apiReader, newGuestClient: guestClient}
}

func (*coordinator) Name() string { return cvo.ComponentName }

// Reconcile runs plain CVO before hosted checker support, starts the hosted
// checker directly when there are no legacy writers, or resumes a takeover.
func (r *coordinator) Reconcile(cp component.ControlPlaneContext) error {
	if cp.SkipPredicate {
		return r.reconcileCVO(cp, cvo.WorkloadOptions{})
	}

	// Read both Deployments before deciding what to write. A cached snapshot
	// could miss an existing checker or a newly staged handoff.
	cvoDeployment, err := readDeployment(cp, r.apiReader, cvo.ComponentName)
	if err != nil {
		return err
	}
	checker, err := readDeployment(cp, r.apiReader, crdcompatibility.ComponentName)
	if err != nil {
		return err
	}

	// A filtered CVO template or a checker Deployment is evidence that hosted
	// activation has begun. Falling back to plain CVO could restore the guest
	// writers, even if the target release no longer supports hosted mode.
	filtered := cvoDeployment != nil && checkerPayloadFilter.Matches(&cvoDeployment.Spec.Template.Spec)
	filterSupported, filterErr := supportsGuestPayload(cp)
	if checker == nil && !filtered {
		if filterErr != nil {
			return filterErr
		}
		if !filterSupported {
			return r.reconcileCVO(cp, cvo.WorkloadOptions{})
		}
	}
	log := ctrl.LoggerFrom(cp).WithValues("hcp", klog.KObj(cp.HCP), "component", crdcompatibility.ComponentName)
	cp.Context = ctrl.LoggerInto(cp.Context, log)

	// Reassess on a later pass rather than treating a deleting Deployment as
	// either a running backend or a persisted stage for takeover.
	if checker != nil && !checker.DeletionTimestamp.IsZero() {
		return nil
	}

	image, imageErr := selectCheckerImage(cp)
	if checker != nil && (imageErr != nil || checkerStaged(checker)) {
		// An active checker keeps its image if no replacement can be selected.
		// A staged checker always finishes takeover with the persisted image,
		// even if a newer one is available.
		if stored := checkerImage(checker); stored != "" {
			image, imageErr = stored, nil
		}
	}
	if filterErr == nil && !filterSupported {
		filterErr = fmt.Errorf("cannot update guest CVO: CRD checker payload filter does not support guest release %s", cp.UserReleaseImageProvider.Version())
	}
	// An active checker does not go through legacy discovery again. Pass the
	// two errors separately so an unsafe CVO update cannot block checker
	// maintenance, and a missing checker image cannot block safe filtered CVO.
	if checker != nil && !checkerStaged(checker) {
		return r.reconcileHosted(cp, cvoDeployment, image, filterErr, imageErr)
	}
	if err := errors.Join(filterErr, imageErr); err != nil {
		// Do not install unfiltered CVO on a supported release or make any
		// changes to legacy workloads while the hosted backend is unavailable.
		return err
	}

	guestCP, guest, cancel, err := r.connectGuest(cp)
	defer cancel()
	if err != nil {
		return err
	}
	// Staging records that takeover has already begun. Otherwise, look for
	// legacy guest workloads and old CVO writers before choosing direct startup.
	migration := checker != nil
	if !migration {
		migration, err = r.needsMigration(cp, guestCP, guest, cvoDeployment)
		if err != nil {
			return err
		}
	}
	// Prepare the backend before changing CVO or touching legacy workloads.
	// This does not require a ready CVO or a working legacy webhook.
	if err := crdcompatibility.Prepare(guestCP, guest); err != nil {
		return err
	}
	if migration {
		return r.reconcileMigration(cp, guestCP, guest, cvoDeployment, checker, image)
	}

	// With no legacy writers, there is nothing to fence or shut down. The
	// availability prober inside the checker Pod waits for the guest APIs.
	if err := r.reconcileCVO(cp, cvo.WorkloadOptions{PayloadFilter: checkerPayloadFilter}); err != nil {
		return err
	}
	return reconcileChecker(cp, image, crdcompatibility.Active)
}

// reconcileHosted maintains an active checker independently of CVO. A failure
// on either side must not prevent reconciling the other.
func (r *coordinator) reconcileHosted(cp component.ControlPlaneContext, cvoDeployment *appsv1.Deployment, image string, cvoErr, imageErr error) error {
	if cvoErr == nil {
		options, _, err := r.filteredCVOOptions(cp, cvoDeployment, false)
		cvoErr = err
		if cvoErr == nil {
			cvoErr = r.reconcileCVO(cp, options)
		}
	}
	if imageErr != nil {
		return errors.Join(cvoErr, imageErr)
	}
	guestCP, guest, cancel, err := r.connectGuest(cp)
	defer cancel()
	if err != nil {
		return errors.Join(cvoErr, err)
	}
	if err := crdcompatibility.Prepare(guestCP, guest); err != nil {
		return errors.Join(cvoErr, err)
	}
	return errors.Join(cvoErr, reconcileChecker(cp, image, crdcompatibility.Active))
}

// filteredCVOOptions keeps Recreate until the old CVO revisions have stopped.
// In steady state there is no need to read ReplicaSets or Pods.
func (r *coordinator) filteredCVOOptions(cp component.ControlPlaneContext, deployment *appsv1.Deployment, migration bool) (cvo.WorkloadOptions, bool, error) {
	options := cvo.WorkloadOptions{PayloadFilter: checkerPayloadFilter, Recreate: migration}
	if deployment == nil {
		return options, false, nil
	}
	if !checkerPayloadFilter.Matches(&deployment.Spec.Template.Spec) {
		options.Recreate = true
		return options, false, nil
	}
	options.Recreate = deployment.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType
	if !migration && !options.Recreate {
		return options, false, nil
	}
	fenced, err := cvoRolloutFenced(cp, r.apiReader, deployment)
	options.Recreate = !fenced
	return options, fenced, err
}

// supportsGuestPayload checks the guest release independently of image selection.
func supportsGuestPayload(cp component.ControlPlaneContext) (bool, error) {
	if cp.UserReleaseImageProvider == nil {
		return false, errors.New("guest release is not available")
	}
	version, err := semver.Parse(cp.UserReleaseImageProvider.Version())
	if err != nil {
		return false, fmt.Errorf("parse guest release version: %w", err)
	}
	return capabilities.SupportsCompatibilityRequirements(version), nil
}

// selectCheckerImage uses the control-plane release, not the guest payload.
// The supported image must run in hosted mode and use the shared guest Lease.
func selectCheckerImage(cp component.ControlPlaneContext) (string, error) {
	if cp.ReleaseImageProvider == nil {
		return "", errors.New("control-plane release is not available for hosted checker")
	}
	version, err := semver.Parse(cp.ReleaseImageProvider.Version())
	if err != nil {
		return "", fmt.Errorf("parse control-plane release version: %w", err)
	}
	if !capabilities.SupportsCompatibilityRequirements(version) {
		return "", fmt.Errorf("control-plane release %s does not support the hosted checker", version)
	}
	image, _ := cp.ReleaseImageProvider.ImageExist(imageName)
	if image == "" {
		return "", fmt.Errorf("control-plane release is missing the hosted checker image %q", imageName)
	}
	return image, nil
}

// readDeployment returns nil without error when the Deployment does not exist.
func readDeployment(cp component.ControlPlaneContext, reader client.Reader, name string) (*appsv1.Deployment, error) {
	deployment := &appsv1.Deployment{}
	if err := reader.Get(cp, client.ObjectKey{Namespace: cp.HCP.Namespace, Name: name}, deployment); err != nil {
		if err := client.IgnoreNotFound(err); err != nil {
			return nil, fmt.Errorf("read Deployment %s: %w", name, err)
		}
		return nil, nil
	}
	return deployment, nil
}

func checkerStaged(deployment *appsv1.Deployment) bool {
	return ptr.Deref(deployment.Spec.Replicas, 1) == 0
}

// checkerImage returns the image persisted before or after takeover.
func checkerImage(deployment *appsv1.Deployment) string {
	if c := podspec.FindContainer(crdcompatibility.ComponentName, deployment.Spec.Template.Spec.Containers); c != nil {
		return c.Image
	}
	return ""
}

func (r *coordinator) reconcileCVO(cp component.ControlPlaneContext, options cvo.WorkloadOptions) error {
	return cvo.NewComponent(r.enableMetrics, options).Reconcile(cp)
}

func reconcileChecker(cp component.ControlPlaneContext, image string, mode crdcompatibility.WorkloadMode) error {
	return crdcompatibility.NewComponent(crdcompatibility.WorkloadOptions{Image: image, Mode: mode}).Reconcile(cp)
}

// connectGuest bounds guest API calls without limiting CVO reconciliation.
func (r *coordinator) connectGuest(cp component.ControlPlaneContext) (component.ControlPlaneContext, client.Client, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(cp.Context, 20*time.Second)
	cp.Context = ctx
	guest, err := r.newGuestClient(cp)
	if err != nil {
		err = fmt.Errorf("connect to guest API for hosted checker: %w", err)
	}
	return cp, guest, cancel, err
}
