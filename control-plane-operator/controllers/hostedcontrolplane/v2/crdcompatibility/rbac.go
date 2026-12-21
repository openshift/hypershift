package crdcompatibility

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"strings"

	component "github.com/openshift/hypershift/support/controlplane-component"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// GuestNamespace is shared with the legacy guest checker.
	GuestNamespace = "openshift-compatibility-requirements-operator"
	// HostedAccount is the guest identity used by the hosted checker.
	HostedAccount = "compatibility-requirements-hosted"
)

// Reference manifests from cluster-capi-operator's checker guest-rbac directory.
// Keep these out of the guest payload: CPO must be able to apply them before
// CVO bootstraps.
//
//go:embed guest-rbac/hosted.yaml
var guestRBAC string

func reconcileGuestRBAC(cp component.ControlPlaneContext, guest client.Client) error {
	// Create only if missing; the payload owns the namespace's labels and annotations.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: GuestNamespace}}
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
