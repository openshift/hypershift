//go:build e2ev2

package tests

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
)

const (
	// mgmtIDMSInputEnv is the input of these specs: the mirrors the job
	// configured on the management cluster (through the parent HostedCluster
	// imageContentSources), as "source=mirror" pairs separated by commas, one
	// pair per mirror (the OPENSHIFT_IMG_OVERRIDES format). The specs skip when
	// it is unset or empty.
	mgmtIDMSInputEnv = "E2E_MGMT_IDMS_MIRRORS"

	// mgmtIDMSEnv is the env var where the HyperShift operator writes the
	// management cluster IDMS/ICSP mirrors on the CPO Deployment, and where the
	// CPO writes them on the HCCO and ignition-server Deployments.
	mgmtIDMSEnv = "OPENSHIFT_IMG_OVERRIDES"

	// mgmtIDMSMirroredReleaseLine is logged by the ignition-server when the
	// IDMS/ICSP release decorator served the release lookup from a mirror
	// (ignition-server/controllers/local_ignitionprovider.go).
	mgmtIDMSMirroredReleaseLine = "using mirrored release image"

	mgmtIDMSIgnitionServerName = "ignition-server"

	// mgmtIDMSDeploymentRevisionAnnotation is set by the Deployment controller
	// on a Deployment and on its ReplicaSets to their revision.
	mgmtIDMSDeploymentRevisionAnnotation = "deployment.kubernetes.io/revision"
)

// mgmtIDMSComponents are the control plane Deployments whose primary
// container (named after the Deployment) carries mgmtIDMSEnv.
var mgmtIDMSComponents = []string{"control-plane-operator", "hosted-cluster-config-operator", "ignition-server"}

// mgmtIDMSParsePairs parses a "source=mirror,source=mirror2" value into a set
// of "source=mirror" pairs. "" and "=" mean no pairs, as written by the
// HyperShift operator when there are none. A pair without a source or a
// mirror is an error.
func mgmtIDMSParsePairs(value string) (sets.Set[string], error) {
	pairs := sets.New[string]()
	if value == "" || value == "=" {
		return pairs, nil
	}
	for _, pair := range strings.Split(value, ",") {
		source, mirror, ok := strings.Cut(pair, "=")
		if !ok || source == "" || mirror == "" {
			return nil, fmt.Errorf("invalid mirror pair %q in %q: want source=mirror", pair, value)
		}
		pairs.Insert(source + "=" + mirror)
	}
	return pairs, nil
}

// mgmtIDMSInput parses the value of mgmtIDMSInputEnv. configured is false
// when it is unset or empty, so the caller can skip; a non-empty value that is
// malformed or holds no pair is an error.
func mgmtIDMSInput(value string) (pairs sets.Set[string], configured bool, err error) {
	if value == "" {
		return nil, false, nil
	}
	pairs, err = mgmtIDMSParsePairs(value)
	if err != nil {
		return nil, true, fmt.Errorf("%s: %w", mgmtIDMSInputEnv, err)
	}
	if pairs.Len() == 0 {
		return nil, true, fmt.Errorf("%s=%q holds no mirror pair", mgmtIDMSInputEnv, value)
	}
	return pairs, true, nil
}

// mgmtIDMSPolicyPairs returns the "source=mirror" pairs of the management
// cluster ImageDigestMirrorSets and ImageContentSourcePolicies (the latter as
// unstructured objects, operator.openshift.io/v1alpha1), skipping empty
// sources and mirrors.
func mgmtIDMSPolicyPairs(idms []configv1.ImageDigestMirrorSet, icsp []unstructured.Unstructured) (sets.Set[string], error) {
	pairs := sets.New[string]()
	for _, item := range idms {
		for _, entry := range item.Spec.ImageDigestMirrors {
			if entry.Source == "" {
				continue
			}
			for _, mirror := range entry.Mirrors {
				if mirror != "" {
					pairs.Insert(entry.Source + "=" + string(mirror))
				}
			}
		}
	}
	for _, item := range icsp {
		entries, _, err := unstructured.NestedSlice(item.Object, "spec", "repositoryDigestMirrors")
		if err != nil {
			return nil, fmt.Errorf("ImageContentSourcePolicy %s spec.repositoryDigestMirrors: %w", item.GetName(), err)
		}
		for i, raw := range entries {
			entry, ok := raw.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("ImageContentSourcePolicy %s spec.repositoryDigestMirrors[%d] is not an object", item.GetName(), i)
			}
			source, _, _ := unstructured.NestedString(entry, "source")
			mirrors, _, _ := unstructured.NestedStringSlice(entry, "mirrors")
			if source == "" {
				continue
			}
			for _, mirror := range mirrors {
				if mirror != "" {
					pairs.Insert(source + "=" + mirror)
				}
			}
		}
	}
	return pairs, nil
}

