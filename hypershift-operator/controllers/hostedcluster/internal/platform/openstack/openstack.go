package openstack

import (
	"context"
	"fmt"
	"os"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/cloud/openstack"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/images"
	"github.com/openshift/hypershift/support/openstackutil"
	"github.com/openshift/hypershift/support/upsert"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	capo "sigs.k8s.io/cluster-api-provider-openstack/api/v1beta2"
	ospcapicore "sigs.k8s.io/cluster-api-provider-openstack/capicore/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
)

const (
	sgRuleDescription = "Managed by the Hypershift Control Plane Operator"

	// OpenStackResourceControllerLogLevel is the log level for OpenStack resource controller running
	// alongside the Cluster API provider for OpenStack. The log level is set to 4 (info) by default.
	// until we have a better way to control the log level.
	// See https://github.com/k-orc/openstack-resource-controller/issues/156
	OpenStackResourceControllerLogLevel = "4"
)

type OpenStack struct {
	capiProviderImage string
	orcImage          string
	payloadVersion    *semver.Version
}

func New(capiProviderImage string, orcImage string, payloadVersion *semver.Version) *OpenStack {
	return &OpenStack{
		capiProviderImage: capiProviderImage,
		orcImage:          orcImage,
		payloadVersion:    payloadVersion,
	}
}

