package crdcompatibility

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/blang/semver"
)

const (
	imageName   = "cluster-capi-operator"
	featureGate = "CRDCompatibilityRequirementOperator"
)

// SelectImage returns the control-plane checker image for a supported guest payload.
// An empty result without an error means that the existing guest backend should be used.
func SelectImage(cp component.ControlPlaneContext) (string, error) {
	if cp.UserReleaseImageProvider == nil || cp.ReleaseImageProvider == nil {
		return "", nil
	}
	guestVersion := cp.UserReleaseImageProvider.Version()
	version, err := semver.Parse(guestVersion)
	if err != nil {
		return "", fmt.Errorf("parse guest release version: %w", err)
	}
	if !supportsPayloadFilter(version) ||
		!slices.Contains(capabilities.CalculateEnabledCapabilities(cp.HCP.Spec.Capabilities, version), configv1.ClusterVersionCapabilityCompatibilityRequirements) {
		return "", nil
	}
	if guestImage, _ := cp.UserReleaseImageProvider.ImageExist(imageName); guestImage == "" {
		return "", nil
	}
	image, _ := cp.ReleaseImageProvider.ImageExist(imageName)
	if image == "" {
		return "", nil
	}
	controlVersion, err := semver.Parse(cp.ReleaseImageProvider.Version())
	if err != nil {
		return "", fmt.Errorf("parse control-plane release version: %w", err)
	}
	// The OCP 5.1 control-plane release contract includes hosted mode with the
	// shared guest Lease. Development images built before that handoff are
	// not supported; the release version cannot distinguish those builds.
	if !capabilities.SupportsCompatibilityRequirements(controlVersion) {
		return "", nil
	}
	fgCM, err := config.FeatureGateConfigMap(cp, cp.Client, cp.HCP.Namespace)
	if err != nil {
		return "", fmt.Errorf("read rendered guest feature gates: %w", err)
	}
	fg, err := config.ParseFeatureGates(fgCM)
	if err != nil {
		return "", err
	}
	// The generator uses the guest release version. Do not use status for a
	// previous version or for a previous feature-set selection.
	selection := cp.HCP.Spec.Configuration.GetFeatureGateSelection()
	if !reflect.DeepEqual(fg.Spec.FeatureGateSelection, selection) || !featureGateVersionExists(fg, guestVersion) {
		return "", fmt.Errorf("waiting for rendered feature gates for guest release %s", guestVersion)
	}
	if !gateEnabled(fg, guestVersion) {
		return "", nil
	}
	return image, nil
}

// supportsPayloadFilter checks the layout, independently of whether a new
// hosted checker can be activated. Extend it only after checking ownership in
// the new payload.
func supportsPayloadFilter(version semver.Version) bool {
	return version.Major == config.Version510.Major && version.Minor == config.Version510.Minor
}

func featureGateVersionExists(fg *configv1.FeatureGate, version string) bool {
	return slices.ContainsFunc(fg.Status.FeatureGates, func(g configv1.FeatureGateDetails) bool { return g.Version == version })
}

func gateEnabled(fg *configv1.FeatureGate, version string) bool {
	for _, gates := range fg.Status.FeatureGates {
		if gates.Version == version {
			return slices.ContainsFunc(gates.Enabled, func(g configv1.FeatureGateAttributes) bool { return g.Name == featureGate })
		}
	}
	return false
}
