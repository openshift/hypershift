//go:build e2ev2

/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	pkgmanifests "github.com/openshift/hypershift/pkg/manifests"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// slowInstanceCreationThreshold triggers best-effort CAPI provider log retention
	// on passing runs whenever an initial worker waits at least this long between
	// Machine creation and cloud instance creation.
	slowInstanceCreationThreshold = 60 * time.Second

	// maxProviderLogBytes caps saved capi-provider logs per cluster.
	maxProviderLogBytes int64 = 2 * 1024 * 1024

	// timingCollectTimeout bounds best-effort guest API / log queries so timing
	// collection never blocks rollout completion or day-2 hooks.
	timingCollectTimeout = 20 * time.Second

	// maxVersionProgressEntries caps recorded HostedCluster version-progress
	// condition transitions per cluster to keep timing JSON compact.
	maxVersionProgressEntries = 64
)

// InstallTimingRecord is written to ARTIFACT_DIR/install-timing-<cluster>.json
// immediately when initial version rollout completes, before day-2 hooks mutate
// guest or NodePool state.
type InstallTimingRecord struct {
	Cluster                     string                     `json:"cluster"`
	Variant                     string                     `json:"variant"`
	Platform                    hyperv1.PlatformType       `json:"platform"`
	Version                     string                     `json:"version"`
	CreatedAt                   metav1.Time                `json:"createdAt"`
	AvailableAt                 *metav1.Time               `json:"availableAt,omitempty"`
	IgnitionEndpointAvailableAt *metav1.Time               `json:"ignitionEndpointAvailableAt,omitempty"`
	ClusterVersionAvailableAt   *metav1.Time               `json:"clusterVersionAvailableAt,omitempty"`
	CompletedAt                 *metav1.Time               `json:"completedAt,omitempty"`
	DurationSeconds             float64                    `json:"durationSeconds"`
	TimedOut                    bool                       `json:"timedOut,omitempty"`
	NodePools                   []NodePoolTiming           `json:"nodePools,omitempty"`
	AWSEndpointServices         []AWSEndpointServiceTiming `json:"awsEndpointServices,omitempty"`
	IgnitionDelivery            *IgnitionTiming            `json:"ignitionDelivery,omitempty"`
	Machines                    []MachineTiming            `json:"machines,omitempty"`
	SlowestInitialWorker        *MachineTiming             `json:"slowestInitialWorker,omitempty"`
	InfraMachineEvents          []SanitizedInfraEvent      `json:"infraMachineEvents,omitempty"`
	VersionProgress             []VersionProgressEntry     `json:"versionProgress,omitempty"`
	ClusterOperators            []ClusterOperatorTiming    `json:"clusterOperators,omitempty"`
	UnreadyClusterOperators     []ClusterOperatorTiming    `json:"unreadyClusterOperators,omitempty"`
}

// NodePoolTiming captures key initial-provisioning condition transitions for a NodePool.
type NodePoolTiming struct {
	Name                      string       `json:"name"`
	Replicas                  *int32       `json:"replicas,omitempty"`
	ReachedIgnitionEndpointAt *metav1.Time `json:"reachedIgnitionEndpointAt,omitempty"`
	AllNodesHealthyAt         *metav1.Time `json:"allNodesHealthyAt,omitempty"`
	ReadyAt                   *metav1.Time `json:"readyAt,omitempty"`
}

// AWSEndpointServiceTiming captures PrivateLink endpoint service readiness milestones
// in the hosted control plane namespace.
type AWSEndpointServiceTiming struct {
	Name                              string       `json:"name"`
	CreatedAt                         *metav1.Time `json:"createdAt,omitempty"`
	ServiceAvailableAt                *metav1.Time `json:"serviceAvailableAt,omitempty"`
	EndpointAvailableAt               *metav1.Time `json:"endpointAvailableAt,omitempty"`
	CreatedToEndpointAvailableSeconds *float64     `json:"createdToEndpointAvailableSeconds,omitempty"`
}

// IgnitionTiming records pool-level Ignition payload delivery signals from
// ignition-server events without recording secret names, tokens, or payloads.
type IgnitionTiming struct {
	FirstPayloadAt   *metav1.Time `json:"firstPayloadAt,omitempty"`
	LastPayloadAt    *metav1.Time `json:"lastPayloadAt,omitempty"`
	PayloadCount     int32        `json:"payloadCount,omitempty"`
	FailedCount      int32        `json:"failedCount,omitempty"`
	LastFailedReason string       `json:"lastFailedReason,omitempty"`
}

