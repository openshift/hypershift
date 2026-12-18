package aws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/cmd/cluster/core"
	awsinfra "github.com/openshift/hypershift/cmd/infra/aws"
	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"
	"github.com/openshift/hypershift/cmd/util"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/test/integration/framework"

	utilrand "k8s.io/apimachinery/pkg/util/rand"

	"github.com/spf13/pflag"
)

func TestIsRequiredOption(t *testing.T) {
	tests := map[string]struct {
		value         string
		expectedError bool
	}{
		"when value is empty": {
			value:         "",
			expectedError: true,
		},
		"when value is not empty": {
			value:         "",
			expectedError: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			err := util.ValidateRequiredOption("", test.value)
			if test.expectedError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).To(BeNil())
			}
		})
	}
}

func TestValidateCreateCredentialInfo(t *testing.T) {
	tests := map[string]struct {
		credentials          awsutil.AWSCredentialsOptions
		credentialSecretName string
		pullSecretFile       string
		expectError          bool
	}{
		"When CredentialSecretName and aws-creds are blank, it should return an error": {
			expectError: true,
		},
		"When CredentialSecretName and pull-secret are blank and aws-creds is set, it should return an error": {
			pullSecretFile:       "",
			credentialSecretName: "",
			credentials:          awsutil.AWSCredentialsOptions{AWSCredentialsFile: "asdf"},
			expectError:          true,
		},
		"When CredentialSecretName is blank and aws-creds and pull-secret are set, it should succeed": {
			pullSecretFile:       "asdf",
			credentialSecretName: "",
			credentials:          awsutil.AWSCredentialsOptions{AWSCredentialsFile: "asdf"},
			expectError:          false,
		},
		"When CredentialSecretName is set without a client, it should fail": {
			credentialSecretName: "my-secret",
			credentials:          awsutil.AWSCredentialsOptions{AWSCredentialsFile: "/some/creds"},
			pullSecretFile:       "asdf",
			expectError:          true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			err := ValidateCreateCredentialInfo(context.Background(), test.credentials, test.credentialSecretName, "", test.pullSecretFile, nil)
			if test.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).To(BeNil())
			}
		})
	}
}

