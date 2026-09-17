package nodepool

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	toolscache "k8s.io/client-go/tools/cache"

	"github.com/go-logr/logr"
)

// nodePoolGVR is the GroupVersionResource used for the unstructured list/watch
// that backs the tolerant NodePool informer.
var nodePoolGVR = schema.GroupVersionResource{
	Group:    hyperv1.GroupVersion.Group,
	Version:  hyperv1.GroupVersion.Version,
	Resource: "nodepools",
}

// durationFieldNames are the NodePool spec fields typed as *metav1.Duration. A
// value these fields cannot parse (e.g. nodeDrainTimeout: "1", missing a unit
// suffix) makes typed deserialization of the whole NodePoolList fail.
var durationFieldNames = []string{"nodeDrainTimeout", "nodeVolumeDetachTimeout"}

// NewTolerantNodePoolInformerFactory returns a cache informer factory that makes
// the cluster-wide NodePool informer resilient to individual NodePools with
// malformed *metav1.Duration fields.
//
// The stock controller-runtime informer lists NodePools with typed,
// all-or-nothing deserialization: a single object with e.g. nodeDrainTimeout:"1"
// fails the entire LIST/WATCH, so the shared cache never syncs and NodePool
// reconciliation stops for every hosted cluster on the management cluster
// (OCPBUGS-94252). This factory replaces the NodePool ListerWatcher with one that
// lists/watches NodePools as unstructured (which never fails to decode) and
// converts each object to typed independently. An object whose duration field
// cannot be parsed has only that optional field dropped before conversion, so the
// NodePool stays visible in the cache for all consumers and keeps reconciling
// (without the unparsable field) instead of taking down the whole informer. The
// companion CEL validation (OCPBUGS-94251) prevents such values from being
// written in the first place; this is defense-in-depth for data that predates it
// or is written by a path that bypasses validation.
//
// All other object types fall through to the stock informer unchanged.
func NewTolerantNodePoolInformerFactory(ctx context.Context, dynClient dynamic.Interface, log logr.Logger) func(toolscache.ListerWatcher, runtime.Object, time.Duration, toolscache.Indexers) toolscache.SharedIndexInformer {
	return func(lw toolscache.ListerWatcher, obj runtime.Object, resync time.Duration, indexers toolscache.Indexers) toolscache.SharedIndexInformer {
		// Only the typed NodePool informer is vulnerable; everything else
		// (including the unstructured NodePool informer, which never fails to
		// decode) uses the stock implementation.
		if _, ok := obj.(*hyperv1.NodePool); !ok {
			return toolscache.NewSharedIndexInformer(lw, obj, resync, indexers)
		}
		tolerant := &tolerantNodePoolListerWatcher{
			ctx:       ctx,
			dynClient: dynClient,
			log:       log.WithName("tolerant-nodepool-informer"),
		}
		return toolscache.NewSharedIndexInformer(tolerant, obj, resync, indexers)
	}
}

// tolerantNodePoolListerWatcher is a cache.ListerWatcher that lists and watches
// NodePools as unstructured objects and converts them to typed NodePools one at a
// time, so a single object with a malformed duration field cannot fail the whole
// LIST/WATCH.
type tolerantNodePoolListerWatcher struct {
	ctx       context.Context
	dynClient dynamic.Interface
	log       logr.Logger
}

var _ toolscache.ListerWatcher = &tolerantNodePoolListerWatcher{}

