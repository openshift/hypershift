package hostedclustersourced

import (
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/azureutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestIsSupportedByHC(t *testing.T) {
	testCases := []struct {
		name     string
		setARO   bool
		platform hyperv1.PlatformSpec
		expected bool
	}{
		{
			name: "When the platform is GCP, it should be supported",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
			},
			expected: true,
		},
		{
			name: "When the platform is ARO-HCP, it should be supported",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{
					AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
						AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
					},
				},
			},
			expected: true,
		},
		{
			name: "When ARO-HCP has a nil Azure spec, it should fall back to the env var",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
			},
			setARO:   true,
			expected: true,
		},
		{
			name: "When the platform is self-managed Azure, it should not be supported",
			platform: hyperv1.PlatformSpec{
				Type:  hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{},
			},
			expected: false,
		},
		{
			name: "When the platform is AWS, it should not be supported",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setARO {
				azureutil.SetAsAroHCPTest(t)
			}
			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: tc.platform,
				},
			}
			if got := IsSupportedByHC(hc); got != tc.expected {
				t.Errorf("expected %t but got %t", tc.expected, got)
			}
		})
	}
}

func TestIsSupportedByHCP(t *testing.T) {
	testCases := []struct {
		name     string
		setARO   bool
		platform hyperv1.PlatformSpec
		expected bool
	}{
		{
			name: "When the platform is GCP, it should be supported",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
			},
			expected: true,
		},
		{
			name: "When the platform is ARO-HCP, it should be supported",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{
					AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
						AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
					},
				},
			},
			expected: true,
		},
		{
			name: "When ARO-HCP has a nil Azure spec, it should fall back to the env var",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
			},
			setARO:   true,
			expected: true,
		},
		{
			name: "When the platform is self-managed Azure, it should not be supported",
			platform: hyperv1.PlatformSpec{
				Type:  hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{},
			},
			expected: false,
		},
		{
			name: "When the platform is AWS, it should not be supported",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setARO {
				azureutil.SetAsAroHCPTest(t)
			}
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: tc.platform,
				},
			}
			if got := IsSupportedByHCP(hcp); got != tc.expected {
				t.Errorf("expected %t but got %t", tc.expected, got)
			}
		})
	}
}
