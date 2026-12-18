package gcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/testutil"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/go-logr/logr"
	"golang.org/x/oauth2"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

const (
	testInfraID = "example-abcde"
	testProject = "my-project-123"
	testNetwork = "example-abcde-network"
)

// fakeFirewallClient is an in-memory firewallClient for tests.
type fakeFirewallClient struct {
	firewalls map[string]*compute.Firewall
	network   *compute.Network

	getFirewallErr error
	insertErr      error
	patchErr       error
	deleteErr      error
	getNetworkErr  error
	opError        *compute.OperationError
	insertOpStatus string // defaults to "DONE"
	insertCalled   bool
	patchCalled    bool
	deleteCalled   bool
	lastInserted   *compute.Firewall
	lastPatched    *compute.Firewall
}

func newFakeClient() *fakeFirewallClient {
	return &fakeFirewallClient{
		firewalls: map[string]*compute.Firewall{},
		network: &compute.Network{
			Name:     testNetwork,
			SelfLink: "projects/" + testProject + "/global/networks/" + testNetwork,
		},
	}
}

func notFound() error {
	return &googleapi.Error{Code: 404, Message: "not found"}
}

func (f *fakeFirewallClient) GetFirewall(_ context.Context, _, name string) (*compute.Firewall, error) {
	if f.getFirewallErr != nil {
		return nil, f.getFirewallErr
	}
	fw, ok := f.firewalls[name]
	if !ok {
		return nil, notFound()
	}
	return fw, nil
}

func (f *fakeFirewallClient) InsertFirewall(_ context.Context, _ string, firewall *compute.Firewall) (*compute.Operation, error) {
	f.insertCalled = true
	f.lastInserted = firewall
	if f.insertErr != nil {
		return nil, f.insertErr
	}
	f.firewalls[firewall.Name] = firewall
	status := f.insertOpStatus
	if status == "" {
		status = "DONE"
	}
	return &compute.Operation{Name: "op-insert", Status: status, Error: f.opError}, nil
}

func (f *fakeFirewallClient) PatchFirewall(_ context.Context, _, name string, firewall *compute.Firewall) (*compute.Operation, error) {
	f.patchCalled = true
	f.lastPatched = firewall
	if f.patchErr != nil {
		return nil, f.patchErr
	}
	firewall.Name = name
	f.firewalls[name] = firewall
	return &compute.Operation{Name: "op-patch", Status: "DONE", Error: f.opError}, nil
}

func (f *fakeFirewallClient) DeleteFirewall(_ context.Context, _, name string) (*compute.Operation, error) {
	f.deleteCalled = true
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	delete(f.firewalls, name)
	return &compute.Operation{Name: "op-delete", Status: "DONE", Error: f.opError}, nil
}

func (f *fakeFirewallClient) GetNetwork(_ context.Context, _, _ string) (*compute.Network, error) {
	if f.getNetworkErr != nil {
		return nil, f.getNetworkErr
	}
	return f.network, nil
}

func (f *fakeFirewallClient) WaitForGlobalOperation(_ context.Context, _, opName string) (*compute.Operation, error) {
	return &compute.Operation{Name: opName, Status: "DONE", Error: f.opError}, nil
}

func testManager(client firewallClient) *FirewallManager {
	return &FirewallManager{
		projectID:     testProject,
		network:       testNetwork,
		infraID:       testInfraID,
		networkType:   hyperv1.OVNKubernetes,
		nodePortRange: testNodePortRange,
		logger:        logr.Discard(),
		newClient:     func(context.Context) (firewallClient, error) { return client, nil },
		wifAvailable:  func() (bool, error) { return true, nil },
	}
}

// testManagerWithLogger returns a testManager whose logger records what was
// logged, so tests can assert on the shape of terminal-skip WARNINGs.
func testManagerWithLogger(client firewallClient, logger logr.Logger) *FirewallManager {
	m := testManager(client)
	m.logger = logger
	return m
}

