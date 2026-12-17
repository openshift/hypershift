package healthcheck

import (
	"context"
	"fmt"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane"
	"github.com/openshift/hypershift/support/awsapi"
	"github.com/openshift/hypershift/support/statuspatching"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

// checkOutcome represents the result of a health check cycle.
type checkOutcome int

const (
	// checkFailed is the zero value so uninitialized outcomes fail safe to the
	// shorter retry interval.
	checkFailed checkOutcome = iota
	// checkPending indicates prerequisites were not ready (e.g., cloud client
	// unavailable or HostedControlPlane not found); the updater should retry
	// quickly during startup and then fall back to failureRequeueInterval
	// without logging an error.
	checkPending
	// checkSucceeded indicates the health check completed and passed, or no check applies.
	checkSucceeded
)

// ec2ClientGetter retrieves the EC2 client from context; overridden in unit tests.
var ec2ClientGetter = func(ctx context.Context) awsapi.EC2API {
	ec2Client, _ := hostedcontrolplane.GetEC2Client(ctx)
	return ec2Client
}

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

	if ctx.Err() != nil {
		return nil
	}

	// Run the initial health check immediately so cloud identity conditions
	// are populated without waiting for the first ticker interval.
	timer := time.NewTimer(hcu.runCheck(ctx))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			timer.Reset(hcu.runCheck(ctx))
		}
	}
}

func (hcu *HealthCheckUpdater) runCheck(ctx context.Context) time.Duration {
	outcome, err := hcu.update(ctx)
	if err != nil {
		hcu.log.Error(err, "Failure occurred during health checks")
		return failureRequeueInterval
	}
	if outcome == checkSucceeded {
		hcu.pendingAttempts = 0
		hcu.log.Info("Health checks succeeded")
		return successRequeueInterval
	}
	requeueAfter := failureRequeueInterval
	if hcu.pendingAttempts < maxFastStartupRetries {
		hcu.pendingAttempts++
		requeueAfter = startupRequeueInterval
	}
	hcu.log.Info("Health checks pending prerequisites, retrying", "requeueAfter", requeueAfter.String())
	return requeueAfter
}

func (hcu *HealthCheckUpdater) update(ctx context.Context) (checkOutcome, error) {
	hcu.log.Info("Updating health checks")

	hostedControlPlane := &hyperv1.HostedControlPlane{}
	err := hcu.Client.Get(ctx, hcu.HostedControlPlane, hostedControlPlane)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return checkPending, nil
		}
		return checkFailed, fmt.Errorf("failed to get HostedControlPlane: %w", err)
	}

	evaluatedHCP := hostedControlPlane.DeepCopy()

	// NOTE: generic health checks (if added in the future) should be gated
	// behind hostedControlPlane.DeletionTimestamp.IsZero(). Platform-specific
	// credential checks below must keep running during deletion so that
	// shouldCleanupCloudResources() sees an up-to-date ValidAWSIdentityProvider
	// condition.
	var (
		outcome  checkOutcome
		checkErr error
	)
	switch evaluatedHCP.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		// This is the best effort ping to the identity provider
		// that enables access from the operator to the cloud provider resources.
		outcome, checkErr = awsHealthCheckIdentityProvider(ctx, evaluatedHCP, ec2ClientGetter(ctx))
	case hyperv1.GCPPlatform:
		outcome, checkErr = gcpHealthCheckIdentityProvider(ctx, evaluatedHCP)
	default:
		return checkSucceeded, nil
	}

	// Patch only the health-check-owned conditions using conflict-retrying statuspatching
	// so concurrent HCP status updates from the main reconciler do not stall identity
	// condition publication for failureRequeueInterval. statuspatching skips no-op patches
	// when the conditions are unchanged.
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
		return checkFailed, fmt.Errorf("failed to update status: %w", err)
	}

	if checkErr != nil {
		return checkFailed, fmt.Errorf("some health checks failed: %w", checkErr)
	}
	return outcome, nil
}

func setCondition(hcp *hyperv1.HostedControlPlane, condType hyperv1.ConditionType, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&hcp.Status.Conditions, metav1.Condition{
		Type:               string(condType),
		ObservedGeneration: hcp.Generation,
		Status:             status,
		Reason:             reason,
		Message:            message,
	})
}
