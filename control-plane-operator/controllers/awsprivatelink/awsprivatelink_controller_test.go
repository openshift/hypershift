package awsprivatelink

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/support/awsapi"
	supportawsutil "github.com/openshift/hypershift/support/awsutil"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/upsert"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2v2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	route53sdk "github.com/aws/aws-sdk-go-v2/service/route53"
	route53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/smithy-go"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	gomegatypes "github.com/onsi/gomega/types"
	"go.uber.org/mock/gomock"
)

// testAPIError implements smithy.APIError for testing.
type testAPIError struct {
	code string
}

func (e *testAPIError) Error() string                 { return e.code }
func (e *testAPIError) ErrorCode() string             { return e.code }
func (e *testAPIError) ErrorMessage() string          { return e.code }
func (e *testAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }

func TestDiffIDs(t *testing.T) {
	subnet1 := "1"
	subnet2 := "2"
	subnet3 := "3"
	type args struct {
		desired  []string
		existing []string
	}
	tests := []struct {
		name        string
		args        args
		wantAdded   []string
		wantRemoved []string
	}{
		{
			name: "When no subnets exist, it should return no changes",
			args: args{
				desired:  []string{},
				existing: []string{},
			},
			wantAdded:   nil,
			wantRemoved: nil,
		},
		{
			name: "When two subnets match, it should return no changes",
			args: args{
				desired:  []string{subnet1, subnet2},
				existing: []string{subnet1, subnet2},
			},
			wantAdded:   nil,
			wantRemoved: nil,
		},
		{
			name: "When one new subnet is desired, it should return it as added",
			args: args{
				desired:  []string{subnet1, subnet2},
				existing: []string{subnet1},
			},
			wantAdded:   []string{subnet2},
			wantRemoved: nil,
		},
		{
			name: "When one subnet is removed, it should return it as removed",
			args: args{
				desired:  []string{subnet1},
				existing: []string{subnet1, subnet2},
			},
			wantAdded:   nil,
			wantRemoved: []string{subnet2},
		},
		{
			name: "When one subnet is added and one removed, it should return both",
			args: args{
				desired:  []string{subnet1, subnet2},
				existing: []string{subnet2, subnet3},
			},
			wantAdded:   []string{subnet1},
			wantRemoved: []string{subnet3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotAdded, gotRemoved := diffIDs(tt.args.desired, tt.args.existing)
			if !reflect.DeepEqual(gotAdded, tt.wantAdded) {
				t.Errorf("diffSubnetIDs() gotAdded = %v, want %v", gotAdded, tt.wantAdded)
			}
			if !reflect.DeepEqual(gotRemoved, tt.wantRemoved) {
				t.Errorf("diffSubnetIDs() gotRemoved = %v, want %v", gotRemoved, tt.wantRemoved)
			}
		})
	}
}

func TestDeduplicateSubnetsByAZ(t *testing.T) {
	tests := []struct {
		name               string
		subnetIDs          []string
		cachedAZs          map[string]string
		describeOutput     *ec2v2.DescribeSubnetsOutput
		describeErr        error
		expectDescribeCall bool
		expectedSubnets    []string
		expectErr          bool
	}{
		{
			name:            "When empty subnet list, it should return empty",
			subnetIDs:       []string{},
			expectedSubnets: []string{},
		},
		{
			name:            "When single subnet, it should pass through without DescribeSubnets call",
			subnetIDs:       []string{"subnet-aaa"},
			expectedSubnets: []string{"subnet-aaa"},
		},
		{
			name:      "When subnets in different AZs, it should keep all",
			subnetIDs: []string{"subnet-aaa", "subnet-bbb"},
			describeOutput: &ec2v2.DescribeSubnetsOutput{
				Subnets: []ec2types.Subnet{
					{SubnetId: aws.String("subnet-aaa"), AvailabilityZone: aws.String("us-east-1a")},
					{SubnetId: aws.String("subnet-bbb"), AvailabilityZone: aws.String("us-east-1b")},
				},
			},
			expectDescribeCall: true,
			expectedSubnets:    []string{"subnet-aaa", "subnet-bbb"},
		},
		{
			name:      "When multiple subnets in same AZ, it should keep lexicographically first",
			subnetIDs: []string{"subnet-bbb", "subnet-aaa"},
			describeOutput: &ec2v2.DescribeSubnetsOutput{
				Subnets: []ec2types.Subnet{
					{SubnetId: aws.String("subnet-bbb"), AvailabilityZone: aws.String("us-east-1a")},
					{SubnetId: aws.String("subnet-aaa"), AvailabilityZone: aws.String("us-east-1a")},
				},
			},
			expectDescribeCall: true,
			expectedSubnets:    []string{"subnet-aaa"},
		},
		{
			name:      "When mixed same-AZ and different-AZ subnets, it should dedup correctly",
			subnetIDs: []string{"subnet-aaa", "subnet-bbb", "subnet-ccc"},
			describeOutput: &ec2v2.DescribeSubnetsOutput{
				Subnets: []ec2types.Subnet{
					{SubnetId: aws.String("subnet-aaa"), AvailabilityZone: aws.String("us-east-1a")},
					{SubnetId: aws.String("subnet-bbb"), AvailabilityZone: aws.String("us-east-1a")},
					{SubnetId: aws.String("subnet-ccc"), AvailabilityZone: aws.String("us-east-1b")},
				},
			},
			expectDescribeCall: true,
			expectedSubnets:    []string{"subnet-aaa", "subnet-ccc"},
		},
		{
			name:               "When cache covers all subnets, it should not call DescribeSubnets",
			subnetIDs:          []string{"subnet-aaa", "subnet-bbb"},
			cachedAZs:          map[string]string{"subnet-aaa": "us-east-1a", "subnet-bbb": "us-east-1b"},
			expectDescribeCall: false,
			expectedSubnets:    []string{"subnet-aaa", "subnet-bbb"},
		},
		{
			name:      "When cache covers some subnets, it should call DescribeSubnets only for new ones",
			subnetIDs: []string{"subnet-aaa", "subnet-bbb", "subnet-ccc"},
			cachedAZs: map[string]string{"subnet-aaa": "us-east-1a"},
			describeOutput: &ec2v2.DescribeSubnetsOutput{
				Subnets: []ec2types.Subnet{
					{SubnetId: aws.String("subnet-bbb"), AvailabilityZone: aws.String("us-east-1b")},
					{SubnetId: aws.String("subnet-ccc"), AvailabilityZone: aws.String("us-east-1c")},
				},
			},
			expectDescribeCall: true,
			expectedSubnets:    []string{"subnet-aaa", "subnet-bbb", "subnet-ccc"},
		},
		{
			name:               "When DescribeSubnets fails, it should return error",
			subnetIDs:          []string{"subnet-aaa", "subnet-bbb"},
			describeErr:        fmt.Errorf("access denied"),
			expectDescribeCall: true,
			expectErr:          true,
		},
		{
			name:            "When a single edge-zone subnet is cached, it should preserve the shortcut",
			subnetIDs:       []string{"subnet-edge"},
			cachedAZs:       map[string]string{"subnet-edge": "us-east-1-atl-1a"},
			expectedSubnets: []string{"subnet-edge"},
		},
		{
			name:      "When a cold cache includes an edge zone, it should filter before deduplicating",
			subnetIDs: []string{"subnet-edge", "subnet-bbb", "subnet-aaa"},
			describeOutput: &ec2v2.DescribeSubnetsOutput{Subnets: []ec2types.Subnet{
				{SubnetId: aws.String("subnet-edge"), AvailabilityZone: aws.String("us-east-1-atl-1a")},
				{SubnetId: aws.String("subnet-bbb"), AvailabilityZone: aws.String("us-east-1a")},
				{SubnetId: aws.String("subnet-aaa"), AvailabilityZone: aws.String("us-east-1a")},
			}},
			expectDescribeCall: true,
			expectedSubnets:    []string{"subnet-aaa"},
		},
		{
			name:            "When a warm cache includes an edge zone, it should filter without an AWS lookup",
			subnetIDs:       []string{"subnet-edge", "subnet-aaa"},
			cachedAZs:       map[string]string{"subnet-edge": "us-east-1-atl-1a", "subnet-aaa": "us-east-1a"},
			expectedSubnets: []string{"subnet-aaa"},
		},
		{
			name:      "When a partial cache includes an edge zone, it should fetch only the missing subnet",
			subnetIDs: []string{"subnet-edge", "subnet-aaa"},
			cachedAZs: map[string]string{"subnet-edge": "us-east-1-atl-1a"},
			describeOutput: &ec2v2.DescribeSubnetsOutput{Subnets: []ec2types.Subnet{
				{SubnetId: aws.String("subnet-aaa"), AvailabilityZone: aws.String("us-east-1a")},
			}},
			expectDescribeCall: true,
			expectedSubnets:    []string{"subnet-aaa"},
		},
		{
			name:               "When metadata is missing for a subnet, it should keep the unknown candidate",
			subnetIDs:          []string{"subnet-edge", "subnet-unknown"},
			describeOutput:     &ec2v2.DescribeSubnetsOutput{},
			cachedAZs:          map[string]string{"subnet-edge": "us-east-1-atl-1a"},
			expectDescribeCall: true,
			expectedSubnets:    []string{"subnet-unknown"},
		},
		{
			name:      "When every cached subnet is excluded, it should return an error",
			subnetIDs: []string{"subnet-edge", "subnet-wavelength"},
			cachedAZs: map[string]string{"subnet-edge": "us-east-1-atl-1a", "subnet-wavelength": "us-east-1-wl1-bos-wlz-1"},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			mockCtrl := gomock.NewController(t)
			mockEC2 := awsapi.NewMockEC2API(mockCtrl)

			if tt.expectDescribeCall {
				var uncached []string
				for _, subnetID := range tt.subnetIDs {
					if _, cached := tt.cachedAZs[subnetID]; !cached {
						uncached = append(uncached, subnetID)
					}
				}
				mockEC2.EXPECT().DescribeSubnets(gomock.Any(), &ec2v2.DescribeSubnetsInput{SubnetIds: uncached}).Return(tt.describeOutput, tt.describeErr)
			}

			r := &AWSEndpointServiceReconciler{
				subnetAZCache: tt.cachedAZs,
			}

			gotSubnets, err := r.deduplicateSubnetsByAZ(context.Background(), mockEC2, tt.subnetIDs, "us-east-1")

			if tt.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}

			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(gotSubnets).To(Equal(tt.expectedSubnets))
		})
	}
}

func TestSelectEndpointSubnets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		region   string
		zones    map[string]string
		expected []string
		excluded []string
	}{
		{name: "When input is empty, it should return no subnets", region: "us-east-1", expected: []string{}},
		{
			name:     "When the region is empty with standard zones, it should preserve same-AZ deduplication",
			zones:    map[string]string{"subnet-aaa": "us-east-1a", "subnet-bbb": "us-east-1a", "subnet-ccc": "us-east-1b"},
			expected: []string{"subnet-aaa", "subnet-ccc"},
		},
		{
			name:     "When the region is empty with edge and unknown zones, it should retain candidates before deduplication",
			zones:    map[string]string{"subnet-edge": "us-east-1-atl-1a", "subnet-wave": "us-east-1-wl1-bos-wlz-1", "subnet-aaa": "", "subnet-bbb": ""},
			expected: []string{"subnet-aaa", "subnet-edge", "subnet-wave"},
		},
		{
			name:     "When standard and edge zones are mixed, it should keep one subnet per standard AZ",
			region:   "us-east-1",
			zones:    map[string]string{"subnet-aaa": "us-east-1a", "subnet-bbb": "us-east-1a", "subnet-ccc": "us-east-1b", "subnet-edge": "us-east-1-atl-1a", "subnet-wave": "us-east-1-wl1-bos-wlz-1"},
			expected: []string{"subnet-aaa", "subnet-ccc"},
			excluded: []string{"subnet-edge (us-east-1-atl-1a)", "subnet-wave (us-east-1-wl1-bos-wlz-1)"},
		},
		{
			name:   "When the region is GovCloud, it should accept its standard AZs",
			region: "us-gov-west-1", zones: map[string]string{"subnet-aaa": "us-gov-west-1a", "subnet-bbb": "us-gov-west-1b"},
			expected: []string{"subnet-aaa", "subnet-bbb"},
		},
		{
			name:   "When the region is China, it should accept its standard AZs",
			region: "cn-north-1", zones: map[string]string{"subnet-aaa": "cn-north-1a", "subnet-bbb": "cn-north-1b"},
			expected: []string{"subnet-aaa", "subnet-bbb"},
		},
		{
			name:     "When known zones do not match the region plus one lowercase letter, it should exclude all of them",
			region:   "us-east-1",
			zones:    map[string]string{"subnet-other": "us-west-2a", "subnet-upper": "us-east-1A", "subnet-extra": "us-east-1aa", "subnet-region": "us-east-1"},
			excluded: []string{"subnet-extra (us-east-1aa)", "subnet-other (us-west-2a)", "subnet-region (us-east-1)", "subnet-upper (us-east-1A)"},
		},
		{
			name:   "When zones are unknown, it should preserve their existing deduplication bucket",
			region: "us-east-1", zones: map[string]string{"subnet-aaa": "", "subnet-bbb": "", "subnet-edge": "us-east-1-atl-1a"},
			expected: []string{"subnet-aaa"}, excluded: []string{"subnet-edge (us-east-1-atl-1a)"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assertions := NewGomegaWithT(t)
			var subnetIDs []string
			for subnetID := range test.zones {
				subnetIDs = append(subnetIDs, subnetID)
			}
			var records []string
			logger := funcr.New(func(prefix, args string) { records = append(records, args) }, funcr.Options{})
			selected, err := selectEndpointSubnets(subnetIDs, test.zones, test.region, logger)
			if test.expected == nil {
				assertions.Expect(errors.Is(err, errNoEligibleSubnets)).To(BeTrue())
				assertions.Expect(err.Error()).To(Equal("no eligible subnets for VPC endpoint: excluded subnets: " + strings.Join(test.excluded, ", ")))
			} else {
				assertions.Expect(err).NotTo(HaveOccurred())
			}
			assertions.Expect(selected).To(Equal(test.expected))
			assertions.Expect(records).To(HaveLen(len(test.excluded)))
			for _, excluded := range test.excluded {
				subnetID, zone, _ := strings.Cut(excluded, " (")
				assertions.Expect(strings.Join(records, "\n")).To(ContainSubstring(subnetID))
				assertions.Expect(strings.Join(records, "\n")).To(ContainSubstring(strings.TrimSuffix(zone, ")")))
			}
		})
	}
}