// MachineTiming captures per-worker CAPI and guest Node join milestones.
type MachineTiming struct {
	Name                         string       `json:"name"`
	UID                          types.UID    `json:"uid"`
	InfraKind                    string       `json:"infraKind,omitempty"`
	InfraName                    string       `json:"infraName,omitempty"`
	NodeName                     string       `json:"nodeName,omitempty"`
	MachineCreatedAt             *metav1.Time `json:"machineCreatedAt,omitempty"`
	InstanceCreatedAt            *metav1.Time `json:"instanceCreatedAt,omitempty"`
	InfrastructureReadyAt        *metav1.Time `json:"infrastructureReadyAt,omitempty"`
	GuestNodeCreatedAt           *metav1.Time `json:"guestNodeCreatedAt,omitempty"`
	NodeRefSetAt                 *metav1.Time `json:"nodeRefSetAt,omitempty"`
	GuestNodeReadyAt             *metav1.Time `json:"guestNodeReadyAt,omitempty"`
	NodeReadyAt                  *metav1.Time `json:"nodeReadyAt,omitempty"`
	NodeHealthyAt                *metav1.Time `json:"nodeHealthyAt,omitempty"`
	MachineToInstanceSeconds     *float64     `json:"machineToInstanceSeconds,omitempty"`
	InfraReadyToGuestNodeSeconds *float64     `json:"infraReadyToGuestNodeSeconds,omitempty"`
	GuestNodeToNodeRefSeconds    *float64     `json:"guestNodeToNodeRefSeconds,omitempty"`
	InfraReadyToNodeRefSeconds   *float64     `json:"infraReadyToNodeRefSeconds,omitempty"`
	NodeRefToNodeReadySeconds    *float64     `json:"nodeRefToNodeReadySeconds,omitempty"`
	InfraReadyToHealthySeconds   *float64     `json:"infraReadyToHealthySeconds,omitempty"`
}

// SanitizedInfraEvent stores non-sensitive cloud InfraMachine events observed during install.
type SanitizedInfraEvent struct {
	Kind           string       `json:"kind"`
	Name           string       `json:"name"`
	Type           string       `json:"type"`
	Reason         string       `json:"reason"`
	Message        string       `json:"message,omitempty"`
	FirstTimestamp *metav1.Time `json:"firstTimestamp,omitempty"`
	LastTimestamp  *metav1.Time `json:"lastTimestamp,omitempty"`
	Count          int32        `json:"count,omitempty"`
}

// VersionProgressEntry records a HostedCluster ClusterVersion* condition transition
// observed during initial rollout so slow passes retain which operators CVO waited on.
type VersionProgressEntry struct {
	ObservedAt         metav1.Time  `json:"observedAt"`
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
	Type               string       `json:"type"`
	Status             string       `json:"status"`
	Reason             string       `json:"reason,omitempty"`
	Message            string       `json:"message,omitempty"`
}

// ClusterOperatorTiming captures a hosted cluster ClusterOperator's readiness timestamps
// at initial rollout completion.
type ClusterOperatorTiming struct {
	Name          string       `json:"name"`
	Available     string       `json:"available,omitempty"`
	Progressing   string       `json:"progressing,omitempty"`
	Degraded      string       `json:"degraded,omitempty"`
	AvailableAt   *metav1.Time `json:"availableAt,omitempty"`
	ProgressingAt *metav1.Time `json:"progressingAt,omitempty"`
	DegradedAt    *metav1.Time `json:"degradedAt,omitempty"`
	Message       string       `json:"message,omitempty"`
}

// RecordedEvent holds sanitized Event metadata captured during cluster creation.
// Secret events never retain object names, UIDs, or messages so tokens and
// secret identifiers are never logged or persisted.
type RecordedEvent struct {
	UID            types.UID
	Kind           string
	Name           string
	ObjectUID      types.UID
	Type           string
	Reason         string
	Message        string
	FirstTimestamp metav1.Time
	LastTimestamp  metav1.Time
	Count          int32
}

// GuestClientFunc constructs a controller-runtime client targeting a guest HostedCluster.
type GuestClientFunc func(ctx context.Context, cl crclient.Client, hc *hyperv1.HostedCluster) (crclient.Client, error)

// ProviderLogFunc persists capi-provider logs from a control-plane namespace to destPath.
type ProviderLogFunc func(ctx context.Context, cpNamespace, destPath string) error

// VersionProgressTracker deduplicates and retains HostedCluster ClusterVersion*
// condition transitions observed during a rollout watch.
type VersionProgressTracker struct {
	mu      sync.Mutex
	lastKey map[string]string
	entries []VersionProgressEntry
}

// NewVersionProgressTracker returns an empty VersionProgressTracker.
func NewVersionProgressTracker() *VersionProgressTracker {
	return &VersionProgressTracker{
		lastKey: make(map[string]string),
	}
}

var trackedVersionConditions = []string{
	string(hyperv1.ClusterVersionProgressing),
	string(hyperv1.ClusterVersionAvailable),
	string(hyperv1.ClusterVersionSucceeding),
}

// Record inspects the HostedCluster's ClusterVersion* conditions and appends any
// newly observed (Status, Reason, Message) state transitions.
func (t *VersionProgressTracker) Record(hc *hyperv1.HostedCluster, observedAt time.Time) {
	if t == nil || hc == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.entries) >= maxVersionProgressEntries {
		return
	}

	condByType := make(map[string]metav1.Condition, len(hc.Status.Conditions))
	for _, c := range hc.Status.Conditions {
		condByType[c.Type] = c
	}

	for _, condType := range trackedVersionConditions {
		c, ok := condByType[condType]
		if !ok {
			continue
		}
		key := fmt.Sprintf("%s|%s|%s", c.Status, c.Reason, c.Message)
		if t.lastKey[condType] == key {
			continue
		}
		t.lastKey[condType] = key
		entry := VersionProgressEntry{
			ObservedAt: metav1.NewTime(observedAt.UTC()),
			Type:       condType,
			Status:     string(c.Status),
			Reason:     c.Reason,
			Message:    c.Message,
		}
		if !c.LastTransitionTime.IsZero() {
			lt := c.LastTransitionTime
			entry.LastTransitionTime = &lt
		}
		t.entries = append(t.entries, entry)
		if len(t.entries) >= maxVersionProgressEntries {
			return
		}
	}
}

