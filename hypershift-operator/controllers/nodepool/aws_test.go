package nodepool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	"github.com/openshift/hypershift/pkg/manifests"
	"github.com/openshift/hypershift/support/api"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/releaseinfo"
	fakereleaseprovider "github.com/openshift/hypershift/support/releaseinfo/fake"
	supportutil "github.com/openshift/hypershift/support/util"

	configv1 "github.com/openshift/api/config/v1"
	v1 "github.com/openshift/api/image/v1"

	appsv1 "k8s.io/api/apps/v1"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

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
			name:       "When AWSEFA is enabled and networkInterfaceType is unset on an existing NodePool, it should reuse the existing template name",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "stable-tp-nodepool"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:          amiName,
						InstanceType: "m5.large",
					}},
				},
			},
			existingTemplate: defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
				template.Name = "stable-tp-template-name"
				template.Spec.Template.Spec.InstanceType = "m5.large"
			}),
			expectedName:                 "stable-tp-template-name",
			expectedTags:                 capiaws.Tags{},
			expectedNetworkInterfaceType: "",
		},
		{
			name:       "When AWSEFA is enabled and networkInterfaceType is unset on a new NodePool, it should produce the pre-change template hash",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "new-tp-nodepool"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{
						AMI:          amiName,
						InstanceType: "m5.large",
					}},
				},
			},
			expectedName: func() string {
				template := defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
					template.Spec.Template.Spec.InstanceType = "m5.large"
					template.Spec.Template.Spec.AdditionalTags = nil
				})
				name, _ := mockTemplateNameGenerator(template.Spec)
				return name
			}(),
			expectedTags:                 capiaws.Tags{},
			expectedNetworkInterfaceType: "",
		},
		{
			name:       "When networkInterfaceType is withheld on a new NodePool with no existing template, it should omit the field and use the non-EFA template hash",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "new-efa-withheld-nodepool"},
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
			expectedName: func() string {
				template := defaultAWSMachineTemplate(func(template *capiaws.AWSMachineTemplate) {
					template.Spec.Template.Spec.InstanceType = "c5n.9xlarge"
					template.Spec.Template.Spec.AdditionalTags = nil
				})
				name, _ := mockTemplateNameGenerator(template.Spec)
				return name
			}(),
			expectedTags:                 capiaws.Tags{},
			expectedNetworkInterfaceType: "",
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
			name:       "When networkInterfaceType is withheld and the existing template already uses EFA, it should keep EFA and reuse the existing template name",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "efa-kept-nodepool"},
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
				template.Name = "efa-kept-template-name"
				template.Spec.Template.Spec.InstanceType = "c5n.9xlarge"
				template.Spec.Template.Spec.NetworkInterfaceType = capiaws.NetworkInterfaceTypeEFAWithENAInterface
			}),
			expectedName:                 "efa-kept-template-name",
			expectedTags:                 capiaws.Tags{},
			expectedNetworkInterfaceType: capiaws.NetworkInterfaceTypeEFAWithENAInterface,
		},
		{
			name:       "When networkInterfaceType is withheld and the existing template uses ENA, it should keep ENA and reuse the existing template name",
			featureSet: configv1.TechPreviewNoUpgrade,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "ena-kept-nodepool"},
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
				template.Name = "ena-kept-template-name"
				template.Spec.Template.Spec.InstanceType = "c5n.9xlarge"
				template.Spec.Template.Spec.NetworkInterfaceType = capiaws.NetworkInterfaceTypeENI
			}),
			expectedName:                 "ena-kept-template-name",
			expectedTags:                 capiaws.Tags{},
			expectedNetworkInterfaceType: capiaws.NetworkInterfaceTypeENI,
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
				capiClusterName: infraName,
				awsNICCheck:     awsNetworkInterfaceTypeCheck{withhold: tc.withholdAWSNetworkInterfaceType},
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
		controlPlaneVersion  string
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
			expectedError: "capacityReservation is only supported on OpenShift 4.19+, HostedCluster version is 4.18.0",
		},
		{
			name:                 "When hostedCluster version is a 4.19 pre-release with capacityReservation, it should succeed",
			featureSet:           configv1.Default,
			hostedClusterVersion: "4.19.0-rc.1",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				Placement: &hyperv1.PlacementOptions{
					CapacityReservation: &hyperv1.CapacityReservationOptions{
						ID: &capacityReservationID,
					},
				},
			},
		},
		{
			name:                 "When AWSEFA is enabled and HostedCluster version is below 4.19, it should fail",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.18.0",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
			expectedError: "Control plane release 4.18.0 does not meet NodePool field requirements: networkInterfaceType requires 4.19+",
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
			expectedError: "capacityReservation is only supported on OpenShift 4.19+, HostedCluster version is 4.18.0; Control plane release 4.18.0 does not meet NodePool field requirements: networkInterfaceType requires 4.19+",
		},
		{
			name:                 "When a 4.18 guest uses a confirmed 4.19 control plane and both fields are set, it should reject only capacityReservation",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.18.0",
			controlPlaneVersion:  "4.19.2",
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				Placement:            &hyperv1.PlacementOptions{CapacityReservation: &hyperv1.CapacityReservationOptions{ID: &capacityReservationID}},
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
			expectedError: "capacityReservation is only supported on OpenShift 4.19+, HostedCluster version is 4.18.0",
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
			name:                 "When AWSEFA is enabled on 4.18 with capi-provider-aws-image override, it should still fail",
			featureSet:           configv1.TechPreviewNoUpgrade,
			hostedClusterVersion: "4.18.0",
			annotations:          map[string]string{hyperv1.ClusterAPIProviderAWSImage: "quay.io/example/capa:custom"},
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
			expectedError: "Control plane release 4.18.0 does not meet NodePool field requirements: networkInterfaceType requires 4.19+",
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

			providerVersion := tc.controlPlaneVersion
			if providerVersion == "" {
				providerVersion = tc.hostedClusterVersion
			}
			reconciler, hostedcluster := newMinVersionTestReconciler(minVersionTestVersions{
				guestCompleted:              tc.hostedClusterVersion,
				guestRelease:                tc.hostedClusterVersion,
				capiProviderVersion:         providerVersion,
				capiProviderRolloutComplete: true,
				controlPlaneRelease:         tc.controlPlaneVersion,
			})
			hostedcluster.Annotations = tc.annotations

			nodePool := &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						AWS: tc.awsPlatform,
					},
				},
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

			if err.Error() != tc.expectedError {
				t.Fatalf("expected error %s, got %v", tc.expectedError, err)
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
			name:       "When capacityReservation and networkInterfaceType are set with AWSEFA enabled, it should return only networkInterfaceType (capacityReservation uses hostedCluster version)",
			featureSet: configv1.TechPreviewNoUpgrade,
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				Placement:            &hyperv1.PlacementOptions{CapacityReservation: &hyperv1.CapacityReservationOptions{ID: &capacityReservationID}},
				NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA,
			},
			expectedFields: []string{"networkInterfaceType"},
		},
		{
			name:           "When networkInterfaceType is set with AWSEFA disabled, it should skip the requirement",
			featureSet:     configv1.Default,
			awsPlatform:    &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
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

			var fields []string
			for _, req := range awsMinVersionRequirements(nodePool) {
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

const (
	minVersionTestGuestReleaseImage        = "quay.io/openshift-release-dev/ocp-release:guest"
	minVersionTestControlPlaneReleaseImage = "quay.io/openshift-release-dev/ocp-release:control-plane"
)

// recordingReleaseProvider wraps FakeReleaseProvider to record the pull secret used for Lookup
// and optionally return an error.
type recordingReleaseProvider struct {
	*fakereleaseprovider.FakeReleaseProvider
	lookupErr      error
	lastImage      string
	lastPullSecret []byte
}

func (p *recordingReleaseProvider) Lookup(ctx context.Context, image string, pullSecret []byte) (*releaseinfo.ReleaseImage, error) {
	p.lastImage = image
	p.lastPullSecret = append([]byte(nil), pullSecret...)
	if p.lookupErr != nil {
		return nil, p.lookupErr
	}
	return p.FakeReleaseProvider.Lookup(ctx, image, pullSecret)
}

// minVersionTestVersions describes the HostedCluster versions a min-version test sees. Empty
// fields are left unset so tests choose the source of provider rollout evidence.
type minVersionTestVersions struct {
	// runningProvider defaults to the CPC version; set it explicitly to simulate a stale CPC.
	runningProvider string
	// capiProviderVersion is status.version on the capi-provider ControlPlaneComponent.
	capiProviderVersion string
	// capiProviderRolloutComplete sets RolloutComplete=True (default false when version is set
	// and this is false) on the capi-provider ControlPlaneComponent.
	capiProviderRolloutComplete bool
	// guestPartialCount adds that many open Partial status.version.history entries (nil CompletionTime).
	guestPartialCount int
	// guestAbandonedPartial is a newer Partial status.version.history entry with CompletionTime set.
	guestAbandonedPartial string
	// guestCompleted is the newest Completed status.version.history entry.
	guestCompleted string
	// controlPlanePartial is a newer Partial status.controlPlaneVersion.history entry.
	controlPlanePartial string
	// controlPlaneAbandonedPartial is a second Partial status.controlPlaneVersion.history entry
	// with CompletionTime set (simulating a retargeted rollout).
	controlPlaneAbandonedPartial string
	// controlPlaneCompleted is the newest Completed status.controlPlaneVersion.history entry.
	controlPlaneCompleted string
	// controlPlaneRelease is the version of spec.controlPlaneRelease. When empty,
	// spec.controlPlaneRelease is not set.
	controlPlaneRelease string
	// guestRelease is the version of spec.release.
	guestRelease string
	// syncedCPPullSecret is the synced control-plane pull secret JSON stored in the HCP namespace.
	syncedCPPullSecret string
	// existingTemplateNIC seeds a MachineDeployment and AWSMachineTemplate for nodePool "test-np"
	// with the given NetworkInterfaceType.
	existingTemplateNIC capiaws.NetworkInterfaceType
	// lookupErr makes ReleaseProvider.Lookup return this error.
	lookupErr error
}

// newMinVersionTestReconciler returns a NodePoolReconciler and HostedCluster that report the given
// versions, with the pull secret and ControlPlaneComponent objects the version lookup expects.
func newMinVersionTestReconciler(v minVersionTestVersions) (*NodePoolReconciler, *hyperv1.HostedCluster) {
	now := metav1.Now()
	hc := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test"},
		Spec: hyperv1.HostedClusterSpec{
			PullSecret: corev1.LocalObjectReference{Name: "fake-pullsecret"},
			Release:    hyperv1.Release{Image: minVersionTestGuestReleaseImage},
		},
	}
	if v.controlPlaneRelease != "" {
		hc.Spec.ControlPlaneRelease = &hyperv1.Release{Image: minVersionTestControlPlaneReleaseImage}
	}
	var guestHistory []configv1.UpdateHistory
	for i := 0; i < v.guestPartialCount; i++ {
		guestHistory = append(guestHistory, configv1.UpdateHistory{
			State:   configv1.PartialUpdate,
			Version: fmt.Sprintf("4.1%d.0", 9-i),
		})
	}
	if v.guestAbandonedPartial != "" {
		guestHistory = append(guestHistory, configv1.UpdateHistory{
			State:          configv1.PartialUpdate,
			CompletionTime: &now,
			Version:        v.guestAbandonedPartial,
		})
	}
	if v.guestCompleted != "" {
		guestHistory = append(guestHistory, configv1.UpdateHistory{
			State:          configv1.CompletedUpdate,
			CompletionTime: &now,
			Version:        v.guestCompleted,
		})
	}
	if len(guestHistory) > 0 {
		hc.Status.Version = &hyperv1.ClusterVersionStatus{History: guestHistory}
	}
	if v.controlPlanePartial != "" {
		hc.Status.ControlPlaneVersion.History = append(hc.Status.ControlPlaneVersion.History,
			hyperv1.ControlPlaneUpdateHistory{State: configv1.PartialUpdate, Version: v.controlPlanePartial})
	}
	if v.controlPlaneAbandonedPartial != "" {
		hc.Status.ControlPlaneVersion.History = append(hc.Status.ControlPlaneVersion.History,
			hyperv1.ControlPlaneUpdateHistory{State: configv1.PartialUpdate, CompletionTime: now, Version: v.controlPlaneAbandonedPartial})
	}
	if v.controlPlaneCompleted != "" {
		hc.Status.ControlPlaneVersion.History = append(hc.Status.ControlPlaneVersion.History,
			hyperv1.ControlPlaneUpdateHistory{State: configv1.CompletedUpdate, CompletionTime: now, Version: v.controlPlaneCompleted})
	}

	imageVersions := map[string]string{}
	if v.guestRelease != "" {
		imageVersions[minVersionTestGuestReleaseImage] = v.guestRelease
	}
	if v.controlPlaneRelease != "" {
		imageVersions[minVersionTestControlPlaneReleaseImage] = v.controlPlaneRelease
	}

	cpNamespace := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	objs := []client.Object{hc, fakePullSecret(hc)}
	running := v.runningProvider
	if running == "" {
		running = v.capiProviderVersion
	}
	if running != "" {
		target := minVersionTestGuestReleaseImage
		if v.controlPlaneRelease != "" {
			target = minVersionTestControlPlaneReleaseImage
		}
		image := target
		if running != imageVersions[target] {
			image = "quay.io/openshift-release-dev/ocp-release:" + running + "-x86_64"
			imageVersions[image] = running
		}
		workload := minVersionProviderWorkload(cpNamespace, target, image)
		if !v.capiProviderRolloutComplete {
			d := workload[0].(*appsv1.Deployment)
			d.Status.AvailableReplicas, d.Status.ReadyReplicas = 0, 0
		}
		objs = append(objs, workload...)
	}
	if v.capiProviderVersion != "" {
		rolloutStatus := metav1.ConditionFalse
		if v.capiProviderRolloutComplete {
			rolloutStatus = metav1.ConditionTrue
		}
		objs = append(objs, &hyperv1.ControlPlaneComponent{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: cpNamespace,
				Name:      "capi-provider",
			},
			Status: hyperv1.ControlPlaneComponentStatus{
				Version: v.capiProviderVersion,
				Conditions: []metav1.Condition{
					{
						Type:   string(hyperv1.ControlPlaneComponentRolloutComplete),
						Status: rolloutStatus,
					},
				},
			},
		})
	}
	if v.syncedCPPullSecret != "" {
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: cpNamespace,
				Name:      pullsecret.SyncedControlPlaneReleaseSecretName,
				Labels: map[string]string{
					pullsecret.ManagedByLabel: "true",
				},
			},
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: []byte(v.syncedCPPullSecret),
			},
		})
	}
	if v.existingTemplateNIC != "" {
		objs = append(objs,
			&capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{Namespace: cpNamespace, Name: "test-np"},
				Spec: capiv1.MachineDeploymentSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "test-np-tmpl"},
						},
					},
				},
			},
			&capiaws.AWSMachineTemplate{
				ObjectMeta: metav1.ObjectMeta{Namespace: cpNamespace, Name: "test-np-tmpl"},
				Spec: capiaws.AWSMachineTemplateSpec{
					Template: capiaws.AWSMachineTemplateResource{
						Spec: capiaws.AWSMachineSpec{
							NetworkInterfaceType: v.existingTemplateNIC,
						},
					},
				},
			},
		)
	}

	fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()
	return &NodePoolReconciler{
		Client:    fakeClient,
		apiReader: fakeClient,
		ReleaseProvider: &recordingReleaseProvider{
			FakeReleaseProvider: &fakereleaseprovider.FakeReleaseProvider{ImageVersion: imageVersions},
			lookupErr:           v.lookupErr,
		},
	}, hc
}