// mgmtIDMSCheckContains reports whether have contains every pair of want.
// what names have in the reason.
func mgmtIDMSCheckContains(what string, have, want sets.Set[string]) (bool, string) {
	if missing := sets.List(want.Difference(have)); len(missing) > 0 {
		return false, fmt.Sprintf("%s lacks %v (has %v)", what, missing, sets.List(have))
	}
	return true, ""
}

// mgmtIDMSPrimaryEnv returns the value of mgmtIDMSEnv on the primary
// container (named after the Deployment). A missing container or variable is
// an error.
func mgmtIDMSPrimaryEnv(deployment *appsv1.Deployment) (string, error) {
	if deployment == nil {
		return "", fmt.Errorf("deployment is nil")
	}
	idx := slices.IndexFunc(deployment.Spec.Template.Spec.Containers, func(c corev1.Container) bool { return c.Name == deployment.Name })
	if idx < 0 {
		return "", fmt.Errorf("deployment %s/%s has no container %s", deployment.Namespace, deployment.Name, deployment.Name)
	}
	container := deployment.Spec.Template.Spec.Containers[idx]
	envIdx := slices.IndexFunc(container.Env, func(e corev1.EnvVar) bool { return e.Name == mgmtIDMSEnv })
	if envIdx < 0 {
		return "", fmt.Errorf("deployment %s/%s container %s has no %s", deployment.Namespace, deployment.Name, container.Name, mgmtIDMSEnv)
	}
	return container.Env[envIdx].Value, nil
}

// mgmtIDMSCheckCreatedAfter reports whether the HostedCluster was created
// after every ImageDigestMirrorSet that carries one of the input pairs, and
// that at least one such ImageDigestMirrorSet exists.
func mgmtIDMSCheckCreatedAfter(hc *hyperv1.HostedCluster, idms []configv1.ImageDigestMirrorSet, input sets.Set[string]) (bool, string) {
	if hc == nil {
		return false, "HostedCluster is nil"
	}
	var carriers []string
	var problems []string
	for i := range idms {
		item := &idms[i]
		single, err := mgmtIDMSPolicyPairs([]configv1.ImageDigestMirrorSet{*item}, nil)
		if err != nil || single.Intersection(input).Len() == 0 {
			continue
		}
		carriers = append(carriers, item.Name)
		if !hc.CreationTimestamp.After(item.CreationTimestamp.Time) {
			problems = append(problems, fmt.Sprintf("HC %s/%s created at %s, not after ImageDigestMirrorSet %s (%s)",
				hc.Namespace, hc.Name, hc.CreationTimestamp.UTC().Format(time.RFC3339), item.Name, item.CreationTimestamp.UTC().Format(time.RFC3339)))
		}
	}
	if len(carriers) == 0 {
		return false, fmt.Sprintf("no ImageDigestMirrorSet carries any of %v", sets.List(input))
	}
	if len(problems) > 0 {
		return false, strings.Join(problems, "; ")
	}
	return true, ""
}

// mgmtIDMSCheckReleaseCovered reports whether every release image is
// contained-matched by an input source, as the IDMS/ICSP release decorator
// matches (strings.Contains), so the release lookup can go to a mirror.
func mgmtIDMSCheckReleaseCovered(images []string, input sets.Set[string]) (bool, string) {
	if len(images) == 0 {
		return false, "no release image to check"
	}
	var problems []string
	for _, image := range images {
		covered := false
		for pair := range input {
			source, _, _ := strings.Cut(pair, "=")
			if strings.Contains(image, source) {
				covered = true
				break
			}
		}
		if !covered {
			problems = append(problems, fmt.Sprintf("release image %q contains no source of %s", image, mgmtIDMSInputEnv))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return false, strings.Join(problems, "; ")
	}
	return true, ""
}

// mgmtIDMSNodePoolReleaseImages returns the sorted, de-duplicated release
// images of the NodePools of the cluster: the releases the ignition-server
// generates payloads for.
func mgmtIDMSNodePoolReleaseImages(nodePools []hyperv1.NodePool, clusterName string) []string {
	images := sets.New[string]()
	for i := range nodePools {
		if nodePools[i].Spec.ClusterName == clusterName && nodePools[i].Spec.Release.Image != "" {
			images.Insert(nodePools[i].Spec.Release.Image)
		}
	}
	return sets.List(images)
}

// mgmtIDMSCheckDeploymentRolledOut reports whether a Deployment has observed
// its latest spec and all replicas are updated and available.
func mgmtIDMSCheckDeploymentRolledOut(deployment *appsv1.Deployment) (bool, string) {
	if deployment == nil {
		return false, "Deployment is nil"
	}
	replicas := int32(1)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}
	status := deployment.Status
	switch {
	case status.ObservedGeneration < deployment.Generation:
		return false, fmt.Sprintf("Deployment %s/%s observed generation %d, want %d", deployment.Namespace, deployment.Name, status.ObservedGeneration, deployment.Generation)
	case status.UpdatedReplicas != replicas || status.Replicas != replicas:
		return false, fmt.Sprintf("Deployment %s/%s has %d updated of %d replicas (%d total)", deployment.Namespace, deployment.Name, status.UpdatedReplicas, replicas, status.Replicas)
	case status.AvailableReplicas != replicas:
		return false, fmt.Sprintf("Deployment %s/%s has %d available of %d replicas", deployment.Namespace, deployment.Name, status.AvailableReplicas, replicas)
	}
	return true, ""
}

