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

package tests

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/blang/semver"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	kasmetrics "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/kas"
	hcmetrics "github.com/openshift/hypershift/pkg/metrics/hostedcluster"
	npmetrics "github.com/openshift/hypershift/pkg/metrics/nodepool"
	azureutil "github.com/openshift/hypershift/support/azureutil"
	supportforwarder "github.com/openshift/hypershift/support/forwarder"
	"github.com/openshift/hypershift/support/podspec"
	e2eutil "github.com/openshift/hypershift/test/e2e/util"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	dto "github.com/prometheus/client_model/go"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

func expectMetricHasLabels(g Gomega, families map[string]*dto.MetricFamily, metricName string, expected map[string]string) {
	GinkgoHelper()
	family, ok := families[metricName]
	g.Expect(ok).To(BeTrue(), "metric %s should exist", metricName)
	hasMatch := false
	for _, m := range family.Metric {
		matched := 0
		for _, l := range m.GetLabel() {
			if want, ok := expected[l.GetName()]; ok && l.GetValue() == want {
				matched++
			}
		}
		if matched == len(expected) {
			hasMatch = true
			break
		}
	}
	g.Expect(hasMatch).To(BeTrue(), "metric %s should have a series matching labels %v", metricName, expected)
}

func expectMetricHasLabel(g Gomega, families map[string]*dto.MetricFamily, metricName, labelName, labelValue string) {
	GinkgoHelper()
	expectMetricHasLabels(g, families, metricName, map[string]string{labelName: labelValue})
}

func RegisterHostedClusterMetricsTests(getTestCtx internal.TestContextGetter) {
	ValidateMetricsTest(getTestCtx)
	ValidateInstallationMetricsTest(getTestCtx)
	EnsureMetricsForwarderWorkingTest(getTestCtx)
	EnsureNodeTuningOperatorMetricsEndpointTest(getTestCtx)
	EnsureMachineApproverMetricsEndpointTest(getTestCtx)
	EnsureKubeSchedulerMetricsEndpointTest(getTestCtx)
	EnsureCAPIManagerMetricsEndpointTest(getTestCtx)
	ValidateCPOMetricsTest(getTestCtx)
}

func ValidateMetricsTest(getTestCtx internal.TestContextGetter) {
	When("HyperShift operator is running", func() {
		It("should expose expected metrics at the metrics endpoint", func() {
			tc := getTestCtx()
			tc.SkipIfPlatform(hyperv1.NonePlatform)
			hostedCluster, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			mgmtRestConfig, err := e2eutil.GetConfig()
			Expect(err).NotTo(HaveOccurred(), "should be able to load management cluster REST config")

			clientset, err := kubernetes.NewForConfig(mgmtRestConfig)
			Expect(err).NotTo(HaveOccurred(), "should be able to create kubernetes clientset")

			hoNamespace := "hypershift"
			hcName := hostedCluster.Name

			Eventually(func(g Gomega) {
				currentPods := &corev1.PodList{}
				g.Expect(tc.MgmtClient.List(tc.Context, currentPods,
					crclient.InNamespace(hoNamespace),
					crclient.MatchingLabels{"app": "operator"},
				)).To(Succeed(), "should be able to list pods in the hypershift namespace")
				g.Expect(currentPods.Items).NotTo(BeEmpty(), "hypershift-operator pod should exist")

				var runningPodName string
				for _, p := range currentPods.Items {
					if p.Status.Phase == corev1.PodRunning {
						runningPodName = p.Name
						break
					}
				}
				g.Expect(runningPodName).NotTo(BeEmpty(), "a running hypershift-operator pod should exist")

				metrics, err := v2util.GetMetricsFromPod(tc.Context, clientset, mgmtRestConfig, hoNamespace, runningPodName, "operator", 9000)
				g.Expect(err).NotTo(HaveOccurred(), "should be able to fetch metrics from hypershift-operator pod")

				g.Expect(metrics).To(HaveKey("hypershift_operator_info"),
					"metrics should contain hypershift_operator_info")

				for _, metricName := range []string{
					hcmetrics.SilenceAlertsMetricName,
					hcmetrics.LimitedSupportEnabledMetricName,
					hcmetrics.ProxyMetricName,
				} {
					expectMetricHasLabel(g, metrics, metricName, "name", hcName)
				}

				for _, metricName := range []string{
					npmetrics.SizeMetricName,
					npmetrics.AvailableReplicasMetricName,
				} {
					expectMetricHasLabel(g, metrics, metricName, "cluster_name", hcName)
				}

				if hostedCluster.Spec.Platform.Type == hyperv1.AWSPlatform {
					expectMetricHasLabel(g, metrics, hcmetrics.InvalidAwsCredsMetricName, "name", hcName)
				}

				if hostedCluster.Spec.Platform.Type == hyperv1.AzurePlatform && azureutil.IsAroHCP() {
					family, ok := metrics[hcmetrics.HostedClusterManagedAzureInfoMetricName]
					g.Expect(ok).To(BeTrue(), "metric %s should exist on managed Azure",
						hcmetrics.HostedClusterManagedAzureInfoMetricName)
					g.Expect(family.Metric).NotTo(BeEmpty(),
						"metric %s should have at least one time series",
						hcmetrics.HostedClusterManagedAzureInfoMetricName)
				}
			}, 5*time.Minute, 10*time.Second).Should(Succeed())
		})
	})

	When("NodePool vCPU metrics are supported", func() {
		var tc *internal.TestContext
		var workloadType string

		BeforeEach(func() {
			tc = getTestCtx()
			hostedCluster, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "should be able to get the HostedCluster")
			Expect(hostedCluster).NotTo(BeNil(), "HostedCluster %s/%s should exist", tc.ClusterNamespace, tc.ClusterName)
			if hostedCluster.Spec.ClusterID == "" {
				Skip("NodePool vCPU metrics require a HostedCluster with a cluster ID")
			}

			npList := &hyperv1.NodePoolList{}
			Expect(tc.MgmtClient.List(tc.Context, npList, crclient.InNamespace(hostedCluster.Namespace))).To(Succeed(),
				"should be able to list NodePools for HostedCluster %s/%s", hostedCluster.Namespace, hostedCluster.Name)
			for _, np := range npList.Items {
				if np.Spec.ClusterName == hostedCluster.Name && np.Spec.Platform.Type == hyperv1.AWSPlatform {
					workloadType = np.Spec.NodeLabels["node.openshift.io/workload-type"]
					return
				}
			}
			Skip("NodePool vCPU metrics require at least one native AWS NodePool")
		})

		It("should expose NodePool vCPU and node-count metrics with workload_type labels", Label(internal.InformingLabel), func() {
			mgmtRestConfig := tc.MgmtRESTConfig
			Expect(mgmtRestConfig).NotTo(BeNil(), "management cluster REST config should be set on the test context")
			clientset, err := kubernetes.NewForConfig(mgmtRestConfig)
			Expect(err).NotTo(HaveOccurred(), "should be able to create kubernetes clientset")

			const hoNamespace = "hypershift"
			pods := &corev1.PodList{}
			Expect(tc.MgmtClient.List(tc.Context, pods, crclient.InNamespace(hoNamespace),
				crclient.MatchingLabels{"app": "operator"})).To(Succeed(), "should be able to list hypershift-operator pods")
			var runningPodName string
			for _, pod := range pods.Items {
				if pod.Status.Phase == corev1.PodRunning {
					runningPodName = pod.Name
					break
				}
			}
			Expect(runningPodName).NotTo(BeEmpty(), "a running hypershift-operator pod should exist")

			scrapeCtx, cancelScrape := context.WithTimeout(tc.Context, 30*time.Second)
			defer cancelScrape()
			metrics, err := v2util.GetMetricsFromPod(scrapeCtx, clientset, mgmtRestConfig, hoNamespace, runningPodName, "operator", 9000)
			Expect(err).NotTo(HaveOccurred(), "should be able to fetch metrics from hypershift-operator pod")
			for _, metricName := range []string{npmetrics.VCpusCountByNodePoolMetricName, npmetrics.AvailableReplicasMetricName} {
				expectMetricHasLabel(Default, metrics, metricName, "workload_type", workloadType)
			}
		})
	})
}