func TestEnsureVPCEndpoint(t *testing.T) {
	for _, desired := range [][]string{{}, {"subnet-single"}} {
		t.Run(fmt.Sprintf("When AWS configuration is missing with %d subnets, it should preserve the configuration error without EC2 calls", len(desired)), func(t *testing.T) {
			assertions := NewGomegaWithT(t)
			mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))
			service := &hyperv1.AWSEndpointService{Spec: hyperv1.AWSEndpointServiceSpec{SubnetIDs: desired}}
			reconciler := &AWSEndpointServiceReconciler{}
			endpointID, entries, err := reconciler.ensureVPCEndpoint(t.Context(), mockEC2, service, &hyperv1.HostedControlPlane{}, logr.Discard())
			assertions.Expect(err).To(MatchError("AWS platform information not provided in HostedControlPlane"))
			assertions.Expect(endpointID).To(BeEmpty())
			assertions.Expect(entries).To(BeEmpty())
			assertions.Expect(service.Spec.SubnetIDs).To(Equal(desired))
		})
	}

	tests := []struct {
		name        string
		desired     []string
		zones       map[string]string
		warm        bool
		lookupError bool
		missingAWS  bool
		emptyRegion bool
		expected    []string
		expectError bool
	}{
		{
			name:    "When AWS configuration is missing with a cold cache, it should preserve configuration validation and existing endpoint updates",
			desired: []string{"subnet-bbb", "subnet-aaa", "subnet-edge"}, missingAWS: true,
			zones:    map[string]string{"subnet-bbb": "us-east-1a", "subnet-aaa": "us-east-1a", "subnet-edge": "us-east-1-atl-1a"},
			expected: []string{"subnet-aaa", "subnet-edge"},
		},
		{
			name:    "When AWS configuration is missing with a warm cache, it should preserve configuration validation and existing endpoint updates",
			desired: []string{"subnet-bbb", "subnet-aaa", "subnet-edge"}, missingAWS: true, warm: true,
			zones:    map[string]string{"subnet-bbb": "us-east-1a", "subnet-aaa": "us-east-1a", "subnet-edge": "us-east-1-atl-1a"},
			expected: []string{"subnet-aaa", "subnet-edge"},
		},
		{
			name:    "When AWS configuration has an empty region, it should retain candidates before deduplication",
			desired: []string{"subnet-bbb", "subnet-aaa", "subnet-edge"}, emptyRegion: true,
			zones:    map[string]string{"subnet-bbb": "us-east-1a", "subnet-aaa": "us-east-1a", "subnet-edge": "us-east-1-atl-1a"},
			expected: []string{"subnet-aaa", "subnet-edge"},
		},
		{
			name:     "When a cold cache has standard and edge subnets, it should use only standard subnets",
			desired:  []string{"subnet-edge", "subnet-aaa", "subnet-bbb"},
			zones:    map[string]string{"subnet-edge": "us-east-1-atl-1a", "subnet-aaa": "us-east-1a", "subnet-bbb": "us-east-1b"},
			expected: []string{"subnet-aaa", "subnet-bbb"},
		},
		{
			name:    "When a warm cache has standard and edge subnets, it should use only standard subnets",
			desired: []string{"subnet-edge", "subnet-aaa", "subnet-bbb"}, warm: true,
			zones:    map[string]string{"subnet-edge": "us-east-1-wl1-bos-wlz-1", "subnet-aaa": "us-east-1a", "subnet-bbb": "us-east-1b"},
			expected: []string{"subnet-aaa", "subnet-bbb"},
		},
		{
			name:    "When all inspected subnets are excluded, it should stop before any endpoint operation",
			desired: []string{"subnet-edge", "subnet-wave"},
			zones:   map[string]string{"subnet-edge": "us-east-1-atl-1a", "subnet-wave": "us-east-1-wl1-bos-wlz-1"}, expectError: true,
		},
		{
			name:    "When all cached subnets are excluded, it should stop before any endpoint operation",
			desired: []string{"subnet-edge", "subnet-wave"}, warm: true,
			zones: map[string]string{"subnet-edge": "us-east-1-atl-1a", "subnet-wave": "us-east-1-wl1-bos-wlz-1"}, expectError: true,
		},
		{
			name:    "When DescribeSubnets fails with a cached exclusion, it should use the complete original list",
			desired: []string{"subnet-edge", "subnet-aaa"}, lookupError: true,
			zones: map[string]string{"subnet-edge": "us-east-1-atl-1a"}, expected: []string{"subnet-edge", "subnet-aaa"},
		},
		{
			name:    "When zone metadata is missing, it should keep an unknown subnet alongside standard subnets",
			desired: []string{"subnet-edge", "subnet-unknown", "subnet-aaa"},
			zones:   map[string]string{"subnet-edge": "us-east-1-atl-1a", "subnet-aaa": "us-east-1a"}, expected: []string{"subnet-aaa", "subnet-unknown"},
		},
		{
			name:    "When only one cached edge subnet is desired, it should preserve the shortcut",
			desired: []string{"subnet-edge"}, warm: true,
			zones: map[string]string{"subnet-edge": "us-east-1-atl-1a"}, expected: []string{"subnet-edge"},
		},
		{
			name:    "When no subnet is desired, it should preserve the empty input shortcut",
			desired: []string{}, expected: []string{},
		},
		{
			name:    "When only standard subnets share an AZ, it should preserve deterministic deduplication",
			desired: []string{"subnet-bbb", "subnet-aaa"},
			zones:   map[string]string{"subnet-bbb": "us-east-1a", "subnet-aaa": "us-east-1a"}, expected: []string{"subnet-aaa"},
		},
	}
	for _, test := range tests {
		for _, existing := range []bool{false, true} {
			operation := "create"
			if existing {
				operation = "modify"
			}
			t.Run(test.name+" on "+operation, func(t *testing.T) {
				assertions := NewGomegaWithT(t)
				mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))
				reconciler := &AWSEndpointServiceReconciler{}
				if test.warm || test.lookupError {
					reconciler.subnetAZCache = make(map[string]string)
					for subnetID, zone := range test.zones {
						reconciler.subnetAZCache[subnetID] = zone
					}
				}
				if !test.warm && len(test.desired) > 1 {
					var uncached []string
					output := &ec2v2.DescribeSubnetsOutput{}
					for _, subnetID := range test.desired {
						if _, cached := reconciler.subnetAZCache[subnetID]; !cached {
							uncached = append(uncached, subnetID)
							if zone, known := test.zones[subnetID]; known {
								output.Subnets = append(output.Subnets, ec2types.Subnet{SubnetId: aws.String(subnetID), AvailabilityZone: aws.String(zone)})
							}
						}
					}
					var lookupErr error
					if test.lookupError {
						lookupErr = errors.New("synthetic DescribeSubnets failure")
					}
					mockEC2.EXPECT().DescribeSubnets(gomock.Any(), &ec2v2.DescribeSubnetsInput{SubnetIds: uncached}).Return(output, lookupErr)
				}
				service := &hyperv1.AWSEndpointService{
					Spec:   hyperv1.AWSEndpointServiceSpec{SubnetIDs: append([]string{}, test.desired...)},
					Status: hyperv1.AWSEndpointServiceStatus{EndpointServiceName: "synthetic-service", SecurityGroupID: "sg-synthetic"},
				}
				if existing {
					service.Status.EndpointID = "vpce-synthetic"
				}
				hcp := &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1", CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
						VPC: "vpc-synthetic", Subnet: &hyperv1.AWSResourceReference{ID: aws.String("subnet-aaa")},
					}},
				}}}
				if test.missingAWS {
					hcp.Spec.Platform.AWS = nil
				} else if test.emptyRegion {
					hcp.Spec.Platform.AWS.Region = ""
				}
				expectConfigError := test.missingAWS && !existing
				if !test.expectError && !expectConfigError {
					if existing {
						mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), &ec2v2.DescribeVpcEndpointsInput{VpcEndpointIds: []string{"vpce-synthetic"}}).Return(&ec2v2.DescribeVpcEndpointsOutput{VpcEndpoints: []ec2types.VpcEndpoint{{
							VpcEndpointId: aws.String("vpce-synthetic"), ServiceName: aws.String("synthetic-service"), SubnetIds: []string{"subnet-aaa"},
							Groups: []ec2types.SecurityGroupIdentifier{{GroupId: aws.String("sg-synthetic")}},
						}}}, nil)
						var added, removed []string
						foundExisting := false
						for _, subnetID := range test.expected {
							if subnetID == "subnet-aaa" {
								foundExisting = true
							} else {
								added = append(added, subnetID)
							}
						}
						if !foundExisting {
							removed = []string{"subnet-aaa"}
						}
						if len(added) > 0 || len(removed) > 0 {
							mockEC2.EXPECT().ModifyVpcEndpoint(gomock.Any(), &ec2v2.ModifyVpcEndpointInput{
								VpcEndpointId: aws.String("vpce-synthetic"), AddSubnetIds: added, RemoveSubnetIds: removed,
							}).Return(&ec2v2.ModifyVpcEndpointOutput{}, nil)
						}
					} else {
						mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeVpcEndpointsOutput{}, nil)
						mockEC2.EXPECT().CreateVpcEndpoint(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, input *ec2v2.CreateVpcEndpointInput, options ...func(*ec2v2.Options)) (*ec2v2.CreateVpcEndpointOutput, error) {
							assertions.Expect(input.SubnetIds).To(Equal(test.expected))
							return &ec2v2.CreateVpcEndpointOutput{VpcEndpoint: &ec2types.VpcEndpoint{VpcEndpointId: aws.String("vpce-synthetic")}}, nil
						})
					}
				}
				endpointID, _, err := reconciler.ensureVPCEndpoint(t.Context(), mockEC2, service, hcp, logr.Discard())
				if test.expectError {
					assertions.Expect(errors.Is(err, errNoEligibleSubnets)).To(BeTrue())
					assertions.Expect(err.Error()).To(Equal("no eligible subnets for VPC endpoint: excluded subnets: subnet-edge (us-east-1-atl-1a), subnet-wave (us-east-1-wl1-bos-wlz-1)"))
					assertions.Expect(endpointID).To(BeEmpty())
					assertions.Expect(service.Spec.SubnetIDs).To(Equal(test.desired))
				} else if expectConfigError {
					assertions.Expect(err).To(MatchError("AWS platform information not provided in HostedControlPlane"))
					assertions.Expect(endpointID).To(BeEmpty())
					assertions.Expect(service.Spec.SubnetIDs).To(Equal(test.expected))
				} else {
					assertions.Expect(err).NotTo(HaveOccurred())
					assertions.Expect(endpointID).To(Equal("vpce-synthetic"))
					assertions.Expect(service.Spec.SubnetIDs).To(Equal(test.expected))
				}
			})
		}
	}
}

func TestRecordForService(t *testing.T) {
	testCases := []struct {
		name           string
		in             *hyperv1.AWSEndpointService
		serviceMapping []hyperv1.ServicePublishingStrategyMapping
		expected       []string
	}{
		{
			name: "When service is unknown, it should return no entry",
			in:   &hyperv1.AWSEndpointService{ObjectMeta: metav1.ObjectMeta{Name: "unknown"}},
		},
		{
			name:     "When service is KAS, it should return api entry",
			in:       &hyperv1.AWSEndpointService{ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver-private"}},
			expected: []string{"api"},
		},
		{
			name: "When router service has KAS exposed through route, it should return api and apps entries",
			in:   &hyperv1.AWSEndpointService{ObjectMeta: metav1.ObjectMeta{Name: "private-router"}},
			serviceMapping: []hyperv1.ServicePublishingStrategyMapping{{
				Service:                   hyperv1.APIServer,
				ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
			}},
			expected: []string{"api", "*.apps"},
		},
		{
			name:     "When router service has KAS not exposed through route, it should return only apps entry",
			in:       &hyperv1.AWSEndpointService{ObjectMeta: metav1.ObjectMeta{Name: "private-router"}},
			expected: []string{"*.apps"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcp := &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Services: tc.serviceMapping}}
			actual := recordsForService(tc.in, hcp)
			if diff := cmp.Diff(actual, tc.expected); diff != "" {
				t.Errorf("actual differs from expected: %s", diff)
			}
		})
	}
}

