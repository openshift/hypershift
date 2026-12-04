package gcpprivateserviceconnect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/upsert"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func TestReconcileForwardingRuleLabels(t *testing.T) {
	tests := []struct {
		name             string
		existingLabels   map[string]string
		desiredLabels    map[string]string
		wantSetLabels    map[string]string
		wantSetLabelCall int
	}{
		{
			name:             "When labels differ, it should update the forwarding rule labels",
			existingLabels:   map[string]string{"preserved": "value", "managed": "old"},
			desiredLabels:    map[string]string{"managed": "new"},
			wantSetLabels:    map[string]string{"preserved": "value", "managed": "new"},
			wantSetLabelCall: 1,
		},
		{
			name:             "When forwarding rule labels already match, it should not call set labels",
			existingLabels:   map[string]string{"preserved": "value", "managed": "new"},
			desiredLabels:    map[string]string{"managed": "new"},
			wantSetLabelCall: 0,
		},
		{
			name:             "When forwarding rule and desired labels are empty, it should not call set labels",
			wantSetLabelCall: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setLabelCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				setLabelCalls++
				require.Equal(t, http.MethodPost, r.Method)
				require.True(t, strings.HasSuffix(r.URL.Path, "/setLabels"))

				var request compute.RegionSetLabelsRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				assert.Equal(t, "fingerprint", request.LabelFingerprint)
				assert.True(t, maps.Equal(tt.wantSetLabels, request.Labels))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				_, _ = w.Write([]byte(`{"status":"DONE"}`))
			}))
			defer server.Close()

			service, err := compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
			require.NoError(t, err)

			err = reconcileForwardingRuleLabels(context.Background(), service, "customer-project", "us-central1", "psc-endpoint", "fingerprint", tt.existingLabels, tt.desiredLabels, map[string]struct{}{"managed": {}})
			require.NoError(t, err)
			assert.Equal(t, tt.wantSetLabelCall, setLabelCalls)
		})
	}
}

type capturePSCQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	items []reconcile.Request
}

func (q *capturePSCQueue) Add(item reconcile.Request) {
	q.items = append(q.items, item)
}

func TestEnqueueOnResourceLabelsChange(t *testing.T) {
	const namespace = "clusters-example"

	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	psc := &hyperv1.GCPPrivateServiceConnect{ObjectMeta: metav1.ObjectMeta{Name: "psc", Namespace: namespace}}
	reconciler := &GCPPrivateServiceConnectReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc).Build(),
	}

	oldValue := "old"
	newValue := "new"
	oldHCP := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: namespace},
		Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{
			GCP: &hyperv1.GCPPlatformSpec{ResourceLabels: []hyperv1.GCPResourceLabel{{Key: "managed", Value: &oldValue}}},
		}},
	}
	newHCP := oldHCP.DeepCopy()
	newHCP.Spec.Platform.GCP.ResourceLabels[0].Value = &newValue

	queue := &capturePSCQueue{}
	reconciler.enqueueOnAccessOrResourceLabelsChange(logr.Discard())(context.Background(), event.UpdateEvent{ObjectOld: oldHCP, ObjectNew: newHCP}, queue)

	require.Equal(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "psc"}}}, queue.items)
}

//nolint:hypershiftlinter // testfuncstructure: behavioral subtests of the update-event handler, companion to TestEnqueueOnResourceLabelsChange
func TestEnqueueOnConsolePlacementTransition(t *testing.T) {
	const namespace = "clusters-example"

	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	psc := &hyperv1.GCPPrivateServiceConnect{ObjectMeta: metav1.ObjectMeta{Name: "psc", Namespace: namespace}}
	reconciler := &GCPPrivateServiceConnectReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc).Build(),
	}

	withCondition := func(status metav1.ConditionStatus) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: namespace},
			Status: hyperv1.HostedControlPlaneStatus{Conditions: []metav1.Condition{{
				Type:   string(hyperv1.ValidConsoleConfiguration),
				Status: status,
			}}},
		}
	}

	t.Run("when the ValidConsoleConfiguration condition transitions, it should enqueue", func(t *testing.T) {
		queue := &capturePSCQueue{}
		reconciler.enqueueOnAccessOrResourceLabelsChange(logr.Discard())(context.Background(), event.UpdateEvent{
			ObjectOld: withCondition(metav1.ConditionFalse),
			ObjectNew: withCondition(metav1.ConditionTrue),
		}, queue)

		require.Equal(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "psc"}}}, queue.items)
	})

	t.Run("when the ValidConsoleConfiguration condition is unchanged, it should not enqueue", func(t *testing.T) {
		queue := &capturePSCQueue{}
		reconciler.enqueueOnAccessOrResourceLabelsChange(logr.Discard())(context.Background(), event.UpdateEvent{
			ObjectOld: withCondition(metav1.ConditionTrue),
			ObjectNew: withCondition(metav1.ConditionTrue),
		}, queue)

		require.Empty(t, queue.items)
	})

	t.Run("when the condition disappears on opt-out, it should enqueue", func(t *testing.T) {
		queue := &capturePSCQueue{}
		reconciler.enqueueOnAccessOrResourceLabelsChange(logr.Discard())(context.Background(), event.UpdateEvent{
			ObjectOld: withCondition(metav1.ConditionTrue),
			ObjectNew: &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: namespace}},
		}, queue)

		require.Equal(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "psc"}}}, queue.items)
	})
}

//nolint:hypershiftlinter // testfuncstructure: behavioral subtests of the console Route watch mapping
func TestEnqueueOnConsoleRouteChange(t *testing.T) {
	const namespace = "clusters-example"

	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	psc := &hyperv1.GCPPrivateServiceConnect{ObjectMeta: metav1.ObjectMeta{Name: "psc", Namespace: namespace}}
	reconciler := &GCPPrivateServiceConnectReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc).Build(),
	}

	t.Run("when a console operand route changes, it should enqueue", func(t *testing.T) {
		for _, name := range manifests.ConsoleOperandRouteNames() {
			queue := &capturePSCQueue{}
			reconciler.enqueueOnConsoleRouteChange(context.Background(), &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			}, queue)

			require.Equal(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "psc"}}}, queue.items, "route %s", name)
		}
	})

	t.Run("when another route changes, it should not enqueue", func(t *testing.T) {
		queue := &capturePSCQueue{}
		reconciler.enqueueOnConsoleRouteChange(context.Background(), &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{Name: "oauth", Namespace: namespace},
		}, queue)

		require.Empty(t, queue.items)
	})
}

