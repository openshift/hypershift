package fromhub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/cmd/cluster/core"
	awsinfra "github.com/openshift/hypershift/cmd/infra/aws"
	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"
	"github.com/openshift/hypershift/cmd/log"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/spf13/cobra"
)

// finalizerPollInterval is how often delete aws polls the proxy while waiting
// for the CLI finalizer to be the only one left. Tests shorten it.
var finalizerPollInterval = 2 * time.Second

// finalizerWaitStatusInterval controls how often unchanged finalizer status is re-printed.
var finalizerWaitStatusInterval = 30 * time.Second

// destroyAWSInfraFn destroys AWS infrastructure. Tests replace it.
var destroyAWSInfraFn = destroyAWSInfra

// runDeleteAWSFn implements delete aws. Tests replace it.
var runDeleteAWSFn = runDeleteAWS

var runDestroyInfra = func(ctx context.Context, o *awsinfra.DestroyInfraOptions) error {
	return o.Run(ctx)
}

var runDestroyIAM = func(ctx context.Context, o *awsinfra.DestroyIAMOptions) error {
	return o.Run(ctx)
}

func newDeleteCommand(opts *Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete a HostedCluster and its cloud infrastructure",
		Long: `Delete a HostedCluster through the HCP proxy and tear down associated
resources. Specify a platform subcommand (aws or kubevirt). Plain "delete <name>"
without a platform is not supported because it would remove the HostedCluster
from the hosting cluster without completing platform teardown.`,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return fmt.Errorf("platform is required; use %q or %q",
				"hcp from-hub delete aws <name>",
				"hcp from-hub delete kubevirt <name>")
		},
	}
	cmd.AddCommand(newDeleteAWSCommand(opts))
	cmd.AddCommand(newDeleteKubevirtCommand(opts))
	return cmd
}

func newDeleteKubevirtCommand(hubOpts *Options) *cobra.Command {
	var clusterGracePeriod = 10 * time.Minute
	cmd := &cobra.Command{
		Use:   "kubevirt <name>",
		Short: "Delete a HostedCluster on the KubeVirt platform",
		Long: `Delete the HostedCluster through the HCP proxy, wait until only the CLI
finalizer remains so hosting-cluster controllers can finish cleanup, then remove
the CLI finalizer through the proxy. There is no separate cloud infra destroy
step (same idea as hcp destroy cluster kubevirt).`,
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDeleteKubevirt(cmd.Context(), hubOpts, args[0], clusterGracePeriod, cmd.OutOrStdout())
		},
	}
	cmd.Flags().DurationVar(&clusterGracePeriod, "cluster-grace-period", clusterGracePeriod,
		"How long to wait for the HostedCluster to have only the CLI finalizer remaining before aborting")
	return cmd
}

func runDeleteKubevirt(ctx context.Context, hubOpts *Options, name string, timeout time.Duration, out io.Writer) error {
	if hubOpts.HostingCluster == "" {
		return fmt.Errorf("--hosting-cluster is required")
	}
	hc, err := getHostedClusterFromProxy(ctx, hubOpts, name)
	if err != nil {
		return err
	}
	hc, err = deleteHostedClusterForInfrastructureCleanup(ctx, hubOpts, name, hc, timeout, hypershiftv1beta1.KubevirtPlatform, out)
	if err != nil {
		return err
	}
	if err := removeHostingFinalizer(ctx, hubOpts, name, hc.UID); err != nil {
		return err
	}
	fmt.Fprintf(out, "HostedCluster %q deleted from %s\n", name, hubOpts.HostingCluster)
	return nil
}

