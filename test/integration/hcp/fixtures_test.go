//go:build hcpsim

package hcp

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/integration/internal/hcpsim"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
)

func hostedClusterFixture() *hyperv1.HostedCluster {
	route := hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}
	return &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "simulator", Namespace: "clusters"},
		Spec: hyperv1.HostedClusterSpec{
			Release:    hyperv1.Release{Image: "release.example.invalid/ocp:4.22.0"},
			PullSecret: corev1.LocalObjectReference{Name: "pull-secret"},
			InfraID:    "simulator",
			ClusterID:  "00000000-0000-0000-0000-000000000001",
			DNS:        hyperv1.DNSSpec{BaseDomain: "example.invalid"},
			Platform:   hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
			Services: []hyperv1.ServicePublishingStrategyMapping{
				{Service: hyperv1.APIServer, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer}},
				{Service: hyperv1.Ignition, ServicePublishingStrategy: route},
				{Service: hyperv1.OAuthServer, ServicePublishingStrategy: route},
				{Service: hyperv1.Konnectivity, ServicePublishingStrategy: route},
			},
			Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed, Managed: &hyperv1.ManagedEtcdSpec{
				Storage: hyperv1.ManagedEtcdStorageSpec{Type: hyperv1.PersistentVolumeEtcdStorage, PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{
					StorageClassName: ptr.To("standard"), Size: ptr.To(resource.MustParse("4Gi")),
				}},
			}},
		},
	}
}

func managementMirrors() hcpsim.Scenario {
	return hcpsim.Scenario{Topology: hcpsim.Topology{ManagementMirrors: true}}
}

func hostedControlPlane(hc *hyperv1.HostedCluster) hcpsim.Scenario {
	return hcpsim.Scenario{
		HostedCluster: hc,
		Topology:      hcpsim.Topology{HostedControlPlane: true},
	}
}

func hostedMirrors(hc *hyperv1.HostedCluster) hcpsim.Scenario {
	scenario := hostedControlPlane(hc)
	scenario.Topology.Guest = true
	scenario.Topology.IgnitionConfig = true
	scenario.Topology.GuestImagePolicy = true
	return scenario
}

func workerRollout(hc *hyperv1.HostedCluster) hcpsim.Scenario {
	scenario := hostedMirrors(hc)
	scenario.Topology.Workers = true
	return scenario
}

func updateHostedCluster(ctx context.Context, env *hcpsim.Environment, mutate func(*hyperv1.HostedCluster)) {
	GinkgoHelper()
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		hc := &hyperv1.HostedCluster{}
		if err := env.Management.Get(ctx, env.HostedCluster, hc); err != nil {
			return err
		}
		mutate(hc)
		return env.Management.Update(ctx, hc)
	})).To(Succeed())
}
