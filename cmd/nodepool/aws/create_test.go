package aws

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/cmd/nodepool/core"
	"github.com/openshift/hypershift/support/testutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/spf13/pflag"
)

// TestCreateNodePool_When_flags_are_parsed_it_should_generate_correct_nodepool tests the full CLI flag parsing → Validate() → Complete() → NodePool manifest generation flow.
func TestCreateNodePool_When_flags_are_parsed_it_should_generate_correct_nodepool(t *testing.T) {
	for _, testCase := range []struct {
		name string
		args []string
	}{
		{
			name: "When minimal configuration is provided, it should generate correct nodepool",
			args: []string{
				"--instance-type=m5.large",
				"--subnet-id=subnet-test123",
			},
		},
		{
			name: "When full configuration is provided, it should generate correct nodepool",
			args: []string{
				"--instance-type=m5.xlarge",
				"--subnet-id=subnet-test456",
				"--securitygroup-id=sg-test789",
				"--instance-profile=test-worker-profile",
				"--root-volume-type=gp3",
				"--root-volume-size=150",
				"--root-volume-iops=5000",
				"--root-volume-kms-key=arn:aws:kms:us-east-1:123456789012:key/test-key",
			},
		},
		{
			name: "When custom root volume configuration is provided, it should generate correct nodepool",
			args: []string{
				"--instance-type=m6g.large",
				"--subnet-id=subnet-arm64",
				"--root-volume-type=io2",
				"--root-volume-size=200",
				"--root-volume-iops=10000",
			},
		},
		{
			name: "When network interface type EFA is provided, it should generate correct nodepool",
			args: []string{
				"--instance-type=c5n.9xlarge",
				"--subnet-id=subnet-test123",
				"--network-interface-type=EFA",
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := t.Context()

			// Setup flag parsing
			flags := pflag.NewFlagSet(testCase.name, pflag.ContinueOnError)
			coreOpts := &core.CreateNodePoolOptions{
				Name:        "test-nodepool",
				Namespace:   "clusters",
				ClusterName: "test-cluster",
				Replicas:    3,
				Arch:        "amd64",
			}
			awsOpts := DefaultOptions()

			// Bind flags
			BindDeveloperOptions(awsOpts, flags)

			// Parse flags
			if err := flags.Parse(testCase.args); err != nil {
				t.Fatalf("failed to parse flags: %v", err)
			}

			// Validate
			validOpts, err := awsOpts.Validate(ctx, coreOpts)
			if err != nil {
				t.Fatalf("validation failed: %v", err)
			}

			// Complete
			completedOpts, err := validOpts.Complete(ctx, coreOpts)
			if err != nil {
				t.Fatalf("completion failed: %v", err)
			}

			// Generate NodePool
			nodePool := &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch: coreOpts.Arch,
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
				},
			}

			// Create fake HostedCluster
			hcluster := &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					InfraID: "test-infra",
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
								Subnet: &hyperv1.AWSResourceReference{
									ID: strPtr("subnet-default"),
								},
							},
						},
					},
				},
			}

			if err := completedOpts.UpdateNodePool(ctx, nodePool, hcluster, nil); err != nil {
				t.Fatalf("failed to update nodepool: %v", err)
			}

			// Compare with fixture
			testutil.CompareWithFixture(t, nodePool.Spec.Platform.AWS)
		})
	}
}

// TestValidate_When_root_volume_size_is_too_small_it_should_return_error tests validation error cases.
func TestValidate_When_root_volume_size_is_too_small_it_should_return_error(t *testing.T) {
	t.Run("When root volume size is too small, it should return an error", func(t *testing.T) {
		opts := DefaultOptions()
		opts.RootVolumeSize = 7 // Less than minimum of 8

		_, err := opts.Validate(t.Context(), nil)
		if err == nil {
			t.Fatal("expected validation to fail for root volume size < 8")
		}

		expectedError := "root volume size must be at least 8 GB, got 7"
		if err.Error() != expectedError {
			t.Fatalf("expected error %q, got %q", expectedError, err.Error())
		}
	})

	t.Run("When networkInterfaceType is invalid, it should return an error", func(t *testing.T) {
		opts := DefaultOptions()
		opts.NetworkInterfaceType = "invalid"

		_, err := opts.Validate(t.Context(), nil)
		if err == nil {
			t.Fatal("expected validation to fail for invalid networkInterfaceType")
		}

		expectedError := `invalid network interface type "invalid", must be "ENA" or "EFA"`
		if err.Error() != expectedError {
			t.Fatalf("expected error %q, got %q", expectedError, err.Error())
		}
	})
}