func ValidateInstallationMetricsTest(getTestCtx internal.TestContextGetter) {
	When("HyperShift operator is running", Label(internal.InformingLabel), func() {
		It("should expose installation diagnostics metrics at the metrics endpoint", func() {
			tc := getTestCtx()
			tc.SkipIfPlatform(hyperv1.NonePlatform)
			hostedCluster, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			Expect(tc.MgmtRESTConfig).NotTo(BeNil(), "management REST config should be set on test context")

			clientset, err := kubernetes.NewForConfig(tc.MgmtRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "should be able to create kubernetes clientset")

			hoNamespace := "hypershift"
			hcName := hostedCluster.Name

			Eventually(func(g Gomega) {
				currentPods := &corev1.PodList{}
				g.Expect(tc.MgmtClient.List(tc.Context, currentPods,
					crclient.InNamespace(hoNamespace),
					crclient.MatchingLabels{"app": "operator"},
				)).To(Succeed(), "should be able to list pods in the hypershift namespace")
				g.Expect(currentPods.Items).NotTo(BeEmpty(), "hypershift-operator pod should exist")

				var runningPodName string
				for _, p := range currentPods.Items {
					if p.Status.Phase == corev1.PodRunning {
						runningPodName = p.Name
						break
					}
				}
				g.Expect(runningPodName).NotTo(BeEmpty(), "a running hypershift-operator pod should exist")

				metrics, err := v2util.GetMetricsFromPod(tc.Context, clientset, tc.MgmtRESTConfig, hoNamespace, runningPodName, "operator", 9000)
				g.Expect(err).NotTo(HaveOccurred(), "should be able to fetch metrics from hypershift-operator pod")

				for _, metricName := range []string{
					hcmetrics.InstallationStageMetricName,
					hcmetrics.InstallationFailureReasonMetricName,
				} {
					expectMetricHasLabels(g, metrics, metricName, map[string]string{
						"namespace": hostedCluster.Namespace,
						"name":      hcName,
					})
				}
			}, 5*time.Minute, 10*time.Second).Should(Succeed())
		})
	})
}

