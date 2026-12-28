package aws

import (
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/instancetype"
	"github.com/openshift/hypershift/support/awsapi"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"go.uber.org/mock/gomock"
)

// makeInstanceTypeInfo creates an ec2types.InstanceTypeInfo for testing.
func makeInstanceTypeInfo(name, arch string, vcpu int32, memoryMb int64, gpuCount int32) ec2types.InstanceTypeInfo {
	info := ec2types.InstanceTypeInfo{
		InstanceType: ec2types.InstanceType(name),
		VCpuInfo: &ec2types.VCpuInfo{
			DefaultVCpus: aws.Int32(vcpu),
		},
		MemoryInfo: &ec2types.MemoryInfo{
			SizeInMiB: aws.Int64(memoryMb),
		},
	}
	if arch != "" {
		info.ProcessorInfo = &ec2types.ProcessorInfo{
			SupportedArchitectures: []ec2types.ArchitectureType{ec2types.ArchitectureType(arch)},
		}
	}
	if gpuCount > 0 {
		info.GpuInfo = &ec2types.GpuInfo{
			Gpus: []ec2types.GpuDeviceInfo{
				{Count: aws.Int32(gpuCount)},
			},
		}
	}
	return info
}

func TestGetGpuCount(t *testing.T) {
	tests := []struct {
		name     string
		gpuInfo  *ec2types.GpuInfo
		expected int32
	}{
		{
			name: "When single GPU type, it should return that count",
			gpuInfo: &ec2types.GpuInfo{
				Gpus: []ec2types.GpuDeviceInfo{
					{Count: aws.Int32(4)},
				},
			},
			expected: 4,
		},
		{
			name: "When multiple GPU types, it should sum all counts",
			gpuInfo: &ec2types.GpuInfo{
				Gpus: []ec2types.GpuDeviceInfo{
					{Count: aws.Int32(4)},
					{Count: aws.Int32(2)},
					{Count: aws.Int32(8)},
				},
			},
			expected: 14,
		},
		{
			name: "When GPU has nil count, it should skip it",
			gpuInfo: &ec2types.GpuInfo{
				Gpus: []ec2types.GpuDeviceInfo{
					{Count: aws.Int32(4)},
					{Count: nil},
					{Count: aws.Int32(2)},
				},
			},
			expected: 6,
		},
		{
			name: "When gpuInfo has empty Gpus slice, it should return 0",
			gpuInfo: &ec2types.GpuInfo{
				Gpus: []ec2types.GpuDeviceInfo{},
			},
			expected: 0,
		},
		{
			name:     "When gpuInfo is nil, it should return 0",
			gpuInfo:  nil,
			expected: 0,
		},
		{
			name: "When gpuInfo.Gpus is nil, it should return 0",
			gpuInfo: &ec2types.GpuInfo{
				Gpus: nil,
			},
			expected: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := getGpuCount(tt.gpuInfo)
			g.Expect(result).To(Equal(tt.expected))
		})
	}
}

func TestTransformInstanceTypeInfoWhenMissingRequiredFieldsItShouldReturnError(t *testing.T) {
	tests := []struct {
		name          string
		input         ec2types.InstanceTypeInfo
		expectedError string
	}{
		{
			name: "When InstanceType name is empty, it should return error",
			input: ec2types.InstanceTypeInfo{
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultVCpus: aws.Int32(4),
				},
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(16384),
				},
			},
			expectedError: "instance type name is missing",
		},
		{
			name: "When VCpuInfo is nil, it should return error",
			input: ec2types.InstanceTypeInfo{
				InstanceType: ec2types.InstanceType("test.xlarge"),
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(16384),
				},
			},
			expectedError: "missing vCPU information",
		},
		{
			name: "When DefaultVCpus is nil, it should return error",
			input: ec2types.InstanceTypeInfo{
				InstanceType: ec2types.InstanceType("test.xlarge"),
				VCpuInfo:     &ec2types.VCpuInfo{},
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(16384),
				},
			},
			expectedError: "missing vCPU information",
		},
		{
			name: "When vCPU count is zero, it should return error",
			input: ec2types.InstanceTypeInfo{
				InstanceType: ec2types.InstanceType("test.xlarge"),
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultVCpus: aws.Int32(0),
				},
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(16384),
				},
			},
			expectedError: "invalid vCPU count",
		},
		{
			name: "When MemoryInfo is nil, it should return error",
			input: ec2types.InstanceTypeInfo{
				InstanceType: ec2types.InstanceType("test.xlarge"),
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultVCpus: aws.Int32(4),
				},
			},
			expectedError: "missing memory information",
		},
		{
			name: "When SizeInMiB is nil, it should return error",
			input: ec2types.InstanceTypeInfo{
				InstanceType: ec2types.InstanceType("test.xlarge"),
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultVCpus: aws.Int32(4),
				},
				MemoryInfo: &ec2types.MemoryInfo{},
			},
			expectedError: "missing memory information",
		},
		{
			name: "When memory size is zero, it should return error",
			input: ec2types.InstanceTypeInfo{
				InstanceType: ec2types.InstanceType("test.xlarge"),
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultVCpus: aws.Int32(4),
				},
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(0),
				},
			},
			expectedError: "invalid memory size",
		},
		{
			name: "When ProcessorInfo is nil, it should return error",
			input: ec2types.InstanceTypeInfo{
				InstanceType: ec2types.InstanceType("test.xlarge"),
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultVCpus: aws.Int32(4),
				},
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(16384),
				},
			},
			expectedError: "missing CPU architecture information",
		},
		{
			name:          "When architecture is unsupported, it should return error",
			input:         makeInstanceTypeInfo("t2.micro", string(ec2types.ArchitectureTypeI386), 1, 1024, 0),
			expectedError: "unsupported CPU architecture",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			_, err := transformInstanceTypeInfo(tt.input)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tt.expectedError))
		})
	}
}

