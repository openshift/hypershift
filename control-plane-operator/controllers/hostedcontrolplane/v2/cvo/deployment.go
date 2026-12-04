package cvo

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	consoleoperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/consoleoperator"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	hyperapi "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/awsutil"
	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/rhobsmonitoring"

	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/blang/semver"
)

func (cvo *clusterVersionOperator) adaptDeployment(cpContext component.WorkloadContext, deployment *appsv1.Deployment) error {
	enableMetricsAccess := cvo.isManagementClusterMetricsAccessEnabled(cpContext)

	if enableMetricsAccess {
		if deployment.Spec.Template.Labels == nil {
			deployment.Spec.Template.Labels = map[string]string{}
		}
		deployment.Spec.Template.Labels[config.NeedMetricsServerAccessLabel] = "true"

		// Set annotation to enable automountServiceAccountToken for metrics endpoint access
		if deployment.Spec.Template.Annotations == nil {
			deployment.Spec.Template.Annotations = map[string]string{}
		}
		deployment.Spec.Template.Annotations[config.NeedMetricsServerAccessLabel] = "true"

		deployment.Spec.Template.Spec.ServiceAccountName = ComponentName
	}

	featureSet := cpContext.HCP.Spec.Configuration.GetFeatureGateSelection().FeatureSet
	featureSetForPayloadFilter := featureSet
	if featureSetForPayloadFilter == "" {
		// Explicitly set to `Default` as that is how the annotation value is represented in the manifests.
		featureSetForPayloadFilter = "Default"
	}

	releaseVersion, err := semver.Parse(cpContext.ReleaseImageProvider.Version())
	if err != nil {
		return fmt.Errorf("failed to parse control plane release version: %w", err)
	}

	// The console-operator deployment is omitted and its guest operands are
	// removed only when the shared placement gate says the console-operator
	// will run as a control-plane component; otherwise a pre-existing cluster
	// must be a no-op and keeps its in-guest console-operator.
	var consolePlacementEnabled bool
	if consoleoperatorv2.ConsolePlacementRequested(cpContext.HCP) {
		gateEnabled := featuregates.Gate().Enabled(featuregates.ConsolePlacement)
		consolePlacementEnabled = consoleoperatorv2.EvaluateConsolePlacement(cpContext.HCP, cpContext.UserReleaseImageProvider.Version(), gateEnabled, cpContext.ImageOverrides).Enabled
	}

	// The CVO prepare-payload script needs the ReleaseImage digest for disconnected environments.
	// The payload manifests must always come from the data plane (spec.release) payload:
	// they are applied to the hosted cluster data plane, which must not follow
	// spec.controlPlaneRelease. Using the control plane payload here would deploy
	// data plane operands from the control plane payload and leak its version on
	// the ClusterOperators the CVO reports for them.
	dataPlaneReleaseImage, err := discoverCVOReleaseImage(cpContext)
	if err != nil {
		return fmt.Errorf("failed to discover CVO release image: %w", err)
	}

	podspec.UpdateContainer("prepare-payload", deployment.Spec.Template.Spec.InitContainers, func(c *corev1.Container) {
		c.Args = []string{
			"-c",
			preparePayloadScript(cpContext.HCP.Spec.Platform.Type, reconcilerpolicy.HCPOAuthEnabled(cpContext.HCP), featureSetForPayloadFilter, consolePlacementEnabled),
		}
		c.Image = dataPlaneReleaseImage
	})

	// the ClusterVersion resource is created by the CVO bootstrap container.
	// we marshal it to json as a means to validate its formatting, which protects
	// us against easily preventable mistakes, such as typos.
	cv := &configv1.ClusterVersion{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterVersion",
			APIVersion: "config.openshift.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "version",
		},
		Spec: configv1.ClusterVersionSpec{
			ClusterID: configv1.ClusterID(cpContext.HCP.Spec.ClusterID),
		},
	}
	cv.Spec.Capabilities = &configv1.ClusterVersionCapabilitiesSpec{
		BaselineCapabilitySet:         configv1.ClusterVersionCapabilitySetNone,
		AdditionalEnabledCapabilities: capabilities.CalculateEnabledCapabilities(cpContext.HCP.Spec.Capabilities, releaseVersion),
	}
	clusterVersionJSON, err := json.Marshal(cv)
	if err != nil {
		return err
	}
	podspec.UpdateContainer("bootstrap", deployment.Spec.Template.Spec.InitContainers, func(c *corev1.Container) {
		c.Env = append(c.Env, corev1.EnvVar{
			Name:  "CLUSTER_VERSION_JSON",
			Value: string(clusterVersionJSON),
		})
	})

	tlsArgs, err := config.TLSArgs(cpContext.HCP.Spec.Configuration.GetTLSSecurityProfile())
	if err != nil {
		return err
	}

	podspec.UpdateContainer(ComponentName, deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
		podspec.UpsertEnvVar(c, corev1.EnvVar{
			Name:  "RELEASE_IMAGE",
			Value: dataPlaneReleaseImage,
		})

		if len(tlsArgs) > 0 {
			c.Args = append(c.Args, tlsArgs...)
		}

		if updateService := cpContext.HCP.Spec.UpdateService; updateService != "" {
			c.Args = append(c.Args, "--update-service", string(updateService))
		}

		if enableMetricsAccess {
			c.Args = append(c.Args, "--use-dns-for-services=true")

			// Determine metrics URL based on monitoring stack.
			cvoPrometheusURL := os.Getenv(config.CVOPrometheusURLEnvVar)
			if cvoPrometheusURL == "" {
				if os.Getenv(rhobsmonitoring.EnvironmentVariable) == "1" && awsutil.IsROSAHCP(cpContext.HCP) {
					// RHOBS monitoring stack (ROSA HCP) - currently uses HTTP without TLS
					cvoPrometheusURL = "http://hypershift-monitoring-stack-prometheus.openshift-observability-operator.svc:9090"
				} else {
					// Self-managed HyperShift - OCP Thanos Query uses HTTPS with service CA
					cvoPrometheusURL = fmt.Sprintf("https://thanos-querier.openshift-monitoring.svc:9092?namespace=%s", cpContext.HCP.Namespace)
				}
			}

			c.Args = append(c.Args, "--metrics-ca-bundle-file=/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt")
			c.Args = append(c.Args, fmt.Sprintf("--metrics-url=%s", cvoPrometheusURL))
		}
	})

	return nil
}