func EnsureMetricsForwarderWorkingTest(getTestCtx internal.TestContextGetter) {
	When("metrics forwarding is enabled", Label("Informing"), func() {
		It("should deploy the metrics pipeline and scrape kube-apiserver metrics end-to-end", func() {
			tc := getTestCtx()
			tc.SkipIfVersionBelow(e2eutil.Version422)
			hostedCluster, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			if hostedCluster.Spec.Monitoring.MetricsForwarding.Mode != hyperv1.MetricsForwardingModeForward {
				Skip("metrics forwarding not enabled on hosted cluster; skipping verification test")
			}

			By("Waiting for management-side metrics deployments")
			Eventually(func(g Gomega) {
				for _, app := range []string{"endpoint-resolver", "metrics-proxy"} {
					podList := &corev1.PodList{}
					g.Expect(tc.MgmtClient.List(tc.Context, podList,
						crclient.InNamespace(tc.ControlPlaneNamespace),
						crclient.MatchingLabels{"app": app},
					)).To(Succeed())
					g.Expect(podList.Items).NotTo(BeEmpty(), "%s pod should exist in the control plane namespace", app)
				}
			}, 5*time.Minute, 10*time.Second).Should(Succeed())

			By("Waiting for hosted cluster metrics-forwarder deployment")
			hcClient, err := tc.GetHostedClusterClient(hostedCluster)
			Expect(err).NotTo(HaveOccurred())
			hcRestConfig, err := tc.GetHostedClusterRESTConfig(hostedCluster)
			Expect(err).NotTo(HaveOccurred())

			hcClientset, err := kubernetes.NewForConfig(hcRestConfig)
			Expect(err).NotTo(HaveOccurred(), "should be able to create hosted cluster kubernetes clientset")

			const monitoringNamespace = "openshift-monitoring"
			Eventually(func(g Gomega) {
				podList := &corev1.PodList{}
				g.Expect(hcClient.List(tc.Context, podList,
					crclient.InNamespace(monitoringNamespace),
					crclient.MatchingLabels{"app": "control-plane-metrics-forwarder"},
				)).To(Succeed())
				g.Expect(podList.Items).NotTo(BeEmpty(), "control-plane-metrics-forwarder pod should exist in hosted cluster")
			}, 5*time.Minute, 10*time.Second).Should(Succeed())

			By("Waiting for Prometheus pod in hosted cluster")
			const promPodName = "prometheus-k8s-0"
			Eventually(func(g Gomega) {
				pod := &corev1.Pod{}
				g.Expect(hcClient.Get(tc.Context, crclient.ObjectKey{
					Namespace: monitoringNamespace,
					Name:      promPodName,
				}, pod)).To(Succeed())
				g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "prometheus pod should be running")
			}, 5*time.Minute, 10*time.Second).Should(Succeed())

			By("Verifying hosted cluster Prometheus is scraping kube-apiserver via the metrics-forwarder")
			Eventually(func(g Gomega) {
				output, err := v2util.RunCommandInPod(tc.Context, hcClientset, hcRestConfig,
					monitoringNamespace, promPodName, "prometheus",
					"curl", "-s", "http://localhost:9090/api/v1/targets")
				g.Expect(err).NotTo(HaveOccurred(), "should be able to query Prometheus targets API")
				g.Expect(output).To(ContainSubstring("control-plane-metrics-forwarder"),
					"Prometheus targets should include the metrics-forwarder scrape pool")
				g.Expect(output).To(ContainSubstring(`"health":"up"`),
					"metrics-forwarder target should be healthy")
			}, 10*time.Minute, 15*time.Second).Should(Succeed())

			By("Querying for actual kube-apiserver metrics scraped via the forwarder")
			Eventually(func(g Gomega) {
				output, err := v2util.RunCommandInPod(tc.Context, hcClientset, hcRestConfig,
					monitoringNamespace, promPodName, "prometheus",
					"curl", "-gs", `http://localhost:9090/api/v1/query?query=apiserver_request_total{job="apiserver"}`)
				g.Expect(err).NotTo(HaveOccurred(), "should be able to query Prometheus for apiserver_request_total")
				g.Expect(output).To(ContainSubstring(`"resultType":"vector"`),
					"Prometheus query should return vector results")
				g.Expect(output).NotTo(ContainSubstring(`"result":[]`),
					"should have apiserver_request_total metrics from kube-apiserver")
			}, 5*time.Minute, 15*time.Second).Should(Succeed())

			if _, disabled := hostedCluster.Annotations[hyperv1.DisableMachineManagement]; !disabled {
				By("Querying for CAPI manager metrics scraped via the forwarder")
				Eventually(func(g Gomega) {
					output, err := v2util.RunCommandInPod(tc.Context, hcClientset, hcRestConfig,
						monitoringNamespace, promPodName, "prometheus",
						"curl", "-gs", `http://localhost:9090/api/v1/query?query=controller_runtime_reconcile_total{job="cluster-api"}`)
					g.Expect(err).NotTo(HaveOccurred(), "should be able to query Prometheus for controller_runtime_reconcile_total")
					g.Expect(output).To(ContainSubstring(`"resultType":"vector"`),
						"Prometheus query should return vector results")
					g.Expect(output).NotTo(ContainSubstring(`"result":[]`),
						"should have controller_runtime_reconcile_total metrics from the CAPI manager")
				}).WithContext(tc.Context).WithTimeout(5 * time.Minute).WithPolling(15 * time.Second).Should(Succeed())
			}
		})
	})
}

