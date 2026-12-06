package nodepool

import (
	"context"
	"fmt"
	"sort"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	"github.com/openshift/hypershift/support/releaseinfo"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/errors"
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
	if c.withholdAWSNetworkInterfaceType {
		// The HostedCluster's CAPA ignores this field, so writing it would only change the
		// template hash and replace the instances. ValidPlatformConfig reports why.
		desiredSpec.Template.Spec.NetworkInterfaceType = ""
	}

	hashedSpec := *desiredSpec.DeepCopy()
	// set tags to nil so that it doesn't get considered in the hash calculation for the MachineTemplate name.
	// this is to avoid a rolling upgrade when tags are changed.
	hashedSpec.Template.Spec.AdditionalTags = nil
	templateName, err := templateNameGenerator(hashedSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to generate template name: %w", err)
	}

	existingTemplate := &capiaws.AWSMachineTemplate{}
	if err := c.getExistingMachineTemplate(ctx, existingTemplate); err == nil {
		opts := cmp.Options{
			cmpopts.IgnoreFields(capiaws.AWSMachineSpec{}, "AdditionalTags"),
		}

		if cmp.Equal(*desiredSpec, existingTemplate.Spec, opts...) {
			// If a template already exist and the spec has not changed (excluding AdditionalTags), we should reuse the existing template name.
			// This is especially important for clusters created before the change that omitted the AdditionalTags from template name generation (https://github.com/openshift/hypershift/pull/6285).
			// Otherwise, we would end up with a new template name and trigger a rolling upgrade.
			templateName = existingTemplate.Name
		}
	} else if client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("failed to get existing AWSMachineTemplate: %w", err)
	}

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

func (r NodePoolReconciler) validateAWSPlatformConfig(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster, _ *hyperv1.NodePoolCondition) error {
	if err := r.validateMinHostedClusterVersion(ctx, hc, awsMinVersionRequirements(nodePool, hc)); err != nil {
		return err
	}

	if err := validateNestedVirtualizationInstanceType(nodePool.Spec.Platform.AWS.CPUOptions, nodePool.Spec.Platform.AWS.InstanceType); err != nil {
		return err
	}

	return nil
}

// minVersionRequirement records that a NodePool field needs a minimum HostedCluster
// control-plane minor version, typically because the CAPI provider in that release
// payload added the field it is translated to.
type minVersionRequirement struct {
	// field is the NodePool field path reported to the user.
	field string
	// min is compared on major.minor only, so that pre-release and nightly payloads of
	// the minimum minor (for example 4.19.0-rc.1) satisfy the requirement.
	min semver.Version
}

var (
	// awsCapacityReservationMinVersion is the first release whose CAPA supports capacity reservations.
	awsCapacityReservationMinVersion = semver.MustParse("4.19.0")
	// awsNetworkInterfaceTypeMinVersion is the first release whose CAPA supports AWSMachineSpec.NetworkInterfaceType.
	awsNetworkInterfaceTypeMinVersion = semver.MustParse("4.19.0")
)

// awsMinVersionRequirements returns the minimum HostedCluster versions required by the AWS
// NodePool fields that are set. A field is only included when it would be applied: feature
// gated fields are skipped while their gate is disabled, and CAPA-dependent fields are skipped
// when the HostedCluster overrides the CAPA image via the capi-provider-aws-image annotation.
func awsMinVersionRequirements(nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster) []minVersionRequirement {
	aws := nodePool.Spec.Platform.AWS
	if aws == nil {
		return nil
	}

	var reqs []minVersionRequirement
	if aws.Placement != nil && aws.Placement.CapacityReservation != nil {
		reqs = append(reqs, minVersionRequirement{field: "capacityReservation", min: awsCapacityReservationMinVersion})
	}
	if featuregate.Gate().Enabled(featuregate.AWSEFA) &&
		aws.NetworkInterfaceType != "" &&
		hc.Annotations[hyperv1.ClusterAPIProviderAWSImage] == "" {
		reqs = append(reqs, minVersionRequirement{field: "networkInterfaceType", min: awsNetworkInterfaceTypeMinVersion})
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

// validateMinHostedClusterVersion resolves the HostedCluster version once and returns an error
// listing every requirement that version does not meet. An empty reqs slice does no lookup.
func (r NodePoolReconciler) validateMinHostedClusterVersion(ctx context.Context, hc *hyperv1.HostedCluster, reqs []minVersionRequirement) error {
	hostedClusterVersion, unmet, err := r.resolveUnmetMinVersionRequirements(ctx, hc, reqs)
	if err != nil {
		return err
	}
	if len(unmet) == 0 {
		return nil
	}
	msgs := make([]string, 0, len(unmet))
	for _, req := range unmet {
		msgs = append(msgs, fmt.Sprintf("%s requires %d.%d+", req.field, req.min.Major, req.min.Minor))
	}
	return fmt.Errorf("HostedCluster version %s does not meet NodePool field requirements: %s",
		hostedClusterVersion.String(), strings.Join(msgs, ", "))
}

// resolveUnmetMinVersionRequirements resolves the HostedCluster version once and returns it with
// the requirements it does not meet. An empty reqs slice does no lookup and returns a nil version.
// Validation and machine template rendering both use it, so the ValidPlatformConfig condition and
// the rendered template always agree on which fields are below their minimum version.
func (r NodePoolReconciler) resolveUnmetMinVersionRequirements(ctx context.Context, hc *hyperv1.HostedCluster, reqs []minVersionRequirement) (*semver.Version, []minVersionRequirement, error) {
	if len(reqs) == 0 {
		return nil, nil, nil
	}

	pullSecretBytes, err := r.getPullSecretBytes(ctx, hc)
	if err != nil {
		return nil, nil, err
	}
	hostedClusterVersion, err := r.getHostedClusterVersion(ctx, hc, pullSecretBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get controlPlane version: %w", err)
	}
	return hostedClusterVersion, unmetMinVersionRequirements(*hostedClusterVersion, reqs), nil
}

// withholdAWSNetworkInterfaceType reports whether networkInterfaceType must be left out of the
// rendered AWSMachineTemplate because the HostedCluster control plane is older than the CAPA
// release that supports it. Writing the field anyway would change the template hash and replace
// the instances, while the older CAPA ignores it and launches the default interface type.
// capacityReservation is deliberately not withheld here: it predates this check, so withholding it
// would change the template hash of existing NodePools and replace their instances.
func (r NodePoolReconciler) withholdAWSNetworkInterfaceType(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster) (bool, error) {
	var reqs []minVersionRequirement
	for _, req := range awsMinVersionRequirements(nodePool, hc) {
		if req.field == "networkInterfaceType" {
			reqs = append(reqs, req)
		}
	}
	_, unmet, err := r.resolveUnmetMinVersionRequirements(ctx, hc, reqs)
	if err != nil {
		return false, err
	}
	return len(unmet) > 0, nil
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
