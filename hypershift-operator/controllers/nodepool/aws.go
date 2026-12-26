package nodepool

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	"github.com/openshift/hypershift/pkg/manifests"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/releaseinfo"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

const (
	// infraLifecycleOwned is the value we use when tagging infra resources to indicate
	// that the resource is considered owned and managed by the cluster.
	infraLifecycleOwned = "owned"

	// AnnotationEnableSpot enables spot instance creation for this NodePool.
	// When set, the NodePool will create spot instances instead of on-demand instances.
	AnnotationEnableSpot = "hypershift.openshift.io/enable-spot"
)

// awsClusterCloudProviderTagKey generates the key for infra resources associated to a cluster.
// https://github.com/kubernetes/cloud-provider-aws/blob/5f394ba297bf280ceb3edfc38922630b4bd83f46/pkg/providers/v2/tags.go#L31-L37
func awsClusterCloudProviderTagKey(id string) string {
	return fmt.Sprintf("kubernetes.io/cluster/%s", id)
}

// isSpotEnabled determines if spot instances should be enabled for this NodePool.
// Returns true if either:
// - The API spec has marketType set to "Spot" in placement options
// - The AnnotationEnableSpot annotation is present (kept for e2e testing without real spot instances)
func isSpotEnabled(nodePool *hyperv1.NodePool) bool {
	if nodePool == nil {
		return false
	}
	// Check API spec first - marketType: Spot
	if nodePool.Spec.Platform.AWS != nil &&
		nodePool.Spec.Platform.AWS.Placement != nil &&
		nodePool.Spec.Platform.AWS.Placement.MarketType == hyperv1.MarketTypeSpot {
		return true
	}
	// Check annotation (kept for e2e testing without real spot instances)
	if nodePool.Annotations != nil {
		if _, ok := nodePool.Annotations[AnnotationEnableSpot]; ok {
			return true
		}
	}
	return false
}

func awsMachineTemplateSpec(infraName string, hostedCluster *hyperv1.HostedCluster, nodePool *hyperv1.NodePool, defaultSG bool, releaseImage *releaseinfo.ReleaseImage, rhelStream string) (*capiaws.AWSMachineTemplateSpec, error) {
	ami, err := resolveAWSAMI(hostedCluster, nodePool, releaseImage, rhelStream)
	if err != nil {
		return nil, err
	}

	subnet := buildAWSSubnet(nodePool)
	rootVolume := buildAWSRootVolume(nodePool)

	securityGroups, err := buildAWSSecurityGroups(nodePool, hostedCluster, defaultSG)
	if err != nil {
		return nil, err
	}

	instanceProfile := fmt.Sprintf("%s-worker-profile", infraName)
	if nodePool.Spec.Platform.AWS.InstanceProfile != "" {
		instanceProfile = nodePool.Spec.Platform.AWS.InstanceProfile
	}

	instanceMetadataOptions := &capiaws.InstanceMetadataOptions{
		HTTPTokens:              capiaws.HTTPTokensStateOptional,
		HTTPPutResponseHopLimit: 2, // set to 2 as per AWS recommendation for container envs https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instancedata-data-retrieval.html#imds-considerations
		HTTPEndpoint:            capiaws.InstanceMetadataEndpointStateEnabled,
		InstanceMetadataTags:    capiaws.InstanceMetadataEndpointStateDisabled,
	}
	if value, found := nodePool.Annotations[ec2InstanceMetadataHTTPTokensAnnotation]; found && value == string(capiaws.HTTPTokensStateRequired) {
		instanceMetadataOptions.HTTPTokens = capiaws.HTTPTokensStateRequired
	}

	awsMachineTemplateSpec := &capiaws.AWSMachineTemplateSpec{
		Template: capiaws.AWSMachineTemplateResource{
			Spec: capiaws.AWSMachineSpec{
				UncompressedUserData: ptr.To(true),
				CloudInit: capiaws.CloudInit{
					InsecureSkipSecretsManager: true,
					SecureSecretsBackend:       "secrets-manager",
				},
				IAMInstanceProfile:       instanceProfile,
				InstanceType:             nodePool.Spec.Platform.AWS.InstanceType,
				AMI:                      capiaws.AMIReference{ID: ptr.To(ami)},
				AdditionalSecurityGroups: securityGroups,
				Subnet:                   subnet,
				RootVolume:               rootVolume,
				AdditionalTags:           awsAdditionalTags(nodePool, hostedCluster, infraName),
				InstanceMetadataOptions:  instanceMetadataOptions,
			},
		},
	}

	applyAWSCPUOptions(nodePool, awsMachineTemplateSpec)
	applyAWSPlacementOptions(nodePool, awsMachineTemplateSpec)
	applyAWSNetworkInterfaceType(nodePool, awsMachineTemplateSpec)

	if hostedCluster.Annotations[hyperv1.AWSMachinePublicIPs] == "true" {
		awsMachineTemplateSpec.Template.Spec.PublicIP = ptr.To(true)
	}

	return awsMachineTemplateSpec, nil
}

func resolveAWSAMI(hostedCluster *hyperv1.HostedCluster, nodePool *hyperv1.NodePool, releaseImage *releaseinfo.ReleaseImage, rhelStream string) (string, error) {
	// TODO: Should the region be included in the NodePool platform information?
	region := hostedCluster.Spec.Platform.AWS.Region
	arch := nodePool.Spec.Arch
	if nodePool.Spec.Platform.AWS.AMI != "" {
		return nodePool.Spec.Platform.AWS.AMI, nil
	}
	// Use Windows AMI mapping when ImageType is set to Windows
	if nodePool.Spec.Platform.AWS.ImageType == hyperv1.ImageTypeWindows {
		ami, err := getWindowsAMI(region, arch, releaseImage)
		if err != nil {
			return "", fmt.Errorf("couldn't discover a Windows AMI for release image: %w", err)
		}
		return ami, nil
	}
	// Default behavior for Linux/RHCOS AMIs
	ami, err := defaultNodePoolAMI(region, arch, rhelStream, releaseImage)
	if err != nil {
		return "", fmt.Errorf("couldn't discover an AMI for release image: %w", err)
	}
	return ami, nil
}

func buildAWSSubnet(nodePool *hyperv1.NodePool) *capiaws.AWSResourceReference {
	subnet := &capiaws.AWSResourceReference{}
	subnet.ID = nodePool.Spec.Platform.AWS.Subnet.ID
	for k := range nodePool.Spec.Platform.AWS.Subnet.Filters {
		filter := capiaws.Filter{
			Name:   nodePool.Spec.Platform.AWS.Subnet.Filters[k].Name,
			Values: nodePool.Spec.Platform.AWS.Subnet.Filters[k].Values,
		}
		subnet.Filters = append(subnet.Filters, filter)
	}
	return subnet
}