func EnsureMachineApproverMetricsEndpointTest(getTestCtx internal.TestContextGetter) {
	When("machine-approver metrics are reconciled", func() {
		var tc *internal.TestContext
		var version semver.Version

		BeforeEach(func() {
			tc = getTestCtx()
			hostedCluster, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to get HostedCluster for machine-approver metrics")
			hcp := &hyperv1.HostedControlPlane{}
			Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{
				Namespace: tc.ControlPlaneNamespace,
				Name:      hostedCluster.Name,
			}, hcp)).To(Succeed(), "failed to get HostedControlPlane %s/%s for machine-approver metrics", tc.ControlPlaneNamespace, hostedCluster.Name)
			if _, disabled := hcp.Annotations[hyperv1.DisableMachineManagement]; disabled {
				Skip("machine management is disabled on this control plane")
			}
			if _, disabled := hcp.Annotations[hyperv1.DisableMonitoringServices]; disabled {
				Skip("monitoring services are disabled on this control plane")
			}
			Expect(hostedCluster.Status.Version).NotTo(BeNil(), "HostedCluster %s/%s needs a control-plane payload version", hostedCluster.Namespace, hostedCluster.Name)
			version, err = semver.Parse(hostedCluster.Status.Version.Desired.Version)
			Expect(err).NotTo(HaveOccurred(), "failed to parse control-plane payload version for HostedCluster %s/%s", hostedCluster.Namespace, hostedCluster.Name)
		})

		It("should not expose machine-approver metrics before 5.2", Label(internal.InformingLabel), func() {
			if !version.LT(semver.MustParse("5.2.0")) {
				Skip("machine-approver metrics version gate applies to pre-5.2 control planes")
			}
			serviceKey := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "machine-approver"}
			monitorKey := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "cluster-machine-approver"}
			err := tc.MgmtClient.Get(tc.Context, serviceKey, &corev1.Service{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "machine-approver Service %s should be absent before 5.2: %v", serviceKey, err)
			err = tc.MgmtClient.Get(tc.Context, monitorKey, &monitoringv1.ServiceMonitor{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "cluster-machine-approver ServiceMonitor %s should be absent before 5.2: %v", monitorKey, err)
		})

		It("should configure the machine-approver HTTPS Service and ServiceMonitor on 5.2+", Label(internal.InformingLabel), func() {
			if version.LT(semver.MustParse("5.2.0")) {
				Skip("machine-approver metrics require a 5.2+ control plane")
			}
			serviceKey := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "machine-approver"}
			monitorKey := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "cluster-machine-approver"}
			service := &corev1.Service{}
			Expect(tc.MgmtClient.Get(tc.Context, serviceKey, service)).To(Succeed(), "failed to get machine-approver Service %s", serviceKey)
			Expect(service.Spec.Selector).To(HaveKeyWithValue("app", "machine-approver"), "machine-approver Service must select machine-approver pods")
			Expect(service.Labels).To(HaveKeyWithValue("app", "machine-approver"), "machine-approver Service must have the machine-approver app label")
			Expect(service.Spec.Ports).To(HaveLen(1), "machine-approver Service must expose one HTTPS metrics port")
			Expect(service.Spec.Ports[0].Name).To(Equal("https"), "machine-approver Service port must be named https")
			Expect(service.Spec.Ports[0].TargetPort.StrVal).To(Equal("https"), "machine-approver Service must target the named pod port")

			monitor := &monitoringv1.ServiceMonitor{}
			Expect(tc.MgmtClient.Get(tc.Context, monitorKey, monitor)).To(Succeed(), "failed to get cluster-machine-approver ServiceMonitor %s", monitorKey)
			Expect(monitor.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app", service.Labels["app"]), "cluster-machine-approver ServiceMonitor must select the metrics Service")
			Expect(monitor.Spec.NamespaceSelector.MatchNames).To(ContainElement(tc.ControlPlaneNamespace), "cluster-machine-approver ServiceMonitor must select the control-plane namespace")
			Expect(monitor.Spec.Endpoints).To(HaveLen(1), "cluster-machine-approver ServiceMonitor must have one HTTPS endpoint")
			endpoint := monitor.Spec.Endpoints[0]
			Expect(endpoint.Port).To(Equal(service.Spec.Ports[0].Name), "cluster-machine-approver ServiceMonitor endpoint must target the Service port")
			Expect(endpoint.Scheme).NotTo(BeNil(), "cluster-machine-approver ServiceMonitor endpoint must specify an HTTPS scheme")
			Expect(string(*endpoint.Scheme)).To(Equal("https"), "cluster-machine-approver ServiceMonitor endpoint scheme must be HTTPS")
			Expect(endpoint.TLSConfig).NotTo(BeNil(), "cluster-machine-approver ServiceMonitor endpoint must configure TLS")
			Expect(endpoint.TLSConfig.ServerName).NotTo(BeNil(), "cluster-machine-approver ServiceMonitor TLS must specify a server name")
			Expect(*endpoint.TLSConfig.ServerName).To(Equal(service.Name+"."+tc.ControlPlaneNamespace+".svc"), "cluster-machine-approver ServiceMonitor TLS server name must match the Service DNS name")
			Expect(endpoint.TLSConfig.CA.ConfigMap).NotTo(BeNil(), "cluster-machine-approver ServiceMonitor TLS must use a root CA ConfigMap")
			Expect(endpoint.TLSConfig.CA.ConfigMap.Name).To(Equal("root-ca"), "cluster-machine-approver ServiceMonitor TLS CA must use root-ca")
			Expect(endpoint.TLSConfig.CA.ConfigMap.Key).To(Equal("ca.crt"), "cluster-machine-approver ServiceMonitor TLS CA must use ca.crt")
			Expect(endpoint.TLSConfig.Cert.Secret).NotTo(BeNil(), "cluster-machine-approver ServiceMonitor TLS must use a client certificate Secret")
			Expect(endpoint.TLSConfig.Cert.Secret.Name).To(Equal("metrics-client"), "cluster-machine-approver ServiceMonitor TLS client certificate must use metrics-client")
			Expect(endpoint.TLSConfig.Cert.Secret.Key).To(Equal("tls.crt"), "cluster-machine-approver ServiceMonitor TLS client certificate must use tls.crt")
			Expect(endpoint.TLSConfig.KeySecret).NotTo(BeNil(), "cluster-machine-approver ServiceMonitor TLS must use a client key Secret")
			Expect(endpoint.TLSConfig.KeySecret.Name).To(Equal("metrics-client"), "cluster-machine-approver ServiceMonitor TLS client key must use metrics-client")
			Expect(endpoint.TLSConfig.KeySecret.Key).To(Equal("tls.key"), "cluster-machine-approver ServiceMonitor TLS client key must use tls.key")

			deployment := &appsv1.Deployment{}
			Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "machine-approver"}, deployment)).To(Succeed(), "failed to get machine-approver Deployment %s", serviceKey)
			var podPort int32
			for _, container := range deployment.Spec.Template.Spec.Containers {
				if container.Name == "machine-approver" {
					for _, port := range container.Ports {
						if port.Name == service.Spec.Ports[0].TargetPort.StrVal {
							podPort = port.ContainerPort
						}
					}
				}
			}
			Expect(podPort).To(Equal(int32(9192)), "machine-approver Deployment must serve the Service's named HTTPS metrics port")
		})

		It("should scrape machine-approver CSR metrics over authenticated HTTPS on 5.2+", Label(internal.InformingLabel), func() {
			if version.LT(semver.MustParse("5.2.0")) {
				Skip("machine-approver metrics require a 5.2+ control plane")
			}
			monitorKey := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "cluster-machine-approver"}
			monitor := &monitoringv1.ServiceMonitor{}
			Expect(tc.MgmtClient.Get(tc.Context, monitorKey, monitor)).To(Succeed(), "failed to get cluster-machine-approver ServiceMonitor %s for the scrape", monitorKey)
			Expect(monitor.Spec.Endpoints).To(HaveLen(1), "cluster-machine-approver ServiceMonitor must have one endpoint for the scrape")
			endpoint := monitor.Spec.Endpoints[0]
			Expect(endpoint.TLSConfig).NotTo(BeNil(), "cluster-machine-approver ServiceMonitor must configure TLS for the scrape")
			Expect(endpoint.TLSConfig.ServerName).NotTo(BeNil(), "cluster-machine-approver ServiceMonitor TLS must specify a server name for the scrape")
			output, err := fetchMetricsViaPortForward(tc.Context, tc.MgmtClient, tc.ControlPlaneNamespace,
				"machine-approver", 9192, "/metrics", *endpoint.TLSConfig.ServerName)
			Expect(err).NotTo(HaveOccurred(), "failed to scrape machine-approver metrics over authenticated HTTPS")
			Expect(output).To(ContainSubstring("mapi_current_pending_csr"), "machine-approver HTTPS scrape must expose the current pending CSR metric")
			Expect(output).To(ContainSubstring("mapi_max_pending_csr"), "machine-approver HTTPS scrape must expose the maximum pending CSR metric")
		})
	})
}

