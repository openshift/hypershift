package gcpprivateserviceconnect

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	consoleoperator "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/consoleoperator"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/gcputil"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/upsert"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const (
	pscEndpointFinalizer               = "hypershift.openshift.io/gcp-psc-customer"
	pscEndpointDeletionRequeueDuration = 5 * time.Second // Match AWS pattern
	externalPrivateServiceLabelGCP     = "hypershift.openshift.io/gcp-psc-external-private-svc"

	// gcpAPITimeout is the timeout for individual GCP API calls to prevent hung reconcilers.
	// GCP SDK has connection-level timeouts (dial: 30s, TLS: 10s) but no overall request timeout.
	// This matches the timeout used in the management-side PSC controller.
	gcpAPITimeout = 30 * time.Second

	// regionalOperationPollingInterval and regionalOperationTimeout bound polling of
	// regional Compute operations. RegionOperations.Wait is best-effort and can return
	// before an operation has completed, so retry the same operation rather than
	// initiating another mutation with a stale label fingerprint.
	regionalOperationPollingInterval = 2 * time.Second
	regionalOperationTimeout         = 5 * time.Minute

	// wifTokenPath is the path where the token minter writes the projected service account token for GCP WIF.
	wifTokenPath = "/var/run/secrets/openshift/serviceaccount/token"

	// driftDetectionRequeueInterval is the interval for periodic reconciliation to detect
	// out-of-band changes to GCP resources. Matches the AWS private link controller pattern.
	driftDetectionRequeueInterval = 5 * time.Minute

	// labelReconciliationRequeueInterval retries label updates without delaying PSC
	// endpoint availability, DNS, or external service reconciliation.
	labelReconciliationRequeueInterval = 30 * time.Second

	managedPSCResourceLabelKeysAnnotation = "hypershift.openshift.io/gcp-psc-managed-resource-label-keys"
)

var dnsEndpointGVK = schema.GroupVersionKind{
	Group:   "externaldns.k8s.io",
	Version: "v1alpha1",
	Kind:    "DNSEndpoint",
}

// isWIFTokenAccessible checks if the WIF service account token file exists and is accessible.
// The token is written by the token minter after the credential secret is created.
// This is used to determine if GCP WIF credentials are ready before adding a finalizer.
//
// NOTE: We cannot use the ValidGCPWorkloadIdentity condition from HostedCluster or HCP because:
//  1. The HCP may already be deleted during the deletion flow, making it unavailable to check
//  2. The ValidGCPCredentials condition indicates the credential secret exists, but the token
//     minter runs asynchronously and may not have written the token file yet
//  3. Checking the token file directly is the most accurate way to verify WIF is ready
//     within the control-plane-operator pod
func isWIFTokenAccessible() bool {
	_, err := os.Stat(wifTokenPath)
	return err == nil
}

// gcpClientBuilder manages GCP client creation with HCP configuration
type gcpClientBuilder struct {
	initialized     bool
	customerProject string
	region          string
}

func (b *gcpClientBuilder) initializeWithHCP(hcp *hyperv1.HostedControlPlane) {
	if !b.initialized {
		b.setFromHCP(hcp)
		b.initialized = true
	}
}

func (b *gcpClientBuilder) setFromHCP(hcp *hyperv1.HostedControlPlane) {
	if hcp.Spec.Platform.GCP != nil {
		b.customerProject = hcp.Spec.Platform.GCP.Project
		b.region = hcp.Spec.Platform.GCP.Region
	} else {
		b.customerProject = ""
		b.region = ""
	}
}

func (b *gcpClientBuilder) getClient(ctx context.Context) (*compute.Service, error) {
	if !b.initialized {
		return nil, errors.New("client not initialized")
	}

	return InitCustomerGCPClient(ctx)
}

// GCPPrivateServiceConnectReconciler manages PSC endpoints in customer projects
type GCPPrivateServiceConnectReconciler struct {
	client.Client
	upsert.CreateOrUpdateProvider
	gcpClientBuilder gcpClientBuilder
}

// SetupWithManager sets up the controller with the Manager.
func (r *GCPPrivateServiceConnectReconciler) SetupWithManager(mgr ctrl.Manager) error {
	_, err := ctrl.NewControllerManagedBy(mgr).
		For(&hyperv1.GCPPrivateServiceConnect{}).
		WithOptions(controller.Options{
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](3*time.Second, 30*time.Second),
			MaxConcurrentReconciles: 10,
		}).
		Watches(&hyperv1.HostedControlPlane{}, handler.Funcs{UpdateFunc: r.enqueueOnAccessOrResourceLabelsChange(mgr.GetLogger())}).
		// The console and downloads Routes are created by the console-operator
		// (they carry no owner references) and hold the hostnames this
		// controller publishes through the ExternalName services; without a
		// watch, a newly created Route only converges on the periodic requeue.
		// The controller is only set up on clusters with the Route CRD
		// (see setupPrivatePlatformControllers).
		Watches(&routev1.Route{}, handler.Funcs{
			CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				r.enqueueOnConsoleRouteChange(ctx, e.Object, q)
			},
			UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				r.enqueueOnConsoleRouteChange(ctx, e.ObjectNew, q)
			},
		}).
		Build(r)
	if err != nil {
		return fmt.Errorf("failed setting up with a controller manager: %w", err)
	}
	r.Client = mgr.GetClient()

	return nil
}

// enqueueOnConsoleRouteChange enqueues the GCPPrivateServiceConnect resources
// in a console or downloads Route's namespace. Other Routes are ignored: the
// api and oauth hostnames come from immutable strategy fields and are already
// covered by the HostedControlPlane watch.
func (r *GCPPrivateServiceConnectReconciler) enqueueOnConsoleRouteChange(ctx context.Context, route client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if !manifests.IsConsoleOperandRoute(route.GetName()) {
		return
	}
	gcpPrivateServiceConnectList := &hyperv1.GCPPrivateServiceConnectList{}
	if err := r.List(ctx, gcpPrivateServiceConnectList, client.InNamespace(route.GetNamespace())); err != nil {
		ctrl.Log.Error(err, "enqueueOnConsoleRouteChange: cannot list gcpprivateserviceconnects", "namespace", route.GetNamespace())
		return
	}
	for i := range gcpPrivateServiceConnectList.Items {
		q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&gcpPrivateServiceConnectList.Items[i])})
	}
}

func (r *GCPPrivateServiceConnectReconciler) enqueueOnAccessOrResourceLabelsChange(logger logr.Logger) func(context.Context, event.UpdateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	return func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		newHCP, isOk := e.ObjectNew.(*hyperv1.HostedControlPlane)
		if !isOk {
			logger.Info("WARNING: enqueueOnAccessOrResourceLabelsChange: new resource is not of type HostedControlPlane")
			return
		}
		oldHCP, isOk := e.ObjectOld.(*hyperv1.HostedControlPlane)
		if !isOk {
			logger.Info("WARNING: enqueueOnAccessOrResourceLabelsChange: old resource is not of type HostedControlPlane")
			return
		}
		if newHCP.Spec.Platform.GCP != nil && oldHCP.Spec.Platform.GCP != nil &&
			(newHCP.Spec.Platform.GCP.EndpointAccess != oldHCP.Spec.Platform.GCP.EndpointAccess ||
				!equality.Semantic.DeepEqual(newHCP.Spec.Platform.GCP.ResourceLabels, oldHCP.Spec.Platform.GCP.ResourceLabels)) {
			r.enqueueNamespace(context.Background(), logger, newHCP.Namespace, q)
			return
		}
		// The console and downloads hostnames follow the shared console
		// placement gate, reported as the ValidConsoleConfiguration condition:
		// reconcile the ExternalName services when it transitions, so the DNS
		// records appear or are cleaned up without waiting for the periodic
		// requeue.
		if !equality.Semantic.DeepEqual(
			meta.FindStatusCondition(newHCP.Status.Conditions, string(hyperv1.ValidConsoleConfiguration)),
			meta.FindStatusCondition(oldHCP.Status.Conditions, string(hyperv1.ValidConsoleConfiguration)),
		) {
			r.enqueueNamespace(context.Background(), logger, newHCP.Namespace, q)
		}
	}
}