// TestValidate_When_root_volume_size_is_valid_it_should_succeed tests validation success cases.
func TestValidate_When_root_volume_size_is_valid_it_should_succeed(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		size                 int64
		networkInterfaceType string
	}{
		{"When root volume size is minimum, it should succeed", 8, ""},
		{"When root volume size is default, it should succeed", 120, ""},
		{"When root volume size is large, it should succeed", 1000, ""},
		{"When networkInterfaceType is ENA, it should succeed", 120, "ENA"},
		{"When networkInterfaceType is EFA, it should succeed", 120, "EFA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := DefaultOptions()
			opts.RootVolumeSize = tc.size
			opts.NetworkInterfaceType = tc.networkInterfaceType

			_, err := opts.Validate(t.Context(), nil)
			if err != nil {
				t.Fatalf("expected validation to succeed, got error: %v", err)
			}
		})
	}
}

// TestCompletedAWSPlatformCreateOptions_UpdateNodePool tests UpdateNodePool defaulting and field mapping.
func TestCompletedAWSPlatformCreateOptions_UpdateNodePool(t *testing.T) {
	t.Run("When instance profile is empty, it should default to infraID", func(t *testing.T) {
		ctx := t.Context()
		opts := &CompletedAWSPlatformCreateOptions{
			completedAWSPlatformCreateOptions: &completedAWSPlatformCreateOptions{
				AWSPlatformCreateOptions: &AWSPlatformCreateOptions{
					InstanceProfile: "", // Empty
					SubnetID:        "subnet-test",
					InstanceType:    "m5.large",
					RootVolumeType:  "gp3",
					RootVolumeSize:  120,
				},
			},
		}

		nodePool := &hyperv1.NodePool{
			Spec: hyperv1.NodePoolSpec{
				Arch: "amd64",
			},
		}

		hcluster := &hyperv1.HostedCluster{
			Spec: hyperv1.HostedClusterSpec{
				InfraID: "test-infra-id",
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
				},
			},
		}

		if err := opts.UpdateNodePool(ctx, nodePool, hcluster, nil); err != nil {
			t.Fatalf("failed to update nodepool: %v", err)
		}

		if nodePool.Spec.Platform.AWS.InstanceProfile != "test-infra-id-worker" {
			t.Errorf("expected instance profile to be 'test-infra-id-worker', got %q", nodePool.Spec.Platform.AWS.InstanceProfile)
		}
	})

	t.Run("When subnet is empty, it should use hostedcluster subnet", func(t *testing.T) {
		ctx := t.Context()
		opts := &CompletedAWSPlatformCreateOptions{
			completedAWSPlatformCreateOptions: &completedAWSPlatformCreateOptions{
				AWSPlatformCreateOptions: &AWSPlatformCreateOptions{
					SubnetID:       "", // Empty
					InstanceType:   "m5.large",
					RootVolumeType: "gp3",
					RootVolumeSize: 120,
				},
			},
		}

		nodePool := &hyperv1.NodePool{
			Spec: hyperv1.NodePoolSpec{
				Arch: "amd64",
			},
		}

		hcluster := &hyperv1.HostedCluster{
			Spec: hyperv1.HostedClusterSpec{
				InfraID: "test-infra",
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS: &hyperv1.AWSPlatformSpec{
						CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
							Subnet: &hyperv1.AWSResourceReference{
								ID: strPtr("subnet-from-hostedcluster"),
							},
						},
					},
				},
			},
		}

		if err := opts.UpdateNodePool(ctx, nodePool, hcluster, nil); err != nil {
			t.Fatalf("failed to update nodepool: %v", err)
		}

		if *nodePool.Spec.Platform.AWS.Subnet.ID != "subnet-from-hostedcluster" {
			t.Errorf("expected subnet ID to be 'subnet-from-hostedcluster', got %q", *nodePool.Spec.Platform.AWS.Subnet.ID)
		}
	})

	for _, tc := range []struct {
		name                 string
		arch                 string
		expectedInstanceType string
	}{
		{"When arch is amd64 and instance type is empty, it should default to m5.large", "amd64", "m5.large"},
		{"When arch is arm64 and instance type is empty, it should default to m6g.large", "arm64", "m6g.large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			opts := &CompletedAWSPlatformCreateOptions{
				completedAWSPlatformCreateOptions: &completedAWSPlatformCreateOptions{
					AWSPlatformCreateOptions: &AWSPlatformCreateOptions{
						InstanceType:   "", // Empty
						SubnetID:       "subnet-test",
						RootVolumeType: "gp3",
						RootVolumeSize: 120,
					},
				},
			}

			nodePool := &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch: tc.arch,
				},
			}

			hcluster := &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					InfraID: "test-infra",
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
			}

			if err := opts.UpdateNodePool(ctx, nodePool, hcluster, nil); err != nil {
				t.Fatalf("failed to update nodepool: %v", err)
			}

			if nodePool.Spec.Platform.AWS.InstanceType != tc.expectedInstanceType {
				t.Errorf("expected instance type to be %q, got %q", tc.expectedInstanceType, nodePool.Spec.Platform.AWS.InstanceType)
			}
		})
	}

	for _, tc := range []struct {
		name                 string
		networkInterfaceType string
		expected             hyperv1.AWSNetworkInterfaceType
	}{
		{
			name:                 "When networkInterfaceType is EFA, it should set EFA",
			networkInterfaceType: "EFA",
			expected:             hyperv1.AWSNetworkInterfaceTypeEFA,
		},
		{
			name:                 "When networkInterfaceType is ENA, it should set ENA",
			networkInterfaceType: "ENA",
			expected:             hyperv1.AWSNetworkInterfaceTypeENA,
		},
		{
			name:                 "When networkInterfaceType is empty, it should leave field empty",
			networkInterfaceType: "",
			expected:             "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := &CompletedAWSPlatformCreateOptions{
				completedAWSPlatformCreateOptions: &completedAWSPlatformCreateOptions{
					AWSPlatformCreateOptions: &AWSPlatformCreateOptions{
						SubnetID:             "subnet-test",
						InstanceType:         "c5n.9xlarge",
						RootVolumeType:       "gp3",
						RootVolumeSize:       120,
						NetworkInterfaceType: tc.networkInterfaceType,
					},
				},
			}
			nodePool := &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch: "amd64",
				},
			}
			hcluster := &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					InfraID: "test-infra",
				},
			}

			if err := opts.UpdateNodePool(t.Context(), nodePool, hcluster, nil); err != nil {
				t.Fatalf("failed to update nodepool: %v", err)
			}
			if nodePool.Spec.Platform.AWS.NetworkInterfaceType != tc.expected {
				t.Errorf("expected NetworkInterfaceType %q, got %q", tc.expected, nodePool.Spec.Platform.AWS.NetworkInterfaceType)
			}
		})
	}
}