func EnsureNodeTuningOperatorMetricsEndpointTest(getTestCtx internal.TestContextGetter) {
	When("cluster has worker nodes", func() {
		It("should have a functional node-tuning-operator metrics endpoint", func() {
			tc := getTestCtx()
			tc.SkipIfVersionBelow(e2eutil.Version422)

			svc := &corev1.Service{}
			err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{
				Name:      "node-tuning-operator",
				Namespace: tc.ControlPlaneNamespace,
			}, svc)
			if apierrors.IsNotFound(err) {
				Skip("node-tuning-operator service not found in control plane namespace, assuming no workers")
			}
			Expect(err).NotTo(HaveOccurred(), "failed to get node-tuning-operator service")

			Expect(svc.Spec.Ports).NotTo(BeEmpty(), "node-tuning-operator service should have at least one port")

			hasMetricsPort := false
			for _, port := range svc.Spec.Ports {
				if port.Name == "metrics" || port.Port == 60000 {
					hasMetricsPort = true
					break
				}
			}
			Expect(hasMetricsPort).To(BeTrue(), "node-tuning-operator service should expose a metrics port (named 'metrics' or on port 60000)")

			By("Validating ServiceMonitor exists with metrics endpoint")
			serviceMonitor := &monitoringv1.ServiceMonitor{}
			Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{
				Name:      "node-tuning-operator",
				Namespace: tc.ControlPlaneNamespace,
			}, serviceMonitor)).To(Succeed(), "node-tuning-operator ServiceMonitor should exist")

			var targetPort string
			scheme := "https"
			for _, endpoint := range serviceMonitor.Spec.Endpoints {
				if endpoint.Path == "/metrics" {
					targetPort = endpoint.Port
					if targetPort == "" && endpoint.TargetPort != nil {
						targetPort = endpoint.TargetPort.String()
					}
					if endpoint.Scheme != nil {
						scheme = string(*endpoint.Scheme)
					}
					break
				}
			}
			Expect(targetPort).NotTo(BeEmpty(), "ServiceMonitor should have a /metrics endpoint with a target port")

			By("Verifying the HTTPS metrics endpoint returns Prometheus data")
			mgmtRestConfig, err := e2eutil.GetConfig()
			Expect(err).NotTo(HaveOccurred(), "should be able to load management cluster REST config")
			clientset, err := kubernetes.NewForConfig(mgmtRestConfig)
			Expect(err).NotTo(HaveOccurred(), "should be able to create kubernetes clientset")

			httpsServiceURL := fmt.Sprintf("%s://node-tuning-operator.%s.svc.cluster.local:%s/metrics", scheme, tc.ControlPlaneNamespace, targetPort)
			Eventually(func(g Gomega) {
				ntoPods := &corev1.PodList{}
				g.Expect(tc.MgmtClient.List(tc.Context, ntoPods,
					crclient.InNamespace(tc.ControlPlaneNamespace),
					crclient.MatchingLabels{"app": "cluster-node-tuning-operator"},
				)).To(Succeed())
				g.Expect(ntoPods.Items).NotTo(BeEmpty(), "cluster-node-tuning-operator pod should exist")

				var runningPodName string
				for _, p := range ntoPods.Items {
					if p.Status.Phase == corev1.PodRunning {
						runningPodName = p.Name
						break
					}
				}
				g.Expect(runningPodName).NotTo(BeEmpty(), "a running cluster-node-tuning-operator pod should exist")

				output, err := v2util.RunCommandInPod(tc.Context, clientset, mgmtRestConfig,
					tc.ControlPlaneNamespace, runningPodName, "cluster-node-tuning-operator",
					"curl", "-s", "-f", "--max-time", "10",
					"--cacert", "/etc/secrets/ca.crt",
					"--cert", "/tmp/metrics-client-ca/tls.crt",
					"--key", "/tmp/metrics-client-ca/tls.key",
					httpsServiceURL)
				g.Expect(err).NotTo(HaveOccurred(), "should be able to curl NTO metrics endpoint at %s", httpsServiceURL)
				g.Expect(output).NotTo(BeEmpty(), "metrics response should not be empty")
				g.Expect(output).To(ContainSubstring("# HELP"),
					"metrics response should contain Prometheus format data")
			}, 3*time.Minute, 10*time.Second).Should(Succeed())
		})
	})
}