// enqueueNamespace enqueues every GCPPrivateServiceConnect resource in the
// namespace (the customer-side controller keeps a 1:1 mapping between HCP and
// GCPPrivateServiceConnect, so this resolves to at most one request).
func (r *GCPPrivateServiceConnectReconciler) enqueueNamespace(ctx context.Context, logger logr.Logger, namespace string, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	gcpPrivateServiceConnectList := &hyperv1.GCPPrivateServiceConnectList{}
	if err := r.List(ctx, gcpPrivateServiceConnectList, client.InNamespace(namespace)); err != nil {
		logger.Error(err, "enqueueNamespace: cannot list gcpprivateserviceconnects", "namespace", namespace)
		return
	}
	for i := range gcpPrivateServiceConnectList.Items {
		q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&gcpPrivateServiceConnectList.Items[i])})
	}
}

// Reconcile implements the main reconciliation logic for PSC endpoints
func (r *GCPPrivateServiceConnectReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.Log.WithName("gcp-psc-endpoint-controller").WithValues("gcpprivateserviceconnect", req.NamespacedName)

	// 1. Fetch GCPPrivateServiceConnect CR
	obj := &hyperv1.GCPPrivateServiceConnect{}
	if err := r.Get(ctx, req.NamespacedName, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get GCPPrivateServiceConnect: %w", err)
	}

	// Don't change the cached object
	gcpPSC := obj.DeepCopy()

	// 2. Handle deletion
	if !gcpPSC.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(gcpPSC, pscEndpointFinalizer) {
			// If we previously removed our finalizer, don't delete again and return early
			return ctrl.Result{}, nil
		}

		// Try to initialize client builder for deletion if not already done.
		// This handles the case where the controller restarts during deletion -
		// the in-memory client builder state is lost, so we need to reinitialize from HCP.
		if !r.gcpClientBuilder.initialized {
			if hcp, err := r.getHostedControlPlane(ctx, gcpPSC); err == nil {
				r.gcpClientBuilder.initializeWithHCP(hcp)
			} else {
				log.V(1).Info("Could not initialize client builder during deletion, HCP may be deleted", "error", err)
			}
		}

		// Attempt cleanup using client builder (following AWS pattern)
		customerGCPClient, err := r.gcpClientBuilder.getClient(ctx)
		if err != nil {
			log.Error(err, "failed to get GCP client, skipping PSC endpoint cleanup")
		} else {
			completed, err := r.reconcileDelete(ctx, gcpPSC, customerGCPClient, log)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete resource: %w", err)
			}
			if !completed {
				return ctrl.Result{RequeueAfter: pscEndpointDeletionRequeueDuration}, nil
			}
		}

		// Always remove finalizer regardless of cleanup success (following AWS pattern)
		if controllerutil.ContainsFinalizer(gcpPSC, pscEndpointFinalizer) {
			controllerutil.RemoveFinalizer(gcpPSC, pscEndpointFinalizer)
			if err := r.Update(ctx, gcpPSC); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
			}
		}
		return ctrl.Result{}, nil
	}

	// 3. Add finalizer only if WIF token is accessible
	// The token is created by the token minter after credential secrets are ready.
	// If we add the finalizer before the token exists, cleanup on deletion will fail.
	if !controllerutil.ContainsFinalizer(gcpPSC, pscEndpointFinalizer) {
		if !isWIFTokenAccessible() {
			log.Info("WIF token not yet accessible, waiting before adding finalizer")
			return ctrl.Result{RequeueAfter: time.Second * 30}, nil
		}
		controllerutil.AddFinalizer(gcpPSC, pscEndpointFinalizer)
		return ctrl.Result{}, r.Update(ctx, gcpPSC)
	}

	// 4. Find the hosted control plane (for normal reconciliation)
	hcp, err := r.getHostedControlPlane(ctx, gcpPSC)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get HostedControlPlane: %w", err)
	}

	// 5. Check if reconciliation is paused (following AWS pattern)
	if isPaused, duration := reconcilerpolicy.IsReconciliationPaused(log, hcp.Spec.PausedUntil); isPaused {
		log.Info("Reconciliation paused", "pausedUntil", *hcp.Spec.PausedUntil)
		return ctrl.Result{RequeueAfter: duration}, nil
	}

	// 6. Initialize client builder with HCP configuration
	r.gcpClientBuilder.initializeWithHCP(hcp)

	// 7. Wait for Service Attachment to be ready
	if !r.isServiceAttachmentReady(gcpPSC) {
		log.Info("Waiting for Service Attachment to be ready")
		return ctrl.Result{RequeueAfter: time.Second * 30}, nil
	}

	// 8. Get customer GCP client using client builder
	customerGCPClient, err := r.gcpClientBuilder.getClient(ctx)
	if err != nil {
		log.Error(err, "failed to create customer GCP client")
		return ctrl.Result{RequeueAfter: time.Minute * 5}, nil
	}

	// Extract project and region from client builder
	customerProject := r.gcpClientBuilder.customerProject
	region := r.gcpClientBuilder.region

	desiredLabels := gcputil.ResourceLabels(hcp)
	previouslyManagedLabelKeys := gcputil.ManagedResourceLabelKeys(gcpPSC.Annotations, managedPSCResourceLabelKeysAnnotation)

	// 9. Ensure IP address is reserved
	result, addressLabelsReconciled, err := r.ensureIPAddress(ctx, gcpPSC, hcp, customerGCPClient, customerProject, region, desiredLabels, previouslyManagedLabelKeys, log)
	if err != nil || !result.IsZero() {
		return result, err
	}

	// 10. Reconcile PSC Endpoint
	result, endpointLabelsReconciled, err := r.reconcilePSCEndpoint(ctx, gcpPSC, hcp, customerGCPClient, customerProject, region, desiredLabels, previouslyManagedLabelKeys, log)
	if err != nil || !result.IsZero() {
		return result, err
	}
	labelsReconciled := addressLabelsReconciled && endpointLabelsReconciled
	if labelsReconciled {
		if err := gcputil.UpdateManagedResourceLabelKeys(ctx, r.Client, gcpPSC, managedPSCResourceLabelKeysAnnotation, desiredLabels); err != nil {
			return ctrl.Result{}, fmt.Errorf("update managed PSC resource label keys: %w", err)
		}
	}

	// 11. Reconcile DNS zones and records (after PSC endpoint is available)
	if result, err := r.reconcileDNS(ctx, gcpPSC, hcp, log); err != nil || !result.IsZero() {
		return result, err
	}

	// 12. Reconcile external-dns services for private clusters with external names
	if result, err := r.reconcileExternalServices(ctx, gcpPSC, hcp, log); err != nil || !result.IsZero() {
		return result, err
	}
	if !labelsReconciled {
		return ctrl.Result{RequeueAfter: labelReconciliationRequeueInterval}, nil
	}

	// 13. Requeue for drift detection - periodically check GCP resources for out-of-band changes
	return ctrl.Result{RequeueAfter: driftDetectionRequeueInterval}, nil
}

