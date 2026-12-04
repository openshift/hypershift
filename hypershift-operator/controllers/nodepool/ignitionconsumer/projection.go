package ignitionconsumer

import (
	"context"
	"fmt"
	"sort"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/netutil"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// configDataKey is the ConfigMap data key holding an ignition config payload. It matches the
// NodePool controller's TokenSecretConfigKey and the generator's configDataKey.
const configDataKey = "config"

// userConfigCopyName is the deterministic, per-CR name of a copied user ConfigMap
// in the HCP namespace. It is namespaced by the CR name so copies for different
// NodePools sharing one HCP namespace never collide, mirroring the NTO mirror
// naming convention. User ConfigMap names are arbitrary, so copies carry the
// userConfigCopyPrefix, which no generated (core, NTO copy, HAProxy) ConfigMap
// name starts with: a user ConfigMap named, e.g., "apiserver-haproxy" can never
// share a name with a generated one.
func userConfigCopyName(crName, sourceName string) string {
	return netutil.ShortenName(userConfigCopyPrefix+sourceName, crName, validation.DNS1123SubdomainMaxLength)
}

// userConfigCopyPrefix reserves the copied-user-ConfigMap naming domain in the HCP namespace.
const userConfigCopyPrefix = "user-"

// haproxyConfigMapName is the per-CR name of the materialized apiserver-HAProxy
// ConfigMap in the HCP namespace.
func haproxyConfigMapName(crName string) string {
	return netutil.ShortenName("apiserver-haproxy", crName, validation.DNS1123SubdomainMaxLength)
}

// projection is everything one consumer pass declares for a CR: the reference lists for the spec and
// the CR-owned ConfigMaps to write. Every rollout input lives in a CR-owned ConfigMap the consumer
// writes (user copies, the rendered core MachineConfigs, NTO copies), so only the consumer's own
// writes change the rollout hash. The consumer never parses a ConfigMap's contents.
type projection struct {
	rolloutRefs []hyperv1.ConfigMapReference
	mgmtRefs    []hyperv1.ConfigMapReference
	// rolloutWrites are the rollout ConfigMaps to write, by name: the user copies and the core
	// MachineConfigs.
	rolloutWrites map[string]map[string]string
	// ntoWrites are the NTO copies to create. Copies are content-addressed and immutable, so they are
	// only ever created; a pass that keeps the referenced copies lists none.
	ntoWrites map[string]map[string]string
	// mgmtWrites are the management-only ConfigMaps to write (the HAProxy config). A change to them
	// only refreshes the current payload, so they are written without the rollout gate or a pause.
	mgmtWrites map[string]map[string]string
}

// buildProjection computes the projection deterministically from the inputs, without touching the
// cluster, so the full CR spec can be authored in the same pass that writes the ConfigMaps.
func buildProjection(crName string, userConfigs []corev1.ConfigMap, coreConfig string, nto ntoCopySet, haproxyRaw string) projection {
	p := projection{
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

// writeConfigMaps creates or updates every ConfigMap in writes, owned by the CR, in name order. With
// immutable set, the ConfigMaps are created immutable (content-addressed copies are never updated).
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

// configMapState is how the ConfigMaps in a set of writes compare with the desired ones.
type configMapState struct {
	// contentMatches: every ConfigMap exists and carries exactly the desired data.
	contentMatches bool
	// controlled: every existing ConfigMap is controlled by the owner.
	controlled bool
}

// configMapsState compares every ConfigMap in writes with the desired data and owner. Together the
// two results are the comparison CreateOrUpdate makes, so a pass whose inputs did not change performs
// no writes; they are reported separately because only a content change rolls the pool.
func configMapsState(ctx context.Context, c client.Client, hcpNamespace string, owner *hyperv1.IgnitionPayload, writes map[string]map[string]string) (configMapState, error) {
	state := configMapState{contentMatches: true, controlled: true}
	for name, data := range writes {
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: hcpNamespace, Name: name}, cm); err != nil {
			if apierrors.IsNotFound(err) {
				state.contentMatches = false
				continue
			}
			return configMapState{}, fmt.Errorf("failed to get ConfigMap %s/%s: %w", hcpNamespace, name, err)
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

// upsertOwnedConfigMap creates or updates a ConfigMap in hcpNamespace with the given data and sets
// owner as its controller reference. An immutable ConfigMap is only ever created: its name identifies
// its content, so an existing one already holds data.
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