func minVersionProviderWorkload(namespace, target, running string) []client.Object {
	labels := map[string]string{"app": "capi-provider-controller-manager"}
	meta := metav1.ObjectMeta{Namespace: namespace, Labels: labels}
	template := func(image string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{hyperv1.ReleaseImageAnnotation: image}}}
	}
	d := &appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](1), Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: template(target)},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}}
	d.Name, d.UID, d.Generation = "capi-provider", "deployment-uid", 1
	if target == running {
		d.Status.UpdatedReplicas = 1
	}
	rs := &appsv1.ReplicaSet{ObjectMeta: meta, Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To[int32](1), Template: template(running)}, Status: appsv1.ReplicaSetStatus{ObservedGeneration: 1, Replicas: 1}}
	rs.Name, rs.UID, rs.Generation = "capi-provider-rs", "rs-uid", 1
	rs.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))}
	pod := &corev1.Pod{ObjectMeta: meta, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "manager", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	pod.Name, pod.Annotations = "capi-provider-rs-pod", template(running).Annotations
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
	return []client.Object{d, rs, pod}
}

func TestProviderReleaseImages(t *testing.T) {
	const current = "quay.io/openshift-release-dev/ocp-release:4.20.1-x86_64"
	const old = "quay.io/openshift-release-dev/ocp-release:4.18.9-x86_64"
	key := client.ObjectKey{Namespace: "clusters-example", Name: "capi-provider"}
	tests := []struct {
		name                                               string
		change                                             func(*appsv1.Deployment, *appsv1.ReplicaSet, *corev1.Pod)
		dropDeployment, dropPod, staleGeneration, denyList bool
		wantOld, wantRunning, wantErr                      bool
	}{
		{name: "When the live Deployment targets an older release before its ReplicaSet exists, it should include its target", change: func(d *appsv1.Deployment, _ *appsv1.ReplicaSet, _ *corev1.Pod) {
			d.Spec.Template.Annotations[hyperv1.ReleaseImageAnnotation] = old
		}, wantOld: true, wantRunning: true},
		{name: "When an old ReplicaSet can still create a Pod, it should include its release before a Pod appears", change: func(_ *appsv1.Deployment, rs *appsv1.ReplicaSet, _ *corev1.Pod) {
			rs.Spec.Template.Annotations[hyperv1.ReleaseImageAnnotation] = old
			rs.Status.Replicas = 0
		}, dropPod: true, wantOld: true},
		{name: "When an old ReplicaSet scale-down is not observed, it should still include its release", change: func(_ *appsv1.Deployment, rs *appsv1.ReplicaSet, _ *corev1.Pod) {
			rs.Spec.Template.Annotations[hyperv1.ReleaseImageAnnotation] = old
			rs.Spec.Replicas = ptr.To[int32](0)
			rs.Status.Replicas = 0
			rs.Generation++
		}, dropPod: true, wantOld: true},
		{name: "When a retained ReplicaSet is scaled down without live Pods, it should ignore its old release", change: func(_ *appsv1.Deployment, rs *appsv1.ReplicaSet, _ *corev1.Pod) {
			rs.Spec.Template.Annotations[hyperv1.ReleaseImageAnnotation] = old
			rs.Spec.Replicas = ptr.To[int32](0)
			rs.Status.Replicas = 0
		}, dropPod: true},
		{name: "When a terminating old Pod outlives its scaled-down ReplicaSet, it should still bound the floor", change: func(_ *appsv1.Deployment, rs *appsv1.ReplicaSet, p *corev1.Pod) {
			rs.Spec.Replicas = ptr.To[int32](0)
			rs.Status.Replicas = 0
			rs.Spec.Template.Annotations[hyperv1.ReleaseImageAnnotation] = old
			p.Annotations[hyperv1.ReleaseImageAnnotation] = old
			p.DeletionTimestamp = ptr.To(metav1.Now())
			p.Finalizers = []string{"example.com/terminating"}
		}, wantOld: true},
		{name: "When the Pod is Running but its manager is not, it should not establish a running provider", change: func(_ *appsv1.Deployment, _ *appsv1.ReplicaSet, p *corev1.Pod) {
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		}},
		{name: "When the provider is scaled to zero, it should fail closed", change: func(d *appsv1.Deployment, _ *appsv1.ReplicaSet, _ *corev1.Pod) { d.Spec.Replicas = ptr.To[int32](0) }, wantErr: true},
		{name: "When a Pod is missing release provenance, it should fail closed", change: func(_ *appsv1.Deployment, _ *appsv1.ReplicaSet, p *corev1.Pod) { p.Annotations = nil }, wantErr: true},
		{name: "When an active ReplicaSet is missing release provenance, it should fail closed", change: func(_ *appsv1.Deployment, rs *appsv1.ReplicaSet, _ *corev1.Pod) { rs.Spec.Template.Annotations = nil }, wantErr: true},
		{name: "When the Deployment was deleted but matching Pods still exist, it should not report an empty install", dropDeployment: true, wantErr: true},
		{name: "When the live Deployment revision changes while listing its workload, it should retry the observation", staleGeneration: true, wantErr: true},
		{name: "When the API server cannot list provider Pods, it should fail closed", denyList: true, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			objs := minVersionProviderWorkload(key.Namespace, current, current)
			if tc.change != nil {
				tc.change(objs[0].(*appsv1.Deployment), objs[1].(*appsv1.ReplicaSet), objs[2].(*corev1.Pod))
			}
			if tc.dropPod {
				objs = objs[:2]
			}
			if tc.dropDeployment {
				objs = objs[1:]
			}
			r := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PodList); ok {
						if tc.denyList {
							return errors.New("forbidden")
						}
						if tc.staleGeneration {
							d := &appsv1.Deployment{}
							g.Expect(c.Get(ctx, key, d)).To(Succeed())
							d.Generation++
							d.Spec.Template.Annotations[hyperv1.ReleaseImageAnnotation] = old
							g.Expect(c.Update(ctx, d)).To(Succeed())
						}
					}
					return c.List(ctx, list, opts...)
				},
			}).Build()
			images, running, err := providerReleaseImages(t.Context(), r, key)
			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(images.Has(old)).To(Equal(tc.wantOld))
			g.Expect(running).To(Equal(tc.wantRunning))
		})
	}
}