// reconcileDNS reconciles DNS zones and records after PSC endpoint is available
func (r *GCPPrivateServiceConnectReconciler) reconcileDNS(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, hcp *hyperv1.HostedControlPlane, log logr.Logger) (ctrl.Result, error) {
	// Add nil safety checks
	if hcp == nil || hcp.Spec.Platform.GCP == nil {
		log.Info("Invalid HCP configuration for DNS reconciliation")
		return ctrl.Result{}, nil
	}

	// Ensure PSC endpoint is available before creating DNS records
	endpointAvailable := false
	for _, condition := range gcpPSC.Status.Conditions {
		if condition.Type == string(hyperv1.GCPEndpointAvailable) && condition.Status == metav1.ConditionTrue {
			endpointAvailable = true
			break
		}
	}

	if !endpointAvailable {
		log.Info("PSC endpoint not available yet, skipping DNS reconciliation")
		return ctrl.Result{}, nil
	}

	if gcpPSC.Status.EndpointIP == "" {
		log.Info("PSC endpoint IP not available yet, skipping DNS reconciliation")
		return ctrl.Result{}, nil
	}

	log.Info("Reconciling DNS zones and records", "endpointIP", gcpPSC.Status.EndpointIP)

	// Save current status for comparison
	patch := client.MergeFrom(gcpPSC.DeepCopy())

	// Call the existing ReconcileDNS function from dns.go
	dnsResult, err := ReconcileDNS(ctx, hcp, gcpPSC.Status.EndpointIP)
	if err != nil {
		log.Error(err, "Failed to reconcile DNS zones and records")

		// Set GCPDNSAvailable condition to False
		meta.SetStatusCondition(&gcpPSC.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.GCPDNSAvailable),
			Status:             metav1.ConditionFalse,
			Reason:             hyperv1.GCPErrorReason,
			Message:            fmt.Sprintf("DNS reconciliation failed: %s", err.Error()),
			LastTransitionTime: metav1.Now(),
		})

		if statusErr := r.Status().Patch(ctx, gcpPSC, patch); statusErr != nil {
			log.Error(statusErr, "failed to update DNS condition after error")
		}

		return ctrl.Result{RequeueAfter: time.Minute * 2}, nil
	}

	// Update status fields with DNS information
	gcpPSC.Status.DNSZones = []hyperv1.DNSZoneStatus{
		{
			Name:    dnsResult.HypershiftLocalZone.Name,
			Records: dnsResult.HypershiftLocalCreatedRecords,
		},
		{
			Name:    dnsResult.PublicIngressZone.Name,
			Records: dnsResult.PublicIngressCreatedRecords,
		},
		{
			Name:    dnsResult.PrivateIngressZone.Name,
			Records: dnsResult.PrivateIngressCreatedRecords,
		},
	}

	// Create DNSEndpoint for NS delegation to region DNS zone
	// This is a best-effort operation - any failure is logged but doesn't fail the reconciliation
	if len(dnsResult.PublicIngressNSRecords) > 0 {
		log.Info("Creating DNSEndpoint for ingress zone delegation",
			"dnsName", dnsResult.IngressDNSName,
			"nameservers", dnsResult.PublicIngressNSRecords)

		if err := r.reconcileDNSEndpoint(ctx, hcp, dnsResult.IngressDNSName, dnsResult.PublicIngressNSRecords); err != nil {
			// Log the error but don't fail reconciliation
			// DNSEndpoint creation can fail for various reasons (CRD missing, validation webhook,
			// permissions, network issues, etc.) and shouldn't break PSC reconciliation
			log.Info("DNSEndpoint creation failed, will retry on next reconciliation",
				"error", err.Error())
		} else {
			log.Info("DNSEndpoint created successfully for ingress delegation")
		}
	}

	// Set GCPDNSAvailable condition to True
	meta.SetStatusCondition(&gcpPSC.Status.Conditions, metav1.Condition{
		Type:               string(hyperv1.GCPDNSAvailable),
		Status:             metav1.ConditionTrue,
		Reason:             hyperv1.GCPSuccessReason,
		Message:            "DNS zones and records successfully created",
		LastTransitionTime: metav1.Now(),
	})

	// Report the outcome of the opt-in ACME challenge CNAME when a delegation
	// target is configured, so a cluster owner who set one can see why no
	// record was published. A failure is logged and reported, never returned:
	// the optional delegation record must not affect GCPDNSAvailable.
	if dnsResult.ACMECNAME.Error != nil {
		log.Error(dnsResult.ACMECNAME.Error, "failed to reconcile the ACME challenge delegation record; continuing")
	}
	reconcileACMECNAMECondition(gcpPSC, dnsResult.ACMECNAME)

	// Update status with DNS information
	if err := r.Status().Patch(ctx, gcpPSC, patch); err != nil {
		log.Error(err, "failed to update status with DNS information")
		return ctrl.Result{}, err
	}

	log.Info("DNS reconciliation completed successfully", "zones", len(gcpPSC.Status.DNSZones))
	return ctrl.Result{}, nil
}

// reconcileACMECNAMECondition reports the outcome of the opt-in ACME challenge
// CNAME reconciliation. The condition is only maintained when a delegation
// target is configured (spec.platform.gcp.delegation.acmeChallengeTarget);
// without one there is nothing to report. A publish or cleanup failure is
// reported as False/GCPError rather than as a reconcile error, so the
// optional feature cannot take DNS down.
func reconcileACMECNAMECondition(gcpPSC *hyperv1.GCPPrivateServiceConnect, outcome ACMECNAMEOutcome) {
	if outcome.Target == "" {
		return
	}

	condition := metav1.Condition{
		Type:               string(hyperv1.GCPACMECNAMEAvailable),
		LastTransitionTime: metav1.Now(),
	}
	switch {
	case outcome.Error != nil:
		condition.Status = metav1.ConditionFalse
		condition.Reason = hyperv1.GCPErrorReason
		condition.Message = outcome.Error.Error()
	case outcome.RecordName != "":
		condition.Status = metav1.ConditionTrue
		condition.Reason = hyperv1.GCPSuccessReason
		condition.Message = fmt.Sprintf("ACME challenge CNAME %s points at %s", outcome.RecordName, outcome.Target)
	case outcome.SkipReason != "":
		condition.Status = metav1.ConditionFalse
		condition.Reason = outcome.SkipReason
		condition.Message = outcome.Message
	default:
		return
	}
	meta.SetStatusCondition(&gcpPSC.Status.Conditions, condition)
}

