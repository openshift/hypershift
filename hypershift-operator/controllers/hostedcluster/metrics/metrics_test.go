package metrics

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/proxy"
	hcmetrics "github.com/openshift/hypershift/pkg/metrics/hostedcluster"
	"github.com/openshift/hypershift/support/api"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

var (
	now = time.Now().Truncate(time.Second)

	ignoreUnexportedDto = cmpopts.IgnoreUnexported(dto.MetricFamily{}, dto.Metric{}, dto.LabelPair{}, dto.Gauge{})
)

func createMetricValue(metricName, metricDesc string, value float64) *dto.MetricFamily {
	return &dto.MetricFamily{
		Name: ptr.To(metricName),
		Help: ptr.To(metricDesc),
		Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
		Metric: []*dto.Metric{{
			Label: []*dto.LabelPair{
				{
					Name: ptr.To("_id"), Value: ptr.To("id"),
				},
				{
					Name: ptr.To("name"), Value: ptr.To("hc"),
				},
				{
					Name: ptr.To("namespace"), Value: ptr.To("any"),
				},
			},
			Gauge: &dto.Gauge{Value: ptr.To[float64](value)},
		}},
	}
}

func findMetricValue(allMetricsValues *[]*dto.MetricFamily, metricName string) *dto.MetricFamily {
	if allMetricsValues != nil {
		for _, timeSeries := range *allMetricsValues {
			if timeSeries != nil && timeSeries.Name != nil && *timeSeries.Name == metricName {
				return timeSeries
			}
		}
	}

	return nil
}

func checkMetric(t *testing.T, client client.Client, clock clock.Clock, metricName string, expectedMetricValue *dto.MetricFamily) {
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(createHostedClustersMetricsCollector(client, clock))

	result, err := reg.Gather()
	if err != nil {
		t.Fatalf("gathering metrics failed: %v", err)
	}

	if diff := cmp.Diff(findMetricValue(&result, metricName), expectedMetricValue, ignoreUnexportedDto); diff != "" {
		t.Errorf("result differs from actual: %s", diff)
	}
}

func TestReportWaitingInitialAvailabilityDuration(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.WaitingInitialAvailabilityDurationMetricName,
			waitingInitialAvailabilityDurationMetricHelp,
			expectedValue)
	}

	testCases := []struct {
		name        string
		timestamp   time.Time
		annotations map[string]string
		expected    *dto.MetricFamily
	}{
		{
			name:      "When cluster is just created, it should report metric value 0",
			timestamp: now,
			expected:  wrapExpectedValueAsMetric(0),
		},
		{
			name:      "When annotation is not set, it should report elapsed time since cluster creation",
			timestamp: now.Add(5 * time.Minute),
			expected:  wrapExpectedValueAsMetric(300),
		},
		{
			name:      "When annotation is set it should not report the metric",
			timestamp: now.Add(5 * time.Minute),
			annotations: map[string]string{
				HasBeenAvailableAnnotation: "true",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			annotations := map[string]string{
				"some.key": "some.value", // We have to make sure that the map is not empty... or the map unserialized by the fake client will be the nil map which cannot be modified.
			}

			for key, value := range tc.annotations {
				annotations[key] = value
			}

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: now},
					Annotations:       annotations,
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.WaitingInitialAvailabilityDurationMetricName, tc.expected)
		})
	}
}

func TestReportInitialRollingOutDuration(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.InitialRollingOutDurationMetricName,
			initialRollingOutDurationMetricHelp,
			expectedValue)
	}

	testCases := []struct {
		name          string
		timestamp     time.Time
		updateHistory []configv1.UpdateHistory
		expected      *dto.MetricFamily
	}{
		{
			name:      "When cluster is just created, it should report metric value 0",
			timestamp: now,
			expected:  wrapExpectedValueAsMetric(0),
		},
		{
			name:      "When cluster is not yet provisioned, it should report elapsed time since creation",
			timestamp: now.Add(30 * time.Minute),
			updateHistory: []configv1.UpdateHistory{{
				StartedTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				Version:     "1.0",
			}},
			expected: wrapExpectedValueAsMetric(1800),
		},
		{
			name:      "When cluster is provisioned it should not report the metric",
			timestamp: now.Add(30 * time.Minute),
			updateHistory: []configv1.UpdateHistory{{
				StartedTime:    metav1.Time{Time: now.Add(5 * time.Minute)},
				CompletionTime: &metav1.Time{Time: now.Add(30 * time.Minute)},
				Version:        "1.0",
			}},
		},
		{
			name:      "When cluster is upgrading it should not report the metric",
			timestamp: now.Add(5*time.Hour + 30*time.Minute),
			updateHistory: []configv1.UpdateHistory{
				{
					StartedTime:    metav1.Time{Time: now.Add(5 * time.Minute)},
					CompletionTime: &metav1.Time{Time: now.Add(1 * time.Hour)},
					Version:        "1.0",
				},
				{
					StartedTime: metav1.Time{Time: now.Add(5 * time.Hour)},
					Version:     "1.1",
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: now},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						History: tc.updateHistory,
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.InitialRollingOutDurationMetricName,
				tc.expected)
		})
	}
}

func TestReportUpgradingDuration(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64, previousVersion, newVersion string) *dto.MetricFamily {
		return &dto.MetricFamily{
			Name: ptr.To(hcmetrics.UpgradingDurationMetricName),
			Help: ptr.To(upgradingDurationMetricHelp),
			Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
			Metric: []*dto.Metric{{
				Label: []*dto.LabelPair{
					{
						Name: ptr.To("_id"), Value: ptr.To("id"),
					},
					{
						Name: ptr.To("name"), Value: ptr.To("hc"),
					},
					{
						Name: ptr.To("namespace"), Value: ptr.To("any"),
					},
					{
						Name: ptr.To("new_version"), Value: ptr.To(newVersion),
					},
					{
						Name: ptr.To("previous_version"), Value: ptr.To(previousVersion),
					},
				},
				Gauge: &dto.Gauge{Value: ptr.To[float64](expectedValue)},
			}},
		}
	}

	testCases := []struct {
		name          string
		timestamp     time.Time
		updateHistory []configv1.UpdateHistory
		expected      *dto.MetricFamily
	}{
		{
			name:      "When cluster is just created it should not report the metric",
			timestamp: now,
		},
		{
			name:      "When cluster is not yet provisioned it should not report the metric",
			timestamp: now.Add(30 * time.Minute),
			updateHistory: []configv1.UpdateHistory{{
				StartedTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				Version:     "1.0",
			}},
		},
		{
			name:      "When cluster is provisioned it should not report the metric",
			timestamp: now.Add(30 * time.Minute),
			updateHistory: []configv1.UpdateHistory{{
				StartedTime:    metav1.Time{Time: now.Add(5 * time.Minute)},
				CompletionTime: &metav1.Time{Time: now.Add(30 * time.Minute)},
				Version:        "1.0",
			}},
		},
		{
			name:      "When cluster is upgrading, it should report the time since the upgrade began",
			timestamp: now.Add(5*time.Hour + 30*time.Minute),
			updateHistory: []configv1.UpdateHistory{
				{
					StartedTime:    metav1.Time{Time: now.Add(5 * time.Minute)},
					CompletionTime: &metav1.Time{Time: now.Add(1 * time.Hour)},
					Version:        "1.0",
				},
				{
					StartedTime: metav1.Time{Time: now.Add(5 * time.Hour)},
					Version:     "1.1",
				},
			},
			expected: wrapExpectedValueAsMetric(1800, "1.0", "1.1"),
		},
		{
			name:      "When cluster has upgraded it should not report the metric",
			timestamp: now.Add(5*time.Hour + 30*time.Minute),
			updateHistory: []configv1.UpdateHistory{
				{
					StartedTime:    metav1.Time{Time: now.Add(5 * time.Minute)},
					CompletionTime: &metav1.Time{Time: now.Add(1 * time.Hour)},
					Version:        "1.0",
				},
				{
					StartedTime:    metav1.Time{Time: now.Add(5 * time.Hour)},
					CompletionTime: &metav1.Time{Time: now.Add(5*time.Hour + 30*time.Minute)},
					Version:        "1.1",
				},
			},
		},
		{
			name:      "When cluster is upgrading again, it should report the time since the upgrade began",
			timestamp: now.Add(12*time.Hour + 20*time.Minute),
			updateHistory: []configv1.UpdateHistory{
				{
					StartedTime:    metav1.Time{Time: now.Add(5 * time.Minute)},
					CompletionTime: &metav1.Time{Time: now.Add(1 * time.Hour)},
					Version:        "1.0",
				},
				{
					StartedTime:    metav1.Time{Time: now.Add(5 * time.Hour)},
					CompletionTime: &metav1.Time{Time: now.Add(5*time.Hour + 30*time.Minute)},
					Version:        "1.1",
				},
				{
					StartedTime: metav1.Time{Time: now.Add(12 * time.Hour)},
					Version:     "1.2",
				},
			},
			expected: wrapExpectedValueAsMetric(1200, "1.1", "1.2"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: now},
				},
				Status: hyperv1.HostedClusterStatus{
					Version: &hyperv1.ClusterVersionStatus{
						History: tc.updateHistory,
					},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.UpgradingDurationMetricName,
				tc.expected)
		})
	}
}

