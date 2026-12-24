package resources

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpomanifests "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/controllers/resources/internal/testtrace"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/controllers/resources/manifests"
	hccomanifests "github.com/openshift/hypershift/pkg/manifests/hcco"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/releaseinfo"

	configv1 "github.com/openshift/api/config/v1"
	imageapi "github.com/openshift/api/image/v1"
	oauthv1 "github.com/openshift/api/oauth/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"

	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// These tests cover only the root's wiring of the integration stages: adapters over the root's
// hosted and control-plane clients, Params derived from the HCP and the operator's OAuth endpoint,
// and flattening of stage failures into individual root errors. Per-resource projection behavior
// is owned by the integration package tests.

type integrationFixture struct {
	hcp            *hyperv1.HostedControlPlane
	upsertFailures map[string]error
	oauthAddress   string
	oauthPort      int32
}

type integrationRun struct {
	reconciler *reconciler
	hosted     client.WithWatch
	cp         client.WithWatch
	trace      *testtrace.Recorder
}

func integrationControlPlaneObjects() []client.Object {
	return []client.Object{
		fakeRootCASecret(),
		fakeOpenShiftAPIServerService(),
		fakeOpenShiftOAuthAPIServerService(),
		fakeKubeadminPasswordSecret(),
		fakeOAuthMasterCABundle(),
		fakeControlPlaneKonnectivityCAConfigMap(),
		fakeKonnectivityAgentSecret(),
	}
}

func integrationReleaseImage() *releaseinfo.ReleaseImage {
	return &releaseinfo.ReleaseImage{ImageStream: &imageapi.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Name: "4.21.10"},
		Spec: imageapi.ImageStreamSpec{Tags: []imageapi.TagReference{{
			Name: "cli",
			From: &corev1.ObjectReference{Name: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cli-fake"},
		}}},
	}}
}

func newIntegrationRun(fixture integrationFixture) integrationRun {
	hcp := fixture.hcp
	if hcp == nil {
		hcp = fakeHCP()
	}
	controlPlaneObjects := append([]client.Object{hcp.DeepCopy()}, integrationControlPlaneObjects()...)
	hostedObjects := []client.Object{globalconfig.ProxyConfig(), manifests.NamespaceKubeSystem(), manifests.OpenShiftUserCABundle()}
	trace := &testtrace.Recorder{}
	statusSubresources := []client.Object{&hyperv1.HostedControlPlane{}}
	hostedClient := testtrace.NewClient(trace, "hosted", testtrace.ClientOptions{Objects: hostedObjects, StatusSubresources: statusSubresources})
	controlPlaneClient := testtrace.NewClient(trace, "control-plane", testtrace.ClientOptions{Objects: controlPlaneObjects, StatusSubresources: statusSubresources})
	oauthAddress, oauthPort := fixture.oauthAddress, fixture.oauthPort
	if oauthAddress == "" {
		oauthAddress, oauthPort = "oauth.example.com", 443
	}
	return integrationRun{
		reconciler: &reconciler{
			client:                 hostedClient,
			uncachedClient:         fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
			cpClient:               controlPlaneClient,
			CreateOrUpdateProvider: testtrace.FailingUpserter{Failures: fixture.upsertFailures},
			platformType:           hyperv1.NonePlatform,
			clusterSignerCA:        "foobar",
			hcpName:                hcp.Name,
			hcpNamespace:           hcp.Namespace,
			oauthAddress:           oauthAddress,
			oauthPort:              oauthPort,
			GetPodLogs: func(context.Context, *clientset.Clientset, string, string, string) ([]byte, error) {
				return nil, nil
			},
		},
		hosted: hostedClient,
		cp:     controlPlaneClient,
		trace:  trace,
	}
}