// cleanupDNS cleans up DNS zones and DNSEndpoint using zone names stored in PSC status
func (r *GCPPrivateServiceConnectReconciler) cleanupDNS(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect) error {
	log := ctrl.LoggerFrom(ctx)

	// Clean up DNSEndpoint first (even if we don't have zone info)
	hcp, err := r.getHostedControlPlane(ctx, gcpPSC)
	if err == nil {
		// Delete DNSEndpoint if it exists
		dnsEndpoint := &unstructured.Unstructured{}
		dnsEndpoint.SetGroupVersionKind(dnsEndpointGVK)
		dnsEndpoint.SetName(dnsEndpointName(hcp.Name))
		dnsEndpoint.SetNamespace(hcp.Namespace)

		if err := r.Client.Delete(ctx, dnsEndpoint); err != nil && !apierrors.IsNotFound(err) {
			log.Error(err, "Failed to delete DNSEndpoint during cleanup")
			// Don't fail cleanup just because DNSEndpoint deletion failed
		} else if err == nil {
			log.Info("Deleted DNSEndpoint during cleanup", "name", dnsEndpoint.GetName())
		}
	}

	// Check if we have zone information in status
	if len(gcpPSC.Status.DNSZones) == 0 {
		return nil // No DNS zones to clean up
	}

	// Check if we have the customer project for cleanup
	if !r.gcpClientBuilder.initialized || r.gcpClientBuilder.customerProject == "" {
		return nil // Cannot clean up without project information
	}

	customerProject := r.gcpClientBuilder.customerProject

	// Create DNS client for cleanup operations
	svc, err := newDNSClient(ctx)
	if err != nil {
		return fmt.Errorf("failed to create DNS client for cleanup: %w", err)
	}

	// Delete all zones (they are always managed by the operator)
	var errs []error
	for _, zoneStatus := range gcpPSC.Status.DNSZones {
		if zoneStatus.Name == "" {
			continue // Skip empty zone names
		}

		if err := deleteZone(ctx, svc, customerProject, zoneStatus.Name); err != nil {
			errs = append(errs, fmt.Errorf("failed to delete DNS zone %s: %w", zoneStatus.Name, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("DNS zone cleanup errors: %v", errs)
	}

	return nil
}

// reconcileExternalServices creates external-dns services for private clusters with external names
// This enables external-dns to create DNS records for private PSC endpoints with custom hostnames
//
// The console and downloads services carry the platform hostnames (see
// hcpExternalNamesGCP) so the platform records stay published and stable
// regardless of any custom hostname on the console Routes: the platform
// hostname is the CNAME target for customer names.
func (r *GCPPrivateServiceConnectReconciler) reconcileExternalServices(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, hcp *hyperv1.HostedControlPlane, log logr.Logger) (ctrl.Result, error) { //nolint:unparam // result kept for interface/API consistency
	externalNames, err := r.hcpExternalNamesGCP(ctx, hcp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to resolve external names: %w", err)
	}
	if isPublic := netutil.IsPublicHCP(hcp); !isPublic && len(externalNames) > 0 {
		// Only if not public and external names are configured, create services of type ExternalName so external-dns
		// can create records for them. Each service may carry several comma-separated
		// hostnames (the platform hostname plus the Route host when a custom
		// hostname is active); external-dns splits the annotation on commas and
		// creates a record per hostname.
		var errs []error
		for svcType, hostNames := range externalNames {
			var svc *corev1.Service
			switch svcType {
			case "api":
				svc = cpomanifests.KubeAPIServerExternalPrivateService(hcp.Namespace)
			case "oauth":
				svc = cpomanifests.OauthServerExternalPrivateService(hcp.Namespace)
			case "console":
				svc = cpomanifests.ConsoleExternalPrivateService(hcp.Namespace)
			case "downloads":
				svc = cpomanifests.DownloadsExternalPrivateService(hcp.Namespace)
			}
			if _, err := r.CreateOrUpdate(ctx, r, svc, func() error {
				log.Info("Reconciling external name service for GCP PSC", "service", svc.Name, "hostNames", hostNames)
				return reconcileExternalServiceGCP(svc, hcp, hostNames, gcpPSC.Status.EndpointIP)
			}); err != nil {
				errs = append(errs, fmt.Errorf("failed to reconcile %s external service: %w", svcType, err))
			}
		}
		if len(errs) > 0 {
			return ctrl.Result{}, fmt.Errorf("failed to create external services for private PSC endpoints: %w", utilerrors.NewAggregate(errs))
		}
		// Unlike the api and oauth hostnames (immutable strategy fields),
		// console placement can be turned off day 2: remove the console and
		// downloads external services when the placement gate no longer
		// reports them.
		for _, name := range manifests.ConsoleOperandRouteNames() {
			if _, ok := externalNames[name]; ok {
				continue
			}
			var staleSvc *corev1.Service
			switch name {
			case manifests.ConsoleRouteName:
				staleSvc = cpomanifests.ConsoleExternalPrivateService(hcp.Namespace)
			case manifests.DownloadsRouteName:
				staleSvc = cpomanifests.DownloadsExternalPrivateService(hcp.Namespace)
			}
			if _, err := k8sutil.DeleteIfNeeded(ctx, r, staleSvc); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete %s external service: %w", name, err)
			}
		}
	} else {
		// If the cluster is public, ensure that any ExternalName services are removed
		privateExternalServices := &corev1.ServiceList{}
		if err := r.List(ctx, privateExternalServices, client.HasLabels{externalPrivateServiceLabelGCP}); err != nil {
			return ctrl.Result{}, fmt.Errorf("cannot list private external services: %w", err)
		}
		if len(privateExternalServices.Items) > 0 {
			log.Info("Removing private external services for GCP PSC", "count", len(privateExternalServices.Items))
			var errs []error
			for i := range privateExternalServices.Items {
				svc := &privateExternalServices.Items[i]
				if err := r.Delete(ctx, svc); err != nil {
					errs = append(errs, fmt.Errorf("failed to delete private external service %s: %w", svc.Name, err))
				}
			}
			if len(errs) > 0 {
				return ctrl.Result{}, utilerrors.NewAggregate(errs)
			}
		}
	}

	return ctrl.Result{}, nil
}

// hcpExternalNamesGCP extracts external hostnames from HCP configuration for GCP.
// It returns, per service type, the ordered list of hostnames the ExternalName
// service must publish (platform hostname first, then the Route host when a
// custom hostname is active).
//
// The platform-hostname invariant: the platform default console and downloads
// hostnames must remain published and stable regardless of custom hostnames,
// because they are the CNAME target for customer names. The console and
// downloads entries are therefore sourced from CPO's own hostname resolution
// (spec.console.hostname or the api→console derivation), never from the
// Route's spec.host: a custom hostname on the Route supplements the platform
// record, it must never replace it. The Route host continues to serve the
// effective (possibly custom) hostname for traffic, and is appended as an
// additional record when it differs so both names resolve on the private
// path.
func (r *GCPPrivateServiceConnectReconciler) hcpExternalNamesGCP(ctx context.Context, hcp *hyperv1.HostedControlPlane) (map[string][]string, error) {
	result := map[string][]string{}
	apiStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.APIServer)
	if apiStrategy != nil && apiStrategy.Type == hyperv1.Route && apiStrategy.Route != nil && apiStrategy.Route.Hostname != "" {
		result["api"] = []string{apiStrategy.Route.Hostname}
	}

	oauthStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.OAuthServer)
	if oauthStrategy != nil && oauthStrategy.Type == hyperv1.Route && oauthStrategy.Route != nil && oauthStrategy.Route.Hostname != "" {
		result["oauth"] = []string{oauthStrategy.Route.Hostname}
	}

	// The console and downloads hostnames follow the shared console placement
	// gate, whose result the CPO reports in the ValidConsoleConfiguration
	// condition (True only when the console-operator runs as a control-plane
	// component). external-dns ignores the private-labeled Routes, so these
	// ExternalName services are what produce the DNS records on private
	// clusters. Routes the operator has not created yet produce no entries and
	// no error; the periodic requeues pick them up.
	if meta.IsStatusConditionTrue(hcp.Status.Conditions, string(hyperv1.ValidConsoleConfiguration)) {
		// The platform hostnames come from CPO's own resolution. The gate
		// being True implies they resolve, so an unresolvable hostname here is
		// a transient inconsistency (the condition is recomputed on the next
		// HCP reconcile); skip the entries rather than error.
		consoleHostname, err := consoleoperator.ResolveConsoleHostname(hcp)
		if err != nil || consoleHostname == "" {
			return result, nil
		}
		platformHostnames := map[string]string{
			manifests.ConsoleRouteName:   consoleHostname,
			manifests.DownloadsRouteName: consoleoperator.ResolveDownloadsHostname(hcp, consoleHostname),
		}
		for _, name := range manifests.ConsoleOperandRouteNames() {
			route := &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: hcp.Namespace},
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("failed to get the %s route: %w", name, err)
			}
			// The platform hostname is always published; the Route host is
			// appended as a second record only when a custom hostname is
			// active (non-empty and different from the platform name).
			hosts := []string{platformHostnames[name]}
			if routeHost := strings.TrimSuffix(route.Spec.Host, "."); routeHost != "" && !strings.EqualFold(routeHost, platformHostnames[name]) {
				hosts = append(hosts, routeHost)
			}
			result[name] = hosts
		}
	}
	return result, nil
}

