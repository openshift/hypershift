package gcpprivateserviceconnect

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/gcputil"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/duration"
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
	"google.golang.org/api/dns/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const (
	pscEndpointFinalizer               = "hypershift.openshift.io/gcp-psc-customer"
	pscEndpointDeletionRequeueDuration = 5 * time.Second // Match AWS pattern
	externalPrivateServiceLabelGCP     = "hypershift.openshift.io/gcp-psc-external-private-svc"

	// syntheticPSCRequestSuffix is appended to the HCP name to form the synthetic reconcile
	// request used to drive HCP finalizer removal when the HCP is deleting and no PSC CR
	// exists to watch. No real PSC CR may be named "<hcp-name><suffix>", or the synthetic
	// request would reconcile that CR instead of taking the NotFound path.
	syntheticPSCRequestSuffix = "-psc"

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

	// hcpGCPPSCFinalizerName blocks HCP deletion until PSC resources are cleaned up.
	// Prevents credential invalidation from orphaning GCP resources during deletion.
	hcpGCPPSCFinalizerName = "hypershift.openshift.io/gcp-psc-cleanup"

	// pscCleanupDeletionTimeout bounds how long deletion waits for PSC GCP cleanup before
	// releasing the finalizers anyway, so neither a permanent GCP failure nor an operation
	// that never completes can block deletion forever. Matches the CPO's
	// awsEndpointServiceDeletionTimeout.
	pscCleanupDeletionTimeout = 10 * time.Minute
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
	newClient       func(context.Context) (*compute.Service, error)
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
	if b.newClient != nil {
		return b.newClient(ctx)
	}

	return InitCustomerGCPClient(ctx)
}

// GCPPrivateServiceConnectReconciler manages PSC endpoints in customer projects
type GCPPrivateServiceConnectReconciler struct {
	client.Client
	upsert.CreateOrUpdateProvider
	gcpClientBuilder gcpClientBuilder

	// dnsReconciler is overridden by unit tests to avoid requiring GCP credentials.
	// Production reconciliation always uses reconcileDNS.
	dnsReconciler func(context.Context, *hyperv1.GCPPrivateServiceConnect, *hyperv1.HostedControlPlane, logr.Logger) (ctrl.Result, error)

	// dnsClientFactory is overridden by unit tests to inject a fake Cloud DNS client and
	// avoid requiring GCP credentials. Production cleanup always uses newDNSClient.
	dnsClientFactory func(context.Context) (*dns.Service, error)

	// cleanupLastActivity tracks, per PSC CR UID, the latest time this process started a
	// cleanup attempt or observed cleanup progress. It is in-memory and resets on restart.
	// The first attempt in a process establishes a fresh baseline, so a controller that
	// starts deleting late (for example, after a restart) is not abandoned before the
	// reserved IP is attempted. Cleanup that makes no progress is still bounded.
	cleanupLastActivityMu sync.Mutex
	cleanupLastActivity   map[types.UID]time.Time
}

// SetupWithManager sets up the controller with the Manager.
func (r *GCPPrivateServiceConnectReconciler) SetupWithManager(mgr ctrl.Manager) error {
	mapHCPToPSC := r.mapHCPToPSC()
	enqueueOnLabelsChange := r.enqueueOnAccessOrResourceLabelsChange(mgr.GetLogger())

	_, err := ctrl.NewControllerManagedBy(mgr).
		For(&hyperv1.GCPPrivateServiceConnect{}).
		// Watch HCP to trigger reconciliation on deletion and on access/resource-label
		// changes. One handler covers both: the mapper must see Create and Delete, not only
		// Update, because the informer's initial Create events seed reconciliation for HCPs
		// that are already deleting, and the synthetic request path relies on the delete
		// event when no PSC CR is left to watch.
		Watches(&hyperv1.HostedControlPlane{}, handler.Funcs{
			CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				enqueueMappedRequests(ctx, mapHCPToPSC, e.Object, q)
			},
			UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				enqueueMappedRequests(ctx, mapHCPToPSC, e.ObjectNew, q)
				enqueueOnLabelsChange(ctx, e, q)
			},
			DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				enqueueMappedRequests(ctx, mapHCPToPSC, e.Object, q)
			},
			GenericFunc: func(ctx context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				enqueueMappedRequests(ctx, mapHCPToPSC, e.Object, q)
			},
		}).
		WithOptions(controller.Options{
			// Serialize reconciles because the per-pod client builder is shared mutable state:
			// concurrent reconciles could race on initializeWithHCP. The synthetic HCP
			// request and the per-CR requests can also target the same cleanup at once.
			// 1 is controller-runtime's default; it is set explicitly to document that
			// dependency and to keep it if the controller later raises concurrency.
			MaxConcurrentReconciles: 1,

			// Standard exponential backoff for transient errors
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](
				3*time.Second,  // base delay
				30*time.Second, // max delay
			),
		}).
		Build(r)
	if err != nil {
		return fmt.Errorf("failed setting up with a controller manager: %w", err)
	}
	r.Client = mgr.GetClient()

	return nil
}

// enqueueMappedRequests adds the requests produced by a map function to the work queue.
func enqueueMappedRequests(ctx context.Context, mapFunc handler.MapFunc, obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	for _, req := range mapFunc(ctx, obj) {
		q.Add(req)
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
			gcpPrivateServiceConnectList := &hyperv1.GCPPrivateServiceConnectList{}
			if err := r.List(ctx, gcpPrivateServiceConnectList, client.InNamespace(newHCP.Namespace)); err != nil {
				logger.Error(err, "enqueueOnAccessOrResourceLabelsChange: cannot list gcpprivateserviceconnects")
				return
			}
			for i := range gcpPrivateServiceConnectList.Items {
				q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&gcpPrivateServiceConnectList.Items[i])})
			}
		}
	}
}