func EnsureKubeSchedulerMetricsEndpointTest(getTestCtx internal.TestContextGetter) {
	When("kube-scheduler is running", func() {
		It("should have functional kube-scheduler metrics endpoints", func() {
			tc := getTestCtx()
			tc.SkipIfVersionBelow(e2eutil.Version423)

			// 1. Validate Service exists and has the "client" port
			svc := &corev1.Service{}
			err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{
				Name:      "kube-scheduler",
				Namespace: tc.ControlPlaneNamespace,
			}, svc)
			Expect(err).NotTo(HaveOccurred(), "failed to get kube-scheduler service")
			Expect(svc.Spec.Ports).NotTo(BeEmpty(), "kube-scheduler service should have at least one port")

			var metricsPortNum int32
			hasClientPort := false
			for _, port := range svc.Spec.Ports {
				if port.Name == "client" || port.Port == 10259 {
					hasClientPort = true
					metricsPortNum = port.Port
					break
				}
			}
			Expect(hasClientPort).To(BeTrue(),
				"kube-scheduler service should expose a port named 'client' or on port 10259")

			// 2. Validate ServiceMonitor exists with both endpoints
			By("Validating ServiceMonitor exists with /metrics and /metrics/resources endpoints")
			serviceMonitor := &monitoringv1.ServiceMonitor{}
			Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{
				Name:      "kube-scheduler",
				Namespace: tc.ControlPlaneNamespace,
			}, serviceMonitor)).To(Succeed(), "kube-scheduler ServiceMonitor should exist")

			foundDefaultMetrics := false
			foundResourceMetrics := false
			for _, ep := range serviceMonitor.Spec.Endpoints {
				if ep.Path == "" || ep.Path == "/metrics" {
					foundDefaultMetrics = true
				}
				if ep.Path == "/metrics/resources" {
					foundResourceMetrics = true
				}
			}
			Expect(foundDefaultMetrics).To(BeTrue(),
				"ServiceMonitor should have a /metrics endpoint")
			Expect(foundResourceMetrics).To(BeTrue(),
				"ServiceMonitor should have a /metrics/resources endpoint")

			// 3. Functional test - port-forward to the kube-scheduler pod and fetch metrics
			// using TLS certificates from the k8s API.
			By("Verifying the HTTPS metrics endpoints return Prometheus data")
			for _, metricsPath := range []string{"/metrics", "/metrics/resources"} {
				By(fmt.Sprintf("Testing kube-scheduler %s endpoint via port-forward", metricsPath))
				Eventually(func(g Gomega) {
					output, err := fetchMetricsViaPortForward(tc.Context, tc.MgmtClient,
						tc.ControlPlaneNamespace, "kube-scheduler", metricsPortNum, metricsPath, "kube-scheduler")
					g.Expect(err).NotTo(HaveOccurred(),
						"should be able to fetch kube-scheduler metrics at %s", metricsPath)
					g.Expect(output).NotTo(BeEmpty(),
						"metrics response should not be empty")
					g.Expect(output).To(ContainSubstring("# HELP"),
						"metrics response should contain Prometheus format data")
				}, 3*time.Minute, 10*time.Second).Should(Succeed())
			}
		})
	})
}