func buildAWSRootVolume(nodePool *hyperv1.NodePool) *capiaws.Volume {
	rootVolume := &capiaws.Volume{
		Size: EC2VolumeDefaultSize,
	}
	if nodePool.Spec.Platform.AWS.RootVolume == nil {
		return rootVolume
	}
	if nodePool.Spec.Platform.AWS.RootVolume.Type != "" {
		rootVolume.Type = capiaws.VolumeType(nodePool.Spec.Platform.AWS.RootVolume.Type)
	} else {
		rootVolume.Type = capiaws.VolumeType(EC2VolumeDefaultType)
	}
	if nodePool.Spec.Platform.AWS.RootVolume.Size > 0 {
		rootVolume.Size = nodePool.Spec.Platform.AWS.RootVolume.Size
	}
	if nodePool.Spec.Platform.AWS.RootVolume.IOPS > 0 {
		rootVolume.IOPS = nodePool.Spec.Platform.AWS.RootVolume.IOPS
	}
	rootVolume.Encrypted = nodePool.Spec.Platform.AWS.RootVolume.Encrypted
	rootVolume.EncryptionKey = nodePool.Spec.Platform.AWS.RootVolume.EncryptionKey
	return rootVolume
}

func buildAWSSecurityGroups(nodePool *hyperv1.NodePool, hostedCluster *hyperv1.HostedCluster, defaultSG bool) ([]capiaws.AWSResourceReference, error) {
	securityGroups := []capiaws.AWSResourceReference{}
	for _, sg := range nodePool.Spec.Platform.AWS.SecurityGroups {
		var filters []capiaws.Filter
		for _, f := range sg.Filters {
			filters = append(filters, capiaws.Filter{
				Name:   f.Name,
				Values: f.Values,
			})
		}
		securityGroups = append(securityGroups, capiaws.AWSResourceReference{
			ID:      sg.ID,
			Filters: filters,
		})
	}
	// Default worker security group ID as recorded in HostedCluster status by the control
	// plane operator (empty until the CPO creates it, or forever for a CPO that does not
	// manage a default worker SG).
	var defaultWorkerSGID string
	if hostedCluster.Status.Platform != nil && hostedCluster.Status.Platform.AWS != nil {
		defaultWorkerSGID = hostedCluster.Status.Platform.AWS.DefaultWorkerSecurityGroupID
	}

	// When the CPO is known to create a default worker security group (defaultSG is derived
	// from the CPO image capability label), block template rendering until its ID has been
	// recorded in status. This is what tells us an SG is coming for this cluster; a CPO that
	// does not manage a default worker SG reports defaultSG=false and is never gated here.
	if defaultSG && defaultWorkerSGID == "" {
		return nil, &NotReadyError{fmt.Errorf("the default security group for the HostedCluster has not been created")}
	}

	// Inject the default worker security group whenever its ID is present in status, even if
	// the per-reconcile capability flag transiently reads false. The status ID is the
	// authoritative, monotonic signal: keying injection on it (rather than solely on the
	// fail-open capability flag) keeps the AWSMachineTemplate hash stable across reconciles
	// and prevents a false->true capability flip from re-rendering the template and
	// triggering an unwanted rolling replacement of all workers (OCPBUGS-105464).
	if defaultWorkerSGID != "" {
		securityGroups = append(securityGroups, capiaws.AWSResourceReference{
			ID: &defaultWorkerSGID,
		})
	}
	return securityGroups, nil
}

func applyAWSCPUOptions(nodePool *hyperv1.NodePool, spec *capiaws.AWSMachineTemplateSpec) {
	if nodePool.Spec.Platform.AWS == nil {
		return
	}

	switch nodePool.Spec.Platform.AWS.CPUOptions.NestedVirtualizationPolicy {
	case hyperv1.NestedVirtualizationEnabled:
		spec.Template.Spec.CPUOptions.NestedVirtualization = capiaws.NestedVirtualizationPolicyEnabled
	case hyperv1.NestedVirtualizationDisabled:
		spec.Template.Spec.CPUOptions.NestedVirtualization = capiaws.NestedVirtualizationPolicyDisabled
	}
}

func applyAWSNetworkInterfaceType(nodePool *hyperv1.NodePool, spec *capiaws.AWSMachineTemplateSpec) {
	if !featuregate.Gate().Enabled(featuregate.AWSEFA) || nodePool.Spec.Platform.AWS == nil {
		return
	}

	switch nodePool.Spec.Platform.AWS.NetworkInterfaceType {
	case hyperv1.AWSNetworkInterfaceTypeENA:
		spec.Template.Spec.NetworkInterfaceType = capiaws.NetworkInterfaceTypeENI
	case hyperv1.AWSNetworkInterfaceTypeEFA:
		spec.Template.Spec.NetworkInterfaceType = capiaws.NetworkInterfaceTypeEFAWithENAInterface
	}
}

func applyAWSPlacementOptions(nodePool *hyperv1.NodePool, spec *capiaws.AWSMachineTemplateSpec) {
	if nodePool.Spec.Platform.AWS == nil {
		return
	}

	placement := nodePool.Spec.Platform.AWS.Placement
	if placement == nil {
		return
	}
	spec.Template.Spec.Tenancy = placement.Tenancy

	// Handle market type - placement.MarketType takes precedence over capacityReservation.MarketType (deprecated)
	switch placement.MarketType {
	case hyperv1.MarketTypeSpot:
		// Spot instances
		spec.Template.Spec.SpotMarketOptions = &capiaws.SpotMarketOptions{}
		if placement.Spot.MaxPrice != "" {
			spec.Template.Spec.SpotMarketOptions.MaxPrice = ptr.To(placement.Spot.MaxPrice)
		}
	case hyperv1.MarketTypeCapacityBlock:
		spec.Template.Spec.MarketType = capiaws.MarketTypeCapacityBlock
	case hyperv1.MarketTypeOnDemand:
		spec.Template.Spec.MarketType = capiaws.MarketTypeOnDemand
	default:
		// If placement.MarketType is not set, fall back to capacityReservation.MarketType (deprecated)
		if capacityReservation := placement.CapacityReservation; capacityReservation != nil {
			//nolint:staticcheck // SA1019: capacityReservation.MarketType is deprecated but supported for backward compatibility
			switch capacityReservation.MarketType {
			case hyperv1.MarketTypeCapacityBlock:
				spec.Template.Spec.MarketType = capiaws.MarketTypeCapacityBlock
			case hyperv1.MarketTypeOnDemand:
				spec.Template.Spec.MarketType = capiaws.MarketTypeOnDemand
			default:
				// if the tenancy is not host and the ID is set, default the market type to CapacityBlock
				if placement.Tenancy != "host" && capacityReservation.ID != nil {
					spec.Template.Spec.MarketType = capiaws.MarketTypeCapacityBlock
				}
			}
		}
	}

	// Handle capacity reservation options
	if capacityReservation := placement.CapacityReservation; capacityReservation != nil {
		spec.Template.Spec.CapacityReservationID = capacityReservation.ID
		spec.Template.Spec.CapacityReservationPreference = capiaws.CapacityReservationPreference(capacityReservation.Preference)
	}

}