// Snapshot returns a copy of all recorded VersionProgressEntry records.
func (t *VersionProgressTracker) Snapshot() []VersionProgressEntry {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) == 0 {
		return nil
	}
	out := make([]VersionProgressEntry, len(t.entries))
	copy(out, t.entries)
	return out
}

// ClusterEventCollector watches control-plane namespace Events for each
// HostedCluster from creation until rollout completion so short-lived or
// coalesced CAPI/Ignition events are retained even on long-running installs.
type ClusterEventCollector struct {
	cl crclient.WithWatch

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	events  map[string]map[types.UID]RecordedEvent
	wg      sync.WaitGroup
}

// NewClusterEventCollector creates an idle ClusterEventCollector.
func NewClusterEventCollector(cl crclient.WithWatch) *ClusterEventCollector {
	return &ClusterEventCollector{
		cl:      cl,
		cancels: make(map[string]context.CancelFunc),
		events:  make(map[string]map[types.UID]RecordedEvent),
	}
}

// Start begins watching control-plane namespace Events for the given HostedCluster.
func (c *ClusterEventCollector) Start(parent context.Context, hcNamespace, hcName string) {
	if c == nil || c.cl == nil {
		return
	}
	cpNamespace := pkgmanifests.HostedControlPlaneNamespace(hcNamespace, hcName)
	watchCtx, cancel := context.WithCancel(parent)

	c.mu.Lock()
	if prev, ok := c.cancels[hcName]; ok {
		prev()
	}
	c.cancels[hcName] = cancel
	if _, ok := c.events[hcName]; !ok {
		c.events[hcName] = make(map[types.UID]RecordedEvent)
	}
	c.mu.Unlock()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.runLoop(watchCtx, hcName, cpNamespace)
	}()
}

// Stop stops watching events for a single HostedCluster.
func (c *ClusterEventCollector) Stop(hcName string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	cancel, ok := c.cancels[hcName]
	delete(c.cancels, hcName)
	c.mu.Unlock()
	if ok {
		cancel()
	}
}

// StopAll stops all active event watches and waits for their goroutines to exit.
func (c *ClusterEventCollector) StopAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	for name, cancel := range c.cancels {
		cancel()
		delete(c.cancels, name)
	}
	c.mu.Unlock()
	c.wg.Wait()
}

// Snapshot returns all sanitized events recorded so far for hcName.
func (c *ClusterEventCollector) Snapshot(hcName string) []RecordedEvent {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	src := c.events[hcName]
	out := make([]RecordedEvent, 0, len(src))
	for _, ev := range src {
		out = append(out, ev)
	}
	return out
}

func (c *ClusterEventCollector) record(hcName string, ev *corev1.Event) {
	rec, keep := sanitizeEvent(ev)
	if !keep {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.events[hcName]
	if m == nil {
		m = make(map[types.UID]RecordedEvent)
		c.events[hcName] = m
	}
	mergeRecordedEvent(m, rec)
}

func (c *ClusterEventCollector) runLoop(ctx context.Context, hcName, cpNamespace string) {
	const retryInterval = 5 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		var list corev1.EventList
		if err := c.cl.List(ctx, &list, crclient.InNamespace(cpNamespace)); err == nil {
			for i := range list.Items {
				c.record(hcName, &list.Items[i])
			}
			w, err := c.cl.Watch(ctx, &corev1.EventList{}, crclient.InNamespace(cpNamespace), &crclient.ListOptions{
				Raw: &metav1.ListOptions{ResourceVersion: list.ResourceVersion},
			})
			if err == nil {
				func() {
					defer w.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case evt, ok := <-w.ResultChan():
							if !ok {
								return
							}
							if e, ok := evt.Object.(*corev1.Event); ok {
								c.record(hcName, e)
							}
						}
					}
				}()
			}
		}

		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func sanitizeEvent(ev *corev1.Event) (RecordedEvent, bool) {
	if ev == nil {
		return RecordedEvent{}, false
	}
	kind := ev.InvolvedObject.Kind
	first := eventFirstTime(ev)
	last := eventLastTime(ev, first)
	count := ev.Count
	if count == 0 && ev.Series != nil {
		count = ev.Series.Count
	}
	if count == 0 {
		count = 1
	}

	switch {
	case kind == "Secret":
		if ev.Reason != "GetPayload" && ev.Reason != "GetPayloadFailed" {
			return RecordedEvent{}, false
		}
		// Never retain secret names, UIDs, or messages.
		return RecordedEvent{
			UID:            ev.UID,
			Kind:           "Secret",
			Type:           ev.Type,
			Reason:         ev.Reason,
			FirstTimestamp: first,
			LastTimestamp:  last,
			Count:          count,
		}, true
	case kind == "Machine" || strings.HasSuffix(kind, "Machine"):
		return RecordedEvent{
			UID:            ev.UID,
			Kind:           kind,
			Name:           ev.InvolvedObject.Name,
			ObjectUID:      ev.InvolvedObject.UID,
			Type:           ev.Type,
			Reason:         ev.Reason,
			Message:        ev.Message,
			FirstTimestamp: first,
			LastTimestamp:  last,
			Count:          count,
		}, true
	default:
		return RecordedEvent{}, false
	}
}

func eventKey(ev RecordedEvent) types.UID {
	if ev.UID != "" {
		return ev.UID
	}
	return types.UID(fmt.Sprintf("%s/%s/%s/%s/%d", ev.Kind, ev.Name, ev.ObjectUID, ev.Reason, ev.FirstTimestamp.UnixNano()))
}

