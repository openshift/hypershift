package fromhub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hypershiftaws "github.com/openshift/hypershift/cmd/cluster/aws"
	"github.com/openshift/hypershift/cmd/cluster/core"
	hcpkubevirt "github.com/openshift/hypershift/cmd/cluster/kubevirt"
	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"sigs.k8s.io/yaml"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const (
	// LabelFromHubCLI marks every resource created via `hcp from-hub create`.
	LabelFromHubCLI      = "hcp.ocm.io/created-by"
	LabelFromHubCLIValue = "from-hub-cli"

	// LabelHostedCluster records the owning HostedCluster name on every related resource.
	LabelHostedCluster = "hcp.ocm.io/hostedcluster"
)

// supportedCoreFlags is the Dev/Tech Preview allow-list of core create flags.
// Flags bound by core.BindOptions that are not in this set are hidden and rejected.
// --namespace is allow-listed but bound once, on the from-hub command.
var supportedCoreFlags = map[string]struct{}{
	"namespace":                         {},
	"name":                              {},
	"base-domain":                       {},
	"base-domain-prefix":                {},
	"external-dns-domain":               {},
	"network-type":                      {},
	"release-image":                     {},
	"pull-secret":                       {},
	"control-plane-availability-policy": {},
	"ssh-key":                           {},
	"additional-trust-bundle":           {},
	"image-content-sources":             {},
	"node-pool-replicas":                {},
	"node-drain-timeout":                {},
	"node-volume-detach-timeout":        {},
	"annotations":                       {},
	"labels":                            {},
	"fips":                              {},
	"auto-repair":                       {},
	"infra-availability-policy":         {},
	"generate-ssh":                      {},
	"etcd-storage-class":                {},
	"etcd-storage-size":                 {},
	"etcd-shard":                        {},
	"infra-id":                          {},
	"service-cidr":                      {},
	"cluster-cidr":                      {},
	"machine-cidr":                      {},
	"default-dual":                      {},
	"node-selector":                     {},
	"pods-labels":                       {},
	"toleration":                        {},
	"node-upgrade-type":                 {},
	"olm-catalog-placement":             {},
	"olm-disable-default-sources":       {},
	"arch":                              {},
	"pausedUntil":                       {},
	"release-stream":                    {},
	"feature-set":                       {},
	"disable-cluster-capabilities":      {},
	"enable-cluster-capabilities":       {},
	"kas-dns-name":                      {},
	"kas-service-annotations":           {},
	"kas-load-balancer-class":           {},
	"disable-multi-network":             {},
	"ovn-kubernetes-mtu":                {},
	"version-check":                     {},
	"allocate-node-cidrs":               {},
}

// disallowedCoreFlagReasons explains flags that are inherited from core create
// and are wrong or meaningless for from-hub. Any other core flag not in
// supportedCoreFlags is rejected with a generic allow-list error.
var disallowedCoreFlagReasons = map[string]string{
	"kubeconfig":       "from-hub authenticates to the hub with --hub-kubeconfig and must not point core create at a cluster kubeconfig",
	"wait":             "from-hub create always renders and POSTs via the HCP proxy; it never blocks waiting for cluster readiness",
	"timeout":          "has no effect without --wait, which is not supported for from-hub",
	"render":           "from-hub create always renders internally before posting to the proxy; standalone rendering is not supported",
	"render-into":      "from-hub create always renders into a temporary file before posting to the proxy; a custom render destination is not supported",
	"render-sensitive": "from-hub create always renders secrets internally so they can be posted to the proxy; this flag has no additional effect",
}

// coreCreateFlagNames is every flag core.BindOptions registers.
var coreCreateFlagNames = map[string]struct{}{}

func init() {
	names := pflag.NewFlagSet("core-flag-names", pflag.ContinueOnError)
	core.BindOptions(&core.RawCreateOptions{}, names)
	names.VisitAll(func(f *pflag.Flag) {
		coreCreateFlagNames[f.Name] = struct{}{}
	})
}

// unsupportedFlag names a platform flag that is wrong for from-hub.
type unsupportedFlag struct {
	name   string
	reason string
}

// awsUnsupportedFlags apply only to `hcp from-hub create aws`.
var awsUnsupportedFlags = []unsupportedFlag{
	{"secret-creds", "reads AWS credentials from a Kubernetes Secret via the default kubeconfig context, which is the hub for from-hub, not the hosting cluster; use --pull-secret, --sts-creds, and --role-arn (local files) instead"},
}