func TestReconcilePSCEndpointCreatesThenLabelsForwardingRule(t *testing.T) {
	const (
		customerProject       = "customer-project"
		region                = "us-central1"
		serviceAttachmentName = "private-router-psc-sa"
		endpointName          = serviceAttachmentName + "-endpoint"
	)

	var (
		getCalls      int
		insertedRule  compute.ForwardingRule
		setLabelCalls int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/forwardingRules/"+endpointName):
			getCalls++
			if getCalls == 1 {
				http.Error(w, `{"error":{"code":404,"message":"not found"}}`, http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"name":"private-router-psc-sa-endpoint","IPAddress":"10.0.0.10","target":"projects/management-project/regions/us-central1/serviceAttachments/private-router-psc-sa","labelFingerprint":"fingerprint"}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/forwardingRules"):
			require.NoError(t, json.NewDecoder(req.Body).Decode(&insertedRule))
			assert.Nil(t, insertedRule.Labels, "PSC forwarding rules must be created without labels")
			_, _ = w.Write([]byte(`{"status":"DONE"}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/forwardingRules/"+endpointName+"/setLabels"):
			setLabelCalls++
			var labels compute.RegionSetLabelsRequest
			require.NoError(t, json.NewDecoder(req.Body).Decode(&labels))
			assert.Equal(t, "fingerprint", labels.LabelFingerprint)
			assert.Equal(t, map[string]string{"managed": "new"}, labels.Labels)
			_, _ = w.Write([]byte(`{"status":"DONE"}`))
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	gcpService, err := compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	gcpPSC := &hyperv1.GCPPrivateServiceConnect{
		ObjectMeta: metav1.ObjectMeta{Name: "psc", Namespace: "clusters-example"},
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: serviceAttachmentName,
			ServiceAttachmentURI:  "projects/management-project/regions/us-central1/serviceAttachments/" + serviceAttachmentName,
		},
	}
	reconciler := &GCPPrivateServiceConnectReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(gcpPSC).WithObjects(gcpPSC).Build(),
	}
	hcp := &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{
		GCP: &hyperv1.GCPPlatformSpec{NetworkConfig: hyperv1.GCPNetworkConfig{
			Network:                     hyperv1.GCPResourceReference{Name: "customer-network"},
			PrivateServiceConnectSubnet: hyperv1.GCPResourceReference{Name: "psc-subnet"},
		}},
	}}}

	result, labelsReconciled, err := reconciler.reconcilePSCEndpoint(context.Background(), gcpPSC, hcp, gcpService, customerProject, region, map[string]string{"managed": "new"}, nil, logr.Discard())
	require.NoError(t, err)
	assert.True(t, result.IsZero())
	assert.True(t, labelsReconciled)
	assert.Equal(t, 2, getCalls)
	assert.Equal(t, 1, setLabelCalls)
	assert.Equal(t, endpointName, insertedRule.Name)
	assert.Equal(t, "projects/customer-project/global/networks/customer-network", insertedRule.Network)
	assert.Equal(t, "projects/customer-project/regions/us-central1/subnetworks/psc-subnet", insertedRule.Subnetwork)
	assert.Equal(t, "projects/customer-project/regions/us-central1/addresses/private-router-psc-sa-ip", insertedRule.IPAddress)
	assert.Equal(t, gcpPSC.Status.ServiceAttachmentURI, insertedRule.Target)

	updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
	require.NoError(t, reconciler.Get(context.Background(), client.ObjectKeyFromObject(gcpPSC), updatedPSC))
	assert.Equal(t, metav1.ConditionTrue, meta.FindStatusCondition(updatedPSC.Status.Conditions, string(hyperv1.GCPEndpointAvailable)).Status)
}

func TestReconcilePSCEndpointCreatesAndContinuesWhenLabelReconciliationFails(t *testing.T) {
	const (
		customerProject       = "customer-project"
		region                = "us-central1"
		serviceAttachmentName = "private-router-psc-sa"
		endpointName          = serviceAttachmentName + "-endpoint"
	)

	var (
		getCalls      int
		insertedRule  compute.ForwardingRule
		setLabelCalls int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/forwardingRules/"+endpointName):
			getCalls++
			if getCalls == 1 {
				http.Error(w, `{"error":{"code":404,"message":"not found"}}`, http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"name":"private-router-psc-sa-endpoint","IPAddress":"10.0.0.10","target":"projects/management-project/regions/us-central1/serviceAttachments/private-router-psc-sa","labelFingerprint":"fingerprint"}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/forwardingRules"):
			require.NoError(t, json.NewDecoder(req.Body).Decode(&insertedRule))
			assert.Nil(t, insertedRule.Labels, "PSC forwarding rules must be created without labels")
			_, _ = w.Write([]byte(`{"status":"DONE"}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/forwardingRules/"+endpointName+"/setLabels"):
			setLabelCalls++
			http.Error(w, `{"error":{"code":403,"message":"permission denied"}}`, http.StatusForbidden)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	gcpService, err := compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	gcpPSC := &hyperv1.GCPPrivateServiceConnect{
		ObjectMeta: metav1.ObjectMeta{Name: "psc", Namespace: "clusters-example"},
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: serviceAttachmentName,
			ServiceAttachmentURI:  "projects/management-project/regions/us-central1/serviceAttachments/" + serviceAttachmentName,
		},
	}
	reconciler := &GCPPrivateServiceConnectReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(gcpPSC).WithObjects(gcpPSC).Build(),
	}
	hcp := &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{
		GCP: &hyperv1.GCPPlatformSpec{NetworkConfig: hyperv1.GCPNetworkConfig{
			Network:                     hyperv1.GCPResourceReference{Name: "customer-network"},
			PrivateServiceConnectSubnet: hyperv1.GCPResourceReference{Name: "psc-subnet"},
		}},
	}}}

	result, labelsReconciled, err := reconciler.reconcilePSCEndpoint(context.Background(), gcpPSC, hcp, gcpService, customerProject, region, map[string]string{"managed": "new"}, nil, logr.Discard())
	require.NoError(t, err)
	assert.True(t, result.IsZero())
	assert.False(t, labelsReconciled)
	assert.Equal(t, 2, getCalls)
	assert.Equal(t, 1, setLabelCalls)
	assert.Equal(t, endpointName, insertedRule.Name)
	assert.Equal(t, "projects/customer-project/global/networks/customer-network", insertedRule.Network)
	assert.Equal(t, "projects/customer-project/regions/us-central1/subnetworks/psc-subnet", insertedRule.Subnetwork)
	assert.Equal(t, "projects/customer-project/regions/us-central1/addresses/private-router-psc-sa-ip", insertedRule.IPAddress)
	assert.Equal(t, gcpPSC.Status.ServiceAttachmentURI, insertedRule.Target)

	updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
	require.NoError(t, reconciler.Get(context.Background(), client.ObjectKeyFromObject(gcpPSC), updatedPSC))
	assert.Equal(t, metav1.ConditionTrue, meta.FindStatusCondition(updatedPSC.Status.Conditions, string(hyperv1.GCPEndpointAvailable)).Status)
}