func TestDiffPermissions(t *testing.T) {
	r := func(desc, cidr string) ec2types.IpRange {
		return ec2types.IpRange{
			Description: aws.String(desc),
			CidrIp:      aws.String(cidr),
		}
	}

	p := func(from, to int32, protocol string, ranges ...ec2types.IpRange) ec2types.IpPermission {
		return ec2types.IpPermission{
			FromPort:   aws.Int32(from),
			ToPort:     aws.Int32(to),
			IpProtocol: aws.String(protocol),
			IpRanges:   ranges,
		}
	}

	pp := func(perms ...ec2types.IpPermission) []ec2types.IpPermission {
		return perms
	}

	tests := []struct {
		actual   []ec2types.IpPermission
		required []ec2types.IpPermission
		expected []ec2types.IpPermission
	}{
		{
			actual: pp(),
			required: pp(
				p(100, 200, "tcp", r("test1", "1.1.1.1/32")),
				p(300, 400, "udp", r("test2", "2.2.2.2/16"), r("test3", "3.3.3.3/24")),
			),
			expected: pp(
				p(100, 200, "tcp", r("test1", "1.1.1.1/32")),
				p(300, 400, "udp", r("test2", "2.2.2.2/16"), r("test3", "3.3.3.3/24")),
			),
		},
		{
			actual: pp(
				p(50000, 60000, "tcp", r("", "10.0.0.0/16")),
				p(60000, 70000, "udp", r("test", "0.0.0.0/0")),
			),
			required: pp(
				p(50000, 60000, "tcp", r("", "10.0.0.0/16")),
			),
			expected: pp(),
		},
		{
			actual: pp(
				p(100, 200, "tcp", r("one", "10.0.0.0/16"), r("two", "127.0.0.1/32")),
				p(100, 200, "udp", r("one", "10.0.0.0/16"), r("two", "127.0.0.1/32")),
				p(300, 400, "tcp", r("one", "10.0.0.0/16")),
			),
			required: pp(
				p(100, 200, "tcp", r("one", "10.0.0.0/16"), r("two", "127.0.0.1/32")),
				p(100, 200, "udp", r("one", "10.0.0.0/16"), r("two", "127.0.0.1/32")),
				p(300, 400, "tcp", r("one", "10.0.0.0/16")),
				p(300, 400, "udp", r("one", "10.0.0.0/16")),
			),
			expected: pp(
				p(300, 400, "udp", r("one", "10.0.0.0/16")),
			),
		},
	}

	testNames := []string{
		"When no actual permissions exist, it should return all required as needed",
		"When actual contains required permissions, it should return empty diff",
		"When partially matching permissions exist, it should return only missing ones",
	}
	for i, test := range tests {
		t.Run(testNames[i], func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := diffPermissions(test.actual, test.required)
			g.Expect(result).To(Equal(test.expected))
		})
	}
}

func testReconcileDeletion(t *testing.T) {
	now := metav1.NewTime(time.Now())

	ingressPermission := ec2types.IpPermission{
		FromPort:   aws.Int32(6443),
		ToPort:     aws.Int32(6443),
		IpProtocol: aws.String("tcp"),
		IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("10.0.0.0/16")}},
	}
	egressPermission := ec2types.IpPermission{
		FromPort:   aws.Int32(0),
		ToPort:     aws.Int32(65535),
		IpProtocol: aws.String("-1"),
		IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}},
	}

	testCases := []struct {
		name            string
		awsEndpointSvc  *hyperv1.AWSEndpointService
		extraObjects    []crclient.Object
		setupMocks      func(ctrl *gomock.Controller) *MockawsClientProvider
		expectError     bool
		expectFinalizer bool
		expectRequeue   bool
	}{
		{
			name: "When all AWS resources are cleaned up successfully, it should remove the finalizer",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					EndpointID:      "vpce-12345",
					SecurityGroupID: "sg-12345",
					DNSNames:        []string{"api.example.com"},
					DNSZoneID:       "Z1234567890",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				// VPC endpoint: delete succeeds, describe returns not found
				mockEC2.EXPECT().DeleteVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2v2.DeleteVpcEndpointsOutput{}, nil)
				mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "InvalidVpcEndpointId.NotFound", Message: "not found"})
				// Security group exists and can be cleaned up
				mockEC2.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{{
						GroupId:             aws.String("sg-12345"),
						IpPermissions:       []ec2types.IpPermission{ingressPermission},
						IpPermissionsEgress: []ec2types.IpPermission{egressPermission},
					}},
				}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupEgressOutput{}, nil)
				mockEC2.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(&ec2v2.DeleteSecurityGroupOutput{}, nil)
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				// DNS record exists and can be deleted
				mockRoute53.EXPECT().ListResourceRecordSets(gomock.Any(), gomock.Any()).Return(
					&route53sdk.ListResourceRecordSetsOutput{
						ResourceRecordSets: []route53types.ResourceRecordSet{{
							Name: aws.String("api.example.com."),
							Type: route53types.RRTypeCname,
							TTL:  aws.Int64(300),
							ResourceRecords: []route53types.ResourceRecord{
								{Value: aws.String("vpce-12345.vpce-svc.us-east-1.vpce.amazonaws.com")},
							},
						}},
					}, nil)
				mockRoute53.EXPECT().ChangeResourceRecordSets(gomock.Any(), gomock.Any()).Return(
					&route53sdk.ChangeResourceRecordSetsOutput{}, nil)
				return mockBuilder
			},
			expectError:     false,
			expectFinalizer: false,
		},
		{
			name: "When status has no AWS resources, it should remove the finalizer",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				return mockBuilder
			},
			expectError:     false,
			expectFinalizer: false,
		},
		{
			name: "When HCP exists after restart, it should initialize clients and complete deletion",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					EndpointID:      "vpce-12345",
					SecurityGroupID: "sg-12345",
					DNSNames:        []string{"api.example.com"},
					DNSZoneID:       "Z1234567890",
				},
			},
			extraObjects: []crclient.Object{
				&hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-hcp",
						Namespace: "clusters-test",
					},
					Spec: hyperv1.HostedControlPlaneSpec{
						Platform: hyperv1.PlatformSpec{
							AWS: &hyperv1.AWSPlatformSpec{},
						},
					},
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				mockEC2.EXPECT().DeleteVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2v2.DeleteVpcEndpointsOutput{}, nil)
				mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "InvalidVpcEndpointId.NotFound", Message: "not found"})
				mockEC2.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{{
						GroupId:             aws.String("sg-12345"),
						IpPermissions:       []ec2types.IpPermission{ingressPermission},
						IpPermissionsEgress: []ec2types.IpPermission{egressPermission},
					}},
				}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupEgressOutput{}, nil)
				mockEC2.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(&ec2v2.DeleteSecurityGroupOutput{}, nil)
				// Best-effort initialization: HCP exists, so initializeWithHCP is called.
				mockBuilder.EXPECT().initializeWithHCP(gomock.Any(), gomock.Any())
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				mockRoute53.EXPECT().ListResourceRecordSets(gomock.Any(), gomock.Any()).Return(
					&route53sdk.ListResourceRecordSetsOutput{
						ResourceRecordSets: []route53types.ResourceRecordSet{{
							Name: aws.String("api.example.com."),
							Type: route53types.RRTypeCname,
							TTL:  aws.Int64(300),
							ResourceRecords: []route53types.ResourceRecord{
								{Value: aws.String("vpce-12345.vpce-svc.us-east-1.vpce.amazonaws.com")},
							},
						}},
					}, nil)
				mockRoute53.EXPECT().ChangeResourceRecordSets(gomock.Any(), gomock.Any()).Return(
					&route53sdk.ChangeResourceRecordSetsOutput{}, nil)
				return mockBuilder
			},
			expectError:     false,
			expectFinalizer: false,
		},
		{
			name: "When VPC endpoint deletion fails, it should return error and preserve the finalizer",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					EndpointID: "vpce-12345",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				mockEC2.EXPECT().DeleteVpcEndpoints(gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("throttling"))
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				return mockBuilder
			},
			expectError:     true,
			expectFinalizer: true,
		},
		{
			name: "When security group deletion returns DependencyViolation, it should requeue without error",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					SecurityGroupID: "sg-12345",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				mockEC2.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{{
						GroupId:             aws.String("sg-12345"),
						IpPermissions:       []ec2types.IpPermission{ingressPermission},
						IpPermissionsEgress: []ec2types.IpPermission{egressPermission},
					}},
				}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupEgressOutput{}, nil)
				mockEC2.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "DependencyViolation", Message: "resource has a dependent object"})
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				return mockBuilder
			},
			expectError:     false,
			expectRequeue:   true,
			expectFinalizer: true,
		},
		{
			name: "When VPC endpoint is in deleting state, it should proceed to SG cleanup and requeue",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					EndpointID:      "vpce-12345",
					SecurityGroupID: "sg-12345",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				vpceInput := &ec2v2.DeleteVpcEndpointsInput{VpcEndpointIds: []string{"vpce-12345"}}
				describeVpceInput := &ec2v2.DescribeVpcEndpointsInput{VpcEndpointIds: []string{"vpce-12345"}}
				describeSGInput := &ec2v2.DescribeSecurityGroupsInput{GroupIds: []string{"sg-12345"}}
				// VPC endpoint delete succeeds but describe shows it still in "Deleting" state
				mockEC2.EXPECT().DeleteVpcEndpoints(gomock.Any(), gomock.Eq(vpceInput)).Return(&ec2v2.DeleteVpcEndpointsOutput{}, nil)
				mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Eq(describeVpceInput)).Return(&ec2v2.DescribeVpcEndpointsOutput{
					VpcEndpoints: []ec2types.VpcEndpoint{{
						VpcEndpointId: aws.String("vpce-12345"),
						State:         ec2types.StateDeleting,
					}},
				}, nil)
				// The controller should proceed to SG cleanup despite the endpoint still being in "Deleting" state.
				// The SG deletion will fail with DependencyViolation because the endpoint ENI is still attached.
				mockEC2.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Eq(describeSGInput)).Return(&ec2v2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{{
						GroupId:             aws.String("sg-12345"),
						IpPermissions:       []ec2types.IpPermission{ingressPermission},
						IpPermissionsEgress: []ec2types.IpPermission{egressPermission},
					}},
				}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Eq(&ec2v2.RevokeSecurityGroupIngressInput{
					GroupId:       aws.String("sg-12345"),
					IpPermissions: []ec2types.IpPermission{ingressPermission},
				})).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Eq(&ec2v2.RevokeSecurityGroupEgressInput{
					GroupId:       aws.String("sg-12345"),
					IpPermissions: []ec2types.IpPermission{egressPermission},
				})).Return(&ec2v2.RevokeSecurityGroupEgressOutput{}, nil)
				mockEC2.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Eq(&ec2v2.DeleteSecurityGroupInput{
					GroupId: aws.String("sg-12345"),
				})).Return(nil, &smithy.GenericAPIError{Code: "DependencyViolation", Message: "resource has a dependent object"})
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				return mockBuilder
			},
			expectError:     false,
			expectRequeue:   true,
			expectFinalizer: true,
		},
		{
			name: "When VPC endpoint is in deleted state, it should proceed to SG cleanup and complete deletion",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					EndpointID:      "vpce-12345",
					SecurityGroupID: "sg-12345",
					DNSNames:        []string{"api.example.com"},
					DNSZoneID:       "Z1234567890",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				vpceInput := &ec2v2.DeleteVpcEndpointsInput{VpcEndpointIds: []string{"vpce-12345"}}
				describeVpceInput := &ec2v2.DescribeVpcEndpointsInput{VpcEndpointIds: []string{"vpce-12345"}}
				describeSGInput := &ec2v2.DescribeSecurityGroupsInput{GroupIds: []string{"sg-12345"}}
				// VPC endpoint delete succeeds but describe shows it in "Deleted" state (AWS can return
				// endpoints in this state for minutes after deletion)
				mockEC2.EXPECT().DeleteVpcEndpoints(gomock.Any(), gomock.Eq(vpceInput)).Return(&ec2v2.DeleteVpcEndpointsOutput{}, nil)
				mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Eq(describeVpceInput)).Return(&ec2v2.DescribeVpcEndpointsOutput{
					VpcEndpoints: []ec2types.VpcEndpoint{{
						VpcEndpointId: aws.String("vpce-12345"),
						State:         ec2types.StateDeleted,
					}},
				}, nil)
				// The controller should proceed to SG cleanup since the endpoint is in terminal "Deleted" state.
				// The ENI should already be detached, so SG deletion succeeds.
				mockEC2.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Eq(describeSGInput)).Return(&ec2v2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{{
						GroupId:             aws.String("sg-12345"),
						IpPermissions:       []ec2types.IpPermission{ingressPermission},
						IpPermissionsEgress: []ec2types.IpPermission{egressPermission},
					}},
				}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Eq(&ec2v2.RevokeSecurityGroupIngressInput{
					GroupId:       aws.String("sg-12345"),
					IpPermissions: []ec2types.IpPermission{ingressPermission},
				})).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				mockEC2.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Eq(&ec2v2.RevokeSecurityGroupEgressInput{
					GroupId:       aws.String("sg-12345"),
					IpPermissions: []ec2types.IpPermission{egressPermission},
				})).Return(&ec2v2.RevokeSecurityGroupEgressOutput{}, nil)
				mockEC2.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Eq(&ec2v2.DeleteSecurityGroupInput{
					GroupId: aws.String("sg-12345"),
				})).Return(&ec2v2.DeleteSecurityGroupOutput{}, nil)
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				// DNS cleanup: FindRecord constructs a targeted query with StartRecordName/Type/MaxItems
				dnsRecord := route53types.ResourceRecordSet{
					Name: aws.String("api.example.com."),
					Type: route53types.RRTypeCname,
					TTL:  aws.Int64(300),
					ResourceRecords: []route53types.ResourceRecord{
						{Value: aws.String("vpce-12345.vpce-svc.us-east-1.vpce.amazonaws.com")},
					},
				}
				mockRoute53.EXPECT().ListResourceRecordSets(gomock.Any(), gomock.Eq(&route53sdk.ListResourceRecordSetsInput{
					HostedZoneId:    aws.String("Z1234567890"),
					StartRecordName: aws.String("api.example.com."),
					StartRecordType: route53types.RRTypeCname,
					MaxItems:        aws.Int32(1),
				})).Return(
					&route53sdk.ListResourceRecordSetsOutput{
						ResourceRecordSets: []route53types.ResourceRecordSet{dnsRecord},
					}, nil)
				mockRoute53.EXPECT().ChangeResourceRecordSets(gomock.Any(), gomock.Eq(&route53sdk.ChangeResourceRecordSetsInput{
					HostedZoneId: aws.String("Z1234567890"),
					ChangeBatch: &route53types.ChangeBatch{
						Changes: []route53types.Change{{
							Action:            route53types.ChangeActionDelete,
							ResourceRecordSet: &dnsRecord,
						}},
					},
				})).Return(&route53sdk.ChangeResourceRecordSetsOutput{}, nil)
				return mockBuilder
			},
			expectError:     false,
			expectFinalizer: false,
		},
		{
			name: "When VPC endpoint is in available state after delete call, it should return error to requeue",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					EndpointID: "vpce-12345",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				vpceInput := &ec2v2.DeleteVpcEndpointsInput{VpcEndpointIds: []string{"vpce-12345"}}
				describeVpceInput := &ec2v2.DescribeVpcEndpointsInput{VpcEndpointIds: []string{"vpce-12345"}}
				// VPC endpoint delete was called but it's still in "Available" state (unusual but possible)
				mockEC2.EXPECT().DeleteVpcEndpoints(gomock.Any(), gomock.Eq(vpceInput)).Return(&ec2v2.DeleteVpcEndpointsOutput{}, nil)
				mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Eq(describeVpceInput)).Return(&ec2v2.DescribeVpcEndpointsOutput{
					VpcEndpoints: []ec2types.VpcEndpoint{{
						VpcEndpointId: aws.String("vpce-12345"),
						State:         ec2types.StateAvailable,
					}},
				}, nil)
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				return mockBuilder
			},
			expectError:     true,
			expectFinalizer: true,
		},
		{
			name: "When Route53 hosted zone is already deleted externally, it should treat deletion as successful",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-test",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					DNSNames:  []string{"api.example.com"},
					DNSZoneID: "Z1234567890",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockEC2 := awsapi.NewMockEC2API(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
				mockRoute53.EXPECT().ListResourceRecordSets(gomock.Any(), gomock.Any()).Return(
					nil, &route53types.NoSuchHostedZone{Message: aws.String("Hosted zone Z1234567890 not found")})
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(mockEC2, mockRoute53, nil)
				return mockBuilder
			},
			expectError:     false,
			expectFinalizer: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			mockCtrl := gomock.NewController(t)
			mockBuilder := tc.setupMocks(mockCtrl)

			scheme := runtime.NewScheme()
			_ = hyperv1.AddToScheme(scheme)

			objects := append([]crclient.Object{tc.awsEndpointSvc}, tc.extraObjects...)
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			reconciler := &AWSEndpointServiceReconciler{
				Client:           fakeClient,
				awsClientBuilder: mockBuilder,
			}

			ctx := ctrl.LoggerInto(context.Background(), ctrl.Log.WithName("test"))
			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      tc.awsEndpointSvc.Name,
					Namespace: tc.awsEndpointSvc.Namespace,
				},
			}

			result, err := reconciler.Reconcile(ctx, req)

			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			if tc.expectRequeue {
				g.Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			}

			// Verify finalizer state on the persisted object.
			// When the finalizer is removed from an object with DeletionTimestamp,
			// the fake client deletes the object (simulating garbage collection).
			updatedService := &hyperv1.AWSEndpointService{}
			getErr := fakeClient.Get(ctx, types.NamespacedName{
				Name:      tc.awsEndpointSvc.Name,
				Namespace: tc.awsEndpointSvc.Namespace,
			}, updatedService)
			if tc.expectFinalizer {
				g.Expect(getErr).ToNot(HaveOccurred(), "object should still exist when finalizer is preserved")
				g.Expect(controllerutil.ContainsFinalizer(updatedService, finalizer)).To(BeTrue())
			} else {
				// Object was deleted after finalizer removal — this confirms the
				// finalizer was successfully removed.
				g.Expect(getErr).To(HaveOccurred(), "object should be deleted after finalizer removal")
			}
		})
	}
}