func newDeleteAWSCommand(hubOpts *Options) *cobra.Command {
	destroyOpts := &core.DestroyOptions{
		ClusterGracePeriod: 10 * time.Minute,
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region: "us-east-1",
		},
	}

	cmd := &cobra.Command{
		Use:   "aws <name>",
		Short: "Delete a HostedCluster and destroy its AWS infrastructure",
		Long: `Delete the HostedCluster through the HCP proxy, wait until only the CLI
finalizer remains, destroy AWS infrastructure, then remove the CLI finalizer
through the proxy. AWS parameters (infra-id, region, base-domain) are read
from the live HostedCluster; they can be overridden with explicit flags.
Explicit AWS credentials (--sts-creds and --role-arn) are required: the AWS
SDK default credential chain is not used, so teardown cannot run against an
unrelated ambient profile. Before anything is deleted, the CLI resolves the
credentials, verifies the AWS account they act as, and requires an
infrastructure ID (from --infra-id or the HostedCluster spec.infraID).`,
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			destroyOpts.Name = args[0]
			destroyOpts.Namespace = hubOpts.Namespace
			destroyOpts.Log = log.Log
			return runDeleteAWSFn(cmd.Context(), cmd, hubOpts, destroyOpts, args[0])
		},
	}

	cmd.Flags().StringVar(&destroyOpts.InfraID, "infra-id", "",
		"Infrastructure ID to destroy (inferred from the HostedCluster by default)")
	cmd.Flags().StringVar(&destroyOpts.AWSPlatform.Region, "region", destroyOpts.AWSPlatform.Region,
		"AWS region (inferred from the HostedCluster by default)")
	cmd.Flags().StringVar(&destroyOpts.AWSPlatform.BaseDomain, "base-domain", "",
		"Base domain (inferred from the HostedCluster by default)")
	cmd.Flags().BoolVar(&destroyOpts.AWSPlatform.PreserveIAM, "preserve-iam", false,
		"If true, skip deleting IAM roles and OIDC provider")
	cmd.Flags().DurationVar(&destroyOpts.ClusterGracePeriod, "cluster-grace-period", destroyOpts.ClusterGracePeriod,
		"How long to wait for the HostedCluster to have only the CLI finalizer remaining before aborting")
	destroyOpts.AWSPlatform.Credentials.BindProductFlags(cmd.Flags())

	return cmd
}

func runDeleteAWS(ctx context.Context, cmd *cobra.Command, hubOpts *Options, destroyOpts *core.DestroyOptions, name string) error {
	if hubOpts.HostingCluster == "" {
		return fmt.Errorf("--hosting-cluster is required")
	}
	if err := validateDeleteAWSCredentials(destroyOpts.AWSPlatform.Credentials); err != nil {
		return err
	}

	if cmd.Flags().Changed("infra-id") && strings.TrimSpace(destroyOpts.InfraID) == "" {
		return fmt.Errorf("--infra-id cannot be empty when set; omit the flag to use the HostedCluster spec.infraID")
	}

	// Preflight: resolve everything AWS teardown needs before any
	// hosting-cluster mutation. Once deletion starts, the HyperShift operator
	// takes the deletion path before it reaches infraID defaulting, so a
	// teardown that cannot run must abort here or the HostedCluster is left
	// terminating with nobody left to clean up its infrastructure.
	hc, err := getHostedClusterFromProxy(ctx, hubOpts, name)
	if err != nil {
		return err
	}
	if hc == nil {
		return fmt.Errorf("HostedCluster %q was not found on hosting cluster %q", name, hubOpts.HostingCluster)
	}
	if err := requireHostedClusterPlatform(hc, hypershiftv1beta1.AWSPlatform); err != nil {
		return err
	}
	applyHostedClusterInfra(cmd, destroyOpts, hc)
	if strings.TrimSpace(destroyOpts.InfraID) == "" {
		return fmt.Errorf("infrastructure ID is required for AWS teardown: HostedCluster %q has no spec.infraID and --infra-id is not set; nothing was deleted", name)
	}
	identity, err := resolveDeleteAWSAccountFn(ctx, destroyOpts.AWSPlatform.Credentials, destroyOpts.AWSPlatform.Region)
	if err != nil {
		return err
	}
	if err := verifyDeleteAWSAccount(identity.Account, hc); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "AWS teardown will run in account %s as %s (region %s)\n",
		identity.Account, identity.Arn, destroyOpts.AWSPlatform.Region)

	// The prefetched hc pins the object the mutations below may touch: the
	// platform, infraID, and account checks above ran against it, and the UID
	// guards inside reject a HostedCluster replaced in the meantime.
	hc, err = deleteHostedClusterForInfrastructureCleanup(ctx, hubOpts, name, hc, destroyOpts.ClusterGracePeriod, hypershiftv1beta1.AWSPlatform, cmd.OutOrStdout())
	if err != nil {
		return err
	}
	if err := destroyAWSInfraFn(ctx, destroyOpts); err != nil {
		return err
	}
	if err := removeHostingFinalizer(ctx, hubOpts, name, hc.UID); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "HostedCluster %q deleted from %s\n", name, hubOpts.HostingCluster)
	return nil
}

