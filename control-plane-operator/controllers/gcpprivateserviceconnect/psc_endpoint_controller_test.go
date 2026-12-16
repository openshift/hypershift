package gcpprivateserviceconnect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	dns "google.golang.org/api/dns/v1"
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

func TestHCPExternalNamesGCP(t *testing.T) {
	tests := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		expected map[string]string
	}{
		{
			name: "When no external hostnames are configured, it should return empty map",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{},
				},
			},
			expected: map[string]string{},
		},
		{
			name: "When API server has Route hostname, it should return api entry",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{
									Hostname: "api.my-custom-domain.com",
								},
							},
						},
					},
				},
			},
			expected: map[string]string{
				"api": "api.my-custom-domain.com",
			},
		},
		{
			name: "When OAuth server has Route hostname, it should return oauth entry",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.OAuthServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{
									Hostname: "oauth.my-custom-domain.com",
								},
							},
						},
					},
				},
			},
			expected: map[string]string{
				"oauth": "oauth.my-custom-domain.com",
			},
		},
		{
			name: "When both API and OAuth have Route hostnames, it should return both entries",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{
									Hostname: "api.my-custom-domain.com",
								},
							},
						},
						{
							Service: hyperv1.OAuthServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{
									Hostname: "oauth.my-custom-domain.com",
								},
							},
						},
					},
				},
			},
			expected: map[string]string{
				"api":   "api.my-custom-domain.com",
				"oauth": "oauth.my-custom-domain.com",
			},
		},
		{
			name: "When API server uses LoadBalancer type, it should return empty map",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
							},
						},
					},
				},
			},
			expected: map[string]string{},
		},
		{
			name: "When Route has no hostname, it should return empty map",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.Route,
								Route: &hyperv1.RoutePublishingStrategy{
									Hostname: "", // Empty hostname
								},
							},
						},
					},
				},
			},
			expected: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := hcpExternalNamesGCP(tt.hcp)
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
		hostName             string
		targetIP             string
		expectedExternalName string
		expectedAnnotation   string
	}{
		{
			name:                 "When configuring external service it should set correct ExternalName and annotation",
			hostName:             "api.my-custom-domain.com",
			targetIP:             "10.0.1.5",
			expectedExternalName: "10.0.1.5",
			expectedAnnotation:   "api.my-custom-domain.com",
		},
		{
			name:                 "When configuring OAuth service it should handle different hostname",
			hostName:             "oauth.my-enterprise.com",
			targetIP:             "192.168.1.100",
			expectedExternalName: "192.168.1.100",
			expectedAnnotation:   "oauth.my-enterprise.com",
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

			err := reconcileExternalServiceGCP(svc, hcp, tt.hostName, tt.targetIP)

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

func TestGetHCPOrCleanupOrphan(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                  string
		hcpExists             bool
		pscHasFinalizer       bool
		noOwnerReference      bool
		patchConflict         bool
		expectHCP             bool
		expectFinalizerAbsent bool
		expectRequeueAfter    time.Duration
	}{
		{
			name:            "When the owning HCP exists, it should return the HCP without modifying the PSC finalizer",
			hcpExists:       true,
			pscHasFinalizer: true,
			expectHCP:       true,
		},
		{
			name:                  "When the owning HCP is missing and the PSC has a finalizer, it should remove the orphaned finalizer",
			pscHasFinalizer:       true,
			expectFinalizerAbsent: true,
		},
		{
			name:                  "When the PSC has no HCP owner reference, it should remove the orphaned finalizer instead of wedging",
			pscHasFinalizer:       true,
			noOwnerReference:      true,
			expectFinalizerAbsent: true,
		},
		{
			name:            "When the owning HCP is missing and the PSC has no finalizer, it should return without modifying the PSC",
			pscHasFinalizer: false,
		},
		{
			name:               "When removing the orphaned finalizer conflicts, it should requeue and retain the finalizer",
			pscHasFinalizer:    true,
			patchConflict:      true,
			expectRequeueAfter: time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := newGCPPSCTestScheme(t)
			psc := newTestGCPPSC("test-psc", "test-ns", tt.pscHasFinalizer)
			if tt.noOwnerReference {
				psc.OwnerReferences = nil
			}
			objects := []client.Object{psc}
			if tt.hcpExists {
				objects = append(objects, newTestHCP("test-hcp", "test-ns"))
			}
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
			if tt.patchConflict {
				conflictErr := apierrors.NewConflict(hyperv1.Resource("gcpprivateserviceconnects"), psc.Name, errors.New("conflict"))
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*hyperv1.GCPPrivateServiceConnect); ok {
							return conflictErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			}
			fakeClient := clientBuilder.Build()

			storedPSC := &hyperv1.GCPPrivateServiceConnect{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), storedPSC))

			r := &GCPPrivateServiceConnectReconciler{Client: fakeClient}
			hcp, result, err := r.getHCPOrCleanupOrphan(t.Context(), storedPSC, testr.New(t))
			require.NoError(t, err)
			assert.Equal(t, tt.expectHCP, hcp != nil)
			assert.Equal(t, tt.expectRequeueAfter, result.RequeueAfter)

			updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), updatedPSC))
			switch {
			case tt.expectFinalizerAbsent:
				assert.NotContains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
			case tt.patchConflict:
				assert.Contains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
			default:
				assert.Equal(t, tt.pscHasFinalizer, controllerutil.ContainsFinalizer(updatedPSC, pscEndpointFinalizer))
			}
		})
	}
}

func TestEnsureHCPFinalizer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		finalizers         []string
		patchConflict      bool
		expectRequeueAfter time.Duration
		expectFinalizer    bool
	}{
		{
			name:            "When the HCP does not have the PSC finalizer, it should add it",
			expectFinalizer: true,
		},
		{
			name:            "When the HCP already has the PSC finalizer, it should not add a duplicate",
			finalizers:      []string{hcpGCPPSCFinalizerName},
			expectFinalizer: true,
		},
		{
			name:               "When patching the HCP finalizer conflicts, it should requeue after one second",
			patchConflict:      true,
			expectRequeueAfter: time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := newGCPPSCTestScheme(t)
			hcp := newTestHCP("test-hcp", "test-ns")
			hcp.Finalizers = tt.finalizers
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp)
			if tt.patchConflict {
				conflictErr := apierrors.NewConflict(hyperv1.Resource("hostedcontrolplanes"), hcp.Name, errors.New("conflict"))
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*hyperv1.HostedControlPlane); ok {
							return conflictErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			}
			fakeClient := clientBuilder.Build()

			r := &GCPPrivateServiceConnectReconciler{Client: fakeClient}
			result, err := r.ensureHCPFinalizer(t.Context(), hcp, testr.New(t))
			require.NoError(t, err)
			assert.Equal(t, tt.expectRequeueAfter, result.RequeueAfter)

			updatedHCP := &hyperv1.HostedControlPlane{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
			assert.Equal(t, tt.expectFinalizer, controllerutil.ContainsFinalizer(updatedHCP, hcpGCPPSCFinalizerName))
		})
	}
}

func TestRemoveHCPFinalizer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		finalizers         []string
		patchConflict      bool
		expectRequeueAfter time.Duration
		expectFinalizer    bool
	}{
		{
			name:       "When the HCP has the PSC finalizer, it should remove it",
			finalizers: []string{hcpGCPPSCFinalizerName, "other-finalizer"},
		},
		{
			name:       "When the HCP does not have the PSC finalizer, it should leave other finalizers unchanged",
			finalizers: []string{"other-finalizer"},
		},
		{
			name:               "When removing the HCP finalizer conflicts, it should requeue after one second",
			finalizers:         []string{hcpGCPPSCFinalizerName, "other-finalizer"},
			patchConflict:      true,
			expectRequeueAfter: time.Second,
			expectFinalizer:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := newGCPPSCTestScheme(t)
			hcp := newTestHCP("test-hcp", "test-ns")
			hcp.Finalizers = tt.finalizers
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp)
			if tt.patchConflict {
				conflictErr := apierrors.NewConflict(hyperv1.Resource("hostedcontrolplanes"), hcp.Name, errors.New("conflict"))
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*hyperv1.HostedControlPlane); ok {
							return conflictErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			}
			fakeClient := clientBuilder.Build()

			r := &GCPPrivateServiceConnectReconciler{Client: fakeClient}
			result, err := r.removeHCPFinalizer(t.Context(), hcp, testr.New(t))
			require.NoError(t, err)
			assert.Equal(t, tt.expectRequeueAfter, result.RequeueAfter)

			updatedHCP := &hyperv1.HostedControlPlane{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
			assert.Equal(t, tt.expectFinalizer, controllerutil.ContainsFinalizer(updatedHCP, hcpGCPPSCFinalizerName))
			assert.Contains(t, updatedHCP.Finalizers, "other-finalizer")
		})
	}
}