func TestCreateCluster(t *testing.T) {
	utilrand.Seed(1234567890)
	certs.UnsafeSeed(1234567890)
	ctx := framework.InterruptableContext(t.Context())
	tempDir := t.TempDir()

	rawCreds, err := json.Marshal(&awsutil.STSCreds{
		Credentials: awsutil.Credentials{
			AccessKeyId:     "fakeAccessKeyId",
			SecretAccessKey: "fakeSecretAccessKey",
			SessionToken:    "fakeSessionToken",
			Expiration:      "fakeExpiration",
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal creds: %v", err)
	}
	credentialsFile := filepath.Join(tempDir, "credentials.yaml")
	if err := os.WriteFile(credentialsFile, rawCreds, 0600); err != nil {
		t.Fatalf("failed to write creds: %v", err)
	}

	rawIAM, err := json.Marshal(&awsinfra.CreateIAMOutput{
		Region:      "fakeRegion",
		ProfileName: "fakeProfileName",
		InfraID:     "fakeInfraID",
		IssuerURL:   "fakeIssuerURL",
		Roles: hyperv1.AWSRolesRef{
			IngressARN:              "fakeIngressARN",
			ImageRegistryARN:        "fakeImageRegistryARN",
			StorageARN:              "fakeStorageARN",
			NetworkARN:              "fakeNetworkARN",
			KubeCloudControllerARN:  "fakeKubeCloudControllerARN",
			NodePoolManagementARN:   "fakeNodePoolManagementARN",
			ControlPlaneOperatorARN: "fakeControlPlaneOperatorARN",
		},
		KMSKeyARN:          "fakeKMSKeyARN",
		KMSProviderRoleARN: "fakeKMSProviderRoleARN",
	})
	if err != nil {
		t.Fatalf("failed to marshal iam: %v", err)
	}
	iamFile := filepath.Join(tempDir, "iam.json")
	if err := os.WriteFile(iamFile, rawIAM, 0600); err != nil {
		t.Fatalf("failed to write iam: %v", err)
	}

	rawInfra, err := json.Marshal(&awsinfra.CreateInfraOutput{
		Region:      "fakeRegion",
		Zone:        "fakeZone",
		InfraID:     "fakeInfraID",
		MachineCIDR: "192.0.2.0/24",
		VPCID:       "fakeVPCID",
		Zones: []*awsinfra.CreateInfraOutputZone{
			{
				Name:     "fakeName",
				SubnetID: "fakeSubnetID",
			},
		},
		Name:             "fakeName",
		BaseDomain:       "fakeBaseDomain",
		BaseDomainPrefix: "fakeBaseDomainPrefix",
		PublicZoneID:     "fakePublicZoneID",
		PrivateZoneID:    "fakePrivateZoneID",
		LocalZoneID:      "fakeLocalZoneID",
		ProxyAddr:        "fakeProxyAddr",
	})
	if err != nil {
		t.Fatalf("failed to marshal infra: %v", err)
	}
	infraFile := filepath.Join(tempDir, "infra.json")
	if err := os.WriteFile(infraFile, rawInfra, 0600); err != nil {
		t.Fatalf("failed to write infra: %v", err)
	}

	pullSecretFile := filepath.Join(tempDir, "pull-secret.json")
	if err := os.WriteFile(pullSecretFile, []byte(`fake`), 0600); err != nil {
		t.Fatalf("failed to write pullSecret: %v", err)
	}

	for _, tc := range []struct {
		name       string
		infra, iam string
	}{
		{name: "render with pre-provisioned inputs works offline", infra: infraFile, iam: iamFile},
		{name: "render without infra verifies management support", iam: iamFile},
		{name: "render without IAM verifies management support", infra: infraFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := core.DefaultOptions()
			opts.Name = "example"
			opts.PullSecretFile = pullSecretFile
			opts.ReleaseImage = "quay.io/example/release@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			opts.InfrastructureJSON = tc.infra
			opts.RenderInto = filepath.Join(t.TempDir(), "manifests.yaml")
			opts.DisableClusterCapabilities = []string{string(hyperv1.IngressCapability)}
			awsOpts := DefaultOptions()
			flags := pflag.NewFlagSet(tc.name, pflag.ContinueOnError)
			BindDeveloperOptions(awsOpts, flags)
			if err := flags.Parse([]string{"--sts-creds=" + credentialsFile, "--iam-json=" + tc.iam, "--role-arn=fakeRoleARN"}); err != nil {
				t.Fatal(err)
			}
			err := core.CreateCluster(ctx, opts, awsOpts, nil)
			g := NewWithT(t)
			if tc.infra == "" || tc.iam == "" {
				g.Expect(err).To(MatchError(ContainSubstring("cannot verify management cluster support")))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}

	for _, testCase := range []struct {
		name string
		args []string
	}{
		{
			name: "When minimal flags are provided, it should render successfully",
			args: []string{
				"--sts-creds=" + credentialsFile,
				"--infra-json=" + infraFile,
				"--iam-json=" + iamFile,
				"--role-arn=fakeRoleARN",
				"--pull-secret=" + pullSecretFile,
				"--render-sensitive",
				"--name=example",
			},
		},
		{
			name: "When default creation flags are provided, it should create cluster with expected configuration",
			args: []string{
				"--pull-secret=" + pullSecretFile,
				"--name=example",
				"--sts-creds=" + credentialsFile,
				"--infra-json=" + infraFile,
				"--iam-json=" + iamFile,
				"--role-arn=fakeRoleARN",
				"--pull-secret=" + pullSecretFile,
				"--instance-type=m5.large",
				"--region=us-east-2",
				"--auto-repair",
				"--name=cesar",
				"--endpoint-access=Public",
				"--node-pool-replicas=2",
				"--base-domain=cewong.hypershift.devcluster.openshift.com",
				"--control-plane-operator-image=fakeCPOImage",
				"--release-image=fakeReleaseImage",
				"--annotations=hypershift.openshift.io/cleanup-cloud-resources=true",
				"--render-sensitive",
			},
		},
		{
			name: "When KubeAPIServerDNSName is provided, it should configure custom DNS name",
			args: []string{
				"--name=example",
				"--sts-creds=" + credentialsFile,
				"--infra-json=" + infraFile,
				"--iam-json=" + iamFile,
				"--role-arn=fakeRoleARN",
				"--pull-secret=" + pullSecretFile,
				"--kas-dns-name=test-dns-name.example.com",
			},
		},
		{
			name: "When OVNKubernetesMTU is provided, it should configure custom MTU",
			args: []string{
				"--name=example",
				"--sts-creds=" + credentialsFile,
				"--infra-json=" + infraFile,
				"--iam-json=" + iamFile,
				"--role-arn=fakeRoleARN",
				"--pull-secret=" + pullSecretFile,
				"--render-sensitive",
				"--ovn-kubernetes-mtu=1400",
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			flags := pflag.NewFlagSet(testCase.name, pflag.ContinueOnError)
			coreOpts := core.DefaultOptions()
			core.BindDeveloperOptions(coreOpts, flags)
			awsOpts := DefaultOptions()
			BindDeveloperOptions(awsOpts, flags)
			if err := flags.Parse(testCase.args); err != nil {
				t.Fatalf("failed to parse flags: %v", err)
			}

			tempDir := t.TempDir()
			manifestsFile := filepath.Join(tempDir, "manifests.yaml")
			coreOpts.Render = true
			coreOpts.RenderInto = manifestsFile

			if err := core.CreateCluster(ctx, coreOpts, awsOpts, nil); err != nil {
				t.Fatalf("failed to create cluster: %v", err)
			}

			manifests, err := os.ReadFile(manifestsFile)
			if err != nil {
				t.Fatalf("failed to read manifests file: %v", err)
			}
			testutil.CompareWithFixture(t, manifests)
		})
	}
}

func TestServiceAccountTokenIssuerSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	secret := serviceAccountTokenIssuerSecret("test-ns", "test")
	g.Expect(secret.Labels).To(HaveKeyWithValue(util.DeleteWithClusterLabelName, "true"))
}

func TestGenerateResources(t *testing.T) {
	t.Run("ProxySSHKeySecretHasDeleteWithClusterLabel", func(t *testing.T) {
		g := NewGomegaWithT(t)
		opts := &CreateOptions{
			completedCreateOptions: &completedCreateOptions{
				ValidatedCreateOptions: &ValidatedCreateOptions{
					validatedCreateOptions: &validatedCreateOptions{
						RawCreateOptions: &RawCreateOptions{},
					},
				},
				infra: &awsinfra.CreateInfraOutput{
					Name:               "test",
					ProxyPrivateSSHKey: base64.StdEncoding.EncodeToString([]byte("fake-key")),
				},
				namespace: "test-ns",
			},
		}
		resources, err := opts.GenerateResources()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(resources).To(HaveLen(1))
		g.Expect(resources[0].GetLabels()).To(HaveKeyWithValue(util.DeleteWithClusterLabelName, "true"))
	})
}

func TestValidateInitialStorageVolumesKMSKey(t *testing.T) {
	tests := []struct {
		name      string
		kmsKeyARN string
		region    string
		expectErr string
	}{
		{
			name:      "When no key is set, it should pass",
			kmsKeyARN: "",
			region:    "us-east-1",
		},
		{
			name:      "When a valid key ARN in the cluster region is set, it should pass",
			kmsKeyARN: "arn:aws:kms:us-east-1:123456789012:key/d3cdd9e0-3fd1-47a4-a559-72ae3672c5a6",
			region:    "us-east-1",
		},
		{
			name:      "When a valid alias ARN in the cluster region is set, it should pass",
			kmsKeyARN: "arn:aws:kms:us-east-1:123456789012:alias/hypershift-ci",
			region:    "us-east-1",
		},
		{
			name:      "When the ARN is malformed, it should fail",
			kmsKeyARN: "not-an-arn",
			region:    "us-east-1",
			expectErr: "must be a valid AWS KMS key ARN",
		},
		{
			name:      "When the ARN has no key id after the slash, it should fail",
			kmsKeyARN: "arn:aws:kms:us-east-1:123456789012:key/",
			region:    "us-east-1",
			expectErr: "must be a valid AWS KMS key ARN",
		},
		{
			name:      "When the key is in a different region than the cluster, it should fail",
			kmsKeyARN: "arn:aws:kms:us-west-2:123456789012:key/d3cdd9e0-3fd1-47a4-a559-72ae3672c5a6",
			region:    "us-east-1",
			expectErr: "must reference a key in the cluster region",
		},
		{
			name:      "When a valid GovCloud region key is set, it should pass",
			kmsKeyARN: "arn:aws-us-gov:kms:us-gov-east-1:123456789012:key/d3cdd9e0-3fd1-47a4-a559-72ae3672c5a6",
			region:    "us-gov-east-1",
		},
		{
			name:      "When the region is only hyphens, it should fail",
			kmsKeyARN: "arn:aws:kms:------:123456789012:key/abc-123",
			region:    "us-east-1",
			expectErr: "must be a valid AWS KMS key ARN",
		},
		{
			name:      "When the region starts with a hyphen, it should fail",
			kmsKeyARN: "arn:aws:kms:-us-east-1:123456789012:key/abc-123",
			region:    "us-east-1",
			expectErr: "must be a valid AWS KMS key ARN",
		},
		{
			name:      "When the region ends with a hyphen, it should fail",
			kmsKeyARN: "arn:aws:kms:us-east-1-:123456789012:key/abc-123",
			region:    "us-east-1",
			expectErr: "must be a valid AWS KMS key ARN",
		},
		{
			name:      "When the region has consecutive hyphens, it should fail",
			kmsKeyARN: "arn:aws:kms:us--east-1:123456789012:key/abc-123",
			region:    "us-east-1",
			expectErr: "must be a valid AWS KMS key ARN",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			err := validateInitialStorageVolumesKMSKey(tc.kmsKeyARN, tc.region)
			if tc.expectErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectErr))
			}
		})
	}
}
