package attest

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"fmt"
	"math/big"
)

const (
	maxBERDepth        = 64
	maxCMSSignerInfos  = 4
	maxPKCS7ProofBytes = 64 * 1024 // 64 KiB; AWS EC2 IID PKCS#7 signatures are ~1.5-4 KiB
)

var (
	oidData                             = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidSignedData                       = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}
	oidDigestAlgorithmSHA256            = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
	oidEncryptionAlgorithmRSA           = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 1}
	oidEncryptionAlgorithmRSAWithSHA256 = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 11}
	oidAttributeContentType             = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 3}
	oidAttributeMessageDigest           = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 4}
)

// Minimal RFC 5652 CMS/PKCS#7 SignedData ASN.1 structures.
// Explicit [0] wrappers use tag:0 without "explicit" on asn1.RawValue so RawValue.Bytes
// holds the complete inner TLV ready for asn1.Unmarshal.
type cmsContentInfo struct {
	ContentType asn1.ObjectIdentifier
	Content     asn1.RawValue `asn1:"optional,tag:0"`
}

type cmsSignedData struct {
	Version          int                        `asn1:"default:1"`
	DigestAlgorithms []pkix.AlgorithmIdentifier `asn1:"set"`
	ContentInfo      cmsEncapsulatedContentInfo
	Certificates     asn1.RawValue   `asn1:"optional,tag:0"`
	CRLs             asn1.RawValue   `asn1:"optional,tag:1"`
	SignerInfos      []cmsSignerInfo `asn1:"set"`
}

type cmsEncapsulatedContentInfo struct {
	ContentType asn1.ObjectIdentifier
	Content     asn1.RawValue `asn1:"optional,tag:0"`
}

type cmsIssuerAndSerial struct {
	IssuerName   asn1.RawValue
	SerialNumber *big.Int
}

type cmsAttribute struct {
	Type  asn1.ObjectIdentifier
	Value asn1.RawValue `asn1:"set"`
}

type cmsSignerInfo struct {
	Version                   int `asn1:"default:1"`
	IssuerAndSerialNumber     cmsIssuerAndSerial
	DigestAlgorithm           pkix.AlgorithmIdentifier
	AuthenticatedAttributes   asn1.RawValue `asn1:"optional,tag:0"`
	DigestEncryption          pkix.AlgorithmIdentifier
	EncryptedDigest           []byte
	UnauthenticatedAttributes asn1.RawValue `asn1:"optional,tag:1"`
}