// validateDeleteAWSCredentials requires explicit STS credentials for AWS
// teardown. The AWS SDK default credential chain is deliberately not allowed:
// it can pick up an unrelated ambient profile, and teardown against the wrong
// account can report success while the real infrastructure remains.
func validateDeleteAWSCredentials(creds awsutil.AWSCredentialsOptions) error {
	if err := creds.ValidateProduct(); err != nil {
		return err
	}
	if _, err := os.Stat(creds.STSCredentialsFile); err != nil {
		return fmt.Errorf("read sts-creds file %q: %w", creds.STSCredentialsFile, err)
	}
	if _, err := awsutil.ParseSTSCredentialsFile(creds.STSCredentialsFile); err != nil {
		return fmt.Errorf("invalid sts-creds file %q: %w", creds.STSCredentialsFile, err)
	}
	return nil
}

// awsCallerIdentity is the AWS identity teardown will act as.
type awsCallerIdentity struct {
	Account string
	Arn     string
}

// resolveDeleteAWSAccountFn resolves the AWS account the delete credentials
// act as, before anything is deleted. Tests replace it.
var resolveDeleteAWSAccountFn = resolveDeleteAWSAccount

func resolveDeleteAWSAccount(ctx context.Context, creds awsutil.AWSCredentialsOptions, region string) (awsCallerIdentity, error) {
	cfg, err := creds.GetSession(ctx, "hcp-from-hub-delete-aws", nil, region)
	if err != nil {
		return awsCallerIdentity{}, fmt.Errorf("load AWS credentials: %w", err)
	}
	identity, err := sts.NewFromConfig(*cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return awsCallerIdentity{}, fmt.Errorf("verify AWS credentials: %w", err)
	}
	return awsCallerIdentity{
		Account: aws.ToString(identity.Account),
		Arn:     aws.ToString(identity.Arn),
	}, nil
}

// roleARNAccountRe extracts the account ID from an IAM role ARN such as
// arn:aws:iam::123456789012:role/my-role (any partition).
var roleARNAccountRe = regexp.MustCompile(`arn:[A-Za-z0-9-]*:iam::([0-9]{12}):`)

// hostedClusterAWSAccounts returns the AWS accounts referenced by the
// HostedCluster's platform role ARNs (spec.platform.aws.rolesRef), if any.
func hostedClusterAWSAccounts(hc *hypershiftv1beta1.HostedCluster) []string {
	if hc == nil || hc.Spec.Platform.AWS == nil {
		return nil
	}
	raw, err := json.Marshal(hc.Spec.Platform.AWS.RolesRef)
	if err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	var accounts []string
	for _, match := range roleARNAccountRe.FindAllStringSubmatch(string(raw), -1) {
		if _, ok := seen[match[1]]; !ok {
			seen[match[1]] = struct{}{}
			accounts = append(accounts, match[1])
		}
	}
	sort.Strings(accounts)
	return accounts
}

// verifyDeleteAWSAccount refuses teardown when the credentials act as an
// account the HostedCluster does not reference, so a wrong or unrelated
// profile cannot delete someone else's (or no one's) infrastructure. When the
// HostedCluster has no role ARNs to compare against, the account has already
// been printed and verification is skipped.
func verifyDeleteAWSAccount(account string, hc *hypershiftv1beta1.HostedCluster) error {
	accounts := hostedClusterAWSAccounts(hc)
	if len(accounts) == 0 {
		return nil
	}
	for _, want := range accounts {
		if want == account {
			return nil
		}
	}
	return fmt.Errorf(
		"the AWS credentials act as account %q, but HostedCluster %q references roles in account(s) %s; refusing to tear down infrastructure in the wrong account. Check --sts-creds and --role-arn",
		account, hc.Name, strings.Join(accounts, ", "))
}

