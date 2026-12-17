package pki

import (
	"reflect"
	"slices"
	"testing"

	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

func TestReconcileOAuthServerCert(t *testing.T) {

	tests := []struct {
		name     string
		address  string
		expectIP bool
	}{
		{
			name:     "host name",
			address:  "www.example.com",
			expectIP: false,
		},
		{
			name:     "numeric ip",
			address:  "100.100.100.1",
			expectIP: true,
		},
	}

	ownerRef := config.OwnerRef{
		Reference: &metav1.OwnerReference{
			APIVersion: "v1",
			Kind:       "Deployment",
			Name:       "dummy",
			UID:        types.UID("12345abcdef"),
			Controller: ptr.To(true),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ca := &corev1.Secret{}
			ca.Name = "test-ca"
			ca.Namespace = "dummy"
			err := reconcileSelfSignedCA(ca, ownerRef, "foo", "bar")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			secret := &corev1.Secret{}
			secret.Name = "cert"
			secret.Namespace = "dummy"
			err = ReconcileOAuthServerCert(secret, ca, ownerRef, test.address)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			cert, err := certs.PemToCertificate(secret.Data[corev1.TLSCertKey])
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			wantDNS := "oauth-openshift.dummy.svc.cluster.local"
			if test.expectIP {
				if !slices.Equal(cert.DNSNames, []string{wantDNS}) {
					t.Errorf("expected DNS names [%s], got %v", wantDNS, cert.DNSNames)
				}
				if len(cert.IPAddresses) == 0 {
					t.Errorf("expected cert to have IP addresses, got none")
				}
			} else {
				if !slices.Contains(cert.DNSNames, wantDNS) || !slices.Contains(cert.DNSNames, test.address) {
					t.Errorf("expected DNS names to include %s and %s, got %v", wantDNS, test.address, cert.DNSNames)
				}
				if len(cert.IPAddresses) > 0 {
					t.Errorf("cert has IP addresses, expected none")
				}
			}
		})
	}
}

func TestReconcileOAuthMasterCABundle(t *testing.T) {
	t.Parallel()

	rootCA := reconcileTestSigner(t, ReconcileRootCA)
	rootPEM := rootCA.Data[certs.CASignerCertMapKey]
	oauthServerCert := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "oauth-openshift"}}
	if err := ReconcileOAuthServerCert(oauthServerCert, rootCA, config.OwnerRef{}, "oauth.example.com"); err != nil {
		t.Fatalf("failed to reconcile oauth server cert: %v", err)
	}
	externalCA, externalCAKey, externalCACert := generateTestCert(t, "external-ca", true, nil, nil)
	servingLeaf, _, _ := generateTestCert(t, "api.example.com", false, externalCACert, externalCAKey)
	userCA, _, _ := generateTestCert(t, "user-ca", true, nil, nil)
	namedCert := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "api-serving"},
		Data:       map[string][]byte{corev1.TLSCertKey: buildChain(servingLeaf, externalCA)},
	}

	testCases := []struct {
		name     string
		sources  []*corev1.Secret
		expected []byte
		wantErr  []string
	}{
		{
			name:     "When only the OAuth server certificate is a source, it should contain exactly the root CA",
			sources:  []*corev1.Secret{oauthServerCert},
			expected: rootPEM,
		},
		{
			name:     "When a named certificate only has tls.crt, it should include its whole chain including the leaf",
			sources:  []*corev1.Secret{oauthServerCert, namedCert},
			expected: buildChain(rootPEM, servingLeaf, externalCA),
		},
		{
			name: "When sources lack a trailing newline and the user CA bundle repeats the root CA, it should emit each certificate once in source order",
			sources: []*corev1.Secret{
				oauthServerCert,
				{
					ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "api-serving"},
					Data:       map[string][]byte{corev1.TLSCertKey: withoutTrailingNewline(buildChain(servingLeaf, externalCA))},
				},
				{Data: map[string][]byte{certs.CASignerCertMapKey: buildChain(userCA, withoutTrailingNewline(rootPEM))}},
			},
			expected: buildChain(rootPEM, servingLeaf, externalCA, userCA),
		},
		{
			name: "When no source has a parseable certificate, it should return an error naming the source",
			sources: []*corev1.Secret{{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "broken-serving"},
				Data:       map[string][]byte{corev1.TLSCertKey: []byte("not a certificate")},
			}},
			wantErr: []string{"refusing to write empty CA bundle", "[test/broken-serving: no parseable certificate]"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "oauth-master-ca-bundle"}}
			original := cm.DeepCopy()

			err := ReconcileOAuthMasterCABundle(cm, newOwnerRef(), tc.sources)
			if len(tc.wantErr) > 0 {
				requireErrorContains(t, err, tc.wantErr...)
				if !reflect.DeepEqual(original, cm) {
					t.Errorf("expected the ConfigMap to be left unchanged on error, got: %+v", cm)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := cm.Data[certs.CASignerCertMapKey]
			if got != string(tc.expected) {
				t.Errorf("unexpected bundle:\ngot:  %q\nwant: %q", got, tc.expected)
			}
			requireCleanPEMBundle(t, got, countCertsInPEM(string(tc.expected)))
		})
	}
}