func TestReportLimitedSuportEnabled(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.LimitedSupportEnabledMetricName,
			limitedSupportEnabledMetricHelp,
			expectedValue)
	}

	testCases := []struct {
		name     string
		labels   map[string]string
		expected *dto.MetricFamily
	}{
		{
			name:     "When limited support label is set to true, it should report metric as one",
			labels:   map[string]string{hyperv1.LimitedSupportLabel: "true"},
			expected: wrapExpectedValueAsMetric(1),
		},
		{
			name:     "When limited support label is set to false, it should report metric as zero",
			labels:   map[string]string{hyperv1.LimitedSupportLabel: "false"},
			expected: wrapExpectedValueAsMetric(0),
		},
		{
			name:     "When limited support label is set to anything unsupported, it should report metric as zero",
			labels:   map[string]string{hyperv1.LimitedSupportLabel: "foo"},
			expected: wrapExpectedValueAsMetric(0),
		},
		{
			name:     "When limited support label is not set, it should report metric as zero",
			labels:   map[string]string{},
			expected: wrapExpectedValueAsMetric(0),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					Labels:            tc.labels,
					CreationTimestamp: metav1.Time{Time: time.Time{}.Add(time.Hour)},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clock.RealClock{},
				hcmetrics.LimitedSupportEnabledMetricName,
				tc.expected)
		})
	}
}

func TestReportSilenceAlerts(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.SilenceAlertsMetricName,
			silenceAlertsMetricHelp,
			expectedValue)
	}

	testCases := []struct {
		name     string
		labels   map[string]string
		expected *dto.MetricFamily
	}{
		{
			name:     "When silenced alerts label is set, it should report metric as one",
			labels:   map[string]string{hyperv1.SilenceClusterAlertsLabel: "true"},
			expected: wrapExpectedValueAsMetric(1),
		},
		{
			name:     "When silenced alerts label is not set, it should report metric as zero",
			labels:   map[string]string{},
			expected: wrapExpectedValueAsMetric(0),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					Labels:            tc.labels,
					CreationTimestamp: metav1.Time{Time: time.Time{}.Add(time.Hour)},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clock.RealClock{},
				hcmetrics.SilenceAlertsMetricName,
				tc.expected)
		})
	}
}

func TestReportProxy(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		var labelValue string

		if expectedValue != 0.0 {
			labelValue = "1"
		}

		return &dto.MetricFamily{
			Name: ptr.To(hcmetrics.ProxyMetricName),
			Help: ptr.To(proxyMetricHelp),
			Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
			Metric: []*dto.Metric{{
				Label: []*dto.LabelPair{
					{
						Name: ptr.To("_id"), Value: ptr.To("id"),
					},
					{
						Name: ptr.To("name"), Value: ptr.To("hc"),
					},
					{
						Name: ptr.To("namespace"), Value: ptr.To("any"),
					},
					{
						Name: ptr.To("proxy_http"), Value: ptr.To(labelValue),
					},
					{
						Name: ptr.To("proxy_https"), Value: ptr.To(labelValue),
					},
					{
						Name: ptr.To("proxy_trusted_ca"), Value: ptr.To(labelValue),
					},
				},
				Gauge: &dto.Gauge{Value: ptr.To[float64](expectedValue)},
			}},
		}
	}

	testCases := []struct {
		name        string
		clusterConf hyperv1.ClusterConfiguration
		expected    *dto.MetricFamily
	}{
		{
			name: "When proxy configuration is set, it should report metric value 1 with matching labels",
			clusterConf: hyperv1.ClusterConfiguration{
				Proxy: &configv1.ProxySpec{
					HTTPProxy:  "fakeProxyServer",
					HTTPSProxy: "fakeProxySecureServer",
					TrustedCA: configv1.ConfigMapNameReference{
						Name: "fakeProxyTrustedCA",
					},
				},
			},
			expected: wrapExpectedValueAsMetric(1),
		},
		{
			name:     "When proxy configuration is not set, it should report metric value 0 with empty labels",
			expected: wrapExpectedValueAsMetric(0),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: time.Time{}.Add(time.Hour)},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID:     "id",
					Configuration: &tc.clusterConf,
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clock.RealClock{},
				hcmetrics.ProxyMetricName,
				tc.expected)
		})
	}
}

func TestReportInvalidGcpCreds(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.InvalidGcpCredsMetricName,
			invalidGcpCredsMetricHelp,
			expectedValue)
	}

	testCases := []struct {
		version                            *string
		name                               string
		ValidGCPWorkloadIdentityCondStatus metav1.ConditionStatus
		ValidGCPCredentialsCondStatus      metav1.ConditionStatus
		expected                           *dto.MetricFamily
	}{
		{
			name:                               "When both GCP conditions are true, it should report metric value 0 as valid",
			ValidGCPWorkloadIdentityCondStatus: metav1.ConditionTrue,
			ValidGCPCredentialsCondStatus:      metav1.ConditionTrue,
			expected:                           wrapExpectedValueAsMetric(0),
		},
		{
			name:                               "When ValidGCPWorkloadIdentity status is false, it should report metric value 1 as invalid",
			ValidGCPWorkloadIdentityCondStatus: metav1.ConditionFalse,
			ValidGCPCredentialsCondStatus:      metav1.ConditionTrue,
			expected:                           wrapExpectedValueAsMetric(1),
		},
		{
			name:                               "When ValidGCPCredentials status is false, it should report metric value 1 as invalid",
			ValidGCPWorkloadIdentityCondStatus: metav1.ConditionTrue,
			ValidGCPCredentialsCondStatus:      metav1.ConditionFalse,
			expected:                           wrapExpectedValueAsMetric(1),
		},
		{
			name:                               "When both GCP conditions are false, it should report metric value 1 as invalid",
			ValidGCPWorkloadIdentityCondStatus: metav1.ConditionFalse,
			ValidGCPCredentialsCondStatus:      metav1.ConditionFalse,
			expected:                           wrapExpectedValueAsMetric(1),
		},
		{
			name:                               "When ValidGCPWorkloadIdentity status is unknown, it should report metric value 2 as unknown",
			ValidGCPWorkloadIdentityCondStatus: metav1.ConditionUnknown,
			ValidGCPCredentialsCondStatus:      metav1.ConditionTrue,
			expected:                           wrapExpectedValueAsMetric(2),
		},
		{
			name:                               "When ValidGCPCredentials status is unknown, it should report metric value 2 as unknown",
			ValidGCPWorkloadIdentityCondStatus: metav1.ConditionTrue,
			ValidGCPCredentialsCondStatus:      metav1.ConditionUnknown,
			expected:                           wrapExpectedValueAsMetric(2),
		},
		{
			name:                               "When both GCP conditions are unknown, it should report metric value 2 as unknown",
			ValidGCPWorkloadIdentityCondStatus: metav1.ConditionUnknown,
			ValidGCPCredentialsCondStatus:      metav1.ConditionUnknown,
			expected:                           wrapExpectedValueAsMetric(2),
		},
		{name: "When control plane is 5.0 with stale failures, it should report unknown", version: ptr.To("5.0.0"), ValidGCPWorkloadIdentityCondStatus: metav1.ConditionFalse, ValidGCPCredentialsCondStatus: metav1.ConditionFalse, expected: wrapExpectedValueAsMetric(2)},
		{name: "When control plane version is empty, it should report unknown", version: ptr.To(""), ValidGCPWorkloadIdentityCondStatus: metav1.ConditionTrue, ValidGCPCredentialsCondStatus: metav1.ConditionTrue, expected: wrapExpectedValueAsMetric(2)},
		{name: "When control plane version is malformed, it should report unknown", version: ptr.To("invalid"), ValidGCPWorkloadIdentityCondStatus: metav1.ConditionFalse, ValidGCPCredentialsCondStatus: metav1.ConditionFalse, expected: wrapExpectedValueAsMetric(2)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc",
					Namespace: "any",
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}

			hcluster.Status.ControlPlaneVersion.Desired.Version = "5.1.0"
			if tc.version != nil {
				hcluster.Status.ControlPlaneVersion.Desired.Version = *tc.version
			}

			meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
				Type:   string(hyperv1.ValidGCPWorkloadIdentity),
				Status: tc.ValidGCPWorkloadIdentityCondStatus,
				Reason: hyperv1.InvalidIdentityProvider,
			})
			meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
				Type:   string(hyperv1.ValidGCPCredentials),
				Status: tc.ValidGCPCredentialsCondStatus,
				Reason: hyperv1.InvalidIdentityProvider,
			})

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clock.RealClock{},
				hcmetrics.InvalidGcpCredsMetricName,
				tc.expected)
		})
	}
}

