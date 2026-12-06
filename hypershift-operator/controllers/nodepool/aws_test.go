package nodepool

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/releaseinfo"
	supportutil "github.com/openshift/hypershift/support/util"

	configv1 "github.com/openshift/api/config/v1"
	v1 "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/blang/semver"
	"github.com/coreos/stream-metadata-go/stream"
	"github.com/coreos/stream-metadata-go/stream/rhcos"
	"github.com/google/go-cmp/cmp"
)

const amiName = "ami"
const infraName = "test"

var volume = hyperv1.Volume{
	Size: 16,
	Type: "io1",
	IOPS: 5000,
}

func TestAWSMachineTemplateSpec(t *testing.T) {
	infraName := "test"
	defaultSG := []hyperv1.AWSResourceReference{
		{
			ID: ptr.To("default"),
		},
	}
	testCases := []struct {
		name                string
		cluster             hyperv1.HostedClusterSpec
		clusterStatus       *hyperv1.HostedClusterStatus
		nodePool            hyperv1.NodePoolSpec
		nodePoolAnnotations map[string]string
		expected            *capiaws.AWSMachineTemplate
		checkError          func(*testing.T, error)
	}{
		{
			name: "When ebs volume is configured, it should set the root volume size",
			nodePool: hyperv1.NodePoolSpec{
				ClusterName: "",
				Replicas:    nil,
				Config:      nil,
				Management:  hyperv1.NodePoolManagement{},
				AutoScaling: nil,
				Platform: hyperv1.NodePoolPlatform{
					Type: hyperv1.AWSPlatform,
					AWS: &hyperv1.AWSNodePoolPlatform{
						RootVolume: &volume,
						AMI:        amiName,
					},
				},
				Release: hyperv1.Release{},
			},

			expected: defaultAWSMachineTemplate(withRootVolume(&volume)),
		},
		{
			name: "When nodepool has resource tags, it should copy them to the template",
			nodePool: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
				ResourceTags: []hyperv1.AWSNodePoolResourceTag{
					{Key: "key", Value: "value"},
				},
				AMI: amiName,
			}}},

			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AdditionalTags["key"] = "value"
			}),
		},
		{
			name: "When cluster has resource tags, it should copy them to the template",
			cluster: hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{
				ResourceTags: []hyperv1.AWSClusterResourceTag{
					{Key: "key", Value: "value"},
				},
			}}},
			nodePool: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
				AMI: amiName,
			}}},

			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AdditionalTags["key"] = "value"
			}),
		},
		{
			name: "When cluster and nodepool share a tag key, it should use the cluster value by default",
			cluster: hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{
				ResourceTags: []hyperv1.AWSClusterResourceTag{
					{Key: "cluster-only", Value: "value"},
					{Key: "cluster-and-nodepool", Value: "cluster"},
				},
			}}},
			nodePool: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
				ResourceTags: []hyperv1.AWSNodePoolResourceTag{
					{Key: "nodepool-only", Value: "value"},
					{Key: "cluster-and-nodepool", Value: "nodepool"},
				},
				AMI: amiName,
			}}},

			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AdditionalTags["cluster-only"] = "value"
				tmpl.Spec.Template.Spec.AdditionalTags["cluster-and-nodepool"] = "cluster"
				tmpl.Spec.Template.Spec.AdditionalTags["nodepool-only"] = "value"
			}),
		},
		{
			name: "When overridePolicy is Allow, it should use the nodepool value and when Deny it should use the cluster value",
			cluster: hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{
				ResourceTags: []hyperv1.AWSClusterResourceTag{
					{Key: "cluster-only", Value: "value"},
					{Key: "overridable", Value: "cluster", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyAllow},
					{Key: "not-overridable", Value: "cluster", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyDeny},
				},
			}}},
			nodePool: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
				ResourceTags: []hyperv1.AWSNodePoolResourceTag{
					{Key: "nodepool-only", Value: "value"},
					{Key: "overridable", Value: "nodepool"},
					{Key: "not-overridable", Value: "nodepool"},
				},
				AMI: amiName,
			}}},

			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AdditionalTags["cluster-only"] = "value"
				tmpl.Spec.Template.Spec.AdditionalTags["overridable"] = "nodepool"
				tmpl.Spec.Template.Spec.AdditionalTags["not-overridable"] = "cluster"
				tmpl.Spec.Template.Spec.AdditionalTags["nodepool-only"] = "value"
			}),
		},
		{
			name:          "When no security group is specified, it should use the cluster default sg",
			clusterStatus: &hyperv1.HostedClusterStatus{Platform: &hyperv1.PlatformStatus{AWS: &hyperv1.AWSPlatformStatus{DefaultWorkerSecurityGroupID: "cluster-default"}}},
			nodePool: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
				AMI: amiName,
			}}},
			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AdditionalSecurityGroups = []capiaws.AWSResourceReference{{ID: ptr.To("cluster-default")}}
			}),
		},
		{
			name: "When nodepool has security groups, it should use them in addition to cluster default",
			nodePool: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
				SecurityGroups: []hyperv1.AWSResourceReference{{ID: ptr.To("nodepool-specific")}},
				AMI:            amiName,
			}}},
			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AdditionalSecurityGroups = []capiaws.AWSResourceReference{{ID: ptr.To("nodepool-specific")}, {ID: defaultSG[0].ID}}
			}),
		},
		{
			name:          "When no sg is specified and no cluster sg is available, it should return a NotReady error",
			clusterStatus: &hyperv1.HostedClusterStatus{Platform: &hyperv1.PlatformStatus{AWS: &hyperv1.AWSPlatformStatus{DefaultWorkerSecurityGroupID: ""}}},
			checkError: func(t *testing.T, err error) {
				var notReadyErr *NotReadyError
				if err == nil || !errors.As(err, &notReadyErr) {
					t.Errorf("did not get expected NotReady error")
				}
			},
			nodePool: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
				AMI: amiName,
			}}},
		},
		{
			name: "When nodePool has ec2-http-tokens annotation set to required, it should set HTTPTokens to required",
			nodePool: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
				AMI: amiName,
			}}},
			nodePoolAnnotations: map[string]string{
				ec2InstanceMetadataHTTPTokensAnnotation: "required",
			},
			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.InstanceMetadataOptions.HTTPTokens = capiaws.HTTPTokensStateRequired
			}),
		},
		{
			name: "When Windows ImageType is set without AMI specified, it should use Windows AMI mapping",
			cluster: hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{
				Region: "us-east-1",
			}}},
			nodePool: hyperv1.NodePoolSpec{
				Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
					ImageType: hyperv1.ImageTypeWindows,
				}},
				Arch: hyperv1.ArchitectureAMD64,
			},
			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AMI.ID = ptr.To("ami-0abcdef1234567890")
			}),
		},
		{
			name: "When Windows ImageType is set with AMI specified, it should use the specified AMI",
			cluster: hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{
				Region: "us-east-1",
			}}},
			nodePool: hyperv1.NodePoolSpec{
				Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
					AMI:       "ami-custom-windows",
					ImageType: hyperv1.ImageTypeWindows,
				}},
			},
			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AMI.ID = ptr.To("ami-custom-windows")
			}),
		},
		{
			name: "When spot is enabled via annotation, it should add managed tag",
			nodePool: hyperv1.NodePoolSpec{
				Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
					AMI: amiName,
				}},
			},
			nodePoolAnnotations: map[string]string{
				AnnotationEnableSpot: "true",
			},
			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.AdditionalTags["aws-node-termination-handler/managed"] = ""
			}),
		},
		{
			name: "When spot is enabled via API, it should set SpotMarketOptions and add managed tag",
			nodePool: hyperv1.NodePoolSpec{
				Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
					AMI: amiName,
					Placement: &hyperv1.PlacementOptions{
						MarketType: hyperv1.MarketTypeSpot,
						Spot:       hyperv1.SpotOptions{},
					},
				}},
			},
			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.SpotMarketOptions = &capiaws.SpotMarketOptions{}
				tmpl.Spec.Template.Spec.AdditionalTags["aws-node-termination-handler/managed"] = ""
			}),
		},
		{
			name: "When spot is enabled via API with MaxPrice, it should set SpotMarketOptions with MaxPrice",
			nodePool: hyperv1.NodePoolSpec{
				Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
					AMI: amiName,
					Placement: &hyperv1.PlacementOptions{
						MarketType: hyperv1.MarketTypeSpot,
						Spot: hyperv1.SpotOptions{
							MaxPrice: "0.50",
						},
					},
				}},
			},
			expected: defaultAWSMachineTemplate(func(tmpl *capiaws.AWSMachineTemplate) {
				tmpl.Spec.Template.Spec.SpotMarketOptions = &capiaws.SpotMarketOptions{
					MaxPrice: ptr.To("0.50"),
				}
				tmpl.Spec.Template.Spec.AdditionalTags["aws-node-termination-handler/managed"] = ""
			}),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cluster.Platform.AWS == nil {
				tc.cluster.Platform.AWS = &hyperv1.AWSPlatformSpec{}
			}
			if tc.nodePool.Platform.AWS == nil {
				tc.nodePool.Platform.AWS = &hyperv1.AWSNodePoolPlatform{}
			}
			clusterStatus := hyperv1.HostedClusterStatus{Platform: &hyperv1.PlatformStatus{AWS: &hyperv1.AWSPlatformStatus{DefaultWorkerSecurityGroupID: *defaultSG[0].ID}}}
			if tc.clusterStatus != nil {
				clusterStatus = *tc.clusterStatus
			}
			releaseImage := &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{
						"x86_64": {
							RHELCoreOSExtensions: &rhcos.Extensions{
								AwsWinLi: &rhcos.ReplicatedImage{
									Regions: map[string]rhcos.SingleImage{
										"us-east-1": {
											Release: "418.94.202410090804-0",
											Image:   "ami-0abcdef1234567890",
										},
									},
								},
							},
						},
					},
				},
			}
			result, err := awsMachineTemplateSpec(infraName,
				&hyperv1.HostedCluster{Spec: tc.cluster, Status: clusterStatus},
				&hyperv1.NodePool{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: tc.nodePoolAnnotations,
					},
					Spec: tc.nodePool,
				},
				true,
				releaseImage,
				"",
			)
			if tc.checkError != nil {
				tc.checkError(t, err)
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
			if tc.expected == nil {
				return
			}
			if !equality.Semantic.DeepEqual(&tc.expected.Spec, result) {
				t.Error(cmp.Diff(&tc.expected.Spec, result))
			}
		})
	}
}