// testReconcileDeletionAfterControllerRestart verifies the fix for OCPBUGS-74960.
//
// When the controller restarts, a new clientBuilder is created in SetupWithManager
// with initialized=false. The deletion path now attempts best-effort initialization
// by listing HostedControlPlanes in the namespace. When the HCP is not found (already
// deleted), getClients returns "clients not initialized". The fix ensures the
// reconciler returns an error and preserves the finalizer so that AWS resources are
// not orphaned.
func testReconcileDeletionAfterControllerRestart(t *testing.T) {
	g := NewGomegaWithT(t)
	now := metav1.NewTime(time.Now())

	scheme := runtime.NewScheme()
	_ = hyperv1.AddToScheme(scheme)

	awsEndpointSvc := &hyperv1.AWSEndpointService{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "private-router",
			Namespace:         "clusters-test",
			DeletionTimestamp: &now,
			Finalizers:        []string{finalizer},
		},
		Status: hyperv1.AWSEndpointServiceStatus{
			SecurityGroupID: "sg-12345",
			EndpointID:      "vpce-12345",
			DNSNames:        []string{"api.example.com"},
			DNSZoneID:       "Z1234567890",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(awsEndpointSvc).
		Build()

	// Simulate a controller restart: SetupWithManager creates a fresh
	// clientBuilder{} (initialized=false). The deletion path attempts best-effort
	// initialization by listing HCPs, but none exist here, so getClients still
	// returns "clients not initialized".
	restartedReconciler := &AWSEndpointServiceReconciler{
		Client:           fakeClient,
		awsClientBuilder: &clientBuilder{}, // fresh, uninitialized — as created by SetupWithManager
	}

	ctx := ctrl.LoggerInto(context.Background(), ctrl.Log.WithName("test"))
	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      awsEndpointSvc.Name,
			Namespace: awsEndpointSvc.Namespace,
		},
	}

	_, err := restartedReconciler.Reconcile(ctx, req)
	// The reconciler must return an error so controller-runtime retries.
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("failed to get AWS clients"))

	// The finalizer must be preserved so the AWS resources (sg-12345, vpce-12345,
	// api.example.com in zone Z1234567890) are not orphaned.
	updatedService := &hyperv1.AWSEndpointService{}
	getErr := fakeClient.Get(ctx, types.NamespacedName{
		Name:      awsEndpointSvc.Name,
		Namespace: awsEndpointSvc.Namespace,
	}, updatedService)
	g.Expect(getErr).ToNot(HaveOccurred(), "object should still exist when finalizer is preserved")
	g.Expect(controllerutil.ContainsFinalizer(updatedService, finalizer)).To(BeTrue())
}

func TestDeleteSecurityGroup(t *testing.T) {
	sgID := "sg-12345"
	ingressPermission := ec2types.IpPermission{
		FromPort:   aws.Int32(6443),
		ToPort:     aws.Int32(6443),
		IpProtocol: aws.String("tcp"),
		IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("10.0.0.0/16")}},
	}
	egressPermission := ec2types.IpPermission{
		FromPort:   aws.Int32(0),
		ToPort:     aws.Int32(65535),
		IpProtocol: aws.String("-1"),
		IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}},
	}

	sgWithPermissions := &ec2v2.DescribeSecurityGroupsOutput{
		SecurityGroups: []ec2types.SecurityGroup{{
			GroupId:             aws.String(sgID),
			IpPermissions:       []ec2types.IpPermission{ingressPermission},
			IpPermissionsEgress: []ec2types.IpPermission{egressPermission},
		}},
	}

	testCases := []struct {
		name                  string
		setupEC2Mock          func(*gomock.Controller) *awsapi.MockEC2API
		expectedError         bool
		expectedErrorContains string
		expectedSentinel      error
	}{
		{
			name: "When security group is deleted successfully, it should complete without error",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(sgWithPermissions, nil)
				m.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				m.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupEgressOutput{}, nil)
				m.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(&ec2v2.DeleteSecurityGroupOutput{}, nil)
				return m
			},
			expectedError: false,
		},
		{
			name: "When security group is not found, it should return nil",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "InvalidGroup.NotFound", Message: "The security group does not exist"})
				return m
			},
			expectedError: false,
		},
		{
			name: "When describe returns empty list, it should return nil",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{},
				}, nil)
				return m
			},
			expectedError: false,
		},
		{
			name: "When revoking ingress returns DependencyViolation, it should return error for retry",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(sgWithPermissions, nil)
				m.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "DependencyViolation", Message: "resource has a dependent object"})
				return m
			},
			expectedError:    true,
			expectedSentinel: errDependencyViolation,
		},
		{
			name: "When revoking egress returns DependencyViolation, it should return error for retry",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(sgWithPermissions, nil)
				m.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				m.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "DependencyViolation", Message: "resource has a dependent object"})
				return m
			},
			expectedError:    true,
			expectedSentinel: errDependencyViolation,
		},
		{
			name: "When deleting security group returns DependencyViolation, it should return error for retry",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(sgWithPermissions, nil)
				m.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				m.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupEgressOutput{}, nil)
				m.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "DependencyViolation", Message: "resource has a dependent object"})
				return m
			},
			expectedError:    true,
			expectedSentinel: errDependencyViolation,
		},
		{
			name: "When revoking ingress returns other error, it should return that error",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(sgWithPermissions, nil)
				m.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "InternalError", Message: "internal error"})
				return m
			},
			expectedError:         true,
			expectedErrorContains: "failed to revoke security group " + sgID + " ingress rules",
		},
		{
			name: "When security group has no ingress rules, it should skip revoke ingress",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{{
						GroupId:             aws.String(sgID),
						IpPermissions:       []ec2types.IpPermission{},
						IpPermissionsEgress: []ec2types.IpPermission{egressPermission},
					}},
				}, nil)
				m.EXPECT().RevokeSecurityGroupEgress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupEgressOutput{}, nil)
				m.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(&ec2v2.DeleteSecurityGroupOutput{}, nil)
				return m
			},
			expectedError: false,
		},
		{
			name: "When security group has no egress rules, it should skip revoke egress",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{{
						GroupId:             aws.String(sgID),
						IpPermissions:       []ec2types.IpPermission{ingressPermission},
						IpPermissionsEgress: []ec2types.IpPermission{},
					}},
				}, nil)
				m.EXPECT().RevokeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(&ec2v2.RevokeSecurityGroupIngressOutput{}, nil)
				m.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(&ec2v2.DeleteSecurityGroupOutput{}, nil)
				return m
			},
			expectedError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			mockCtrl := gomock.NewController(t)
			mockEC2 := tc.setupEC2Mock(mockCtrl)

			reconciler := &AWSEndpointServiceReconciler{}
			ctx := ctrl.LoggerInto(context.Background(), ctrl.Log.WithName("test"))

			err := reconciler.deleteSecurityGroup(ctx, mockEC2, sgID)

			if tc.expectedError {
				g.Expect(err).To(HaveOccurred())
				if tc.expectedErrorContains != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.expectedErrorContains))
				}
				if tc.expectedSentinel != nil {
					g.Expect(errors.Is(err, tc.expectedSentinel)).To(BeTrue(), "expected error to wrap %v", tc.expectedSentinel)
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
		})
	}
}