// reconcileExternalServiceGCP configures external service for GCP PSC endpoint integration.
//
// hostNames is the ordered list of hostnames the service must publish
// (platform hostname first, then the Route host when a custom hostname is
// active); they are joined into the external-dns hostname annotation, which
// external-dns splits on commas to create one record per hostname. The
// platform hostname must always be present and stable: it is the CNAME
// target for customer names, so a custom hostname on the console Route may
// only add a record, never replace the platform one.
func reconcileExternalServiceGCP(svc *corev1.Service, hcp *hyperv1.HostedControlPlane, hostNames []string, targetIP string) error {
	ownerRef := config.OwnerRefFrom(hcp)
	ownerRef.ApplyTo(svc)
	if svc.Labels == nil {
		svc.Labels = map[string]string{}
	}
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}
	svc.Labels[externalPrivateServiceLabelGCP] = "true"
	// external-dns splits the annotation value on commas and creates a record
	// for each hostname, all pointing at the PSC endpoint IP.
	svc.Annotations[hyperv1.ExternalDNSHostnameAnnotation] = strings.Join(hostNames, ",")

	// For GCP PSC, we point external-dns to the PSC endpoint IP
	// external-dns will create A records pointing to this IP
	svc.Spec.Type = corev1.ServiceTypeExternalName
	svc.Spec.ExternalName = targetIP
	svc.Spec.Ports = []corev1.ServicePort{
		{
			Name:     "https",
			Port:     443,
			Protocol: corev1.ProtocolTCP,
		},
	}

	return nil
}

// isServiceAttachmentReady checks if the management-side Service Attachment is ready
func (r *GCPPrivateServiceConnectReconciler) isServiceAttachmentReady(gcpPSC *hyperv1.GCPPrivateServiceConnect) bool {
	// Check if management-side has populated both ServiceAttachmentURI and ServiceAttachmentName.
	// Both are required: URI for the PSC endpoint target, Name for constructing GCP resource names.
	if gcpPSC.Status.ServiceAttachmentURI == "" || gcpPSC.Status.ServiceAttachmentName == "" {
		return false
	}

	// Check if GCPServiceAttachmentAvailable condition is True
	for _, condition := range gcpPSC.Status.Conditions {
		if condition.Type == string(hyperv1.GCPServiceAttachmentAvailable) {
			return condition.Status == metav1.ConditionTrue
		}
	}

	return false
}

// ensureIPAddress reserves a static IP address for the PSC endpoint
func (r *GCPPrivateServiceConnectReconciler) ensureIPAddress(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, hcp *hyperv1.HostedControlPlane, customerGCPClient *compute.Service, customerProject, region string, desiredLabels map[string]string, previouslyManagedLabelKeys map[string]struct{}, log logr.Logger) (ctrl.Result, bool, error) {
	// Check if IP already allocated and recorded in status
	if gcpPSC.Status.EndpointIP != "" {
		// Verify IP still exists in GCP
		if exists, err := r.verifyIPExists(ctx, gcpPSC, customerGCPClient, customerProject, region); err != nil {
			return ctrl.Result{}, true, err
		} else if exists {
			ipName := r.constructIPAddressName(gcpPSC)
			if err := reconcileAddressLabels(ctx, customerGCPClient, customerProject, region, ipName, desiredLabels, previouslyManagedLabelKeys); err != nil {
				log.Error(err, "failed to reconcile labels on existing IP address; continuing PSC reconciliation")
				return ctrl.Result{}, false, nil
			}
			return ctrl.Result{}, true, nil // IP ready
		}
		// IP was deleted, need to allocate new one
		log.Info("Previously allocated IP no longer exists, allocating new one")
	}

	pscSubnet := string(hcp.Spec.Platform.GCP.NetworkConfig.PrivateServiceConnectSubnet.Name)
	if pscSubnet == "" {
		return ctrl.Result{}, true, fmt.Errorf("PrivateServiceConnectSubnet not specified in HostedControlPlane")
	}

	// Reserve static internal IP
	ipName := r.constructIPAddressName(gcpPSC)

	// First check if IP address already exists in GCP (make operation idempotent)
	getCtx, getCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer getCancel()
	existingAddress, err := customerGCPClient.Addresses.Get(customerProject, region, ipName).Context(getCtx).Do()
	if err != nil && !isNotFoundError(err) {
		return ctrl.Result{}, true, fmt.Errorf("failed to check existing IP address: %w", err)
	}

	if existingAddress != nil {
		// IP already exists, update status and reconcile labels
		log.Info("IP address already exists, updating status", "name", ipName, "ip", existingAddress.Address)
		patch := client.MergeFrom(gcpPSC.DeepCopy())
		gcpPSC.Status.EndpointIP = existingAddress.Address
		if err := r.Status().Patch(ctx, gcpPSC, patch); err != nil {
			return ctrl.Result{}, true, fmt.Errorf("failed to update EndpointIP with existing address: %w", err)
		}
		if err := reconcileAddressLabels(ctx, customerGCPClient, customerProject, region, ipName, desiredLabels, previouslyManagedLabelKeys); err != nil {
			log.Error(err, "failed to reconcile labels on existing IP address; continuing PSC reconciliation")
			return ctrl.Result{}, false, nil
		}
		return ctrl.Result{}, true, nil
	}

	// IP doesn't exist, create it
	ipAddress := &compute.Address{
		Name:        ipName,
		Description: fmt.Sprintf("PSC endpoint IP for HyperShift cluster %s", gcpPSC.Name),
		AddressType: "INTERNAL",
		Subnetwork:  r.constructSubnetURL(pscSubnet, customerProject, region),
		Labels:      desiredLabels,
		// Purpose not set for subnetwork addresses - PSC purpose is implicit when used with ForwardingRule
	}

	log.Info("Reserving new IP address for PSC endpoint", "name", ipName, "subnet", pscSubnet)
	insertCtx, insertCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer insertCancel()
	op, err := customerGCPClient.Addresses.Insert(customerProject, region, ipAddress).Context(insertCtx).Do()
	if err != nil {
		result, err := r.handleGCPError(ctx, gcpPSC, "IPReservationFailed", err)
		return result, true, err
	}

	// GCP operations can be PENDING, RUNNING, or DONE
	if op.Status != "DONE" {
		log.Info("IP reservation in progress", "operation", op.Name, "status", op.Status)
		return ctrl.Result{RequeueAfter: time.Second * 15}, true, nil
	}
	// DONE doesn't guarantee success - check for operation errors
	if op.Error != nil {
		return ctrl.Result{}, true, fmt.Errorf("IP reservation failed: %v", op.Error.Errors)
	}

	// Get the allocated IP address
	fetchCtx, fetchCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer fetchCancel()
	allocatedAddress, err := customerGCPClient.Addresses.Get(customerProject, region, ipName).Context(fetchCtx).Do()
	if err != nil {
		return ctrl.Result{}, true, fmt.Errorf("failed to get allocated IP: %w", err)
	}

	// Update status with allocated IP
	patch := client.MergeFrom(gcpPSC.DeepCopy())
	gcpPSC.Status.EndpointIP = allocatedAddress.Address
	if err := r.Status().Patch(ctx, gcpPSC, patch); err != nil {
		return ctrl.Result{}, true, fmt.Errorf("failed to update EndpointIP: %w", err)
	}

	log.Info("Successfully reserved IP address", "ip", allocatedAddress.Address)
	return ctrl.Result{}, true, nil
}