var (
	// TODO: These manifests should eventually be removed from the CVO payload by annotating
	// them with the proper cluster profile in the OLM repository.
	manifestsToOmit = []string{
		"0000_50_olm_00-pprof-config.yaml",
		"0000_50_olm_00-pprof-rbac.yaml",
		"0000_50_olm_00-pprof-secret.yaml",
		"0000_50_olm_01-olm-operator.serviceaccount.yaml",
		"0000_50_olm_02-services.yaml",
		"0000_50_olm_06-psm-operator.deployment.yaml",
		"0000_50_olm_06-psm-operator.deployment.ibm-cloud-managed.yaml",
		"0000_50_olm_06-psm-operator.service.yaml",
		"0000_50_olm_06-psm-operator.servicemonitor.yaml",
		"0000_50_olm_00-packageserver.pdb.yaml",
		"0000_50_olm_07-olm-operator.deployment.ibm-cloud-managed.yaml",
		"0000_50_olm_07-olm-operator.deployment.yaml",
		"0000_50_olm_07-collect-profiles.cronjob.yaml",
		"0000_50_olm_08-catalog-operator.deployment.ibm-cloud-managed.yaml",
		"0000_50_olm_08-catalog-operator.deployment.yaml",
		"0000_50_olm_15-packageserver.clusterserviceversion.yaml",
		"0000_50_olm_99-operatorstatus.yaml",
		"0000_90_olm_00-service-monitor.yaml",
		"0000_50_operator-marketplace_04_service_account.yaml",
		"0000_50_operator-marketplace_05_role.yaml",
		"0000_50_operator-marketplace_06_role_binding.yaml",
		"0000_50_operator-marketplace_07_configmap.yaml",
		"0000_50_operator-marketplace_08_service.yaml",
		"0000_50_operator-marketplace_09_operator-ibm-cloud-managed.yaml",
		"0000_50_operator-marketplace_09_operator.yaml",
		"0000_50_operator-marketplace_10_clusteroperator.yaml",
		"0000_50_operator-marketplace_11_service_monitor.yaml",
		"0000_70_dns-operator_02-deployment-ibm-cloud-managed.yaml",
		"0000_50_cluster-ingress-operator_02-deployment-ibm-cloud-managed.yaml",
		"0000_70_cluster-network-operator_03_deployment-ibm-cloud-managed.yaml",
		"0000_80_machine-config_01_containerruntimeconfigs.crd.yaml",
		"0000_80_machine-config_01_kubeletconfigs.crd.yaml",
		"0000_80_machine-config_01_machineconfigs.crd.yaml",
		"0000_80_machine-config_01_machineconfigpools-Default.crd.yaml",
		"0000_50_cluster-node-tuning-operator_20-performance-profile.crd.yaml",
		"0000_50_cluster-node-tuning-operator_50-operator-ibm-cloud-managed.yaml",
		"0000_50_cluster-image-registry-operator_07-operator-ibm-cloud-managed.yaml",
		"0000_50_cluster-image-registry-operator_07-operator-service.yaml",
		"0000_90_cluster-image-registry-operator_02_operator-servicemonitor.yaml",
		"0000_50_cluster-storage-operator_10_deployment-ibm-cloud-managed.yaml",

		// TODO: Remove these when cluster profiles annotations are fixed
		"0000_50_cloud-credential-operator_01-operator-config.yaml",
		"0000_50_cluster-authentication-operator_02_config.cr.yaml",
		"0000_90_etcd-operator_03_prometheusrule.yaml",

		// TODO: Remove when cluster-csi-snapshot-controller-operator stops shipping
		// its ibm-cloud-managed deployment.
		"0000_50_cluster-csi-snapshot-controller-operator_07_deployment-ibm-cloud-managed.yaml",
		// The in-guest kube-storage-version-migrator-operator is replaced by a hosted component
		// on non-IBM/PowerVS platforms. Omit the deployment to avoid a CVO delete/recreate fight
		// (OCPBUGS-130965) and the ClusterOperator since no in-guest operator updates its status.
		// IBM Cloud and PowerVS are excluded below.
		"0000_50_cluster-kube-storage-version-migrator-operator_07_deployment-ibm-cloud-managed.yaml",
		"0000_50_cluster-kube-storage-version-migrator-operator_09_clusteroperator.yaml",
		// Omitted this file in order to allow the HCCO to create the resource. This allows us to reconcile and sync
		// the HCP.Configuration.operatorhub with OperatorHub object in the HostedCluster. This will only occur once.
		// From that point the HCCO will use the OperatorHub object in the HostedCluster as a source of truth.
		"0000_03_marketplace-operator_02_operatorhub.cr.yaml",
	}

	// consoleOperatorDeploymentManifest is the in-guest console-operator
	// deployment omitted from the payload when the console-operator runs as
	// a hosted control-plane component instead. It is not part of
	// manifestsToOmit because the omit is gated on the shared console
	// placement gate: a cluster that has not opted into console placement
	// keeps the in-guest console-operator. Console placement currently
	// requires a GCP hosted control plane, but the omit itself is not
	// restricted to GCP: should the gate later pass on other platforms, the
	// in-guest operator must already be omitted there too.
	consoleOperatorDeploymentManifest = "0000_50_console-operator_07-operator-ibm-cloud-managed.yaml"
)

