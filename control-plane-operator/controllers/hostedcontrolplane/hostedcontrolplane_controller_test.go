package hostedcontrolplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/infra"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/kas"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/pki"
	endpointresolverv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/endpoint_resolver"
	etcdv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/etcd"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/fg"
	ignitionserverv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/ignitionserver"
	ignitionproxyv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/ignitionserver_proxy"
	ingressoperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/ingressoperator"
	kasv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kas"
	metricsproxyv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/metrics_proxy"
	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	routerv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/router"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/awsapi"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/capabilities"
	fakecapabilities "github.com/openshift/hypershift/support/capabilities/fake"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/imageprovider"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/releaseinfo"
	fakereleaseprovider "github.com/openshift/hypershift/support/releaseinfo/fake"
	"github.com/openshift/hypershift/support/releaseinfo/testutils"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/reference"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/image/docker10"
	routev1 "github.com/openshift/api/route/v1"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/smithy-go"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/msi-dataplane/pkg/dataplane"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	"github.com/docker/distribution"
	"github.com/go-logr/zapr"
	"github.com/opencontainers/go-digest"
	"github.com/prometheus/client_golang/prometheus"
	prometheustestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap/zaptest"
)

func TestReconcileEtcdCerts(t *testing.T) {
	t.Parallel()

	writeErr := fmt.Errorf("client secret write failed")
	shards := &hyperv1.ManagedEtcdSpec{Shards: []hyperv1.ManagedEtcdShardSpec{{Name: "events"}, {Name: "leases"}}}
	tests := []struct {
		name              string
		managementType    hyperv1.EtcdManagementType
		managed           *hyperv1.ManagedEtcdSpec
		existingResources bool
		writeErr          error
	}{
		{
			name:           "When Managed etcd has a nil managed spec, it should generate all native PKI resources",
			managementType: hyperv1.Managed,
		},
		{
			name:           "When Managed etcd has a default managed spec, it should generate all native PKI resources",
			managementType: hyperv1.Managed,
			managed:        &hyperv1.ManagedEtcdSpec{},
		},
		{
			name:           "When Managed etcd has shards, it should generate default and per-shard PKI resources",
			managementType: hyperv1.Managed,
			managed:        shards,
		},
		{
			name:           "When the Managed client secret write fails, it should return the wrapped error",
			managementType: hyperv1.Managed,
			writeErr:       writeErr,
		},
		{
			name:           "When Unmanaged etcd has no PKI resources, it should leave all native PKI resources absent",
			managementType: hyperv1.Unmanaged,
		},
		{
			name:              "When Unmanaged etcd has existing PKI resources, it should leave their data and metadata unchanged",
			managementType:    hyperv1.Unmanaged,
			existingResources: true,
		},
		{
			name:           "When Unmanaged etcd retains managed shard settings, it should leave default and shard PKI resources absent",
			managementType: hyperv1.Unmanaged,
			managed:        shards,
		},
		{
			name:              "When Unmanaged etcd retains managed shard PKI resources, it should leave all data and metadata unchanged",
			managementType:    hyperv1.Unmanaged,
			managed:           shards,
			existingResources: true,
		},
		{
			name: "When the etcd management type is unspecified, it should leave all native PKI resources absent",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hcp := newEtcdTestHCP(tc.managementType)
			hcp.Spec.Etcd.Managed = tc.managed
			p := &pki.PKIParams{OwnerRef: config.OwnerRefFrom(hcp)}
			type pkiResource struct {
				object client.Object
				keys   []string
			}
			resources := []pkiResource{
				{manifests.EtcdSignerSecret(hcp.Namespace), []string{certs.CASignerCertMapKey, certs.CASignerKeyMapKey}},
				{manifests.EtcdSignerCAConfigMap(hcp.Namespace), []string{"ca.crt"}},
				{manifests.EtcdClientSecret(hcp.Namespace), []string{pki.EtcdClientCrtKey, pki.EtcdClientKeyKey}},
				{manifests.EtcdServerSecret(hcp.Namespace), []string{pki.EtcdServerCrtKey, pki.EtcdServerKeyKey}},
				{manifests.EtcdPeerSecret(hcp.Namespace), []string{pki.EtcdPeerCrtKey, pki.EtcdPeerKeyKey}},
				{manifests.EtcdMetricsSignerSecret(hcp.Namespace), []string{certs.CASignerCertMapKey, certs.CASignerKeyMapKey}},
				{manifests.EtcdMetricsSignerCAConfigMap(hcp.Namespace), []string{"ca.crt"}},
				{manifests.EtcdMetricsClientSecret(hcp.Namespace), []string{pki.EtcdClientCrtKey, pki.EtcdClientKeyKey}},
			}
			if tc.managed != nil {
				for _, shard := range tc.managed.Shards {
					shardName := "etcd-" + shard.Name
					resources = append(resources,
						pkiResource{manifests.EtcdShardServerSecret(hcp.Namespace, shardName), []string{pki.EtcdServerCrtKey, pki.EtcdServerKeyKey}},
						pkiResource{manifests.EtcdShardPeerSecret(hcp.Namespace, shardName), []string{pki.EtcdPeerCrtKey, pki.EtcdPeerKeyKey}},
					)
				}
			}
			var objects []client.Object
			if tc.existingResources {
				for _, resource := range resources {
					obj := resource.object
					obj.SetLabels(map[string]string{"external-provider": "supplied"})
					obj.SetAnnotations(map[string]string{"external-provider": "supplied metadata"})
					obj.SetFinalizers([]string{"external-provider/preserve"})
					obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Secret", Name: "external-owner", UID: "external-owner-uid"}})
					switch obj := obj.(type) {
					case *corev1.Secret:
						obj.Type = corev1.SecretTypeOpaque
						obj.Immutable = ptr.To(true)
						obj.Data = map[string][]byte{"external-provider": []byte("supplied metadata")}
						for _, key := range resource.keys {
							obj.Data[key] = []byte("supplied " + obj.Name + " " + key)
						}
					case *corev1.ConfigMap:
						obj.Immutable = ptr.To(true)
						obj.Data = map[string]string{"ca.crt": "supplied CA", "external-provider": "supplied metadata"}
						obj.BinaryData = map[string][]byte{"external-provider": []byte("supplied binary data")}
					}
					objects = append(objects, obj)
				}
			}
			r, operations := newEtcdTestReconciler(hcp, tc.writeErr, objects...)
			var before []client.Object
			if tc.existingResources {
				for _, resource := range resources {
					g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(resource.object), resource.object)).To(Succeed())
					before = append(before, resource.object.DeepCopyObject().(client.Object))
				}
			}
			*operations = etcdTestOperations{}

			err := r.reconcileEtcdCerts(t.Context(), hcp, p, r.createOrUpdate(hcp))
			if tc.writeErr != nil {
				g.Expect(err).To(MatchError("failed to reconcile etcd client secret: client secret write failed"))
				g.Expect(err).To(MatchError(tc.writeErr), "it should preserve the underlying error")
				g.Expect(operations.createOrUpdateCalls).To(Equal(3))
				g.Expect(operations.writes).To(HaveLen(3))
				target := manifests.EtcdClientSecret(hcp.Namespace)
				g.Expect(apierrors.IsNotFound(r.Client.Get(t.Context(), client.ObjectKeyFromObject(target), target))).To(BeTrue())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			if tc.managementType != hyperv1.Managed {
				g.Expect(operations.createOrUpdateCalls).To(BeZero(), "native PKI must not invoke CreateOrUpdate for unmanaged etcd")
				g.Expect(operations.reads).To(BeZero(), "native PKI must not read managed PKI resources for unmanaged etcd")
				g.Expect(operations.writes).To(BeEmpty())
			} else {
				g.Expect(operations.createOrUpdateCalls).To(Equal(len(resources)))
				g.Expect(operations.writes).To(HaveLen(len(resources)))
			}
			for i, resource := range resources {
				obj := resource.object
				err := r.Client.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)
				if tc.managementType != hyperv1.Managed {
					if tc.existingResources {
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(obj).To(Equal(before[i]), "it should preserve %s", obj.GetName())
					} else {
						g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "it should not create %s", obj.GetName())
					}
					continue
				}
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(client.ObjectKeyFromObject(operations.writes[i])).To(Equal(client.ObjectKeyFromObject(obj)))
				g.Expect(obj.GetOwnerReferences()).To(Equal([]metav1.OwnerReference{*config.ControllerOwnerRef(hcp)}))
				for _, key := range resource.keys {
					switch obj := obj.(type) {
					case *corev1.Secret:
						g.Expect(obj.Data[key]).NotTo(BeEmpty(), "%s should contain %s", obj.Name, key)
					case *corev1.ConfigMap:
						g.Expect(obj.Data[key]).NotTo(BeEmpty(), "%s should contain %s", obj.Name, key)
					}
				}
			}
		})
	}
}

func TestReconcileUnmanagedEtcd(t *testing.T) {
	t.Parallel()

	newSource := func(hcp *hyperv1.HostedControlPlane) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   hcp.Namespace,
				Name:        hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name,
				Labels:      map[string]string{"external-provider": "supplied"},
				Annotations: map[string]string{"external-provider": "supplied metadata"},
			},
			Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{
				pki.EtcdClientCrtKey: []byte("supplied certificate"),
				pki.EtcdClientKeyKey: []byte("supplied key"),
				"etcd-client-ca.crt": []byte("supplied CA"),
				"external-provider":  []byte("supplied metadata"),
			},
		}
	}
	t.Run("When supplied credentials change or disappear, it should copy updates and preserve the last valid target", func(t *testing.T) {
		g := NewGomegaWithT(t)
		hcp := newEtcdTestHCP(hyperv1.Unmanaged)
		source := newSource(hcp)
		r, operations := newEtcdTestReconciler(hcp, nil, source)
		createOrUpdate := r.createOrUpdate(hcp)
		target := manifests.EtcdClientSecret(hcp.Namespace)
		reconcileAndCheck := func(expectedWrites int, expectedError string) {
			t.Helper()
			*operations = etcdTestOperations{}
			err := r.reconcileUnmanagedEtcd(t.Context(), hcp, createOrUpdate)
			if expectedError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(expectedError)))
				g.Expect(operations.createOrUpdateCalls).To(BeZero())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(operations.createOrUpdateCalls).To(Equal(1))
			}
			g.Expect(operations.writes).To(HaveLen(expectedWrites))
			for _, write := range operations.writes {
				g.Expect(write).To(BeAssignableToTypeOf(&corev1.Secret{}))
				g.Expect(client.ObjectKeyFromObject(write)).To(Equal(client.ObjectKeyFromObject(target)))
				g.Expect(write.(*corev1.Secret).Data).To(Equal(source.Data))
			}
			g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(target), target)).To(Succeed())
			g.Expect(target.Data).To(Equal(source.Data))
			g.Expect(target.Type).To(Equal(corev1.SecretTypeOpaque))
			g.Expect(target.OwnerReferences).To(Equal([]metav1.OwnerReference{*config.ControllerOwnerRef(hcp)}))
		}

		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
		beforeSource := source.DeepCopy()
		reconcileAndCheck(1, "")
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
		g.Expect(source).To(Equal(beforeSource))

		beforeTarget := target.DeepCopy()
		reconcileAndCheck(0, "")
		g.Expect(target).To(Equal(beforeTarget))

		source.Data[pki.EtcdClientCrtKey] = []byte("replacement certificate")
		source.Data[pki.EtcdClientKeyKey] = []byte("replacement key")
		source.Data["etcd-client-ca.crt"] = []byte("replacement CA")
		g.Expect(r.Client.Update(t.Context(), source)).To(Succeed())
		beforeSource = source.DeepCopy()
		reconcileAndCheck(1, "")
		beforeTarget = target.DeepCopy()
		reconcileAndCheck(0, "")
		g.Expect(target).To(Equal(beforeTarget))
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
		g.Expect(source).To(Equal(beforeSource))

		beforeTarget = target.DeepCopy()
		g.Expect(r.Client.Delete(t.Context(), source)).To(Succeed())
		reconcileAndCheck(0, "failed to get etcd client cert")
		g.Expect(target).To(Equal(beforeTarget))
	})

	tests := []struct {
		name          string
		mutate        func(*hyperv1.HostedControlPlane, *corev1.Secret)
		missingSource bool
		expectedError string
	}{
		{
			name: "When unmanaged metadata is missing, it should return an error without touching the target",
			mutate: func(hcp *hyperv1.HostedControlPlane, _ *corev1.Secret) {
				hcp.Spec.Etcd.Unmanaged = nil
			},
			expectedError: "etcd metadata not specified for unmanaged deployment",
		},
		{
			name: "When the endpoint is missing, it should return an error without touching the target",
			mutate: func(hcp *hyperv1.HostedControlPlane, _ *corev1.Secret) {
				hcp.Spec.Etcd.Unmanaged.Endpoint = ""
			},
			expectedError: "etcd metadata not specified for unmanaged deployment",
		},
		{
			name: "When the source secret name is missing, it should return an error without touching the target",
			mutate: func(hcp *hyperv1.HostedControlPlane, _ *corev1.Secret) {
				hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name = ""
			},
			expectedError: "etcd metadata not specified for unmanaged deployment",
		},
		{
			name:          "When the source secret is missing, it should return an error without touching the target",
			missingSource: true,
			expectedError: "failed to get etcd client cert external-etcd-credentials",
		},
		{
			name: "When the client certificate key is missing, it should return an error without touching the target",
			mutate: func(_ *hyperv1.HostedControlPlane, source *corev1.Secret) {
				delete(source.Data, pki.EtcdClientCrtKey)
			},
			expectedError: "etcd secret external-etcd-credentials does not have client cert",
		},
		{
			name: "When the client private key is missing, it should return an error without touching the target",
			mutate: func(_ *hyperv1.HostedControlPlane, source *corev1.Secret) {
				delete(source.Data, pki.EtcdClientKeyKey)
			},
			expectedError: "etcd secret external-etcd-credentials does not have client key",
		},
		{
			name: "When the client CA key is missing, it should return an error without touching the target",
			mutate: func(_ *hyperv1.HostedControlPlane, source *corev1.Secret) {
				delete(source.Data, "etcd-client-ca.crt")
			},
			expectedError: "etcd secret external-etcd-credentials does not have client ca",
		},
		{
			name: "When the source secret data is nil, it should return an error without touching the target",
			mutate: func(_ *hyperv1.HostedControlPlane, source *corev1.Secret) {
				source.Data = nil
			},
			expectedError: "etcd secret external-etcd-credentials does not have client cert",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, existingTarget := range []bool{false, true} {
				name := "When the target is absent, it should leave it absent"
				if existingTarget {
					name = "When the target exists, it should preserve its data and metadata"
				}
				t.Run(name, func(t *testing.T) {
					g := NewGomegaWithT(t)
					hcp := newEtcdTestHCP(hyperv1.Unmanaged)
					source := newSource(hcp)
					if tc.mutate != nil {
						tc.mutate(hcp, source)
					}
					var objects []client.Object
					if !tc.missingSource {
						objects = append(objects, source)
					}
					target := manifests.EtcdClientSecret(hcp.Namespace)
					if existingTarget {
						target.Type = corev1.SecretTypeTLS
						target.Data = map[string][]byte{
							pki.EtcdClientCrtKey: []byte("last valid certificate"),
							pki.EtcdClientKeyKey: []byte("last valid key"),
							"etcd-client-ca.crt": []byte("last valid CA"),
							"external-provider":  []byte("last valid metadata"),
						}
						target.Labels = map[string]string{"external-provider": "supplied"}
						target.Annotations = map[string]string{"external-provider": "supplied metadata"}
						target.OwnerReferences = []metav1.OwnerReference{*config.ControllerOwnerRef(hcp)}
						objects = append(objects, target)
					}
					r, operations := newEtcdTestReconciler(hcp, nil, objects...)
					if existingTarget {
						g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(target), target)).To(Succeed())
					}
					beforeTarget := target.DeepCopy()
					if !tc.missingSource {
						g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
					}
					beforeSource := source.DeepCopy()
					*operations = etcdTestOperations{}

					err := r.reconcileUnmanagedEtcd(t.Context(), hcp, r.createOrUpdate(hcp))
					g.Expect(err).To(MatchError(ContainSubstring(tc.expectedError)))
					if tc.missingSource {
						g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "it should preserve the source read error")
					}
					g.Expect(operations.createOrUpdateCalls).To(BeZero())
					g.Expect(operations.writes).To(BeEmpty())
					err = r.Client.Get(t.Context(), client.ObjectKeyFromObject(target), target)
					if existingTarget {
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(target).To(Equal(beforeTarget))
					} else {
						g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
					}
					if !tc.missingSource {
						g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
						g.Expect(source).To(Equal(beforeSource))
					}
				})
			}
		})
	}
	t.Run("When the target secret update fails, it should return the error and preserve the last valid credentials", func(t *testing.T) {
		g := NewGomegaWithT(t)
		hcp := newEtcdTestHCP(hyperv1.Unmanaged)
		source := newSource(hcp)
		target := manifests.EtcdClientSecret(hcp.Namespace)
		target.Type = corev1.SecretTypeOpaque
		target.OwnerReferences = []metav1.OwnerReference{*config.ControllerOwnerRef(hcp)}
		target.Data = map[string][]byte{
			pki.EtcdClientCrtKey: []byte("last valid certificate"),
			pki.EtcdClientKeyKey: []byte("last valid key"),
			"etcd-client-ca.crt": []byte("last valid CA"),
		}
		writeErr := fmt.Errorf("client secret update failed")
		r, operations := newEtcdTestReconciler(hcp, writeErr, source, target)
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(target), target)).To(Succeed())
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
		beforeTarget := target.DeepCopy()
		beforeSource := source.DeepCopy()

		err := r.reconcileUnmanagedEtcd(t.Context(), hcp, r.createOrUpdate(hcp))
		g.Expect(err).To(MatchError(writeErr))
		g.Expect(operations.createOrUpdateCalls).To(Equal(1))
		g.Expect(operations.writes).To(HaveLen(1))
		g.Expect(client.ObjectKeyFromObject(operations.writes[0])).To(Equal(client.ObjectKeyFromObject(target)))
		g.Expect(operations.writes[0].(*corev1.Secret).Data).To(Equal(source.Data))
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(target), target)).To(Succeed())
		g.Expect(target).To(Equal(beforeTarget))
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
		g.Expect(source).To(Equal(beforeSource))
	})

	t.Run("When all required keys are present with empty values, it should copy them without content validation", func(t *testing.T) {
		g := NewGomegaWithT(t)
		hcp := newEtcdTestHCP(hyperv1.Unmanaged)
		source := newSource(hcp)
		source.Data = map[string][]byte{pki.EtcdClientCrtKey: nil, pki.EtcdClientKeyKey: {}, "etcd-client-ca.crt": nil}
		r, operations := newEtcdTestReconciler(hcp, nil, source)
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
		beforeSource := source.DeepCopy()
		*operations = etcdTestOperations{}
		g.Expect(r.reconcileUnmanagedEtcd(t.Context(), hcp, r.createOrUpdate(hcp))).To(Succeed())
		g.Expect(operations.createOrUpdateCalls).To(Equal(1))
		g.Expect(operations.writes).To(HaveLen(1))
		target := manifests.EtcdClientSecret(hcp.Namespace)
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(target), target)).To(Succeed())
		g.Expect(target.Data).To(Equal(source.Data))
		g.Expect(target.Type).To(Equal(corev1.SecretTypeOpaque))
		g.Expect(target.OwnerReferences).To(Equal([]metav1.OwnerReference{*config.ControllerOwnerRef(hcp)}))
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(source), source)).To(Succeed())
		g.Expect(source).To(Equal(beforeSource))
	})
}

func TestReconcileCPOV2(t *testing.T) {
	t.Parallel()

	t.Run("When PKI reconciliation is disabled, it should still copy supplied unmanaged etcd credentials", func(t *testing.T) {
		g := NewGomegaWithT(t)
		hcp := newEtcdTestHCP(hyperv1.Unmanaged)
		hcp.Annotations = map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"}
		source := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name},
			Data: map[string][]byte{
				pki.EtcdClientCrtKey: []byte("supplied certificate"),
				pki.EtcdClientKeyKey: []byte("supplied key"),
				"etcd-client-ca.crt": []byte("supplied CA"),
			},
		}
		// Stop after credential copying to avoid reconciling unrelated components.
		stopErr := fmt.Errorf("stop after unmanaged etcd reconciliation")
		metricsConfigKey := client.ObjectKeyFromObject(metrics.SREMetricsSetConfigurationConfigMap(hcp.Namespace))
		r := &HostedControlPlaneReconciler{
			MetricsSet: metrics.MetricsSetSRE,
			Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(source).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok && key == metricsConfigKey {
						return stopErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build(),
		}
		r.setup(upsert.New(false).CreateOrUpdate)

		err := r.reconcileCPOV2(t.Context(), hcp, infra.InfrastructureStatus{}, nil, nil)
		g.Expect(err).To(MatchError(stopErr))
		target := manifests.EtcdClientSecret(hcp.Namespace)
		g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(target), target)).To(Succeed())
		g.Expect(target.Data).To(Equal(source.Data))
		g.Expect(target.Type).To(Equal(corev1.SecretTypeOpaque))
		g.Expect(target.OwnerReferences).To(Equal([]metav1.OwnerReference{*config.ControllerOwnerRef(hcp)}))
	})

	t.Run("When PKI reconciliation is disabled, it should still require unmanaged etcd credentials", func(t *testing.T) {
		g := NewGomegaWithT(t)
		hcp := newEtcdTestHCP(hyperv1.Unmanaged)
		hcp.Annotations = map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"}
		r, _ := newEtcdTestReconciler(hcp, nil)

		err := r.reconcileCPOV2(t.Context(), hcp, infra.InfrastructureStatus{}, nil, nil)
		g.Expect(err).To(MatchError(ContainSubstring("failed to reconcile etcd: failed to get etcd client cert external-etcd-credentials")))
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
}

func newEtcdTestHCP(managementType hyperv1.EtcdManagementType) *hyperv1.HostedControlPlane {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test", Name: "test", UID: "test-hcp-uid"},
		Spec:       hyperv1.HostedControlPlaneSpec{Etcd: hyperv1.EtcdSpec{ManagementType: managementType}},
	}
	if managementType == hyperv1.Unmanaged {
		hcp.Spec.Etcd.Unmanaged = &hyperv1.UnmanagedEtcdSpec{
			Endpoint: "https://external-etcd.clusters-test.svc:2379",
			TLS:      hyperv1.EtcdTLSConfig{ClientSecret: corev1.LocalObjectReference{Name: "external-etcd-credentials"}},
		}
	}
	return hcp
}

type etcdTestOperations struct {
	createOrUpdateCalls int
	reads               int
	writes              []client.Object
}

func newEtcdTestReconciler(hcp *hyperv1.HostedControlPlane, writeErr error, objects ...client.Object) (*HostedControlPlaneReconciler, *etcdTestOperations) {
	operations := &etcdTestOperations{}
	targetKey := client.ObjectKeyFromObject(manifests.EtcdClientSecret(hcp.Namespace))
	record := func(obj client.Object) error {
		operations.writes = append(operations.writes, obj.DeepCopyObject().(client.Object))
		if _, ok := obj.(*corev1.Secret); ok && client.ObjectKeyFromObject(obj) == targetKey {
			return writeErr
		}
		return nil
	}
	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			operations.reads++
			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := record(obj); err != nil {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := record(obj); err != nil {
				return err
			}
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := record(obj); err != nil {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := &HostedControlPlaneReconciler{Client: c}
	createOrUpdate := upsert.New(false).CreateOrUpdate
	r.setup(func(ctx context.Context, c client.Client, obj client.Object, mutate controllerutil.MutateFn) (controllerutil.OperationResult, error) {
		operations.createOrUpdateCalls++
		return createOrUpdate(ctx, c, obj, mutate)
	})
	return r, operations
}

func TestReconcileKubeadminPassword(t *testing.T) {
	t.Parallel()
	targetNamespace := "test"

	testsCases := []struct {
		name                 string
		hcp                  *hyperv1.HostedControlPlane
		expectedOutputSecret *corev1.Secret
	}{
		{
			name: "When OAuth config is specified it should not create kubeadmin secret",
			hcp: &hyperv1.HostedControlPlane{
				TypeMeta: metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: targetNamespace,
					Name:      "cluster1",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						OAuth: &configv1.OAuthSpec{
							IdentityProviders: []configv1.IdentityProvider{
								{
									IdentityProviderConfig: configv1.IdentityProviderConfig{
										Type: configv1.IdentityProviderTypeOpenID,
										OpenID: &configv1.OpenIDIdentityProvider{
											ClientID: "clientid1",
											ClientSecret: configv1.SecretNameReference{
												Name: "clientid1-secret-name",
											},
											Issuer: "https://example.com/identity",
											Claims: configv1.OpenIDClaims{
												Email:             []string{"email"},
												Name:              []string{"clientid1-secret-name"},
												PreferredUsername: []string{"preferred_username"},
											},
										},
									},
									Name:          "IAM",
									MappingMethod: "lookup",
								},
							},
						},
					},
				},
			},
			expectedOutputSecret: nil,
		},
		{
			name: "When OAuth config is not specified it should create default kubeadmin secret",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: targetNamespace,
					Name:      "cluster1",
				},
			},
			expectedOutputSecret: common.KubeadminPasswordSecret(targetNamespace),
		},
	}

	for _, tc := range testsCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			fakeClient := fake.NewClientBuilder().Build()
			r := &HostedControlPlaneReconciler{
				Client: fakeClient,
				Log:    ctrl.LoggerFrom(t.Context()),
			}
			err := r.reconcileKubeadminPassword(t.Context(), tc.hcp, tc.hcp.Spec.Configuration != nil && tc.hcp.Spec.Configuration.OAuth != nil, controllerutil.CreateOrUpdate)
			g.Expect(err).NotTo(HaveOccurred())

			actualSecret := common.KubeadminPasswordSecret(targetNamespace)
			err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(actualSecret), actualSecret)
			if tc.expectedOutputSecret != nil {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(actualSecret.Data).To(HaveKey("password"))
				g.Expect(actualSecret.Data["password"]).ToNot(BeEmpty())
			} else {
				if !apierrors.IsNotFound(err) {
					g.Expect(err).NotTo(HaveOccurred())
				}
			}
		})
	}
}