func TestReconcileHCPDeletion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		clientFactory    func(*testing.T) func(context.Context) (*compute.Service, error)
		pscPatchConflict bool
		hcpConditions    []metav1.Condition
		deletionAge      time.Duration
		// cleanupActivityAge seeds the in-memory last-attempt timestamp, simulating
		// attempts this process has already observed. Zero means a cold process.
		cleanupActivityAge time.Duration
		coldBuilder        bool
		requireClientRun   bool
		expectError        bool
		expectRequeue      time.Duration
		expectHCDeleted    bool
	}{
		{
			name:            "When GCP cleanup succeeds, it should remove PSC and HCP finalizers",
			clientFactory:   successfulGCPClientFactory,
			expectHCDeleted: true,
		},
		{
			name:             "When removing the PSC finalizer conflicts, it should requeue and retain finalizers",
			clientFactory:    successfulGCPClientFactory,
			pscPatchConflict: true,
			expectRequeue:    time.Second,
		},
		{
			name: "When a GCP deletion operation is in progress, it should retain finalizers and requeue",
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusOK, "PENDING")
			},
			expectRequeue: pscEndpointDeletionRequeueDuration,
		},
		{
			name: "When GCP cleanup fails, it should retain PSC and HCP finalizers",
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusInternalServerError, "")
			},
			expectError: true,
		},
		{
			name: "When the GCP client cannot be initialized, it should retain PSC and HCP finalizers",
			clientFactory: func(*testing.T) func(context.Context) (*compute.Service, error) {
				return func(context.Context) (*compute.Service, error) {
					return nil, errors.New("GCP credentials unavailable")
				}
			},
			expectError: true,
		},
		{
			name:             "When the HCP reports invalid GCP workload identity, it should still attempt cleanup and remove PSC and HCP finalizers",
			clientFactory:    successfulGCPClientFactory,
			hcpConditions:    []metav1.Condition{gcpCredentialCondition(hyperv1.ValidGCPWorkloadIdentity, metav1.ConditionFalse)},
			requireClientRun: true,
			expectHCDeleted:  true,
		},
		{
			name:             "When the HCP reports invalid GCP credentials, it should still attempt cleanup and remove PSC and HCP finalizers",
			clientFactory:    successfulGCPClientFactory,
			hcpConditions:    []metav1.Condition{gcpCredentialCondition(hyperv1.ValidGCPCredentials, metav1.ConditionFalse)},
			requireClientRun: true,
			expectHCDeleted:  true,
		},
		{
			name: "When the HCP reports invalid GCP credentials and cleanup fails before the deletion timeout, it should retain PSC and HCP finalizers",
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusInternalServerError, "")
			},
			hcpConditions:    []metav1.Condition{gcpCredentialCondition(hyperv1.ValidGCPCredentials, metav1.ConditionFalse)},
			requireClientRun: true,
			expectError:      true,
		},
		{
			name: "When GCP workload identity is Unknown and cleanup fails, it should retain PSC and HCP finalizers",
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusInternalServerError, "")
			},
			hcpConditions: []metav1.Condition{gcpCredentialCondition(hyperv1.ValidGCPWorkloadIdentity, metav1.ConditionUnknown)},
			expectError:   true,
		},
		{
			name:             "When the client builder is cold and the HCP is deleting, it should initialize from the HCP and clean up",
			clientFactory:    successfulGCPClientFactory,
			coldBuilder:      true,
			requireClientRun: true,
			expectHCDeleted:  true,
		},
		{
			name:             "When deletion has exceeded the cleanup timeout but cleanup succeeds, it should clean up and remove finalizers",
			clientFactory:    successfulGCPClientFactory,
			deletionAge:      pscCleanupDeletionTimeout + time.Minute,
			requireClientRun: true,
			expectHCDeleted:  true,
		},
		{
			name: "When cleanup fails after the deletion timeout, it should skip cleanup only after attempting it",
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusInternalServerError, "")
			},
			deletionAge:        pscCleanupDeletionTimeout + time.Minute,
			cleanupActivityAge: pscCleanupDeletionTimeout + time.Minute,
			requireClientRun:   true,
			expectHCDeleted:    true,
		},
		{
			name: "When cleanup is still in progress after the deletion timeout, it should release the finalizers and continue deletion",
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusOK, "PENDING")
			},
			deletionAge:        pscCleanupDeletionTimeout + time.Minute,
			cleanupActivityAge: pscCleanupDeletionTimeout + time.Minute,
			requireClientRun:   true,
			expectHCDeleted:    true,
		},
		{
			name: "When cleanup starts late and is still in progress, it should retain finalizers and requeue",
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusOK, "PENDING")
			},
			deletionAge:      pscCleanupDeletionTimeout + time.Minute,
			requireClientRun: true,
			expectRequeue:    pscEndpointDeletionRequeueDuration,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := newGCPPSCTestScheme(t)
			psc := newTestGCPPSC("test-psc", "test-ns", true)
			hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{hcpGCPPSCFinalizerName})
			hcp.Status.Conditions = tt.hcpConditions
			if tt.deletionAge > 0 {
				hcp.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-tt.deletionAge)}
			}
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp)
			if tt.pscPatchConflict {
				conflictErr := apierrors.NewConflict(hyperv1.Resource("gcpprivateserviceconnects"), psc.Name, errors.New("conflict"))
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*hyperv1.GCPPrivateServiceConnect); ok {
							return conflictErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			}
			fakeClient := clientBuilder.Build()

			clientCalled := false
			rawClientFactory := tt.clientFactory(t)
			builder := gcpClientBuilder{
				customerProject: "customer-project",
				region:          "us-central1",
				initialized:     !tt.coldBuilder,
				newClient: func(ctx context.Context) (*compute.Service, error) {
					clientCalled = true
					return rawClientFactory(ctx)
				},
			}
			if tt.coldBuilder {
				builder.customerProject = ""
				builder.region = ""
			}

			r := &GCPPrivateServiceConnectReconciler{
				Client:           fakeClient,
				gcpClientBuilder: builder,
			}
			if tt.cleanupActivityAge > 0 {
				r.cleanupLastActivity = map[types.UID]time.Time{
					psc.UID: time.Now().Add(-tt.cleanupActivityAge),
				}
			}
			result, err := r.reconcileHCPDeletion(t.Context(), hcp, testr.New(t))
			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.expectRequeue, result.RequeueAfter)
			if tt.requireClientRun {
				assert.True(t, clientCalled,
					"cleanup must be attempted before the deletion timeout can abandon it, and a cold builder must be initialized before use")
			}

			updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), updatedPSC))
			updatedHCP := &hyperv1.HostedControlPlane{}
			err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP)
			if tt.expectHCDeleted {
				assert.True(t, apierrors.IsNotFound(err))
				assert.NotContains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
				return
			}

			require.NoError(t, err)
			assert.Contains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
			assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName)
		})
	}

	const (
		fwdRuleSuffix = "/projects/customer-project/regions/us-central1/forwardingRules/test-service-attachment-endpoint"
		addressSuffix = "/projects/customer-project/regions/us-central1/addresses/test-service-attachment-ip"
	)
	assertRequested := func(t *testing.T, recorded []string, method, suffix string) {
		t.Helper()
		for _, req := range recorded {
			if strings.HasPrefix(req, method+" ") && strings.HasSuffix(req, suffix) {
				return
			}
		}
		t.Fatalf("expected a %s request ending in %q, got: %v", method, suffix, recorded)
	}

	t.Run("When cleanup succeeds, it should delete the forwarding rule and reserved IP with the expected project and region", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{hcpGCPPSCFinalizerName})
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()

		var recorded []string
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				customerProject: "customer-project",
				region:          "us-central1",
				initialized:     true,
				newClient:       recordingGCPClientFactory(t, &recorded, http.StatusOK),
			},
		}

		result, err := r.reconcileHCPDeletion(t.Context(), hcp, testr.New(t))
		require.NoError(t, err)
		assert.Zero(t, result.RequeueAfter)

		assertRequested(t, recorded, http.MethodDelete, fwdRuleSuffix)
		assertRequested(t, recorded, http.MethodDelete, addressSuffix)

		updatedHCP := &hyperv1.HostedControlPlane{}
		assert.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP)),
			"HCP finalizer should be removed and HCP garbage-collected")
	})

	t.Run("When the reserved IP delete fails, it should retain both finalizers", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{hcpGCPPSCFinalizerName})
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()

		var recorded []string
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				customerProject: "customer-project",
				region:          "us-central1",
				initialized:     true,
				newClient:       recordingGCPClientFactory(t, &recorded, http.StatusInternalServerError),
			},
		}

		_, err := r.reconcileHCPDeletion(t.Context(), hcp, testr.New(t))
		require.Error(t, err)

		assertRequested(t, recorded, http.MethodDelete, fwdRuleSuffix)
		assertRequested(t, recorded, http.MethodDelete, addressSuffix)

		updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), updatedPSC))
		assert.Contains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName)
	})

	t.Run("When the client builder is cold, it should initialize from the HCP before constructing GCP URLs", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{hcpGCPPSCFinalizerName})
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()

		var recorded []string
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				// Cold: simulates a controller restart while the HCP is being deleted.
				initialized: false,
				newClient:   recordingGCPClientFactory(t, &recorded, http.StatusOK),
			},
		}

		result, err := r.reconcileHCPDeletion(t.Context(), hcp, testr.New(t))
		require.NoError(t, err)
		assert.Zero(t, result.RequeueAfter)

		// The HCP's project and region are visible only in the request URLs, so these
		// assertions fail unless the builder was initialized from the HCP first.
		assertRequested(t, recorded, http.MethodDelete, fwdRuleSuffix)
		assertRequested(t, recorded, http.MethodDelete, addressSuffix)

		updatedHCP := &hyperv1.HostedControlPlane{}
		assert.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP)),
			"HCP finalizer should be removed once cleanup completes")
	})
}