func TestNodePoolReconciler_ControlPlaneVersionFloor(t *testing.T) {
	testCases := []struct {
		name                   string
		versions               minVersionTestVersions
		expectedVersion        string
		expectedConfirmed      bool
		expectedPullSecretSub  string
		expectedErrorSubstring string
	}{
		{
			name:            "When an interrupted unpin left a 4.18 provider running without control plane history, it should withhold despite the 4.19 CPC and target",
			versions:        minVersionTestVersions{runningProvider: "4.18.9", capiProviderVersion: "4.19.2", guestCompleted: "4.19.2", guestRelease: "4.19.2"},
			expectedVersion: "4.18.9", expectedConfirmed: true,
		},
		{
			name:            "When the 4.20 provider finished before the rest of the control plane, it should ignore the abandoned 4.18 attempt",
			versions:        minVersionTestVersions{runningProvider: "4.20.1", capiProviderVersion: "4.20.1", capiProviderRolloutComplete: true, controlPlaneAbandonedPartial: "4.18.9", controlPlaneCompleted: "4.19.2", controlPlanePartial: "4.20.1", controlPlaneRelease: "4.20.1"},
			expectedVersion: "4.20.1", expectedConfirmed: true,
		},
		{
			name: "When a split-release provider is running, it should confirm the provider version without status.controlPlaneVersion",
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.19.2",
				capiProviderRolloutComplete: true,
				guestCompleted:              "4.18.5",
				controlPlaneRelease:         "4.19.2",
				guestRelease:                "4.18.5",
			},
			expectedVersion:   "4.19.2",
			expectedConfirmed: true,
		},
		{
			name: "When the pin is cleared while 4.18 is still running, it should use the running provider rather than guest 4.19",
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.18.7",
				capiProviderRolloutComplete: false,
				guestCompleted:              "4.19.2",
				guestRelease:                "4.19.2",
			},
			expectedVersion:   "4.18.7",
			expectedConfirmed: true,
		},
		{
			name: "When capi-provider is mid-rollout on a 4.19+ cluster, it should use the previous version as the floor",
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.19.1",
				capiProviderRolloutComplete: false,
				guestCompleted:              "4.19.1",
				guestRelease:                "4.19.8",
			},
			expectedVersion:   "4.19.1",
			expectedConfirmed: true,
		},
		{
			name: "When control plane history has a Completed entry but there is no Deployment, it should not confirm a running provider",
			versions: minVersionTestVersions{
				guestCompleted:        "4.18.5",
				controlPlaneCompleted: "4.19.2",
				controlPlaneRelease:   "4.19.2",
				guestRelease:          "4.18.5",
			},
			expectedVersion:   "4.19.2",
			expectedConfirmed: false,
		},
		{
			name: "When newer control plane history entries are partial or abandoned, it should use the 4.18 provider still running",
			versions: minVersionTestVersions{
				runningProvider:              "4.18.9",
				controlPlanePartial:          "4.20.0",
				controlPlaneAbandonedPartial: "4.19.0",
				controlPlaneCompleted:        "4.18.9",
				controlPlaneRelease:          "4.20.0",
			},
			expectedVersion:   "4.18.9",
			expectedConfirmed: true,
		},
		{
			name: "When an installed cluster has neither capi-provider status nor Completed controlPlaneVersion, it should look up the control plane release image with the control plane pull secret and report it as not confirmed",
			versions: minVersionTestVersions{
				guestCompleted:      "4.19.0",
				controlPlaneRelease: "4.18.0",
				guestRelease:        "4.19.0",
				syncedCPPullSecret:  `{"auths":{"cp-registry.example.com":{"auth":"Y3A6dG9rZW4="}}}`,
			},
			expectedVersion:       "4.18.0",
			expectedConfirmed:     false,
			expectedPullSecretSub: "cp-registry.example.com",
		},
		{
			name: "When a cluster with a separate control plane release is still being created, it should report the control plane release image as confirmed",
			versions: minVersionTestVersions{
				controlPlaneRelease: "4.19.0",
				guestRelease:        "4.18.0",
			},
			expectedVersion:   "4.19.0",
			expectedConfirmed: true,
		},
		{
			name: "When a separate control plane release was retargeted during initial creation, it should report the desired image as not confirmed",
			versions: minVersionTestVersions{
				controlPlanePartial:          "4.19.0",
				controlPlaneAbandonedPartial: "4.18.0",
				controlPlaneRelease:          "4.19.0",
				guestRelease:                 "4.18.0",
			},
			expectedVersion:   "4.19.0",
			expectedConfirmed: false,
		},
		{
			name: "When an initial 4.18 control plane rollout is retargeted to 4.19 before history records a second entry, it should report the desired image as not confirmed",
			versions: minVersionTestVersions{
				controlPlanePartial: "4.18.0",
				controlPlaneRelease: "4.19.0",
				guestRelease:        "4.18.0",
			},
			expectedVersion:   "4.19.0",
			expectedConfirmed: false,
		},
		{
			name: "When an initial guest install was retargeted leaving two open Partial entries with nil CompletionTime, it should report the desired release image as not confirmed",
			versions: minVersionTestVersions{
				guestPartialCount: 2,
				guestRelease:      "4.19.0",
			},
			expectedVersion:   "4.19.0",
			expectedConfirmed: false,
		},
		{
			name: "When an initial guest install was abandoned with CompletionTime set, it should report the desired release image as not confirmed",
			versions: minVersionTestVersions{
				guestAbandonedPartial: "4.18.0",
				guestRelease:          "4.19.0",
			},
			expectedVersion:   "4.19.0",
			expectedConfirmed: false,
		},
		{
			name: "When nothing has rolled out yet on a fresh cluster, it should look up the release image as confirmed",
			versions: minVersionTestVersions{
				guestRelease: "4.19.0",
			},
			expectedVersion:   "4.19.0",
			expectedConfirmed: true,
		},
		{
			name: "When the running release image yields an invalid version, it should return an error",
			versions: minVersionTestVersions{
				guestRelease:                "4.19.0",
				capiProviderVersion:         "not-a-semver",
				capiProviderRolloutComplete: true,
			},
			expectedErrorSubstring: `failed to parse control plane version "not-a-semver"`,
		},
		{
			name: "When history is malformed and no provider exists, it should withhold instead of treating the cluster as new",
			versions: minVersionTestVersions{
				guestRelease:          "4.19.0",
				controlPlaneCompleted: "not-a-semver",
			},
			expectedVersion: "4.19.0",
		},
		{
			name: "When the desired release version is malformed despite a known provider version, it should report the lookup failure",
			versions: minVersionTestVersions{
				capiProviderVersion: "4.19.1",
				controlPlaneRelease: "not-a-version",
			},
			expectedErrorSubstring: `failed to parse control plane version "not-a-version"`,
		},
		{
			name: "When ReleaseProvider.Lookup fails, it should propagate the error",
			versions: minVersionTestVersions{
				capiProviderVersion: "4.19.0",
				controlPlaneRelease: "4.19.0",
				lookupErr:           errors.New("registry auth failed"),
			},
			expectedErrorSubstring: "registry auth failed",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			r, hc := newMinVersionTestReconciler(tc.versions)
			guestPullSecret := []byte(`{"auths":{"guest-registry.example.com":{"auth":"Z3Vlc3Q6dG9rZW4="}}}`)
			floor, err := r.controlPlaneVersionFloor(t.Context(), hc, guestPullSecret)
			if tc.expectedErrorSubstring != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectedErrorSubstring))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(floor.version.String()).To(Equal(tc.expectedVersion))
			g.Expect(floor.confirmed).To(Equal(tc.expectedConfirmed))
			if tc.expectedPullSecretSub != "" {
				recorder := r.ReleaseProvider.(*recordingReleaseProvider)
				g.Expect(string(recorder.lastPullSecret)).To(ContainSubstring(tc.expectedPullSecretSub))
			}
		})
	}

	t.Run("When a completed control plane entry has no version, it should not treat the cluster as a fresh install", func(t *testing.T) {
		g := NewWithT(t)
		r, hc := newMinVersionTestReconciler(minVersionTestVersions{guestRelease: "4.19.1"})
		hc.Status.ControlPlaneVersion.History = []hyperv1.ControlPlaneUpdateHistory{{State: configv1.CompletedUpdate}}
		floor, err := r.controlPlaneVersionFloor(t.Context(), hc, nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(floor.confirmed).To(BeFalse())
	})
}