func TestReconcileCombinedPullSecret(t *testing.T) {
	t.Parallel()

	validPullSecret := []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"}}}`)
	mergedData := []byte(`{"auths":{"registry.redhat.io":{"auth":"dXNlcjpwYXNz"},"custom.io":{"auth":"Y3VzdG9t"}}}`)
	targetNamespace := "test-ns"

	tests := []struct {
		name             string
		existingObjects  []client.Object
		interceptorFuncs *interceptor.Funcs
		expectErr        bool
		errContains      string
		expectedData     []byte
	}{
		{
			name: "When combined-pull-secret is absent, it should create it from pull-secret",
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: targetNamespace},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: validPullSecret},
				},
			},
			expectedData: validPullSecret,
		},
		{
			name: "When combined-pull-secret already has data, it should preserve it",
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: targetNamespace},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: validPullSecret},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "combined-pull-secret", Namespace: targetNamespace},
					Type:       corev1.SecretTypeDockerConfigJson,
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: mergedData},
				},
			},
			expectedData: mergedData,
		},
		{
			name: "When combined-pull-secret exists with empty data, it should seed from pull-secret",
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: targetNamespace},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: validPullSecret},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "combined-pull-secret", Namespace: targetNamespace},
					Type:       corev1.SecretTypeDockerConfigJson,
					Data:       map[string][]byte{},
				},
			},
			expectedData: validPullSecret,
		},
		{
			name:        "When pull-secret is missing, it should return an error",
			expectErr:   true,
			errContains: "failed to get pull-secret",
		},
		{
			name: "When pull-secret is missing .dockerconfigjson key, it should return an error",
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: targetNamespace},
					Data:       map[string][]byte{},
				},
			},
			expectErr:   true,
			errContains: ".dockerconfigjson",
		},
		{
			name: "When createOrUpdate fails for combined-pull-secret, it should return an error",
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: targetNamespace},
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: validPullSecret},
				},
			},
			interceptorFuncs: &interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if s, ok := obj.(*corev1.Secret); ok && s.Name == "combined-pull-secret" {
						return fmt.Errorf("forbidden")
					}
					return c.Create(ctx, obj, opts...)
				},
			},
			expectErr:   true,
			errContains: "failed to reconcile combined-pull-secret",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: targetNamespace,
				},
			}

			builder := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.existingObjects...)
			if tc.interceptorFuncs != nil {
				builder = builder.WithInterceptorFuncs(*tc.interceptorFuncs)
			}
			fakeClient := builder.Build()
			r := &HostedControlPlaneReconciler{
				Client: fakeClient,
				Log:    ctrl.LoggerFrom(t.Context()),
			}

			err := r.reconcileCombinedPullSecret(t.Context(), hcp, controllerutil.CreateOrUpdate)
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.errContains))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())

			combinedSecret := common.CombinedPullSecret(targetNamespace)
			g.Expect(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(combinedSecret), combinedSecret)).To(Succeed())
			g.Expect(combinedSecret.Type).To(Equal(corev1.SecretTypeDockerConfigJson))
			g.Expect(combinedSecret.Data[corev1.DockerConfigJsonKey]).To(Equal(tc.expectedData))
		})
	}
}

func TestReconcileIgnitionServer(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockedProviderWithOpenshiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.20.0"), nil).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetRegistryOverrides().Return(map[string]string{"registry": "override"}).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetOpenShiftImageRegistryOverrides().Return(map[string][]string{"registry": {"override"}}).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Configuration: &hyperv1.ClusterConfiguration{
				FeatureGate: &configv1.FeatureGateSpec{
					FeatureGateSelection: configv1.FeatureGateSelection{
						FeatureSet: configv1.Default,
					},
				},
			},
			Services: []hyperv1.ServicePublishingStrategyMapping{
				{
					Service: hyperv1.Ignition,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
						Type: hyperv1.Route,
					},
				},
			},
			Networking: hyperv1.ClusterNetworking{
				APIServer: &hyperv1.APIServerNetworking{
					Port:             ptr.To[int32](2040),
					AdvertiseAddress: ptr.To("1.2.3.4"),
				},
			},
			Etcd: hyperv1.EtcdSpec{
				ManagementType: hyperv1.Managed,
			},
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.IBMCloudPlatform,
				IBMCloud: &hyperv1.IBMCloudPlatformSpec{
					ProviderType: configv1.IBMCloudProviderTypeVPC,
				},
				GCP: &hyperv1.GCPPlatformSpec{
					Project: "my-project",
					Region:  "us-central1",
					NetworkConfig: hyperv1.GCPNetworkConfig{
						Network: hyperv1.GCPResourceReference{
							Name: "my-network",
						},
					},
				},
			},
		},
	}

	cpContext := controlplanecomponent.ControlPlaneContext{
		Context:                  t.Context(),
		ApplyProvider:            upsert.NewApplyProvider(true),
		ReleaseImageProvider:     testutil.FakeImageProvider(),
		UserReleaseImageProvider: testutil.FakeImageProvider(),
		SkipPredicate:            false,
		SkipCertificateSigning:   false,
		HCP:                      hcp,
	}

	tests := []struct {
		name        string
		annotations map[string]string
		caCert      *corev1.Secret
		servingCert *corev1.Secret
	}{
		{
			name:        "When no certs or extra annotations exist it should reconcile successfully",
			annotations: map[string]string{},
			caCert:      nil,
			servingCert: nil,
		},
		{
			name: "When premade certs exist with DisablePKIReconciliation annotation it should preserve them",
			annotations: map[string]string{
				hyperv1.DisablePKIReconciliationAnnotation: "true",
			},
			caCert: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ignition-server-ca-cert",
					Namespace: "hcp-namespace",
				},
				Data: map[string][]byte{
					corev1.TLSCertKey:       []byte("fake"),
					corev1.TLSPrivateKeyKey: []byte("fake"),
				},
			},
			servingCert: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ignition-server-serving-cert",
					Namespace: "hcp-namespace",
				},
				Data: map[string][]byte{
					corev1.TLSCertKey:       []byte("fake"),
					corev1.TLSPrivateKeyKey: []byte("fake"),
				},
			},
		},
		{
			name: "When no certs exist with DisablePKIReconciliation annotation it should skip cert creation",
			annotations: map[string]string{
				hyperv1.DisablePKIReconciliationAnnotation: "true",
			},
			caCert:      nil,
			servingCert: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hcp.ObjectMeta.Annotations = tt.annotations

			ignitionComponent := ignitionserverv2.NewComponent(mockedProviderWithOpenshiftImageRegistryOverrides, "")
			fakeObjects, err := componentsFakeObjects(hcp.Namespace, configv1.Default)
			if err != nil {
				t.Fatalf("failed to generate fake objects: %v", err)
			}
			fakeDeps := componentsFakeDependencies(ignitionComponent.Name(), hcp.Namespace)

			ignitionCerts := []client.Object{}
			if tt.caCert != nil {
				ignitionCerts = append(ignitionCerts, tt.caCert)
			}
			if tt.servingCert != nil {
				ignitionCerts = append(ignitionCerts, tt.servingCert)
			}

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(fakeObjects...).
				WithObjects(fakeDeps...).
				WithObjects(ignitionCerts...).
				Build()
			cpContext.Client = fakeClient

			if err := ignitionComponent.Reconcile(cpContext); err != nil {
				t.Fatalf("failed to reconcile: %v", err)
			}

			gotCACert := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ignition-server-ca-cert",
					Namespace: "hcp-namespace",
				},
			}
			gotServingCert := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ignition-server-serving-cert",
					Namespace: "hcp-namespace",
				},
			}

			_, hasPKIAnnotation := tt.annotations[hyperv1.DisablePKIReconciliationAnnotation]
			expectCACert := !hasPKIAnnotation || tt.caCert != nil
			expectServingCert := !hasPKIAnnotation || tt.servingCert != nil

			err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(gotCACert), gotCACert)
			if err != nil && expectCACert {
				t.Fatalf("ignition-server-ca-cert does not exist")
			} else if err == nil && !expectCACert {
				t.Fatalf("ignition-server-ca-cert exists")
			}

			err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(gotServingCert), gotServingCert)
			if err != nil && expectServingCert {
				t.Fatalf("ignition-server-serving-cert does not exist")
			} else if err == nil && !expectServingCert {
				t.Fatalf("ignition-server-serving-cert exists")
			}

			if tt.caCert != nil {
				wantKey := string(tt.caCert.Data[corev1.TLSCertKey])
				gotKey := string(gotCACert.Data[corev1.TLSCertKey])
				if wantKey != gotKey {
					t.Fatalf("ignition-server-ca-cert data mismatch: want %v, got %v", wantKey, gotKey)
				}
			}
			if tt.servingCert != nil {
				wantKey := string(tt.servingCert.Data[corev1.TLSCertKey])
				gotKey := string(gotServingCert.Data[corev1.TLSCertKey])
				if wantKey != gotKey {
					t.Fatalf("ignition-server-serving-cert data mismatch: want %v, got %v", wantKey, gotKey)
				}
			}
		})
	}
}

func TestHostedControlPlaneReconciler_EtcdRestoredConditionForSTS(t *testing.T) {
	t.Parallel()
	testsCases := []struct {
		name              string
		sts               *appsv1.StatefulSet
		pods              []corev1.Pod
		expectNil         bool
		expectedCondition metav1.Condition
	}{
		{
			name: "When single replica pod is ready it should return condition true",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: "thens",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](1),
				},
				Status: appsv1.StatefulSetStatus{
					Replicas:      1,
					ReadyReplicas: 1,
				},
			},
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-0",
						Namespace: "thens",
						Labels: map[string]string{
							"app": "etcd",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: true,
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:   string(hyperv1.EtcdSnapshotRestored),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.AsExpectedReason,
			},
		},
		{
			name: "When pod is not ready it should return condition false",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: "thens",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](1),
				},
				Status: appsv1.StatefulSetStatus{
					Replicas:      1,
					ReadyReplicas: 1,
				},
			},
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-0",
						Namespace: "thens",
						Labels: map[string]string{
							"app": "etcd",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: false,
								LastTerminationState: corev1.ContainerState{
									Terminated: &corev1.ContainerStateTerminated{
										ExitCode: 1,
										Reason:   "somethingfailed",
									},
								},
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:    string(hyperv1.EtcdSnapshotRestored),
				Status:  metav1.ConditionFalse,
				Reason:  "somethingfailed",
				Message: "etcd-init container failed (exit code 1)",
			},
		},
		{
			name: "When init container is failing and the StatefulSet is not ready it should return condition false",
			// This is the PR #9146 verification finding: a failing etcd-init
			// container prevents the StatefulSet from ever becoming ready, so
			// failure detection must not be gated on StatefulSet readiness.
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd-configmaps",
					Namespace: "thens",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](1),
				},
				Status: appsv1.StatefulSetStatus{
					Replicas:      1,
					ReadyReplicas: 0,
				},
			},
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-configmaps-0",
						Namespace: "thens",
						Labels: map[string]string{
							"app": "etcd-configmaps",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: false,
								State: corev1.ContainerState{
									Waiting: &corev1.ContainerStateWaiting{
										Reason:  "CrashLoopBackOff",
										Message: "back-off 5m0s restarting failed container",
									},
								},
								LastTerminationState: corev1.ContainerState{
									Terminated: &corev1.ContainerStateTerminated{
										ExitCode: 1,
										Reason:   "Error",
										Message:  "failed to download snapshot: NoSuchKey",
									},
								},
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:    string(hyperv1.EtcdSnapshotRestored),
				Status:  metav1.ConditionFalse,
				Reason:  "Error",
				Message: "etcd-init container failed (exit code 1): failed to download snapshot: NoSuchKey",
			},
		},
		{
			name: "When init container terminated with a non-zero exit code in its current state it should return condition false",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: "thens",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](1),
				},
				Status: appsv1.StatefulSetStatus{
					Replicas:      1,
					ReadyReplicas: 0,
				},
			},
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-0",
						Namespace: "thens",
						Labels: map[string]string{
							"app": "etcd",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: false,
								State: corev1.ContainerState{
									Terminated: &corev1.ContainerStateTerminated{
										ExitCode: 1,
										Reason:   "Error",
									},
								},
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:    string(hyperv1.EtcdSnapshotRestored),
				Status:  metav1.ConditionFalse,
				Reason:  "Error",
				Message: "etcd-init container failed (exit code 1)",
			},
		},
		{
			name: "When multiple replica pods are ready it should return condition true",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: "thens",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](3),
				},
				Status: appsv1.StatefulSetStatus{
					Replicas:      3,
					ReadyReplicas: 3,
				},
			},
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-0",
						Namespace: "thens",
						Labels: map[string]string{
							"app": "etcd",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: true,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-1",
						Namespace: "thens",
						Labels: map[string]string{
							"app": "etcd",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: true,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-2",
						Namespace: "thens",
						Labels: map[string]string{
							"app": "etcd",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: true,
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:   string(hyperv1.EtcdSnapshotRestored),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.AsExpectedReason,
			},
		},
		{
			// A restore still in progress (no termination states, StatefulSet
			// not ready) must not produce a condition.
			name:      "When init container is still running and the StatefulSet is not ready it should return nil",
			expectNil: true,
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: "thens",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](1),
				},
				Status: appsv1.StatefulSetStatus{
					Replicas:      1,
					ReadyReplicas: 0,
				},
			},
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-0",
						Namespace: "thens",
						Labels: map[string]string{
							"app": "etcd",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: false,
								State: corev1.ContainerState{
									Running: &corev1.ContainerStateRunning{},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tc := range testsCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			podList := &corev1.PodList{
				Items: tc.pods,
			}
			fakeClient := fake.NewClientBuilder().WithLists(podList).Build()
			r := &HostedControlPlaneReconciler{
				Client: fakeClient,
				Log:    ctrl.LoggerFrom(t.Context()),
			}

			conditionPtr := r.etcdRestoredConditionForSTS(t.Context(), tc.sts, tc.sts.Name)
			if tc.expectNil {
				g.Expect(conditionPtr).To(BeNil())
				return
			}
			g.Expect(conditionPtr).ToNot(BeNil())
			g.Expect(*conditionPtr).To(Equal(tc.expectedCondition))
		})
	}
}

func sampleHCP(t *testing.T) *hyperv1.HostedControlPlane {
	t.Helper()
	rawHCP := `apiVersion: hypershift.openshift.io/v1beta1
kind: HostedControlPlane
metadata:
  annotations:
    hypershift.openshift.io/cluster: cewong/cewong-dev
  finalizers:
  - hypershift.openshift.io/finalizer
  generation: 1
  labels:
    cluster.x-k8s.io/cluster-name: cewong-dev-4nvh8
  name: foo
  namespace: bar
  ownerReferences:
  - apiVersion: cluster.x-k8s.io/v1beta1
    blockOwnerDeletion: true
    controller: true
    kind: Cluster
    name: cewong-dev-4nvh8
    uid: 01657128-83b6-4ed8-8814-1d735a374d24
  resourceVersion: "216428710"
  uid: ed1353cb-758d-4c87-b302-233976f93271
spec:
  autoscaling: {}
  clusterID: 5878727a-1200-4fd5-802f-f0218b8af12c
  controllerAvailabilityPolicy: SingleReplica
  dns:
    baseDomain: hypershift.cesarwong.com
    privateZoneID: Z081271024WU1LT4DEEIV
    publicZoneID: Z0676342TNL7FZTLRDUL
  etcd:
    managed:
      storage:
        persistentVolume:
          size: 4Gi
        type: PersistentVolume
    managementType: Managed
  fips: false
  infraID: cewong-dev-4nvh8
  infrastructureAvailabilityPolicy: SingleReplica
  issuerURL: https://hypershift-ci-1-oidc.s3.us-east-1.amazonaws.com/cewong-dev-4nvh8
  machineCIDR: 10.0.0.0/16
  networkType: OVNKubernetes
  networking:
    clusterNetwork:
    - cidr: 10.132.0.0/14
    machineNetwork:
    - cidr: 10.0.0.0/16
    networkType: OVNKubernetes
    serviceNetwork:
    - cidr: 172.29.0.0/16
  olmCatalogPlacement: management
  platform:
    aws:
      cloudProviderConfig:
        subnet:
          id: subnet-099bf416521d0628a
        vpc: vpc-0d5303991a390921f
        zone: us-east-2a
      controlPlaneOperatorCreds: {}
      endpointAccess: Public
      kubeCloudControllerCreds:
        name: cloud-controller-creds
      nodePoolManagementCreds: {}
      region: us-east-2
      resourceTags:
      - key: kubernetes.io/cluster/cewong-dev-4nvh8
        value: owned
      roles:
      - arn: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-openshift-ingress
        name: cloud-credentials
        namespace: openshift-ingress-operator
      - arn: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-openshift-image-registry
        name: installer-cloud-credentials
        namespace: openshift-image-registry
      - arn: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-aws-ebs-csi-driver-controller
        name: ebs-cloud-credentials
        namespace: openshift-cluster-csi-drivers
      - arn: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-cloud-network-config-controller
        name: cloud-credentials
        namespace: openshift-cloud-network-config-controller
      rolesRef:
        controlPlaneOperatorARN: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-control-plane-operator
        imageRegistryARN: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-openshift-image-registry
        ingressARN: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-openshift-ingress
        kubeCloudControllerARN: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-cloud-controller
        networkARN: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-cloud-network-config-controller
        nodePoolManagementARN: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-node-pool
        storageARN: arn:aws:iam::820196288204:role/cewong-dev-4nvh8-aws-ebs-csi-driver-controller
    type: AWS
  pullSecret:
    name: pull-secret
  releaseImage: quay.io/openshift-release-dev/ocp-release:4.11.0-rc.4-x86_64
  secretEncryption:
    aescbc:
      activeKey:
        name: etcd-encryption-key
    type: aescbc
  services:
  - service: APIServer
    servicePublishingStrategy:
      type: LoadBalancer
  - service: OAuthServer
    servicePublishingStrategy:
      type: Route
  - service: Konnectivity
    servicePublishingStrategy:
      type: Route
  - service: Ignition
    servicePublishingStrategy:
      type: Route
`
	hcp := &hyperv1.HostedControlPlane{}
	if err := yaml.Unmarshal([]byte(rawHCP), hcp); err != nil {
		t.Fatal(err)
	}

	return hcp
}

func TestEventHandling(t *testing.T) {
	t.Parallel()

	hcp := sampleHCP(t)
	pullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "pull-secret"},
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{}`)},
	}
	etcdEncryptionKey := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "etcd-encryption-key"},
		Data:       map[string][]byte{"key": []byte("very-secret")},
	}
	fakeNodeTuningOperator := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "node-tuning-operator",
			Namespace: "bar",
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
		},
	}
	fakeNodeTuningOperatorTLS := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "node-tuning-operator-tls"},
		Data:       map[string][]byte{"key": []byte("very-secret")},
	}

	hcpGVK, err := apiutil.GVKForObject(hcp, api.Scheme)
	if err != nil {
		t.Fatalf("failed to determine gvk for %T: %v", hcp, err)
	}
	restMapper := meta.NewDefaultRESTMapper(nil)
	restMapper.Add(hcpGVK, meta.RESTScopeNamespace)
	c := &createTrackingClient{Client: fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(hcp, pullSecret, etcdEncryptionKey, fakeNodeTuningOperator, fakeNodeTuningOperatorTLS).
		WithStatusSubresource(&hyperv1.HostedControlPlane{}).
		WithRESTMapper(restMapper).
		Build(),
	}

	readyInfraStatus := infra.InfrastructureStatus{
		APIHost:          "foo",
		APIPort:          1,
		OAuthHost:        "foo",
		OAuthPort:        1,
		KonnectivityHost: "foo",
		KonnectivityPort: 1,
	}
	// Selftest, so this doesn't rot over time
	if !readyInfraStatus.IsReady() {
		t.Fatal("readyInfraStatus fixture is not actually ready")
	}
	mockCtrl := gomock.NewController(t)
	mockedProviderWithOpenshiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		Lookup(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetRegistryOverrides().Return(map[string]string{"registry": "override"}).AnyTimes()
	mockEC2 := awsapi.NewMockEC2API(mockCtrl)
	mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2.DescribeVpcEndpointsOutput{}, fmt.Errorf("not ready")).AnyTimes()

	r := &HostedControlPlaneReconciler{
		Client:                        c,
		ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
		ReleaseProvider:               mockedProviderWithOpenshiftImageRegistryOverrides,
		UserReleaseProvider:           &fakereleaseprovider.FakeReleaseProvider{},
		ImageMetadataProvider:         &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProviderHCCO{},
		reconcileInfrastructureStatus: func(context.Context, *hyperv1.HostedControlPlane) (infra.InfrastructureStatus, error) {
			return readyInfraStatus, nil
		},
		SetDefaultSecurityContext: false,
		ec2Client:                 mockEC2,
	}
	r.setup(controllerutil.CreateOrUpdate)

	ctx := ctrl.LoggerInto(t.Context(), zapr.NewLogger(zaptest.NewLogger(t)))

	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hcp)}); err != nil {
		t.Fatalf("reconciliation failed: %v", err)
	}

	eventHandlerList := r.eventHandlers(c.Scheme(), c.RESTMapper())
	eventHandlersByObject := make(map[schema.GroupVersionKind]handler.EventHandler, len(eventHandlerList))
	for _, handler := range eventHandlerList {
		gvk, err := apiutil.GVKForObject(handler.obj, api.Scheme)
		if err != nil {
			t.Errorf("failed to get gvk for %T: %v", handler.obj, err)
		}
		eventHandlersByObject[gvk] = handler.handler
	}

	for _, createdObject := range c.created {
		t.Run(fmt.Sprintf("%T - %s", createdObject, createdObject.GetName()), func(t *testing.T) {
			gvk, err := apiutil.GVKForObject(createdObject, api.Scheme)
			if err != nil {
				t.Fatalf("failed to get gvk for %T: %v", createdObject, err)
			}
			handler, found := eventHandlersByObject[gvk]
			if !found {
				t.Fatalf("reconciler creates %T but has no handler for them", createdObject)
			}

			fakeQueue := &createTrackingWorkqueue{}
			handler.Create(t.Context(), event.CreateEvent{Object: createdObject}, fakeQueue)

			if len(fakeQueue.items) != 1 || fakeQueue.items[0].Namespace != hcp.Namespace || fakeQueue.items[0].Name != hcp.Name {
				t.Errorf("object %+v didn't correctly create event", createdObject)
			}
		})
	}
}

func TestReconcileFailsWhenCombinedPullSecretCreateFails(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	hcp := sampleHCP(t)
	pullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "pull-secret"},
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{}`)},
	}
	etcdEncryptionKey := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "etcd-encryption-key"},
		Data:       map[string][]byte{"key": []byte("very-secret")},
	}
	fakeNodeTuningOperator := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "node-tuning-operator",
			Namespace: "bar",
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
		},
	}
	fakeNodeTuningOperatorTLS := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "node-tuning-operator-tls"},
		Data:       map[string][]byte{"key": []byte("very-secret")},
	}

	c := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(hcp, pullSecret, etcdEncryptionKey, fakeNodeTuningOperator, fakeNodeTuningOperatorTLS).
		WithStatusSubresource(&hyperv1.HostedControlPlane{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if s, ok := obj.(*corev1.Secret); ok && s.Name == "combined-pull-secret" {
					return fmt.Errorf("forbidden")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	readyInfraStatus := infra.InfrastructureStatus{
		APIHost:          "foo",
		APIPort:          1,
		OAuthHost:        "foo",
		OAuthPort:        1,
		KonnectivityHost: "foo",
		KonnectivityPort: 1,
	}
	mockCtrl := gomock.NewController(t)
	mockedProviderWithOpenshiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		Lookup(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetRegistryOverrides().Return(map[string]string{"registry": "override"}).AnyTimes()
	mockEC2 := awsapi.NewMockEC2API(mockCtrl)
	mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2.DescribeVpcEndpointsOutput{}, fmt.Errorf("not ready")).AnyTimes()

	r := &HostedControlPlaneReconciler{
		Client:                        c,
		ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
		ReleaseProvider:               mockedProviderWithOpenshiftImageRegistryOverrides,
		UserReleaseProvider:           &fakereleaseprovider.FakeReleaseProvider{},
		ImageMetadataProvider:         &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProviderHCCO{},
		reconcileInfrastructureStatus: func(context.Context, *hyperv1.HostedControlPlane) (infra.InfrastructureStatus, error) {
			return readyInfraStatus, nil
		},
		SetDefaultSecurityContext: false,
		ec2Client:                 mockEC2,
	}
	r.setup(controllerutil.CreateOrUpdate)

	ctx := ctrl.LoggerInto(t.Context(), zapr.NewLogger(zaptest.NewLogger(t)))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hcp)})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("failed to reconcile combined pull secret"))
}

type createTrackingClient struct {
	created []client.Object
	client.Client
}

func (t *createTrackingClient) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	if err := t.Client.Create(ctx, o, opts...); err != nil {
		return err
	}
	t.created = append(t.created, o)
	return nil
}

type createTrackingWorkqueue struct {
	items []reconcile.Request
	workqueue.TypedRateLimitingInterface[reconcile.Request]
}

func (c *createTrackingWorkqueue) Add(item reconcile.Request) {
	c.items = append(c.items, item)
}

func TestNonReadyInfraTriggersRequeueAfter(t *testing.T) {
	t.Parallel()
	mockCtrl := gomock.NewController(t)
	mockedProviderWithOpenshiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		Lookup(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetRegistryOverrides().Return(map[string]string{"registry": "override"}).AnyTimes()
	mockEC2 := awsapi.NewMockEC2API(mockCtrl)
	mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2.DescribeVpcEndpointsOutput{}, fmt.Errorf("not ready")).AnyTimes()
	hcp := sampleHCP(t)
	pullSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "pull-secret"}}
	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp, pullSecret).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
	r := &HostedControlPlaneReconciler{
		Client:                        c,
		ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
		ReleaseProvider:               mockedProviderWithOpenshiftImageRegistryOverrides,
		UserReleaseProvider:           &fakereleaseprovider.FakeReleaseProvider{},
		ImageMetadataProvider:         &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProviderHCCO{},
		reconcileInfrastructureStatus: func(context.Context, *hyperv1.HostedControlPlane) (infra.InfrastructureStatus, error) {
			return infra.InfrastructureStatus{}, nil
		},
		ec2Client: mockEC2,
	}
	r.setup(controllerutil.CreateOrUpdate)
	ctx := ctrl.LoggerInto(t.Context(), zapr.NewLogger(zaptest.NewLogger(t)))

	result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hcp)})
	if err != nil {
		t.Fatalf("reconciliation failed: %v", err)
	}
	if result.RequeueAfter != time.Minute {
		t.Errorf("expected requeue after of %s when infrastructure is not ready, got %s", time.Minute, result.RequeueAfter)
	}
}

func TestSetKASCustomKubeconfigStatus(t *testing.T) {
	hcp := sampleHCP(t)
	pullSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "pull-secret"}}
	customKubeconfigSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "custom-admin-kubeconfig"}}
	ctx := ctrl.LoggerInto(t.Context(), zapr.NewLogger(zaptest.NewLogger(t)))

	tests := []struct {
		name                 string
		KubeAPIServerDNSName string
		secretExists         bool
		expectedStatus       *hyperv1.KubeconfigSecretRef
	}{
		{
			name:                 "When KubeAPIServerDNSName is empty it should clear the status",
			KubeAPIServerDNSName: "",
			secretExists:         false,
			expectedStatus:       nil,
		},
		{
			name:                 "When KubeAPIServerDNSName is set but secret does not exist it should not advertise the secret in status",
			KubeAPIServerDNSName: "testapi.example.com",
			secretExists:         false,
			expectedStatus:       nil,
		},
		{
			name:                 "When KubeAPIServerDNSName is set and secret exists it should set the status",
			KubeAPIServerDNSName: "testapi.example.com",
			secretExists:         true,
			expectedStatus: &hyperv1.KubeconfigSecretRef{
				Name: "custom-admin-kubeconfig",
				Key:  "kubeconfig",
			},
		},
		{
			name:                 "When KubeAPIServerDNSName is empty and secret exists it should clear the status",
			KubeAPIServerDNSName: "",
			secretExists:         true,
			expectedStatus:       nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hcp.Spec.KubeAPIServerDNSName = tc.KubeAPIServerDNSName

			objs := []client.Object{hcp, pullSecret}
			if tc.secretExists {
				objs = append(objs, customKubeconfigSecret)
			}
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()

			err := setKASCustomKubeconfigStatus(ctx, hcp, c)
			g.Expect(err).To(BeNil(), fmt.Errorf("error setting custom kubeconfig status failed: %w", err))
			g.Expect(hcp.Status.CustomKubeconfig).To(Equal(tc.expectedStatus))
		})
	}
}