func preparePayloadScript(platformType hyperv1.PlatformType, oauthEnabled bool, featureSet configv1.FeatureSet, consolePlacementEnabled bool) string {
	payloadDir := "/var/payload"
	var stmts []string

	stmts = append(stmts,
		fmt.Sprintf("cp -R /manifests %s/", payloadDir),
		fmt.Sprintf("rm -f %s/manifests/*_deployment.yaml", payloadDir),
		fmt.Sprintf("rm -f %s/manifests/*_servicemonitor.yaml", payloadDir),
		fmt.Sprintf("rm -f %s/manifests/0000_50_cluster-update-console-plugin_*", payloadDir),
		fmt.Sprintf("cp -R /release-manifests %s/", payloadDir),
	)

	// The CVO CRDs (clusterversions, clusteroperators, clusterversionoperators)
	// used to be shipped in the CVO image's /manifests directory, which the
	// payload assembler mirrors into the release image's /manifests directory.
	// Payloads built after openshift/api#3155 ship them from the openshift/api
	// image via /release-manifests only (cluster-version-operator#1507 removes
	// the CVO image copies), and hypershift's bootstrap container applies CRDs
	// from the manifests directory only. Copy them over when they are missing
	// so both payload layouts work; the feature-set filter below then prunes
	// the clusterversions variants exactly like it does for older payloads.
	// The existence guards keep this a no-op for older payloads and tolerate
	// payloads that ship the CRDs in neither directory.
	stmts = append(stmts, fmt.Sprintf(`for crd in %s/release-manifests/0000_00_cluster-version-operator_01_*.crd.yaml; do
    if [[ -f "$crd" ]] && [[ ! -f "%s/manifests/${crd##*/}" ]]; then
        cp "$crd" %s/manifests/
    fi
done`, payloadDir, payloadDir, payloadDir))

	// NOTE: We would need to leverage part of the manifest.Include logic (https://github.com/openshift/library-go/blob/0064ad7bd060b9fd52f7840972c1d3e72186d0f0/pkg/manifest/manifest.go#L190-L196)
	// to properly evaluate which CVO manifests to select based on featureset.
	// We only have access to bash, so we must filter based on the feature-set annotation in the manifests manually.
	// Any file that has a feature-set annotation must have a value that matches the current feature set else it is removed.
	// Files that do not have a feature-set annotation are included unconditionally.
	stmts = append(stmts, fmt.Sprintf(`for file in $(find %s/manifests/ -name "*.yaml"); do
    IFS=',' read -ra feature_sets <<< "$(cat $file | grep "release.openshift.io/feature-set:" | awk '{print $2}')"
    if [[ "${#feature_sets[@]}" -gt 0 ]] && ! [[ " ${feature_sets[*]} " =~ "%s" ]]; then
        rm -vf $file
    fi
done`, payloadDir, featureSet))

	for _, manifest := range manifestsToOmit {
		if platformType == hyperv1.IBMCloudPlatform || platformType == hyperv1.PowerVSPlatform {
			if manifest == "0000_50_cluster-storage-operator_10_deployment-ibm-cloud-managed.yaml" ||
				manifest == "0000_50_cluster-csi-snapshot-controller-operator_07_deployment-ibm-cloud-managed.yaml" ||
				manifest == "0000_50_cluster-kube-storage-version-migrator-operator_07_deployment-ibm-cloud-managed.yaml" ||
				manifest == "0000_50_cluster-kube-storage-version-migrator-operator_09_clusteroperator.yaml" {
				continue
			}
		}
		stmts = append(stmts, fmt.Sprintf("rm -f %s", path.Join(payloadDir, "release-manifests", manifest)))
	}
	if !oauthEnabled {
		stmts = append(stmts, fmt.Sprintf("rm -f %s", path.Join(payloadDir, "release-manifests", "0000_50_console-operator_01-oauth.yaml")))
	}
	if consolePlacementEnabled {
		stmts = append(stmts, fmt.Sprintf("rm -f %s", path.Join(payloadDir, "release-manifests", consoleOperatorDeploymentManifest)))
	}
	toRemove := resourcesToRemove(platformType, consolePlacementEnabled)
	if len(toRemove) > 0 {
		// NOTE: the name of the cleanup file indicates the CVO runlevel for the cleanup.
		// A level of 0000_01 forces the cleanup to happen first without waiting for any cluster operators to
		// become available.
		stmts = append(stmts, fmt.Sprintf("cat > %s/release-manifests/0000_01_cleanup.yaml <<EOF", payloadDir))
	}
	for _, obj := range toRemove {
		name := obj.GetName()
		namespace := obj.GetNamespace()
		gvk, err := apiutil.GVKForObject(obj, hyperapi.Scheme)
		if err != nil {
			continue
		}
		stmts = append(stmts,
			"---",
			fmt.Sprintf("apiVersion: %s", gvk.GroupVersion().String()),
			fmt.Sprintf("kind: %s", gvk.Kind),
			"metadata:",
			fmt.Sprintf("  name: %s", name),
		)
		if namespace != "" {
			stmts = append(stmts, fmt.Sprintf("  namespace: %s", namespace))
		}
		stmts = append(stmts,
			"  annotations:",
			"    include.release.openshift.io/ibm-cloud-managed: \"true\"",
			"    release.openshift.io/delete: \"true\"",
		)
	}
	stmts = append(stmts, "EOF")
	return strings.Join(stmts, "\n")
}

