//go:build e2ev2

/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package util

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// nodePoolsCRDName is the name of the NodePool CustomResourceDefinition.
const nodePoolsCRDName = "nodepools.hypershift.openshift.io"

// LoadAWSInfraConfig keeps the SDK credential provider (including its refresh cache)
// for setup and teardown. An explicit CI infra file selects its [default] profile,
// even when the runner has ambient credentials for another account.
func LoadAWSInfraConfig(ctx context.Context, credentialsFile, region string) (aws.Config, error) {
	if credentialsFile == "" {
		return config.LoadDefaultConfig(ctx, config.WithRegion(region))
	}
	files := []string{credentialsFile}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region), config.WithSharedConfigProfile(config.DefaultSharedConfigProfile),
		config.WithSharedCredentialsFiles(files), config.WithSharedConfigFiles(files))
	if err != nil {
		// SDK parse errors can quote values from the infra credentials file.
		return aws.Config{}, fmt.Errorf("cannot load AWS [default] profile from %q (%T)", credentialsFile, err)
	}
	// A profile that only sets a region (or a role with no source) still resolves
	// successfully via ECS/IMDS. Inspect the SDK's provider chain, not credential
	// values: retain its refresh cache and permit an explicitly named metadata source.
	if chain, ok := cfg.Credentials.(aws.CredentialProviderSource); ok {
		for _, source := range chain.ProviderSources() {
			switch source {
			case aws.CredentialSourceProfile, aws.CredentialSourceProfileNamedProvider, aws.CredentialSourceProfileSTSWebIDToken,
				aws.CredentialSourceProfileSSO, aws.CredentialSourceProfileSSOLegacy, aws.CredentialSourceProfileProcess, aws.CredentialSourceProfileLogin:
				return cfg, nil
			}
		}
	}
	return aws.Config{}, fmt.Errorf("AWS [default] profile in %q does not declare a credential source", credentialsFile)
}

// NodePoolCRDHasField reports whether the installed NodePool CRD serves the field at the given
// path under the NodePool's served API version, for example
// "spec", "platform", "aws", "networkInterfaceType". Feature-gated fields are only present
// in the CRD installed on management clusters whose feature set enables the gate, so tests
// use this to skip when the field they exercise is not served.
func NodePoolCRDHasField(ctx context.Context, client crclient.Client, fieldPath ...string) (bool, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := client.Get(ctx, crclient.ObjectKey{Name: nodePoolsCRDName}, crd); err != nil {
		return false, fmt.Errorf("failed to get %s CRD: %w", nodePoolsCRDName, err)
	}

	for _, version := range crd.Spec.Versions {
		if version.Name != hyperv1.GroupVersion.Version || !version.Served || version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
			continue
		}

		schema := version.Schema.OpenAPIV3Schema
		for _, field := range fieldPath {
			next, ok := schema.Properties[field]
			if !ok {
				return false, nil
			}
			schema = &next
		}
		return true, nil
	}

	return false, fmt.Errorf("%s CRD does not serve version %s", nodePoolsCRDName, hyperv1.GroupVersion.Version)
}

// IsSecurityGroupCreateRejected identifies an EC2 client-error response to a single
// CreateSecurityGroup attempt. Transport errors, timeouts and server errors do not
// establish whether EC2 persisted the group.
func IsSecurityGroupCreateRejected(err error) bool {
	var resp interface{ HTTPStatusCode() int }
	var apiErr smithy.APIError
	if !errors.As(err, &resp) || !errors.As(err, &apiErr) {
		return false
	}
	status := resp.HTTPStatusCode()
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && apiErr.ErrorCode() != "RequestTimeout" && apiErr.ErrorCode() != "RequestTimeoutException"
}

// WaitForOwnedSecurityGroup recovers a lost create response without touching a group
// that merely shares its name. An empty first result is not proof of absence in EC2.
func WaitForOwnedSecurityGroup(ctx context.Context, client ec2.DescribeSecurityGroupsAPIClient, name, vpcID, tagKey, tagValue string) (string, error) {
	out, err := ec2.NewSecurityGroupExistsWaiter(client).WaitForOutput(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2types.Filter{
		{Name: aws.String("group-name"), Values: []string{name}},
		{Name: aws.String("vpc-id"), Values: []string{vpcID}},
		{Name: aws.String("tag:" + tagKey), Values: []string{tagValue}},
	}}, time.Minute)
	if err != nil {
		return "", fmt.Errorf("cannot confirm whether security group %s in %s tagged %s=%s was created: %w", name, vpcID, tagKey, tagValue, err)
	}
	if len(out.SecurityGroups) != 1 || aws.ToString(out.SecurityGroups[0].GroupId) == "" {
		return "", fmt.Errorf("expected one owned security group with an ID for %s in %s", name, vpcID)
	}
	return *out.SecurityGroups[0].GroupId, nil
}