func TestIncludeServingCertificates(t *testing.T) {
	ctx := t.Context()
	hcp := sampleHCP(t)
	rootCA := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "root-ca",
			Namespace: hcp.Namespace,
		},
		Data: map[string]string{
			"ca.crt": "root-ca-cert",
		},
	}

	tests := []struct {
		name           string
		servingCerts   *configv1.APIServerServingCerts
		servingSecrets []*corev1.Secret
		expectedCert   string
		expectError    bool
	}{
		{
			name:         "When APIServer servingCerts is empty it should return only root CA cert",
			servingCerts: &configv1.APIServerServingCerts{},
			expectedCert: "root-ca-cert",
		},
		{
			name: "When APIServer has one named certificate it should append it to root CA",
			servingCerts: &configv1.APIServerServingCerts{
				NamedCertificates: []configv1.APIServerNamedServingCert{
					{
						ServingCertificate: configv1.SecretNameReference{
							Name: "serving-cert-1",
						},
					},
				},
			},
			servingSecrets: []*corev1.Secret{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "serving-cert-1",
						Namespace: hcp.Namespace,
					},
					Data: map[string][]byte{
						"tls.crt": []byte("cert-1"),
					},
				},
			},
			expectedCert: "root-ca-cert\ncert-1",
		},
		{
			name: "When APIServer has multiple named certificates it should append all to root CA",
			servingCerts: &configv1.APIServerServingCerts{
				NamedCertificates: []configv1.APIServerNamedServingCert{
					{
						ServingCertificate: configv1.SecretNameReference{
							Name: "serving-cert-1",
						},
					},
					{
						ServingCertificate: configv1.SecretNameReference{
							Name: "serving-cert-2",
						},
					},
				},
			},
			servingSecrets: []*corev1.Secret{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "serving-cert-1",
						Namespace: hcp.Namespace,
					},
					Data: map[string][]byte{
						"tls.crt": []byte("cert-1"),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "serving-cert-2",
						Namespace: hcp.Namespace,
					},
					Data: map[string][]byte{
						"tls.crt": []byte("cert-2"),
					},
				},
			},
			expectedCert: "root-ca-cert\ncert-1\ncert-2",
		},
		{
			name: "When APIServer has missing named certificate, it should return error",
			servingCerts: &configv1.APIServerServingCerts{
				NamedCertificates: []configv1.APIServerNamedServingCert{
					{
						ServingCertificate: configv1.SecretNameReference{
							Name: "missing-cert",
						},
					},
				},
			},
			expectError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			hcp.Spec.Configuration = &hyperv1.ClusterConfiguration{
				APIServer: &configv1.APIServerSpec{
					ServingCerts: *tc.servingCerts,
				},
			}

			fakeClient := fake.NewClientBuilder().WithObjects(rootCA).Build()
			for _, secret := range tc.servingSecrets {
				_ = fakeClient.Create(ctx, secret)
			}

			newRootCA, err := includeServingCertificates(ctx, fakeClient, hcp, rootCA)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(newRootCA.Data["ca.crt"]).To(Equal(tc.expectedCert))
			}
		})
	}
}

// TestControlPlaneComponents is a generic test which generates a fixture for each registered component's deployment/statefulset.
// This is helpful to allow to inspect the final manifest yaml result after all the pre/post-processing is applied.
func TestControlPlaneComponents(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockedProviderWithOpenshiftImageRegistryOverrides := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.15.0"), nil).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetRegistryOverrides().Return(map[string]string{"registry": "override"}).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().
		GetOpenShiftImageRegistryOverrides().Return(map[string][]string{"registry": {"override"}}).AnyTimes()
	mockedProviderWithOpenshiftImageRegistryOverrides.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

	tests := []struct {
		name           string
		featureSet     configv1.FeatureSet
		platformType   *hyperv1.PlatformType
		hcpAnnotations map[string]string
		mutateHCP      func(hcp *hyperv1.HostedControlPlane)
		setup          func(t *testing.T)
		subDirSuffix   string
	}{
		{
			name:         "When using default feature set and platform type it should reconcile components",
			featureSet:   configv1.Default,
			platformType: nil,
		},
		{
			name:         "When using TechPreviewNoUpgrade feature set it should reconcile components",
			featureSet:   configv1.TechPreviewNoUpgrade,
			platformType: nil,
		},
		{
			name:         "When using IBM Cloud platform type it should reconcile components",
			featureSet:   configv1.Default,
			platformType: ptr.To(hyperv1.IBMCloudPlatform),
		},
		{
			name:         "When using TechPreviewNoUpgrade with GCP platform it should reconcile components",
			featureSet:   configv1.TechPreviewNoUpgrade,
			platformType: ptr.To(hyperv1.GCPPlatform),
		},
		{
			name:         "When using Azure platform with ARO Swift, it should reconcile components",
			featureSet:   configv1.Default,
			platformType: ptr.To(hyperv1.AzurePlatform),
			hcpAnnotations: map[string]string{
				hyperv1.SwiftPodNetworkInstanceAnnotation: "swift-network-instance",
			},
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				// Configure Swift API fields for ARO-HCP
				hcp.Spec.Platform.Azure.Private = hyperv1.AzurePrivateSpec{
					Type: hyperv1.AzurePrivateTypeSwift,
					Swift: hyperv1.AzureSwiftSpec{
						PodNetworkInstance: "swift-network-instance",
					},
				}
				hcp.Spec.Platform.Azure.Topology = hyperv1.AzureTopologyPublicAndPrivate
				// Configure Azure KMS for ARO-HCP
				hcp.Spec.Platform.Azure.Cloud = "AzurePublicCloud"
				hcp.Spec.SecretEncryption = &hyperv1.SecretEncryptionSpec{
					Type: hyperv1.KMS,
					KMS: &hyperv1.KMSSpec{
						Provider: hyperv1.AZURE,
						Azure: &hyperv1.AzureKMSSpec{
							ActiveKey: hyperv1.AzureKMSKey{
								KeyVaultName: "test-kms-keyvault",
								KeyName:      "test-key",
								KeyVersion:   "1",
							},
							KMS: hyperv1.ManagedIdentity{
								CredentialsSecretName: "test-kms-creds",
							},
							KeyVaultAccess: hyperv1.AzureKeyVaultPrivate,
						},
					},
				}
				// Configure Azure ManagedIdentities for ARO-HCP
				hcp.Spec.Platform.Azure.AzureAuthenticationConfig = hyperv1.AzureAuthenticationConfiguration{
					AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
					ManagedIdentities: &hyperv1.AzureResourceManagedIdentities{
						ControlPlane: hyperv1.ControlPlaneManagedIdentities{
							ManagedIdentitiesKeyVault: hyperv1.ManagedAzureKeyVault{
								Name:     "test-keyvault",
								TenantID: "00000000-0000-0000-0000-000000000000",
							},
							CloudProvider:        hyperv1.ManagedIdentity{ClientID: "00000000-0000-0000-0000-000000000002", CredentialsSecretName: "cloud-provider-creds"},
							NodePoolManagement:   hyperv1.ManagedIdentity{ClientID: "00000000-0000-0000-0000-000000000003", CredentialsSecretName: "nodepool-mgmt-creds"},
							ControlPlaneOperator: hyperv1.ManagedIdentity{ClientID: "00000000-0000-0000-0000-000000000004", CredentialsSecretName: "cpo-creds"},
							ImageRegistry:        hyperv1.ManagedIdentity{ClientID: "00000000-0000-0000-0000-000000000005", CredentialsSecretName: "image-registry-creds"},
							Ingress:              hyperv1.ManagedIdentity{ClientID: "00000000-0000-0000-0000-000000000006", CredentialsSecretName: "ingress-creds"},
							Network:              hyperv1.ManagedIdentity{ClientID: "00000000-0000-0000-0000-000000000007", CredentialsSecretName: "network-creds"},
							Disk:                 hyperv1.ManagedIdentity{ClientID: "00000000-0000-0000-0000-000000000008", CredentialsSecretName: "disk-creds"},
							File:                 hyperv1.ManagedIdentity{ClientID: "00000000-0000-0000-0000-000000000009", CredentialsSecretName: "file-creds"},
						},
						DataPlane: hyperv1.DataPlaneManagedIdentities{
							ImageRegistryMSIClientID: "00000000-0000-0000-0000-00000000000a",
							DiskMSIClientID:          "00000000-0000-0000-0000-00000000000b",
							FileMSIClientID:          "00000000-0000-0000-0000-00000000000c",
						},
					},
				}
			},
			setup:        azureutil.SetAsAroHCPTest,
			subDirSuffix: "AROSwift",
		},
		{
			name:         "When using Modern TLS profile it should reconcile components",
			featureSet:   configv1.Default,
			platformType: nil,
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Configuration.APIServer = &configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileModernType,
					},
				}
			},
			subDirSuffix: "ModernTLS",
		},
		{
			name:         "When etcd snapshot restore is configured, it should reconcile expected components",
			featureSet:   configv1.Default,
			subDirSuffix: "EtcdRestore",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Etcd.Managed = &hyperv1.ManagedEtcdSpec{
					Storage: hyperv1.ManagedEtcdStorageSpec{
						Type:               hyperv1.PersistentVolumeEtcdStorage,
						RestoreSnapshotURL: []string{"https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db"},
					},
				}
			},
		},
	}

	for _, tt := range tests {
		reconciler := &HostedControlPlaneReconciler{
			ReleaseProvider:               mockedProviderWithOpenshiftImageRegistryOverrides,
			ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
		}
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "hcp",
				Namespace: "hcp-namespace",
				Labels: map[string]string{
					"cluster.x-k8s.io/cluster-name": "cluster_name",
				},
				Annotations: map[string]string{},
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				IssuerURL: "https://test-oidc-bucket.s3.us-east-1.amazonaws.com/test-cluster",
				Configuration: &hyperv1.ClusterConfiguration{
					FeatureGate: &configv1.FeatureGateSpec{},
				},
				Services: []hyperv1.ServicePublishingStrategyMapping{
					{
						Service: hyperv1.Ignition,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
						},
					},
				},
				Networking: hyperv1.ClusterNetworking{
					ClusterNetwork: []hyperv1.ClusterNetworkEntry{
						{
							CIDR: *ipnet.MustParseCIDR("10.132.0.0/14"),
						},
					},
				},
				Etcd: hyperv1.EtcdSpec{
					ManagementType: hyperv1.Managed,
				},
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS: &hyperv1.AWSPlatformSpec{
						RolesRef: hyperv1.AWSRolesRef{
							NodePoolManagementARN: "arn:aws:iam::123456789012:role/test-node-pool-management-role",
						},
						TerminationHandlerQueueURL: "https://sqs.us-east-1.amazonaws.com/123456789012/test-queue",
					},
					Azure: &hyperv1.AzurePlatformSpec{
						SubnetID:        "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/virtualNetworks/myVnetName/subnets/mySubnetName",
						SecurityGroupID: "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/networkSecurityGroups/myNSGName",
						VnetID:          "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/virtualNetworks/myVnetName",
						AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
							AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeWorkloadIdentities,
							WorkloadIdentities: &hyperv1.AzureWorkloadIdentities{
								CloudProvider: hyperv1.WorkloadIdentity{ClientID: hyperv1.AzureClientID("myClientID")},
							},
						},
					},
					OpenStack: &hyperv1.OpenStackPlatformSpec{
						IdentityRef: hyperv1.OpenStackIdentityReference{
							Name: "fake-cloud-credentials-secret",
						},
					},
					PowerVS: &hyperv1.PowerVSPlatformSpec{
						VPC: &hyperv1.PowerVSVPC{},
					},
					IBMCloud: &hyperv1.IBMCloudPlatformSpec{
						ProviderType: configv1.IBMCloudProviderTypeVPC,
					},
					GCP: &hyperv1.GCPPlatformSpec{
						Project: "my-project",
						Region:  "us-central1",
						NetworkConfig: hyperv1.GCPNetworkConfig{
							Network: hyperv1.GCPResourceReference{
								Name: "my-network",
							},
						},
					},
				},
				ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.16.10-x86_64",
			},
		}
		// Satisfy component preconditions so gated components (e.g. the
		// cluster-storage-operator, which gates on ConfigOperatorReconciliationSucceeded)
		// render their full manifest set for fixture comparison.
		meta.SetStatusCondition(&hcp.Status.Conditions, metav1.Condition{
			Type:   string(hyperv1.ConfigOperatorReconciliationSucceeded),
			Status: metav1.ConditionTrue,
			Reason: hyperv1.AsExpectedReason,
		})
		if tt.platformType != nil {
			hcp.Spec.Platform.Type = *tt.platformType
			if *tt.platformType == hyperv1.IBMCloudPlatform {
				hcp.Spec.Networking.APIServer = &hyperv1.APIServerNetworking{
					Port:             ptr.To[int32](2040),
					AdvertiseAddress: ptr.To("1.2.3.4"),
				}
			}
		}

		// Merge any additional HCP annotations from the test case
		for k, v := range tt.hcpAnnotations {
			hcp.Annotations[k] = v
		}

		// Apply any HCP mutations from the test case
		if tt.mutateHCP != nil {
			tt.mutateHCP(hcp)
		}

		// Run any setup function for the test case
		if tt.setup != nil {
			tt.setup(t)
		}

		reconciler.registerComponents(hcp)

		cpContext := controlplanecomponent.ControlPlaneContext{
			Context:                  t.Context(),
			ReleaseImageProvider:     testutil.FakeImageProvider(),
			UserReleaseImageProvider: testutil.FakeImageProvider(),
			ImageMetadataProvider: &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
				Result: &dockerv1client.DockerImageConfig{
					Config: &docker10.DockerConfig{
						Labels: map[string]string{
							"io.openshift.release": "4.16.10",
						},
					},
				},
				Manifest: fakeimagemetadataprovider.FakeManifest{},
			},
			HCP:                            hcp,
			SkipPredicate:                  true,
			SkipCertificateSigning:         true,
			NativeSidecarContainersEnabled: true,
		}

		cpContext.HCP.Spec.Configuration.FeatureGate.FeatureGateSelection.FeatureSet = tt.featureSet
		// This needs to be defined here, to avoid loopDetector reporting a no-op update, as changing the featureset will actually cause an update.
		cpContext.ApplyProvider = upsert.NewApplyProvider(true)

		for _, component := range reconciler.components {
			cpContext.UserReleaseImageProvider = testutil.FakeImageProvider()
			if component.Name() == ingressoperatorv2.ComponentName {
				images := map[string]string{
					"haproxy-router":           "haproxy-router",
					"haproxy-router-haproxy32": "haproxy-router-haproxy32",
					"cluster-ingress-operator": "cluster-ingress-operator",
				}
				cpContext.UserReleaseImageProvider = testutil.FakeImageProvider(testutil.WithImages(images))
			}
			fakeObjects, err := componentsFakeObjects(hcp.Namespace, tt.featureSet)
			if err != nil {
				t.Fatalf("failed to generate fake objects: %v", err)
			}

			createdObjects := []client.Object{}
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(fakeObjects...).
				WithObjects(componentsFakeDependencies(component.Name(), hcp.Namespace)...).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						createdObjects = append(createdObjects, obj)
						return client.Create(ctx, obj, opts...)
					},
				}).
				Build()
			cpContext.Client = fakeClient

			// Reconcile multiple times to make sure multiple runs don't produce different results,
			// and to check if resources are making a no-op update calls.
			for range 2 {
				if err := component.Reconcile(cpContext); err != nil {
					t.Fatalf("failed to reconcile component %s: %v", component.Name(), err)
				}
			}

			for _, obj := range createdObjects {
				if obj.GetNamespace() != hcp.Namespace {
					t.Fatalf("expected object %s to be in namespace %s, got %s", obj.GetName(), hcp.Namespace, obj.GetNamespace())
				}

				switch typedObj := obj.(type) {
				case *hyperv1.ControlPlaneComponent:
					// this is needed to ensure the fixtures match, otherwise LastTransitionTime will have a different value for each execution.
					for i := range typedObj.Status.Conditions {
						typedObj.Status.Conditions[i].LastTransitionTime = metav1.Time{}
					}
				}

				yaml, err := k8sutil.SerializeResource(obj, api.Scheme)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				kind := obj.GetObjectKind().GroupVersionKind().Kind
				if kind == "" {
					t.Fatalf("object %s has no kind set", obj.GetName())
				}

				suffix := fmt.Sprintf("_%s_%s", obj.GetName(), strings.ToLower(kind))
				subDir := component.Name()
				if tt.featureSet != configv1.Default {
					subDir = fmt.Sprintf("%s/%s", component.Name(), tt.featureSet)
				}
				if tt.platformType != nil {
					subDir = fmt.Sprintf("%s/%s", component.Name(), *tt.platformType)
				}
				if tt.subDirSuffix != "" {
					subDir = fmt.Sprintf("%s/%s", component.Name(), tt.subDirSuffix)
				}
				testutil.CompareWithFixture(t, yaml, testutil.WithSubDir(subDir), testutil.WithSuffix(suffix))
			}

		}

		if err := cpContext.ApplyProvider.ValidateUpdateEvents(1); err != nil {
			t.Fatalf("update loop detected: %v", err)
		}
	}
}

func TestIngressOperatorReconciliation(t *testing.T) {
	t.Parallel()
	assertions := NewWithT(t)
	const image34 = "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: "hcp-namespace"},
		Spec: hyperv1.HostedControlPlaneSpec{
			ReleaseImage:  "quay.io/openshift-release-dev/ocp-release:5.1.0-x86_64",
			Configuration: &hyperv1.ClusterConfiguration{FeatureGate: &configv1.FeatureGateSpec{}},
		},
	}
	fakeObjects, err := componentsFakeObjects(hcp.Namespace, configv1.Default)
	assertions.Expect(err).ToNot(HaveOccurred())
	fakeDependencies := componentsFakeDependencies(ingressoperatorv2.ComponentName, hcp.Namespace)
	for _, dependency := range fakeDependencies {
		if dependencyComponent, ok := dependency.(*hyperv1.ControlPlaneComponent); ok {
			dependencyComponent.Status.Version = "5.1.0"
		}
	}
	deploymentCreates := 0
	fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).
		WithObjects(fakeObjects...).WithObjects(fakeDependencies...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					deploymentCreates++
				}
				return inner.Create(ctx, obj, opts...)
			},
		}).Build()
	cpContext := controlplanecomponent.ControlPlaneContext{
		Context:              t.Context(),
		Client:               fakeClient,
		HCP:                  hcp,
		ReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("5.1.0")),
		ImageMetadataProvider: &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
			Result:   &dockerv1client.DockerImageConfig{Config: &docker10.DockerConfig{}},
			Manifest: fakeimagemetadataprovider.FakeManifest{},
		},
		SkipCertificateSigning:         true,
		NativeSidecarContainersEnabled: true,
		ApplyProvider:                  upsert.NewApplyProvider(false),
	}
	ingressComponent := ingressoperatorv2.NewComponent()
	transitions := []struct {
		name         string
		imagePresent bool
	}{
		{name: "When the guest tag is absent, it should retain only the existing mapping"},
		{name: "When the guest tag appears, it should add exactly one environment and mapping", imagePresent: true},
		{name: "When the guest tag disappears, it should remove the environment and mapping from the existing deployment"},
	}
	for _, transition := range transitions {
		t.Run(transition.name, func(t *testing.T) {
			assertions := NewWithT(t)
			images := map[string]string{
				"haproxy-router":           "haproxy-router",
				"haproxy-router-haproxy32": "haproxy-router-haproxy32",
				"cluster-ingress-operator": "cluster-ingress-operator",
			}
			if transition.imagePresent {
				images["haproxy-router-haproxy34"] = image34
			}
			guestProvider := imageprovider.NewFromImages(images)
			guestProvider.ReleaseImage = testutils.InitReleaseImageOrDie("5.1.0")
			cpContext.UserReleaseImageProvider = guestProvider
			for range 2 {
				assertions.Expect(ingressComponent.Reconcile(cpContext)).To(Succeed())
				deployment := &appsv1.Deployment{}
				assertions.Expect(fakeClient.Get(t.Context(), client.ObjectKey{Namespace: hcp.Namespace, Name: ingressoperatorv2.ComponentName}, deployment)).To(Succeed())
				assertions.Expect(deploymentCreates).To(Equal(1), "reconciliation must update the same persisted Deployment")
				container := podspec.FindContainer(ingressoperatorv2.ComponentName, deployment.Spec.Template.Spec.Containers)
				assertions.Expect(container).ToNot(BeNil())
				assertions.Expect(container.Env).To(ContainElements(
					corev1.EnvVar{Name: "HAPROXY_32_IMAGE", Value: images["haproxy-router-haproxy32"]},
					corev1.EnvVar{Name: "DEFAULT_HAPROXY_VERSION", Value: "3.2"},
				))
				expectedMappings := []string{"3.2=$(HAPROXY_32_IMAGE)"}
				expectedImage34Env := []corev1.EnvVar{}
				if transition.imagePresent {
					expectedMappings = append(expectedMappings, "3.4=$(HAPROXY_34_IMAGE)")
					expectedImage34Env = append(expectedImage34Env, corev1.EnvVar{Name: "HAPROXY_34_IMAGE", Value: image34})
				}
				image34Env := []corev1.EnvVar{}
				for _, env := range container.Env {
					if env.Name == "HAPROXY_34_IMAGE" {
						image34Env = append(image34Env, env)
					}
				}
				assertions.Expect(image34Env).To(Equal(expectedImage34Env))
				mappings := []string{}
				for index, arg := range container.Command {
					if arg == "--haproxy-image" {
						assertions.Expect(index + 1).To(BeNumerically("<", len(container.Command)))
						mappings = append(mappings, container.Command[index+1])
					}
				}
				assertions.Expect(mappings).To(Equal(expectedMappings))
				assertions.Expect(guestProvider.GetMissingImages()).To(BeEmpty())
			}
		})
	}
}

func TestAWSSecurityGroupTags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		hcp          *hyperv1.HostedControlPlane
		expectedTags map[string]string
	}{
		{
			name: "When no additional tags or AutoNode exist it should return default tags",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID: "test-infra",
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{
							ResourceTags: []hyperv1.AWSClusterResourceTag{},
						},
					},
				},
			},
			expectedTags: map[string]string{
				"kubernetes.io/cluster/test-infra": "owned",
				"Name":                             "test-infra-default-sg",
			},
		},
		{
			name: "When additional tags override defaults it should use custom values",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID: "myinfra",
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{
							ResourceTags: []hyperv1.AWSClusterResourceTag{
								{Key: "Name", Value: "custom-name"},
								{Key: "kubernetes.io/cluster/myinfra", Value: "shared"},
								{Key: "foo", Value: "bar"},
							},
						},
					},
				},
			},
			expectedTags: map[string]string{
				"Name":                          "custom-name",
				"kubernetes.io/cluster/myinfra": "shared",
				"foo":                           "bar",
			},
		},
		{
			name: "When AutoNode uses Karpenter AWS it should add discovery tag",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID: "karpenter-infra",
					Platform: hyperv1.PlatformSpec{
						AWS: &hyperv1.AWSPlatformSpec{},
					},
					AutoNode: hyperv1.AutoNode{
						Provisioner: hyperv1.ProvisionerConfig{
							Name: hyperv1.ProvisionerKarpenter,
							Karpenter: hyperv1.KarpenterConfig{
								Platform: hyperv1.AWSPlatform,
							},
						},
					},
				},
			},
			expectedTags: map[string]string{
				"kubernetes.io/cluster/karpenter-infra": "owned",
				"Name":                                  "karpenter-infra-default-sg",
				"karpenter.sh/discovery":                "karpenter-infra",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := awsSecurityGroupTags(tc.hcp)
			if len(got) != len(tc.expectedTags) {
				t.Errorf("expected %d tags, got %d: %v", len(tc.expectedTags), len(got), got)
			}
			for k, v := range tc.expectedTags {
				if got[k] != v {
					t.Errorf("expected tag %q=%q, got %q", k, v, got[k])
				}
			}
		})
	}
}

//go:embed testdata/featuregate-generator/feature-gate.yaml
var testFeatureGateYAML string

//go:embed testdata/featuregate-generator/feature-gate-tech-preview-no-upgrade.yaml
var testFeatureGateTechPreviewNoUpgradeYAML string

func componentsFakeObjects(namespace string, featureSet configv1.FeatureSet) ([]client.Object, error) {
	rootCA := manifests.RootCASecret(namespace)
	rootCA.Data = map[string][]byte{
		certs.CASignerCertMapKey: []byte("fake"),
	}
	authenticatorCertSecret := manifests.OpenshiftAuthenticatorCertSecret(namespace)
	authenticatorCertSecret.Data = map[string][]byte{
		corev1.TLSCertKey:       []byte("fake"),
		corev1.TLSPrivateKeyKey: []byte("fake"),
	}
	bootsrapCertSecret := manifests.KASMachineBootstrapClientCertSecret(namespace)
	bootsrapCertSecret.Data = map[string][]byte{
		corev1.TLSCertKey:       []byte("fake"),
		corev1.TLSPrivateKeyKey: []byte("fake"),
	}
	adminCertSecert := manifests.SystemAdminClientCertSecret(namespace)
	adminCertSecert.Data = map[string][]byte{
		corev1.TLSCertKey:       []byte("fake"),
		corev1.TLSPrivateKeyKey: []byte("fake"),
	}
	hccoCertSecert := manifests.HCCOClientCertSecret(namespace)
	hccoCertSecert.Data = map[string][]byte{
		corev1.TLSCertKey:       []byte("fake"),
		corev1.TLSPrivateKeyKey: []byte("fake"),
	}
	kasBootstrapContainerCertSecret := manifests.KASBootstrapContainerClientCertSecret(namespace)
	kasBootstrapContainerCertSecret.Data = map[string][]byte{
		corev1.TLSCertKey:       []byte("fake"),
		corev1.TLSPrivateKeyKey: []byte("fake"),
	}

	azureCredentialsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "azure-credential-information",
			Namespace: "hcp-namespace",
		},
	}

	cloudCredsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fake-cloud-credentials-secret",
			Namespace: namespace,
		},
	}

	csrSigner := manifests.CSRSignerCASecret(namespace)
	csrSigner.Data = map[string][]byte{
		corev1.TLSCertKey:       []byte("fake"),
		corev1.TLSPrivateKeyKey: []byte("fake"),
	}
	fgConfigMap := &corev1.ConfigMap{}
	fgConfigMap.Name = "feature-gate"
	fgConfigMap.Namespace = namespace
	if featureSet == configv1.TechPreviewNoUpgrade {
		fgConfigMap.Data = map[string]string{"feature-gate.yaml": testFeatureGateTechPreviewNoUpgradeYAML}
	} else {
		fgConfigMap.Data = map[string]string{"feature-gate.yaml": testFeatureGateYAML}
	}

	privateRouterSvc := manifests.PrivateRouterService(namespace)
	privateRouterSvc.Spec.ClusterIP = "172.30.0.100"

	return []client.Object{
		rootCA, authenticatorCertSecret, bootsrapCertSecret, adminCertSecert, hccoCertSecert, kasBootstrapContainerCertSecret,
		manifests.KubeControllerManagerClientCertSecret(namespace),
		manifests.KubeSchedulerClientCertSecret(namespace),
		azureCredentialsSecret,
		cloudCredsSecret,
		csrSigner,
		fgConfigMap,
		privateRouterSvc,
	}, nil
}

