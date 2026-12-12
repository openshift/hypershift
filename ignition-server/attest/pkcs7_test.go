package attest

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

type cmsSignOptions struct {
	attached        bool
	withSignedAttr  bool
	omitContentType bool
	emptySignedAttr bool
	indefiniteBER   bool
	tamperDigest    bool
}

// mustSignCMSSignedData constructs a valid RFC 5652 CMS/PKCS#7 SignedData structure in pure Go
// for deterministic unit tests across DER, indefinite-length BER, attached, and detached modes.
func mustSignCMSSignedData(t *testing.T, content []byte, key *rsa.PrivateKey, cert *x509.Certificate, opts cmsSignOptions) []byte {
	t.Helper()

	digest := sha256.Sum256(content)
	if opts.tamperDigest {
		digest[0] ^= 0xff
	}

	var signedAttrsRaw asn1.RawValue
	var sigInput []byte
	if opts.emptySignedAttr {
		// Explicit empty [0] signedAttrs wrapper (RFC 5652 requires contentType + messageDigest when present).
		setBytes, err := asn1.Marshal(asn1.RawValue{
			Class:      asn1.ClassUniversal,
			Tag:        asn1.TagSet,
			IsCompound: true,
			Bytes:      nil,
		})
		if err != nil {
			t.Fatalf("failed to marshal empty signedAttrs SET: %v", err)
		}
		attrDigest := sha256.Sum256(setBytes)
		sigInput = attrDigest[:]
		signedAttrsRaw = asn1.RawValue{
			Class:      asn1.ClassContextSpecific,
			Tag:        0,
			IsCompound: true,
			Bytes:      nil,
		}
	} else if opts.withSignedAttr {
		ctVal, err := asn1.Marshal(oidData)
		if err != nil {
			t.Fatalf("failed to marshal contentType attr: %v", err)
		}
		mdVal, err := asn1.Marshal(digest[:])
		if err != nil {
			t.Fatalf("failed to marshal messageDigest attr: %v", err)
		}
		var attrs []cmsAttribute
		if !opts.omitContentType {
			attrs = append(attrs, cmsAttribute{
				Type: oidAttributeContentType,
				Value: asn1.RawValue{
					Class:      asn1.ClassUniversal,
					Tag:        asn1.TagSet,
					IsCompound: true,
					Bytes:      ctVal,
				},
			})
		}
		attrs = append(attrs, cmsAttribute{
			Type: oidAttributeMessageDigest,
			Value: asn1.RawValue{
				Class:      asn1.ClassUniversal,
				Tag:        asn1.TagSet,
				IsCompound: true,
				Bytes:      mdVal,
			},
		})
		var attrBytes []byte
		for _, a := range attrs {
			b, err := asn1.Marshal(a)
			if err != nil {
				t.Fatalf("failed to marshal attr: %v", err)
			}
			attrBytes = append(attrBytes, b...)
		}
		setBytes, err := asn1.Marshal(asn1.RawValue{
			Class:      asn1.ClassUniversal,
			Tag:        asn1.TagSet,
			IsCompound: true,
			Bytes:      attrBytes,
		})
		if err != nil {
			t.Fatalf("failed to marshal signedAttrs SET: %v", err)
		}
		attrDigest := sha256.Sum256(setBytes)
		sigInput = attrDigest[:]
		signedAttrsRaw = asn1.RawValue{
			Class:      asn1.ClassContextSpecific,
			Tag:        0,
			IsCompound: true,
			Bytes:      attrBytes,
		}
	} else {
		sigInput = digest[:]
	}

	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sigInput)
	if err != nil {
		t.Fatalf("failed to sign CMS payload: %v", err)
	}

	var eContent asn1.RawValue
	if opts.attached {
		octetBytes, err := asn1.Marshal(content)
		if err != nil {
			t.Fatalf("failed to marshal content octet string: %v", err)
		}
		eContent = asn1.RawValue{
			Class:      asn1.ClassContextSpecific,
			Tag:        0,
			IsCompound: true,
			Bytes:      octetBytes,
		}
	}

	sha256Alg := pkix.AlgorithmIdentifier{
		Algorithm:  oidDigestAlgorithmSHA256,
		Parameters: asn1.NullRawValue,
	}
	rsaAlg := pkix.AlgorithmIdentifier{
		Algorithm:  oidEncryptionAlgorithmRSA,
		Parameters: asn1.NullRawValue,
	}

	si := cmsSignerInfo{
		Version: 1,
		IssuerAndSerialNumber: cmsIssuerAndSerial{
			IssuerName:   asn1.RawValue{FullBytes: cert.RawIssuer},
			SerialNumber: cert.SerialNumber,
		},
		DigestAlgorithm:         sha256Alg,
		AuthenticatedAttributes: signedAttrsRaw,
		DigestEncryption:        rsaAlg,
		EncryptedDigest:         sig,
	}

	sd := cmsSignedData{
		Version:          1,
		DigestAlgorithms: []pkix.AlgorithmIdentifier{sha256Alg},
		ContentInfo: cmsEncapsulatedContentInfo{
			ContentType: oidData,
			Content:     eContent,
		},
		SignerInfos: []cmsSignerInfo{si},
	}

	sdDER, err := asn1.Marshal(sd)
	if err != nil {
		t.Fatalf("failed to marshal SignedData: %v", err)
	}

	ci := cmsContentInfo{
		ContentType: oidSignedData,
		Content: asn1.RawValue{
			Class:      asn1.ClassContextSpecific,
			Tag:        0,
			IsCompound: true,
			Bytes:      sdDER,
		},
	}
	der, err := asn1.Marshal(ci)
	if err != nil {
		t.Fatalf("failed to marshal ContentInfo: %v", err)
	}

	if !opts.indefiniteBER {
		return der
	}

	// Wrap top-level ContentInfo SEQUENCE and its [0] content in BER indefinite-length form,
	// mimicking streaming OpenSSL CMS output (e.g., openssl smime -sign -stream).
	var contentInfoInner asn1.RawValue
	if _, err := asn1.Unmarshal(der, &contentInfoInner); err != nil {
		t.Fatalf("failed to re-parse ContentInfo DER: %v", err)
	}
	oidBytes, err := asn1.Marshal(oidSignedData)
	if err != nil {
		t.Fatalf("failed to marshal oidSignedData: %v", err)
	}
	var ber bytes.Buffer
	ber.Write([]byte{0x30, 0x80}) // ContentInfo SEQUENCE (indefinite)
	ber.Write(oidBytes)
	ber.Write([]byte{0xa0, 0x80}) // [0] EXPLICIT (indefinite)
	ber.Write(sdDER)
	ber.Write([]byte{0x00, 0x00}) // EOC for [0]
	ber.Write([]byte{0x00, 0x00}) // EOC for SEQUENCE
	return ber.Bytes()
}

