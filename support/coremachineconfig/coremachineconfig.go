// Package coremachineconfig renders the core worker MachineConfig manifests every NodePool needs:
// FIPS, the worker SSH key, and the image digest mirrors. IgnitionPayload consumers (the NodePool
// controller, later Karpenter) render them per pool, so that only a change the consumer makes, never a
// control-plane upgrade, changes a pool's rollout inputs. The output matches what the control-plane
// operator writes into its per-HostedControlPlane core ConfigMaps for the legacy ignition system.
package coremachineconfig

import (
	"bytes"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/globalconfig"

	configv1 "github.com/openshift/api/config/v1"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	operatorv1alpha1 "github.com/openshift/api/operator/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	jsonserializer "k8s.io/apimachinery/pkg/runtime/serializer/json"

	"github.com/clarketm/json"
	igntypes "github.com/coreos/ignition/v2/config/v3_2/types"
)

const (
	ignitionVersion = "3.2.0"

	// FIPSMachineConfigName and WorkerSSHMachineConfigName are the names of the rendered core
	// MachineConfigs.
	FIPSMachineConfigName      = "30-fips"
	WorkerSSHMachineConfigName = "99-worker-ssh"
)

// workerRoleLabels are the labels every core MachineConfig carries so the MCO applies it to workers.
var workerRoleLabels = map[string]string{
	"machineconfiguration.openshift.io/role": "worker",
}

// Inputs are the HostedCluster (or HostedControlPlane) fields the core MachineConfigs are rendered
// from.
type Inputs struct {
	FIPS                bool
	SSHKey              string
	ImageContentSources []hyperv1.ImageContentSource
}

// Render returns every core manifest for in as one multi-document YAML string, in a fixed order (FIPS,
// worker SSH, then image digest mirrors when any are configured), so the output is deterministic.
func Render(in Inputs) (string, error) {
	fips, err := FIPS(in.FIPS)
	if err != nil {
		return "", err
	}
	ssh, err := WorkerSSH(in.SSHKey)
	if err != nil {
		return "", err
	}
	docs := []string{fips, ssh}
	if len(in.ImageContentSources) > 0 {
		idms, err := ImageDigestMirrorSet(in.ImageContentSources)
		if err != nil {
			return "", err
		}
		docs = append(docs, idms)
	}
	for i := range docs {
		docs[i] = strings.TrimSuffix(docs[i], "\n")
	}
	return strings.Join(docs, "\n---\n") + "\n", nil
}

// FIPS renders the worker MachineConfig that enables or disables FIPS mode.
func FIPS(enabled bool) (string, error) {
	mc := &mcfgv1.MachineConfig{ObjectMeta: metav1.ObjectMeta{Name: FIPSMachineConfigName}}
	setWorkerRoleLabels(mc)
	mc.Spec.FIPS = enabled
	return encodeMachineConfig(mc)
}

// WorkerSSH renders the worker MachineConfig that authorizes sshKey for the core user. An empty key
// still renders the core user, with no authorized keys.
func WorkerSSH(sshKey string) (string, error) {
	mc := &mcfgv1.MachineConfig{ObjectMeta: metav1.ObjectMeta{Name: WorkerSSHMachineConfigName}}
	setWorkerRoleLabels(mc)
	raw, err := workerSSHConfig(sshKey)
	if err != nil {
		return "", fmt.Errorf("failed to serialize ignition config: %w", err)
	}
	mc.Spec.Config.Raw = raw
	return encodeMachineConfig(mc)
}

// ImageDigestMirrorSet renders the cluster ImageDigestMirrorSet for sources.
func ImageDigestMirrorSet(sources []hyperv1.ImageContentSource) (string, error) {
	idms := globalconfig.ImageDigestMirrorSet()
	if err := globalconfig.ReconcileImageDigestMirrors(idms, &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{ImageContentSources: sources}}); err != nil {
		return "", fmt.Errorf("failed to reconcile image digest mirrors: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := operatorv1alpha1.Install(scheme); err != nil {
		return "", err
	}
	if err := configv1.Install(scheme); err != nil {
		return "", err
	}
	serializer := jsonserializer.NewSerializerWithOptions(
		jsonserializer.DefaultMetaFactory, scheme, scheme,
		jsonserializer.SerializerOptions{Yaml: true, Pretty: true, Strict: true})
	buf := &bytes.Buffer{}
	if err := serializer.Encode(idms, buf); err != nil {
		return "", fmt.Errorf("failed to serialize image content type policy: %w", err)
	}
	return buf.String(), nil
}

// setWorkerRoleLabels adds the worker role label to mc.
func setWorkerRoleLabels(mc *mcfgv1.MachineConfig) {
	if mc.Labels == nil {
		mc.Labels = map[string]string{}
	}
	for k, v := range workerRoleLabels {
		mc.Labels[k] = v
	}
}

func encodeMachineConfig(mc *mcfgv1.MachineConfig) (string, error) {
	buf := &bytes.Buffer{}
	mc.APIVersion = mcfgv1.SchemeGroupVersion.String()
	mc.Kind = "MachineConfig"
	if err := api.YamlSerializer.Encode(mc, buf); err != nil {
		return "", fmt.Errorf("failed to serialize machine config %s: %w", mc.Name, err)
	}
	return buf.String(), nil
}

func workerSSHConfig(sshKey string) ([]byte, error) {
	config := &igntypes.Config{}
	config.Ignition.Version = ignitionVersion
	config.Passwd = igntypes.Passwd{
		Users: []igntypes.PasswdUser{
			{
				Name: "core",
			},
		},
	}
	if len(sshKey) > 0 {
		config.Passwd.Users[0].SSHAuthorizedKeys = []igntypes.SSHAuthorizedKey{
			igntypes.SSHAuthorizedKey(sshKey),
		}
	}
	jsonBytes, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("error marshaling ignition config: %w", err)
	}
	return jsonBytes, nil
}
