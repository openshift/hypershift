//go:build e2ev2

// This file defines the control plane workload registry.
// Add new workload entries here when onboarding new components.

package internal

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/blang/semver"
	"k8s.io/apimachinery/pkg/util/wait"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	etcdsupport "github.com/openshift/hypershift/support/etcd"
	"github.com/openshift/hypershift/support/podspec"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
)

// WorkloadSpec represents a control plane workload with its pod selector
type WorkloadSpec struct {
	Type        string
	Name        string
	Platform    *hyperv1.PlatformType
	MaxVersion  *semver.Version // if set, workload is only expected on clusters < this version
	PodSelector map[string]string
}

// GetControlPlaneWorkloads returns a static list of control plane workloads
func GetControlPlaneWorkloads() []WorkloadSpec {
	awsPlatform := hyperv1.AWSPlatform
	azurePlatform := hyperv1.AzurePlatform
	gcpPlatform := hyperv1.GCPPlatform
	kubevirtPlatform := hyperv1.KubevirtPlatform
	openstackPlatform := hyperv1.OpenStackPlatform
	powervsPlatform := hyperv1.PowerVSPlatform

	return []WorkloadSpec{
		{
			Type: "CronJob",
			Name: "olm-collect-profiles",
			PodSelector: map[string]string{
				"app": "olm-collect-profiles",
				"hypershift.openshift.io/control-plane-component":    "olm-collect-profiles",
				"hypershift.openshift.io/need-management-kas-access": "true",
			},
		},
		{
			Type:     "Deployment",
			Name:     "aws-cloud-controller-manager",
			Platform: &awsPlatform,
			PodSelector: map[string]string{
				"app": "cloud-controller-manager",
			},
		},
		{
			Type:     "Deployment",
			Name:     "aws-ebs-csi-driver-controller",
			Platform: &awsPlatform,
			PodSelector: map[string]string{
				"app": "aws-ebs-csi-driver-controller",
			},
		},
		{
			Type:     "Deployment",
			Name:     "aws-ebs-csi-driver-operator",
			Platform: &awsPlatform,
			PodSelector: map[string]string{
				"name": "aws-ebs-csi-driver-operator",
			},
		},
		{
			Type:     "Deployment",
			Name:     "gcp-pd-csi-driver-controller",
			Platform: &gcpPlatform,
			PodSelector: map[string]string{
				"app": "gcp-pd-csi-driver-controller",
			},
		},
		{
			Type:     "Deployment",
			Name:     "gcp-pd-csi-driver-operator",
			Platform: &gcpPlatform,
			PodSelector: map[string]string{
				"name": "gcp-pd-csi-driver-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "capi-provider",
			PodSelector: map[string]string{
				"app":           "capi-provider-controller-manager",
				"control-plane": "capi-provider-controller-manager",
			},
		},
		{
			Type: "Deployment",
			Name: "catalog-operator",
			PodSelector: map[string]string{
				"app": "catalog-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "certified-operators-catalog",
			PodSelector: map[string]string{
				"olm.catalogSource": "certified-operators",
			},
		},
		{
			Type:     "Deployment",
			Name:     "cloud-credential-operator",
			Platform: &awsPlatform,
			PodSelector: map[string]string{
				"app": "cloud-credential-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "cloud-network-config-controller",
			PodSelector: map[string]string{
				"app": "cloud-network-config-controller",
			},
		},
		{
			Type: "Deployment",
			Name: "cluster-api",
			PodSelector: map[string]string{
				"app":  "cluster-api",
				"name": "cluster-api",
			},
		},
		{
			Type: "Deployment",
			Name: "cluster-autoscaler",
			PodSelector: map[string]string{
				"app": "cluster-autoscaler",
			},
		},
		{
			Type: "Deployment",
			Name: "cluster-image-registry-operator",
			PodSelector: map[string]string{
				"name": "cluster-image-registry-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "cluster-network-operator",
			PodSelector: map[string]string{
				"name": "cluster-network-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "cluster-node-tuning-operator",
			PodSelector: map[string]string{
				"name": "cluster-node-tuning-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "cluster-policy-controller",
			PodSelector: map[string]string{
				"app": "cluster-policy-controller",
			},
		},
		{
			Type: "Deployment",
			Name: "cluster-storage-operator",
			PodSelector: map[string]string{
				"name": "cluster-storage-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "cluster-version-operator",
			PodSelector: map[string]string{
				"app":     "cluster-version-operator",
				"k8s-app": "cluster-version-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "community-operators-catalog",
			PodSelector: map[string]string{
				"olm.catalogSource": "community-operators",
			},
		},
		{
			Type: "Deployment",
			Name: "control-plane-operator",
			PodSelector: map[string]string{
				"name": "control-plane-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "control-plane-pki-operator",
			PodSelector: map[string]string{
				"app": "control-plane-pki-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "csi-snapshot-controller",
			PodSelector: map[string]string{
				"app": "csi-snapshot-controller",
			},
		},
		{
			Type: "Deployment",
			Name: "csi-snapshot-controller-operator",
			PodSelector: map[string]string{
				"app": "csi-snapshot-controller-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "dns-operator",
			PodSelector: map[string]string{
				"name": "dns-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "hosted-cluster-config-operator",
			PodSelector: map[string]string{
				"app": "hosted-cluster-config-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "ignition-server",
			PodSelector: map[string]string{
				"app": "ignition-server",
			},
		},
		{
			Type: "Deployment",
			Name: "ignition-server-proxy",
			PodSelector: map[string]string{
				"app": "ignition-server-proxy",
			},
		},
		{
			Type: "Deployment",
			Name: "ingress-operator",
			PodSelector: map[string]string{
				"name": "ingress-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "konnectivity-agent",
			PodSelector: map[string]string{
				"app": "konnectivity-agent",
			},
		},
		{
			Type: "Deployment",
			Name: "kube-apiserver",
			PodSelector: map[string]string{
				"app": "kube-apiserver",
			},
		},
		{
			Type: "Deployment",
			Name: "kube-controller-manager",
			PodSelector: map[string]string{
				"app": "kube-controller-manager",
			},
		},
		{
			Type: "Deployment",
			Name: "kube-scheduler",
			PodSelector: map[string]string{
				"app": "kube-scheduler",
			},
		},
		{
			Type: "Deployment",
			Name: "kube-storage-version-migrator",
			PodSelector: map[string]string{
				"app": "kube-storage-version-migrator",
			},
		},
		{
			Type: "Deployment",
			Name: "machine-approver",
			PodSelector: map[string]string{
				"app": "machine-approver",
			},
		},
		{
			Type: "Deployment",
			Name: "multus-admission-controller",
			PodSelector: map[string]string{
				"app": "multus-admission-controller",
			},
		},
		{
			Type: "Deployment",
			Name: "network-node-identity",
			PodSelector: map[string]string{
				"app": "network-node-identity",
			},
		},
		{
			Type: "Deployment",
			Name: "oauth-openshift",
			PodSelector: map[string]string{
				"app": "oauth-openshift",
			},
		},
		{
			Type: "Deployment",
			Name: "olm-operator",
			PodSelector: map[string]string{
				"app": "olm-operator",
			},
		},
		{
			Type: "Deployment",
			Name: "openshift-apiserver",
			PodSelector: map[string]string{
				"app": "openshift-apiserver",
			},
		},
		{
			Type: "Deployment",
			Name: "openshift-controller-manager",
			PodSelector: map[string]string{
				"app": "openshift-controller-manager",
			},
		},
		{
			Type: "Deployment",
			Name: "openshift-oauth-apiserver",
			PodSelector: map[string]string{
				"app": "openshift-oauth-apiserver",
			},
		},
		{
			Type: "Deployment",
			Name: "openshift-route-controller-manager",
			PodSelector: map[string]string{
				"app": "openshift-route-controller-manager",
			},
		},
		{
			Type: "Job",
			Name: "ovn-image-prepull",
			PodSelector: map[string]string{
				"app":                          "ovn-image-prepull",
				"batch.kubernetes.io/job-name": "ovn-image-prepull",
				"hypershift.openshift.io/control-plane-component": "ovn-image-prepull",
			},
		},
		{
			Type: "Deployment",
			Name: "ovnkube-control-plane",
			PodSelector: map[string]string{
				"app": "ovnkube-control-plane",
			},
		},
		{
			Type: "Deployment",
			Name: "packageserver",
			PodSelector: map[string]string{
				"app": "packageserver",
			},
		},
		{
			Type:       "Deployment",
			Name:       "redhat-marketplace-catalog",
			MaxVersion: &semver.Version{Major: 4, Minor: 22, Patch: 0},
			PodSelector: map[string]string{
				"olm.catalogSource": "redhat-marketplace",
			},
		},
		{
			Type: "Deployment",
			Name: "redhat-operators-catalog",
			PodSelector: map[string]string{
				"olm.catalogSource": "redhat-operators",
			},
		},
		{
			Type:     "Deployment",
			Name:     "router",
			Platform: &awsPlatform,
			PodSelector: map[string]string{
				"app": "private-router",
			},
		},
		{
			Type:     "Deployment",
			Name:     "karpenter",
			Platform: &awsPlatform,
			PodSelector: map[string]string{
				"app": "karpenter",
			},
		},
		{
			Type:     "Deployment",
			Name:     "karpenter-operator",
			Platform: &awsPlatform,
			PodSelector: map[string]string{
				"app": "karpenter-operator",
			},
		},
		{
			Type:     "Deployment",
			Name:     "aws-node-termination-handler",
			Platform: &awsPlatform,
			PodSelector: map[string]string{
				"app": "aws-node-termination-handler",
			},
		},
		{
			Type:     "Deployment",
			Name:     "gcp-cloud-controller-manager",
			Platform: &gcpPlatform,
			PodSelector: map[string]string{
				"app": "cloud-controller-manager",
			},
		},
		{
			Type:     "Deployment",
			Name:     "gcp-pd-csi-driver-controller",
			Platform: &gcpPlatform,
			PodSelector: map[string]string{
				"app": "gcp-pd-csi-driver-controller",
			},
		},
		{
			Type:     "Deployment",
			Name:     "gcp-pd-csi-driver-operator",
			Platform: &gcpPlatform,
			PodSelector: map[string]string{
				"name": "gcp-pd-csi-driver-operator",
			},
		},
		{
			Type:     "Deployment",
			Name:     "kubevirt-cloud-controller-manager",
			Platform: &kubevirtPlatform,
			PodSelector: map[string]string{
				"app": "cloud-controller-manager",
			},
		},
		{
			Type:     "Deployment",
			Name:     "kubevirt-csi-controller",
			Platform: &kubevirtPlatform,
			PodSelector: map[string]string{
				"app": "kubevirt-csi-driver",
			},
		},
		{
			Type:     "Deployment",
			Name:     "openstack-cloud-controller-manager",
			Platform: &openstackPlatform,
			PodSelector: map[string]string{
				"k8s-app": "openstack-cloud-controller-manager",
			},
		},
		{
			Type:     "Deployment",
			Name:     "powervs-cloud-controller-manager",
			Platform: &powervsPlatform,
			PodSelector: map[string]string{
				"k8s-app": "cloud-controller-manager",
			},
		},
		{
			Type: "CronJob",
			Name: "etcd-backup",
			PodSelector: map[string]string{
				"app": "etcd-backup",
			},
		},
		{
			Type: "Job",
			Name: "featuregate-generator",
			PodSelector: map[string]string{
				"app":                          "featuregate-generator",
				"batch.kubernetes.io/job-name": "featuregate-generator",
				"hypershift.openshift.io/control-plane-component":    "featuregate-generator",
				"hypershift.openshift.io/need-management-kas-access": "true",
				"job-name": "featuregate-generator",
			},
		},
		{
			Type: "StatefulSet",
			Name: "etcd",
			PodSelector: map[string]string{
				"app": "etcd",
			},
		},
		{
			Type:     "Deployment",
			Name:     "azure-cloud-controller-manager",
			Platform: &azurePlatform,
			PodSelector: map[string]string{
				"app": "cloud-controller-manager",
			},
		},
		{
			Type:     "Deployment",
			Name:     "azure-disk-csi-driver-controller",
			Platform: &azurePlatform,
			PodSelector: map[string]string{
				"app": "azure-disk-csi-driver-controller",
			},
		},
		{
			Type:     "Deployment",
			Name:     "azure-disk-csi-driver-operator",
			Platform: &azurePlatform,
			PodSelector: map[string]string{
				"name": "azure-disk-csi-driver-operator",
			},
		},
		{
			Type:     "Deployment",
			Name:     "azure-file-csi-driver-controller",
			Platform: &azurePlatform,
			PodSelector: map[string]string{
				"app": "azure-file-csi-driver-controller",
			},
		},
		{
			Type:     "Deployment",
			Name:     "azure-file-csi-driver-operator",
			Platform: &azurePlatform,
			PodSelector: map[string]string{
				"name": "azure-file-csi-driver-operator",
			},
		},
	}
}

// EtcdShardWorkloads returns the workloads backing the non-default managed etcd
// shards configured on hostedCluster. Shard names are user-defined
// (spec.etcd.managed.shards[].name), so these workloads cannot be part of the
// static registry above; callers that need to account for every control plane
// pod must append them for the cluster under test. The default shard is omitted
// because the static "etcd" entry already covers it. Returns nil when the
// cluster does not use managed etcd or has no shards configured.
func EtcdShardWorkloads(hostedCluster *hyperv1.HostedCluster) []WorkloadSpec {
	if hostedCluster == nil || hostedCluster.Spec.Etcd.ManagementType != hyperv1.Managed {
		return nil
	}

	var shardWorkloads []WorkloadSpec
	for _, shard := range etcdsupport.EffectiveShards(hostedCluster.Spec.Etcd.Managed) {
		if shard.IsDefault {
			continue
		}
		shardWorkloads = append(shardWorkloads, WorkloadSpec{
			Type: "StatefulSet",
			Name: shard.Name,
			PodSelector: map[string]string{
				"app": shard.Name,
			},
		})
	}
	return shardWorkloads
}

// ShouldSkipWorkloadForPlatform determines whether the workload should be skipped
// based on whether it's platform-specific and doesn't match the hosted cluster platform.
func ShouldSkipWorkloadForPlatform(workload WorkloadSpec, hostedCluster *hyperv1.HostedCluster) bool {
	if hostedCluster == nil {
		return false // Can't determine platform, don't skip
	}
	clusterPlatform := hostedCluster.Spec.Platform.Type
	// Skip if workload is platform-specific and doesn't match cluster platform
	if workload.Platform != nil && *workload.Platform != clusterPlatform {
		return true
	}
	return false
}

// ShouldSkipWorkloadForVersion determines whether the workload should be skipped.
// Returns true if the cluster version is at or above the workload's MaxVersion.
func ShouldSkipWorkloadForVersion(workload WorkloadSpec, hcVersion semver.Version) bool {
	return workload.MaxVersion != nil && hcVersion.GE(*workload.MaxVersion)
}

// validateControlPlaneWorkloadsByType validates control plane workloads of specified types.
// This is a generic function that handles both Deployments and StatefulSets.
func validateControlPlaneWorkloadsByType(testCtx *TestContext, workloadTypes []string, excludeWorkloads []string) error {
	workloads := GetControlPlaneWorkloads()
	hostedCluster, err := testCtx.GetHostedCluster()
	if err != nil {
		return fmt.Errorf("failed to get HostedCluster: %w", err)
	}
	version, err := testCtx.GetHostedClusterVersion()
	if err != nil {
		return fmt.Errorf("failed to get HostedCluster version: %w", err)
	}
	for _, workload := range workloads {
		if ShouldSkipWorkloadForPlatform(workload, hostedCluster) {
			continue
		}
		if ShouldSkipWorkloadForVersion(workload, version) {
			continue
		}
		if !slices.Contains(workloadTypes, workload.Type) {
			continue
		}
		if slices.Contains(excludeWorkloads, workload.Name) {
			continue
		}

		switch workload.Type {
		case "Deployment":
			deployment := &appsv1.Deployment{}
			err := testCtx.MgmtClient.Get(testCtx, types.NamespacedName{
				Namespace: testCtx.ControlPlaneNamespace,
				Name:      workload.Name,
			}, deployment)
			if err != nil {
				return fmt.Errorf("failed to get deployment %s: %w", workload.Name, err)
			}
			if !podspec.IsDeploymentReady(testCtx, deployment) {
				desired := int32(0)
				if deployment.Spec.Replicas != nil {
					desired = *deployment.Spec.Replicas
				}
				return fmt.Errorf("deployment %s is not ready, desired: %d, available: %d, ready: %d",
					workload.Name, desired, deployment.Status.AvailableReplicas, deployment.Status.ReadyReplicas)
			}

		case "StatefulSet":
			statefulSet := &appsv1.StatefulSet{}
			err := testCtx.MgmtClient.Get(testCtx, types.NamespacedName{
				Namespace: testCtx.ControlPlaneNamespace,
				Name:      workload.Name,
			}, statefulSet)
			if err != nil {
				return fmt.Errorf("failed to get statefulset %s: %w", workload.Name, err)
			}
			if !podspec.IsStatefulSetReady(testCtx, statefulSet) {
				desired := int32(0)
				if statefulSet.Spec.Replicas != nil {
					desired = *statefulSet.Spec.Replicas
				}
				return fmt.Errorf("statefulset %s is not ready, desired: %d, available: %d, ready: %d",
					workload.Name, desired, statefulSet.Status.AvailableReplicas, statefulSet.Status.ReadyReplicas)
			}
		}
	}
	return nil
}

// waitForControlPlaneWorkloadsByType waits for control plane workloads of specified types to be ready.
func waitForControlPlaneWorkloadsByType(testCtx *TestContext, timeout time.Duration, workloadTypes []string, excludeWorkloads []string) error {
	var lastErr error
	if err := wait.PollUntilContextTimeout(testCtx.Context, time.Second*10, timeout, true, func(ctx context.Context) (bool, error) {
		lastErr = validateControlPlaneWorkloadsByType(testCtx, workloadTypes, excludeWorkloads)
		if lastErr != nil {
			return false, nil
		}
		return true, nil
	}); err != nil {
		if lastErr != nil {
			return fmt.Errorf("failed to wait for control plane workloads to be ready: %w (last validation error: %v)", err, lastErr)
		}
		return fmt.Errorf("failed to wait for control plane workloads to be ready: %w", err)
	}
	return nil
}

// WaitForControlPlaneDeploymentsReadiness waits for all control plane Deployments to be ready.
func WaitForControlPlaneDeploymentsReadiness(testCtx *TestContext, timeout time.Duration, excludeWorkloads []string) error {
	return waitForControlPlaneWorkloadsByType(testCtx, timeout, []string{"Deployment"}, excludeWorkloads)
}

// WaitForControlPlaneStatefulSetsReadiness waits for all control plane StatefulSets to be ready.
func WaitForControlPlaneStatefulSetsReadiness(testCtx *TestContext, timeout time.Duration, excludeWorkloads []string) error {
	return waitForControlPlaneWorkloadsByType(testCtx, timeout, []string{"StatefulSet"}, excludeWorkloads)
}