func hideFlags(flags *pflag.FlagSet, unsupported []unsupportedFlag) {
	for _, f := range unsupported {
		_ = flags.MarkHidden(f.name)
	}
}

func rejectFlags(cmd *cobra.Command, unsupported []unsupportedFlag) error {
	for _, f := range unsupported {
		if cmd.Flags().Changed(f.name) {
			return fmt.Errorf("--%s is not supported for `hcp from-hub create`: %s", f.name, f.reason)
		}
	}
	return nil
}

// bindCoreCreateFlags registers the core create flags from-hub reuses.
// --namespace is omitted because the from-hub command already binds it.
// Flags outside supportedCoreFlags stay registered so an explicit value can
// be rejected with a clear error, and they are hidden from --help.
func bindCoreCreateFlags(opts *core.RawCreateOptions, flags *pflag.FlagSet) {
	all := pflag.NewFlagSet("core", pflag.ContinueOnError)
	core.BindOptions(opts, all)
	all.VisitAll(func(f *pflag.Flag) {
		if f.Name == "namespace" {
			return
		}
		flags.AddFlag(f)
		if _, ok := supportedCoreFlags[f.Name]; !ok {
			_ = flags.MarkHidden(f.Name)
		}
	})
}

func rejectDisallowedCoreFlags(cmd *cobra.Command) error {
	var problems []string
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if !f.Changed {
			return
		}
		if _, ok := supportedCoreFlags[f.Name]; ok {
			return
		}
		if _, isCore := coreCreateFlagNames[f.Name]; !isCore {
			return
		}
		reason := disallowedCoreFlagReasons[f.Name]
		if reason == "" {
			reason = "it is not on the from-hub core flag allow-list; use hcp with a hosting-cluster kubeconfig for flags outside that set"
		}
		problems = append(problems, fmt.Sprintf("--%s is not supported for `hcp from-hub create`: %s", f.Name, reason))
	})
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(problems, "\n"))
}

// newCreateCommand returns `hcp from-hub create` for the Dev/Tech Preview platforms.
func newCreateCommand(hubOpts *Options) *cobra.Command {
	coreOpts := core.DefaultOptions()
	coreOpts.ReleaseStream = config.DefaultReleaseStream
	coreOpts.ControlPlaneAvailabilityPolicy = string(hypershiftv1beta1.HighlyAvailable)

	cmd := &cobra.Command{
		Use:          "create",
		Short:        "Create a HostedCluster via the hub HCP proxy",
		Long:         "Render HostedCluster resources for aws or kubevirt and apply them to the hosting cluster via the hypershift-addon-operator HCP proxy. Other platforms are rejected until a later phase.",
		SilenceUsage: true,
		Run: func(cmd *cobra.Command, args []string) {
			_ = cmd.Help()
		},
	}

	bindCoreCreateFlags(coreOpts, cmd.PersistentFlags())
	_ = cmd.MarkPersistentFlagRequired("base-domain")

	cmd.AddCommand(newCreateAWSCommand(hubOpts, coreOpts))
	cmd.AddCommand(newCreateKubevirtCommand(hubOpts, coreOpts))

	return cmd
}

func newCreateAWSCommand(hubOpts *Options, coreOpts *core.RawCreateOptions) *cobra.Command {
	awsOpts := hypershiftaws.DefaultOptions()
	oidc := fromHubAWSOIDC{}

	cmd := &cobra.Command{
		Use:          "aws",
		Short:        "Create a HostedCluster on AWS via the hub HCP proxy",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectFlags(cmd, awsUnsupportedFlags); err != nil {
				return err
			}
			if err := requireHostingCluster(hubOpts); err != nil {
				return err
			}
			if err := hypershiftaws.ValidateProductCredentialInfo(cmd.Context(), awsOpts.Credentials, "", hubOpts.Namespace, nil); err != nil {
				return fmt.Errorf("AWS credentials for `hcp from-hub create aws`: %w", err)
			}
			if err := oidc.validate(); err != nil {
				return err
			}
			return runViaProxy(cmd, hubOpts, coreOpts, awsOpts, fromHubOIDCClientProvider(oidc))
		},
	}
	hypershiftaws.BindOptions(awsOpts, cmd.Flags())
	cmd.Flags().StringVar(&oidc.BucketName, "oidc-storage-provider-s3-bucket-name", "",
		"Name of the S3 bucket that stores OIDC discovery documents on the hosting cluster (required for from-hub; copy from kube-public/oidc-storage-provider-s3-config)")
	cmd.Flags().StringVar(&oidc.Region, "oidc-storage-provider-s3-region", "",
		"Region of the S3 bucket that stores OIDC discovery documents on the hosting cluster (required for from-hub)")
	hideFlags(cmd.Flags(), awsUnsupportedFlags)
	return cmd
}