// integrationErrorPrefixes are the root-visible wrappers owned by the control-plane
// integration projections; other entries in the phase belong to sibling domains.
var integrationErrorPrefixes = []string{
	"failed to reconcile openshift apiserver service:",
	"failed to reconcile openshift apiserver endpoints:",
	"failed to reconcile openshift oauth apiserver",
	"failed to reconcile kubeadmin password hash secret:",
	"failed to reconcile oauth serving cert CA bundle:",
	"failed to reconcile oauth browser client:",
	"failed to reconcile oauth challenging client:",
	"failed to reconcile oauth cli client:",
	"failed to reconcile oauth serving cert role:",
	"failed to reconcile oauth serving cert rolebinding:",
}

func integrationErrors(errs []error) []error {
	var owned []error
	for _, err := range errs {
		for _, prefix := range integrationErrorPrefixes {
			if strings.HasPrefix(err.Error(), prefix) {
				owned = append(owned, err)
				break
			}
		}
	}
	return owned
}

func errorMessages(errs []error) []string {
	messages := make([]string, 0, len(errs))
	for _, err := range errs {
		messages = append(messages, err.Error())
	}
	return messages
}

// controlPlaneIntegrationOperations filters the trace to control-plane operations on objects
// read or written by the integration projections (excluding the HCP status and Konnectivity
// inputs owned by sibling domains).
func controlPlaneIntegrationOperations(operations []string, namespace string) []string {
	owned := []string{
		fmt.Sprintf("*v1.Secret %s/%s", namespace, cpomanifests.RootCASecret(namespace).Name),
		fmt.Sprintf("*v1.Service %s/%s", namespace, manifests.OpenShiftAPIServerService(namespace).Name),
		fmt.Sprintf("*v1.Service %s/%s", namespace, manifests.OpenShiftOAuthAPIServerService(namespace).Name),
		fmt.Sprintf("*v1.Secret %s/%s", namespace, hccomanifests.KubeadminPasswordSecret(namespace).Name),
		fmt.Sprintf("*v1.ConfigMap %s/%s", namespace, cpomanifests.OpenShiftOAuthMasterCABundle(namespace).Name),
	}
	var filtered []string
	for _, operation := range operations {
		for _, suffix := range owned {
			if strings.Contains(operation, " control-plane ") && strings.HasSuffix(operation, suffix) {
				filtered = append(filtered, operation)
				break
			}
		}
	}
	return filtered
}

func controlPlaneWrites(operations []string) []string {
	var writes []string
	for _, operation := range operations {
		if strings.Contains(operation, " control-plane ") && !strings.HasPrefix(operation, "get ") {
			writes = append(writes, operation)
		}
	}
	return writes
}

func oidcHCP() *hyperv1.HostedControlPlane {
	hcp := fakeHCP()
	hcp.Spec.Configuration = &hyperv1.ClusterConfiguration{Authentication: &configv1.AuthenticationSpec{Type: configv1.AuthenticationTypeOIDC}}
	return hcp
}

func expectNotFound(g Gomega, hosted client.Client, objects ...client.Object) {
	for _, object := range objects {
		err := hosted.Get(context.Background(), client.ObjectKeyFromObject(object), object)
		g.Expect(apierrors.IsNotFound(err)).WithOffset(1).To(BeTrue(), "%T %s should not exist, got %v", object, client.ObjectKeyFromObject(object), err)
	}
}

func oauthAPIServerHostedObjects() []client.Object {
	objects := []client.Object{manifests.OpenShiftOAuthAPIServerClusterService(), manifests.OpenShiftOAuthAPIServerClusterEndpoints()}
	for _, group := range manifests.OpenShiftOAuthAPIServerAPIServiceGroups() {
		objects = append(objects, manifests.OpenShiftOAuthAPIServerAPIService(group))
	}
	return objects
}

func oauthProjectionHostedObjects() []client.Object {
	return []client.Object{
		manifests.OAuthCABundle(),
		manifests.OAuthServerBrowserClient(),
		hccomanifests.OAuthServerChallengingClient(),
		manifests.OAuthServerCLIClient(),
		manifests.OAuthServingCertRole(),
		manifests.OAuthServingCertRoleBinding(),
	}
}