// List lists NodePools as unstructured and converts them into a typed
// NodePoolList, tolerating individual objects with malformed duration fields.
//
// NOTE: this replaces the stock ListerWatcher entirely, so any label/field
// selector configured on the manager's cache for NodePools (via
// cache.Options.DefaultLabelSelector/DefaultFieldSelector or
// ByObject[*NodePool]) is NOT applied here. The hypershift-operator configures no
// such NodePool selector (the NodePool informer is intentionally cluster-wide); if
// one is ever added, it must also be applied to the opts below.
func (t *tolerantNodePoolListerWatcher) List(opts metav1.ListOptions) (runtime.Object, error) {
	ul, err := t.dynClient.Resource(nodePoolGVR).List(t.ctx, opts)
	if err != nil {
		return nil, err
	}

	npList := &hyperv1.NodePoolList{}
	npList.SetResourceVersion(ul.GetResourceVersion())
	npList.SetContinue(ul.GetContinue())
	npList.SetRemainingItemCount(ul.GetRemainingItemCount())
	npList.Items = make([]hyperv1.NodePool, 0, len(ul.Items))

	for i := range ul.Items {
		np, badFields, err := t.toNodePool(&ul.Items[i])
		if err != nil {
			// Unconvertible for a reason other than a malformed duration field.
			// Skip this single object so one bad NodePool cannot fail the whole
			// LIST and take down the shared cache.
			t.log.Error(err, "Skipping NodePool that cannot be decoded; it will not be reconciled until fixed",
				"nodePool", keyOf(&ul.Items[i]))
			continue
		}
		if len(badFields) > 0 {
			t.logInvalidDurations(&ul.Items[i], badFields)
		}
		npList.Items = append(npList.Items, *np)
	}

	return npList, nil
}

// Watch watches NodePools as unstructured and converts each event object to
// typed, tolerating individual objects with malformed duration fields.
func (t *tolerantNodePoolListerWatcher) Watch(opts metav1.ListOptions) (watch.Interface, error) {
	w, err := t.dynClient.Resource(nodePoolGVR).Watch(t.ctx, opts)
	if err != nil {
		return nil, err
	}
	return newConvertingWatch(w, t.convertEvent), nil
}

// convertingWatch wraps an upstream watch and converts each event through
// convert. It is used instead of watch.Filter because watch.Filter's forwarding
// goroutine does an uncancellable send on its result channel and its Stop() only
// stops the upstream watch: if the reflector stops reading mid-send, that
// goroutine leaks. convertingWatch.Stop() additionally unblocks a pending send and
// closes the result channel, so the goroutine always exits.
type convertingWatch struct {
	source   watch.Interface
	convert  func(watch.Event) (watch.Event, bool)
	result   chan watch.Event
	done     chan struct{}
	stopOnce sync.Once
}

func newConvertingWatch(source watch.Interface, convert func(watch.Event) (watch.Event, bool)) *convertingWatch {
	cw := &convertingWatch{
		source:  source,
		convert: convert,
		result:  make(chan watch.Event),
		done:    make(chan struct{}),
	}
	go cw.run()
	return cw
}

func (cw *convertingWatch) Stop() {
	cw.stopOnce.Do(func() {
		close(cw.done)
		cw.source.Stop()
	})
}

func (cw *convertingWatch) ResultChan() <-chan watch.Event {
	return cw.result
}

func (cw *convertingWatch) run() {
	defer close(cw.result)
	for {
		select {
		case <-cw.done:
			return
		case event, ok := <-cw.source.ResultChan():
			if !ok {
				return
			}
			out, keep := cw.convert(event)
			if !keep {
				continue
			}
			select {
			case cw.result <- out:
			case <-cw.done:
				return
			}
		}
	}
}

// convertEvent converts the unstructured object carried by a watch event into a
// typed NodePool. Non-NodePool payloads (e.g. the metav1.Status of an Error
// event) pass through unchanged. An object that cannot be converted even after
// dropping malformed duration fields is dropped from the stream so it cannot
// break the watch, except for delete events: those forward a metadata-only
// object so the informer can still evict the NodePool from its cache instead of
// leaving a phantom entry until the next operator restart.
func (t *tolerantNodePoolListerWatcher) convertEvent(in watch.Event) (watch.Event, bool) {
	u, ok := in.Object.(*unstructured.Unstructured)
	if !ok {
		return in, true
	}
	np, badFields, err := t.toNodePool(u)
	if err != nil {
		if in.Type == watch.Deleted {
			t.log.Error(err, "NodePool delete event could not be fully decoded; evicting by metadata only",
				"nodePool", keyOf(u))
			in.Object = minimalNodePool(u)
			return in, true
		}
		t.log.Error(err, "Dropping NodePool watch event that cannot be decoded",
			"nodePool", keyOf(u), "eventType", string(in.Type))
		return watch.Event{}, false
	}
	if len(badFields) > 0 {
		t.logInvalidDurations(u, badFields)
	}
	in.Object = np
	return in, true
}