func TestHasAWSConfig(t *testing.T) {
	tests := []struct {
		name     string
		platform hyperv1.PlatformSpec
		expected bool
	}{
		{
			name: "When all AWS config fields are present, it should return true",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
						Subnet: &hyperv1.AWSResourceReference{
							ID: aws.String("subnet-123"),
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When platform type is not AWS, it should return false",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
			},
			expected: false,
		},
		{
			name: "When AWS spec is nil, it should return false",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  nil,
			},
			expected: false,
		},
		{
			name: "When CloudProviderConfig is nil, it should return false",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					CloudProviderConfig: nil,
				},
			},
			expected: false,
		},
		{
			name: "When Subnet is nil, it should return false",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
						Subnet: nil,
					},
				},
			},
			expected: false,
		},
		{
			name: "When Subnet.ID is nil, it should return false",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
						Subnet: &hyperv1.AWSResourceReference{
							ID: nil,
						},
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(hasAWSConfig(&tt.platform)).To(Equal(tt.expected))
		})
	}
}

func TestVPCEndpointPort(t *testing.T) {
	tests := []struct {
		name     string
		svcName  string
		expected int32
	}{
		{
			name:     "When service is kube-apiserver-private, it should return 6443",
			svcName:  "kube-apiserver-private",
			expected: 6443,
		},
		{
			name:     "When service is private-router, it should return 443",
			svcName:  "private-router",
			expected: 443,
		},
		{
			name:     "When service is an unknown name, it should return 443",
			svcName:  "some-other-service",
			expected: 443,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			aes := &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: tt.svcName},
			}
			g.Expect(vpcEndpointPort(aes)).To(Equal(tt.expected))
		})
	}
}

func TestVPCEndpointSecurityGroupName(t *testing.T) {
	tests := []struct {
		name         string
		infraID      string
		endpointName string
		expected     string
	}{
		{
			name:         "When given infraID and endpoint name, it should format correctly",
			infraID:      "my-infra",
			endpointName: "kube-apiserver-private",
			expected:     "my-infra-vpce-kube-apiserver-private",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(vpcEndpointSecurityGroupName(tt.infraID, tt.endpointName)).To(Equal(tt.expected))
		})
	}
}

func TestVPCEndpointSecurityGroupFilter(t *testing.T) {
	tests := []struct {
		name         string
		infraID      string
		endpointName string
	}{
		{
			name:         "When given infraID and endpoint name, it should return cluster tag and name tag filters",
			infraID:      "test-infra",
			endpointName: "kube-apiserver-private",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			filters := vpcEndpointSecurityGroupFilter(tt.infraID, tt.endpointName)
			g.Expect(filters).To(HaveLen(2))
			g.Expect(aws.ToString(filters[0].Name)).To(Equal("tag:kubernetes.io/cluster/test-infra"))
			g.Expect(filters[0].Values).To(Equal([]string{"owned"}))
			g.Expect(aws.ToString(filters[1].Name)).To(Equal("tag:Name"))
			g.Expect(filters[1].Values).To(Equal([]string{"test-infra-vpce-kube-apiserver-private"}))
		})
	}
}

func TestApiTagToEC2Tag(t *testing.T) {
	tests := []struct {
		name     string
		svcName  string
		tags     []hyperv1.AWSClusterResourceTag
		expected []ec2types.Tag
	}{
		{
			name:    "When no resource tags are provided, it should return only the AWSEndpointService tag",
			svcName: "my-svc",
			tags:    nil,
			expected: []ec2types.Tag{
				{Key: aws.String("AWSEndpointService"), Value: aws.String("my-svc")},
			},
		},
		{
			name:    "When resource tags are provided, it should include them plus the AWSEndpointService tag",
			svcName: "my-svc",
			tags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod"},
				{Key: "team", Value: "platform"},
			},
			expected: []ec2types.Tag{
				{Key: aws.String("env"), Value: aws.String("prod")},
				{Key: aws.String("team"), Value: aws.String("platform")},
				{Key: aws.String("AWSEndpointService"), Value: aws.String("my-svc")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := apiTagToEC2Tag(tt.svcName, tt.tags)
			g.Expect(result).To(Equal(tt.expected))
		})
	}
}

func TestApiTagToEC2Filter(t *testing.T) {
	tests := []struct {
		name     string
		svcName  string
		tags     []hyperv1.AWSClusterResourceTag
		expected []ec2types.Filter
	}{
		{
			name:    "When no resource tags are provided, it should return only the AWSEndpointService filter",
			svcName: "my-svc",
			tags:    nil,
			expected: []ec2types.Filter{
				{Name: aws.String("tag:AWSEndpointService"), Values: []string{"my-svc"}},
			},
		},
		{
			name:    "When resource tags are provided, it should include them as tag filters plus the AWSEndpointService filter",
			svcName: "my-svc",
			tags: []hyperv1.AWSClusterResourceTag{
				{Key: "env", Value: "prod"},
			},
			expected: []ec2types.Filter{
				{Name: aws.String("tag:env"), Values: []string{"prod"}},
				{Name: aws.String("tag:AWSEndpointService"), Values: []string{"my-svc"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := apiTagToEC2Filter(tt.svcName, tt.tags)
			g.Expect(result).To(Equal(tt.expected))
		})
	}
}

func TestZoneName(t *testing.T) {
	tests := []struct {
		name     string
		hcpName  string
		expected string
	}{
		{
			name:     "When given an HCP name, it should append the hypershift.local suffix",
			hcpName:  "my-cluster",
			expected: "my-cluster.hypershift.local",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(zoneName(tt.hcpName)).To(Equal(tt.expected))
		})
	}
}

func TestRouterZoneName(t *testing.T) {
	tests := []struct {
		name     string
		hcpName  string
		expected string
	}{
		{
			name:     "When given an HCP name, it should prepend apps and append the hypershift.local suffix",
			hcpName:  "my-cluster",
			expected: "apps.my-cluster.hypershift.local",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(RouterZoneName(tt.hcpName)).To(Equal(tt.expected))
		})
	}
}

func TestControllerName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "When given a name, it should append the observer suffix",
			input:    "kube-apiserver",
			expected: "kube-apiserver-observer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(ControllerName(tt.input)).To(Equal(tt.expected))
		})
	}
}

func TestNameMapper(t *testing.T) {
	tests := []struct {
		name           string
		watchedNames   []string
		incomingName   string
		incomingNS     string
		expectRequests int
	}{
		{
			name:           "When incoming object name matches a watched name, it should return a reconcile request",
			watchedNames:   []string{"kube-apiserver-private", "private-router"},
			incomingName:   "kube-apiserver-private",
			incomingNS:     "test-ns",
			expectRequests: 1,
		},
		{
			name:           "When incoming object name does not match any watched name, it should return nil",
			watchedNames:   []string{"kube-apiserver-private"},
			incomingName:   "other-service",
			incomingNS:     "test-ns",
			expectRequests: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			mapFn := nameMapper(tt.watchedNames)
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tt.incomingName,
					Namespace: tt.incomingNS,
				},
			}
			requests := mapFn(t.Context(), svc)
			g.Expect(requests).To(HaveLen(tt.expectRequests))
			if tt.expectRequests > 0 {
				g.Expect(requests[0].Name).To(Equal(tt.incomingName))
				g.Expect(requests[0].Namespace).To(Equal(tt.incomingNS))
			}
		})
	}
}

func TestHCPExternalNames(t *testing.T) {
	tests := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		expected map[string]string
	}{
		{
			name: "When API and OAuth both have Route strategies with hostnames, it should return both",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.example.com"},
							},
						},
						{
							Service: hyperv1.OAuthServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: "oauth.example.com"},
							},
						},
					},
				},
			},
			expected: map[string]string{
				"api":   "api.example.com",
				"oauth": "oauth.example.com",
			},
		},
		{
			name: "When no Route strategies are configured, it should return empty map",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
				},
			},
			expected: map[string]string{},
		},
		{
			name: "When Route strategy has no hostname, it should not include that entry",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: ""},
							},
						},
					},
				},
			},
			expected: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := hcpExternalNames(tt.hcp)
			g.Expect(result).To(Equal(tt.expected))
		})
	}
}

func TestReconcileExternalService(t *testing.T) {
	tests := []struct {
		name           string
		hostName       string
		targetCName    string
		expectedLabels map[string]string
	}{
		{
			name:        "When reconciling an external service, it should set type, labels, annotations, and external name",
			hostName:    "api.example.com",
			targetCName: "vpce-abc.vpce-svc.us-east-1.vpce.amazonaws.com",
			expectedLabels: map[string]string{
				externalPrivateServiceLabel: "true",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
			}
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver-private-external",
					Namespace: "test-ns",
				},
			}

			err := reconcileExternalService(svc, hcp, tt.hostName, tt.targetCName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeExternalName))
			g.Expect(svc.Spec.ExternalName).To(Equal(tt.targetCName))
			g.Expect(svc.Labels[externalPrivateServiceLabel]).To(Equal("true"))
			g.Expect(svc.Annotations[hyperv1.ExternalDNSHostnameAnnotation]).To(Equal(tt.hostName))
			g.Expect(svc.OwnerReferences).To(HaveLen(1))
			g.Expect(svc.OwnerReferences[0].Name).To(Equal("test-hcp"))
		})
	}
}

func TestDeleteEndpointIfWrongService(t *testing.T) {
	tests := []struct {
		name                string
		endpointServiceName string
		expectedServiceName string
		setupEC2Mock        func(*gomock.Controller) *awsapi.MockEC2API
		expectError         bool
	}{
		{
			name:                "When endpoint points to the correct service, it should return nil",
			endpointServiceName: "com.amazonaws.vpce-svc-abc",
			expectedServiceName: "com.amazonaws.vpce-svc-abc",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				return awsapi.NewMockEC2API(mockCtrl)
			},
			expectError: false,
		},
		{
			name:                "When endpoint points to wrong service, it should delete and return error",
			endpointServiceName: "com.amazonaws.vpce-svc-wrong",
			expectedServiceName: "com.amazonaws.vpce-svc-correct",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DeleteVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2v2.DeleteVpcEndpointsOutput{}, nil)
				return m
			},
			expectError: true,
		},
		{
			name:                "When endpoint points to wrong service and delete fails, it should return the delete error",
			endpointServiceName: "com.amazonaws.vpce-svc-wrong",
			expectedServiceName: "com.amazonaws.vpce-svc-correct",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DeleteVpcEndpoints(gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("access denied"))
				return m
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			mockCtrl := gomock.NewController(t)
			mockEC2 := tt.setupEC2Mock(mockCtrl)

			endpoint := ec2types.VpcEndpoint{
				VpcEndpointId: aws.String("vpce-123"),
				ServiceName:   aws.String(tt.endpointServiceName),
			}
			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))
			err := deleteEndpointIfWrongService(ctx, mockEC2, endpoint, tt.expectedServiceName, ctrl.Log.WithName("test"))
			if tt.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
		})
	}
}

func TestModifyEndpointIfNeeded(t *testing.T) {
	tests := []struct {
		name                string
		specSubnetIDs       []string
		endpointSubnetIDs   []string
		specSecurityGroupID string
		endpointGroups      []ec2types.SecurityGroupIdentifier
		setupEC2Mock        func(*gomock.Controller) *awsapi.MockEC2API
		expectError         bool
	}{
		{
			name:                "When subnets and security groups are unchanged, it should not modify",
			specSubnetIDs:       []string{"subnet-1", "subnet-2"},
			endpointSubnetIDs:   []string{"subnet-1", "subnet-2"},
			specSecurityGroupID: "sg-123",
			endpointGroups:      []ec2types.SecurityGroupIdentifier{{GroupId: aws.String("sg-123")}},
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				return awsapi.NewMockEC2API(mockCtrl)
			},
			expectError: false,
		},
		{
			name:                "When subnets have changed, it should call ModifyVpcEndpoint",
			specSubnetIDs:       []string{"subnet-1", "subnet-3"},
			endpointSubnetIDs:   []string{"subnet-1", "subnet-2"},
			specSecurityGroupID: "sg-123",
			endpointGroups:      []ec2types.SecurityGroupIdentifier{{GroupId: aws.String("sg-123")}},
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().ModifyVpcEndpoint(gomock.Any(), gomock.Any()).Return(&ec2v2.ModifyVpcEndpointOutput{}, nil)
				return m
			},
			expectError: false,
		},
		{
			name:                "When security group needs adding, it should call ModifyVpcEndpoint",
			specSubnetIDs:       []string{"subnet-1"},
			endpointSubnetIDs:   []string{"subnet-1"},
			specSecurityGroupID: "sg-new",
			endpointGroups:      []ec2types.SecurityGroupIdentifier{{GroupId: aws.String("sg-old")}},
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().ModifyVpcEndpoint(gomock.Any(), gomock.Any()).Return(&ec2v2.ModifyVpcEndpointOutput{}, nil)
				return m
			},
			expectError: false,
		},
		{
			name:                "When ModifyVpcEndpoint fails, it should return error",
			specSubnetIDs:       []string{"subnet-1", "subnet-3"},
			endpointSubnetIDs:   []string{"subnet-1", "subnet-2"},
			specSecurityGroupID: "sg-123",
			endpointGroups:      []ec2types.SecurityGroupIdentifier{{GroupId: aws.String("sg-123")}},
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().ModifyVpcEndpoint(gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("throttling"))
				return m
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			mockCtrl := gomock.NewController(t)
			mockEC2 := tt.setupEC2Mock(mockCtrl)

			aes := &hyperv1.AWSEndpointService{
				Spec: hyperv1.AWSEndpointServiceSpec{
					SubnetIDs: tt.specSubnetIDs,
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					SecurityGroupID: tt.specSecurityGroupID,
				},
			}

			endpoint := ec2types.VpcEndpoint{
				SubnetIds: tt.endpointSubnetIDs,
				Groups:    tt.endpointGroups,
			}

			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))
			err := modifyEndpointIfNeeded(ctx, mockEC2, aes, endpoint, "vpce-123", ctrl.Log.WithName("test"))
			if tt.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
		})
	}
}