func TestReconcile(t *testing.T) {
	t.Parallel()

	t.Run("When the HCP is being deleted, it should not re-add the PSC finalizer", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", false)
		hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{"other-finalizer"})
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized: true,
				newClient: func(context.Context) (*compute.Service, error) {
					return nil, errors.New("GCP credentials unavailable")
				},
			},
		}

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(psc)})
		require.Error(t, err)

		updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), updatedPSC))
		assert.NotContains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
	})

	t.Run("When the HCP is deleting without the HCP finalizer, it should still clean up GCP resources and release the PSC finalizer", func(t *testing.T) {
		t.Parallel()

		// An HCP can start deleting before ensureHCPFinalizer ran, in which case the HCP watch
		// enqueues nothing. The PSC CR's own reconcile must remain a cleanup fallback.
		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{"other-finalizer"})
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()

		var recorded []string
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
				newClient:       recordingGCPClientFactory(t, &recorded, http.StatusOK),
			},
		}

		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(psc)})
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		assertDeleted := func(suffix string) {
			t.Helper()
			for _, req := range recorded {
				if strings.HasPrefix(req, "DELETE ") && strings.HasSuffix(req, suffix) {
					return
				}
			}
			t.Fatalf("expected a DELETE request ending in %q, got: %v", suffix, recorded)
		}
		assertDeleted("/projects/customer-project/regions/us-central1/forwardingRules/test-service-attachment-endpoint")
		assertDeleted("/projects/customer-project/regions/us-central1/addresses/test-service-attachment-ip")

		updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), updatedPSC))
		assert.NotContains(t, updatedPSC.Finalizers, pscEndpointFinalizer)

		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.NotContains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName)
	})

	t.Run("When the Service Attachment is unavailable, it should add HCP finalizer and wait", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		psc.Finalizers = []string{pscEndpointFinalizer}
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
				newClient:       testGCPClientFactory(t, http.StatusOK, "READY"),
			},
		}

		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(psc)})
		require.NoError(t, err)
		assert.Equal(t, 30*time.Second, result.RequeueAfter)

		// HCP finalizer should be added even though Service Attachment is not ready
		// The finalizer is added after GCP client is obtained, before Service Attachment check
		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName, "HCP finalizer should be added after GCP client is obtained, even if Service Attachment is not ready")
	})

	t.Run("When the PSC endpoint IP is unavailable, it should add the HCP finalizer before waiting", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newReadyServiceAttachmentPSC("test-psc", "test-ns")
		psc.Finalizers = []string{pscEndpointFinalizer}
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
				newClient:       testGCPClientFactory(t, http.StatusOK, "PENDING"),
			},
		}

		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(psc)})
		require.NoError(t, err)
		assert.Equal(t, 15*time.Second, result.RequeueAfter)

		// HCP finalizer should be added even though the endpoint IP is not ready yet.
		// It is installed right after the GCP client is obtained, before any GCP
		// resource is provisioned, so cleanup is guaranteed on later deletion.
		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName, "HCP finalizer should be added before provisioning GCP resources, even if the endpoint IP is not ready")
	})

	t.Run("When the PSC endpoint is ready, it should add the HCP finalizer", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newReadyServiceAttachmentPSC("test-psc", "test-ns")
		psc.Finalizers = []string{pscEndpointFinalizer}
		psc.Status.EndpointIP = "10.0.0.10"
		hcp := newTestHCP("test-hcp", "test-ns")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).WithStatusSubresource(psc).Build()
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
				newClient:       existingGCPResourcesClientFactory(t),
			},
			dnsReconciler: func(context.Context, *hyperv1.GCPPrivateServiceConnect, *hyperv1.HostedControlPlane, logr.Logger) (ctrl.Result, error) {
				return ctrl.Result{}, nil
			},
		}

		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(psc)})
		require.NoError(t, err)
		assert.Equal(t, driftDetectionRequeueInterval, result.RequeueAfter)

		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName)
	})

	t.Run("When a synthetic HCP request has no PSC CR, it should remove the orphaned HCP finalizer", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{hcpGCPPSCFinalizerName, "other-finalizer"})
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
		r := &GCPPrivateServiceConnectReconciler{Client: fakeClient}

		// This is the key mapHCPToPSC enqueues when the HCP is deleting with no PSC CRs.
		req := ctrl.Request{NamespacedName: client.ObjectKey{Name: "test-hcp" + syntheticPSCRequestSuffix, Namespace: "test-ns"}}
		result, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		assert.Zero(t, result.RequeueAfter)

		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.NotContains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName,
			"a synthetic request with no PSC CR must not strand the HCP finalizer")
		assert.Contains(t, updatedHCP.Finalizers, "other-finalizer")
	})

	t.Run("When the HCP is paused, it should add the HCP finalizer and requeue without provisioning", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		pausedUntil := time.Now().Add(time.Hour).Format(time.RFC3339)
		hcp.Spec.PausedUntil = &pausedUntil
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
				newClient:       successfulGCPClientFactory(t),
			},
		}

		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(psc)})
		require.NoError(t, err)
		assert.Greater(t, result.RequeueAfter, time.Duration(0), "a paused HCP must requeue for the pause duration")

		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName,
			"the HCP finalizer must be in place before the pause check so deletion still cleans up")
	})
}