func TestReportInvalidAwsCreds(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.InvalidAwsCredsMetricName,
			invalidAwsCredsMetricHelp,
			expectedValue)
	}

	testCases := []struct {
		name                                    string
		ValidOIDCConfigurationConditionStatus   metav1.ConditionStatus
		ValidAWSIdentityProviderConditionStatus metav1.ConditionStatus
		expected                                *dto.MetricFamily
	}{
		{
			name:                                    "When both conditions are true, it should report metric value 0 as valid",
			ValidOIDCConfigurationConditionStatus:   metav1.ConditionTrue,
			ValidAWSIdentityProviderConditionStatus: metav1.ConditionTrue,
			expected:                                wrapExpectedValueAsMetric(0),
		},
		{
			name:                                    "When ValidOIDCConfigurationCondition status is false, it should report metric value 1 as invalid",
			ValidOIDCConfigurationConditionStatus:   metav1.ConditionFalse,
			ValidAWSIdentityProviderConditionStatus: metav1.ConditionTrue,
			expected:                                wrapExpectedValueAsMetric(1),
		},
		{
			name:                                    "When ValidAWSIdentityProviderCondition status is false, it should report metric value 1 as invalid",
			ValidOIDCConfigurationConditionStatus:   metav1.ConditionTrue,
			ValidAWSIdentityProviderConditionStatus: metav1.ConditionFalse,
			expected:                                wrapExpectedValueAsMetric(1),
		},
		{
			name:                                    "When both conditions are false, it should report metric value 1 as invalid",
			ValidOIDCConfigurationConditionStatus:   metav1.ConditionFalse,
			ValidAWSIdentityProviderConditionStatus: metav1.ConditionFalse,
			expected:                                wrapExpectedValueAsMetric(1),
		},
		{
			name:                                    "When ValidOIDCConfigurationCondition status is unknown, it should report metric value 2 as unknown",
			ValidOIDCConfigurationConditionStatus:   metav1.ConditionUnknown,
			ValidAWSIdentityProviderConditionStatus: metav1.ConditionTrue,
			expected:                                wrapExpectedValueAsMetric(2),
		},
		{
			name:                                    "When ValidAWSIdentityProviderCondition status is unknown, it should report metric value 2 as unknown",
			ValidOIDCConfigurationConditionStatus:   metav1.ConditionTrue,
			ValidAWSIdentityProviderConditionStatus: metav1.ConditionUnknown,
			expected:                                wrapExpectedValueAsMetric(2),
		},
		{
			name:                                    "When both conditions are unknown, it should report metric value 2 as unknown",
			ValidOIDCConfigurationConditionStatus:   metav1.ConditionUnknown,
			ValidAWSIdentityProviderConditionStatus: metav1.ConditionUnknown,
			expected:                                wrapExpectedValueAsMetric(2),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc",
					Namespace: "any",
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}

			meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
				Type:   string(hyperv1.ValidOIDCConfiguration),
				Status: tc.ValidOIDCConfigurationConditionStatus,
			})
			meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
				Type:   string(hyperv1.ValidAWSIdentityProvider),
				Status: tc.ValidAWSIdentityProviderConditionStatus,
			})

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clock.RealClock{},
				hcmetrics.InvalidAwsCredsMetricName,
				tc.expected)
		})
	}
}

func TestReportGuestCloudResourcesDeletionDuration(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.GuestCloudResourcesDeletingDurationMetricName,
			guestCloudResourcesDeletingDurationMetricHelp,
			expectedValue)
	}

	testCases := []struct {
		name       string
		timestamp  time.Time
		isDeleting bool
		conditions []metav1.Condition
		expected   *dto.MetricFamily
	}{
		{
			name:      "When cluster is not yet deleting it should not report the metric",
			timestamp: now,
		},
		{
			name:       "When cluster just started to be deleted, it should report metric value 0",
			timestamp:  now,
			isDeleting: true,
			conditions: []metav1.Condition{},
			expected:   wrapExpectedValueAsMetric(0),
		},
		{
			name:       "When destroyed condition is false, it should report elapsed time since delete began",
			timestamp:  now.Add(5 * time.Minute),
			isDeleting: true,
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.CloudResourcesDestroyed),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				},
			},
			expected: wrapExpectedValueAsMetric(300),
		},
		{
			name:       "When destroyed condition is true it should not report the metric",
			timestamp:  now.Add(5 * time.Minute),
			isDeleting: true,
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.CloudResourcesDestroyed),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var deletionTimestamp *metav1.Time

			if tc.isDeleting {
				deletionTimestamp = &metav1.Time{Time: now}
			}

			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					DeletionTimestamp: deletionTimestamp,
					Finalizers:        []string{"necessary"}, // fake client needs finalizers when a deletionTimestamp is set
				},
				Status: hyperv1.HostedClusterStatus{
					Conditions: tc.conditions,
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.GuestCloudResourcesDeletingDurationMetricName,
				tc.expected)
		})
	}
}

func TestReportDeletingDuration(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.DeletingDurationMetricName,
			deletingDurationMetricHelp,
			expectedValue)
	}

	testCases := []struct {
		name       string
		timestamp  time.Time
		isDeleting bool
		isDeleted  bool
		expected   *dto.MetricFamily
	}{
		{
			name:      "When cluster is not yet deleting it should not report the metric",
			timestamp: now,
		},
		{
			name:       "When cluster just started to be deleted, it should report metric value 0",
			timestamp:  now,
			isDeleting: true,
			expected:   wrapExpectedValueAsMetric(0),
		},
		{
			name:       "When cluster is not yet deleted, it should report elapsed time since delete began",
			timestamp:  now.Add(10 * time.Minute),
			isDeleting: true,
			expected:   wrapExpectedValueAsMetric(600),
		},
		{
			name:      "When cluster is deleted it should not report the metric",
			timestamp: now,
			isDeleted: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)

			if !tc.isDeleted {
				var deletionTimestamp *metav1.Time

				if tc.isDeleting {
					deletionTimestamp = &metav1.Time{Time: now}
				}

				clientBuilder = clientBuilder.WithObjects(&hyperv1.HostedCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "hc",
						Namespace:         "any",
						DeletionTimestamp: deletionTimestamp,
						Finalizers:        []string{"necessary"}, // fake client needs finalizers when a deletionTimestamp is set
					},
					Spec: hyperv1.HostedClusterSpec{
						ClusterID: "id",
					},
				})
			}

			checkMetric(t,
				clientBuilder.Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.DeletingDurationMetricName,
				tc.expected)
		})
	}
}

func TestReportEtcdManualInterventionRequired(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return &dto.MetricFamily{
			Name: ptr.To(hcmetrics.EtcdManualInterventionRequiredMetricName),
			Help: ptr.To(etcdManualInterventionRequiredMetricHelp),
			Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
			Metric: []*dto.Metric{{
				Label: []*dto.LabelPair{
					{Name: ptr.To("_id"), Value: ptr.To("id")},
					{Name: ptr.To("environment"), Value: ptr.To("")},
					{Name: ptr.To("internal_id"), Value: ptr.To("")},
					{Name: ptr.To("name"), Value: ptr.To("hc")},
					{Name: ptr.To("namespace"), Value: ptr.To("any")},
				},
				Gauge: &dto.Gauge{Value: ptr.To(expectedValue)},
			}},
		}
	}

	testCases := []struct {
		name       string
		timestamp  time.Time
		conditions []metav1.Condition
		tags       map[string]string
		expected   *dto.MetricFamily
	}{
		{
			name:      "When cluster does not have the required tags it should not report the metric",
			timestamp: now,
		},
		{
			name:      "When cluster has the required tags but etcd recovery is not active it should not report the metric",
			timestamp: now,
			tags: map[string]string{
				"red-hat-clustertype": "rosa",
			},
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.EtcdRecoveryActive),
					Status: metav1.ConditionTrue,
				},
			},
		},
		{
			name:      "When cluster has the required tags and etcd recovery job failed, it should report the metric",
			timestamp: now,
			tags: map[string]string{
				"red-hat-clustertype": "rosa",
			},
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.EtcdRecoveryActive),
					Status: metav1.ConditionFalse,
					Reason: hyperv1.EtcdRecoveryJobFailedReason,
				},
			},
			expected: wrapExpectedValueAsMetric(1.0),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc",
					Namespace: "any",
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							ResourceTags: func() []hyperv1.AWSClusterResourceTag {
								var tags []hyperv1.AWSClusterResourceTag
								for k, v := range tc.tags {
									tags = append(tags, hyperv1.AWSClusterResourceTag{Key: k, Value: v})
								}
								return tags
							}(),
						},
					},
				},
				Status: hyperv1.HostedClusterStatus{
					Conditions: tc.conditions,
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.EtcdManualInterventionRequiredMetricName,
				tc.expected)
		})
	}
}

