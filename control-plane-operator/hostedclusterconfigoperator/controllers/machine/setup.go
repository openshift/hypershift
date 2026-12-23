package machine

import (
	"context"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/operator"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	kubevirtv1 "kubevirt.io/api/core/v1"
)

const (
	machineInfraRefIndex = "spec.infrastructureRef.name"
	machineNodeRefIndex  = "status.nodeRef.name"
	// mirrorTenantServiceIndex indexes infra mirror Services by the
	// namespace/name of their tenant Service.
	mirrorTenantServiceIndex = "tenantService"
	// endpointSliceServiceIndex indexes tenant EndpointSlices by the
	// namespace/name of their Service.
	endpointSliceServiceIndex      = "service"
	tenantServiceNameLabelKey      = "cluster.x-k8s.io/tenant-service-name"
	tenantServiceNamespaceLabelKey = "cluster.x-k8s.io/tenant-service-namespace"
	clusterNameLabelKey            = "cluster.x-k8s.io/cluster-name"
)

type reconciler struct {
	client              client.Client
	kubevirtInfraClient client.Client
	// tenantClient reads the hosted cluster's EndpointSlices, trimmed to
	// their service name label and endpoint placement.
	tenantClient client.Reader
	hcpKey       client.ObjectKey
	upsert.CreateOrUpdateProvider
}