func TestReconcileAPIServicesAndOAuth(t *testing.T) {
	const namespace = "bar"
	rootCAGet := fmt.Sprintf("get control-plane *v1.Secret %s/root-ca", namespace)
	kubeadminKey := fmt.Sprintf("*v1.Secret %s/%s", namespace, hccomanifests.KubeadminPasswordSecret(namespace).Name)

	t.Run("When OAuth is enabled, it should run the API service stage through the root's hosted and control-plane clients", func(t *testing.T) {
		g := NewWithT(t)
		run := newIntegrationRun(integrationFixture{})

		errs := run.reconciler.reconcileAPIServicesAndOAuth(t.Context(), fakeHCP(), controllerruntime.LoggerFrom(t.Context()), integrationReleaseImage())
		operations := run.trace.Operations()

		g.Expect(errs).To(BeEmpty())
		g.Expect(run.trace.Cluster("hosted")).To(ContainElements(
			"create hosted "+testtrace.ObjectKey(manifests.OpenShiftAPIServerAPIService("apps")),
			"create hosted "+testtrace.ObjectKey(manifests.OpenShiftAPIServerClusterEndpoints()),
			"create hosted "+testtrace.ObjectKey(manifests.OpenShiftOAuthAPIServerAPIService("oauth")),
			"create hosted "+testtrace.ObjectKey(manifests.KubeadminPasswordHashSecret()),
		))
		g.Expect(controlPlaneIntegrationOperations(operations, namespace)).To(Equal([]string{
			rootCAGet,
			fmt.Sprintf("get control-plane *v1.Service %s/openshift-apiserver", namespace),
			rootCAGet,
			fmt.Sprintf("get control-plane *v1.Service %s/openshift-oauth-apiserver", namespace),
			"get control-plane " + kubeadminKey,
			"get control-plane " + kubeadminKey,
			"update control-plane " + kubeadminKey,
		}))
		g.Expect(controlPlaneWrites(operations)).To(Equal([]string{"update control-plane " + kubeadminKey}))
	})

	t.Run("When the HCP uses external OIDC, it should derive disabled OAuth and skip the OAuth API server projections", func(t *testing.T) {
		g := NewWithT(t)
		run := newIntegrationRun(integrationFixture{hcp: oidcHCP()})

		errs := run.reconciler.reconcileAPIServicesAndOAuth(t.Context(), oidcHCP(), controllerruntime.LoggerFrom(t.Context()), integrationReleaseImage())
		operations := run.trace.Operations()

		g.Expect(errs).To(BeEmpty())
		expectNotFound(g, run.hosted, oauthAPIServerHostedObjects()...)
		g.Expect(controlPlaneIntegrationOperations(operations, namespace)).To(Equal([]string{
			rootCAGet,
			fmt.Sprintf("get control-plane *v1.Service %s/openshift-apiserver", namespace),
		}))
		g.Expect(controlPlaneWrites(operations)).To(BeEmpty())
	})

	t.Run("When stage writes fail, it should return each wrapped failure as an individual root error in order", func(t *testing.T) {
		g := NewWithT(t)
		apiServiceFailure, endpointsFailure, oauthServiceFailure, hashFailure := errors.New("apiservice failure"), errors.New("endpoints failure"), errors.New("oauth service failure"), errors.New("hash failure")
		run := newIntegrationRun(integrationFixture{upsertFailures: map[string]error{
			testtrace.ObjectKey(manifests.OpenShiftAPIServerAPIService("apps")):    apiServiceFailure,
			testtrace.ObjectKey(manifests.OpenShiftAPIServerClusterEndpoints()):    endpointsFailure,
			testtrace.ObjectKey(manifests.OpenShiftOAuthAPIServerClusterService()): oauthServiceFailure,
			testtrace.ObjectKey(manifests.KubeadminPasswordHashSecret()):           hashFailure,
		}})

		errs := run.reconciler.reconcileAPIServicesAndOAuth(t.Context(), fakeHCP(), controllerruntime.LoggerFrom(t.Context()), integrationReleaseImage())

		owned := integrationErrors(errs)
		g.Expect(errorMessages(owned)).To(Equal([]string{
			"failed to reconcile openshift apiserver service: failed to reconcile openshift apiserver apiservice (apps): apiservice failure",
			"failed to reconcile openshift apiserver endpoints: endpoints failure",
			"failed to reconcile openshift oauth apiserver service: oauth service failure",
			"failed to reconcile kubeadmin password hash secret: hash failure",
		}))
		for index, failure := range []error{apiServiceFailure, endpointsFailure, oauthServiceFailure, hashFailure} {
			g.Expect(errors.Is(owned[index], failure)).To(BeTrue())
		}
	})
}