func TestProxyCAValidity(t *testing.T) {
	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.ProxyCAValidMetricName,
			proxyCAValidMetricHelp,
			expectedValue)
	}

	now := time.Now()
	_, invalidCAPEM, err := createCa(now.Add(-time.Hour), now.Add(-time.Minute))
	if err != nil {
		t.Fail()
	}
	_, validCAPEM, err := createCa(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fail()
	}

	testCases := []struct {
		name          string
		timestamp     time.Time
		caConfigMap   string
		caCertificate string
		expected      *dto.MetricFamily
	}{
		{
			name:          "When cluster is not setting a CA bundle it should not report validity",
			timestamp:     now,
			caCertificate: "",
			caConfigMap:   "",
		},
		{
			name:          "When the configured certificates are expired, it should report the CA as invalid",
			timestamp:     now,
			caCertificate: invalidCAPEM,
			caConfigMap:   "my-config-map",
			expected:      wrapExpectedValueAsMetric(0),
		},
		{
			name:          "When the configured certificates are valid, it should report the CA as valid",
			timestamp:     now,
			caCertificate: validCAPEM,
			caConfigMap:   "my-config-map",
			expected:      wrapExpectedValueAsMetric(1),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			objects := make([]client.Object, 0)
			hcBase := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "hc",
					Namespace:  "any",
					Finalizers: []string{"necessary"}, // fake client needs finalizers when a deletionTimestamp is set
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}
			objects = append(objects, hcBase)
			if tc.caConfigMap != "" {
				hcBase.Spec.Configuration = &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{
						TrustedCA: configv1.ConfigMapNameReference{
							Name: tc.caConfigMap,
						},
					},
				}
				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tc.caConfigMap,
						Namespace: "any",
					},
					Data: map[string]string{proxy.ProxyCAConfigMapKey: tc.caCertificate},
				}
				objects = append(objects, configMap)

				// Set ValidProxyConfiguration condition based on expected metric value
				conditionStatus := metav1.ConditionFalse
				if tc.expected != nil && tc.expected.Metric[0].Gauge.Value != nil && *tc.expected.Metric[0].Gauge.Value == 1.0 {
					conditionStatus = metav1.ConditionTrue
				}
				meta.SetStatusCondition(&hcBase.Status.Conditions, metav1.Condition{
					Type:   string(hyperv1.ValidProxyConfiguration),
					Status: conditionStatus,
				})
			}
			clientBuilder = clientBuilder.WithObjects(objects...)
			checkMetric(t,
				clientBuilder.Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.ProxyCAValidMetricName,
				tc.expected)
		})
	}
}

func TestProxyCAExpiry(t *testing.T) {

	wrapExpectedValueAsMetric := func(expectedValue float64) *dto.MetricFamily {
		return createMetricValue(
			hcmetrics.ProxyCAExpiryTimestampName,
			proxyCAExpiryTimestampMetricHelp,
			expectedValue)
	}

	now := time.Now()
	invalidCA, invalidCAPEM, err := createCa(now.Add(-time.Hour), now.Add(-time.Minute))
	if err != nil {
		t.Fail()
	}
	validCA, validCAPEM, err := createCa(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fail()
	}

	testCases := []struct {
		name          string
		timestamp     time.Time
		caConfigMap   string
		caCertificate string
		expected      *dto.MetricFamily
	}{
		{
			name:          "When cluster is not setting a CA bundle it should not report validity",
			timestamp:     now,
			caCertificate: "",
			caConfigMap:   "",
		},
		{
			name:          "When the configured certificates are expired, it should report the CA as invalid",
			timestamp:     now,
			caCertificate: invalidCAPEM,
			caConfigMap:   "my-config-map",
			expected:      wrapExpectedValueAsMetric(float64(invalidCA.NotAfter.UTC().Unix())),
		},
		{
			name:          "When the configured certificates are valid, it should report the CA as valid",
			timestamp:     now,
			caCertificate: validCAPEM,
			caConfigMap:   "my-config-map",
			expected:      wrapExpectedValueAsMetric(float64(validCA.NotAfter.UTC().Unix())),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			objects := make([]client.Object, 0)
			hcBase := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "hc",
					Namespace:  "any",
					Finalizers: []string{"necessary"}, // fake client needs finalizers when a deletionTimestamp is set
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
			}
			objects = append(objects, hcBase)
			if tc.caConfigMap != "" {
				hcBase.Spec.Configuration = &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{
						TrustedCA: configv1.ConfigMapNameReference{
							Name: tc.caConfigMap,
						},
					},
				}
				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tc.caConfigMap,
						Namespace: "any",
					},
					Data: map[string]string{proxy.ProxyCAConfigMapKey: tc.caCertificate},
				}
				objects = append(objects, configMap)
			}
			clientBuilder = clientBuilder.WithObjects(objects...)
			checkMetric(t,
				clientBuilder.Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.ProxyCAExpiryTimestampName,
				tc.expected)
		})
	}
}

func TestReportClusterSizeOverride(t *testing.T) {
	wrapExpectedValueAsMetric := func(size string, expectedValue float64) *dto.MetricFamily {
		return &dto.MetricFamily{
			Name: ptr.To(hcmetrics.ClusterSizeOverrideMetricName),
			Help: ptr.To(clusterSizeOverrideMetricHelp),
			Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
			Metric: []*dto.Metric{{
				Label: []*dto.LabelPair{
					{Name: ptr.To("_id"), Value: ptr.To("id")},
					{Name: ptr.To("environment"), Value: ptr.To("")},
					{Name: ptr.To("internal_id"), Value: ptr.To("")},
					{Name: ptr.To("name"), Value: ptr.To("hc")},
					{Name: ptr.To("namespace"), Value: ptr.To("any")},
					{Name: ptr.To("size"), Value: ptr.To(size)},
				},
				Gauge: &dto.Gauge{Value: ptr.To(expectedValue)},
			}},
		}
	}

	testCases := []struct {
		name        string
		timestamp   time.Time
		tags        map[string]string
		annotations map[string]string
		expected    *dto.MetricFamily
	}{
		{
			name:      "When cluster does not have the cluster override annotation it should not report the metric",
			timestamp: now,
		},
		{
			name:      "When cluster has the cluster size annotation with a large value, it should report the metric",
			timestamp: now,
			tags: map[string]string{
				"red-hat-clustertype": "rosa",
			},
			annotations: map[string]string{
				hyperv1.ClusterSizeOverrideAnnotation: "large",
			},
			expected: wrapExpectedValueAsMetric("large", 1.0),
		},
		{
			name:      "When cluster has the cluster size annotation with a small value, it should report the metric",
			timestamp: now,
			tags: map[string]string{
				"red-hat-clustertype": "rosa",
			},
			annotations: map[string]string{
				hyperv1.ClusterSizeOverrideAnnotation: "small",
			},
			expected: wrapExpectedValueAsMetric("small", 1.0),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "hc",
					Namespace:   "any",
					Annotations: tc.annotations,
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							ResourceTags: func() []hyperv1.AWSClusterResourceTag {
								var tags []hyperv1.AWSClusterResourceTag
								for k, v := range tc.tags {
									tags = append(tags, hyperv1.AWSClusterResourceTag{Key: k, Value: v})
								}
								return tags
							}(),
						},
					},
				},
			}

			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(tc.timestamp),
				hcmetrics.ClusterSizeOverrideMetricName,
				tc.expected)
		})
	}
}

func TestHostedClusterAzureInfo(t *testing.T) {
	const (
		one float64 = 1
	)
	testCases := []struct {
		name               string
		timestamp          time.Time
		platformType       hyperv1.PlatformType
		azureSpec          *hyperv1.AzurePlatformSpec
		managed            bool
		expectedMetricName string
		expected           *dto.MetricFamily
	}{
		{
			name:               "When platform is not Azure it should not emit a metric",
			timestamp:          now,
			platformType:       hyperv1.IBMCloudPlatform,
			expectedMetricName: "no metric expected",
		},
		{
			name:               "When Azure platform has no spec data it should not emit a metric",
			timestamp:          now,
			platformType:       hyperv1.AzurePlatform,
			azureSpec:          nil,
			expectedMetricName: "no metric expected",
		},
		{
			name:         "When Azure platform is unmanaged, it should emit the unmanaged metric",
			timestamp:    now,
			platformType: hyperv1.AzurePlatform,
			azureSpec: &hyperv1.AzurePlatformSpec{
				Cloud:             "AzureCloud",
				Location:          "eastus",
				ResourceGroupName: "myResourceGroup777",
				SubscriptionID:    "mySubscription888",
			},
			managed:            false,
			expectedMetricName: hcmetrics.HostedClusterAzureInfoMetricName,
			expected: &dto.MetricFamily{
				Name: ptr.To(string(hcmetrics.HostedClusterAzureInfoMetricName)),
				Help: ptr.To(string(HostedClusterAzureInfoMetricHelp)),
				Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
				Metric: []*dto.Metric{{
					Label: []*dto.LabelPair{
						{Name: ptr.To("_id"), Value: ptr.To("this-is-the-clusterID")},
						{Name: ptr.To("location"), Value: ptr.To("eastus")},
						{Name: ptr.To("microsoft_resource_group_name"), Value: ptr.To("myResourceGroup777")},
						{Name: ptr.To("microsoft_subscription_id"), Value: ptr.To("mySubscription888")},
						{Name: ptr.To("name"), Value: ptr.To("hc-name")},
						{Name: ptr.To("namespace"), Value: ptr.To("hc-ns")},
					},
					Gauge: &dto.Gauge{Value: ptr.To(one)},
				}},
			},
		},
		{
			name:         "When Azure platform is managed, it should emit the managed metric",
			timestamp:    now,
			platformType: hyperv1.AzurePlatform,
			azureSpec: &hyperv1.AzurePlatformSpec{
				Cloud:             "AzureCloud",
				Location:          "eastus",
				ResourceGroupName: "myResourceGroup777",
				SubscriptionID:    "mySubscription888",
			},
			managed:            true,
			expectedMetricName: hcmetrics.HostedClusterManagedAzureInfoMetricName,
			expected: &dto.MetricFamily{
				Name: ptr.To(string(hcmetrics.HostedClusterManagedAzureInfoMetricName)),
				Help: ptr.To(string(HostedClusterManagedAzureInfoMetricHelp)),
				Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
				Metric: []*dto.Metric{{
					Label: []*dto.LabelPair{
						{Name: ptr.To("_id"), Value: ptr.To("this-is-the-clusterID")},
						{Name: ptr.To("location"), Value: ptr.To("eastus")},
						{Name: ptr.To("microsoft_resource_group_name"), Value: ptr.To("myResourceGroup777")},
						{Name: ptr.To("microsoft_resource_id"), Value: ptr.To("/subscriptions/mySubscription888/resourceGroups/myResourceGroup777/providers/Microsoft.RedHatOpenshift/hcpOpenShiftClusters/hc-name")},
						{Name: ptr.To("microsoft_resource_type"), Value: ptr.To("hcpOpenShiftClusters")},
						{Name: ptr.To("microsoft_subscription_id"), Value: ptr.To("mySubscription888")},
						{Name: ptr.To("name"), Value: ptr.To("hc-name")},
						{Name: ptr.To("namespace"), Value: ptr.To("hc-ns")},
					},
					Gauge: &dto.Gauge{Value: ptr.To(one)},
				}},
			},
		},
	}
	for _, tc := range testCases {
		hostedCluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "hc-name",
				Namespace: "hc-ns",
			},
			Spec: hyperv1.HostedClusterSpec{
				ClusterID: "this-is-the-clusterID",
				Platform: hyperv1.PlatformSpec{
					Type:  tc.platformType,
					Azure: tc.azureSpec,
				},
			},
		}
		if tc.managed {
			t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
		}
		checkMetric(t,
			fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hostedCluster).Build(),
			clocktesting.NewFakeClock(tc.timestamp),
			tc.expectedMetricName,
			tc.expected)
	}
}

