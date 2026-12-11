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

package main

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
)

// installTimingRecord is written to ARTIFACT_DIR/install-timing-<cluster>.json
// immediately when initial version rollout completes, before day-2 hooks mutate
// guest or NodePool state.
type installTimingRecord struct {
	Cluster              string                `json:"cluster"`
	Variant              string                `json:"variant"`
	Platform             hyperv1.PlatformType  `json:"platform"`
	Version              string                `json:"version"`
	CreatedAt            metav1.Time           `json:"createdAt"`
	CompletedAt          *metav1.Time          `json:"completedAt"`
	DurationSeconds      float64               `json:"durationSeconds"`
	NodePools            []nodePoolTiming      `json:"nodePools,omitempty"`
	IgnitionDelivery     *ignitionTiming       `json:"ignitionDelivery,omitempty"`
	Machines             []machineTiming       `json:"machines,omitempty"`
	SlowestInitialWorker *machineTiming        `json:"slowestInitialWorker,omitempty"`
	InfraMachineEvents   []sanitizedInfraEvent `json:"infraMachineEvents,omitempty"`
}

type nodePoolTiming struct {
	Name                      string       `json:"name"`
	Replicas                  *int32       `json:"replicas,omitempty"`
	ReachedIgnitionEndpointAt *metav1.Time `json:"reachedIgnitionEndpointAt,omitempty"`
	AllNodesHealthyAt         *metav1.Time `json:"allNodesHealthyAt,omitempty"`
	ReadyAt                   *metav1.Time `json:"readyAt,omitempty"`
}

// ignitionTiming records pool-level Ignition payload delivery signals from
// ignition-server events without recording secret names, tokens, or payloads.
type ignitionTiming struct {
	FirstPayloadAt   *metav1.Time `json:"firstPayloadAt,omitempty"`
	LastPayloadAt    *metav1.Time `json:"lastPayloadAt,omitempty"`
	PayloadCount     int32        `json:"payloadCount,omitempty"`
	FailedCount      int32        `json:"failedCount,omitempty"`
	LastFailedReason string       `json:"lastFailedReason,omitempty"`
}

type machineTiming struct {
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

type sanitizedInfraEvent struct {
	Kind           string       `json:"kind"`
	Name           string       `json:"name"`
	Type           string       `json:"type"`
	Reason         string       `json:"reason"`
	Message        string       `json:"message,omitempty"`
	FirstTimestamp *metav1.Time `json:"firstTimestamp,omitempty"`
	LastTimestamp  *metav1.Time `json:"lastTimestamp,omitempty"`
	Count          int32        `json:"count,omitempty"`
}

// recordedEvent holds sanitized Event metadata captured during cluster creation.
// Secret events never retain object names, UIDs, or messages so tokens and
// secret identifiers are never logged or persisted.
type recordedEvent struct {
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

type guestClientFunc func(ctx context.Context, cl crclient.Client, hc *hyperv1.HostedCluster) (crclient.Client, error)
type providerLogFunc func(ctx context.Context, cpNamespace, destPath string) error

// clusterEventCollector watches control-plane namespace Events for each
// HostedCluster from creation until rollout completion so short-lived or
// coalesced CAPI/Ignition events are retained even on long-running installs.
type clusterEventCollector struct {
	cl crclient.WithWatch

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	events  map[string]map[types.UID]recordedEvent
	wg      sync.WaitGroup
}

func newClusterEventCollector(cl crclient.WithWatch) *clusterEventCollector {
	return &clusterEventCollector{
		cl:      cl,
		cancels: make(map[string]context.CancelFunc),
		events:  make(map[string]map[types.UID]recordedEvent),
	}
}

func startClusterEventCollector(ctx context.Context, cl crclient.WithWatch, namespace string, specs []namedSpec) *clusterEventCollector {
	collector := newClusterEventCollector(cl)
	for _, ns := range specs {
		collector.Start(ctx, namespace, ns.name)
	}
	return collector
}

func (c *clusterEventCollector) Start(parent context.Context, hcNamespace, hcName string) {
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
		c.events[hcName] = make(map[types.UID]recordedEvent)
	}
	c.mu.Unlock()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.runLoop(watchCtx, hcName, cpNamespace)
	}()
}