// verifyIPExists checks if the IP address still exists in GCP
func (r *GCPPrivateServiceConnectReconciler) verifyIPExists(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, customerGCPClient *compute.Service, customerProject, region string) (bool, error) {
	ipName := r.constructIPAddressName(gcpPSC)
	apiCtx, cancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer cancel()
	_, err := customerGCPClient.Addresses.Get(customerProject, region, ipName).Context(apiCtx).Do()
	if err != nil {
		if isNotFoundError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// reconcilePSCEndpoint creates or updates the PSC endpoint
func (r *GCPPrivateServiceConnectReconciler) reconcilePSCEndpoint(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, hcp *hyperv1.HostedControlPlane, customerGCPClient *compute.Service, customerProject, region string, desiredLabels map[string]string, previouslyManagedLabelKeys map[string]struct{}, log logr.Logger) (ctrl.Result, bool, error) {
	endpointName := r.constructEndpointName(gcpPSC)

	// Check if endpoint already exists
	getCtx, getCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer getCancel()
	existingEndpoint, err := customerGCPClient.ForwardingRules.Get(customerProject, region, endpointName).Context(getCtx).Do()
	if err != nil && !isNotFoundError(err) {
		return ctrl.Result{}, true, fmt.Errorf("failed to check existing PSC endpoint: %w", err)
	}

	if existingEndpoint != nil {
		if result, err := r.updateStatusFromEndpoint(ctx, gcpPSC, existingEndpoint); err != nil || !result.IsZero() {
			return result, true, err
		}
		if err := reconcileForwardingRuleLabels(ctx, customerGCPClient, customerProject, region, endpointName, existingEndpoint.LabelFingerprint, existingEndpoint.Labels, desiredLabels, previouslyManagedLabelKeys); err != nil {
			log.Error(err, "failed to reconcile labels on existing PSC endpoint; continuing PSC reconciliation")
			return ctrl.Result{}, false, nil
		}
		return ctrl.Result{}, true, nil
	}

	// Create new PSC endpoint
	ipName := r.constructIPAddressName(gcpPSC)
	endpoint := &compute.ForwardingRule{
		Name:        endpointName,
		Description: fmt.Sprintf("PSC endpoint for HyperShift cluster %s", gcpPSC.Name),
		Network:     r.constructNetworkURL(string(hcp.Spec.Platform.GCP.NetworkConfig.Network.Name), customerProject),
		Subnetwork:  r.constructSubnetURL(string(hcp.Spec.Platform.GCP.NetworkConfig.PrivateServiceConnectSubnet.Name), customerProject, region),
		Target:      gcpPSC.Status.ServiceAttachmentURI,                     // From management-side
		IPAddress:   r.constructAddressURL(ipName, customerProject, region), // Reserved IP resource URL
		// Labels are not allowed on PSC ForwardingRule insert; applied via setLabels after creation.
		// LoadBalancingScheme not set for PSC endpoints - it's implicit and setting it causes API errors
	}

	log.Info("Creating PSC endpoint", "name", endpointName, "serviceAttachment", gcpPSC.Status.ServiceAttachmentURI)
	insertCtx, insertCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer insertCancel()
	op, err := customerGCPClient.ForwardingRules.Insert(customerProject, region, endpoint).Context(insertCtx).Do()
	if err != nil {
		result, err := r.handleGCPError(ctx, gcpPSC, "PSCEndpointCreationFailed", err)
		return result, true, err
	}

	// GCP operations can be PENDING, RUNNING, or DONE
	if op.Status != "DONE" {
		log.Info("PSC endpoint creation in progress", "operation", op.Name, "status", op.Status)
		return ctrl.Result{RequeueAfter: time.Second * 30}, true, nil
	}
	// DONE doesn't guarantee success - check for operation errors
	if op.Error != nil {
		result, err := r.handleGCPError(ctx, gcpPSC, "PSCEndpointCreationFailed", fmt.Errorf("operation failed: %v", op.Error.Errors))
		return result, true, err
	}

	// Fetch the newly created endpoint to update status and apply labels
	log.Info("PSC endpoint created, fetching to update status", "name", endpointName)
	fetchCtx, fetchCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer fetchCancel()
	createdEndpoint, err := customerGCPClient.ForwardingRules.Get(customerProject, region, endpointName).Context(fetchCtx).Do()
	if err != nil {
		// Endpoint was created but we couldn't fetch it - requeue to retry
		log.Error(err, "failed to fetch newly created endpoint, will retry")
		return ctrl.Result{RequeueAfter: time.Second * 30}, true, nil
	}

	if result, err := r.updateStatusFromEndpoint(ctx, gcpPSC, createdEndpoint); err != nil || !result.IsZero() {
		return result, true, err
	}
	if err := reconcileForwardingRuleLabels(ctx, customerGCPClient, customerProject, region, endpointName, createdEndpoint.LabelFingerprint, createdEndpoint.Labels, desiredLabels, previouslyManagedLabelKeys); err != nil {
		log.Error(err, "failed to set labels on newly created PSC endpoint; continuing PSC reconciliation")
		return ctrl.Result{}, false, nil
	}

	return ctrl.Result{}, true, nil
}

// updateStatusFromEndpoint updates the CR status based on the PSC endpoint state
func (r *GCPPrivateServiceConnectReconciler) updateStatusFromEndpoint(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, endpoint *compute.ForwardingRule) (ctrl.Result, error) { //nolint:unparam // result kept for interface/API consistency
	patch := client.MergeFrom(gcpPSC.DeepCopy())

	// Update condition based on endpoint status
	now := metav1.Now()

	// Check if endpoint is ready (has IP and target)
	if endpoint.IPAddress != "" && endpoint.Target != "" {
		meta.SetStatusCondition(&gcpPSC.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.GCPEndpointAvailable),
			Status:             metav1.ConditionTrue,
			Reason:             hyperv1.GCPSuccessReason,
			Message:            "PSC endpoint is ready and accepting connections",
			LastTransitionTime: now,
		})
	} else {
		meta.SetStatusCondition(&gcpPSC.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.GCPEndpointAvailable),
			Status:             metav1.ConditionFalse,
			Reason:             hyperv1.GCPErrorReason,
			Message:            fmt.Sprintf("PSC endpoint not ready: IP=%s, Target=%s", endpoint.IPAddress, endpoint.Target),
			LastTransitionTime: now,
		})
	}

	if err := r.Status().Patch(ctx, gcpPSC, patch); err != nil {
		return ctrl.Result{}, err
	}

	// Return success - drift detection requeue is applied at the end of Reconcile
	return ctrl.Result{}, nil
}