func componentsFakeDependencies(componentName string, namespace string) []client.Object {
	var fakeComponents []client.Object

	// we need this to exist for components to reconcile
	fakeComponentTemplate := &hyperv1.ControlPlaneComponent{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
		},
		Status: hyperv1.ControlPlaneComponentStatus{
			Version: testutil.FakeImageProvider().Version(),
			Conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.ControlPlaneComponentAvailable),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(hyperv1.ControlPlaneComponentRolloutComplete),
					Status: metav1.ConditionTrue,
				},
			},
		},
	}

	// all components depend on KAS and KAS depends on etcd
	if componentName == kasv2.ComponentName {
		fakeComponentTemplate.Name = etcdv2.ComponentName
		fakeComponents = append(fakeComponents, fakeComponentTemplate.DeepCopy())
		fakeComponentTemplate.Name = fg.ComponentName
		fakeComponents = append(fakeComponents, fakeComponentTemplate.DeepCopy())
	} else {
		fakeComponentTemplate.Name = kasv2.ComponentName
		fakeComponents = append(fakeComponents, fakeComponentTemplate.DeepCopy())
	}

	if componentName != oapiv2.ComponentName {
		fakeComponentTemplate.Name = oapiv2.ComponentName
		fakeComponents = append(fakeComponents, fakeComponentTemplate.DeepCopy())
	}

	if componentName == ignitionproxyv2.ComponentName {
		fakeComponentTemplate.Name = ignitionserverv2.ComponentName
		fakeComponents = append(fakeComponents, fakeComponentTemplate.DeepCopy())
	}

	if componentName == metricsproxyv2.ComponentName {
		fakeComponentTemplate.Name = endpointresolverv2.ComponentName
		fakeComponents = append(fakeComponents, fakeComponentTemplate.DeepCopy())
	}

	pullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "hcp-namespace"},
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{}`),
		},
	}
	combinedPullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "combined-pull-secret", Namespace: "hcp-namespace"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{}`),
		},
	}

	fakeComponents = append(fakeComponents, pullSecret.DeepCopy(), combinedPullSecret.DeepCopy())

	return fakeComponents
}

func TestControlPlaneComponentsAvailable(t *testing.T) {
	t.Parallel()
	testNamespace := "test-namespace"

	testCases := []struct {
		name           string
		components     []hyperv1.ControlPlaneComponent
		expectError    bool
		expectedMsg    string
		setupClientErr bool
	}{
		{
			name:        "When no components exist, it should return message indicating components not created",
			components:  []hyperv1.ControlPlaneComponent{},
			expectError: false,
			expectedMsg: "Control plane components have not been created yet",
		},
		{
			name: "When all components are available, it should return empty message",
			components: []hyperv1.ControlPlaneComponent{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(hyperv1.ControlPlaneComponentAvailable),
								Status: metav1.ConditionTrue,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-controller-manager",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(hyperv1.ControlPlaneComponentAvailable),
								Status: metav1.ConditionTrue,
							},
						},
					},
				},
			},
			expectError: false,
			expectedMsg: "",
		},
		{
			name: "When component has no Available condition, it should list component as not available",
			components: []hyperv1.ControlPlaneComponent{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{},
					},
				},
			},
			expectError: false,
			expectedMsg: "1 component unavailable: kube-apiserver",
		},
		{
			name: "When component Available condition is False, it should list component as not available",
			components: []hyperv1.ControlPlaneComponent{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(hyperv1.ControlPlaneComponentAvailable),
								Status: metav1.ConditionFalse,
								Reason: "Deploying",
							},
						},
					},
				},
			},
			expectError: false,
			expectedMsg: "1 component unavailable: kube-apiserver. First failure: kube-apiserver — Deploying",
		},
		{
			name: "When multiple components are not available, it should list all unavailable components",
			components: []hyperv1.ControlPlaneComponent{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(hyperv1.ControlPlaneComponentAvailable),
								Status: metav1.ConditionFalse,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-controller-manager",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(hyperv1.ControlPlaneComponentAvailable),
								Status: metav1.ConditionTrue,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-scheduler",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{},
					},
				},
			},
			expectError: false,
			expectedMsg: "2 components unavailable: kube-apiserver, kube-scheduler. First failure: kube-apiserver — ",
		},
		{
			name: "When some components are available and others are not, it should list only unavailable components",
			components: []hyperv1.ControlPlaneComponent{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(hyperv1.ControlPlaneComponentAvailable),
								Status: metav1.ConditionTrue,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "oauth-server",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(hyperv1.ControlPlaneComponentAvailable),
								Status: metav1.ConditionFalse,
							},
						},
					},
				},
			},
			expectError: false,
			expectedMsg: "1 component unavailable: oauth-server. First failure: oauth-server — ",
		},
		{
			name:           "When client fails to list components, it should return error",
			components:     []hyperv1.ControlPlaneComponent{},
			setupClientErr: true,
			expectError:    true,
			expectedMsg:    "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
			}

			// Convert components to runtime objects
			objs := []client.Object{hcp}
			for i := range tc.components {
				objs = append(objs, &tc.components[i])
			}

			// Setup client with or without error interceptor
			var c client.Client
			if tc.setupClientErr {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithObjects(objs...).
					WithInterceptorFuncs(interceptor.Funcs{
						List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							return fmt.Errorf("simulated list error")
						},
					}).
					Build()
			} else {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithObjects(objs...).
					Build()
			}

			// Create reconciler
			r := &HostedControlPlaneReconciler{
				Client: c,
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
			}

			// Execute the function under test
			msg, err := r.controlPlaneComponentsAvailable(context.Background(), hcp)

			// Verify results
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("failed to list control plane components"))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(msg).To(Equal(tc.expectedMsg))
			}
		})
	}
}

func TestRemoveHCPIngressFromRoutes(t *testing.T) {
	t.Parallel()
	const namespace = "test-ns"

	tests := []struct {
		name           string
		hcp            *hyperv1.HostedControlPlane
		capabilities   capabilities.CapabiltyChecker
		existingRoutes []*routev1.Route
		expectedRoutes []routev1.Route
		expectError    bool
		errorContains  string
	}{
		{
			name: "When CapabilityRoute is absent, it should skip route processing",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
			},
			capabilities: fakecapabilities.NewSupportAllExcept(capabilities.CapabilityRoute),
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "example.com"},
						},
					},
				},
			},
			expectedRoutes: []routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "example.com"},
						},
					},
				},
			},
		},
		{
			name: "When route has HCPRouteLabel it should skip processing",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "hcp-managed-route",
						Namespace: namespace,
						Labels: map[string]string{
							netutil.HCPRouteLabel: namespace,
						},
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "example.com"},
							{RouterName: "other-router", Host: "other.com"},
						},
					},
				},
			},
			expectedRoutes: []routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "hcp-managed-route",
						Namespace: namespace,
						Labels: map[string]string{
							netutil.HCPRouteLabel: namespace,
						},
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "example.com"},
							{RouterName: "other-router", Host: "other.com"},
						},
					},
				},
			},
		},
		{
			name: "When route has no HCPRouteLabel it should remove router ingress",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "example.com"},
							{RouterName: "other-router", Host: "other.com"},
						},
					},
				},
			},
			expectedRoutes: []routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "other-router", Host: "other.com"},
						},
					},
				},
			},
		},
		{
			name: "When route has no router ingress it should remain unchanged",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "other-router", Host: "other.com"},
							{RouterName: "another-router", Host: "another.com"},
						},
					},
				},
			},
			expectedRoutes: []routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "other-router", Host: "other.com"},
							{RouterName: "another-router", Host: "another.com"},
						},
					},
				},
			},
		},
		{
			name: "When route has only router ingress it should remove all ingress",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "router-only-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "example.com"},
						},
					},
				},
			},
			expectedRoutes: []routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "router-only-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{},
					},
				},
			},
		},
		{
			name: "When multiple routes exist it should handle each correctly",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "hcp-managed",
						Namespace: namespace,
						Labels: map[string]string{
							netutil.HCPRouteLabel: namespace,
						},
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "hcp.example.com"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route-1",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "route1.example.com"},
							{RouterName: "other-router", Host: "route1.other.com"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route-2",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "other-router", Host: "route2.other.com"},
						},
					},
				},
			},
			expectedRoutes: []routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "hcp-managed",
						Namespace: namespace,
						Labels: map[string]string{
							netutil.HCPRouteLabel: namespace,
						},
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "hcp.example.com"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route-1",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "other-router", Host: "route1.other.com"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "regular-route-2",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "other-router", Host: "route2.other.com"},
						},
					},
				},
			},
		},
		{
			name: "When route has empty ingress list it should remain unchanged",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "empty-ingress-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{},
					},
				},
			},
			expectedRoutes: []routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "empty-ingress-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{},
					},
				},
			},
		},
		{
			name: "When route has multiple router ingress entries it should remove all",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "multi-router-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "router", Host: "example1.com"},
							{RouterName: "router", Host: "example2.com"},
							{RouterName: "other-router", Host: "other.com"},
							{RouterName: "router", Host: "example3.com"},
						},
					},
				},
			},
			expectedRoutes: []routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "multi-router-route",
						Namespace: namespace,
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{RouterName: "other-router", Host: "other.com"},
						},
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			ctx := ctrl.LoggerInto(context.Background(), zapr.NewLogger(zaptest.NewLogger(t)))

			// Convert existing routes to client.Object slice
			existingObjects := make([]client.Object, 0, len(tc.existingRoutes))
			for _, route := range tc.existingRoutes {
				existingObjects = append(existingObjects, route)
			}
			existingObjects = append(existingObjects, tc.hcp)

			fakeClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(existingObjects...).
				WithStatusSubresource(&routev1.Route{}).
				Build()

			caps := tc.capabilities
			if caps == nil {
				caps = &fakecapabilities.FakeSupportAllCapabilities{}
			}

			r := &HostedControlPlaneReconciler{
				Client:                        fakeClient,
				Log:                           ctrl.LoggerFrom(ctx),
				ManagementClusterCapabilities: caps,
			}

			err := r.removeHCPIngressFromRoutes(ctx, tc.hcp)

			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				if tc.errorContains != "" {
					g.Expect(err.Error()).To(ContainSubstring(tc.errorContains))
				}
			} else {
				g.Expect(err).NotTo(HaveOccurred())

				// Verify routes match expected state
				var actualRoutes routev1.RouteList
				err = fakeClient.List(ctx, &actualRoutes, client.InNamespace(namespace))
				g.Expect(err).NotTo(HaveOccurred())

				// Sort routes by name for comparison
				sort.Slice(actualRoutes.Items, func(i, j int) bool {
					return actualRoutes.Items[i].Name < actualRoutes.Items[j].Name
				})
				sort.Slice(tc.expectedRoutes, func(i, j int) bool {
					return tc.expectedRoutes[i].Name < tc.expectedRoutes[j].Name
				})

				g.Expect(len(actualRoutes.Items)).To(Equal(len(tc.expectedRoutes)))

				for i := range actualRoutes.Items {
					actual := actualRoutes.Items[i]
					expected := tc.expectedRoutes[i]

					g.Expect(actual.Name).To(Equal(expected.Name))
					g.Expect(actual.Labels).To(Equal(expected.Labels))
					g.Expect(actual.Status.Ingress).To(HaveLen(len(expected.Status.Ingress)))

					// Compare ingress entries
					for j := range actual.Status.Ingress {
						g.Expect(actual.Status.Ingress[j].RouterName).To(Equal(expected.Status.Ingress[j].RouterName))
						g.Expect(actual.Status.Ingress[j].Host).To(Equal(expected.Status.Ingress[j].Host))
					}
				}
			}
		})
	}
}

func TestReconcileAvailabilityStatus(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name                      string
		conditions                []metav1.Condition
		kubeConfigAvailable       bool
		healthCheckErr            error
		componentsNotAvailableMsg string
		componentsErr             error
		generation                int64
		expectedReady             bool
		expectedReason            string
		expectedMessage           string
	}{
		{
			name:                "When no conditions exist, it should report status unknown",
			conditions:          []metav1.Condition{},
			kubeConfigAvailable: true,
			expectedReady:       false,
			expectedReason:      hyperv1.StatusUnknownReason,
			expectedMessage:     "",
		},
		{
			name: "When infrastructure is not ready, it should report infrastructure reason",
			conditions: []metav1.Condition{
				{
					Type:    string(hyperv1.InfrastructureReady),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.WaitingOnInfrastructureReadyReason,
					Message: "Load balancer not provisioned",
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable: true,
			expectedReady:       false,
			expectedReason:      hyperv1.WaitingOnInfrastructureReadyReason,
			expectedMessage:     "Load balancer not provisioned",
		},
		{
			name: "When kubeconfig is not available, it should report waiting for kubeconfig",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable: false,
			expectedReady:       false,
			expectedReason:      hyperv1.KubeconfigWaitingForCreateReason,
			expectedMessage:     "Waiting for hosted control plane kubeconfig to be created",
		},
		{
			name: "When etcd is not available, it should report etcd reason",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:    string(hyperv1.EtcdAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.EtcdWaitingForQuorumReason,
					Message: "Waiting for etcd to reach quorum",
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable: true,
			expectedReady:       false,
			expectedReason:      hyperv1.EtcdWaitingForQuorumReason,
			expectedMessage:     "Waiting for etcd to reach quorum",
		},
		{
			name: "When KAS is not available, it should report KAS reason",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:    string(hyperv1.KubeAPIServerAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  "DeploymentNotReady",
					Message: "KAS deployment has 0/1 ready replicas",
				},
			},
			kubeConfigAvailable: true,
			expectedReady:       false,
			expectedReason:      "DeploymentNotReady",
			expectedMessage:     "KAS deployment has 0/1 ready replicas",
		},
		{
			name: "When health check fails, it should report KAS load balancer not reachable",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable: true,
			healthCheckErr:      fmt.Errorf("connection refused"),
			expectedReady:       false,
			expectedReason:      hyperv1.KASLoadBalancerNotReachableReason,
			expectedMessage:     "connection refused",
		},
		{
			name: "When health check fails and components are not available, it should include both in message",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable:       true,
			healthCheckErr:            fmt.Errorf("APIServer external route not admitted"),
			componentsNotAvailableMsg: "Waiting for components to be available: router, ingress-operator",
			expectedReady:             false,
			expectedReason:            hyperv1.KASLoadBalancerNotReachableReason,
			expectedMessage:           "APIServer external route not admitted; Waiting for components to be available: router, ingress-operator",
		},
		{
			name: "When health check fails with components error and unavailable message, health check error takes precedence",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable:       true,
			healthCheckErr:            fmt.Errorf("connection timeout"),
			componentsErr:             fmt.Errorf("failed to list components"),
			componentsNotAvailableMsg: "Waiting for components to be available: router",
			expectedReady:             false,
			expectedReason:            hyperv1.KASLoadBalancerNotReachableReason,
			expectedMessage:           "connection timeout; Waiting for components to be available: router",
		},
		{
			name: "When components check returns error, it should report components not available with error",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable: true,
			componentsErr:       fmt.Errorf("failed to list components"),
			expectedReady:       false,
			expectedReason:      hyperv1.ControlPlaneComponentsNotAvailable,
			expectedMessage:     "Failed to check control plane component availability: failed to list components",
		},
		{
			name: "When components are not available, it should report components not available with message",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable:       true,
			componentsNotAvailableMsg: "Waiting for components to be available: kube-scheduler",
			expectedReady:             false,
			expectedReason:            hyperv1.ControlPlaneComponentsNotAvailable,
			expectedMessage:           "Waiting for components to be available: kube-scheduler",
		},
		{
			name: "When all conditions are met, it should report available and ready",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
				{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.EtcdQuorumAvailableReason,
				},
				{
					Type:   string(hyperv1.KubeAPIServerAvailable),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable: true,
			expectedReady:       true,
			expectedReason:      hyperv1.AsExpectedReason,
			expectedMessage:     "",
		},
		{
			name: "When infrastructure is true but etcd and KAS conditions are nil, it should report available",
			conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			},
			kubeConfigAvailable: true,
			expectedReady:       true,
			expectedReason:      hyperv1.AsExpectedReason,
			expectedMessage:     "",
		},
		{
			name:            "When generation is set, it should propagate to ObservedGeneration",
			conditions:      []metav1.Condition{},
			generation:      42,
			expectedReady:   false,
			expectedReason:  hyperv1.StatusUnknownReason,
			expectedMessage: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			ready, condition := reconcileAvailabilityStatus(
				tc.conditions,
				tc.kubeConfigAvailable,
				tc.healthCheckErr,
				tc.componentsNotAvailableMsg,
				tc.componentsErr,
				tc.generation,
			)

			g.Expect(ready).To(Equal(tc.expectedReady))
			g.Expect(condition.Type).To(Equal(string(hyperv1.HostedControlPlaneAvailable)))
			g.Expect(condition.Reason).To(Equal(tc.expectedReason))
			g.Expect(condition.Message).To(Equal(tc.expectedMessage))
			if tc.expectedReady {
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			} else {
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			}
			g.Expect(condition.ObservedGeneration).To(Equal(tc.generation))
		})
	}
}

func TestEtcdStatefulSetCondition(t *testing.T) {
	t.Parallel()
	testNamespace := "test-namespace"

	testCases := []struct {
		name              string
		sts               *appsv1.StatefulSet
		pvcs              []corev1.PersistentVolumeClaim
		expectedCondition metav1.Condition
		expectError       bool
	}{
		{
			name: "When all replicas are ready, it should report quorum available",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: testNamespace,
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](3),
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: 3,
				},
			},
			expectedCondition: metav1.Condition{
				Type:   string(hyperv1.EtcdAvailable),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.EtcdQuorumAvailableReason,
			},
		},
		{
			name: "When majority of replicas are ready, it should report quorum available",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: testNamespace,
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](3),
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: 2,
				},
			},
			expectedCondition: metav1.Condition{
				Type:   string(hyperv1.EtcdAvailable),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.EtcdQuorumAvailableReason,
			},
		},
		{
			name: "When single replica is ready out of one, it should report quorum available",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: testNamespace,
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](1),
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: 1,
				},
			},
			expectedCondition: metav1.Condition{
				Type:   string(hyperv1.EtcdAvailable),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.EtcdQuorumAvailableReason,
			},
		},
		{
			name: "When no replicas are ready and PVCs are bound, it should report waiting for quorum",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: testNamespace,
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](3),
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: 0,
				},
			},
			pvcs: []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "data-etcd-0",
						Namespace: testNamespace,
						Labels:    map[string]string{"app": "etcd"},
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimBound,
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:    string(hyperv1.EtcdAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.EtcdWaitingForQuorumReason,
				Message: "Waiting for etcd to reach quorum",
			},
		},
		{
			name: "When no replicas are ready and no PVCs exist, it should report waiting for quorum",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "etcd",
					Namespace: testNamespace,
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](3),
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: 0,
				},
			},
			expectedCondition: metav1.Condition{
				Type:    string(hyperv1.EtcdAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.EtcdWaitingForQuorumReason,
				Message: "Waiting for etcd to reach quorum",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			clientBuilder := fake.NewClientBuilder()
			if len(tc.pvcs) > 0 {
				pvcList := &corev1.PersistentVolumeClaimList{Items: tc.pvcs}
				clientBuilder = clientBuilder.WithLists(pvcList)
			}
			fakeClient := clientBuilder.Build()

			r := &HostedControlPlaneReconciler{
				Client: fakeClient,
				Log:    ctrl.LoggerFrom(t.Context()),
			}

			condition, err := r.etcdStatefulSetCondition(t.Context(), tc.sts)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(condition).ToNot(BeNil())
			g.Expect(condition.Type).To(Equal(tc.expectedCondition.Type))
			g.Expect(condition.Status).To(Equal(tc.expectedCondition.Status))
			g.Expect(condition.Reason).To(Equal(tc.expectedCondition.Reason))
			if tc.expectedCondition.Message != "" {
				g.Expect(condition.Message).To(Equal(tc.expectedCondition.Message))
			}
		})
	}
}

func TestRemoveCloudResources(t *testing.T) {
	t.Parallel()
	testNamespace := "test-namespace"

	testCases := []struct {
		name                      string
		hcp                       *hyperv1.HostedControlPlane
		cvoDeployment             *appsv1.Deployment
		expectedDone              bool
		expectedError             bool
		expectedCondition         *metav1.Condition
		simulateConcurrentDestroy bool
	}{
		{
			name: "When CloudResourcesDestroyed is True, it should return done",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.CloudResourcesDestroyed),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						},
					},
				},
			},
			expectedDone: true,
		},
		{
			name: "When CloudResourcesDestroyed reason is CloudResourcesCleanupSkipped, it should return done",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.CloudResourcesDestroyed),
							Status:  metav1.ConditionFalse,
							Reason:  string(hyperv1.CloudResourcesCleanupSkippedReason),
							Message: "Cleanup was skipped by annotation",
						},
					},
				},
			},
			expectedDone: true,
		},
		{
			name: "When CloudResourcesDestroyed reason is CloudResourcesDeletionTimedOut, it should return done",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(hyperv1.CloudResourcesDestroyed),
							Status:  metav1.ConditionFalse,
							Reason:  string(hyperv1.CloudResourcesDeletionTimedOutReason),
							Message: "Giving up on cloud resource deletion after 10m",
						},
					},
				},
			},
			expectedDone: true,
		},
		{
			name: "When CVO is scaled down and deletion has timed out, it should set CloudResourcesDeletionTimedOut condition",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:               string(hyperv1.CVOScaledDown),
							Status:             metav1.ConditionTrue,
							Reason:             "CVOScaledDown",
							LastTransitionTime: metav1.NewTime(time.Now().Add(-15 * time.Minute)),
						},
					},
				},
			},
			expectedDone: true,
			expectedCondition: &metav1.Condition{
				Type:   string(hyperv1.CloudResourcesDestroyed),
				Status: metav1.ConditionFalse,
				Reason: string(hyperv1.CloudResourcesDeletionTimedOutReason),
			},
		},
		{
			name: "When CVO is scaled down and deletion has timed out with existing condition, it should include last status in message",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:               string(hyperv1.CVOScaledDown),
							Status:             metav1.ConditionTrue,
							Reason:             "CVOScaledDown",
							LastTransitionTime: metav1.NewTime(time.Now().Add(-15 * time.Minute)),
						},
						{
							Type:               string(hyperv1.CloudResourcesDestroyed),
							Status:             metav1.ConditionFalse,
							Reason:             "InProgress",
							Message:            "Deleting load balancers",
							LastTransitionTime: metav1.NewTime(time.Now().Add(-15 * time.Minute)),
						},
					},
				},
			},
			expectedDone: true,
			expectedCondition: &metav1.Condition{
				Type:   string(hyperv1.CloudResourcesDestroyed),
				Status: metav1.ConditionFalse,
				Reason: string(hyperv1.CloudResourcesDeletionTimedOutReason),
			},
		},
		{
			name: "When deletion has timed out but CloudResourcesDestroyed concurrently becomes True, it should not overwrite it",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:               string(hyperv1.CVOScaledDown),
							Status:             metav1.ConditionTrue,
							Reason:             "CVOScaledDown",
							LastTransitionTime: metav1.NewTime(time.Now().Add(-15 * time.Minute)),
						},
					},
				},
			},
			simulateConcurrentDestroy: true,
			expectedDone:              true,
			expectedCondition: &metav1.Condition{
				Type:   string(hyperv1.CloudResourcesDestroyed),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.AsExpectedReason,
			},
		},
		{
			name: "When CVO is scaled down and deletion has not timed out, it should return not done",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:               string(hyperv1.CVOScaledDown),
							Status:             metav1.ConditionTrue,
							Reason:             "CVOScaledDown",
							LastTransitionTime: metav1.NewTime(time.Now().Add(-5 * time.Minute)),
						},
					},
				},
			},
			expectedDone: false,
		},
		{
			name: "When CVO deployment exists with replicas, it should scale it down",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
			},
			cvoDeployment: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cluster-version-operator",
					Namespace: testNamespace,
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: ptr.To[int32](1),
				},
				Status: appsv1.DeploymentStatus{
					Replicas: 1,
				},
			},
			expectedDone: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			objs := []client.Object{tc.hcp}
			if tc.cvoDeployment != nil {
				objs = append(objs, tc.cvoDeployment)
			}

			clientBuilder := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(objs...).
				WithStatusSubresource(&hyperv1.HostedControlPlane{})

			if tc.simulateConcurrentDestroy {
				// Simulate HCCO concurrently setting CloudResourcesDestroyed=True between
				// our initial read and PatchStatus's internal re-fetch. Only the first Get
				// (PatchStatus's own fetch) injects and persists the concurrent write; later
				// Gets — including this test's own verification read — must see real stored
				// state, not a value re-injected on every call, or the assertion below would
				// pass regardless of whether the production code actually overwrote it.
				var injected bool
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if injected {
							return nil
						}
						hcpObj, ok := obj.(*hyperv1.HostedControlPlane)
						if !ok {
							return nil
						}
						meta.SetStatusCondition(&hcpObj.Status.Conditions, metav1.Condition{
							Type:   string(hyperv1.CloudResourcesDestroyed),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						})
						if err := c.Status().Update(ctx, hcpObj); err != nil {
							return err
						}
						injected = true
						return nil
					},
				})
			}

			c := clientBuilder.Build()

			r := &HostedControlPlaneReconciler{
				Client: c,
			}

			var originalCloudResourcesCond *metav1.Condition
			if cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.CloudResourcesDestroyed)); cond != nil {
				copied := *cond
				originalCloudResourcesCond = &copied
			}

			ctx := ctrl.LoggerInto(t.Context(), zapr.NewLogger(zaptest.NewLogger(t)))
			done, err := r.removeCloudResources(ctx, tc.hcp)

			if tc.expectedError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(done).To(Equal(tc.expectedDone))

			if tc.expectedCondition != nil {
				updatedHCP := &hyperv1.HostedControlPlane{}
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(tc.hcp), updatedHCP)).To(Succeed())
				condition := meta.FindStatusCondition(updatedHCP.Status.Conditions, tc.expectedCondition.Type)
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Status).To(Equal(tc.expectedCondition.Status))
				g.Expect(condition.Reason).To(Equal(tc.expectedCondition.Reason))
				if tc.expectedCondition.Reason == string(hyperv1.CloudResourcesDeletionTimedOutReason) {
					g.Expect(condition.Message).To(ContainSubstring("Giving up on cloud resource deletion"))
				}

				if originalCloudResourcesCond != nil &&
					originalCloudResourcesCond.Message != "" &&
					originalCloudResourcesCond.Reason != string(hyperv1.CloudResourcesDeletionTimedOutReason) {
					g.Expect(condition.Message).To(ContainSubstring("last status:"))
					g.Expect(condition.Message).To(ContainSubstring(originalCloudResourcesCond.Message))
				}
			}

			if tc.cvoDeployment != nil {
				updatedCVO := &appsv1.Deployment{}
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(tc.cvoDeployment), updatedCVO)).To(Succeed())
				g.Expect(updatedCVO.Spec.Replicas).ToNot(BeNil())
				g.Expect(*updatedCVO.Spec.Replicas).To(Equal(int32(0)))
			}
		})
	}
}
func TestReconcileEtcdStatus(t *testing.T) {
	testNamespace := "test-namespace"

	testCases := []struct {
		name              string
		hcp               *hyperv1.HostedControlPlane
		existingObjects   []client.Object
		expectedCondType  string
		expectedCondition metav1.Condition
		expectError       bool
	}{
		{
			name: "When etcd management type is Unmanaged, it should set EtcdAvailable to True",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 3,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Unmanaged,
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.EtcdAvailable),
				Status:             metav1.ConditionTrue,
				Reason:             "EtcdRunning",
				Message:            "Etcd cluster is assumed to be running in unmanaged state",
				ObservedGeneration: 3,
			},
		},
		{
			name: "When etcd management type is Managed and StatefulSet is not found, it should set EtcdAvailable to False with NotFound reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 5,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
					},
				},
			},
			existingObjects: []client.Object{},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.EtcdAvailable),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.EtcdStatefulSetNotFoundReason,
				ObservedGeneration: 5,
			},
		},
		{
			name: "When etcd management type is Managed and StatefulSet exists with quorum, it should set EtcdAvailable to True",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 2,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
					},
				},
			},
			existingObjects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd",
						Namespace: testNamespace,
					},
					Spec: appsv1.StatefulSetSpec{
						Replicas: ptr.To[int32](3),
					},
					Status: appsv1.StatefulSetStatus{
						ReadyReplicas: 3,
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.EtcdAvailable),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.EtcdQuorumAvailableReason,
				ObservedGeneration: 2,
			},
		},
		{
			name: "When etcd management type is Managed and StatefulSet has no quorum, it should set EtcdAvailable to False",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 4,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
					},
				},
			},
			existingObjects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd",
						Namespace: testNamespace,
					},
					Spec: appsv1.StatefulSetSpec{
						Replicas: ptr.To[int32](3),
					},
					Status: appsv1.StatefulSetStatus{
						ReadyReplicas: 0,
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.EtcdAvailable),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.EtcdWaitingForQuorumReason,
				ObservedGeneration: 4,
			},
		},
		{
			name: "When etcd management type is Managed and Get returns unexpected error, it should return error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
					},
				},
			},
			expectError: true,
		},
		{
			name: "When etcd management type is Managed with RestoreSnapshotURL and StatefulSet has ready pods, it should set EtcdSnapshotRestored condition",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 6,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/snapshot"},
							},
						},
					},
				},
			},
			existingObjects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd",
						Namespace: testNamespace,
					},
					Spec: appsv1.StatefulSetSpec{
						Replicas: ptr.To[int32](1),
					},
					Status: appsv1.StatefulSetStatus{
						ReadyReplicas: 1,
					},
				},
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-0",
						Namespace: testNamespace,
						Labels: map[string]string{
							"app": "etcd",
						},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: true,
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.EtcdAvailable),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.EtcdQuorumAvailableReason,
				ObservedGeneration: 6,
			},
		},
		{
			name: "When etcd management type is empty, it should set condition to Unknown",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: "",
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.EtcdAvailable),
				Status:             metav1.ConditionUnknown,
				Reason:             hyperv1.StatusUnknownReason,
				ObservedGeneration: 1,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			var c client.Client
			if tc.expectError {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							return fmt.Errorf("simulated get error")
						},
					}).
					Build()
			} else {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithObjects(tc.existingObjects...).
					Build()
			}

			r := &HostedControlPlaneReconciler{
				Client: c,
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
			}

			err := r.reconcileEtcdStatus(t.Context(), tc.hcp)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.EtcdAvailable))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Type).To(Equal(tc.expectedCondition.Type))
			g.Expect(cond.Status).To(Equal(tc.expectedCondition.Status))
			g.Expect(cond.Reason).To(Equal(tc.expectedCondition.Reason))
			g.Expect(cond.ObservedGeneration).To(Equal(tc.expectedCondition.ObservedGeneration))
			if tc.expectedCondition.Message != "" {
				g.Expect(cond.Message).To(Equal(tc.expectedCondition.Message))
			}

			// For the restore snapshot test case, also verify EtcdSnapshotRestored condition
			if tc.name == "When etcd management type is Managed with RestoreSnapshotURL and StatefulSet has ready pods, it should set EtcdSnapshotRestored condition" {
				restoreCond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.EtcdSnapshotRestored))
				g.Expect(restoreCond).ToNot(BeNil())
				g.Expect(restoreCond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(restoreCond.Reason).To(Equal(hyperv1.AsExpectedReason))
			}
		})
	}
}