func TestNodePoolReconciler_ValidateMinHostedClusterVersion(t *testing.T) {
	testCases := []struct {
		name          string
		versions      minVersionTestVersions
		reqs          []minVersionRequirement
		expectedError string
	}{
		{
			name: "When no requirements are passed, it should succeed without looking up the version",
			versions: minVersionTestVersions{
				capiProviderVersion:         "not-a-version",
				capiProviderRolloutComplete: true,
			},
			reqs: nil,
		},
		{
			name: "When capi-provider version meets all requirements, it should succeed",
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.19.0-rc.1",
				guestRelease:                "4.19.0-rc.1",
				capiProviderRolloutComplete: true,
			},
			reqs: []minVersionRequirement{
				{field: "networkInterfaceType", min: semver.MustParse("4.19.0"), requireConfirmedVersion: true},
			},
		},
		{
			name: "When multiple requirements are unmet, it should report all of them in one message",
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.18.0",
				guestRelease:                "4.18.0",
				capiProviderRolloutComplete: true,
			},
			reqs: []minVersionRequirement{
				{field: "fieldA", min: semver.MustParse("4.19.0")},
				{field: "networkInterfaceType", min: semver.MustParse("4.19.0"), requireConfirmedVersion: true},
			},
			expectedError: "Control plane release 4.18.0 does not meet NodePool field requirements: fieldA requires 4.19+, networkInterfaceType requires 4.19+",
		},
		{
			name: "When only one of two requirements is unmet, it should report only the unmet one",
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.19.0",
				guestRelease:                "4.19.0",
				capiProviderRolloutComplete: true,
			},
			reqs: []minVersionRequirement{
				{field: "networkInterfaceType", min: semver.MustParse("4.19.0"), requireConfirmedVersion: true},
				{field: "futureField", min: semver.MustParse("4.20.0")},
			},
			expectedError: "Control plane release 4.19.0 does not meet NodePool field requirements: futureField requires 4.20+",
		},
		{
			name: "When an installed cluster provider rollout to 4.19 is unconfirmed, it should report the unconfirmed requirement",
			versions: minVersionTestVersions{
				guestCompleted: "4.19.0",
				guestRelease:   "4.19.0",
			},
			reqs: []minVersionRequirement{
				{field: "networkInterfaceType", min: semver.MustParse("4.19.0"), requireConfirmedVersion: true},
			},
			expectedError: "Cannot confirm a rolled-out control plane provider for desired release 4.19.0; networkInterfaceType not changed in the machine template",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			r, hc := newMinVersionTestReconciler(tc.versions)
			err := r.validateMinHostedClusterVersion(t.Context(), hc, tc.reqs)
			if tc.expectedError == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(tc.expectedError))
		})
	}
}

