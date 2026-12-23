package ignitionconsumer

import (
	"context"
	"fmt"
	"sort"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// configDataKey is the ConfigMap data key the projected config is written under.
const configDataKey = payloadstore.ConfigDataKey

// configMapProjection is what one write pass declares for a CR: the reference lists for the spec
// and the CR-owned ConfigMaps to write (see "Own inputs" in the package doc).
type configMapProjection struct {
	rolloutRefs []hyperv1.ConfigMapReference
	mgmtRefs    []hyperv1.ConfigMapReference
	// rolloutWrites are the rollout ConfigMaps to write, by name: the user copies and the core
	// MachineConfigs.
	rolloutWrites map[string]map[string]string
	// ntoWrites are the NTO copies to create. A pass that keeps the referenced copies lists none.
	ntoWrites map[string]map[string]string
	// mgmtWrites are the management-only ConfigMaps to write (the HAProxy config).
	mgmtWrites map[string]map[string]string
}

// buildProjection computes the projection deterministically from the inputs, without touching the
// cluster, so the full CR spec can be authored in the same pass that writes the ConfigMaps.
func buildProjection(crName string, userConfigs []corev1.ConfigMap, coreConfig string, platformConfigs []corev1.ConfigMap, nto ntoCopySet, haproxyRaw string) configMapProjection {
	p := configMapProjection{
		rolloutWrites: map[string]map[string]string{},
		ntoWrites:     map[string]map[string]string{},
		mgmtWrites:    map[string]map[string]string{},
	}
	for i := range userConfigs {
		name := userConfigCopyName(crName, userConfigs[i].GetName())
		p.rolloutRefs = append(p.rolloutRefs, hyperv1.ConfigMapReference{Name: name})
		p.rolloutWrites[name] = userConfigs[i].Data
	}
	core := coreConfigMapName(crName)
	p.rolloutRefs = append(p.rolloutRefs, hyperv1.ConfigMapReference{Name: core})
	p.rolloutWrites[core] = map[string]string{configDataKey: coreConfig}
	// The platform configs are rollout inputs like the user configs: the pool's nodes must roll
	// when they change. The legacy generator produces at most one platform ConfigMap today; its
	// single manifest value is carried under the shared config key. Pools without platform config
	// project nothing — the ConfigMap (and the rollout-hash term) appears only when there is one.
	if len(platformConfigs) > 0 {
		platform := platformConfigMapName(crName)
		values := make([]string, 0, len(platformConfigs))
		for i := range platformConfigs {
			values = append(values, platformConfigs[i].Data[configDataKey])
		}
		p.rolloutRefs = append(p.rolloutRefs, hyperv1.ConfigMapReference{Name: platform})
		p.rolloutWrites[platform] = map[string]string{configDataKey: strings.Join(values, "\n---\n")}
	}
	p.rolloutRefs = append(p.rolloutRefs, nto.refs...)
	for name, data := range nto.writes {
		p.ntoWrites[name] = data
	}
	haproxy := haproxyConfigMapName(crName)
	p.mgmtRefs = append(p.mgmtRefs, hyperv1.ConfigMapReference{Name: haproxy})
	p.mgmtWrites[haproxy] = map[string]string{configDataKey: haproxyRaw}

	// Deterministic ordering so the authored spec is stable across reconciles.
	sortRefs(p.rolloutRefs)
	sortRefs(p.mgmtRefs)
	return p
}

func sortRefs(refs []hyperv1.ConfigMapReference) {
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
}

// writeConfigMaps creates or updates every ConfigMap in writes, owned by the CR, in name order.
// With immutable set, they are only ever created, immutable (see "Immutable NTO copies" in the
// package doc).
func writeConfigMaps(ctx context.Context, c client.Client, hcpNamespace string, owner *hyperv1.IgnitionPayload, writes map[string]map[string]string, immutable bool) error {
	names := make([]string, 0, len(writes))
	for name := range writes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := upsertOwnedConfigMap(ctx, c, hcpNamespace, name, owner, writes[name], immutable); err != nil {
			return err
		}
	}
	return nil
}

// configMapComparison is how the ConfigMaps in a set of writes compare with the desired ones.
type configMapComparison struct {
	// contentMatches: every ConfigMap exists and carries exactly the desired data.
	contentMatches bool
	// controlled: every existing ConfigMap is controlled by the owner.
	controlled bool
}

// compareConfigMaps compares every ConfigMap in writes with the desired data and owner. Together
// the two results are the comparison CreateOrUpdate makes, so a pass whose inputs did not change
// writes nothing. They are reported separately because only a content change rolls the pool.
func compareConfigMaps(ctx context.Context, c client.Client, hcpNamespace string, owner *hyperv1.IgnitionPayload, writes map[string]map[string]string) (configMapComparison, error) {
	state := configMapComparison{contentMatches: true, controlled: true}
	for name, data := range writes {
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: hcpNamespace, Name: name}, cm); err != nil {
			if apierrors.IsNotFound(err) {
				state.contentMatches = false
				continue
			}
			return configMapComparison{}, fmt.Errorf("failed to get ConfigMap %s/%s: %w", hcpNamespace, name, err)
		}
		if !equality.Semantic.DeepEqual(cm.Data, data) {
			state.contentMatches = false
		}
		if !metav1.IsControlledBy(cm, owner) {
			state.controlled = false
		}
	}
	return state, nil
}

// upsertOwnedConfigMap creates or updates a ConfigMap with the given data and sets owner as its
// controller reference. An immutable ConfigMap is only ever created.
func upsertOwnedConfigMap(ctx context.Context, c client.Client, hcpNamespace, name string,
	owner *hyperv1.IgnitionPayload, data map[string]string, immutable bool) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: hcpNamespace},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, cm, func() error {
		if err := controllerutil.SetControllerReference(owner, cm, api.Scheme); err != nil {
			return err
		}
		if immutable {
			if cm.CreationTimestamp.IsZero() {
				cm.Data = data
				cm.Immutable = ptr.To(true)
			}
			return nil
		}
		cm.Data = data
		return nil
	}); err != nil {
		return fmt.Errorf("failed to project ConfigMap %s/%s: %w", hcpNamespace, name, err)
	}
	return nil
}