func TestHasRestoreURLs(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		expected bool
	}{
		{
			name: "When no managed spec is provided, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
					},
				},
			},
			expected: false,
		},
		{
			name: "When managed spec has no restore URLs, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When default shard has restore URL, it should return true",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/snapshot.db"},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When named shard has restore URL, it should return true",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{
									Name:               "events",
									RestoreSnapshotURL: "https://example.com/events.db",
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When named shard has no restore URL, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{
									Name: "events",
								},
							},
						},
					},
				},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			r := &HostedControlPlaneReconciler{}
			g.Expect(r.hasRestoreURLs(tc.hcp)).To(Equal(tc.expected))
		})
	}
}

func TestAggregateEtcdRestoredCondition(t *testing.T) {
	t.Parallel()
	const ns = "test-ns"

	// helper to build a ready etcd pod with a completed etcd-init container
	readyPod := func(name, appLabel string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				Labels:    map[string]string{"app": appLabel},
			},
			Status: corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{
					{Name: "etcd-init", Ready: true},
				},
			},
		}
	}

	// helper to build a pod whose etcd-init failed
	failedPod := func(name, appLabel string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				Labels:    map[string]string{"app": appLabel},
			},
			Status: corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{
					{
						Name:  "etcd-init",
						Ready: false,
						LastTerminationState: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{
								ExitCode: 1,
								Reason:   "CurlFailed",
							},
						},
					},
				},
			},
		}
	}

	testCases := []struct {
		name            string
		hcp             *hyperv1.HostedControlPlane
		objects         []client.Object
		expectNil       bool
		expectedStatus  metav1.ConditionStatus
		expectedReason  string
		expectedMessage string
	}{
		{
			name: "When no managed spec is provided, it should return nil",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
				},
			},
			expectNil: true,
		},
		{
			name: "When no restore URLs are configured, it should return nil",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{Name: "events"},
							},
						},
					},
				},
			},
			expectNil: true,
		},
		{
			name: "When default shard only and all pods restored, it should return True",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/default.db"},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				readyPod("etcd-0", "etcd"),
			},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
		},
		{
			name: "When default shard is restored but named shard is not ready, it should return nil",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/default.db"},
							},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{
									Name:               "events",
									RestoreSnapshotURL: "https://example.com/events.db",
									Replicas:           1,
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				// Default shard is ready
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				readyPod("etcd-0", "etcd"),
				// Named shard StatefulSet not ready yet (0 replicas ready)
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd-events", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 0},
				},
			},
			expectNil: true,
		},
		{
			name: "When both default and named shard are restored, it should return True",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/default.db"},
							},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{
									Name:               "events",
									RestoreSnapshotURL: "https://example.com/events.db",
									Replicas:           1,
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				readyPod("etcd-0", "etcd"),
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd-events", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				readyPod("etcd-events-0", "etcd-events"),
			},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
		},
		{
			name: "When named shard failed restore, it should return False with failure reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/default.db"},
							},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{
									Name:               "events",
									RestoreSnapshotURL: "https://example.com/events.db",
									Replicas:           1,
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				readyPod("etcd-0", "etcd"),
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd-events", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				failedPod("etcd-events-0", "etcd-events"),
			},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  "CurlFailed",
			expectedMessage: `shard "etcd-events"`,
		},
		{
			// The PR #9146 verification scenario: the named shard's etcd-init
			// fails while its StatefulSet can never become ready, and the
			// default shard is still mid-restore. The failure must surface
			// (with the shard named) instead of being masked by the incomplete
			// default shard.
			name: "When named shard init container fails while StatefulSet is not ready, it should return False naming the shard",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/default.db"},
							},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{
									Name:               "configmaps",
									RestoreSnapshotURL: "https://example.com/configmaps.db",
									Replicas:           1,
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				// Default shard exists but is not ready yet (restore in progress).
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 0},
				},
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-0",
						Namespace: ns,
						Labels:    map[string]string{"app": "etcd"},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: false,
								State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
							},
						},
					},
				},
				// Named shard: init container crash-looping, StatefulSet not ready.
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd-configmaps", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 0},
				},
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "etcd-configmaps-0",
						Namespace: ns,
						Labels:    map[string]string{"app": "etcd-configmaps"},
					},
					Status: corev1.PodStatus{
						InitContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "etcd-init",
								Ready: false,
								LastTerminationState: corev1.ContainerState{
									Terminated: &corev1.ContainerStateTerminated{
										ExitCode: 1,
										Reason:   "Error",
										Message:  "download failed: NoSuchKey",
									},
								},
							},
						},
					},
				},
			},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  "Error",
			expectedMessage: `shard "etcd-configmaps": etcd-init container failed (exit code 1): download failed: NoSuchKey`,
		},
		{
			name: "When only a named shard has a restore URL, it should fail naming the missing default shard",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{
									Name:               "events",
									RestoreSnapshotURL: "https://example.com/events.db",
									Replicas:           1,
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				// Default shard exists but has no restore URL — the restore
				// mapping is incomplete, so the restore must fail rather
				// than silently start the default shard empty.
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd-events", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				readyPod("etcd-events-0", "etcd-events"),
			},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdRestoreIncompleteReason,
			expectedMessage: "default",
		},
		{
			name: "When a persistent named shard lacks a restore URL while others have one, it should fail naming the missing shard",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/default.db"},
							},
							Shards: []hyperv1.ManagedEtcdShardSpec{
								{
									Name:               "events",
									RestoreSnapshotURL: "https://example.com/events.db",
									Replicas:           1,
								},
								{
									Name:     "leases",
									Replicas: 1,
									Storage: hyperv1.ManagedEtcdShardStorageSpec{
										Type: hyperv1.PersistentVolumeEtcdShardStorage,
									},
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: "etcd", Namespace: ns},
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
					Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
				},
				readyPod("etcd-0", "etcd"),
			},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdRestoreIncompleteReason,
			expectedMessage: "leases",
		},
		{
			name: "When shard StatefulSet is not found yet, it should return nil",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns},
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								RestoreSnapshotURL: []string{"https://example.com/default.db"},
							},
						},
					},
				},
			},
			objects: []client.Object{
				// No StatefulSet created yet
			},
			expectNil: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(tc.objects...).
				Build()

			r := &HostedControlPlaneReconciler{
				Client: c,
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
			}

			cond := r.aggregateEtcdRestoredCondition(t.Context(), tc.hcp)
			if tc.expectNil {
				g.Expect(cond).To(BeNil())
			} else {
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(tc.expectedStatus))
				g.Expect(cond.Reason).To(Equal(tc.expectedReason))
				if tc.expectedMessage != "" {
					g.Expect(cond.Message).To(ContainSubstring(tc.expectedMessage))
				}
			}
		})
	}
}

func TestReconcileKASStatus(t *testing.T) {
	testNamespace := "test-namespace"

	testCases := []struct {
		name              string
		hcp               *hyperv1.HostedControlPlane
		existingObjects   []client.Object
		expectedCondition metav1.Condition
		expectError       bool
	}{
		{
			name: "When KAS deployment is not found, it should set KubeAPIServerAvailable to False with NotFound reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 3,
				},
			},
			existingObjects: []client.Object{},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.KubeAPIServerAvailable),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.NotFoundReason,
				Message:            "Kube APIServer deployment not found",
				ObservedGeneration: 3,
			},
		},
		{
			name: "When KAS deployment exists and is Available, it should set KubeAPIServerAvailable to True",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 5,
				},
			},
			existingObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: appsv1.DeploymentStatus{
						Conditions: []appsv1.DeploymentCondition{
							{
								Type:   appsv1.DeploymentAvailable,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.KubeAPIServerAvailable),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            "Kube APIServer deployment is available",
				ObservedGeneration: 5,
			},
		},
		{
			name: "When KAS deployment exists but Available condition is False, it should set KubeAPIServerAvailable to False with WaitingForAvailable reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 7,
				},
			},
			existingObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: appsv1.DeploymentStatus{
						Conditions: []appsv1.DeploymentCondition{
							{
								Type:   appsv1.DeploymentAvailable,
								Status: corev1.ConditionFalse,
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.KubeAPIServerAvailable),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.WaitingForAvailableReason,
				Message:            "Waiting for Kube APIServer deployment to become available",
				ObservedGeneration: 7,
			},
		},
		{
			name: "When KAS deployment exists but has no Available condition, it should set KubeAPIServerAvailable to False with StatusUnknown reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 2,
				},
			},
			existingObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: appsv1.DeploymentStatus{
						Conditions: []appsv1.DeploymentCondition{
							{
								Type:   appsv1.DeploymentProgressing,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.KubeAPIServerAvailable),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.StatusUnknownReason,
				ObservedGeneration: 2,
			},
		},
		{
			name: "When KAS deployment exists with empty conditions, it should set KubeAPIServerAvailable to False with StatusUnknown reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
			},
			existingObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
					},
					Status: appsv1.DeploymentStatus{},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.KubeAPIServerAvailable),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.StatusUnknownReason,
				ObservedGeneration: 1,
			},
		},
		{
			name: "When Get returns unexpected error, it should return error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
			},
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			var c client.Client
			if tc.expectError {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							return fmt.Errorf("simulated get error")
						},
					}).
					Build()
			} else {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithObjects(tc.existingObjects...).
					Build()
			}

			r := &HostedControlPlaneReconciler{
				Client: c,
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
			}

			err := r.reconcileKASStatus(t.Context(), tc.hcp)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.KubeAPIServerAvailable))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Type).To(Equal(tc.expectedCondition.Type))
			g.Expect(cond.Status).To(Equal(tc.expectedCondition.Status))
			g.Expect(cond.Reason).To(Equal(tc.expectedCondition.Reason))
			g.Expect(cond.ObservedGeneration).To(Equal(tc.expectedCondition.ObservedGeneration))
			if tc.expectedCondition.Message != "" {
				g.Expect(cond.Message).To(Equal(tc.expectedCondition.Message))
			}
		})
	}
}

func TestReconcileDeprecatedConfigurationStatus(t *testing.T) {
	testCases := []struct {
		name              string
		hcp               *hyperv1.HostedControlPlane
		expectedCondition metav1.Condition
	}{
		{
			name: "When the logLevel field is set and the deprecated annotation is also present, it should still set the condition to True with DeprecatedConfigurationInUse reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 3,
					Annotations: map[string]string{
						hyperv1.KubeAPIServerVerbosityLevelAnnotation: "5",
					},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					OperatorConfiguration: &hyperv1.OperatorConfiguration{
						KubeAPIServer: hyperv1.KubeAPIServerOperatorSpec{
							ComponentLogLevelSpec: hyperv1.ComponentLogLevelSpec{
								LogLevel: hyperv1.Debug,
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.DeprecatedConfigurationInUseReason,
				ObservedGeneration: 3,
			},
		},
		{
			name: "When the logLevel field is unset and the deprecated annotation is present, it should set the condition to True with DeprecatedConfigurationInUse reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 5,
					Annotations: map[string]string{
						hyperv1.KubeAPIServerVerbosityLevelAnnotation: "5",
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.DeprecatedConfigurationInUseReason,
				ObservedGeneration: 5,
			},
		},
		{
			name: "When the deprecated OVNSbDb and OIDC service entries are present, it should set the condition to True with DeprecatedConfigurationInUse reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 6,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service:                   hyperv1.OVNSbDb,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.None},
						},
						{
							Service:                   hyperv1.OIDC,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.None},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.DeprecatedConfigurationInUseReason,
				Message:            fmt.Sprintf(DeprecatedServiceEntryMessageFmt, hyperv1.OVNSbDb) + "; " + fmt.Sprintf(DeprecatedServiceEntryMessageFmt, hyperv1.OIDC),
				ObservedGeneration: 6,
			},
		},
		{
			name: "When the deprecated multiArch field is true, it should set the condition to True with DeprecatedConfigurationInUse reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 8,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							MultiArch: true,
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.DeprecatedConfigurationInUseReason,
				Message:            DeprecatedMultiArchMessage,
				ObservedGeneration: 8,
			},
		},
		{
			name: "When the deprecated AESCBC backup key is present, it should set the condition to True with DeprecatedConfigurationInUse reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 9,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type: hyperv1.AESCBC,
						AESCBC: &hyperv1.AESCBCSpec{
							ActiveKey: corev1.LocalObjectReference{Name: "active-key"},
							BackupKey: &corev1.LocalObjectReference{Name: "backup-key"},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.DeprecatedConfigurationInUseReason,
				Message:            DeprecatedAESCBCBackupKeyMessage,
				ObservedGeneration: 9,
			},
		},
		{
			name: "When the deprecated AWS KMS backup key is present, it should set the condition to True with DeprecatedConfigurationInUse reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 10,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type: hyperv1.KMS,
						KMS: &hyperv1.KMSSpec{
							Provider: hyperv1.AWS,
							AWS: &hyperv1.AWSKMSSpec{
								ActiveKey: hyperv1.AWSKMSKeyEntry{ARN: "arn:aws:kms:us-east-1:123456789012:key/active"},
								BackupKey: &hyperv1.AWSKMSKeyEntry{ARN: "arn:aws:kms:us-east-1:123456789012:key/backup"},
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.DeprecatedConfigurationInUseReason,
				Message:            DeprecatedAWSKMSBackupKeyMessage,
				ObservedGeneration: 10,
			},
		},
		{
			name: "When the deprecated Azure KMS backup key is present, it should set the condition to True with DeprecatedConfigurationInUse reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 11,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						Type: hyperv1.KMS,
						KMS: &hyperv1.KMSSpec{
							Provider: hyperv1.AZURE,
							Azure: &hyperv1.AzureKMSSpec{
								ActiveKey: hyperv1.AzureKMSKey{
									KeyVaultName: "encryption-vault",
									KeyName:      "active-key",
									KeyVersion:   "active-version",
								},
								BackupKey: &hyperv1.AzureKMSKey{
									KeyVaultName: "encryption-vault",
									KeyName:      "backup-key",
									KeyVersion:   "backup-version",
								},
							},
						},
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.DeprecatedConfigurationInUseReason,
				Message:            DeprecatedAzureKMSBackupKeyMessage,
				ObservedGeneration: 11,
			},
		},
		{
			name: "When neither the logLevel field nor the deprecated annotation is set, it should set the condition to False with AsExpected reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 7,
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.AsExpectedReason,
				ObservedGeneration: 7,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			r := &HostedControlPlaneReconciler{}
			r.reconcileDeprecatedConfigurationStatus(tc.hcp)

			cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.HostedClusterConfigurationDeprecated))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(tc.expectedCondition.Status))
			g.Expect(cond.Reason).To(Equal(tc.expectedCondition.Reason))
			g.Expect(cond.ObservedGeneration).To(Equal(tc.expectedCondition.ObservedGeneration))
			if tc.expectedCondition.Message != "" {
				g.Expect(cond.Message).To(Equal(tc.expectedCondition.Message))
			}
		})
	}
}

func TestReconcileDegradedStatus(t *testing.T) {
	testNamespace := "test-namespace"

	testCases := []struct {
		name              string
		hcp               *hyperv1.HostedControlPlane
		existingObjects   []client.Object
		expectedCondition metav1.Condition
		expectError       bool
	}{
		{
			name: "When no CPO-managed deployments exist, it should set Degraded to False",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 2,
				},
			},
			existingObjects: []client.Object{},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedControlPlaneDegraded),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.AsExpectedReason,
				ObservedGeneration: 2,
			},
		},
		{
			name: "When all CPO-managed deployments are fully available, it should set Degraded to False",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 3,
				},
			},
			existingObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
						Labels: map[string]string{
							controlplanecomponent.ManagedByLabel: "control-plane-operator",
						},
					},
					Status: appsv1.DeploymentStatus{
						UnavailableReplicas: 0,
					},
				},
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-controller-manager",
						Namespace: testNamespace,
						Labels: map[string]string{
							controlplanecomponent.ManagedByLabel: "control-plane-operator",
						},
					},
					Status: appsv1.DeploymentStatus{
						UnavailableReplicas: 0,
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedControlPlaneDegraded),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.AsExpectedReason,
				ObservedGeneration: 3,
			},
		},
		{
			name: "When a single CPO-managed deployment has unavailable replicas, it should set Degraded to True",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 4,
				},
			},
			existingObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
						Labels: map[string]string{
							controlplanecomponent.ManagedByLabel: "control-plane-operator",
						},
					},
					Status: appsv1.DeploymentStatus{
						UnavailableReplicas: 2,
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedControlPlaneDegraded),
				Status:             metav1.ConditionTrue,
				Reason:             "UnavailableReplicas",
				Message:            "kube-apiserver deployment has 2 unavailable replicas",
				ObservedGeneration: 4,
			},
		},
		{
			name: "When multiple CPO-managed deployments have unavailable replicas, it should aggregate all errors in message",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 5,
				},
			},
			existingObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-apiserver",
						Namespace: testNamespace,
						Labels: map[string]string{
							controlplanecomponent.ManagedByLabel: "control-plane-operator",
						},
					},
					Status: appsv1.DeploymentStatus{
						UnavailableReplicas: 1,
					},
				},
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-controller-manager",
						Namespace: testNamespace,
						Labels: map[string]string{
							controlplanecomponent.ManagedByLabel: "control-plane-operator",
						},
					},
					Status: appsv1.DeploymentStatus{
						UnavailableReplicas: 3,
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedControlPlaneDegraded),
				Status:             metav1.ConditionTrue,
				Reason:             "UnavailableReplicas",
				ObservedGeneration: 5,
			},
		},
		{
			name: "When deployments exist without the CPO managed-by label, it should ignore them and set Degraded to False",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 6,
				},
			},
			existingObjects: []client.Object{
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "unmanaged-deployment",
						Namespace: testNamespace,
						Labels: map[string]string{
							"app": "something-else",
						},
					},
					Status: appsv1.DeploymentStatus{
						UnavailableReplicas: 5,
					},
				},
			},
			expectedCondition: metav1.Condition{
				Type:               string(hyperv1.HostedControlPlaneDegraded),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.AsExpectedReason,
				ObservedGeneration: 6,
			},
		},
		{
			name: "When List returns unexpected error, it should return error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
			},
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			var c client.Client
			if tc.expectError {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithInterceptorFuncs(interceptor.Funcs{
						List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							return fmt.Errorf("simulated list error")
						},
					}).
					Build()
			} else {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithObjects(tc.existingObjects...).
					Build()
			}

			r := &HostedControlPlaneReconciler{
				Client: c,
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
			}

			err := r.reconcileDegradedStatus(t.Context(), tc.hcp)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.HostedControlPlaneDegraded))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Type).To(Equal(tc.expectedCondition.Type))
			g.Expect(cond.Status).To(Equal(tc.expectedCondition.Status))
			g.Expect(cond.Reason).To(Equal(tc.expectedCondition.Reason))
			g.Expect(cond.ObservedGeneration).To(Equal(tc.expectedCondition.ObservedGeneration))
			if tc.expectedCondition.Message != "" {
				g.Expect(cond.Message).To(ContainSubstring(tc.expectedCondition.Message))
			}

			// For the multi-deployment case, verify that both deployment names appear in the message
			if tc.name == "When multiple CPO-managed deployments have unavailable replicas, it should aggregate all errors in message" {
				g.Expect(cond.Message).To(ContainSubstring("kube-apiserver"))
				g.Expect(cond.Message).To(ContainSubstring("kube-controller-manager"))
			}
		})
	}
}

func TestReconcileInfrastructureStatusCondition(t *testing.T) {
	testNamespace := "test-namespace"

	testCases := []struct {
		name                string
		hcp                 *hyperv1.HostedControlPlane
		infraStatus         infra.InfrastructureStatus
		infraErr            error
		expectedCondStatus  metav1.ConditionStatus
		expectedCondReason  string
		expectedEndpoint    hyperv1.APIEndpoint
		expectOAuthCallback bool
	}{
		{
			name: "When infrastructure is ready, it should set InfrastructureReady to True and populate endpoint",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 3,
				},
			},
			infraStatus: infra.InfrastructureStatus{
				APIHost:          "api.example.com",
				APIPort:          6443,
				KonnectivityHost: "konnectivity.example.com",
				KonnectivityPort: 8091,
			},
			expectedCondStatus: metav1.ConditionTrue,
			expectedCondReason: hyperv1.AsExpectedReason,
			expectedEndpoint: hyperv1.APIEndpoint{
				Host: "api.example.com",
				Port: 6443,
			},
		},
		{
			name: "When infrastructure is not ready, it should set InfrastructureReady to False",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 4,
				},
			},
			infraStatus: infra.InfrastructureStatus{
				APIHost: "",
				APIPort: 0,
				Message: "Load balancer pending",
			},
			expectedCondStatus: metav1.ConditionFalse,
			expectedCondReason: hyperv1.WaitingOnInfrastructureReadyReason,
		},
		{
			name: "When infrastructure status returns error, it should set InfrastructureReady to Unknown",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 5,
				},
			},
			infraErr:           fmt.Errorf("failed to get infrastructure status"),
			expectedCondStatus: metav1.ConditionUnknown,
			expectedCondReason: hyperv1.InfraStatusFailureReason,
		},
		{
			name: "When infrastructure is not ready with empty message, it should use default provisioning message",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 6,
				},
			},
			infraStatus: infra.InfrastructureStatus{
				APIHost: "",
				APIPort: 0,
			},
			expectedCondStatus: metav1.ConditionFalse,
			expectedCondReason: hyperv1.WaitingOnInfrastructureReadyReason,
		},
		{
			name: "When route is not admitted and hosts are empty, it should set InfrastructureReady with RouteNotAdmitted reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 7,
				},
			},
			infraStatus: infra.InfrastructureStatus{
				APIHost:             "",
				APIPort:             0,
				RouteNotAdmitted:    true,
				RouteNotAdmittedMsg: "Routes not admitted: kube-apiserver-external",
			},
			expectedCondStatus: metav1.ConditionFalse,
			expectedCondReason: hyperv1.RouteNotAdmittedReason,
		},
		{
			name: "When all hosts are populated, it should set InfrastructureReady to True even if RouteNotAdmitted is set",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 8,
				},
			},
			infraStatus: infra.InfrastructureStatus{
				APIHost:             "api.example.com",
				APIPort:             6443,
				KonnectivityHost:    "konnectivity.example.com",
				KonnectivityPort:    8091,
				OAuthEnabled:        true,
				OAuthHost:           "oauth.example.com",
				OAuthPort:           443,
				RouteNotAdmitted:    true,
				RouteNotAdmittedMsg: "Routes not admitted: oauth",
			},
			expectedCondStatus: metav1.ConditionTrue,
			expectedCondReason: hyperv1.AsExpectedReason,
			expectedEndpoint: hyperv1.APIEndpoint{
				Host: "api.example.com",
				Port: 6443,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			r := &HostedControlPlaneReconciler{
				Client: fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
				reconcileInfrastructureStatus: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (infra.InfrastructureStatus, error) {
					return tc.infraStatus, tc.infraErr
				},
			}

			r.reconcileInfrastructureStatusCondition(t.Context(), tc.hcp)

			cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.InfrastructureReady))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(tc.expectedCondStatus))
			g.Expect(cond.Reason).To(Equal(tc.expectedCondReason))
			g.Expect(cond.ObservedGeneration).To(Equal(tc.hcp.Generation))

			if tc.expectedCondStatus == metav1.ConditionTrue {
				g.Expect(tc.hcp.Status.ControlPlaneEndpoint).To(Equal(tc.expectedEndpoint))
			}

			if tc.expectedCondStatus == metav1.ConditionFalse {
				switch {
				case tc.infraStatus.RouteNotAdmitted && tc.infraStatus.RouteNotAdmittedMsg != "":
					g.Expect(cond.Message).To(ContainSubstring(tc.infraStatus.RouteNotAdmittedMsg))
				case tc.infraStatus.Message != "":
					g.Expect(cond.Message).To(Equal(tc.infraStatus.Message))
				default:
					g.Expect(cond.Message).To(Equal("Cluster infrastructure is still provisioning"))
				}
			}
		})
	}
}