func TestReconcileExistingEndpoint(t *testing.T) {
	tests := []struct {
		name             string
		endpointID       string
		setupEC2Mock     func(*gomock.Controller) *awsapi.MockEC2API
		expectError      bool
		expectEndpointID string
	}{
		{
			name:       "When DescribeVpcEndpoints returns empty results, it should reset EndpointID and return error",
			endpointID: "vpce-123",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeVpcEndpointsOutput{
					VpcEndpoints: []ec2types.VpcEndpoint{},
				}, nil)
				return m
			},
			expectError:      true,
			expectEndpointID: "",
		},
		{
			name:       "When DescribeVpcEndpoints returns NotFound API error, it should reset EndpointID and return error",
			endpointID: "vpce-gone",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(nil, &smithy.GenericAPIError{Code: "InvalidVpcEndpointId.NotFound", Message: "not found"})
				return m
			},
			expectError:      true,
			expectEndpointID: "",
		},
		{
			name:       "When endpoint exists and matches service, it should return the endpoint ID",
			endpointID: "vpce-active",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeVpcEndpointsOutput{
					VpcEndpoints: []ec2types.VpcEndpoint{
						{
							VpcEndpointId: aws.String("vpce-active"),
							ServiceName:   aws.String("com.amazonaws.vpce-svc-test"),
							SubnetIds:     []string{"subnet-1"},
							Groups:        []ec2types.SecurityGroupIdentifier{{GroupId: aws.String("sg-test")}},
						},
					},
				}, nil)
				return m
			},
			expectError:      false,
			expectEndpointID: "vpce-active",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			mockCtrl := gomock.NewController(t)
			mockEC2 := tt.setupEC2Mock(mockCtrl)

			awsEndpointService := &hyperv1.AWSEndpointService{
				Status: hyperv1.AWSEndpointServiceStatus{
					EndpointID:          tt.endpointID,
					EndpointServiceName: "com.amazonaws.vpce-svc-test",
					SecurityGroupID:     "sg-test",
				},
				Spec: hyperv1.AWSEndpointServiceSpec{
					SubnetIDs: []string{"subnet-1"},
				},
			}

			r := &AWSEndpointServiceReconciler{}
			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))
			resultID, _, err := r.reconcileExistingEndpoint(ctx, mockEC2, awsEndpointService, tt.endpointID, ctrl.Log.WithName("test"))
			if tt.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(resultID).To(Equal(tt.expectEndpointID))
			g.Expect(awsEndpointService.Status.EndpointID).To(Equal(tt.expectEndpointID))
		})
	}
}

// testReconcileDeletionSharedVPC documents the remaining SharedVPC leak scenario.
//
// In SharedVPC clusters, the clientBuilder needs role ARNs from the HostedControlPlane
// (hcp.Spec.Platform.AWS.SharedVPC.RolesRef) to assume cross-account roles for EC2
// and Route53 operations. These ARNs are only stored in-memory in the clientBuilder
// after initializeWithHCP is called.
//
// The deletion path now attempts best-effort initialization by listing HCPs in the
// namespace. However, when the operator restarts during deletion and the HCP has
// already been deleted:
//   - The best-effort List finds no HCP, so initializeWithHCP is not called
//   - getClients fails with "clients not initialized"
//   - The fix preserves the finalizer, but retries will never succeed
//   - After 10 minutes, the hypershift-operator force-removes the CPO finalizer,
//     orphaning the security group, VPC endpoint, and DNS records
//
// A proper fix requires persisting the SharedVPC role ARNs in the AWSEndpointService
// status so the deletion path can authenticate independently of the HCP.
func testReconcileDeletionSharedVPC(t *testing.T) {
	now := metav1.NewTime(time.Now())

	testCases := []struct {
		name                string
		hasHCP              bool
		setupMocks          func(ctrl *gomock.Controller) *MockawsClientProvider
		expectError         bool
		expectErrorContains string
		expectFinalizer     bool
	}{
		{
			// This is the core SharedVPC leak scenario: operator restarted, HCP already
			// deleted, role ARNs lost. The controller errors on every retry because it
			// cannot initialize clients without the HCP. After the 10-minute grace period
			// the hypershift-operator will force-remove the finalizer, leaking resources.
			name:   "When SharedVPC operator restarts with no HCP, it should return error and preserve finalizer",
			hasHCP: false,
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				// No HCP found → no initializeWithHCP call.
				// getClients returns "clients not initialized" to simulate uninitialized state.
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(nil, nil, fmt.Errorf("clients not initialized"))
				return mockBuilder
			},
			expectError:         true,
			expectErrorContains: "clients not initialized",
			expectFinalizer:     true,
		},
		{
			// This scenario shows what happens if the clientBuilder is re-initialized
			// without the SharedVPC role ARNs (e.g. a naive fix that initializes without
			// the HCP). getClients proceeds past the "not initialized" check but creates
			// clients with default pod credentials instead of assuming the cross-account
			// SharedVPC roles. In production the subsequent delete calls would fail with
			// AccessDenied because the security group and VPC endpoint live in a
			// different AWS account — a mocked error simulates this deterministically.
			name:   "When SharedVPC client is initialized without role ARNs, it should fail to create AWS session",
			hasHCP: false,
			setupMocks: func(mockCtrl *gomock.Controller) *MockawsClientProvider {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				// No HCP → no initializeWithHCP call.
				// getClients returns a deterministic session-creation failure, simulating
				// what would happen when SharedVPC role ARNs are missing after an HCP deletion.
				mockBuilder.EXPECT().getClients(gomock.Any()).Return(nil, nil, fmt.Errorf("failed to create AWS session: no region configured"))
				return mockBuilder
			},
			expectError:         true,
			expectErrorContains: "failed to",
			expectFinalizer:     true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			mockCtrl := gomock.NewController(t)
			mockBuilder := tc.setupMocks(mockCtrl)

			scheme := runtime.NewScheme()
			_ = hyperv1.AddToScheme(scheme)

			awsEndpointService := &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "private-router",
					Namespace:         "clusters-sharedvpc",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizer},
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					SecurityGroupID: "sg-shared-12345",
					EndpointID:      "vpce-shared-12345",
					DNSNames:        []string{"api.example.com"},
					DNSZoneID:       "Z1234567890",
				},
			}

			objects := []crclient.Object{awsEndpointService}
			if tc.hasHCP {
				hcp := &hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-hcp",
						Namespace: "clusters-sharedvpc",
					},
					Spec: hyperv1.HostedControlPlaneSpec{
						Platform: hyperv1.PlatformSpec{
							AWS: &hyperv1.AWSPlatformSpec{
								SharedVPC: &hyperv1.AWSSharedVPC{
									RolesRef: hyperv1.AWSSharedVPCRolesRef{
										ControlPlaneARN: "arn:aws:iam::123456789012:role/shared-vpc-endpoint-role",
										IngressARN:      "arn:aws:iam::123456789012:role/shared-vpc-route53-role",
									},
								},
							},
						},
					},
				}
				objects = append(objects, hcp)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			reconciler := &AWSEndpointServiceReconciler{
				Client:           fakeClient,
				awsClientBuilder: mockBuilder,
			}

			ctx := ctrl.LoggerInto(context.Background(), ctrl.Log.WithName("test"))
			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      "private-router",
					Namespace: "clusters-sharedvpc",
				},
			}

			_, err := reconciler.Reconcile(ctx, req)

			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				if tc.expectErrorContains != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.expectErrorContains))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			// Verify finalizer state
			updatedService := &hyperv1.AWSEndpointService{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "private-router",
				Namespace: "clusters-sharedvpc",
			}, updatedService)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(controllerutil.ContainsFinalizer(updatedService, finalizer)).To(Equal(tc.expectFinalizer))
		})
	}
}

func TestExtractNLBName(t *testing.T) {
	testCases := []struct {
		name     string
		hostname string
		expected string
	}{
		{
			name:     "When standard NLB hostname, it should extract name without hyphens",
			hostname: "a1b2c3d4e5f6g7-1234567890abcdef.elb.us-east-1.amazonaws.com",
			expected: "a1b2c3d4e5f6g7",
		},
		{
			name:     "When EKS Auto Mode NLB hostname, it should extract full name with hyphens",
			hostname: "k8s-clusters-kubeapis-db6fee3a62-8008741421d14306.elb.us-east-1.amazonaws.com",
			expected: "k8s-clusters-kubeapis-db6fee3a62",
		},
		{
			name:     "When hostname has no hyphens, it should return the first label as-is",
			hostname: "somename.elb.us-east-1.amazonaws.com",
			expected: "somename",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(extractNLBName(tc.hostname)).To(Equal(tc.expected))
		})
	}
}

func TestReconcileEndpointDNSRecords(t *testing.T) {
	testCases := []struct {
		name                   string
		awsEndpointSvc         *hyperv1.AWSEndpointService
		hcp                    *hyperv1.HostedControlPlane
		setupMocks             func(*gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API)
		expectedZoneID         string
		expectError            bool
		expectFQDNCount        int
		expectDNSZoneIDCleared bool
	}{
		{
			name: "When in-memory cache is populated, it should create records",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver-private",
					Namespace: "clusters-test",
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					DNSZoneID: "Z1234567890",
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "clusters-test",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("Z1234567890")

				mockRoute53.EXPECT().ChangeResourceRecordSets(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, input *route53sdk.ChangeResourceRecordSetsInput, _ ...func(*route53sdk.Options)) (*route53sdk.ChangeResourceRecordSetsOutput, error) {
						if aws.ToString(input.HostedZoneId) != "Z1234567890" {
							return nil, fmt.Errorf("unexpected zone ID: %s", aws.ToString(input.HostedZoneId))
						}
						return &route53sdk.ChangeResourceRecordSetsOutput{}, nil
					})

				return mockBuilder, mockRoute53
			},
			expectedZoneID:  "Z1234567890",
			expectError:     false,
			expectFQDNCount: 1,
		},
		{
			name: "When cache and status are empty, it should look up by name and error if not found",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver-private",
					Namespace: "clusters-test",
				},
				Status: hyperv1.AWSEndpointServiceStatus{},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "clusters-test",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("")
				mockRoute53.EXPECT().ListHostedZones(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.ListHostedZonesOutput{}, nil)

				return mockBuilder, mockRoute53
			},
			expectError: true,
		},
		{
			name: "When CreateRecord fails with throttle, it should return error",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver-private",
					Namespace: "clusters-test",
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					DNSZoneID: "Z1234567890",
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "clusters-test",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("Z1234567890")

				mockRoute53.EXPECT().ChangeResourceRecordSets(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil, &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})

				return mockBuilder, mockRoute53
			},
			expectError: true,
		},
		{
			name: "When CreateRecord fails with NoSuchHostedZone, it should clear both caches",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver-private",
					Namespace: "clusters-test",
				},
				Status: hyperv1.AWSEndpointServiceStatus{
					DNSZoneID: "ZSTALE",
				},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "clusters-test",
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("ZSTALE")
				mockBuilder.EXPECT().setLocalHostedZoneID("")

				mockRoute53.EXPECT().ChangeResourceRecordSets(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil, &route53types.NoSuchHostedZone{Message: aws.String("Hosted zone ZSTALE not found")})

				return mockBuilder, mockRoute53
			},
			expectError:            true,
			expectDNSZoneIDCleared: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			mockCtrl := gomock.NewController(t)
			mockBuilder, mockRoute53 := tc.setupMocks(mockCtrl)

			reconciler := &AWSEndpointServiceReconciler{
				awsClientBuilder: mockBuilder,
			}

			ctx := ctrl.LoggerInto(context.Background(), ctrl.Log.WithName("test"))
			endpointDNSEntries := []ec2types.DnsEntry{
				{DnsName: aws.String("vpce-abc.vpce-svc.us-east-1.vpce.amazonaws.com")},
			}

			fqdns, zoneID, err := reconciler.reconcileEndpointDNSRecords(ctx, mockRoute53, tc.awsEndpointSvc, tc.hcp, endpointDNSEntries, ctrl.Log.WithName("test"))

			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(zoneID).To(Equal(tc.expectedZoneID))
				g.Expect(fqdns).To(HaveLen(tc.expectFQDNCount))
			}
			if tc.expectDNSZoneIDCleared {
				g.Expect(tc.awsEndpointSvc.Status.DNSZoneID).To(BeEmpty())
			}
		})
	}
}