func (a OpenStack) ReconcileCAPIInfraCR(ctx context.Context, client client.Client, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster,
	controlPlaneNamespace string, apiEndpoint hyperv1.APIEndpoint,
) (client.Object, error) {
	openStackCluster := &capo.OpenStackCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hcluster.Name,
			Namespace: controlPlaneNamespace,
		},
	}
	openStackPlatform := hcluster.Spec.Platform.OpenStack
	if openStackPlatform == nil {
		return nil, fmt.Errorf("failed to reconcile OpenStack CAPI cluster, empty OpenStack platform spec")
	}

	openStackCluster.Spec.IdentityRef = capo.OpenStackIdentityReference{
		Name:      openStackPlatform.IdentityRef.Name,
		CloudName: openStackPlatform.IdentityRef.CloudName,
	}
	if _, err := createOrUpdate(ctx, client, openStackCluster, func() error {
		err := reconcileOpenStackClusterSpec(hcluster, &openStackCluster.Spec, apiEndpoint)
		if err != nil {
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return openStackCluster, nil
}

func reconcileOpenStackClusterSpec(hcluster *hyperv1.HostedCluster, openStackClusterSpec *capo.OpenStackClusterSpec, apiEndpoint hyperv1.APIEndpoint) error {
	machineNetworks := hcluster.Spec.Networking.MachineNetwork
	if len(machineNetworks) == 0 {
		return fmt.Errorf("failed to reconcile OpenStackClusterSpec, empty machine networks")
	}

	openStackPlatform := hcluster.Spec.Platform.OpenStack

	// The HCP endpoint is empty during bootstrap. CAPO v1beta2 rejects an empty
	// endpoint object, so leave it unset until the HCP has published an endpoint.
	if apiEndpoint.Host != "" && apiEndpoint.Port > 0 {
		openStackClusterSpec.ControlPlaneEndpoint = &ospcapicore.APIEndpoint{
			Host: apiEndpoint.Host,
			Port: apiEndpoint.Port,
		}
	}

	if len(openStackPlatform.Subnets) > 0 {
		openStackClusterSpec.Subnets = make([]capo.SubnetParam, len(openStackPlatform.Subnets))
		for i := range openStackPlatform.Subnets {
			subnet := openStackPlatform.Subnets[i]
			openStackClusterSpec.Subnets[i] = capo.SubnetParam{ID: subnet.ID}
			subnetFilter := subnet.Filter
			if subnetFilter != nil {
				openStackClusterSpec.Subnets[i].Filter = &capo.SubnetFilter{
					Name:                subnetFilter.Name,
					Description:         subnetFilter.Description,
					ProjectID:           subnetFilter.ProjectID,
					IPVersion:           int32(subnetFilter.IPVersion),
					GatewayIP:           subnetFilter.GatewayIP,
					CIDR:                subnetFilter.CIDR,
					IPv6AddressMode:     subnetFilter.IPv6AddressMode,
					IPv6RAMode:          subnetFilter.IPv6RAMode,
					FilterByNeutronTags: openstackutil.CreateCAPOFilterTags(subnetFilter.Tags, subnetFilter.TagsAny, subnetFilter.NotTags, subnetFilter.NotTagsAny),
				}
			}
		}
	} else {
		openStackClusterSpec.ManagedSubnets = make([]capo.SubnetSpec, len(machineNetworks))
		// Only one Subnet is supported in CAPO
		openStackClusterSpec.ManagedSubnets[0] = capo.SubnetSpec{
			CIDR: machineNetworks[0].CIDR.String(),
		}
		for i := range openStackPlatform.ManagedSubnets {
			openStackClusterSpec.ManagedSubnets[i].DNSNameservers = openStackPlatform.ManagedSubnets[i].DNSNameservers
			allocationPools := openStackPlatform.ManagedSubnets[i].AllocationPools
			openStackClusterSpec.ManagedSubnets[i].AllocationPools = make([]capo.AllocationPool, len(allocationPools))
			for j := range allocationPools {
				openStackClusterSpec.ManagedSubnets[i].AllocationPools[j] = capo.AllocationPool{
					Start: allocationPools[j].Start,
					End:   allocationPools[j].End,
				}
			}
		}
	}
	if openStackPlatform.Router != nil {
		openStackClusterSpec.Router = &capo.RouterParam{ID: openStackPlatform.Router.ID}
		if openStackPlatform.Router.Filter != nil {
			routerFilter := openStackPlatform.Router.Filter
			openStackClusterSpec.Router.Filter = &capo.RouterFilter{
				Name:                routerFilter.Name,
				Description:         routerFilter.Description,
				ProjectID:           routerFilter.ProjectID,
				FilterByNeutronTags: openstackutil.CreateCAPOFilterTags(routerFilter.Tags, routerFilter.TagsAny, routerFilter.NotTags, routerFilter.NotTagsAny),
			}

		}
	}
	if openStackPlatform.Network != nil {
		openStackClusterSpec.Network = &capo.NetworkParam{ID: openStackPlatform.Network.ID}
		if openStackPlatform.Network.Filter != nil {
			openStackClusterSpec.Network.Filter = openstackutil.CreateCAPONetworkFilter(openStackPlatform.Network.Filter)
		}
	}
	if openStackPlatform.NetworkMTU != nil {
		// CAPO v1beta2 moved NetworkMTU onto the ManagedNetwork sub-struct.
		openStackClusterSpec.ManagedNetwork = &capo.ManagedNetwork{
			MTU: ptr.To(int32(*openStackPlatform.NetworkMTU)),
		}
	}
	if openStackPlatform.ExternalNetwork != nil {
		openStackClusterSpec.ExternalNetwork = &capo.NetworkParam{ID: openStackPlatform.ExternalNetwork.ID}
		if openStackPlatform.ExternalNetwork.Filter != nil {
			openStackClusterSpec.ExternalNetwork.Filter = openstackutil.CreateCAPONetworkFilter(openStackPlatform.ExternalNetwork.Filter)
		}
	}
	if openStackPlatform.DisableExternalNetwork != nil {
		// CAPO v1beta2 replaced DisableExternalNetwork with the inverse EnableExternalNetwork.
		openStackClusterSpec.EnableExternalNetwork = ptr.To(!*openStackPlatform.DisableExternalNetwork)
	}
	// CAPO v1beta2 replaced DisableAPIServerFloatingIP with APIServer.EnableFloatingIP (inverse).
	openStackClusterSpec.APIServer = &capo.APIServer{
		EnableFloatingIP: ptr.To(false),
	}
	openStackClusterSpec.ManagedSecurityGroups = &capo.ManagedSecurityGroups{
		ClusterNodesSecurityGroupRules: defaultWorkerSecurityGroupRules(machineNetworksToStrings(machineNetworks)),
	}

	// Users are permitted to specify additional tags to be applied to the OpenStack resources
	// but the default tag will be compliant with the OpenShift Cluster ID.
	openStackClusterSpec.Tags = []string{"openshiftClusterID=" + hcluster.Spec.InfraID}
	openStackClusterSpec.Tags = append(openStackClusterSpec.Tags, openStackPlatform.Tags...)

	return nil
}

func (a OpenStack) CAPIProviderDeploymentSpec(hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) (*appsv1.DeploymentSpec, error) {
	capoImage := a.capiProviderImage
	if envImage := os.Getenv(images.OpenStackCAPIProviderEnvVar); len(envImage) > 0 {
		capoImage = envImage
	}
	if override, ok := hcluster.Annotations[hyperv1.ClusterAPIOpenStackProviderImage]; ok {
		capoImage = override
	}
	orcImage := a.orcImage
	if envImage := os.Getenv(images.OpenStackResourceControllerEnvVar); len(envImage) > 0 {
		orcImage = envImage
	}
	if override, ok := hcluster.Annotations[hyperv1.OpenStackResourceControllerImage]; ok {
		orcImage = override
	}

	capoArgs := []string{
		"--namespace=$(MY_NAMESPACE)",
		"--leader-elect",
		"--v=2",
		// HyperShift runs CAPO in a namespace-scoped deployment and manages CRDs
		// itself. CAPO v0.14 introduced a crdmigrator controller that requires
		// cluster-scoped RBAC (list openstackclusteridentities, patch
		// customresourcedefinitions) that we do not and cannot grant. Skipping
		// all phases causes crdmigrator.SetupWithManager to return early without
		// registering the controller, eliminating the spurious RBAC errors.
		"--skip-crd-migration-phases=StorageVersionMigration",
		"--skip-crd-migration-phases=CleanupManagedFields",
	}

	if hcp != nil && a.payloadVersion != nil && (a.payloadVersion.Major >= 5 || (a.payloadVersion.Major == 4 && a.payloadVersion.Minor >= 23)) {
		tlsArgs, err := config.TLSArgs(hcp.Spec.Configuration.GetTLSSecurityProfile())
		if err != nil {
			return nil, err
		}
		if len(tlsArgs) > 0 {
			capoArgs = append(capoArgs, tlsArgs...)
		}
	}

	allowPrivilegeEscalation := false
	defaultMode := int32(0o640)
	deploymentSpec := appsv1.DeploymentSpec{
		Replicas: ptr.To[int32](1),
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				TerminationGracePeriodSeconds: ptr.To[int64](10),
				Volumes: []corev1.Volume{
					{
						Name: "capi-webhooks-tls",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								DefaultMode: &defaultMode,
								SecretName:  "capi-webhooks-tls",
							},
						},
					},
					{
						Name: "svc-kubeconfig",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								DefaultMode: &defaultMode,
								SecretName:  "service-network-admin-kubeconfig",
								Optional:    ptr.To(true),
							},
						},
					},
				},
				Containers: []corev1.Container{{
					Name:            "manager",
					Image:           capoImage,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"/manager"},
					Args:            capoArgs,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("10m"),
							corev1.ResourceMemory: resource.MustParse("10Mi"),
						},
					},
					Ports: []corev1.ContainerPort{
						{
							Name:          "healthz",
							ContainerPort: 9440,
							Protocol:      corev1.ProtocolTCP,
						},
					},
					LivenessProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{
								Path: "/healthz",
								Port: intstr.FromString("healthz"),
							},
						},
					},
					ReadinessProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{
								Path: "/readyz",
								Port: intstr.FromString("healthz"),
							},
						},
					},
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "capi-webhooks-tls",
							ReadOnly:  true,
							MountPath: "/tmp/k8s-webhook-server/serving-certs",
						},
						{
							Name:      "svc-kubeconfig",
							MountPath: "/etc/kubernetes",
						},
					},
					Env: []corev1.EnvVar{
						{
							Name: "MY_NAMESPACE",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: "metadata.namespace",
								},
							},
						},
					},
				}},
			},
		},
	}

	// Add the ORC manager container if the payload version is 4.19 or later
	// ORC was decoupled from CAPO in 4.19 but was part of CAPO in 4.18.
	if a.payloadVersion != nil && (a.payloadVersion.Major >= 5 || (a.payloadVersion.Major == 4 && a.payloadVersion.Minor > 18)) {
		deploymentSpec.Template.Spec.Containers = append(deploymentSpec.Template.Spec.Containers, corev1.Container{
			Name:            "orc-manager",
			Image:           orcImage,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"/manager"},
			Args: []string{
				"--namespace=$(MY_NAMESPACE)",
				"--leader-elect",
				"--health-probe-bind-address=:8081",
				// Workaround until we address better logging in ORC:
				// https://github.com/k-orc/openstack-resource-controller/issues/156
				"--zap-log-level=" + OpenStackResourceControllerLogLevel,
			},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: &allowPrivilegeEscalation,
				Capabilities: &corev1.Capabilities{
					Drop: []corev1.Capability{
						"ALL",
					},
				},
			},
			LivenessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{
						Path: "/healthz",
						Port: intstr.FromInt(8081),
					},
				},
				InitialDelaySeconds: 15,
				PeriodSeconds:       20,
			},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{
						Path: "/readyz",
						Port: intstr.FromInt(8081),
					},
				},
				InitialDelaySeconds: 5,
				PeriodSeconds:       10,
			},
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
			},
			Env: []corev1.EnvVar{
				{
					Name: "MY_NAMESPACE",
					ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{
							FieldPath: "metadata.namespace",
						},
					},
				},
			},
		},
		)
	}

	return &deploymentSpec, nil
}