func testAWSNetworkInterfaceTypeDuringRestart(t *testing.T) {
	featuregate.ConfigureFeatureSet(string(configv1.TechPreviewNoUpgrade))
	t.Cleanup(func() { featuregate.ConfigureFeatureSet(string(configv1.Default)) })
	const supported, newer, older = "4.19.2", "4.20.1", "4.18.9"
	for _, tc := range []struct {
		name, lastRolledOut, verified, target, replicaSet                         string
		podAbsent, partial, abandoned, deleting, legacyWriter, denyRead, withhold bool
		wantError                                                                 string
	}{
		{name: "When the supported manager restarts, it should keep EFA eligible", lastRolledOut: supported, verified: supported, target: supported, replicaSet: supported},
		{name: "When the supported Pod is being replaced during a compatible upgrade, it should keep EFA eligible", lastRolledOut: supported, verified: supported, target: newer, replicaSet: supported, podAbsent: true},
		{name: "When only a partial first install exists despite a verified provider, it should not apply the installed restart exception", lastRolledOut: supported, verified: supported, target: supported, replicaSet: supported, podAbsent: true, partial: true, withhold: true},
		{name: "When stage backfill counted an abandoned initial rollout as complete, it should still require a completed guest install", lastRolledOut: supported, verified: supported, target: supported, replicaSet: supported, podAbsent: true, abandoned: true, withhold: true},
		{name: "When a legacy CPC reports completion without verification, it should withhold until a provider runs", lastRolledOut: supported, target: supported, replicaSet: supported, podAbsent: true, withhold: true},
		{name: "When a legacy writer has republished a previously verified version, it should not reuse its old witness", lastRolledOut: supported, verified: supported, target: supported, replicaSet: supported, legacyWriter: true, podAbsent: true, withhold: true},
		{name: "When verification belongs to a different version, it should not confirm the published version", lastRolledOut: newer, verified: supported, target: newer, replicaSet: newer, podAbsent: true, withhold: true},
		{name: "When the first compatible manager has not run, it should withhold EFA", lastRolledOut: older, verified: older, target: supported, replicaSet: supported, podAbsent: true, withhold: true},
		{name: "When the last rollout is unknown, it should not infer support from the Deployment alone", target: supported, replicaSet: supported, podAbsent: true, withhold: true},
		{name: "When a rollback targets an older release, it should withhold EFA during rescheduling", lastRolledOut: supported, verified: supported, target: older, replicaSet: supported, podAbsent: true, withhold: true},
		{name: "When an older ReplicaSet can still start a provider, it should withhold EFA despite a compatible target and prior rollout", lastRolledOut: supported, verified: supported, target: newer, replicaSet: older, podAbsent: true, withhold: true},
		{name: "When the recorded version is malformed, it should report the error and withhold EFA", lastRolledOut: "not-a-version", verified: "not-a-version", target: supported, replicaSet: supported, podAbsent: true, withhold: true, wantError: "not-a-version"},
		{name: "When the verified CPC is deleting, it should withhold EFA", lastRolledOut: supported, verified: supported, target: supported, replicaSet: supported, podAbsent: true, deleting: true, withhold: true},
		{name: "When the live CPC read fails, it should report the error and withhold EFA", lastRolledOut: supported, verified: supported, target: supported, replicaSet: supported, podAbsent: true, denyRead: true, withhold: true, wantError: "CPC read denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			versions := minVersionTestVersions{capiProviderVersion: tc.lastRolledOut, runningProvider: tc.replicaSet, guestRelease: tc.target, controlPlanePartial: tc.target}
			if tc.abandoned {
				versions.guestAbandonedPartial = older
			} else if !tc.partial {
				versions.guestCompleted = supported
			}
			r, hc := newMinVersionTestReconciler(versions)
			if !tc.partial {
				g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(hc), hc)).To(Succeed())
				hc.Status.Installation.Stage = hyperv1.InstallationStageInstallationComplete
				g.Expect(r.Client.Update(t.Context(), hc)).To(Succeed())
			}
			cpcKey := client.ObjectKey{Namespace: manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name), Name: "capi-provider"}
			if tc.lastRolledOut != "" {
				var cpc hyperv1.ControlPlaneComponent
				g.Expect(r.Client.Get(t.Context(), cpcKey, &cpc)).To(Succeed())
				cpc.Generation = 1
				if tc.verified != "" {
					cpc.Annotations = map[string]string{controlplanecomponent.LastVerifiedProviderVersionAnnotation: tc.verified}
				}
				if tc.verified == "" || tc.legacyWriter {
					cpc.Status.Conditions[0].Status = metav1.ConditionTrue // legacy writer, possibly zero replicas
				} else {
					cpc.Status.Conditions[0].ObservedGeneration = cpc.Generation
				}
				if tc.deleting {
					cpc.Finalizers = []string{"example.com/test"}
				}
				g.Expect(r.Client.Update(t.Context(), &cpc)).To(Succeed())
				if tc.deleting {
					g.Expect(r.Client.Delete(t.Context(), &cpc)).To(Succeed())
				}
			}
			if tc.denyRead {
				r.apiReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*hyperv1.ControlPlaneComponent); ok {
							return errors.New("CPC read denied")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}
			pod := &corev1.Pod{}
			key := client.ObjectKey{Namespace: manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name), Name: "capi-provider-rs-pod"}
			g.Expect(r.Client.Get(t.Context(), key, pod)).To(Succeed())
			if tc.podAbsent {
				g.Expect(r.Client.Delete(t.Context(), pod)).To(Succeed())
			} else {
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
				g.Expect(r.Client.Status().Update(t.Context(), pod)).To(Succeed())
			}
			np := &hyperv1.NodePool{Spec: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA}}}}
			check := r.resolveAWSNetworkInterfaceTypeCheck(t.Context(), np, hc)
			if tc.wantError != "" {
				g.Expect(check.lookupErr).To(MatchError(ContainSubstring(tc.wantError)))
			} else {
				g.Expect(check.lookupErr).NotTo(HaveOccurred())
			}
			_, err := r.validPlatformConfigCondition(t.Context(), np, hc, &check)
			g.Expect(err).NotTo(HaveOccurred())
			status := FindStatusCondition(np.Status.Conditions, hyperv1.NodePoolValidPlatformConfigConditionType)
			g.Expect(status).NotTo(BeNil())
			g.Expect(status.Status == corev1.ConditionTrue).To(Equal(!tc.withhold), status.Message)
			g.Expect(check.withhold || check.lookupErr != nil).To(Equal(tc.withhold))
		})
	}
}

