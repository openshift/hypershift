package controller

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testCertPEM(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "diagnostics-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func writeKubeconfig(t *testing.T, cluster *clientcmdapi.Cluster, identity *clientcmdapi.AuthInfo) []byte {
	t.Helper()
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["c"] = cluster
	cfg.AuthInfos["u"] = identity
	cfg.Contexts["ctx"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
	cfg.CurrentContext = "ctx"
	data, err := clientcmd.Write(*cfg)
	if err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return data
}

func adminSecret(hcp *hyperv1.HostedControlPlane, ownerUID types.UID, kubeconfig []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hcp.Namespace, Name: guestAdminKubeconfigName,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: hyperv1.GroupVersion.String(), Kind: "HostedControlPlane",
				Name: hcp.Name, UID: ownerUID, Controller: ptr.To(true),
			}},
		},
		Data: map[string][]byte{config.KubeconfigKey: kubeconfig},
	}
}

func TestGuestAdminConfig(t *testing.T) {
	certPEM, keyPEM := testCertPEM(t)
	hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "testns", Name: "hcp", UID: types.UID("uid-1")}}

	validCluster := &clientcmdapi.Cluster{Server: "https://ignored:6443", CertificateAuthorityData: certPEM}
	validIdentity := &clientcmdapi.AuthInfo{ClientCertificateData: certPEM, ClientKeyData: keyPEM}

	for _, tc := range []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		secret   *corev1.Secret
		wantErr  string
		validate func(*WithT, *rest.Config)
	}{
		{
			name:    "When the namespace is not a valid DNS label, it should be rejected",
			hcp:     &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "Invalid_NS", Name: "hcp", UID: types.UID("uid-1")}},
			wantErr: "valid namespace",
		},
		{
			name:   "When the bootstrap secret is valid, it should build a config addressed to the internal KAS service",
			secret: adminSecret(hcp, hcp.UID, writeKubeconfig(t, validCluster, validIdentity)),
			validate: func(g *WithT, cfg *rest.Config) {
				g.Expect(cfg.Host).To(Equal("https://kube-apiserver.testns.svc:6443"))
				g.Expect(cfg.TLSClientConfig.CAData).To(Equal(certPEM))
				g.Expect(cfg.TLSClientConfig.CertData).To(Equal(certPEM))
				g.Expect(cfg.TLSClientConfig.KeyData).To(Equal(keyPEM))
			},
		},
		{
			name:    "When the bootstrap secret belongs to a different owner, it should be rejected",
			secret:  adminSecret(hcp, types.UID("other"), writeKubeconfig(t, validCluster, validIdentity)),
			wantErr: "different owner",
		},
		{
			name:    "When the kubeconfig skips TLS verification, it should be rejected",
			secret:  adminSecret(hcp, hcp.UID, writeKubeconfig(t, &clientcmdapi.Cluster{Server: "https://x:6443", InsecureSkipTLSVerify: true}, validIdentity)),
			wantErr: "embedded CA and client certificate",
		},
		{
			name:    "When the client certificate is missing, it should be rejected",
			secret:  adminSecret(hcp, hcp.UID, writeKubeconfig(t, validCluster, &clientcmdapi.AuthInfo{ClientKeyData: keyPEM})),
			wantErr: "embedded CA and client certificate",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			scheme := runtime.NewScheme()
			g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tc.secret != nil {
				builder = builder.WithObjects(tc.secret)
			}
			target := hcp
			if tc.hcp != nil {
				target = tc.hcp
			}

			cfg, err := guestAdminConfig(t.Context(), builder.Build(), target)
			if tc.wantErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.wantErr))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			tc.validate(g, cfg)
		})
	}
}

func TestGuestCredentialResourceName(t *testing.T) {
	g := NewWithT(t)
	a := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-a")}}
	b := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-b")}}

	nameA := guestCredentialResourceName(a)
	g.Expect(nameA).To(HavePrefix(resourceName + "-"))
	g.Expect(guestCredentialResourceName(a)).To(Equal(nameA), "the name should be stable for the same UID")
	g.Expect(guestCredentialResourceName(b)).NotTo(Equal(nameA), "a different UID should yield a different name")
	g.Expect(len(nameA)).To(BeNumerically("<=", 63), "the name must be a valid resource name")
}