func (a OpenStack) ReconcileCredentials(ctx context.Context, c client.Client, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster, controlPlaneNamespace string) error {
	if err := a.reconcileCloudsYaml(ctx, c, createOrUpdate, controlPlaneNamespace, hcluster.Namespace, hcluster.Spec.Platform.OpenStack.IdentityRef.Name); err != nil {
		return fmt.Errorf("failed to reconcile OpenStack clouds.yaml: %w", err)
	}

	// Sync CNCC secret
	if err := a.reconcileOpenStackCredentialsSecret(ctx, c, createOrUpdate, hcluster, controlPlaneNamespace, "cloud-network-config-controller-creds"); err != nil {
		return err
	}
	// Sync Cinder CSI driver secret
	if err := a.reconcileOpenStackCredentialsSecret(ctx, c, createOrUpdate, hcluster, controlPlaneNamespace, "openstack-cloud-credentials"); err != nil {
		return err
	}

	// Sync Manila CSI driver secret
	if err := a.reconcileOpenStackCredentialsSecret(ctx, c, createOrUpdate, hcluster, controlPlaneNamespace, "manila-cloud-credentials"); err != nil {
		return err
	}

	return nil
}

// reconcileOpenStackCredentialsSecret is a wrapper used to reconcile the OpenStack cloud config secret.
func (a OpenStack) reconcileOpenStackCredentialsSecret(ctx context.Context, c client.Client, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster, controlPlaneNamespace, name string) error {
	credentialsSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcluster.Namespace, Name: hcluster.Spec.Platform.OpenStack.IdentityRef.Name}}
	if err := c.Get(ctx, client.ObjectKeyFromObject(credentialsSecret), credentialsSecret); err != nil {
		return fmt.Errorf("failed to get OpenStack credentials secret: %w", err)
	}

	caCertData := openstack.GetCACertFromCredentialsSecret(credentialsSecret)
	credsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: controlPlaneNamespace, Name: name},
		Data:       map[string][]byte{},
	}
	credsSecret.Data[openstack.CloudsSecretKey] = credentialsSecret.Data[openstack.CloudsSecretKey]
	if caCertData != nil {
		credsSecret.Data[openstack.CABundleKey] = caCertData
	}

	if _, err := createOrUpdate(ctx, c, credsSecret, func() error {
		return openstack.ReconcileCloudConfigSecret(hcluster.Spec.Platform.OpenStack, credsSecret, credentialsSecret, caCertData, hcluster.Spec.Networking.MachineNetwork)
	}); err != nil {
		return fmt.Errorf("failed to reconcile OpenStack cloud config for %s: %w", name, err)
	}

	return nil
}

