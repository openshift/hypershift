package routecm

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/util"

	"k8s.io/utils/ptr"

	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
)

// legacyServerName is the TLS server name the ServiceMonitor pinned before the
// route-controller-manager serving certificate had its own identity.
const legacyServerName = "openshift-controller-manager"

func adaptServiceMonitor(cpContext component.WorkloadContext, sm *prometheusoperatorv1.ServiceMonitor) error {
	sm.Spec.NamespaceSelector = prometheusoperatorv1.NamespaceSelector{
		MatchNames: []string{sm.Namespace},
	}

	sm.Spec.Endpoints[0].MetricRelabelConfigs = metrics.OpenShiftRouteControllerManagerRelabelConfigs(cpContext.MetricsSet)
	util.ApplyClusterIDLabel(&sm.Spec.Endpoints[0], cpContext.HCP.Spec.ClusterID)

	// The control-plane-operator skips issuing control plane certificates when
	// the HostedControlPlane has the PKI reconciliation annotation. The
	// externally supplied serving certificate was then issued for the server
	// name pinned before this component had its own identity, so keep that pin.
	// Keep this condition identical to the gate around reconcilePKI in the
	// HostedControlPlane reconciler.
	if _, pkiReconciliationDisabled := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; pkiReconciliationDisabled {
		if tlsConfig := sm.Spec.Endpoints[0].TLSConfig; tlsConfig != nil {
			tlsConfig.ServerName = ptr.To(legacyServerName)
		}
	}

	return nil
}