func withRootVolume(v *hyperv1.Volume) func(*capiaws.AWSMachineTemplate) {
	return func(template *capiaws.AWSMachineTemplate) {
		template.Spec.Template.Spec.RootVolume = &capiaws.Volume{
			Size: v.Size,
			Type: capiaws.VolumeType(v.Type),
			IOPS: v.IOPS,
		}
	}
}

func defaultAWSMachineTemplate(modify ...func(*capiaws.AWSMachineTemplate)) *capiaws.AWSMachineTemplate {
	template := &capiaws.AWSMachineTemplate{
		Spec: capiaws.AWSMachineTemplateSpec{
			Template: capiaws.AWSMachineTemplateResource{
				Spec: capiaws.AWSMachineSpec{
					AMI: capiaws.AMIReference{
						ID: ptr.To(amiName),
					},
					AdditionalTags: capiaws.Tags{
						awsClusterCloudProviderTagKey(infraName): infraLifecycleOwned,
					},
					IAMInstanceProfile:       infraName + "-worker-profile",
					AdditionalSecurityGroups: []capiaws.AWSResourceReference{{ID: ptr.To("default")}},
					Subnet:                   &capiaws.AWSResourceReference{},
					UncompressedUserData:     ptr.To(true),
					CloudInit: capiaws.CloudInit{
						InsecureSkipSecretsManager: true,
						SecureSecretsBackend:       "secrets-manager",
					},
					RootVolume: &capiaws.Volume{Size: 16},
					InstanceMetadataOptions: &capiaws.InstanceMetadataOptions{
						HTTPTokens:              capiaws.HTTPTokensStateOptional,
						HTTPPutResponseHopLimit: 2,
						HTTPEndpoint:            capiaws.InstanceMetadataEndpointStateEnabled,
						InstanceMetadataTags:    capiaws.InstanceMetadataEndpointStateDisabled,
					},
				},
			},
		},
	}

	for _, m := range modify {
		m(template)
	}

	return template
}

func TestAWSMachineTemplate(t *testing.T) {
	// A simple name generator for predictable test outcomes.
	mockTemplateNameGenerator := func(spec any) (string, error) {
		specJSON, err := json.Marshal(spec)
		if err != nil {
			return "", err
		}
		return getName("test-prefix", supportutil.HashSimple(specJSON),
			validation.DNS1123SubdomainMaxLength), nil
	}

	namespace := "test-ns"

	testCases := []struct {
		name                            string
		featureSet                      configv1.FeatureSet
		nodePool                        *hyperv1.NodePool
		withholdAWSNetworkInterfaceType bool
		existingTemplate                *capiaws.AWSMachineTemplate
		expectedName                    string
		expectedTags                    capiaws.Tags
		expectedNetworkInterfaceType    capiaws.NetworkInterfaceType
	}{
		{
			name: "When nothing changes on existing nodepools, it should reuse existing template name to avoid rollout",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "stable-nodepool"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:          amiName,
						InstanceType: "t3.large",
						ResourceTags: []hyperv1.AWSNodePoolResourceTag{{Key: "version", Value: "stable"}},
					}},
				},
			},
			existingTemplate: defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
				template.Name = "stable-name"
				template.Spec.Template.Spec.InstanceType = "t3.large"
				template.Spec.Template.Spec.AdditionalTags = capiaws.Tags{"version": "stable"}
			}),
			expectedName: "stable-name",
			expectedTags: capiaws.Tags{"version": "stable"},
		},
		{
			name: "When only tags change, it should reuse existing template name",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:          amiName,
						InstanceType: "t3.large",
						ResourceTags: []hyperv1.AWSNodePoolResourceTag{{Key: "version", Value: "new"}}, // New tags
					}},
				},
			},
			existingTemplate: defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
				template.Name = "old-name-from-spec-with-old-tags"
				template.Spec.Template.Spec.InstanceType = "t3.large"
				template.Spec.Template.Spec.AdditionalTags = capiaws.Tags{"version": "old"} // Old tags
			}),
			expectedName: "old-name-from-spec-with-old-tags", // Crucial: Expect the old name to be reused.
			expectedTags: capiaws.Tags{"version": "new"},
		},
		{
			name: "When instanceType changes, it should create a new template name",
			nodePool: &hyperv1.NodePool{ // Desired state has a new instance type.
				ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool-structural"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:          amiName,
						InstanceType: "m5.xlarge", // Structural change
						ResourceTags: []hyperv1.AWSNodePoolResourceTag{{Key: "version", Value: "new"}},
					}},
				},
			},
			existingTemplate: defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
				template.Name = "name-with-t3-large"
				template.Spec.Template.Spec.InstanceType = "t3.large"
			}),
			expectedName: func() string {
				// The new name is based on a spec with the new instance type and no tags.
				template := defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
					template.Spec.Template.Spec.InstanceType = "m5.xlarge"
					template.Spec.Template.Spec.AdditionalTags = nil
				})
				name, _ := mockTemplateNameGenerator(template.Spec)
				return name
			}(),
			expectedTags: capiaws.Tags{"version": "new"},
		},
		{
			name: "When no template exists, it should create a new template",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "new-nodepool"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:          amiName,
						InstanceType: "t3.medium",
						ResourceTags: []hyperv1.AWSNodePoolResourceTag{{Key: "app", Value: "new"}},
					}},
				},
			},
			existingTemplate: nil, // No existing resources
			expectedName: func() string {
				template := defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
					template.Spec.Template.Spec.InstanceType = "t3.medium"
					template.Spec.Template.Spec.AdditionalTags = nil
				})
				name, _ := mockTemplateNameGenerator(template.Spec)

				return name
			}(),
			expectedTags: capiaws.Tags{"app": "new"},
		},

		{
			name: "When UpgradeType is InPlace, it should find template via MachineSet",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "inplace-nodepool"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeInPlace}, // Different UpgradeType
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:          amiName,
						InstanceType: "t3.large",
						ResourceTags: []hyperv1.AWSNodePoolResourceTag{{Key: "version", Value: "new"}},
					}},
				},
			},

			existingTemplate: defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
				template.Name = "inplace-template-name"
				template.Spec.Template.Spec.InstanceType = "t3.large"
				template.Spec.Template.Spec.AdditionalTags = capiaws.Tags{"version": "old"}
			}),
			expectedName: "inplace-template-name", // Expect reuse
			expectedTags: capiaws.Tags{"version": "new"},
		},
		{
			name:       "When networkInterfaceType is withheld below the minimum HostedCluster version, it should leave the field empty and reuse the existing template name",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "efa-withheld-nodepool"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:                  amiName,
						InstanceType:         "c5n.9xlarge",
						NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
					}},
				},
			},
			withholdAWSNetworkInterfaceType: true,
			existingTemplate: defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
				template.Name = "efa-withheld-template-name"
				template.Spec.Template.Spec.InstanceType = "c5n.9xlarge"
			}),
			expectedName:                 "efa-withheld-template-name",
			expectedTags:                 capiaws.Tags{},
			expectedNetworkInterfaceType: "",
		},
		{
			name:       "When networkInterfaceType is EFA and not withheld, it should set efa and create a new template name",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "efa-applied-nodepool"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:                  amiName,
						InstanceType:         "c5n.9xlarge",
						NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
					}},
				},
			},
			existingTemplate: defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
				template.Name = "efa-applied-old-template-name"
				template.Spec.Template.Spec.InstanceType = "c5n.9xlarge"
			}),
			expectedName: func() string {
				template := defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
					template.Spec.Template.Spec.InstanceType = "c5n.9xlarge"
					template.Spec.Template.Spec.NetworkInterfaceType = capiaws.NetworkInterfaceTypeEFAWithENAInterface
					template.Spec.Template.Spec.AdditionalTags = nil
				})
				name, _ := mockTemplateNameGenerator(template.Spec)
				return name
			}(),
			expectedTags:                 capiaws.Tags{},
			expectedNetworkInterfaceType: capiaws.NetworkInterfaceTypeEFAWithENAInterface,
		},
	}

	t.Cleanup(func() {
		featuregate.ConfigureFeatureSet(string(configv1.Default))
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			featureSet := tc.featureSet
			if featureSet == "" {
				featureSet = configv1.Default
			}
			featuregate.ConfigureFeatureSet(string(featureSet))

			// Setup the fake client for this specific test case
			var existingObjs []client.Object
			if tc.existingTemplate != nil {
				tc.existingTemplate.Namespace = namespace
				existingObjs = append(existingObjs, tc.existingTemplate)

				// Automatically create the corresponding MachineDeployment or MachineSet.
				if tc.nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeReplace {
					md := &capiv1.MachineDeployment{
						ObjectMeta: metav1.ObjectMeta{Name: tc.nodePool.GetName(), Namespace: namespace},
						Spec: capiv1.MachineDeploymentSpec{Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: tc.existingTemplate.Name},
						}}},
					}
					existingObjs = append(existingObjs, md)
				} else { // Handle InPlace (MachineSet)
					ms := &capiv1.MachineSet{
						ObjectMeta: metav1.ObjectMeta{Name: tc.nodePool.GetName(), Namespace: namespace},
						Spec: capiv1.MachineSetSpec{Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: tc.existingTemplate.Name},
						}}},
					}
					existingObjs = append(existingObjs, ms)
				}
			}
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(existingObjs...).Build()

			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{},
					},
				},
				Status: hyperv1.HostedClusterStatus{Platform: &hyperv1.PlatformStatus{AWS: &hyperv1.AWSPlatformStatus{DefaultWorkerSecurityGroupID: "default"}}},
			}

			c := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						Client:                fakeClient,
						nodePool:              tc.nodePool,
						controlplaneNamespace: namespace,
						hostedCluster:         hc,
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{},
						},
					},
					cpoCapabilities: &CPOCapabilities{
						CreateDefaultAWSSecurityGroup: true,
					},
				},
				capiClusterName:                 infraName,
				withholdAWSNetworkInterfaceType: tc.withholdAWSNetworkInterfaceType,
			}

			// Execute the function under test
			result, err := c.awsMachineTemplate(t.Context(), mockTemplateNameGenerator)

			// Assertions
			if err != nil {
				t.Fatalf("Function returned an unexpected error: %v", err)
			}
			if result.Name != tc.expectedName {
				t.Errorf("Wrong template name: \n- got:  %s\n- want: %s", result.Name, tc.expectedName)
			}

			// always add the cluster tag
			tc.expectedTags[awsClusterCloudProviderTagKey(infraName)] = infraLifecycleOwned

			if diff := cmp.Diff(tc.expectedTags, result.Spec.Template.Spec.AdditionalTags); diff != "" {
				t.Errorf("Final spec has incorrect tags (-want +got):\n%s", diff)
			}
			if got := result.Spec.Template.Spec.NetworkInterfaceType; got != tc.expectedNetworkInterfaceType {
				t.Errorf("Wrong networkInterfaceType: got %q, want %q", got, tc.expectedNetworkInterfaceType)
			}
		})
	}
}