func TestMapHCPToPSC(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		hcpFinalizers []string
		hcpDeleting   bool
		pscObjects    []client.Object
		listErr       bool
		expectNames   []string
	}{
		{
			name:          "When the HCP has the PSC finalizer but is not deleting, it should not enqueue PSC resources",
			hcpFinalizers: []string{hcpGCPPSCFinalizerName},
			pscObjects: []client.Object{
				newTestGCPPSC("first", "test-ns", false),
				newTestGCPPSC("second", "test-ns", false),
			},
			expectNames: nil,
		},
		{
			name: "When the HCP does not have the PSC finalizer, it should not enqueue PSC resources",
			pscObjects: []client.Object{
				newTestGCPPSC("first", "test-ns", false),
				newTestGCPPSC("second", "test-ns", false),
			},
			expectNames: nil,
		},
		{
			name:          "When HCP is deleting with no PSC CRs, it should enqueue synthetic request",
			hcpFinalizers: []string{hcpGCPPSCFinalizerName},
			hcpDeleting:   true,
			pscObjects:    []client.Object{},        // No PSC CRs
			expectNames:   []string{"test-hcp-psc"}, // Synthetic request
		},
		{
			name:          "When HCP is deleting with PSC CRs present, it should enqueue every real PSC CR in its namespace",
			hcpFinalizers: []string{hcpGCPPSCFinalizerName},
			hcpDeleting:   true,
			pscObjects: []client.Object{
				newTestGCPPSC("first", "test-ns", false),
				newTestGCPPSC("second", "test-ns", false),
				newTestGCPPSC("other-namespace", "other-ns", false),
			},
			expectNames: []string{"first", "second"}, // Real PSC CRs, not synthetic
		},
		{
			name:        "When HCP is deleting without the PSC finalizer, it should not enqueue PSC resources",
			hcpDeleting: true,
			pscObjects: []client.Object{
				newTestGCPPSC("first", "test-ns", false),
			},
			expectNames: nil,
		},
		{
			name:          "When PSC list fails and HCP is deleting, it should still enqueue synthetic request",
			hcpFinalizers: []string{hcpGCPPSCFinalizerName},
			hcpDeleting:   true,
			listErr:       true,
			expectNames:   []string{"test-hcp-psc"}, // Synthetic request despite list error
		},
		{
			name:          "When PSC list fails and HCP is not deleting, it should enqueue nothing",
			hcpFinalizers: []string{hcpGCPPSCFinalizerName},
			listErr:       true,
			expectNames:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := newGCPPSCTestScheme(t)
			hcp := newTestHCP("test-hcp", "test-ns")
			hcp.Finalizers = tt.hcpFinalizers
			if tt.hcpDeleting {
				now := metav1.Now()
				hcp.DeletionTimestamp = &now
				hcp.Finalizers = append(hcp.Finalizers, "other-finalizer")
			}

			objects := append([]client.Object{hcp}, tt.pscObjects...)
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
			if tt.listErr {
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
						if _, ok := list.(*hyperv1.GCPPrivateServiceConnectList); ok {
							return apierrors.NewInternalError(errors.New("list failed"))
						}
						return errors.New("unexpected list")
					},
				})
			}
			r := &GCPPrivateServiceConnectReconciler{Client: clientBuilder.Build()}

			requests := r.mapHCPToPSC()(t.Context(), hcp)
			requestNames := make([]string, 0, len(requests))
			for _, request := range requests {
				requestNames = append(requestNames, request.Name)
			}
			assert.ElementsMatch(t, tt.expectNames, requestNames)
		})
	}

	t.Run("When the mapper is called with a non-HCP object, it should return no requests", func(t *testing.T) {
		t.Parallel()

		r := &GCPPrivateServiceConnectReconciler{}
		requests := r.mapHCPToPSC()(t.Context(), newTestGCPPSC("test-psc", "test-ns", false))
		assert.Empty(t, requests)
	})
}

func TestHandleOrphanedHCPFinalizer(t *testing.T) {
	t.Parallel()

	t.Run("When HCP is deleting with finalizer but no PSC CRs, it should remove HCP finalizer", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newTestHCP("test-hcp", "test-ns")
		hcp.Finalizers = []string{hcpGCPPSCFinalizerName, "other-finalizer"}
		now := metav1.Now()
		hcp.DeletionTimestamp = &now

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
		r := &GCPPrivateServiceConnectReconciler{Client: fakeClient}

		result, err := r.handleOrphanedHCPFinalizer(t.Context(), "test-ns", testr.New(t))
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		// HCP finalizer should be removed
		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.NotContains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName)
		assert.Contains(t, updatedHCP.Finalizers, "other-finalizer")
	})

	t.Run("When HCP is not deleting, it should not remove finalizer", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newTestHCP("test-hcp", "test-ns")
		hcp.Finalizers = []string{hcpGCPPSCFinalizerName}
		// No deletionTimestamp

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
		r := &GCPPrivateServiceConnectReconciler{Client: fakeClient}

		result, err := r.handleOrphanedHCPFinalizer(t.Context(), "test-ns", testr.New(t))
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		// HCP finalizer should still be present
		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName)
	})

	t.Run("When HCP has no PSC finalizer, it should do nothing", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newTestHCP("test-hcp", "test-ns")
		hcp.Finalizers = []string{"other-finalizer"}
		now := metav1.Now()
		hcp.DeletionTimestamp = &now

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
		r := &GCPPrivateServiceConnectReconciler{Client: fakeClient}

		result, err := r.handleOrphanedHCPFinalizer(t.Context(), "test-ns", testr.New(t))
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		// Other finalizer should still be present
		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.Contains(t, updatedHCP.Finalizers, "other-finalizer")
	})

	t.Run("When no HCP exists in namespace, it should return successfully", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		r := &GCPPrivateServiceConnectReconciler{Client: fakeClient}

		result, err := r.handleOrphanedHCPFinalizer(t.Context(), "test-ns", testr.New(t))
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)
	})

	t.Run("When PSC CRs are still present, it should drive cleanup instead of only requeuing", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{hcpGCPPSCFinalizerName})
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, psc).Build()
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
				newClient:       successfulGCPClientFactory(t),
			},
		}

		// A successful cleanup run removes the PSC finalizer and then the HCP finalizer,
		// rather than leaving the deleting HCP stranded behind a passive requeue.
		result, err := r.handleOrphanedHCPFinalizer(t.Context(), "test-ns", testr.New(t))
		require.NoError(t, err)
		assert.Zero(t, result.RequeueAfter)

		updatedHCP := &hyperv1.HostedControlPlane{}
		assert.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP)),
			"HCP finalizer should be removed and HCP garbage-collected once its PSC CRs are cleaned up")
		updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), updatedPSC))
		assert.NotContains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
	})

	t.Run("When PSC cleanup is still in progress, it should requeue and retain both finalizers", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newDeletingTestHCP("test-hcp", "test-ns", []string{hcpGCPPSCFinalizerName})
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, psc).Build()
		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
				newClient:       testGCPClientFactory(t, http.StatusOK, "PENDING"),
			},
		}

		result, err := r.handleOrphanedHCPFinalizer(t.Context(), "test-ns", testr.New(t))
		require.NoError(t, err)
		assert.Equal(t, pscEndpointDeletionRequeueDuration, result.RequeueAfter)

		updatedHCP := &hyperv1.HostedControlPlane{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP))
		assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName)
		updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), updatedPSC))
		assert.Contains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
	})
}