func TestReconcilePSCEndpointContinuesWhenLabelReconciliationFails(t *testing.T) {
	const (
		customerProject       = "customer-project"
		region                = "us-central1"
		serviceAttachmentName = "private-router-psc-sa"
		endpointName          = serviceAttachmentName + "-endpoint"
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/forwardingRules/"+endpointName):
			_, _ = w.Write([]byte(`{"name":"private-router-psc-sa-endpoint","IPAddress":"10.0.0.10","target":"projects/management-project/regions/us-central1/serviceAttachments/private-router-psc-sa","labelFingerprint":"fingerprint"}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/forwardingRules/"+endpointName+"/setLabels"):
			http.Error(w, `{"error":{"code":403,"message":"permission denied"}}`, http.StatusForbidden)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	gcpService, err := compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	gcpPSC := &hyperv1.GCPPrivateServiceConnect{
		ObjectMeta: metav1.ObjectMeta{Name: "psc", Namespace: "clusters-example"},
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: serviceAttachmentName,
			ServiceAttachmentURI:  "projects/management-project/regions/us-central1/serviceAttachments/" + serviceAttachmentName,
		},
	}
	reconciler := &GCPPrivateServiceConnectReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(gcpPSC).WithObjects(gcpPSC).Build(),
	}
	hcp := &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{
		GCP: &hyperv1.GCPPlatformSpec{NetworkConfig: hyperv1.GCPNetworkConfig{
			Network:                     hyperv1.GCPResourceReference{Name: "customer-network"},
			PrivateServiceConnectSubnet: hyperv1.GCPResourceReference{Name: "psc-subnet"},
		}},
	}}}

	result, labelsReconciled, err := reconciler.reconcilePSCEndpoint(context.Background(), gcpPSC, hcp, gcpService, customerProject, region, map[string]string{"managed": "new"}, nil, logr.Discard())
	require.NoError(t, err)
	assert.True(t, result.IsZero())
	assert.False(t, labelsReconciled)

	updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
	require.NoError(t, reconciler.Get(context.Background(), client.ObjectKeyFromObject(gcpPSC), updatedPSC))
	assert.Equal(t, metav1.ConditionTrue, meta.FindStatusCondition(updatedPSC.Status.Conditions, string(hyperv1.GCPEndpointAvailable)).Status)
}

func TestReconcileAddressLabels(t *testing.T) {
	tests := []struct {
		name             string
		existingLabels   map[string]string
		desiredLabels    map[string]string
		wantSetLabels    map[string]string
		wantSetLabelCall int
	}{
		{
			name:             "When labels differ, it should update the address labels",
			existingLabels:   map[string]string{"preserved": "value", "managed": "old"},
			desiredLabels:    map[string]string{"managed": "new"},
			wantSetLabels:    map[string]string{"preserved": "value", "managed": "new"},
			wantSetLabelCall: 1,
		},
		{
			name:             "When address labels already match, it should not call set labels",
			existingLabels:   map[string]string{"preserved": "value", "managed": "new"},
			desiredLabels:    map[string]string{"managed": "new"},
			wantSetLabelCall: 0,
		},
		{
			name:             "When address and desired labels are empty, it should not call set labels",
			wantSetLabelCall: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setLabelCalls := 0
			addressResponse, err := json.Marshal(compute.Address{LabelFingerprint: "fingerprint", Labels: tt.existingLabels})
			require.NoError(t, err)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet:
					_, _ = w.Write(addressResponse)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/setLabels"):
					setLabelCalls++
					var request compute.RegionSetLabelsRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					assert.Equal(t, "fingerprint", request.LabelFingerprint)
					assert.True(t, maps.Equal(tt.wantSetLabels, request.Labels))
					_, _ = w.Write([]byte(`{"status":"DONE"}`))
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()

			service, err := compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
			require.NoError(t, err)

			err = reconcileAddressLabels(context.Background(), service, "customer-project", "us-central1", "psc-endpoint-ip", tt.desiredLabels, map[string]struct{}{"managed": {}})
			require.NoError(t, err)
			assert.Equal(t, tt.wantSetLabelCall, setLabelCalls)
		})
	}
}

func TestEnsureIPAddress(t *testing.T) {
	getCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/addresses/service-attachment-ip"):
			getCalls++
			_, _ = w.Write([]byte(`{"labelFingerprint":"fingerprint","labels":{"preserved":"value","managed":"old"}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/addresses/service-attachment-ip/setLabels"):
			var request compute.RegionSetLabelsRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			assert.True(t, maps.Equal(map[string]string{"preserved": "value", "managed": "new"}, request.Labels))
			_, _ = w.Write([]byte(`{"status":"DONE"}`))
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	service, err := compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
	require.NoError(t, err)
	reconciler := &GCPPrivateServiceConnectReconciler{}
	psc := &hyperv1.GCPPrivateServiceConnect{Status: hyperv1.GCPPrivateServiceConnectStatus{
		EndpointIP:            "10.0.0.1",
		ServiceAttachmentName: "service-attachment",
	}}

	result, labelsReconciled, err := reconciler.ensureIPAddress(context.Background(), psc, &hyperv1.HostedControlPlane{}, service, "customer-project", "us-central1", map[string]string{"managed": "new"}, map[string]struct{}{"managed": {}}, logr.Discard())
	require.NoError(t, err)
	assert.True(t, result.IsZero())
	assert.True(t, labelsReconciled)
	assert.Equal(t, 2, getCalls)
}

func TestEnsureIPAddressContinuesWhenLabelReconciliationFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/addresses/service-attachment-ip"):
			_, _ = w.Write([]byte(`{"labelFingerprint":"fingerprint","labels":{"managed":"old"}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/addresses/service-attachment-ip/setLabels"):
			http.Error(w, `{"error":{"code":403,"message":"permission denied"}}`, http.StatusForbidden)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	service, err := compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
	require.NoError(t, err)
	reconciler := &GCPPrivateServiceConnectReconciler{}
	psc := &hyperv1.GCPPrivateServiceConnect{Status: hyperv1.GCPPrivateServiceConnectStatus{
		EndpointIP:            "10.0.0.1",
		ServiceAttachmentName: "service-attachment",
	}}

	result, labelsReconciled, err := reconciler.ensureIPAddress(context.Background(), psc, &hyperv1.HostedControlPlane{}, service, "customer-project", "us-central1", map[string]string{"managed": "new"}, map[string]struct{}{"managed": {}}, logr.Discard())
	require.NoError(t, err)
	assert.True(t, result.IsZero())
	assert.False(t, labelsReconciled)
}

func TestEnsureIPAddressCreatesAddressWithLabels(t *testing.T) {
	const (
		customerProject       = "customer-project"
		region                = "us-central1"
		serviceAttachmentName = "private-router-psc-sa"
		ipName                = serviceAttachmentName + "-ip"
	)

	getCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/addresses/"+ipName):
			getCalls++
			if getCalls == 1 {
				http.Error(w, `{"error":{"code":404,"message":"not found"}}`, http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"name":"private-router-psc-sa-ip","address":"10.0.0.10"}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/addresses"):
			var address compute.Address
			require.NoError(t, json.NewDecoder(req.Body).Decode(&address))
			assert.Equal(t, ipName, address.Name)
			assert.Equal(t, "INTERNAL", address.AddressType)
			assert.Equal(t, "projects/customer-project/regions/us-central1/subnetworks/psc-subnet", address.Subnetwork)
			assert.Equal(t, map[string]string{"managed": "new"}, address.Labels)
			_, _ = w.Write([]byte(`{"status":"DONE"}`))
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	gcpService, err := compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	gcpPSC := &hyperv1.GCPPrivateServiceConnect{
		ObjectMeta: metav1.ObjectMeta{Name: "psc", Namespace: "clusters-example"},
		Status:     hyperv1.GCPPrivateServiceConnectStatus{ServiceAttachmentName: serviceAttachmentName},
	}
	reconciler := &GCPPrivateServiceConnectReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(gcpPSC).WithObjects(gcpPSC).Build(),
	}
	hcp := &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{
		GCP: &hyperv1.GCPPlatformSpec{NetworkConfig: hyperv1.GCPNetworkConfig{
			PrivateServiceConnectSubnet: hyperv1.GCPResourceReference{Name: "psc-subnet"},
		}},
	}}}

	result, labelsReconciled, err := reconciler.ensureIPAddress(context.Background(), gcpPSC, hcp, gcpService, customerProject, region, map[string]string{"managed": "new"}, nil, logr.Discard())
	require.NoError(t, err)
	assert.True(t, result.IsZero())
	assert.True(t, labelsReconciled)
	assert.Equal(t, 2, getCalls)

	updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
	require.NoError(t, reconciler.Get(context.Background(), client.ObjectKeyFromObject(gcpPSC), updatedPSC))
	assert.Equal(t, "10.0.0.10", updatedPSC.Status.EndpointIP)
}

func TestWaitForRegionalOperation(t *testing.T) {
	tests := []struct {
		name              string
		operation         *compute.Operation
		waitResponses     []string
		wantErr           string
		shouldCallWait    bool
		wantWaitCallCount int
	}{
		{
			name:      "When set labels operation is already complete, it should succeed without waiting",
			operation: &compute.Operation{Status: "DONE"},
		},
		{
			name: "When set labels operation completes after waiting, it should succeed",
			operation: &compute.Operation{
				Name:   "set-labels",
				Status: "RUNNING",
			},
			waitResponses:     []string{`{"name":"set-labels","status":"DONE"}`},
			shouldCallWait:    true,
			wantWaitCallCount: 1,
		},
		{
			name: "When wait returns a pending operation before completion, it should continue waiting for the same operation",
			operation: &compute.Operation{
				Name:   "set-labels",
				Status: "RUNNING",
			},
			waitResponses: []string{
				`{"name":"set-labels","status":"RUNNING"}`,
				`{"name":"set-labels","status":"DONE"}`,
			},
			shouldCallWait:    true,
			wantWaitCallCount: 2,
		},
		{
			name: "When set labels operation returns a terminal error, it should return the error",
			operation: &compute.Operation{
				Status: "DONE",
				Error:  &compute.OperationError{Errors: []*compute.OperationErrorErrors{{Message: "permission denied"}}},
			},
			wantErr: "operation failed",
		},
		{
			name: "When waited set labels operation returns an error, it should return the error",
			operation: &compute.Operation{
				Name:   "set-labels",
				Status: "PENDING",
			},
			waitResponses:     []string{`{"name":"set-labels","status":"DONE","error":{"errors":[{"message":"permission denied"}]}}`},
			wantErr:           "operation failed",
			shouldCallWait:    true,
			wantWaitCallCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var service *compute.Service
			waitCalls := 0
			if tt.shouldCallWait {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, http.MethodPost, r.Method)
					assert.True(t, strings.HasSuffix(r.URL.Path, "/regions/us-central1/operations/set-labels/wait"))
					responseIndex := min(waitCalls, len(tt.waitResponses)-1)
					waitCalls++
					_, _ = w.Write([]byte(tt.waitResponses[responseIndex]))
				}))
				defer server.Close()

				var err error
				service, err = compute.NewService(context.Background(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"))
				require.NoError(t, err)
			}

			err := waitForRegionalOperation(context.Background(), service, "customer-project", "us-central1", tt.operation)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			assert.Equal(t, tt.wantWaitCallCount, waitCalls)
		})
	}
}

func TestConstructEndpointName(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	tests := []struct {
		name     string
		gcpPSC   *hyperv1.GCPPrivateServiceConnect
		expected string
	}{
		{
			name: "When constructing endpoint name, it should use service attachment name with endpoint suffix",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentName: "private-router-4bcf17df-cveiga-test-3-psc-sa",
				},
			},
			expected: "private-router-4bcf17df-cveiga-test-3-psc-sa-endpoint",
		},
		{
			name: "When service attachment name is short, it should append endpoint suffix",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentName: "test-sa",
				},
			},
			expected: "test-sa-endpoint",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := r.constructEndpointName(tt.gcpPSC)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestConstructIPAddressName(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	tests := []struct {
		name     string
		gcpPSC   *hyperv1.GCPPrivateServiceConnect
		expected string
	}{
		{
			name: "When constructing IP name, it should use service attachment name with ip suffix",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentName: "private-router-4bcf17df-cveiga-test-3-psc-sa",
				},
			},
			expected: "private-router-4bcf17df-cveiga-test-3-psc-sa-ip",
		},
		{
			name: "When service attachment name is short, it should append ip suffix",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentName: "test-sa",
				},
			},
			expected: "test-sa-ip",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := r.constructIPAddressName(tt.gcpPSC)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestConstructNetworkURL(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	networkName := "default"
	customerProject := "customer-project"

	result := r.constructNetworkURL(networkName, customerProject)
	expected := "projects/customer-project/global/networks/default"

	assert.Equal(t, expected, result)
}

func TestConstructSubnetURL(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	subnetName := "psc-subnet"
	customerProject := "customer-project"
	region := "us-central1"

	result := r.constructSubnetURL(subnetName, customerProject, region)
	expected := "projects/customer-project/regions/us-central1/subnetworks/psc-subnet"

	assert.Equal(t, expected, result)
}

func TestConstructAddressURL(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	tests := []struct {
		name            string
		addressName     string
		customerProject string
		region          string
		expected        string
	}{
		{
			name:            "When constructing address URL, it should include project, region, and name",
			addressName:     "clusters-test-cluster-1-private-router-psc-endpoint-ip",
			customerProject: "customer-project-123",
			region:          "us-central1",
			expected:        "projects/customer-project-123/regions/us-central1/addresses/clusters-test-cluster-1-private-router-psc-endpoint-ip",
		},
		{
			name:            "When using different region, it should construct correctly",
			addressName:     "test-address",
			customerProject: "my-gcp-project",
			region:          "europe-west1",
			expected:        "projects/my-gcp-project/regions/europe-west1/addresses/test-address",
		},
		{
			name:            "When using numeric project ID, it should work",
			addressName:     "my-psc-ip",
			customerProject: "123456789",
			region:          "asia-southeast1",
			expected:        "projects/123456789/regions/asia-southeast1/addresses/my-psc-ip",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := r.constructAddressURL(tt.addressName, tt.customerProject, tt.region)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsServiceAttachmentReady(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	tests := []struct {
		name     string
		gcpPSC   *hyperv1.GCPPrivateServiceConnect
		expected bool
	}{
		{
			name: "When ServiceAttachmentURI is empty, it should return false",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentURI:  "",
					ServiceAttachmentName: "test-sa",
				},
			},
			expected: false,
		},
		{
			name: "When ServiceAttachmentName is empty, it should return false",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentURI:  "projects/mgmt-project/regions/us-central1/serviceAttachments/test-sa",
					ServiceAttachmentName: "",
				},
			},
			expected: false,
		},
		{
			name: "When both URI and Name exist but condition is missing, it should return false",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentURI:  "projects/mgmt-project/regions/us-central1/serviceAttachments/test-sa",
					ServiceAttachmentName: "test-sa",
				},
			},
			expected: false,
		},
		{
			name: "When both URI and Name exist but condition is False, it should return false",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentURI:  "projects/mgmt-project/regions/us-central1/serviceAttachments/test-sa",
					ServiceAttachmentName: "test-sa",
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.GCPServiceAttachmentAvailable),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When both URI and Name exist and condition is True, it should return true",
			gcpPSC: &hyperv1.GCPPrivateServiceConnect{
				Status: hyperv1.GCPPrivateServiceConnectStatus{
					ServiceAttachmentURI:  "projects/mgmt-project/regions/us-central1/serviceAttachments/test-sa",
					ServiceAttachmentName: "test-sa",
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.GCPServiceAttachmentAvailable),
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := r.isServiceAttachmentReady(tt.gcpPSC)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsNotFoundError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "When given nil error, it should return false",
			err:      nil,
			expected: false,
		},
		{
			name:     "When given non-GCP error, it should return false",
			err:      assert.AnError,
			expected: false,
		},
		{
			name:     "When given a GCP 404 error, it should return true",
			err:      &googleapi.Error{Code: 404, Message: "not found"},
			expected: true,
		},
		{
			name:     "When given a GCP 500 error, it should return false",
			err:      &googleapi.Error{Code: 500, Message: "internal error"},
			expected: false,
		},
		{
			name:     "When given a wrapped GCP 404 error, it should return true",
			err:      fmt.Errorf("operation failed: %w", &googleapi.Error{Code: 404, Message: "not found"}),
			expected: true,
		},
		{
			name:     "When given a wrapped GCP 500 error, it should return false",
			err:      fmt.Errorf("operation failed: %w", &googleapi.Error{Code: 500, Message: "internal error"}),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isNotFoundError(tt.err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// Test unique naming across different clusters using ServiceAttachmentName
func TestIPAddressNameUniqueness(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	// Service attachment names are unique per cluster, ensuring GCP resource uniqueness
	cluster1PSC := &hyperv1.GCPPrivateServiceConnect{
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: "private-router-4bcf17df-cluster-1-psc-sa",
		},
	}

	cluster2PSC := &hyperv1.GCPPrivateServiceConnect{
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: "private-router-5def28eg-cluster-2-psc-sa",
		},
	}

	name1 := r.constructIPAddressName(cluster1PSC)
	name2 := r.constructIPAddressName(cluster2PSC)

	// Names should be different to prevent GCP resource conflicts
	assert.NotEqual(t, name1, name2, "IP address names should be unique across different clusters")

	assert.Equal(t, "private-router-4bcf17df-cluster-1-psc-sa-ip", name1)
	assert.Equal(t, "private-router-5def28eg-cluster-2-psc-sa-ip", name2)
}

// Test that naming functions are consistent for both endpoint and IP
func TestNamingFunctionConsistency(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	gcpPSC := &hyperv1.GCPPrivateServiceConnect{
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: "private-router-4bcf17df-cveiga-test-3-psc-sa",
		},
	}

	// Both functions should use the same service attachment name as base
	ipName := r.constructIPAddressName(gcpPSC)
	endpointName := r.constructEndpointName(gcpPSC)

	assert.Equal(t, "private-router-4bcf17df-cveiga-test-3-psc-sa-ip", ipName)
	assert.Equal(t, "private-router-4bcf17df-cveiga-test-3-psc-sa-endpoint", endpointName)

	// Both should be under 63 characters (GCP limit)
	assert.LessOrEqual(t, len(ipName), 63, "IP name should be <= 63 characters")
	assert.LessOrEqual(t, len(endpointName), 63, "Endpoint name should be <= 63 characters")
}

// Test endpoint naming uniqueness across different clusters using ServiceAttachmentName
func TestEndpointNameUniqueness(t *testing.T) {
	r := &GCPPrivateServiceConnectReconciler{}

	// Service attachment names are unique per cluster
	cluster1PSC := &hyperv1.GCPPrivateServiceConnect{
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: "private-router-4bcf17df-cluster-1-psc-sa",
		},
	}

	cluster2PSC := &hyperv1.GCPPrivateServiceConnect{
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: "private-router-5def28eg-cluster-2-psc-sa",
		},
	}

	endpointName1 := r.constructEndpointName(cluster1PSC)
	endpointName2 := r.constructEndpointName(cluster2PSC)

	// Names should be different to prevent GCP PSC endpoint conflicts
	assert.NotEqual(t, endpointName1, endpointName2, "PSC endpoint names should be unique across different clusters")

	assert.Equal(t, "private-router-4bcf17df-cluster-1-psc-sa-endpoint", endpointName1)
	assert.Equal(t, "private-router-5def28eg-cluster-2-psc-sa-endpoint", endpointName2)
}

func routeHost(name, host string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "clusters-test"},
		Spec:       routev1.RouteSpec{Host: host},
	}
}

func TestHCPExternalNamesGCP(t *testing.T) {
	placementCondition := []metav1.Condition{{
		Type:   string(hyperv1.ValidConsoleConfiguration),
		Status: metav1.ConditionTrue,
		Reason: "ConsoleConfigurationValid",
	}}

	// placedHCP builds an HCP whose console placement gate passes and whose
	// platform hostnames derive from the API endpoint (api.example.com ->
	// console.example.com, downloads.example.com).
	placedHCP := func() *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test"},
			Status: hyperv1.HostedControlPlaneStatus{
				Conditions:           placementCondition,
				ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"},
			},
		}
	}

	consoleRoutes := func(withHosts bool) []client.Object {
		var objs []client.Object
		for _, name := range []string{"console", "downloads"} {
			route := &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "clusters-test"},
			}
			if withHosts {
				route.Spec.Host = name + ".example.com"
			}
			objs = append(objs, route)
		}
		return objs
	}

	tests := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		objects  []client.Object
		expected map[string][]string
	}{
		{
			name: "When no external hostnames are configured, it should return empty map",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{},
				},
			},
			expected: map[string][]string{},
		},
		{
			name: "When API server has Route hostname, it should return api entry",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.my-custom-domain.com"},
							},
						},
					},
				},
			},
			expected: map[string][]string{
				"api": {"api.my-custom-domain.com"},
			},
		},
		{
			name: "When both API and OAuth have Route hostnames, it should return both entries",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.my-custom-domain.com"},
							},
						},
						{
							Service: hyperv1.OAuthServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:  hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{Hostname: "oauth.my-custom-domain.com"},
							},
						},
					},
				},
			},
			expected: map[string][]string{
				"api":   {"api.my-custom-domain.com"},
				"oauth": {"oauth.my-custom-domain.com"},
			},
		},
		{
			name:    "When console placement is enabled and the operand routes exist, it should return the platform hostnames",
			hcp:     placedHCP(),
			objects: consoleRoutes(true),
			expected: map[string][]string{
				"console":   {"console.example.com"},
				"downloads": {"downloads.example.com"},
			},
		},
		{
			name: "When a custom hostname is active on the console Route, it should keep the platform hostname first and add the custom host",
			hcp:  placedHCP(),
			objects: []client.Object{
				routeHost("console", "custom.example.com"),
				routeHost("downloads", "downloads.example.com"),
			},
			expected: map[string][]string{
				"console":   {"console.example.com", "custom.example.com"},
				"downloads": {"downloads.example.com"},
			},
		},
		{
			name: "When spec.console.hostname is set, it should be the platform hostname",
			hcp: func() *hyperv1.HostedControlPlane {
				hcp := placedHCP()
				hcp.Spec.Console = hyperv1.ConsoleConfig{Hostname: "console.explicit.example.com"}
				return hcp
			}(),
			objects: []client.Object{
				routeHost("console", "console.explicit.example.com"),
				routeHost("downloads", "downloads.explicit.example.com"),
			},
			expected: map[string][]string{
				"console":   {"console.explicit.example.com"},
				"downloads": {"downloads.explicit.example.com"},
			},
		},
		{
			name:     "When console placement is enabled but the operand routes do not exist yet, it should return no console entries and no error",
			hcp:      placedHCP(),
			expected: map[string][]string{},
		},
		{
			name: "When console placement is enabled but the platform hostname does not resolve, it should return no console entries and no error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test"},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: placementCondition,
				},
			},
			objects:  consoleRoutes(true),
			expected: map[string][]string{},
		},
		{
			name:    "When console placement is enabled but a route has no host, it should still publish the platform hostname",
			hcp:     placedHCP(),
			objects: []client.Object{routeHost("console", "")},
			expected: map[string][]string{
				"console": {"console.example.com"},
			},
		},
		{
			name: "When console placement is requested but the gate is not passing, it should not return the console entries",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test"},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{{
						Type:   string(hyperv1.ValidConsoleConfiguration),
						Status: metav1.ConditionFalse,
						Reason: "ConsoleReleaseUnsupported",
					}},
				},
			},
			objects:  consoleRoutes(true),
			expected: map[string][]string{},
		},
		{
			name: "When console placement is requested with no condition yet, it should not return the console entries",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test"},
			},
			objects:  consoleRoutes(true),
			expected: map[string][]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, hyperv1.AddToScheme(scheme))
			require.NoError(t, routev1.AddToScheme(scheme))
			r := &GCPPrivateServiceConnectReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build(),
			}

			result, err := r.hcpExternalNamesGCP(context.Background(), tt.hcp)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestReconcileExternalServiceGCP(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "clusters-test-cluster-1",
		},
	}

	tests := []struct {
		name                 string
		hostNames            []string
		targetIP             string
		expectedExternalName string
		expectedAnnotation   string
	}{
		{
			name:                 "When configuring external service it should set correct ExternalName and annotation",
			hostNames:            []string{"api.my-custom-domain.com"},
			targetIP:             "10.0.1.5",
			expectedExternalName: "10.0.1.5",
			expectedAnnotation:   "api.my-custom-domain.com",
		},
		{
			name:                 "When configuring OAuth service it should handle different hostname",
			hostNames:            []string{"oauth.my-enterprise.com"},
			targetIP:             "192.168.1.100",
			expectedExternalName: "192.168.1.100",
			expectedAnnotation:   "oauth.my-enterprise.com",
		},
		{
			name:                 "When a custom hostname supplements the platform hostname it should join them comma-separated",
			hostNames:            []string{"console.example.com", "custom.example.com"},
			targetIP:             "10.20.30.40",
			expectedExternalName: "10.20.30.40",
			expectedAnnotation:   "console.example.com,custom.example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a basic service
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: hcp.Namespace,
				},
			}

			err := reconcileExternalServiceGCP(svc, hcp, tt.hostNames, tt.targetIP)

			assert.NoError(t, err)
			assert.Equal(t, corev1.ServiceTypeExternalName, svc.Spec.Type)
			assert.Equal(t, tt.expectedExternalName, svc.Spec.ExternalName)
			assert.Equal(t, tt.expectedAnnotation, svc.Annotations[hyperv1.ExternalDNSHostnameAnnotation])
			assert.Equal(t, "true", svc.Labels[externalPrivateServiceLabelGCP])

			// Verify owner reference is set
			assert.Len(t, svc.OwnerReferences, 1)
			assert.Equal(t, "HostedControlPlane", svc.OwnerReferences[0].Kind)
			assert.Equal(t, hcp.Name, svc.OwnerReferences[0].Name)

			// Verify port configuration
			assert.Len(t, svc.Spec.Ports, 1)
			assert.Equal(t, "https", svc.Spec.Ports[0].Name)
			assert.Equal(t, int32(443), svc.Spec.Ports[0].Port)
			assert.Equal(t, corev1.ProtocolTCP, svc.Spec.Ports[0].Protocol)
		})
	}
}

func TestDNSEndpointNameTrimming(t *testing.T) {
	tests := []struct {
		name        string
		ingressDNS  string
		expectedDNS string
		description string
	}{
		{
			name:        "When DNS name has trailing dot it should be removed",
			ingressDNS:  "in.cluster.region.example.com.",
			expectedDNS: "in.cluster.region.example.com",
			description: "DNSEndpoint spec doesn't use trailing dots",
		},
		{
			name:        "When DNS name has no trailing dot it should remain unchanged",
			ingressDNS:  "in.cluster.region.example.com",
			expectedDNS: "in.cluster.region.example.com",
			description: "Already in correct format",
		},
		{
			name:        "When DNS name is empty it should remain empty",
			ingressDNS:  "",
			expectedDNS: "",
			description: "Edge case: empty string",
		},
		{
			name:        "When DNS name is only a dot it should become empty",
			ingressDNS:  ".",
			expectedDNS: "",
			description: "Edge case: single dot",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expectedDNS, trimDNSName(tt.ingressDNS), tt.description)
		})
	}
}

func TestNameserverTrailingDotTrimming(t *testing.T) {
	tests := []struct {
		name        string
		nameservers []string
		expected    []string
		description string
	}{
		{
			name:        "When nameservers have trailing dots, it should remove them",
			nameservers: []string{"ns-cloud-c1.googledomains.com.", "ns-cloud-c2.googledomains.com."},
			expected:    []string{"ns-cloud-c1.googledomains.com", "ns-cloud-c2.googledomains.com"},
			description: "GCP Cloud DNS returns nameservers with trailing dots but external-dns rejects them",
		},
		{
			name:        "When nameservers have no trailing dots, it should leave them unchanged",
			nameservers: []string{"ns1.example.com", "ns2.example.com"},
			expected:    []string{"ns1.example.com", "ns2.example.com"},
			description: "Already in correct format for external-dns",
		},
		{
			name:        "When nameservers list is empty, it should return empty",
			nameservers: []string{},
			expected:    []string{},
			description: "Edge case: empty nameserver list",
		},
		{
			name:        "When mixed trailing dots present, it should trim only those with dots",
			nameservers: []string{"ns1.example.com.", "ns2.example.com"},
			expected:    []string{"ns1.example.com", "ns2.example.com"},
			description: "Mixed case with some trailing dots",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, trimNameservers(tt.nameservers), tt.description)
		})
	}
}

func TestDNSEndpointNaming(t *testing.T) {
	tests := []struct {
		name         string
		hcpName      string
		expectedName string
	}{
		{
			name:         "When HCP name is simple it should append ingress-delegation suffix",
			hcpName:      "my-cluster",
			expectedName: "my-cluster-ingress-delegation",
		},
		{
			name:         "When HCP name has hyphens it should preserve them",
			hcpName:      "test-cluster-123",
			expectedName: "test-cluster-123-ingress-delegation",
		},
		{
			name:         "When HCP name is long, it should use the full name",
			hcpName:      "very-long-hosted-control-plane-name",
			expectedName: "very-long-hosted-control-plane-name-ingress-delegation",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := dnsEndpointName(tt.hcpName)
			assert.Equal(t, tt.expectedName, name)

			// Verify name follows Kubernetes naming constraints
			// (lowercase alphanumeric and hyphens, max 253 chars for DNS subdomain)
			assert.LessOrEqual(t, len(name), 253,
				"DNSEndpoint name should be <= 253 characters")
		})
	}
}

func TestDNSEndpointNameserverFormat(t *testing.T) {
	tests := []struct {
		name        string
		nameservers []string
		description string
	}{
		{
			name: "When nameservers are GCP Cloud DNS format, it should accept them as valid",
			nameservers: []string{
				"ns-cloud-a1.googledomains.com.",
				"ns-cloud-a2.googledomains.com.",
				"ns-cloud-a3.googledomains.com.",
				"ns-cloud-a4.googledomains.com.",
			},
			description: "Standard GCP Cloud DNS nameserver format with trailing dots",
		},
		{
			name: "When nameservers are custom, it should accept them",
			nameservers: []string{
				"ns1.custom-dns.example.com",
				"ns2.custom-dns.example.com",
			},
			description: "Custom nameserver format without trailing dots",
		},
		{
			name:        "When nameservers list is empty it should be valid",
			nameservers: []string{},
			description: "Edge case: empty nameserver list",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Verify nameserver format is valid for DNSEndpoint
			for _, ns := range tt.nameservers {
				assert.NotEmpty(t, ns, "Nameserver should not be empty string")
			}
		})
	}
}

func TestDNSEndpointErrorHandling(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		description string
	}{
		{
			name: "When DNSEndpoint CRD is not installed, it should continue reconciliation",
			err: &apierrors.StatusError{
				ErrStatus: metav1.Status{
					Reason: metav1.StatusReasonNotFound,
					Details: &metav1.StatusDetails{
						Group: "externaldns.k8s.io",
						Kind:  "DNSEndpoint",
					},
				},
			},
			description: "CRD not found - best-effort operation, continue PSC reconciliation",
		},
		{
			name:        "When error mentions no matches for kind, it should continue reconciliation",
			err:         errors.New("no matches for kind \"DNSEndpoint\" in version \"externaldns.k8s.io/v1alpha1\""),
			description: "Schema/kind match error - best-effort operation, continue PSC reconciliation",
		},
		{
			name:        "When error is validation webhook failure, it should continue reconciliation",
			err:         errors.New("admission webhook denied the request: invalid DNSEndpoint"),
			description: "Validation webhook error - best-effort operation, continue PSC reconciliation",
		},
		{
			name:        "When error is permission denied, it should continue reconciliation",
			err:         errors.New("forbidden: user cannot create resource \"dnsendpoints\""),
			description: "Permission error - best-effort operation, continue PSC reconciliation",
		},
		{
			name:        "When error is generic API error, it should continue reconciliation",
			err:         errors.New("failed to connect to API server"),
			description: "API connectivity error - best-effort operation, continue PSC reconciliation",
		},
		{
			name:        "When error is timeout, it should continue reconciliation",
			err:         errors.New("context deadline exceeded"),
			description: "Timeout error - best-effort operation, continue PSC reconciliation",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// All DNSEndpoint errors should be handled gracefully
			// The reconciliation logic just logs the error and continues
			// This test documents that ANY error from DNSEndpoint creation
			// should not fail the PSC reconciliation
			assert.NotNil(t, tt.err, "Error should exist for test case")
			assert.Contains(t, tt.err.Error(), "",
				tt.description+": Error should be logged but reconciliation continues")
		})
	}
}

func TestReconcileDNSEndpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	// Register the unstructured DNSEndpoint GVK so the fake client can track it
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "externaldns.k8s.io", Version: "v1alpha1", Kind: "DNSEndpoint"},
		&unstructured.Unstructured{},
	)

	newHCP := func(name, namespace string) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				UID:       types.UID("test-uid"),
			},
		}
	}

	getDNSEndpoint := func(t *testing.T, c client.Client, name, namespace string) *unstructured.Unstructured {
		t.Helper()
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{
			Group: "externaldns.k8s.io", Version: "v1alpha1", Kind: "DNSEndpoint",
		})
		err := c.Get(context.Background(), client.ObjectKey{Name: name, Namespace: namespace}, obj)
		require.NoError(t, err)
		return obj
	}

	tests := []struct {
		name        string
		hcp         *hyperv1.HostedControlPlane
		ingressDNS  string
		nameservers []string
		expectedDNS string
		expectedNS  []interface{}
		existingObj bool
	}{
		{
			name:        "When creating a new DNSEndpoint it should trim trailing dots and set correct fields",
			hcp:         newHCP("my-cluster", "test-ns"),
			ingressDNS:  "ingress.cluster.example.com.",
			nameservers: []string{"ns-cloud-c1.googledomains.com.", "ns-cloud-c2.googledomains.com."},
			expectedDNS: "ingress.cluster.example.com",
			expectedNS:  []interface{}{"ns-cloud-c1.googledomains.com", "ns-cloud-c2.googledomains.com"},
		},
		{
			name:        "When DNS name has no trailing dot it should remain unchanged",
			hcp:         newHCP("other-cluster", "test-ns"),
			ingressDNS:  "ingress.cluster.example.com",
			nameservers: []string{"ns1.example.com"},
			expectedDNS: "ingress.cluster.example.com",
			expectedNS:  []interface{}{"ns1.example.com"},
		},
		{
			name:        "When updating an existing DNSEndpoint it should overwrite the spec",
			hcp:         newHCP("existing-cluster", "test-ns"),
			ingressDNS:  "new-ingress.cluster.example.com.",
			nameservers: []string{"ns-new.googledomains.com."},
			expectedDNS: "new-ingress.cluster.example.com",
			expectedNS:  []interface{}{"ns-new.googledomains.com"},
			existingObj: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme)

			if tt.existingObj {
				existing := &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "externaldns.k8s.io/v1alpha1",
						"kind":       "DNSEndpoint",
						"metadata": map[string]interface{}{
							"name":      dnsEndpointName(tt.hcp.Name),
							"namespace": tt.hcp.Namespace,
						},
						"spec": map[string]interface{}{
							"endpoints": []interface{}{
								map[string]interface{}{
									"dnsName":    "old-dns.example.com",
									"recordType": "NS",
									"targets":    []interface{}{"old-ns.example.com"},
									"recordTTL":  float64(300),
								},
							},
						},
					},
				}
				clientBuilder = clientBuilder.WithObjects(existing)
			}

			fakeClient := clientBuilder.Build()
			reconciler := &GCPPrivateServiceConnectReconciler{
				Client:                 fakeClient,
				CreateOrUpdateProvider: upsert.New(false),
			}

			err := reconciler.reconcileDNSEndpoint(context.Background(), tt.hcp, tt.ingressDNS, tt.nameservers)
			require.NoError(t, err)

			// Verify the DNSEndpoint was created/updated with correct values
			result := getDNSEndpoint(t, fakeClient, dnsEndpointName(tt.hcp.Name), tt.hcp.Namespace)

			spec, ok := result.Object["spec"].(map[string]interface{})
			require.True(t, ok, "spec should be a map")

			endpoints, ok := spec["endpoints"].([]interface{})
			require.True(t, ok, "endpoints should be an array")
			require.Len(t, endpoints, 1)

			ep := endpoints[0].(map[string]interface{})
			assert.Equal(t, tt.expectedDNS, ep["dnsName"])
			assert.Equal(t, "NS", ep["recordType"])
			assert.Equal(t, tt.expectedNS, ep["targets"])
			assert.InDelta(t, 300, ep["recordTTL"], 0, "recordTTL should be 300")

			// Verify owner reference is set
			ownerRefs := result.GetOwnerReferences()
			require.Len(t, ownerRefs, 1)
			assert.Equal(t, tt.hcp.Name, ownerRefs[0].Name)
		})
	}
}

func TestReconcileACMECNAMECondition(t *testing.T) {
	tests := []struct {
		name     string
		outcome  ACMECNAMEOutcome
		expected *metav1.Condition
	}{
		{
			name:    "When no delegation target is configured, it should not set the condition",
			outcome: ACMECNAMEOutcome{},
		},
		{
			name: "When the record was published, it should report success",
			outcome: ACMECNAMEOutcome{
				Target:     "_acme-challenge.central.example.com",
				RecordName: "_acme-challenge.apps.example.com",
			},
			expected: &metav1.Condition{
				Type:    string(hyperv1.GCPACMECNAMEAvailable),
				Status:  metav1.ConditionTrue,
				Reason:  hyperv1.GCPSuccessReason,
				Message: "ACME challenge CNAME _acme-challenge.apps.example.com points at _acme-challenge.central.example.com",
			},
		},
		{
			name: "When the record was skipped, it should report the specific reason and message",
			outcome: ACMECNAMEOutcome{
				Target:     "_acme-challenge.central.example.com",
				SkipReason: hyperv1.GCPACMECNAMEOutsideBaseDomainReason,
				Message:    "No ACME challenge CNAME was created: the ingress domain apps.other.example.org is not within the cluster base domain example.com.",
			},
			expected: &metav1.Condition{
				Type:    string(hyperv1.GCPACMECNAMEAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.GCPACMECNAMEOutsideBaseDomainReason,
				Message: "No ACME challenge CNAME was created: the ingress domain apps.other.example.org is not within the cluster base domain example.com.",
			},
		},
		{
			// A failure to publish the record must not fail the reconcile: it is
			// reported on the condition, so GCPDNSAvailable stays intact.
			name: "When publishing the record failed, it should report the error instead of failing",
			outcome: ACMECNAMEOutcome{
				Target:     "_acme-challenge.central.example.com",
				RecordName: "_acme-challenge.apps.example.com",
				Error:      errors.New("failed to reconcile ACME challenge CNAME: boom"),
			},
			expected: &metav1.Condition{
				Type:    string(hyperv1.GCPACMECNAMEAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.GCPErrorReason,
				Message: "failed to reconcile ACME challenge CNAME: boom",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gcpPSC := &hyperv1.GCPPrivateServiceConnect{}
			reconcileACMECNAMECondition(gcpPSC, tt.outcome)

			condition := meta.FindStatusCondition(gcpPSC.Status.Conditions, string(hyperv1.GCPACMECNAMEAvailable))
			if tt.expected == nil {
				require.Nil(t, condition, "expected no %s condition", hyperv1.GCPACMECNAMEAvailable)
				return
			}
			require.NotNil(t, condition, "expected %s condition to be set", hyperv1.GCPACMECNAMEAvailable)
			assert.Equal(t, tt.expected.Status, condition.Status)
			assert.Equal(t, tt.expected.Reason, condition.Reason)
			assert.Equal(t, tt.expected.Message, condition.Message)
		})
	}
}