func awsAdditionalTags(nodePool *hyperv1.NodePool, hostedCluster *hyperv1.HostedCluster, infraName string) capiaws.Tags {
	tags := capiaws.Tags{}

	// Build an index of HC tags that allow override.
	hcAllowed := make(map[string]bool, len(hostedCluster.Spec.Platform.AWS.ResourceTags))
	for _, tag := range hostedCluster.Spec.Platform.AWS.ResourceTags {
		tags[tag.Key] = tag.Value
		hcAllowed[tag.Key] = tag.OverridePolicy == hyperv1.AWSResourceTagOverridePolicyAllow
	}

	for _, tag := range nodePool.Spec.Platform.AWS.ResourceTags {
		allowed, isHCTag := hcAllowed[tag.Key]
		if !isHCTag || allowed {
			tags[tag.Key] = tag.Value
		}
	}

	// We enforce the AWS cluster cloud provider tag here.
	// Otherwise, this would race with the HC defaulting itself hostedCluster.Spec.Platform.AWS.ResourceTags.
	key := awsClusterCloudProviderTagKey(infraName)
	if _, ok := tags[key]; !ok {
		tags[key] = infraLifecycleOwned
	}

	// Add termination handler tag for spot instances
	if isSpotEnabled(nodePool) {
		tags["aws-node-termination-handler/managed"] = ""
	}

	return tags
}

// awsTagConflictResult categorizes tag conflicts by their override status.
type awsTagConflictResult struct {
	// blocked are keys where the HC tag disallows override (HC value preserved).
	blocked []string
	// overridden are keys where the HC tag allows override (NP value used).
	overridden []string
}

func awsTagConflicts(nodePool *hyperv1.NodePool, hostedCluster *hyperv1.HostedCluster) awsTagConflictResult {
	type hcTag struct {
		value          string
		overridePolicy hyperv1.AWSResourceTagOverridePolicy
	}
	clusterTags := make(map[string]hcTag, len(hostedCluster.Spec.Platform.AWS.ResourceTags))
	for _, tag := range hostedCluster.Spec.Platform.AWS.ResourceTags {
		clusterTags[tag.Key] = hcTag{value: tag.Value, overridePolicy: tag.OverridePolicy}
	}

	npEffective := make(map[string]string, len(nodePool.Spec.Platform.AWS.ResourceTags))
	for _, tag := range nodePool.Spec.Platform.AWS.ResourceTags {
		npEffective[tag.Key] = tag.Value
	}

	var result awsTagConflictResult
	for k, npVal := range npEffective {
		hc, ok := clusterTags[k]
		if !ok || hc.value == npVal {
			continue
		}
		if hc.overridePolicy == hyperv1.AWSResourceTagOverridePolicyAllow {
			result.overridden = append(result.overridden, k)
		} else {
			result.blocked = append(result.blocked, k)
		}
	}
	sort.Strings(result.blocked)
	sort.Strings(result.overridden)
	return result
}

func setAWSResourceTagConflictCondition(nodePool *hyperv1.NodePool, hostedCluster *hyperv1.HostedCluster) {
	if hostedCluster.Spec.Platform.AWS == nil || nodePool.Spec.Platform.AWS == nil {
		removeStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolAWSResourceTagConflictConditionType)
		return
	}

	conflicts := awsTagConflicts(nodePool, hostedCluster)

	if len(conflicts.blocked) == 0 {
		msg := "No AWS resource tag conflicts detected"
		if len(conflicts.overridden) > 0 {
			msg = fmt.Sprintf("AWS resource tag overrides applied for keys %s; NodePool values used (allowed by HostedCluster)", strings.Join(conflicts.overridden, ", "))
		}
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolAWSResourceTagConflictConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.AWSResourceTagNoConflictReason,
			Message:            msg,
			ObservedGeneration: nodePool.Generation,
		})
		return
	}

	msg := fmt.Sprintf("AWS resource tag conflicts detected for keys %s; HostedCluster values preserved (override not allowed)", strings.Join(conflicts.blocked, ", "))
	if len(conflicts.overridden) > 0 {
		msg += fmt.Sprintf("; overrides applied for keys %s (allowed by HostedCluster)", strings.Join(conflicts.overridden, ", "))
	}
	SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolAWSResourceTagConflictConditionType,
		Status:             corev1.ConditionTrue,
		Reason:             hyperv1.AWSResourceTagConflictDetectedReason,
		Message:            msg,
		ObservedGeneration: nodePool.Generation,
	})
}

