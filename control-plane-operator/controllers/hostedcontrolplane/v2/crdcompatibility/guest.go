package crdcompatibility

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	api "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/tools/clientcmd"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	guestNamespace          = "openshift-compatibility-requirements-operator"
	hostedAccount           = "compatibility-requirements-hosted"
	legacyOperator          = "compatibility-requirements-operator"
	legacyOperand           = "compatibility-requirements-controllers"
	legacyService           = legacyOperand + "-webhook-service"
	temporaryGrant          = "system:openshift:compatibility-requirements-legacy-reader"
	probeName               = "compatibility-requirements-hosted-probe"
	requirementRegistration = "openshift-compatibility-requirements-apiextensions-openshift-io-v1-compatibilityrequirement-validation"
	crdRegistration         = "openshift-compatibility-requirements-apiextensions-k8s-io-v1-customresourcedefinition-validation"
)

// Reference manifests from cluster-capi-operator's checker guest-rbac directory.
// Keep these out of the guest payload: CPO must be able to apply them before
// CVO bootstraps.
//
//go:embed guest-rbac/*.yaml
var guestRBAC embed.FS

func guestClient(cp component.ControlPlaneContext) (client.Client, error) {
	secret := manifests.KASServiceKubeconfigSecret(cp.HCP.Namespace)
	if err := cp.Client.Get(cp, client.ObjectKeyFromObject(secret), secret); err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(secret.Data[config.KubeconfigKey])
	if err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: api.Scheme})
}

func reconcileGuestRBAC(cp component.ControlPlaneContext, guest client.Client, registrations *webhookRegistrations) error {
	// Create only if missing; the payload owns the namespace's labels and annotations.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: guestNamespace}}
	if err := guest.Get(cp, client.ObjectKeyFromObject(ns), ns); apierrors.IsNotFound(err) {
		if err := guest.Create(cp, ns); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := applyGuestRBAC(cp, guest, "hosted.yaml"); err != nil {
		return err
	}
	for _, name := range []string{legacyOperator, legacyOperand} {
		err := guest.Get(cp, client.ObjectKey{Namespace: guestNamespace, Name: name}, &appsv1.Deployment{})
		if err == nil {
			return applyGuestRBAC(cp, guest, "legacy-reader.yaml")
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
	}
	// Absence of the probe alone does not prove takeover. In particular, it
	// may not have been created yet, or ownership may have been interrupted.
	if !registrations.handoffComplete(webhookOrigin(cp.HCP.Namespace)) {
		return nil
	}
	for _, name := range []string{legacyOperator, legacyOperand} {
		for _, obj := range []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: guestNamespace, Name: name}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "system:openshift:" + guestNamespace + ":" + name}},
		} {
			if err := guest.Get(cp, client.ObjectKeyFromObject(obj), obj); err == nil {
				return nil
			} else if !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	for _, obj := range []client.Object{
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: temporaryGrant}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: temporaryGrant}},
	} {
		if err := guest.Delete(cp, obj); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func applyGuestRBAC(cp component.ControlPlaneContext, guest client.Client, name string) error {
	file, err := guestRBAC.Open("guest-rbac/" + name)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(obj); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if _, err := cp.ApplyManifest(cp, guest, obj); err != nil {
			return fmt.Errorf("apply guest %s %s: %w", obj.GetKind(), client.ObjectKeyFromObject(obj), err)
		}
	}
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

func (r *webhookRegistrations) handoffComplete(origin string) bool {
	foundRequirement, foundCRD := false, false
	for _, conf := range r.validating.Items {
		if conf.Name == probeName {
			return false
		}
		hosted := len(conf.Webhooks) > 0
		for _, w := range conf.Webhooks {
			if isLegacy(w.ClientConfig) {
				return false
			}
			hosted = hosted && isHosted(w.ClientConfig, origin)
		}
		foundRequirement = foundRequirement || (conf.Name == requirementRegistration && hosted)
		foundCRD = foundCRD || (conf.Name == crdRegistration && hosted)
	}
	for _, conf := range r.mutating.Items {
		for _, w := range conf.Webhooks {
			if isLegacy(w.ClientConfig) {
				return false
			}
		}
	}
	return foundRequirement && foundCRD
}

func isLegacy(config admissionv1.WebhookClientConfig) bool {
	return config.Service != nil && config.Service.Name == legacyService && config.Service.Namespace == guestNamespace
}