func TestServiceNodePortRange(t *testing.T) {
	tests := []struct {
		name          string
		configuration *hyperv1.ClusterConfiguration
		expected      string
	}{
		{
			name:          "When configuration is nil, it should default",
			configuration: nil,
			expected:      config.DefaultServiceNodePortRange,
		},
		{
			name:          "When the network config is nil, it should default",
			configuration: &hyperv1.ClusterConfiguration{},
			expected:      config.DefaultServiceNodePortRange,
		},
		{
			name:          "When the range is empty, it should default",
			configuration: &hyperv1.ClusterConfiguration{Network: &configv1.NetworkSpec{}},
			expected:      config.DefaultServiceNodePortRange,
		},
		{
			name:          "When a custom range is set, it should be used",
			configuration: &hyperv1.ClusterConfiguration{Network: &configv1.NetworkSpec{ServiceNodePortRange: "25000-35000"}},
			expected:      "25000-35000",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(serviceNodePortRange(tc.configuration)).To(Equal(tc.expected))
		})
	}
}

func TestFirewallManagerReconcile(t *testing.T) {
	ctx := context.Background()

	t.Run("When the rule is missing, it should create it with the ownership marker", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		res := testManager(client).Reconcile(ctx)

		g.Expect(res.Status).To(Equal(OutcomeConverged))
		g.Expect(client.insertCalled).To(BeTrue())
		g.Expect(client.lastInserted.Description).To(ContainSubstring("control-plane-operator"))
		g.Expect(client.lastInserted.Description).To(ContainSubstring(testInfraID))
		// SDK encoding: disabled:false and cleared source ranges must be forced on the wire.
		g.Expect(client.lastInserted.ForceSendFields).To(ContainElements("Disabled", "SourceRanges"))
		g.Expect(client.lastInserted.SourceRanges).To(BeEmpty())
	})

	t.Run("When the rule already matches desired, it should be a no-op", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		existing := desiredFirewall(testInfraID, client.network.SelfLink, hyperv1.OVNKubernetes, testNodePortRange)
		existing.Network = client.network.SelfLink
		marker, _ := ownershipMarker(testInfraID)
		existing.Description = marker
		client.firewalls[name] = existing

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeConverged))
		g.Expect(client.patchCalled).To(BeFalse())
		g.Expect(client.insertCalled).To(BeFalse())
	})

	t.Run("When the rule has drifted, it should patch it back to desired", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		existing := desiredFirewall(testInfraID, client.network.SelfLink, hyperv1.OVNKubernetes, testNodePortRange)
		existing.Network = client.network.SelfLink
		marker, _ := ownershipMarker(testInfraID)
		existing.Description = marker
		existing.SourceRanges = []string{"10.0.0.0/8"} // injected drift
		client.firewalls[name] = existing

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeConverged))
		g.Expect(client.patchCalled).To(BeTrue())
		g.Expect(client.lastPatched.SourceRanges).To(BeEmpty())
		g.Expect(client.lastPatched.ForceSendFields).To(ContainElement("SourceRanges"))
	})

	t.Run("When an owned rule uses incompatible selectors, it should patch them cleared", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		marker, _ := ownershipMarker(testInfraID)
		existing := desiredFirewall(testInfraID, client.network.SelfLink, hyperv1.OVNKubernetes, testNodePortRange)
		existing.Network = client.network.SelfLink
		existing.Description = marker
		// Hand-edited into every mutually-exclusive selector mode at once.
		existing.SourceRanges = []string{"10.0.0.0/8"}
		existing.DestinationRanges = []string{"10.1.0.0/16"}
		existing.SourceServiceAccounts = []string{"sa@" + testProject + ".iam.gserviceaccount.com"}
		existing.TargetServiceAccounts = []string{"sa@" + testProject + ".iam.gserviceaccount.com"}
		client.firewalls[name] = existing

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeConverged))
		g.Expect(client.patchCalled).To(BeTrue())
		// The patch payload must clear every incompatible selector and force the
		// fields on the wire so GCP does not reject tags alongside them.
		g.Expect(client.lastPatched.SourceRanges).To(BeEmpty())
		g.Expect(client.lastPatched.DestinationRanges).To(BeEmpty())
		g.Expect(client.lastPatched.SourceServiceAccounts).To(BeEmpty())
		g.Expect(client.lastPatched.TargetServiceAccounts).To(BeEmpty())
		g.Expect(client.lastPatched.ForceSendFields).To(ContainElements(
			"SourceRanges",
			"DestinationRanges",
			"SourceServiceAccounts",
			"TargetServiceAccounts",
		))
	})

	t.Run("When a same-named rule lacks the ownership marker, it should report a conflict and leave it untouched", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		client.firewalls[name] = &compute.Firewall{
			Name:        name,
			Network:     client.network.SelfLink,
			Direction:   "INGRESS",
			Description: "someone else's rule",
		}

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Reason).To(Equal(hyperv1.GCPFirewallOwnershipConflict))
		g.Expect(client.patchCalled).To(BeFalse())
		g.Expect(client.deleteCalled).To(BeFalse())
	})

	t.Run("When an owned rule is in the wrong VPC, it should report a conflict and leave it untouched", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		marker, _ := ownershipMarker(testInfraID)
		client.firewalls[name] = &compute.Firewall{
			Name:        name,
			Network:     "projects/" + testProject + "/global/networks/some-other-vpc",
			Direction:   "INGRESS",
			Description: marker,
		}

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Reason).To(Equal(hyperv1.GCPFirewallOwnershipConflict))
		g.Expect(client.patchCalled).To(BeFalse())
	})

	t.Run("When the derived firewall name is invalid, it should degrade with an invalid-configuration reason and make no API calls", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		m.infraID = "infra-" + strings.Repeat("a", 60) // yields a name over the 63-char limit

		res := m.Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Reason).To(Equal(hyperv1.GCPFirewallInvalidConfiguration))
		g.Expect(res.Err).To(BeNil())
		g.Expect(client.insertCalled).To(BeFalse())
		g.Expect(client.patchCalled).To(BeFalse())
	})

	t.Run("When the API returns a terminal 400, it should degrade with an invalid-configuration reason", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.insertErr = &googleapi.Error{
			Code:    400,
			Message: "Invalid value for field 'resource.targetTags'",
			Errors:  []googleapi.ErrorItem{{Reason: "invalid"}},
		}

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Reason).To(Equal(hyperv1.GCPFirewallInvalidConfiguration))
		g.Expect(res.Err).To(BeNil())
	})

	t.Run("When the API returns a transient 400, it should degrade with a waiting-for-infra reason", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.insertErr = &googleapi.Error{
			Code:    400,
			Message: "The resource is not ready",
			Errors:  []googleapi.ErrorItem{{Reason: "resourceNotReady"}},
		}

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Reason).To(Equal(hyperv1.GCPFirewallWaitingForInfra))
		g.Expect(res.Err).To(BeNil())
	})

	t.Run("When WIF credentials are unavailable, it should degrade without an aggregate error", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		m.wifAvailable = func() (bool, error) { return false, nil }

		res := m.Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Reason).To(Equal(hyperv1.GCPFirewallWaitingForCredentials))
		g.Expect(res.Err).To(BeNil())
		g.Expect(client.insertCalled).To(BeFalse())
	})

	t.Run("When checking WIF availability fails unexpectedly, it should be a hard error", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		m.wifAvailable = func() (bool, error) { return false, errors.New("permission denied reading token") }

		res := m.Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeError))
		g.Expect(res.Err).To(HaveOccurred())
		g.Expect(client.insertCalled).To(BeFalse())
	})

	t.Run("When the API returns 403, it should degrade with an insufficient-permissions reason and no error", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.insertErr = &googleapi.Error{Code: 403, Message: "permission denied"}

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Reason).To(Equal(hyperv1.GCPFirewallInsufficientPermissions))
		g.Expect(res.Err).To(BeNil())
	})

	t.Run("When the VPC cannot be resolved, it should degrade with a waiting-for-infra reason", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.getNetworkErr = notFound()

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Reason).To(Equal(hyperv1.GCPFirewallWaitingForInfra))
		g.Expect(res.Err).To(BeNil())
	})

	t.Run("When insert races and returns AlreadyExists, it should degrade and reconcile next pass", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.insertErr = &googleapi.Error{Code: 409, Message: "already exists"}

		res := testManager(client).Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeDegraded))
		g.Expect(res.Err).To(BeNil())
	})

	t.Run("When creating a missing rule, the provisioned hook runs before the insert", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		var hookCalled, hookRanBeforeInsert bool
		m.SetProvisioningAttemptHook(func(context.Context) error {
			hookCalled = true
			hookRanBeforeInsert = !client.insertCalled
			return nil
		})

		res := m.Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeConverged))
		g.Expect(hookCalled).To(BeTrue())
		g.Expect(hookRanBeforeInsert).To(BeTrue())
		g.Expect(client.insertCalled).To(BeTrue())
	})

	t.Run("When the provisioned hook fails, it aborts without inserting", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		m.SetProvisioningAttemptHook(func(context.Context) error { return errors.New("failed to persist provisioning marker") })

		res := m.Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeError))
		g.Expect(res.Err).To(HaveOccurred())
		g.Expect(client.insertCalled).To(BeFalse())
	})

	t.Run("When an owned rule already exists, the provisioned hook still runs so deletion can trust the marker", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		existing := desiredFirewall(testInfraID, client.network.SelfLink, hyperv1.OVNKubernetes, testNodePortRange)
		existing.Network = client.network.SelfLink
		marker, _ := ownershipMarker(testInfraID)
		existing.Description = marker
		client.firewalls[name] = existing

		m := testManager(client)
		var hookCalled bool
		m.SetProvisioningAttemptHook(func(context.Context) error { hookCalled = true; return nil })

		res := m.Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeConverged))
		g.Expect(hookCalled).To(BeTrue())
		g.Expect(client.insertCalled).To(BeFalse())
	})

	t.Run("When the provisioned hook fails on an existing owned rule, it does not patch", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		existing := desiredFirewall(testInfraID, client.network.SelfLink, hyperv1.OVNKubernetes, testNodePortRange)
		existing.Network = client.network.SelfLink
		marker, _ := ownershipMarker(testInfraID)
		existing.Description = marker
		existing.SourceRanges = []string{"10.0.0.0/8"} // drift that would otherwise trigger a patch
		client.firewalls[name] = existing

		m := testManager(client)
		m.SetProvisioningAttemptHook(func(context.Context) error { return errors.New("failed to persist provisioning marker") })

		res := m.Reconcile(ctx)
		g.Expect(res.Status).To(Equal(OutcomeError))
		g.Expect(res.Err).To(HaveOccurred())
		g.Expect(client.patchCalled).To(BeFalse())
	})
}