func fakePullSecret(hc *hyperv1.HostedCluster) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hc.Spec.PullSecret.Name,
			Namespace: hc.Namespace,
		},
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte("fake"),
		},
	}
}

func TestValidateAWSPlatformConfig(t *testing.T) {
	capacityReservationID := "cr-fakeID"

	testCases := []struct {
		name                 string
		featureSet           configv1.FeatureSet
		hostedClusterVersion string
		annotations          map[string]string
		awsPlatform          *hyperv1.AWSNodePoolPlatform
		oldCondition         *hyperv1.NodePoolCondition
		expectedError        string
	}{
		{
			name:                 "When hostedCluster version is below 4.19, it should fail",
			featureSet:           configv1.Default,
			hostedClusterVersion: "4.18.0",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				Placement: &hyperv1.PlacementOptions{
					CapacityReservation: &hyperv1.CapacityReservationOptions{
						ID: &capacityReservationID,
					},
				},
			},
			expectedError: "capacityReservation requires 4.19+",
		},
		{
			name:                 "When AWSEFA is enabled and HostedCluster version is below 4.19, it should fail",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.18.0",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
			expectedError: "networkInterfaceType requires 4.19+",
		},
		{
			name:                 "When capacityReservation and networkInterfaceType are both set below 4.19, it should report both fields",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.18.0",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				Placement: &hyperv1.PlacementOptions{
					CapacityReservation: &hyperv1.CapacityReservationOptions{
						ID: &capacityReservationID,
					},
				},
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
			expectedError: "HostedCluster version 4.18.0 does not meet NodePool field requirements: capacityReservation requires 4.19+, networkInterfaceType requires 4.19+",
		},
		{
			name:                 "When AWSEFA is enabled and HostedCluster version is a 4.19 pre-release, it should succeed",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.19.0-rc.1",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
		},
		{
			name:                 "When AWSEFA is enabled and HostedCluster version is 4.19, it should succeed",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.19.0",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
		},
		{
			name:                 "When AWSEFA is enabled and HostedCluster version is 5.0, it should succeed",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "5.0.0",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
		},
		{
			name:                 "When AWSEFA is enabled on 4.18 with capi-provider-aws-image override, it should succeed",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.18.0",
			annotations:          map[string]string{hyperv1.ClusterAPIProviderAWSImage: "quay.io/example/capa:custom"},
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
		},
		{
			name:                 "When AWSEFA is disabled on 4.18 with networkInterfaceType set, it should skip validation",
			featureSet:           configv1.Default,
			hostedClusterVersion: "4.18.0",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
		},
		{
			name:                 "When networkInterfaceType is omitted on 4.18, it should succeed",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.18.0",
			awsPlatform:          &hyperv1.AWSNodePoolPlatform{},
		},
	}

	t.Cleanup(func() {
		featuregate.ConfigureFeatureSet(string(configv1.Default))
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			featuregate.ConfigureFeatureSet(string(tc.featureSet))

			hostedcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   "test",
					Annotations: tc.annotations,
				},
				Spec: hyperv1.HostedClusterSpec{
					PullSecret: corev1.LocalObjectReference{Name: "fake-pullsecret"},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{
							{
								CompletionTime: &metav1.Time{},
								Version:        tc.hostedClusterVersion,
							},
						},
					},
				},
			}
			pullSecret := fakePullSecret(hostedcluster)
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(pullSecret).Build()

			nodePool := &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: tc.awsPlatform,
					},
				},
			}

			reconciler := &NodePoolReconciler{
				Client: fakeClient,
			}
			err := reconciler.validateAWSPlatformConfig(t.Context(), nodePool, hostedcluster, tc.oldCondition)
			if tc.expectedError == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}

			if err == nil {
				t.Fatalf("expected an error, got nothing")
			}

			if !strings.Contains(err.Error(), tc.expectedError) {
				t.Fatalf("expected error to contain %s, got %v", tc.expectedError, err)
			}
		})
	}
}

func TestValidateNestedVirtualizationInstanceType(t *testing.T) {
	testCases := []struct {
		name          string
		cpuOptions    hyperv1.CPUOptions
		instanceType  string
		expectedError string
	}{
		{
			name:         "nestedVirtualizationPolicy unset, any instance type is valid",
			cpuOptions:   hyperv1.CPUOptions{},
			instanceType: "m5.large",
		},
		{
			name:         "enabled on supported c8i family",
			cpuOptions:   hyperv1.CPUOptions{NestedVirtualizationPolicy: hyperv1.NestedVirtualizationEnabled},
			instanceType: "c8i.2xlarge",
		},
		{
			name:         "enabled on supported c8i-flex variant",
			cpuOptions:   hyperv1.CPUOptions{NestedVirtualizationPolicy: hyperv1.NestedVirtualizationEnabled},
			instanceType: "c8i-flex.2xlarge",
		},
		{
			name:         "enabled on supported m8i family",
			cpuOptions:   hyperv1.CPUOptions{NestedVirtualizationPolicy: hyperv1.NestedVirtualizationEnabled},
			instanceType: "m8i.4xlarge",
		},
		{
			name:         "enabled on supported r8i-flex variant",
			cpuOptions:   hyperv1.CPUOptions{NestedVirtualizationPolicy: hyperv1.NestedVirtualizationEnabled},
			instanceType: "r8i-flex.xlarge",
		},
		{
			name:         "disabled on unsupported family is still valid (explicit disable is a no-op everywhere)",
			cpuOptions:   hyperv1.CPUOptions{NestedVirtualizationPolicy: hyperv1.NestedVirtualizationDisabled},
			instanceType: "m5.large",
		},
		{
			name:          "enabled on unsupported m5 family",
			cpuOptions:    hyperv1.CPUOptions{NestedVirtualizationPolicy: hyperv1.NestedVirtualizationEnabled},
			instanceType:  "m5.large",
			expectedError: "cpuOptions.nestedVirtualizationPolicy is only supported on C8i, M8i, and R8i instance families",
		},
		{
			name:          "enabled on unsupported c7i family (previous generation)",
			cpuOptions:    hyperv1.CPUOptions{NestedVirtualizationPolicy: hyperv1.NestedVirtualizationEnabled},
			instanceType:  "c7i.2xlarge",
			expectedError: "cpuOptions.nestedVirtualizationPolicy is only supported on C8i, M8i, and R8i instance families",
		},
		{
			name:          "enabled on unsupported AMD c8a family",
			cpuOptions:    hyperv1.CPUOptions{NestedVirtualizationPolicy: hyperv1.NestedVirtualizationEnabled},
			instanceType:  "c8a.2xlarge",
			expectedError: "cpuOptions.nestedVirtualizationPolicy is only supported on C8i, M8i, and R8i instance families",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateNestedVirtualizationInstanceType(tc.cpuOptions, tc.instanceType)
			if tc.expectedError == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}

			if err == nil {
				t.Fatalf("expected an error, got nothing")
			}

			if !strings.Contains(err.Error(), tc.expectedError) {
				t.Fatalf("expected error to contain %s, got %v", tc.expectedError, err)
			}
		})
	}
}

