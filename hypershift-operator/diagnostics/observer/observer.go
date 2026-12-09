package observer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/diagnostics"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"

	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	commandName            = "cluster-diagnostics-observer"
	observationInterval    = 2 * time.Minute
	observationJitter      = 0.2
	observationLifetime    = 5 * time.Minute
	scanTimeout            = 30 * time.Second
	requestTimeout         = 3 * time.Second
	enrollmentPollInterval = 5 * time.Second
)

var errEnrollmentChanged = errors.New("data plane diagnostics enrollment changed during the scan")

type observer struct {
	managementReader        crclient.Reader
	managementWriter        crclient.SubResourceWriter
	guestReader             crclient.Reader
	hostedControlPlane      types.NamespacedName
	expectedControlPlaneUID types.UID
	excludedNamespaces      []string
}

func (o *observer) Start(ctx context.Context) error {
	log := ctrl.LoggerFrom(ctx).WithName(commandName)
	wait.JitterUntilWithContext(ctx, func(ctx context.Context) {
		if err := o.observe(ctx); err != nil && ctx.Err() == nil {
			// Error bodies can contain names from the customer cluster. Keep
			// names in the management-side report and log only the reason.
			log.V(1).Info("Data plane diagnostics observation could not be published", "reason", apierrors.ReasonForError(err))
		}
	}, observationInterval, observationJitter, true)
	return nil
}

func (o *observer) observe(ctx context.Context) error {
	report, err := o.readReport(ctx)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if report.Spec.ObservationPolicy != hyperv1.DataPlaneDiagnosticsReportObservationPolicyEnabled || !report.DeletionTimestamp.IsZero() {
		return nil
	}

	hostedControlPlane, err := o.readHostedControlPlane(ctx)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !o.matchesEnrollment(report, hostedControlPlane) {
		return nil
	}

	checkedAt := metav1.Now()
	scanContext, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	scanContext, stop := context.WithCancelCause(scanContext)
	defer stop(nil)
	// Observe enrollment changes even while a bounded guest scan is running.
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(enrollmentPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-scanContext.Done():
				return
			case <-ticker.C:
				// Only a definitive change (the report or hosted control plane is
				// gone, or a successful read no longer matches) cancels the scan.
				// A transient read error is not evidence of an enrollment change,
				// so keep the bounded scan running and re-check on the next tick.
				current, err := o.readReport(scanContext)
				if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || (err == nil && !sameEnrollment(current, report)) {
					stop(errEnrollmentChanged)
					return
				}
				if err != nil {
					continue
				}
				hcp, err := o.readHostedControlPlane(scanContext)
				if apierrors.IsNotFound(err) || (err == nil && !o.matchesEnrollment(current, hcp)) {
					stop(errEnrollmentChanged)
					return
				}
				if err != nil {
					continue
				}
			}
		}
	}()
	check := o.scan(scanContext)
	cancel()
	<-monitorDone
	if ctx.Err() != nil || errors.Is(context.Cause(scanContext), errEnrollmentChanged) {
		return nil
	}

	check.Name = hyperv1.DataPlaneDiagnosticsReportStructuralPodDisruptionBudgetDrain
	check.CheckedAt = checkedAt
	check.ExpiresAt = metav1.NewTime(checkedAt.Add(observationLifetime))
	return o.publish(ctx, report, hostedControlPlane.UID, check)
}

func (o *observer) readReport(ctx context.Context) (*hyperv1.DataPlaneDiagnosticsReport, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	report := &hyperv1.DataPlaneDiagnosticsReport{}
	err := o.managementReader.Get(ctx, types.NamespacedName{
		Namespace: o.hostedControlPlane.Namespace,
		Name:      hyperv1.DataPlaneDiagnosticsReportName,
	}, report)
	return report, err
}

func (o *observer) readHostedControlPlane(ctx context.Context) (*hyperv1.HostedControlPlane, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	hostedControlPlane := &hyperv1.HostedControlPlane{}
	err := o.managementReader.Get(ctx, o.hostedControlPlane, hostedControlPlane)
	return hostedControlPlane, err
}

