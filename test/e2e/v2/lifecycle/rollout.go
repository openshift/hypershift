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
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"
	routev1 "github.com/openshift/api/route/v1"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	toolswatch "k8s.io/client-go/tools/watch"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// lokiMonitoringNamespace and lokiServiceMonitorCRD are the two hosted-cluster
	// resources required before hypershift-install-hosted-loki can apply manifests
	// to a cluster whose initial version rollout wait is deferred to run-tests.
	lokiMonitoringNamespace = "openshift-monitoring"
	lokiServiceMonitorCRD   = "servicemonitors.monitoring.coreos.com"
)

// NewRolloutScheme returns a runtime.Scheme registered with all types needed for
// HostedCluster lifecycle watches, timing collection, and guest readiness checks.
func NewRolloutScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(hyperv1.AddToScheme(s))
	utilruntime.Must(corev1.AddToScheme(s))
	utilruntime.Must(appsv1.AddToScheme(s))
	utilruntime.Must(routev1.AddToScheme(s))
	utilruntime.Must(configv1.AddToScheme(s))
	utilruntime.Must(imagev1.AddToScheme(s))
	utilruntime.Must(batchv1.AddToScheme(s))
	utilruntime.Must(capiv1.AddToScheme(s))
	utilruntime.Must(apiextensionsv1.AddToScheme(s))
	return s
}

// NewMgmtClient creates a controller-runtime WithWatch client for the management
// cluster using NewRolloutScheme and TCP keepalives suitable for long watches.
func NewMgmtClient() (crclient.WithWatch, error) {
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("getting management cluster kubeconfig: %w", err)
	}
	restConfig.Dial = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	return crclient.NewWithWatch(restConfig, crclient.Options{Scheme: NewRolloutScheme()})
}

// IsVersionRolloutComplete reports whether every entry in HostedCluster.status.version.history
// has reached CompletedUpdate.
func IsVersionRolloutComplete(hc *hyperv1.HostedCluster) bool {
	if hc == nil || hc.Status.Version == nil || len(hc.Status.Version.History) == 0 {
		return false
	}
	for _, entry := range hc.Status.Version.History {
		if entry.State != configv1.CompletedUpdate {
			return false
		}
	}
	return true
}

// WatchForHostedClusterCondition watches a single HostedCluster until predicate
// returns true or ctx is canceled.
func WatchForHostedClusterCondition(ctx context.Context, cl crclient.WithWatch, namespace, name string, predicate func(*hyperv1.HostedCluster) bool) error {
	fieldSelector := fields.OneTermEqualSelector("metadata.name", name).String()
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			opts.FieldSelector = fieldSelector
			list := &hyperv1.HostedClusterList{}
			err := cl.List(ctx, list, &crclient.ListOptions{Raw: &opts, Namespace: namespace})
			return list, err
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			opts.FieldSelector = fieldSelector
			list := &hyperv1.HostedClusterList{}
			return cl.Watch(ctx, list, &crclient.ListOptions{Raw: &opts, Namespace: namespace})
		},
	}

	_, err := toolswatch.UntilWithSync(ctx, lw, &hyperv1.HostedCluster{}, nil,
		func(event watch.Event) (bool, error) {
			hc, ok := event.Object.(*hyperv1.HostedCluster)
			if !ok || hc == nil {
				return false, nil
			}
			logClusterProgress(hc)
			return predicate(hc), nil
		},
	)
	if err != nil {
		return fmt.Errorf("waiting for %s/%s: %w", namespace, name, err)
	}
	return nil
}

func logClusterProgress(hc *hyperv1.HostedCluster) {
	available := "Unknown"
	for _, cond := range hc.Status.Conditions {
		if cond.Type == string(hyperv1.HostedClusterAvailable) {
			available = string(cond.Status)
			break
		}
	}

	versionState := "<none>"
	if hc.Status.Version != nil && len(hc.Status.Version.History) > 0 {
		versionState = string(hc.Status.Version.History[0].State)
	}

	log.Printf("Cluster %s/%s: Available=%s, VersionState=%s",
		hc.Namespace, hc.Name, available, versionState)
}

// RolloutWaitOptions configures waiting for a single HostedCluster's initial
// version rollout and recording its install-timing artifact.
type RolloutWaitOptions struct {
	Namespace      string
	Name           string
	Variant        string
	ArtifactDir    string
	WaitTimeout    time.Duration
	EventCollector *ClusterEventCollector
	GuestClientFn  GuestClientFunc
	ProviderLogFn  ProviderLogFunc
}