func (c *CAPI) awsMachineTemplate(ctx context.Context, templateNameGenerator func(spec any) (string, error)) (*capiaws.AWSMachineTemplate, error) {
	desiredSpec, err := awsMachineTemplateSpec(c.capiClusterName, c.hostedCluster, c.nodePool, c.cpoCapabilities.CreateDefaultAWSSecurityGroup, c.releaseImage, c.resolvedRHELStreamForBootImage)
	if err != nil {
		return nil, fmt.Errorf("failed to generate AWSMachineTemplateSpec: %w", err)
	}
	var existingTemplate *capiaws.AWSMachineTemplate
	if guard := c.awsNICCheck.guard; guard != nil {
		existingTemplate = guard.template
	} else if c.awsNICCheck.lookupErr != nil {
		// No authoritative snapshot: do not render against a different cache revision.
		return nil, c.awsNICCheck.lookupErr
	} else {
		template := &capiaws.AWSMachineTemplate{}
		if err := c.getExistingMachineTemplate(ctx, template); err == nil {
			existingTemplate = template
		} else if client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("failed to get existing AWSMachineTemplate: %w", err)
		}
	}

	if c.awsNICCheck.withhold {
		// The running CAPA may not support this field, so do not change it: writing it would
		// only change the template hash and replace the instances, and removing a value the
		// template already has would replace them too. Keep the existing template's value, or
		// leave the field out of a new template. ValidPlatformConfig reports why.
		desiredSpec.Template.Spec.NetworkInterfaceType = ""
		if existingTemplate != nil {
			desiredSpec.Template.Spec.NetworkInterfaceType = existingTemplate.Spec.Template.Spec.NetworkInterfaceType
		}
	}

	hashedSpec := *desiredSpec.DeepCopy()
	// set tags to nil so that it doesn't get considered in the hash calculation for the MachineTemplate name.
	// this is to avoid a rolling upgrade when tags are changed.
	hashedSpec.Template.Spec.AdditionalTags = nil
	templateName, err := templateNameGenerator(hashedSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to generate template name: %w", err)
	}

	if existingTemplate != nil {
		opts := cmp.Options{
			cmpopts.IgnoreFields(capiaws.AWSMachineSpec{}, "AdditionalTags"),
		}

		if cmp.Equal(*desiredSpec, existingTemplate.Spec, opts...) {
			// If a template already exist and the spec has not changed (excluding AdditionalTags), we should reuse the existing template name.
			// This is especially important for clusters created before the change that omitted the AdditionalTags from template name generation (https://github.com/openshift/hypershift/pull/6285).
			// Otherwise, we would end up with a new template name and trigger a rolling upgrade.
			templateName = existingTemplate.Name
		}
	}

	// CAPI MachineDeployment and MachineSet reconciliation adds the Cluster owner reference to this template.
	template := &capiaws.AWSMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name: templateName,
		},
		Spec: *desiredSpec,
	}

	return template, nil
}

// reconcileAWSMachines updates the additional tags of the NodePool's existing
// AWSMachines in place, so that tag changes do not require a rolling upgrade.
// It only patches AWSMachines returned by the List: an AWSMachine that is deleted
// before it is patched is skipped, and it is never created. AWSMachines that
// already have the desired tags are not patched. Failures for individual
// AWSMachines do not stop the loop; they are returned together.
func (c *CAPI) reconcileAWSMachines(ctx context.Context) error {
	log := ctrl.LoggerFrom(ctx)
	awsMachines := &capiaws.AWSMachineList{}
	if err := c.List(ctx, awsMachines, client.InNamespace(c.controlplaneNamespace), client.MatchingLabels{
		capiv1.MachineDeploymentNameLabel: c.nodePool.Name,
	}); err != nil {
		return fmt.Errorf("failed to list AWSMachines for NodePool %s: %w", c.nodePool.Name, err)
	}

	var errs []error
	for _, machine := range awsMachines.Items {
		original := machine.DeepCopy()
		machine.Spec.AdditionalTags = awsAdditionalTags(c.nodePool, c.hostedCluster, c.capiClusterName)
		if equality.Semantic.DeepEqual(original, &machine) {
			continue
		}

		// Patch instead of CreateOrPatch: a JSON merge patch never creates the
		// AWSMachine if it was deleted after the List.
		if err := c.Patch(ctx, &machine, client.MergeFrom(original)); err != nil {
			if apierrors.IsNotFound(err) {
				log.Info("AWSMachine no longer exists, skipping tag reconciliation", "awsMachine", client.ObjectKeyFromObject(&machine).String())
				continue
			}
			errs = append(errs, fmt.Errorf("failed to reconcile AWSMachine %s: %w", machine.Name, err))
		}
	}

	return errors.NewAggregate(errs)
}

func (r *NodePoolReconciler) setAWSConditions(_ context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster, _ string, releaseImage *releaseinfo.ReleaseImage, resolvedRHELStream string) error {
	if nodePool.Spec.Platform.Type == hyperv1.AWSPlatform {
		if hcluster.Spec.Platform.AWS == nil {
			return fmt.Errorf("the HostedCluster for this NodePool has no .Spec.Platform.AWS, this is unsupported")
		}
		setAWSResourceTagConflictCondition(nodePool, hcluster)
		if nodePool.Spec.Platform.AWS.AMI != "" {
			// User-defined AMIs cannot be validated
			removeStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolValidPlatformImageType)
		} else if nodePool.Spec.Platform.AWS.ImageType == hyperv1.ImageTypeWindows {
			// Validate Windows AMI mapping
			ami, err := getWindowsAMI(hcluster.Spec.Platform.AWS.Region, nodePool.Spec.Arch, releaseImage)
			if err != nil {
				SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
					Type:               hyperv1.NodePoolValidPlatformImageType,
					Status:             corev1.ConditionFalse,
					Reason:             hyperv1.NodePoolValidationFailedReason,
					Message:            fmt.Sprintf("Couldn't discover a Windows AMI for release image %q: %s", nodePool.Spec.Release.Image, err.Error()),
					ObservedGeneration: nodePool.Generation,
				})
				return fmt.Errorf("couldn't discover a Windows AMI for release image: %w", err)
			}
			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidPlatformImageType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            fmt.Sprintf("Bootstrap Windows AMI is %q", ami),
				ObservedGeneration: nodePool.Generation,
			})
		} else {
			// Default behavior for Linux/RHCOS AMIs.
			ami, err := defaultNodePoolAMI(hcluster.Spec.Platform.AWS.Region, nodePool.Spec.Arch, resolvedRHELStream, releaseImage)
			if err != nil {
				SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
					Type:               hyperv1.NodePoolValidPlatformImageType,
					Status:             corev1.ConditionFalse,
					Reason:             hyperv1.NodePoolValidationFailedReason,
					Message:            fmt.Sprintf("Couldn't discover an AMI for release image %q: %s", nodePool.Spec.Release.Image, err.Error()),
					ObservedGeneration: nodePool.Generation,
				})
				return fmt.Errorf("couldn't discover an AMI for release image: %w", err)
			}
			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidPlatformImageType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            fmt.Sprintf("Bootstrap AMI is %q", ami),
				ObservedGeneration: nodePool.Generation,
			})
		}

		if hcluster.Status.Platform == nil || hcluster.Status.Platform.AWS == nil || hcluster.Status.Platform.AWS.DefaultWorkerSecurityGroupID == "" {
			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolAWSSecurityGroupAvailableConditionType,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.DefaultAWSSecurityGroupNotReadyReason,
				Message:            "Waiting for AWS default security group to be created for hosted cluster",
				ObservedGeneration: nodePool.Generation,
			})
		} else {
			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolAWSSecurityGroupAvailableConditionType,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            "NodePool has a default security group",
				ObservedGeneration: nodePool.Generation,
			})
		}
	}
	return nil
}