// mapHCPToPSC returns a mapper that enqueues all PSC CRs when an HCP carrying the PSC
// cleanup finalizer is being deleted. Handles HCP deletion even when PSC CRs are gone to
// ensure HCP finalizer removal. Other HCP updates are ignored: enqueueing on every HCP
// status change would run a full GCP reconcile each time, and the spec changes that matter
// are handled by enqueueOnAccessOrResourceLabelsChange.
func (r *GCPPrivateServiceConnectReconciler) mapHCPToPSC() handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		hcp, ok := obj.(*hyperv1.HostedControlPlane)
		if !ok {
			return nil
		}
		log := ctrl.Log.WithName("gcp-psc-endpoint-controller").WithValues("hcp", hcp.Namespace)

		// Only process deleting HCPs with our finalizer
		// Skip HCPs that never had PSC resources to avoid unnecessary reconciliations
		if !controllerutil.ContainsFinalizer(hcp, hcpGCPPSCFinalizerName) || hcp.DeletionTimestamp.IsZero() {
			return nil
		}

		// List all PSC CRs in the HCP namespace
		var pscList hyperv1.GCPPrivateServiceConnectList
		if err := r.List(ctx, &pscList, client.InNamespace(hcp.Namespace)); err != nil {
			log.Error(err, "Failed to list PSC CRs for HCP watch")
			// Enqueue the synthetic request anyway so a transient list error can't
			// strand the HCP finalizer; Reconcile re-lists with backoff.
			return []reconcile.Request{{NamespacedName: syntheticPSCRequest(hcp)}}
		}

		// HCP deleting with no PSC CRs: enqueue a synthetic request so Reconcile can
		// remove the orphaned HCP finalizer (PSC CRs were deleted before the HCP).
		if len(pscList.Items) == 0 {
			log.Info("HCP deleting with no PSC CRs - enqueueing request to remove HCP finalizer")
			// Reconcile must get NotFound for this name so it routes into
			// handleOrphanedHCPFinalizer and removes the orphaned HCP finalizer.
			return []reconcile.Request{{NamespacedName: syntheticPSCRequest(hcp)}}
		}

		// Enqueue all PSC CRs for reconciliation
		requests := make([]reconcile.Request, 0, len(pscList.Items))
		for i := range pscList.Items {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      pscList.Items[i].Name,
					Namespace: pscList.Items[i].Namespace,
				},
			})
		}

		log.Info("HCP deleting, enqueuing PSC CRs", "count", len(requests))
		return requests
	}
}

// syntheticPSCRequest builds the request key used to drive HCP finalizer removal when the
// HCP is deleting and no PSC CR exists. See syntheticPSCRequestSuffix.
func syntheticPSCRequest(hcp *hyperv1.HostedControlPlane) types.NamespacedName {
	return types.NamespacedName{Name: hcp.Name + syntheticPSCRequestSuffix, Namespace: hcp.Namespace}
}