func mergeRecordedEvent(dst map[types.UID]RecordedEvent, ev RecordedEvent) {
	key := eventKey(ev)
	existing, ok := dst[key]
	if !ok {
		dst[key] = ev
		return
	}
	if existing.FirstTimestamp.IsZero() || (!ev.FirstTimestamp.IsZero() && ev.FirstTimestamp.Before(&existing.FirstTimestamp)) {
		existing.FirstTimestamp = ev.FirstTimestamp
	}
	if existing.LastTimestamp.IsZero() || (!ev.LastTimestamp.IsZero() && existing.LastTimestamp.Before(&ev.LastTimestamp)) {
		existing.LastTimestamp = ev.LastTimestamp
	}
	if ev.Count > existing.Count {
		existing.Count = ev.Count
	}
	if existing.Message == "" && ev.Message != "" {
		existing.Message = ev.Message
	}
	dst[key] = existing
}

func eventFirstTime(ev *corev1.Event) metav1.Time {
	if !ev.FirstTimestamp.IsZero() {
		return ev.FirstTimestamp
	}
	if !ev.EventTime.IsZero() {
		return metav1.NewTime(ev.EventTime.Time)
	}
	return ev.CreationTimestamp
}

func eventLastTime(ev *corev1.Event, fallback metav1.Time) metav1.Time {
	if !ev.LastTimestamp.IsZero() {
		return ev.LastTimestamp
	}
	if ev.Series != nil && !ev.Series.LastObservedTime.IsZero() {
		return metav1.NewTime(ev.Series.LastObservedTime.Time)
	}
	return fallback
}

// WriteInstallTiming writes the core install timing artifact from HostedCluster status.
func WriteInstallTiming(dir, variant string, hc *hyperv1.HostedCluster) error {
	record, err := buildBaseInstallTiming(variant, hc)
	if err != nil {
		return err
	}
	return writeInstallTimingRecord(dir, record)
}

func buildBaseInstallTiming(variant string, hc *hyperv1.HostedCluster) (*InstallTimingRecord, error) {
	if hc.Status.Version == nil || len(hc.Status.Version.History) == 0 {
		return nil, fmt.Errorf("missing version history")
	}
	// create-guests provisions fresh clusters. History is newest first.
	history := hc.Status.Version.History
	initial := history[len(history)-1]
	if initial.State != configv1.CompletedUpdate || initial.CompletionTime.IsZero() {
		return nil, fmt.Errorf("missing initial rollout completion")
	}
	if hc.CreationTimestamp.IsZero() || initial.CompletionTime.Before(&hc.CreationTimestamp) {
		return nil, fmt.Errorf("invalid install timestamps")
	}
	return &InstallTimingRecord{
		Cluster:                     hc.Name,
		Variant:                     variant,
		Platform:                    hc.Spec.Platform.Type,
		Version:                     initial.Version,
		CreatedAt:                   hc.CreationTimestamp,
		AvailableAt:                 findMetaConditionTrueTime(hc.Status.Conditions, string(hyperv1.HostedClusterAvailable)),
		IgnitionEndpointAvailableAt: findMetaConditionTrueTime(hc.Status.Conditions, string(hyperv1.IgnitionEndpointAvailable)),
		ClusterVersionAvailableAt:   findMetaConditionTrueTime(hc.Status.Conditions, string(hyperv1.ClusterVersionAvailable)),
		CompletedAt:                 initial.CompletionTime,
		DurationSeconds:             initial.CompletionTime.Sub(hc.CreationTimestamp.Time).Seconds(),
	}, nil
}

func buildTimeoutInstallTiming(variant string, hc *hyperv1.HostedCluster) (*InstallTimingRecord, error) {
	if hc == nil || hc.Name == "" {
		return nil, fmt.Errorf("missing hosted cluster")
	}
	version := ""
	if hc.Status.Version != nil && len(hc.Status.Version.History) > 0 {
		version = hc.Status.Version.History[len(hc.Status.Version.History)-1].Version
	}
	duration := 0.0
	if !hc.CreationTimestamp.IsZero() {
		if d := time.Since(hc.CreationTimestamp.Time).Seconds(); d > 0 {
			duration = d
		}
	}
	return &InstallTimingRecord{
		Cluster:                     hc.Name,
		Variant:                     variant,
		Platform:                    hc.Spec.Platform.Type,
		Version:                     version,
		CreatedAt:                   hc.CreationTimestamp,
		AvailableAt:                 findMetaConditionTrueTime(hc.Status.Conditions, string(hyperv1.HostedClusterAvailable)),
		IgnitionEndpointAvailableAt: findMetaConditionTrueTime(hc.Status.Conditions, string(hyperv1.IgnitionEndpointAvailable)),
		ClusterVersionAvailableAt:   findMetaConditionTrueTime(hc.Status.Conditions, string(hyperv1.ClusterVersionAvailable)),
		DurationSeconds:             duration,
		TimedOut:                    true,
	}, nil
}

func writeInstallTimingRecord(dir string, record *InstallTimingRecord) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "install-timing-"+record.Cluster+".json"), data, 0600)
}