func TestIsGuestCredentialOwnedBy(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "hcp", UID: types.UID("uid-1")}}
	owned := func(mutate func(*metav1.OwnerReference)) *corev1.Secret {
		ref := metav1.OwnerReference{Kind: "HostedControlPlane", Name: hcp.Name, UID: hcp.UID, Controller: ptr.To(true)}
		if mutate != nil {
			mutate(&ref)
		}
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{ref}}}
	}
	for _, tc := range []struct {
		name   string
		secret *corev1.Secret
		want   bool
	}{
		{name: "When a controller owner reference matches, it should report owned", secret: owned(nil), want: true},
		{name: "When the owner UID differs, it should report not owned", secret: owned(func(r *metav1.OwnerReference) { r.UID = "other" })},
		{name: "When the owner kind differs, it should report not owned", secret: owned(func(r *metav1.OwnerReference) { r.Kind = "HostedCluster" })},
		{name: "When the reference is not a controller, it should report not owned", secret: owned(func(r *metav1.OwnerReference) { r.Controller = ptr.To(false) })},
		{name: "When there is no owner reference, it should report not owned", secret: &corev1.Secret{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			NewWithT(t).Expect(isGuestCredentialOwnedBy(tc.secret, hcp)).To(Equal(tc.want))
		})
	}
}

func TestObserverKubeconfig(t *testing.T) {
	g := NewWithT(t)
	certPEM, _ := testCertPEM(t)
	admin := &rest.Config{Host: "https://kube-apiserver.testns.svc:6443", TLSClientConfig: rest.TLSClientConfig{CAData: certPEM}}

	data, err := observerKubeconfig(admin)
	g.Expect(err).NotTo(HaveOccurred())

	loaded, err := clientcmd.Load(data)
	g.Expect(err).NotTo(HaveOccurred())
	activeContext := loaded.Contexts[loaded.CurrentContext]
	g.Expect(activeContext).NotTo(BeNil())
	g.Expect(loaded.Clusters[activeContext.Cluster].Server).To(Equal(admin.Host))
	g.Expect(loaded.Clusters[activeContext.Cluster].CertificateAuthorityData).To(Equal(certPEM))
	// The observer reads its bearer token from the mounted token file, not from the kubeconfig.
	g.Expect(loaded.AuthInfos[activeContext.AuthInfo].TokenFile).To(Equal(guestKubeconfigDir + "/" + guestTokenKey))
	g.Expect(loaded.AuthInfos[activeContext.AuthInfo].Token).To(BeEmpty())
}

func TestEnsureGuestCredentialRBAC(t *testing.T) {
	t.Run("When provisioning a guest observer identity, it should grant only the required list access", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		hcp := enrolledHCP()
		guest := fake.NewClientBuilder().WithScheme(controllerScheme(t)).Build()
		g.Expect(ensureGuestCredentialRBAC(ctx, guest, hcp)).To(Succeed())

		name := guestCredentialResourceName(hcp)
		account := &corev1.ServiceAccount{}
		g.Expect(guest.Get(ctx, client.ObjectKey{Namespace: guestServiceAccountNS, Name: name}, account)).To(Succeed())
		g.Expect(account.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
		g.Expect(account.Annotations).To(HaveKeyWithValue(guestOwnerAnnotation, string(hcp.UID)))

		role := &rbacv1.ClusterRole{}
		g.Expect(guest.Get(ctx, client.ObjectKey{Name: name}, role)).To(Succeed())
		g.Expect(role.Annotations).To(HaveKeyWithValue(guestOwnerAnnotation, string(hcp.UID)))
		g.Expect(role.Rules).To(ConsistOf(
			rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"nodes", "pods"}, Verbs: []string{"list"}},
			rbacv1.PolicyRule{APIGroups: []string{"policy"}, Resources: []string{"poddisruptionbudgets"}, Verbs: []string{"list"}},
		))

		binding := &rbacv1.ClusterRoleBinding{}
		g.Expect(guest.Get(ctx, client.ObjectKey{Name: name}, binding)).To(Succeed())
		g.Expect(binding.Annotations).To(HaveKeyWithValue(guestOwnerAnnotation, string(hcp.UID)))
		g.Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}))
		g.Expect(binding.Subjects).To(ConsistOf(
			rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: guestServiceAccountNS, Name: name},
		))
	})

	t.Run("When an existing guest identity has a different owner, it should refuse to provision access", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		hcp := enrolledHCP()
		name := guestCredentialResourceName(hcp)
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
			Namespace: guestServiceAccountNS, Name: name,
			Annotations: map[string]string{guestOwnerAnnotation: "previous-hosted-control-plane"},
		}}
		guest := fake.NewClientBuilder().WithScheme(controllerScheme(t)).WithObjects(account).Build()

		g.Expect(ensureGuestCredentialRBAC(ctx, guest, hcp)).To(MatchError(ContainSubstring("different owner")))
		g.Expect(guest.Get(ctx, client.ObjectKeyFromObject(account), account)).To(Succeed())
		g.Expect(account.Annotations).To(HaveKeyWithValue(guestOwnerAnnotation, "previous-hosted-control-plane"))
		g.Expect(guest.Get(ctx, client.ObjectKey{Name: name}, &rbacv1.ClusterRoleBinding{})).
			To(MatchError(apierrors.IsNotFound, "no access should be granted to the foreign account"))
	})
}
