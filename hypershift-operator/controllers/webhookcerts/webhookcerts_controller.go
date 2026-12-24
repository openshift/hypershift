/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package webhookcerts

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/upsert"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/go-logr/logr"
)

const (
	// CASecretName is the name of the Secret containing the self-signed CA used to sign webhook serving certs.
	CASecretName = "webhook-serving-ca"
	// ServingCertSecretName is the name of the Secret containing the serving cert for the webhook server.
	ServingCertSecretName = "manager-serving-cert"

	requeueInterval = 12 * time.Hour

	// service-ca annotations used on the operator Service to trigger cert generation.
	serviceCABetaAnnotation  = "service.beta.openshift.io/serving-cert-secret-name"
	serviceCAAlphaAnnotation = "service.alpha.openshift.io/serving-cert-secret-name"

	// service-ca annotations placed on secrets it creates.
	originatingServiceBetaAnnotation  = "service.beta.openshift.io/originating-service-name"
	originatingServiceAlphaAnnotation = "service.alpha.openshift.io/originating-service-name"

	// service-ca annotation on webhook configs and CRDs that triggers CA bundle injection.
	injectCABundleAnnotation = "service.beta.openshift.io/inject-cabundle"

	webhookConfigName = "hypershift.openshift.io"
)

// crdConversionCABundleBootstrapBackoff bounds the conflict retries of EnsureCRDConversionWebhookCABundles:
// up to 10 attempts with at most about 16.5s of jittered waiting between them. Cap is deliberately unset,
// because once a delay would exceed Cap, wait.Backoff sets the remaining steps to zero and ends the retries early.
var crdConversionCABundleBootstrapBackoff = wait.Backoff{
	Steps:    10,
	Duration: 200 * time.Millisecond,
	Factor:   1.5,
	Jitter:   0.1,
}

// WebhookCertReconciler reconciles the self-managed webhook CA and serving cert.
// It is used on non-OpenShift clusters where the service-ca operator is not available.
type WebhookCertReconciler struct {
	Client         client.Client
	Namespace      string
	ServiceName    string
	createOrUpdate upsert.CreateOrUpdateFN
}

func (r *WebhookCertReconciler) SetupWithManager(mgr ctrl.Manager, createOrUpdate upsert.CreateOrUpdateProvider) error {
	r.Client = mgr.GetClient()
	r.createOrUpdate = createOrUpdate.CreateOrUpdate

	return ctrl.NewControllerManagedBy(mgr).
		Named("webhookcerts").
		For(&corev1.Secret{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == r.Namespace &&
				(o.GetName() == CASecretName || o.GetName() == ServingCertSecretName)
		}))).
		// Watch CRDs whose conversion webhook targets the operator Service so that caBundle drift
		// (for example, re-injection by the service-ca operator) is corrected without waiting for
		// the periodic requeue.
		Watches(&apiextensionsv1.CustomResourceDefinition{},
			handler.EnqueueRequestsFromMapFunc(r.mapCRDToReconcileRequests),
			builder.WithPredicates(r.operatorConversionCRDPredicate())).
		Complete(r)
}

// operatorConversionCRDPredicate selects CRDs whose conversion webhook is served by the operator Service.
// Create and generic events are selected for every such CRD. Delete events are ignored, because a
// reconcile cannot act on a CRD that no longer exists. Update events are selected only when they can
// require a patch: the CRD was retargeted to the operator Service, its conversion webhook caBundle
// changed, or the service-ca inject-cabundle annotation was added. Status-only and other unrelated
// updates are ignored.
func (r *WebhookCertReconciler) operatorConversionCRDPredicate() predicate.Predicate {
	operatorCRD := func(o client.Object) (*apiextensionsv1.CustomResourceDefinition, bool) {
		crd, ok := o.(*apiextensionsv1.CustomResourceDefinition)
		if !ok || !conversionWebhookTargetsService(crd, r.Namespace, r.ServiceName) {
			return nil, false
		}
		return crd, true
	}
	targetsOperator := func(o client.Object) bool {
		_, ok := operatorCRD(o)
		return ok
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return targetsOperator(e.Object) },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return targetsOperator(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			newCRD, ok := operatorCRD(e.ObjectNew)
			if !ok {
				return false
			}
			// A CRD that did not target the operator Service before (or an unknown old object) was retargeted to it.
			oldCRD, ok := operatorCRD(e.ObjectOld)
			if !ok {
				return true
			}
			if !bytes.Equal(oldCRD.Spec.Conversion.Webhook.ClientConfig.CABundle, newCRD.Spec.Conversion.Webhook.ClientConfig.CABundle) {
				return true
			}
			_, hadInjectAnnotation := oldCRD.Annotations[injectCABundleAnnotation]
			_, hasInjectAnnotation := newCRD.Annotations[injectCABundleAnnotation]
			return hasInjectAnnotation && !hadInjectAnnotation
		},
	}
}