func (a OpenStack) reconcileCloudsYaml(ctx context.Context, c client.Client, createOrUpdate upsert.CreateOrUpdateFN, controlPlaneNamespace string, clusterNamespace string, identityRefName string) error {
	var source corev1.Secret

	// Sync user clouds.yaml secret
	clusterCloudsSecret := client.ObjectKey{Namespace: clusterNamespace, Name: identityRefName}
	if err := c.Get(ctx, clusterCloudsSecret, &source); err != nil {
		return fmt.Errorf("failed to get secret %s: %w", clusterCloudsSecret, err)
	}

	userCloudsSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: controlPlaneNamespace, Name: identityRefName}}
	_, err := createOrUpdate(ctx, c, userCloudsSecret, func() error {
		if userCloudsSecret.Data == nil {
			userCloudsSecret.Data = map[string][]byte{}
		}
		if _, ok := source.Data[openstack.CASecretKey]; ok {
			userCloudsSecret.Data[openstack.CASecretKey] = source.Data[openstack.CASecretKey]
		}
		userCloudsSecret.Data[openstack.CloudsSecretKey] = source.Data[openstack.CloudsSecretKey]
		return nil
	})

	return err
}

func (a OpenStack) ReconcileSecretEncryption(ctx context.Context, c client.Client, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster, controlPlaneNamespace string) error {
	return nil
}

func (a OpenStack) CAPIProviderPolicyRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{
			APIGroups: []string{"ipam.cluster.x-k8s.io"},
			Resources: []string{"ipaddressclaims", "ipaddressclaims/status"},
			Verbs:     []string{rbacv1.VerbAll},
		},
		{
			APIGroups: []string{"ipam.cluster.x-k8s.io"},
			Resources: []string{"ipaddresses", "ipaddresses/status"},
			Verbs:     []string{"create", "delete", "get", "list", "update", "watch"},
		},
		// We deploy ORC in the same namespace as the CAPI provider, so we need to create the
		// necessary RBAC policy rules for ORC to manage the OpenStack resources.
		// Note that we use a wildcard here ORC has a lot of resources.
		{
			APIGroups: []string{"openstack.k-orc.cloud"},
			Resources: []string{"*"},
			Verbs:     []string{rbacv1.VerbAll},
		},
	}
}

