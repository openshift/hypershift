//go:build hcpsim

package hcp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/support/awsutil"
	"github.com/openshift/hypershift/support/statuspatching"
	"github.com/openshift/hypershift/test/integration/internal/hcpsim"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const awsEmulatorRegion = "us-east-1"

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:AWSSecurityGroups] Worker security group on AWS Emulator", Label("aws-emulator"), func() {
	It("reconciles day-2 HostedCluster tags on the existing default worker security group", func(ctx SpecContext) {
		ec2Client := awsEmulatorEC2(ctx)
		const machineCIDR = "10.0.0.0/16"
		hc := hostedClusterFixture()
		hc.Spec.InfraID = "hcpsim-" + string(uuid.NewUUID())
		groupName := hc.Spec.InfraID + "-default-sg"
		// Discover the VPC by its unique tag even if CreateVpc times out after writing it.
		// Register this before startScenario so the controllers stop before EC2 cleanup.
		DeferCleanup(func(ctx SpecContext) error {
			return deleteSecurityGroupFixture(ctx, ec2Client, hc.Spec.InfraID, groupName)
		}, NodeTimeout(30*time.Second))

		By("creating only the prerequisite VPC through the EC2 API")
		vpc, err := ec2Client.CreateVpc(ctx, &ec2.CreateVpcInput{
			CidrBlock: aws.String(machineCIDR),
			TagSpecifications: []ec2types.TagSpecification{{
				ResourceType: ec2types.ResourceTypeVpc,
				Tags:         []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String(hc.Spec.InfraID)}},
			}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(vpc.Vpc).NotTo(BeNil())
		vpcID := aws.ToString(vpc.Vpc.VpcId)
		Expect(vpcID).NotTo(BeEmpty())
		const role = "arn:aws:iam::000000000000:role/hcpsim"
		hc.Spec.Platform = hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSPlatformSpec{
			Region: awsEmulatorRegion, CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{VPC: vpcID},
			RolesRef: hyperv1.AWSRolesRef{IngressARN: role, ImageRegistryARN: role, StorageARN: role,
				NetworkARN: role, KubeCloudControllerARN: role, NodePoolManagementARN: role, ControlPlaneOperatorARN: role},
			ResourceTags: []hyperv1.AWSClusterResourceTag{{Key: "Owner", Value: "control plane"}, {Key: "Legacy", Value: "remove me"}},
		}}
		hc.Spec.Networking.MachineNetwork = []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR(machineCIDR)}}
		scenario := hostedControlPlane(hc)
		scenario.WorkerSecurityGroupEC2 = ec2Client
		env, demo := startScenario(ctx, scenario)
		lookup := &ec2.DescribeSecurityGroupsInput{Filters: []ec2types.Filter{
			{Name: aws.String("vpc-id"), Values: []string{vpcID}}, {Name: aws.String("group-name"), Values: []string{groupName}},
		}}
		groups, err := ec2Client.DescribeSecurityGroups(ctx, lookup)
		Expect(err).NotTo(HaveOccurred())
		Expect(groups.SecurityGroups).To(BeEmpty(), "the fixture must not supply the worker security group")
		demo.checkpoint(ctx, "AWS Emulator: VPC exists; worker security group is absent", fmt.Sprintf("Fixture VPC: %s\nExpected worker security group name: %s", vpcID, groupName))

		By("supplying identity readiness so production CPO creates the security group")
		hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: env.ControlPlaneNamespace, Name: hc.Name}}
		Eventually(func(ctx context.Context) error {
			return env.Management.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		Expect(statuspatching.PatchStatusCondition(ctx, env.Management, hcp, &hcp.Status.Conditions, metav1.Condition{
			Type: string(hyperv1.ValidAWSIdentityProvider), Status: metav1.ConditionTrue, Reason: "Fixture", ObservedGeneration: hcp.Generation,
		})).To(Succeed())

		var groupID string
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(env.Management.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())
			g.Expect(hcp.Status.Platform).NotTo(BeNil(), "waiting for CPO to create the security group: %v", hcp.Status.Conditions)
			g.Expect(hcp.Status.Platform.AWS).NotTo(BeNil())
			groupID = hcp.Status.Platform.AWS.DefaultWorkerSecurityGroupID
			g.Expect(groupID).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		group := &ec2.DescribeSecurityGroupsInput{GroupIds: []string{groupID}}
		ownershipTag := "kubernetes.io/cluster/" + hc.Spec.InfraID
		initialTags := map[string]string{"Name": groupName, ownershipTag: "owned", "Owner": "control plane", "Legacy": "remove me"}
		observedTags := expectEC2Tags(ctx, ec2Client, group, initialTags)
		demo.checkpoint(ctx, "AWS Emulator: CPO created the worker security group", fmt.Sprintf("Security group: %s\nEC2 tags: %v", groupID, observedTags))

		By("changing, adding and removing tags in HostedCluster.spec.platform.aws.resourceTags")
		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) {
			hc.Spec.Platform.AWS.ResourceTags = []hyperv1.AWSClusterResourceTag{{Key: "Owner", Value: "hosted platforms"}, {Key: "Stage", Value: "integration demo"}}
		})
		updatedTags := map[string]string{"Name": groupName, ownershipTag: "owned", "Owner": "hosted platforms", "Stage": "integration demo"}
		observedTags = expectEC2Tags(ctx, ec2Client, group, updatedTags)
		Expect(env.Management.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())
		Expect(hcp.Status.Platform.AWS.DefaultWorkerSecurityGroupID).To(Equal(groupID))
		demo.checkpoint(ctx, "AWS Emulator: day-2 tags converged in place", fmt.Sprintf("Security group: %s\nEC2 tags: %v", groupID, observedTags),
			managementView("-n", env.Namespace, "get", "hostedcluster", hc.Name, "-o", "jsonpath={.spec.platform.aws.resourceTags}"))
	})
})