// mapCRDToReconcileRequests maps a CRD event to the reconcile key used for the webhook CA Secret.
// Reconcile does not depend on the request, so all events coalesce on this single key.
func (r *WebhookCertReconciler) mapCRDToReconcileRequests(_ context.Context, _ client.Object) []ctrl.Request {
	return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: r.Namespace, Name: CASecretName}}}
}

func (r *WebhookCertReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// 0. Handle upgrade from service-ca managed certs.
	// On existing OpenShift clusters, the service-ca operator may have created the
	// serving cert secret and annotated the Service. We must remove these before
	// reconciling our own certs, otherwise service-ca will keep overwriting the secret
	// with a cert signed by a different CA than the one we inject into webhook configs.
	if err := r.removeServiceCAResources(ctx, log); err != nil {
		return ctrl.Result{}, err
	}

	// 1. Reconcile the self-signed CA.
	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      CASecretName,
			Namespace: r.Namespace,
		},
	}
	if _, err := r.createOrUpdate(ctx, r.Client, caSecret, func() error {
		if len(caSecret.Data[certs.CASignerCertMapKey]) == 0 && len(caSecret.Data[certs.CASignerKeyMapKey]) == 0 {
			caSecret.Type = corev1.SecretTypeOpaque
			return certs.ReconcileSelfSignedCA(caSecret, "hypershift-webhook-ca", "openshift")
		}
		return nil
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile webhook CA secret: %w", err)
	}

	// 2. Reconcile the serving cert signed by the CA.
	servingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ServingCertSecretName,
			Namespace: r.Namespace,
		},
	}
	if _, err := r.createOrUpdate(ctx, r.Client, servingSecret, func() error {
		servingSecret.Type = corev1.SecretTypeTLS
		return reconcileWebhookServingCert(servingSecret, caSecret, r.Namespace, r.ServiceName)
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile webhook serving cert: %w", err)
	}

	// 3. Patch caBundle on CRDs with conversion webhooks.
	caBundle := caSecret.Data[certs.CASignerCertMapKey]
	crdErr := r.patchCRDsCABundle(ctx, caBundle)
	if crdErr != nil {
		crdErr = fmt.Errorf("failed to patch CRD caBundle: %w", crdErr)
	}

	// 4. Patch caBundle on webhook configurations. They do not depend on the CRDs, so they are updated
	// even when patching the CRDs failed; the CRD error is returned afterwards so that it is retried.
	if err := r.patchWebhookConfigsCABundle(ctx, caBundle); err != nil {
		return ctrl.Result{}, errors.Join(crdErr, fmt.Errorf("failed to patch webhook config caBundle: %w", err))
	}
	if crdErr != nil {
		return ctrl.Result{}, crdErr
	}

	log.Info("Webhook certs reconciled", "requeueAfter", requeueInterval)
	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

// patchCRDsCABundle patches the caBundle on all CRDs whose conversion webhook points to our service
// and removes the service-ca inject-cabundle annotation from them.
func (r *WebhookCertReconciler) patchCRDsCABundle(ctx context.Context, caBundle []byte) error {
	return patchCRDConversionWebhookCABundles(ctx, r.Client, r.Namespace, r.ServiceName, caBundle)
}

// removeInjectCABundleAnnotation removes the service-ca inject-cabundle annotation from
// webhook configurations so the service-ca operator stops overwriting our self-managed caBundle.
func (r *WebhookCertReconciler) removeInjectCABundleAnnotation(ctx context.Context, log logr.Logger) error {
	mwc := &admissionregistrationv1.MutatingWebhookConfiguration{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: webhookConfigName}, mwc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get MutatingWebhookConfiguration: %w", err)
		}
	} else if _, ok := mwc.Annotations[injectCABundleAnnotation]; ok {
		delete(mwc.Annotations, injectCABundleAnnotation)
		if err := r.Client.Update(ctx, mwc); err != nil {
			return fmt.Errorf("failed to remove %s annotation from MutatingWebhookConfiguration: %w", injectCABundleAnnotation, err)
		}
		log.Info("Removed inject-cabundle annotation from MutatingWebhookConfiguration")
	}

	vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: webhookConfigName}, vwc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get ValidatingWebhookConfiguration: %w", err)
		}
	} else if _, ok := vwc.Annotations[injectCABundleAnnotation]; ok {
		delete(vwc.Annotations, injectCABundleAnnotation)
		if err := r.Client.Update(ctx, vwc); err != nil {
			return fmt.Errorf("failed to remove %s annotation from ValidatingWebhookConfiguration: %w", injectCABundleAnnotation, err)
		}
		log.Info("Removed inject-cabundle annotation from ValidatingWebhookConfiguration")
	}

	return nil
}