func TestGetWindowsAMI(t *testing.T) {
	testCases := []struct {
		name          string
		region        string
		arch          string
		releaseImage  *releaseinfo.ReleaseImage
		expectedAMI   string
		expectedError string
	}{
		{
			name:          "When release image is nil, it should return error",
			region:        "us-east-1",
			arch:          hyperv1.ArchitectureAMD64,
			releaseImage:  nil,
			expectedError: "release image is nil",
		},
		{
			name:   "When stream metadata is nil, it should return error",
			region: "us-east-1",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: nil,
			},
			expectedError: "release image stream metadata is nil",
		},
		{
			name:   "When architecture is not found, it should return error",
			region: "us-east-1",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{},
				},
			},
			expectedError: "couldn't find OS metadata for architecture \"amd64\"",
		},
		{
			name:   "When RHELCoreOSExtensions is nil, it should return error",
			region: "us-east-1",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{
						"x86_64": {},
					},
				},
			},
			expectedError: "no rhel-coreos-extensions data found in release image metadata",
		},
		{
			name:   "When AwsWinLi is nil, it should return error",
			region: "us-east-1",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{
						"x86_64": {
							RHELCoreOSExtensions: &rhcos.Extensions{},
						},
					},
				},
			},
			expectedError: "no aws-winli regions data found in release image metadata",
		},
		{
			name:   "When aws-winli regions data is nil, it should return error",
			region: "us-east-1",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{
						"x86_64": {
							RHELCoreOSExtensions: &rhcos.Extensions{
								AwsWinLi: &rhcos.ReplicatedImage{
									Regions: nil,
								},
							},
						},
					},
				},
			},
			expectedError: "no aws-winli regions data found in release image metadata",
		},
		{
			name:   "When region is unsupported, it should return error",
			region: "unsupported-region",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{
						"x86_64": {
							RHELCoreOSExtensions: &rhcos.Extensions{
								AwsWinLi: &rhcos.ReplicatedImage{
									Regions: map[string]rhcos.SingleImage{
										"us-east-1": {
											Release: "418.94.202410090804-0",
											Image:   "ami-testimage",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedError: "no Windows AMI found for region unsupported-region in release image metadata",
		},
		{
			name:   "When AMI image is empty for region, it should return error",
			region: "us-east-1",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{
						"x86_64": {
							RHELCoreOSExtensions: &rhcos.Extensions{
								AwsWinLi: &rhcos.ReplicatedImage{
									Regions: map[string]rhcos.SingleImage{
										"us-east-1": {
											Release: "418.94.202410090804-0",
											Image:   "",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedError: "windows AMI image is empty for region us-east-1 in release image metadata",
		},
		{
			name:   "When looking up Windows AMI for us-east-1, it should return correct AMI",
			region: "us-east-1",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{
						"x86_64": {
							RHELCoreOSExtensions: &rhcos.Extensions{
								AwsWinLi: &rhcos.ReplicatedImage{
									Regions: map[string]rhcos.SingleImage{
										"us-east-1": {
											Release: "418.94.202410090804-0",
											Image:   "ami-0abcdef1234567890",
										},
										"eu-west-1": {
											Release: "418.94.202410090804-0",
											Image:   "ami-0123456789abcdef0",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedAMI: "ami-0abcdef1234567890",
		},
		{
			name:   "When looking up Windows AMI for eu-west-1, it should return correct AMI",
			region: "eu-west-1",
			arch:   hyperv1.ArchitectureAMD64,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &v1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.17.0",
					},
				},
				StreamMetadata: &stream.Stream{
					Architectures: map[string]stream.Arch{
						"x86_64": {
							RHELCoreOSExtensions: &rhcos.Extensions{
								AwsWinLi: &rhcos.ReplicatedImage{
									Regions: map[string]rhcos.SingleImage{
										"us-east-1": {
											Release: "418.94.202410090804-0",
											Image:   "ami-0abcdef1234567890",
										},
										"eu-west-1": {
											Release: "418.94.202410090804-0",
											Image:   "ami-0123456789abcdef0",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedAMI: "ami-0123456789abcdef0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ami, err := getWindowsAMI(tc.region, tc.arch, tc.releaseImage)

			if tc.expectedError != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, but got nil", tc.expectedError)
				}
				if !strings.Contains(err.Error(), tc.expectedError) {
					t.Fatalf("expected error containing %q, but got %q", tc.expectedError, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if ami != tc.expectedAMI {
					t.Fatalf("expected AMI %q, but got %q", tc.expectedAMI, ami)
				}
			}
		})
	}
}

func TestIsSpotEnabled(t *testing.T) {
	testCases := []struct {
		name     string
		nodePool *hyperv1.NodePool
		expected bool
	}{
		{
			name:     "When nodePool is nil, it should return false",
			nodePool: nil,
			expected: false,
		},
		{
			name: "When no spot config and no annotation, it should return false",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{},
					},
				},
			},
			expected: false,
		},
		{
			name: "When annotation is present, it should return true",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						AnnotationEnableSpot: "true",
					},
				},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{},
					},
				},
			},
			expected: true,
		},
		{
			name: "When API marketType is Spot, it should return true",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeSpot,
								Spot:       hyperv1.SpotOptions{},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When API marketType is Spot with MaxPrice, it should return true",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeSpot,
								Spot: hyperv1.SpotOptions{
									MaxPrice: "0.50",
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When both annotation and API marketType Spot are present, it should return true",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						AnnotationEnableSpot: "true",
					},
				},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeSpot,
								Spot:       hyperv1.SpotOptions{},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When AWS platform is nil, it should return false",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{},
				},
			},
			expected: false,
		},
		{
			name: "When Placement is nil, it should return false",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: nil,
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When marketType is OnDemand, it should return false",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeOnDemand,
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When marketType is CapacityBlocks, it should return false",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeCapacityBlock,
							},
						},
					},
				},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := isSpotEnabled(tc.nodePool)
			if result != tc.expected {
				t.Errorf("expected %v, got %v", tc.expected, result)
			}
		})
	}
}

func TestSetAWSConditions(t *testing.T) {
	t.Parallel()

	releaseImageWithStreams := &releaseinfo.ReleaseImage{
		ImageStream: &v1.ImageStream{
			ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"},
		},
		StreamMetadata: testAWSStreamWithRelease("x86_64", "us-east-1", "ami-linux-us-east-1", "4.17.0"),
	}

	testCases := []struct {
		name              string
		nodePool          *hyperv1.NodePool
		hostedCluster     *hyperv1.HostedCluster
		releaseImage      *releaseinfo.ReleaseImage
		expectError       bool
		expectedCondType  string
		expectedCondValue corev1.ConditionStatus
	}{
		{
			name: "When Linux nodePool resolves AMI successfully, it should set ValidPlatformImage to true",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{}},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
				Status: hyperv1.HostedClusterStatus{
					Platform: &hyperv1.PlatformStatus{AWS: &hyperv1.AWSPlatformStatus{DefaultWorkerSecurityGroupID: "sg-123"}},
				},
			},
			releaseImage:      releaseImageWithStreams,
			expectedCondType:  string(hyperv1.NodePoolValidPlatformImageType),
			expectedCondValue: corev1.ConditionTrue,
		},
		{
			name: "When stream metadata is nil, it should set ValidPlatformImage to false",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{}},
					Release:  hyperv1.Release{Image: "quay.io/test:4.17"},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream:    &v1.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"}},
				StreamMetadata: nil,
			},
			expectError:       true,
			expectedCondType:  string(hyperv1.NodePoolValidPlatformImageType),
			expectedCondValue: corev1.ConditionFalse,
		},
		{
			name: "When region has no AMI, it should set ValidPlatformImage to false",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{}},
					Release:  hyperv1.Release{Image: "quay.io/test:4.17"},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "ap-nowhere-1"}},
				},
			},
			releaseImage:      releaseImageWithStreams,
			expectError:       true,
			expectedCondType:  string(hyperv1.NodePoolValidPlatformImageType),
			expectedCondValue: corev1.ConditionFalse,
		},
		{
			name: "When osImageStream is invalid for the release version, it should return error",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:          hyperv1.ArchitectureAMD64,
					Platform:      hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{}},
					OSImageStream: hyperv1.OSImageStreamReference{Name: "rhel-10"},
					Release:       hyperv1.Release{Image: "quay.io/test:4.17"},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			releaseImage: releaseImageWithStreams,
			expectError:  true,
		},
		{
			name: "When HostedCluster has no AWS platform, it should return error",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{}},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{},
				},
			},
			releaseImage: releaseImageWithStreams,
			expectError:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			resolvedStream := StreamRHEL9
			if tc.releaseImage != nil {
				if s, resolveErr := GetRHELStreamForBootImage(t.Context(), fakeClient, tc.nodePool, tc.releaseImage, false); resolveErr != nil {
					if tc.expectError {
						g.Expect(resolveErr).To(HaveOccurred(), "stream resolution should fail for invalid osImageStream")
						return
					}
					t.Fatalf("failed to resolve RHEL stream: %v", resolveErr)
				} else {
					resolvedStream = s
				}
			}
			r := &NodePoolReconciler{Client: fakeClient}
			err := r.setAWSConditions(t.Context(), tc.nodePool, tc.hostedCluster, "", tc.releaseImage, resolvedStream)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			if tc.expectedCondType != "" {
				cond := FindStatusCondition(tc.nodePool.Status.Conditions, tc.expectedCondType)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(tc.expectedCondValue))
			}
		})
	}
}

func TestResolveAWSAMI(t *testing.T) {
	releaseImageWithMetadata := &releaseinfo.ReleaseImage{
		ImageStream: &v1.ImageStream{
			ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"},
		},
		StreamMetadata: &stream.Stream{
			Architectures: map[string]stream.Arch{
				"x86_64": {
					Images: stream.Images{
						Aws: &stream.AwsImage{
							Regions: map[string]stream.SingleImage{
								"us-east-1": {Release: "4.17.0", Image: "ami-linux-us-east-1"},
							},
						},
					},
					RHELCoreOSExtensions: &rhcos.Extensions{
						AwsWinLi: &rhcos.ReplicatedImage{
							Regions: map[string]rhcos.SingleImage{
								"us-east-1": {
									Release: "418.94.202410090804-0",
									Image:   "ami-windows-us-east-1",
								},
							},
						},
					},
				},
			},
		},
	}

	testCases := []struct {
		name          string
		hostedCluster *hyperv1.HostedCluster
		nodePool      *hyperv1.NodePool
		releaseImage  *releaseinfo.ReleaseImage
		rhelStream    string
		expectedAMI   string
		expectError   bool
	}{
		{
			name: "When nodePool has explicit AMI, it should return that AMI directly",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{AMI: "ami-explicit"}},
				},
			},
			releaseImage: releaseImageWithMetadata,
			expectedAMI:  "ami-explicit",
		},
		{
			name: "When nodePool has Windows ImageType, it should resolve Windows AMI from metadata",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{ImageType: hyperv1.ImageTypeWindows}},
				},
			},
			releaseImage: releaseImageWithMetadata,
			expectedAMI:  "ami-windows-us-east-1",
		},
		{
			name: "When nodePool has Windows ImageType with unsupported region, it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "ap-southeast-99"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{ImageType: hyperv1.ImageTypeWindows}},
				},
			},
			releaseImage: releaseImageWithMetadata,
			expectError:  true,
		},
		{
			name: "When nodePool has default Linux type, it should resolve AMI from stream metadata",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{}},
				},
			},
			releaseImage: releaseImageWithMetadata,
			expectedAMI:  "ami-linux-us-east-1",
		},
		{
			name: "When nodePool has no AMI and default Linux type with nil stream metadata, it should return error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{}},
				},
			},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream:    &v1.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"}},
				StreamMetadata: nil,
			},
			expectError: true,
		},
		{
			name: "When rhelStream is rhel-9 with single-stream payload (OSStreams nil), it should fall back to StreamMetadata",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{}},
				},
			},
			rhelStream: "rhel-9",
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream:    &v1.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"}},
				StreamMetadata: testAWSStreamWithRelease("x86_64", "us-east-1", "ami-fallback-stream-metadata", "4.17.0"),
				OSStreams:      nil,
			},
			expectedAMI: "ami-fallback-stream-metadata",
		},
		{
			name: "When rhelStream is rhel-9 with multi-stream payload, it should use OSStreams rhel-9",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{}},
				},
			},
			rhelStream: "rhel-9",
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream:    &v1.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "5.0.0"}},
				StreamMetadata: testAWSStreamWithRelease("x86_64", "us-east-1", "ami-default-stream", "5.0.0"),
				OSStreams: map[string]*stream.Stream{
					"rhel-9": testAWSStreamWithRelease("x86_64", "us-east-1", "ami-rhel9-osstreams", "5.0.0"),
				},
			},
			expectedAMI: "ami-rhel9-osstreams",
		},
		{
			name: "When rhelStream is rhel-10 with multi-stream payload, it should use OSStreams rhel-10",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{}},
				},
			},
			rhelStream: "rhel-10",
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream:    &v1.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "5.0.0"}},
				StreamMetadata: testAWSStreamWithRelease("x86_64", "us-east-1", "ami-default-stream", "5.0.0"),
				OSStreams: map[string]*stream.Stream{
					"rhel-10": testAWSStreamWithRelease("x86_64", "us-east-1", "ami-rhel10-osstreams", "5.0.0"),
				},
			},
			expectedAMI: "ami-rhel10-osstreams",
		},
		{
			name: "When rhelStream is rhel-10 with single-stream payload (OSStreams nil), it should fall back to StreamMetadata",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
				},
			},
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Arch:     hyperv1.ArchitectureAMD64,
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{}},
				},
			},
			rhelStream: "rhel-10",
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream:    &v1.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"}},
				StreamMetadata: testAWSStreamWithRelease("x86_64", "us-east-1", "ami-legacy-fallback", "4.18.0"),
				OSStreams:      nil,
			},
			expectedAMI: "ami-legacy-fallback",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ami, err := resolveAWSAMI(tc.hostedCluster, tc.nodePool, tc.releaseImage, tc.rhelStream)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(ami).To(Equal(tc.expectedAMI))
			}
		})
	}
}