func (r NodePoolReconciler) validateAWSPlatformConfig(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster, oldCondition *hyperv1.NodePoolCondition) error {
	return r.validateAWSPlatformConfigWithNetworkInterfaceTypeCheck(ctx, nodePool, hc, oldCondition, nil)
}

func (r NodePoolReconciler) validateAWSPlatformConfigWithNetworkInterfaceTypeCheck(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster, _ *hyperv1.NodePoolCondition, precomputedNICCheck *awsNetworkInterfaceTypeCheck) error {
	var errs []error
	if err := r.validateAWSCapacityReservationMinVersion(ctx, nodePool, hc); err != nil {
		errs = append(errs, err)
	}

	nicCheck := precomputedNICCheck
	if nicCheck == nil {
		resolved := r.resolveAWSNetworkInterfaceTypeCheck(ctx, nodePool, hc)
		nicCheck = &resolved
	}
	if nicCheck.lookupErr != nil {
		errs = append(errs, nicCheck.lookupErr)
	} else if nicCheck.validationErr != nil {
		errs = append(errs, nicCheck.validationErr)
	}

	if err := validateNestedVirtualizationInstanceType(nodePool.Spec.Platform.AWS.CPUOptions, nodePool.Spec.Platform.AWS.InstanceType); err != nil {
		errs = append(errs, err)
	}

	if len(errs) == 0 {
		return nil
	}
	if len(errs) == 1 {
		return errs[0]
	}
	msgs := make([]string, 0, len(errs))
	for _, err := range errs {
		msgs = append(msgs, err.Error())
	}
	return fmt.Errorf("%s", strings.Join(msgs, "; "))
}

// validateAWSCapacityReservationMinVersion preserves the existing capacityReservation version
// floor check against the hosted cluster version so existing capacityReservation NodePools see
// no condition or behavior change.
func (r NodePoolReconciler) validateAWSCapacityReservationMinVersion(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster) error {
	if nodePool.Spec.Platform.AWS == nil ||
		nodePool.Spec.Platform.AWS.Placement == nil ||
		nodePool.Spec.Platform.AWS.Placement.CapacityReservation == nil {
		return nil
	}
	pullSecretBytes, err := r.getPullSecretBytes(ctx, hc)
	if err != nil {
		return err
	}
	hostedClusterVersion, err := r.getHostedClusterVersion(ctx, hc, pullSecretBytes)
	if err != nil {
		return fmt.Errorf("failed to get hostedCluster version: %w", err)
	}
	current := semver.Version{Major: hostedClusterVersion.Major, Minor: hostedClusterVersion.Minor}
	if current.LT(semver.Version{Major: awsCapacityReservationMinVersion.Major, Minor: awsCapacityReservationMinVersion.Minor}) {
		return fmt.Errorf("capacityReservation is only supported on OpenShift 4.19+, HostedCluster version is %s", hostedClusterVersion.String())
	}
	return nil
}

// minVersionRequirement records that a NodePool field needs a minimum HostedCluster
// control-plane minor version, typically because the CAPI provider in the control plane
// release payload added the field it is translated to.
type minVersionRequirement struct {
	// field is the NodePool field path reported to the user.
	field string
	// min is compared on major.minor only, so that pre-release and nightly payloads of
	// the minimum minor (for example 4.19.0-rc.1) satisfy the requirement.
	min semver.Version
	// requireConfirmedVersion makes the requirement unmet while the control plane version is
	// only the desired release of an installed cluster and its rollout cannot be confirmed.
	requireConfirmedVersion bool
}

var (
	// awsCapacityReservationMinVersion is the first release whose CAPA supports capacity reservations.
	awsCapacityReservationMinVersion = semver.MustParse("4.19.0")
	// awsNetworkInterfaceTypeMinVersion is the first release whose CAPA supports AWSMachineSpec.NetworkInterfaceType.
	awsNetworkInterfaceTypeMinVersion = semver.MustParse("4.19.0")
)

// awsNetworkInterfaceTypeCheck holds the single per-reconcile result of checking the control plane
// version floor for spec.platform.aws.networkInterfaceType. Sharing one result between
// ValidPlatformConfig and AWSMachineTemplate rendering guarantees they agree in every reconcile.
type awsNetworkInterfaceTypeCheck struct {
	guard              *awsTemplateWriteGuard
	withhold           bool
	waitingForProvider bool
	validationErr      error
	lookupErr          error
}

// awsMinVersionRequirements returns the minimum HostedCluster control plane versions required
// by the AWS NodePool fields that are set and checked against the control plane release.
// Feature gated fields are skipped while their gate is disabled. The capi-provider-aws-image
// override annotation does not exempt a field: the override takes effect only once the new
// provider has rolled out, and removing it later would switch the template back, so the
// requirement is always checked against the control plane release.
func awsMinVersionRequirements(nodePool *hyperv1.NodePool) []minVersionRequirement {
	aws := nodePool.Spec.Platform.AWS
	if aws == nil {
		return nil
	}

	var reqs []minVersionRequirement
	if featuregate.Gate().Enabled(featuregate.AWSEFA) && aws.NetworkInterfaceType != "" {
		reqs = append(reqs, minVersionRequirement{field: "networkInterfaceType", min: awsNetworkInterfaceTypeMinVersion, requireConfirmedVersion: true})
	}
	return reqs
}

// unmetMinVersionRequirements returns the requirements that version does not satisfy,
// comparing major.minor only.
func unmetMinVersionRequirements(version semver.Version, reqs []minVersionRequirement) []minVersionRequirement {
	current := semver.Version{Major: version.Major, Minor: version.Minor}
	var unmet []minVersionRequirement
	for _, req := range reqs {
		if current.LT(semver.Version{Major: req.min.Major, Minor: req.min.Minor}) {
			unmet = append(unmet, req)
		}
	}
	return unmet
}

// formatMinVersionError formats unmet and unconfirmed control plane version requirements into a
// single user-facing error message, or returns nil if all requirements are satisfied.
func formatMinVersionError(check minVersionCheck) error {
	var problems []string
	if len(check.unmet) > 0 {
		msgs := make([]string, 0, len(check.unmet))
		for _, req := range check.unmet {
			msgs = append(msgs, fmt.Sprintf("%s requires %d.%d+", req.field, req.min.Major, req.min.Minor))
		}
		problems = append(problems, fmt.Sprintf("Control plane release %s does not meet NodePool field requirements: %s",
			check.version.String(), strings.Join(msgs, ", ")))
	}
	if len(check.unconfirmed) > 0 {
		fields := make([]string, 0, len(check.unconfirmed))
		for _, req := range check.unconfirmed {
			fields = append(fields, req.field)
		}
		problems = append(problems, fmt.Sprintf("Cannot confirm a rolled-out control plane provider for desired release %s; %s not changed in the machine template",
			check.version.String(), strings.Join(fields, ", ")))
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(problems, "; "))
}