func TestEnsureLocalZone(t *testing.T) {
	testCases := []struct {
		name              string
		awsEndpointSvc    *hyperv1.AWSEndpointService
		hcp               *hyperv1.HostedControlPlane
		setupMocks        func(*gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API)
		expectError       bool
		expectedDNSZoneID string
	}{
		{
			name: "When cache has valid zone, GetHostedZone verifies and returns",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver-private", Namespace: "clusters-test"},
				Status:     hyperv1.AWSEndpointServiceStatus{DNSZoneID: "ZCACHED"},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "clusters-test"},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("ZCACHED")
				mockRoute53.EXPECT().GetHostedZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.GetHostedZoneOutput{}, nil)
				mockBuilder.EXPECT().setLocalHostedZoneID("ZCACHED")

				return mockBuilder, mockRoute53
			},
			expectedDNSZoneID: "ZCACHED",
		},
		{
			name: "When cache is empty but status has valid zone, GetHostedZone verifies and caches",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver-private", Namespace: "clusters-test"},
				Status:     hyperv1.AWSEndpointServiceStatus{DNSZoneID: "ZFROMSTATUS"},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "clusters-test"},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("")
				mockRoute53.EXPECT().GetHostedZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.GetHostedZoneOutput{}, nil)
				mockBuilder.EXPECT().setLocalHostedZoneID("ZFROMSTATUS")

				return mockBuilder, mockRoute53
			},
			expectedDNSZoneID: "ZFROMSTATUS",
		},
		{
			name: "When cached zone is deleted externally, it should clear and re-lookup",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver-private", Namespace: "clusters-test"},
				Status:     hyperv1.AWSEndpointServiceStatus{DNSZoneID: "ZSTALE"},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "clusters-test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{
							Region:              "us-east-1",
							CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{VPC: "vpc-123"},
						},
					},
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("ZSTALE")
				mockRoute53.EXPECT().GetHostedZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					nil, &route53types.NoSuchHostedZone{Message: aws.String("not found")})
				mockBuilder.EXPECT().setLocalHostedZoneID("")
				// lookupZoneID finds the zone re-created with a new ID
				mockRoute53.EXPECT().ListHostedZones(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.ListHostedZonesOutput{
						HostedZones: []route53types.HostedZone{
							{
								Id:     aws.String("/hostedzone/ZNEW"),
								Name:   aws.String("test-hcp.hypershift.local."),
								Config: &route53types.HostedZoneConfig{PrivateZone: true},
							},
						},
					}, nil)
				// Only adopted because it is associated with the cluster VPC.
				mockRoute53.EXPECT().GetHostedZone(gomock.Any(), &route53sdk.GetHostedZoneInput{Id: aws.String("ZNEW")}, gomock.Any()).Return(
					&route53sdk.GetHostedZoneOutput{
						VPCs: []route53types.VPC{{VPCId: aws.String("vpc-123"), VPCRegion: route53types.VPCRegion("us-east-1")}},
					}, nil)
				mockBuilder.EXPECT().setLocalHostedZoneID("ZNEW")

				return mockBuilder, mockRoute53
			},
			expectedDNSZoneID: "ZNEW",
		},
		{
			name: "When both empty and lookup finds zone, it should cache it",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver-private", Namespace: "clusters-test"},
				Status:     hyperv1.AWSEndpointServiceStatus{},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "clusters-test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{
							Region:              "us-east-1",
							CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{VPC: "vpc-123"},
						},
					},
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("")
				mockRoute53.EXPECT().ListHostedZones(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.ListHostedZonesOutput{
						HostedZones: []route53types.HostedZone{
							{
								Id:     aws.String("/hostedzone/ZFOUND"),
								Name:   aws.String("test-hcp.hypershift.local."),
								Config: &route53types.HostedZoneConfig{PrivateZone: true},
							},
						},
					}, nil)
				// Only adopted because it is associated with the cluster VPC.
				mockRoute53.EXPECT().GetHostedZone(gomock.Any(), &route53sdk.GetHostedZoneInput{Id: aws.String("ZFOUND")}, gomock.Any()).Return(
					&route53sdk.GetHostedZoneOutput{
						VPCs: []route53types.VPC{{VPCId: aws.String("vpc-123"), VPCRegion: route53types.VPCRegion("us-east-1")}},
					}, nil)
				mockBuilder.EXPECT().setLocalHostedZoneID("ZFOUND")

				return mockBuilder, mockRoute53
			},
			expectedDNSZoneID: "ZFOUND",
		},
		{
			name: "When both empty and lookup fails with managedDNS, it should create zone",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver-private", Namespace: "clusters-test"},
				Status:     hyperv1.AWSEndpointServiceStatus{},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "clusters-test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID: "infra-123",
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{
							Region:              "us-east-1",
							CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{VPC: "vpc-123"},
							ManagedDNS:          hyperv1.AWSManagedDNSSpec{IngressDomainPrefix: "in"},
						},
					},
				},
			},
			setupMocks: func(mockCtrl *gomock.Controller) (*MockawsClientProvider, *awsapi.MockROUTE53API) {
				mockBuilder := NewMockawsClientProvider(mockCtrl)
				mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)

				mockBuilder.EXPECT().getLocalHostedZoneID().Return("")
				// CreatePrivateHostedZone: lookup finds nothing
				mockRoute53.EXPECT().ListHostedZones(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.ListHostedZonesOutput{}, nil)
				// CreatePrivateHostedZone: creates successfully
				mockRoute53.EXPECT().CreateHostedZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.CreateHostedZoneOutput{
						HostedZone: &route53types.HostedZone{Id: aws.String("/hostedzone/ZCREATED")},
					}, nil)
				mockBuilder.EXPECT().setLocalHostedZoneID("ZCREATED")

				return mockBuilder, mockRoute53
			},
			expectedDNSZoneID: "ZCREATED",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			mockCtrl := gomock.NewController(t)
			mockBuilder, mockRoute53 := tc.setupMocks(mockCtrl)

			reconciler := &AWSEndpointServiceReconciler{
				awsClientBuilder: mockBuilder,
			}

			ctx := ctrl.LoggerInto(context.Background(), ctrl.Log.WithName("test"))
			err := reconciler.ensureLocalZone(ctx, mockRoute53, tc.awsEndpointSvc, tc.hcp, ctrl.Log.WithName("test"))

			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(tc.awsEndpointSvc.Status.DNSZoneID).To(Equal(tc.expectedDNSZoneID))
			}
		})
	}
}

func TestManagedIngressBaseDomain(t *testing.T) {
	tests := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		expected string
	}{
		{
			name: "When BaseDomainPrefix is nil, it should use HCP name as prefix",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "my-cluster"},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain: "example.com",
					},
				},
			},
			expected: "my-cluster.example.com",
		},
		{
			name: "When BaseDomainPrefix is set, it should use that prefix",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "my-cluster"},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:       "example.com",
						BaseDomainPrefix: strPtr("a1b2c3"),
					},
				},
			},
			expected: "a1b2c3.example.com",
		},
		{
			name: "When BaseDomainPrefix is empty string, it should return just BaseDomain",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "my-cluster"},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:       "example.com",
						BaseDomainPrefix: strPtr(""),
					},
				},
			},
			expected: "example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(globalconfig.BaseDomain(tt.hcp)).To(Equal(tt.expected))
		})
	}
}

func strPtr(s string) *string {
	return &s
}

// TestDeleteLocalZoneCleanup covers deletion of the hypershift.local private zone
// during teardown. Ownership is read from the live HCP via managesLocalZone: the
// zone is deleted only for a managed-DNS, non-shared-VPC cluster, using the zone
// ID from the builder cache (falling back to Status.DNSZoneID). When the HCP is
// gone (nil) or the cluster does not manage the zone, cleanup is a no-op.
func TestDeleteLocalZoneCleanup(t *testing.T) {
	managedHCP := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "clusters-test"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				AWS: &hyperv1.AWSPlatformSpec{ManagedDNS: hyperv1.AWSManagedDNSSpec{IngressDomainPrefix: "in"}},
			},
		},
	}

	tests := []struct {
		name           string
		awsEndpointSvc *hyperv1.AWSEndpointService
		hcp            *hyperv1.HostedControlPlane
		setupMock      func(*awsapi.MockROUTE53API)
	}{
		{
			name: "When the HCP is gone, it should be a no-op",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "private-router", Namespace: "clusters-test"},
				Status:     hyperv1.AWSEndpointServiceStatus{DNSZoneID: "ZLOCAL"},
			},
			hcp:       nil,
			setupMock: func(m *awsapi.MockROUTE53API) {},
		},
		{
			name: "When the cluster does not manage the local zone, it should be a no-op",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "private-router", Namespace: "clusters-test"},
				Status:     hyperv1.AWSEndpointServiceStatus{DNSZoneID: "ZLOCAL"},
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "clusters-test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{AWS: &hyperv1.AWSPlatformSpec{}},
				},
			},
			setupMock: func(m *awsapi.MockROUTE53API) {},
		},
		{
			name: "When the cluster manages the local zone, it should delete it using DNSZoneID",
			awsEndpointSvc: &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "private-router", Namespace: "clusters-test"},
				Status:     hyperv1.AWSEndpointServiceStatus{DNSZoneID: "ZLOCAL"},
			},
			hcp: managedHCP,
			setupMock: func(m *awsapi.MockROUTE53API) {
				m.EXPECT().ListResourceRecordSets(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.ListResourceRecordSetsOutput{ResourceRecordSets: []route53types.ResourceRecordSet{}}, nil,
				)
				m.EXPECT().DeleteHostedZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&route53sdk.DeleteHostedZoneOutput{}, nil,
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			mockCtrl := gomock.NewController(t)
			mockRoute53 := awsapi.NewMockROUTE53API(mockCtrl)
			mockEC2 := awsapi.NewMockEC2API(mockCtrl)
			tt.setupMock(mockRoute53)

			// A real clientBuilder starts with a cold cache, so the delete path
			// falls back to Status.DNSZoneID and clears the cache afterward.
			r := &AWSEndpointServiceReconciler{
				Client:           fake.NewClientBuilder().Build(),
				awsClientBuilder: &clientBuilder{},
			}
			ctx := ctrl.LoggerInto(context.Background(), ctrl.Log.WithName("test"))

			completed, err := r.delete(ctx, tt.awsEndpointSvc, tt.hcp, mockEC2, mockRoute53)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(completed).To(BeTrue())
			// The cached zone ID is cleared once the zone is deleted so retries are no-ops.
			g.Expect(r.awsClientBuilder.getLocalHostedZoneID()).To(BeEmpty())
		})
	}
}