// Reconcile implements the main reconciliation logic for PSC endpoints
func (r *GCPPrivateServiceConnectReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.Log.WithName("gcp-psc-endpoint-controller").WithValues("gcpprivateserviceconnect", req.NamespacedName)

	// 1. Fetch GCPPrivateServiceConnect CR
	obj := &hyperv1.GCPPrivateServiceConnect{}
	if err := r.Get(ctx, req.NamespacedName, obj); err != nil {
		if apierrors.IsNotFound(err) {
			// PSC CR not found - this could be a synthetic request from mapHCPToPSC
			// when the HCP is deleting with no PSC CRs. Check if there's an HCP in
			// this namespace that needs finalizer removal.
			return r.handleOrphanedHCPFinalizer(ctx, req.Namespace, log)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get GCPPrivateServiceConnect: %w", err)
	}

	// Don't change the cached object
	gcpPSC := obj.DeepCopy()

	// 2. Handle PSC CR deletion
	if !gcpPSC.DeletionTimestamp.IsZero() {
		return r.handlePSCCRDeletion(ctx, gcpPSC, log)
	}

	// 3. Get HCP or cleanup orphan
	// If HCP is gone, this removes the CR finalizer and returns (nil, nil)
	hcp, result, err := r.getHCPOrCleanupOrphan(ctx, gcpPSC, log)
	if err != nil || !result.IsZero() {
		return result, err
	}
	if hcp == nil {
		log.Info("HCP not found, orphaned CR finalizer removed")
		return ctrl.Result{}, nil // Early return - CR will be GC'd
	}

	// 4. Handle HCP deletion - EARLY RETURN
	// CRITICAL: This must happen BEFORE adding the per-CR finalizer (step 5)
	// Otherwise we create an infinite loop: remove finalizer → re-add → remove → ...
	if !hcp.DeletionTimestamp.IsZero() {
		return r.reconcileHCPDeletion(ctx, hcp, log)
	}

	// 5. Add per-CR finalizer only if WIF token is accessible
	// This only runs when HCP is NOT deleting (due to early return above)
	// The token is created by the token minter after credential secrets are ready.
	// If we add the finalizer before the token exists, cleanup on deletion will fail.
	if !controllerutil.ContainsFinalizer(gcpPSC, pscEndpointFinalizer) {
		if !isWIFTokenAccessible() {
			log.Info("WIF token not yet accessible, waiting before adding finalizer")
			return ctrl.Result{RequeueAfter: time.Second * 30}, nil
		}
		original := gcpPSC.DeepCopy()
		controllerutil.AddFinalizer(gcpPSC, pscEndpointFinalizer)
		err := r.Patch(ctx, gcpPSC, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			log.V(1).Info("Conflict adding CR finalizer, will retry")
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add PSC finalizer: %w", err)
		}
		return ctrl.Result{}, nil
	}

	// 6. Initialize client builder with HCP configuration
	r.gcpClientBuilder.initializeWithHCP(hcp)

	// 7. Construct the customer GCP client using the client builder
	// Credentials are not authenticated here; runtime validation happens in the GCP health check.
	customerGCPClient, err := r.gcpClientBuilder.getClient(ctx)
	if err != nil {
		log.Error(err, "failed to create customer GCP client")
		return ctrl.Result{RequeueAfter: time.Minute * 5}, nil
	}

	// Extract project and region from client builder
	customerProject := r.gcpClientBuilder.customerProject
	region := r.gcpClientBuilder.region

	// 8. Add HCP finalizer immediately after the client is constructed, before any resource creation
	// This ensures cleanup will run even if GCP resource provisioning fails partway through.
	// CRITICAL: Must happen BEFORE pause check, Service Attachment check, and any GCP resource creation.
	// If we returned early before adding this finalizer, HCP deletion wouldn't trigger cleanup.
	if result, err := r.ensureHCPFinalizer(ctx, hcp, log); err != nil || !result.IsZero() {
		return result, err
	}

	// 9. Check if reconciliation is paused
	// Safe to return early here because HCP finalizer is already set above.
	// This allows cleanup to run even if cluster is deleted while paused.
	if isPaused, duration := reconcilerpolicy.IsReconciliationPaused(log, hcp.Spec.PausedUntil); isPaused {
		log.Info("Reconciliation paused", "pausedUntil", *hcp.Spec.PausedUntil)
		return ctrl.Result{RequeueAfter: duration}, nil
	}

	// 10. Wait for Service Attachment to be ready
	// Safe to return early here because HCP finalizer is already set above
	if !r.isServiceAttachmentReady(gcpPSC) {
		log.Info("Waiting for Service Attachment to be ready")
		return ctrl.Result{RequeueAfter: time.Second * 30}, nil
	}

	desiredLabels := gcputil.ResourceLabels(hcp)
	previouslyManagedLabelKeys := gcputil.ManagedResourceLabelKeys(gcpPSC.Annotations, managedPSCResourceLabelKeysAnnotation)

	// 11. Ensure IP address is reserved
	result, addressLabelsReconciled, err := r.ensureIPAddress(ctx, gcpPSC, hcp, customerGCPClient, customerProject, region, desiredLabels, previouslyManagedLabelKeys, log)
	if err != nil || !result.IsZero() {
		return result, err
	}

	// 12. Reconcile PSC Endpoint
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

	// 13. Reconcile DNS zones and records (after PSC endpoint is available)
	dnsReconciler := r.reconcileDNS
	if r.dnsReconciler != nil {
		dnsReconciler = r.dnsReconciler
	}
	if result, err := dnsReconciler(ctx, gcpPSC, hcp, log); err != nil || !result.IsZero() {
		return result, err
	}

	// 14. Reconcile external-dns services for private clusters with external names
	if result, err := r.reconcileExternalServices(ctx, gcpPSC, hcp, log); err != nil || !result.IsZero() {
		return result, err
	}
	if !labelsReconciled {
		return ctrl.Result{RequeueAfter: labelReconciliationRequeueInterval}, nil
	}

	// 15. Requeue for drift detection - periodically check GCP resources for out-of-band changes
	return ctrl.Result{RequeueAfter: driftDetectionRequeueInterval}, nil
}

// handlePSCCRDeletion handles PSC CR deletion by cleaning up GCP resources and removing finalizers.
func (r *GCPPrivateServiceConnectReconciler) handlePSCCRDeletion(
	ctx context.Context,
	gcpPSC *hyperv1.GCPPrivateServiceConnect,
	log logr.Logger,
) (ctrl.Result, error) {
	// Always verify the HCP exists before using the builder. Once initialized, the
	// builder persists in memory, so after the HCP is deleted we'd otherwise reuse the
	// stale project and region captured from it, wedging the PSC finalizer.
	hcp, err := r.getHostedControlPlane(ctx, gcpPSC)

	if !controllerutil.ContainsFinalizer(gcpPSC, pscEndpointFinalizer) {
		// Our finalizer is already gone, so this CR's cleanup completed or was abandoned.
		// That must not strand the HCP: the HO also holds a finalizer on this CR, and its
		// ServiceAttachment delete has no timeout, so the object can outlive
		// pscCleanupDeletionTimeout. If the owning HCP is deleting, drive HCP deletion
		// directly instead of waiting for a NotFound event that may never come.
		if err == nil && !hcp.DeletionTimestamp.IsZero() {
			return r.reconcileHCPDeletion(ctx, hcp, log)
		}
		if err != nil && !isHostedControlPlaneGone(err) {
			// Retry rather than miss the HCP-deleting case because of a transient read.
			return ctrl.Result{}, fmt.Errorf("failed to get HCP during PSC deletion: %w", err)
		}
		return ctrl.Result{}, nil
	}

	if err != nil {
		if isHostedControlPlaneGone(err) {
			// HCP is gone, or the CR has no usable owner reference to find it. Either way
			// cleanup cannot run, so remove the orphaned PSC finalizer to allow GC.
			log.Info("HCP not found during PSC deletion, removing orphaned finalizer")
			original := gcpPSC.DeepCopy()
			controllerutil.RemoveFinalizer(gcpPSC, pscEndpointFinalizer)
			err := r.Patch(ctx, gcpPSC, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
			if apierrors.IsConflict(err) {
				log.V(1).Info("Conflict removing orphaned finalizer, will retry")
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove orphaned finalizer: %w", err)
			}
			return ctrl.Result{}, nil
		}
		// Other errors (e.g., API server unavailable) - cannot proceed, will retry
		return ctrl.Result{}, fmt.Errorf("failed to get HCP during deletion: %w", err)
	}

	result, err, done := r.cleanupPSCOrSkip(ctx, gcpPSC, hcp, gcpPSC.DeletionTimestamp, log)
	if !done {
		// Cleanup failed or is still in progress - keep finalizer and retry
		return result, err
	}

	// Cleanup succeeded or was skipped - remove finalizer
	if controllerutil.ContainsFinalizer(gcpPSC, pscEndpointFinalizer) {
		original := gcpPSC.DeepCopy()
		controllerutil.RemoveFinalizer(gcpPSC, pscEndpointFinalizer)
		err := r.Patch(ctx, gcpPSC, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			log.V(1).Info("Conflict removing finalizer, will retry")
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
		}
	}
	return ctrl.Result{}, nil
}

// getHCPOrCleanupOrphan fetches the HCP owning this PSC CR.
// If HCP is NotFound, removes orphaned CR finalizer to allow namespace GC.
// Returns (hcp, {}, nil) if found, (nil, {}, nil) if orphaned and cleaned,
// (nil, {RequeueAfter}, nil) on patch conflict, and (nil, {}, err) on other errors.
func (r *GCPPrivateServiceConnectReconciler) getHCPOrCleanupOrphan(
	ctx context.Context,
	gcpPSC *hyperv1.GCPPrivateServiceConnect,
	log logr.Logger,
) (*hyperv1.HostedControlPlane, ctrl.Result, error) {
	hcp, err := r.getHostedControlPlane(ctx, gcpPSC)
	if err == nil {
		return hcp, ctrl.Result{}, nil
	}

	if !isHostedControlPlaneGone(err) {
		return nil, ctrl.Result{}, err
	}

	// HCP is gone, or the CR has no usable owner reference to find it. Either way cleanup
	// cannot run, so remove the orphaned per-CR finalizer to allow namespace GC.
	if controllerutil.ContainsFinalizer(gcpPSC, pscEndpointFinalizer) {
		log.Info("HCP not found, removing orphaned CR finalizer to allow namespace GC")
		original := gcpPSC.DeepCopy()
		controllerutil.RemoveFinalizer(gcpPSC, pscEndpointFinalizer)
		err := r.Patch(ctx, gcpPSC, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			log.V(1).Info("Conflict removing orphaned CR finalizer, will retry")
			return nil, ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if err != nil {
			return nil, ctrl.Result{}, fmt.Errorf("failed to remove orphaned finalizer: %w", err)
		}
	}

	return nil, ctrl.Result{}, nil // HCP not found, orphan cleaned up
}

// ensureHCPFinalizer adds the HCP finalizer if not present.
// Uses optimistic locking to handle conflicts from concurrent HCP updates.
func (r *GCPPrivateServiceConnectReconciler) ensureHCPFinalizer(
	ctx context.Context,
	hcp *hyperv1.HostedControlPlane,
	log logr.Logger,
) (ctrl.Result, error) {
	if controllerutil.ContainsFinalizer(hcp, hcpGCPPSCFinalizerName) {
		return ctrl.Result{}, nil // Already has finalizer
	}

	original := hcp.DeepCopy()
	controllerutil.AddFinalizer(hcp, hcpGCPPSCFinalizerName)

	err := r.Patch(ctx, hcp, client.MergeFromWithOptions(
		original,
		client.MergeFromWithOptimisticLock{}, // Safe concurrent updates
	))

	if apierrors.IsConflict(err) {
		log.V(1).Info("Conflict adding HCP finalizer, will retry")
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to add HCP finalizer: %w", err)
	}

	log.Info("Added HCP finalizer")
	return ctrl.Result{}, nil
}

// removeHCPFinalizer removes the HCP finalizer after all cleanup is complete.
// Uses optimistic locking to handle conflicts from concurrent HCP updates.
func (r *GCPPrivateServiceConnectReconciler) removeHCPFinalizer(
	ctx context.Context,
	hcp *hyperv1.HostedControlPlane,
	log logr.Logger,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(hcp, hcpGCPPSCFinalizerName) {
		return ctrl.Result{}, nil // Already removed
	}

	original := hcp.DeepCopy()
	controllerutil.RemoveFinalizer(hcp, hcpGCPPSCFinalizerName)

	err := r.Patch(ctx, hcp, client.MergeFromWithOptions(
		original,
		client.MergeFromWithOptimisticLock{}, // Safe concurrent updates
	))

	if apierrors.IsConflict(err) {
		log.V(1).Info("Conflict removing HCP finalizer, will retry")
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to remove HCP finalizer: %w", err)
	}

	log.Info("Removed HCP finalizer")
	return ctrl.Result{}, nil
}

// handleOrphanedHCPFinalizer handles the case where PSC CR doesn't exist but HCP might
// need finalizer removal. This is called when we get a synthetic reconcile request from
// mapHCPToPSC for an HCP that's deleting with no PSC CRs.
func (r *GCPPrivateServiceConnectReconciler) handleOrphanedHCPFinalizer(
	ctx context.Context,
	namespace string,
	log logr.Logger,
) (ctrl.Result, error) {
	// Try to get HCP in this namespace
	var hcpList hyperv1.HostedControlPlaneList
	if err := r.List(ctx, &hcpList, client.InNamespace(namespace)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list HCPs: %w", err)
	}

	// No HCP found - nothing to do
	if len(hcpList.Items) == 0 {
		log.V(1).Info("No HCP found in namespace, nothing to clean up")
		return ctrl.Result{}, nil
	}

	// Check each HCP (should only be one per namespace)
	for i := range hcpList.Items {
		hcp := &hcpList.Items[i]

		// Only process HCPs with our finalizer
		if !controllerutil.ContainsFinalizer(hcp, hcpGCPPSCFinalizerName) {
			continue
		}

		// Only process HCPs that are being deleted
		if hcp.DeletionTimestamp.IsZero() {
			continue
		}

		// If PSC CRs still exist, drive their cleanup directly instead of only requeuing
		// this synthetic request: the synthetic request has no independent retry source,
		// so passively waiting could stall HCP deletion. reconcileHCPDeletion cleans up
		// each PSC's GCP resources, removes their finalizers, and requeues while in
		// progress before finally removing the HCP finalizer.
		var pscList hyperv1.GCPPrivateServiceConnectList
		if err := r.List(ctx, &pscList, client.InNamespace(namespace)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to list PSC CRs before removing HCP finalizer: %w", err)
		}
		if len(pscList.Items) > 0 {
			log.Info("PSC CRs still present, running HCP deletion cleanup", "count", len(pscList.Items))
			return r.reconcileHCPDeletion(ctx, hcp, log)
		}

		log.Info("Found deleting HCP with finalizer but no PSC CRs, removing finalizer",
			"hcp", hcp.Name)

		// Remove the HCP finalizer
		return r.removeHCPFinalizer(ctx, hcp, log)
	}

	log.V(1).Info("No HCP requiring finalizer removal found")
	return ctrl.Result{}, nil
}

// reconcileHCPDeletion handles cleanup when the HCP is being deleted.
// Cleans up all PSC CRs' GCP resources and removes their finalizers before
// allowing HCP deletion to proceed. This prevents per-CR finalizers from
// blocking namespace deletion after the CPO pod terminates.
func (r *GCPPrivateServiceConnectReconciler) reconcileHCPDeletion(
	ctx context.Context,
	hcp *hyperv1.HostedControlPlane,
	log logr.Logger,
) (ctrl.Result, error) {
	log.Info("HCP is being deleted, cleaning up all PSC resources in namespace")

	// List all PSC CRs in the namespace
	var pscList hyperv1.GCPPrivateServiceConnectList
	if err := r.List(ctx, &pscList, client.InNamespace(hcp.Namespace)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list PSC CRs: %w", err)
	}

	log.Info("Found PSC CRs to clean up", "count", len(pscList.Items))

	// Clean up GCP resources for all PSC CRs
	// Note: Currently there's only 1 PSC CR per namespace, but this future-proofs
	// for potential multi-CR scenarios. Using fail-fast (not error aggregation)
	// since multi-CR is not a current requirement.
	for i := range pscList.Items {
		psc := &pscList.Items[i]
		log := log.WithValues("pscCR", psc.Name)

		// Delete GCP resources (forwarding rule, IP, DNS zones) unless cleanup can't succeed
		result, err, done := r.cleanupPSCOrSkip(ctx, psc, hcp, hcp.DeletionTimestamp, log)
		if !done {
			return result, err // Fail fast, retry on next reconcile
		}

		// Remove per-CR finalizer
		if controllerutil.ContainsFinalizer(psc, pscEndpointFinalizer) {
			original := psc.DeepCopy()
			controllerutil.RemoveFinalizer(psc, pscEndpointFinalizer)
			err := r.Patch(ctx, psc, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
			if apierrors.IsConflict(err) {
				log.V(1).Info("Conflict removing CR finalizer, will retry")
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove CR finalizer for %s: %w", psc.Name, err)
			}
			log.Info("Removed CR finalizer")
		}
	}

	log.Info("All PSC CRs processed, removing HCP finalizer")

	// All cleanup succeeded or was skipped - remove HCP finalizer to allow HCP deletion
	return r.removeHCPFinalizer(ctx, hcp, log)
}

// cleanupPSCGCPResources deletes the GCP resources backing a PSC CR. It returns a zero
// Result and nil error only once cleanup is complete. progressed reports whether this
// attempt advanced cleanup (for example, the forwarding rule became gone), which callers
// use to refresh the deletion deadline.
func (r *GCPPrivateServiceConnectReconciler) cleanupPSCGCPResources(
	ctx context.Context,
	gcpPSC *hyperv1.GCPPrivateServiceConnect,
	hcp *hyperv1.HostedControlPlane,
	log logr.Logger,
) (ctrl.Result, bool, error) {
	// Initialize the client builder from the HCP if not already initialized (no-op otherwise)
	r.gcpClientBuilder.initializeWithHCP(hcp)

	customerGCPClient, err := r.gcpClientBuilder.getClient(ctx)
	if err != nil {
		log.Error(err, "Failed to get GCP client for cleanup, will retry")
		return ctrl.Result{}, false, fmt.Errorf("failed to get GCP client: %w", err)
	}

	completed, progressed, err := r.reconcileDelete(ctx, gcpPSC, hcp, customerGCPClient, log)
	if err != nil {
		log.Error(err, "Failed to clean up GCP resources, will retry")
		return ctrl.Result{}, progressed, fmt.Errorf("failed to delete GCP resources for %s: %w", gcpPSC.Name, err)
	}
	if !completed {
		log.Info("GCP resource cleanup in progress, waiting")
		return ctrl.Result{RequeueAfter: pscEndpointDeletionRequeueDuration}, progressed, nil
	}
	return ctrl.Result{}, true, nil
}

// cleanupPSCOrSkip runs GCP cleanup for one PSC CR and decides whether the caller may
// release the PSC finalizer. done is true when cleanup completed or was deliberately
// abandoned; when done is false the caller must return result and err and retry.
//
// Cleanup is always attempted, even when the HCP reports invalid GCP credentials: those
// conditions are cached health signals, not proof that a delete call will fail, and a skip
// would release the finalizer without ever trying.
//
// pscCleanupDeletionTimeout is the only release valve, and it is consulted only after a
// cleanup attempt, never up front:
//   - Checking it up front would abandon cleanup without ever trying when deletionStart
//     predates this controller's start (for example after a restart).
//   - It must cover both failure and progress, otherwise an operation that stays PENDING
//     (or a delete that is DONE while the resource is still present) retains the HCP
//     finalizer forever.
func (r *GCPPrivateServiceConnectReconciler) cleanupPSCOrSkip(
	ctx context.Context,
	gcpPSC *hyperv1.GCPPrivateServiceConnect,
	hcp *hyperv1.HostedControlPlane,
	deletionStart *metav1.Time,
	log logr.Logger,
) (ctrl.Result, error, bool) {
	result, progressed, err := r.cleanupPSCGCPResources(ctx, gcpPSC, hcp, log)
	if err == nil && result.IsZero() {
		r.forgetCleanupActivity(gcpPSC.UID)
		return ctrl.Result{}, nil, true
	}

	// Refresh the deadline on each attempt this process makes and whenever cleanup
	// advances. Without this, a forwarding-rule delete that is slow but progressing can
	// consume the whole window, and the reserved IP delete is never attempted.
	effectiveStart := r.noteCleanupAttempt(gcpPSC.UID, deletionStart, progressed)
	if reason := pscCleanupTimeoutSkipReason(effectiveStart); reason != "" {
		logSkippedPSCCleanup(log, r.pscGCPResourceNames(gcpPSC, hcp), reason)
		r.forgetCleanupActivity(gcpPSC.UID)
		return ctrl.Result{}, nil, true
	}
	if err != nil {
		return ctrl.Result{}, err, false
	}
	return result, nil, false
}

// noteCleanupAttempt records a cleanup attempt for uid and returns the effective deletion
// start: the later of deletionStart and the latest attempt/progress this process observed.
// The first attempt in a process establishes a fresh baseline, so a controller that starts
// deleting late (for example, after a restart) still gets a full cleanup window instead of
// abandoning cleanup on its first attempt, before the reserved IP is attempted.
func (r *GCPPrivateServiceConnectReconciler) noteCleanupAttempt(uid types.UID, deletionStart *metav1.Time, progressed bool) *metav1.Time {
	now := time.Now()

	r.cleanupLastActivityMu.Lock()
	if r.cleanupLastActivity == nil {
		r.cleanupLastActivity = make(map[types.UID]time.Time)
	}
	last, seen := r.cleanupLastActivity[uid]
	if !seen || progressed {
		last = now
		r.cleanupLastActivity[uid] = last
	}
	r.cleanupLastActivityMu.Unlock()

	if deletionStart != nil && deletionStart.After(last) {
		return deletionStart
	}
	return &metav1.Time{Time: last}
}

// forgetCleanupActivity drops the tracked activity for uid once cleanup finishes or the
// finalizers are released, so the map does not grow across PSC CR lifetimes.
func (r *GCPPrivateServiceConnectReconciler) forgetCleanupActivity(uid types.UID) {
	r.cleanupLastActivityMu.Lock()
	delete(r.cleanupLastActivity, uid)
	r.cleanupLastActivityMu.Unlock()
}

// pscCleanupTimeoutSkipReason returns a non-empty reason when cleanup has been outstanding
// for longer than pscCleanupDeletionTimeout without progress. Callers must consult it only
// after a cleanup attempt, with the effective start from noteCleanupAttempt; see
// cleanupPSCOrSkip.
func pscCleanupTimeoutSkipReason(deletionStart *metav1.Time) string {
	if deletionStart == nil {
		return ""
	}
	if elapsed := time.Since(deletionStart.Time); elapsed > pscCleanupDeletionTimeout {
		return fmt.Sprintf("cleanup timed out after %s", duration.ShortHumanDuration(elapsed))
	}
	return ""
}

// pscLeakedResourceNames names the GCP resources a PSC CR may own. A struct keeps the log
// key/value pairs typed: logr's WithValues requires an even number of entries with string
// keys, so building the list ad hoc could silently produce a malformed entry.
type pscLeakedResourceNames struct {
	dnsZones       []string
	project        string
	region         string
	forwardingRule string
	address        string
}

// logValues returns the key/value pairs for logr.WithValues.
func (n pscLeakedResourceNames) logValues() []any {
	values := []any{"dnsZones", n.dnsZones}
	if n.project != "" {
		values = append(values, "project", n.project, "region", n.region)
	}
	if n.forwardingRule != "" {
		values = append(values, "forwardingRule", n.forwardingRule, "address", n.address)
	}
	return values
}

// pscGCPResourceNames returns the GCP resources a PSC CR may own, so abandoned cleanup
// leaves enough detail to remove leaked resources manually.
func (r *GCPPrivateServiceConnectReconciler) pscGCPResourceNames(gcpPSC *hyperv1.GCPPrivateServiceConnect, hcp *hyperv1.HostedControlPlane) pscLeakedResourceNames {
	names := pscLeakedResourceNames{dnsZones: dnsZonesToDelete(gcpPSC)}
	if hcp.Spec.Platform.GCP != nil {
		names.project = hcp.Spec.Platform.GCP.Project
		names.region = hcp.Spec.Platform.GCP.Region
	}
	// The endpoint and IP names derive from the service attachment name; without it they
	// were never created.
	if gcpPSC.Status.ServiceAttachmentName != "" {
		names.forwardingRule = r.constructEndpointName(gcpPSC)
		names.address = r.constructIPAddressName(gcpPSC)
	}
	return names
}

// logSkippedPSCCleanup reports abandoned PSC cleanup and the GCP resources that may be
// leaked. It stays at Error level on purpose: a skip leaves cloud resources behind and
// needs operator action, and there is no event emitted for it.
func logSkippedPSCCleanup(log logr.Logger, resourceNames pscLeakedResourceNames, reason string) {
	log.WithValues(resourceNames.logValues()...).Error(errors.New(reason),
		"Skipping GCP PSC cleanup, GCP resources may be leaked; continuing deletion")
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

// cleanupDNS cleans up DNS zones and the DNSEndpoint during deletion. The caller passes
// the HCP it already fetched on the deletion path, so the DNSEndpoint is named without a
// second lookup. Zones come only from status (see dnsZonesToDelete); a zone that was
// created but never recorded is not deleted here.
func (r *GCPPrivateServiceConnectReconciler) cleanupDNS(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, hcp *hyperv1.HostedControlPlane) error {
	log := ctrl.LoggerFrom(ctx)

	// Clean up DNSEndpoint first (best effort, even if we don't have zone info)
	if hcp != nil {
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

	// Delete only zones recorded in status; see dnsZonesToDelete for why names aren't inferred.
	zones := dnsZonesToDelete(gcpPSC)
	if len(zones) == 0 {
		return nil // No DNS zones to clean up
	}

	// Callers initialize the builder from the HCP before reaching cleanup, so an
	// uninitialized builder is a real failure. Returning an error (rather than nil) keeps
	// the finalizer and retries instead of releasing it while the zones above are leaked.
	if !r.gcpClientBuilder.initialized || r.gcpClientBuilder.customerProject == "" {
		return errors.New("cannot clean up DNS zones: GCP client is not initialized with a customer project")
	}

	customerProject := r.gcpClientBuilder.customerProject

	// Create DNS client for cleanup operations
	newDNS := newDNSClient
	if r.dnsClientFactory != nil {
		newDNS = r.dnsClientFactory
	}
	svc, err := newDNS(ctx)
	if err != nil {
		return fmt.Errorf("failed to create DNS client for cleanup: %w", err)
	}

	// Delete the status-recorded zones (see dnsZonesToDelete: names are never inferred).
	var errs []error
	for _, zoneName := range zones {
		if err := deleteZone(ctx, svc, customerProject, zoneName); err != nil {
			errs = append(errs, fmt.Errorf("failed to delete DNS zone %s: %w", zoneName, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("DNS zone cleanup errors: %v", errs)
	}

	return nil
}

// dnsZonesToDelete returns the de-duplicated, sorted zone names recorded in status.
// Deterministic names are never inferred. A derived name is not proof of ownership: in a
// self-managed deployment the base domain is chosen by the operator and can be shared by
// several clusters in the same project, so an inferred name such as
// "<base-domain>-public" could belong to another cluster. Only names this controller
// recorded in status are returned.
//
// Note that a recorded shared ingress zone can still be deleted while another cluster uses
// it. Fixing that requires ownership labeling before zones are deleted; see the PSC DNS
// ownership-labeling follow-up. Until then a zone this controller created but failed to
// record is not deleted.
func dnsZonesToDelete(gcpPSC *hyperv1.GCPPrivateServiceConnect) []string {
	names := map[string]struct{}{}
	for _, z := range gcpPSC.Status.DNSZones {
		if z.Name != "" {
			names[z.Name] = struct{}{}
		}
	}

	zones := make([]string, 0, len(names))
	for name := range names {
		zones = append(zones, name)
	}
	sort.Strings(zones)
	return zones
}

// reconcileExternalServices creates external-dns services for private clusters with external names
// This enables external-dns to create DNS records for private PSC endpoints with custom hostnames
func (r *GCPPrivateServiceConnectReconciler) reconcileExternalServices(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, hcp *hyperv1.HostedControlPlane, log logr.Logger) (ctrl.Result, error) { //nolint:unparam // result kept for interface/API consistency
	if isPublic, externalNames := netutil.IsPublicHCP(hcp), hcpExternalNamesGCP(hcp); !isPublic && len(externalNames) > 0 {
		// Only if not public and external names are configured, create services of type ExternalName so external-dns
		// can create records for them
		var errs []error
		for svcType, externalName := range externalNames {
			var svc *corev1.Service
			switch svcType {
			case "api":
				svc = cpomanifests.KubeAPIServerExternalPrivateService(hcp.Namespace)
			case "oauth":
				svc = cpomanifests.OauthServerExternalPrivateService(hcp.Namespace)
			}
			if _, err := r.CreateOrUpdate(ctx, r, svc, func() error {
				log.Info("Reconciling external name service for GCP PSC", "service", svc.Name, "externalName", externalName)
				return reconcileExternalServiceGCP(svc, hcp, externalName, gcpPSC.Status.EndpointIP)
			}); err != nil {
				errs = append(errs, fmt.Errorf("failed to reconcile %s external service: %w", svcType, err))
			}
		}
		if len(errs) > 0 {
			return ctrl.Result{}, fmt.Errorf("failed to create external services for private PSC endpoints: %w", utilerrors.NewAggregate(errs))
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

// hcpExternalNamesGCP extracts external hostnames from HCP configuration for GCP
func hcpExternalNamesGCP(hcp *hyperv1.HostedControlPlane) map[string]string {
	result := map[string]string{}
	apiStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.APIServer)
	if apiStrategy != nil && apiStrategy.Type == hyperv1.Route && apiStrategy.Route != nil && apiStrategy.Route.Hostname != "" {
		result["api"] = apiStrategy.Route.Hostname
	}

	oauthStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.OAuthServer)
	if oauthStrategy != nil && oauthStrategy.Type == hyperv1.Route && oauthStrategy.Route != nil && oauthStrategy.Route.Hostname != "" {
		result["oauth"] = oauthStrategy.Route.Hostname
	}
	return result
}

// reconcileExternalServiceGCP configures external service for GCP PSC endpoint integration
func reconcileExternalServiceGCP(svc *corev1.Service, hcp *hyperv1.HostedControlPlane, hostName, targetIP string) error {
	ownerRef := config.OwnerRefFrom(hcp)
	ownerRef.ApplyTo(svc)
	if svc.Labels == nil {
		svc.Labels = map[string]string{}
	}
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}
	svc.Labels[externalPrivateServiceLabelGCP] = "true"
	svc.Annotations[hyperv1.ExternalDNSHostnameAnnotation] = hostName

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
func (r *GCPPrivateServiceConnectReconciler) reconcileDelete(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, hcp *hyperv1.HostedControlPlane, customerGCPClient *compute.Service, log logr.Logger) (completed bool, progressed bool, err error) {
	// Clean up DNS zones and records using zone names from PSC status. A DNS failure does
	// not skip the endpoint/IP deletion below: those don't depend on DNS, and skipping them
	// would leak them if pscCleanupDeletionTimeout later releases the finalizers.
	log.Info("Cleaning up DNS zones and records")
	dnsErr := r.cleanupDNS(ctx, gcpPSC, hcp)
	if dnsErr != nil {
		log.Error(dnsErr, "failed to clean up DNS zones, continuing with endpoint/IP deletion")
		dnsErr = fmt.Errorf("failed to clean up DNS zones: %w", dnsErr)
	} else {
		log.Info("DNS cleanup completed successfully")
	}

	completed, progressed, computeErr := r.deletePSCComputeResources(ctx, gcpPSC, customerGCPClient, log)
	if dnsErr != nil {
		return false, progressed, errors.Join(dnsErr, computeErr)
	}
	return completed, progressed, computeErr
}

// deletePSCComputeResources deletes the PSC endpoint (forwarding rule) and then its reserved
// IP. It returns completed=true only once both are confirmed deleted. progressed reports
// that the endpoint or the IP actually transitioned to gone during this attempt (a 404 on
// delete means it was already gone and is not progress), so a slow but advancing cleanup
// does not exhaust the deletion deadline before the IP delete is attempted.
func (r *GCPPrivateServiceConnectReconciler) deletePSCComputeResources(ctx context.Context, gcpPSC *hyperv1.GCPPrivateServiceConnect, customerGCPClient *compute.Service, log logr.Logger) (completed bool, progressed bool, err error) {
	customerProject := r.gcpClientBuilder.customerProject
	region := r.gcpClientBuilder.region

	// No service attachment name means the endpoint and IP were never created
	// (their names derive from it), so there's nothing to delete here.
	if gcpPSC.Status.ServiceAttachmentName == "" {
		log.Info("No service attachment name recorded, skipping endpoint/IP deletion")
		return true, false, nil
	}

	// Step 1: Delete PSC endpoint (ForwardingRule)
	endpointName := r.constructEndpointName(gcpPSC)

	deleteCtx, deleteCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer deleteCancel()
	endpointOp, err := customerGCPClient.ForwardingRules.Delete(customerProject, region, endpointName).Context(deleteCtx).Do()
	if err != nil {
		if !isNotFoundError(err) {
			return false, false, fmt.Errorf("failed to delete PSC endpoint: %w", err)
		}
		// Already deleted, continue to IP deletion
		log.Info("PSC endpoint already deleted", "name", endpointName)
	} else {
		// Check operation status - DONE doesn't guarantee success, must check Error
		if endpointOp.Status != "DONE" {
			log.Info("PSC endpoint deletion in progress", "name", endpointName, "operation", endpointOp.Name, "status", endpointOp.Status)
			return false, false, nil
		}
		if endpointOp.Error != nil {
			return false, false, fmt.Errorf("PSC endpoint deletion failed: %v", endpointOp.Error.Errors)
		}

		// Verify endpoint is actually gone
		getCtx, getCancel := context.WithTimeout(ctx, gcpAPITimeout)
		defer getCancel()
		_, err = customerGCPClient.ForwardingRules.Get(customerProject, region, endpointName).Context(getCtx).Do()
		if err == nil {
			log.Info("PSC endpoint still exists after DONE, waiting", "name", endpointName)
			return false, false, nil
		}
		if !isNotFoundError(err) {
			return false, false, fmt.Errorf("failed to verify PSC endpoint deletion: %w", err)
		}
		log.Info("PSC endpoint deleted", "name", endpointName)
		// The IP delete only becomes reachable once the endpoint is gone, so this attempt
		// advanced cleanup even if the IP delete has not completed yet.
		progressed = true
	}

	// Step 2: Delete reserved IP address
	ipName := r.constructIPAddressName(gcpPSC)

	ipDeleteCtx, ipDeleteCancel := context.WithTimeout(ctx, gcpAPITimeout)
	defer ipDeleteCancel()
	ipOp, err := customerGCPClient.Addresses.Delete(customerProject, region, ipName).Context(ipDeleteCtx).Do()
	if err != nil {
		if !isNotFoundError(err) {
			return false, progressed, fmt.Errorf("failed to delete reserved IP: %w", err)
		}
		// Already deleted
		log.Info("Reserved IP address already deleted", "name", ipName)
	} else {
		// Check operation status - DONE doesn't guarantee success, must check Error
		if ipOp.Status != "DONE" {
			log.Info("IP address deletion in progress", "name", ipName, "operation", ipOp.Name, "status", ipOp.Status)
			return false, progressed, nil
		}
		if ipOp.Error != nil {
			return false, progressed, fmt.Errorf("IP address deletion failed: %v", ipOp.Error.Errors)
		}

		// Verify IP is actually gone
		ipGetCtx, ipGetCancel := context.WithTimeout(ctx, gcpAPITimeout)
		defer ipGetCancel()
		_, err = customerGCPClient.Addresses.Get(customerProject, region, ipName).Context(ipGetCtx).Do()
		if err == nil {
			log.Info("Reserved IP address still exists after DONE, waiting", "name", ipName)
			return false, progressed, nil
		}
		if !isNotFoundError(err) {
			return false, progressed, fmt.Errorf("failed to verify IP address deletion: %w", err)
		}
		log.Info("Reserved IP address deleted", "name", ipName)
		progressed = true
	}

	// Both resources are confirmed gone. progressed stays false when both were already
	// absent (404 on both deletes): nothing advanced on this attempt, so a caller that is
	// still failing for another reason (for example DNS) must not have its deadline refreshed.
	return true, progressed, nil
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

// errNoHostedControlPlaneOwner means the PSC CR has no owner reference that identifies a
// HostedControlPlane. The CR cannot be tied to an HCP, so cleanup for it can never succeed.
var errNoHostedControlPlaneOwner = errors.New("no HostedControlPlane owner reference found")

// isHostedControlPlaneGone reports whether the HCP owning a PSC CR cannot be used for
// cleanup: it no longer exists, or the CR has no usable owner reference. Both are terminal
// for this CR; retrying will never make progress.
func isHostedControlPlaneGone(err error) bool {
	return apierrors.IsNotFound(err) || errors.Is(err, errNoHostedControlPlaneOwner)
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

	return nil, errNoHostedControlPlaneOwner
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