// reconcileDelete handles cleanup when the CR is being deleted.
// For each resource: delete, check operation status/error, then verify resource is gone.
func (r *GCPPrivateServiceConnectReconciler) reconcileDelete(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, customerGCPClient *compute.Service, log logr.Logger) (bool, error) {
	customerProject := r.gcpClientBuilder.customerProject
	region := r.gcpClientBuilder.region

	// Clean up DNS zones and records using zone names from PSC status (following AWS blocking pattern)
	log.Info("Cleaning up DNS zones and records")
	if dnsErr := r.cleanupDNS(ctx, gcpPSC); dnsErr != nil {
		log.Error(dnsErr, "failed to clean up DNS zones")
		return false, fmt.Errorf("failed to clean up DNS zones: %w", dnsErr)
	}
	log.Info("DNS cleanup completed successfully")

	// Step 1: Delete PSC endpoint (ForwardingRule)
	endpointName := r.constructEndpointName(gcpPSC)

	deleteCtx, deleteCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer deleteCancel()
	endpointOp, err := customerGCPClient.ForwardingRules.Delete(customerProject, region, endpointName).Context(deleteCtx).Do()
	if err != nil {
		if !isNotFoundError(err) {
			return false, fmt.Errorf("failed to delete PSC endpoint: %w", err)
		}
		// Already deleted, continue to IP deletion
		log.Info("PSC endpoint already deleted", "name", endpointName)
	} else {
		// Check operation status - DONE doesn't guarantee success, must check Error
		if endpointOp.Status != "DONE" {
			log.Info("PSC endpoint deletion in progress", "name", endpointName, "operation", endpointOp.Name, "status", endpointOp.Status)
			return false, nil
		}
		if endpointOp.Error != nil {
			return false, fmt.Errorf("PSC endpoint deletion failed: %v", endpointOp.Error.Errors)
		}

		// Verify endpoint is actually gone
		getCtx, getCancel := context.WithTimeout(ctx, gcpAPITimeout)
		defer getCancel()
		_, err = customerGCPClient.ForwardingRules.Get(customerProject, region, endpointName).Context(getCtx).Do()
		if err == nil {
			log.Info("PSC endpoint still exists after DONE, waiting", "name", endpointName)
			return false, nil
		}
		if !isNotFoundError(err) {
			return false, fmt.Errorf("failed to verify PSC endpoint deletion: %w", err)
		}
		log.Info("PSC endpoint deleted", "name", endpointName)
	}

	// Step 2: Delete reserved IP address
	ipName := r.constructIPAddressName(gcpPSC)

	ipDeleteCtx, ipDeleteCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer ipDeleteCancel()
	ipOp, err := customerGCPClient.Addresses.Delete(customerProject, region, ipName).Context(ipDeleteCtx).Do()
	if err != nil {
		if !isNotFoundError(err) {
			return false, fmt.Errorf("failed to delete reserved IP: %w", err)
		}
		// Already deleted
		log.Info("Reserved IP address already deleted", "name", ipName)
	} else {
		// Check operation status - DONE doesn't guarantee success, must check Error
		if ipOp.Status != "DONE" {
			log.Info("IP address deletion in progress", "name", ipName, "operation", ipOp.Name, "status", ipOp.Status)
			return false, nil
		}
		if ipOp.Error != nil {
			return false, fmt.Errorf("IP address deletion failed: %v", ipOp.Error.Errors)
		}

		// Verify IP is actually gone
		ipGetCtx, ipGetCancel := context.WithTimeout(ctx, gcpAPITimeout)
		defer ipGetCancel()
		_, err = customerGCPClient.Addresses.Get(customerProject, region, ipName).Context(ipGetCtx).Do()
		if err == nil {
			log.Info("Reserved IP address still exists after DONE, waiting", "name", ipName)
			return false, nil
		}
		if !isNotFoundError(err) {
			return false, fmt.Errorf("failed to verify IP address deletion: %w", err)
		}
		log.Info("Reserved IP address deleted", "name", ipName)
	}

	return true, nil // Both resources confirmed deleted
}

// Helper functions for resource naming and URL construction

func (r *GCPPrivateServiceConnectReconciler) constructEndpointName(gcpPSC *hyperv1.GCPPrivateServiceConnect) string {
	// Use service attachment name as base - it's unique and within GCP naming limits
	return fmt.Sprintf("%s-endpoint", gcpPSC.Status.ServiceAttachmentName)
}

func (r *GCPPrivateServiceConnectReconciler) constructIPAddressName(gcpPSC *hyperv1.GCPPrivateServiceConnect) string {
	// Use service attachment name as base - it's unique and within GCP naming limits
	return fmt.Sprintf("%s-ip", gcpPSC.Status.ServiceAttachmentName)
}

func (r *GCPPrivateServiceConnectReconciler) constructNetworkURL(networkName, customerProject string) string {
	return fmt.Sprintf("projects/%s/global/networks/%s", customerProject, networkName)
}

func (r *GCPPrivateServiceConnectReconciler) constructSubnetURL(subnetName, customerProject, region string) string {
	return fmt.Sprintf("projects/%s/regions/%s/subnetworks/%s", customerProject, region, subnetName)
}

func (r *GCPPrivateServiceConnectReconciler) constructAddressURL(addressName, customerProject, region string) string {
	return fmt.Sprintf("projects/%s/regions/%s/addresses/%s", customerProject, region, addressName)
}

// reconcileForwardingRuleLabels applies the desired labels to a ForwardingRule via the setLabels API.
// GCP PSC ForwardingRules reject labels on insert, so they must be applied separately.
func reconcileForwardingRuleLabels(ctx context.Context, svc *compute.Service, project, region, name, fingerprint string, existingLabels, desiredLabels map[string]string, previouslyManagedLabelKeys map[string]struct{}) error {
	labels, err := gcputil.MergeResourceLabels(existingLabels, desiredLabels, previouslyManagedLabelKeys)
	if err != nil {
		return err
	}
	if maps.Equal(existingLabels, labels) {
		return nil
	}
	setLabelsCtx, cancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer cancel()
	req := &compute.RegionSetLabelsRequest{
		Labels:           labels,
		LabelFingerprint: fingerprint,
	}
	op, err := svc.ForwardingRules.SetLabels(project, region, name, req).Context(setLabelsCtx).Do()
	if err != nil {
		return fmt.Errorf("ForwardingRules.SetLabels: %w", err)
	}
	if err := waitForRegionalOperation(ctx, svc, project, region, op); err != nil {
		return fmt.Errorf("wait for ForwardingRules.SetLabels operation: %w", err)
	}
	return nil
}

// reconcileAddressLabels applies the desired labels to a GCP Address resource.
func reconcileAddressLabels(ctx context.Context, svc *compute.Service, project, region, name string, desiredLabels map[string]string, previouslyManagedLabelKeys map[string]struct{}) error {
	getCtx, getCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer getCancel()
	addr, err := svc.Addresses.Get(project, region, name).Context(getCtx).Do()
	if err != nil {
		return fmt.Errorf("Addresses.Get for label reconciliation: %w", err)
	}
	setCtx, setCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer setCancel()
	labels, err := gcputil.MergeResourceLabels(addr.Labels, desiredLabels, previouslyManagedLabelKeys)
	if err != nil {
		return err
	}
	if maps.Equal(addr.Labels, labels) {
		return nil
	}
	req := &compute.RegionSetLabelsRequest{
		Labels:           labels,
		LabelFingerprint: addr.LabelFingerprint,
	}
	op, err := svc.Addresses.SetLabels(project, region, name, req).Context(setCtx).Do()
	if err != nil {
		return fmt.Errorf("Addresses.SetLabels: %w", err)
	}
	if err := waitForRegionalOperation(ctx, svc, project, region, op); err != nil {
		return fmt.Errorf("wait for Addresses.SetLabels operation: %w", err)
	}
	return nil
}