func Setup(ctx context.Context, opts *operator.HostedClusterConfigOperatorConfig) error {
	// This controller is just needed at kubevirt to manage passthrough
	// endpointslices
	if opts.PlatformType != hyperv1.KubevirtPlatform {
		return nil
	}

	log := ctrl.LoggerFrom(ctx)
	log.Info("Setup")
	kubevirtScheme := runtime.NewScheme()
	_ = corev1.AddToScheme(kubevirtScheme)
	_ = kubevirtv1.AddToScheme(kubevirtScheme)
	_ = discoveryv1.AddToScheme(kubevirtScheme)

	kubevirtHttpClient, err := rest.HTTPClientFor(opts.KubevirtInfraConfig)
	if err != nil {
		return fmt.Errorf("failed creating kubevirt cluster http client: %w", err)
	}

	kubevirtMapper, err := apiutil.NewDynamicRESTMapper(opts.KubevirtInfraConfig, kubevirtHttpClient)
	if err != nil {
		return fmt.Errorf("failed creating kubevirt cluster rest mapper: %w", err)
	}

	hcpKey := client.ObjectKey{
		Namespace: opts.Namespace,
		Name:      opts.HCPName,
	}
	hcp := &hyperv1.HostedControlPlane{}
	// Use uncached client so we don't have to start the cache before read
	// hcp, this is done only at hosted cluster startup so we are not going
	// to hit api server too much.
	if err := opts.CPCluster.GetAPIReader().Get(ctx, hcpKey, hcp); err != nil {
		return fmt.Errorf("failed to get HostedControlPlane: %w", err)
	}

	kubevirtInfraCache, err := cache.New(opts.KubevirtInfraConfig, cache.Options{
		Scheme: kubevirtScheme,
		Mapper: kubevirtMapper,
		DefaultNamespaces: map[string]cache.Config{
			kubevirtInfraNamespace(hcp): cache.Config{}},
	})
	if err != nil {
		return fmt.Errorf("failed building kubevirt infra cache: %w", err)
	}
	if err := kubevirtInfraCache.IndexField(ctx, &corev1.Service{}, mirrorTenantServiceIndex, mirrorTenantServiceKeys); err != nil {
		return fmt.Errorf("failed to index kubevirt services by tenant service: %w", err)
	}
	// if kubevirt infra config is not used, it is being set the same as the mgmt config
	kubevirtInfraClientRestConfig := opts.KubevirtInfraConfig
	kubevirtInfraClientRestConfig.WarningHandler = rest.NoWarnings{}
	kubevirtInfraClient, err := client.New(kubevirtInfraClientRestConfig, client.Options{
		Scheme: kubevirtScheme,
		Mapper: kubevirtMapper,
		Cache:  &client.CacheOptions{Reader: kubevirtInfraCache},
	})
	if err != nil {
		return fmt.Errorf("failed to create kubevirt infra uncached client: %w", err)
	}
	// The manager's cache only holds objects labeled for the HCCO, so tenant
	// EndpointSlices get a dedicated cache. It is added to the manager, so it
	// only runs while this replica leads.
	tenantCache, err := cache.New(opts.Manager.GetConfig(), cache.Options{
		HTTPClient: opts.Manager.GetHTTPClient(),
		Scheme:     opts.Manager.GetScheme(),
		Mapper:     opts.Manager.GetRESTMapper(),
		ByObject: map[client.Object]cache.ByObject{
			&discoveryv1.EndpointSlice{}: {Transform: trimTenantEndpointSlice},
		},
	})
	if err != nil {
		return fmt.Errorf("failed building tenant endpoint slice cache: %w", err)
	}
	if err := tenantCache.IndexField(ctx, &discoveryv1.EndpointSlice{}, endpointSliceServiceIndex, endpointSliceServiceKeys); err != nil {
		return fmt.Errorf("failed to index tenant endpoint slices by service: %w", err)
	}
	if err := opts.Manager.Add(tenantCache); err != nil {
		return fmt.Errorf("failed adding tenant endpoint slice cache: %w", err)
	}

	r := &reconciler{
		client:                 opts.CPCluster.GetClient(),
		kubevirtInfraClient:    kubevirtInfraClient,
		tenantClient:           tenantCache,
		hcpKey:                 hcpKey,
		CreateOrUpdateProvider: opts.TargetCreateOrUpdateProvider,
	}
	c, err := controller.New("machine", opts.Manager, controller.Options{Reconciler: r})
	if err != nil {
		return fmt.Errorf("failed to construct controller: %w", err)
	}

	if err := opts.CPCluster.GetFieldIndexer().IndexField(ctx, &capiv1.Machine{}, machineInfraRefIndex, machineInfraRefKeys); err != nil {
		return fmt.Errorf("failed to index machines by infrastructure reference: %w", err)
	}
	if err := opts.CPCluster.GetFieldIndexer().IndexField(ctx, &capiv1.Machine{}, machineNodeRefIndex, machineNodeRefKeys); err != nil {
		return fmt.Errorf("failed to index machines by node reference: %w", err)
	}

	if err := c.Watch(source.Kind[client.Object](opts.CPCluster.GetCache(), &capiv1.Machine{}, &handler.EnqueueRequestForObject{})); err != nil {
		return fmt.Errorf("failed to watch Machines: %w", err)
	}
	go func() {
		_ = kubevirtInfraCache.Start(ctx)
	}()
	allNodes := func(watchContext context.Context, obj client.Object) []reconcile.Request {
		return r.allMachines(watchContext)
	}
	isKCCMService := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		serviceLabels := obj.GetLabels()
		if len(serviceLabels) == 0 {
			return false
		}
		_, ok := serviceLabels[tenantServiceNameLabelKey]
		if !ok {
			return false
		}
		obtainedClusterName, ok := serviceLabels[clusterNameLabelKey]
		if !ok || obtainedClusterName != hcp.Labels[clusterNameLabelKey] {
			return false
		}
		return true
	})
	if err := c.Watch(source.Kind[client.Object](kubevirtInfraCache, &corev1.Service{}, handler.EnqueueRequestsFromMapFunc(allNodes), isKCCMService)); err != nil {
		return fmt.Errorf("failed to watch kubevirt services: %w", err)
	}

	// Reconcile the Machines on the tenant nodes whose endpoints of a Service
	// with an externalTrafficPolicy Local mirror changed.
	if err := c.Watch(source.Kind[client.Object](tenantCache, &discoveryv1.EndpointSlice{}, r.tenantEndpointSliceHandler(hcp))); err != nil {
		return fmt.Errorf("failed to watch tenant endpoint slices: %w", err)
	}

	// Reconcile the corresponding Machine when its VMI changes placement.
	if err := c.Watch(source.Kind[client.Object](kubevirtInfraCache, &kubevirtv1.VirtualMachineInstance{}, handler.EnqueueRequestsFromMapFunc(r.machinesForVMI(hcp.Namespace)), vmiPlacementPredicate())); err != nil {
		return fmt.Errorf("failed to watch kubevirt VMIs: %w", err)
	}

	return nil
}