func TestFirewallManagerDelete(t *testing.T) {
	ctx := context.Background()

	// retrieveError builds the terminal token-exchange error the oauth2 layer
	// returns when the customer's WIF pool/provider/service account is gone.
	retrieveError := func(code int) error {
		return &oauth2.RetrieveError{
			Response: &http.Response{StatusCode: code},
			Body:     []byte(`{"error":"invalid_grant","error_description":"pool does not exist"}`),
		}
	}

	t.Run("When the owned rule exists, it should delete it", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		marker, _ := ownershipMarker(testInfraID)
		client.firewalls[name] = &compute.Firewall{Name: name, Description: marker, Network: client.network.SelfLink, Direction: "INGRESS"}

		err := testManager(client).Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeTrue())
		g.Expect(client.firewalls).ToNot(HaveKey(name))
	})

	t.Run("When the rule is already missing, it should succeed", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()

		err := testManager(client).Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
	})

	t.Run("When the rule is not owned by CPO, it should skip deletion terminally and not error", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		client.firewalls[name] = &compute.Firewall{Name: name, Description: "not ours"}

		// An ownership conflict is terminal: retrying can never change ownership,
		// so Delete must not error (which would retain the finalizer forever). It
		// leaves the rule untouched and lets deletion finish.
		err := testManager(client).Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
		g.Expect(client.firewalls).To(HaveKey(name))
	})

	t.Run("When an owned rule is in the wrong VPC, it should skip deletion terminally and not error", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		marker, _ := ownershipMarker(testInfraID)
		client.firewalls[name] = &compute.Firewall{
			Name:        name,
			Network:     "projects/" + testProject + "/global/networks/some-other-vpc",
			Direction:   "INGRESS",
			Description: marker,
		}

		// The marker alone does not prove this is our rule if the infra ID was
		// reused in a different VPC. Retrying can never change which VPC the rule
		// lives in, so this must be a terminal skip, not an error.
		err := testManager(client).Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
		g.Expect(client.firewalls).To(HaveKey(name))
	})

	t.Run("When the derived name is invalid, it should skip deletion and not error", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		m.infraID = "infra-" + strings.Repeat("a", 60)

		// The rule could never have been created, so deletion is a no-op that must
		// not wedge finalization.
		err := m.Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
	})

	t.Run("When WIF credentials are unavailable and no skip reason is given, it should error so the finalizer is retained", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		m.wifAvailable = func() (bool, error) { return false, nil }

		err := m.Delete(ctx, "")
		g.Expect(err).To(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
	})

	t.Run("When WIF credentials are unavailable but a skip reason is given, it should skip deletion and not error", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		m.wifAvailable = func() (bool, error) { return false, nil }

		err := m.Delete(ctx, "the rule was never created")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
	})

	t.Run("When the client build fails unexpectedly, it should error regardless of a skip reason", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		m := testManager(client)
		m.wifAvailable = func() (bool, error) { return false, errors.New("permission denied reading token") }

		err := m.Delete(ctx, "the rule was never created")
		g.Expect(err).To(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
	})

	t.Run("When getting the rule fails with a WIF exchange failure, it should skip terminally", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.getFirewallErr = fmt.Errorf("failed to get firewall rule: %w", retrieveError(http.StatusBadRequest))

		logSink := &testutil.RecordingLogSink{}
		err := testManagerWithLogger(client, logr.New(logSink)).Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
		// The skip WARNING is the durable record of what may remain: rule name,
		// project, and a stable reason — not raw provider error text.
		joined := strings.Join(logSink.InfoMsgs, "\n")
		g.Expect(joined).To(ContainSubstring("WARNING: skipped deleting managed worker firewall rule"))
		g.Expect(joined).To(ContainSubstring(firewallRuleName(testInfraID)))
		g.Expect(joined).To(ContainSubstring(testProject))
		g.Expect(joined).To(ContainSubstring("the customer workload identity is permanently unavailable"))
		g.Expect(joined).ToNot(ContainSubstring("invalid_grant"))
	})

	t.Run("When getting the rule fails because the project is deleted, it should skip terminally", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.getFirewallErr = &googleapi.Error{
			Code:    http.StatusForbidden,
			Message: "permission denied",
			Errors:  []googleapi.ErrorItem{{Reason: "PROJECT_DELETED"}},
		}

		logSink := &testutil.RecordingLogSink{}
		err := testManagerWithLogger(client, logr.New(logSink)).Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
		joined := strings.Join(logSink.InfoMsgs, "\n")
		g.Expect(joined).To(ContainSubstring("the customer GCP project is deleted or suspended"))
	})

	t.Run("When resolving the VPC fails with a WIF exchange failure, it should skip terminally", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		marker, _ := ownershipMarker(testInfraID)
		client.firewalls[name] = &compute.Firewall{Name: name, Description: marker, Network: client.network.SelfLink, Direction: "INGRESS"}
		client.getNetworkErr = retrieveError(http.StatusBadRequest)

		err := testManager(client).Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
		g.Expect(client.firewalls).To(HaveKey(name))
	})

	t.Run("When deleting the rule fails with a WIF exchange failure, it should skip terminally", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		name := firewallRuleName(testInfraID)
		marker, _ := ownershipMarker(testInfraID)
		client.firewalls[name] = &compute.Firewall{Name: name, Description: marker, Network: client.network.SelfLink, Direction: "INGRESS"}
		client.deleteErr = fmt.Errorf("failed to delete firewall rule: %w", retrieveError(http.StatusBadRequest))

		err := testManager(client).Delete(ctx, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(client.firewalls).To(HaveKey(name))
	})

	t.Run("When a plain 403 is returned, it should error so the finalizer is retained and deletion retries", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.getFirewallErr = &googleapi.Error{Code: http.StatusForbidden, Message: "permission denied"}

		// A plain IAM 403 on a live project is fixable by the customer; it must
		// not be treated as project deletion.
		err := testManager(client).Delete(ctx, "")
		g.Expect(err).To(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
	})

	t.Run("When the exchange failure is ambiguous, it should error so the finalizer is retained and deletion retries", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.getFirewallErr = fmt.Errorf("failed to get firewall rule: %w", &oauth2.RetrieveError{
			Response: &http.Response{StatusCode: http.StatusBadRequest},
			Body:     []byte(`{"error":"invalid_grant","error_description":"subject token is invalid"}`),
		})

		// A 400 invalid_grant without a gone-signal is also what a stale
		// subject token produces; it must not terminally skip cleanup.
		err := testManager(client).Delete(ctx, "")
		g.Expect(err).To(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
	})

	t.Run("When a 5xx exchange error is returned, it should error so deletion retries", func(t *testing.T) {
		g := NewWithT(t)
		client := newFakeClient()
		client.getFirewallErr = fmt.Errorf("failed to get firewall rule: %w", retrieveError(http.StatusInternalServerError))

		err := testManager(client).Delete(ctx, "")
		g.Expect(err).To(HaveOccurred())
		g.Expect(client.deleteCalled).To(BeFalse())
	})
}