// waitForRegionalOperation waits for an asynchronous regional Compute operation
// and returns its terminal error, if any. RegionOperations.Wait is best-effort,
// so a non-terminal response is retried until the operation completes or times out.
func waitForRegionalOperation(ctx context.Context, svc *compute.Service, project, region string, operation *compute.Operation) error {
	if operation == nil {
		return fmt.Errorf("operation is nil")
	}
	if operation.Error != nil {
		return fmt.Errorf("operation failed: %v", operation.Error.Errors)
	}
	if operation.Status == "DONE" {
		return nil
	}
	if operation.Name == "" {
		return fmt.Errorf("operation is not complete and has no name")
	}

	return wait.PollUntilContextTimeout(ctx, regionalOperationPollingInterval, regionalOperationTimeout, true, func(ctx context.Context) (bool, error) {
		completed, err := svc.RegionOperations.Wait(project, region, operation.Name).Context(ctx).Do()
		if err != nil {
			return false, fmt.Errorf("RegionOperations.Wait: %w", err)
		}
		if completed == nil {
			return false, fmt.Errorf("wait returned no operation")
		}
		if completed.Error != nil {
			return false, fmt.Errorf("operation failed: %v", completed.Error.Errors)
		}
		return completed.Status == "DONE", nil
	})
}

// getHostedControlPlane retrieves the HostedControlPlane from the CR's owner reference
func (r *GCPPrivateServiceConnectReconciler) getHostedControlPlane(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect) (*hyperv1.HostedControlPlane, error) {
	// Find HCP from owner reference
	for _, ownerRef := range gcpPSC.OwnerReferences {
		if ownerRef.Kind == "HostedControlPlane" && ownerRef.APIVersion == hyperv1.GroupVersion.String() {
			hcp := &hyperv1.HostedControlPlane{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: gcpPSC.Namespace, Name: ownerRef.Name}, hcp); err != nil {
				return nil, fmt.Errorf("failed to get HostedControlPlane %s: %w", ownerRef.Name, err)
			}
			return hcp, nil
		}
	}

	return nil, fmt.Errorf("no HostedControlPlane owner reference found")
}

// handleGCPError handles GCP API errors with appropriate retry logic
func (r *GCPPrivateServiceConnectReconciler) handleGCPError(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, reason string, err error) (ctrl.Result, error) {
	log, logErr := logr.FromContext(ctx)
	if logErr != nil {
		return ctrl.Result{}, fmt.Errorf("logger not found: %w", logErr)
	}

	var requeueAfter time.Duration
	var message string

	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		switch googleErr.Code {
		case 429: // Rate limit
			requeueAfter = time.Minute * 5
			message = "GCP API rate limit exceeded, retrying"
		case 403: // Permission denied
			requeueAfter = time.Minute * 10
			message = "GCP API permission denied, check customer project permissions"
		case 409: // Conflict (IP already allocated, etc.)
			requeueAfter = time.Second * 30
			message = "GCP resource conflict, retrying"
		case 400: // Bad request (subnet full, invalid config, etc.)
			requeueAfter = time.Minute * 5
			message = fmt.Sprintf("GCP configuration error: %s", googleErr.Message)
		default:
			requeueAfter = time.Minute * 2
			message = fmt.Sprintf("GCP API error: %s", googleErr.Message)
		}
	} else {
		requeueAfter = time.Minute * 2
		message = fmt.Sprintf("Unexpected error: %s", err.Error())
	}

	log.Error(err, message)

	// Update condition with error
	patch := client.MergeFrom(gcpPSC.DeepCopy())
	meta.SetStatusCondition(&gcpPSC.Status.Conditions, metav1.Condition{
		Type:               string(hyperv1.GCPEndpointAvailable),
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})

	if err := r.Status().Patch(ctx, gcpPSC, patch); err != nil {
		log.Error(err, "failed to update status condition")
	}

	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// isNotFoundError checks if the error is a GCP "not found" error
func isNotFoundError(err error) bool {
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		return googleErr.Code == 404
	}
	return false
}

// InitCustomerGCPClient initializes the GCP client for customer project operations.
// This controller requires Workload Identity Federation (WIF) credentials, which are
// set up by the token minter in the control-plane-operator. Service account keys are
// not supported - the finalizer gate checks for WIF token availability before proceeding.
func InitCustomerGCPClient(ctx context.Context) (*compute.Service, error) {
	credentialsFile := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	if credentialsFile == "" {
		return nil, fmt.Errorf("GOOGLE_APPLICATION_CREDENTIALS not set")
	}

	// Verify credentials file exists and is readable
	if _, err := os.Stat(credentialsFile); err != nil {
		return nil, fmt.Errorf("credentials file not accessible at %s: %w", credentialsFile, err)
	}

	// Create Google Cloud client using the WIF credentials file from environment
	// google.DefaultClient() automatically reads GOOGLE_APPLICATION_CREDENTIALS
	client, err := google.DefaultClient(ctx, compute.CloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("failed to create Google Cloud client using %s: %w", credentialsFile, err)
	}

	// Create the Compute Engine service
	computeService, err := compute.NewService(ctx, option.WithHTTPClient(client))
	if err != nil {
		return nil, fmt.Errorf("failed to create Compute Engine service: %w", err)
	}

	return computeService, nil
}

// dnsEndpointName returns the name to use for DNSEndpoint resources associated with an HCP.
func dnsEndpointName(hcpName string) string {
	return hcpName + "-ingress-delegation"
}

// trimDNSName removes a trailing dot from a DNS name if present.
// DNSEndpoint spec doesn't use trailing dots.
func trimDNSName(dnsName string) string {
	return strings.TrimSuffix(dnsName, ".")
}

// trimNameservers strips trailing dots from a list of nameservers.
// GCP Cloud DNS returns nameservers like "ns-cloud-c1.googledomains.com." but external-dns
// validation rejects targets ending with dots.
func trimNameservers(nameservers []string) []string {
	result := make([]string, len(nameservers))
	for i, ns := range nameservers {
		result[i] = strings.TrimSuffix(ns, ".")
	}
	return result
}

// reconcileDNSEndpoint creates or updates a DNSEndpoint resource for NS delegation
// from the region DNS zone to the customer project's public ingress zone.
//
// This enables external-dns running in the region cluster to create NS records
// that delegate the ingress subdomain to the nameservers of the customer's public zone.
func (r *GCPPrivateServiceConnectReconciler) reconcileDNSEndpoint(
	ctx context.Context,
	hcp *hyperv1.HostedControlPlane,
	ingressDNSName string,
	nameservers []string,
) error {
	log := ctrl.LoggerFrom(ctx)

	dnsName := trimDNSName(ingressDNSName)
	trimmed := trimNameservers(nameservers)
	// Use []interface{} to match JSON unmarshalling types so that
	// DeepEqual does not report false diffs on every reconcile.
	nsTargets := make([]interface{}, len(trimmed))
	for i, ns := range trimmed {
		nsTargets[i] = ns
	}

	dnsEndpoint := &unstructured.Unstructured{}
	dnsEndpoint.SetGroupVersionKind(dnsEndpointGVK)
	dnsEndpoint.SetName(dnsEndpointName(hcp.Name))
	dnsEndpoint.SetNamespace(hcp.Namespace)

	result, err := r.CreateOrUpdate(ctx, r, dnsEndpoint, func() error {
		if err := controllerutil.SetControllerReference(hcp, dnsEndpoint, r.Scheme()); err != nil {
			return fmt.Errorf("failed to set controller reference on DNSEndpoint: %w", err)
		}
		dnsEndpoint.Object["spec"] = map[string]interface{}{
			"endpoints": []interface{}{
				map[string]interface{}{
					"dnsName":    dnsName,
					"recordType": "NS",
					"targets":    nsTargets,
					"recordTTL":  float64(300),
				},
			},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile DNSEndpoint: %w", err)
	}

	if result != controllerutil.OperationResultNone {
		log.Info("Reconciled DNSEndpoint",
			"result", result,
			"name", dnsEndpoint.GetName(),
			"namespace", dnsEndpoint.GetNamespace(),
			"dnsName", dnsName,
			"nameservers", nameservers)
	}

	return nil
}