// CollectAndWriteInstallTiming records initial rollout timing together with
// HostedCluster milestones, AWSEndpointService readiness, NodePool, Machine,
// Ignition, VersionProgress, hosted cluster Node, and ClusterOperator milestones
// before day-2 hooks run. Enrichment queries are best-effort so a transient API
// error never prevents writing the core install-timing artifact.
func CollectAndWriteInstallTiming(
	ctx context.Context,
	cl crclient.Client,
	guestClientFn GuestClientFunc,
	providerLogFn ProviderLogFunc,
	dir, variant string,
	hc *hyperv1.HostedCluster,
	collectedEvents []RecordedEvent,
	versionProgress []VersionProgressEntry,
) error {
	record, err := buildBaseInstallTiming(variant, hc)
	if err != nil {
		return err
	}
	return enrichAndWriteInstallTiming(ctx, cl, guestClientFn, providerLogFn, dir, variant, hc, record, collectedEvents, versionProgress)
}

// CollectAndWriteTimeoutInstallTiming captures a partial install timing record
// (including UnreadyClusterOperators and VersionProgress) when initial rollout
// wait times out or fails before CompletedUpdate is reached.
func CollectAndWriteTimeoutInstallTiming(
	ctx context.Context,
	cl crclient.Client,
	guestClientFn GuestClientFunc,
	providerLogFn ProviderLogFunc,
	dir, variant string,
	hc *hyperv1.HostedCluster,
	collectedEvents []RecordedEvent,
	versionProgress []VersionProgressEntry,
) error {
	record, err := buildTimeoutInstallTiming(variant, hc)
	if err != nil {
		return err
	}
	return enrichAndWriteInstallTiming(ctx, cl, guestClientFn, providerLogFn, dir, variant, hc, record, collectedEvents, versionProgress)
}

func enrichAndWriteInstallTiming(
	ctx context.Context,
	cl crclient.Client,
	guestClientFn GuestClientFunc,
	providerLogFn ProviderLogFunc,
	dir, variant string,
	hc *hyperv1.HostedCluster,
	record *InstallTimingRecord,
	collectedEvents []RecordedEvent,
	versionProgress []VersionProgressEntry,
) error {

	if len(versionProgress) > 0 {
		record.VersionProgress = append([]VersionProgressEntry(nil), versionProgress...)
	}

	if cl != nil && hc.Namespace != "" && hc.Name != "" {
		enrichCtx, cancel := context.WithTimeout(ctx, timingCollectTimeout)
		defer cancel()

		cpNamespace := pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)

		eventMap := make(map[types.UID]RecordedEvent, len(collectedEvents))
		for _, ev := range collectedEvents {
			mergeRecordedEvent(eventMap, ev)
		}
		var liveEvents corev1.EventList
		if err := cl.List(enrichCtx, &liveEvents, crclient.InNamespace(cpNamespace)); err == nil {
			for i := range liveEvents.Items {
				if rec, keep := sanitizeEvent(&liveEvents.Items[i]); keep {
					mergeRecordedEvent(eventMap, rec)
				}
			}
		}

		var nodePoolList hyperv1.NodePoolList
		if err := cl.List(enrichCtx, &nodePoolList, crclient.InNamespace(hc.Namespace)); err == nil {
			record.NodePools = extractNodePoolTimings(nodePoolList.Items, hc.Name)
		}

		if hc.Spec.Platform.Type == hyperv1.AWSPlatform {
			var epsList hyperv1.AWSEndpointServiceList
			if err := cl.List(enrichCtx, &epsList, crclient.InNamespace(cpNamespace)); err == nil && len(epsList.Items) > 0 {
				record.AWSEndpointServices = extractAWSEndpointServiceTimings(epsList.Items)
			}
		}

		var guestClient crclient.Client
		if guestClientFn != nil && hc.Status.KubeConfig != nil && hc.Status.KubeConfig.Name != "" {
			if gc, err := guestClientFn(enrichCtx, cl, hc); err == nil {
				guestClient = gc
			}
		}

		var machineList capiv1.MachineList
		if err := cl.List(enrichCtx, &machineList, crclient.InNamespace(cpNamespace)); err == nil && len(machineList.Items) > 0 {
			guestNodes := listGuestNodesFromClient(enrichCtx, guestClient)
			record.Machines = extractMachineTimings(machineList.Items, eventMap, guestNodes)
			record.SlowestInitialWorker = pickSlowestWorker(record.Machines)
		}

		if guestClient != nil {
			var coList configv1.ClusterOperatorList
			if err := guestClient.List(enrichCtx, &coList); err == nil && len(coList.Items) > 0 {
				record.ClusterOperators, record.UnreadyClusterOperators = extractClusterOperatorTimings(coList.Items)
			}
		}

		record.IgnitionDelivery = extractIgnitionTiming(eventMap)
		record.InfraMachineEvents = extractInfraMachineEvents(eventMap)

		if providerLogFn != nil && shouldCaptureProviderLogs(variant, record.Machines) {
			destPath := filepath.Join(dir, "capi-provider-"+hc.Name+".log")
			if err := providerLogFn(enrichCtx, cpNamespace, destPath); err != nil {
				log.Printf("WARNING: could not retain capi-provider logs for %s: %v", hc.Name, err)
			}
		}
	}

	return writeInstallTimingRecord(dir, record)
}

func shouldCaptureProviderLogs(variant string, machines []MachineTiming) bool {
	if strings.Contains(variant, "karpenter-upgrade") {
		return true
	}
	for _, m := range machines {
		if m.MachineToInstanceSeconds != nil && *m.MachineToInstanceSeconds >= slowInstanceCreationThreshold.Seconds() {
			return true
		}
	}
	return false
}

