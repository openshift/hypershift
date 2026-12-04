package crdcompatibility

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	servingSecret  = ComponentName + "-serving-cert"
	trustConfigMap = ComponentName + "-trust"
	bundleKey      = "ca-bundle.crt"
)

func reconcileServingPKI(cp component.ControlPlaneContext, registrations *webhookRegistrations) error {
	if cp.SkipCertificateSigning {
		return nil
	}
	signer := manifests.RootCASecret(cp.HCP.Namespace)
	if err := cp.Client.Get(cp, client.ObjectKeyFromObject(signer), signer); err != nil {
		return err
	}
	currentCA := signer.Data[certs.CASignerCertMapKey]
	current, err := certs.PemToCertificate(currentCA)
	if err != nil {
		return fmt.Errorf("parse webhook signer: %w", err)
	}
	owner := config.OwnerRefFrom(cp.HCP)
	trust := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: trustConfigMap}}
	if err := cp.Client.Get(cp, client.ObjectKeyFromObject(trust), trust); client.IgnoreNotFound(err) != nil {
		return err
	}
	owner.ApplyTo(trust)
	bundle := []byte(trust.Data[bundleKey])
	if !bundleHasCA(bundle, current) {
		bundle = append(bundle, currentCA...)
		trust.Data = map[string]string{bundleKey: string(bundle)}
		if _, err := cp.ApplyManifest(cp, cp.Client, trust); err != nil {
			return err
		}
	}

	leaf := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: servingSecret}}
	if err := cp.Client.Get(cp, client.ObjectKeyFromObject(leaf), leaf); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if previous := leaf.Data[corev1.TLSCertKey]; len(previous) > 0 {
		cert, err := certs.PemToCertificate(previous)
		if err != nil {
			return err
		}
		if cert.CheckSignatureFrom(current) != nil {
			// Publish overlapping trust first. Existing Pods hot-read this bundle;
			// don't rotate the leaf until the checker has propagated it to admission.
			if !registrations.trustsCA(webhookOrigin(cp.HCP.Namespace), current) {
				return nil
			}
			delete(leaf.Data, corev1.TLSCertKey)
		}
	}
	owner.ApplyTo(leaf)
	leaf.Type = corev1.SecretTypeTLS
	if err := certs.ReconcileSignedCert(leaf, signer, ComponentName, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		corev1.TLSCertKey, corev1.TLSPrivateKeyKey, "", []string{serviceDNS(cp.HCP.Namespace)}, nil); err != nil {
		return err
	}
	_, err = cp.ApplyManifest(cp, cp.Client, leaf)
	return err
}

func bundleHasCA(bundle []byte, ca *x509.Certificate) bool {
	for len(bundle) > 0 {
		block, rest := pem.Decode(bundle)
		if block == nil {
			return false
		}
		if block.Type == "CERTIFICATE" && bytes.Equal(block.Bytes, ca.Raw) {
			return true
		}
		bundle = rest
	}
	return false
}

func (r *webhookRegistrations) trustsCA(origin string, ca *x509.Certificate) bool {
	// Require both static registrations as positive evidence: no registrations
	// may mean that the checker hasn't started or hasn't propagated the bundle.
	requirement, crd := false, false
	for _, conf := range r.validating.Items {
		for _, w := range conf.Webhooks {
			if !isHosted(w.ClientConfig, origin) {
				continue
			}
			if !bundleHasCA(w.ClientConfig.CABundle, ca) {
				return false
			}
			requirement = requirement || conf.Name == requirementRegistration
			crd = crd || conf.Name == crdRegistration
		}
	}
	for _, conf := range r.mutating.Items {
		for _, w := range conf.Webhooks {
			if isHosted(w.ClientConfig, origin) && !bundleHasCA(w.ClientConfig.CABundle, ca) {
				return false
			}
		}
	}
	return requirement && crd
}
