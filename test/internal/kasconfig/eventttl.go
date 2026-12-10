//go:build e2ev2 || hcpsim

// Package kasconfig reads settings rendered by the control plane operator.
package kasconfig

import (
	"context"
	"encoding/json"
	"fmt"

	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// EventTTL reads the single --event-ttl argument from the rendered KAS ConfigMap.
func EventTTL(ctx context.Context, c client.Reader, namespace string) (string, error) {
	cm := cpomanifests.KubeAPIServerConfigMap(namespace)
	if err := c.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
		return "", fmt.Errorf("failed to get %s ConfigMap: %w", cm.Name, err)
	}
	raw, ok := cm.Data[cpomanifests.KubeAPIServerConfigKey]
	if !ok {
		return "", fmt.Errorf("%s ConfigMap has no %q key", cm.Name, cpomanifests.KubeAPIServerConfigKey)
	}
	var config struct {
		APIServerArguments map[string][]string `json:"apiServerArguments"`
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		return "", fmt.Errorf("failed to unmarshal kube-apiserver config: %w", err)
	}
	values := config.APIServerArguments["event-ttl"]
	if len(values) != 1 {
		return "", fmt.Errorf("expected exactly one event-ttl argument, got %v", values)
	}
	return values[0], nil
}
