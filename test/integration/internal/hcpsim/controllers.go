//go:build hcpsim

package hcpsim

import (
	"context"
	"fmt"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kas"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/controllers/resources/configuration"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool"
	"github.com/openshift/hypershift/pkg/manifests"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	fakerelease "github.com/openshift/hypershift/support/releaseinfo/fake"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	"github.com/openshift/hypershift/support/upsert"
	fakemetadata "github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	docker10 "github.com/openshift/api/image/docker10"

	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// GuestPolicyRequeue accelerates the production HCCO periodic reconciliation.
const GuestPolicyRequeue = 2 * time.Second

// startControllers runs the selected production steps after the input is in place.
// HO, CPO and HCCO use narrower watches than their full operator binaries.
func (e *Environment) startControllers(ctx context.Context, scenario Scenario) error {
	topology := scenario.Topology
	manager, err := ctrl.NewManager(e.managementConfig, ctrl.Options{
		Scheme: api.Scheme, Metrics: metricsserver.Options{BindAddress: "0"},
		// Each spec has its own manager, with no shared metrics server.
		Controller: controllerconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		return fmt.Errorf("create simulator controller manager: %w", err)
	}
	management := manager.GetClient()
	if err := registerController(ctx, manager, "simulator-hcp", &hyperv1.HostedCluster{}, 0, func(ctx context.Context, hc *hyperv1.HostedCluster) error {
		return hostedcluster.ReconcileSimulatorHCP(ctx, management, hc, manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name))
	}); err != nil {
		return err
	}
	if topology.IgnitionConfig {
		if err := registerController(ctx, manager, "simulator-ignition-config", &hyperv1.HostedControlPlane{}, 0, func(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
			return hostedcontrolplane.ReconcileSimulatorIgnitionConfig(ctx, management, hcp)
		}); err != nil {
			return err
		}
	}
	if topology.KubeAPIServerConfig {
		if err := registerController(ctx, manager, "simulator-kas-config", &hyperv1.HostedControlPlane{}, 0, func(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
			return kas.ReconcileSimulatorConfig(ctx, management, hcp, scenario.ReleaseImages)
		}); err != nil {
			return err
		}
	}
	if scenario.WorkerSecurityGroupEC2 != nil {
		if err := registerController(ctx, manager, "simulator-worker-security-group", &hyperv1.HostedControlPlane{}, 0, func(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
			return hostedcontrolplane.ReconcileSimulatorDefaultSecurityGroup(ctx, management, hcp, scenario.WorkerSecurityGroupEC2)
		}); err != nil {
			return err
		}
	}
	if len(scenario.CPOWorkloads) > 0 {
		apply := upsert.NewApplyProvider(false)
		// The real CPO periodically revisits component dependencies. Use a short
		// interval here so specs can supply dependency state after starting.
		if err := registerController(ctx, manager, "simulator-cpo-workloads", &hyperv1.HostedControlPlane{}, 2*time.Second, func(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
			cp := component.ControlPlaneContext{
				Context: ctx, ApplyProvider: apply, Client: management, HCP: hcp,
				ReleaseImageProvider: scenario.ReleaseImages, UserReleaseImageProvider: scenario.ReleaseImages,
			}
			for _, workload := range scenario.CPOWorkloads {
				if err := workload.Reconcile(cp); err != nil {
					return fmt.Errorf("reconcile CPO workload %s: %w", workload.Name(), err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if topology.GuestImagePolicy {
		hosted := configuration.NewHostedCluster(e.Guest, upsert.New(false).CreateOrUpdate)
		if err := registerController(ctx, manager, "simulator-guest-image-policy", &hyperv1.HostedControlPlane{}, GuestPolicyRequeue, func(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
			return configuration.ReconcileImagePolicy(ctx, hosted, hcp.Spec.ImageContentSources)
		}); err != nil {
			return err
		}
	}
	if topology.Workers {
		r := &nodepool.NodePoolReconciler{
			Client: manager.GetClient(), ReleaseProvider: &fakerelease.FakeReleaseProvider{Version: "4.22.15"},
			HypershiftOperatorImage: "images.example.invalid/hypershift-operator:fixture", CreateOrUpdateProvider: upsert.New(false),
			ImageMetadataProvider: &fakemetadata.FakeRegistryClientImageMetadataProvider{Result: &dockerv1client.DockerImageConfig{Config: &docker10.DockerConfig{}}},
		}
		if err := r.SetupSimulatorAWSWithManager(manager); err != nil {
			return fmt.Errorf("register NodePool controller: %w", err)
		}
		if _, err := manager.GetCache().GetInformer(ctx, &hyperv1.NodePool{}, cache.BlockUntilSynced(false)); err != nil {
			return fmt.Errorf("prepare NodePool informer: %w", err)
		}
	}
	managerCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopped := make(chan struct{})
	var managerErr error
	go func() {
		managerErr = manager.Start(managerCtx)
		close(stopped)
	}()
	e.cleanup = append(e.cleanup, func() error {
		cancel()
		select {
		case <-stopped:
			return managerErr
		case <-time.After(10 * time.Second):
			return fmt.Errorf("timed out stopping simulator controller manager")
		}
	})
	readyCtx, stopWaiting := context.WithTimeout(ctx, EventuallyTimeout)
	defer stopWaiting()
	ready := make(chan struct{})
	go func() {
		if manager.GetCache().WaitForCacheSync(readyCtx) {
			close(ready)
		}
	}()
	select {
	case <-stopped:
		if managerErr != nil {
			return fmt.Errorf("start simulator controller manager: %w", managerErr)
		}
		return fmt.Errorf("simulator controller manager exited before cache synchronization")
	case <-ready:
	case <-readyCtx.Done():
		return fmt.Errorf("wait for simulator controller cache: %w", readyCtx.Err())
	}
	return nil
}

func registerController[T client.Object](ctx context.Context, manager ctrl.Manager, name string, object T, requeueAfter time.Duration, apply func(context.Context, T) error) error {
	// Install the informer before Start so cache synchronization cannot succeed on an empty cache.
	if _, err := manager.GetCache().GetInformer(ctx, object, cache.BlockUntilSynced(false)); err != nil {
		return fmt.Errorf("prepare %s informer: %w", name, err)
	}
	management := manager.GetClient()
	err := ctrl.NewControllerManagedBy(manager).Named(name).For(object).Complete(reconcile.Func(func(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
		current := object.DeepCopyObject().(T)
		if err := management.Get(ctx, request.NamespacedName, current); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if err := apply(ctx, current); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}))
	if err != nil {
		return fmt.Errorf("register %s: %w", name, err)
	}
	return nil
}