// mgmtIDMSCurrentTemplateHash returns the pod-template-hash of the current
// ReplicaSet of the Deployment: the one it owns at its own revision.
func mgmtIDMSCurrentTemplateHash(deployment *appsv1.Deployment, replicaSets []appsv1.ReplicaSet) (string, error) {
	if deployment == nil {
		return "", fmt.Errorf("deployment is nil")
	}
	revision := deployment.Annotations[mgmtIDMSDeploymentRevisionAnnotation]
	if revision == "" {
		return "", fmt.Errorf("deployment %s/%s has no %s annotation", deployment.Namespace, deployment.Name, mgmtIDMSDeploymentRevisionAnnotation)
	}
	for i := range replicaSets {
		rs := &replicaSets[i]
		owned := slices.ContainsFunc(rs.OwnerReferences, func(ref metav1.OwnerReference) bool { return ref.UID == deployment.UID })
		if !owned || rs.Annotations[mgmtIDMSDeploymentRevisionAnnotation] != revision {
			continue
		}
		hash := rs.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
		if hash == "" {
			return "", fmt.Errorf("ReplicaSet %s/%s has no %s label", rs.Namespace, rs.Name, appsv1.DefaultDeploymentUniqueLabelKey)
		}
		return hash, nil
	}
	return "", fmt.Errorf("deployment %s/%s has no ReplicaSet at revision %s", deployment.Namespace, deployment.Name, revision)
}

// mgmtIDMSCurrentPods returns the sorted names of the Ready, non-terminating
// pods labeled with templateHash (pod-template-hash).
func mgmtIDMSCurrentPods(pods []corev1.Pod, templateHash string) ([]string, error) {
	if templateHash == "" {
		return nil, fmt.Errorf("no pod template hash to select the current pods")
	}
	var names []string
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey] != templateHash {
			continue
		}
		if slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		}) {
			names = append(names, pod.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// mgmtIDMSLogHasMirroredRelease reads the log stream r line by line and
// reports whether a line contains mgmtIDMSMirroredReleaseLine and one of the
// input mirrors, so the release was read from a configured mirror. Lines up to
// 1 MiB are supported; a longer line or a read error is returned as an error.
func mgmtIDMSLogHasMirroredRelease(r io.Reader, input sets.Set[string]) (bool, error) {
	var mirrors []string
	for pair := range input {
		_, mirror, _ := strings.Cut(pair, "=")
		mirrors = append(mirrors, mirror)
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, mgmtIDMSMirroredReleaseLine) {
			continue
		}
		if slices.ContainsFunc(mirrors, func(mirror string) bool { return strings.Contains(line, mirror) }) {
			return true, nil
		}
	}
	return false, scanner.Err()
}

// mgmtIDMSCheckAvailable reports whether the HostedCluster has
// Available=True.
func mgmtIDMSCheckAvailable(hc *hyperv1.HostedCluster) (bool, string) {
	if hc == nil {
		return false, "HostedCluster is nil"
	}
	for _, c := range hc.Status.Conditions {
		if c.Type == string(hyperv1.HostedClusterAvailable) {
			if c.Status == metav1.ConditionTrue {
				return true, ""
			}
			return false, fmt.Sprintf("HC %s/%s Available=%s: %s: %s", hc.Namespace, hc.Name, c.Status, c.Reason, c.Message)
		}
	}
	return false, fmt.Sprintf("HC %s/%s has no Available condition", hc.Namespace, hc.Name)
}