func TestBuildAWSSubnet(t *testing.T) {
	testCases := []struct {
		name           string
		nodePool       *hyperv1.NodePool
		expectedSubnet *capiaws.AWSResourceReference
	}{
		{
			name: "When subnet has only ID, it should return subnet with ID set",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Subnet: hyperv1.AWSResourceReference{
								ID: ptr.To("subnet-abc123"),
							},
						},
					},
				},
			},
			expectedSubnet: &capiaws.AWSResourceReference{
				ID: ptr.To("subnet-abc123"),
			},
		},
		{
			name: "When subnet has filters, it should copy filters to CAPI format",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Subnet: hyperv1.AWSResourceReference{
								Filters: []hyperv1.Filter{
									{Name: "tag:Name", Values: []string{"my-subnet"}},
									{Name: "vpc-id", Values: []string{"vpc-123"}},
								},
							},
						},
					},
				},
			},
			expectedSubnet: &capiaws.AWSResourceReference{
				Filters: []capiaws.Filter{
					{Name: "tag:Name", Values: []string{"my-subnet"}},
					{Name: "vpc-id", Values: []string{"vpc-123"}},
				},
			},
		},
		{
			name: "When subnet has no ID and no filters, it should return empty subnet reference",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Subnet: hyperv1.AWSResourceReference{},
						},
					},
				},
			},
			expectedSubnet: &capiaws.AWSResourceReference{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			subnet := buildAWSSubnet(tc.nodePool)
			g.Expect(subnet).To(Equal(tc.expectedSubnet))
		})
	}
}

func TestBuildAWSRootVolume(t *testing.T) {
	testCases := []struct {
		name           string
		nodePool       *hyperv1.NodePool
		expectedVolume *capiaws.Volume
	}{
		{
			name: "When RootVolume is nil, it should return default volume with default size",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							RootVolume: nil,
						},
					},
				},
			},
			expectedVolume: &capiaws.Volume{
				Size: EC2VolumeDefaultSize,
			},
		},
		{
			name: "When RootVolume has custom type and size, it should use them",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							RootVolume: &hyperv1.Volume{
								Type: "io1",
								Size: 100,
								IOPS: 5000,
							},
						},
					},
				},
			},
			expectedVolume: &capiaws.Volume{
				Type: capiaws.VolumeType("io1"),
				Size: 100,
				IOPS: 5000,
			},
		},
		{
			name: "When RootVolume has empty type, it should use default type",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							RootVolume: &hyperv1.Volume{
								Type: "",
								Size: 50,
							},
						},
					},
				},
			},
			expectedVolume: &capiaws.Volume{
				Type: capiaws.VolumeType(EC2VolumeDefaultType),
				Size: 50,
			},
		},
		{
			name: "When RootVolume has zero size, it should keep default size",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							RootVolume: &hyperv1.Volume{
								Type: "gp3",
								Size: 0,
							},
						},
					},
				},
			},
			expectedVolume: &capiaws.Volume{
				Type: capiaws.VolumeType("gp3"),
				Size: EC2VolumeDefaultSize,
			},
		},
		{
			name: "When RootVolume has encryption settings, it should propagate them",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							RootVolume: &hyperv1.Volume{
								Type:          "gp3",
								Size:          64,
								Encrypted:     ptr.To(true),
								EncryptionKey: "arn:aws:kms:us-east-1:123:key/abc",
							},
						},
					},
				},
			},
			expectedVolume: &capiaws.Volume{
				Type:          capiaws.VolumeType("gp3"),
				Size:          64,
				Encrypted:     ptr.To(true),
				EncryptionKey: "arn:aws:kms:us-east-1:123:key/abc",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			volume := buildAWSRootVolume(tc.nodePool)
			g.Expect(volume).To(Equal(tc.expectedVolume))
		})
	}
}

func TestBuildAWSSecurityGroups(t *testing.T) {
	testCases := []struct {
		name           string
		nodePool       *hyperv1.NodePool
		hostedCluster  *hyperv1.HostedCluster
		defaultSG      bool
		expectedSGs    []capiaws.AWSResourceReference
		expectError    bool
		expectNotReady bool
	}{
		{
			name: "When nodePool has security groups and defaultSG is true, it should include both",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							SecurityGroups: []hyperv1.AWSResourceReference{
								{ID: ptr.To("sg-custom")},
							},
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Status: hyperv1.HostedClusterStatus{
					Platform: &hyperv1.PlatformStatus{
						AWS: &hyperv1.AWSPlatformStatus{
							DefaultWorkerSecurityGroupID: "sg-default",
						},
					},
				},
			},
			defaultSG: true,
			expectedSGs: []capiaws.AWSResourceReference{
				{ID: ptr.To("sg-custom")},
				{ID: ptr.To("sg-default")},
			},
		},
		{
			name: "When nodePool has no security groups and defaultSG is true, it should use only default",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Status: hyperv1.HostedClusterStatus{
					Platform: &hyperv1.PlatformStatus{
						AWS: &hyperv1.AWSPlatformStatus{
							DefaultWorkerSecurityGroupID: "sg-default",
						},
					},
				},
			},
			defaultSG: true,
			expectedSGs: []capiaws.AWSResourceReference{
				{ID: ptr.To("sg-default")},
			},
		},
		{
			name: "When defaultSG is true but no default SG available, it should return NotReadyError",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Status: hyperv1.HostedClusterStatus{
					Platform: &hyperv1.PlatformStatus{
						AWS: &hyperv1.AWSPlatformStatus{
							DefaultWorkerSecurityGroupID: "",
						},
					},
				},
			},
			defaultSG:      true,
			expectError:    true,
			expectNotReady: true,
		},
		{
			name: "When defaultSG is false, it should only return nodePool security groups",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							SecurityGroups: []hyperv1.AWSResourceReference{
								{ID: ptr.To("sg-1")},
								{ID: ptr.To("sg-2")},
							},
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{},
			defaultSG:     false,
			expectedSGs: []capiaws.AWSResourceReference{
				{ID: ptr.To("sg-1")},
				{ID: ptr.To("sg-2")},
			},
		},
		{
			// Regression for OCPBUGS-105464: the CPO capability flag (defaultSG) is derived
			// from a fail-open image label and can transiently read false even after the
			// default worker SG has been created. Injection must key on the SG ID recorded in
			// status, not solely on the flag, so the resulting security group list (and thus
			// the AWSMachineTemplate hash) is identical whether the flag reads true or false.
			// Otherwise a false->true flip re-renders the template and rolls all workers. This
			// must produce the same output as the equivalent "defaultSG is true" case above.
			name: "When defaultSG is false but the default SG already exists in status, it should still inject it",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							SecurityGroups: []hyperv1.AWSResourceReference{
								{ID: ptr.To("sg-custom")},
							},
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				Status: hyperv1.HostedClusterStatus{
					Platform: &hyperv1.PlatformStatus{
						AWS: &hyperv1.AWSPlatformStatus{
							DefaultWorkerSecurityGroupID: "sg-default",
						},
					},
				},
			},
			defaultSG: false,
			expectedSGs: []capiaws.AWSResourceReference{
				{ID: ptr.To("sg-custom")},
				{ID: ptr.To("sg-default")},
			},
		},
		{
			name: "When security group has filters, it should copy filters to CAPI format",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							SecurityGroups: []hyperv1.AWSResourceReference{
								{
									Filters: []hyperv1.Filter{
										{Name: "tag:Role", Values: []string{"worker"}},
									},
								},
							},
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{},
			defaultSG:     false,
			expectedSGs: []capiaws.AWSResourceReference{
				{
					Filters: []capiaws.Filter{
						{Name: "tag:Role", Values: []string{"worker"}},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			sgs, err := buildAWSSecurityGroups(tc.nodePool, tc.hostedCluster, tc.defaultSG)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				if tc.expectNotReady {
					var notReadyErr *NotReadyError
					g.Expect(errors.As(err, &notReadyErr)).To(BeTrue())
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(sgs).To(Equal(tc.expectedSGs))
			}
		})
	}
}