func requireHostingCluster(opts *Options) error {
	if opts == nil || strings.TrimSpace(opts.HostingCluster) == "" {
		return fmt.Errorf("--hosting-cluster is required")
	}
	return nil
}

// requireAWSOIDCS3Flags rejects AWS from-hub create when OIDC S3 flags are
// omitted. Values are passed to IAM creation through an in-memory stand-in for
// kube-public/oidc-storage-provider-s3-config so the hub kubeconfig is not used.
func requireAWSOIDCS3Flags(bucketName, region string) error {
	var missing []string
	if strings.TrimSpace(bucketName) == "" {
		missing = append(missing, "--oidc-storage-provider-s3-bucket-name")
	}
	if strings.TrimSpace(region) == "" {
		missing = append(missing, "--oidc-storage-provider-s3-region")
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%s required for `hcp from-hub create aws`: copy name and region from kube-public/oidc-storage-provider-s3-config on the hosting cluster; from-hub does not read that ConfigMap from the hub", strings.Join(missing, " and "))
}

func newCreateKubevirtCommand(hubOpts *Options, coreOpts *core.RawCreateOptions) *cobra.Command {
	kvOpts := hcpkubevirt.DefaultOptions()

	cmd := &cobra.Command{
		Use:          "kubevirt",
		Short:        "Create a HostedCluster on KubeVirt via the hub HCP proxy",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runViaProxy(cmd, hubOpts, coreOpts, kvOpts, nil)
		},
	}
	hcpkubevirt.BindOptions(kvOpts, cmd.Flags())
	return cmd
}

// prepareCoreCreate forces core off the hub kubeconfig and, when requested,
// resolves --version-check and --release-stream through the version-metadata proxy.
func prepareCoreCreate(ctx context.Context, hubOpts *Options, coreOpts *core.RawCreateOptions) error {
	if hubOpts == nil || coreOpts == nil {
		return fmt.Errorf("from-hub create options are required")
	}
	wantVersionCheck := coreOpts.VersionCheck
	releaseStream := coreOpts.ReleaseStream
	releaseImage := coreOpts.ReleaseImage

	coreOpts.VersionCheck = false
	coreOpts.ReleaseStream = ""
	coreOpts.Namespace = hubOpts.Namespace
	coreOpts.Render = true
	coreOpts.RenderSensitive = true

	needMetadata := wantVersionCheck || (releaseStream != "" && releaseImage == "")
	if !needMetadata {
		return nil
	}
	if err := requireHostingCluster(hubOpts); err != nil {
		return err
	}
	meta, err := fetchHostingVersionMetadata(ctx, hubOpts)
	if err != nil {
		return fmt.Errorf("failed to get hosting version metadata from the proxy: %w", err)
	}
	if wantVersionCheck {
		if err := ensureCLIVersionMatchesHostingMeta(meta); err != nil {
			return err
		}
	}
	if releaseStream != "" && releaseImage == "" {
		image, err := resolveReleaseImageForStream(ctx, releaseStream, meta.SupportedVersions)
		if err != nil {
			return fmt.Errorf("failed to resolve --release-stream %q from hosting supported versions: %w", releaseStream, err)
		}
		if image == "" {
			return fmt.Errorf("failed to resolve --release-stream %q: resolver returned an empty pull spec", releaseStream)
		}
		coreOpts.ReleaseImage = image
	}
	return nil
}

func createNamespace(opts *Options, hcNamespace string) (string, error) {
	if opts == nil || opts.Namespace == "" {
		return "", fmt.Errorf("--namespace is required")
	}
	if hcNamespace != "" && hcNamespace != opts.Namespace {
		return "", fmt.Errorf("rendered HostedCluster namespace %q does not match --namespace %q", hcNamespace, opts.Namespace)
	}
	return opts.Namespace, nil
}

// createCluster renders HostedCluster resources. Tests replace it so from-hub
// create can be exercised without AWS or KubeVirt provisioning.
var createCluster = core.CreateCluster