func TestTransformInstanceTypeInfoWhenValidInputItShouldTransformCorrectly(t *testing.T) {
	tests := []struct {
		name     string
		input    ec2types.InstanceTypeInfo
		expected *instancetype.InstanceTypeInfo
	}{
		{
			name: "When all fields are present, it should transform correctly",
			input: ec2types.InstanceTypeInfo{
				InstanceType: ec2types.InstanceType("m6i.xlarge"),
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultVCpus: aws.Int32(4),
				},
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(16384),
				},
				ProcessorInfo: &ec2types.ProcessorInfo{
					SupportedArchitectures: []ec2types.ArchitectureType{ec2types.ArchitectureTypeX8664},
				},
			},
			expected: &instancetype.InstanceTypeInfo{
				InstanceType:    "m6i.xlarge",
				VCPU:            4,
				MemoryMb:        16384,
				GPU:             0,
				CPUArchitecture: hyperv1.ArchitectureAMD64,
			},
		},
		{
			name:  "When instance has GPU, it should set GPU count",
			input: makeInstanceTypeInfo("p3.2xlarge", string(ec2types.ArchitectureTypeX8664), 8, 61440, 1),
			expected: &instancetype.InstanceTypeInfo{
				InstanceType:    "p3.2xlarge",
				VCPU:            8,
				MemoryMb:        61440,
				GPU:             1,
				CPUArchitecture: hyperv1.ArchitectureAMD64,
			},
		},
		{
			name:  "When instance is ARM, it should set correct architecture",
			input: makeInstanceTypeInfo("m6g.xlarge", string(ec2types.ArchitectureTypeArm64), 4, 16384, 0),
			expected: &instancetype.InstanceTypeInfo{
				InstanceType:    "m6g.xlarge",
				VCPU:            4,
				MemoryMb:        16384,
				GPU:             0,
				CPUArchitecture: hyperv1.ArchitectureARM64,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result, err := transformInstanceTypeInfo(tt.input)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tt.expected))
		})
	}
}

func TestGetInstanceTypeInfo(t *testing.T) {
	tests := []struct {
		name          string
		instanceTypes []ec2types.InstanceTypeInfo
		describeErr   error
		instanceType  string
		region        string
		expected      *instancetype.InstanceTypeInfo
		expectedError string
		expectAPICall bool
	}{
		{
			name: "When instance type exists, it should return info",
			instanceTypes: []ec2types.InstanceTypeInfo{
				makeInstanceTypeInfo("m6i.xlarge", string(ec2types.ArchitectureTypeX8664), 4, 16384, 0),
			},
			instanceType: "m6i.xlarge",
			region:       "us-east-1",
			expected: &instancetype.InstanceTypeInfo{
				InstanceType:    "m6i.xlarge",
				VCPU:            4,
				MemoryMb:        16384,
				GPU:             0,
				CPUArchitecture: hyperv1.ArchitectureAMD64,
			},
			expectAPICall: true,
		},
		{
			name:          "When instance type not found it should return error",
			instanceTypes: []ec2types.InstanceTypeInfo{},
			instanceType:  "nonexistent.xlarge",
			region:        "us-east-1",
			expectedError: "not found",
			expectAPICall: true,
		},
		{
			name:          "When API returns error it should propagate error",
			describeErr:   fmt.Errorf("API error: throttling"),
			instanceType:  "m6i.xlarge",
			region:        "us-east-1",
			expectedError: "describeInstanceTypes request failed",
			expectAPICall: true,
		},
		{
			name:          "When region is empty it should return error without calling the API",
			instanceType:  "m6i.xlarge",
			region:        "",
			expectedError: "region is required",
			expectAPICall: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			mockEC2 := awsapi.NewMockEC2API(gomock.NewController(t))
			var appliedRegion string
			if tt.expectAPICall {
				mockEC2.EXPECT().DescribeInstanceTypes(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, _ *ec2.DescribeInstanceTypesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error) {
						// Apply the options callbacks the way the real SDK client would,
						// so we catch a regression that stops forwarding the region.
						opts := &ec2.Options{}
						for _, fn := range optFns {
							fn(opts)
						}
						appliedRegion = opts.Region
						return &ec2.DescribeInstanceTypesOutput{InstanceTypes: tt.instanceTypes}, tt.describeErr
					},
				)
			}

			provider := NewProvider(mockEC2)
			result, err := provider.GetInstanceTypeInfo(context.Background(), tt.instanceType, tt.region)

			if tt.expectAPICall {
				g.Expect(appliedRegion).To(Equal(tt.region), "GetInstanceTypeInfo must forward its region argument to the EC2 call via o.Region")
			}

			if tt.expectedError != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tt.expectedError))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(result).To(Equal(tt.expected))
			}
		})
	}
}