func TestApplyAWSMachineOptions(t *testing.T) {
	capacityReservationID := "cr-0123456789abcdef0"

	testCases := []struct {
		name                             string
		nodePool                         *hyperv1.NodePool
		expectedNestedVirtualization     capiaws.NestedVirtualizationPolicy
		expectedSpotMarketOptions        *capiaws.SpotMarketOptions
		expectedMarketType               capiaws.MarketType
		expectedTenancy                  string
		expectedCapacityReservationID    *string
		expectedCapReservationPreference capiaws.CapacityReservationPreference
	}{
		{
			name: "When placement is nil, it should not modify spec",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: nil,
						},
					},
				},
			},
		},
		{
			name: "When nested virtualization is enabled, it should set CPUOptions on spec",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							CPUOptions: hyperv1.CPUOptions{
								NestedVirtualizationPolicy: hyperv1.NestedVirtualizationEnabled,
							},
						},
					},
				},
			},
			expectedNestedVirtualization: capiaws.NestedVirtualizationPolicyEnabled,
		},
		{
			name: "When nested virtualization is disabled, it should set CPUOptions on spec",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							CPUOptions: hyperv1.CPUOptions{
								NestedVirtualizationPolicy: hyperv1.NestedVirtualizationDisabled,
							},
						},
					},
				},
			},
			expectedNestedVirtualization: capiaws.NestedVirtualizationPolicyDisabled,
		},
		{
			name: "When AWS platform is nil, it should not modify spec",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: nil,
					},
				},
			},
		},
		{
			name: "When marketType is Spot with no MaxPrice, it should set empty SpotMarketOptions",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeSpot,
								Spot:       hyperv1.SpotOptions{},
							},
						},
					},
				},
			},
			expectedSpotMarketOptions: &capiaws.SpotMarketOptions{},
		},
		{
			name: "When marketType is Spot with MaxPrice, it should set SpotMarketOptions with MaxPrice",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeSpot,
								Spot: hyperv1.SpotOptions{
									MaxPrice: "1.50",
								},
							},
						},
					},
				},
			},
			expectedSpotMarketOptions: &capiaws.SpotMarketOptions{
				MaxPrice: ptr.To("1.50"),
			},
		},
		{
			name: "When marketType is CapacityBlock, it should set MarketType to CapacityBlock",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeCapacityBlock,
							},
						},
					},
				},
			},
			expectedMarketType: capiaws.MarketTypeCapacityBlock,
		},
		{
			name: "When marketType is OnDemand, it should set MarketType to OnDemand",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								MarketType: hyperv1.MarketTypeOnDemand,
							},
						},
					},
				},
			},
			expectedMarketType: capiaws.MarketTypeOnDemand,
		},
		{
			name: "When tenancy is dedicated, it should set tenancy on spec",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								Tenancy: "dedicated",
							},
						},
					},
				},
			},
			expectedTenancy: "dedicated",
		},
		{
			name: "When capacityReservation has ID and preference, it should set both on spec",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								CapacityReservation: &hyperv1.CapacityReservationOptions{
									ID:         &capacityReservationID,
									Preference: hyperv1.CapacityReservationPreferenceOnly,
								},
							},
						},
					},
				},
			},
			expectedCapacityReservationID:    &capacityReservationID,
			expectedCapReservationPreference: capiaws.CapacityReservationPreference(hyperv1.CapacityReservationPreferenceOnly),
			expectedMarketType:               capiaws.MarketTypeCapacityBlock,
		},
		{
			name: "When deprecated capacityReservation.MarketType is CapacityBlock and no top-level marketType, it should use deprecated value",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								CapacityReservation: &hyperv1.CapacityReservationOptions{
									MarketType: hyperv1.MarketTypeCapacityBlock,
								},
							},
						},
					},
				},
			},
			expectedMarketType: capiaws.MarketTypeCapacityBlock,
		},
		{
			name: "When tenancy is host with capacityReservation ID but no marketType, it should not default to CapacityBlock",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							Placement: &hyperv1.PlacementOptions{
								Tenancy: "host",
								CapacityReservation: &hyperv1.CapacityReservationOptions{
									ID: &capacityReservationID,
								},
							},
						},
					},
				},
			},
			expectedTenancy:               "host",
			expectedMarketType:            "",
			expectedCapacityReservationID: &capacityReservationID,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			spec := &capiaws.AWSMachineTemplateSpec{}
			applyAWSCPUOptions(tc.nodePool, spec)
			applyAWSPlacementOptions(tc.nodePool, spec)

			g.Expect(spec.Template.Spec.CPUOptions.NestedVirtualization).To(Equal(tc.expectedNestedVirtualization), "CPUOptions.NestedVirtualization mismatch")
			g.Expect(spec.Template.Spec.SpotMarketOptions).To(Equal(tc.expectedSpotMarketOptions), "SpotMarketOptions mismatch")
			g.Expect(spec.Template.Spec.MarketType).To(Equal(tc.expectedMarketType), "MarketType mismatch")
			g.Expect(spec.Template.Spec.Tenancy).To(Equal(tc.expectedTenancy), "Tenancy mismatch")
			g.Expect(spec.Template.Spec.CapacityReservationID).To(Equal(tc.expectedCapacityReservationID), "CapacityReservationID mismatch")
			g.Expect(spec.Template.Spec.CapacityReservationPreference).To(Equal(tc.expectedCapReservationPreference), "CapacityReservationPreference mismatch")
		})
	}
}

func TestApplyAWSNetworkInterfaceType(t *testing.T) {
	testCases := []struct {
		name                         string
		featureSet                   configv1.FeatureSet
		nodePool                     *hyperv1.NodePool
		expectedNetworkInterfaceType capiaws.NetworkInterfaceType
	}{
		{
			name:       "When AWSEFA is enabled and networkInterfaceType is EFA, it should set efa network interface type",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
						},
					},
				},
			},
			expectedNetworkInterfaceType: capiaws.NetworkInterfaceTypeEFAWithENAInterface,
		},
		{
			name:       "When AWSEFA is enabled and networkInterfaceType is ENA, it should set interface network interface type",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeENA,
						},
					},
				},
			},
			expectedNetworkInterfaceType: capiaws.NetworkInterfaceTypeENI,
		},
		{
			name:       "When AWSEFA is enabled and networkInterfaceType is omitted, it should leave networkInterfaceType empty",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{},
					},
				},
			},
			expectedNetworkInterfaceType: "",
		},
		{
			name:       "When AWSEFA is disabled and networkInterfaceType is EFA, it should not modify spec",
			featureSet: configv1.Default,
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
						},
					},
				},
			},
			expectedNetworkInterfaceType: "",
		},
		{
			name:       "When AWS platform is nil, it should not modify spec",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{},
				},
			},
			expectedNetworkInterfaceType: "",
		},
	}

	t.Cleanup(func() {
		featuregate.ConfigureFeatureSet(string(configv1.Default))
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			featuregate.ConfigureFeatureSet(string(tc.featureSet))
			spec := &capiaws.AWSMachineTemplateSpec{}
			applyAWSNetworkInterfaceType(tc.nodePool, spec)
			g.Expect(spec.Template.Spec.NetworkInterfaceType).To(Equal(tc.expectedNetworkInterfaceType))
		})
	}
}

func TestAwsMinVersionRequirements(t *testing.T) {
	capacityReservationID := "cr-fakeID"

	testCases := []struct {
		name           string
		featureSet     configv1.FeatureSet
		annotations    map[string]string
		awsPlatform    *hyperv1.AWSNodePoolPlatform
		expectedFields []string
	}{
		{
			name:           "When the AWS platform is nil, it should return no requirements",
			featureSet:     configv1.TechPreviewNoUpgrade,
			awsPlatform:    nil,
			expectedFields: nil,
		},
		{
			name:           "When no version-gated fields are set, it should return no requirements",
			featureSet:     configv1.TechPreviewNoUpgrade,
			awsPlatform:    &hyperv1.AWSNodePoolPlatform{InstanceType: "m5.large"},
			expectedFields: nil,
		},
		{
			name:       "When capacityReservation and networkInterfaceType are set with AWSEFA enabled, it should return both requirements",
			featureSet: configv1.TechPreviewNoUpgrade,
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				Placement:            &hyperv1.PlacementOptions{CapacityReservation: &hyperv1.CapacityReservationOptions{ID: &capacityReservationID}},
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
			expectedFields: []string{"capacityReservation", "networkInterfaceType"},
		},
		{
			name:           "When networkInterfaceType is set with AWSEFA disabled, it should skip the requirement",
			featureSet:     configv1.Default,
			awsPlatform:    &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedFields: nil,
		},
		{
			name:           "When networkInterfaceType is set and the HostedCluster overrides the CAPA image, it should skip the requirement",
			featureSet:     configv1.TechPreviewNoUpgrade,
			annotations:    map[string]string{hyperv1.ClusterAPIProviderAWSImage: "quay.io/example/capa:custom"},
			awsPlatform:    &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeENA},
			expectedFields: nil,
		},
	}

	t.Cleanup(func() {
		featuregate.ConfigureFeatureSet(string(configv1.Default))
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			featuregate.ConfigureFeatureSet(string(tc.featureSet))

			nodePool := &hyperv1.NodePool{Spec: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: tc.awsPlatform}}}
			hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Annotations: tc.annotations}}

			var fields []string
			for _, req := range awsMinVersionRequirements(nodePool, hc) {
				fields = append(fields, req.field)
				g.Expect(req.min.String()).To(Equal("4.19.0"), "unexpected minimum version for %s", req.field)
			}
			g.Expect(fields).To(Equal(tc.expectedFields))
		})
	}
}

func TestUnmetMinVersionRequirements(t *testing.T) {
	reqs := []minVersionRequirement{
		{field: "fieldA", min: semver.MustParse("4.19.0")},
		{field: "fieldB", min: semver.MustParse("4.21.0")},
	}

	testCases := []struct {
		name           string
		version        string
		expectedFields []string
	}{
		{
			name:           "When the version is below every minimum, it should return every requirement",
			version:        "4.18.9",
			expectedFields: []string{"fieldA", "fieldB"},
		},
		{
			name:           "When the version meets only the lower minimum, it should return the higher requirement",
			version:        "4.20.3",
			expectedFields: []string{"fieldB"},
		},
		{
			name:           "When the version is a pre-release of the minimum minor, it should treat the requirement as met",
			version:        "4.19.0-rc.1",
			expectedFields: []string{"fieldB"},
		},
		{
			name:           "When the version is a newer major, it should return no requirements",
			version:        "5.0.0-0.ci-2026-12-06-165439",
			expectedFields: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var fields []string
			for _, req := range unmetMinVersionRequirements(semver.MustParse(tc.version), reqs) {
				fields = append(fields, req.field)
			}
			g.Expect(fields).To(Equal(tc.expectedFields))
		})
	}
}

// newMinVersionTestReconciler returns a NodePoolReconciler and HostedCluster whose completed
// version history reports version, with the pull secret the version lookup expects.
func newMinVersionTestReconciler(version string, annotations map[string]string) (*NodePoolReconciler, *hyperv1.HostedCluster) {
	hc := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Annotations: annotations},
		Spec:       hyperv1.HostedClusterSpec{PullSecret: corev1.LocalObjectReference{Name: "fake-pullsecret"}},
		Status: hyperv1.HostedClusterStatus{
			Version: &hyperv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{{CompletionTime: &metav1.Time{}, Version: version}},
			},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(fakePullSecret(hc)).Build()
	return &NodePoolReconciler{Client: fakeClient}, hc
}

func TestNodePoolReconciler_ValidateMinHostedClusterVersion(t *testing.T) {
	testCases := []struct {
		name          string
		version       string
		reqs          []minVersionRequirement
		expectedError string
	}{
		{
			name:    "When there are no requirements, it should succeed without a version lookup",
			version: "not-a-version",
			reqs:    nil,
		},
		{
			name:    "When every requirement is met, it should succeed",
			version: "4.19.0",
			reqs:    []minVersionRequirement{{field: "networkInterfaceType", min: semver.MustParse("4.19.0")}},
		},
		{
			name:    "When several requirements are unmet, it should list every unmet field in one error",
			version: "4.18.0",
			reqs: []minVersionRequirement{
				{field: "capacityReservation", min: semver.MustParse("4.19.0")},
				{field: "fooBar", min: semver.MustParse("4.21.0")},
			},
			expectedError: "HostedCluster version 4.18.0 does not meet NodePool field requirements: capacityReservation requires 4.19+, fooBar requires 4.21+",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			r, hc := newMinVersionTestReconciler(tc.version, nil)
			err := r.validateMinHostedClusterVersion(t.Context(), hc, tc.reqs)
			if tc.expectedError == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(tc.expectedError))
		})
	}
}