func TestAcrPullIdentityConfigured(t *testing.T) {
	const (
		zero float64 = 0
		one  float64 = 1
	)
	testCases := []struct {
		name               string
		platformType       hyperv1.PlatformType
		azureSpec          *hyperv1.AzurePlatformSpec
		expectedMetricName string
		expected           *dto.MetricFamily
	}{
		{
			name:               "When platform is not Azure it should not emit a metric",
			platformType:       hyperv1.AWSPlatform,
			expectedMetricName: hcmetrics.AcrPullIdentityConfiguredMetricName,
		},
		{
			name:         "When Azure has no containerRegistry configured, it should emit 0",
			platformType: hyperv1.AzurePlatform,
			azureSpec: &hyperv1.AzurePlatformSpec{
				Cloud:             "AzureCloud",
				Location:          "eastus",
				ResourceGroupName: "myRG",
				SubscriptionID:    "mySub",
			},
			expectedMetricName: hcmetrics.AcrPullIdentityConfiguredMetricName,
			expected: &dto.MetricFamily{
				Name: ptr.To(hcmetrics.AcrPullIdentityConfiguredMetricName),
				Help: ptr.To(acrPullIdentityConfiguredMetricHelp),
				Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
				Metric: []*dto.Metric{{
					Label: []*dto.LabelPair{
						{Name: ptr.To("_id"), Value: ptr.To("this-is-the-clusterID")},
						{Name: ptr.To("name"), Value: ptr.To("hc-name")},
						{Name: ptr.To("namespace"), Value: ptr.To("hc-ns")},
					},
					Gauge: &dto.Gauge{Value: ptr.To(zero)},
				}},
			},
		},
		{
			name:         "When Azure has a containerRegistry configured, it should emit 1",
			platformType: hyperv1.AzurePlatform,
			azureSpec: &hyperv1.AzurePlatformSpec{
				Cloud:             "AzureCloud",
				Location:          "eastus",
				ResourceGroupName: "myRG",
				SubscriptionID:    "mySub",
				ContainerRegistry: hyperv1.AzureContainerRegistryConfig{
					Credentials: hyperv1.AzureContainerRegistryCredentialConfig{
						Type: hyperv1.AzureContainerRegistryCredentialManagedIdentity,
						ManagedIdentity: hyperv1.UserAssignedManagedIdentity{
							ResourceID: "/subscriptions/mySub/resourceGroups/myRG/providers/Microsoft.ManagedIdentity/userAssignedIdentities/acr-pull-mi",
						},
					},
				},
			},
			expectedMetricName: hcmetrics.AcrPullIdentityConfiguredMetricName,
			expected: &dto.MetricFamily{
				Name: ptr.To(hcmetrics.AcrPullIdentityConfiguredMetricName),
				Help: ptr.To(acrPullIdentityConfiguredMetricHelp),
				Type: func() *dto.MetricType { v := dto.MetricType(1); return &v }(),
				Metric: []*dto.Metric{{
					Label: []*dto.LabelPair{
						{Name: ptr.To("_id"), Value: ptr.To("this-is-the-clusterID")},
						{Name: ptr.To("name"), Value: ptr.To("hc-name")},
						{Name: ptr.To("namespace"), Value: ptr.To("hc-ns")},
					},
					Gauge: &dto.Gauge{Value: ptr.To(one)},
				}},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hostedCluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hc-name",
					Namespace: "hc-ns",
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "this-is-the-clusterID",
					Platform: hyperv1.PlatformSpec{
						Type:  tc.platformType,
						Azure: tc.azureSpec,
					},
				},
			}
			checkMetric(t,
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hostedCluster).Build(),
				clocktesting.NewFakeClock(now),
				tc.expectedMetricName,
				tc.expected)
		})
	}
}

func TestReportTransitionDurationForAWSEndpointConditions(t *testing.T) {
	testCases := []struct {
		name               string
		conditions         []metav1.Condition
		expectedConditions []string
	}{
		{
			name:               "When no AWS endpoint conditions are set it should not record transition duration",
			conditions:         nil,
			expectedConditions: nil,
		},
		{
			name: "When AWSEndpointServiceAvailable is true, it should be observed",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.AWSEndpointServiceAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
			},
			expectedConditions: []string{string(hyperv1.AWSEndpointServiceAvailable)},
		},
		{
			name: "When AWSEndpointAvailable is true, it should be observed",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.AWSEndpointAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(3 * time.Minute)},
				},
			},
			expectedConditions: []string{string(hyperv1.AWSEndpointAvailable)},
		},
		{
			name: "When both AWS endpoint conditions are true, it should observe both",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.AWSEndpointServiceAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
				{
					Type:               string(hyperv1.AWSEndpointAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				},
			},
			expectedConditions: []string{
				string(hyperv1.AWSEndpointServiceAvailable),
				string(hyperv1.AWSEndpointAvailable),
			},
		},
		{
			name: "When AWSEndpointServiceAvailable is false, it should not be observed",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.AWSEndpointServiceAvailable),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
			},
			expectedConditions: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: now},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
				Status: hyperv1.HostedClusterStatus{
					Conditions: tc.conditions,
				},
			}

			// Use a collect time after all transition times so observations fall in the window
			collectTime := now.Add(10 * time.Minute)

			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(createHostedClustersMetricsCollector(
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(collectTime),
			))

			result, err := reg.Gather()
			if err != nil {
				t.Fatalf("gathering metrics failed: %v", err)
			}

			metricFamily := findMetricValue(&result, hcmetrics.TransitionDurationMetricName)
			observedConditions := map[string]bool{}
			if metricFamily != nil {
				for _, m := range metricFamily.Metric {
					for _, label := range m.Label {
						if label.GetName() == "condition" && m.Histogram != nil && m.Histogram.GetSampleCount() > 0 {
							observedConditions[label.GetValue()] = true
						}
					}
				}
			}

			for _, expected := range tc.expectedConditions {
				if !observedConditions[expected] {
					t.Errorf("expected condition %q to be observed in transition duration metric, but it was not", expected)
				}
			}

			// Verify no unexpected AWS endpoint conditions were observed
			awsConditions := map[string]bool{
				string(hyperv1.AWSEndpointServiceAvailable): true,
				string(hyperv1.AWSEndpointAvailable):        true,
			}
			expectedSet := map[string]bool{}
			for _, c := range tc.expectedConditions {
				expectedSet[c] = true
			}
			for condition := range observedConditions {
				if awsConditions[condition] && !expectedSet[condition] {
					t.Errorf("unexpected AWS condition %q was observed in transition duration metric", condition)
				}
			}
		})
	}
}

