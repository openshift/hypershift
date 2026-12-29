package oauth

import (
	"embed"
	"path"
	"strings"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/imageprovider"
	component "github.com/openshift/hypershift/support/controlplane-component"

	corev1 "k8s.io/api/core/v1"
)

// The default OAuth page templates are embedded per distribution:
//
//   - templates/openshift: Red Hat OpenShift Container Platform branding
//   - templates/okd:       OKD branding (same templates the oauth-server
//     binary embeds as its built-in defaults, sourced
//     from github.com/openshift/oauth-templates)
//
//go:embed templates
var templateContent embed.FS

const (
	openshiftTemplatesDir = "templates/openshift"
	okdTemplatesDir       = "templates/okd"

	loginTemplateKey             = "login.html"
	providerSelectionTemplateKey = "providers.html"
	errorsTemplateKey            = "errors.html"
)

func readTemplate(dir, name string) ([]byte, error) {
	return templateContent.ReadFile(path.Join(dir, name))
}

// templateDirFor returns the embedded template directory matching the hosted
// cluster's payload distribution. The branding follows the user-facing release
// image (spec.releaseImage) carried by UserReleaseImageProvider, independently
// of any spec.controlPlaneReleaseImage override. Custom templates configured
// through spec.configuration.oauth.templates are applied later by
// adaptDeployment and always take precedence over these defaults.
func templateDirFor(cpContext component.WorkloadContext) string {
	if isOKDPayload(cpContext.UserReleaseImageProvider) {
		return okdTemplatesDir
	}
	return openshiftTemplatesDir
}

// isOKDPayload reports whether the hosted cluster's user-facing release
// (spec.releaseImage) is an OKD distribution. It inspects the release version
// carried by the release image provider (for example "4.22.0-okd-scos.8" or
// "4.12.0-0.okd-scos-2022-10-22-232744"). It deliberately does not use the
// management cluster's distribution, the control-plane release override
// (spec.controlPlaneReleaseImage), registry hostnames, or image names.
// Missing or unrecognized metadata returns false so callers fall back to the
// default OpenShift branding, preserving the previous behavior.
func isOKDPayload(provider imageprovider.ReleaseImageProvider) bool {
	if provider == nil {
		return false
	}
	// A SimpleReleaseImageProvider built from a bare component image map
	// carries no release metadata, so there is no version to inspect.
	// Version() dereferences the embedded ImageStream, so it must exist.
	if p, ok := provider.(*imageprovider.SimpleReleaseImageProvider); ok &&
		(p.ReleaseImage == nil || p.ReleaseImage.ImageStream == nil) {
		return false
	}
	return isOKDVersion(provider.Version())
}

// isOKDVersion reports whether a release version string identifies an OKD
// payload. OKD versions embed an "okd" prerelease identifier; OpenShift
// versions never do.
func isOKDVersion(version string) bool {
	for _, field := range strings.FieldsFunc(version, func(r rune) bool {
		return r == '-' || r == '.' || r == '/' || r == '_'
	}) {
		if field == "okd" {
			return true
		}
	}
	return false
}

func adaptLoginTemplateSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	data, err := readTemplate(templateDirFor(cpContext), loginTemplateKey)
	secret.Data[loginTemplateKey] = data
	return err
}

func adaptProviderSelectionTemplateSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	data, err := readTemplate(templateDirFor(cpContext), providerSelectionTemplateKey)
	secret.Data[providerSelectionTemplateKey] = data
	return err
}

func adaptErrorTemplateSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	data, err := readTemplate(templateDirFor(cpContext), errorsTemplateKey)
	secret.Data[errorsTemplateKey] = data
	return err
}