func TestCompletedAWSPlatformCreateOptions_CreateOptions(t *testing.T) {
	testCases := []struct {
		name                 string
		networkInterfaceType string
		expectStrict         bool
	}{
		{
			name:                 "When --network-interface-type is not set, it should not request strict field validation",
			networkInterfaceType: "",
			expectStrict:         false,
		},
		{
			name:                 "When --network-interface-type is set to EFA, it should request strict field validation",
			networkInterfaceType: "EFA",
			expectStrict:         true,
		},
		{
			name:                 "When --network-interface-type is set to ENA, it should request strict field validation",
			networkInterfaceType: "ENA",
			expectStrict:         true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			opts := &CompletedAWSPlatformCreateOptions{
				completedAWSPlatformCreateOptions: &completedAWSPlatformCreateOptions{
					AWSPlatformCreateOptions: &AWSPlatformCreateOptions{NetworkInterfaceType: tc.networkInterfaceType},
				},
			}
			var _ core.PlatformCreateOptionsProvider = opts

			createOpts := &crclient.CreateOptions{}
			createOpts.ApplyOptions(opts.CreateOptions())
			if tc.expectStrict {
				g.Expect(createOpts.FieldValidation).To(Equal(metav1.FieldValidationStrict))
			} else {
				g.Expect(createOpts.FieldValidation).To(BeEmpty())
			}
		})
	}
}

func strPtr(s string) *string {
	return &s
}