// patchWebhookConfigsCABundle patches the caBundle on MutatingWebhookConfiguration and ValidatingWebhookConfiguration
// resources named hypershift.openshift.io.
func (r *WebhookCertReconciler) patchWebhookConfigsCABundle(ctx context.Context, caBundle []byte) error {
	// An empty caBundle would leave the API server unable to verify the operator's webhook serving certificate.
	if len(caBundle) == 0 {
		return fmt.Errorf("refusing to patch webhook configurations with an empty caBundle")
	}

	// Patch MutatingWebhookConfiguration
	mwc := &admissionregistrationv1.MutatingWebhookConfiguration{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: webhookConfigName}, mwc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get MutatingWebhookConfiguration: %w", err)
		}
	} else {
		needsPatch := false
		for i := range mwc.Webhooks {
			if !bytes.Equal(mwc.Webhooks[i].ClientConfig.CABundle, caBundle) {
				needsPatch = true
				mwc.Webhooks[i].ClientConfig.CABundle = caBundle
			}
		}
		if needsPatch {
			if err := r.Client.Update(ctx, mwc); err != nil {
				return fmt.Errorf("failed to update MutatingWebhookConfiguration: %w", err)
			}
		}
	}

	// Patch ValidatingWebhookConfiguration
	vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: webhookConfigName}, vwc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get ValidatingWebhookConfiguration: %w", err)
		}
	} else {
		needsPatch := false
		for i := range vwc.Webhooks {
			if !bytes.Equal(vwc.Webhooks[i].ClientConfig.CABundle, caBundle) {
				needsPatch = true
				vwc.Webhooks[i].ClientConfig.CABundle = caBundle
			}
		}
		if needsPatch {
			if err := r.Client.Update(ctx, vwc); err != nil {
				return fmt.Errorf("failed to update ValidatingWebhookConfiguration: %w", err)
			}
		}
	}

	return nil
}

