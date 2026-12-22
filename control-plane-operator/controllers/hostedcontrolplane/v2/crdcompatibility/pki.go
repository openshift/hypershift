package crdcompatibility

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/pki"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	crdRegistration         = "openshift-compatibility-requirements-apiextensions-k8s-io-v1-customresourcedefinition-validation"
	requirementRegistration = "openshift-compatibility-requirements-apiextensions-openshift-io-v1-compatibilityrequirement-validation"
	servingSecret           = ComponentName + "-serving-cert"
	trustConfigMap          = ComponentName + "-trust"
	bundleKey               = "ca-bundle.crt"
	guestKubeconfigSecret   = ComponentName + "-service-account-kubeconfig"
)

// reconcileGuestKubeconfig uses the same renewable service-account identity as
// other hosted components, but prepares it before the checker Deployment exists.
func reconcileGuestKubeconfig(cp component.ControlPlaneContext) error {
	csrSigner := manifests.CSRSignerCASecret(cp.HCP.Namespace)
	if err := cp.Client.Get(cp, client.ObjectKeyFromObject(csrSigner), csrSigner); err != nil {
		return err
	}
	rootCA := manifests.RootCASecret(cp.HCP.Namespace)
	if err := cp.Client.Get(cp, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		return err
	}
	ca := &corev1.ConfigMap{Data: map[string]string{
		certs.CASignerCertMapKey: string(rootCA.Data[certs.CASignerCertMapKey]),
	}}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: guestKubeconfigSecret},
		Type:       corev1.SecretTypeOpaque,
	}
	if err := cp.Client.Get(cp, client.ObjectKeyFromObject(secret), secret); client.IgnoreNotFound(err) != nil {
		return err
	}
	if !cp.OmitOwnerReference {
		config.OwnerRefFrom(cp.HCP).ApplyTo(secret)
	}
	if err := pki.ReconcileServiceAccountKubeconfig(secret, csrSigner, ca, cp.HCP, GuestNamespace, HostedAccount); err != nil {
		return err
	}
	_, err := cp.ApplyManifest(cp, cp.Client, secret)
	return err
}

// validatePKI prevents legacy shutdown when required material is missing,
// including when PKI is supplied by an external controller.
func validatePKI(cp component.ControlPlaneContext) error {
	for _, entry := range []struct {
		name string
		keys []string
	}{
		{servingSecret, []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey}},
		{guestKubeconfigSecret, []string{config.KubeconfigKey}},
	} {
		secret := &corev1.Secret{}
		if err := cp.Client.Get(cp, client.ObjectKey{Namespace: cp.HCP.Namespace, Name: entry.name}, secret); err != nil {
			return fmt.Errorf("read checker Secret %s: %w", entry.name, err)
		}
		for _, key := range entry.keys {
			if len(secret.Data[key]) == 0 {
				return fmt.Errorf("checker Secret %s is missing %s", entry.name, key)
			}
		}
	}
	trust := &corev1.ConfigMap{}
	if err := cp.Client.Get(cp, client.ObjectKey{Namespace: cp.HCP.Namespace, Name: trustConfigMap}, trust); err != nil {
		return fmt.Errorf("read checker trust bundle: %w", err)
	}
	if trust.Data[bundleKey] == "" {
		return fmt.Errorf("checker ConfigMap %s is missing %s", trustConfigMap, bundleKey)
	}
	return nil
}

func reconcileServingPKI(cp component.ControlPlaneContext, guest client.Reader) error {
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
	if !cp.OmitOwnerReference {
		owner.ApplyTo(trust)
	}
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
			registrations, err := readRegistrations(cp, guest)
			if err != nil {
				return fmt.Errorf("read guest webhook registrations: %w", err)
			}
			if !registrations.trustsCA(webhookOrigin(cp.HCP.Namespace), current) {
				return nil
			}
			delete(leaf.Data, corev1.TLSCertKey)
		}
	}
	if !cp.OmitOwnerReference {
		owner.ApplyTo(leaf)
	}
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

type webhookRegistrations struct {
	validating admissionv1.ValidatingWebhookConfigurationList
	mutating   admissionv1.MutatingWebhookConfigurationList
}

func readRegistrations(ctx context.Context, guest client.Reader) (*webhookRegistrations, error) {
	r := &webhookRegistrations{}
	if err := guest.List(ctx, &r.validating); err != nil {
		return nil, err
	}
	if err := guest.List(ctx, &r.mutating); err != nil {
		return nil, err
	}
	return r, nil
}

func isHosted(config admissionv1.WebhookClientConfig, origin string) bool {
	return config.URL != nil && strings.HasPrefix(*config.URL, origin+"/")
}