func TestReconcileExternalDNSStatusCondition(t *testing.T) {
	testNamespace := "test-namespace"

	testCases := []struct {
		name               string
		hcp                *hyperv1.HostedControlPlane
		expectedCondStatus metav1.ConditionStatus
		expectedCondReason string
		expectedMessage    string
	}{
		{
			name: "When no external DNS hostname is configured, it should set ExternalDNSReachable to Unknown",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							Port: ptr.To[int32](6443),
						},
					},
				},
			},
			expectedCondStatus: metav1.ConditionUnknown,
			expectedCondReason: hyperv1.StatusUnknownReason,
			expectedMessage:    "External DNS is not configured",
		},
		{
			name: "When HCP is private (no PublicZoneID), it should set ExternalDNSReachable to Unknown",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 2,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							EndpointAccess: hyperv1.Private,
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.LoadBalancer,
								LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
									Hostname: "api.example.com",
								},
							},
						},
					},
				},
			},
			expectedCondStatus: metav1.ConditionUnknown,
			expectedCondReason: hyperv1.StatusUnknownReason,
			expectedMessage:    "External DNS is not configured",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			r := &HostedControlPlaneReconciler{
				Client: fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
			}

			r.reconcileExternalDNSStatusCondition(t.Context(), tc.hcp)

			cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.ExternalDNSReachable))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(tc.expectedCondStatus))
			g.Expect(cond.Reason).To(Equal(tc.expectedCondReason))
			g.Expect(cond.ObservedGeneration).To(Equal(tc.hcp.Generation))
			if tc.expectedMessage != "" {
				g.Expect(cond.Message).To(Equal(tc.expectedMessage))
			}
		})
	}
}

func TestReconcileAvailabilityAndReadyStatus(t *testing.T) {
	testNamespace := "test-namespace"

	testCases := []struct {
		name                        string
		hcp                         *hyperv1.HostedControlPlane
		existingObjects             []client.Object
		expectedReady               bool
		expectedCondStatus          metav1.ConditionStatus
		expectedCondReason          string
		expectedCondMessageContains string
	}{
		{
			name: "When no status conditions exist and no kubeconfig, it should set not ready with Unknown reason",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
			},
			expectedReady:      false,
			expectedCondStatus: metav1.ConditionFalse,
			expectedCondReason: hyperv1.StatusUnknownReason,
		},
		{
			name: "When infrastructure condition is False, it should propagate infrastructure failure",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 2,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					KubeConfig: &hyperv1.KubeconfigSecretRef{
						Name: "admin-kubeconfig",
						Key:  "kubeconfig",
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.InfrastructureReady),
							Status: metav1.ConditionFalse,
							Reason: hyperv1.WaitingOnInfrastructureReadyReason,
						},
						{
							Type:   string(hyperv1.EtcdAvailable),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.EtcdQuorumAvailableReason,
						},
						{
							Type:   string(hyperv1.KubeAPIServerAvailable),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						},
					},
				},
			},
			expectedReady:      false,
			expectedCondStatus: metav1.ConditionFalse,
			expectedCondReason: hyperv1.WaitingOnInfrastructureReadyReason,
		},
		{
			name: "When health check fails but no conditions are set, it should report KAS LB not reachable",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 3,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					// No service strategy for APIServer - health check returns error
					Services: []hyperv1.ServicePublishingStrategyMapping{},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					KubeConfig: &hyperv1.KubeconfigSecretRef{
						Name: "admin-kubeconfig",
						Key:  "kubeconfig",
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.InfrastructureReady),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						},
						{
							Type:   string(hyperv1.EtcdAvailable),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.EtcdQuorumAvailableReason,
						},
						{
							Type:   string(hyperv1.KubeAPIServerAvailable),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						},
					},
				},
			},
			expectedReady:      false,
			expectedCondStatus: metav1.ConditionFalse,
			expectedCondReason: hyperv1.KASLoadBalancerNotReachableReason,
		},
		{
			name: "When previously available and health check fails with unavailable component, message should include component name",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 4,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type: hyperv1.Route,
							},
						},
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					KubeConfig: &hyperv1.KubeconfigSecretRef{
						Name: "admin-kubeconfig",
						Key:  "kubeconfig",
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.HostedControlPlaneAvailable),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						},
						{
							Type:   string(hyperv1.InfrastructureReady),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						},
						{
							Type:   string(hyperv1.EtcdAvailable),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.EtcdQuorumAvailableReason,
						},
						{
							Type:   string(hyperv1.KubeAPIServerAvailable),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						},
					},
				},
			},
			existingObjects: []client.Object{
				&hyperv1.ControlPlaneComponent{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "router",
						Namespace: testNamespace,
					},
					Status: hyperv1.ControlPlaneComponentStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(hyperv1.ControlPlaneComponentAvailable),
								Status: metav1.ConditionFalse,
								Reason: "NotReady",
							},
						},
					},
				},
			},
			expectedReady:               false,
			expectedCondStatus:          metav1.ConditionFalse,
			expectedCondReason:          hyperv1.KASLoadBalancerNotReachableReason,
			expectedCondMessageContains: "router",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			objs := []client.Object{}
			objs = append(objs, tc.existingObjects...)

			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(objs...).
				Build()

			r := &HostedControlPlaneReconciler{
				Client: c,
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
			}

			r.reconcileAvailabilityAndReadyStatus(t.Context(), tc.hcp)

			g.Expect(tc.hcp.Status.Ready).To(Equal(tc.expectedReady))

			cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.HostedControlPlaneAvailable))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(tc.expectedCondStatus))
			g.Expect(cond.Reason).To(Equal(tc.expectedCondReason))
			g.Expect(cond.ObservedGeneration).To(Equal(tc.hcp.Generation))
			if tc.expectedCondMessageContains != "" {
				g.Expect(cond.Message).To(ContainSubstring(tc.expectedCondMessageContains))
			}
		})
	}
}

func TestReconcileKubeadminPasswordStatus(t *testing.T) {
	testNamespace := "test-namespace"

	testCases := []struct {
		name                string
		hcp                 *hyperv1.HostedControlPlane
		existingObjects     []client.Object
		expectedPasswordRef *corev1.LocalObjectReference
		expectError         bool
	}{
		{
			name: "When explicit OAuth config is specified, it should clear kubeadmin password status",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						OAuth: &configv1.OAuthSpec{
							IdentityProviders: []configv1.IdentityProvider{
								{
									Name: "test-idp",
									IdentityProviderConfig: configv1.IdentityProviderConfig{
										Type: configv1.IdentityProviderTypeOpenID,
									},
								},
							},
						},
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					KubeadminPassword: &corev1.LocalObjectReference{
						Name: "old-kubeadmin-password",
					},
				},
			},
			expectedPasswordRef: nil,
		},
		{
			name: "When no OAuth config and kubeadmin password secret exists, it should set password status",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
			},
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kubeadmin-password",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"password": []byte("test-password"),
					},
				},
			},
			expectedPasswordRef: &corev1.LocalObjectReference{
				Name: "kubeadmin-password",
			},
		},
		{
			name: "When no OAuth config and kubeadmin password secret does not exist, it should leave password status nil",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
			},
			existingObjects:     []client.Object{},
			expectedPasswordRef: nil,
		},
		{
			name: "When no OAuth config and Get returns unexpected error, it should return error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: testNamespace,
				},
			},
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			var c client.Client
			if tc.expectError {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							return fmt.Errorf("simulated get error")
						},
					}).
					Build()
			} else {
				c = fake.NewClientBuilder().
					WithScheme(api.Scheme).
					WithObjects(tc.existingObjects...).
					Build()
			}

			r := &HostedControlPlaneReconciler{
				Client: c,
				Log:    zapr.NewLogger(zaptest.NewLogger(t)),
			}

			err := r.reconcileKubeadminPasswordStatus(t.Context(), tc.hcp)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			if tc.expectedPasswordRef == nil {
				g.Expect(tc.hcp.Status.KubeadminPassword).To(BeNil())
			} else {
				g.Expect(tc.hcp.Status.KubeadminPassword).ToNot(BeNil())
				g.Expect(tc.hcp.Status.KubeadminPassword.Name).To(Equal(tc.expectedPasswordRef.Name))
			}
		})
	}
}

// fakeVersionImageMetadataProvider is a simple test double for ImageMetadataProvider
// that returns deterministic results without contacting a registry.
type fakeVersionImageMetadataProvider struct {
	fakeDigest string
	fakeRef    *reference.DockerImageReference
	digestErr  error
}

func (f *fakeVersionImageMetadataProvider) ImageMetadata(_ context.Context, _ string, _ []byte) (*dockerv1client.DockerImageConfig, error) {
	return &dockerv1client.DockerImageConfig{}, nil
}

func (f *fakeVersionImageMetadataProvider) GetManifest(_ context.Context, _ string, _ []byte) (distribution.Manifest, error) {
	return nil, nil
}

func (f *fakeVersionImageMetadataProvider) GetDigest(_ context.Context, _ string, _ []byte) (digest.Digest, *reference.DockerImageReference, error) {
	if f.digestErr != nil {
		return "", nil, f.digestErr
	}
	return digest.Digest(f.fakeDigest), f.fakeRef, nil
}

func (f *fakeVersionImageMetadataProvider) GetMetadata(_ context.Context, _ string, _ []byte) (*dockerv1client.DockerImageConfig, []distribution.Descriptor, distribution.BlobStore, error) {
	return &dockerv1client.DockerImageConfig{}, nil, nil, nil
}

func (f *fakeVersionImageMetadataProvider) GetOverride(_ context.Context, _ string, _ []byte) (*reference.DockerImageReference, error) {
	return f.fakeRef, nil
}

func TestReconcileControlPlaneVersionStatus(t *testing.T) {
	testNamespace := "test-namespace"
	fakeClock := testingclock.NewFakeClock(time.Date(2026, 4, 22, 12, 0, 0, 0, time.UTC))

	testCases := []struct {
		name            string
		hcp             *hyperv1.HostedControlPlane
		existingObjects []client.Object
		digestErr       error
		expectError     bool
		expectedDesired configv1.Release
		expectedState   configv1.UpdateState
	}{
		{
			name: "When pull secret exists and components are listed successfully with first population, it should create Partial history entry",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.20.0",
				},
			},
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pull-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: []byte("{}"),
					},
				},
			},
			expectedDesired: configv1.Release{
				Version: "4.20.0",
				Image:   "quay.io/openshift-release-dev/ocp-release@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			expectedState: configv1.PartialUpdate,
		},
		{
			name: "When pull secret is missing, it should return error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.20.0",
				},
			},
			existingObjects: []client.Object{},
			expectError:     true,
		},
		{
			name: "When GetDigest fails, it should return error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 1,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.20.0",
				},
			},
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pull-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: []byte("{}"),
					},
				},
			},
			digestErr:   fmt.Errorf("failed to resolve digest"),
			expectError: true,
		},
		{
			name: "When component list fails, it should set partial version and return error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  testNamespace,
					Generation: 2,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.20.0",
				},
			},
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pull-secret",
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: []byte("{}"),
					},
				},
			},
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			releaseImage := testutils.InitReleaseImageOrDie("4.20.0")

			resolvedRef := &reference.DockerImageReference{
				Registry:  "quay.io",
				Namespace: "openshift-release-dev",
				Name:      "ocp-release",
				ID:        "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			}

			imgProvider := &fakeVersionImageMetadataProvider{
				fakeDigest: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				fakeRef:    resolvedRef,
				digestErr:  tc.digestErr,
			}

			clientBuilder := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(tc.existingObjects...)

			// For the "component list fails" case, intercept the List call to fail
			if tc.name == "When component list fails, it should set partial version and return error" {
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*hyperv1.ControlPlaneComponentList); ok {
							return fmt.Errorf("simulated list error")
						}
						return c.List(ctx, list, opts...)
					},
				})
				// Also need to add status subresource for patching
				clientBuilder = clientBuilder.WithStatusSubresource(tc.hcp)
			}

			c := clientBuilder.Build()

			// For the component list failure case, we need the HCP to exist in the fake client
			if tc.name == "When component list fails, it should set partial version and return error" {
				g.Expect(c.Create(t.Context(), tc.hcp)).To(Succeed())
			}

			r := &HostedControlPlaneReconciler{
				Client:                c,
				Log:                   zapr.NewLogger(zaptest.NewLogger(t)),
				ImageMetadataProvider: imgProvider,
				clock:                 fakeClock,
			}

			originalHCP := tc.hcp.DeepCopy()
			err := r.reconcileControlPlaneVersionStatus(t.Context(), tc.hcp, originalHCP, releaseImage)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())

				// For the component list failure case, verify partial status was still populated
				if tc.name == "When component list fails, it should set partial version and return error" {
					g.Expect(tc.hcp.Status.ControlPlaneVersion.Desired.Version).To(Equal("4.20.0"))
					g.Expect(tc.hcp.Status.ControlPlaneVersion.Desired.Image).ToNot(BeEmpty())
					g.Expect(tc.hcp.Status.ControlPlaneVersion.History).ToNot(BeEmpty())
				}
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			g.Expect(tc.hcp.Status.ControlPlaneVersion.Desired.Version).To(Equal(tc.expectedDesired.Version))
			g.Expect(tc.hcp.Status.ControlPlaneVersion.Desired.Image).To(Equal(tc.expectedDesired.Image))
			g.Expect(tc.hcp.Status.ControlPlaneVersion.History).ToNot(BeEmpty())
			g.Expect(tc.hcp.Status.ControlPlaneVersion.History[0].State).To(Equal(tc.expectedState))
		})
	}
}

func TestReconcileDeletion(t *testing.T) {
	tests := []struct {
		name           string
		setupEC2Mock   func(*gomock.Controller) *awsapi.MockEC2API
		wantErr        bool
		wantCondStatus metav1.ConditionStatus
	}{
		{
			name: "When destroyAWSDefaultSecurityGroup returns UnauthorizedOperation, it should skip gracefully and not return error",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{
						{GroupId: aws.String("sg-123")},
					},
				}, nil)
				m.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(nil,
					&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "not authorized"})
				return m
			},
			wantErr:        false,
			wantCondStatus: metav1.ConditionFalse,
		},
		{
			name: "When destroyAWSDefaultSecurityGroup returns DependencyViolation, it should skip gracefully and not return error",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{
						{GroupId: aws.String("sg-123")},
					},
				}, nil)
				m.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(nil,
					&smithy.GenericAPIError{Code: "DependencyViolation", Message: "resource has dependent object"})
				return m
			},
			wantErr:        false,
			wantCondStatus: metav1.ConditionFalse,
		},
		{
			name: "When DescribeSecurityGroups returns InvalidIdentityToken, it should extract the error code and skip gracefully",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(nil,
					&smithy.GenericAPIError{Code: "InvalidIdentityToken", Message: "No OpenIDConnect provider found in your account"})
				return m
			},
			wantErr:        false,
			wantCondStatus: metav1.ConditionFalse,
		},
		{
			name: "When destroyAWSDefaultSecurityGroup returns unexpected error, it should propagate the error",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{
						{GroupId: aws.String("sg-123")},
					},
				}, nil)
				m.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(nil,
					&smithy.GenericAPIError{Code: "InternalError", Message: "something broke"})
				return m
			},
			wantErr:        true,
			wantCondStatus: metav1.ConditionFalse,
		},
		{
			name: "When destroyAWSDefaultSecurityGroup succeeds, it should set condition to true",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				// First call: find the SG
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{
						{GroupId: aws.String("sg-123")},
					},
				}, nil)
				m.EXPECT().DeleteSecurityGroup(gomock.Any(), gomock.Any()).Return(&ec2.DeleteSecurityGroupOutput{}, nil)
				// Second call: verify SG is gone
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{},
				}, nil)
				return m
			},
			wantErr:        false,
			wantCondStatus: metav1.ConditionTrue,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			mockCtrl := gomock.NewController(t)
			mockEC2 := tt.setupEC2Mock(mockCtrl)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
					Annotations: map[string]string{
						hyperv1.CleanupCloudResourcesAnnotation: "true",
					},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID: "test-infra",
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{},
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(hyperv1.CloudResourcesDestroyed),
							Status: metav1.ConditionTrue,
							Reason: hyperv1.AsExpectedReason,
						},
					},
				},
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(hcp).
				WithStatusSubresource(&hyperv1.HostedControlPlane{}).
				Build()

			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))

			// Re-read from fake client so the object has a ResourceVersion for PatchStatusCondition
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())

			r := &HostedControlPlaneReconciler{
				Client:    fakeClient,
				Log:       ctrl.Log.WithName("test"),
				ec2Client: mockEC2,
			}

			_, err := r.reconcileDeletion(ctx, hcp)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			// Re-read from server to verify persisted status.
			updated := &hyperv1.HostedControlPlane{}
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
			cond := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.AWSDefaultSecurityGroupDeleted))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(tt.wantCondStatus))
		})
	}

	t.Run("managed ingress DNS zone cleanup", testReconcileDeletionManagedDNSZones)
}

func TestReconcileDeletionAWSEndpointServices(t *testing.T) {
	const hoFinalizer = "hypershift.openshift.io/hypershift-operator-finalizer"

	newEndpointService := func(name string, deletionTimestamp *metav1.Time, finalizers ...string) *hyperv1.AWSEndpointService {
		return &hyperv1.AWSEndpointService{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "test-ns",
				DeletionTimestamp: deletionTimestamp,
				Finalizers:        finalizers,
			},
		}
	}

	tests := []struct {
		name              string
		platformType      hyperv1.PlatformType
		conditions        []metav1.Condition
		endpointServices  []*hyperv1.AWSEndpointService
		listErr           bool
		deleteErr         bool
		wantErr           bool
		wantRequeue       bool
		wantFinalizerKept bool
		wantDeletionOn    map[string]bool
	}{
		{
			name:              "When there are no AWSEndpointServices, it should remove the HCP finalizer",
			wantRequeue:       false,
			wantFinalizerKept: false,
		},
		{
			name: "When an AWSEndpointService is not being deleted, it should delete it and requeue",
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", nil, awsEndpointServiceCPOFinalizer, hoFinalizer),
			},
			wantRequeue:       true,
			wantFinalizerKept: true,
			wantDeletionOn:    map[string]bool{"private-router": true},
		},
		{
			name: "When an AWSEndpointService still has the CPO finalizer within the timeout, it should wait",
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", ptr.To(metav1.NewTime(time.Now().Add(-1*time.Minute))), awsEndpointServiceCPOFinalizer),
			},
			wantRequeue:       true,
			wantFinalizerKept: true,
		},
		{
			name: "When an AWSEndpointService only has the hypershift-operator finalizer, it should not wait for it",
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", ptr.To(metav1.NewTime(time.Now().Add(-1*time.Minute))), hoFinalizer),
			},
			wantRequeue:       false,
			wantFinalizerKept: false,
		},
		{
			name: "When the CPO finalizer is still present after the timeout, it should proceed with deletion",
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", ptr.To(metav1.NewTime(time.Now().Add(-11*time.Minute))), awsEndpointServiceCPOFinalizer),
			},
			wantRequeue:       false,
			wantFinalizerKept: false,
		},
		{
			name: "When ValidAWSIdentityProvider is False, it should skip AWSEndpointService cleanup",
			conditions: []metav1.Condition{
				{Type: string(hyperv1.ValidAWSIdentityProvider), Status: metav1.ConditionFalse, Reason: hyperv1.InvalidIdentityProvider},
			},
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", nil, awsEndpointServiceCPOFinalizer),
			},
			wantRequeue:       false,
			wantFinalizerKept: false,
			wantDeletionOn:    map[string]bool{"private-router": false},
		},
		{
			name: "When ValidAWSIdentityProvider is Unknown, it should still delete AWSEndpointServices",
			conditions: []metav1.Condition{
				{Type: string(hyperv1.ValidAWSIdentityProvider), Status: metav1.ConditionUnknown, Reason: hyperv1.StatusUnknownReason},
			},
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", nil, awsEndpointServiceCPOFinalizer),
			},
			wantRequeue:       true,
			wantFinalizerKept: true,
			wantDeletionOn:    map[string]bool{"private-router": true},
		},
		{
			name: "When there are multiple AWSEndpointServices and one is still pending, it should wait",
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("ep-a", ptr.To(metav1.NewTime(time.Now().Add(-1*time.Minute))), hoFinalizer),
				newEndpointService("ep-b", ptr.To(metav1.NewTime(time.Now().Add(-1*time.Minute))), awsEndpointServiceCPOFinalizer),
			},
			wantRequeue:       true,
			wantFinalizerKept: true,
		},
		{
			name:         "When the platform is not AWS, it should not touch AWSEndpointServices",
			platformType: hyperv1.NonePlatform,
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", nil, awsEndpointServiceCPOFinalizer),
			},
			wantRequeue:       false,
			wantFinalizerKept: false,
			wantDeletionOn:    map[string]bool{"private-router": false},
		},
		{
			name: "When listing AWSEndpointServices fails, it should return an error and keep the finalizer",
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", nil, awsEndpointServiceCPOFinalizer),
			},
			listErr:           true,
			wantErr:           true,
			wantFinalizerKept: true,
		},
		{
			name: "When deleting an AWSEndpointService fails, it should return an error and keep the finalizer",
			endpointServices: []*hyperv1.AWSEndpointService{
				newEndpointService("private-router", nil, awsEndpointServiceCPOFinalizer),
			},
			deleteErr:         true,
			wantErr:           true,
			wantFinalizerKept: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			platformSpec := hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			}
			if tt.platformType != "" {
				platformSpec = hyperv1.PlatformSpec{Type: tt.platformType}
			}

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  "test-ns",
					Finalizers: []string{finalizer},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID:  "test-infra",
					Platform: platformSpec,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: tt.conditions,
				},
			}

			objects := []client.Object{hcp}
			for _, ep := range tt.endpointServices {
				objects = append(objects, ep)
			}

			clientBuilder := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(objects...).
				WithStatusSubresource(&hyperv1.HostedControlPlane{})
			if tt.listErr {
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*hyperv1.AWSEndpointServiceList); ok {
							return fmt.Errorf("simulated list error")
						}
						return c.List(ctx, list, opts...)
					},
				})
			}
			if tt.deleteErr {
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if _, ok := obj.(*hyperv1.AWSEndpointService); ok {
							return fmt.Errorf("simulated delete error")
						}
						return c.Delete(ctx, obj, opts...)
					},
				})
			}
			fakeClient := clientBuilder.Build()

			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))

			// Re-read from fake client so the object has a ResourceVersion.
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())

			r := &HostedControlPlaneReconciler{
				Client: fakeClient,
				Log:    ctrl.Log.WithName("test"),
			}

			result, err := r.reconcileDeletion(ctx, hcp)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			if tt.wantRequeue {
				g.Expect(result.RequeueAfter).To(Equal(awsEndpointServiceDeletionRequeueInterval))
			} else {
				g.Expect(result.RequeueAfter).To(BeZero())
			}

			updated := &hyperv1.HostedControlPlane{}
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
			g.Expect(controllerutil.ContainsFinalizer(updated, finalizer)).To(Equal(tt.wantFinalizerKept))

			for name, wantDeleting := range tt.wantDeletionOn {
				ep := &hyperv1.AWSEndpointService{}
				g.Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: "test-ns", Name: name}, ep)).To(Succeed())
				g.Expect(!ep.DeletionTimestamp.IsZero()).To(Equal(wantDeleting), "AWSEndpointService %s deletion state", name)
			}
		})
	}
}

func TestDefaultRoute53Client(t *testing.T) {
	t.Run("When given an AWS config and options, it should return a Route53 client with the options applied", func(t *testing.T) {
		g := NewWithT(t)

		c := defaultRoute53Client(aws.Config{Region: "us-east-1"}, func(o *route53.Options) {
			o.Region = "us-west-2"
		})

		client, ok := c.(*route53.Client)
		g.Expect(ok).To(BeTrue(), "expected a *route53.Client, got %T", c)
		g.Expect(client.Options().Region).To(Equal("us-west-2"))
	})
}