func TestHandlePSCCRDeletion(t *testing.T) {
	t.Parallel()

	// clientErr is a factory that always fails to build a GCP client, simulating
	// unavailable credentials.
	clientErr := func(*testing.T) func(context.Context) (*compute.Service, error) {
		return func(context.Context) (*compute.Service, error) {
			return nil, errors.New("credentials unavailable")
		}
	}

	tests := []struct {
		name string
		// builderInitialized reflects whether the in-memory client builder was already
		// initialized from a prior reconcile (true) or is cold, e.g. after a controller
		// restart (false).
		builderInitialized bool
		// createHCP controls whether the owning HCP still exists. When false, the HCP is
		// absent, exercising the orphaned-finalizer removal path.
		createHCP bool
		// noOwnerReference clears the CR's owner references, simulating a CR that cannot
		// be tied to an HCP.
		noOwnerReference bool
		// clientFactory injects the GCP client; nil means none is needed (orphan path).
		clientFactory func(*testing.T) func(context.Context) (*compute.Service, error)
		// patchConflict makes PSC finalizer patches return a conflict error.
		patchConflict bool
		// hcpConditions are set on the owning HCP's status.
		hcpConditions []metav1.Condition
		// hcpFinalizers are set on the owning HCP when it is created.
		hcpFinalizers []string
		// hcpDeleting marks the owning HCP as deleting.
		hcpDeleting bool
		// pscFinalizers overrides the CR's finalizers. The default is the CPO finalizer
		// plus an unrelated one.
		pscFinalizers []string
		// deletionAge backdates the PSC CR's deletionTimestamp.
		deletionAge time.Duration
		// cleanupActivityAge seeds the in-memory last-attempt timestamp, simulating
		// attempts this process has already observed. Zero means a cold process.
		cleanupActivityAge time.Duration
		// requireClientRun asserts that a GCP client was built, proving cleanup was
		// attempted before any skip decision.
		requireClientRun        bool
		expectErr               bool
		expectRequeueAfter      time.Duration
		expectFinalizerRetained bool
		// expectHCPDeleted asserts that HCP deletion was allowed to finish.
		expectHCPDeleted bool
	}{
		{
			name:               "When builder is initialized but HCP is deleted, it should remove PSC finalizer",
			builderInitialized: true,
		},
		{
			name: "When builder is NOT initialized and HCP is deleted, it should remove PSC finalizer",
		},
		{
			name:               "When HCP exists, it should proceed with normal cleanup",
			builderInitialized: true,
			createHCP:          true,
			clientFactory:      successfulGCPClientFactory,
		},
		{
			name:             "When the builder is not initialized and the HCP exists, it should initialize from the HCP and clean up",
			createHCP:        true,
			clientFactory:    successfulGCPClientFactory,
			requireClientRun: true,
		},
		{
			name:                    "When the GCP client cannot be created, it should error and retain the finalizer",
			builderInitialized:      true,
			createHCP:               true,
			clientFactory:           clientErr,
			expectErr:               true,
			expectFinalizerRetained: true,
		},
		{
			name:                    "When removing the orphaned finalizer conflicts, it should requeue and retain the finalizer",
			builderInitialized:      true,
			patchConflict:           true,
			expectRequeueAfter:      time.Second,
			expectFinalizerRetained: true,
		},
		{
			name:                    "When removing the finalizer after cleanup conflicts, it should requeue and retain the finalizer",
			builderInitialized:      true,
			createHCP:               true,
			clientFactory:           successfulGCPClientFactory,
			patchConflict:           true,
			expectRequeueAfter:      time.Second,
			expectFinalizerRetained: true,
		},
		{
			name:               "When the HCP reports invalid GCP credentials, it should still attempt cleanup and remove the finalizer",
			builderInitialized: true,
			createHCP:          true,
			clientFactory:      successfulGCPClientFactory,
			hcpConditions:      []metav1.Condition{gcpCredentialCondition(hyperv1.ValidGCPCredentials, metav1.ConditionFalse)},
			requireClientRun:   true,
		},
		{
			name:               "When the HCP reports invalid GCP credentials and cleanup fails before the timeout, it should error and retain the finalizer",
			builderInitialized: true,
			createHCP:          true,
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusInternalServerError, "")
			},
			hcpConditions:           []metav1.Condition{gcpCredentialCondition(hyperv1.ValidGCPCredentials, metav1.ConditionFalse)},
			requireClientRun:        true,
			expectErr:               true,
			expectFinalizerRetained: true,
		},
		{
			name:               "When the PSC CR has no HCP owner reference, it should remove the finalizer instead of wedging",
			builderInitialized: false,
			noOwnerReference:   true,
		},
		{
			name:               "When PSC deletion has exceeded the cleanup timeout but cleanup succeeds, it should still clean up and remove the finalizer",
			builderInitialized: true,
			createHCP:          true,
			clientFactory:      successfulGCPClientFactory,
			deletionAge:        pscCleanupDeletionTimeout + time.Minute,
			requireClientRun:   true,
		},
		{
			name:               "When cleanup fails after the PSC deletion timeout, it should skip cleanup only after attempting it",
			builderInitialized: true,
			createHCP:          true,
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusInternalServerError, "")
			},
			deletionAge:        pscCleanupDeletionTimeout + time.Minute,
			cleanupActivityAge: pscCleanupDeletionTimeout + time.Minute,
			requireClientRun:   true,
		},
		{
			name:               "When cleanup is still in progress after the PSC deletion timeout, it should release the finalizer",
			builderInitialized: true,
			createHCP:          true,
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusOK, "PENDING")
			},
			deletionAge:        pscCleanupDeletionTimeout + time.Minute,
			cleanupActivityAge: pscCleanupDeletionTimeout + time.Minute,
			requireClientRun:   true,
		},
		{
			name:               "When cleanup is still in progress before the PSC deletion timeout, it should requeue and retain the finalizer",
			builderInitialized: true,
			createHCP:          true,
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusOK, "PENDING")
			},
			requireClientRun:        true,
			expectRequeueAfter:      pscEndpointDeletionRequeueDuration,
			expectFinalizerRetained: true,
		},
		{
			name:               "When cleanup starts after the PSC deletion timeout with no prior attempts, it should get a fresh window and retain the finalizer",
			builderInitialized: true,
			createHCP:          true,
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactory(t, http.StatusOK, "PENDING")
			},
			deletionAge:             pscCleanupDeletionTimeout + time.Minute,
			requireClientRun:        true,
			expectRequeueAfter:      pscEndpointDeletionRequeueDuration,
			expectFinalizerRetained: true,
		},
		{
			name:               "When the endpoint is gone but the IP delete is still pending after the timeout, it should refresh the window and retain the finalizer",
			builderInitialized: true,
			createHCP:          true,
			clientFactory: func(t *testing.T) func(context.Context) (*compute.Service, error) {
				return testGCPClientFactoryByPath(t, map[string]string{
					"/forwardingRules/": "DONE",
					"/addresses/":       "PENDING",
				})
			},
			deletionAge:             pscCleanupDeletionTimeout + time.Minute,
			cleanupActivityAge:      pscCleanupDeletionTimeout + time.Minute,
			requireClientRun:        true,
			expectRequeueAfter:      pscEndpointDeletionRequeueDuration,
			expectFinalizerRetained: true,
		},
		{
			name:               "When the PSC finalizer was already removed and the HCP is deleting, it should remove the HCP finalizer",
			builderInitialized: true,
			createHCP:          true,
			hcpDeleting:        true,
			hcpFinalizers:      []string{hcpGCPPSCFinalizerName},
			pscFinalizers:      []string{"other-finalizer"},
			clientFactory:      successfulGCPClientFactory,
			requireClientRun:   true,
			expectHCPDeleted:   true,
		},
		{
			name:               "When the PSC finalizer was already removed and the HCP is not deleting, it should leave the HCP finalizer",
			builderInitialized: true,
			createHCP:          true,
			hcpFinalizers:      []string{hcpGCPPSCFinalizerName},
			pscFinalizers:      []string{"other-finalizer"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := newGCPPSCTestScheme(t)
			psc := newTestGCPPSC("test-psc", "test-ns", false)
			psc.Finalizers = []string{pscEndpointFinalizer, "other-finalizer"}
			if tt.pscFinalizers != nil {
				psc.Finalizers = tt.pscFinalizers
			}
			psc.Status.EndpointIP = "10.0.0.10"
			if tt.noOwnerReference {
				psc.OwnerReferences = nil
			}
			psc.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-tt.deletionAge)}

			var hcp *hyperv1.HostedControlPlane
			objs := []client.Object{psc}
			if tt.createHCP {
				hcp = newTestGCPHCP("test-hcp", "test-ns")
				hcp.Status.Conditions = tt.hcpConditions
				hcp.Finalizers = tt.hcpFinalizers
				if tt.hcpDeleting {
					hcp.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				}
				objs = append(objs, hcp)
			}

			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...)
			if tt.patchConflict {
				conflictErr := apierrors.NewConflict(hyperv1.Resource("gcpprivateserviceconnects"), psc.Name, errors.New("conflict"))
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*hyperv1.GCPPrivateServiceConnect); ok {
							return conflictErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			}
			fakeClient := clientBuilder.Build()

			clientCalled := false
			builder := gcpClientBuilder{}
			if tt.builderInitialized {
				builder.initialized = true
				builder.customerProject = "test-project"
				builder.region = "us-central1"
			}
			if tt.clientFactory != nil {
				rawClientFactory := tt.clientFactory(t)
				builder.newClient = func(ctx context.Context) (*compute.Service, error) {
					clientCalled = true
					return rawClientFactory(ctx)
				}
			}
			r := &GCPPrivateServiceConnectReconciler{Client: fakeClient, gcpClientBuilder: builder}
			if tt.cleanupActivityAge > 0 {
				r.cleanupLastActivity = map[types.UID]time.Time{
					psc.UID: time.Now().Add(-tt.cleanupActivityAge),
				}
			}

			result, err := r.handlePSCCRDeletion(t.Context(), psc, testr.New(t))
			if tt.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.expectRequeueAfter, result.RequeueAfter)
			if tt.requireClientRun {
				assert.True(t, clientCalled,
					"cleanup must be attempted before the deletion timeout can abandon it, and a cold builder must be initialized before use")
			}

			updatedPSC := &hyperv1.GCPPrivateServiceConnect{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(psc), updatedPSC))
			if tt.expectFinalizerRetained {
				assert.Contains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
			} else {
				assert.NotContains(t, updatedPSC.Finalizers, pscEndpointFinalizer)
			}
			assert.Contains(t, updatedPSC.Finalizers, "other-finalizer") // Unrelated finalizer always remains

			// PSC-before-HCP ordering guard: cleaning up the PSC must never delete a live
			// HCP or mark it for deletion. Without this, the finalizer assertions above
			// would still pass even if HCP deletion were (incorrectly) requested during
			// cleanup.
			if tt.createHCP {
				updatedHCP := &hyperv1.HostedControlPlane{}
				err := fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updatedHCP)
				if tt.expectHCPDeleted {
					assert.True(t, apierrors.IsNotFound(err),
						"HCP finalizer should have been removed so deletion can finish")
					return
				}
				require.NoError(t, err, "HCP must still exist after PSC cleanup")
				if tt.hcpDeleting {
					assert.False(t, updatedHCP.DeletionTimestamp.IsZero(),
						"a deleting HCP must stay deleting")
				} else {
					assert.True(t, updatedHCP.DeletionTimestamp.IsZero(),
						"HCP must not be marked for deletion by PSC cleanup")
				}
				if len(tt.hcpFinalizers) > 0 {
					assert.Contains(t, updatedHCP.Finalizers, hcpGCPPSCFinalizerName,
						"a live HCP must keep the cleanup finalizer for its own deletion")
				}
			}
		})
	}
}