func listGuestNodesFromClient(ctx context.Context, guestClient crclient.Client) map[string]corev1.Node {
	if guestClient == nil {
		return nil
	}
	var nodeList corev1.NodeList
	if err := guestClient.List(ctx, &nodeList); err != nil {
		return nil
	}
	out := make(map[string]corev1.Node, len(nodeList.Items))
	for _, n := range nodeList.Items {
		out[n.Name] = n
	}
	return out
}

// DefaultGuestClient creates a controller-runtime client from the HostedCluster's
// published kubeconfig Secret using NewRolloutScheme.
func DefaultGuestClient(ctx context.Context, cl crclient.Client, hc *hyperv1.HostedCluster) (crclient.Client, error) {
	if hc.Status.KubeConfig == nil || hc.Status.KubeConfig.Name == "" {
		return nil, fmt.Errorf("kubeconfig secret not yet published")
	}
	var secret corev1.Secret
	if err := cl.Get(ctx, crclient.ObjectKey{Namespace: hc.Namespace, Name: hc.Status.KubeConfig.Name}, &secret); err != nil {
		return nil, err
	}
	raw := secret.Data["kubeconfig"]
	if len(raw) == 0 {
		return nil, fmt.Errorf("kubeconfig secret is empty")
	}
	restConfig, err := clientcmd.RESTConfigFromKubeConfig(raw)
	if err != nil {
		return nil, err
	}
	restConfig.Timeout = 10 * time.Second
	return crclient.New(restConfig, crclient.Options{Scheme: NewRolloutScheme()})
}

// DefaultSaveProviderLogs saves capi-provider controller-manager logs from cpNamespace.
func DefaultSaveProviderLogs(ctx context.Context, cpNamespace, destPath string) error {
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	pods, err := clientset.CoreV1().Pods(cpNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=capi-provider-controller-manager",
	})
	if err != nil {
		return err
	}
	if len(pods.Items) == 0 {
		return fmt.Errorf("no capi-provider pods found in %s", cpNamespace)
	}
	sort.Slice(pods.Items, func(i, j int) bool {
		return pods.Items[i].Name < pods.Items[j].Name
	})

	var buf strings.Builder
	limit := maxProviderLogBytes
	for _, pod := range pods.Items {
		containerName := "manager"
		if len(pod.Spec.Containers) > 0 {
			found := false
			for _, c := range pod.Spec.Containers {
				if c.Name == containerName {
					found = true
					break
				}
			}
			if !found {
				containerName = pod.Spec.Containers[0].Name
			}
		}
		req := clientset.CoreV1().Pods(cpNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{
			Container:  containerName,
			LimitBytes: &limit,
		})
		stream, err := req.Stream(ctx)
		if err != nil {
			continue
		}
		_, _ = fmt.Fprintf(&buf, "=== pod=%s container=%s ===\n", pod.Name, containerName)
		_, _ = io.Copy(&buf, io.LimitReader(stream, maxProviderLogBytes))
		_ = stream.Close()
		_, _ = buf.WriteString("\n")
	}
	if buf.Len() == 0 {
		return fmt.Errorf("no capi-provider logs retrieved from %s", cpNamespace)
	}
	return os.WriteFile(destPath, []byte(buf.String()), 0600)
}

