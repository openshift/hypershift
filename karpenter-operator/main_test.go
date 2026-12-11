package main

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"

	karpenterutil "github.com/openshift/hypershift/support/karpenter"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
)

func TestNewManagerOptions(t *testing.T) {
	testCases := map[string]struct {
		standaloneAdapter      bool
		expectedLeaderElection bool
	}{
		"When running embedded, it should enable management-cluster leader election": {
			expectedLeaderElection: true,
		},
		"When running as the adapter, it should not compete for the operator Lease": {
			standaloneAdapter: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			managementConfig := &rest.Config{Host: "https://api.management.example.com:6443"}
			namespace := "clusters-example"

			options := newManagerOptions(runtime.NewScheme(), managementConfig, namespace, tc.standaloneAdapter)

			g.Expect(options.LeaderElection).To(Equal(tc.expectedLeaderElection))
			if tc.expectedLeaderElection {
				g.Expect(options.LeaderElectionConfig).To(BeIdenticalTo(managementConfig))
				g.Expect(options.LeaderElectionNamespace).To(Equal(namespace))
				g.Expect(options.LeaderElectionID).To(Equal(karpenterutil.KarpenterOperatorLeaderElectionID))
				g.Expect(options.LeaderElectionResourceLock).To(Equal("leases"))
				g.Expect(options.LeaderElectionReleaseOnCancel).To(BeTrue())
				g.Expect(options.LeaseDuration).To(HaveValue(Equal(60 * time.Second)))
				g.Expect(options.RenewDeadline).To(HaveValue(Equal(40 * time.Second)))
				g.Expect(options.RetryPeriod).To(HaveValue(Equal(15 * time.Second)))
			}
		})
	}
}
