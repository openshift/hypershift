package attest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestAWSAttestor_Verify(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	trustedKey, trustedCert := mustCreateRSAKeyAndCert(t, "aws-ec2-us-east-1", now)
	untrustedKey, untrustedCert := mustCreateRSAKeyAndCert(t, "attacker-ca", now)

	makeDoc := func(instanceID, accountID, region, az string, pendingTime time.Time) string {
		return fmt.Sprintf(`{
  "accountId": %q,
  "architecture": "x86_64",
  "availabilityZone": %q,
  "instanceId": %q,
  "instanceType": "m6i.xlarge",
  "pendingTime": %q,
  "privateIp": "10.0.128.42",
  "region": %q
}`, accountID, az, instanceID, pendingTime.UTC().Format(time.RFC3339), region)
	}

	signDoc := func(doc string, key *rsa.PrivateKey, cert *x509.Certificate, opts cmsSignOptions) string {
		p7 := mustSignCMSSignedData(t, []byte(doc), key, cert, opts)
		// Simulate EC2 IMDS line-wrapped base64 output
		encoded := base64.StdEncoding.EncodeToString(p7)
		return encoded[:64] + "\n" + encoded[64:]
	}

	signDocPEM := func(doc string, key *rsa.PrivateKey, cert *x509.Certificate) string {
		p7 := mustSignCMSSignedData(t, []byte(doc), key, cert, cmsSignOptions{
			attached:       true,
			withSignedAttr: true,
			indefiniteBER:  true,
		})
		return string(pem.EncodeToMemory(&pem.Block{Type: "PKCS7", Bytes: p7}))
	}

	defaultOpts := cmsSignOptions{attached: true, withSignedAttr: true, indefiniteBER: true}
	validDoc := makeDoc("i-0a1b2c3d4e5f67890", "123456789012", "us-east-1", "us-east-1a", now.Add(-10*time.Minute))
	staleDoc := makeDoc("i-0a1b2c3d4e5f67890", "123456789012", "us-east-1", "us-east-1a", now.Add(-48*time.Hour))
	wrongAccountDoc := makeDoc("i-0a1b2c3d4e5f67890", "999999999999", "us-east-1", "us-east-1a", now.Add(-10*time.Minute))
	unknownRegionDoc := makeDoc("i-0a1b2c3d4e5f67890", "123456789012", "eu-west-1", "eu-west-1a", now.Add(-10*time.Minute))

	tests := []struct {
		name      string
		cfg       AWSAttestorConfig
		proof     any
		expectErr error
		verify    func(g Gomega, id *VerifiedIdentity)
	}{
		{
			name: "When given a valid EC2 IMDSv2 document and BER PKCS#7 RSA-2048 signature, it should return the verified AWS identity",
			cfg: AWSAttestorConfig{
				RegionCerts:      map[string]*x509.Certificate{"us-east-1": trustedCert},
				AllowedAccountID: "123456789012",
				AllowedRegion:    "us-east-1",
				MaxDocumentAge:   24 * time.Hour,
				clock:            func() time.Time { return now },
			},
			proof: AWSProof{
				Document:         validDoc,
				RSA2048Signature: signDoc(validDoc, trustedKey, trustedCert, defaultOpts),
			},
			verify: func(g Gomega, id *VerifiedIdentity) {
				g.Expect(id.Platform).To(Equal(hyperv1.AWSPlatform))
				g.Expect(id.InstanceID).To(Equal("i-0a1b2c3d4e5f67890"))
				g.Expect(id.AccountOrProject).To(Equal("123456789012"))
				g.Expect(id.Region).To(Equal("us-east-1"))
				g.Expect(id.Zone).To(Equal("us-east-1a"))
				g.Expect(id.EarlyBootHostname).To(Equal("ip-10-0-128-42"))
				g.Expect(id.AllowedFQDNSuffixes).To(ConsistOf(".ec2.internal", ".us-east-1.compute.internal"))
				g.Expect(id.ProviderIDCandidates).To(ContainElement("aws:///us-east-1a/i-0a1b2c3d4e5f67890"))
			},
		},
		{
			name: "When given a PEM-wrapped PKCS#7 signature, it should verify cleanly",
			cfg: AWSAttestorConfig{
				RegionCerts:      map[string]*x509.Certificate{"us-east-1": trustedCert},
				AllowedAccountID: "123456789012",
				AllowedRegion:    "us-east-1",
				MaxDocumentAge:   24 * time.Hour,
				clock:            func() time.Time { return now },
			},
			proof: AWSProof{
				Document:         validDoc,
				RSA2048Signature: signDocPEM(validDoc, trustedKey, trustedCert),
			},
			verify: func(g Gomega, id *VerifiedIdentity) {
				g.Expect(id.InstanceID).To(Equal("i-0a1b2c3d4e5f67890"))
			},
		},
		{
			name: "When the document is tampered after signing, it should reject with ErrInvalidProof",
			cfg: AWSAttestorConfig{
				RegionCerts: map[string]*x509.Certificate{"us-east-1": trustedCert},
				clock:       func() time.Time { return now },
			},
			proof: AWSProof{
				Document:         makeDoc("i-0ffffffffffffffff", "123456789012", "us-east-1", "us-east-1a", now.Add(-10*time.Minute)),
				RSA2048Signature: signDoc(validDoc, trustedKey, trustedCert, defaultOpts),
			},
			expectErr: ErrInvalidProof,
		},
		{
			name: "When signed by an untrusted key, it should reject with ErrInvalidProof",
			cfg: AWSAttestorConfig{
				RegionCerts: map[string]*x509.Certificate{"us-east-1": trustedCert},
				clock:       func() time.Time { return now },
			},
			proof: AWSProof{
				Document:         validDoc,
				RSA2048Signature: signDoc(validDoc, untrustedKey, untrustedCert, defaultOpts),
			},
			expectErr: ErrInvalidProof,
		},
		{
			name: "When pendingTime exceeds MaxDocumentAge, it should reject with ErrExpiredProof",
			cfg: AWSAttestorConfig{
				RegionCerts:    map[string]*x509.Certificate{"us-east-1": trustedCert},
				MaxDocumentAge: 24 * time.Hour,
				clock:          func() time.Time { return now },
			},
			proof: AWSProof{
				Document:         staleDoc,
				RSA2048Signature: signDoc(staleDoc, trustedKey, trustedCert, defaultOpts),
			},
			expectErr: ErrExpiredProof,
		},
		{
			name: "When accountId does not match AllowedAccountID, it should reject with ErrInvalidProof",
			cfg: AWSAttestorConfig{
				RegionCerts:      map[string]*x509.Certificate{"us-east-1": trustedCert},
				AllowedAccountID: "123456789012",
				clock:            func() time.Time { return now },
			},
			proof: AWSProof{
				Document:         wrongAccountDoc,
				RSA2048Signature: signDoc(wrongAccountDoc, trustedKey, trustedCert, defaultOpts),
			},
			expectErr: ErrInvalidProof,
		},
		{
			name: "When region has no trusted certificate, it should reject with ErrUntrustedSigner",
			cfg: AWSAttestorConfig{
				RegionCerts: map[string]*x509.Certificate{"us-east-1": trustedCert},
				clock:       func() time.Time { return now },
			},
			proof: AWSProof{
				Document:         unknownRegionDoc,
				RSA2048Signature: signDoc(unknownRegionDoc, trustedKey, trustedCert, defaultOpts),
			},
			expectErr: ErrUntrustedSigner,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			attestor := NewAWSAttestor(tc.cfg)
			g.Expect(attestor.Platform()).To(Equal(hyperv1.AWSPlatform))

			raw, err := json.Marshal(tc.proof)
			g.Expect(err).ToNot(HaveOccurred())

			id, err := attestor.Verify(context.Background(), VerifyRequest{RawProof: raw})
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				g.Expect(errors.Is(err, tc.expectErr)).To(BeTrue(), "expected %v, got %v", tc.expectErr, err)
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			tc.verify(g, id)
		})
	}
}

func mustCreateRSAKeyAndCert(t *testing.T, cn string, now time.Time) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate rsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("failed to parse cert: %v", err)
	}
	return key, cert
}