// removeServiceCAResources handles the upgrade from service-ca managed certs to self-managed certs.
// It removes the service-ca annotations from the operator Service and deletes the serving cert
// secret if it was created by service-ca, so the reconciler can recreate it with the self-managed CA.
func (r *WebhookCertReconciler) removeServiceCAResources(ctx context.Context, log logr.Logger) error {
	svc := &corev1.Service{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: r.ServiceName}, svc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get operator service: %w", err)
		}
	} else {
		changed := false
		for _, annotation := range []string{serviceCABetaAnnotation, serviceCAAlphaAnnotation} {
			if _, ok := svc.Annotations[annotation]; ok {
				delete(svc.Annotations, annotation)
				changed = true
			}
		}
		if changed {
			if err := r.Client.Update(ctx, svc); err != nil {
				return fmt.Errorf("failed to remove service-ca annotations from operator service: %w", err)
			}
			log.Info("Removed service-ca annotations from operator service")
		}
	}

	// Remove the inject-cabundle annotation from webhook configurations so the
	// service-ca operator stops overwriting the caBundle we manage ourselves.
	if err := r.removeInjectCABundleAnnotation(ctx, log); err != nil {
		return err
	}

	// If the existing serving cert secret was created by service-ca, delete it
	// so we can recreate it signed by our self-managed CA.
	existingSecret := &corev1.Secret{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: ServingCertSecretName}, existingSecret); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get existing serving cert secret: %w", err)
		}
	} else if isServiceCAManaged(existingSecret) {
		if err := r.Client.Delete(ctx, existingSecret); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete service-ca managed serving cert secret: %w", err)
		}
		log.Info("Deleted service-ca managed serving cert secret")
	}

	return nil
}

// isServiceCAManaged returns true if the secret was created by the service-ca operator.
func isServiceCAManaged(secret *corev1.Secret) bool {
	if secret.Annotations == nil {
		return false
	}
	_, hasBeta := secret.Annotations[originatingServiceBetaAnnotation]
	_, hasAlpha := secret.Annotations[originatingServiceAlphaAnnotation]
	return hasBeta || hasAlpha
}

// webhookDNSNames returns the DNS names for the webhook serving cert.
func webhookDNSNames(serviceName, namespace string) []string {
	return []string{
		fmt.Sprintf("%s.%s.svc", serviceName, namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", serviceName, namespace),
	}
}

// GenerateInitialWebhookCerts generates the CA and serving cert secrets for use at install time.
// It also returns the CA bundle bytes for injection into CRDs and webhook configs.
func GenerateInitialWebhookCerts(namespace, serviceName string) (*corev1.Secret, *corev1.Secret, []byte, error) {
	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      CASecretName,
			Namespace: namespace,
		},
		Data: map[string][]byte{},
	}
	if err := certs.ReconcileSelfSignedCA(caSecret, "hypershift-webhook-ca", "openshift"); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to generate webhook CA: %w", err)
	}

	dnsNames := webhookDNSNames(serviceName, namespace)
	servingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ServingCertSecretName,
			Namespace: namespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{},
	}
	if err := certs.ReconcileSignedCert(
		servingSecret,
		caSecret,
		"hypershift-operator",
		[]string{"openshift"},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey,
		"",
		dnsNames,
		nil,
	); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to generate webhook serving cert: %w", err)
	}

	caBundle := caSecret.Data[certs.CASignerCertMapKey]
	return caSecret, servingSecret, caBundle, nil
}

// EnsureWebhookCerts initializes missing or both-empty CAs and repairs serving certificates before startup projection and trust publication.
// It preserves nonempty CA material, propagates read errors, and retries creation/update conflicts from fresh reads.
func EnsureWebhookCerts(ctx context.Context, c client.Client, namespace, serviceName string) error {
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: CASecretName, Namespace: namespace}}
		if err := c.Get(ctx, client.ObjectKeyFromObject(ca), ca); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("read webhook CA: %w", err)
			}
		}
		if len(ca.Data[certs.CASignerCertMapKey]) == 0 && len(ca.Data[certs.CASignerKeyMapKey]) == 0 {
			if err := certs.ReconcileSelfSignedCA(ca, "hypershift-webhook-ca", "openshift"); err != nil {
				return err
			}
			ca.Type = corev1.SecretTypeOpaque
			if ca.ResourceVersion == "" {
				if err := c.Create(ctx, ca); err != nil {
					return fmt.Errorf("create webhook CA: %w", err)
				}
			} else if err := c.Update(ctx, ca); err != nil {
				return fmt.Errorf("initialize webhook CA: %w", err)
			}
		}
		serving := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ServingCertSecretName, Namespace: namespace}}
		if err := c.Get(ctx, client.ObjectKeyFromObject(serving), serving); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("read webhook serving certificate: %w", err)
		}
		original := serving.DeepCopy()
		if err := reconcileWebhookServingCert(serving, ca, namespace, serviceName); err != nil {
			return err
		}
		serving.Type = corev1.SecretTypeTLS
		if serving.ResourceVersion == "" {
			return c.Create(ctx, serving)
		}
		if apiequality.Semantic.DeepEqual(original, serving) {
			return nil
		}
		return c.Update(ctx, serving)
	})
}