// IsAWSSecurityGroupNotFoundError reports whether err is the EC2 error returned when a security
// group, or a rule on it, no longer exists.
func IsAWSSecurityGroupNotFoundError(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		return code == "InvalidGroup.NotFound" || code == "InvalidPermission.NotFound"
	}
	return false
}

// DeleteSelfReferencingSecurityGroup revokes the all-traffic self-referencing ingress and egress
// rules on a security group and then deletes it. It tolerates the security group or its rules
// already being absent, and retries transient DependencyViolation errors while terminated EC2
// instances finish detaching their network interfaces.
func DeleteSelfReferencingSecurityGroup(g Gomega, ctx context.Context, ec2Client *ec2.Client, sgID string) {
	GinkgoHelper()

	selfRule := []ec2types.IpPermission{{
		IpProtocol:       aws.String("-1"),
		UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String(sgID)}},
	}}

	g.Eventually(func(pollG Gomega, pollCtx context.Context) {
		_, err := ec2Client.RevokeSecurityGroupIngress(pollCtx, &ec2.RevokeSecurityGroupIngressInput{
			GroupId:       aws.String(sgID),
			IpPermissions: selfRule,
		})
		if err != nil && !IsAWSSecurityGroupNotFoundError(err) {
			pollG.Expect(err).NotTo(HaveOccurred(), "failed to revoke ingress on security group %s", sgID)
		}

		_, err = ec2Client.RevokeSecurityGroupEgress(pollCtx, &ec2.RevokeSecurityGroupEgressInput{
			GroupId:       aws.String(sgID),
			IpPermissions: selfRule,
		})
		if err != nil && !IsAWSSecurityGroupNotFoundError(err) {
			pollG.Expect(err).NotTo(HaveOccurred(), "failed to revoke egress on security group %s", sgID)
		}

		_, err = ec2Client.DeleteSecurityGroup(pollCtx, &ec2.DeleteSecurityGroupInput{
			GroupId: aws.String(sgID),
		})
		if err != nil && !IsAWSSecurityGroupNotFoundError(err) {
			pollG.Expect(err).NotTo(HaveOccurred(), "failed to delete security group %s", sgID)
		}
	}).WithContext(ctx).
		WithTimeout(5*time.Minute).
		WithPolling(10*time.Second).
		Should(Succeed(), "cleanup: failed to delete security group %s", sgID)
}

// ListNodePoolAWSMachines returns the AWSMachines backing a NodePool. It resolves them through
// the owning CAPI Machines' hypershift.openshift.io/nodePool annotation, which is set for both
// Replace (MachineDeployment) and InPlace (standalone MachineSet) NodePools, unlike the
// cluster.x-k8s.io/deployment-name label, which only exists on MachineDeployment-owned Machines.
func ListNodePoolAWSMachines(ctx context.Context, client crclient.Client, controlPlaneNamespace string, np *hyperv1.NodePool) ([]capiaws.AWSMachine, error) {
	machines := &capiv1.MachineList{}
	if err := client.List(ctx, machines, crclient.InNamespace(controlPlaneNamespace)); err != nil {
		return nil, fmt.Errorf("failed to list Machines in %s: %w", controlPlaneNamespace, err)
	}

	want := crclient.ObjectKeyFromObject(np).String()
	var awsMachines []capiaws.AWSMachine
	for i := range machines.Items {
		m := &machines.Items[i]
		if m.Annotations[hyperv1.NodePoolLabel] != want || m.Spec.InfrastructureRef.Kind != "AWSMachine" {
			continue
		}
		awsMachine := &capiaws.AWSMachine{}
		if err := client.Get(ctx, crclient.ObjectKey{Namespace: controlPlaneNamespace, Name: m.Spec.InfrastructureRef.Name}, awsMachine); err != nil {
			return nil, fmt.Errorf("failed to get AWSMachine %s for Machine %s: %w", m.Spec.InfrastructureRef.Name, m.Name, err)
		}
		awsMachines = append(awsMachines, *awsMachine)
	}
	return awsMachines, nil
}