// deleteHostedClusterForInfrastructureCleanup follows the hcp delete aws
// hosting-cluster sequence through the proxy: add the CLI finalizer, start
// deletion, and wait until that finalizer is the only one left. hc is the
// HostedCluster the caller prefetched (and validated teardown prerequisites
// against); every UID check pins that object, so a HostedCluster replaced
// between the caller's read and the mutations is never torn down.
func deleteHostedClusterForInfrastructureCleanup(ctx context.Context, opts *Options, name string, hc *hypershiftv1beta1.HostedCluster, timeout time.Duration, wantPlatform hypershiftv1beta1.PlatformType, out io.Writer) (*hypershiftv1beta1.HostedCluster, error) {
	if opts.HostingCluster == "" {
		return nil, fmt.Errorf("--hosting-cluster is required")
	}
	if hc == nil {
		return nil, fmt.Errorf("HostedCluster %q was not found on hosting cluster %q", name, opts.HostingCluster)
	}
	if err := requireHostedClusterPlatform(hc, wantPlatform); err != nil {
		return nil, err
	}
	uid := hc.UID
	if err := confirmHostedClusterUID(ctx, opts, name, uid); err != nil {
		return nil, err
	}
	if err := addCLIFinalizer(ctx, opts, hc); err != nil {
		return nil, err
	}
	if hc.DeletionTimestamp == nil {
		if err := confirmHostedClusterUID(ctx, opts, name, uid); err != nil {
			return nil, err
		}
		if err := runDelete(ctx, opts, name); err != nil {
			return nil, err
		}
	}
	if err := waitForCLIFinalizerOnly(ctx, opts, name, timeout, out); err != nil {
		return nil, err
	}
	hc, err := getHostedClusterFromProxy(ctx, opts, name)
	if err != nil {
		return nil, err
	}
	if hc == nil {
		return nil, fmt.Errorf("HostedCluster %q was not found on hosting cluster %q after waiting for cleanup", name, opts.HostingCluster)
	}
	if uid != "" && hc.UID != uid {
		return nil, fmt.Errorf("HostedCluster %q was replaced during delete (UID changed); aborting infrastructure teardown", name)
	}
	return hc, nil
}

func confirmHostedClusterUID(ctx context.Context, opts *Options, name string, wantUID types.UID) error {
	if wantUID == "" {
		return nil
	}
	hc, err := getHostedClusterFromProxy(ctx, opts, name)
	if err != nil {
		return err
	}
	if hc == nil {
		return fmt.Errorf("HostedCluster %q was not found on hosting cluster %q", name, opts.HostingCluster)
	}
	if hc.UID != wantUID {
		return fmt.Errorf("HostedCluster %q was replaced during delete (UID changed); aborting", name)
	}
	return nil
}

func requireHostedClusterPlatform(hc *hypershiftv1beta1.HostedCluster, want hypershiftv1beta1.PlatformType) error {
	if hc == nil {
		return fmt.Errorf("hosted cluster is nil")
	}
	got := hc.Spec.Platform.Type
	if got == want {
		return nil
	}
	return fmt.Errorf("HostedCluster %q is platform %q, not %q; use %s",
		hc.Name, got, want, deleteSubcommandForPlatform(got))
}

func deleteSubcommandForPlatform(platform hypershiftv1beta1.PlatformType) string {
	switch platform {
	case hypershiftv1beta1.AWSPlatform:
		return "`hcp from-hub delete aws`"
	case hypershiftv1beta1.KubevirtPlatform:
		return "`hcp from-hub delete kubevirt`"
	default:
		return fmt.Sprintf("a platform-specific destroy command for %q", platform)
	}
}

func applyHostedClusterInfra(cmd *cobra.Command, destroyOpts *core.DestroyOptions, hc *hypershiftv1beta1.HostedCluster) {
	if hc == nil || destroyOpts == nil {
		return
	}
	if cmd != nil && !cmd.Flags().Changed("infra-id") && hc.Spec.InfraID != "" {
		destroyOpts.InfraID = hc.Spec.InfraID
	}
	if cmd != nil && !cmd.Flags().Changed("region") && hc.Spec.Platform.AWS != nil && hc.Spec.Platform.AWS.Region != "" {
		destroyOpts.AWSPlatform.Region = hc.Spec.Platform.AWS.Region
	}
	if cmd != nil && !cmd.Flags().Changed("base-domain") && hc.Spec.DNS.BaseDomain != "" {
		destroyOpts.AWSPlatform.BaseDomain = hc.Spec.DNS.BaseDomain
	}
	if hc.Spec.DNS.BaseDomainPrefix != nil {
		if *hc.Spec.DNS.BaseDomainPrefix == "" {
			destroyOpts.AWSPlatform.BaseDomainPrefix = "none"
		} else {
			destroyOpts.AWSPlatform.BaseDomainPrefix = *hc.Spec.DNS.BaseDomainPrefix
		}
	}
}

func addCLIFinalizer(ctx context.Context, opts *Options, hc *hypershiftv1beta1.HostedCluster) error {
	if hc == nil {
		return fmt.Errorf("hosted cluster is nil")
	}
	for _, finalizer := range hc.Finalizers {
		if finalizer == cliDestroyFinalizer {
			return nil
		}
	}
	if err := patchHostedClusterFinalizers(ctx, opts, hc.Name, "add"); err != nil {
		return fmt.Errorf("add CLI finalizer on hosting cluster: %w", err)
	}
	return nil
}

