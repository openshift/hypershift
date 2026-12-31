package nodepool

import (
	"fmt"

	npconstants "github.com/openshift/hypershift/pkg/nodepool"
	"github.com/openshift/hypershift/support/manifests"
	"github.com/openshift/hypershift/support/netutil"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	EC2VolumeDefaultSize int64  = 16
	EC2VolumeDefaultType string = "gp3"
)

func TunedConfigMap(namespace, name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      fmt.Sprintf("tuned-%s", name),
		},
	}
}

func PerformanceProfileConfigMap(namespace, name, nodePoolName string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      netutil.ShortenName(name, nodePoolName, npconstants.QualifiedNameMaxLength),
		},
	}
}

// mirroredConfigMapName returns the name of the ConfigMap that mirrors the NodePool config ConfigMap configName
// into the control plane namespace.
func mirroredConfigMapName(configName, nodePoolName string) string {
	return netutil.ShortenName(configName, nodePoolName, validation.LabelValueMaxLength)
}

// TokenSecret delegates to support/manifests for backward compatibility.
// New code should import from support/manifests directly.
func TokenSecret(namespace, name, payloadInputHash string) *corev1.Secret {
	return manifests.TokenSecret(namespace, name, payloadInputHash)
}