func TestReportTransitionDurationForGCPEndpointConditions(t *testing.T) {
	testCases := []struct {
		name               string
		conditions         []metav1.Condition
		expectedConditions []string
	}{
		{
			name:               "When no GCP endpoint conditions are set, no transition duration is recorded",
			conditions:         nil,
			expectedConditions: nil,
		},
		{
			name: "When GCPServiceAttachmentAvailable is true, it should be observed",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.GCPServiceAttachmentAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
			},
			expectedConditions: []string{string(hyperv1.GCPServiceAttachmentAvailable)},
		},
		{
			name: "When GCPEndpointAvailable is true, it should be observed",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.GCPEndpointAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(3 * time.Minute)},
				},
			},
			expectedConditions: []string{string(hyperv1.GCPEndpointAvailable)},
		},
		{
			name: "When both GCP endpoint conditions are true, both should be observed",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.GCPServiceAttachmentAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
				{
					Type:               string(hyperv1.GCPEndpointAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				},
			},
			expectedConditions: []string{
				string(hyperv1.GCPServiceAttachmentAvailable),
				string(hyperv1.GCPEndpointAvailable),
			},
		},
		{
			name: "When GCPServiceAttachmentAvailable is false, it should not be observed",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.GCPServiceAttachmentAvailable),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
			},
			expectedConditions: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: now},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
				Status: hyperv1.HostedClusterStatus{
					Conditions: tc.conditions,
				},
			}

			// Use a collect time after all transition times so observations fall in the window
			collectTime := now.Add(10 * time.Minute)

			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(createHostedClustersMetricsCollector(
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(collectTime),
			))

			result, err := reg.Gather()
			if err != nil {
				t.Fatalf("gathering metrics failed: %v", err)
			}

			metricFamily := findMetricValue(&result, hcmetrics.TransitionDurationMetricName)
			observedConditions := map[string]bool{}
			if metricFamily != nil {
				for _, m := range metricFamily.Metric {
					for _, label := range m.Label {
						if label.GetName() == "condition" && m.Histogram != nil && m.Histogram.GetSampleCount() > 0 {
							observedConditions[label.GetValue()] = true
						}
					}
				}
			}

			for _, expected := range tc.expectedConditions {
				if !observedConditions[expected] {
					t.Errorf("expected condition %q to be observed in transition duration metric, but it was not", expected)
				}
			}

			// Verify no unexpected GCP endpoint conditions were observed
			gcpConditions := map[string]bool{
				string(hyperv1.GCPServiceAttachmentAvailable): true,
				string(hyperv1.GCPEndpointAvailable):          true,
			}
			expectedSet := map[string]bool{}
			for _, c := range tc.expectedConditions {
				expectedSet[c] = true
			}
			for condition := range observedConditions {
				if gcpConditions[condition] && !expectedSet[condition] {
					t.Errorf("unexpected GCP condition %q was observed in transition duration metric", condition)
				}
			}
		})
	}
}

func createCa(notBefore, notAfter time.Time) (*x509.Certificate, string, error) {
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(2019),
		Subject: pkix.Name{
			Organization:  []string{"Company, INC."},
			Country:       []string{"US"},
			Province:      []string{""},
			Locality:      []string{"City"},
			StreetAddress: []string{"Street"},
			PostalCode:    []string{"00000"},
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caPrivKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		return nil, "", err
	}

	// create the CA
	caBytes, err := x509.CreateCertificate(rand.Reader, ca, ca, &caPrivKey.PublicKey, caPrivKey)
	if err != nil {
		return nil, "", err
	}

	// pem encode
	caPEM := new(bytes.Buffer)
	_ = pem.Encode(caPEM, &pem.Block{
		Type:  "CERTIFICATE",
		Bytes: caBytes,
	})
	return ca, caPEM.String(), nil
}

func TestCollectFailureConditionCounts(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		status        metav1.ConditionStatus
		expected      int
	}{
		{"When 5.0 reports unknown credentials, it should count no failures", "5.0.0", metav1.ConditionUnknown, 0},
		{"When 5.1 reports unknown credentials, it should count failures", "5.1.0", metav1.ConditionUnknown, 1},
		{"When 5.1 reports invalid credentials, it should count failures", "5.1.0", metav1.ConditionFalse, 1},
		{"When 5.1 reports valid credentials, it should count no failures", "5.1.0", metav1.ConditionTrue, 0},
		{"When version is missing and credentials are unknown, it should count failures", "", metav1.ConditionUnknown, 1},
		{"When version is malformed and credentials are unknown, it should count failures", "invalid", metav1.ConditionUnknown, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hc := &hyperv1.HostedCluster{}
			hc.Spec.Platform.Type = hyperv1.GCPPlatform
			hc.Status.ControlPlaneVersion.Desired.Version = tc.version
			hc.Status.Conditions = []metav1.Condition{
				{Type: string(hyperv1.ValidGCPWorkloadIdentity), Status: tc.status},
				{Type: string(hyperv1.ValidGCPCredentials), Status: tc.status},
			}
			counts := initPlatformFailureConditionCounts()
			collectFailureConditionCounts(hc, hyperv1.GCPPlatform, counts)
			for _, conditionType := range []hyperv1.ConditionType{hyperv1.ValidGCPWorkloadIdentity, hyperv1.ValidGCPCredentials} {
				if got := (*counts[hyperv1.GCPPlatform])["not_"+string(conditionType)]; got != tc.expected {
					t.Errorf("condition %s failure count = %d, want %d", conditionType, got, tc.expected)
				}
				if got := (*counts[hyperv1.GCPPlatform])[string(conditionType)]; got != 0 {
					t.Errorf("unexpected condition %s failure count: %d", conditionType, got)
				}
			}
		})
	}
}