// validateMinHostedClusterVersion resolves the HostedCluster control plane version once and returns
// an error listing every requirement that version does not meet. An empty reqs slice does no lookup.
func (r NodePoolReconciler) validateMinHostedClusterVersion(ctx context.Context, hc *hyperv1.HostedCluster, reqs []minVersionRequirement) error {
	check, err := r.resolveUnmetMinVersionRequirements(ctx, hc, reqs)
	if err != nil {
		return err
	}
	return formatMinVersionError(check)
}

// minVersionCheck is the result of checking NodePool field requirements against the HostedCluster
// control plane version.
type minVersionCheck struct {
	target             *controlPlaneReleaseTarget
	waitingForProvider bool
	// version is the lower bound of the control plane releases checked for field support.
	version *semver.Version
	// unmet lists the requirements whose minimum version is above version.
	unmet []minVersionRequirement
	// unconfirmed lists the requirements that version meets but that need a confirmed control
	// plane version, but there is no confirmed running provider.
	unconfirmed []minVersionRequirement
}

// resolveUnmetMinVersionRequirements resolves the HostedCluster control plane version once and
// returns the requirements it does not meet or cannot confirm. An empty reqs slice does no lookup.
func (r NodePoolReconciler) resolveUnmetMinVersionRequirements(ctx context.Context, hc *hyperv1.HostedCluster, reqs []minVersionRequirement) (minVersionCheck, error) {
	if len(reqs) == 0 {
		return minVersionCheck{}, nil
	}

	// A newly requested downgrade must take effect even before the cached HC or
	// the provider Deployment reflects it.
	liveHC := &hyperv1.HostedCluster{}
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(hc), liveHC); err != nil {
		return minVersionCheck{}, fmt.Errorf("reading desired control plane release: %w", err)
	}
	target := controlPlaneTarget(liveHC)
	check := minVersionCheck{target: &target}
	pullSecretBytes, err := r.getPullSecretBytes(ctx, liveHC)
	if err != nil {
		return check, err
	}
	floor, err := r.controlPlaneVersionFloor(ctx, liveHC, pullSecretBytes)
	if err != nil {
		return check, fmt.Errorf("failed to determine control plane provider version floor: %w", err)
	}
	check.version = &floor.version
	check.unmet = unmetMinVersionRequirements(floor.version, reqs)
	if !floor.confirmed {
		for _, req := range reqs {
			if req.requireConfirmedVersion && !hasMinVersionRequirement(check.unmet, req.field) {
				check.unconfirmed = append(check.unconfirmed, req)
			}
		}
	}
	// A terminating Pod may outlive the CPC completion event. Retry only if a
	// change in the provider workload alone could unblock a requested edit.
	check.waitingForProvider = len(check.unconfirmed) > 0 || len(check.unmet) > len(unmetMinVersionRequirements(floor.desired, reqs))
	return check, nil
}

// hasMinVersionRequirement reports whether reqs contains a requirement for field.
func hasMinVersionRequirement(reqs []minVersionRequirement, field string) bool {
	for _, req := range reqs {
		if req.field == field {
			return true
		}
	}
	return false
}

type providerVersionFloor struct {
	desired, version semver.Version
	confirmed        bool
}

// controlPlaneVersionFloor bounds both the HC target and every release that can still
// supply a provider. Neither a stale CPC nor aggregate control plane history can tell
// which intermediate ReplicaSets survived an interrupted upgrade or rollback.
func (r *NodePoolReconciler) controlPlaneVersionFloor(ctx context.Context, hc *hyperv1.HostedCluster, pullSecretBytes []byte) (providerVersionFloor, error) {
	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	releaseImage := imageregistry.HCControlPlaneReleaseImage(hc)
	pullSecretBytes, err := pullsecret.ForHostedClusterInNamespace(ctx, r.Client, hc, controlPlaneNamespace, pullSecretBytes)
	if err != nil {
		return providerVersionFloor{}, fmt.Errorf("failed to resolve control plane release pull secret: %w", err)
	}
	versionOf := func(image string) (semver.Version, error) {
		info, err := r.ReleaseProvider.Lookup(ctx, image, pullSecretBytes)
		if err != nil {
			return semver.Version{}, fmt.Errorf("failed to lookup control plane release image %q: %w", image, err)
		}
		v, err := semver.Parse(info.Version())
		if err != nil {
			return v, fmt.Errorf("failed to parse control plane version %q for image %q: %w", info.Version(), image, err)
		}
		return v, nil
	}
	desired, err := versionOf(releaseImage)
	if err != nil {
		return providerVersionFloor{}, err
	}
	key := client.ObjectKey{Namespace: controlPlaneNamespace, Name: "capi-provider"}
	images, running, err := providerReleaseImages(ctx, r.apiReader, key)
	if err != nil {
		return providerVersionFloor{}, err
	}
	floor := providerVersionFloor{desired: desired, version: desired, confirmed: running}
	// A live Deployment always contributes its annotated template image, even
	// when its only Pod is absent. An empty inventory cannot establish this.
	hasDeployment := len(images) != 0
	images.Delete(releaseImage)
	for _, image := range sets.List(images) {
		v, err := versionOf(image)
		if err != nil {
			return providerVersionFloor{}, err
		}
		if v.LT(floor.version) {
			floor.version = v
		}
	}
	if running {
		return floor, nil
	}
	var cpc hyperv1.ControlPlaneComponent
	if err := r.apiReader.Get(ctx, key, &cpc); client.IgnoreNotFound(err) != nil {
		return providerVersionFloor{}, fmt.Errorf("reading %s ControlPlaneComponent: %w", key, err)
	}
	if cpc.DeletionTimestamp != nil {
		return floor, nil
	}
	installComplete := hc.Status.Installation.Stage == hyperv1.InstallationStageInstallationComplete
	if cpc.Status.Version == "" {
		// Only initial creation can rely on the desired release alone.
		floor.confirmed = !installComplete && len(images) == 0 && !hostedClusterHasPriorRollout(hc, releaseImage, desired.String())
		return floor, nil
	}
	if !hasDeployment || !installComplete || hc.Status.Version == nil || !controlplanecomponent.HasVerifiedProviderVersion(&cpc) {
		return floor, nil
	}
	// An abandoned Partial entry can have a completion time and even trigger stage
	// backfill. Require a completed guest install, not just a previous attempt.
	if !slices.ContainsFunc(hc.Status.Version.History, func(h configv1.UpdateHistory) bool {
		return h.State == configv1.CompletedUpdate
	}) {
		return floor, nil
	}

	// A manager restart changes availability, not support. Bound the live releases
	// by the last verified provider: a new Deployment alone must not authorize
	// the first upgrade across a field's floor.
	last, err := semver.Parse(cpc.Status.Version)
	if err != nil {
		return providerVersionFloor{}, fmt.Errorf("invalid last rolled-out provider version %q: %w", cpc.Status.Version, err)
	}
	if last.LT(floor.version) {
		floor.version = last
	}
	floor.confirmed = true
	return floor, nil
}

