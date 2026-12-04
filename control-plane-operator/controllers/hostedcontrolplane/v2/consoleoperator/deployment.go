package consoleoperator

import (
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

func adaptDeployment(cpContext component.WorkloadContext, deployment *appsv1.Deployment) error {
	// Resolve the console placement configuration first: the operator is
	// only started in control-plane placement mode once every value has a
	// source (its placement validation is fail-fast), and the component
	// predicate keeps the operator from being created at all while the
	// console hostname cannot be derived yet.
	consoleCfg, err := resolveConsoleConfig(cpContext)
	if err != nil {
		return err
	}

	podspec.UpdateContainer(ComponentName, deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
		version := cpContext.UserReleaseImageProvider.Version()
		podspec.UpsertEnvVars(c, []corev1.EnvVar{
			{Name: "RELEASE_VERSION", Value: version},
			{Name: "OPERATOR_IMAGE_VERSION", Value: version},
			// The operator's own image comes from the control plane release via
			// the deployment asset. The images below are stamped into resources
			// the operator creates for the console operand (the bridge
			// deployment, the cli-artifacts downloads server and its oauth-proxy
			// TLS sidecar), which run in this namespace but serve the guest
			// cluster's users at the guest's version: they are data plane
			// workloads, so they must come from the user release.
			{Name: "CONSOLE_IMAGE", Value: cpContext.UserReleaseImageProvider.GetImage("console")},
			{Name: "DOWNLOADS_IMAGE", Value: cpContext.UserReleaseImageProvider.GetImage("cli-artifacts")},
			{Name: "OAUTH_PROXY_IMAGE", Value: cpContext.UserReleaseImageProvider.GetImage("oauth-proxy")},
		})

		if consoleCfg != nil {
			c.Args = append(c.Args,
				"--placement=control-plane",
				"--serving-cert-secret="+consoleCfg.ServingCertSecretName,
				"--downloads-serving-cert-secret="+consoleCfg.DownloadsCertSecretName,
				"--console-url=https://"+consoleCfg.ConsoleHostname,
				"--downloads-url=https://"+consoleCfg.DownloadsHostname,
			)
			// --console-route-hostname is deliberately not passed: the
			// operator owns the console and downloads Routes and creates
			// them from its --console-url/--downloads-url values, while the
			// CPO labels and admits them and publishes the platform hostnames
			// (the PSC ExternalName services on private clusters, the
			// platform DNS services on public clusters carrying a custom
			// hostname). The platform never publishes a custom hostname; the
			// flag stays untouched for deployers that want the operator to
			// manage the Route host explicitly, and the DNS record for such a
			// host is the customer's.
		}
	})

	// The minted token must carry the guest cluster's OIDC issuer as its
	// audience so the guest kube-apiserver accepts it.
	podspec.UpdateContainer("client-token-minter", deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
		c.Args = append(c.Args, "--token-audience", cpContext.HCP.Spec.IssuerURL)
	})
	podspec.UpdateContainer("init-client-token-minter", deployment.Spec.Template.Spec.InitContainers, func(c *corev1.Container) {
		c.Args = append(c.Args, "--token-audience", cpContext.HCP.Spec.IssuerURL)
	})

	return nil
}