// EnsureLegacyServiceCAMigration handles the migration from service-ca managed certs to self-managed certs
// during bootstrap. This must be called before patching CRD bundles to avoid a situation where:
//   - A legacy service-ca serving cert exists alongside a self-managed CA
//   - CRD bundles get patched to trust the self-managed CA
//   - But the webhook still serves the service-ca cert
//   - Conversion-dependent informers fail to sync, preventing the webhookcerts controller from starting
//
// This function removes service-ca annotations and deletes service-ca managed serving certs so the
// webhook will serve a cert signed by the self-managed CA that matches the patched CRD bundles.
func EnsureLegacyServiceCAMigration(ctx context.Context, c client.Client, namespace, serviceName string) error {
	log := ctrl.LoggerFrom(ctx).WithName("service-ca-migration-bootstrap")

	// Remove service-ca annotations from the operator Service.
	svc := &corev1.Service{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: serviceName}, svc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get operator service: %w", err)
		}
	} else {
		changed := false
		for _, annotation := range []string{serviceCABetaAnnotation, serviceCAAlphaAnnotation} {
			if _, ok := svc.Annotations[annotation]; ok {
				delete(svc.Annotations, annotation)
				changed = true
			}
		}
		if changed {
			if err := c.Update(ctx, svc); err != nil {
				return fmt.Errorf("failed to remove service-ca annotations from operator service: %w", err)
			}
			log.Info("Removed service-ca annotations from operator service")
		}
	}

	// Remove inject-cabundle annotation from webhook configurations.
	if err := removeInjectCABundleAnnotationBootstrap(ctx, c, log); err != nil {
		return err
	}

	// Delete service-ca managed serving cert so it will be recreated with the self-managed CA.
	existingSecret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ServingCertSecretName}, existingSecret); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get existing serving cert secret: %w", err)
		}
	} else if isServiceCAManaged(existingSecret) {
		if err := c.Delete(ctx, existingSecret); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete service-ca managed serving cert secret: %w", err)
		}
		log.Info("Deleted service-ca managed serving cert secret")
	}

	return nil
}

// removeInjectCABundleAnnotationBootstrap removes the service-ca inject-cabundle annotation from
// webhook configurations during bootstrap. This is similar to removeInjectCABundleAnnotation but
// uses a client.Client instead of a controller-runtime client.
func removeInjectCABundleAnnotationBootstrap(ctx context.Context, c client.Client, log logr.Logger) error {
	mwc := &admissionregistrationv1.MutatingWebhookConfiguration{}
	if err := c.Get(ctx, client.ObjectKey{Name: webhookConfigName}, mwc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get MutatingWebhookConfiguration: %w", err)
		}
	} else if _, ok := mwc.Annotations[injectCABundleAnnotation]; ok {
		delete(mwc.Annotations, injectCABundleAnnotation)
		if err := c.Update(ctx, mwc); err != nil {
			return fmt.Errorf("failed to remove %s annotation from MutatingWebhookConfiguration: %w", injectCABundleAnnotation, err)
		}
		log.Info("Removed inject-cabundle annotation from MutatingWebhookConfiguration")
	}

	vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := c.Get(ctx, client.ObjectKey{Name: webhookConfigName}, vwc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get ValidatingWebhookConfiguration: %w", err)
		}
	} else if _, ok := vwc.Annotations[injectCABundleAnnotation]; ok {
		delete(vwc.Annotations, injectCABundleAnnotation)
		if err := c.Update(ctx, vwc); err != nil {
			return fmt.Errorf("failed to remove %s annotation from ValidatingWebhookConfiguration: %w", injectCABundleAnnotation, err)
		}
		log.Info("Removed inject-cabundle annotation from ValidatingWebhookConfiguration")
	}

	return nil
}

