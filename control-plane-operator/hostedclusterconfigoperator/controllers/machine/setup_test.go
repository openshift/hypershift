package machine

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/client/clientset/clientset/scheme"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/operator"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

func TestSetup(t *testing.T) {
	g := NewWithT(t)

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1",
			Name:      "cluster1",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.KubevirtPlatform,
				Kubevirt: &hyperv1.KubevirtPlatformSpec{
					GenerateID: "foobar",
				},
			},
		},
	}
	controlPlaneClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(hcp).Build()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	err := Setup(ctx, &operator.HostedClusterConfigOperatorConfig{
		Manager:                      &setupTestManager{},
		CPCluster:                    &setupTestCluster{apiReader: controlPlaneClient, client: controlPlaneClient},
		KubevirtInfraConfig:          &rest.Config{Host: "http://127.0.0.1:1"},
		TargetCreateOrUpdateProvider: &simpleCreateOrUpdater{},
		HCPName:                      hcp.Name,
		Namespace:                    hcp.Namespace,
		PlatformType:                 hyperv1.KubevirtPlatform,
	})

	g.Expect(err).NotTo(HaveOccurred())
}

type setupTestManager struct {
	manager.Manager
}

func (m *setupTestManager) Add(manager.Runnable) error {
	return nil
}

func (m *setupTestManager) GetControllerOptions() config.Controller {
	return config.Controller{SkipNameValidation: ptr.To(true)}
}

type setupTestCluster struct {
	cluster.Cluster
	apiReader client.Reader
	client    client.Client
}

func (c *setupTestCluster) GetAPIReader() client.Reader {
	return c.apiReader
}

func (c *setupTestCluster) GetClient() client.Client {
	return c.client
}

func (c *setupTestCluster) GetCache() cache.Cache {
	return nil
}