//nolint:hypershiftlinter // Subtests verify collector lifecycle (deletion cleanup) across multiple production functions.
func TestCreateHostedClustersMetricsCollector(t *testing.T) {
	t.Run("When a cluster is deleted, no failure reason metrics should be emitted", func(t *testing.T) {
		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "hc",
				Namespace:         "any",
				CreationTimestamp: metav1.Time{Time: now},
			},
			Spec: hyperv1.HostedClusterSpec{
				ClusterID: "id",
				Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
			},
		}

		clk := clocktesting.NewFakeClock(now.Add(10 * time.Minute))
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build()

		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(createHostedClustersMetricsCollector(c, clk))

		// First gather: verify failure reason metrics are emitted.
		result1, err := reg.Gather()
		if err != nil {
			t.Fatalf("first gather failed: %v", err)
		}
		failureMetric := findMetricValue(&result1, hcmetrics.InstallationFailureReasonMetricName)
		if failureMetric == nil {
			t.Fatal("expected installation_failure_reason metric to be emitted, but it was not found")
		}

		// Delete the cluster.
		if err := c.Delete(context.Background(), hcluster); err != nil {
			t.Fatalf("failed to delete hcluster: %v", err)
		}

		// Second gather: verify no failure reason metrics for the deleted cluster.
		result2, err := reg.Gather()
		if err != nil {
			t.Fatalf("second gather failed: %v", err)
		}
		failureMetric2 := findMetricValue(&result2, hcmetrics.InstallationFailureReasonMetricName)
		if failureMetric2 != nil {
			t.Errorf("expected no installation_failure_reason metrics after cluster deletion, but found %d series", len(failureMetric2.Metric))
		}
	})

	t.Run("When HC condition is RouteNotAdmitted failure, gauge should reflect current state", func(t *testing.T) {
		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "hc",
				Namespace:         "any",
				CreationTimestamp: metav1.Time{Time: now},
			},
			Spec: hyperv1.HostedClusterSpec{
				ClusterID: "id",
				Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
			},
		}

		clk := clocktesting.NewFakeClock(now.Add(10 * time.Minute))
		c := fake.NewClientBuilder().WithScheme(api.Scheme).
			WithStatusSubresource(hcluster).
			WithObjects(hcluster).Build()
		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(createHostedClustersMetricsCollector(c, clk))

		// Collect 1: baseline with no conditions → all gauges 0.
		result, err := reg.Gather()
		if err != nil {
			t.Fatalf("gather 1 failed: %v", err)
		}
		if got := getFailureReasonGauge(result, hyperv1.RouteNotAdmittedReason); got != 0 {
			t.Errorf("after baseline: RouteNotAdmitted = %v, want 0", got)
		}

		// Set InfrastructureReady=False with Reason=RouteNotAdmitted.
		meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
			Type:   string(hyperv1.InfrastructureReady),
			Status: metav1.ConditionFalse,
			Reason: hyperv1.RouteNotAdmittedReason,
		})
		if err := c.Status().Update(context.Background(), hcluster); err != nil {
			t.Fatalf("status update failed: %v", err)
		}

		// Collect 2: failure active → gauge = 1.
		result, err = reg.Gather()
		if err != nil {
			t.Fatalf("gather 2 failed: %v", err)
		}
		if got := getFailureReasonGauge(result, hyperv1.RouteNotAdmittedReason); got != 1 {
			t.Errorf("during failure: RouteNotAdmitted = %v, want 1", got)
		}

		// Recover: set InfrastructureReady=True.
		meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
			Type:   string(hyperv1.InfrastructureReady),
			Status: metav1.ConditionTrue,
			Reason: "AsExpected",
		})
		if err := c.Status().Update(context.Background(), hcluster); err != nil {
			t.Fatalf("status update failed: %v", err)
		}
		result, err = reg.Gather()
		if err != nil {
			t.Fatalf("gather 3 failed: %v", err)
		}
		if got := getFailureReasonGauge(result, hyperv1.RouteNotAdmittedReason); got != 0 {
			t.Errorf("after recovery: RouteNotAdmitted = %v, want 0", got)
		}
	})

	t.Run("When HC ClusterVersionSucceeding is False, ClusterVersionFailing gauge should be 1", func(t *testing.T) {
		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "hc",
				Namespace:         "any",
				CreationTimestamp: metav1.Time{Time: now},
			},
			Spec: hyperv1.HostedClusterSpec{
				ClusterID: "id",
				Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
			},
		}

		clk := clocktesting.NewFakeClock(now.Add(10 * time.Minute))
		c := fake.NewClientBuilder().WithScheme(api.Scheme).
			WithStatusSubresource(hcluster).
			WithObjects(hcluster).Build()
		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(createHostedClustersMetricsCollector(c, clk))

		// Baseline: no conditions → gauge 0.
		result, err := reg.Gather()
		if err != nil {
			t.Fatalf("gather 1 failed: %v", err)
		}
		if got := getFailureReasonGauge(result, string(hyperv1.ClusterVersionFailing)); got != 0 {
			t.Errorf("baseline: ClusterVersionFailing = %v, want 0", got)
		}

		// Set ClusterVersionSucceeding=False (HO's inverted copy of HCP's ClusterVersionFailing).
		meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
			Type:   string(hyperv1.ClusterVersionSucceeding),
			Status: metav1.ConditionFalse,
			Reason: "ClusterOperatorDegraded",
		})
		if err := c.Status().Update(context.Background(), hcluster); err != nil {
			t.Fatalf("status update failed: %v", err)
		}

		// Failure active → gauge = 1.
		result, err = reg.Gather()
		if err != nil {
			t.Fatalf("gather 2 failed: %v", err)
		}
		if got := getFailureReasonGauge(result, string(hyperv1.ClusterVersionFailing)); got != 1 {
			t.Errorf("during failure: ClusterVersionFailing = %v, want 1", got)
		}

		// Recover: set ClusterVersionSucceeding=True.
		meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
			Type:   string(hyperv1.ClusterVersionSucceeding),
			Status: metav1.ConditionTrue,
			Reason: "AsExpected",
		})
		if err := c.Status().Update(context.Background(), hcluster); err != nil {
			t.Fatalf("status update failed: %v", err)
		}
		result, err = reg.Gather()
		if err != nil {
			t.Fatalf("gather 3 failed: %v", err)
		}
		if got := getFailureReasonGauge(result, string(hyperv1.ClusterVersionFailing)); got != 0 {
			t.Errorf("after recovery: ClusterVersionFailing = %v, want 0", got)
		}
	})

	t.Run("When a cluster is deleted, it should clean up installation stage metric", func(t *testing.T) {
		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "hc",
				Namespace:         "any",
				CreationTimestamp: metav1.Time{Time: now},
			},
			Spec: hyperv1.HostedClusterSpec{
				ClusterID: "id",
				Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
			},
			Status: hyperv1.HostedClusterStatus{
				Installation: hyperv1.InstallationStatus{
					Stage: hyperv1.InstallationStageControlPlaneProvisioning,
				},
			},
		}

		clk := clocktesting.NewFakeClock(now.Add(10 * time.Minute))
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build()

		collector := createHostedClustersMetricsCollector(c, clk).(*hostedClustersMetricsCollector)
		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(collector)

		// First gather: verify installation stage metric is emitted.
		result1, err := reg.Gather()
		if err != nil {
			t.Fatalf("first gather failed: %v", err)
		}
		stageMetric := findMetricValue(&result1, hcmetrics.InstallationStageMetricName)
		if stageMetric == nil {
			t.Fatal("expected installation_stage metric to be emitted, but it was not found")
		}

		// Delete the cluster.
		if err := c.Delete(context.Background(), hcluster); err != nil {
			t.Fatalf("failed to delete hcluster: %v", err)
		}

		// Second gather: verify no installation stage metrics for the deleted cluster.
		result2, err := reg.Gather()
		if err != nil {
			t.Fatalf("second gather failed: %v", err)
		}
		stageMetric2 := findMetricValue(&result2, hcmetrics.InstallationStageMetricName)
		if stageMetric2 != nil {
			t.Errorf("expected no installation_stage metrics after cluster deletion, but found %d series", len(stageMetric2.Metric))
		}
	})

	t.Run("When listing CPCs fails, it should omit CPC-derived failure reasons while preserving HC-level reasons", testCPCListFailureOmitsCPCMetrics)
}

func testCPCListFailureOmitsCPCMetrics(t *testing.T) {
	hcluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "hc",
			Namespace:         "any",
			CreationTimestamp: metav1.Time{Time: now},
		},
		Spec: hyperv1.HostedClusterSpec{
			ClusterID: "id",
			Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
		},
		Status: hyperv1.HostedClusterStatus{
			Conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionFalse,
					Reason: hyperv1.RouteNotAdmittedReason,
				},
			},
		},
	}

	clk := clocktesting.NewFakeClock(now.Add(10 * time.Minute))
	c := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(hcluster).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*hyperv1.ControlPlaneComponentList); ok {
					return errors.New("simulated CPC list failure")
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()

	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(createHostedClustersMetricsCollector(c, clk))

	result, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather failed: %v", err)
	}

	mf := findMetricValue(&result, hcmetrics.InstallationFailureReasonMetricName)
	if mf == nil {
		t.Fatal("expected installation_failure_reason metric to be emitted for HC-level reasons")
	}
	emitted := map[string]float64{}
	for _, m := range mf.Metric {
		for _, lp := range m.Label {
			if lp.GetName() == "reason" && m.Gauge != nil {
				emitted[lp.GetValue()] = m.Gauge.GetValue()
			}
		}
	}

	for cpcReason := range cpcDerivedFailureReasons {
		if val, exists := emitted[cpcReason]; exists {
			t.Errorf("expected CPC-derived reason %q to be omitted on CPC list failure, but got %v", cpcReason, val)
		}
	}
	if got, exists := emitted[hyperv1.RouteNotAdmittedReason]; !exists || got != 1 {
		t.Errorf("expected RouteNotAdmitted = 1, got exists=%v val=%v", exists, got)
	}
	if got, exists := emitted[string(hyperv1.ClusterVersionFailing)]; !exists || got != 0 {
		t.Errorf("expected ClusterVersionFailing = 0, got exists=%v val=%v", exists, got)
	}
}

// getFailureReasonGauge extracts the gauge value for a specific reason from gathered metrics.
func getFailureReasonGauge(result []*dto.MetricFamily, reason string) float64 {
	mf := findMetricValue(&result, hcmetrics.InstallationFailureReasonMetricName)
	if mf == nil {
		return 0
	}
	for _, m := range mf.Metric {
		for _, lp := range m.Label {
			if lp.GetName() == "reason" && lp.GetValue() == reason {
				if m.Gauge != nil {
					return m.Gauge.GetValue()
				}
			}
		}
	}
	return 0
}

func TestCollectInstallationStageMetric(t *testing.T) {
	testCases := []struct {
		name            string
		installation    hyperv1.InstallationStatus
		expectedOrdinal float64
	}{
		{
			name: "When stage is Initializing it should report ordinal 0",
			installation: hyperv1.InstallationStatus{
				Stage: hyperv1.InstallationStageInitializing,
			},
			expectedOrdinal: 0,
		},
		{
			name: "When stage is InfrastructureReady it should report ordinal 1",
			installation: hyperv1.InstallationStatus{
				Stage: hyperv1.InstallationStageInfrastructureReady,
			},
			expectedOrdinal: 1,
		},
		{
			name: "When stage is ControlPlaneProvisioning it should report ordinal 2",
			installation: hyperv1.InstallationStatus{
				Stage: hyperv1.InstallationStageControlPlaneProvisioning,
			},
			expectedOrdinal: 2,
		},
		{
			name: "When stage is APIServerAvailable it should report ordinal 3",
			installation: hyperv1.InstallationStatus{
				Stage: hyperv1.InstallationStageAPIServerAvailable,
			},
			expectedOrdinal: 3,
		},
		{
			name: "When stage is WorkerAvailable it should report ordinal 4",
			installation: hyperv1.InstallationStatus{
				Stage: hyperv1.InstallationStageWorkerAvailable,
			},
			expectedOrdinal: 4,
		},
		{
			name: "When stage is WaitingForOperators it should report ordinal 5",
			installation: hyperv1.InstallationStatus{
				Stage: hyperv1.InstallationStageWaitingForOperators,
			},
			expectedOrdinal: 5,
		},
		{
			name: "When stage is InstallationComplete it should report ordinal 6",
			installation: hyperv1.InstallationStatus{
				Stage: hyperv1.InstallationStageInstallationComplete,
			},
			expectedOrdinal: 6,
		},
		{
			name:            "When installation is empty it should report ordinal -1",
			installation:    hyperv1.InstallationStatus{},
			expectedOrdinal: -1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: now},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
					Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				},
				Status: hyperv1.HostedClusterStatus{
					Installation: tc.installation,
				},
			}

			clk := clocktesting.NewFakeClock(now.Add(10 * time.Minute))
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build()

			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(createHostedClustersMetricsCollector(c, clk))

			result, err := reg.Gather()
			if err != nil {
				t.Fatalf("gathering metrics failed: %v", err)
			}

			stageMetric := findMetricValue(&result, hcmetrics.InstallationStageMetricName)
			if stageMetric == nil {
				t.Fatal("expected installation_stage metric to be emitted, but it was not found")
			}

			// Expect exactly 1 series per cluster (numeric ordinal).
			if len(stageMetric.Metric) != 1 {
				t.Errorf("expected 1 stage series, got %d", len(stageMetric.Metric))
			}

			if stageMetric.Metric[0].Gauge.GetValue() != tc.expectedOrdinal {
				t.Errorf("expected ordinal %v, got %v", tc.expectedOrdinal, stageMetric.Metric[0].Gauge.GetValue())
			}
		})
	}
}