func (o *observer) matchesEnrollment(report *hyperv1.DataPlaneDiagnosticsReport, hcp *hyperv1.HostedControlPlane) bool {
	if hcp.UID == "" || hcp.UID != o.expectedControlPlaneUID ||
		hcp.Spec.Platform.Type != hyperv1.AWSPlatform || !hcp.DeletionTimestamp.IsZero() ||
		hcp.Annotations[diagnostics.EnrollmentAnnotation] != "true" {
		return false
	}

	owner := metav1.GetControllerOf(report)
	return owner != nil && owner.Kind == "HostedControlPlane" &&
		strings.HasPrefix(owner.APIVersion, hyperv1.GroupVersion.Group+"/") &&
		report.Namespace == hcp.Namespace && owner.Name == hcp.Name && owner.UID == hcp.UID
}

func sameEnrollment(current, previous *hyperv1.DataPlaneDiagnosticsReport) bool {
	return current.Spec.ObservationPolicy == hyperv1.DataPlaneDiagnosticsReportObservationPolicyEnabled && current.DeletionTimestamp.IsZero() &&
		current.UID != "" && current.UID == previous.UID && current.Generation == previous.Generation
}

type feedbackSnapshot struct {
	Version                          int                                         `json:"version"`
	HostedControlPlaneUID            types.UID                                   `json:"hostedControlPlaneUID"`
	ReportUID                        types.UID                                   `json:"reportUID"`
	ObservedGeneration               int64                                       `json:"observedGeneration"`
	CheckName                        hyperv1.DataPlaneDiagnosticsReportCheckName `json:"checkName"`
	CheckedAt                        metav1.Time                                 `json:"checkedAt"`
	ExpiresAt                        metav1.Time                                 `json:"expiresAt"`
	Coverage                         hyperv1.DataPlaneDiagnosticsReportCoverage  `json:"coverage"`
	Scope                            string                                      `json:"scope"`
	BlockingPodDisruptionBudgetCount int                                         `json:"blockingPodDisruptionBudgetCount"`
}

func (o *observer) publish(ctx context.Context, report *hyperv1.DataPlaneDiagnosticsReport, controlPlaneUID types.UID, check hyperv1.DataPlaneDiagnosticsReportCheck) error {
	current, err := o.readReport(ctx)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !sameEnrollment(current, report) {
		return nil
	}
	hostedControlPlane, err := o.readHostedControlPlane(ctx)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if hostedControlPlane.UID != controlPlaneUID || !o.matchesEnrollment(current, hostedControlPlane) {
		return nil
	}
	for _, previousCheck := range current.Status.Checks {
		if current.Status.ObservedGeneration == current.Generation &&
			previousCheck.Name == check.Name && !previousCheck.CheckedAt.Before(&check.CheckedAt) {
			return nil
		}
	}

	// An incomplete scan that found nothing must not clear a still-fresh
	// confirmed finding. Only a fresh Complete scan with no findings clears a
	// warning; otherwise retain the previous observation and its original expiry.
	if check.Coverage != hyperv1.DataPlaneDiagnosticsReportCoverageComplete && len(check.Findings) == 0 {
		for _, previousCheck := range current.Status.Checks {
			if previousCheck.Name == check.Name && len(previousCheck.Findings) > 0 && check.CheckedAt.Before(&previousCheck.ExpiresAt) {
				return nil
			}
		}
	}

	payload, err := json.Marshal(feedbackSnapshot{
		Version:                          1,
		HostedControlPlaneUID:            controlPlaneUID,
		ReportUID:                        current.UID,
		ObservedGeneration:               current.Generation,
		CheckName:                        check.Name,
		CheckedAt:                        check.CheckedAt,
		ExpiresAt:                        check.ExpiresAt,
		Coverage:                         check.Coverage,
		Scope:                            "Cluster",
		BlockingPodDisruptionBudgetCount: len(check.Findings),
	})
	if err != nil {
		return err
	}
	if len(payload) > hyperv1.DataPlaneDiagnosticsReportMaxFeedbackSnapshotLength {
		return errors.New("data plane diagnostics feedback exceeds the snapshot limit")
	}

	before := current.DeepCopy()
	current.Status.HostedControlPlaneUID = controlPlaneUID
	current.Status.ObservedGeneration = current.Generation
	current.Status.Checks = []hyperv1.DataPlaneDiagnosticsReportCheck{check}
	current.Status.FeedbackSnapshot = string(payload)
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	// A concurrent opt-out, replacement, or status update must invalidate the
	// observation rather than replaying it against a different resource version.
	return o.managementWriter.Patch(ctx, current, crclient.MergeFromWithOptions(before, crclient.MergeFromWithOptimisticLock{}))
}