func TestNodePoolReconciler_WithholdAWSNetworkInterfaceType(t *testing.T) {
	capacityReservationID := "cr-fakeID"

	testCases := []struct {
		name             string
		featureSet       configv1.FeatureSet
		version          string
		annotations      map[string]string
		awsPlatform      *hyperv1.AWSNodePoolPlatform
		expectedWithhold bool
	}{
		{
			name:             "When networkInterfaceType is set below 4.19, it should withhold the field",
			featureSet:       configv1.TechPreviewNoUpgrade,
			version:          "4.18.0",
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: true,
		},
		{
			name:             "When networkInterfaceType is set on 4.19, it should not withhold the field",
			featureSet:       configv1.TechPreviewNoUpgrade,
			version:          "4.19.0",
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: false,
		},
		{
			name:             "When networkInterfaceType is set below 4.19 with a CAPA image override, it should not withhold the field",
			featureSet:       configv1.TechPreviewNoUpgrade,
			version:          "4.18.0",
			annotations:      map[string]string{hyperv1.ClusterAPIProviderAWSImage: "quay.io/example/capa:custom"},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: false,
		},
		{
			name:       "When only capacityReservation is below its minimum version, it should not withhold networkInterfaceType",
			featureSet: configv1.TechPreviewNoUpgrade,
			version:    "4.18.0",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				Placement: &hyperv1.PlacementOptions{CapacityReservation: &hyperv1.CapacityReservationOptions{ID: &capacityReservationID}},
			},
			expectedWithhold: false,
		},
		{
			name:             "When networkInterfaceType is omitted, it should not look up the version or withhold anything",
			featureSet:       configv1.TechPreviewNoUpgrade,
			version:          "not-a-version",
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{},
			expectedWithhold: false,
		},
	}

	t.Cleanup(func() {
		featuregate.ConfigureFeatureSet(string(configv1.Default))
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			featuregate.ConfigureFeatureSet(string(tc.featureSet))
			r, hc := newMinVersionTestReconciler(tc.version, tc.annotations)
			nodePool := &hyperv1.NodePool{Spec: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: tc.awsPlatform}}}

			withhold, err := r.withholdAWSNetworkInterfaceType(t.Context(), nodePool, hc)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(withhold).To(Equal(tc.expectedWithhold))
		})
	}
}

// TestAWSMachineTemplateSpec_StreamSelection verifies that on a multi-stream
// OCP 5.0+ payload, passing different rhelStream values to awsMachineTemplateSpec
// selects different AMIs and produces different machine template name hashes,
// confirming that a stream switch triggers a CAPI node rollout.
func TestAWSMachineTemplateSpec_StreamSelection(t *testing.T) {
	g := NewWithT(t)

	const (
		legacyAMI = "ami-legacy-rhel9"
		rhel10AMI = "ami-rhel10-new"
		region    = "us-east-1"
	)

	releaseImage := &releaseinfo.ReleaseImage{
		ImageStream:    &v1.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "5.0.0"}},
		StreamMetadata: testAWSStreamWithRelease("x86_64", region, legacyAMI, "5.0.0"),
		OSStreams: map[string]*stream.Stream{
			"rhel-9":  testAWSStreamWithRelease("x86_64", region, legacyAMI, "5.0.0"),
			"rhel-10": testAWSStreamWithRelease("x86_64", region, rhel10AMI, "5.0.0"),
		},
	}

	hostedCluster := &hyperv1.HostedCluster{
		Spec: hyperv1.HostedClusterSpec{
			Platform: hyperv1.PlatformSpec{
				AWS: &hyperv1.AWSPlatformSpec{Region: region},
			},
		},
		Status: hyperv1.HostedClusterStatus{
			Platform: &hyperv1.PlatformStatus{
				AWS: &hyperv1.AWSPlatformStatus{DefaultWorkerSecurityGroupID: "sg-default"},
			},
		},
	}

	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool"},
		Spec: hyperv1.NodePoolSpec{
			Arch: hyperv1.ArchitectureAMD64,
			Platform: hyperv1.NodePoolPlatform{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSNodePoolPlatform{},
			},
		},
	}

	// Legacy path (empty stream) should select the RHEL-9 AMI from StreamMetadata.
	legacySpec, err := awsMachineTemplateSpec(infraName, hostedCluster, nodePool, true, releaseImage, "")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(*legacySpec.Template.Spec.AMI.ID).To(Equal(legacyAMI))

	// Concrete "rhel-10" stream should select the RHEL-10 AMI from OSStreams.
	rhel10Spec, err := awsMachineTemplateSpec(infraName, hostedCluster, nodePool, true, releaseImage, "rhel-10")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(*rhel10Spec.Template.Spec.AMI.ID).To(Equal(rhel10AMI))

	// Different AMIs should produce different machine template name hashes,
	// causing CAPI to create a new infrastructure ref and trigger node replacement.
	legacyJSON, err := json.Marshal(legacySpec)
	g.Expect(err).ToNot(HaveOccurred())
	rhel10JSON, err := json.Marshal(rhel10Spec)
	g.Expect(err).ToNot(HaveOccurred())

	g.Expect(generateMachineTemplateName(nodePool, legacyJSON)).
		ToNot(Equal(generateMachineTemplateName(nodePool, rhel10JSON)),
			"different streams should produce different machine template names")
}

func TestAWSTagConflicts(t *testing.T) {
	tests := []struct {
		name               string
		nodePoolTags       []hyperv1.AWSNodePoolResourceTag
		clusterTags        []hyperv1.AWSClusterResourceTag
		expectedBlocked    []string
		expectedOverridden []string
	}{
		{
			name: "no tags on either side",
		},
		{
			name: "no overlap",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "np-key", Value: "np-value"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "cluster-key", Value: "cluster-value"},
			},
		},
		{
			name: "overlap with same value",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "shared", Value: "same"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "shared", Value: "same"},
			},
		},
		{
			name: "When tags overlap with different values, it should report them as blocked",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "env", Value: "staging"},
				{Key: "team", Value: "np-team"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod"},
				{Key: "team", Value: "cluster-team"},
			},
			expectedBlocked: []string{"env", "team"},
		},
		{
			name: "When overridePolicy is Allow, it should report the conflict as overridden",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "env", Value: "staging"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyAllow},
			},
			expectedOverridden: []string{"env"},
		},
		{
			name: "When overridePolicy is Deny, it should report the conflict as blocked",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "env", Value: "staging"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyDeny},
			},
			expectedBlocked: []string{"env"},
		},
		{
			name: "When overridePolicies are mixed, it should split conflicts into blocked and overridden",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "env", Value: "staging"},
				{Key: "team", Value: "np-team"},
				{Key: "region", Value: "np-region"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyAllow},
				{Key: "team", Value: "cluster-team"},
				{Key: "region", Value: "cluster-region", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyDeny},
			},
			expectedBlocked:    []string{"region", "team"},
			expectedOverridden: []string{"env"},
		},
		{
			name: "duplicate NodePool keys where final value matches cluster",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "env", Value: "staging"},
				{Key: "env", Value: "prod"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod"},
			},
		},
		{
			name: "When overlapping and non-overlapping tags are mixed, it should report overlaps as blocked",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "np-only", Value: "value"},
				{Key: "shared", Value: "np-value"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "cluster-only", Value: "value"},
				{Key: "shared", Value: "cluster-value"},
			},
			expectedBlocked: []string{"shared"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			nodePool := &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							ResourceTags: tt.nodePoolTags,
						},
					},
				},
			}
			hostedCluster := &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{
							ResourceTags: tt.clusterTags,
						},
					},
				},
			}
			result := awsTagConflicts(nodePool, hostedCluster)
			if tt.expectedBlocked == nil {
				g.Expect(result.blocked).To(BeEmpty())
			} else {
				g.Expect(result.blocked).To(Equal(tt.expectedBlocked))
			}
			if tt.expectedOverridden == nil {
				g.Expect(result.overridden).To(BeEmpty())
			} else {
				g.Expect(result.overridden).To(Equal(tt.expectedOverridden))
			}
		})
	}
}

func TestSetAWSResourceTagConflictCondition(t *testing.T) {
	tests := []struct {
		name                string
		nodePoolTags        []hyperv1.AWSNodePoolResourceTag
		clusterTags         []hyperv1.AWSClusterResourceTag
		nilAWSPlatform      bool
		expectedStatus      corev1.ConditionStatus
		expectedReason      string
		expectedMsgContains string
		conditionSet        bool
	}{
		{
			name:           "When AWS platform is nil, it should remove the condition",
			nilAWSPlatform: true,
			conditionSet:   false,
		},
		{
			name:                "When there are no conflicts, it should set condition to False",
			nodePoolTags:        []hyperv1.AWSNodePoolResourceTag{{Key: "np-key", Value: "np-value"}},
			clusterTags:         []hyperv1.AWSClusterResourceTag{{Key: "cluster-key", Value: "cluster-value"}},
			expectedStatus:      corev1.ConditionFalse,
			expectedReason:      hyperv1.AWSResourceTagNoConflictReason,
			expectedMsgContains: "No AWS resource tag conflicts detected",
			conditionSet:        true,
		},
		{
			name:                "When conflicts exist with unset overridePolicy, it should set condition to True with conflict message",
			nodePoolTags:        []hyperv1.AWSNodePoolResourceTag{{Key: "env", Value: "staging"}},
			clusterTags:         []hyperv1.AWSClusterResourceTag{{Key: "env", Value: "prod"}},
			expectedStatus:      corev1.ConditionTrue,
			expectedReason:      hyperv1.AWSResourceTagConflictDetectedReason,
			expectedMsgContains: "conflicts detected",
			conditionSet:        true,
		},
		{
			name:         "When all conflicts are allowed, it should set condition to False with override message",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{{Key: "env", Value: "staging"}},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyAllow},
			},
			expectedStatus:      corev1.ConditionFalse,
			expectedReason:      hyperv1.AWSResourceTagNoConflictReason,
			expectedMsgContains: "overrides applied for keys env",
			conditionSet:        true,
		},
		{
			name:         "When all conflicts are denied, it should set condition to True",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{{Key: "env", Value: "staging"}},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyDeny},
			},
			expectedStatus:      corev1.ConditionTrue,
			expectedReason:      hyperv1.AWSResourceTagConflictDetectedReason,
			expectedMsgContains: "conflicts detected",
			conditionSet:        true,
		},
		{
			name: "When blocked and overridden conflicts are mixed, it should set condition to True with combined message",
			nodePoolTags: []hyperv1.AWSNodePoolResourceTag{
				{Key: "env", Value: "staging"},
				{Key: "team", Value: "np-team"},
			},
			clusterTags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod"},
				{Key: "team", Value: "cluster-team", OverridePolicy: hyperv1.AWSResourceTagOverridePolicyAllow},
			},
			expectedStatus:      corev1.ConditionTrue,
			expectedReason:      hyperv1.AWSResourceTagConflictDetectedReason,
			expectedMsgContains: "conflicts detected",
			conditionSet:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: &hyperv1.AWSNodePoolPlatform{
							ResourceTags: tt.nodePoolTags,
						},
					},
				},
			}
			hostedCluster := &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{
							ResourceTags: tt.clusterTags,
						},
					},
				},
			}
			if tt.nilAWSPlatform {
				hostedCluster.Spec.Platform.AWS = nil
			}

			setAWSResourceTagConflictCondition(nodePool, hostedCluster)

			cond := FindStatusCondition(nodePool.Status.Conditions, hyperv1.NodePoolAWSResourceTagConflictConditionType)
			if !tt.conditionSet {
				g.Expect(cond).To(BeNil())
				return
			}
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(tt.expectedStatus))
			g.Expect(cond.Reason).To(Equal(tt.expectedReason))
			g.Expect(cond.ObservedGeneration).To(Equal(int64(1)))
			g.Expect(cond.Message).To(ContainSubstring(tt.expectedMsgContains))
		})
	}
}