func extractNodePoolTimings(pools []hyperv1.NodePool, clusterName string) []NodePoolTiming {
	var out []NodePoolTiming
	for _, np := range pools {
		if np.Spec.ClusterName != clusterName {
			continue
		}
		entry := NodePoolTiming{
			Name:                      np.Name,
			Replicas:                  np.Spec.Replicas,
			ReachedIgnitionEndpointAt: findNodePoolConditionTrueTime(np.Status.Conditions, hyperv1.NodePoolReachedIgnitionEndpoint),
			AllNodesHealthyAt:         findNodePoolConditionTrueTime(np.Status.Conditions, hyperv1.NodePoolAllNodesHealthyConditionType),
			ReadyAt:                   findNodePoolConditionTrueTime(np.Status.Conditions, hyperv1.NodePoolReadyConditionType),
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func extractAWSEndpointServiceTimings(items []hyperv1.AWSEndpointService) []AWSEndpointServiceTiming {
	out := make([]AWSEndpointServiceTiming, 0, len(items))
	for _, eps := range items {
		entry := AWSEndpointServiceTiming{
			Name:                eps.Name,
			ServiceAvailableAt:  findMetaConditionTrueTime(eps.Status.Conditions, string(hyperv1.AWSEndpointServiceAvailable)),
			EndpointAvailableAt: findMetaConditionTrueTime(eps.Status.Conditions, string(hyperv1.AWSEndpointAvailable)),
		}
		if !eps.CreationTimestamp.IsZero() {
			t := eps.CreationTimestamp
			entry.CreatedAt = &t
		}
		entry.CreatedToEndpointAvailableSeconds = diffSeconds(entry.CreatedAt, entry.EndpointAvailableAt)
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func extractClusterOperatorTimings(operators []configv1.ClusterOperator) (all []ClusterOperatorTiming, unready []ClusterOperatorTiming) {
	all = make([]ClusterOperatorTiming, 0, len(operators))
	for _, co := range operators {
		entry := ClusterOperatorTiming{Name: co.Name}
		var msgs []string
		for _, c := range co.Status.Conditions {
			switch c.Type {
			case configv1.OperatorAvailable:
				entry.Available = string(c.Status)
				if c.Status == configv1.ConditionTrue && !c.LastTransitionTime.IsZero() {
					t := c.LastTransitionTime
					entry.AvailableAt = &t
				}
				if c.Status != configv1.ConditionTrue && c.Message != "" {
					msgs = append(msgs, "Available="+string(c.Status)+": "+c.Message)
				}
			case configv1.OperatorProgressing:
				entry.Progressing = string(c.Status)
				if !c.LastTransitionTime.IsZero() {
					t := c.LastTransitionTime
					entry.ProgressingAt = &t
				}
				if c.Status == configv1.ConditionTrue && c.Message != "" {
					msgs = append(msgs, "Progressing=True: "+c.Message)
				}
			case configv1.OperatorDegraded:
				entry.Degraded = string(c.Status)
				if c.Status == configv1.ConditionTrue && !c.LastTransitionTime.IsZero() {
					t := c.LastTransitionTime
					entry.DegradedAt = &t
				}
				if c.Status == configv1.ConditionTrue && c.Message != "" {
					msgs = append(msgs, "Degraded=True: "+c.Message)
				}
			}
		}
		if len(msgs) > 0 {
			entry.Message = strings.Join(msgs, "; ")
		}
		all = append(all, entry)
		if entry.Available != string(configv1.ConditionTrue) || entry.Progressing == string(configv1.ConditionTrue) || entry.Degraded == string(configv1.ConditionTrue) {
			unready = append(unready, entry)
		}
	}

	sortClusterOperatorTimings(all)
	sortClusterOperatorTimings(unready)
	return all, unready
}

func sortClusterOperatorTimings(items []ClusterOperatorTiming) {
	sort.Slice(items, func(i, j int) bool {
		unreadyI := items[i].Available != string(configv1.ConditionTrue) || items[i].Progressing == string(configv1.ConditionTrue) || items[i].Degraded == string(configv1.ConditionTrue)
		unreadyJ := items[j].Available != string(configv1.ConditionTrue) || items[j].Progressing == string(configv1.ConditionTrue) || items[j].Degraded == string(configv1.ConditionTrue)
		if unreadyI != unreadyJ {
			return unreadyI
		}
		ti := clusterOperatorSettledAt(items[i])
		tj := clusterOperatorSettledAt(items[j])
		if ti != nil && tj != nil && !ti.Equal(tj) {
			return tj.Before(ti) // latest settled first
		}
		if (ti != nil) != (tj != nil) {
			return ti != nil
		}
		return items[i].Name < items[j].Name
	})
}

func clusterOperatorSettledAt(co ClusterOperatorTiming) *metav1.Time {
	var best *metav1.Time
	if co.AvailableAt != nil {
		best = laterTime(best, *co.AvailableAt)
	}
	if co.Progressing == string(configv1.ConditionFalse) && co.ProgressingAt != nil {
		best = laterTime(best, *co.ProgressingAt)
	}
	return best
}

func findNodePoolConditionTrueTime(conditions []hyperv1.NodePoolCondition, condType string) *metav1.Time {
	for _, c := range conditions {
		if c.Type == condType && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			t := c.LastTransitionTime
			return &t
		}
	}
	return nil
}

func findMetaConditionTrueTime(conditions []metav1.Condition, condType string) *metav1.Time {
	for _, c := range conditions {
		if c.Type == condType && c.Status == metav1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			t := c.LastTransitionTime
			return &t
		}
	}
	return nil
}

func findGuestNodeReadyTime(node corev1.Node) *metav1.Time {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			t := c.LastTransitionTime
			return &t
		}
	}
	return nil
}

func extractMachineTimings(machines []capiv1.Machine, events map[types.UID]RecordedEvent, guestNodes map[string]corev1.Node) []MachineTiming {
	sorted := append([]capiv1.Machine(nil), machines...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].CreationTimestamp.Equal(&sorted[j].CreationTimestamp) {
			return sorted[i].CreationTimestamp.Before(&sorted[j].CreationTimestamp)
		}
		return sorted[i].Name < sorted[j].Name
	})

	out := make([]MachineTiming, 0, len(sorted))
	for _, m := range sorted {
		mt := MachineTiming{
			Name:                  m.Name,
			UID:                   m.UID,
			InfraKind:             m.Spec.InfrastructureRef.Kind,
			InfraName:             m.Spec.InfrastructureRef.Name,
			NodeName:              m.Status.NodeRef.Name,
			InfrastructureReadyAt: findMetaConditionTrueTime(m.Status.Conditions, string(capiv1.MachineInfrastructureReadyCondition)),
			NodeReadyAt:           findMetaConditionTrueTime(m.Status.Conditions, string(capiv1.MachineNodeReadyCondition)),
			NodeHealthyAt:         findMetaConditionTrueTime(m.Status.Conditions, string(capiv1.MachineNodeHealthyCondition)),
		}
		if !m.CreationTimestamp.IsZero() {
			t := m.CreationTimestamp
			mt.MachineCreatedAt = &t
		}

		// Match Machine events strictly by UID when available so recreated Machines
		// with the same name never cross-contaminate timings.
		for _, ev := range events {
			if ev.FirstTimestamp.IsZero() {
				continue
			}
			if ev.Kind == "Machine" && ev.Reason == "SuccessfulSetNodeRef" {
				matched := (m.UID != "" && ev.ObjectUID == m.UID) || (m.UID == "" && ev.ObjectUID == "" && ev.Name == m.Name)
				if matched {
					mt.NodeRefSetAt = earlierTime(mt.NodeRefSetAt, ev.FirstTimestamp)
				}
			}
			if mt.InfraKind != "" && ev.Kind == mt.InfraKind && ev.Name == mt.InfraName && isInstanceCreatedReason(ev.Reason) {
				mt.InstanceCreatedAt = earlierTime(mt.InstanceCreatedAt, ev.FirstTimestamp)
			}
		}

		if mt.NodeName != "" {
			if node, ok := guestNodes[mt.NodeName]; ok {
				if !node.CreationTimestamp.IsZero() {
					t := node.CreationTimestamp
					mt.GuestNodeCreatedAt = &t
				}
				mt.GuestNodeReadyAt = findGuestNodeReadyTime(node)
				if mt.NodeReadyAt == nil {
					mt.NodeReadyAt = mt.GuestNodeReadyAt
				}
			}
		}

		mt.MachineToInstanceSeconds = diffSeconds(mt.MachineCreatedAt, mt.InstanceCreatedAt)
		mt.InfraReadyToGuestNodeSeconds = diffSeconds(mt.InfrastructureReadyAt, mt.GuestNodeCreatedAt)
		mt.GuestNodeToNodeRefSeconds = diffSeconds(mt.GuestNodeCreatedAt, mt.NodeRefSetAt)
		mt.InfraReadyToNodeRefSeconds = diffSeconds(mt.InfrastructureReadyAt, mt.NodeRefSetAt)
		mt.NodeRefToNodeReadySeconds = diffSeconds(mt.NodeRefSetAt, mt.NodeReadyAt)
		mt.InfraReadyToHealthySeconds = diffSeconds(mt.InfrastructureReadyAt, mt.NodeHealthyAt)

		out = append(out, mt)
	}
	return out
}