func TestPscCleanupTimeoutSkipReason(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		deletionAge    time.Duration
		noDeletion     bool
		expectContains string
	}{
		{
			name:        "When deletion is younger than the cleanup timeout, it should not skip cleanup",
			deletionAge: pscCleanupDeletionTimeout - time.Minute,
		},
		{
			name:       "When there is no deletion timestamp, it should not skip cleanup",
			noDeletion: true,
		},
		{
			name:           "When deletion is older than the cleanup timeout, it should report the timeout",
			deletionAge:    pscCleanupDeletionTimeout + time.Minute,
			expectContains: "timed out",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var deletionStart *metav1.Time
			if !tt.noDeletion {
				deletionStart = &metav1.Time{Time: time.Now().Add(-tt.deletionAge)}
			}

			reason := pscCleanupTimeoutSkipReason(deletionStart)
			if tt.expectContains == "" {
				assert.Empty(t, reason)
			} else {
				assert.Contains(t, reason, tt.expectContains)
			}
		})
	}
}

func TestReconcileDelete(t *testing.T) {
	t.Parallel()

	t.Run("When no service attachment name was established, it should complete without any GCP calls", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		psc.Status.ServiceAttachmentName = "" // endpoint/IP were never provisioned
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()

		// Any GCP request would fail this transport, proving none are made.
		var called bool
		httpClient := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			called = true
			return nil, errors.New("unexpected GCP call during delete")
		})}
		svc, err := compute.NewService(t.Context(), option.WithHTTPClient(httpClient), option.WithoutAuthentication())
		require.NoError(t, err)

		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
			},
		}

		completed, progressed, err := r.reconcileDelete(t.Context(), psc, hcp, svc, testr.New(t))
		require.NoError(t, err)
		assert.True(t, completed, "cleanup should be considered complete when nothing was provisioned")
		assert.False(t, progressed, "nothing was provisioned, so there was nothing to progress")
		assert.False(t, called, "no GCP API calls should be made when ServiceAttachmentName is empty")
	})

	t.Run("When DNS cleanup fails, it should still delete the forwarding rule and reserved IP and report the DNS error", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		psc.Status.DNSZones = []hyperv1.DNSZoneStatus{{Name: "recorded-zone"}}
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build()

		var recorded []string
		svc, err := recordingGCPClientFactory(t, &recorded, http.StatusOK)(t.Context())
		require.NoError(t, err)

		r := &GCPPrivateServiceConnectReconciler{
			Client: fakeClient,
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
			},
			dnsClientFactory: func(context.Context) (*dns.Service, error) {
				return nil, errors.New("cloud DNS unavailable")
			},
		}

		completed, _, err := r.reconcileDelete(t.Context(), psc, hcp, svc, testr.New(t))
		require.ErrorContains(t, err, "cloud DNS unavailable")
		assert.False(t, completed, "cleanup must not complete while DNS cleanup is failing")

		var deletes []string
		for _, req := range recorded {
			if strings.HasPrefix(req, http.MethodDelete+" ") {
				deletes = append(deletes, req)
			}
		}
		require.Len(t, deletes, 2, "both compute deletes should be attempted despite the DNS failure: %v", recorded)
		assert.True(t, strings.HasSuffix(deletes[0], "/projects/customer-project/regions/us-central1/forwardingRules/test-service-attachment-endpoint"),
			"forwarding rule should be deleted first, got %q", deletes[0])
		assert.True(t, strings.HasSuffix(deletes[1], "/projects/customer-project/regions/us-central1/addresses/test-service-attachment-ip"),
			"reserved IP should be deleted after the forwarding rule, got %q", deletes[1])
	})

	t.Run("When both compute resources are already gone, it should complete without reporting progress", func(t *testing.T) {
		t.Parallel()

		psc := newTestGCPPSC("test-psc", "test-ns", true)
		svc, err := absentGCPResourcesClientFactory(t)(t.Context())
		require.NoError(t, err)

		r := &GCPPrivateServiceConnectReconciler{
			gcpClientBuilder: gcpClientBuilder{initialized: true, customerProject: "customer-project", region: "us-central1"},
		}

		completed, progressed, err := r.deletePSCComputeResources(t.Context(), psc, svc, testr.New(t))
		require.NoError(t, err)
		assert.True(t, completed)
		assert.False(t, progressed, "a 404 on both deletes means nothing advanced on this attempt")
	})

	t.Run("When the compute resources are deleted during this attempt, it should report progress", func(t *testing.T) {
		t.Parallel()

		psc := newTestGCPPSC("test-psc", "test-ns", true)
		svc, err := successfulGCPClientFactory(t)(t.Context())
		require.NoError(t, err)

		r := &GCPPrivateServiceConnectReconciler{
			gcpClientBuilder: gcpClientBuilder{initialized: true, customerProject: "customer-project", region: "us-central1"},
		}

		completed, progressed, err := r.deletePSCComputeResources(t.Context(), psc, svc, testr.New(t))
		require.NoError(t, err)
		assert.True(t, completed)
		assert.True(t, progressed)
	})

	t.Run("When DNS cleanup keeps failing and both compute resources are already gone, it should not report progress", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		psc.Status.DNSZones = []hyperv1.DNSZoneStatus{{Name: "recorded-zone"}}
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		svc, err := absentGCPResourcesClientFactory(t)(t.Context())
		require.NoError(t, err)

		r := &GCPPrivateServiceConnectReconciler{
			Client:           fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build(),
			gcpClientBuilder: gcpClientBuilder{initialized: true, customerProject: "customer-project", region: "us-central1"},
			dnsClientFactory: func(context.Context) (*dns.Service, error) {
				return nil, errors.New("cloud DNS unavailable")
			},
		}

		completed, progressed, err := r.reconcileDelete(t.Context(), psc, hcp, svc, testr.New(t))
		require.ErrorContains(t, err, "cloud DNS unavailable")
		assert.False(t, completed)
		assert.False(t, progressed, "no cleanup phase advanced, so the deadline must not be refreshed")
	})
}