// runViaProxy renders resources using core.CreateCluster (render mode) and
// POSTs the result to the hosting cluster via the HCP proxy.
func runViaProxy(cmd *cobra.Command, hubOpts *Options, coreOpts *core.RawCreateOptions, platformOpts core.PlatformValidator, mgmtClientProvider *core.ClientProvider) error {
	if err := rejectDisallowedCoreFlags(cmd); err != nil {
		return err
	}
	if err := requireHostingCluster(hubOpts); err != nil {
		return err
	}
	if err := ensureHostedClusterAbsent(cmd.Context(), hubOpts, coreOpts.Name); err != nil {
		return err
	}
	if err := prepareCoreCreate(cmd.Context(), hubOpts, coreOpts); err != nil {
		return err
	}

	tmp, err := os.CreateTemp("", "hcp-render-*.yaml")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if removeErr := os.Remove(tmpName); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: failed to remove render file %s: %v\n", tmpName, removeErr)
		}
	}()
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	coreOpts.RenderInto = tmpName

	clientProvider := mgmtClientProvider
	if clientProvider == nil {
		clientProvider = core.ResolveClientProvider()
	}
	if err := createCluster(cmd.Context(), coreOpts, platformOpts, clientProvider); err != nil {
		return fmt.Errorf("render resources: %w", err)
	}

	req, err := buildRequestFromFile(tmpName)
	if err != nil {
		return err
	}

	if err := stampFromHubLabels(&req); err != nil {
		return err
	}
	return postToProxy(cmd, hubOpts, req)
}

// buildRequestFromFile parses a multi-document YAML file rendered by
// core.CreateCluster in render mode and returns a CreateRequest.
// Any object whose Kind isn't HostedCluster, NodePool, or Secret is preserved
// in ExtraObjects instead of being silently dropped.
func buildRequestFromFile(filename string) (CreateRequest, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return CreateRequest{}, fmt.Errorf("read %s: %w", filename, err)
	}

	var (
		hc      *hypershiftv1beta1.HostedCluster
		nps     []*hypershiftv1beta1.NodePool
		secrets []corev1.Secret
		extras  []runtime.RawExtension
	)

	docs, err := splitYAMLDocs(data)
	if err != nil {
		return CreateRequest{}, err
	}
	for _, doc := range docs {
		var typeMeta metav1.TypeMeta
		if err := yaml.Unmarshal(doc, &typeMeta); err != nil {
			return CreateRequest{}, fmt.Errorf("parse rendered YAML document: %w", err)
		}
		if typeMeta.Kind == "" {
			return CreateRequest{}, fmt.Errorf("rendered YAML document is missing kind")
		}

		switch typeMeta.Kind {
		case "Namespace", "List":
			// Proxy creates the HostedCluster namespace; Namespace must not be extraObjects.
			continue
		case "HostedCluster":
			hc = &hypershiftv1beta1.HostedCluster{}
			if err := yaml.Unmarshal(doc, hc); err != nil {
				return CreateRequest{}, fmt.Errorf("parse HostedCluster: %w", err)
			}
		case "NodePool":
			np := &hypershiftv1beta1.NodePool{}
			if err := yaml.Unmarshal(doc, np); err != nil {
				return CreateRequest{}, fmt.Errorf("parse NodePool: %w", err)
			}
			nps = append(nps, np)
		case "Secret":
			var secret corev1.Secret
			if err := yaml.Unmarshal(doc, &secret); err != nil {
				return CreateRequest{}, fmt.Errorf("parse Secret: %w", err)
			}
			secrets = append(secrets, secret)
		default:
			jsonDoc, err := yaml.YAMLToJSON(doc)
			if err != nil {
				return CreateRequest{}, fmt.Errorf("parse %s: %w", typeMeta.Kind, err)
			}
			extras = append(extras, runtime.RawExtension{Raw: jsonDoc})
		}
	}

	if hc == nil {
		return CreateRequest{}, fmt.Errorf("no HostedCluster found in rendered output")
	}
	if len(secrets) == 0 {
		return CreateRequest{}, fmt.Errorf("no Secrets found in rendered output; ensure --pull-secret is set")
	}

	return CreateRequest{
		HostedCluster: hc,
		NodePools:     nps,
		Secrets:       secrets,
		ExtraObjects:  extras,
	}, nil
}