func (r *reconciler) machinesForVMI(namespace string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		machineList := &capiv1.MachineList{}
		if err := r.client.List(ctx, machineList, client.InNamespace(namespace), client.MatchingFields{machineInfraRefIndex: obj.GetName()}); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "failed listing machines at kubevirt VMI watch function")
			return nil
		}
		var requests []reconcile.Request
		for _, machine := range machineList.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&machine)})
		}
		return requests
	}
}

// vmiPlacementPredicate only passes VMI events that change the infra node
// hosting the VMI, so EndpointSlices are not rewritten on every status update.
func vmiPlacementPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return vmiNodeName(e.Object) != "" },
		UpdateFunc: vmiPlacementChanged,
		DeleteFunc: func(e event.DeleteEvent) bool { return vmiNodeName(e.Object) != "" },
	}
}

func vmiPlacementChanged(e event.UpdateEvent) bool {
	return vmiNodeName(e.ObjectOld) != vmiNodeName(e.ObjectNew)
}

func vmiNodeName(obj client.Object) string {
	vmi, ok := obj.(*kubevirtv1.VirtualMachineInstance)
	if !ok || vmi == nil {
		return ""
	}
	return vmi.Status.NodeName
}

func machineInfraRefKeys(obj client.Object) []string {
	machine, ok := obj.(*capiv1.Machine)
	if !ok || machine.Spec.InfrastructureRef.Name == "" {
		return nil
	}
	return []string{machine.Spec.InfrastructureRef.Name}
}

func (r *reconciler) allMachines(ctx context.Context) []reconcile.Request {
	machineList := &capiv1.MachineList{}
	if err := r.client.List(ctx, machineList); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed listing machines at kubevirt watch function")
		return nil
	}
	requests := []reconcile.Request{}
	for _, machine := range machineList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: machine.Namespace,
				Name:      machine.Name,
			},
		})
	}
	return requests
}

// tenantEndpointSliceHandler requeues the Machines a tenant EndpointSlice
// event can add to or remove from a Local mirror.
func (r *reconciler) tenantEndpointSliceHandler(hcp *hyperv1.HostedControlPlane) handler.EventHandler {
	enqueue := func(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], oldObj, newObj client.Object) {
		for _, request := range r.machinesForTenantEndpointChange(ctx, hcp, oldObj, newObj) {
			q.Add(request)
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, nil, e.Object)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.ObjectOld, e.ObjectNew)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, e.Object, nil)
		},
		GenericFunc: func(ctx context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(ctx, q, nil, e.Object)
		},
	}
}

// tenantSliceSummary is what a tenant EndpointSlice contributes to endpoint
// locality: its Service, IP family and endpoints by node.
type tenantSliceSummary struct {
	namespace   string
	serviceName string
	addressType discoveryv1.AddressType
	byNode      map[string]tenantLocality
}

func summarizeTenantSlice(obj client.Object) *tenantSliceSummary {
	slice, ok := obj.(*discoveryv1.EndpointSlice)
	if !ok || slice == nil || slice.Labels[discoveryv1.LabelServiceName] == "" {
		return nil
	}
	summary := &tenantSliceSummary{
		namespace:   slice.Namespace,
		serviceName: slice.Labels[discoveryv1.LabelServiceName],
		addressType: slice.AddressType,
		byNode:      map[string]tenantLocality{},
	}
	addTenantEndpointsByNode(summary.byNode, slice)
	return summary
}