func TestVerifyCMSPKCS7(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	trustedKey, trustedCert := mustCreateRSAKeyAndCert(t, "aws-ec2-us-east-1", now)
	untrustedKey, untrustedCert := mustCreateRSAKeyAndCert(t, "attacker", now)
	doc := []byte(`{"instanceId":"i-0123456789abcdef0","region":"us-east-1"}`)

	t.Run("When given DER attached SignedData with signedAttrs, it should verify", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, trustedKey, trustedCert, cmsSignOptions{
			attached:       true,
			withSignedAttr: true,
		})
		g.Expect(verifyCMSPKCS7(p7, doc, trustedCert)).To(Succeed())
	})

	t.Run("When given DER detached SignedData with signedAttrs, it should verify", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, trustedKey, trustedCert, cmsSignOptions{
			attached:       false,
			withSignedAttr: true,
		})
		g.Expect(verifyCMSPKCS7(p7, doc, trustedCert)).To(Succeed())
	})

	t.Run("When given DER detached SignedData without signedAttrs, it should verify", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, trustedKey, trustedCert, cmsSignOptions{
			attached:       false,
			withSignedAttr: false,
		})
		g.Expect(verifyCMSPKCS7(p7, doc, trustedCert)).To(Succeed())
	})

	t.Run("When given indefinite-length BER SignedData, it should convert to DER and verify", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, trustedKey, trustedCert, cmsSignOptions{
			attached:       true,
			withSignedAttr: true,
			indefiniteBER:  true,
		})
		g.Expect(verifyCMSPKCS7(p7, doc, trustedCert)).To(Succeed())
	})

	t.Run("When attached content does not match submitted document, it should reject with ErrInvalidProof", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, trustedKey, trustedCert, cmsSignOptions{
			attached:       true,
			withSignedAttr: true,
		})
		err := verifyCMSPKCS7(p7, []byte(`{"instanceId":"i-forged"}`), trustedCert)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
	})

	t.Run("When signedAttrs omits required contentType attribute, it should reject with ErrInvalidProof", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, trustedKey, trustedCert, cmsSignOptions{
			attached:        true,
			withSignedAttr:  true,
			omitContentType: true,
		})
		err := verifyCMSPKCS7(p7, doc, trustedCert)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
		g.Expect(err.Error()).To(ContainSubstring("missing required contentType"))
	})

	t.Run("When signedAttrs wrapper is explicitly present but empty, it should reject with ErrInvalidProof", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, trustedKey, trustedCert, cmsSignOptions{
			attached:        true,
			emptySignedAttr: true,
		})
		err := verifyCMSPKCS7(p7, doc, trustedCert)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
		g.Expect(err.Error()).To(ContainSubstring("missing required messageDigest"))
	})

	t.Run("When signedAttrs messageDigest is tampered, it should reject with ErrInvalidProof", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, trustedKey, trustedCert, cmsSignOptions{
			attached:       true,
			withSignedAttr: true,
			tamperDigest:   true,
		})
		err := verifyCMSPKCS7(p7, doc, trustedCert)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
	})

	t.Run("When signed by an untrusted key, it should reject with ErrInvalidProof", func(t *testing.T) {
		g := NewWithT(t)
		p7 := mustSignCMSSignedData(t, doc, untrustedKey, untrustedCert, cmsSignOptions{
			attached:       true,
			withSignedAttr: true,
		})
		err := verifyCMSPKCS7(p7, doc, trustedCert)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
	})

	t.Run("When SignedData contains more than maxCMSSignerInfos entries, it should reject with ErrInvalidProof", func(t *testing.T) {
		g := NewWithT(t)
		sha256Alg := pkix.AlgorithmIdentifier{
			Algorithm:  oidDigestAlgorithmSHA256,
			Parameters: asn1.NullRawValue,
		}
		rsaAlg := pkix.AlgorithmIdentifier{
			Algorithm:  oidEncryptionAlgorithmRSA,
			Parameters: asn1.NullRawValue,
		}
		signers := make([]cmsSignerInfo, maxCMSSignerInfos+1)
		for i := range signers {
			signers[i] = cmsSignerInfo{
				Version: 1,
				IssuerAndSerialNumber: cmsIssuerAndSerial{
					IssuerName:   asn1.RawValue{FullBytes: trustedCert.RawIssuer},
					SerialNumber: big.NewInt(int64(i + 1)),
				},
				DigestAlgorithm:  sha256Alg,
				DigestEncryption: rsaAlg,
				EncryptedDigest:  []byte{0x01},
			}
		}
		sdDER, err := asn1.Marshal(cmsSignedData{
			Version:          1,
			DigestAlgorithms: []pkix.AlgorithmIdentifier{sha256Alg},
			ContentInfo:      cmsEncapsulatedContentInfo{ContentType: oidData},
			SignerInfos:      signers,
		})
		g.Expect(err).ToNot(HaveOccurred())
		ciDER, err := asn1.Marshal(cmsContentInfo{
			ContentType: oidSignedData,
			Content: asn1.RawValue{
				Class:      asn1.ClassContextSpecific,
				Tag:        0,
				IsCompound: true,
				Bytes:      sdDER,
			},
		})
		g.Expect(err).ToNot(HaveOccurred())

		err = verifyCMSPKCS7(ciDER, doc, trustedCert)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
		g.Expect(err.Error()).To(ContainSubstring("too many SignerInfo"))
	})

	t.Run("When verified against real OpenSSL streaming BER PKCS#7 output, it should succeed", func(t *testing.T) {
		opensslBin, err := exec.LookPath("openssl")
		if err != nil {
			t.Skip("openssl binary not available in PATH")
		}
		g := NewWithT(t)
		dir := t.TempDir()
		keyPath := filepath.Join(dir, "signer.key")
		certPath := filepath.Join(dir, "signer.crt")
		docPath := filepath.Join(dir, "doc.json")
		outPath := filepath.Join(dir, "sig.p7")

		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(trustedKey)})
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: trustedCert.Raw})
		g.Expect(os.WriteFile(keyPath, keyPEM, 0600)).To(Succeed())
		g.Expect(os.WriteFile(certPath, certPEM, 0644)).To(Succeed())
		g.Expect(os.WriteFile(docPath, doc, 0644)).To(Succeed())

		// Exercise OpenSSL streaming BER (-stream) with attached content (-nodetach) and SHA-256,
		// matching AWS EC2 IMDS /latest/dynamic/instance-identity/rsa2048 format.
		cmd := exec.CommandContext(t.Context(), opensslBin, "smime", "-sign", "-stream", "-binary", "-nodetach",
			"-md", "sha256", "-signer", certPath, "-inkey", keyPath, "-in", docPath, "-outform", "PEM", "-out", outPath)
		out, err := cmd.CombinedOutput()
		g.Expect(err).ToNot(HaveOccurred(), "openssl smime failed: %s", string(out))

		pemBytes, err := os.ReadFile(outPath)
		g.Expect(err).ToNot(HaveOccurred())

		// Test both PEM-wrapped and raw base64 (as returned by EC2 IMDS /rsa2048).
		decoded, err := decodeAWSRSA2048Proof(string(pemBytes))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(verifyCMSPKCS7(decoded, doc, trustedCert)).To(Succeed())

		rawB64 := base64.StdEncoding.EncodeToString(decoded)
		decodedB64, err := decodeAWSRSA2048Proof(strings.Join([]string{rawB64[:40], rawB64[40:]}, "\n"))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(verifyCMSPKCS7(decodedB64, doc, trustedCert)).To(Succeed())

		// Tampered document must fail against real OpenSSL PKCS#7 output.
		err = verifyCMSPKCS7(decoded, []byte(`{"instanceId":"i-tampered","region":"us-east-1"}`), trustedCert)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
	})

	t.Run("When BER input exceeds maxPKCS7ProofBytes, berToDER should reject it", func(t *testing.T) {
		g := NewWithT(t)
		oversized := make([]byte, maxPKCS7ProofBytes+1)
		oversized[0] = 0x30
		_, err := berToDER(oversized)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("exceeds maximum size"))
	})
}

func TestDefaultAWSRegionCerts(t *testing.T) {
	g := NewWithT(t)
	certs, err := DefaultAWSRegionCerts()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(len(certs)).To(BeNumerically(">=", 39))

	for _, requiredRegion := range []string{
		"us-east-1",
		"us-west-2",
		"eu-west-1",
		"ap-northeast-1",
		"us-gov-east-1",
		"us-gov-west-1",
		"cn-north-1",
		"eusc-de-east-1",
	} {
		cert, ok := certs[requiredRegion]
		g.Expect(ok).To(BeTrue(), "expected bundled cert for region %s", requiredRegion)
		g.Expect(cert).ToNot(BeNil())
		rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
		g.Expect(ok).To(BeTrue(), "expected RSA public key for region %s", requiredRegion)
		g.Expect(rsaPub.N.BitLen()).To(Equal(2048), "expected 2048-bit RSA key for region %s", requiredRegion)
	}
}