// postToProxy marshals req and POSTs it to the HCP proxy via the hub kube-apiserver.
func postToProxy(cmd *cobra.Command, opts *Options, req CreateRequest) error {
	hcNamespace := ""
	if req.HostedCluster != nil {
		hcNamespace = req.HostedCluster.Namespace
	}
	ns, err := createNamespace(opts, hcNamespace)
	if err != nil {
		return err
	}

	httpClient, host, err := buildHTTPClient(opts)
	if err != nil {
		return err
	}

	url := hostedClusterURL(host, ns, "", opts.HostingCluster)
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build POST request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		// The request outcome is unknown: a timeout can mean the proxy
		// created the HostedCluster but the response was lost.
		return fmt.Errorf("POST to proxy: %w%s", err, createRecoverySuffix(cmd.Context(), opts, req))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		raw, readErr := io.ReadAll(resp.Body)
		msg := fmt.Sprintf("proxy returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		if readErr != nil {
			msg = fmt.Sprintf("%s (read response body: %v)", msg, readErr)
		}
		return fmt.Errorf("%s%s", msg, createRecoverySuffix(cmd.Context(), opts, req))
	}

	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return fmt.Errorf("read create response: %w", readErr)
	}
	// 201 reports partial creation as warnings plus the NodePools that were
	// actually created; fail the command so automation does not proceed with
	// a cluster that has no worker nodes.
	created, checkable := decodeCreateResponse(raw)
	missing := missingNodePoolNames(req, created.NodePools)
	if checkable && (len(created.Warnings) > 0 || len(missing) > 0) {
		for _, warning := range created.Warnings {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
		}
		if len(missing) == 0 {
			missing = []string{"<unknown>"}
		}
		return fmt.Errorf(
			"HostedCluster %q was created on %s, but NodePools %s were not created, so the cluster has no nodes from these pools. Re-running create will not fix this (the HostedCluster already exists); delete the cluster (`hcp from-hub delete`) and create again",
			req.HostedCluster.Name, opts.HostingCluster, strings.Join(missing, ", "))
	}

	fmt.Fprintf(cmd.OutOrStdout(), "HostedCluster %q created on %s\n", req.HostedCluster.Name, opts.HostingCluster)
	return nil
}

// createResponse is the part of the proxy's 201 create response the CLI acts
// on: the NodePools that were created and any warnings about pools that were
// not.
type createResponse struct {
	NodePools []hypershiftv1beta1.NodePool `json:"nodePools,omitempty"`
	Warnings  []string                     `json:"warnings,omitempty"`
}

// decodeCreateResponse decodes the proxy's 201 create response. checkable
// reports whether the response carried a ResourceBundle the CLI can verify
// NodePool creation against; responses with neither a nodePools nor a
// warnings field (for example from older proxies) are not checkable.
func decodeCreateResponse(raw []byte) (created createResponse, checkable bool) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return createResponse{}, false
	}
	_, hasWarnings := probe["warnings"]
	_, hasNodePools := probe["nodePools"]
	if !hasWarnings && !hasNodePools {
		return createResponse{}, false
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		return createResponse{}, false
	}
	return created, true
}

// missingNodePoolNames returns the requested NodePool names that are absent
// from the created pools in the proxy response.
func missingNodePoolNames(req CreateRequest, created []hypershiftv1beta1.NodePool) []string {
	createdNames := make(map[string]struct{}, len(created))
	for i := range created {
		createdNames[created[i].Name] = struct{}{}
	}
	var missing []string
	for _, np := range req.NodePools {
		if np == nil {
			continue
		}
		if _, ok := createdNames[np.Name]; !ok {
			missing = append(missing, np.Name)
		}
	}
	return missing
}

// createRecoverySuffix checks the hosting cluster for the HostedCluster after
// an ambiguous create outcome (a transport error, or a status the CLI does not
// treat as success) and returns guidance based on what it finds. It never
// recommends destroying infrastructure: when the outcome cannot be determined,
// that advice could target infrastructure a live cluster is using.
func createRecoverySuffix(ctx context.Context, opts *Options, req CreateRequest) string {
	if req.HostedCluster == nil {
		return ""
	}
	name := strings.TrimSpace(req.HostedCluster.Name)
	if name == "" {
		return ""
	}
	hc, err := getHostedClusterFromProxy(ctx, opts, name)
	switch {
	case err != nil:
		return fmt.Sprintf("; the outcome could not be determined: %v. Check whether HostedCluster %q exists on hosting cluster %q before retrying", err, name, opts.HostingCluster)
	case hc == nil:
		return fmt.Sprintf("; HostedCluster %q was not found on hosting cluster %q, so nothing was created and it is safe to retry", name, opts.HostingCluster)
	case strings.TrimSpace(hc.Spec.InfraID) != "" && strings.TrimSpace(req.HostedCluster.Spec.InfraID) != "" && strings.TrimSpace(hc.Spec.InfraID) != strings.TrimSpace(req.HostedCluster.Spec.InfraID):
		return fmt.Sprintf("; a HostedCluster named %q already exists on hosting cluster %q with infra-id %q (this request would have used %q); do not re-run create", name, opts.HostingCluster, hc.Spec.InfraID, req.HostedCluster.Spec.InfraID)
	default:
		return fmt.Sprintf("; HostedCluster %q exists on hosting cluster %q, so the create did reach the hosting cluster and re-running create will fail with 'already exists'. Use `hcp from-hub delete` to remove the cluster if that is what you want", name, opts.HostingCluster)
	}
}

