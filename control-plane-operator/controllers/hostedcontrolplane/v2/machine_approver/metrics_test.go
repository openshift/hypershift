package machineapprover

import (
	"slices"
	"strings"
	"testing"

	"github.com/openshift/hypershift/api/hypershift/v1beta1"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/testutil"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
)

func TestMetricsSupported(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		want          bool
	}{
		{"When the payload is 5.1, it should leave metrics disabled", "5.1.0", false},
		{"When the payload is 4.23, it should leave metrics disabled", "4.23.0", false},
		{"When the payload is a 5.1 nightly, it should leave metrics disabled", "5.1.0-0.nightly-2026-12-01-123456", false},
		{"When the payload is a 5.2 release candidate, it should enable metrics", "5.2.0-rc.1", true},
		{"When the payload is a 5.2 nightly, it should enable metrics", "5.2.0-0.nightly-2026-12-01-123456", true},
		{"When the payload is 5.2, it should enable metrics", "5.2.0", true},
		{"When the payload is newer than 5.2, it should enable metrics", "5.3.0", true},
		{"When the payload version cannot be parsed, it should leave metrics disabled", "unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MetricsSupported(tc.version); got != tc.want {
				t.Fatalf("MetricsSupported(%q) = %t, want %t", tc.version, got, tc.want)
			}
		})
	}
}

func checkMetricsServingResources(t *testing.T) {
	for _, tc := range []struct {
		name, release  string
		annotations    map[string]string
		wantMonitoring bool
	}{
		{"When the payload is 5.1, it should not enable monitoring", "5.1.0", nil, false},
		{"When the payload is 5.2, it should enable monitoring", "5.2.0", nil, true},
		{"When monitoring is disabled on 5.2, it should not enable monitoring", "5.2.0", map[string]string{v1beta1.DisableMonitoringServices: "true"}, false},
		{"When PKI reconciliation is disabled on 5.2, it should not mount certificates the control plane never issues", "5.2.0", map[string]string{v1beta1.DisablePKIReconciliationAnnotation: "true"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := component.WorkloadContext{
				HCP:                  &v1beta1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "hcp", Annotations: tc.annotations}, Spec: v1beta1.HostedControlPlaneSpec{ClusterID: "test-id"}},
				ReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion(tc.release)),
				MetricsSet:           metrics.MetricsSetTelemetry,
			}
			if got := monitoringEnabled(ctx); got != tc.wantMonitoring {
				t.Fatalf("monitoringEnabled = %t, want %t", got, tc.wantMonitoring)
			}
			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			if err != nil {
				t.Fatal(err)
			}
			if err := adaptDeployment(ctx, deployment); err != nil {
				t.Fatal(err)
			}
			container := deployment.Spec.Template.Spec.Containers[0]
			if metricsEnabled(ctx) {
				for _, flag := range []string{
					"--metrics-client-ca-file=/var/run/secrets/metrics-client-ca/ca.crt",
					"--metrics-allowed-client-cn=system:serviceaccount:hypershift:prometheus",
					"--metrics-cert-file=/var/run/secrets/metrics-serving/tls.crt",
					"--metrics-key-file=/var/run/secrets/metrics-serving/tls.key",
				} {
					if !slices.Contains(container.Args, flag) {
						t.Errorf("missing metrics flag %q", flag)
					}
				}
				if len(container.Ports) != 1 || container.Ports[0].Name != "https" || container.Ports[0].ContainerPort != 9192 {
					t.Errorf("unexpected HTTPS metrics port: %+v", container.Ports)
				}
				if len(container.VolumeMounts) != 4 || len(deployment.Spec.Template.Spec.Volumes) != 4 {
					t.Fatalf("expected existing and metrics volumes/mounts: %+v / %+v", container.VolumeMounts, deployment.Spec.Template.Spec.Volumes)
				}
				caVolume := deployment.Spec.Template.Spec.Volumes[3].Secret
				if caVolume.SecretName != "metrics-client" || len(caVolume.Items) != 1 || caVolume.Items[0].Key != "ca.crt" {
					t.Errorf("client CA volume must not project the scraper key: %+v", caVolume)
				}
				if deployment.Spec.Template.Spec.Volumes[2].Secret.SecretName != "machine-approver-tls" {
					t.Error("serving certificate volume is missing")
				}
			} else {
				for _, flag := range container.Args {
					if strings.HasPrefix(flag, "--metrics-") {
						t.Errorf("unsupported release has metrics flag %q", flag)
					}
				}
				if len(container.Ports) != 0 || len(deployment.Spec.Template.Spec.Volumes) != 2 {
					t.Error("unsupported release must retain the original deployment")
				}
			}
		})
	}
}