// conversionWebhookTargetsService returns true if the CRD's conversion webhook is served by the
// Service with the given namespace and name.
func conversionWebhookTargetsService(crd *apiextensionsv1.CustomResourceDefinition, namespace, serviceName string) bool {
	if crd.Spec.Conversion == nil || crd.Spec.Conversion.Webhook == nil || crd.Spec.Conversion.Webhook.ClientConfig == nil {
		return false
	}
	svc := crd.Spec.Conversion.Webhook.ClientConfig.Service
	return svc != nil && svc.Namespace == namespace && svc.Name == serviceName
}

// buildCRDConversionCABundlePatch returns a JSON merge patch that sets the CRD conversion webhook
// caBundle and, when removeInjectAnnotation is true, deletes only the service-ca inject-cabundle
// annotation key. The observed resourceVersion makes the API server reject the patch with a conflict
// if the CRD changed after it was read, for example if its conversion webhook was retargeted to another
// Service or another writer added an annotation. Deleting only the annotation key, instead of using
// client.MergeFrom (which serializes "annotations": null when the last annotation is deleted), keeps
// the patch from ever touching other annotations.
func buildCRDConversionCABundlePatch(caBundle []byte, resourceVersion string, removeInjectAnnotation bool) ([]byte, error) {
	metadata := map[string]any{
		"resourceVersion": resourceVersion,
	}
	if removeInjectAnnotation {
		metadata["annotations"] = map[string]any{
			injectCABundleAnnotation: nil,
		}
	}
	patch := map[string]any{
		"metadata": metadata,
		"spec": map[string]any{
			"conversion": map[string]any{
				"webhook": map[string]any{
					"clientConfig": map[string]any{
						"caBundle": caBundle,
					},
				},
			},
		},
	}
	return json.Marshal(patch)
}

// patchCRDConversionWebhookCABundles patches the caBundle field on all CRDs with conversion
// webhooks pointing to the specified service, and removes the service-ca inject-cabundle
// annotation from them. While that annotation is present, the service-ca operator overwrites
// the caBundle with its own signer, which does not sign the operator's serving certificate.
// This is the shared implementation used by both the bootstrap function and the reconciler.
func patchCRDConversionWebhookCABundles(ctx context.Context, c client.Client, namespace, serviceName string, caBundle []byte) error {
	log := ctrl.LoggerFrom(ctx)

	// An empty caBundle would be sent as null in the merge patch and delete the field.
	if len(caBundle) == 0 {
		return fmt.Errorf("refusing to patch CRD conversion webhooks with an empty caBundle")
	}

	crdList := &apiextensionsv1.CustomResourceDefinitionList{}
	if err := c.List(ctx, crdList); err != nil {
		return fmt.Errorf("failed to list CRDs: %w", err)
	}

	patchedCount := 0
	var conflictErr error
	for i := range crdList.Items {
		crd := &crdList.Items[i]

		// Skip CRDs without conversion webhooks or whose conversion webhook doesn't point to our service.
		if !conversionWebhookTargetsService(crd, namespace, serviceName) {
			continue
		}

		// Skip CRDs that already have the correct caBundle and no service-ca injection annotation.
		_, hasInjectAnnotation := crd.Annotations[injectCABundleAnnotation]
		bundleMatches := bytes.Equal(crd.Spec.Conversion.Webhook.ClientConfig.CABundle, caBundle)
		if bundleMatches && !hasInjectAnnotation {
			continue
		}

		// Remove the inject-cabundle annotation (if present) and set the caBundle in a single patch,
		// conditional on the CRD not having changed since it was listed.
		data, err := buildCRDConversionCABundlePatch(caBundle, crd.ResourceVersion, hasInjectAnnotation)
		if err != nil {
			return fmt.Errorf("failed to build patch for CRD %s: %w", crd.Name, err)
		}
		if err := c.Patch(ctx, crd, client.RawPatch(types.MergePatchType, data)); err != nil {
			err = fmt.Errorf("failed to patch CRD %s conversion webhook caBundle/annotation: %w", crd.Name, err)
			// The CRD changed after it was listed. Keep patching the other CRDs and return the conflict
			// at the end so that the caller lists the CRDs and selects them again.
			if apierrors.IsConflict(err) {
				log.Info("CRD changed after it was listed, skipping it in this pass", "crd", crd.Name)
				if conflictErr == nil {
					conflictErr = err
				}
				continue
			}
			return err
		}
		patchedCount++
		if hasInjectAnnotation {
			log.Info("Removed inject-cabundle annotation from CRD", "crd", crd.Name)
		}
		if !bundleMatches {
			log.Info("Patched CRD conversion webhook caBundle", "crd", crd.Name)
		}
	}

	if patchedCount > 0 {
		log.Info("CRD conversion webhook caBundles patched", "count", patchedCount)
	}
	return conflictErr
}