// providerReleaseImages uses live reads: a stale Ready Deployment or a scaled-down
// ReplicaSet can hide a still-running (even terminating) Pod from an earlier release.
func providerReleaseImages(ctx context.Context, reader client.Reader, key client.ObjectKey) (sets.Set[string], bool, error) {
	var d appsv1.Deployment
	err := reader.Get(ctx, key, &d)
	if client.IgnoreNotFound(err) != nil {
		return nil, false, fmt.Errorf("reading provider Deployment %s: %w", key, err)
	}
	// Even before creation (or after deletion), check for stragglers before
	// offering the empty-workload exception to a first install.
	selector := labels.SelectorFromSet(labels.Set{"app": "capi-provider-controller-manager"})
	images := sets.New[string]()
	if err == nil {
		if d.DeletionTimestamp != nil || ptr.Deref(d.Spec.Replicas, 0) == 0 {
			return nil, false, fmt.Errorf("provider Deployment %s is deleting or scaled to zero", key)
		}
		selector, err = metav1.LabelSelectorAsSelector(d.Spec.Selector)
		if err != nil || d.Spec.Selector == nil || selector.Empty() {
			return nil, false, fmt.Errorf("provider Deployment %s has no usable selector", key)
		}
		images.Insert(d.Spec.Template.Annotations[hyperv1.ReleaseImageAnnotation])
	}
	opts := []client.ListOption{client.InNamespace(key.Namespace), client.MatchingLabelsSelector{Selector: selector}}
	var replicas appsv1.ReplicaSetList
	if err := reader.List(ctx, &replicas, opts...); err != nil {
		return nil, false, fmt.Errorf("listing provider ReplicaSets for %s: %w", key, err)
	}

	owners := sets.New[types.UID]()
	for i := range replicas.Items {
		rs := &replicas.Items[i]
		if metav1.IsControlledBy(rs, &d) {
			owners.Insert(rs.UID)
		}
		// Ignore retained rollout history only after the scale-down was observed.
		if ptr.Deref(rs.Spec.Replicas, 1) != 0 || rs.Status.Replicas != 0 || rs.Status.ObservedGeneration != rs.Generation {
			if !owners.Has(rs.UID) {
				return nil, false, fmt.Errorf("cannot confirm ownership of provider ReplicaSet %s", rs.Name)
			}
			images.Insert(rs.Spec.Template.Annotations[hyperv1.ReleaseImageAnnotation])
		}
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, opts...); err != nil {
		return nil, false, fmt.Errorf("listing provider Pods for %s: %w", key, err)
	}
	running := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		owner := metav1.GetControllerOf(pod)
		if owner == nil || !owners.Has(owner.UID) {
			return nil, false, fmt.Errorf("cannot confirm ownership of provider Pod %s", pod.Name)
		}
		images.Insert(pod.Annotations[hyperv1.ReleaseImageAnnotation])
		running = running || hasRunningCAPAManager(pod)
	}
	if images.Has("") {
		return nil, false, fmt.Errorf("missing release image annotation on provider workload for %s", key)
	}
	var latest appsv1.Deployment
	if err := reader.Get(ctx, key, &latest); client.IgnoreNotFound(err) != nil {
		return nil, false, fmt.Errorf("rechecking provider Deployment %s: %w", key, err)
	}
	if d.UID != latest.UID || d.Generation != latest.Generation || latest.DeletionTimestamp != nil {
		return nil, false, fmt.Errorf("provider Deployment %s changed while observing its rollout", key)
	}
	return images, running, nil
}

func hasRunningCAPAManager(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning && slices.ContainsFunc(pod.Status.ContainerStatuses, func(c corev1.ContainerStatus) bool {
		return c.Name == "manager" && c.State.Running != nil
	})
}

// hostedClusterHasPriorRollout reports whether an earlier release has completed, been superseded,
// or started rolling out a different release image/version on the HostedCluster, which means a
// CAPI provider from an earlier release may still be running.
func hostedClusterHasPriorRollout(hc *hyperv1.HostedCluster, desiredReleaseImage, desiredVersion string) bool {
	if len(hc.Status.ControlPlaneVersion.History) > 1 {
		return true
	}
	for _, entry := range hc.Status.ControlPlaneVersion.History {
		if entry.State == configv1.CompletedUpdate || !entry.CompletionTime.IsZero() {
			return true
		}
		if entry.Image != "" && entry.Image != desiredReleaseImage {
			return true
		}
		if entry.Version != "" && entry.Version != desiredVersion {
			return true
		}
	}
	if hc.Status.Version != nil {
		if len(hc.Status.Version.History) > 1 {
			return true
		}
		for _, entry := range hc.Status.Version.History {
			if entry.State == configv1.CompletedUpdate || entry.CompletionTime != nil {
				return true
			}
			if entry.Image != "" && entry.Image != desiredReleaseImage {
				return true
			}
			if entry.Version != "" && entry.Version != desiredVersion {
				return true
			}
		}
	}
	return false
}

// The AWS interface decision and renderer must use the same live parent reference,
// including a confirmed absent parent. Never substitute an informer miss for that read.
type awsTemplateWriteGuard struct {
	reader   client.Reader
	parent   awsTemplateParent
	template *capiaws.AWSMachineTemplate
	target   *controlPlaneReleaseTarget // nil when no HC target was read
}

type awsTemplateParent struct {
	exists bool
	uid    types.UID
	ref    capiv1.ContractVersionedObjectReference
}

func readAWSTemplateParent(ctx context.Context, reader client.Reader, key client.ObjectKey, obj client.Object) (awsTemplateParent, error) {
	if err := reader.Get(ctx, key, obj); err != nil {
		return awsTemplateParent{}, client.IgnoreNotFound(err)
	}
	parent := awsTemplateParent{exists: true, uid: obj.GetUID()}
	switch p := obj.(type) {
	case *capiv1.MachineDeployment:
		parent.ref = p.Spec.Template.Spec.InfrastructureRef
	case *capiv1.MachineSet:
		parent.ref = p.Spec.Template.Spec.InfrastructureRef
	default:
		return awsTemplateParent{}, fmt.Errorf("unexpected AWS machine template parent %T", obj)
	}
	return parent, nil
}

