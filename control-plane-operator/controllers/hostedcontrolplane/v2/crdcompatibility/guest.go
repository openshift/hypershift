package crdcompatibility

import (
	"context"
	_ "embed"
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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/tools/clientcmd"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	guestNamespace          = "openshift-compatibility-requirements-operator"
	hostedAccount           = "compatibility-requirements-hosted"
	legacyOperator          = "compatibility-requirements-operator"
	legacyOperand           = "compatibility-requirements-controllers"
	requirementRegistration = "openshift-compatibility-requirements-apiextensions-openshift-io-v1-compatibilityrequirement-validation"
	crdRegistration         = "openshift-compatibility-requirements-apiextensions-k8s-io-v1-customresourcedefinition-validation"
)

// Reference manifests from cluster-capi-operator's checker guest-rbac directory.
// Keep these out of the guest payload: CPO must be able to apply them before
// CVO bootstraps.
//
//go:embed guest-rbac/hosted.yaml
var guestRBAC string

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

func reconcileGuestRBAC(cp component.ControlPlaneContext, guest client.Client) error {
	// Create only if missing; the payload owns the namespace's labels and annotations.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: guestNamespace}}
	if err := guest.Get(cp, client.ObjectKeyFromObject(ns), ns); apierrors.IsNotFound(err) {
		if err := guest.Create(cp, ns); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	} else if err != nil {
		return err
	}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(guestRBAC), 4096)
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

// stopLegacyCheckers stops the operator first so it cannot recreate the operand.
// A free Lease or a missing Deployment does not prove that its Pods have stopped.
func stopLegacyCheckers(ctx context.Context, guest client.Client, cvoFenced bool) (bool, error) {
	// A successful CVO reconcile only means the template was applied. Wait
	// until a later live read proves no old CVO can restore these Deployments.
	if !cvoFenced {
		return false, nil
	}
	for _, name := range []string{legacyOperator, legacyOperand} {
		stopped, err := stopLegacyDeployment(ctx, guest, name)
		if err != nil || !stopped {
			return false, err
		}
	}
	return true, nil
}

func stopLegacyDeployment(ctx context.Context, guest client.Client, name string) (bool, error) {
	key := client.ObjectKey{Namespace: guestNamespace, Name: name}
	log := ctrl.LoggerFrom(ctx).WithValues("guestNamespace", guestNamespace, "workload", name)
	deployment := &appsv1.Deployment{}
	switch err := guest.Get(ctx, key, deployment); {
	case err == nil:
		if deployment.DeletionTimestamp.IsZero() {
			// Foreground deletion lets Kubernetes stop the controlled ReplicaSets
			// and Pods. Check for remaining Pods separately on the next reconcile.
			uid := deployment.UID
			err := guest.Delete(ctx, deployment, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &uid})
			if client.IgnoreNotFound(err) != nil {
				return false, fmt.Errorf("delete legacy deployment %s: %w", key, err)
			}
			if err == nil {
				log.Info("Requested deletion of the detected legacy checker Deployment")
			}
		} else {
			log.Info("Waiting for the legacy checker Deployment to finish deleting")
		}
		return false, nil
	case !apierrors.IsNotFound(err):
		return false, fmt.Errorf("read legacy deployment %s: %w", key, err)
	}

	// Both payload Deployments put this label on their ReplicaSets and Pods.
	// Include orphans and terminating Pods: either can outlive the Deployment.
	options := []client.ListOption{client.InNamespace(guestNamespace), client.MatchingLabels{"k8s-app": name}}
	sets := &appsv1.ReplicaSetList{}
	if err := guest.List(ctx, sets, options...); err != nil {
		return false, fmt.Errorf("list legacy replica sets for %s: %w", key, err)
	}
	for _, rs := range sets.Items {
		if rs.Spec.Replicas == nil || *rs.Spec.Replicas != 0 || rs.Status.ObservedGeneration < rs.Generation {
			log.Info("Waiting for a legacy checker ReplicaSet to observe scale-down", "replicaSet", rs.Name)
			return false, nil
		}
	}
	pods := &corev1.PodList{}
	if err := guest.List(ctx, pods, options...); err != nil {
		return false, fmt.Errorf("list legacy pods for %s: %w", key, err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			log.Info("Waiting for a legacy checker Pod to stop", "pod", pod.Name)
			return false, nil
		}
	}
	return true, nil
}