func TestMetricsService(t *testing.T) {
	obj, _, err := assets.LoadManifestTemplated(ComponentName, "metrics-service.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	service := obj.(*corev1.Service)
	if service.Name != "machine-approver" || service.Spec.Selector["app"] != ComponentName || service.Labels["app"] != ComponentName || len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Name != "https" || service.Spec.Ports[0].TargetPort.StrVal != "https" || service.Spec.Ports[0].Port != 9192 {
		t.Fatalf("Service does not select the named HTTPS metrics port: %+v", service)
	}
}

func TestAdaptServiceMonitor(t *testing.T) {
	obj, _, err := assets.LoadManifestTemplated(ComponentName, "servicemonitor.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	sm := obj.(*prometheusoperatorv1.ServiceMonitor)
	sm.Namespace = "hcp"
	ctx := component.WorkloadContext{HCP: &v1beta1.HostedControlPlane{Spec: v1beta1.HostedControlPlaneSpec{ClusterID: "test-id"}}, MetricsSet: metrics.MetricsSetTelemetry}
	if err := adaptServiceMonitor(ctx, sm); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"hypershift.openshift.io/metrics-job":       "machine-approver",
		"hypershift.openshift.io/metrics-namespace": "openshift-cluster-machine-approver",
		"hypershift.openshift.io/metrics-service":   "machine-approver",
		"hypershift.openshift.io/metrics-endpoint":  "https",
	} {
		if sm.Annotations[key] != value {
			t.Errorf("scrape discovery annotation %s = %q, want %q", key, sm.Annotations[key], value)
		}
	}
	if sm.Name != "cluster-machine-approver" || sm.Labels["app"] != ComponentName || sm.Spec.Selector.MatchLabels["app"] != ComponentName || len(sm.Spec.NamespaceSelector.MatchNames) != 1 || sm.Spec.NamespaceSelector.MatchNames[0] != "hcp" {
		t.Fatalf("ServiceMonitor does not select the HCP Service: %+v", sm.Spec)
	}
	ep := sm.Spec.Endpoints[0]
	if ep.Port != "https" || ep.Scheme == nil || string(*ep.Scheme) != "https" || ep.TLSConfig == nil || ep.TLSConfig.ServerName == nil || *ep.TLSConfig.ServerName != "machine-approver.hcp.svc" || ep.TLSConfig.CA.ConfigMap.Name != "root-ca" || ep.TLSConfig.Cert.Secret.Name != "metrics-client" || ep.TLSConfig.KeySecret.Name != "metrics-client" {
		t.Fatalf("ServiceMonitor HTTPS TLS references are incorrect: %+v", ep)
	}
	if len(ep.MetricRelabelConfigs) != 2 || ep.MetricRelabelConfigs[0].Regex != "mapi_(current|max)_pending_csr" || ep.MetricRelabelConfigs[1].TargetLabel != "_id" || *ep.MetricRelabelConfigs[1].Replacement != "test-id" {
		t.Fatalf("missing pending CSR filter or cluster ID: %+v", ep.MetricRelabelConfigs)
	}
}
