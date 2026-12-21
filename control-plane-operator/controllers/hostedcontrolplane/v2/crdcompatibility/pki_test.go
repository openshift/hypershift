package crdcompatibility

import (
	"context"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/pki"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/upsert"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stretchr/testify/require"
)

func TestReconcileServingPKI(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: "hcp", UID: "hcp"}}
	signer := manifests.RootCASecret(hcp.Namespace)
	require.NoError(t, pki.ReconcileRootCA(signer, config.OwnerRefFrom(hcp)))
	cp := component.ControlPlaneContext{Context: t.Context(), HCP: hcp, Client: fake.NewClientBuilder().WithObjects(signer).Build(), ApplyProvider: upsert.NewApplyProvider(false)}
	lists := 0
	guest := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists++
			return c.List(ctx, list, opts...)
		},
	}).Build()
	require.NoError(t, reconcileServingPKI(cp, guest))
	require.Zero(t, lists)
	require.NoError(t, reconcileServingPKI(cp, guest))
	require.Zero(t, lists, "normal renewal does not read guest registrations")
	getLeaf := func() []byte {
		leaf := &corev1.Secret{}
		require.NoError(t, cp.Client.Get(cp, client.ObjectKey{Namespace: hcp.Namespace, Name: servingSecret}, leaf))
		return leaf.Data[corev1.TLSCertKey]
	}
	original := getLeaf()
	signer.Data = nil
	require.NoError(t, pki.ReconcileRootCA(signer, config.OwnerRefFrom(hcp)))
	require.NoError(t, cp.Client.Update(cp, signer))
	require.NoError(t, reconcileServingPKI(cp, guest))
	require.Equal(t, original, getLeaf(), "do not rotate leaf until guest registrations trust the new CA")
	trust := &corev1.ConfigMap{}
	require.NoError(t, cp.Client.Get(cp, client.ObjectKey{Namespace: hcp.Namespace, Name: trustConfigMap}, trust))
	bundle := []byte(trust.Data[bundleKey])
	for _, name := range []string{requirementRegistration, crdRegistration} {
		require.NoError(t, guest.Create(cp, &admissionv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: name}, Webhooks: []admissionv1.ValidatingWebhook{{ClientConfig: admissionv1.WebhookClientConfig{URL: ptr.To(webhookOrigin(hcp.Namespace) + "/validate"), CABundle: bundle}}},
		}))
	}
	require.NoError(t, reconcileServingPKI(cp, guest))
	rotated := getLeaf()
	require.NotEqual(t, original, rotated)
	ca, err := certs.PemToCertificate(signer.Data[certs.CASignerCertMapKey])
	require.NoError(t, err)
	cert, err := certs.PemToCertificate(rotated)
	require.NoError(t, err)
	require.NoError(t, cert.CheckSignatureFrom(ca))
	require.NoError(t, cert.VerifyHostname(serviceDNS(hcp.Namespace)))
}