// WaitForSingleClusterVersionRollout watches a HostedCluster until initial
// version rollout completes, tracking VersionProgress transitions along the way
// and writing ARTIFACT_DIR/install-timing-<cluster>.json upon completion.
func WaitForSingleClusterVersionRollout(ctx context.Context, cl crclient.WithWatch, opts RolloutWaitOptions) error {
	watchCtx := ctx
	var watchCancel context.CancelFunc
	if opts.WaitTimeout > 0 {
		watchCtx, watchCancel = context.WithTimeout(ctx, opts.WaitTimeout)
		defer watchCancel()
	}

	tracker := NewVersionProgressTracker()
	var lastHC *hyperv1.HostedCluster
	err := WatchForHostedClusterCondition(watchCtx, cl, opts.Namespace, opts.Name, func(hc *hyperv1.HostedCluster) bool {
		lastHC = hc.DeepCopy()
		tracker.Record(hc, time.Now())
		if !IsVersionRolloutComplete(hc) {
			return false
		}
		var collected []RecordedEvent
		if opts.EventCollector != nil {
			collected = opts.EventCollector.Snapshot(opts.Name)
			opts.EventCollector.Stop(opts.Name)
		}
		if opts.ArtifactDir != "" {
			if err := CollectAndWriteInstallTiming(
				ctx,
				cl,
				opts.GuestClientFn,
				opts.ProviderLogFn,
				opts.ArtifactDir,
				opts.Variant,
				hc,
				collected,
				tracker.Snapshot(),
			); err != nil {
				log.Printf("WARNING: could not record install timing for %s: %v", opts.Name, err)
			}
		}
		return true
	})
	if err != nil && opts.ArtifactDir != "" {
		var collected []RecordedEvent
		if opts.EventCollector != nil {
			collected = opts.EventCollector.Snapshot(opts.Name)
			opts.EventCollector.Stop(opts.Name)
		}
		diagCtx, diagCancel := context.WithTimeout(context.WithoutCancel(ctx), timingCollectTimeout)
		defer diagCancel()
		hc := &hyperv1.HostedCluster{}
		if getErr := cl.Get(diagCtx, crclient.ObjectKey{Namespace: opts.Namespace, Name: opts.Name}, hc); getErr != nil {
			hc = lastHC
		}
		if hc != nil {
			if writeErr := CollectAndWriteTimeoutInstallTiming(
				diagCtx,
				cl,
				opts.GuestClientFn,
				opts.ProviderLogFn,
				opts.ArtifactDir,
				opts.Variant,
				hc,
				collected,
				tracker.Snapshot(),
			); writeErr != nil {
				log.Printf("WARNING: could not record timeout install timing for %s: %v", opts.Name, writeErr)
			}
		}
	}
	return err
}

// GuestLokiPrereqsReady reports whether the hosted cluster already has the
// openshift-monitoring namespace and ServiceMonitor CRD needed by
// hypershift-install-hosted-loki to apply its manifests.
func GuestLokiPrereqsReady(ctx context.Context, guestClient crclient.Client) bool {
	if guestClient == nil {
		return false
	}
	var ns corev1.Namespace
	if err := guestClient.Get(ctx, crclient.ObjectKey{Name: lokiMonitoringNamespace}, &ns); err != nil {
		return false
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := guestClient.Get(ctx, crclient.ObjectKey{Name: lokiServiceMonitorCRD}, &crd); err != nil {
		return false
	}
	for _, cond := range crd.Status.Conditions {
		if cond.Type == apiextensionsv1.Established && cond.Status == apiextensionsv1.ConditionTrue {
			return true
		}
	}
	return false
}

// WaitForGuestLokiPrereqs polls until the hosted cluster exposes its kubeconfig
// and has the CVO prerequisites required by hypershift-install-hosted-loki, or
// until initial version rollout completes.
func WaitForGuestLokiPrereqs(ctx context.Context, cl crclient.Client, guestClientFn GuestClientFunc, namespace, name string, timeout time.Duration) error {
	if guestClientFn == nil {
		return fmt.Errorf("guest client constructor is nil")
	}
	return wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(pollCtx context.Context) (bool, error) {
		return hostedClusterLokiPrereqsReady(pollCtx, cl, guestClientFn, namespace, name), nil
	})
}