func TestReconcileNetworkingAndSecrets(t *testing.T) {
	const namespace = "bar"
	oauthCAGet := fmt.Sprintf("get control-plane *v1.ConfigMap %s/%s", namespace, cpomanifests.OpenShiftOAuthMasterCABundle(namespace).Name)

	t.Run("When OAuth is enabled, it should pass the root's OAuth endpoint and clients to the OAuth stage", func(t *testing.T) {
		g := NewWithT(t)
		run := newIntegrationRun(integrationFixture{oauthAddress: "oauth.hcp.example.com", oauthPort: 30443})

		errs := run.reconciler.reconcileNetworkingAndSecrets(t.Context(), fakeHCP(), controllerruntime.LoggerFrom(t.Context()), fakePullSecret())
		operations := run.trace.Operations()

		g.Expect(errs).To(BeEmpty())
		browser, challenging := manifests.OAuthServerBrowserClient(), hccomanifests.OAuthServerChallengingClient()
		for _, oauthClient := range []*oauthv1.OAuthClient{browser, challenging} {
			g.Expect(run.hosted.Get(t.Context(), client.ObjectKeyFromObject(oauthClient), oauthClient)).To(Succeed())
		}
		g.Expect(browser.RedirectURIs).To(Equal([]string{"https://oauth.hcp.example.com:30443/oauth/token/display"}))
		g.Expect(challenging.RedirectURIs).To(Equal([]string{"https://oauth.hcp.example.com:30443/oauth/token/implicit"}))
		g.Expect(run.trace.Cluster("hosted")).To(ContainElement("create hosted " + testtrace.ObjectKey(manifests.OAuthCABundle())))
		g.Expect(controlPlaneIntegrationOperations(operations, namespace)).To(Equal([]string{oauthCAGet}))
	})

	t.Run("When the HCP uses external OIDC, it should derive disabled OAuth and skip the OAuth stage", func(t *testing.T) {
		g := NewWithT(t)
		run := newIntegrationRun(integrationFixture{hcp: oidcHCP()})

		errs := run.reconciler.reconcileNetworkingAndSecrets(t.Context(), oidcHCP(), controllerruntime.LoggerFrom(t.Context()), fakePullSecret())
		operations := run.trace.Operations()

		g.Expect(errs).To(BeEmpty())
		expectNotFound(g, run.hosted, oauthProjectionHostedObjects()...)
		g.Expect(controlPlaneIntegrationOperations(operations, namespace)).To(BeEmpty())
	})

	t.Run("When stage writes fail, it should return each wrapped failure as an individual root error in order", func(t *testing.T) {
		g := NewWithT(t)
		browserFailure, roleFailure := errors.New("browser failure"), errors.New("role failure")
		run := newIntegrationRun(integrationFixture{upsertFailures: map[string]error{
			testtrace.ObjectKey(manifests.OAuthServerBrowserClient()): browserFailure,
			testtrace.ObjectKey(manifests.OAuthServingCertRole()):     roleFailure,
		}})

		errs := run.reconciler.reconcileNetworkingAndSecrets(t.Context(), fakeHCP(), controllerruntime.LoggerFrom(t.Context()), fakePullSecret())

		owned := integrationErrors(errs)
		g.Expect(errorMessages(owned)).To(Equal([]string{
			"failed to reconcile oauth browser client: browser failure",
			"failed to reconcile oauth serving cert role: role failure",
		}))
		g.Expect(errors.Is(owned[0], browserFailure)).To(BeTrue())
		g.Expect(errors.Is(owned[1], roleFailure)).To(BeTrue())
	})
}