// stampFromHubLabels adds hcp.ocm.io/created-by and hcp.ocm.io/hostedcluster
// to every resource in the request.
func stampFromHubLabels(req *CreateRequest) error {
	if req == nil {
		return fmt.Errorf("create request is nil")
	}
	hcName := ""
	if req.HostedCluster != nil {
		hcName = req.HostedCluster.Name
	}

	addLabels := func(l map[string]string) map[string]string {
		if l == nil {
			l = map[string]string{}
		}
		l[LabelFromHubCLI] = LabelFromHubCLIValue
		if hcName != "" {
			l[LabelHostedCluster] = hcName
		}
		return l
	}

	if req.HostedCluster != nil {
		req.HostedCluster.Labels = addLabels(req.HostedCluster.Labels)
	}
	for i := range req.NodePools {
		if req.NodePools[i] != nil {
			req.NodePools[i].Labels = addLabels(req.NodePools[i].Labels)
		}
	}
	for i := range req.Secrets {
		req.Secrets[i].Labels = addLabels(req.Secrets[i].Labels)
	}
	for i := range req.ExtraObjects {
		u := &unstructured.Unstructured{}
		if err := json.Unmarshal(req.ExtraObjects[i].Raw, u); err != nil {
			return fmt.Errorf("label extra object %d: %w", i, err)
		}
		u.SetLabels(addLabels(u.GetLabels()))
		raw, err := json.Marshal(u)
		if err != nil {
			return fmt.Errorf("marshal labeled extra object %d: %w", i, err)
		}
		req.ExtraObjects[i].Raw = raw
	}
	return nil
}

func ensureHostedClusterAbsent(ctx context.Context, hubOpts *Options, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	existing, err := getHostedClusterFromProxy(ctx, hubOpts, name)
	if err != nil {
		return fmt.Errorf("check for existing HostedCluster: %w", err)
	}
	if existing != nil {
		return fmt.Errorf("HostedCluster %q already exists on hosting cluster %q", name, hubOpts.HostingCluster)
	}
	return nil
}

// splitYAMLDocs splits a multi-document YAML byte slice on document
// boundaries without rewriting indentation.
func splitYAMLDocs(data []byte) ([][]byte, error) {
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var docs [][]byte
	for {
		doc, err := reader.Read()
		if len(bytes.TrimSpace(doc)) > 0 {
			docs = append(docs, doc)
		}
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("parse YAML document: %w", err)
		}
	}
}

// splitYAMLDocsForEdit splits edited YAML and ignores leading comment header lines.
func splitYAMLDocsForEdit(data []byte) ([][]byte, error) {
	docs, err := splitYAMLDocs(data)
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, doc := range docs {
		trimmed := bytes.TrimSpace(doc)
		if len(trimmed) == 0 {
			continue
		}
		if isCommentOnlyYAMLDoc(trimmed) {
			continue
		}
		out = append(out, stripLeadingYAMLCommentLines(doc))
	}
	return out, nil
}

func isCommentOnlyYAMLDoc(doc []byte) bool {
	hasContent := false
	for _, line := range bytes.Split(doc, []byte("\n")) {
		trim := bytes.TrimSpace(line)
		if len(trim) == 0 {
			continue
		}
		hasContent = true
		if trim[0] != '#' {
			return false
		}
	}
	return hasContent
}

func stripLeadingYAMLCommentLines(doc []byte) []byte {
	lines := bytes.Split(doc, []byte("\n"))
	start := 0
	for start < len(lines) {
		trim := bytes.TrimSpace(lines[start])
		if len(trim) == 0 || trim[0] == '#' {
			start++
			continue
		}
		break
	}
	if start >= len(lines) {
		return nil
	}
	return bytes.Join(lines[start:], []byte("\n"))
}