func newAWSWriteTestWorkload(t *testing.T, strategy hyperv1.UpgradeType, versions minVersionTestVersions) (*NodePoolReconciler, *CAPI, client.Object, *capiv1.ContractVersionedObjectReference) {
	t.Helper()
	g, ctx := NewWithT(t), t.Context()
	r, hc := newMinVersionTestReconciler(versions)
	server := r.Client.(client.WithWatch)
	c := newSelectorTestCAPI(strategy)
	c.Client, c.hostedCluster = server, hc
	c.controlplaneNamespace = manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	hc.Spec.Platform.AWS = &hyperv1.AWSPlatformSpec{}
	np := c.nodePool
	np.Spec.Platform = hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{AMI: "ami-test", SecurityGroups: []hyperv1.AWSResourceReference{{ID: ptr.To("sg-test")}}}}
	spec, err := awsMachineTemplateSpec(c.capiClusterName, hc, np, false, c.releaseImage, "")
	g.Expect(err).NotTo(HaveOccurred())
	for _, name := range []string{"current-default", "current-efa"} {
		tmpl := &capiaws.AWSMachineTemplate{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.controlplaneNamespace}, Spec: *spec.DeepCopy()}
		tmpl.Annotations = map[string]string{nodePoolAnnotation: client.ObjectKeyFromObject(np).String()}
		if name == "current-efa" {
			tmpl.Spec.Template.Spec.NetworkInterfaceType = capiaws.NetworkInterfaceTypeEFAWithENAInterface
		}
		g.Expect(server.Create(ctx, tmpl)).To(Succeed())
	}
	var parent client.Object
	var ref *capiv1.ContractVersionedObjectReference
	if strategy == hyperv1.UpgradeTypeReplace {
		md := c.machineDeployment()
		parent, ref = md, &md.Spec.Template.Spec.InfrastructureRef
	} else {
		ms := c.machineSet()
		parent, ref = ms, &ms.Spec.Template.Spec.InfrastructureRef
	}
	ref.APIGroup, ref.Kind, ref.Name = capiaws.GroupVersion.Group, "AWSMachineTemplate", "current-default"
	parent.SetUID("original")
	// The MachineSet list used by template cleanup can still reference only the
	// old template after the API accepts an EFA parent (or while a patch races).
	old := c.machineSet()
	old.Name += "-old"
	old.Annotations = map[string]string{nodePoolAnnotation: client.ObjectKeyFromObject(np).String()}
	old.Spec.Template.Spec.InfrastructureRef = *ref
	g.Expect(server.Create(ctx, old)).To(Succeed())
	return r, c, parent, ref
}

// Exercise the actual MD/MS reference write, not just the floor check or the rendered spec.
func testAWSNetworkInterfaceTemplateWrite(t *testing.T) {
	featuregate.ConfigureFeatureSet(string(configv1.TechPreviewNoUpgrade))
	t.Cleanup(func() { featuregate.ConfigureFeatureSet(string(configv1.Default)) })
	for _, strategy := range []hyperv1.UpgradeType{hyperv1.UpgradeTypeReplace, hyperv1.UpgradeTypeInPlace} {
		for _, tc := range []struct {
			change, wantRef string
			wantRetry       bool
		}{
			{"cold cache", "current-efa", false},
			{"late unpin", "current-default", true},
			{"late unpin after registry failure", "current-default", true},
			{"missing template is restored", "missing", true},
			{"missing template stays absent", "", false},
			{"unrelated parent update", "", false},
			{"parent created", "current-efa", true},
			{"parent replaced", "current-default", true},
			{"reference races patch", "current-efa", true},
		} {
			t.Run(fmt.Sprintf("When %s sees %s, it should reconcile only from current evidence", strategy, tc.change), func(t *testing.T) {
				g, ctx := NewWithT(t), t.Context()
				unpin := strings.HasPrefix(tc.change, "late unpin")
				v := minVersionTestVersions{guestRelease: "4.18.9", guestCompleted: "4.18.9"}
				if unpin {
					v.controlPlaneRelease, v.capiProviderVersion = "4.19.2", "4.19.2"
				}
				if tc.change == "late unpin after registry failure" {
					v.lookupErr = errors.New("registry unavailable")
				}
				r, c, parent, ref := newAWSWriteTestWorkload(t, strategy, v)
				server, np, hc := r.Client.(client.WithWatch), c.nodePool, c.hostedCluster
				if tc.change == "cold cache" {
					ref.Name = "current-efa"
					cold, _ := newMinVersionTestReconciler(v)
					r.Client = cold.Client // Informer has not seen the parent yet, including during rendering.
					c.Client = interceptor.NewClient(server, interceptor.Funcs{
						Get: func(ctx context.Context, underlying client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							switch obj.(type) {
							case *capiv1.MachineDeployment, *capiv1.MachineSet:
								return cold.Client.Get(ctx, key, obj, opts...)
							default:
								return underlying.Get(ctx, key, obj, opts...)
							}
						},
					})
				}
				if strings.HasPrefix(tc.change, "missing template") {
					ref.Name = "missing"
				}
				if tc.change != "parent created" {
					g.Expect(server.Create(ctx, parent)).To(Succeed())
				}
				if unpin {
					np.Spec.Platform.AWS.NetworkInterfaceType = hyperv1.AWSNetworkInterfaceTypeEFA
				}
				if tc.change != "cold cache" && tc.change != "late unpin" {
					np.Spec.Platform.AWS.InstanceType = "m6i.large" // Unrelated edit generates a different no-NIC template.
				}
				check := r.resolveAWSNetworkInterfaceTypeCheck(ctx, np, hc)
				g.Expect(check.lookupErr != nil).To(Equal(v.lookupErr != nil))
				c.awsNICCheck = check
				switch tc.change {
				case "late unpin", "late unpin after registry failure":
					g.Expect(check.withhold).To(Equal(v.lookupErr != nil))
					c.Client = interceptor.NewClient(server, interceptor.Funcs{
						Create: func(ctx context.Context, underlying client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
							if err := underlying.Create(ctx, obj, opts...); err != nil {
								return err
							}
							if _, ok := obj.(*capiaws.AWSMachineTemplate); ok {
								// The candidate was already rendered and persisted; only its parent reference matters.
								updated := &hyperv1.HostedCluster{}
								g.Expect(underlying.Get(ctx, client.ObjectKeyFromObject(hc), updated)).To(Succeed())
								updated.Spec.ControlPlaneRelease = nil
								g.Expect(underlying.Update(ctx, updated)).To(Succeed())
							}
							return nil
						},
					})
				case "missing template is restored":
					restored := &capiaws.AWSMachineTemplate{}
					g.Expect(server.Get(ctx, client.ObjectKey{Namespace: c.controlplaneNamespace, Name: "current-efa"}, restored)).To(Succeed())
					restored.Name, restored.ResourceVersion = "missing", ""
					g.Expect(server.Create(ctx, restored)).To(Succeed())
				case "unrelated parent update":
					parent.SetAnnotations(map[string]string{"example.com/keep": "true"})
					g.Expect(server.Update(ctx, parent)).To(Succeed())
				case "parent created":
					ref.Name = "current-efa"
					g.Expect(server.Create(ctx, parent)).To(Succeed())
				case "parent replaced":
					g.Expect(server.Delete(ctx, parent)).To(Succeed())
					parent.SetResourceVersion("")
					parent.SetUID("replacement")
					g.Expect(server.Create(ctx, parent)).To(Succeed())
				case "reference races patch":
					c.Client = interceptor.NewClient(server, interceptor.Funcs{
						Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
							switch obj.(type) {
							case *capiv1.MachineDeployment, *capiv1.MachineSet:
								ref.Name = "current-efa"
								g.Expect(underlying.Update(ctx, parent)).To(Succeed())
							}
							return underlying.Patch(ctx, obj, p, opts...)
						},
					})
				}
				err := c.Reconcile(ctx)
				g.Expect(server.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
				if tc.wantRef != "" {
					g.Expect(ref.Name).To(Equal(tc.wantRef), "reconcile returned %v", err)
					if tc.wantRef == "current-efa" || tc.wantRef == "missing" {
						preserved := &capiaws.AWSMachineTemplate{}
						g.Expect(server.Get(ctx, client.ObjectKey{Namespace: c.controlplaneNamespace, Name: ref.Name}, preserved)).To(Succeed())
						g.Expect(preserved.Spec.Template.Spec.NetworkInterfaceType).To(Equal(capiaws.NetworkInterfaceTypeEFAWithENAInterface))
					}
				} else {
					actual := &capiaws.AWSMachineTemplate{}
					g.Expect(server.Get(ctx, client.ObjectKey{Namespace: c.controlplaneNamespace, Name: ref.Name}, actual)).To(Succeed())
					g.Expect(actual.Spec.Template.Spec.InstanceType).To(Equal("m6i.large"))
					g.Expect(actual.Spec.Template.Spec.NetworkInterfaceType).To(BeEmpty())
				}
				if tc.change == "unrelated parent update" {
					g.Expect(parent.GetAnnotations()).To(HaveKeyWithValue("example.com/keep", "true"))
				}
				g.Expect(err != nil).To(Equal(tc.wantRetry), "reconcile returned %v", err)
				if tc.change != "cold cache" && !unpin {
					g.Expect(r.ReleaseProvider.(*recordingReleaseProvider).lastImage).To(BeEmpty(), "omitted NIC on an authoritative no-NIC template must not need a registry")
				}
			})
		}
	}
}