func hostedClusterLokiPrereqsReady(ctx context.Context, cl crclient.Client, guestClientFn GuestClientFunc, namespace, name string) bool {
	var hc hyperv1.HostedCluster
	if err := cl.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: name}, &hc); err != nil {
		return false
	}
	if IsVersionRolloutComplete(&hc) {
		return true
	}
	if hc.Status.KubeConfig == nil || hc.Status.KubeConfig.Name == "" {
		return false
	}
	guestClient, err := guestClientFn(ctx, cl, &hc)
	if err != nil {
		return false
	}
	return GuestLokiPrereqsReady(ctx, guestClient)
}

// EmitRolloutJUnitSuccess writes a passing install rollout JUnit XML report.
func EmitRolloutJUnitSuccess(artifactDir, name, variant string) {
	junitXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="hypershift install %s" tests="1" failures="0">
  <testcase name="hosted cluster version rollout succeeds">
    <system-out>
      <![CDATA[
info: hosted cluster version rollout completed successfully for %s (%s)
      ]]>
    </system-out>
  </testcase>
</testsuite>
`, name, name, variant)

	junitPath := filepath.Join(artifactDir, fmt.Sprintf("junit_hosted_cluster_%s.xml", name))
	if err := os.WriteFile(junitPath, []byte(junitXML), 0600); err != nil {
		log.Printf("WARNING: failed to write JUnit XML to %s: %v", junitPath, err)
	}
}

// EmitRolloutJUnitFailure writes a failing install rollout JUnit XML report
// enriched with HostedCluster and NodePool conditions.
func EmitRolloutJUnitFailure(ctx context.Context, cl crclient.Client, artifactDir, namespace, name, variant string) {
	hc := &hyperv1.HostedCluster{}
	if cl != nil {
		_ = cl.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: name}, hc)
	}

	degradedMsg := conditionMessage(hc, "Degraded")
	cvSucceedingMsg := conditionMessage(hc, string(hyperv1.ClusterVersionSucceeding))
	diagnostics := collectRolloutDiagnostics(ctx, cl, namespace, name, hc)

	junitXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="hypershift install %s" tests="1" failures="1">
  <testcase name="hosted cluster version rollout succeeds">
    <failure message="hosted cluster version rollout never completed">
      <![CDATA[
error: hosted cluster version rollout never completed for %s (%s)
Degraded: %s
ClusterVersionSucceeding: %s
%s
      ]]>
    </failure>
  </testcase>
</testsuite>
`, name, name, variant, degradedMsg, cvSucceedingMsg, diagnostics)

	junitPath := filepath.Join(artifactDir, fmt.Sprintf("junit_hosted_cluster_%s.xml", name))
	if err := os.WriteFile(junitPath, []byte(junitXML), 0600); err != nil {
		log.Printf("WARNING: failed to write JUnit XML to %s: %v", junitPath, err)
	} else {
		log.Printf("Wrote JUnit failure XML to %s", junitPath)
	}
}

func conditionMessage(hc *hyperv1.HostedCluster, condType string) string {
	if hc == nil {
		return "<unknown>"
	}
	for _, cond := range hc.Status.Conditions {
		if cond.Type == condType {
			return cond.Message
		}
	}
	return "<unknown>"
}

func collectRolloutDiagnostics(ctx context.Context, cl crclient.Client, namespace, name string, hc *hyperv1.HostedCluster) string {
	var sb strings.Builder

	if hc != nil && len(hc.Status.Conditions) > 0 {
		sb.WriteString("HostedCluster conditions:\n")
		for _, cond := range hc.Status.Conditions {
			fmt.Fprintf(&sb, "  %s\t%s\t%s\t%s\n", cond.Type, cond.Status, cond.Reason, cond.Message)
		}
	}

	if cl != nil {
		np := &hyperv1.NodePool{}
		if err := cl.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: name}, np); err == nil {
			sb.WriteString("NodePool conditions:\n")
			for _, cond := range np.Status.Conditions {
				fmt.Fprintf(&sb, "  %s\t%s\t%s\t%s\n", cond.Type, cond.Status, cond.Reason, cond.Message)
			}
		}
	}

	return sb.String()
}
