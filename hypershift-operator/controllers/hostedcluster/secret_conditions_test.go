package hostedcluster

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	controlplaneoperator "github.com/openshift/hypershift/hypershift-operator/controllers/manifests/controlplaneoperator"
	"github.com/openshift/hypershift/support/api"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCleanupServiceAccountSigningKeyStatus(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	hcluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
		Status: hyperv1.HostedClusterStatus{Conditions: []metav1.Condition{{
			Type:               string(hyperv1.ValidServiceAccountSigningKey),
			Status:             metav1.ConditionFalse,
			Reason:             hyperv1.SecretNotFoundReason,
			Message:            "stale",
			LastTransitionTime: metav1.Now(),
		}}},
	}
	operatorManagedKey := controlplaneoperator.ServiceAccountSigningKeySecret("test-cp-ns")
	operatorManagedKey.Data = map[string][]byte{"service-account.key": []byte("operator-managed")}

	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(hcluster, operatorManagedKey).
		WithStatusSubresource(hcluster).
		Build()
	r := &HostedClusterReconciler{Client: fakeClient}

	g.Expect(r.cleanupServiceAccountSigningKeyStatus(ctx, hcluster)).To(Succeed())

	persistedKey := &corev1.Secret{}
	g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(operatorManagedKey), persistedKey)).To(Succeed(),
		"the operator-managed sa-signing-key Secret must not be deleted")

	persistedHC := &hyperv1.HostedCluster{}
	g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcluster), persistedHC)).To(Succeed())
	g.Expect(meta.FindStatusCondition(persistedHC.Status.Conditions, string(hyperv1.ValidServiceAccountSigningKey))).To(BeNil(),
		"the stale condition should be removed")
}

func TestReportServiceAccountSigningKeyValidationFailure(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate test key: %v", err)
	}
	validPrivateKeyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})

	tests := []struct {
		name            string
		hcluster        *hyperv1.HostedCluster
		existingSecret  *corev1.Secret
		expectCondition metav1.ConditionStatus
		expectReason    string
	}{
		{
			name: "When no signing key is configured, it should not set a condition",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
			},
		},
		{
			name: "When the IssuerURL is missing, it should set the condition False with IssuerURLNotSet",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					ServiceAccountSigningKey: &corev1.LocalObjectReference{Name: "signing-key"},
				},
			},
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "signing-key", Namespace: "clusters"},
				Data:       map[string][]byte{hyperv1.ServiceAccountSigningKeySecretKey: validPrivateKeyPEM},
			},
			expectCondition: metav1.ConditionFalse,
			expectReason:    hyperv1.IssuerURLNotSetReason,
		},
		{
			name: "When the signing key secret is missing, it should set the condition False with SecretNotFound",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					ServiceAccountSigningKey: &corev1.LocalObjectReference{Name: "signing-key"},
					IssuerURL:                "https://issuer.example.com",
				},
			},
			expectCondition: metav1.ConditionFalse,
			expectReason:    hyperv1.SecretNotFoundReason,
		},
		{
			name: "When the signing key is invalid, it should set the condition False with the invalid reason",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					ServiceAccountSigningKey: &corev1.LocalObjectReference{Name: "signing-key"},
					IssuerURL:                "https://issuer.example.com",
				},
			},
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "signing-key", Namespace: "clusters"},
				Data:       map[string][]byte{hyperv1.ServiceAccountSigningKeySecretKey: []byte("invalid-pem-data")},
			},
			expectCondition: metav1.ConditionFalse,
			expectReason:    hyperv1.ServiceAccountSigningKeyInvalidReason,
		},
		{
			name: "When the signing key is valid, it should not set a condition",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "clusters"},
				Spec: hyperv1.HostedClusterSpec{
					ServiceAccountSigningKey: &corev1.LocalObjectReference{Name: "signing-key"},
					IssuerURL:                "https://issuer.example.com",
				},
			},
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "signing-key", Namespace: "clusters"},
				Data:       map[string][]byte{hyperv1.ServiceAccountSigningKeySecretKey: validPrivateKeyPEM},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			objs := []client.Object{tc.hcluster}
			if tc.existingSecret != nil {
				objs = append(objs, tc.existingSecret)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()
			r := &HostedClusterReconciler{Client: fakeClient}

			r.reportServiceAccountSigningKeyValidationFailure(context.Background(), tc.hcluster)

			condition := meta.FindStatusCondition(tc.hcluster.Status.Conditions, string(hyperv1.ValidServiceAccountSigningKey))
			if tc.expectCondition == "" {
				g.Expect(condition).To(BeNil(), "condition should be absent")
			} else {
				g.Expect(condition).NotTo(BeNil(), "condition should be present")
				g.Expect(condition.Status).To(Equal(tc.expectCondition))
				g.Expect(condition.Reason).To(Equal(tc.expectReason))
			}
		})
	}
}