func testReconcileDeletionManagedDNSZones(t *testing.T) {
	tests := []struct {
		name string
		// setupRoute53Mock registers the only Route53 calls allowed; the mock is strict.
		setupRoute53Mock  func(*awsapi.MockROUTE53API)
		wantErr           bool
		wantFinalizerKept bool
	}{
		{
			name: "When the managed ingress zones are deleted, it should remove the HCP finalizer",
			setupRoute53Mock: func(m *awsapi.MockROUTE53API) {
				expectZoneDeleted(m, "Z-PUB", nil)
				expectZoneDeleted(m, "Z-PRIV", nil)
			},
			wantFinalizerKept: false,
		},
		{
			name: "When deleting a managed ingress zone fails, it should return an error and keep the HCP finalizer",
			setupRoute53Mock: func(m *awsapi.MockROUTE53API) {
				expectZoneDeleted(m, "Z-PUB", &smithy.GenericAPIError{Code: "Throttling"})
			},
			wantErr:           true,
			wantFinalizerKept: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			mockCtrl := gomock.NewController(t)

			// No default security group exists, so that deletion step is a no-op.
			mockEC2 := awsapi.NewMockEC2API(mockCtrl)
			mockEC2.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2.DescribeSecurityGroupsOutput{}, nil)
			mockR53 := awsapi.NewMockROUTE53API(mockCtrl)
			tt.setupRoute53Mock(mockR53)

			hcp := managedDNSHCP(
				hyperv1.AWSDNSZoneStatus{ZoneID: "Z-PUB", ZoneType: hyperv1.PublicIngressZone},
				hyperv1.AWSDNSZoneStatus{ZoneID: "Z-PRIV", ZoneType: hyperv1.PrivateIngressZone},
			)
			hcp.Name = "test-hcp"
			hcp.Namespace = "test-ns"
			hcp.Finalizers = []string{finalizer}
			hcp.Annotations = map[string]string{hyperv1.CleanupCloudResourcesAnnotation: "true"}
			hcp.Spec.InfraID = "test-infra"
			hcp.Spec.Platform.Type = hyperv1.AWSPlatform
			// Guest cloud resources are already gone, so deletion proceeds to the DNS zones.
			hcp.Status.Conditions = []metav1.Condition{
				{Type: string(hyperv1.CloudResourcesDestroyed), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(dnsEndpointScheme(g)).
				WithObjects(hcp).
				WithStatusSubresource(&hyperv1.HostedControlPlane{}).
				Build()

			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))

			// Re-read from fake client so the object has a ResourceVersion.
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())

			r := withRoute53Mock(&HostedControlPlaneReconciler{
				Client:    fakeClient,
				Log:       ctrl.Log.WithName("test"),
				ec2Client: mockEC2,
			}, mockR53)

			_, err := r.reconcileDeletion(ctx, hcp)
			if tt.wantErr {
				g.Expect(err).To(MatchError(ContainSubstring("failed to cleanup ingress DNS zones")))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			updated := &hyperv1.HostedControlPlane{}
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
			g.Expect(controllerutil.ContainsFinalizer(updated, finalizer)).To(Equal(tt.wantFinalizerKept))
		})
	}
}

func TestReconcileDefaultSecurityGroup(t *testing.T) {
	tests := []struct {
		name           string
		setupEC2Mock   func(*gomock.Controller) *awsapi.MockEC2API
		wantCondStatus metav1.ConditionStatus
		wantCondReason string
		wantPlatform   bool
		wantErr        bool
	}{
		{
			name: "When creation fails, it should set error condition via PatchStatus and not touch platform",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeVpcs(gomock.Any(), gomock.Any()).Return(nil,
					&smithy.GenericAPIError{Code: "VpcNotFound", Message: "vpc not found"})
				return m
			},
			wantCondStatus: metav1.ConditionFalse,
			wantCondReason: hyperv1.AWSErrorReason,
			wantPlatform:   false,
			wantErr:        true,
		},
		{
			name: "When identity provider is not ready, it should skip without error",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				return awsapi.NewMockEC2API(mockCtrl)
			},
			wantErr: false,
		},
		{
			name: "When existing SG is found, it should set success condition and platform status",
			setupEC2Mock: func(mockCtrl *gomock.Controller) *awsapi.MockEC2API {
				m := awsapi.NewMockEC2API(mockCtrl)
				m.EXPECT().DescribeVpcs(gomock.Any(), gomock.Any()).Return(&ec2.DescribeVpcsOutput{
					Vpcs: []ec2types.Vpc{{VpcId: aws.String("vpc-123")}},
				}, nil)
				m.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2.DescribeSecurityGroupsOutput{
					SecurityGroups: []ec2types.SecurityGroup{{
						GroupId: aws.String("sg-existing"),
						OwnerId: aws.String("123456789012"),
						Tags: []ec2types.Tag{
							{Key: aws.String("Name"), Value: aws.String("test-infra-default-sg")},
						},
					}},
				}, nil)
				m.EXPECT().AuthorizeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(
					&ec2.AuthorizeSecurityGroupIngressOutput{}, nil)
				return m
			},
			wantCondStatus: metav1.ConditionTrue,
			wantCondReason: hyperv1.AsExpectedReason,
			wantPlatform:   true,
			wantErr:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			mockCtrl := gomock.NewController(t)
			mockEC2 := tt.setupEC2Mock(mockCtrl)

			conditions := []metav1.Condition{}
			if tt.wantCondStatus != "" {
				// Only add ValidAWSIdentityProvider=True for tests that should reach creation.
				conditions = append(conditions, metav1.Condition{
					Type:   string(hyperv1.ValidAWSIdentityProvider),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				})
			}

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-ns",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID: "test-infra",
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
								VPC: "vpc-123",
							},
						},
					},
					Networking: hyperv1.ClusterNetworking{
						MachineNetwork: []hyperv1.MachineNetworkEntry{
							{CIDR: *ipnet.MustParseCIDR("10.0.0.0/16")},
						},
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: conditions,
				},
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(hcp).
				WithStatusSubresource(&hyperv1.HostedControlPlane{}).
				Build()

			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())

			r := &HostedControlPlaneReconciler{
				Client:    fakeClient,
				Log:       ctrl.Log.WithName("test"),
				ec2Client: mockEC2,
			}

			err := r.reconcileDefaultSecurityGroup(ctx, hcp)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			// Re-read from server to verify persisted status.
			updated := &hyperv1.HostedControlPlane{}
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())

			if tt.wantCondStatus == "" {
				// Short-circuit paths (e.g. identity provider not ready) must not persist any status update.
				cond := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.AWSDefaultSecurityGroupCreated))
				g.Expect(cond).To(BeNil(), "condition should not be set when reconcile short-circuits")
				g.Expect(updated.Status.Platform).To(BeNil(), "platform status should remain nil when reconcile short-circuits")
				return
			}

			cond := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.AWSDefaultSecurityGroupCreated))
			g.Expect(cond).ToNot(BeNil(), "condition should be set")
			g.Expect(cond.Status).To(Equal(tt.wantCondStatus))
			g.Expect(cond.Reason).To(Equal(tt.wantCondReason))

			if tt.wantPlatform {
				g.Expect(updated.Status.Platform).ToNot(BeNil())
				g.Expect(updated.Status.Platform.AWS).ToNot(BeNil())
				g.Expect(updated.Status.Platform.AWS.DefaultWorkerSecurityGroupID).ToNot(BeEmpty(),
					"DefaultWorkerSecurityGroupID should be set on success")
			} else {
				g.Expect(updated.Status.Platform).To(BeNil(),
					"platform status should remain nil when creation fails")
			}
		})
	}
}

func TestReconcileValidIDPConfigurationCondition(t *testing.T) {
	t.Parallel()
	const testNamespace = "test-ns"

	tests := []struct {
		name             string
		hcp              *hyperv1.HostedControlPlane
		storedGeneration int64
		wantCondStatus   metav1.ConditionStatus
		wantCondReason   string
		wantErr          bool
	}{
		{
			name: "When IDP configuration is valid, it should set the condition to True",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: testNamespace, Generation: 1},
			},
			wantCondStatus: metav1.ConditionTrue,
			wantCondReason: "IDPConfigurationValid",
		},
		{
			name: "When IDP configuration is invalid, it should set the condition to False",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: testNamespace, Generation: 1},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						OAuth: &configv1.OAuthSpec{
							IdentityProviders: []configv1.IdentityProvider{
								{
									IdentityProviderConfig: configv1.IdentityProviderConfig{
										Type: configv1.IdentityProviderTypeHTPasswd,
										// HTPasswd left nil to force a conversion error.
									},
								},
							},
						},
					},
				},
			},
			wantCondStatus: metav1.ConditionFalse,
			wantCondReason: "IDPConfigurationError",
		},
		{
			name: "When hcp generation changed since evaluation started, it should not patch and return an error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: testNamespace, Generation: 1},
			},
			// Simulates a spec update landing (e.g. from the HostedCluster controller)
			// between when this hcp was read and when reconcileValidIDPConfigurationCondition runs.
			storedGeneration: 2,
			wantErr:          true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			stored := tc.hcp.DeepCopy()
			if tc.storedGeneration != 0 {
				stored.Generation = tc.storedGeneration
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(stored).
				WithStatusSubresource(&hyperv1.HostedControlPlane{}).
				Build()

			r := &HostedControlPlaneReconciler{
				Client: fakeClient,
			}

			ctx := t.Context()
			err := r.reconcileValidIDPConfigurationCondition(ctx, tc.hcp, testutil.FakeImageProvider(), "oauth.example.com", 443)

			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				updated := &hyperv1.HostedControlPlane{}
				g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(tc.hcp), updated)).To(Succeed())
				g.Expect(meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.ValidIDPConfiguration))).To(BeNil(),
					"condition should not be patched when generation changed underneath us")
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			updated := &hyperv1.HostedControlPlane{}
			g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(tc.hcp), updated)).To(Succeed())
			cond := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.ValidIDPConfiguration))
			g.Expect(cond).ToNot(BeNil())
			g.Expect(cond.Status).To(Equal(tc.wantCondStatus))
			g.Expect(cond.Reason).To(Equal(tc.wantCondReason))
		})
	}
}

func TestReconcileDefaultSecurityGroup_GenerationConflict(t *testing.T) {
	g := NewWithT(t)
	mockCtrl := gomock.NewController(t)
	mockEC2 := awsapi.NewMockEC2API(mockCtrl)
	mockEC2.EXPECT().DescribeVpcs(gomock.Any(), gomock.Any()).Return(&ec2.DescribeVpcsOutput{
		Vpcs: []ec2types.Vpc{{VpcId: aws.String("vpc-123")}},
	}, nil)
	mockEC2.EXPECT().DescribeSecurityGroups(gomock.Any(), gomock.Any()).Return(&ec2.DescribeSecurityGroupsOutput{
		SecurityGroups: []ec2types.SecurityGroup{{
			GroupId: aws.String("sg-existing"),
			OwnerId: aws.String("123456789012"),
			Tags: []ec2types.Tag{
				{Key: aws.String("Name"), Value: aws.String("test-infra-default-sg")},
			},
		}},
	}, nil)
	mockEC2.EXPECT().AuthorizeSecurityGroupIngress(gomock.Any(), gomock.Any()).Return(
		&ec2.AuthorizeSecurityGroupIngressOutput{}, nil)

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-hcp",
			Namespace:  "test-ns",
			Generation: 1,
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra",
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					CloudProviderConfig: &hyperv1.AWSCloudProviderConfig{
						VPC: "vpc-123",
					},
				},
			},
			Networking: hyperv1.ClusterNetworking{
				MachineNetwork: []hyperv1.MachineNetworkEntry{
					{CIDR: *ipnet.MustParseCIDR("10.0.0.0/16")},
				},
			},
		},
		Status: hyperv1.HostedControlPlaneStatus{
			Conditions: []metav1.Condition{
				{Type: string(hyperv1.ValidAWSIdentityProvider), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
			},
		},
	}

	// The object stored in the API server has already moved to a later generation
	// (e.g. a spec update landed) than the in-memory hcp used to compute the AWS
	// security-group result below.
	stored := hcp.DeepCopy()
	stored.Generation = 2

	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(stored).
		WithStatusSubresource(&hyperv1.HostedControlPlane{}).
		Build()

	ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))

	r := &HostedControlPlaneReconciler{
		Client:    fakeClient,
		Log:       ctrl.Log.WithName("test"),
		ec2Client: mockEC2,
	}

	err := r.reconcileDefaultSecurityGroup(ctx, hcp)
	g.Expect(err).To(HaveOccurred(), "stale generation should be rejected rather than patched")

	updated := &hyperv1.HostedControlPlane{}
	g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
	g.Expect(meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.AWSDefaultSecurityGroupCreated))).To(BeNil(),
		"condition should not be patched when generation changed underneath us")
	g.Expect(updated.Status.Platform).To(BeNil(),
		"platform status should not be patched when generation changed underneath us")
}

func TestKASHealthCheckURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		ingressPoint string
		port         int
		wantURL      string
	}{
		{
			name:         "When the ingress point is raw IPv6, it should bracket the address",
			ingressPoint: "2001:db8::1",
			port:         6443,
			wantURL:      "https://[2001:db8::1]:6443/healthz?verbose",
		},
		{
			name:         "When the ingress point is IPv4, it should preserve the address",
			ingressPoint: "192.0.2.1",
			port:         6443,
			wantURL:      "https://192.0.2.1:6443/healthz?verbose",
		},
		{
			name:         "When the ingress point is DNS, it should preserve the hostname",
			ingressPoint: "api.example.test",
			port:         6443,
			wantURL:      "https://api.example.test:6443/healthz?verbose",
		},
		{
			name:         "When the port is different, it should preserve the selected port",
			ingressPoint: "2001:db8::1",
			port:         443,
			wantURL:      "https://[2001:db8::1]:443/healthz?verbose",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			endpoint := kasHealthCheckURL(test.ingressPoint, test.port)
			g.Expect(endpoint).To(Equal(test.wantURL), "health URL for host %q and port %d", test.ingressPoint, test.port)
		})
	}
	g := NewWithT(t)
	_, err := http.NewRequestWithContext(t.Context(), http.MethodGet, kasHealthCheckURL("2001:db8::1", 6443), nil)
	g.Expect(err).ToNot(HaveOccurred(), "raw IPv6 health URL must create an HTTP request")
}

func TestReconcileGCPWorkerFirewallRules(t *testing.T) {
	t.Run("When the platform is not GCP, it should be a no-op and set no condition", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns", Generation: 1},
			Spec: hyperv1.HostedControlPlaneSpec{
				InfraID:  "test-infra",
				Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSPlatformSpec{}},
			},
		}
		fakeClient := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(hcp).
			WithStatusSubresource(&hyperv1.HostedControlPlane{}).
			Build()
		ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))
		g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())

		r := &HostedControlPlaneReconciler{Client: fakeClient, Log: ctrl.Log.WithName("test")}
		g.Expect(r.reconcileGCPWorkerFirewallRules(ctx, hcp)).To(Succeed())

		updated := &hyperv1.HostedControlPlane{}
		g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
		g.Expect(meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.GCPFirewallRulesReady))).To(BeNil())
	})

	t.Run("When WIF credentials are unavailable, it should degrade gracefully without an aggregate error", func(t *testing.T) {
		g := NewWithT(t)
		// Ensure no WIF credentials are visible to the manager in this env.
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns", Generation: 1},
			Spec: hyperv1.HostedControlPlaneSpec{
				InfraID: "test-infra",
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP: &hyperv1.GCPPlatformSpec{
						Project: "my-project-123",
						Region:  "us-central1",
						NetworkConfig: hyperv1.GCPNetworkConfig{
							Network: hyperv1.GCPResourceReference{Name: "test-infra-network"},
						},
					},
				},
				Networking: hyperv1.ClusterNetworking{NetworkType: hyperv1.OVNKubernetes},
			},
		}
		fakeClient := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(hcp).
			WithStatusSubresource(&hyperv1.HostedControlPlane{}).
			Build()
		ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))
		g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())

		r := &HostedControlPlaneReconciler{Client: fakeClient, Log: ctrl.Log.WithName("test")}
		// No aggregate error: the reconcile must not be wedged.
		g.Expect(r.reconcileGCPWorkerFirewallRules(ctx, hcp)).To(Succeed())

		updated := &hyperv1.HostedControlPlane{}
		g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
		cond := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.GCPFirewallRulesReady))
		g.Expect(cond).ToNot(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(hyperv1.GCPFirewallWaitingForCredentials))
		g.Expect(cond.ObservedGeneration).To(Equal(int64(1)))
	})
}

func TestGCPFirewallSkipOnWIFUnavailableReason(t *testing.T) {
	t.Run("When the provisioned marker was never persisted, it should return a non-empty reason", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{}

		g.Expect(gcpFirewallSkipOnWIFUnavailableReason(hcp)).ToNot(BeEmpty())
	})

	t.Run("When the provisioned marker is set, it should return an empty reason so the finalizer is retained", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation: "true"},
			},
		}

		g.Expect(gcpFirewallSkipOnWIFUnavailableReason(hcp)).To(BeEmpty())
	})

	t.Run("When a stale status condition exists but the provisioned marker is absent, it should still skip (status is not durable evidence)", func(t *testing.T) {
		g := NewWithT(t)
		// A prior converged condition does not prove a rule currently exists: the
		// marker is the only durable, pre-mutation evidence. Marker absent => skip.
		hcp := &hyperv1.HostedControlPlane{
			Status: hyperv1.HostedControlPlaneStatus{
				Conditions: []metav1.Condition{{
					Type:   string(hyperv1.GCPFirewallRulesReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				}},
			},
		}

		g.Expect(gcpFirewallSkipOnWIFUnavailableReason(hcp)).ToNot(BeEmpty())
	})

	t.Run("When the manual skip annotation is set, it should return a non-empty reason even with the provisioned marker set", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					hyperv1.GCPFirewallSkipDeletionAnnotation:              "true",
					hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation: "true",
				},
			},
		}

		g.Expect(gcpFirewallSkipOnWIFUnavailableReason(hcp)).ToNot(BeEmpty())
	})
}

func TestMarkGCPFirewallProvisioned(t *testing.T) {
	newHCP := func(annotations map[string]string) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "hcp",
				Namespace:   "ns",
				Annotations: annotations,
			},
		}
	}

	t.Run("When the marker is absent, it persists the annotation", func(t *testing.T) {
		g := NewWithT(t)
		hcp := newHCP(nil)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).Build()
		r := &HostedControlPlaneReconciler{Client: c}

		g.Expect(r.markGCPFirewallProvisioningAttempted(t.Context(), hcp)).To(Succeed())
		g.Expect(hcp.Annotations).To(HaveKeyWithValue(hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation, "true"))

		persisted := &hyperv1.HostedControlPlane{}
		g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(hcp), persisted)).To(Succeed())
		g.Expect(persisted.Annotations).To(HaveKeyWithValue(hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation, "true"))
	})

	t.Run("When the marker is already set, it is a no-op", func(t *testing.T) {
		g := NewWithT(t)
		hcp := newHCP(map[string]string{hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation: "true"})
		// No client is needed since no patch should be issued; a nil client would
		// panic if the function tried to patch.
		r := &HostedControlPlaneReconciler{}

		g.Expect(r.markGCPFirewallProvisioningAttempted(t.Context(), hcp)).To(Succeed())
	})
}

func TestHealthCheckKASEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		handler   http.HandlerFunc
		cancelCtx bool
		wantErr   bool
		errSubstr string
	}{
		{
			name: "When endpoint returns 200 OK, it should succeed",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			},
		},
		{
			name: "When endpoint returns 503, it should return an unhealthy error with status code",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			wantErr:   true,
			errSubstr: "is not healthy (status 503)",
		},
		{
			name: "When endpoint returns 503 with failing checks, it should include check names",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprintln(w, "[+]ping ok")
				fmt.Fprintln(w, "[-]etcd failed: reason withheld")
				fmt.Fprintln(w, "[-]kms-provider-0 failed: reason withheld")
				fmt.Fprintln(w, "healthz check failed")
			},
			wantErr:   true,
			errSubstr: "failing health checks: etcd, kms-provider-0",
		},
		{
			name: "When context is canceled, it should return an error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			},
			cancelCtx: true,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			requests := make(chan *http.Request, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r
				tt.handler(w, r)
			}))
			defer server.Close()

			host, portStr, err := net.SplitHostPort(server.Listener.Addr().String())
			g.Expect(err).ToNot(HaveOccurred())
			port, err := strconv.Atoi(portStr)
			g.Expect(err).ToNot(HaveOccurred())

			ctx := t.Context()
			if tt.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			err = healthCheckKASEndpoint(ctx, host, port, nil)
			if !tt.cancelCtx {
				var request *http.Request
				g.Expect(requests).To(Receive(&request), "health handler must receive a request")
				g.Expect(request.Method).To(Equal(http.MethodGet), "health request must use GET")
				g.Expect(request.Host).To(Equal(server.Listener.Addr().String()), "health request must retain the selected authority")
				g.Expect(request.URL.Path).To(Equal("/healthz"), "health request must use the health endpoint")
				g.Expect(request.URL.RawQuery).To(Equal("verbose"), "health request must ask for failed-check details")
			}
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
				if tt.errSubstr != "" {
					g.Expect(err.Error()).To(ContainSubstring(tt.errSubstr))
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
		})
	}

	t.Run("When the ingress point contains invalid characters, it should return a request creation error", func(t *testing.T) {
		g := NewWithT(t)
		err := healthCheckKASEndpoint(t.Context(), "host\x7f", 443, nil)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("invalid control character"))
	})
}

// TestRouterComponentComesAfterRouteCreatingComponents verifies that the router
// component is registered after all components that create Route objects.
// The router's adaptConfig reads existing Routes to generate the HAProxy config;
// if a route-creating component (e.g. ignition-server) is registered after the
// router, the route won't exist during the first reconcile and the HAProxy config
// will be missing that backend. See OCPBUGS-98213.
func TestRouterComponentComesAfterRouteCreatingComponents(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
	mockedProvider.EXPECT().GetRegistryOverrides().Return(map[string]string{}).AnyTimes()
	mockedProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(map[string][]string{}).AnyTimes()

	reconciler := &HostedControlPlaneReconciler{
		ReleaseProvider:               mockedProvider,
		ManagementClusterCapabilities: &fakecapabilities.FakeSupportAllCapabilities{},
	}

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-hcp",
			Namespace: "test-ns",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
			},
			Etcd: hyperv1.EtcdSpec{
				ManagementType: hyperv1.Managed,
			},
			Services: []hyperv1.ServicePublishingStrategyMapping{
				{
					Service: hyperv1.Ignition,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
						Type: hyperv1.Route,
					},
				},
			},
		},
	}

	reconciler.registerComponents(hcp)

	// Build a map of component name -> position in the list.
	positions := make(map[string]int, len(reconciler.components))
	for i, c := range reconciler.components {
		positions[c.Name()] = i
	}

	routerPos, ok := positions[routerv2.ComponentName]
	if !ok {
		t.Fatal("router component not found in registered components")
	}

	// These components create Route objects via their manifest adapters.
	// The router must come after all of them so its HAProxy config includes
	// every route on the first reconcile pass.
	routeCreatingComponents := []string{
		ignitionserverv2.ComponentName,
		metricsproxyv2.ComponentName,
	}
	for _, name := range routeCreatingComponents {
		pos, ok := positions[name]
		if !ok {
			t.Fatalf("route-creating component %q not found in registered components", name)
		}
		if routerPos < pos {
			t.Errorf("router component (position %d) must be registered after %s (position %d) "+
				"so that the HAProxy config includes %s's route on the first reconcile pass",
				routerPos, name, pos, name)
		}
	}
}

const testAzureKeyVaultFQDN = "test-kms-keyvault.vault.azure.net"

func azureKMSHostedControlPlaneForTest() *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: "hcp-namespace", Generation: 1},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{
					Cloud: "AzurePublicCloud",
					AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
						AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
					},
				},
			},
			SecretEncryption: &hyperv1.SecretEncryptionSpec{
				Type: hyperv1.KMS,
				KMS: &hyperv1.KMSSpec{
					Provider: hyperv1.AZURE,
					Azure: &hyperv1.AzureKMSSpec{
						ActiveKey:      hyperv1.AzureKMSKey{KeyVaultName: "test-kms-keyvault", KeyName: "test-key", KeyVersion: "1"},
						KMS:            hyperv1.ManagedIdentity{CredentialsSecretName: "test-kms-creds"},
						KeyVaultAccess: hyperv1.AzureKeyVaultPrivate,
					},
				},
			},
		},
	}
}

func privateRouterObjectsForTest(clusterIP string, port int32, ready bool) (*corev1.Service, *discoveryv1.EndpointSlice) {
	svc := manifests.PrivateRouterService("hcp-namespace")
	svc.Spec.ClusterIP = clusterIP
	svc.Spec.Ports = []corev1.ServicePort{{Name: "https", Port: port, Protocol: corev1.ProtocolTCP}}
	endpointSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svc.Name + "-abcde",
			Namespace: svc.Namespace,
			Labels:    map[string]string{discoveryv1.LabelServiceName: svc.Name},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"10.128.0.10"},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(ready)},
		}},
	}
	return svc, endpointSlice
}

// These tests are deliberately sequential: validation clones DefaultTransport,
// so the local vault's certificate must be trusted there for the duration of a test.
func trustAzureKMSRelayForTest(t *testing.T, roots *x509.CertPool) {
	t.Helper()
	original := http.DefaultTransport
	transport := original.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = original
		transport.CloseIdleConnections()
	})
}