func awsEmulatorEC2(ctx context.Context) *ec2.Client {
	GinkgoHelper()
	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	Expect(endpoint).To(MatchRegexp(`^https://127\.0\.0\.1:[0-9]+$`), "set AWS_ENDPOINT_URL to your local AWS Emulator HTTPS endpoint")
	credentialsFile := os.Getenv("AWS_SHARED_CREDENTIALS_FILE")
	Expect(credentialsFile).NotTo(BeEmpty(), "set AWS_SHARED_CREDENTIALS_FILE to the emulator_credentials file")
	profile, err := config.LoadSharedConfigProfile(ctx, "default", func(options *config.LoadSharedConfigOptions) {
		// Read only the emulator credentials. Ambient AWS providers are never consulted.
		options.ConfigFiles = []string{}
		options.CredentialsFiles = []string{credentialsFile}
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(profile.Credentials.HasKeys()).To(BeTrue(), "the emulator credential file needs a default profile with keys")
	cert, err := os.ReadFile(os.Getenv("AWS_CA_BUNDLE"))
	Expect(err).NotTo(HaveOccurred(), "set AWS_CA_BUNDLE to the emulator's ca.pem")
	roots := x509.NewCertPool()
	Expect(roots.AppendCertsFromPEM(cert)).To(BeTrue(), "invalid emulator CA certificate")
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	DeferCleanup(transport.CloseIdleConnections)
	cfg := aws.Config{
		Region: awsEmulatorRegion, Credentials: credentials.StaticCredentialsProvider{Value: profile.Credentials},
		HTTPClient: &http.Client{Transport: transport, Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	identity, err := sts.NewFromConfig(cfg, func(o *sts.Options) { o.BaseEndpoint = aws.String(endpoint) }).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	Expect(err).NotTo(HaveOccurred(), "verify the AWS Emulator identity before creating EC2 resources")
	Expect(aws.ToString(identity.Account)).To(Equal("000000000000"))
	return ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.BaseEndpoint = aws.String(endpoint) })
}

func expectEC2Tags(ctx context.Context, ec2Client *ec2.Client, input *ec2.DescribeSecurityGroupsInput, expected map[string]string) map[string]string {
	GinkgoHelper()
	var tags map[string]string
	Eventually(func(g Gomega, ctx context.Context) {
		result, err := ec2Client.DescribeSecurityGroups(ctx, input)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result.SecurityGroups).To(HaveLen(1))
		tags = awsutil.EC2TagsToMap(result.SecurityGroups[0].Tags)
		g.Expect(tags).To(Equal(expected))
	}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
	return tags
}

func deleteSecurityGroupFixture(ctx context.Context, ec2Client *ec2.Client, infraID, groupName string) error {
	input := &ec2.DescribeVpcsInput{Filters: []ec2types.Filter{{Name: aws.String("tag:Name"), Values: []string{infraID}}}}
	vpcs, err := ec2Client.DescribeVpcs(ctx, input)
	if err != nil {
		return fmt.Errorf("find simulator VPC %s: %w", infraID, err)
	}
	for _, vpc := range vpcs.Vpcs {
		err = errors.Join(err, deleteSecurityGroupAndVPC(ctx, ec2Client, aws.ToString(vpc.VpcId), groupName))
	}
	if err != nil {
		return err
	}
	// Verify cleanup independently of the delete responses.
	return wait.PollUntilContextCancel(ctx, 200*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		remaining, err := ec2Client.DescribeVpcs(ctx, input)
		return err == nil && len(remaining.Vpcs) == 0, err
	})
}

func deleteSecurityGroupAndVPC(ctx context.Context, ec2Client *ec2.Client, vpcID, groupName string) error {
	groups, err := ec2Client.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2types.Filter{
		{Name: aws.String("vpc-id"), Values: []string{vpcID}}, {Name: aws.String("group-name"), Values: []string{groupName}},
	}})
	if err == nil {
		for _, group := range groups.SecurityGroups {
			_, deleteErr := ec2Client.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: group.GroupId})
			if deleteErr != nil && awsutil.AWSErrorCode(deleteErr) != "InvalidGroup.NotFound" {
				err = errors.Join(err, fmt.Errorf("delete security group %s: %w", aws.ToString(group.GroupId), deleteErr))
			}
		}
	}
	_, vpcErr := ec2Client.DeleteVpc(ctx, &ec2.DeleteVpcInput{VpcId: aws.String(vpcID)})
	if vpcErr != nil && awsutil.AWSErrorCode(vpcErr) != "InvalidVpcID.NotFound" {
		err = errors.Join(err, fmt.Errorf("delete VPC %s: %w", vpcID, vpcErr))
	}
	return err
}
