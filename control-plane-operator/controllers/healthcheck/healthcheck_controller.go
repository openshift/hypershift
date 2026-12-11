package healthcheck

import (
	"context"
	"fmt"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane"
	"github.com/openshift/hypershift/support/statuspatching"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/go-logr/logr"
)

const (
	successRequeueInterval = 5 * time.Minute
	failureRequeueInterval = 30 * time.Second
	startupRequeueInterval = 3 * time.Second
	maxFastStartupRetries  = 20
)

type HealthCheckUpdater struct {
	client.Client
	HostedControlPlane client.ObjectKey

	log             logr.Logger
	pendingAttempts int
}

func (hcu *HealthCheckUpdater) SetupWithManager(mgr ctrl.Manager) error {
	return mgr.Add(hcu)
}

func (hcu *HealthCheckUpdater) Start(ctx context.Context) error {
	hcu.log = ctrl.LoggerFrom(ctx).WithName("health-check-updater")
	hcu.log.Info("Starting health check updater")

	run := func() time.Duration {
		requeueAfter, err := hcu.update(ctx)
		if err != nil {
			hcu.log.Error(err, "Failure occurred during health checks", "requeueAfter", requeueAfter.String())
		} else if requeueAfter == successRequeueInterval {
			hcu.log.Info("Health checks succeeded")
		} else {
			hcu.log.Info("Health checks pending; retrying sooner", "requeueAfter", requeueAfter.String())
		}
		return requeueAfter
	}

	if ctx.Err() != nil {
		return nil
	}

	// Run the initial health check immediately so cloud identity conditions
	// are populated without waiting for the first ticker interval.
	timer := time.NewTimer(run())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			timer.Reset(run())
		}
	}
}

func (hcu *HealthCheckUpdater) update(ctx context.Context) (time.Duration, error) {
	hcu.log.Info("Updating health checks")

	hostedControlPlane := &hyperv1.HostedControlPlane{}
	err := hcu.Client.Get(ctx, hcu.HostedControlPlane, hostedControlPlane)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return failureRequeueInterval, nil
		}
		return failureRequeueInterval, fmt.Errorf("failed to get HostedControlPlane: %w", err)
	}

	evaluatedHCP := hostedControlPlane.DeepCopy()

	errs := []error{}

	// NOTE: generic health checks (if added in the future) should be gated
	// behind hostedControlPlane.DeletionTimestamp.IsZero(). Platform-specific
	// credential checks below must keep running during deletion so that
	// shouldCleanupCloudResources() sees an up-to-date ValidAWSIdentityProvider
	// condition.
	if evaluatedHCP.Spec.Platform.Type == hyperv1.AWSPlatform {
		// This is the best effort ping to the identity provider
		// that enables access from the operator to the cloud provider resources.
		ec2Client, _ := hostedcontrolplane.GetEC2Client(ctx)
		if err := awsHealthCheckIdentityProvider(ctx, evaluatedHCP, ec2Client); err != nil {
			errs = append(errs, err)
		}
	}

	if evaluatedHCP.Spec.Platform.Type == hyperv1.GCPPlatform {
		if err := gcpHealthCheckIdentityProvider(ctx, evaluatedHCP); err != nil {
			errs = append(errs, err)
		}
	}

	// Patch only the health-check-owned conditions using conflict-retrying statuspatching
	// so concurrent HCP status updates from the main reconciler do not stall identity
	// condition publication for failureRequeueInterval.
	healthCheckConditionTypes := []hyperv1.ConditionType{
		hyperv1.ValidAWSIdentityProvider,
		hyperv1.ValidGCPWorkloadIdentity,
		hyperv1.ValidGCPCredentials,
	}
	if err := statuspatching.PatchStatus(ctx, hcu.Client, hostedControlPlane, func() error {
		for _, condType := range healthCheckConditionTypes {
			if cond := meta.FindStatusCondition(evaluatedHCP.Status.Conditions, string(condType)); cond != nil {
				meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, *cond)
			}
		}
		return nil
	}); err != nil {
		return failureRequeueInterval, fmt.Errorf("failed to update status: %w", err)
	}

	requeueAfter := hcu.requeueIntervalForHealthCheck(hostedControlPlane, errs)
	if len(errs) > 0 {
		return requeueAfter, fmt.Errorf("some health checks failed: %w", utilerrors.NewAggregate(errs))
	}
	return requeueAfter, nil
}

func (hcu *HealthCheckUpdater) requeueIntervalForHealthCheck(hcp *hyperv1.HostedControlPlane, errs []error) time.Duration {
	if hasTerminalFalseIdentityCheck(hcp) {
		hcu.pendingAttempts = 0
		return successRequeueInterval
	}
	if hasPendingIdentityCheck(hcp) {
		if hcu.pendingAttempts < maxFastStartupRetries {
			hcu.pendingAttempts++
			return startupRequeueInterval
		}
		return failureRequeueInterval
	}
	if len(errs) > 0 {
		return failureRequeueInterval
	}
	hcu.pendingAttempts = 0
	return successRequeueInterval
}

func hasTerminalFalseIdentityCheck(hcp *hyperv1.HostedControlPlane) bool {
	switch hcp.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		cond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider))
		return cond != nil && cond.Status == metav1.ConditionFalse
	case hyperv1.GCPPlatform:
		wif := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidGCPWorkloadIdentity))
		cred := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidGCPCredentials))
		return (wif != nil && wif.Status == metav1.ConditionFalse) || (cred != nil && cred.Status == metav1.ConditionFalse)
	default:
		return false
	}
}

func hasPendingIdentityCheck(hcp *hyperv1.HostedControlPlane) bool {
	switch hcp.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		cond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider))
		return cond == nil || cond.Status == metav1.ConditionUnknown
	case hyperv1.GCPPlatform:
		wif := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidGCPWorkloadIdentity))
		cred := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidGCPCredentials))
		return wif == nil || wif.Status == metav1.ConditionUnknown || cred == nil || cred.Status == metav1.ConditionUnknown
	default:
		return false
	}
}