func TestCAPI_ReconcileAWSMachines(t *testing.T) {
	const (
		controlPlaneNamespace = "clusters-example"
		capiClusterName       = "example-4k8wz"
	)
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example-us-east-1a",
			Namespace: "clusters",
		},
		Spec: hyperv1.NodePoolSpec{
			Platform: hyperv1.NodePoolPlatform{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSNodePoolPlatform{
					ResourceTags: []hyperv1.AWSNodePoolResourceTag{{Key: "team", Value: "payments"}},
				},
			},
		},
	}
	hostedCluster := &hyperv1.HostedCluster{
		Spec: hyperv1.HostedClusterSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					ResourceTags: []hyperv1.AWSClusterResourceTag{{Key: "env", Value: "prod"}},
				},
			},
		},
	}
	desiredTags := capiaws.Tags{
		"env":  "prod",
		"team": "payments",
		"kubernetes.io/cluster/" + capiClusterName: infraLifecycleOwned,
	}
	instanceSeq := 0
	newAWSMachine := func(name, namespace, machineDeployment string, tags capiaws.Tags) *capiaws.AWSMachine {
		instanceSeq++
		return &capiaws.AWSMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    map[string]string{capiv1.MachineDeploymentNameLabel: machineDeployment},
			},
			Spec: capiaws.AWSMachineSpec{
				InstanceType:   "m5.xlarge",
				ProviderID:     ptr.To(fmt.Sprintf("aws:///us-east-1a/i-0abc1234def%06d", instanceSeq)),
				AdditionalTags: tags,
			},
		}
	}
	outdatedTags := func() capiaws.Tags {
		return capiaws.Tags{"env": "dev", "stale-tag": "remove-me"}
	}
	listErr := errors.New("injected list failure")
	errA := apierrors.NewInternalError(errors.New("injected failure for aws-a"))
	errD := apierrors.NewServiceUnavailable("injected failure for aws-d")

	testCases := []struct {
		name    string
		objects []*capiaws.AWSMachine
		// victim names the AWSMachine deleted after it is listed.
		victim      string
		patchErrors map[string]error
		listErr     error

		expectErrIs          []error
		expectErrContains    []string
		expectErrNotContains []string
		expectPatchCalls     []string
		expectDesiredTags    []string
		expectUntouched      []string
		expectDeleted        []string
	}{
		{
			name: "When AWSMachines of the NodePool have outdated tags, it should patch only those AWSMachines with the desired tags",
			objects: []*capiaws.AWSMachine{
				newAWSMachine("aws-a", controlPlaneNamespace, nodePool.Name, outdatedTags()),
				newAWSMachine("aws-untagged", controlPlaneNamespace, nodePool.Name, nil),
				newAWSMachine("aws-uptodate", controlPlaneNamespace, nodePool.Name, maps.Clone(desiredTags)),
				newAWSMachine("aws-other-md", controlPlaneNamespace, "other-nodepool", outdatedTags()),
				newAWSMachine("aws-other-ns", "clusters-other", nodePool.Name, outdatedTags()),
			},
			expectPatchCalls:  []string{"aws-a", "aws-untagged"},
			expectDesiredTags: []string{"aws-a", "aws-untagged", "aws-uptodate"},
			expectUntouched:   []string{"aws-uptodate", "aws-other-md", "aws-other-ns"},
		},
		{
			name: "When the NodePool has no AWSMachines, it should return nil without writing any AWSMachine",
			objects: []*capiaws.AWSMachine{
				newAWSMachine("aws-other-md", controlPlaneNamespace, "other-nodepool", outdatedTags()),
				newAWSMachine("aws-other-ns", "clusters-other", nodePool.Name, outdatedTags()),
			},
			expectUntouched: []string{"aws-other-md", "aws-other-ns"},
		},
		{
			name: "When an AWSMachine is deleted after it is listed, it should skip it without creating it and still patch later AWSMachines",
			objects: []*capiaws.AWSMachine{
				newAWSMachine("aws-a", controlPlaneNamespace, nodePool.Name, outdatedTags()),
				newAWSMachine("aws-b", controlPlaneNamespace, nodePool.Name, outdatedTags()),
			},
			victim:            "aws-a",
			expectPatchCalls:  []string{"aws-a", "aws-b"},
			expectDesiredTags: []string{"aws-b"},
			expectDeleted:     []string{"aws-a"},
		},
		{
			name: "When patching AWSMachines fails with non-NotFound errors, it should aggregate every failure and continue with remaining AWSMachines",
			objects: []*capiaws.AWSMachine{
				newAWSMachine("aws-a", controlPlaneNamespace, nodePool.Name, outdatedTags()),
				newAWSMachine("aws-b", controlPlaneNamespace, nodePool.Name, outdatedTags()),
				newAWSMachine("aws-c", controlPlaneNamespace, nodePool.Name, outdatedTags()),
				newAWSMachine("aws-d", controlPlaneNamespace, nodePool.Name, outdatedTags()),
			},
			victim:               "aws-b",
			patchErrors:          map[string]error{"aws-a": errA, "aws-d": errD},
			expectErrIs:          []error{errA, errD},
			expectErrContains:    []string{"failed to reconcile AWSMachine aws-a", "failed to reconcile AWSMachine aws-d"},
			expectErrNotContains: []string{"aws-b"},
			expectPatchCalls:     []string{"aws-a", "aws-b", "aws-c", "aws-d"},
			expectDesiredTags:    []string{"aws-c"},
			expectDeleted:        []string{"aws-b"},
		},
		{
			name: "When listing AWSMachines fails, it should return the list error without writing any AWSMachine",
			objects: []*capiaws.AWSMachine{
				newAWSMachine("aws-a", controlPlaneNamespace, nodePool.Name, outdatedTags()),
			},
			listErr:           listErr,
			expectErrIs:       []error{listErr},
			expectErrContains: []string{"failed to list AWSMachines for NodePool " + nodePool.Name},
			expectUntouched:   []string{"aws-a"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			objects := make([]client.Object, 0, len(tc.objects))
			var victim client.Object
			for _, m := range tc.objects {
				objects = append(objects, m)
				if m.Name == tc.victim {
					victim = m
				}
			}
			rc := newPropagationRaceClient(t, objects, victim, tc.patchErrors, tc.listErr)

			before := map[string]*capiaws.AWSMachine{}
			for _, m := range tc.objects {
				got := &capiaws.AWSMachine{}
				g.Expect(rc.Get(t.Context(), client.ObjectKeyFromObject(m), got)).To(Succeed())
				before[m.Name] = got
			}

			c := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						Client:                rc,
						nodePool:              nodePool,
						hostedCluster:         hostedCluster,
						controlplaneNamespace: controlPlaneNamespace,
					},
				},
				capiClusterName: capiClusterName,
			}
			err := c.reconcileAWSMachines(t.Context())

			if len(tc.expectErrIs) == 0 {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				for _, want := range tc.expectErrIs {
					g.Expect(errors.Is(err, want)).To(BeTrue(), "error must retain %v, got %v", want, err)
				}
			}
			for _, s := range tc.expectErrContains {
				g.Expect(err.Error()).To(ContainSubstring(s))
			}
			for _, s := range tc.expectErrNotContains {
				g.Expect(err.Error()).ToNot(ContainSubstring(s))
			}

			g.Expect(rc.creates).To(BeEmpty(), "an AWSMachine deleted after List must never be created")
			g.Expect(rc.updates).To(BeEmpty(), "AWSMachines must only be patched")
			g.Expect(rc.patches).To(ConsistOf(tc.expectPatchCalls))

			for _, name := range tc.expectDeleted {
				err := rc.Get(t.Context(), client.ObjectKeyFromObject(before[name]), &capiaws.AWSMachine{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "AWSMachine %s must stay deleted, got %v", name, err)
			}
			for _, name := range tc.expectDesiredTags {
				got := &capiaws.AWSMachine{}
				g.Expect(rc.Get(t.Context(), client.ObjectKeyFromObject(before[name]), got)).To(Succeed())
				g.Expect(got.Spec.AdditionalTags).To(Equal(desiredTags), "AWSMachine %s tags", name)
				// Only the tags may change; every other spec field must be preserved.
				wantSpec := before[name].Spec.DeepCopy()
				wantSpec.AdditionalTags = desiredTags
				g.Expect(got.Spec).To(Equal(*wantSpec))
				g.Expect(got.Labels).To(Equal(before[name].Labels))
			}
			for _, name := range tc.expectUntouched {
				got := &capiaws.AWSMachine{}
				g.Expect(rc.Get(t.Context(), client.ObjectKeyFromObject(before[name]), got)).To(Succeed())
				g.Expect(got.ResourceVersion).To(Equal(before[name].ResourceVersion), "AWSMachine %s must not be written", name)
				g.Expect(got.Spec).To(Equal(before[name].Spec))
			}
		})
	}
}