func TestNodePoolReconciler_ResolveAWSNetworkInterfaceTypeCheck(t *testing.T) {
	t.Run("When reconciling templates, it should guard the parent write", testAWSNetworkInterfaceTemplateWrite)
	capacityReservationID := "cr-fakeID"
	t.Run("When the provider manager is between starts, it should distinguish release support from process availability", testAWSNetworkInterfaceTypeDuringRestart)

	t.Run("When the informer still shows a completed compatible provider, it should use the live target and in-play releases", func(t *testing.T) {
		g := NewWithT(t)
		featuregate.ConfigureFeatureSet(string(configv1.TechPreviewNoUpgrade))
		t.Cleanup(func() { featuregate.ConfigureFeatureSet(string(configv1.Default)) })
		installed := minVersionTestVersions{capiProviderVersion: "4.19.2", capiProviderRolloutComplete: true, controlPlaneRelease: "4.19.2", guestRelease: "4.18.9"}
		cached, cachedHC := newMinVersionTestReconciler(installed)
		np := &hyperv1.NodePool{Spec: hyperv1.NodePoolSpec{Platform: hyperv1.NodePoolPlatform{AWS: &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA}}}}
		// The unpin is already accepted, but no provider Deployment update has occurred.
		live, liveHC := newMinVersionTestReconciler(installed)
		g.Expect(live.Client.Get(t.Context(), client.ObjectKeyFromObject(liveHC), liveHC)).To(Succeed())
		liveHC.Spec.ControlPlaneRelease = nil
		g.Expect(live.Client.Update(t.Context(), liveHC)).To(Succeed())
		live.Client = cached.Client
		check := live.resolveAWSNetworkInterfaceTypeCheck(t.Context(), np, cachedHC)
		g.Expect(check.lookupErr).NotTo(HaveOccurred())
		g.Expect(check.withhold).To(BeTrue())
		g.Expect(check.waitingForProvider).To(BeFalse(), "a below-floor target needs a spec change, not a timed retry")

		// The pin has now been restored, but an old provider survived the interrupted rollout.
		live, _ = newMinVersionTestReconciler(minVersionTestVersions{runningProvider: "4.18.9", capiProviderVersion: "4.19.2", capiProviderRolloutComplete: true, controlPlaneRelease: "4.19.2", guestRelease: "4.18.9"})
		server := live.Client
		live.Client = cached.Client
		ns := manifests.HostedControlPlaneNamespace(cachedHC.Namespace, cachedHC.Name)
		newWorkload := minVersionProviderWorkload(ns, minVersionTestControlPlaneReleaseImage, minVersionTestControlPlaneReleaseImage)
		newRS, newPod := newWorkload[1].(*appsv1.ReplicaSet), newWorkload[2].(*corev1.Pod)
		newRS.Name, newRS.UID = "capi-provider-new", "new-rs-uid"
		newPod.Name = "capi-provider-new-pod"
		newPod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(newRS, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
		g.Expect(server.Create(t.Context(), newRS)).To(Succeed())
		g.Expect(server.Create(t.Context(), newPod)).To(Succeed())
		check = live.resolveAWSNetworkInterfaceTypeCheck(t.Context(), np, cachedHC)
		g.Expect(check.lookupErr).NotTo(HaveOccurred())
		g.Expect(check.withhold).To(BeTrue())
		g.Expect(check.waitingForProvider).To(BeTrue(), "retiring the last old Pod must unblock even without a new CPC completion event")

		// Only the in-play old revision retires; no HC history or CPC update is needed.
		oldRS := &appsv1.ReplicaSet{}
		g.Expect(server.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "capi-provider-rs"}, oldRS)).To(Succeed())
		oldRS.Spec.Replicas = ptr.To[int32](0)
		g.Expect(server.Update(t.Context(), oldRS)).To(Succeed())
		oldRS.Status.Replicas = 0
		oldRS.Status.ObservedGeneration = oldRS.Generation
		g.Expect(server.Status().Update(t.Context(), oldRS)).To(Succeed())
		g.Expect(server.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "capi-provider-rs-pod"}})).To(Succeed())
		check = live.resolveAWSNetworkInterfaceTypeCheck(t.Context(), np, cachedHC)
		g.Expect(check.lookupErr).NotTo(HaveOccurred())
		g.Expect(check.validationErr).NotTo(HaveOccurred())
		g.Expect(check.withhold).To(BeFalse())
		g.Expect(check.waitingForProvider).To(BeFalse())
	})

	testCases := []struct {
		name             string
		featureSet       configv1.FeatureSet
		versions         minVersionTestVersions
		annotations      map[string]string
		awsPlatform      *hyperv1.AWSNodePoolPlatform
		expectedWithhold bool
	}{
		{
			name:       "When networkInterfaceType is set below 4.19, it should withhold the field",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.18.0",
				guestRelease:                "4.18.0",
				capiProviderRolloutComplete: true,
			},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: true,
		},
		{
			name:       "When networkInterfaceType is set on 4.19 with RolloutComplete=True, it should not withhold the field",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.19.0",
				guestRelease:                "4.19.0",
				capiProviderRolloutComplete: true,
			},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: false,
		},
		{
			name:       "When provider readiness drops on 4.19 without a release change, it should allow clearing the interface type",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion: "4.19.2",
				guestRelease:        "4.19.2",
				existingTemplateNIC: capiaws.NetworkInterfaceTypeEFAWithENAInterface,
			},
			awsPlatform: &hyperv1.AWSNodePoolPlatform{},
		},
		{
			name:       "When AWSEFA is disabled, it should skip the provider lookup even with an interface type set",
			featureSet: configv1.Default,
			versions: minVersionTestVersions{
				lookupErr: errors.New("unexpected release lookup"),
			},
			awsPlatform: &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
		},
		{
			name:       "When CAPA is rolling from 4.19 to 4.20 with a 4.18 guest, it should allow editing the interface type",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion: "4.19.2",
				controlPlaneRelease: "4.20.1",
				guestRelease:        "4.18.5",
				existingTemplateNIC: capiaws.NetworkInterfaceTypeENI,
			},
			awsPlatform: &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
		},
		{
			name:       "When clearing the 4.19 control plane pin targets 4.18 but CAPA still reports complete, it should withhold the field",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.19.3",
				capiProviderRolloutComplete: true,
				guestCompleted:              "4.18.5",
				guestRelease:                "4.18.5",
			},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: true,
		},
		{
			name:       "When a 4.18 rollout was interrupted and retargeted to 4.20, it should withhold edits despite the last completed 4.19 provider",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				runningProvider:              "4.18.9",
				capiProviderVersion:          "4.19.2",
				controlPlaneCompleted:        "4.19.2",
				controlPlaneAbandonedPartial: "4.18.9",
				controlPlanePartial:          "4.20.1",
				controlPlaneRelease:          "4.20.1",
			},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: true,
		},
		{
			name:       "When networkInterfaceType is set below 4.19 with a CAPA image override, it should still withhold the field",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.18.0",
				guestRelease:                "4.18.0",
				capiProviderRolloutComplete: true,
			},
			annotations:      map[string]string{hyperv1.ClusterAPIProviderAWSImage: "quay.io/example/capa:custom"},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: true,
		},
		{
			name:       "When clearing spec.controlPlaneRelease while capi-provider is still rolling from 4.18 to 4.19, it should withhold the field even though guest is 4.19",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.18.5",
				capiProviderRolloutComplete: false,
				guestCompleted:              "4.19.2",
				guestRelease:                "4.19.2",
			},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: true,
		},
		{
			name:       "When an installed split-release 4.19 cluster has capi-provider RolloutComplete=True without status.controlPlaneVersion, it should not withhold the field",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.19.3",
				capiProviderRolloutComplete: true,
				guestCompleted:              "4.18.5",
				controlPlaneRelease:         "4.19.3",
				guestRelease:                "4.18.5",
			},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: false,
		},
		{
			name:       "When clearing networkInterfaceType back to omitted while the existing template has EFA and the target is below the floor, it should withhold the removal",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				capiProviderVersion:         "4.19.0",
				capiProviderRolloutComplete: false,
				guestRelease:                "4.18.9",
				existingTemplateNIC:         capiaws.NetworkInterfaceTypeEFAWithENAInterface,
			},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{},
			expectedWithhold: true,
		},
		{
			name:       "When a cluster is created with a separate 4.19 control plane release before first rollout completes, it should not withhold the field",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions: minVersionTestVersions{
				controlPlaneRelease: "4.19.0",
				guestRelease:        "4.18.0",
			},
			awsPlatform:      &hyperv1.AWSNodePoolPlatform{NetworkInterfaceType: hyperv1.AWSNetworkInterfaceTypeEFA},
			expectedWithhold: false,
		},
		{
			name:       "When only capacityReservation is below its minimum version, it should not withhold networkInterfaceType",
			featureSet: configv1.TechPreviewNoUpgrade,
			versions:   minVersionTestVersions{capiProviderVersion: "4.18.0", capiProviderRolloutComplete: true},
			awsPlatform: &hyperv1.AWSNodePoolPlatform{
				Placement: &hyperv1.PlacementOptions{CapacityReservation: &hyperv1.CapacityReservationOptions{ID: &capacityReservationID}},
			},
			expectedWithhold: false,
		},
		{
			name:             "When networkInterfaceType is omitted and the existing template does not set it, it should not look up the version or withhold anything",
			featureSet:       configv1.TechPreviewNoUpgrade,
			versions:         minVersionTestVersions{capiProviderVersion: "not-a-version", capiProviderRolloutComplete: true},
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
			r, hc := newMinVersionTestReconciler(tc.versions)
			hc.Annotations = tc.annotations
			// No uncached read is allowed when EFA is gated off.
			if tc.featureSet == configv1.Default {
				r.apiReader = nil
			}
			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "test-np"},
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace},
					Platform:   hyperv1.NodePoolPlatform{AWS: tc.awsPlatform},
				},
			}

			check := r.resolveAWSNetworkInterfaceTypeCheck(t.Context(), nodePool, hc)
			g.Expect(check.lookupErr).NotTo(HaveOccurred())
			g.Expect(check.withhold).To(Equal(tc.expectedWithhold))
			if tc.expectedWithhold {
				g.Expect(check.validationErr).To(HaveOccurred())
			} else {
				g.Expect(check.validationErr).NotTo(HaveOccurred())
			}
		})
	}
}