func findHistogramByCondition(mf *dto.MetricFamily, condition string) *dto.Histogram {
	if mf == nil {
		return nil
	}
	for _, m := range mf.Metric {
		for _, lp := range m.Label {
			if lp.GetName() == "condition" && lp.GetValue() == condition {
				return m.Histogram
			}
		}
	}
	return nil
}

func bucketCountAt(hist *dto.Histogram, upperBound float64) (uint64, bool) {
	for _, b := range hist.GetBucket() {
		if b.GetUpperBound() == upperBound {
			return b.GetCumulativeCount(), true
		}
	}
	return 0, false
}

func TestHostedClustersMetricsCollector_CollectTransitionDurationMetrics(t *testing.T) {
	expectedBucketBounds := []float64{5, 10, 20, 30, 60, 90, 120, 180, 240, 300, 360, 480, 600, 720, 900, 1200, 1500, 1800, 2400}

	testCases := []struct {
		name                   string
		conditions             []metav1.Condition
		expectedConditions     map[string]float64
		expectedFirstHitBucket map[string]float64
	}{
		{
			name: "When existing conditions are true, it should continue observing transition duration for each",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.EtcdAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
				{
					Type:               string(hyperv1.InfrastructureReady),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(30 * time.Second)},
				},
				{
					Type:               string(hyperv1.ExternalDNSReachable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(3 * time.Minute)},
				},
				{
					Type:               string(hyperv1.AWSEndpointServiceAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
				{
					Type:               string(hyperv1.AWSEndpointAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(4 * time.Minute)},
				},
				{
					Type:               string(hyperv1.GCPEndpointAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(4 * time.Minute)},
				},
				{
					Type:               string(hyperv1.GCPServiceAttachmentAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
			},
			expectedConditions: map[string]float64{
				string(hyperv1.EtcdAvailable):                 120,
				string(hyperv1.InfrastructureReady):           30,
				string(hyperv1.ExternalDNSReachable):          180,
				string(hyperv1.AWSEndpointServiceAvailable):   120,
				string(hyperv1.AWSEndpointAvailable):          240,
				string(hyperv1.GCPEndpointAvailable):          240,
				string(hyperv1.GCPServiceAttachmentAvailable): 120,
			},
		},
		{
			name: "When core lifecycle conditions are true, it should observe transition duration for each",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.HostedClusterAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				},
				{
					Type:               string(hyperv1.KubeAPIServerAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
				{
					Type:               string(hyperv1.IgnitionEndpointAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(3 * time.Minute)},
				},
				{
					Type:               string(hyperv1.DataPlaneConnectionAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(4 * time.Minute)},
				},
				{
					Type:               string(hyperv1.ControlPlaneConnectionAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(4 * time.Minute)},
				},
				{
					Type:               string(hyperv1.ClusterVersionAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(9 * time.Minute)},
				},
			},
			expectedConditions: map[string]float64{
				string(hyperv1.HostedClusterAvailable):          300,
				string(hyperv1.KubeAPIServerAvailable):          120,
				string(hyperv1.IgnitionEndpointAvailable):       180,
				string(hyperv1.DataPlaneConnectionAvailable):    240,
				string(hyperv1.ControlPlaneConnectionAvailable): 240,
				string(hyperv1.ClusterVersionAvailable):         540,
			},
		},
		{
			name: "When core lifecycle condition is false, it should not observe transition duration",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.HostedClusterAvailable),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				},
			},
			expectedConditions: map[string]float64{},
		},
		{
			name: "When Azure Private Link conditions are true, it should observe transition duration for each",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.AzurePrivateLinkServiceAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(6 * time.Minute)},
				},
				{
					Type:               string(hyperv1.AzureInternalLoadBalancerAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
				{
					Type:               string(hyperv1.AzurePLSCreated),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(3 * time.Minute)},
				},
				{
					Type:               string(hyperv1.AzurePrivateEndpointAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(4 * time.Minute)},
				},
				{
					Type:               string(hyperv1.AzurePrivateDNSAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(5 * time.Minute)},
				},
			},
			expectedConditions: map[string]float64{
				string(hyperv1.AzurePrivateLinkServiceAvailable):   360,
				string(hyperv1.AzureInternalLoadBalancerAvailable): 120,
				string(hyperv1.AzurePLSCreated):                    180,
				string(hyperv1.AzurePrivateEndpointAvailable):      240,
				string(hyperv1.AzurePrivateDNSAvailable):           300,
			},
		},
		{
			name: "When Azure Private Link condition is false, it should not observe transition duration",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.AzurePrivateLinkServiceAvailable),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.Time{Time: now.Add(2 * time.Minute)},
				},
			},
			expectedConditions: map[string]float64{},
		},
		{
			name: "When transitions exceed 600 seconds, it should record them in extended histogram buckets up to 2400s",
			conditions: []metav1.Condition{
				{
					Type:               string(hyperv1.HostedClusterAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(900 * time.Second)},
				},
				{
					Type:               string(hyperv1.ClusterVersionAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(1500 * time.Second)},
				},
				{
					Type:               string(hyperv1.DataPlaneConnectionAvailable),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(2400 * time.Second)},
				},
			},
			expectedConditions: map[string]float64{
				string(hyperv1.HostedClusterAvailable):       900,
				string(hyperv1.ClusterVersionAvailable):      1500,
				string(hyperv1.DataPlaneConnectionAvailable): 2400,
			},
			expectedFirstHitBucket: map[string]float64{
				string(hyperv1.HostedClusterAvailable):       900,
				string(hyperv1.ClusterVersionAvailable):      1500,
				string(hyperv1.DataPlaneConnectionAvailable): 2400,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "hc",
					Namespace:         "any",
					CreationTimestamp: metav1.Time{Time: now},
				},
				Spec: hyperv1.HostedClusterSpec{
					ClusterID: "id",
				},
				Status: hyperv1.HostedClusterStatus{
					Conditions: tc.conditions,
				},
			}

			collectTime := now.Add(45 * time.Minute)
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(createHostedClustersMetricsCollector(
				fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcluster).Build(),
				clocktesting.NewFakeClock(collectTime),
			))

			result, err := reg.Gather()
			if err != nil {
				t.Fatalf("gathering metrics failed: %v", err)
			}

			metricFamily := findMetricValue(&result, hcmetrics.TransitionDurationMetricName)
			if len(tc.expectedConditions) == 0 {
				if metricFamily != nil && len(metricFamily.Metric) > 0 {
					t.Errorf("expected no transition duration observations, got %d series", len(metricFamily.Metric))
				}
				return
			}

			if metricFamily == nil {
				t.Fatalf("expected metric %q to be gathered, but it was not found", hcmetrics.TransitionDurationMetricName)
			}
			if len(metricFamily.Metric) != len(tc.expectedConditions) {
				t.Errorf("expected %d observed conditions, got %d", len(tc.expectedConditions), len(metricFamily.Metric))
			}

			for cond, wantSeconds := range tc.expectedConditions {
				hist := findHistogramByCondition(metricFamily, cond)
				if hist == nil {
					t.Errorf("expected condition %q to be observed, but it was not", cond)
					continue
				}
				if hist.GetSampleCount() != 1 {
					t.Errorf("condition %q: expected sample count 1, got %d", cond, hist.GetSampleCount())
				}
				if hist.GetSampleSum() != wantSeconds {
					t.Errorf("condition %q: expected sample sum %v, got %v", cond, wantSeconds, hist.GetSampleSum())
				}

				gotBounds := make([]float64, 0, len(hist.GetBucket()))
				for _, b := range hist.GetBucket() {
					gotBounds = append(gotBounds, b.GetUpperBound())
				}
				if diff := cmp.Diff(expectedBucketBounds, gotBounds); diff != "" {
					t.Errorf("condition %q: histogram bucket boundaries differ (-want +got):\n%s", cond, diff)
				}

				if wantBound, ok := tc.expectedFirstHitBucket[cond]; ok {
					for _, b := range hist.GetBucket() {
						wantCount := uint64(0)
						if b.GetUpperBound() >= wantBound {
							wantCount = 1
						}
						if b.GetCumulativeCount() != wantCount {
							t.Errorf("condition %q: bucket le=%v got count %d, want %d", cond, b.GetUpperBound(), b.GetCumulativeCount(), wantCount)
						}
					}
					if count, ok := bucketCountAt(hist, wantBound); !ok || count != 1 {
						t.Errorf("condition %q: expected bucket le=%v to exist with count 1, got ok=%v count=%d", cond, wantBound, ok, count)
					}
				}
			}
		})
	}
}
