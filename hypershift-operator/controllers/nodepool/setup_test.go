package nodepool

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/support/api"

	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
)

func TestNodePoolReconciler_SetupWithManager(t *testing.T) {
	t.Run("When setting up the NodePool controller, it should register with the manager", func(t *testing.T) {
		g := NewWithT(t)
		t.Setenv("PLATFORMS_INSTALLED", "")
		// Setup registers controllers without starting the manager or contacting an API server.
		manager, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{
			Scheme:     api.Scheme,
			Controller: controllerconfig.Controller{SkipNameValidation: ptr.To(true)},
		})
		g.Expect(err).NotTo(HaveOccurred())
		reconciler := &NodePoolReconciler{Client: manager.GetClient()}

		g.Expect(reconciler.SetupWithManager(manager)).To(Succeed())
		g.Expect(reconciler.recorder).NotTo(BeNil())
	})
}