// verifyCMSPKCS7 parses a BER- or DER-encoded PKCS#7/CMS SignedData structure (such as AWS EC2's
// /latest/dynamic/instance-identity/rsa2048 response) and verifies its RSA SHA-256 signature
// against signerCert over expectedContent. When encapsulated content is attached, it also
// enforces byte-for-byte equality with expectedContent.
func verifyCMSPKCS7(rawPKCS7 []byte, expectedContent []byte, signerCert *x509.Certificate) error {
	der, err := berToDER(rawPKCS7)
	if err != nil {
		return fmt.Errorf("%w: failed to normalize PKCS#7 BER to DER: %w", ErrInvalidProof, err)
	}

	sd, attachedContent, hasAttached, err := parseCMSSignedData(der)
	if err != nil {
		return err
	}
	if hasAttached && !bytes.Equal(attachedContent, expectedContent) {
		return fmt.Errorf("%w: PKCS#7 encapsulated document does not match submitted document", ErrInvalidProof)
	}

	if len(sd.SignerInfos) > maxCMSSignerInfos {
		return fmt.Errorf("%w: PKCS#7 SignedData has too many SignerInfo entries (%d > %d)", ErrInvalidProof, len(sd.SignerInfos), maxCMSSignerInfos)
	}

	contentDigest := sha256.Sum256(expectedContent)
	var lastErr error
	for _, si := range sd.SignerInfos {
		if err := verifyCMSSignature(signerCert, si, contentDigest[:]); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("%w: PKCS#7 SignedData contains no verifiable SignerInfo", ErrInvalidProof)
}

func parseCMSSignedData(der []byte) (*cmsSignedData, []byte, bool, error) {
	var ci cmsContentInfo
	rest, err := asn1.Unmarshal(der, &ci)
	if err != nil {
		return nil, nil, false, fmt.Errorf("%w: invalid CMS ContentInfo: %w", ErrInvalidProof, err)
	}
	if len(rest) != 0 {
		return nil, nil, false, fmt.Errorf("%w: trailing bytes after CMS ContentInfo", ErrInvalidProof)
	}
	if !ci.ContentType.Equal(oidSignedData) {
		return nil, nil, false, fmt.Errorf("%w: CMS ContentType is not SignedData", ErrInvalidProof)
	}

	var sd cmsSignedData
	rest, err = asn1.Unmarshal(ci.Content.Bytes, &sd)
	if err != nil {
		return nil, nil, false, fmt.Errorf("%w: invalid CMS SignedData: %w", ErrInvalidProof, err)
	}
	if len(rest) != 0 {
		return nil, nil, false, fmt.Errorf("%w: trailing bytes after CMS SignedData", ErrInvalidProof)
	}
	if len(sd.SignerInfos) == 0 {
		return nil, nil, false, fmt.Errorf("%w: CMS SignedData contains no SignerInfo", ErrInvalidProof)
	}
	if !sd.ContentInfo.ContentType.Equal(oidData) {
		return nil, nil, false, fmt.Errorf("%w: CMS encapsulated content is not id-data", ErrInvalidProof)
	}

	if len(sd.ContentInfo.Content.FullBytes) == 0 {
		return &sd, nil, false, nil
	}

	content, err := extractCMSContent(sd.ContentInfo.Content.Bytes)
	if err != nil {
		return nil, nil, false, fmt.Errorf("%w: failed to extract CMS content: %w", ErrInvalidProof, err)
	}
	return &sd, content, true, nil
}

func extractCMSContent(raw []byte) ([]byte, error) {
	var out bytes.Buffer
	if err := appendOctetStrings(&out, raw, 0); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func appendOctetStrings(out *bytes.Buffer, raw []byte, depth int) error {
	if depth > maxBERDepth {
		return fmt.Errorf("OCTET STRING nesting exceeds maximum depth")
	}
	var rv asn1.RawValue
	rest, err := asn1.Unmarshal(raw, &rv)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("unexpected trailing bytes in CMS content")
	}
	if rv.Class != asn1.ClassUniversal || rv.Tag != asn1.TagOctetString {
		return fmt.Errorf("expected OCTET STRING content, got class=%d tag=%d", rv.Class, rv.Tag)
	}
	if !rv.IsCompound {
		out.Write(rv.Bytes)
		return nil
	}
	inner := rv.Bytes
	for len(inner) > 0 {
		var child asn1.RawValue
		var err error
		inner, err = asn1.Unmarshal(inner, &child)
		if err != nil {
			return err
		}
		if err := appendOctetStrings(out, child.FullBytes, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func verifyCMSSignature(signerCert *x509.Certificate, si cmsSignerInfo, contentDigest []byte) error {
	if !si.DigestAlgorithm.Algorithm.Equal(oidDigestAlgorithmSHA256) {
		return fmt.Errorf("%w: unsupported CMS digest algorithm %s", ErrInvalidProof, si.DigestAlgorithm.Algorithm.String())
	}
	if !si.DigestEncryption.Algorithm.Equal(oidEncryptionAlgorithmRSAWithSHA256) &&
		!si.DigestEncryption.Algorithm.Equal(oidEncryptionAlgorithmRSA) {
		return fmt.Errorf("%w: unsupported CMS signature algorithm %s", ErrInvalidProof, si.DigestEncryption.Algorithm.String())
	}

	rsaPub, ok := signerCert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return fmt.Errorf("%w: signing certificate does not contain an RSA public key", ErrUntrustedSigner)
	}

	// If authenticatedAttributes (signedAttrs) are present, verify contentType and messageDigest,
	// then verify the RSA signature over the DER SET encoding of signedAttrs (RFC 5652 Section 5.4).
	// Check FullBytes rather than Bytes so an explicit empty [0] wrapper is rejected as malformed
	// signedAttrs instead of falling back to the direct-signature path.
	if len(si.AuthenticatedAttributes.FullBytes) > 0 {
		if err := verifyAuthenticatedAttributes(si.AuthenticatedAttributes.Bytes, contentDigest); err != nil {
			return err
		}
		setBytes, err := asn1.Marshal(asn1.RawValue{
			Class:      asn1.ClassUniversal,
			Tag:        asn1.TagSet,
			IsCompound: true,
			Bytes:      si.AuthenticatedAttributes.Bytes,
		})
		if err != nil {
			return fmt.Errorf("%w: failed to re-encode signedAttrs SET: %w", ErrInvalidProof, err)
		}
		attrDigest := sha256.Sum256(setBytes)
		if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, attrDigest[:], si.EncryptedDigest); err != nil {
			return fmt.Errorf("%w: CMS signedAttrs signature verification failed: %w", ErrInvalidProof, err)
		}
		return nil
	}

	if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, contentDigest, si.EncryptedDigest); err != nil {
		return fmt.Errorf("%w: CMS signature verification failed: %w", ErrInvalidProof, err)
	}
	return nil
}

func verifyAuthenticatedAttributes(attrsBytes []byte, expectedDigest []byte) error {
	var seenDigest bool
	var seenContentType bool
	rest := attrsBytes
	for len(rest) > 0 {
		var attr cmsAttribute
		var err error
		rest, err = asn1.Unmarshal(rest, &attr)
		if err != nil {
			return fmt.Errorf("%w: invalid CMS authenticated attribute: %w", ErrInvalidProof, err)
		}
		switch {
		case attr.Type.Equal(oidAttributeMessageDigest):
			if seenDigest {
				return fmt.Errorf("%w: duplicate CMS messageDigest attribute", ErrInvalidProof)
			}
			var digest []byte
			valRest, err := asn1.Unmarshal(attr.Value.Bytes, &digest)
			if err != nil || len(valRest) != 0 {
				return fmt.Errorf("%w: invalid CMS messageDigest attribute", ErrInvalidProof)
			}
			if !bytes.Equal(digest, expectedDigest) {
				return fmt.Errorf("%w: CMS messageDigest attribute does not match content digest", ErrInvalidProof)
			}
			seenDigest = true

		case attr.Type.Equal(oidAttributeContentType):
			if seenContentType {
				return fmt.Errorf("%w: duplicate CMS contentType attribute", ErrInvalidProof)
			}
			var contentType asn1.ObjectIdentifier
			valRest, err := asn1.Unmarshal(attr.Value.Bytes, &contentType)
			if err != nil || len(valRest) != 0 {
				return fmt.Errorf("%w: invalid CMS contentType attribute", ErrInvalidProof)
			}
			if !contentType.Equal(oidData) {
				return fmt.Errorf("%w: CMS contentType attribute %s is not id-data", ErrInvalidProof, contentType.String())
			}
			seenContentType = true
		}
	}
	if !seenDigest {
		return fmt.Errorf("%w: CMS authenticated attributes missing required messageDigest", ErrInvalidProof)
	}
	if !seenContentType {
		return fmt.Errorf("%w: CMS authenticated attributes missing required contentType", ErrInvalidProof)
	}
	return nil
}

// berToDER converts a single ASN.1 BER element (including indefinite-length constructed encodings
// produced by OpenSSL streaming CMS/PKCS#7 encoders) into canonical definite-length DER using
// a bounded two-pass sizing + single-buffer write to avoid per-level intermediate buffer copies.
func berToDER(ber []byte) ([]byte, error) {
	if len(ber) == 0 {
		return nil, fmt.Errorf("empty BER input")
	}
	if len(ber) > maxPKCS7ProofBytes {
		return nil, fmt.Errorf("BER input exceeds maximum size %d bytes", maxPKCS7ProofBytes)
	}
	var contentLengths []int
	consumed, derLen, err := measureBERElement(ber, 0, &contentLengths)
	if err != nil {
		return nil, err
	}
	if consumed != len(ber) {
		return nil, fmt.Errorf("trailing bytes after ASN.1 element: consumed %d of %d", consumed, len(ber))
	}
	if derLen > maxPKCS7ProofBytes {
		return nil, fmt.Errorf("normalized DER output exceeds maximum size %d bytes", maxPKCS7ProofBytes)
	}
	out := make([]byte, 0, derLen)
	cursor := 0
	writeConsumed, err := writeBERElement(ber, &out, 0, contentLengths, &cursor)
	if err != nil {
		return nil, err
	}
	if writeConsumed != consumed || len(out) != derLen {
		return nil, fmt.Errorf("internal BER normalization length mismatch")
	}
	return out, nil
}

func parseBERTag(data []byte) (tagEnd int, constructed bool, err error) {
	if len(data) < 2 {
		return 0, false, fmt.Errorf("truncated ASN.1 TLV")
	}
	tagEnd = 1
	b0 := data[0]
	constructed = (b0 & 0x20) != 0
	if (b0 & 0x1f) == 0x1f {
		// High-tag-number form.
		for {
			if tagEnd >= len(data) || tagEnd > 8 {
				return 0, false, fmt.Errorf("truncated or oversized ASN.1 high tag")
			}
			b := data[tagEnd]
			tagEnd++
			if (b & 0x80) == 0 {
				break
			}
		}
	}
	if tagEnd >= len(data) {
		return 0, false, fmt.Errorf("missing ASN.1 length byte")
	}
	return tagEnd, constructed, nil
}

func parseBERLength(data []byte, tagEnd int, constructed bool) (pos int, valueLen int, indefinite bool, err error) {
	lenByte := data[tagEnd]
	pos = tagEnd + 1
	switch {
	case lenByte < 0x80:
		l := int(lenByte)
		if l > len(data)-pos {
			return 0, 0, false, fmt.Errorf("truncated ASN.1 value: need %d bytes, have %d", l, len(data)-pos)
		}
		return pos, l, false, nil
	case lenByte == 0x80:
		if !constructed {
			return 0, 0, false, fmt.Errorf("indefinite length is not valid for primitive ASN.1 type")
		}
		return pos, 0, true, nil
	default:
		numOctets := int(lenByte & 0x7f)
		if numOctets == 0 || numOctets > 4 || numOctets > len(data)-pos {
			return 0, 0, false, fmt.Errorf("invalid ASN.1 long-form length octets: %d", numOctets)
		}
		l := 0
		for i := 0; i < numOctets; i++ {
			l = (l << 8) | int(data[pos+i])
		}
		pos += numOctets
		if l < 0 || l > len(data)-pos {
			return 0, 0, false, fmt.Errorf("truncated ASN.1 long-form value: need %d bytes, have %d", l, len(data)-pos)
		}
		return pos, l, false, nil
	}
}

func measureBERElement(data []byte, depth int, contentLengths *[]int) (consumed int, derLen int, err error) {
	if depth > maxBERDepth {
		return 0, 0, fmt.Errorf("ASN.1 nesting exceeds maximum depth %d", maxBERDepth)
	}
	tagEnd, constructed, err := parseBERTag(data)
	if err != nil {
		return 0, 0, err
	}
	pos, valueLen, indefinite, err := parseBERLength(data, tagEnd, constructed)
	if err != nil {
		return 0, 0, err
	}

	if indefinite {
		slot := len(*contentLengths)
		*contentLengths = append(*contentLengths, 0)
		childrenDERLen := 0
		foundEOC := false
		for pos < len(data) {
			if pos+1 < len(data) && data[pos] == 0x00 && data[pos+1] == 0x00 {
				pos += 2
				foundEOC = true
				break
			}
			n, childLen, err := measureBERElement(data[pos:], depth+1, contentLengths)
			if err != nil {
				return 0, 0, err
			}
			pos += n
			childrenDERLen += childLen
			if childrenDERLen > maxPKCS7ProofBytes {
				return 0, 0, fmt.Errorf("normalized DER output exceeds maximum size %d bytes", maxPKCS7ProofBytes)
			}
		}
		if !foundEOC {
			return 0, 0, fmt.Errorf("unterminated indefinite-length ASN.1 element")
		}
		(*contentLengths)[slot] = childrenDERLen
		totalLen := tagEnd + derLengthSize(childrenDERLen) + childrenDERLen
		if totalLen > maxPKCS7ProofBytes {
			return 0, 0, fmt.Errorf("normalized DER output exceeds maximum size %d bytes", maxPKCS7ProofBytes)
		}
		return pos, totalLen, nil
	}

	end := pos + valueLen
	if !constructed {
		totalLen := tagEnd + derLengthSize(valueLen) + valueLen
		if totalLen > maxPKCS7ProofBytes {
			return 0, 0, fmt.Errorf("normalized DER output exceeds maximum size %d bytes", maxPKCS7ProofBytes)
		}
		return end, totalLen, nil
	}

	slot := len(*contentLengths)
	*contentLengths = append(*contentLengths, 0)
	value := data[pos:end]
	childrenDERLen := 0
	for childPos := 0; childPos < len(value); {
		n, childLen, err := measureBERElement(value[childPos:], depth+1, contentLengths)
		if err != nil {
			return 0, 0, err
		}
		childPos += n
		childrenDERLen += childLen
		if childrenDERLen > maxPKCS7ProofBytes {
			return 0, 0, fmt.Errorf("normalized DER output exceeds maximum size %d bytes", maxPKCS7ProofBytes)
		}
	}
	(*contentLengths)[slot] = childrenDERLen
	totalLen := tagEnd + derLengthSize(childrenDERLen) + childrenDERLen
	if totalLen > maxPKCS7ProofBytes {
		return 0, 0, fmt.Errorf("normalized DER output exceeds maximum size %d bytes", maxPKCS7ProofBytes)
	}
	return end, totalLen, nil
}

func writeBERElement(data []byte, out *[]byte, depth int, contentLengths []int, cursor *int) (int, error) {
	if depth > maxBERDepth {
		return 0, fmt.Errorf("ASN.1 nesting exceeds maximum depth %d", maxBERDepth)
	}
	tagEnd, constructed, err := parseBERTag(data)
	if err != nil {
		return 0, err
	}
	pos, valueLen, indefinite, err := parseBERLength(data, tagEnd, constructed)
	if err != nil {
		return 0, err
	}

	if indefinite {
		if *cursor >= len(contentLengths) {
			return 0, fmt.Errorf("internal BER length table underflow")
		}
		childrenDERLen := contentLengths[*cursor]
		*cursor++
		*out = append(*out, data[:tagEnd]...)
		appendDERLength(out, childrenDERLen)
		for pos < len(data) {
			if pos+1 < len(data) && data[pos] == 0x00 && data[pos+1] == 0x00 {
				pos += 2
				return pos, nil
			}
			n, err := writeBERElement(data[pos:], out, depth+1, contentLengths, cursor)
			if err != nil {
				return 0, err
			}
			pos += n
		}
		return 0, fmt.Errorf("unterminated indefinite-length ASN.1 element")
	}

	end := pos + valueLen
	if !constructed {
		*out = append(*out, data[:tagEnd]...)
		appendDERLength(out, valueLen)
		*out = append(*out, data[pos:end]...)
		return end, nil
	}

	if *cursor >= len(contentLengths) {
		return 0, fmt.Errorf("internal BER length table underflow")
	}
	childrenDERLen := contentLengths[*cursor]
	*cursor++
	*out = append(*out, data[:tagEnd]...)
	appendDERLength(out, childrenDERLen)
	value := data[pos:end]
	for childPos := 0; childPos < len(value); {
		n, err := writeBERElement(value[childPos:], out, depth+1, contentLengths, cursor)
		if err != nil {
			return 0, err
		}
		childPos += n
	}
	return end, nil
}

func derLengthSize(length int) int {
	if length < 0x80 {
		return 1
	}
	n := 1
	for v := length; v > 0; v >>= 8 {
		n++
	}
	return n
}

func appendDERLength(out *[]byte, length int) {
	if length < 0x80 {
		*out = append(*out, byte(length))
		return
	}
	var buf [4]byte
	n := 0
	for v := length; v > 0; v >>= 8 {
		n++
		buf[4-n] = byte(v & 0xff)
	}
	*out = append(*out, byte(0x80|n))
	*out = append(*out, buf[4-n:]...)
}