func azureKMSRelayServerForTest(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	key, cert, err := certs.GenerateSelfSignedCertificate(&certs.CertCfg{
		Subject:      pkix.Name{CommonName: testAzureKeyVaultFQDN, OrganizationalUnit: []string{"test"}},
		DNSNames:     []string{testAzureKeyVaultFQDN},
		ExtKeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsages:    x509.KeyUsageDigitalSignature,
		Validity:     time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return server, roots
}

type azureKMSTestCredential func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error)

func (f azureKMSTestCredential) GetToken(ctx context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return f(ctx, options)
}

func TestValidateAzureKMSConfig(t *testing.T) {
	// ARO is selected by each HCP's authentication type, not the environment.
	t.Setenv("MANAGED_SERVICE", "")
	svc, routerEndpoints := privateRouterObjectsForTest("172.30.0.100", 443, true)
	pendingRouterEndpoints := routerEndpoints.DeepCopy()
	pendingRouterEndpoints.Endpoints[0].Conditions.Ready = ptr.To(false)
	pendingService := svc.DeepCopy()
	pendingService.Spec.ClusterIP = ""

	for _, tc := range []struct {
		name            string
		objects         []client.Object
		mutate          func(*hyperv1.HostedControlPlane)
		status          metav1.ConditionStatus
		reason, message string
	}{
		{
			name:   "When Azure KMS is not configured, it should report Unknown",
			mutate: func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.SecretEncryption = nil },
			status: metav1.ConditionUnknown, reason: hyperv1.StatusUnknownReason, message: "Azure KMS is not configured",
		},
		{
			name:   "When the private router Service is missing, it should report Unknown as pending",
			status: metav1.ConditionUnknown, reason: hyperv1.PrivateKeyVaultValidationPendingReason, message: "cannot be validated yet",
		},
		{
			name:    "When the private router has no ClusterIP, it should report Unknown as pending",
			objects: []client.Object{pendingService, routerEndpoints},
			status:  metav1.ConditionUnknown, reason: hyperv1.PrivateKeyVaultValidationPendingReason, message: "no ClusterIP",
		},
		{
			name:    "When the private router has no endpoint slices, it should report Unknown as pending",
			objects: []client.Object{svc},
			status:  metav1.ConditionUnknown, reason: hyperv1.PrivateKeyVaultValidationPendingReason, message: "no ready endpoints",
		},
		{
			name:    "When no router endpoint is ready, it should report Unknown as pending",
			objects: []client.Object{svc, pendingRouterEndpoints},
			status:  metav1.ConditionUnknown, reason: hyperv1.PrivateKeyVaultValidationPendingReason, message: "no ready endpoints",
		},
		{
			name:    "When a router endpoint is ready during rollout, it should attempt credential loading",
			objects: []client.Object{svc, routerEndpoints},
			status:  metav1.ConditionFalse, reason: hyperv1.InvalidAzureCredentialsReason, message: "test credential load failure",
		},
		{
			name: "When the vault is public, it should load credentials without a router",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.SecretEncryption.KMS.Azure.KeyVaultAccess = hyperv1.AzureKeyVaultPublic
			},
			status: metav1.ConditionFalse, reason: hyperv1.InvalidAzureCredentialsReason, message: "test credential load failure",
		},
		{
			name: "When Azure is self-managed, it should leave runtime validation to the KMS provider",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Platform.Azure.AzureAuthenticationConfig.AzureAuthenticationConfigType = hyperv1.AzureAuthenticationTypeWorkloadIdentities
			},
			status: metav1.ConditionTrue, reason: hyperv1.AsExpectedReason, message: "validated at runtime",
		},
		{
			// A cloud with no Key Vault DNS suffix can never validate, so it
			// must not hide behind the pending reason, which the health
			// expectation tolerates for as long as it lasts.
			name:    "When the vault FQDN cannot be resolved, it should report False rather than pending",
			objects: []client.Object{svc, routerEndpoints},
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Platform.Azure.Cloud = "AzureStackCloud"
			},
			status: metav1.ConditionFalse, reason: hyperv1.InvalidAzureCredentialsReason, message: "failed to resolve Key Vault FQDN",
		},
		{
			name:    "When the vault name is not a bare vault name, it should report False rather than pending",
			objects: []client.Object{svc, routerEndpoints},
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVaultName = "redirected.example.com/"
			},
			status: metav1.ConditionFalse, reason: hyperv1.InvalidAzureCredentialsReason, message: "invalid Azure Key Vault name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hcp := azureKMSHostedControlPlaneForTest()
			if tc.mutate != nil {
				tc.mutate(hcp)
			}
			r := &HostedControlPlaneReconciler{
				Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).Build(),
				newAzureKMSCredential: func(context.Context, string, ...dataplane.Option) (azcore.TokenCredential, error) {
					return nil, errors.New("test credential load failure")
				},
			}
			r.validateAzureKMSConfig(t.Context(), hcp)
			g := NewWithT(t)
			condition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAzureKMSConfig))
			g.Expect(condition).ToNot(BeNil())
			g.Expect(condition.Status).To(Equal(tc.status))
			g.Expect(condition.Reason).To(Equal(tc.reason))
			g.Expect(condition.Message).To(ContainSubstring(tc.message))
			g.Expect(condition.ObservedGeneration).To(Equal(hcp.Generation))
		})
	}

	// The public probe builds its URL from the same vault name but never goes
	// through the relay, so it needs its own check that a name carrying a URL
	// delimiter cannot move the host. It fails after the credential loads, so
	// this cannot share the table above, where loading always fails.
	t.Run("When a public vault name is not a bare vault name, it should report False", func(t *testing.T) {
		g := NewWithT(t)
		hcp := azureKMSHostedControlPlaneForTest()
		hcp.Spec.SecretEncryption.KMS.Azure.KeyVaultAccess = hyperv1.AzureKeyVaultPublic
		hcp.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVaultName = "redirected.example.com/"
		r := &HostedControlPlaneReconciler{
			Client: fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
			newAzureKMSCredential: func(context.Context, string, ...dataplane.Option) (azcore.TokenCredential, error) {
				return azureKMSTestCredential(func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
					return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
				}), nil
			},
		}
		r.validateAzureKMSConfig(t.Context(), hcp)
		condition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAzureKMSConfig))
		g.Expect(condition).ToNot(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(condition.Reason).To(Equal(hyperv1.InvalidAzureCredentialsReason))
		g.Expect(condition.Message).To(ContainSubstring("invalid Azure Key Vault name"))
	})

	for _, tc := range []struct {
		name         string
		responseCode int
		stall        bool
	}{
		{name: "When credentials are first loaded, it should authenticate immediately and reuse them on the next probe", responseCode: http.StatusOK},
		{name: "When the vault denies access, it should report False and recover after access is restored", responseCode: http.StatusForbidden},
		{name: "When the key is missing, it should report False and recover after the key is restored", responseCode: http.StatusNotFound},
		{name: "When the vault stops responding, it should honor the caller deadline", stall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var responseCode atomic.Int32
			responseCode.Store(int32(tc.responseCode))
			// Closed once the stalling handler has the authenticated encrypt
			// request in hand. Canceling on this signal rather than on a fixed
			// timer keeps the test from racing TLS setup and the SDK's
			// challenge round trip, which would either cancel before GetToken
			// or cancel before the request lands and never exercise the stall.
			reachedStall := make(chan struct{})
			var reachedStallOnce sync.Once
			server, roots := azureKMSRelayServerForTest(t, func(w http.ResponseWriter, req *http.Request) {
				if req.TLS.ServerName != testAzureKeyVaultFQDN || req.Host != testAzureKeyVaultFQDN {
					t.Errorf("vault hostname changed: SNI=%q Host=%q", req.TLS.ServerName, req.Host)
				}
				if req.Header.Get("Authorization") == "" {
					w.Header().Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/00000000-0000-0000-0000-000000000000" resource="https://vault.azure.net"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if req.Header.Get("Authorization") != "Bearer test-token" {
					t.Errorf("unexpected authorization header")
				}
				if req.Method != http.MethodPost || req.URL.Path != "/keys/test-key/1/encrypt" {
					t.Errorf("unexpected encryption request: %s %s", req.Method, req.URL.Path)
				}
				var input map[string]interface{}
				if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
					t.Errorf("failed to decode encryption request: %v", err)
				}
				if input["alg"] != "RSA-OAEP-256" || input["value"] != "dGV4dA" {
					t.Errorf("unexpected encryption input: %v", input)
				}
				if tc.stall {
					reachedStallOnce.Do(func() { close(reachedStall) })
					<-req.Context().Done()
					return
				}
				body := `{"value":"b2s"}`
				if responseCode.Load() != http.StatusOK {
					body = `{"error":{"code":"TestFailure","message":"test vault failure"}}`
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(int(responseCode.Load()))
				if _, err := fmt.Fprint(w, body); err != nil {
					t.Errorf("failed to write the simulated vault response: %v", err)
				}
			})
			trustAzureKMSRelayForTest(t, roots)
			host, port, err := net.SplitHostPort(server.Listener.Addr().String())
			g.Expect(err).ToNot(HaveOccurred())
			portNumber, err := strconv.Atoi(port)
			g.Expect(err).ToNot(HaveOccurred())
			svc, routerEndpoints := privateRouterObjectsForTest(host, int32(portNumber), true)
			hcp := azureKMSHostedControlPlaneForTest()
			ctx := t.Context()
			if tc.stall {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				go func() {
					select {
					case <-reachedStall:
					// Watchdog. This has to beat the probe's own deadline,
					// otherwise azureKMSValidationTimeout is what ends the
					// test and a request that never arrives is reported as a
					// probe timeout rather than as a missing request.
					case <-time.After(azureKMSValidationTimeout / 2):
					}
					cancel()
				}()
			}
			var loadCount, tokenCount int
			r := &HostedControlPlaneReconciler{
				Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(svc, routerEndpoints).Build(),
				newAzureKMSCredential: func(credentialCtx context.Context, path string, _ ...dataplane.Option) (azcore.TokenCredential, error) {
					loadCount++
					g.Expect(credentialCtx).To(Equal(ctx), "credential refresh must not use the short-lived probe context")
					g.Expect(path).To(Equal("/mnt/kms/test-kms-creds"))
					return azureKMSTestCredential(func(probeCtx context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
						tokenCount++
						deadline, ok := probeCtx.Deadline()
						g.Expect(ok).To(BeTrue(), "the probe must have an overall deadline")
						g.Expect(time.Until(deadline)).To(BeNumerically("<=", azureKMSValidationTimeout))
						g.Expect(options.Scopes).To(ContainElement("https://vault.azure.net/.default"))
						return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
					}), nil
				},
			}
			r.validateAzureKMSConfig(ctx, hcp)
			condition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAzureKMSConfig))
			g.Expect(condition).ToNot(BeNil())
			g.Expect(condition.ObservedGeneration).To(Equal(hcp.Generation))
			if tc.responseCode == http.StatusOK {
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			} else {
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(hyperv1.AzureErrorReason))
				if tc.stall {
					g.Expect(reachedStall).To(BeClosed(), "the probe must have reached the stalling handler")
					g.Expect(condition.Message).To(ContainSubstring("context canceled"))
				} else {
					g.Expect(condition.Message).To(ContainSubstring(strconv.Itoa(tc.responseCode)))
				}
			}
			g.Expect(loadCount).To(Equal(1))
			g.Expect(tokenCount).To(Equal(1), "the first probe must use the newly loaded credential")
			if !tc.stall {
				g.Expect(ctx.Err()).ToNot(HaveOccurred(), "finishing a probe must not cancel credential refresh")
				responseCode.Store(http.StatusOK)
				r.validateAzureKMSConfig(ctx, hcp)
				g.Expect(meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAzureKMSConfig)).Status).To(Equal(metav1.ConditionTrue))
				g.Expect(loadCount).To(Equal(1), "subsequent probes must reuse the cached credential")
				g.Expect(tokenCount).To(Equal(2), "every reconcile must probe the vault again")

				condition = meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAzureKMSConfig))
				g.Expect(condition.ObservedGeneration).To(Equal(hcp.Generation))
			}
		})
	}
}

// Compile-time assertion that fakeVersionImageMetadataProvider satisfies the interface.
var _ imageregistry.ImageMetadataProvider = &fakeVersionImageMetadataProvider{}

// Compile-time assertion for clock interface used by tests.
var _ clock.Clock = &testingclock.FakeClock{}

func TestHealthCheckKASEndpointMetrics(t *testing.T) {
	t.Run("When KAS endpoint returns 200, it should set available to 1 and record duration", func(t *testing.T) {
		g := NewGomegaWithT(t)

		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		m := newTestKASHealthMetrics(t)
		host, port := parseHostPort(t, server)

		err := healthCheckKASEndpoint(t.Context(), host, port, m)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(prometheustestutil.ToFloat64(m.Available)).To(Equal(float64(1)))
		g.Expect(prometheustestutil.CollectAndCount(m.RequestDuration)).To(Equal(1))
	})

	t.Run("When KAS endpoint returns 503, it should set available to 0", func(t *testing.T) {
		g := NewGomegaWithT(t)

		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()

		m := newTestKASHealthMetrics(t)
		host, port := parseHostPort(t, server)

		err := healthCheckKASEndpoint(t.Context(), host, port, m)
		g.Expect(err).To(HaveOccurred())
		g.Expect(prometheustestutil.ToFloat64(m.Available)).To(Equal(float64(0)))
		g.Expect(prometheustestutil.CollectAndCount(m.RequestDuration)).To(Equal(1))
	})

	t.Run("When KAS endpoint is unreachable, it should set available to 0", func(t *testing.T) {
		g := NewGomegaWithT(t)

		m := newTestKASHealthMetrics(t)

		err := healthCheckKASEndpoint(t.Context(), "192.0.2.1", 1, m)
		g.Expect(err).To(HaveOccurred())
		g.Expect(prometheustestutil.ToFloat64(m.Available)).To(Equal(float64(0)))
		g.Expect(prometheustestutil.CollectAndCount(m.RequestDuration)).To(Equal(1))
	})

	t.Run("When metrics is nil, it should not panic", func(t *testing.T) {
		g := NewGomegaWithT(t)

		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		host, port := parseHostPort(t, server)
		err := healthCheckKASEndpoint(t.Context(), host, port, nil)
		g.Expect(err).NotTo(HaveOccurred())
	})
}

func newTestKASHealthMetrics(t *testing.T) *kas.KASHealthMetrics {
	t.Helper()
	return kas.NewKASHealthMetrics(prometheus.NewRegistry())
}

func parseHostPort(t *testing.T, server *httptest.Server) (string, int) {
	t.Helper()
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("failed to parse server URL: %v", err)
	}
	host := u.Hostname()
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("failed to parse port: %v", err)
	}
	return host, port
}

// kmsAPIError returns a smithy API error matching AWS KMS error conventions.
func kmsAPIError(code, message string) error {
	return &smithy.GenericAPIError{Code: code, Message: message}
}

func TestValidateAWSKMSConfig(t *testing.T) {
	baseHCP := func() *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "hcp",
				Namespace:  "hcp-namespace",
				Generation: 1,
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
				},
				SecretEncryption: &hyperv1.SecretEncryptionSpec{
					Type: hyperv1.KMS,
					KMS: &hyperv1.KMSSpec{
						Provider: hyperv1.AWS,
						AWS: &hyperv1.AWSKMSSpec{
							Region: "us-east-1",
							ActiveKey: hyperv1.AWSKMSKeyEntry{
								ARN: "arn:aws:kms:us-east-1:123456789:key/test-key-id",
							},
							Auth: hyperv1.AWSKMSAuthSpec{
								AWSKMSRoleARN: "arn:aws:iam::123456789:role/kms-role",
							},
						},
					},
				},
			},
		}
	}

	awsSession := aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
	}

	tests := []struct {
		name              string
		hcp               *hyperv1.HostedControlPlane
		nilAWSSession     bool
		getGuestToken     func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error)
		kmsEncryptResult  func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error)
		assumeRoleResult  func(ctx context.Context, cfg *aws.Config, roleSessionName, roleArn, token string) (*aws.Credentials, error)
		expectedStatus    metav1.ConditionStatus
		expectedReason    string
		expectMsgContains string
		conditionExpected bool
	}{
		{
			name: "When KMS is not configured, it should set condition Unknown",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: "ns", Generation: 1},
				Spec:       hyperv1.HostedControlPlaneSpec{},
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionUnknown,
			expectedReason:    hyperv1.StatusUnknownReason,
			expectMsgContains: "AWS KMS is not configured",
		},
		{
			name: "When KMS region is empty, it should set condition False",
			hcp: func() *hyperv1.HostedControlPlane {
				hcp := baseHCP()
				hcp.Spec.SecretEncryption.KMS.AWS.Region = ""
				return hcp
			}(),
			conditionExpected: true,
			expectedStatus:    metav1.ConditionFalse,
			expectedReason:    hyperv1.InvalidConfigurationReason,
			expectMsgContains: "AWS KMS region is not configured",
		},
		{
			name: "When guest cluster is unavailable and KMS key is not found, it should report NotFoundException",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: EOF")
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return nil, kmsAPIError("NotFoundException", "key not found")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionFalse,
			expectedReason:    hyperv1.AWSErrorReason,
			expectMsgContains: "NotFoundException",
		},
		{
			name: "When guest cluster is unavailable and KMS key is disabled, it should report DisabledException",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: x509: certificate signed by unknown authority")
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return nil, kmsAPIError("DisabledException", "key is disabled")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionFalse,
			expectedReason:    hyperv1.AWSErrorReason,
			expectMsgContains: "DisabledException",
		},
		{
			name: "When guest cluster is unavailable and KMS key is pending deletion, it should report KeyUnavailableException",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: EOF")
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return nil, kmsAPIError("KeyUnavailableException", "key pending deletion")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionFalse,
			expectedReason:    hyperv1.AWSErrorReason,
			expectMsgContains: "KeyUnavailableException",
		},
		{
			name: "When guest cluster is unavailable and KMS key is in invalid state, it should report KMSInvalidStateException",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: EOF")
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return nil, kmsAPIError("KMSInvalidStateException", "key in invalid state")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionFalse,
			expectedReason:    hyperv1.AWSErrorReason,
			expectMsgContains: "KMSInvalidStateException",
		},
		{
			name: "When guest cluster is unavailable and CPO lacks direct KMS access, it should report Unknown with informative message",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: EOF")
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return nil, kmsAPIError("AccessDeniedException", "access denied")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionUnknown,
			expectedReason:    hyperv1.StatusUnknownReason,
			expectMsgContains: "guest cluster API is unavailable",
		},
		{
			name: "When guest cluster is unavailable but KMS key is accessible directly, it should report Unknown about incomplete validation",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: EOF")
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return &kms.EncryptOutput{}, nil
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionUnknown,
			expectedReason:    hyperv1.StatusUnknownReason,
			expectMsgContains: "KMS key is accessible",
		},
		{
			name: "When full chain succeeds, it should report True",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "test-token", nil
			},
			assumeRoleResult: func(ctx context.Context, cfg *aws.Config, roleSessionName, roleArn, token string) (*aws.Credentials, error) {
				creds := aws.Credentials{
					AccessKeyID:     "ASSUMED_AKID",
					SecretAccessKey: "ASSUMED_SECRET",
					SessionToken:    "ASSUMED_TOKEN",
				}
				return &creds, nil
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return &kms.EncryptOutput{}, nil
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionTrue,
			expectedReason:    hyperv1.AsExpectedReason,
			expectMsgContains: hyperv1.AllIsWellMessage,
		},
		{
			name: "When role assumption fails, it should report False with InvalidIAMRole",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "test-token", nil
			},
			assumeRoleResult: func(ctx context.Context, cfg *aws.Config, roleSessionName, roleArn, token string) (*aws.Credentials, error) {
				return nil, kmsAPIError("AccessDeniedException", "cannot assume role")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionFalse,
			expectedReason:    hyperv1.InvalidIAMRoleReason,
			expectMsgContains: "failed to assume role web identity",
		},
		{
			name: "When full chain encrypt fails, it should report False with AWSError",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "test-token", nil
			},
			assumeRoleResult: func(ctx context.Context, cfg *aws.Config, roleSessionName, roleArn, token string) (*aws.Credentials, error) {
				creds := aws.Credentials{
					AccessKeyID:     "ASSUMED_AKID",
					SecretAccessKey: "ASSUMED_SECRET",
					SessionToken:    "ASSUMED_TOKEN",
				}
				return &creds, nil
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return nil, kmsAPIError("AccessDeniedException", "no kms:Encrypt permission")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionFalse,
			expectedReason:    hyperv1.AWSErrorReason,
			expectMsgContains: "failed to encrypt data using KMS",
		},
		{
			name: "When guest cluster is unavailable and KMS key has wrong usage type, it should report InvalidKeyUsageException",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: EOF")
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return nil, kmsAPIError("InvalidKeyUsageException", "key usage is SIGN_VERIFY")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionFalse,
			expectedReason:    hyperv1.AWSErrorReason,
			expectMsgContains: "InvalidKeyUsageException",
		},
		{
			name: "When guest cluster is unavailable and KMS returns unexpected error, it should report Unknown",
			hcp:  baseHCP(),
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: EOF")
			},
			kmsEncryptResult: func(ctx context.Context, params *kms.EncryptInput, optFns ...func(*kms.Options)) (*kms.EncryptOutput, error) {
				return nil, kmsAPIError("ThrottlingException", "rate exceeded")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionUnknown,
			expectedReason:    hyperv1.StatusUnknownReason,
			expectMsgContains: "ThrottlingException",
		},
		{
			name:          "When guest cluster is unavailable and AWS session is nil, it should report Unknown",
			hcp:           baseHCP(),
			nilAWSSession: true,
			getGuestToken: func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
				return "", fmt.Errorf("failed to create guest client: EOF")
			},
			conditionExpected: true,
			expectedStatus:    metav1.ConditionUnknown,
			expectedReason:    hyperv1.StatusUnknownReason,
			expectMsgContains: "no AWS session is configured",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))

			mockCtrl := gomock.NewController(t)
			mockKMS := awsapi.NewMockKMSAPI(mockCtrl)

			if tc.kmsEncryptResult != nil {
				mockKMS.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(tc.kmsEncryptResult).AnyTimes()
			}

			var sessionPtr *aws.Config
			if !tc.nilAWSSession {
				sessionPtr = &awsSession
			}

			r := &HostedControlPlaneReconciler{
				awsSession: sessionPtr,
				newKMSClient: func(cfg aws.Config, optFns ...func(*kms.Options)) awsapi.KMSAPI {
					return mockKMS
				},
			}

			if tc.getGuestToken != nil {
				r.getGuestToken = tc.getGuestToken
			}
			if tc.assumeRoleResult != nil {
				r.assumeRoleWithWebIdentity = tc.assumeRoleResult
			}

			r.validateAWSKMSConfig(ctx, tc.hcp)

			cond := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.ValidAWSKMSConfig))
			if tc.conditionExpected {
				g.Expect(cond).ToNot(BeNil(), "ValidAWSKMSConfig condition should be set")
				g.Expect(cond.Status).To(Equal(tc.expectedStatus), "condition status mismatch")
				if tc.expectedReason != "" {
					g.Expect(cond.Reason).To(Equal(tc.expectedReason), "condition reason mismatch")
				}
				if tc.expectMsgContains != "" {
					g.Expect(cond.Message).To(ContainSubstring(tc.expectMsgContains), "condition message should contain expected substring")
				}
			} else {
				g.Expect(cond).To(BeNil(), "ValidAWSKMSConfig condition should not be set")
			}
		})
	}
}

//go:embed testdata/named-cert-cas/root-ca.pem
var testNamedCertRootCAPEM []byte

//go:embed testdata/named-cert-cas/leaf.pem
var testNamedCertLeafPEM []byte

//go:embed testdata/named-cert-cas/chain.pem
var testNamedCertChainPEM []byte

//go:embed testdata/named-cert-cas/leaf-intermediate-chain.pem
var testNamedCertLeafIntermediateChainPEM []byte

func TestGetNamedCertificateCAs(t *testing.T) {
	rootCAPEM := testNamedCertRootCAPEM
	leafPEM := testNamedCertLeafPEM
	chainPEM := testNamedCertChainPEM

	const namespace = "test-ns"

	tests := []struct {
		name        string
		hcp         *hyperv1.HostedControlPlane
		objects     []client.Object
		expectErr   bool
		expectCount int
	}{
		{
			name: "When configuration is nil, it should return nil",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hcp"},
			},
			expectCount: 0,
		},
		{
			name: "When named cert has empty ServingCertificate name, it should skip it",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hcp"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							ServingCerts: configv1.APIServerServingCerts{
								NamedCertificates: []configv1.APIServerNamedServingCert{
									{ServingCertificate: configv1.SecretNameReference{Name: ""}},
								},
							},
						},
					},
				},
			},
			expectCount: 0,
		},
		{
			name: "When named cert Secret does not exist, it should return an error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hcp"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							ServingCerts: configv1.APIServerServingCerts{
								NamedCertificates: []configv1.APIServerNamedServingCert{
									{ServingCertificate: configv1.SecretNameReference{Name: "missing-secret"}},
								},
							},
						},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "When tls.crt contains a CA chain, it should extract the CA certificates",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hcp"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							ServingCerts: configv1.APIServerServingCerts{
								NamedCertificates: []configv1.APIServerNamedServingCert{
									{ServingCertificate: configv1.SecretNameReference{Name: "chain-cert"}},
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "chain-cert"},
					Data: map[string][]byte{
						corev1.TLSCertKey: chainPEM,
					},
				},
			},
			expectCount: 1,
		},
		{
			name: "When tls.crt has only a leaf and ca.crt is present, it should fall back to ca.crt",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hcp"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							ServingCerts: configv1.APIServerServingCerts{
								NamedCertificates: []configv1.APIServerNamedServingCert{
									{ServingCertificate: configv1.SecretNameReference{Name: "leaf-only-cert"}},
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "leaf-only-cert"},
					Data: map[string][]byte{
						corev1.TLSCertKey:        leafPEM,
						certs.CASignerCertMapKey: rootCAPEM,
					},
				},
			},
			expectCount: 1,
		},
		{
			name: "When tls.crt has only a leaf and no ca.crt, it should return empty and log a warning",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hcp"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							ServingCerts: configv1.APIServerServingCerts{
								NamedCertificates: []configv1.APIServerNamedServingCert{
									{ServingCertificate: configv1.SecretNameReference{Name: "no-ca-cert"}},
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "no-ca-cert"},
					Data: map[string][]byte{
						corev1.TLSCertKey: leafPEM,
					},
				},
			},
			expectCount: 0,
		},
		{
			name: "When tls.crt has leaf and intermediate and ca.crt has the root, it should include both CAs",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hcp"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							ServingCerts: configv1.APIServerServingCerts{
								NamedCertificates: []configv1.APIServerNamedServingCert{
									{ServingCertificate: configv1.SecretNameReference{Name: "split-chain-cert"}},
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "split-chain-cert"},
					Data: map[string][]byte{
						corev1.TLSCertKey:        testNamedCertLeafIntermediateChainPEM,
						certs.CASignerCertMapKey: rootCAPEM,
					},
				},
			},
			expectCount: 1,
		},
		{
			name: "When multiple named certs are configured, it should extract CAs from all of them",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hcp"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							ServingCerts: configv1.APIServerServingCerts{
								NamedCertificates: []configv1.APIServerNamedServingCert{
									{ServingCertificate: configv1.SecretNameReference{Name: "cert-a"}},
									{ServingCertificate: configv1.SecretNameReference{Name: "cert-b"}},
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "cert-a"},
					Data: map[string][]byte{
						corev1.TLSCertKey: chainPEM,
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "cert-b"},
					Data: map[string][]byte{
						corev1.TLSCertKey:        leafPEM,
						certs.CASignerCertMapKey: rootCAPEM,
					},
				},
			},
			expectCount: 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			fakeClient := fake.NewClientBuilder().WithObjects(tc.objects...).Build()
			r := &HostedControlPlaneReconciler{
				Client: fakeClient,
				Log:    ctrl.LoggerFrom(t.Context()),
			}

			result, err := r.getNamedCertificateCAs(t.Context(), tc.hcp)
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(HaveLen(tc.expectCount))
			for _, s := range result {
				g.Expect(s.Data).To(HaveKey(certs.CASignerCertMapKey))
				g.Expect(s.Data[certs.CASignerCertMapKey]).NotTo(BeEmpty())
			}
		})
	}
}

func TestEnsureMultiShardBackupCapabilityLabel(t *testing.T) {
	t.Parallel()

	newHCP := func() *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-hcp",
				Namespace: "test-ns",
			},
		}
	}

	t.Run("When the capability label is absent it should be set on the HCP", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		hcp := newHCP()
		r := &HostedControlPlaneReconciler{
			Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).Build(),
		}
		ctx := context.Background()

		g.Expect(r.ensureMultiShardBackupCapabilityLabel(ctx, hcp)).To(Succeed())

		updated := &hyperv1.HostedControlPlane{}
		g.Expect(r.Client.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
		g.Expect(updated.Labels[hyperv1.MultiShardEtcdBackupCapabilityLabel]).To(Equal("true"))
	})

	t.Run("When the capability label is already set it should be a no-op", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		hcp := newHCP()
		hcp.Labels = map[string]string{
			hyperv1.MultiShardEtcdBackupCapabilityLabel: "true",
			"unrelated": "kept",
		}
		r := &HostedControlPlaneReconciler{
			Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).Build(),
		}
		ctx := context.Background()

		g.Expect(r.ensureMultiShardBackupCapabilityLabel(ctx, hcp)).To(Succeed())

		updated := &hyperv1.HostedControlPlane{}
		g.Expect(r.Client.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
		g.Expect(updated.Labels).To(HaveKeyWithValue("unrelated", "kept"))
		g.Expect(updated.Labels[hyperv1.MultiShardEtcdBackupCapabilityLabel]).To(Equal("true"))
	})
}