func resourcesToRemove(platformType hyperv1.PlatformType, consolePlacementEnabled bool) []client.Object {
	resources := []client.Object{
		&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "packageserver-pdb", Namespace: "openshift-operator-lifecycle-manager"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "network-operator", Namespace: "openshift-network-operator"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "default-account-cluster-network-operator"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cluster-node-tuning-operator", Namespace: "openshift-cluster-node-tuning-operator"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cluster-image-registry-operator", Namespace: "openshift-image-registry"}},
	}
	if consolePlacementEnabled {
		// The console-operator moves from the guest to the control plane, so
		// both the operator deployment and its orphaned guest operands are
		// removed: the operator deployment (no longer in the payload, kept
		// here for upgrades), the console and downloads operands with their
		// services, routes, PDBs and the console-redirect service (kept for
		// upgrades from custom-hostname clusters), which the omitted operator
		// can no longer manage.
		resources = append(resources,
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "console-operator", Namespace: "openshift-console-operator"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "console", Namespace: "openshift-console"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "downloads", Namespace: "openshift-console"}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "console", Namespace: "openshift-console"}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "downloads", Namespace: "openshift-console"}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "console-redirect", Namespace: "openshift-console"}},
			&routev1.Route{ObjectMeta: metav1.ObjectMeta{Name: "console", Namespace: "openshift-console"}},
			&routev1.Route{ObjectMeta: metav1.ObjectMeta{Name: "downloads", Namespace: "openshift-console"}},
			&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "console", Namespace: "openshift-console"}},
			&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "downloads", Namespace: "openshift-console"}},
		)
	}
	switch platformType {
	case hyperv1.IBMCloudPlatform, hyperv1.PowerVSPlatform:
		return resources
	default:
		return append(resources,
			&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "machineconfigs.machineconfiguration.openshift.io"}},
			&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "machineconfigpools.machineconfiguration.openshift.io"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cluster-storage-operator", Namespace: "openshift-cluster-storage-operator"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "csi-snapshot-controller-operator", Namespace: "openshift-cluster-storage-operator"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "aws-ebs-csi-driver-operator", Namespace: "openshift-cluster-csi-drivers"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "aws-ebs-csi-driver-controller", Namespace: "openshift-cluster-csi-drivers"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "gcp-pd-csi-driver-operator", Namespace: "openshift-cluster-csi-drivers"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "gcp-pd-csi-driver-controller", Namespace: "openshift-cluster-csi-drivers"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "csi-snapshot-controller", Namespace: "openshift-cluster-storage-operator"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "kube-storage-version-migrator-operator", Namespace: "openshift-kube-storage-version-migrator-operator"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "migrator", Namespace: "openshift-kube-storage-version-migrator"}},
		)
	}
}

// discoverCVOReleaseImage resolves the data plane (spec.release) release image
// to a digest-pinned pullspec, for the CVO prepare-payload init container and
// the RELEASE_IMAGE environment variable.
func discoverCVOReleaseImage(cpContext component.WorkloadContext) (string, error) {
	pullSecret := common.PullSecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext.Context, client.ObjectKeyFromObject(pullSecret), pullSecret); err != nil {
		return "", fmt.Errorf("failed to get pull secret for namespace %s: %w", cpContext.HCP.Namespace, err)
	}
	pullSecretBytes := pullSecret.Data[corev1.DockerConfigJsonKey]

	_, releaseImageRef, err := cpContext.ImageMetadataProvider.GetDigest(cpContext.Context, cpContext.HCP.Spec.ReleaseImage, pullSecretBytes)
	if err != nil {
		return "", fmt.Errorf("failed to get data plane release image digest %s: %w", cpContext.HCP.Spec.ReleaseImage, err)
	}

	return releaseImageRef.String(), nil
}
