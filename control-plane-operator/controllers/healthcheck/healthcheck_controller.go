package healthcheck

import (
	"context"
	"fmt"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane"
	"github.com/openshift/hypershift/support/awsapi"

	"k8s.io/apimachinery/pkg/api/equality"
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
)

// checkOutcome represents the result of a health check cycle.
type checkOutcome int

const (
	// checkFailed is the zero value so uninitialized outcomes fail safe to the
	// shorter retry interval.
	checkFailed checkOutcome = iota
	// checkPending indicates prerequisites were not ready (e.g., KAS unavailable,
	// cloud client unavailable, or HostedControlPlane not found); the updater should
	// retry at the shorter interval without logging an error.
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

	log logr.Logger
}

func (hcu *HealthCheckUpdater) SetupWithManager(mgr ctrl.Manager) error {
	return mgr.Add(hcu)
}

func (hcu *HealthCheckUpdater) Start(ctx context.Context) error {
	hcu.log = ctrl.LoggerFrom(ctx).WithName("health-check-updater")
	hcu.log.Info("Starting health check updater")
	ticker := time.NewTicker(failureRequeueInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			ticker.Reset(hcu.runCheck(ctx))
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
		hcu.log.Info("Health checks succeeded")
		return successRequeueInterval
	}
	hcu.log.Info("Health checks pending prerequisites, retrying")
	return failureRequeueInterval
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

	originalHostedControlPlane := hostedControlPlane.DeepCopy()

	// NOTE: generic health checks (if added in the future) should be gated
	// behind hostedControlPlane.DeletionTimestamp.IsZero(). Platform-specific
	// credential checks below must keep running during deletion so that
	// shouldCleanupCloudResources() sees an up-to-date ValidAWSIdentityProvider
	// condition.
	var (
		outcome  checkOutcome
		checkErr error
	)
	switch hostedControlPlane.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		// This is the best effort ping to the identity provider
		// that enables access from the operator to the cloud provider resources.
		outcome, checkErr = awsHealthCheckIdentityProvider(ctx, hostedControlPlane, ec2ClientGetter(ctx))
	case hyperv1.GCPPlatform:
		outcome, checkErr = gcpHealthCheckIdentityProvider(ctx, hostedControlPlane)
	default:
		return checkSucceeded, nil
	}

	// Update the status even when the check errored so condition updates are persisted,
	// skipping no-op patches when status is unchanged.
	if !equality.Semantic.DeepEqual(originalHostedControlPlane.Status, hostedControlPlane.Status) {
		if err := hcu.Client.Status().Patch(ctx, hostedControlPlane, client.MergeFromWithOptions(originalHostedControlPlane, client.MergeFromWithOptimisticLock{})); err != nil {
			return checkFailed, fmt.Errorf("failed to update status: %w", err)
		}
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