// EnsureCAPIManagerMetricsEndpointTest scrapes CAPI manager metrics over TLS with the PodMonitor's client certificate.
func EnsureCAPIManagerMetricsEndpointTest(getTestCtx internal.TestContextGetter) {
	When("machine management is enabled", func() {
		It("should serve CAPI manager metrics over TLS", Label(internal.InformingLabel), func() {
			tc := getTestCtx()
			hostedCluster, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to get HostedCluster")
			if _, disabled := hostedCluster.Annotations[hyperv1.DisableMachineManagement]; disabled {
				Skip("machine management is disabled on the hosted cluster")
			}

			By("Validating the cluster-api PodMonitor scrapes over HTTPS with the metrics-client certificate")
			podMonitor := &monitoringv1.PodMonitor{}
			Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{
				Name:      "cluster-api",
				Namespace: tc.ControlPlaneNamespace,
			}, podMonitor)).To(Succeed(), "cluster-api PodMonitor should exist")
			Expect(podMonitor.Spec.PodMetricsEndpoints).To(HaveLen(1), "cluster-api PodMonitor should have exactly one metrics endpoint")
			endpoint := podMonitor.Spec.PodMetricsEndpoints[0]
			Expect(endpoint.Port).To(HaveValue(Not(BeEmpty())), "cluster-api PodMonitor should select a named port")
			Expect(endpoint.Scheme).To(HaveValue(Equal(monitoringv1.Scheme("https"))), "cluster-api PodMonitor should scrape over HTTPS")
			Expect(endpoint.TLSConfig).NotTo(BeNil(), "cluster-api PodMonitor should have a TLS config")
			Expect(endpoint.TLSConfig.Cert.Secret).NotTo(BeNil(), "cluster-api PodMonitor should present a client certificate")
			Expect(endpoint.TLSConfig.Cert.Secret.Name).To(Equal("metrics-client"), "cluster-api PodMonitor should present the metrics-client certificate")
			Expect(endpoint.TLSConfig.ServerName).NotTo(BeNil(), "cluster-api PodMonitor should verify the server name")

			deployment := &appsv1.Deployment{}
			Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(podMonitor), deployment)).To(Succeed(), "cluster-api Deployment should exist")
			proxy := podspec.FindContainer("kube-rbac-proxy", deployment.Spec.Template.Spec.Containers)
			Expect(proxy).NotTo(BeNil(), "cluster-api Deployment should have a metrics proxy")
			portIndex := slices.IndexFunc(proxy.Ports, func(port corev1.ContainerPort) bool {
				return port.Name == *endpoint.Port
			})
			Expect(portIndex).To(BeNumerically(">=", 0), "metrics proxy should expose the PodMonitor port %q", *endpoint.Port)

			By("Verifying the HTTPS metrics endpoint returns CAPI manager metrics")
			output, err := fetchMetricsViaPortForward(tc.Context, tc.MgmtClient,
				tc.ControlPlaneNamespace, "cluster-api", proxy.Ports[portIndex].ContainerPort, endpoint.Path, *endpoint.TLSConfig.ServerName)
			Expect(err).NotTo(HaveOccurred(), "should be able to fetch CAPI manager metrics")
			Expect(output).To(ContainSubstring("controller_runtime_reconcile_total"),
				"metrics response should contain controller-runtime metrics from the CAPI manager")
		})
	})
}

func ValidateCPOMetricsTest(getTestCtx internal.TestContextGetter) {
	When("KAS health metrics are exposed", func() {
		var tc *internal.TestContext

		BeforeEach(func() {
			tc = getTestCtx()
			tc.SkipIfPlatform(hyperv1.NonePlatform)
			tc.SkipIfVersionBelow(e2eutil.Version51)
		})

		It("should contain availability and latency data from CPO", func() {
			kasMetricNames := []string{
				kasmetrics.KASAvailableMetricName,
				kasmetrics.KASRequestDurationMetricName,
			}

			mgmtRestConfig, err := e2eutil.GetConfig()
			Expect(err).NotTo(HaveOccurred(), "should be able to load management cluster REST config")
			clientset, err := kubernetes.NewForConfig(mgmtRestConfig)
			Expect(err).NotTo(HaveOccurred(), "should be able to create kubernetes clientset")

			Eventually(func(g Gomega) {
				cpoPods := &corev1.PodList{}
				g.Expect(tc.MgmtClient.List(tc.Context, cpoPods,
					crclient.InNamespace(tc.ControlPlaneNamespace),
					crclient.MatchingLabels{"app": "control-plane-operator"},
				)).To(Succeed(), "should be able to list control-plane-operator pods")
				g.Expect(cpoPods.Items).NotTo(BeEmpty(), "control-plane-operator pod should exist")

				var runningPodName string
				for _, p := range cpoPods.Items {
					if p.Status.Phase == corev1.PodRunning {
						runningPodName = p.Name
						break
					}
				}
				g.Expect(runningPodName).NotTo(BeEmpty(), "a running control-plane-operator pod should exist")

				mf, err := v2util.GetMetricsFromPod(tc.Context, clientset, mgmtRestConfig, tc.ControlPlaneNamespace, runningPodName, "control-plane-operator", 8080)
				g.Expect(err).NotTo(HaveOccurred(), "should be able to get CPO metrics")
				for _, metricName := range kasMetricNames {
					family, ok := mf[metricName]
					g.Expect(ok).To(BeTrue(), "metric %s should be present in CPO metrics", metricName)
					g.Expect(family.Metric).NotTo(BeEmpty(), "metric %s should have at least one data point", metricName)
				}
			}, 5*time.Minute, 10*time.Second).Should(Succeed())
		})
	})
}