func isInstanceCreatedReason(reason string) bool {
	return reason == "SuccessfulCreate" || reason == "CreatedInstance" || reason == "InstanceCreated"
}

func earlierTime(cur *metav1.Time, candidate metav1.Time) *metav1.Time {
	if candidate.IsZero() {
		return cur
	}
	if cur == nil || candidate.Before(cur) {
		t := candidate
		return &t
	}
	return cur
}

func laterTime(cur *metav1.Time, candidate metav1.Time) *metav1.Time {
	if candidate.IsZero() {
		return cur
	}
	if cur == nil || cur.Before(&candidate) {
		t := candidate
		return &t
	}
	return cur
}

func diffSeconds(start, end *metav1.Time) *float64 {
	if start == nil || end == nil || start.IsZero() || end.IsZero() {
		return nil
	}
	d := end.Sub(start.Time).Seconds()
	return &d
}

func pickSlowestWorker(machines []MachineTiming) *MachineTiming {
	if len(machines) == 0 {
		return nil
	}
	bestIdx := 0
	bestTime := workerCompletionTime(machines[0])
	for i := 1; i < len(machines); i++ {
		t := workerCompletionTime(machines[i])
		if t != nil && (bestTime == nil || bestTime.Before(t)) {
			bestIdx = i
			bestTime = t
		}
	}
	cp := machines[bestIdx]
	return &cp
}

func workerCompletionTime(m MachineTiming) *metav1.Time {
	for _, t := range []*metav1.Time{m.NodeHealthyAt, m.NodeReadyAt, m.NodeRefSetAt, m.InfrastructureReadyAt, m.MachineCreatedAt} {
		if t != nil && !t.IsZero() {
			return t
		}
	}
	return nil
}

func extractIgnitionTiming(events map[types.UID]RecordedEvent) *IgnitionTiming {
	var ig IgnitionTiming
	seen := false
	for _, ev := range events {
		if ev.Kind != "Secret" {
			continue
		}
		switch ev.Reason {
		case "GetPayload":
			seen = true
			ig.FirstPayloadAt = earlierTime(ig.FirstPayloadAt, ev.FirstTimestamp)
			ig.LastPayloadAt = laterTime(ig.LastPayloadAt, ev.LastTimestamp)
			ig.PayloadCount += ev.Count
		case "GetPayloadFailed":
			seen = true
			ig.FailedCount += ev.Count
			ig.LastFailedReason = ev.Reason
		}
	}
	if !seen {
		return nil
	}
	return &ig
}

func extractInfraMachineEvents(events map[types.UID]RecordedEvent) []SanitizedInfraEvent {
	var out []SanitizedInfraEvent
	for _, ev := range events {
		if ev.Kind == "Secret" || ev.Kind == "Machine" || !strings.HasSuffix(ev.Kind, "Machine") {
			continue
		}
		entry := SanitizedInfraEvent{
			Kind:    ev.Kind,
			Name:    ev.Name,
			Type:    ev.Type,
			Reason:  ev.Reason,
			Message: ev.Message,
			Count:   ev.Count,
		}
		if !ev.FirstTimestamp.IsZero() {
			t := ev.FirstTimestamp
			entry.FirstTimestamp = &t
		}
		if !ev.LastTimestamp.IsZero() {
			t := ev.LastTimestamp
			entry.LastTimestamp = &t
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		ti := time.Time{}
		tj := time.Time{}
		if out[i].FirstTimestamp != nil {
			ti = out[i].FirstTimestamp.Time
		}
		if out[j].FirstTimestamp != nil {
			tj = out[j].FirstTimestamp.Time
		}
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Reason < out[j].Reason
	})
	return out
}