func TestCapiProviderRolloutChangedPredicate(t *testing.T) {
	t.Setenv(reconcilerpolicy.EnableHostedClustersAnnotationScopingEnv, "false")
	pred := capiProviderRolloutChangedPredicate(nil)
	cpc := func(name, version string, complete bool) *hyperv1.ControlPlaneComponent {
		status := metav1.ConditionFalse
		if complete {
			status = metav1.ConditionTrue
		}
		return &hyperv1.ControlPlaneComponent{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: hyperv1.ControlPlaneComponentStatus{
				Version: version,
				Conditions: []metav1.Condition{
					{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: status},
				},
			},
		}
	}

	g := NewWithT(t)
	g.Expect(pred.Create(event.CreateEvent{Object: cpc("capi-provider", "4.19.0", true)})).To(BeTrue())
	g.Expect(pred.Create(event.CreateEvent{Object: cpc("kube-apiserver", "4.19.0", true)})).To(BeFalse())
	g.Expect(pred.Update(event.UpdateEvent{
		ObjectOld: cpc("capi-provider", "4.18.0", false),
		ObjectNew: cpc("capi-provider", "4.19.0", true),
	})).To(BeTrue())
	g.Expect(pred.Update(event.UpdateEvent{
		ObjectOld: cpc("capi-provider", "4.19.0", false),
		ObjectNew: cpc("capi-provider", "4.19.0", true),
	})).To(BeTrue())
	g.Expect(pred.Update(event.UpdateEvent{
		ObjectOld: cpc("capi-provider", "4.19.0", true),
		ObjectNew: cpc("capi-provider", "4.19.0", true),
	})).To(BeFalse())
	g.Expect(pred.Update(event.UpdateEvent{
		ObjectOld: cpc("kube-apiserver", "4.18.0", false),
		ObjectNew: cpc("kube-apiserver", "4.19.0", true),
	})).To(BeFalse())

	t.Run("When the same provider version is newly verified, it should reconsider previously withheld edits", func(t *testing.T) {
		g := NewWithT(t)
		old := cpc("capi-provider", "4.19.2", true)
		old.Generation = 1
		verified := old.DeepCopy()
		verified.Annotations = map[string]string{controlplanecomponent.LastVerifiedProviderVersionAnnotation: verified.Status.Version}
		verified.Status.Conditions[0].ObservedGeneration = verified.Generation
		g.Expect(pred.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: verified})).To(BeTrue())
		g.Expect(pred.Update(event.UpdateEvent{ObjectOld: verified, ObjectNew: old})).To(BeTrue())
	})

	t.Run("When annotation scoping is enabled, it should only enqueue provider rollouts for the owning operator", func(t *testing.T) {
		g := NewWithT(t)
		hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "guest", Annotations: map[string]string{reconcilerpolicy.HostedClustersScopeAnnotation: "blue"}}}
		hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-guest", Name: "guest", Annotations: map[string]string{k8sutil.HostedClusterAnnotation: "clusters/guest"}}}
		reader := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hc, hcp).Build()
		oldCPC, newCPC := cpc("capi-provider", "4.18.0", false), cpc("capi-provider", "4.19.0", true)
		oldCPC.Namespace, newCPC.Namespace = hcp.Namespace, hcp.Namespace
		rollout := event.UpdateEvent{ObjectOld: oldCPC, ObjectNew: newCPC}
		t.Setenv(reconcilerpolicy.EnableHostedClustersAnnotationScopingEnv, "true")
		t.Setenv(reconcilerpolicy.HostedClustersScopeAnnotationEnv, "blue")
		g.Expect(capiProviderRolloutChangedPredicate(reader).Update(rollout)).To(BeTrue())
		t.Setenv(reconcilerpolicy.HostedClustersScopeAnnotationEnv, "green")
		g.Expect(capiProviderRolloutChangedPredicate(reader).Update(rollout)).To(BeFalse())
	})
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
