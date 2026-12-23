package ignitionconsumer

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"

	"github.com/openshift/hypershift/support/netutil"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Names of the ConfigMaps the consumer writes into the HCP namespace. Every name is shortened with
// the CR name, so the ConfigMaps of different NodePools sharing one HCP namespace never collide.
//
// Within one CR, each kind of ConfigMap has its own name prefix, and no prefix starts another. User
// ConfigMap names are arbitrary, so this is what keeps a user ConfigMap named, for example,
// "apiserver-haproxy" from overwriting the generated one.
const (
	userConfigCopyPrefix  = "user-"
	ntoCopyPrefix         = "nto-copy-"
	coreConfigMapBase     = "core-machineconfig"
	platformConfigMapBase = "platform-machineconfig"
	haproxyConfigMapBase  = "apiserver-haproxy"
)

// userConfigCopyName is the name of the copy of the user ConfigMap sourceName.
func userConfigCopyName(crName, sourceName string) string {
	return netutil.ShortenName(userConfigCopyPrefix+sourceName, crName, validation.DNS1123SubdomainMaxLength)
}

// coreConfigMapName is the name of the ConfigMap holding the pool's core MachineConfigs.
func coreConfigMapName(crName string) string {
	return netutil.ShortenName(coreConfigMapBase, crName, validation.DNS1123SubdomainMaxLength)
}

// platformConfigMapName is the name of the ConfigMap holding the pool's platform MachineConfigs
// (today only the KubeVirt multus-IPv6 network override).
func platformConfigMapName(crName string) string {
	return netutil.ShortenName(platformConfigMapBase, crName, validation.DNS1123SubdomainMaxLength)
}

// haproxyConfigMapName is the name of the apiserver-HAProxy ConfigMap.
func haproxyConfigMapName(crName string) string {
	return netutil.ShortenName(haproxyConfigMapBase, crName, validation.DNS1123SubdomainMaxLength)
}

// ntoCopyName is the content-addressed name of the copy of an NTO-generated ConfigMap (see
// "Immutable NTO copies" in the package doc).
func ntoCopyName(crName string, source corev1.ConfigMap) string {
	return netutil.ShortenName(ntoCopyPrefix+source.GetName()+"-"+configMapDataDigest(source.Data), crName, validation.DNS1123SubdomainMaxLength)
}

// configMapDataDigest is a short, collision-resistant digest of ConfigMap data, independent of key
// order.
func configMapDataDigest(data map[string]string) string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(data[k]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}