func (c *clusterEventCollector) Stop(hcName string) {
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

func (c *clusterEventCollector) StopAll() {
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

func (c *clusterEventCollector) Snapshot(hcName string) []recordedEvent {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	src := c.events[hcName]
	out := make([]recordedEvent, 0, len(src))
	for _, ev := range src {
		out = append(out, ev)
	}
	return out
}

func (c *clusterEventCollector) record(hcName string, ev *corev1.Event) {
	rec, keep := sanitizeEvent(ev)
	if !keep {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.events[hcName]
	if m == nil {
		m = make(map[types.UID]recordedEvent)
		c.events[hcName] = m
	}
	mergeRecordedEvent(m, rec)
}

func (c *clusterEventCollector) runLoop(ctx context.Context, hcName, cpNamespace string) {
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

func sanitizeEvent(ev *corev1.Event) (recordedEvent, bool) {
	if ev == nil {
		return recordedEvent{}, false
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
			return recordedEvent{}, false
		}
		// Never retain secret names, UIDs, or messages.
		return recordedEvent{
			UID:            ev.UID,
			Kind:           "Secret",
			Type:           ev.Type,
			Reason:         ev.Reason,
			FirstTimestamp: first,
			LastTimestamp:  last,
			Count:          count,
		}, true
	case kind == "Machine" || strings.HasSuffix(kind, "Machine"):
		return recordedEvent{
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
		return recordedEvent{}, false
	}
}

func eventKey(ev recordedEvent) types.UID {
	if ev.UID != "" {
		return ev.UID
	}
	return types.UID(fmt.Sprintf("%s/%s/%s/%s/%d", ev.Kind, ev.Name, ev.ObjectUID, ev.Reason, ev.FirstTimestamp.UnixNano()))
}

func mergeRecordedEvent(dst map[types.UID]recordedEvent, ev recordedEvent) {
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

// writeInstallTiming uses the timestamps recorded by the API servers. The
// rollout watch can start long after a fast cluster finishes, and post-rollout
// hooks can change guest state before the diagnostic dump.
func writeInstallTiming(dir, variant string, hc *hyperv1.HostedCluster) error {
	record, err := buildBaseInstallTiming(variant, hc)
	if err != nil {
		return err
	}
	return writeInstallTimingRecord(dir, record)
}

func buildBaseInstallTiming(variant string, hc *hyperv1.HostedCluster) (*installTimingRecord, error) {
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
	return &installTimingRecord{
		Cluster:         hc.Name,
		Variant:         variant,
		Platform:        hc.Spec.Platform.Type,
		Version:         initial.Version,
		CreatedAt:       hc.CreationTimestamp,
		CompletedAt:     initial.CompletionTime,
		DurationSeconds: initial.CompletionTime.Sub(hc.CreationTimestamp.Time).Seconds(),
	}, nil
}

func writeInstallTimingRecord(dir string, record *installTimingRecord) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "install-timing-"+record.Cluster+".json"), data, 0600)
}

// collectAndWriteInstallTiming records initial rollout timing together with
// NodePool, Machine, Ignition, and guest Node milestones before day-2 hooks run.
// Worker-milestone enrichment is best-effort so a transient API error never
// prevents writing the core install-timing artifact.
func collectAndWriteInstallTiming(
	ctx context.Context,
	cl crclient.Client,
	guestClientFn guestClientFunc,
	providerLogFn providerLogFunc,
	dir, variant string,
	hc *hyperv1.HostedCluster,
	collectedEvents []recordedEvent,
) error {
	record, err := buildBaseInstallTiming(variant, hc)
	if err != nil {
		return err
	}

	if cl != nil && hc.Namespace != "" && hc.Name != "" {
		enrichCtx, cancel := context.WithTimeout(ctx, timingCollectTimeout)
		defer cancel()

		cpNamespace := pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)

		eventMap := make(map[types.UID]recordedEvent, len(collectedEvents))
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

		var machineList capiv1.MachineList
		if err := cl.List(enrichCtx, &machineList, crclient.InNamespace(cpNamespace)); err == nil && len(machineList.Items) > 0 {
			guestNodes := listGuestNodes(enrichCtx, cl, guestClientFn, hc)
			record.Machines = extractMachineTimings(machineList.Items, eventMap, guestNodes)
			record.SlowestInitialWorker = pickSlowestWorker(record.Machines)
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

func shouldCaptureProviderLogs(variant string, machines []machineTiming) bool {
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

func listGuestNodes(ctx context.Context, cl crclient.Client, guestClientFn guestClientFunc, hc *hyperv1.HostedCluster) map[string]corev1.Node {
	if guestClientFn == nil || hc.Status.KubeConfig == nil || hc.Status.KubeConfig.Name == "" {
		return nil
	}
	guestClient, err := guestClientFn(ctx, cl, hc)
	if err != nil {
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

func defaultGuestClient(ctx context.Context, cl crclient.Client, hc *hyperv1.HostedCluster) (crclient.Client, error) {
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
	return crclient.New(restConfig, crclient.Options{Scheme: scheme})
}

func defaultSaveProviderLogs(ctx context.Context, cpNamespace, destPath string) error {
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

func extractNodePoolTimings(pools []hyperv1.NodePool, clusterName string) []nodePoolTiming {
	var out []nodePoolTiming
	for _, np := range pools {
		if np.Spec.ClusterName != clusterName {
			continue
		}
		entry := nodePoolTiming{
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

func extractMachineTimings(machines []capiv1.Machine, events map[types.UID]recordedEvent, guestNodes map[string]corev1.Node) []machineTiming {
	sorted := append([]capiv1.Machine(nil), machines...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].CreationTimestamp.Equal(&sorted[j].CreationTimestamp) {
			return sorted[i].CreationTimestamp.Before(&sorted[j].CreationTimestamp)
		}
		return sorted[i].Name < sorted[j].Name
	})

	out := make([]machineTiming, 0, len(sorted))
	for _, m := range sorted {
		mt := machineTiming{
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

func pickSlowestWorker(machines []machineTiming) *machineTiming {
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

func workerCompletionTime(m machineTiming) *metav1.Time {
	for _, t := range []*metav1.Time{m.NodeHealthyAt, m.NodeReadyAt, m.NodeRefSetAt, m.InfrastructureReadyAt, m.MachineCreatedAt} {
		if t != nil && !t.IsZero() {
			return t
		}
	}
	return nil
}

func extractIgnitionTiming(events map[types.UID]recordedEvent) *ignitionTiming {
	var ig ignitionTiming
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

func extractInfraMachineEvents(events map[types.UID]recordedEvent) []sanitizedInfraEvent {
	var out []sanitizedInfraEvent
	for _, ev := range events {
		if ev.Kind == "Secret" || ev.Kind == "Machine" || !strings.HasSuffix(ev.Kind, "Machine") {
			continue
		}
		entry := sanitizedInfraEvent{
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