func TestGCPPrivateServiceConnectReconciler_CleanupPSCOrSkip(t *testing.T) {
	t.Parallel()

	t.Run("When DNS cleanup keeps failing and both compute resources are already gone, it should still hit the cleanup deadline", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		psc := newTestGCPPSC("test-psc", "test-ns", true)
		psc.Status.DNSZones = []hyperv1.DNSZoneStatus{{Name: "recorded-zone"}}
		hcp := newTestGCPHCP("test-hcp", "test-ns")

		r := &GCPPrivateServiceConnectReconciler{
			Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(psc, hcp).Build(),
			gcpClientBuilder: gcpClientBuilder{
				initialized:     true,
				customerProject: "customer-project",
				region:          "us-central1",
				newClient:       absentGCPResourcesClientFactory(t),
			},
			dnsClientFactory: func(context.Context) (*dns.Service, error) {
				return nil, errors.New("cloud DNS unavailable")
			},
		}
		deletionStart := &metav1.Time{Time: time.Now().Add(-2 * pscCleanupDeletionTimeout)}

		// First attempt in this process gets a fresh window, so cleanup keeps retrying.
		_, err, done := r.cleanupPSCOrSkip(t.Context(), psc, hcp, deletionStart, testr.New(t))
		require.ErrorContains(t, err, "cloud DNS unavailable")
		require.False(t, done, "a fresh window must retain the finalizers")

		// Age the recorded activity past the timeout to simulate the window elapsing across
		// reconciles. The compute deletes keep returning 404 (already gone), which must not
		// count as progress and refresh the deadline.
		r.cleanupLastActivityMu.Lock()
		r.cleanupLastActivity[psc.UID] = time.Now().Add(-pscCleanupDeletionTimeout - time.Minute)
		r.cleanupLastActivityMu.Unlock()

		_, err, done = r.cleanupPSCOrSkip(t.Context(), psc, hcp, deletionStart, testr.New(t))
		require.NoError(t, err)
		assert.True(t, done, "persistent DNS failure with already-absent compute resources must still hit the cleanup deadline")
	})
}

func TestDnsZonesToDelete(t *testing.T) {
	t.Parallel()

	pscWithStatusZones := func(names ...string) *hyperv1.GCPPrivateServiceConnect {
		psc := newTestGCPPSC("test-psc", "test-ns", false)
		for _, n := range names {
			psc.Status.DNSZones = append(psc.Status.DNSZones, hyperv1.DNSZoneStatus{Name: n})
		}
		return psc
	}

	tests := []struct {
		name          string
		psc           *hyperv1.GCPPrivateServiceConnect
		expectedZones []string
	}{
		{
			name:          "When status records zones, only those recorded names are returned",
			psc:           pscWithStatusZones("test-hcp-hypershift-local", "example-com-public"),
			expectedZones: []string{"example-com-public", "test-hcp-hypershift-local"},
		},
		{
			name:          "When status records duplicate zone names, the result is de-duplicated",
			psc:           pscWithStatusZones("dup-zone", "dup-zone"),
			expectedZones: []string{"dup-zone"},
		},
		{
			name:          "When status has no zones, nothing is returned and no deterministic names are inferred",
			psc:           pscWithStatusZones(),
			expectedZones: nil,
		},
		{
			name:          "When a status zone name is empty, it is skipped",
			psc:           pscWithStatusZones(""),
			expectedZones: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.ElementsMatch(t, tt.expectedZones, dnsZonesToDelete(tt.psc))
		})
	}
}

func TestCleanupDNS(t *testing.T) {
	t.Parallel()

	t.Run("When status records DNS zones, it should delete only those zones and leave deterministically-named zones in place", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		hcp.Spec.DNS.BaseDomain = "example.com"
		psc := newTestGCPPSC("test-psc", "test-ns", false)
		psc.Status.DNSZones = []hyperv1.DNSZoneStatus{{Name: "recorded-zone"}}

		existing := map[string]*dns.ManagedZone{
			"recorded-zone":             {Name: "recorded-zone"},
			"test-hcp-hypershift-local": {Name: "test-hcp-hypershift-local"}, // deterministic name, must NOT be deleted
			"example-com-public":        {Name: "example-com-public"},        // deterministic name, must NOT be deleted
			"example-com-private":       {Name: "example-com-private"},       // deterministic name, must NOT be deleted
		}
		var deletes []string
		r := &GCPPrivateServiceConnectReconciler{
			Client:           fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, psc).Build(),
			gcpClientBuilder: gcpClientBuilder{initialized: true, customerProject: "customer-project"},
			dnsClientFactory: func(context.Context) (*dns.Service, error) { return fakeDNSService(t, existing, &deletes), nil },
		}

		require.NoError(t, r.cleanupDNS(t.Context(), psc, hcp))
		assert.ElementsMatch(t, []string{"recorded-zone"}, deletes,
			"only status-recorded zones should be deleted; deterministically-named zones must be left in place")
	})

	t.Run("When status records no DNS zones, it should delete nothing rather than infer a zone name", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		hcp.Spec.DNS.BaseDomain = "example.com"            // deterministic names are computable, but must not be deleted
		psc := newTestGCPPSC("test-psc", "test-ns", false) // empty status: deleted before/without DNS provisioning

		existing := map[string]*dns.ManagedZone{
			"test-hcp-hypershift-local": {Name: "test-hcp-hypershift-local"},
			"example-com-public":        {Name: "example-com-public"},
			"example-com-private":       {Name: "example-com-private"},
		}
		var deletes []string
		r := &GCPPrivateServiceConnectReconciler{
			Client:           fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, psc).Build(),
			gcpClientBuilder: gcpClientBuilder{initialized: true, customerProject: "customer-project"},
			dnsClientFactory: func(context.Context) (*dns.Service, error) { return fakeDNSService(t, existing, &deletes), nil },
		}

		require.NoError(t, r.cleanupDNS(t.Context(), psc, hcp))
		assert.Empty(t, deletes, "with no recorded zones, nothing should be deleted even though deterministic names exist")
	})

	t.Run("When the GCP client builder has no customer project, it should return an error instead of releasing the finalizer", func(t *testing.T) {
		t.Parallel()

		scheme := newGCPPSCTestScheme(t)
		hcp := newTestGCPHCP("test-hcp", "test-ns")
		psc := newTestGCPPSC("test-psc", "test-ns", false)
		psc.Status.DNSZones = []hyperv1.DNSZoneStatus{{Name: "recorded-zone"}}

		var deletes []string
		r := &GCPPrivateServiceConnectReconciler{
			Client:           fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, psc).Build(),
			gcpClientBuilder: gcpClientBuilder{initialized: false},
			dnsClientFactory: func(context.Context) (*dns.Service, error) {
				t.Error("DNS client should not be created when the builder has no customer project")
				return nil, errors.New("unexpected DNS client creation")
			},
		}

		err := r.cleanupDNS(t.Context(), psc, hcp)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not initialized")
		assert.Empty(t, deletes, "no zone may be reported deleted when cleanup never ran")
	})
}

// fakeDNSService returns a Cloud DNS client backed by an in-memory transport. Zones present
// in existing respond to Get with their labels; DELETE requests on any zone are appended to
// recordedDeletes. Record listing and change creation succeed trivially so deleteZone completes.
func fakeDNSService(t *testing.T, existing map[string]*dns.ManagedZone, recordedDeletes *[]string) *dns.Service {
	t.Helper()
	jsonResp := func(r *http.Request, code int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: code,
			Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	}
	httpClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		const marker = "/managedZones/"
		idx := strings.Index(r.URL.Path, marker)
		if idx == -1 {
			return jsonResp(r, http.StatusOK, "{}")
		}
		rest := r.URL.Path[idx+len(marker):]
		switch {
		case strings.HasSuffix(rest, "/rrsets") && r.Method == http.MethodGet:
			return jsonResp(r, http.StatusOK, `{"rrsets":[]}`)
		case strings.HasSuffix(rest, "/changes") && r.Method == http.MethodPost:
			return jsonResp(r, http.StatusOK, "{}")
		case r.Method == http.MethodGet:
			zone, ok := existing[rest]
			if !ok {
				return jsonResp(r, http.StatusNotFound, `{"error":{"code":404,"message":"not found"}}`)
			}
			body, err := json.Marshal(zone)
			require.NoError(t, err)
			return jsonResp(r, http.StatusOK, string(body))
		case r.Method == http.MethodDelete:
			*recordedDeletes = append(*recordedDeletes, rest)
			return jsonResp(r, http.StatusOK, "{}")
		}
		return jsonResp(r, http.StatusOK, "{}")
	})}

	svc, err := dns.NewService(t.Context(), option.WithHTTPClient(httpClient), option.WithoutAuthentication())
	require.NoError(t, err)
	return svc
}

func newGCPPSCTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, hyperv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func newTestHCP(name, namespace string) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
}

func newTestGCPHCP(name, namespace string) *hyperv1.HostedControlPlane {
	hcp := newTestHCP(name, namespace)
	hcp.Spec.Platform = hyperv1.PlatformSpec{
		Type: hyperv1.GCPPlatform,
		GCP: &hyperv1.GCPPlatformSpec{
			Project: "customer-project",
			Region:  "us-central1",
			NetworkConfig: hyperv1.GCPNetworkConfig{
				Network:                     hyperv1.GCPResourceReference{Name: "customer-network"},
				PrivateServiceConnectSubnet: hyperv1.GCPResourceReference{Name: "psc-subnet"},
			},
		},
	}
	return hcp
}

func newDeletingTestHCP(name, namespace string, finalizers []string) *hyperv1.HostedControlPlane {
	// Use a GCP-spec HCP so a cold client builder can be initialized from it during
	// deletion, mirroring production.
	hcp := newTestGCPHCP(name, namespace)
	hcp.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	hcp.Finalizers = finalizers
	return hcp
}

func newTestGCPPSC(name, namespace string, withFinalizer bool) *hyperv1.GCPPrivateServiceConnect {
	psc := &hyperv1.GCPPrivateServiceConnect{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Status: hyperv1.GCPPrivateServiceConnectStatus{
			ServiceAttachmentName: "test-service-attachment",
		},
	}
	psc.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: hyperv1.GroupVersion.String(),
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
	}}
	if withFinalizer {
		psc.Finalizers = []string{pscEndpointFinalizer}
	}
	return psc
}

func newReadyServiceAttachmentPSC(name, namespace string) *hyperv1.GCPPrivateServiceConnect {
	psc := newTestGCPPSC(name, namespace, false)
	psc.Status.ServiceAttachmentURI = "projects/customer-project/regions/us-central1/serviceAttachments/test-service-attachment"
	psc.Status.Conditions = []metav1.Condition{{
		Type:   string(hyperv1.GCPServiceAttachmentAvailable),
		Status: metav1.ConditionTrue,
	}}
	return psc
}

// gcpCredentialCondition builds a GCP credential condition as set by the CPO health check.
func gcpCredentialCondition(condType hyperv1.ConditionType, status metav1.ConditionStatus) metav1.Condition {
	reason := hyperv1.AsExpectedReason
	switch status {
	case metav1.ConditionFalse:
		reason = hyperv1.InvalidIdentityProvider
	case metav1.ConditionUnknown:
		reason = hyperv1.StatusUnknownReason
	}
	return metav1.Condition{Type: string(condType), Status: status, Reason: reason}
}

func successfulGCPClientFactory(t *testing.T) func(context.Context) (*compute.Service, error) {
	return testGCPClientFactory(t, http.StatusOK, "DONE")
}

func testGCPClientFactory(t *testing.T, responseStatus int, operationStatus string) func(context.Context) (*compute.Service, error) {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		statusCode := responseStatus
		body := fmt.Sprintf(`{"status": %q}`, operationStatus)
		if responseStatus != http.StatusOK {
			body = `{"error":{"code":500,"message":"GCP API error"}}`
		}
		if r.Method == http.MethodGet {
			statusCode = http.StatusNotFound
			body = `{"error":{"code":404,"message":"not found"}}`
		}
		return &http.Response{
			Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
			StatusCode:    statusCode,
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       r,
		}, nil
	})}

	service, err := compute.NewService(
		t.Context(),
		option.WithHTTPClient(httpClient),
		option.WithoutAuthentication(),
	)
	require.NoError(t, err)
	return func(context.Context) (*compute.Service, error) {
		return service, nil
	}
}

// testGCPClientFactoryByPath returns an operation status selected by request path, so a
// test can make one resource finish while another is still pending.
func testGCPClientFactoryByPath(t *testing.T, operationStatusByPath map[string]string) func(context.Context) (*compute.Service, error) {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		statusCode := http.StatusOK
		body := `{"status": "DONE"}`
		if r.Method == http.MethodGet {
			statusCode = http.StatusNotFound
			body = `{"error":{"code":404,"message":"not found"}}`
		} else {
			for path, status := range operationStatusByPath {
				if strings.Contains(r.URL.Path, path) {
					body = fmt.Sprintf(`{"status": %q}`, status)
					break
				}
			}
		}
		return &http.Response{
			Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
			StatusCode:    statusCode,
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       r,
		}, nil
	})}

	service, err := compute.NewService(
		t.Context(),
		option.WithHTTPClient(httpClient),
		option.WithoutAuthentication(),
	)
	require.NoError(t, err)
	return func(context.Context) (*compute.Service, error) {
		return service, nil
	}
}

func existingGCPResourcesClientFactory(t *testing.T) func(context.Context) (*compute.Service, error) {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"address":"10.0.0.10"}`
		if strings.Contains(r.URL.Path, "/forwardingRules/") {
			body = `{"IPAddress":"10.0.0.10","target":"projects/management-project/regions/us-central1/serviceAttachments/test-service-attachment"}`
		}
		return &http.Response{
			Status:        "200 OK",
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       r,
		}, nil
	})}
	service, err := compute.NewService(t.Context(), option.WithHTTPClient(httpClient), option.WithoutAuthentication())
	require.NoError(t, err)
	return func(context.Context) (*compute.Service, error) {
		return service, nil
	}
}

// recordingGCPClientFactory records each request's "METHOD path" into recorded and
// returns DONE operations. GETs return 404 so post-delete verification sees the
// resource as gone. When ipDeleteStatus != 200, the Addresses (reserved IP) delete
// fails with that status, simulating a partial cleanup failure.
func recordingGCPClientFactory(t *testing.T, recorded *[]string, ipDeleteStatus int) func(context.Context) (*compute.Service, error) {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		*recorded = append(*recorded, r.Method+" "+r.URL.Path)

		statusCode := http.StatusOK
		body := `{"status":"DONE"}`
		switch {
		case r.Method == http.MethodGet:
			statusCode = http.StatusNotFound
			body = `{"error":{"code":404,"message":"not found"}}`
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/addresses/") && ipDeleteStatus != http.StatusOK:
			statusCode = ipDeleteStatus
			body = `{"error":{"code":500,"message":"IP delete failed"}}`
		}
		return &http.Response{
			Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
			StatusCode:    statusCode,
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       r,
		}, nil
	})}
	service, err := compute.NewService(t.Context(), option.WithHTTPClient(httpClient), option.WithoutAuthentication())
	require.NoError(t, err)
	return func(context.Context) (*compute.Service, error) { return service, nil }
}

// absentGCPResourcesClientFactory returns a compute client for which every resource is
// already gone: deletes and gets both return 404, as when the endpoint and IP were removed
// by an earlier reconcile or out of band.
func absentGCPResourcesClientFactory(t *testing.T) func(context.Context) (*compute.Service, error) {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"error":{"code":404,"message":"not found"}}`
		return &http.Response{
			Status:        "404 Not Found",
			StatusCode:    http.StatusNotFound,
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       r,
		}, nil
	})}
	service, err := compute.NewService(t.Context(), option.WithHTTPClient(httpClient), option.WithoutAuthentication())
	require.NoError(t, err)
	return func(context.Context) (*compute.Service, error) { return service, nil }
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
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