func (r NodePoolReconciler) awsTemplateWriteGuard(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster) (*awsTemplateWriteGuard, error) {
	key := client.ObjectKey{Namespace: manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name), Name: nodePool.Name}
	var parent client.Object = &capiv1.MachineSet{}
	if nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeReplace {
		parent = &capiv1.MachineDeployment{}
	}
	observed, err := readAWSTemplateParent(ctx, r.apiReader, key, parent)
	if err != nil {
		return nil, fmt.Errorf("reading AWS machine template parent %s: %w", key, err)
	}
	guard := &awsTemplateWriteGuard{reader: r.apiReader, parent: observed}
	guard.template, err = guard.readReferencedTemplate(ctx, key.Namespace)
	if err != nil {
		return nil, err
	}
	return guard, nil
}

func (g *awsTemplateWriteGuard) readReferencedTemplate(ctx context.Context, namespace string) (*capiaws.AWSMachineTemplate, error) {
	if g.parent.ref.Name == "" {
		return nil, nil
	}
	key := client.ObjectKey{Namespace: namespace, Name: g.parent.ref.Name}
	template := &capiaws.AWSMachineTemplate{}
	if err := g.reader.Get(ctx, key, template); err != nil {
		return nil, client.IgnoreNotFound(fmt.Errorf("reading referenced AWSMachineTemplate %s: %w", key, err))
	}
	return template, nil
}

type controlPlaneReleaseTarget struct {
	uid   types.UID
	image string
}

func controlPlaneTarget(hc *hyperv1.HostedCluster) controlPlaneReleaseTarget {
	return controlPlaneReleaseTarget{uid: hc.UID, image: imageregistry.HCControlPlaneReleaseImage(hc)}
}

// resolveAWSNetworkInterfaceTypeCheck computes the control plane version check for
// spec.platform.aws.networkInterfaceType once. When the field is unset and the existing template
// does not carry a value, no version lookup is performed.
func (r NodePoolReconciler) resolveAWSNetworkInterfaceTypeCheck(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster) awsNetworkInterfaceTypeCheck {
	if !featuregate.Gate().Enabled(featuregate.AWSEFA) || nodePool.Spec.Platform.AWS == nil {
		return awsNetworkInterfaceTypeCheck{}
	}
	guard, err := r.awsTemplateWriteGuard(ctx, nodePool, hc)
	if err != nil {
		return awsNetworkInterfaceTypeCheck{lookupErr: err}
	}
	result := awsNetworkInterfaceTypeCheck{guard: guard}
	reqs := awsMinVersionRequirements(nodePool)
	if len(reqs) == 0 {
		if guard.template == nil || guard.template.Spec.Template.Spec.NetworkInterfaceType == "" {
			return result
		}
		reqs = []minVersionRequirement{{field: "networkInterfaceType", min: awsNetworkInterfaceTypeMinVersion, requireConfirmedVersion: true}}
	}
	check, err := r.resolveUnmetMinVersionRequirements(ctx, hc, reqs)
	guard.target = check.target
	if err != nil {
		result.withhold, result.lookupErr = true, err
		return result
	}
	result.withhold = hasMinVersionRequirement(check.unmet, "networkInterfaceType") || hasMinVersionRequirement(check.unconfirmed, "networkInterfaceType")
	result.waitingForProvider = check.waitingForProvider
	result.validationErr = formatMinVersionError(check)
	return result
}

// nestedVirtualizationSupportedInstanceFamilies are the EC2 instance families that support
// CpuOptions.NestedVirtualization, per AWS's "Supported CPU options" documentation:
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/cpu-options-supported-instances-values.html
// This includes the base family (e.g. "c8i") and its "-flex" variant (e.g. "c8i-flex"), both of
// which were made generally available together for each family.
var nestedVirtualizationSupportedInstanceFamilies = []string{"c8i", "m8i", "r8i"}

// validateNestedVirtualizationInstanceType returns an error if cpuOptions.nestedVirtualizationPolicy
// is set on an EC2 instance type that doesn't support it. Nested virtualization is only supported
// on 8th generation Intel-based instance types (c8i, m8i, r8i, and their "-flex" variants).
func validateNestedVirtualizationInstanceType(cpuOptions hyperv1.CPUOptions, instanceType string) error {
	if cpuOptions.NestedVirtualizationPolicy != hyperv1.NestedVirtualizationEnabled {
		// Nothing to validate: the field is unset, or explicitly disabled (a no-op on any instance type).
		return nil
	}

	family, _, _ := strings.Cut(instanceType, ".")
	for _, supported := range nestedVirtualizationSupportedInstanceFamilies {
		if family == supported || family == supported+"-flex" {
			return nil
		}
	}

	return fmt.Errorf("cpuOptions.nestedVirtualizationPolicy is only supported on C8i, M8i, and R8i instance families (including their -flex variants), got instanceType %q", instanceType)
}

// getWindowsAMI returns the appropriate Windows AMI for the given region from release image metadata.
func getWindowsAMI(region string, specifiedArch string, releaseImage *releaseinfo.ReleaseImage) (string, error) {
	if releaseImage == nil {
		return "", fmt.Errorf("release image is nil")
	}

	if releaseImage.StreamMetadata == nil {
		return "", fmt.Errorf("release image stream metadata is nil")
	}

	archData, foundArch := releaseImage.StreamMetadata.Architectures[hyperv1.ArchAliases[specifiedArch]]
	if !foundArch {
		return "", fmt.Errorf("couldn't find OS metadata for architecture %q", specifiedArch)
	}

	// Access the rhel-coreos-extensions aws-winli data
	if archData.RHELCoreOSExtensions == nil {
		return "", fmt.Errorf("no rhel-coreos-extensions data found in release image metadata")
	}
	if archData.RHELCoreOSExtensions.AwsWinLi == nil || archData.RHELCoreOSExtensions.AwsWinLi.Regions == nil {
		return "", fmt.Errorf("no aws-winli regions data found in release image metadata")
	}

	regionData, exists := archData.RHELCoreOSExtensions.AwsWinLi.Regions[region]
	if !exists {
		return "", fmt.Errorf("no Windows AMI found for region %s in release image metadata", region)
	}

	if regionData.Image == "" {
		return "", fmt.Errorf("windows AMI image is empty for region %s in release image metadata", region)
	}

	return regionData.Image, nil
}