// toNodePool converts an unstructured NodePool to typed. If conversion fails only
// because of a malformed duration field, that optional field is dropped (on a
// copy, leaving the source object untouched) and conversion is retried, returning
// the names of the dropped fields. An error is returned only if the object cannot
// be converted even after dropping the known duration fields.
func (t *tolerantNodePoolListerWatcher) toNodePool(u *unstructured.Unstructured) (*hyperv1.NodePool, []string, error) {
	np := &hyperv1.NodePool{}
	firstErr := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, np)
	if firstErr == nil {
		return np, nil, nil
	}

	badFields := findBadDurationFields(u)
	if len(badFields) == 0 {
		return nil, nil, fmt.Errorf("convert NodePool %s: %w", keyOf(u), firstErr)
	}

	sanitized := u.DeepCopy()
	for _, field := range badFields {
		unstructured.RemoveNestedField(sanitized.Object, "spec", field)
	}

	np = &hyperv1.NodePool{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(sanitized.Object, np); err != nil {
		return nil, nil, fmt.Errorf("convert NodePool %s after dropping duration field(s) %v: %w", keyOf(u), badFields, err)
	}
	return np, badFields, nil
}

// logInvalidDurations logs, without customer data, that a NodePool has duration
// field(s) that could not be parsed and are being ignored.
func (t *tolerantNodePoolListerWatcher) logInvalidDurations(u *unstructured.Unstructured, badFields []string) {
	t.log.Error(
		fmt.Errorf("unparsable duration field(s): %s", strings.Join(badFields, ", ")),
		"NodePool has duration field(s) that cannot be parsed; they are ignored and the NodePool is reconciled without them. Fix the value(s) to restore full configuration",
		"nodePool", keyOf(u),
		"fields", strings.Join(badFields, ","),
	)
}

// findBadDurationFields returns the sorted names of NodePool spec fields that are
// typed as *metav1.Duration but hold a string value that time.ParseDuration
// rejects. Such a value is exactly what makes typed deserialization of the object
// fail (metav1.Duration.UnmarshalJSON calls time.ParseDuration).
func findBadDurationFields(u *unstructured.Unstructured) []string {
	var bad []string
	for _, field := range durationFieldNames {
		val, found, err := unstructured.NestedFieldNoCopy(u.Object, "spec", field)
		if err != nil || !found || val == nil {
			// err: the parent "spec" is not a map (the whole object will fail to
			// convert and be skipped). not found/nil: nothing to check.
			continue
		}
		s, ok := val.(string)
		if !ok {
			// metav1.Duration only decodes from a string, so any non-string value
			// fails typed conversion. Drop it so the object stays convertible.
			bad = append(bad, field)
			continue
		}
		if _, err := time.ParseDuration(s); err != nil {
			bad = append(bad, field)
		}
	}
	sort.Strings(bad)
	return bad
}

// keyOf returns the "namespace/name" key for an object, used only for logging.
func keyOf(u *unstructured.Unstructured) string {
	return fmt.Sprintf("%s/%s", u.GetNamespace(), u.GetName())
}

// minimalNodePool returns a typed NodePool carrying only identifying metadata. It
// is used for delete events whose object cannot be fully decoded, so the informer
// can still evict the entry from its cache by namespace/name.
func minimalNodePool(u *unstructured.Unstructured) *hyperv1.NodePool {
	np := &hyperv1.NodePool{}
	np.SetNamespace(u.GetNamespace())
	np.SetName(u.GetName())
	np.SetUID(u.GetUID())
	np.SetResourceVersion(u.GetResourceVersion())
	return np
}