// fetchMetricsViaPortForward port-forwards to a running control plane pod selected by
// the "app=<componentLabel>" label in hcpNamespace and issues an mTLS GET against
// metricsPath on podPort. It authenticates with the "metrics-client" secret and trusts
// the "root-ca" ConfigMap, both read from hcpNamespace, and validates the server
// certificate against tlsServerName. It returns the response body on HTTP 200.
//
// It returns an error (rather than failing the test) so callers can retry inside
// Eventually(). Errors are returned when no running pod is found, the TLS material
// cannot be loaded, the port-forward cannot be established, or the endpoint returns a
// non-200 status.
func fetchMetricsViaPortForward(ctx context.Context, mgmtClient crclient.Client, hcpNamespace, componentLabel string, podPort int32, metricsPath, tlsServerName string) (string, error) {
	podList := &corev1.PodList{}
	if err := mgmtClient.List(ctx, podList, crclient.InNamespace(hcpNamespace), crclient.MatchingLabels{"app": componentLabel}); err != nil {
		return "", fmt.Errorf("failed to list %s pods: %w", componentLabel, err)
	}
	var runningPod *corev1.Pod
	for i := range podList.Items {
		if podList.Items[i].Status.Phase == corev1.PodRunning {
			runningPod = &podList.Items[i]
			break
		}
	}
	if runningPod == nil {
		return "", fmt.Errorf("no running %s pod found in namespace %s", componentLabel, hcpNamespace)
	}

	rootCA := &corev1.ConfigMap{}
	if err := mgmtClient.Get(ctx, crclient.ObjectKey{Namespace: hcpNamespace, Name: "root-ca"}, rootCA); err != nil {
		return "", fmt.Errorf("failed to get root-ca ConfigMap: %w", err)
	}
	certPool := x509.NewCertPool()
	if !certPool.AppendCertsFromPEM([]byte(rootCA.Data["ca.crt"])) {
		return "", fmt.Errorf("failed to parse root-ca certificate")
	}

	metricsClientSecret := &corev1.Secret{}
	if err := mgmtClient.Get(ctx, crclient.ObjectKey{Namespace: hcpNamespace, Name: "metrics-client"}, metricsClientSecret); err != nil {
		return "", fmt.Errorf("failed to get metrics-client secret: %w", err)
	}
	clientCert, err := tls.X509KeyPair(metricsClientSecret.Data["tls.crt"], metricsClientSecret.Data["tls.key"])
	if err != nil {
		return "", fmt.Errorf("failed to parse metrics-client certificate: %w", err)
	}

	restConfig, err := e2eutil.GetConfig()
	if err != nil {
		return "", fmt.Errorf("failed to get rest config: %w", err)
	}
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return "", fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "localhost:0")
	if err != nil {
		return "", fmt.Errorf("failed to allocate local port: %w", err)
	}
	localPort := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	stopChan := make(chan struct{})
	defer close(stopChan)
	fwd := &supportforwarder.PortForwarder{
		Namespace: hcpNamespace,
		PodName:   runningPod.Name,
		Client:    kubeClient,
		Config:    restConfig,
		Out:       io.Discard,
		ErrOut:    io.Discard,
	}
	if err := fwd.ForwardPorts([]string{fmt.Sprintf("%d:%d", localPort, podPort)}, stopChan); err != nil {
		return "", fmt.Errorf("failed to start port-forward: %w", err)
	}

	httpClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      certPool,
				Certificates: []tls.Certificate{clientCert},
				ServerName:   tlsServerName,
				MinVersion:   tls.VersionTLS12,
			},
		},
		Timeout: 10 * time.Second,
	}

	url := fmt.Sprintf("https://localhost:%d%s", localPort, metricsPath)
	metricsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request for %s: %w", url, err)
	}
	resp, err := httpClient.Do(metricsReq)
	if err != nil {
		return "", fmt.Errorf("failed to GET %s: %w", url, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status %d from %s: %s", resp.StatusCode, url, string(body))
	}

	return string(body), nil
}

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:Metrics] Hosted Cluster Metrics", Label("hosted-cluster-metrics"), func() {
	var testCtx *internal.TestContext

	BeforeEach(func() {
		testCtx = internal.GetTestContext()
		Expect(testCtx).NotTo(BeNil(), "test context should be set up in BeforeSuite")
	})

	RegisterHostedClusterMetricsTests(func() *internal.TestContext { return testCtx })
})