func TestIsAWSThrottleError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "When error code is Throttling, it should be detected",
			err:      &testAPIError{code: "Throttling"},
			expected: true,
		},
		{
			name:     "When error code is ThrottlingException, it should be detected",
			err:      &testAPIError{code: "ThrottlingException"},
			expected: true,
		},
		{
			name:     "When error code is RequestLimitExceeded, it should be detected",
			err:      &testAPIError{code: "RequestLimitExceeded"},
			expected: true,
		},
		{
			name:     "When error code is TooManyRequestsException, it should be detected",
			err:      &testAPIError{code: "TooManyRequestsException"},
			expected: true,
		},
		{
			name:     "When error code is non-throttle AWS error, it should not be detected",
			err:      &testAPIError{code: "NoSuchHostedZone"},
			expected: false,
		},
		{
			name:     "When error is not an AWS error, it should not be detected",
			err:      errors.New("network error"),
			expected: false,
		},
		{
			name:     "When error is nil, it should not be detected",
			err:      nil,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isAWSThrottleError(tt.err)
			if result != tt.expected {
				t.Errorf("isAWSThrottleError() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestAWSEndpointServiceReconciler_Reconcile(t *testing.T) {
	const (
		namespace           = "clusters-example"
		endpointServiceName = "com.amazonaws.vpce.us-east-1.vpce-svc-0123456789abcdef0"
		endpointID          = "vpce-0a1b2c3d4e5f60718"
		securityGroupID     = "sg-0123456789abcdef0"
		subnetID            = "subnet-0123456789abcdef0"
		zoneID              = "Z0123456789ABCDEFGHIJ"
		endpointDNSName     = "vpce-0a1b2c3d4e5f60718-abcdefgh.vpce-svc-0123456789abcdef0.us-east-1.vpce.amazonaws.com"
		apiHostname         = "api.example.hypershift.example.com"
		oauthHostname       = "oauth.example.hypershift.example.com"
		notReadyMessage     = "VPC endpoint has no DNS entries yet"
	)
	endpointDNSEntries := []ec2types.DnsEntry{{DnsName: aws.String(endpointDNSName)}}
	recordFQDNs := []string{"api.example.hypershift.local", "*.apps.example.hypershift.local"}

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: namespace},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "example-x7k2p",
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					Region:         "us-east-1",
					EndpointAccess: hyperv1.Private,
					CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
						VPC:    "vpc-0123456789abcdef0",
						Subnet: &hyperv1.AWSResourceReference{ID: aws.String(subnetID)},
					},
				},
			},
			Networking: hyperv1.ClusterNetworking{
				MachineNetwork: []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.0.0.0/16")}},
			},
			Services: []hyperv1.ServicePublishingStrategyMapping{
				{
					Service:                   hyperv1.APIServer,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route, Route: &hyperv1.RoutePublishingStrategy{Hostname: apiHostname}},
				},
				{
					Service:                   hyperv1.OAuthServer,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route, Route: &hyperv1.RoutePublishingStrategy{Hostname: oauthHostname}},
				},
			},
		},
	}

	type recordWrite struct {
		zoneID, name, value string
		recordType          route53types.RRType
	}
	type reconcileMocks struct {
		builder *MockawsClientProvider
		ec2     *awsapi.MockEC2API
		route53 *awsapi.MockROUTE53API
		records []recordWrite
	}

	// expectAWSSetup registers the calls every reconcile makes before it looks up the VPC endpoint.
	expectAWSSetup := func(m *reconcileMocks) {
		m.builder.EXPECT().initializeWithHCP(gomock.Any(), gomock.Any())
		m.builder.EXPECT().getClients(gomock.Any()).Return(m.ec2, m.route53, nil)
		m.ec2.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeSecurityGroupsOutput{
			SecurityGroups: []ec2types.SecurityGroup{{
				GroupId:       aws.String(securityGroupID),
				IpPermissions: supportawsutil.VPCEndpointSecurityGroupRules([]string{"10.0.0.0/16"}, 443),
			}},
		}, nil)
	}
	// expectExistingEndpoint reports the endpoint recorded in status with the given DNS entries.
	expectExistingEndpoint := func(m *reconcileMocks, dnsEntries []ec2types.DnsEntry) {
		m.ec2.EXPECT().DescribeVpcEndpoints(gomock.Any(), &ec2v2.DescribeVpcEndpointsInput{VpcEndpointIds: []string{endpointID}}).Return(&ec2v2.DescribeVpcEndpointsOutput{
			VpcEndpoints: []ec2types.VpcEndpoint{{
				VpcEndpointId: aws.String(endpointID),
				ServiceName:   aws.String(endpointServiceName),
				SubnetIds:     []string{subnetID},
				Groups:        []ec2types.SecurityGroupIdentifier{{GroupId: aws.String(securityGroupID)}},
				DnsEntries:    dnsEntries,
			}},
		}, nil)
	}
	// expectRecordWrites captures every Route53 record write and answers each one with err.
	expectRecordWrites := func(m *reconcileMocks, err error) {
		m.builder.EXPECT().getLocalHostedZoneID().Return(zoneID)
		m.route53.EXPECT().ChangeResourceRecordSets(gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
			func(_ context.Context, in *route53sdk.ChangeResourceRecordSetsInput, _ ...func(*route53sdk.Options)) (*route53sdk.ChangeResourceRecordSetsOutput, error) {
				for _, change := range in.ChangeBatch.Changes {
					set := change.ResourceRecordSet
					m.records = append(m.records, recordWrite{
						zoneID:     aws.ToString(in.HostedZoneId),
						name:       aws.ToString(set.Name),
						value:      aws.ToString(set.ResourceRecords[0].Value),
						recordType: set.Type,
					})
				}
				return &route53sdk.ChangeResourceRecordSetsOutput{}, err
			})
	}

	type reconcileStep struct {
		setup       func(m *reconcileMocks)
		wantResult  ctrl.Result
		wantErr     bool
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage gomegatypes.GomegaMatcher
		// wantRecords lists the record names written to Route53, in order.
		wantRecords []string
		// wantDNSStatus expects status.dnsNames and status.dnsZoneID to describe the written records.
		wantDNSStatus bool
		// wantExternalNameServices expects the api and oauth ExternalName services to point at the endpoint.
		wantExternalNameServices bool
	}

	testCases := []struct {
		name               string
		endpointID         string
		conditions         []metav1.Condition
		failServiceCreates bool
		steps              []reconcileStep
	}{
		{
			name:       "When the VPC endpoint has no DNS entries yet, it should report AWSEndpointAvailable False until the records and ExternalName services are reconciled",
			endpointID: endpointID,
			// A condition left True by an earlier reconcile must not survive while DNS entries are missing.
			conditions: []metav1.Condition{{
				Type:               string(hyperv1.AWSEndpointAvailable),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.AWSSuccessReason,
				LastTransitionTime: metav1.NewTime(time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)),
			}},
			steps: []reconcileStep{
				{
					setup: func(m *reconcileMocks) {
						expectAWSSetup(m)
						expectExistingEndpoint(m, nil)
					},
					wantResult:  ctrl.Result{RequeueAfter: 5 * time.Second},
					wantStatus:  metav1.ConditionFalse,
					wantReason:  hyperv1.AWSErrorReason,
					wantMessage: Equal(notReadyMessage),
				},
				{
					setup: func(m *reconcileMocks) {
						expectAWSSetup(m)
						expectExistingEndpoint(m, endpointDNSEntries)
						expectRecordWrites(m, nil)
					},
					wantResult:               ctrl.Result{RequeueAfter: 5 * time.Minute},
					wantStatus:               metav1.ConditionTrue,
					wantReason:               hyperv1.AWSSuccessReason,
					wantMessage:              BeEmpty(),
					wantRecords:              recordFQDNs,
					wantDNSStatus:            true,
					wantExternalNameServices: true,
				},
			},
		},
		{
			name: "When a newly created VPC endpoint has no DNS entries yet, it should persist the endpoint ID with AWSEndpointAvailable False",
			steps: []reconcileStep{{
				setup: func(m *reconcileMocks) {
					expectAWSSetup(m)
					m.ec2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2v2.DescribeVpcEndpointsOutput{}, nil)
					m.ec2.EXPECT().CreateVpcEndpoint(gomock.Any(), gomock.Any()).Return(&ec2v2.CreateVpcEndpointOutput{
						VpcEndpoint: &ec2types.VpcEndpoint{VpcEndpointId: aws.String(endpointID)},
					}, nil)
				},
				wantResult:  ctrl.Result{RequeueAfter: 5 * time.Second},
				wantStatus:  metav1.ConditionFalse,
				wantReason:  hyperv1.AWSErrorReason,
				wantMessage: Equal(notReadyMessage),
			}},
		},
		{
			name:       "When a Route53 record write fails, it should set AWSEndpointAvailable False and return the error",
			endpointID: endpointID,
			steps: []reconcileStep{{
				setup: func(m *reconcileMocks) {
					expectAWSSetup(m)
					expectExistingEndpoint(m, endpointDNSEntries)
					expectRecordWrites(m, &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized to change resource record sets"})
				},
				wantErr:     true,
				wantStatus:  metav1.ConditionFalse,
				wantReason:  hyperv1.AWSErrorReason,
				wantMessage: ContainSubstring("AccessDenied"),
				wantRecords: recordFQDNs[:1],
			}},
		},
		{
			name:       "When Route53 throttles a record write, it should set AWSEndpointAvailable False and requeue after the throttle delay",
			endpointID: endpointID,
			steps: []reconcileStep{{
				setup: func(m *reconcileMocks) {
					expectAWSSetup(m)
					expectExistingEndpoint(m, endpointDNSEntries)
					expectRecordWrites(m, &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})
				},
				wantResult:  ctrl.Result{RequeueAfter: 2 * time.Minute},
				wantStatus:  metav1.ConditionFalse,
				wantReason:  hyperv1.AWSErrorReason,
				wantMessage: ContainSubstring("Throttling"),
				wantRecords: recordFQDNs[:1],
			}},
		},
		{
			name:               "When creating an ExternalName service fails, it should set AWSEndpointAvailable False and return the error",
			endpointID:         endpointID,
			failServiceCreates: true,
			steps: []reconcileStep{{
				setup: func(m *reconcileMocks) {
					expectAWSSetup(m)
					expectExistingEndpoint(m, endpointDNSEntries)
					expectRecordWrites(m, nil)
				},
				wantErr:       true,
				wantStatus:    metav1.ConditionFalse,
				wantReason:    hyperv1.AWSErrorReason,
				wantMessage:   ContainSubstring("failed to create external services for private endpoints"),
				wantRecords:   recordFQDNs,
				wantDNSStatus: true,
			}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			mockCtrl := gomock.NewController(t)
			m := &reconcileMocks{
				builder: NewMockawsClientProvider(mockCtrl),
				ec2:     awsapi.NewMockEC2API(mockCtrl),
				route53: awsapi.NewMockROUTE53API(mockCtrl),
			}

			scheme := runtime.NewScheme()
			g.Expect(hyperv1.AddToScheme(scheme)).To(Succeed())
			g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
			awsEndpointService := &hyperv1.AWSEndpointService{
				ObjectMeta: metav1.ObjectMeta{Name: "private-router", Namespace: namespace, Finalizers: []string{finalizer}},
				Spec:       hyperv1.AWSEndpointServiceSpec{SubnetIDs: []string{subnetID}},
				Status: hyperv1.AWSEndpointServiceStatus{
					EndpointServiceName: endpointServiceName,
					EndpointID:          tc.endpointID,
					SecurityGroupID:     securityGroupID,
					Conditions:          tc.conditions,
				},
			}
			var funcs interceptor.Funcs
			if tc.failServiceCreates {
				funcs.Create = func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.CreateOption) error {
					if _, ok := obj.(*corev1.Service); ok {
						return errors.New("service creation rejected")
					}
					return c.Create(ctx, obj, opts...)
				}
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(hcp.DeepCopy(), awsEndpointService).
				WithStatusSubresource(&hyperv1.AWSEndpointService{}).
				WithInterceptorFuncs(funcs).
				Build()
			reconciler := &AWSEndpointServiceReconciler{
				Client:                 fakeClient,
				CreateOrUpdateProvider: upsert.New(false),
				awsClientBuilder:       m.builder,
			}
			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))
			key := crclient.ObjectKeyFromObject(awsEndpointService)

			for i, step := range tc.steps {
				m.records = nil
				step.setup(m)

				result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				if step.wantErr {
					g.Expect(err).To(HaveOccurred(), "step %d", i)
				} else {
					g.Expect(err).ToNot(HaveOccurred(), "step %d", i)
				}

				got := &hyperv1.AWSEndpointService{}
				g.Expect(fakeClient.Get(ctx, key, got)).To(Succeed())
				condition := meta.FindStatusCondition(got.Status.Conditions, string(hyperv1.AWSEndpointAvailable))
				g.Expect(condition).ToNot(BeNil(), "step %d", i)
				g.Expect(condition.Status).To(Equal(step.wantStatus), "step %d: reason %q, message %q", i, condition.Reason, condition.Message)
				g.Expect(condition.Reason).To(Equal(step.wantReason), "step %d", i)
				g.Expect(condition.Message).To(step.wantMessage, "step %d", i)
				g.Expect(result).To(Equal(step.wantResult), "step %d", i)
				g.Expect(got.Status.EndpointID).To(Equal(endpointID), "step %d", i)

				var wantRecords []recordWrite
				for _, name := range step.wantRecords {
					wantRecords = append(wantRecords, recordWrite{zoneID: zoneID, name: name, value: endpointDNSName, recordType: route53types.RRTypeCname})
				}
				g.Expect(m.records).To(Equal(wantRecords), "step %d", i)

				if step.wantDNSStatus {
					g.Expect(got.Status.DNSNames).To(Equal(recordFQDNs), "step %d", i)
					g.Expect(got.Status.DNSZoneID).To(Equal(zoneID), "step %d", i)
				} else {
					g.Expect(got.Status.DNSNames).To(BeEmpty(), "step %d", i)
					g.Expect(got.Status.DNSZoneID).To(BeEmpty(), "step %d", i)
				}

				services := &corev1.ServiceList{}
				g.Expect(fakeClient.List(ctx, services, crclient.InNamespace(namespace), crclient.HasLabels{externalPrivateServiceLabel})).To(Succeed())
				if !step.wantExternalNameServices {
					g.Expect(services.Items).To(BeEmpty(), "step %d", i)
					continue
				}
				g.Expect(services.Items).To(HaveLen(2), "step %d", i)
				var hostnames []string
				for _, svc := range services.Items {
					g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeExternalName), "step %d", i)
					g.Expect(svc.Spec.ExternalName).To(Equal(endpointDNSName), "step %d", i)
					hostnames = append(hostnames, svc.Annotations[hyperv1.ExternalDNSHostnameAnnotation])
				}
				g.Expect(hostnames).To(ConsistOf(apiHostname, oauthHostname), "step %d", i)
			}
		})
	}

	t.Run("When the AWSEndpointService is being deleted, it should clean up AWS resources before removing the finalizer", testReconcileDeletion)
	t.Run("When the controller restarts during deletion without a HostedControlPlane, it should preserve the finalizer", testReconcileDeletionAfterControllerRestart)
	t.Run("When a SharedVPC AWSEndpointService is deleted without its role ARNs, it should preserve the finalizer", testReconcileDeletionSharedVPC)
}
