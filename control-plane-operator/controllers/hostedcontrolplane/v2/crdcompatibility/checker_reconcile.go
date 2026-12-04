package crdcompatibility

import (
	"errors"
	"fmt"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

type cvoHandoff struct {
	enableMetrics bool
	apiReader     client.Reader
}

// NewCVOComponent wraps CVO with the checker handoff. The reader must be
// uncached so takeover uses live CVO Deployment, ReplicaSet, and Pod data.
func NewCVOComponent(enableMetrics bool, apiReader client.Reader) component.ControlPlaneComponent {
	return &cvoHandoff{enableMetrics: enableMetrics, apiReader: apiReader}
}

func (*cvoHandoff) Name() string { return cvo.ComponentName }

// Reconcile coordinates the CVO payload transition and checker startup from one
// release decision. The CVO workload must not wait for guest RBAC or the checker.
func (h *cvoHandoff) Reconcile(cp component.ControlPlaneContext) error {
	if cp.SkipPredicate {
		return cvo.NewComponent(h.enableMetrics, cvo.WorkloadOptions{}).Reconcile(cp)
	}

	deployment, err := readDeployment(cp, h.apiReader, cvo.ComponentName)
	if err != nil {
		return err
	}
	hosted, err := readDeployment(cp, h.apiReader, ComponentName)
	if err != nil {
		return err
	}
	filtered := deployment != nil && deployment.Spec.Template.Annotations[hostedCheckerPayloadAnnotation] == "true"
	image, err := SelectImage(cp)
	if image == "" {
		if filtered || hosted != nil {
			// No automatic reverse handoff. Keep the last backend and continue renewing
			// its credentials even if a replacement release cannot be used.
			if err == nil {
				err = fmt.Errorf("cannot replace an activated hosted CRD compatibility checker with an unsupported release or configuration")
			}
			if hosted != nil {
				if container := podspec.FindContainer(ComponentName, hosted.Spec.Template.Spec.Containers); container != nil {
					return errors.Join(err, reconcileChecker(cp, container.Image))
				}
			}
			return err
		}
		if err != nil {
			return err
		}
		return cvo.NewComponent(h.enableMetrics, cvo.WorkloadOptions{}).Reconcile(cp)
	}

	fenced := false
	if filtered {
		fenced, err = hostedCheckerFencePassed(cp, h.apiReader, deployment)
		if err != nil {
			return err
		}
	}
	// Keep Recreate until the old CVO is gone. Change only the strategy at that
	// point: toggling the fence must not create yet another Pod revision.
	options := cvo.WorkloadOptions{
		PayloadFilter:          checkerPayloadFilter,
		PodTemplateAnnotations: map[string]string{hostedCheckerPayloadAnnotation: "true"},
		Recreate:               deployment != nil && (!filtered || deployment.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType && !fenced),
	}
	cvoErr := cvo.NewComponent(h.enableMetrics, options).Reconcile(cp)
	if hosted == nil && !fenced {
		// A later reconcile observes management API state, not the local apply or
		// CVO status. Fresh clusters and dead-webhook upgrades use the same test.
		return cvoErr
	}
	return errors.Join(cvoErr, reconcileChecker(cp, image))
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