func (a OpenStack) DeleteCredentials(ctx context.Context, c client.Client, hcluster *hyperv1.HostedCluster, controlPlaneNamespace string) error {
	return nil
}

func machineNetworksToStrings(machineNetworks []hyperv1.MachineNetworkEntry) []string {
	var machineNetworksStr []string
	for _, machineNetwork := range machineNetworks {
		machineNetworksStr = append(machineNetworksStr, machineNetwork.CIDR.String())
	}
	return machineNetworksStr
}

func defaultWorkerSecurityGroupRules(machineCIDRs []string) []capo.SecurityGroupRuleSpec {
	ingressRules := []capo.SecurityGroupRuleSpec{}

	// Rules for worker security group with the remote IP prefix set to the machine CIDRs
	for _, machineCIDR := range machineCIDRs {
		machineCIDRInboundRules := []capo.SecurityGroupRuleSpec{
			{
				Name:     "esp-ingress",
				Protocol: ptr.To("esp"),
			},
			{
				Name:     "icmp-ingress",
				Protocol: ptr.To("icmp"),
			},
			{
				Name:         "router-ingress",
				Protocol:     ptr.To("tcp"),
				PortRangeMin: ptr.To[int32](1936),
				PortRangeMax: ptr.To[int32](1936),
			},
			{
				Name:         "ssh-ingress",
				Protocol:     ptr.To("tcp"),
				PortRangeMin: ptr.To[int32](22),
				PortRangeMax: ptr.To[int32](22),
			},
			{
				Name:     "vrrp-ingress",
				Protocol: ptr.To("vrrp"),
			},
		}

		for i, rule := range machineCIDRInboundRules {
			rule.RemoteIPPrefix = ptr.To(machineCIDR)
			machineCIDRInboundRules[i] = rule
		}

		ingressRules = append(ingressRules, machineCIDRInboundRules...)
	}

	// Rules open to all
	allIngressRules := []capo.SecurityGroupRuleSpec{
		{
			Name:         "http-ingress",
			Protocol:     ptr.To("tcp"),
			PortRangeMin: ptr.To[int32](80),
			PortRangeMax: ptr.To[int32](80),
		},
		{
			Name:         "https-ingress",
			Protocol:     ptr.To("tcp"),
			PortRangeMin: ptr.To[int32](443),
			PortRangeMax: ptr.To[int32](443),
		},
		{
			Name:         "geneve-ingress",
			Protocol:     ptr.To("udp"),
			PortRangeMin: ptr.To[int32](6081),
			PortRangeMax: ptr.To[int32](6081),
		},
		{
			Name:         "ike-ingress",
			Protocol:     ptr.To("udp"),
			PortRangeMin: ptr.To[int32](500),
			PortRangeMax: ptr.To[int32](500),
		},
		{
			Name:         "ike-nat-ingress",
			Protocol:     ptr.To("udp"),
			PortRangeMin: ptr.To[int32](4500),
			PortRangeMax: ptr.To[int32](4500),
		},
		{
			Name:         "internal-ingress-tcp",
			Protocol:     ptr.To("tcp"),
			PortRangeMin: ptr.To[int32](9000),
			PortRangeMax: ptr.To[int32](9999),
		},
		{
			Name:         "internal-ingress-udp",
			Protocol:     ptr.To("udp"),
			PortRangeMin: ptr.To[int32](9000),
			PortRangeMax: ptr.To[int32](9999),
		},
		{
			Name:         "vxlan-ingress",
			Protocol:     ptr.To("udp"),
			PortRangeMin: ptr.To[int32](4789),
			PortRangeMax: ptr.To[int32](4789),
		},
	}
	for i, rule := range allIngressRules {
		rule.RemoteIPPrefix = ptr.To("0.0.0.0/0")
		allIngressRules[i] = rule
	}
	ingressRules = append(ingressRules, allIngressRules...)

	// Common attributes for all rules
	for i, rule := range ingressRules {
		rule.Description = ptr.To(sgRuleDescription)
		rule.Direction = "ingress"
		rule.EtherType = ptr.To("IPv4")
		ingressRules[i] = rule
	}

	return ingressRules
}
