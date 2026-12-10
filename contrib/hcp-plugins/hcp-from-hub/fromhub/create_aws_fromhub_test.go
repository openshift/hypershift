package fromhub

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stretchr/testify/require"
)

func TestFromHubAWSOIDCValidate(t *testing.T) {
	t.Run("When bucket and region are set, it should return nil", func(t *testing.T) {
		oidc := fromHubAWSOIDC{BucketName: "bucket", Region: "us-east-1"}
		require.NoError(t, oidc.validate())
	})

	t.Run("When OIDC fields are incomplete, it should return an error", func(t *testing.T) {
		oidc := fromHubAWSOIDC{BucketName: "bucket"}
		err := oidc.validate()
		require.Error(t, err)
		require.Contains(t, err.Error(), "--oidc-storage-provider-s3-region")
	})
}

func TestFromHubOIDCClientProvider(t *testing.T) {
	t.Run("When CreateIAM looks up the OIDC ConfigMap, it should return the from-hub flag values", func(t *testing.T) {
		provider := fromHubOIDCClientProvider(fromHubAWSOIDC{
			BucketName: "hosting-oidc-bucket",
			Region:     "us-west-2",
		})
		client, err := provider.ControllerRuntimeClientFor("")
		require.NoError(t, err)

		cm := &corev1.ConfigMap{}
		require.NoError(t, client.Get(context.Background(), crclient.ObjectKey{
			Namespace: "kube-public",
			Name:      oidcStorageProviderS3ConfigMap,
		}, cm))
		require.Equal(t, "hosting-oidc-bucket", cm.Data["name"])
		require.Equal(t, "us-west-2", cm.Data["region"])
	})

	t.Run("When Kubernetes clientset is requested, it should return an error", func(t *testing.T) {
		provider := fromHubOIDCClientProvider(fromHubAWSOIDC{BucketName: "b", Region: "r"})
		_, err := provider.KubernetesClientSet("")
		require.Error(t, err)
	})
}
