package machine

import (
	"context"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/operator"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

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
	machineInfraRefIndex      = "spec.infrastructureRef.name"
	tenantServiceNameLabelKey = "cluster.x-k8s.io/tenant-service-name"
	clusterNameLabelKey       = "cluster.x-k8s.io/cluster-name"
)

type reconciler struct {
	client              client.Client
	kubevirtInfraClient client.Client
	hcpKey              client.ObjectKey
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
	r := &reconciler{
		client:                 opts.CPCluster.GetClient(),
		kubevirtInfraClient:    kubevirtInfraClient,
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

	if err := c.Watch(source.Kind[client.Object](opts.CPCluster.GetCache(), &capiv1.Machine{}, &handler.EnqueueRequestForObject{})); err != nil {
		return fmt.Errorf("failed to watch Machines: %w", err)
	}
	go func() {
		_ = kubevirtInfraCache.Start(ctx)
	}()
	allNodes := func(watchContext context.Context, obj client.Object) []reconcile.Request {
		machineList := &capiv1.MachineList{}
		if err := r.client.List(watchContext, machineList); err != nil {
			log.Error(err, "failed listing machines at kubevirt service watch function")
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