func waitForCLIFinalizerOnly(ctx context.Context, opts *Options, name string, timeout time.Duration, out io.Writer) error {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	fmt.Fprintf(out,
		"Waiting for HostedCluster %q on %q: the HyperShift operator must finish on-cluster cleanup and remove %q.\n",
		name, opts.HostingCluster, hostingClusterFinalizer,
	)
	fmt.Fprintf(out,
		"The CLI will continue once only %q remains (current poll every %s, timeout %s). Cloud teardown has not started yet—do not interrupt.\n",
		cliDestroyFinalizer, finalizerPollInterval, timeout.Round(time.Second),
	)
	fmt.Fprintf(out, "To allow more time, re-run with a longer --cluster-grace-period.\n")

	var (
		lastFinalizers string
		lastStatus     time.Time
	)
	err := wait.PollUntilContextTimeout(ctx, finalizerPollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		hc, err := getHostedClusterFromProxy(ctx, opts, name)
		if err != nil {
			return false, err
		}
		if hc == nil {
			return false, fmt.Errorf("HostedCluster %q disappeared before only the CLI finalizer remained", name)
		}
		ready := len(hc.Finalizers) == 1 && hc.Finalizers[0] == cliDestroyFinalizer
		if !ready {
			report := strings.Join(hc.Finalizers, ", ")
			now := time.Now()
			if report != lastFinalizers || lastStatus.IsZero() || now.Sub(lastStatus) >= finalizerWaitStatusInterval {
				fmt.Fprintf(out, "  Waiting: finalizers on hosting cluster are [%s]\n", report)
				lastFinalizers = report
				lastStatus = now
			}
		}
		return ready, nil
	})
	if err != nil {
		return fmt.Errorf("hosted cluster %q was not finalized on %s, aborting delete: %w", name, opts.HostingCluster, err)
	}
	fmt.Fprintf(out, "HostedCluster %q is ready for cloud teardown (only %q remains).\n", name, cliDestroyFinalizer)
	return nil
}

func runDelete(ctx context.Context, opts *Options, name string) error {
	if opts.HostingCluster == "" {
		return fmt.Errorf("--hosting-cluster is required")
	}

	httpClient, host, err := buildHTTPClient(opts)
	if err != nil {
		return err
	}

	url := hostedClusterURL(host, opts.Namespace, name, opts.HostingCluster)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("DELETE request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("server returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// destroyAWSInfra destroys AWS VPC infrastructure and IAM resources for the
// given DestroyOptions. It calls the infra and IAM destroy functions directly,
// bypassing core.DestroyCluster so hosting-cluster finalizer handling stays on
// the proxy path.
func destroyAWSInfra(ctx context.Context, o *core.DestroyOptions) error {
	var errs []error

	o.Log.Info("Destroying infrastructure", "infraID", o.InfraID)
	destroyInfraOpts := awsinfra.DestroyInfraOptions{
		Region:              o.AWSPlatform.Region,
		InfraID:             o.InfraID,
		AWSCredentialsOpts:  &awsinfra.DelegatedAWSCredentialOptions{AWSCredentialsOpts: &o.AWSPlatform.Credentials},
		Name:                o.Name,
		BaseDomain:          o.AWSPlatform.BaseDomain,
		BaseDomainPrefix:    o.AWSPlatform.BaseDomainPrefix,
		AwsInfraGracePeriod: o.AWSPlatform.AwsInfraGracePeriod,
		Log:                 o.Log,
	}
	if err := runDestroyInfra(ctx, &destroyInfraOpts); err != nil {
		errs = append(errs, fmt.Errorf("failed to destroy infrastructure: %w", err))
	}

	if !o.AWSPlatform.PreserveIAM {
		o.Log.Info("Destroying IAM", "infraID", o.InfraID)
		destroyIAMOpts := awsinfra.DestroyIAMOptions{
			Region:             o.AWSPlatform.Region,
			AWSCredentialsOpts: o.AWSPlatform.Credentials,
			InfraID:            o.InfraID,
			Log:                o.Log,
		}
		if err := runDestroyIAM(ctx, &destroyIAMOpts); err != nil {
			errs = append(errs, fmt.Errorf("failed to destroy IAM: %w", err))
		}
	}

	if err := utilerrors.NewAggregate(errs); err != nil {
		return err
	}
	o.Log.Info("Successfully destroyed cluster infrastructure", "name", o.Name, "infraID", o.InfraID)
	return nil
}