// EnsureCRDConversionWebhookCABundles patches the caBundle field on all CRDs with conversion
// webhooks pointing to the HyperShift operator service and removes the service-ca inject-cabundle
// annotation from them. This must be called during bootstrap,
// before the controller manager starts, to avoid a deadlock where:
//   - CAPI CRDs have conversion webhooks but no caBundle
//   - Informers cannot sync because conversion webhook TLS verification fails
//   - Controller manager waits for cache sync before starting controllers
//   - Webhookcerts controller never starts, so CRDs never get patched
//
// This function breaks the deadlock by patching CRDs synchronously before informers start.
func EnsureCRDConversionWebhookCABundles(ctx context.Context, c client.Client, namespace, serviceName string) error {
	log := ctrl.LoggerFrom(ctx).WithName("crd-cabundle-bootstrap")

	// Retry conflicts, for example when another operator replica bootstraps at the same time or the
	// CRDs are being updated by another writer. Each attempt reads the current CA bundle and lists the
	// CRDs again, so a retry never writes a CA that was replaced while the previous attempt was in
	// progress. Any other error ends the retries immediately.
	var lastConflict error
	err := wait.ExponentialBackoffWithContext(ctx, crdConversionCABundleBootstrapBackoff, func(ctx context.Context) (bool, error) {
		err := patchCRDConversionWebhookCABundlesWithCurrentCA(ctx, c, namespace, serviceName)
		if apierrors.IsConflict(err) {
			lastConflict = err
			return false, nil
		}
		return err == nil, err
	})
	// Like retry.OnError, but with a context-aware wait: when every attempt conflicted, return the last
	// conflict instead of the generic timeout error. A canceled or expired context is returned as is.
	if wait.Interrupted(err) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && lastConflict != nil {
		err = lastConflict
	}
	if err != nil {
		return err
	}

	log.Info("All CRD conversion webhook caBundles up to date")
	return nil
}

// patchCRDConversionWebhookCABundlesWithCurrentCA reads the current CA bundle from the webhook CA Secret and
// patches the conversion webhooks of the CRDs that target the given service with it.
func patchCRDConversionWebhookCABundlesWithCurrentCA(ctx context.Context, c client.Client, namespace, serviceName string) error {
	ca := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: CASecretName}, ca); err != nil {
		return fmt.Errorf("failed to get webhook CA secret: %w", err)
	}
	caBundle := ca.Data[certs.CASignerCertMapKey]
	if len(caBundle) == 0 {
		return fmt.Errorf("webhook CA secret exists but has empty caBundle")
	}
	return patchCRDConversionWebhookCABundles(ctx, c, namespace, serviceName, caBundle)
}
