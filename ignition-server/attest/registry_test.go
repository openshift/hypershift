package attest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestBuildAttestor(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	_, customCert := mustCreateRSAKeyAndCert(t, "aws-ec2-custom", now)
	customCertPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: customCert.Raw}))

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register corev1 scheme: %v", err)
	}
	if err := hyperv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register hyperv1 scheme: %v", err)
	}

	t.Run("When platform is AWS without an override ConfigMap, it should load bundled AWS region certs and scope to HCP region and account", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: "clusters-aws"},
			Spec: hyperv1.HostedControlPlaneSpec{
				ClusterID: "cluster-aws-123",
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS: &hyperv1.AWSPlatformSpec{
						Region: "us-east-1",
						RolesRef: hyperv1.AWSRolesRef{
							IngressARN: "arn:aws:iam::123456789012:role/test-ingress",
						},
					},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()

		attestor, audience, err := BuildAttestor(context.Background(), RegistryConfig{
			Client:    c,
			Namespace: "clusters-aws",
			Platform:  hyperv1.AWSPlatform,
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(audience).To(Equal("https://hypershift.openshift.io/attest/cluster-aws-123"))
		awsAtt, ok := attestor.(*AWSAttestor)
		g.Expect(ok).To(BeTrue())
		g.Expect(awsAtt.allowedRegion).To(Equal("us-east-1"))
		g.Expect(awsAtt.allowedAccountID).To(Equal("123456789012"))
		g.Expect(awsAtt.regionCerts).To(HaveKey("us-east-1"))
		g.Expect(awsAtt.regionCerts).To(HaveKey("us-west-2"))
		g.Expect(len(awsAtt.regionCerts)).To(BeNumerically(">=", 39))
	})

	t.Run("When platform is AWS with an IMDS certs override ConfigMap, it should merge overrides on top of bundled region certs", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: "clusters-aws"},
			Spec: hyperv1.HostedControlPlaneSpec{
				ClusterID: "cluster-aws-456",
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS: &hyperv1.AWSPlatformSpec{
						Region: "us-east-1",
					},
				},
			},
		}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "aws-imds-certs", Namespace: "clusters-aws"},
			Data:       map[string]string{"us-east-1": customCertPEM},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, cm).Build()

		attestor, _, err := BuildAttestor(context.Background(), RegistryConfig{
			Client:               c,
			Namespace:            "clusters-aws",
			Platform:             hyperv1.AWSPlatform,
			AWSRegionCertsCMName: "aws-imds-certs",
		})
		g.Expect(err).ToNot(HaveOccurred())
		awsAtt, ok := attestor.(*AWSAttestor)
		g.Expect(ok).To(BeTrue())
		g.Expect(awsAtt.regionCerts["us-east-1"].Subject.CommonName).To(Equal("aws-ec2-custom"))
		g.Expect(awsAtt.regionCerts).To(HaveKey("eu-west-1"))
	})

	t.Run("When platform is GCP with HCP project, it should construct a GCPAttestor scoped to the HCP project and server-owned audience", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: "clusters-gcp"},
			Spec: hyperv1.HostedControlPlaneSpec{
				ClusterID: "cluster-gcp-789",
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{Project: "my-gcp-project"},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()

		attestor, audience, err := BuildAttestor(context.Background(), RegistryConfig{
			Client:    c,
			Namespace: "clusters-gcp",
			Platform:  hyperv1.GCPPlatform,
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(audience).To(Equal("https://hypershift.openshift.io/attest/cluster-gcp-789"))
		gcpAtt, ok := attestor.(*GCPAttestor)
		g.Expect(ok).To(BeTrue())
		g.Expect(gcpAtt.allowedProjectID).To(Equal("my-gcp-project"))
		g.Expect(gcpAtt.expectedAudience).To(Equal("https://hypershift.openshift.io/attest/cluster-gcp-789"))
	})

	t.Run("When platform has no native attestor, it should return nil without error", func(t *testing.T) {
		for _, platform := range []hyperv1.PlatformType{
			hyperv1.AzurePlatform,
			hyperv1.KubevirtPlatform,
			hyperv1.OpenStackPlatform,
			hyperv1.PowerVSPlatform,
			hyperv1.AgentPlatform,
			hyperv1.NonePlatform,
		} {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(scheme).Build()

			attestor, audience, err := BuildAttestor(context.Background(), RegistryConfig{
				Client:    c,
				Namespace: "clusters-other",
				Platform:  platform,
			})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(attestor).To(BeNil())
			g.Expect(audience).To(BeEmpty())
		}
	})

	t.Run("When HostedControlPlane cannot be listed or is missing, it should fail closed with an error", func(t *testing.T) {
		g := NewWithT(t)

		// Missing HCP
		emptyClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		_, _, err := BuildAttestor(context.Background(), RegistryConfig{
			Client:    emptyClient,
			Namespace: "clusters-aws",
			Platform:  hyperv1.AWSPlatform,
		})
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("no HostedControlPlane found"))

		// List error
		listErr := errors.New("apiserver unavailable")
		errClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
				return listErr
			},
		}).Build()
		_, _, err = BuildAttestor(context.Background(), RegistryConfig{
			Client:    errClient,
			Namespace: "clusters-gcp",
			Platform:  hyperv1.GCPPlatform,
		})
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, listErr)).To(BeTrue())
	})

	t.Run("When AWS IMDS certs ConfigMap contains invalid PEM, it should return an error", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: "clusters-aws"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS:  &hyperv1.AWSPlatformSpec{Region: "us-east-1"},
				},
			},
		}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-cm", Namespace: "clusters-aws"},
			Data:       map[string]string{"us-east-1": "not-a-pem"},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, cm).Build()

		_, _, err := BuildAttestor(context.Background(), RegistryConfig{
			Client:               c,
			Namespace:            "clusters-aws",
			Platform:             hyperv1.AWSPlatform,
			AWSRegionCertsCMName: "bad-cm",
		})
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidAttestationConfig)).To(BeTrue())
	})

	t.Run("When IngressARN and NodePoolManagementARN are in different AWS accounts, it should prefer NodePoolManagementARN", func(t *testing.T) {
		g := NewWithT(t)
		accountID := awsAccountIDFromRolesRef(hyperv1.AWSRolesRef{
			IngressARN:            "arn:aws:iam::111111111111:role/ingress",
			NodePoolManagementARN: "arn:aws:iam::222222222222:role/nodepool",
		})
		g.Expect(accountID).To(Equal("222222222222"))
	})

	t.Run("When AWS override certificate uses a non-RSA key, ParseAWSRegionCerts should reject it naming the region", func(t *testing.T) {
		g := NewWithT(t)
		ecCertPEM := mustCreateECDSACertPEM(t, now)
		_, err := ParseAWSRegionCerts(map[string]string{
			"us-west-2": ecCertPEM,
		})
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("us-west-2"))
		g.Expect(err.Error()).To(ContainSubstring("RSA"))
	})
}

func mustCreateECDSACertPEM(t *testing.T, now time.Time) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate ECDSA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "ecdsa-override"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create ECDSA cert: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
