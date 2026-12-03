package manifests

import (
	"testing"

	. "github.com/onsi/gomega"
)

func TestPackageServerManagerMetricsServiceMonitor(t *testing.T) {
	t.Run("When the legacy ServiceMonitor is built, it should target package-server-manager-metrics in the OLM namespace", func(t *testing.T) {
		g := NewWithT(t)

		serviceMonitor := PackageServerManagerMetricsServiceMonitor()

		g.Expect(serviceMonitor).ToNot(BeNil())
		g.Expect(serviceMonitor.Name).To(Equal("package-server-manager-metrics"))
		g.Expect(serviceMonitor.Namespace).To(Equal("openshift-operator-lifecycle-manager"))
	})
}
