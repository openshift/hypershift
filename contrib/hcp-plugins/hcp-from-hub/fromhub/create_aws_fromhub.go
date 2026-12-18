package fromhub

import (
	"fmt"
	"strings"

	"github.com/openshift/hypershift/cmd/cluster/core"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const oidcStorageProviderS3ConfigMap = "oidc-storage-provider-s3-config"

// fromHubAWSOIDC holds hosting-cluster OIDC S3 settings for AWS from-hub create.
// core AWS create discovers these from kube-public/oidc-storage-provider-s3-config
// on the management cluster; from-hub supplies them explicitly instead of using
// the hub kubeconfig.
type fromHubAWSOIDC struct {
	BucketName string
	Region     string
}

func (o *fromHubAWSOIDC) validate() error {
	return requireAWSOIDCS3Flags(o.BucketName, o.Region)
}

// fromHubOIDCClientProvider returns a management-cluster client that serves only
// the OIDC S3 ConfigMap expected by cmd/infra/aws CreateIAM.
func fromHubOIDCClientProvider(oidc fromHubAWSOIDC) *core.ClientProvider {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-public",
			Name:      oidcStorageProviderS3ConfigMap,
		},
		Data: map[string]string{
			"name":   strings.TrimSpace(oidc.BucketName),
			"region": strings.TrimSpace(oidc.Region),
		},
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	return &core.ClientProvider{
		ControllerRuntimeClient: func(string) (crclient.Client, error) {
			return client, nil
		},
		KubernetesClientSet: func(string) (kubernetes.Interface, error) {
			return nil, fmt.Errorf("kubernetes clientset is not available for from-hub create")
		},
		Config: func(string) (*rest.Config, error) {
			return nil, fmt.Errorf("rest config is not available for from-hub create")
		},
		ImpersonatedClient: func(string, string) (crclient.Client, error) {
			return nil, fmt.Errorf("impersonated client is not available for from-hub create")
		},
	}
}