// machinesForTenantEndpointChange returns the Machines on the tenant nodes
// whose endpoints changed between oldObj and newObj, either of which may be
// nil, for a Service that has a Local mirror. When the slice moves to another
// Service, every node of the former and new Service is affected.
func (r *reconciler) machinesForTenantEndpointChange(ctx context.Context, hcp *hyperv1.HostedControlPlane, oldObj, newObj client.Object) []reconcile.Request {
	oldSummary, newSummary := summarizeTenantSlice(oldObj), summarizeTenantSlice(newObj)
	nodes := sets.New[string]()
	sameService := oldSummary != nil && newSummary != nil &&
		oldSummary.namespace == newSummary.namespace &&
		oldSummary.serviceName == newSummary.serviceName &&
		oldSummary.addressType == newSummary.addressType
	if sameService {
		for node := range oldSummary.byNode {
			if oldSummary.byNode[node] != newSummary.byNode[node] {
				nodes.Insert(node)
			}
		}
		for node := range newSummary.byNode {
			if oldSummary.byNode[node] != newSummary.byNode[node] {
				nodes.Insert(node)
			}
		}
		if nodes.Len() == 0 || !r.hasLocalMirror(ctx, hcp, newSummary) {
			return nil
		}
	} else {
		for _, summary := range []*tenantSliceSummary{oldSummary, newSummary} {
			if summary != nil && len(summary.byNode) > 0 && r.hasLocalMirror(ctx, hcp, summary) {
				nodes.Insert(sets.KeySet(summary.byNode).UnsortedList()...)
			}
		}
	}

	var requests []reconcile.Request
	for _, node := range sets.List(nodes) {
		machineList := &capiv1.MachineList{}
		if err := r.client.List(ctx, machineList, client.InNamespace(hcp.Namespace), client.MatchingFields{machineNodeRefIndex: node}); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "failed listing machines at tenant endpoint slice watch function", "node", node)
			continue
		}
		for _, machine := range machineList.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&machine)})
		}
	}
	return requests
}

// hasLocalMirror reports whether the tenant Service of a slice has a mirror
// Service that needs tenant endpoint locality.
func (r *reconciler) hasLocalMirror(ctx context.Context, hcp *hyperv1.HostedControlPlane, summary *tenantSliceSummary) bool {
	services := &corev1.ServiceList{}
	if err := r.kubevirtInfraClient.List(ctx, services, client.InNamespace(kubevirtInfraNamespace(hcp)),
		client.MatchingFields{mirrorTenantServiceIndex: summary.namespace + "/" + summary.serviceName},
		client.MatchingLabels{clusterNameLabelKey: hcp.Labels[clusterNameLabelKey]},
	); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed listing kubevirt services at tenant endpoint slice watch function")
		return false
	}
	for i := range services.Items {
		if requiresTenantEndpointLocality(&services.Items[i]) {
			return true
		}
	}
	return false
}

func mirrorTenantServiceKeys(obj client.Object) []string {
	name, namespace := obj.GetLabels()[tenantServiceNameLabelKey], obj.GetLabels()[tenantServiceNamespaceLabelKey]
	if name == "" || namespace == "" {
		return nil
	}
	return []string{namespace + "/" + name}
}

func endpointSliceServiceKeys(obj client.Object) []string {
	name := obj.GetLabels()[discoveryv1.LabelServiceName]
	if name == "" {
		return nil
	}
	return []string{obj.GetNamespace() + "/" + name}
}

func machineNodeRefKeys(obj client.Object) []string {
	machine, ok := obj.(*capiv1.Machine)
	if !ok || !machine.Status.NodeRef.IsDefined() {
		return nil
	}
	return []string{machine.Status.NodeRef.Name}
}

// trimTenantEndpointSlice keeps only what endpoint locality needs, so caching
// every EndpointSlice of the hosted cluster stays small.
func trimTenantEndpointSlice(obj interface{}) (interface{}, error) {
	slice, ok := obj.(*discoveryv1.EndpointSlice)
	if !ok {
		return obj, nil
	}
	trimmed := &discoveryv1.EndpointSlice{
		TypeMeta: slice.TypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Name:              slice.Name,
			Namespace:         slice.Namespace,
			UID:               slice.UID,
			ResourceVersion:   slice.ResourceVersion,
			DeletionTimestamp: slice.DeletionTimestamp,
		},
		AddressType: slice.AddressType,
	}
	if serviceName, ok := slice.Labels[discoveryv1.LabelServiceName]; ok {
		trimmed.Labels = map[string]string{discoveryv1.LabelServiceName: serviceName}
	}
	if len(slice.Endpoints) > 0 {
		trimmed.Endpoints = make([]discoveryv1.Endpoint, 0, len(slice.Endpoints))
		for _, endpoint := range slice.Endpoints {
			trimmed.Endpoints = append(trimmed.Endpoints, discoveryv1.Endpoint{
				NodeName:   endpoint.NodeName,
				Conditions: endpoint.Conditions,
			})
		}
	}
	return trimmed, nil
}
